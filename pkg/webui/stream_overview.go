package webui

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/analyzer"
	"github.com/Cd1s/EngineX-OS/pkg/resourceguard"
)

var streamOverviewDir = "/run/enginex-stream-overview"

const (
	streamOverviewMaxEntries = 64
	streamOverviewQueueCap   = 8
	streamOverviewBudget     = 90 * time.Second
)

// DropStaleStreamOverviews clears sidecars left by an earlier build of
// stream-sync (/run survives daemon restarts across binary swaps).
func DropStaleStreamOverviews(build string) {
	stamp := filepath.Join(streamOverviewDir, "build")
	if old, err := os.ReadFile(stamp); err == nil && build != "" && string(old) == build {
		return
	}
	entries, _ := os.ReadDir(streamOverviewDir)
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(streamOverviewDir, e.Name()))
	}
	if build != "" && os.MkdirAll(streamOverviewDir, 0o755) == nil {
		_ = os.WriteFile(stamp, []byte(build), 0o644)
	}
}

type streamOverviewJob struct {
	id         int64
	provider   string
	path       string
	uri        string
	step       string
	enqueuedAt time.Time
}

func (j streamOverviewJob) logProvider() string {
	if j.provider == "" {
		return "unknown"
	}
	return j.provider
}

func (j streamOverviewJob) logStep() string {
	if j.step == "" {
		return "enqueue"
	}
	return j.step
}

type streamOverviewQueue struct {
	guard       *resourceguard.Guard
	dir         string
	onReady     func(ctx context.Context, job streamOverviewJob, fp string, ov *analyzer.OverviewPeaks) string
	resolvePath func(ctx context.Context, job streamOverviewJob) string
	mu          sync.Mutex
	closed      bool
	running     bool
	active      streamOverviewJob
	hasActive   bool
	cancel      context.CancelFunc
	pending     []streamOverviewJob
	wg          *sync.WaitGroup
}

func newStreamOverviewQueue(guard *resourceguard.Guard, dir string, wg *sync.WaitGroup) *streamOverviewQueue {
	return &streamOverviewQueue{guard: guard, dir: dir, wg: wg}
}

func sameStreamOverviewJob(a, b streamOverviewJob) bool {
	if a.path != "" && a.path == b.path {
		return true
	}
	if a.id > 0 && a.id == b.id {
		return true
	}
	if a.uri != "" && a.uri == b.uri {
		return true
	}
	return false
}

func (q *streamOverviewQueue) enqueue(job streamOverviewJob) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=skip reason=closed",
			job.id, job.logProvider(), job.logStep())
		return
	}
	if job.path == "" {
		q.mu.Unlock()
		log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=skip reason=empty-path",
			job.id, job.logProvider(), job.logStep())
		return
	}
	// Deduplicate playbackInfo + stream + deck-post calls for the same audio file or track
	// without matching a cancelled active job.
	if q.hasActive && q.cancel != nil && sameStreamOverviewJob(q.active, job) {
		q.mu.Unlock()
		log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=skip reason=duplicate",
			job.id, job.logProvider(), job.logStep())
		return
	}
	for _, p := range q.pending {
		if sameStreamOverviewJob(p, job) {
			q.mu.Unlock()
			log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=skip reason=duplicate",
				job.id, job.logProvider(), job.logStep())
			return
		}
	}
	if job.enqueuedAt.IsZero() {
		job.enqueuedAt = time.Now()
	}
	var evicted *streamOverviewJob
	if len(q.pending) >= streamOverviewQueueCap {
		old := q.pending[0]
		evicted = &old
		copy(q.pending, q.pending[1:])
		q.pending[len(q.pending)-1] = job
	} else {
		q.pending = append(q.pending, job)
	}
	depth := len(q.pending)
	if q.hasActive {
		depth++
	}
	start := false
	if !q.running {
		q.running = true
		q.wg.Add(1)
		start = true
	}
	q.mu.Unlock()

	if evicted != nil {
		log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=dropped reason=queue-full",
			evicted.id, evicted.logProvider(), evicted.logStep())
	}
	log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=queued depth=%d",
		job.id, job.logProvider(), job.logStep(), depth)
	if start {
		go q.drain()
	}
}

func (q *streamOverviewQueue) close() {
	q.mu.Lock()
	q.closed = true
	dropped := q.pending
	q.pending = nil
	if q.cancel != nil {
		q.cancel()
		q.cancel = nil
	}
	q.mu.Unlock()
	for _, job := range dropped {
		log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=dropped reason=shutdown",
			job.id, job.logProvider(), job.logStep())
	}
}

func (q *streamOverviewQueue) drain() {
	defer q.wg.Done()
	for {
		q.mu.Lock()
		if q.closed || len(q.pending) == 0 {
			q.active = streamOverviewJob{}
			q.hasActive = false
			q.cancel = nil
			q.running = false
			q.mu.Unlock()
			return
		}
		job := q.pending[0]
		copy(q.pending, q.pending[1:])
		q.pending = q.pending[:len(q.pending)-1]
		ctx, cancel := context.WithCancel(context.Background())
		q.active = job
		q.hasActive = true
		q.cancel = cancel
		q.mu.Unlock()

		again := q.runOne(ctx, job)
		cancel()

		var droppedShutdown, droppedFull *streamOverviewJob
		q.mu.Lock()
		if again {
			if q.closed {
				j := job
				droppedShutdown = &j
			} else {
				// Engine started analysing during the decode: re-queue to run once Engine is idle again.
				job.enqueuedAt = time.Now()
				if len(q.pending) >= streamOverviewQueueCap {
					old := q.pending[0]
					droppedFull = &old
					copy(q.pending, q.pending[1:])
					q.pending[len(q.pending)-1] = job
				} else {
					q.pending = append(q.pending, job)
				}
			}
		}
		q.active = streamOverviewJob{}
		q.hasActive = false
		q.cancel = nil
		q.mu.Unlock()

		if droppedShutdown != nil {
			log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=dropped reason=shutdown",
				droppedShutdown.id, droppedShutdown.logProvider(), droppedShutdown.logStep())
		}
		if droppedFull != nil {
			log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=dropped reason=queue-full",
				droppedFull.id, droppedFull.logProvider(), droppedFull.logStep())
		}
	}
}

// runOne builds one sidecar; true asks drain to run the job again (Engine began analysing during the decode).
func (q *streamOverviewQueue) runOne(ctx context.Context, job streamOverviewJob) bool {
	audioPath := job.path
	fp, err := analyzer.OverviewFileFingerprint(audioPath)
	if err != nil && q.resolvePath != nil {
		if alt := q.resolvePath(ctx, job); alt != "" && alt != audioPath {
			if altFP, altErr := analyzer.OverviewFileFingerprint(alt); altErr == nil {
				audioPath, fp, err = alt, altFP, nil
			}
		}
	}
	if err != nil {
		log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=failed reason=fingerprint error=%v",
			job.id, job.logProvider(), job.logStep(), err)
		return false
	}
	dest := filepath.Join(q.dir, fp+".ov")
	if b, err := os.ReadFile(dest); err == nil {
		if _, _, perr := analyzer.ParseOverviewSidecar(b); perr == nil {
			log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=skip reason=cached",
				job.id, job.logProvider(), job.logStep())
			return false
		}
		_ = os.Remove(dest)
	}
	waitStart := time.Now()
	if waitEngineIdle(ctx, job.enqueuedAt) != nil {
		log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=cancelled reason=waiting-idle elapsed=%s",
			job.id, job.logProvider(), job.logStep(), time.Since(waitStart).Round(time.Millisecond))
		return false
	}
	if b, err := os.ReadFile(dest); err == nil {
		if _, _, perr := analyzer.ParseOverviewSidecar(b); perr == nil {
			log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=skip reason=cached",
				job.id, job.logProvider(), job.logStep())
			return false
		}
		_ = os.Remove(dest)
	}
	if _, serr := os.Stat(audioPath); serr != nil && q.resolvePath != nil {
		if alt := q.resolvePath(ctx, job); alt != "" && alt != audioPath {
			if altFP, altErr := analyzer.OverviewFileFingerprint(alt); altErr == nil && altFP == fp {
				audioPath = alt
			}
		}
	}
	started := time.Now()
	dctx, cancel := context.WithTimeout(ctx, streamOverviewBudget)
	dctx, pause := context.WithCancelCause(dctx)
	cpu, watch, listFn := analyserCPU, streamOverviewWatch, engineAnalysers
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		// Re-list on every tick so late-starting or restarted Engine analysers pause the decode too.
		list := func() []int {
			pids := append([]int(nil), listFn()...)
			slices.Sort(pids)
			return pids
		}
		pids := list()
		for last := cpu(pids); sleepCtx(dctx, watch) == nil; {
			next := list()
			now := cpu(next)
			if len(next) > 0 && slices.Equal(next, pids) && now-last > analyserBusyTicks {
				pause(errEngineAnalysing)
				return
			}
			pids, last = next, now
		}
	}()
	defer func() {
		pause(nil)
		cancel()
		<-watchDone
	}()
	var ov *analyzer.OverviewPeaks
	if q.guard != nil {
		err = q.guard.Run(dctx, func(t *resourceguard.Throttle) error {
			var cerr error
			ov, cerr = analyzer.ComputeOverviewPeaks(dctx, audioPath, t)
			return cerr
		})
	} else {
		ov, err = analyzer.ComputeOverviewPeaks(dctx, audioPath, nil)
	}
	elapsed := time.Since(started).Round(time.Millisecond)
	if errors.Is(err, analyzer.ErrUnsupportedOverviewFormat) {
		log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=unsupported elapsed=%s",
			job.id, job.logProvider(), job.logStep(), elapsed)
		return false
	}
	if err != nil && errors.Is(context.Cause(dctx), errEngineAnalysing) {
		log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=paused elapsed=%s reason=engine-analysing",
			job.id, job.logProvider(), job.logStep(), elapsed)
		return true
	}
	if err != nil && ctx.Err() != nil {
		log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=cancelled reason=decoding elapsed=%s",
			job.id, job.logProvider(), job.logStep(), elapsed)
		return false
	}
	if err != nil {
		log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=failed elapsed=%s error=%v",
			job.id, job.logProvider(), job.logStep(), elapsed, err)
		return false
	}
	if _, err := analyzer.WriteOverviewSidecar(q.dir, fp, ov, streamOverviewMaxEntries); err != nil {
		log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=failed elapsed=%s error=%v",
			job.id, job.logProvider(), job.logStep(), elapsed, err)
		return false
	}
	replay := "skip(none)"
	if q.onReady != nil {
		replay = q.onReady(ctx, job, fp, ov)
	}
	log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s format=%s elapsed=%s trailer=%v replay=%s result=ready",
		job.id, job.logProvider(), job.logStep(), ov.Format, elapsed, ov.Trailer, replay)
	return false
}

// Engine's analysers come first. stream-sync, the process Engine downloads a streamed track from, runs at SCHED_IDLE
// on one Go thread: while the peaks decode held it, Engine's own analysis of the same WebDAV track waited for its
// download and took 75-90 s instead of 30 s, finishing within 2 s after the decode stopped (JP07 decks, 2026-11-28).
// So the decode starts once Engine's OfflineAnalyzer processes have been idle for streamOverviewQuiet after a load
// (streamOverviewGrace covers the start of Engine's download), and stops for a retry when they get busy again.
var (
	streamOverviewGrace        = 15 * time.Second
	streamOverviewQuiet        = 3 * time.Second
	streamOverviewWatch        = time.Second
	streamOverviewPoll         = time.Second
	streamOverviewSettingsPath = "/data/enginex/ui/settings.conf"
	streamOverviewReplaySock   = shadowRegridSockPath
	streamOverviewReplayWait   = 250 * time.Millisecond
	streamOverviewReplayTries  = 4
	engineAnalysers            = offlineAnalyserPIDs
	analyserCPU                = analyserTicks
	errEngineAnalysing         = errors.New("Engine is analysing")
)

// analyserBusyTicks: CPU ticks per second above which an analyser counts as working (5% of a core at 100 Hz).
const analyserBusyTicks = 5

func offlineAnalyserPIDs() []int {
	ents, _ := os.ReadDir("/proc")
	var pids []int
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if b, err := os.ReadFile("/proc/" + e.Name() + "/comm"); err == nil && strings.TrimSpace(string(b)) == "OfflineAnalyzer" {
			pids = append(pids, pid)
		}
	}
	return pids
}

func sortedAnalysers() []int {
	pids := append([]int(nil), engineAnalysers()...)
	slices.Sort(pids)
	return pids
}

// analyserTicks is the CPU time (utime + stime, in clock ticks) the processes used so far.
func analyserTicks(pids []int) (n int64) {
	for _, pid := range pids {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		if f := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:])); len(f) > 12 {
			u, _ := strconv.ParseInt(f[11], 10, 64)
			k, _ := strconv.ParseInt(f[12], 10, 64)
			n += u + k
		}
	}
	return n
}

// waitEngineIdle returns once Engine's analysers (none off the deck) have been idle for streamOverviewQuiet.
// Analysers are listed again on every poll so a late-starting or restarted analyser counts too.
func waitEngineIdle(ctx context.Context, enqueuedAt time.Time) error {
	if len(sortedAnalysers()) == 0 {
		return ctx.Err()
	}
	grace := streamOverviewGrace
	if !enqueuedAt.IsZero() && grace > 0 {
		grace -= time.Since(enqueuedAt)
	}
	if grace > 0 {
		if err := sleepCtx(ctx, grace); err != nil {
			return err
		}
	}
	poll := streamOverviewPoll
	if poll <= 0 {
		poll = time.Second
	}
	for quiet := time.Duration(0); quiet < streamOverviewQuiet; {
		pids := sortedAnalysers()
		before := analyserCPU(pids)
		if err := sleepCtx(ctx, poll); err != nil {
			return err
		}
		if now := sortedAnalysers(); !slices.Equal(now, pids) || analyserCPU(now)-before > analyserBusyTicks {
			quiet = 0
		} else {
			quiet += poll
		}
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

var streamOverviewAudioExts = []string{".flac", ".mp3", ".wav", ".aif", ".aiff", ".aifc", ".ogg"}

func isHex40Lower(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < 40; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isEngineStreamDownload(p, dataRoot string) bool {
	if p == "" || dataRoot == "" {
		return false
	}
	dlDir := filepath.Clean(filepath.Join(dataRoot, "downloads", "TIDAL"))
	if rp, err := filepath.EvalSymlinks(dlDir); err == nil {
		dlDir = rp
	}
	cp := filepath.Clean(p)
	if rp, err := filepath.EvalSymlinks(cp); err == nil {
		cp = rp
	}
	prefix := dlDir + string(filepath.Separator)
	if !strings.HasPrefix(cp, prefix) {
		return false
	}
	leaf := cp[len(prefix):]
	if strings.ContainsRune(leaf, filepath.Separator) {
		return false
	}
	ext := strings.ToLower(filepath.Ext(leaf))
	base := strings.TrimSuffix(leaf, filepath.Ext(leaf))
	return isHex40Lower(base) && slices.Contains(streamOverviewAudioExts, ext)
}

func resolveStreamDownloadRel(mdb, rel, dataRoot string) string {
	if rel == "" || dataRoot == "" {
		return ""
	}
	libDir := filepath.Dir(filepath.Dir(mdb))
	cand := rel
	if !filepath.IsAbs(cand) {
		cand = filepath.Join(libDir, filepath.FromSlash(rel))
	}
	cand = filepath.Clean(cand)
	if isEngineStreamDownload(cand, dataRoot) {
		if st, err := os.Stat(cand); err == nil && st.Mode().IsRegular() {
			return cand
		}
	}
	// Engine 5.3.0 can store "../../../data/downloads/TIDAL/<40hex>" without extension in drive m.db.
	base := filepath.Base(cand)
	if filepath.Ext(base) == "" && isHex40Lower(base) {
		dlDir := filepath.Join(dataRoot, "downloads", "TIDAL")
		for _, ext := range streamOverviewAudioExts {
			try := filepath.Join(dlDir, base+ext)
			if st, err := os.Stat(try); err == nil && st.Mode().IsRegular() && isEngineStreamDownload(try, dataRoot) {
				return try
			}
		}
	}
	return ""
}

func streamOverviewRGBMode() bool {
	b, err := os.ReadFile(streamOverviewSettingsPath)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "waveform=rgb" {
			return true
		}
	}
	return false
}

type streamOverviewReplayRow struct {
	trackID   int64
	dlPath    string
	bpm       float64
	trackData []byte
	beatData  []byte
	overview  []byte
	lastEdit  int64
	fromSTM   bool
}

func queryStreamOverviewReplayRow(ctx context.Context, mdb, dataRoot, uri, hash40, fallbackDL, wantFP string, fromSTM bool) (streamOverviewReplayRow, bool) {
	if _, err := os.Stat(mdb); err != nil {
		return streamOverviewReplayRow{}, false
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: mdb}).String()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(500)")
	if err != nil {
		return streamOverviewReplayRow{}, false
	}
	defer db.Close()

	var rows *sql.Rows
	if uri != "" {
		rows, err = db.QueryContext(ctx, `SELECT t.id, COALESCE(t.path,''), COALESCE(t.bpmAnalyzed,0), COALESCE(t.lastEditTime,0),
			p.trackData, p.beatData, p.overviewWaveFormData
			FROM Track t JOIN PerformanceData p ON p.trackId = t.id
			WHERE t.uri = ? AND length(p.trackData) > 4 AND length(p.beatData) > 4 AND length(p.overviewWaveFormData) > 4
			ORDER BY COALESCE(t.lastEditTime,0) DESC, t.id DESC LIMIT 8`, uri)
	} else if hash40 != "" {
		rows, err = db.QueryContext(ctx, `SELECT t.id, COALESCE(t.path,''), COALESCE(t.bpmAnalyzed,0), COALESCE(t.lastEditTime,0),
			p.trackData, p.beatData, p.overviewWaveFormData
			FROM Track t JOIN PerformanceData p ON p.trackId = t.id
			WHERE t.path LIKE ? AND length(p.trackData) > 4 AND length(p.beatData) > 4 AND length(p.overviewWaveFormData) > 4
			ORDER BY COALESCE(t.lastEditTime,0) DESC, t.id DESC LIMIT 8`, "%/"+hash40+"%")
	} else {
		return streamOverviewReplayRow{}, false
	}
	if err != nil {
		return streamOverviewReplayRow{}, false
	}
	defer rows.Close()

	for rows.Next() {
		var r streamOverviewReplayRow
		var rel string
		if err := rows.Scan(&r.trackID, &rel, &r.bpm, &r.lastEdit, &r.trackData, &r.beatData, &r.overview); err != nil {
			continue
		}
		if r.trackID <= 0 {
			continue
		}
		dl := resolveStreamDownloadRel(mdb, rel, dataRoot)
		if dl == "" && rel == "" && fallbackDL != "" && isEngineStreamDownload(fallbackDL, dataRoot) {
			dl = fallbackDL
		}
		if dl == "" {
			continue
		}
		gotFP, ferr := analyzer.OverviewFileFingerprint(dl)
		if ferr != nil || gotFP != wantFP {
			continue
		}
		r.dlPath = dl
		r.fromSTM = fromSTM
		return r, true
	}
	return streamOverviewReplayRow{}, false
}

func findStreamOverviewReplayRow(ctx context.Context, dataRoot, mediaRoot, uri, audioPath, fallbackDL, wantFP string) (streamOverviewReplayRow, bool) {
	var hash40 string
	if isEngineStreamDownload(audioPath, dataRoot) {
		hash40 = strings.TrimSuffix(filepath.Base(audioPath), filepath.Ext(audioPath))
		if fallbackDL == "" {
			fallbackDL = audioPath
		}
	}
	type candDB struct {
		path    string
		fromSTM bool
	}
	cands := []candDB{
		{path: filepath.Join(dataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2/stm.db"), fromSTM: true},
	}
	for _, mdb := range streamedRowLibraries(dataRoot, mediaRoot) {
		cands = append(cands, candDB{path: mdb, fromSTM: false})
	}
	var best streamOverviewReplayRow
	have := false
	for _, c := range cands {
		row, ok := queryStreamOverviewReplayRow(ctx, c.path, dataRoot, uri, hash40, fallbackDL, wantFP, c.fromSTM)
		if !ok {
			continue
		}
		if !have || row.lastEdit > best.lastEdit || (row.lastEdit == best.lastEdit && best.fromSTM && !row.fromSTM) {
			best, have = row, true
		}
	}
	return best, have
}

func writeStreamOverviewFileAtomic(dir, name string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, name+".tmp-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil {
		_ = os.Remove(tmpPath)
		return "", werr
	}
	if cerr != nil {
		_ = os.Remove(tmpPath)
		return "", cerr
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	dest := filepath.Join(dir, name)
	if err := os.Rename(tmpPath, dest); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return dest, nil
}

// triggerStreamOverviewReplay stages an EXPF v1 replay payload (Engine's exact BPM, trackData,
// and beatData combined with our peak overview) and notifies Engine's 5.3.0 AnalysisQueue socket
// so a currently loaded deck updates its overview in place without reloading or writing any DB.
func (s *Server) triggerStreamOverviewReplay(ctx context.Context, job streamOverviewJob, fp string, ov *analyzer.OverviewPeaks) string {
	if s == nil || s.shadow == nil || ov == nil || len(fp) != 64 {
		return "skip(disabled)"
	}
	if streamOverviewRGBMode() {
		return "skip(rgb)"
	}
	sock := s.shadow.regridSockPath
	if sock == "" {
		sock = streamOverviewReplaySock
	}
	if sock == "" {
		return "skip(no-sock)"
	}
	if _, err := os.Stat(sock); err != nil {
		return "skip(no-sock)"
	}
	uri := job.uri
	if uri == "" && job.id > 0 {
		uri = fmt.Sprintf("streaming://TIDAL/Track/%d", job.id)
	}
	dataRoot, mediaRoot := s.shadow.dataRoot, s.shadow.mediaRoot
	var row streamOverviewReplayRow
	found := false
	tries := streamOverviewReplayTries
	if tries < 1 {
		tries = 1
	}
	for try := 0; try < tries; try++ {
		lctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		fallbackDL := ""
		if uri != "" {
			fallbackDL = s.shadow.streamingDownload(lctx, uri).path
		}
		row, found = findStreamOverviewReplayRow(lctx, dataRoot, mediaRoot, uri, job.path, fallbackDL, fp)
		cancel()
		if found || try+1 >= tries {
			break
		}
		if sleepCtx(ctx, streamOverviewReplayWait) != nil {
			return "skip(cancelled)"
		}
	}
	if !found {
		return "skip(no-row)"
	}
	if bytes.Equal(row.overview, ov.Compressed) {
		return "current"
	}
	expf, err := perfFromBlobs(row.bpm, row.trackData, row.beatData, ov.Compressed)
	if err != nil || !validPerf(expf) {
		return "skip(encode)"
	}
	dir := streamOverviewDir
	s.streamOvMu.Lock()
	if s.streamOv != nil && s.streamOv.dir != "" {
		dir = s.streamOv.dir
	}
	s.streamOvMu.Unlock()

	replayPath, err := writeStreamOverviewFileAtomic(dir, fp+".replay", expf)
	if err != nil {
		return "skip(write)"
	}
	armPath, err := writeStreamOverviewFileAtomic(dir, fp+".replay.arm", []byte(fp))
	if err != nil {
		_ = os.Remove(replayPath)
		return "skip(write)"
	}
	if !sendShadowRegrid(sock, row.trackID, row.dlPath) {
		_ = os.Remove(armPath)
		_ = os.Remove(replayPath)
		return "skip(send)"
	}
	return "sent"
}

func (s *Server) resolveStreamOverviewPath(ctx context.Context, job streamOverviewJob) string {
	if s == nil || s.shadow == nil {
		return ""
	}
	uri := job.uri
	if uri == "" && job.id > 0 {
		uri = fmt.Sprintf("streaming://TIDAL/Track/%d", job.id)
	}
	if uri == "" {
		return ""
	}
	lctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	st := s.shadow.streamingDownload(lctx, uri)
	if st.path != "" && isEngineStreamDownload(st.path, s.shadow.dataRoot) {
		return st.path
	}
	return ""
}

func (s *Server) enqueueStreamOverview(id int64, provider, audioPath string) {
	s.enqueueStreamOverviewStep(id, provider, audioPath, "", "enqueue")
}

func (s *Server) enqueueStreamOverviewStep(id int64, provider, audioPath, uri, step string) {
	if s == nil {
		return
	}
	job := streamOverviewJob{id: id, provider: provider, path: audioPath, uri: uri, step: step}
	if provider == rekordboxScope || provider == localProvider {
		log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=skip reason=excluded-provider",
			job.id, job.logProvider(), job.logStep())
		return
	}
	if audioPath == "" {
		log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=skip reason=empty-path",
			job.id, job.logProvider(), job.logStep())
		return
	}
	s.streamOvMu.Lock()
	select {
	case <-s.closed:
		s.streamOvMu.Unlock()
		log.Printf("stream-sync: stream-overview track=%d provider=%s step=%s result=skip reason=closed",
			job.id, job.logProvider(), job.logStep())
		return
	default:
	}
	if s.streamOv == nil {
		var guard *resourceguard.Guard
		if s.jobs != nil {
			guard = s.jobs.p.Guard
		}
		q := newStreamOverviewQueue(guard, streamOverviewDir, &s.streamOvWG)
		q.onReady = s.triggerStreamOverviewReplay
		q.resolvePath = s.resolveStreamOverviewPath
		s.streamOv = q
	}
	q := s.streamOv
	s.streamOvMu.Unlock()
	q.enqueue(job)
}

// enqueueStreamOverviewDeck catches streamed tracks loaded onto a deck without
// going through /playbackinfopostpaywall or /v1/stream (e.g. cached downloads
// in /data/downloads/TIDAL after a restart or from History/Collection).
// Called only from decksPost's !reused deck-change branch (zero steady-state cost).
func (s *Server) enqueueStreamOverviewDeck(d deckState) {
	if s == nil || s.shadow == nil || d.Path == "" || d.rbxAnalysis != "" {
		return
	}
	if strings.HasSuffix(strings.ToLower(d.Path), ".temp") {
		return
	}
	if d.streamURI != "" {
		var id int64
		provider := "streaming"
		if s.tidal != nil {
			if tid, prov, isLocal, ok := s.tidal.streamedMeta(d.streamURI); ok {
				if isLocal || prov == rekordboxScope || prov == localProvider {
					return
				}
				id, provider = tid, prov
				s.enqueueStreamOverviewStep(id, provider, d.Path, d.streamURI, "deck")
				return
			}
		}
		if !isEngineStreamDownload(d.Path, s.shadow.dataRoot) {
			return
		}
		if rest, ok := strings.CutPrefix(d.streamURI, "streaming://"); ok {
			if parsed, err := strconv.ParseInt(path.Base(rest), 10, 64); err == nil && parsed > 0 {
				id = parsed
			}
		}
		s.enqueueStreamOverviewStep(id, provider, d.Path, d.streamURI, "deck")
		return
	}
	if isEngineStreamDownload(d.Path, s.shadow.dataRoot) {
		s.enqueueStreamOverviewStep(0, "streaming", d.Path, "", "deck")
	}
}

func (s *Server) stopStreamOverview() {
	s.streamOvMu.Lock()
	q := s.streamOv
	s.streamOvMu.Unlock()
	if q != nil {
		q.close()
	}
	s.streamOvWG.Wait()
}
