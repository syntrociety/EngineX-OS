package providers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/compat"
)

const (
	webdavProbeChunkSize       = 96 << 10
	webdavProbeMaxBody         = 256 << 10
	webdavProbePerTrackTimeout = 2 * time.Second
	webdavProbeListBudget      = 4 * time.Second
	webdavProbeConcurrency     = 4
)

type webdavCachedDur struct {
	durMS int64
	size  int64
}

type rangeSpan struct {
	off  int64
	data []byte
}

type rangeBuffer struct {
	size  int64
	spans []rangeSpan
}

func (rb *rangeBuffer) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if len(p) == 0 {
		return 0, nil
	}
	if rb.size >= 0 && off >= rb.size {
		return 0, io.EOF
	}
	wantEnd := off + int64(len(p))
	eofAtEnd := false
	if rb.size >= 0 && wantEnd > rb.size {
		wantEnd = rb.size
		eofAtEnd = true
	}
	need := int(wantEnd - off)
	copied := 0
	for copied < need {
		pos := off + int64(copied)
		matched := false
		for _, sp := range rb.spans {
			spEnd := sp.off + int64(len(sp.data))
			if pos >= sp.off && pos < spEnd {
				n := copy(p[copied:need], sp.data[pos-sp.off:])
				copied += n
				matched = true
				break
			}
		}
		if !matched {
			return 0, compat.ErrRangeUnavailable
		}
	}
	if eofAtEnd {
		return copied, io.EOF
	}
	return copied, nil
}

func parseContentRange(cr string) (start int64, total int64, ok bool) {
	unitAndRange, totalStr, ok := strings.Cut(strings.TrimSpace(cr), "/")
	if !ok {
		return 0, 0, false
	}
	unit, rangePart, ok := strings.Cut(strings.TrimSpace(unitAndRange), " ")
	if !ok || !strings.EqualFold(unit, "bytes") {
		return 0, 0, false
	}
	startStr, _, ok := strings.Cut(strings.TrimSpace(rangePart), "-")
	if !ok {
		return 0, 0, false
	}
	s, err := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	if err != nil || s < 0 {
		return 0, 0, false
	}
	if strings.TrimSpace(totalStr) != "*" {
		t, err := strconv.ParseInt(strings.TrimSpace(totalStr), 10, 64)
		if err == nil && t > 0 {
			total = t
		}
	}
	return s, total, true
}

func (p *SelfHostedProvider) webdavFetchRange(ctx context.Context, trackID, signedURL string, start, length int64) (chunk []byte, totalSize int64, resolvedSigned string, err error) {
	if length <= 0 {
		return nil, 0, signedURL, errors.New("webdav: invalid range length")
	}
	length = min(length, webdavProbeMaxBody)
	rangeHdr := fmt.Sprintf("bytes=%d-%d", start, start+length-1)

	var resp *http.Response
	if signedURL != "" {
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, signedURL, nil)
		if rerr != nil {
			return nil, 0, signedURL, redactURLError(rerr)
		}
		req.Header.Set("Range", rangeHdr)
		c := *p.httpClient()
		c.Jar = nil
		resp, err = c.Do(req)
		resolvedSigned = signedURL
	} else {
		baseU, berr := validateBaseURL("webdav", p.cfg.URL)
		if berr != nil {
			return nil, 0, "", berr
		}
		targetU, uerr := resolveWebDAVURL(p.cfg.URL, trackID)
		if uerr != nil {
			return nil, 0, "", uerr
		}
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, targetU.String(), nil)
		if rerr != nil {
			return nil, 0, "", redactURLError(rerr)
		}
		req.Header.Set("Range", rangeHdr)
		p.setWebDAVAuth(req)
		resp, err = p.webdavHTTPClient(baseU).Do(req)
		if errors.Is(err, ErrRedirectOffOrigin) && resp != nil {
			loc, locErr := resp.Location()
			if resp.Body != nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
				resp.Body.Close()
			}
			if locErr != nil || (loc.Scheme != "http" && loc.Scheme != "https") || loc.Host == "" || loc.User != nil {
				return nil, 0, "", errors.New("webdav: range redirect has no usable address")
			}
			resolvedSigned = loc.String()
			offReq, rerr := http.NewRequestWithContext(ctx, http.MethodGet, resolvedSigned, nil)
			if rerr != nil {
				return nil, 0, "", redactURLError(rerr)
			}
			offReq.Header.Set("Range", rangeHdr)
			c := *p.httpClient()
			c.Jar = nil
			resp, err = c.Do(offReq)
		}
	}
	if err != nil {
		return nil, 0, resolvedSigned, redactURLError(err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusPartialContent:
		if cr := resp.Header.Get("Content-Range"); cr != "" {
			s0, tot, ok := parseContentRange(cr)
			if !ok || s0 != start {
				return nil, 0, resolvedSigned, errors.New("webdav: unexpected content-range")
			}
			totalSize = tot
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, length))
		if rerr != nil && len(data) == 0 {
			return nil, 0, resolvedSigned, redactURLError(rerr)
		}
		return data, totalSize, resolvedSigned, nil
	case http.StatusOK:
		if start > 0 {
			return nil, 0, resolvedSigned, errors.New("webdav: server ignored range")
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, length))
		if rerr != nil && len(data) == 0 {
			return nil, 0, resolvedSigned, redactURLError(rerr)
		}
		if resp.ContentLength > 0 {
			totalSize = resp.ContentLength
		} else if int64(len(data)) < length {
			totalSize = int64(len(data))
		}
		return data, totalSize, resolvedSigned, nil
	default:
		return nil, 0, resolvedSigned, fmt.Errorf("webdav: range HTTP %d", resp.StatusCode)
	}
}

func webdavNameHint(trackID string) string {
	if u, err := url.Parse(trackID); err == nil && u.Path != "" {
		return u.Path
	}
	return trackID
}

func (p *SelfHostedProvider) webdavProbeDuration(ctx context.Context, trackID string, contentLength int64) (int64, int64) {
	chunk1, total1, signedURL, err := p.webdavFetchRange(ctx, trackID, "", 0, webdavProbeChunkSize)
	if err != nil || len(chunk1) == 0 {
		return 0, 0
	}
	totalSize := total1
	if totalSize <= 0 {
		totalSize = contentLength
	}
	if totalSize == 0 && int64(len(chunk1)) < webdavProbeChunkSize {
		totalSize = int64(len(chunk1))
	}
	if totalSize <= 0 {
		return 0, 0
	}
	buf := &rangeBuffer{
		size:  totalSize,
		spans: []rangeSpan{{off: 0, data: chunk1}},
	}
	hint := webdavNameHint(trackID)
	if durMS := compat.AudioDurationFromReader(buf, totalSize, hint); durMS > 0 {
		return durMS, totalSize
	}
	if nextOff, nextLen, ok := compat.NextRangeHint(buf, totalSize, hint); ok {
		remaining := webdavProbeMaxBody - int64(len(chunk1))
		if nextOff < totalSize && nextLen > 0 && remaining > 0 {
			nextLen = min(nextLen, totalSize-nextOff, remaining)
			if chunk2, total2, _, err2 := p.webdavFetchRange(ctx, trackID, signedURL, nextOff, nextLen); err2 == nil && len(chunk2) > 0 {
				if total2 > 0 {
					totalSize = max(totalSize, total2)
					buf.size = totalSize
				}
				buf.spans = append(buf.spans, rangeSpan{off: nextOff, data: chunk2})
				if durMS := compat.AudioDurationFromReader(buf, totalSize, hint); durMS > 0 {
					return durMS, totalSize
				}
			}
		}
	}
	return 0, totalSize
}

func (p *SelfHostedProvider) cachedWebDAVDurationMS(trackID string, size int64) (int64, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.webdavDurCache == nil {
		return 0, false
	}
	v, ok := p.webdavDurCache[trackID]
	if !ok || v.durMS <= 0 {
		return 0, false
	}
	if size > 0 && v.size != size {
		return 0, false
	}
	return v.durMS, true
}

func (p *SelfHostedProvider) putWebDAVDurationMS(trackID string, durMS, size int64) {
	if durMS <= 0 || trackID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.webdavDurCache == nil {
		p.webdavDurCache = make(map[string]webdavCachedDur)
	}
	limit := p.maxCache
	if limit <= 0 {
		limit = defaultMaxCache
	}
	prev, exists := p.webdavDurCache[trackID]
	if !exists {
		for len(p.webdavDurCache) >= limit && len(p.webdavDurKeys) > 0 {
			evictKey := p.webdavDurKeys[0]
			p.webdavDurKeys = p.webdavDurKeys[1:]
			delete(p.webdavDurCache, evictKey)
		}
		p.webdavDurKeys = append(p.webdavDurKeys, trackID)
	}
	if size <= 0 && exists && prev.durMS == durMS {
		size = prev.size
	}
	p.webdavDurCache[trackID] = webdavCachedDur{durMS: durMS, size: size}
}

// CacheWebDAVDurationMS records a probed/measured duration (in ms) for trackID.
func (p *SelfHostedProvider) CacheWebDAVDurationMS(trackID string, durMS int64) {
	p.CacheWebDAVDuration(trackID, durMS, 0)
}

// CacheWebDAVDuration records an authoritative duration (in ms) and file size (when > 0) for trackID.
func (p *SelfHostedProvider) CacheWebDAVDuration(trackID string, durMS, size int64) {
	if p == nil || durMS <= 0 {
		return
	}
	p.putWebDAVDurationMS(trackID, durMS, size)
	p.mu.Lock()
	if t, ok := p.webdavCache[trackID]; ok && t.DurationMS == 0 {
		t.DurationMS = durMS
		p.webdavCache[trackID] = t
	}
	p.mu.Unlock()
}

// ProbeWebDAVDurationMS returns the cached or header-probed duration (in ms) for trackID.
func (p *SelfHostedProvider) ProbeWebDAVDurationMS(ctx context.Context, trackID string) int64 {
	if p == nil || trackID == "" {
		return 0
	}
	if dur, ok := p.cachedWebDAVDurationMS(trackID, 0); ok {
		return dur
	}
	pCtx, cancel := context.WithTimeout(ctx, webdavProbePerTrackTimeout)
	defer cancel()
	dur, totalSize := p.webdavProbeDuration(pCtx, trackID, 0)
	if dur > 0 {
		p.putWebDAVDurationMS(trackID, dur, totalSize)
	}
	return dur
}

func (p *SelfHostedProvider) webdavProbeTrackDurations(ctx context.Context, tracks []Track, sizes map[string]int64) {
	var todo []int
	for i := range tracks {
		if tracks[i].DurationMS > 0 {
			continue
		}
		if dur, ok := p.cachedWebDAVDurationMS(tracks[i].ID, sizes[tracks[i].ID]); ok {
			tracks[i].DurationMS = dur
			p.cacheWebDAVTrack(tracks[i])
			continue
		}
		ext := strings.ToLower(filepath.Ext(webdavNameHint(tracks[i].ID)))
		if webdavAudioExts[ext] {
			todo = append(todo, i)
		}
	}
	if len(todo) == 0 {
		return
	}
	apply := func(idx int, dur, probedSize int64) {
		if dur <= 0 {
			return
		}
		tracks[idx].DurationMS = dur
		knownSize := sizes[tracks[idx].ID]
		if knownSize <= 0 {
			knownSize = probedSize
		}
		p.putWebDAVDurationMS(tracks[idx].ID, dur, knownSize)
		p.cacheWebDAVTrack(tracks[idx])
	}
	if len(todo) == 1 {
		i := todo[0]
		tCtx, cancel := context.WithTimeout(ctx, webdavProbePerTrackTimeout)
		dur, probedSize := p.webdavProbeDuration(tCtx, tracks[i].ID, sizes[tracks[i].ID])
		cancel()
		apply(i, dur, probedSize)
		return
	}

	listCtx, listCancel := context.WithTimeout(ctx, webdavProbeListBudget)
	defer listCancel()
	results := make([]int64, len(tracks))
	probedSizes := make([]int64, len(tracks))
	jobs := make(chan int, len(todo))
	for _, i := range todo {
		jobs <- i
	}
	close(jobs)

	workers := min(len(todo), webdavProbeConcurrency)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if listCtx.Err() != nil {
					return
				}
				tCtx, tCancel := context.WithTimeout(listCtx, webdavProbePerTrackTimeout)
				dur, sz := p.webdavProbeDuration(tCtx, tracks[i].ID, sizes[tracks[i].ID])
				tCancel()
				results[i] = dur
				probedSizes[i] = sz
			}
		}()
	}
	wg.Wait()
	for _, i := range todo {
		apply(i, results[i], probedSizes[i])
	}
}
