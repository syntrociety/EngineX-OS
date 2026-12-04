package providers

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

const defaultMaxCache = 5000

type NASConfig struct {
	Protocol string `json:"protocol"` // "webdav", "subsonic", "plex", "smb"
	URL      string `json:"url"`      // e.g. "https://nas.example.com/music" or "http://192.168.1.10:4533"
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	Token    string `json:"token,omitempty"` // Plex X-Plex-Token or Bearer token
	Enabled  bool   `json:"enabled"`
}

type SelfHostedProvider struct {
	cfg              NASConfig
	client           *http.Client
	mu               sync.RWMutex
	webdavCache      map[string]Track           // href/ID -> Track
	webdavKeys       []string                   // FIFO eviction queue
	webdavDurCache   map[string]webdavCachedDur // href/ID -> header-probed duration
	webdavDurKeys    []string                   // FIFO eviction queue
	plexPartMap      map[string]string          // ratingKey -> Part.key or Part.key -> Part.key
	plexPartKeys     []string                   // FIFO eviction queue
	maxCache         int                        // max entries for webdavCache and plexPartMap (<=0 uses defaultMaxCache)
	maxDownloadBytes int64                      // max bytes for DownloadTrack (<=0: no limit, the default)
}

// ErrNotWebDAV reports that an HTTP server returned HTML or non-DAV markup instead of a WebDAV multistatus response.
var ErrNotWebDAV = errors.New("webdav: address is not a WebDAV server")

// ErrDownloadTooLarge reports that a remote track exceeds the bounded download size limit.
var ErrDownloadTooLarge = errors.New("download exceeds maximum allowed size")

// NewSelfHostedProvider is a provider for the NAS cfg names. Every request it makes
// carries the NAS's credentials (Subsonic's in the query, Plex's token header, WebDAV's
// Authorization), so its client follows redirects only within the origin of the
// request (LockRedirects) and sends no Referer: no credential reaches an origin the DJ
// did not configure (#335).
func NewSelfHostedProvider(cfg NASConfig, c *http.Client) *SelfHostedProvider {
	return &SelfHostedProvider{
		cfg:            cfg,
		client:         LockRedirects(c),
		webdavCache:    make(map[string]Track),
		webdavDurCache: make(map[string]webdavCachedDur),
		plexPartMap:    make(map[string]string),
		maxCache:       defaultMaxCache,
	}
}

// RedactURLError strips query parameters, fragments, and userinfo from any *url.Error URL in err.
func RedactURLError(err error) error {
	return redactURLError(err)
}

func (p *SelfHostedProvider) Config() NASConfig {
	return p.cfg
}

func (p *SelfHostedProvider) httpClient() *http.Client {
	if p != nil && p.client != nil {
		return p.client
	}
	return LockRedirects(nil)
}

func (p *SelfHostedProvider) Playlists(ctx context.Context) ([]Playlist, error) {
	switch strings.ToLower(p.cfg.Protocol) {
	case "subsonic":
		return p.subsonicPlaylists(ctx)
	case "webdav":
		return p.webdavPlaylists(ctx)
	case "plex":
		return p.plexPlaylists(ctx)
	case "smb":
		return p.smbPlaylists(ctx)
	default:
		return nil, fmt.Errorf("selfhosted: unsupported protocol %q", p.cfg.Protocol)
	}
}

func (p *SelfHostedProvider) PlaylistTracks(ctx context.Context, playlistID string) ([]Track, error) {
	switch strings.ToLower(p.cfg.Protocol) {
	case "subsonic":
		return p.subsonicPlaylistTracks(ctx, playlistID)
	case "webdav":
		return p.webdavPlaylistTracks(ctx, playlistID)
	case "plex":
		return p.plexPlaylistTracks(ctx, playlistID)
	case "smb":
		return p.smbPlaylistTracks(ctx, playlistID)
	default:
		return nil, fmt.Errorf("selfhosted: unsupported protocol %q", p.cfg.Protocol)
	}
}

// Tracks implements the Provider interface.
func (p *SelfHostedProvider) Tracks(ctx context.Context, playlistID string) ([]Track, error) {
	return p.PlaylistTracks(ctx, playlistID)
}

func (p *SelfHostedProvider) Search(ctx context.Context, query string) ([]Track, error) {
	switch strings.ToLower(p.cfg.Protocol) {
	case "subsonic":
		return p.subsonicSearch(ctx, query)
	case "webdav":
		return p.webdavSearch(ctx, query)
	case "plex":
		return p.plexSearch(ctx, query)
	case "smb":
		return p.smbSearch(ctx, query)
	default:
		return nil, fmt.Errorf("selfhosted: unsupported protocol %q", p.cfg.Protocol)
	}
}

// SetMaxDownloadBytes sets a per-track size limit for this provider's downloads
// (<=0 removes it). A provider has none unless this is called.
func (p *SelfHostedProvider) SetMaxDownloadBytes(limit int64) {
	if limit < 0 {
		limit = 0
	}
	p.mu.Lock()
	p.maxDownloadBytes = limit
	p.mu.Unlock()
}

func (p *SelfHostedProvider) maxDownloadLimit() int64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.maxDownloadBytes
}

// DownloadTrack downloads trackID into destDir. The DJ's own servers have no size
// limit: a long recorded set or a high-resolution file is an ordinary track. Only a
// caller that serves another unit (the Link route) passes one, through
// DownloadTrackLimited.
func (p *SelfHostedProvider) DownloadTrack(ctx context.Context, trackID, destDir string) (string, error) {
	return p.DownloadTrackLimited(ctx, trackID, destDir, 0)
}

// DownloadTrackLimited is DownloadTrack with a size limit: a track larger than
// maxBytes is refused with ErrDownloadTooLarge and leaves no file behind. maxBytes
// <=0 uses the limit set with SetMaxDownloadBytes, which is none by default.
func (p *SelfHostedProvider) DownloadTrackLimited(ctx context.Context, trackID, destDir string, maxBytes int64) (string, error) {
	if maxBytes <= 0 {
		maxBytes = p.maxDownloadLimit()
	}
	switch strings.ToLower(p.cfg.Protocol) {
	case "subsonic":
		return p.subsonicDownloadTrack(ctx, trackID, destDir, maxBytes)
	case "webdav":
		return p.webdavDownloadTrack(ctx, trackID, destDir, maxBytes)
	case "plex":
		return p.plexDownloadTrack(ctx, trackID, destDir, maxBytes)
	case "smb":
		return p.smbDownloadTrack(ctx, trackID, destDir, maxBytes)
	default:
		return "", fmt.Errorf("selfhosted: unsupported protocol %q", p.cfg.Protocol)
	}
}

// ----------------------------------------------------------------------------
// Subsonic / Navidrome (OpenSubsonic REST API)
// ----------------------------------------------------------------------------

// StripURLAuth is raw without credentials, as it is saved: no userinfo and no Plex
// token, and for a Subsonic track's URL no u, t, s, p or apiKey. Other URLs come back
// unchanged; one that does not parse is dropped. AuthorizeURL adds the NAS's
// credentials back at use.
func StripURLAuth(raw string, subsonic bool) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	q, changed := u.Query(), u.User != nil
	for k := range q {
		auth := subsonic && (k == "u" || k == "t" || k == "s" || k == "p" || k == "apiKey")
		if auth || strings.EqualFold(k, "X-Plex-Token") {
			q.Del(k)
			changed = true
		}
	}
	if !changed {
		return raw
	}
	u.User, u.RawQuery = nil, q.Encode()
	return u.String()
}

// AuthorizeURL is raw with this NAS's credentials when it is a URL of the configured
// server's exact origin (OnOrigin: scheme, host and effective port): Subsonic auth
// parameters, or the Plex token. A URL of this NAS's host on another scheme or port
// comes back without any of them, even ones it carried, and any other URL comes back
// unchanged: no credential goes to an origin the DJ did not configure, not from
// http://host to https://host on the same port, nor between ports 80 and 443 (#335).
func (p *SelfHostedProvider) AuthorizeURL(raw string) string {
	u, err := url.Parse(raw)
	base, berr := url.Parse(strings.TrimSpace(p.cfg.URL))
	if raw == "" || err != nil || berr != nil || u.Hostname() == "" || !strings.EqualFold(u.Hostname(), base.Hostname()) {
		return raw
	}
	if !sameOrigin(u, base) {
		return StripURLAuth(raw, p.cfg.Protocol == "subsonic")
	}
	q := u.Query()
	switch p.cfg.Protocol {
	case "subsonic":
		for k, v := range p.subsonicAuthParams() {
			q[k] = v
		}
	case "plex":
		tok := p.plexToken()
		if tok == "" {
			return raw
		}
		q.Set("X-Plex-Token", tok)
	default:
		return raw
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// OnOrigin reports whether raw is a URL of the configured server's exact origin:
// the same scheme, host and effective port.
func (p *SelfHostedProvider) OnOrigin(raw string) bool {
	u, err := url.Parse(raw)
	base, berr := url.Parse(strings.TrimSpace(p.cfg.URL))
	return raw != "" && err == nil && berr == nil && sameOrigin(u, base)
}

// SameOrigin reports whether URLs a and b are on one origin (sameOrigin): where a
// credential saved for one of them may also go.
func SameOrigin(a, b string) bool {
	ua, err := url.Parse(strings.TrimSpace(a))
	ub, berr := url.Parse(strings.TrimSpace(b))
	return err == nil && berr == nil && sameOrigin(ua, ub)
}

// sameOrigin reports whether u is on base's origin: the same scheme and host, and
// the same port once a missing one is read as the scheme's own (80 for http, 443
// for https). A URL without a scheme or host is on no origin.
func sameOrigin(u, base *url.URL) bool {
	if u.Scheme == "" || u.Hostname() == "" || effectivePort(u) == "" {
		return false
	}
	return strings.EqualFold(u.Scheme, base.Scheme) && strings.EqualFold(u.Hostname(), base.Hostname()) && effectivePort(u) == effectivePort(base)
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	}
	return ""
}

func (p *SelfHostedProvider) subsonicAuthParams() url.Values {
	q := make(url.Values)
	q.Set("v", "1.16.1")
	q.Set("c", "EngineX")
	q.Set("f", "json")
	if p.cfg.Username != "" {
		q.Set("u", p.cfg.Username)
	}
	if p.cfg.Password != "" {
		var b [8]byte
		_, _ = rand.Read(b[:])
		salt := hex.EncodeToString(b[:])
		hash := md5.Sum([]byte(p.cfg.Password + salt))
		q.Set("s", salt)
		q.Set("t", hex.EncodeToString(hash[:]))
	} else if p.cfg.Token != "" {
		q.Set("p", p.cfg.Token)
		if p.cfg.Username == "" {
			q.Set("u", "token")
		}
	}
	return q
}

type subsonicResponse struct {
	SubsonicResponse struct {
		Status    string         `json:"status"`
		Version   string         `json:"version"`
		Error     *subsonicError `json:"error,omitempty"`
		Playlists *struct {
			Playlist []subsonicPlaylist `json:"playlist"`
		} `json:"playlists,omitempty"`
		Playlist *struct {
			ID        string         `json:"id"`
			Name      string         `json:"name"`
			SongCount int            `json:"songCount"`
			Entry     []subsonicSong `json:"entry"`
		} `json:"playlist,omitempty"`
		SearchResult3 *struct {
			Song []subsonicSong `json:"song"`
		} `json:"searchResult3,omitempty"`
	} `json:"subsonic-response"`
}

type subsonicError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type subsonicPlaylist struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Title     string `json:"title"`
	SongCount int    `json:"songCount"`
}

type subsonicSong struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	Artist      string  `json:"artist"`
	Album       string  `json:"album"`
	Duration    float64 `json:"duration"` // in seconds
	BPM         float64 `json:"bpm"`
	CoverArt    string  `json:"coverArt"`
	ContentType string  `json:"contentType"`
	Suffix      string  `json:"suffix"`
	Path        string  `json:"path"`
}

func validateBaseURL(proto, raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("%s: empty URL", proto)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: invalid URL: %w", proto, redactURLError(err))
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%s: invalid URL scheme %q", proto, u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("%s: missing URL host", proto)
	}
	return u, nil
}

// sanitizeRawURLs scrubs embedded http(s)/smb URLs (stripping userinfo, queries, fragments)
// from arbitrary error text so transport/parse errors never expose credentials or signed tokens.
func sanitizeRawURLs(s string) string {
	var b strings.Builder
	i := 0
	for i < len(s) {
		idx := -1
		for _, scheme := range []string{"https://", "http://", "smb://"} {
			if j := strings.Index(s[i:], scheme); j >= 0 && (idx < 0 || j < idx) {
				idx = j
			}
		}
		if idx < 0 {
			b.WriteString(s[i:])
			break
		}
		b.WriteString(s[i : i+idx])
		rest := s[i+idx:]
		end := -1
		if i+idx > 0 && (s[i+idx-1] == '"' || s[i+idx-1] == '\'') {
			q := s[i+idx-1]
			if k := strings.IndexByte(rest, q); k >= 0 {
				end = k
			}
		}
		if end < 0 {
			end = strings.IndexAny(rest, " \t\r\n\"'<>[]()")
		}
		if end < 0 {
			end = len(rest)
		}
		raw := rest[:end]
		if parsed, err := url.Parse(raw); err == nil && parsed.Host != "" && parsed.Opaque == "" && !strings.ContainsAny(raw, " \t\r\n") {
			b.WriteString((&url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: parsed.Path}).String())
		} else {
			b.WriteString("<redacted>")
		}
		i += idx + end
	}
	return b.String()
}

type redactedWrapErr struct {
	msg   string
	inner error
}

func (e *redactedWrapErr) Error() string { return e.msg }
func (e *redactedWrapErr) Unwrap() error { return e.inner }

// redactURLError strips query parameters, fragments, and userinfo from any
// *url.Error URL and nested error text so transport errors never leak credentials.
func redactURLError(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	for cur := err; errors.As(cur, &ue); cur = ue.Err {
		if ue.URL != "" {
			if parsed, perr := url.Parse(ue.URL); perr == nil && !strings.ContainsAny(ue.URL, " \t\r\n") {
				ue.URL = (&url.URL{
					Scheme: parsed.Scheme,
					Host:   parsed.Host,
					Path:   parsed.Path,
				}).String()
			} else {
				ue.URL = "<redacted>"
			}
		}
		if ue.Err != nil {
			ue.Err = redactNestedErr(ue.Err)
		}
	}
	if raw := err.Error(); strings.Contains(raw, "://") || strings.Contains(raw, "@") || strings.Contains(raw, "?") || strings.Contains(raw, "Location header") {
		if ue == nil {
			if cleaned := redactNestedErr(err); cleaned != nil {
				return cleaned
			}
		}
		clean := sanitizeRawURLs(raw)
		if clean != raw {
			return &redactedWrapErr{msg: clean, inner: err}
		}
	}
	return err
}

func redactNestedErr(err error) error {
	if err == nil {
		return nil
	}
	var nestedUE *url.Error
	if errors.As(err, &nestedUE) {
		return redactURLError(err)
	}
	raw := err.Error()
	if strings.Contains(raw, "Location header") {
		return errors.New("invalid redirect location")
	}
	var escErr url.EscapeError
	var hostErr url.InvalidHostError
	if errors.As(err, &escErr) || errors.As(err, &hostErr) {
		return errors.New("invalid URL")
	}
	if strings.Contains(raw, "parse \"") || strings.Contains(raw, "://") || strings.Contains(raw, "@") || strings.Contains(raw, "?") {
		clean := sanitizeRawURLs(raw)
		if strings.Contains(raw, "parse \"") || clean == raw {
			return errors.New("invalid URL")
		}
		return &redactedWrapErr{msg: clean, inner: err}
	}
	return err
}

func (p *SelfHostedProvider) subsonicGet(ctx context.Context, action string, extra url.Values, out *subsonicResponse) error {
	if _, err := validateBaseURL("subsonic", p.cfg.URL); err != nil {
		return err
	}
	params := p.subsonicAuthParams()
	for k, vals := range extra {
		for _, v := range vals {
			params.Add(k, v)
		}
	}
	u := strings.TrimRight(p.cfg.URL, "/") + "/rest/" + action + ".view?" + params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return redactURLError(err)
	}
	resp, err := p.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("subsonic: %w", redactURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("subsonic: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("subsonic: invalid JSON: %w", err)
	}
	if out.SubsonicResponse.Status == "failed" {
		if out.SubsonicResponse.Error != nil {
			return fmt.Errorf("subsonic error: %s (code %d)", out.SubsonicResponse.Error.Message, out.SubsonicResponse.Error.Code)
		}
		return errors.New("subsonic error: unknown failure")
	}
	return nil
}

func (p *SelfHostedProvider) subsonicEntryToTrack(e subsonicSong) Track {
	var coverURL string
	if e.CoverArt != "" {
		if strings.HasPrefix(e.CoverArt, "http://") || strings.HasPrefix(e.CoverArt, "https://") {
			coverURL = e.CoverArt
		} else {
			artParams := p.subsonicAuthParams()
			artParams.Set("id", e.CoverArt)
			coverURL = strings.TrimRight(p.cfg.URL, "/") + "/rest/getCoverArt.view?" + artParams.Encode()
		}
	}
	return Track{
		ID:         e.ID,
		Title:      e.Title,
		Artist:     e.Artist,
		Album:      e.Album,
		DurationMS: int64(e.Duration * 1000),
		BPM:        e.BPM,
		CoverURL:   coverURL,
		Provider:   "subsonic",
	}
}

func (p *SelfHostedProvider) subsonicPlaylists(ctx context.Context) ([]Playlist, error) {
	var resp subsonicResponse
	if err := p.subsonicGet(ctx, "getPlaylists", nil, &resp); err != nil {
		return nil, err
	}
	var out []Playlist
	if resp.SubsonicResponse.Playlists != nil {
		for _, pl := range resp.SubsonicResponse.Playlists.Playlist {
			name := pl.Name
			if name == "" {
				name = pl.Title
			}
			out = append(out, Playlist{
				ID:    pl.ID,
				Title: name,
				Count: pl.SongCount,
			})
		}
	}
	return out, nil
}

func (p *SelfHostedProvider) subsonicPlaylistTracks(ctx context.Context, playlistID string) ([]Track, error) {
	extra := make(url.Values)
	extra.Set("id", playlistID)
	var resp subsonicResponse
	if err := p.subsonicGet(ctx, "getPlaylist", extra, &resp); err != nil {
		return nil, err
	}
	var out []Track
	if resp.SubsonicResponse.Playlist != nil {
		for _, s := range resp.SubsonicResponse.Playlist.Entry {
			out = append(out, p.subsonicEntryToTrack(s))
		}
	}
	return out, nil
}

func (p *SelfHostedProvider) subsonicSearch(ctx context.Context, query string) ([]Track, error) {
	extra := make(url.Values)
	extra.Set("query", query)
	extra.Set("songCount", "50")
	var resp subsonicResponse
	if err := p.subsonicGet(ctx, "search3", extra, &resp); err != nil {
		return nil, err
	}
	var out []Track
	if resp.SubsonicResponse.SearchResult3 != nil {
		for _, s := range resp.SubsonicResponse.SearchResult3.Song {
			out = append(out, p.subsonicEntryToTrack(s))
		}
	}
	return out, nil
}

func checkSubsonicMediaError(resp *http.Response) error {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = ct[:semi]
	}
	ct = strings.TrimSpace(ct)
	isJSON := ct == "application/json" || ct == "text/json" || strings.HasSuffix(ct, "+json")
	isXML := ct == "application/xml" || ct == "text/xml" || strings.HasSuffix(ct, "+xml")
	if !isJSON && !isXML {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if isJSON {
		var sr subsonicResponse
		if json.Unmarshal(body, &sr) == nil && sr.SubsonicResponse.Error != nil {
			return fmt.Errorf("subsonic error: %s (code %d)", sr.SubsonicResponse.Error.Message, sr.SubsonicResponse.Error.Code)
		}
	}
	if isXML {
		var xr struct {
			Status string `xml:"status,attr"`
			Error  *struct {
				Code    int    `xml:"code,attr"`
				Message string `xml:"message,attr"`
			} `xml:"error"`
		}
		if xml.Unmarshal(body, &xr) == nil && xr.Error != nil {
			return fmt.Errorf("subsonic error: %s (code %d)", xr.Error.Message, xr.Error.Code)
		}
	}
	return fmt.Errorf("subsonic: unexpected %s response instead of audio", ct)
}

func (p *SelfHostedProvider) subsonicDownloadTrack(ctx context.Context, trackID, destDir string, maxBytes int64) (string, error) {
	baseU, err := validateBaseURL("subsonic", p.cfg.URL)
	if err != nil {
		return "", err
	}
	// First try /rest/download.view?id=<id>
	params := p.subsonicAuthParams()
	params.Set("id", trackID)
	downloadURL := strings.TrimRight(p.cfg.URL, "/") + "/rest/download.view?" + params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", redactURLError(err)
	}
	resp, err := p.httpClient().Do(req)
	var dlErr error
	if err == nil && resp != nil && resp.StatusCode == http.StatusOK {
		dlErr = checkSubsonicMediaError(resp)
	}
	if err != nil || resp == nil || resp.StatusCode != http.StatusOK || dlErr != nil {
		if resp != nil {
			resp.Body.Close()
		}
		// Fallback to /rest/stream.view?id=<id>&format=raw
		streamParams := p.subsonicAuthParams()
		streamParams.Set("id", trackID)
		streamParams.Set("format", "raw")
		streamURL := strings.TrimRight(p.cfg.URL, "/") + "/rest/stream.view?" + streamParams.Encode()
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
		if err != nil {
			return "", redactURLError(err)
		}
		resp, err = p.httpClient().Do(req)
		if err != nil {
			return "", fmt.Errorf("subsonic: stream failed: %w", redactURLError(err))
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return "", fmt.Errorf("subsonic: stream HTTP %d", resp.StatusCode)
		}
		if err := checkSubsonicMediaError(resp); err != nil {
			resp.Body.Close()
			return "", err
		}
	}
	defer resp.Body.Close()
	if maxBytes > 0 && resp.ContentLength > maxBytes {
		return "", ErrDownloadTooLarge
	}

	ext := parseExtFromHeader(resp.Header.Get("Content-Disposition"))
	if ext == "" {
		ext = extFromContentType(resp.Header.Get("Content-Type"))
	}
	if ext == "" {
		ext = ".mp3"
	}

	// The same flat hashed name as WebDAV, Plex and SMB: the cache budget evicts only those,
	// and two IDs or two servers never share a file.
	filename := nasCacheFilename(baseU, strings.TrimRight(baseU.Path, "/")+"\x00subsonic\x00"+trackID, ext)
	return saveStreamToFileLimited(destDir, filename, resp.Body, maxBytes)
}

// ----------------------------------------------------------------------------
// WebDAV
// ----------------------------------------------------------------------------

var webdavAudioExts = map[string]bool{
	".mp3":  true,
	".flac": true,
	".wav":  true,
	".aiff": true,
	".m4a":  true,
	".aac":  true,
	".ogg":  true,
}

type davMultistatus struct {
	XMLName   xml.Name      `xml:"multistatus"`
	Responses []davResponse `xml:"response"`
}

type davResponse struct {
	Href     string        `xml:"href"`
	Propstat []davPropstat `xml:"propstat"`
}

type davPropstat struct {
	Prop   davProp `xml:"prop"`
	Status string  `xml:"status"`
}

type davProp struct {
	DisplayName   string          `xml:"displayname"`
	ContentLength int64           `xml:"getcontentlength"`
	ResourceType  davResourceType `xml:"resourcetype"`
}

type davResourceType struct {
	Collection *struct{} `xml:"collection"`
}

func (p *SelfHostedProvider) setWebDAVAuth(req *http.Request) {
	if p.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.Token)
	} else if p.cfg.Username != "" {
		req.SetBasicAuth(p.cfg.Username, p.cfg.Password)
	}
}

// WebDAVProbeResult classifies a WebDAV endpoint probe during server save.
type WebDAVProbeResult int

const (
	WebDAVProbeUnreachable WebDAVProbeResult = iota
	WebDAVProbeOK
	WebDAVProbeWebPage
)

func (p *SelfHostedProvider) webdavPropfindResponse(ctx context.Context, targetURL string) (*http.Response, error) {
	targetU, err := validateBaseURL("webdav", targetURL)
	if err != nil {
		return nil, err
	}
	baseU, berr := validateBaseURL("webdav", p.cfg.URL)
	if berr != nil {
		baseU = targetU
	}
	propfindXML := `<?xml version="1.0" encoding="utf-8" ?>
<D:propfind xmlns:D="DAV:">
  <D:prop>
    <D:displayname/>
    <D:resourcetype/>
    <D:getcontentlength/>
  </D:prop>
</D:propfind>`
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", targetURL, bytes.NewBufferString(propfindXML))
	if err != nil {
		return nil, redactURLError(err)
	}
	req.Header.Set("Depth", "1")
	req.Header.Set("Content-Type", "application/xml; charset=\"utf-8\"")
	p.setWebDAVAuth(req)

	resp, err := p.webdavHTTPClient(baseU).Do(req)
	if err != nil {
		return nil, fmt.Errorf("webdav: propfind %w", redactURLError(err))
	}
	return resp, nil
}

func isHTMLContentType(ct string) bool {
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	}
	return mediaType == "text/html" || mediaType == "application/xhtml+xml"
}

func parseDavMultistatus(statusCode int, contentType string, r io.Reader) ([]davResponse, bool, error) {
	if statusCode != http.StatusMultiStatus && isHTMLContentType(contentType) {
		_, _ = io.Copy(io.Discard, io.LimitReader(r, 4<<10))
		return nil, true, ErrNotWebDAV
	}
	body, err := io.ReadAll(io.LimitReader(r, 16<<20))
	if err != nil {
		return nil, false, redactURLError(err)
	}
	var multi davMultistatus
	if err := xml.Unmarshal(body, &multi); err != nil || multi.XMLName.Local != "multistatus" || !strings.EqualFold(multi.XMLName.Space, "DAV:") {
		return nil, statusCode >= 200 && statusCode < 300, ErrNotWebDAV
	}
	return multi.Responses, false, nil
}

func (p *SelfHostedProvider) webdavPropfind(ctx context.Context, targetURL string) ([]davResponse, error) {
	resp, err := p.webdavPropfindResponse(ctx, targetURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("%w (HTTP %d)", ErrNotWebDAV, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("webdav: propfind HTTP %d", resp.StatusCode)
	}
	responses, _, err := parseDavMultistatus(resp.StatusCode, resp.Header.Get("Content-Type"), resp.Body)
	if err != nil {
		return nil, err
	}
	return responses, nil
}

// ProbeWebDAV probes the configured WebDAV URL with Depth 1 PROPFIND (origin-locked).
func (p *SelfHostedProvider) ProbeWebDAV(ctx context.Context) WebDAVProbeResult {
	resp, err := p.webdavPropfindResponse(ctx, p.cfg.URL)
	if err != nil {
		return WebDAVProbeUnreachable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return WebDAVProbeWebPage
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return WebDAVProbeUnreachable
	}
	_, isWebPage, err := parseDavMultistatus(resp.StatusCode, resp.Header.Get("Content-Type"), resp.Body)
	if err == nil {
		return WebDAVProbeOK
	}
	if isWebPage {
		return WebDAVProbeWebPage
	}
	return WebDAVProbeUnreachable
}

// ProbeWebDAVStrict207 probes the configured WebDAV URL and returns true only for a valid 207 Multi-Status DAV reply.
func (p *SelfHostedProvider) ProbeWebDAVStrict207(ctx context.Context) bool {
	resp, err := p.webdavPropfindResponse(ctx, p.cfg.URL)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMultiStatus {
		return false
	}
	_, _, err = parseDavMultistatus(resp.StatusCode, resp.Header.Get("Content-Type"), resp.Body)
	return err == nil
}

func isDavCollection(resp davResponse) bool {
	for _, ps := range resp.Propstat {
		if ps.Prop.ResourceType.Collection != nil {
			return true
		}
	}
	rawPath := resp.Href
	if u, err := url.Parse(resp.Href); err == nil && u.Path != "" {
		rawPath = u.Path
	}
	cleanHref := strings.TrimRight(rawPath, "/") + "/"
	if strings.HasSuffix(rawPath, "/") && !strings.Contains(path.Base(cleanHref), ".") {
		return true
	}
	return false
}

func getDavProp(resp davResponse) davProp {
	for _, ps := range resp.Propstat {
		if ps.Prop.DisplayName != "" || ps.Prop.ContentLength > 0 || ps.Prop.ResourceType.Collection != nil {
			return ps.Prop
		}
	}
	if len(resp.Propstat) > 0 {
		return resp.Propstat[0].Prop
	}
	return davProp{}
}

func (p *SelfHostedProvider) webdavPlaylists(ctx context.Context) ([]Playlist, error) {
	responses, err := p.webdavPropfind(ctx, p.cfg.URL)
	if err != nil {
		return nil, err
	}

	parsedBase, _ := url.Parse(p.cfg.URL)
	baseCleanPath := "/" + strings.Trim(parsedBase.Path, "/") + "/"
	if baseCleanPath == "//" {
		baseCleanPath = "/"
	}

	var dirPlaylists []Playlist
	rootTrackCount := 0

	for _, resp := range responses {
		parsedHref, err := resolveWebDAVURL(p.cfg.URL, resp.Href)
		if err != nil {
			continue
		}
		hrefPath := "/" + strings.Trim(parsedHref.Path, "/") + "/"
		if hrefPath == "//" {
			hrefPath = "/"
		}
		// Skip self
		if hrefPath == baseCleanPath {
			continue
		}

		prop := getDavProp(resp)
		if isDavCollection(resp) {
			folderName := strings.Trim(parsedHref.Path, "/")
			if idx := strings.LastIndex(folderName, "/"); idx >= 0 {
				folderName = folderName[idx+1:]
			}
			folderName, _ = url.PathUnescape(folderName)
			if prop.DisplayName != "" {
				folderName = prop.DisplayName
			}
			dirPlaylists = append(dirPlaylists, Playlist{
				ID:    resp.Href,
				Title: folderName,
				Count: 0,
			})
		} else {
			ext := strings.ToLower(filepath.Ext(parsedHref.Path))
			if webdavAudioExts[ext] {
				rootTrackCount++
				t := p.davResponseToTrack(resp, "root")
				p.cacheWebDAVTrack(t)
			}
		}
	}

	rootPlaylist := Playlist{
		ID:    "root",
		Title: "Root",
		Count: rootTrackCount,
	}
	return append([]Playlist{rootPlaylist}, dirPlaylists...), nil
}

func (p *SelfHostedProvider) davResponseToTrack(resp davResponse, playlistID string) Track {
	prop := getDavProp(resp)
	parsedHref, _ := url.Parse(resp.Href)
	unescapedPath, _ := url.PathUnescape(parsedHref.Path)
	filename := path.Base(unescapedPath)
	ext := filepath.Ext(filename)
	title := strings.TrimSuffix(filename, ext)
	if prop.DisplayName != "" {
		title = strings.TrimSuffix(prop.DisplayName, ext)
	}

	return Track{
		ID:         resp.Href,
		Title:      title,
		Artist:     "",
		Album:      playlistID,
		DurationMS: 0,
		Provider:   "webdav",
	}
}

func (p *SelfHostedProvider) cacheWebDAVTrack(t Track) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.webdavCache == nil {
		p.webdavCache = make(map[string]Track)
	}
	max := p.maxCache
	if max <= 0 {
		max = defaultMaxCache
	}
	if _, exists := p.webdavCache[t.ID]; !exists {
		for len(p.webdavCache) >= max && len(p.webdavKeys) > 0 {
			evictKey := p.webdavKeys[0]
			p.webdavKeys = p.webdavKeys[1:]
			delete(p.webdavCache, evictKey)
		}
		p.webdavKeys = append(p.webdavKeys, t.ID)
	}
	p.webdavCache[t.ID] = t
}

var errWebDAVOutsideRoot = errors.New("webdav: target path is outside configured root")

func webdavCleanRootPath(u *url.URL) string {
	if u == nil {
		return "/"
	}
	p := path.Clean("/" + u.Path)
	if p == "." || p == "" {
		return "/"
	}
	return p
}

func pathWithinWebDAVRoot(baseU, targetU *url.URL) bool {
	if baseU == nil || targetU == nil {
		return false
	}
	if targetU.User != nil && (baseU.User == nil || targetU.User.String() != baseU.User.String()) {
		return false
	}
	if strings.ContainsAny(targetU.Path, "\\\x00") || strings.ContainsAny(targetU.RawPath, "\\\x00") {
		return false
	}
	escaped := targetU.EscapedPath()
	lowerEscaped := strings.ToLower(escaped)
	if strings.Contains(lowerEscaped, "%2f") || strings.Contains(lowerEscaped, "%5c") {
		return false
	}
	for _, seg := range strings.Split(escaped, "/") {
		unesc, err := url.PathUnescape(seg)
		if err != nil {
			return false
		}
		if unesc == ".." || strings.ContainsAny(unesc, "/\\\x00") {
			return false
		}
	}
	baseClean := webdavCleanRootPath(baseU)
	targetClean := webdavCleanRootPath(targetU)
	if baseClean == "/" {
		return strings.HasPrefix(targetClean, "/")
	}
	return targetClean == baseClean || strings.HasPrefix(targetClean, baseClean+"/")
}

func (p *SelfHostedProvider) webdavHTTPClient(baseU *url.URL) *http.Client {
	base := p.httpClient()
	lc := *base
	next := lc.CheckRedirect
	lc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		req.Header.Del("Referer")
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if baseU != nil {
			if !sameOrigin(req.URL, baseU) {
				return ErrRedirectOffOrigin
			}
			if !pathWithinWebDAVRoot(baseU, req.URL) {
				return errWebDAVOutsideRoot
			}
		}
		if next != nil {
			return next(req, via)
		}
		return nil
	}
	return &lc
}

func resolveWebDAVURL(baseRaw, ref string) (*url.URL, error) {
	u, err := validateBaseURL("webdav", baseRaw)
	if err != nil {
		return nil, err
	}
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.ContainsAny(ref, "\\\x00") {
		return nil, errors.New("webdav: invalid target path")
	}
	rawRefU, err := url.Parse(ref)
	if err != nil {
		return nil, fmt.Errorf("webdav: invalid target URL: %w", redactURLError(err))
	}
	if rawRefU.User != nil {
		return nil, errors.New("webdav: target URL must not include userinfo")
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	if u.RawPath != "" && !strings.HasSuffix(u.RawPath, "/") {
		u.RawPath += "/"
	}
	refU, err := u.Parse(ref)
	if err != nil {
		return nil, fmt.Errorf("webdav: invalid target URL: %w", redactURLError(err))
	}
	if !sameOrigin(refU, u) {
		return nil, errors.New("webdav: target host does not match base URL")
	}
	if !pathWithinWebDAVRoot(u, refU) {
		return nil, errWebDAVOutsideRoot
	}
	return refU, nil
}

func (p *SelfHostedProvider) webdavListTracks(ctx context.Context, playlistID string) ([]Track, map[string]int64, error) {
	targetURL := p.cfg.URL
	if playlistID != "" && playlistID != "root" {
		subU, err := resolveWebDAVURL(p.cfg.URL, playlistID)
		if err != nil {
			return nil, nil, err
		}
		targetURL = subU.String()
	} else {
		if _, err := validateBaseURL("webdav", p.cfg.URL); err != nil {
			return nil, nil, err
		}
	}

	responses, err := p.webdavPropfind(ctx, targetURL)
	if err != nil {
		return nil, nil, err
	}

	parsedTarget, _ := url.Parse(targetURL)
	targetCleanPath := "/" + strings.Trim(parsedTarget.Path, "/") + "/"
	if targetCleanPath == "//" {
		targetCleanPath = "/"
	}

	var tracks []Track
	sizes := make(map[string]int64)
	for _, resp := range responses {
		parsedHref, err := resolveWebDAVURL(p.cfg.URL, resp.Href)
		if err != nil {
			continue
		}
		hrefPath := "/" + strings.Trim(parsedHref.Path, "/") + "/"
		if hrefPath == "//" {
			hrefPath = "/"
		}
		// Skip self directory
		if hrefPath == targetCleanPath {
			continue
		}
		if isDavCollection(resp) {
			continue
		}
		ext := strings.ToLower(filepath.Ext(parsedHref.Path))
		if webdavAudioExts[ext] {
			t := p.davResponseToTrack(resp, playlistID)
			if prop := getDavProp(resp); prop.ContentLength > 0 {
				sizes[t.ID] = prop.ContentLength
			}
			p.cacheWebDAVTrack(t)
			tracks = append(tracks, t)
		}
	}
	return tracks, sizes, nil
}

func (p *SelfHostedProvider) webdavPlaylistTracks(ctx context.Context, playlistID string) ([]Track, error) {
	tracks, sizes, err := p.webdavListTracks(ctx, playlistID)
	if err != nil {
		return nil, err
	}
	p.webdavProbeTrackDurations(ctx, tracks, sizes)
	return tracks, nil
}

func (p *SelfHostedProvider) webdavSearch(ctx context.Context, query string) ([]Track, error) {
	if _, err := validateBaseURL("webdav", p.cfg.URL); err != nil {
		return nil, err
	}
	p.mu.RLock()
	cachedCount := len(p.webdavCache)
	p.mu.RUnlock()

	// If cache is empty, prime it with root tracks (no extra range probes during search).
	if cachedCount == 0 {
		_, _, _ = p.webdavListTracks(ctx, "root")
	}

	return p.filenameSearch(query), nil
}

func (p *SelfHostedProvider) filenameSearch(query string) []Track {
	p.mu.RLock()
	defer p.mu.RUnlock()
	q := strings.ToLower(query)
	var out []Track
	for _, t := range p.webdavCache {
		if strings.Contains(strings.ToLower(t.Title), q) || strings.Contains(strings.ToLower(t.ID), q) {
			out = append(out, t)
		}
	}
	return out
}

// webdavSignedDownload fetches the target of a download redirect to another origin with
// no credential: a server that keeps its files on OneDrive or S3 (Cloudreve) answers every
// GET with a signed URL there. The login itself still never leaves its origin (#335), and
// the NAS client's dialer still refuses the addresses it refuses for every request.
func (p *SelfHostedProvider) webdavSignedDownload(ctx context.Context, redirect *http.Response) (*http.Response, error) {
	loc, err := redirect.Location()
	if redirect.Body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(redirect.Body, 4<<10))
		redirect.Body.Close()
	}
	if err != nil || (loc.Scheme != "http" && loc.Scheme != "https") || loc.Host == "" || loc.User != nil {
		return nil, errors.New("webdav: download redirect has no usable address")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc.String(), nil)
	if err != nil {
		return nil, redactURLError(err)
	}
	c := *p.httpClient()
	c.Jar = nil
	resp, err := c.Do(req)
	if err != nil {
		return nil, redactURLError(err)
	}
	return resp, nil
}

func (p *SelfHostedProvider) webdavDownloadTrack(ctx context.Context, trackID, destDir string, maxBytes int64) (string, error) {
	baseU, err := validateBaseURL("webdav", p.cfg.URL)
	if err != nil {
		return "", err
	}
	targetU, err := resolveWebDAVURL(p.cfg.URL, trackID)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetU.String(), nil)
	if err != nil {
		return "", redactURLError(err)
	}
	p.setWebDAVAuth(req)

	resp, err := p.webdavHTTPClient(baseU).Do(req)
	if errors.Is(err, ErrRedirectOffOrigin) && resp != nil {
		resp, err = p.webdavSignedDownload(ctx, resp)
	}
	if err != nil {
		return "", fmt.Errorf("webdav: download %w", redactURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("webdav: download HTTP %d", resp.StatusCode)
	}
	if maxBytes > 0 && resp.ContentLength > maxBytes {
		return "", ErrDownloadTooLarge
	}

	ext := filepath.Ext(targetU.Path)
	if ext == "" {
		ext = parseExtFromHeader(resp.Header.Get("Content-Disposition"))
		if ext == "" {
			ext = extFromContentType(resp.Header.Get("Content-Type"))
		}
		if ext == "" {
			ext = ".mp3"
		}
	}
	filename := nasCacheFilename(targetU, targetU.Path+"\x00"+targetU.RawQuery, ext)
	saved, err := saveStreamToFileLimited(destDir, filename, resp.Body, maxBytes)
	if err != nil {
		return "", fmt.Errorf("webdav: download %w", redactURLError(err))
	}
	return saved, nil
}

// ----------------------------------------------------------------------------
// Plex Media Server
// ----------------------------------------------------------------------------

type plexContainer struct {
	MediaContainer struct {
		Size     int            `json:"size"`
		Metadata []plexMetadata `json:"Metadata"`
		Hub      []struct {
			Type     string         `json:"type"`
			Metadata []plexMetadata `json:"Metadata"`
		} `json:"Hub,omitempty"`
	} `json:"MediaContainer"`
}

type plexMetadata struct {
	RatingKey        string      `json:"ratingKey"`
	Key              string      `json:"key"`
	Title            string      `json:"title"`
	Type             string      `json:"type"`
	PlaylistType     string      `json:"playlistType"`
	LeafCount        int         `json:"leafCount"`
	Duration         int64       `json:"duration"` // ms
	GrandparentTitle string      `json:"grandparentTitle"`
	ParentTitle      string      `json:"parentTitle"`
	Thumb            string      `json:"thumb"`
	Media            []plexMedia `json:"Media"`
}

type plexMedia struct {
	ID   int        `json:"id"`
	Part []plexPart `json:"Part"`
}

type plexPart struct {
	ID   int    `json:"id"`
	Key  string `json:"key"`
	File string `json:"file"`
}

func (p *SelfHostedProvider) plexToken() string {
	if p.cfg.Token != "" {
		return p.cfg.Token
	}
	return p.cfg.Password
}

func (p *SelfHostedProvider) setPlexHeaders(req *http.Request) {
	req.Header.Set("Accept", "application/json")
	if tok := p.plexToken(); tok != "" {
		req.Header.Set("X-Plex-Token", tok)
	}
}

func (p *SelfHostedProvider) setPlexPart(ratingKeyOrPart, partKey string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.plexPartMap == nil {
		p.plexPartMap = make(map[string]string)
	}
	max := p.maxCache
	if max <= 0 {
		max = defaultMaxCache
	}
	if _, exists := p.plexPartMap[ratingKeyOrPart]; !exists {
		for len(p.plexPartMap) >= max && len(p.plexPartKeys) > 0 {
			evictKey := p.plexPartKeys[0]
			p.plexPartKeys = p.plexPartKeys[1:]
			delete(p.plexPartMap, evictKey)
		}
		p.plexPartKeys = append(p.plexPartKeys, ratingKeyOrPart)
	}
	p.plexPartMap[ratingKeyOrPart] = partKey
}

func (p *SelfHostedProvider) getPlexPart(key string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.plexPartMap[key]
}

func (p *SelfHostedProvider) plexGet(ctx context.Context, pathAndQuery string, out *plexContainer) error {
	if _, err := validateBaseURL("plex", p.cfg.URL); err != nil {
		return err
	}
	sep := "?"
	if strings.Contains(pathAndQuery, "?") {
		sep = "&"
	}
	u := strings.TrimRight(p.cfg.URL, "/") + pathAndQuery
	if tok := p.plexToken(); tok != "" {
		u += sep + "X-Plex-Token=" + url.QueryEscape(tok)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return redactURLError(err)
	}
	p.setPlexHeaders(req)

	resp, err := p.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("plex: %w", redactURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("plex: HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("plex: invalid JSON: %w", err)
	}
	return nil
}

func (p *SelfHostedProvider) plexPlaylists(ctx context.Context) ([]Playlist, error) {
	var c plexContainer
	if err := p.plexGet(ctx, "/playlists?playlistType=audio", &c); err != nil {
		return nil, err
	}
	var out []Playlist
	for _, m := range c.MediaContainer.Metadata {
		id := m.RatingKey
		if id == "" {
			id = m.Key
		}
		out = append(out, Playlist{
			ID:    id,
			Title: m.Title,
			Count: m.LeafCount,
		})
	}
	return out, nil
}

func (p *SelfHostedProvider) plexMetadataToTrack(m plexMetadata) Track {
	var partKey string
	if len(m.Media) > 0 && len(m.Media[0].Part) > 0 {
		partKey = m.Media[0].Part[0].Key
	}

	trackID := partKey
	if trackID == "" {
		trackID = m.RatingKey
	}
	if m.RatingKey != "" && partKey != "" {
		p.setPlexPart(m.RatingKey, partKey)
	}
	if partKey != "" {
		p.setPlexPart(partKey, partKey)
	}

	artist := m.GrandparentTitle
	if artist == "" {
		artist = m.ParentTitle
	}

	var coverURL string
	if m.Thumb != "" {
		if strings.HasPrefix(m.Thumb, "http://") || strings.HasPrefix(m.Thumb, "https://") {
			coverURL = m.Thumb
		} else {
			coverURL = strings.TrimRight(p.cfg.URL, "/") + m.Thumb
			if tok := p.plexToken(); tok != "" {
				if strings.Contains(coverURL, "?") {
					coverURL += "&X-Plex-Token=" + url.QueryEscape(tok)
				} else {
					coverURL += "?X-Plex-Token=" + url.QueryEscape(tok)
				}
			}
		}
	}

	return Track{
		ID:         trackID,
		Title:      m.Title,
		Artist:     artist,
		Album:      m.ParentTitle,
		DurationMS: m.Duration,
		CoverURL:   coverURL,
		Preview:    partKey,
		Provider:   "plex",
	}
}

func (p *SelfHostedProvider) plexPlaylistTracks(ctx context.Context, playlistID string) ([]Track, error) {
	path := "/playlists/" + url.PathEscape(playlistID) + "/items"
	var c plexContainer
	if err := p.plexGet(ctx, path, &c); err != nil {
		return nil, err
	}
	var out []Track
	for _, m := range c.MediaContainer.Metadata {
		out = append(out, p.plexMetadataToTrack(m))
	}
	return out, nil
}

func (p *SelfHostedProvider) plexSearch(ctx context.Context, query string) ([]Track, error) {
	// First try /hubs/search?query=<q>&limit=50
	path := "/hubs/search?query=" + url.QueryEscape(query) + "&limit=50"
	var c plexContainer
	err := p.plexGet(ctx, path, &c)
	var out []Track
	if err == nil {
		for _, hub := range c.MediaContainer.Hub {
			if hub.Type == "track" || hub.Type == "" {
				for _, m := range hub.Metadata {
					if m.Type == "track" || m.Type == "" {
						out = append(out, p.plexMetadataToTrack(m))
					}
				}
			}
		}
	}

	// Fallback to /library/all?type=10&title=<q> if no tracks found
	if len(out) == 0 {
		path2 := "/library/all?type=10&title=" + url.QueryEscape(query)
		var c2 plexContainer
		if err2 := p.plexGet(ctx, path2, &c2); err2 == nil {
			for _, m := range c2.MediaContainer.Metadata {
				out = append(out, p.plexMetadataToTrack(m))
			}
		}
	}
	return out, nil
}

func (p *SelfHostedProvider) plexDownloadTrack(ctx context.Context, trackID, destDir string, maxBytes int64) (string, error) {
	baseU, err := validateBaseURL("plex", p.cfg.URL)
	if err != nil {
		return "", err
	}
	if strings.Contains(trackID, "://") {
		u, err := url.Parse(trackID)
		if err != nil || u.Host != "" {
			return "", fmt.Errorf("plex: invalid track ID %q", trackID)
		}
	}
	partKey := trackID
	if !strings.HasPrefix(partKey, "/") {
		if pk := p.getPlexPart(trackID); pk != "" {
			partKey = pk
		} else {
			// Lookup via /library/metadata/<trackID>
			var c plexContainer
			if err := p.plexGet(ctx, "/library/metadata/"+url.PathEscape(trackID), &c); err == nil && len(c.MediaContainer.Metadata) > 0 {
				m := c.MediaContainer.Metadata[0]
				if len(m.Media) > 0 && len(m.Media[0].Part) > 0 {
					partKey = m.Media[0].Part[0].Key
					p.setPlexPart(trackID, partKey)
				}
			}
		}
	}

	if !strings.HasPrefix(partKey, "/") {
		return "", fmt.Errorf("plex: could not resolve part key for track %q", trackID)
	}

	downloadURL := strings.TrimRight(baseU.String(), "/") + partKey
	if tok := p.plexToken(); tok != "" {
		if strings.Contains(downloadURL, "?") {
			downloadURL += "&X-Plex-Token=" + url.QueryEscape(tok)
		} else {
			downloadURL += "?X-Plex-Token=" + url.QueryEscape(tok)
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", redactURLError(err)
	}
	p.setPlexHeaders(req)

	resp, err := p.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("plex: download %w", redactURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("plex: download HTTP %d", resp.StatusCode)
	}
	if maxBytes > 0 && resp.ContentLength > maxBytes {
		return "", ErrDownloadTooLarge
	}

	ext := filepath.Ext(req.URL.Path)
	if ext == "" {
		ext = parseExtFromHeader(resp.Header.Get("Content-Disposition"))
		if ext == "" {
			ext = extFromContentType(resp.Header.Get("Content-Type"))
		}
		if ext == "" {
			ext = ".mp3"
		}
	}
	filename := nasCacheFilename(baseU, strings.TrimRight(baseU.Path, "/")+partKey, ext)
	return saveStreamToFileLimited(destDir, filename, resp.Body, maxBytes)
}

// ----------------------------------------------------------------------------
// Helpers
// ----------------------------------------------------------------------------

// Keep NAS downloads flat for the source index and the shared cache quota.
func nasCacheFilename(server *url.URL, resource, ext string) string {
	host := strings.ToLower(server.Host)
	if server.Scheme == "http" && server.Port() == "80" {
		host = strings.TrimSuffix(host, ":80")
	} else if server.Scheme == "https" && server.Port() == "443" {
		host = strings.TrimSuffix(host, ":443")
	}
	sum := sha256.Sum256([]byte(server.Scheme + "://" + host + "\x00" + resource))
	return fmt.Sprintf("nas-%x%s", sum, strings.ToLower(ext))
}

func parseExtFromHeader(cd string) string {
	if cd == "" {
		return ""
	}
	_, params, err := mime.ParseMediaType(cd)
	if err == nil {
		if fn := params["filename"]; fn != "" {
			return filepath.Ext(fn)
		}
	}
	return ""
}

func extFromContentType(ct string) string {
	if ct == "" {
		return ""
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	}
	switch mediaType {
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/flac", "audio/x-flac":
		return ".flac"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	case "audio/aac":
		return ".aac"
	case "audio/ogg", "application/ogg":
		return ".ogg"
	case "audio/mp4", "audio/x-m4a":
		return ".m4a"
	case "audio/aiff", "audio/x-aiff":
		return ".aiff"
	default:
		return ""
	}
}

// saveStreamToFileLimited writes r to destDir/filename through a temporary file. With
// maxBytes > 0 a longer stream is refused with ErrDownloadTooLarge and nothing is
// left behind; maxBytes <= 0 means no limit.
func saveStreamToFileLimited(destDir, filename string, r io.Reader, maxBytes int64) (string, error) {
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return "", err
	}
	targetPath := filepath.Join(destDir, filename)
	tmp, err := os.CreateTemp(destDir, ".tmp-download-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()

	src := r
	if maxBytes > 0 {
		src = io.LimitReader(r, maxBytes+1)
	}
	n, err := io.Copy(tmp, src)
	if err != nil {
		_ = tmp.Close()
		return "", err
	}
	if maxBytes > 0 && n > maxBytes {
		_ = tmp.Close()
		return "", ErrDownloadTooLarge
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}

	if err := os.Rename(tmpName, targetPath); err != nil {
		return "", err
	}
	tmpName = ""
	return targetPath, nil
}
