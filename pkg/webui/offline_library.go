package webui

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Cd1s/EngineX-OS/pkg/deemixclient"
	"github.com/Cd1s/EngineX-OS/pkg/providers"
)

const (
	offlineLibraryFile       = "offline-library.json"
	offlineLibraryVersion    = 1
	offlineMaxTagReadBytes   = 256 << 10
	offlineMaxDownloadTracks = 500
	offlineDownloadWorkers   = 2
	offlinePreparedSubdir    = "Offline"
	offlineRBXA1Magic        = "RBXA1"
	offlineRBXA1MaxBytes     = 8 << 20
)

type offlineServiceDef struct {
	ID   string
	Name string
}

var offlineServiceDefs = []offlineServiceDef{
	{ID: "spotify", Name: "Spotify"},
	{ID: "deezer", Name: "Deezer"},
	{ID: "netease", Name: "NetEase Cloud Music"},
	{ID: "applemusic", Name: "Apple Music (EngineX)"},
	{ID: "soundcloud", Name: "SoundCloud"},
	{ID: "beatport", Name: "Beatport"},
	{ID: "tidal", Name: "TIDAL"},
}

var offlineAudioExts = map[string]string{
	".flac": "FLAC",
	".mp3":  "MP3",
	".m4a":  "M4A",
	".mp4":  "M4A",
	".aac":  "M4A",
	".ogg":  "OGG",
	".wav":  "WAV",
	".aif":  "AIFF",
	".aiff": "AIFF",
}

type offlineTrackRec struct {
	ID        string  `json:"id"`
	Service   string  `json:"service"`
	Title     string  `json:"title"`
	Artist    string  `json:"artist"`
	Album     string  `json:"album,omitempty"`
	Duration  int     `json:"duration"`
	BPM       float64 `json:"bpm,omitempty"`
	Key       string  `json:"key,omitempty"`
	Format    string  `json:"format"`
	SizeBytes int64   `json:"sizeBytes"`
	Path      string  `json:"path"`
	CachedAt  int64   `json:"cachedAt,omitempty"`
	ArtURL    string  `json:"artUrl,omitempty"`
}

type offlinePlaylistRec struct {
	ID        string   `json:"id"`
	Service   string   `json:"service"`
	Name      string   `json:"name"`
	TrackIDs  []string `json:"trackIds"`
	UpdatedAt int64    `json:"updatedAt,omitempty"`
}

type offlineStore struct {
	Version   int                           `json:"version"`
	Tracks    map[string]offlineTrackRec    `json:"tracks"`
	Playlists map[string]offlinePlaylistRec `json:"playlists"`
}

type offlinePlaylistView struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	TrackCount  int    `json:"trackCount"`
	CachedCount int    `json:"cachedCount"`
	Downloading bool   `json:"downloading"`
}

type offlineServiceView struct {
	ID            string                `json:"id"`
	Name          string                `json:"name"`
	Enabled       bool                  `json:"enabled"`
	LoggedIn      bool                  `json:"loggedIn"`
	TrackCount    int                   `json:"trackCount"`
	PlaylistCount int                   `json:"playlistCount"`
	TotalBytes    int64                 `json:"totalBytes"`
	Playlists     []offlinePlaylistView `json:"playlists"`
}

type offlineOverviewResp struct {
	Services    []offlineServiceView `json:"services"`
	TotalTracks int                  `json:"totalTracks"`
	TotalBytes  int64                `json:"totalBytes"`
	StreamDir   string               `json:"streamDir"`
}

type offlineTrackView struct {
	ID        string  `json:"id"`
	Service   string  `json:"service"`
	Title     string  `json:"title"`
	Artist    string  `json:"artist"`
	Album     string  `json:"album"`
	Duration  int     `json:"duration"`
	BPM       float64 `json:"bpm"`
	Key       string  `json:"key"`
	Format    string  `json:"format"`
	SizeBytes int64   `json:"sizeBytes"`
	Path      string  `json:"path"`
	Cached    bool    `json:"cached"`
	ArtURL    string  `json:"artUrl"`
}

type offlineTracksResp struct {
	Service   string             `json:"service"`
	Playlist  string             `json:"playlist,omitempty"`
	StreamDir string             `json:"streamDir"`
	Tracks    []offlineTrackView `json:"tracks"`
}

type offlineRemoveReq struct {
	Service string `json:"service"`
	ID      string `json:"id"`
	Path    string `json:"path"`
	All     bool   `json:"all"`
}

type offlineRemoveResp struct {
	OK         bool  `json:"ok"`
	Removed    int   `json:"removed"`
	FreedBytes int64 `json:"freedBytes"`
}

type offlineDownloadTrackReq struct {
	ID         string  `json:"id"`
	Title      string  `json:"title"`
	Artist     string  `json:"artist"`
	Album      string  `json:"album,omitempty"`
	DurationMS int64   `json:"durationMs,omitempty"`
	Duration   int     `json:"duration,omitempty"`
	BPM        float64 `json:"bpm,omitempty"`
	Key        string  `json:"key,omitempty"`
	ISRC       string  `json:"isrc,omitempty"`
	CoverURL   string  `json:"coverUrl,omitempty"`
}

type offlineDownloadReq struct {
	Service      string                    `json:"service"`
	PlaylistID   string                    `json:"playlistId"`
	PlaylistName string                    `json:"playlistName"`
	Tracks       []offlineDownloadTrackReq `json:"tracks,omitempty"`
}

type offlineDownloadResp struct {
	OK         bool   `json:"ok"`
	PlaylistID string `json:"playlistId"`
	Queued     int    `json:"queued"`
	Active     bool   `json:"active"`
}

type offlinePrepareReq struct {
	Service string `json:"service"`
	ID      string `json:"id"`
	Path    string `json:"path"`
}

type offlinePrepareResp struct {
	OK          bool   `json:"ok"`
	Path        string `json:"path"`
	Title       string `json:"title"`
	Artist      string `json:"artist"`
	HasAnalysis bool   `json:"hasAnalysis"`
}

type offlineLibrary struct {
	mu     sync.Mutex
	prepMu sync.Mutex
	active map[string]bool // "<service>:<playlistId>" currently downloading
	sem    chan struct{}
	wg     sync.WaitGroup
}

func newOfflineLibrary() *offlineLibrary {
	return &offlineLibrary{
		active: map[string]bool{},
		sem:    make(chan struct{}, offlineDownloadWorkers),
	}
}

func (o *offlineLibrary) wait() {
	if o != nil {
		o.wg.Wait()
	}
}

func isOfflineService(id string) bool {
	for _, d := range offlineServiceDefs {
		if d.ID == id {
			return true
		}
	}
	return false
}

func offlineTrackKey(service, id string) string {
	return service + ":" + id
}

func offlinePlaylistKey(service, id string) string {
	return service + ":" + id
}

func isSafeOfflineID(id string) bool {
	if id == "" || len(id) > 256 {
		return false
	}
	if id == "." || id == ".." {
		return false
	}
	return !strings.ContainsAny(id, "/\\\x00")
}

func isLoopbackRequest(r *http.Request) bool {
	if r == nil || relayedFromOutside(r) {
		return false
	}
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) offlineStateDir() string {
	if s.cfg.StateDir != "" {
		return s.cfg.StateDir
	}
	return DefaultStateDir("")
}

func (s *Server) offlineIndexPath() string {
	return filepath.Join(s.offlineStateDir(), offlineLibraryFile)
}

func (s *Server) offlineStreamDir() string {
	if s.cfg.StreamDir != "" {
		return filepath.Clean(s.cfg.StreamDir)
	}
	if s.jobs != nil && s.jobs.p.Deemix != nil && s.jobs.p.Deemix.DownloadDir != "" {
		return filepath.Clean(s.jobs.p.Deemix.DownloadDir)
	}
	if s.cfg.StateDir != "" && !isDeckStateDir(s.cfg.StateDir) && !strings.HasPrefix(filepath.Clean(s.cfg.StateDir), "/data/") {
		return filepath.Join(s.cfg.StateDir, "Stream")
	}
	return "/data/enginex/Stream"
}

// resolveOfflineFilePath verifies that candidate resolves to a regular file
// strictly inside streamDir (rejecting path traversal, symlink escapes,
// hidden metadata files, and directories).
func resolveOfflineFilePath(streamDir, candidate string) (string, os.FileInfo, error) {
	if strings.TrimSpace(streamDir) == "" || strings.TrimSpace(candidate) == "" {
		return "", nil, errors.New("offline: invalid path")
	}
	if strings.ContainsRune(candidate, '\x00') {
		return "", nil, errors.New("offline: invalid path")
	}
	rootReal, err := filepath.EvalSymlinks(streamDir)
	if err != nil {
		return "", nil, err
	}
	rootReal, err = filepath.Abs(rootReal)
	if err != nil {
		return "", nil, err
	}
	p := candidate
	if !filepath.IsAbs(p) {
		p = filepath.Join(rootReal, p)
	}
	clean := filepath.Clean(p)
	relClean, err := filepath.Rel(rootReal, clean)
	if err != nil || relClean == "." || relClean == ".." || strings.HasPrefix(relClean, ".."+string(filepath.Separator)) {
		return "", nil, errors.New("offline: path outside stream directory")
	}
	base := filepath.Base(clean)
	if strings.HasPrefix(base, ".") {
		return "", nil, errors.New("offline: hidden files cannot be accessed")
	}
	realPath, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", nil, err
	}
	realPath, err = filepath.Abs(realPath)
	if err != nil {
		return "", nil, err
	}
	relReal, err := filepath.Rel(rootReal, realPath)
	if err != nil || relReal == "." || relReal == ".." || strings.HasPrefix(relReal, ".."+string(filepath.Separator)) {
		return "", nil, errors.New("offline: resolved path escapes stream directory")
	}
	if strings.HasPrefix(filepath.Base(realPath), ".") {
		return "", nil, errors.New("offline: hidden files cannot be accessed")
	}
	st, err := os.Stat(realPath)
	if err != nil {
		return "", nil, err
	}
	if !st.Mode().IsRegular() {
		return "", nil, errors.New("offline: path is not a regular file")
	}
	return realPath, st, nil
}

func (s *Server) loadOfflineStoreLocked() offlineStore {
	st := offlineStore{
		Version:   offlineLibraryVersion,
		Tracks:    map[string]offlineTrackRec{},
		Playlists: map[string]offlinePlaylistRec{},
	}
	b, err := os.ReadFile(s.offlineIndexPath())
	if err != nil {
		return st
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return offlineStore{
			Version:   offlineLibraryVersion,
			Tracks:    map[string]offlineTrackRec{},
			Playlists: map[string]offlinePlaylistRec{},
		}
	}
	if st.Version == 0 {
		st.Version = offlineLibraryVersion
	}
	if st.Tracks == nil {
		st.Tracks = map[string]offlineTrackRec{}
	}
	if st.Playlists == nil {
		st.Playlists = map[string]offlinePlaylistRec{}
	}
	return st
}

func (s *Server) saveOfflineStoreLocked(st offlineStore) error {
	if st.Version == 0 {
		st.Version = offlineLibraryVersion
	}
	if st.Tracks == nil {
		st.Tracks = map[string]offlineTrackRec{}
	}
	if st.Playlists == nil {
		st.Playlists = map[string]offlinePlaylistRec{}
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return writeAtomic(s.offlineStateDir(), offlineLibraryFile, b)
}

func formatLabelForPath(path string) string {
	if f, ok := offlineAudioExts[strings.ToLower(filepath.Ext(path))]; ok {
		return f
	}
	return strings.ToUpper(strings.TrimPrefix(filepath.Ext(path), "."))
}

func buildOfflineArtURL(title, artist string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return ""
	}
	q := url.Values{}
	q.Set("song", title)
	if artist = strings.TrimSpace(artist); artist != "" {
		q.Set("artist", artist)
	}
	return "/v1/enginex/art?" + q.Encode()
}

// recordOfflineTrack best-effort records a freshly downloaded/cached streaming track
// into offline-library.json so Offline Library immediately shows rich metadata.
func (s *Server) recordOfflineTrack(t providers.Track, audioPath string) {
	if s == nil || s.offline == nil || !isOfflineService(t.Provider) || !isSafeOfflineID(t.ID) {
		return
	}
	streamDir := s.offlineStreamDir()
	realPath, st, err := resolveOfflineFilePath(streamDir, audioPath)
	if err != nil {
		return
	}
	key := offlineTrackKey(t.Provider, t.ID)
	dur := int(t.DurationMS / 1000)
	if dur <= 0 {
		tags := readBasicAudioTags(realPath)
		if tags.Duration > 0 {
			dur = tags.Duration
		}
	}
	s.offline.mu.Lock()
	defer s.offline.mu.Unlock()
	store := s.loadOfflineStoreLocked()
	rec := store.Tracks[key]
	if rec.Path == realPath && rec.SizeBytes == st.Size() && rec.Title != "" && (strings.TrimSpace(t.Title) == "" || rec.Title == strings.TrimSpace(t.Title)) {
		return
	}
	rec.ID = t.ID
	rec.Service = t.Provider
	if strings.TrimSpace(t.Title) != "" {
		rec.Title = strings.TrimSpace(t.Title)
	}
	if strings.TrimSpace(t.Artist) != "" {
		rec.Artist = strings.TrimSpace(t.Artist)
	} else if len(t.Artists) > 0 && rec.Artist == "" {
		rec.Artist = strings.Join(t.Artists, ", ")
	}
	if strings.TrimSpace(t.Album) != "" {
		rec.Album = strings.TrimSpace(t.Album)
	}
	if dur > 0 {
		rec.Duration = dur
	}
	if t.BPM > 0 {
		rec.BPM = t.BPM
	}
	if strings.TrimSpace(t.Key) != "" {
		rec.Key = strings.TrimSpace(t.Key)
	}
	rec.Format = formatLabelForPath(realPath)
	rec.SizeBytes = st.Size()
	rec.Path = realPath
	rec.CachedAt = time.Now().Unix()
	if rec.Title != "" {
		rec.ArtURL = buildOfflineArtURL(rec.Title, rec.Artist)
	}
	store.Tracks[key] = rec
	_ = s.saveOfflineStoreLocked(store)
}

func inferServiceFromFilename(base string) (service, id string, ok bool) {
	ext := strings.ToLower(filepath.Ext(base))
	if _, valid := offlineAudioExts[ext]; !valid {
		return "", "", false
	}
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if stem == "" || strings.HasPrefix(stem, ".") {
		return "", "", false
	}
	for _, svc := range []string{"spotify", "netease", "soundcloud", "beatport", "applemusic", "tidal", "deezer"} {
		prefix := svc + "-"
		if strings.HasPrefix(stem, prefix) {
			rest := strings.TrimPrefix(stem, prefix)
			if isSafeOfflineID(rest) {
				return svc, rest, true
			}
			return "", "", false
		}
	}
	if _, err := strconv.ParseUint(stem, 10, 64); err == nil {
		return "deezer", stem, true
	}
	return "", "", false
}

type basicAudioTags struct {
	Title    string
	Artist   string
	Album    string
	Duration int
}

// readBasicAudioTags performs a bounded, allocation-light tag read on FLAC and
// ID3v2-tagged files for pre-existing Stream/ files not yet in offline-library.json.
func readBasicAudioTags(path string) basicAudioTags {
	f, err := os.Open(path)
	if err != nil {
		return basicAudioTags{}
	}
	defer f.Close()
	r := bufio.NewReader(io.LimitReader(f, offlineMaxTagReadBytes))
	head, err := r.Peek(4)
	if err != nil {
		return basicAudioTags{}
	}
	if string(head) == "fLaC" {
		return readFLACTags(r)
	}
	if len(head) >= 3 && string(head[:3]) == "ID3" {
		return readID3v2Tags(r)
	}
	return basicAudioTags{}
}

func readFLACTags(r io.Reader) basicAudioTags {
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil || string(magic[:]) != "fLaC" {
		return basicAudioTags{}
	}
	var out basicAudioTags
	for i := 0; i < 64; i++ {
		var h [4]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			break
		}
		last := h[0]&0x80 != 0
		kind := h[0] & 0x7f
		n := int(h[1])<<16 | int(h[2])<<8 | int(h[3])
		if n < 0 || n > offlineMaxTagReadBytes {
			break
		}
		switch kind {
		case 0: // STREAMINFO
			if n >= 34 {
				buf := make([]byte, n)
				if _, err := io.ReadFull(r, buf); err != nil {
					return out
				}
				v := binary.BigEndian.Uint64(buf[10:18])
				sr := int(v >> 44)
				totalSamples := v & ((1 << 36) - 1)
				if sr > 0 && totalSamples > 0 {
					out.Duration = int(totalSamples / uint64(sr))
				}
			} else if _, err := io.CopyN(io.Discard, r, int64(n)); err != nil {
				return out
			}
		case 4: // VORBIS_COMMENT
			buf := make([]byte, n)
			if _, err := io.ReadFull(r, buf); err != nil {
				return out
			}
			parseVorbisComments(buf, &out)
		default:
			if _, err := io.CopyN(io.Discard, r, int64(n)); err != nil {
				return out
			}
		}
		if last {
			break
		}
	}
	return out
}

func parseVorbisComments(b []byte, out *basicAudioTags) {
	next := func() ([]byte, bool) {
		if len(b) < 4 {
			return nil, false
		}
		n := int(binary.LittleEndian.Uint32(b))
		if n < 0 || n > len(b)-4 {
			return nil, false
		}
		v := b[4 : 4+n]
		b = b[4+n:]
		return v, true
	}
	if _, ok := next(); !ok || len(b) < 4 {
		return
	}
	count := binary.LittleEndian.Uint32(b)
	b = b[4:]
	for i := uint32(0); i < count && i < 256; i++ {
		v, ok := next()
		if !ok {
			return
		}
		k, val, found := bytes.Cut(v, []byte("="))
		if !found {
			continue
		}
		valStr := strings.TrimSpace(string(val))
		if valStr == "" {
			continue
		}
		switch strings.ToUpper(string(k)) {
		case "TITLE":
			if out.Title == "" {
				out.Title = valStr
			}
		case "ARTIST":
			if out.Artist == "" {
				out.Artist = valStr
			}
		case "ALBUM":
			if out.Album == "" {
				out.Album = valStr
			}
		}
	}
}

func readID3v2Tags(r io.Reader) basicAudioTags {
	var hdr [10]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil || string(hdr[:3]) != "ID3" {
		return basicAudioTags{}
	}
	ver := hdr[3]
	if ver < 2 || ver > 4 {
		return basicAudioTags{}
	}
	tagSize := int(hdr[6]&0x7f)<<21 | int(hdr[7]&0x7f)<<14 | int(hdr[8]&0x7f)<<7 | int(hdr[9]&0x7f)
	if tagSize <= 0 {
		return basicAudioTags{}
	}
	if tagSize > offlineMaxTagReadBytes-10 {
		tagSize = offlineMaxTagReadBytes - 10
	}
	buf := make([]byte, tagSize)
	nRead, _ := io.ReadFull(r, buf)
	buf = buf[:nRead]

	var out basicAudioTags
	pos := 0
	for pos < len(buf) {
		var id string
		var fsize int
		if ver == 2 {
			if pos+6 > len(buf) {
				break
			}
			id = string(buf[pos : pos+3])
			fsize = int(buf[pos+3])<<16 | int(buf[pos+4])<<8 | int(buf[pos+5])
			pos += 6
		} else {
			if pos+10 > len(buf) {
				break
			}
			id = string(buf[pos : pos+4])
			if ver == 4 {
				fsize = int(buf[pos+4]&0x7f)<<21 | int(buf[pos+5]&0x7f)<<14 | int(buf[pos+6]&0x7f)<<7 | int(buf[pos+7]&0x7f)
			} else {
				fsize = int(binary.BigEndian.Uint32(buf[pos+4 : pos+8]))
			}
			pos += 10
		}
		if id[0] == 0 || fsize <= 0 || pos+fsize > len(buf) {
			break
		}
		payload := buf[pos : pos+fsize]
		pos += fsize
		switch id {
		case "TIT2", "TT2":
			if out.Title == "" {
				out.Title = decodeID3Text(payload)
			}
		case "TPE1", "TP1":
			if out.Artist == "" {
				out.Artist = decodeID3Text(payload)
			}
		case "TALB", "TAL":
			if out.Album == "" {
				out.Album = decodeID3Text(payload)
			}
		}
	}
	return out
}

func decodeID3Text(payload []byte) string {
	if len(payload) < 2 {
		return ""
	}
	enc := payload[0]
	raw := payload[1:]
	switch enc {
	case 0: // ISO-8859-1
		raw = bytes.TrimRight(raw, "\x00")
		runes := make([]rune, len(raw))
		for i, b := range raw {
			runes[i] = rune(b)
		}
		return strings.TrimSpace(string(runes))
	case 3: // UTF-8
		return strings.TrimSpace(string(bytes.TrimRight(raw, "\x00")))
	case 1, 2: // UTF-16 with BOM or UTF-16BE
		bigEndian := enc == 2
		if enc == 1 && len(raw) >= 2 {
			if raw[0] == 0xfe && raw[1] == 0xff {
				bigEndian = true
				raw = raw[2:]
			} else if raw[0] == 0xff && raw[1] == 0xfe {
				bigEndian = false
				raw = raw[2:]
			}
		}
		if len(raw) < 2 {
			return ""
		}
		u16 := make([]uint16, 0, len(raw)/2)
		for i := 0; i+1 < len(raw); i += 2 {
			var v uint16
			if bigEndian {
				v = uint16(raw[i])<<8 | uint16(raw[i+1])
			} else {
				v = uint16(raw[i+1])<<8 | uint16(raw[i])
			}
			if v == 0 {
				break
			}
			u16 = append(u16, v)
		}
		return strings.TrimSpace(string(utf16.Decode(u16)))
	default:
		return strings.TrimSpace(string(bytes.TrimRight(raw, "\x00")))
	}
}

// offlineServiceLoggedIn reports local login status with ZERO network I/O so
// Offline Library works instantaneously when Wi-Fi is disconnected.
func (s *Server) offlineServiceLoggedIn(svc string) bool {
	if svc == "tidal" {
		return s.tidal != nil && s.tidal.hasRealAuth()
	}
	s.mu.Lock()
	deleted := s.ownerDeleted[svc]
	for _, sess := range s.sessions {
		if !sess.Guest && sess.Provider == svc && sess.Ready {
			s.mu.Unlock()
			return true
		}
	}
	s.mu.Unlock()
	if deleted {
		return false
	}
	switch svc {
	case "deezer":
		if s.deezerARLReady() {
			return true
		}
		owner := s.savedDeezerOwner()
		return owner.ARL != "" || owner.UserID != ""
	case "spotify":
		for _, p := range []string{
			s.cfg.SpotifyTokenPath,
			filepath.Join(s.cfg.StateDir, "spotify-token.json"),
			filepath.Join(s.cfg.StateDir, "spotify-librespot.json"),
		} {
			if p != "" {
				if st, err := os.Stat(p); err == nil && st.Size() > 2 {
					return true
				}
			}
		}
		return false
	case "netease":
		if s.cfg.StateDir == "" {
			return false
		}
		b, err := os.ReadFile(filepath.Join(s.cfg.StateDir, "netease-owner.json"))
		if err != nil {
			return false
		}
		var v struct {
			Cookie string
			UserID int64
		}
		return json.Unmarshal(b, &v) == nil && (v.Cookie != "" || v.UserID != 0)
	case "soundcloud":
		if s.hasSoundCloudOAuthUser() {
			return true
		}
		if s.cfg.StateDir == "" {
			return false
		}
		b, err := os.ReadFile(s.soundCloudOwnerPath())
		if err != nil {
			return false
		}
		var v soundCloudOwner
		return json.Unmarshal(b, &v) == nil && (v.UserID != 0 || v.Username != "" || v.Token != "")
	case "beatport":
		return s.beatport != nil && s.beatport.Ready()
	case "applemusic":
		return s.appleMusic != nil && s.appleMusic.Ready()
	}
	return false
}

type offlineSnapshot struct {
	StreamDir   string
	ByService   map[string][]offlineTrackView
	Playlists   map[string][]offlinePlaylistView
	TotalTracks int
	TotalBytes  int64
}

type offlineGWEntry struct {
	Track providers.Track
	GWIDs []int64
}

type offlineSTMTrackMeta struct {
	Title    string
	Artist   string
	Album    string
	Duration int
	BPM      float64
}

type offlinePerfBlobs struct {
	TrackData []byte
	Overview  []byte
	Beats     []byte
	QuickCues []byte
	Loops     []byte
}

func offlineEngineDBDir() string {
	return filepath.Join(shadowDataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2")
}

func openReadOnlySQLite(dbPath string) (*sql.DB, error) {
	st, err := os.Stat(dbPath)
	if err != nil || !st.Mode().IsRegular() {
		if err == nil {
			err = fs.ErrNotExist
		}
		return nil, err
	}
	dsn := (&url.URL{Scheme: "file", Path: dbPath}).String() + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(500)"
	return sql.Open("sqlite", dsn)
}

func offlineTrackArtist(t providers.Track) string {
	if a := strings.TrimSpace(t.Artist); a != "" {
		return a
	}
	if len(t.Artists) > 0 {
		return strings.TrimSpace(strings.Join(t.Artists, ", "))
	}
	return ""
}

func (s *Server) loadOfflineGatewayMeta() (map[string]offlineGWEntry, map[string]offlineGWEntry) {
	byKey := map[string]offlineGWEntry{}
	byID := map[string]offlineGWEntry{}

	add := func(gwID int64, tr providers.Track) {
		tid := strings.TrimSpace(tr.ID)
		if tid == "" {
			return
		}
		tr.Title = strings.TrimSpace(tr.Title)
		tr.Artist = offlineTrackArtist(tr)
		tr.Album = strings.TrimSpace(tr.Album)
		tr.Key = strings.TrimSpace(tr.Key)

		merge := func(m map[string]offlineGWEntry, k string) {
			e := m[k]
			if e.Track.Title == "" && tr.Title != "" {
				e.Track.Title = tr.Title
			}
			if e.Track.Artist == "" && tr.Artist != "" {
				e.Track.Artist = tr.Artist
			}
			if e.Track.Album == "" && tr.Album != "" {
				e.Track.Album = tr.Album
			}
			if e.Track.DurationMS == 0 && tr.DurationMS > 0 {
				e.Track.DurationMS = tr.DurationMS
			}
			if e.Track.BPM == 0 && tr.BPM > 0 {
				e.Track.BPM = tr.BPM
			}
			if e.Track.Key == "" && tr.Key != "" {
				e.Track.Key = tr.Key
			}
			if e.Track.Provider == "" && isOfflineService(tr.Provider) {
				e.Track.Provider = tr.Provider
			}
			if e.Track.ID == "" {
				e.Track.ID = tid
			}
			if gwID > 0 && !slices.Contains(e.GWIDs, gwID) {
				e.GWIDs = append(e.GWIDs, gwID)
			}
			m[k] = e
		}

		if isOfflineService(tr.Provider) {
			merge(byKey, offlineTrackKey(tr.Provider, tid))
		}
		merge(byID, tid)
	}

	if s.tidal != nil {
		s.tidal.mu.Lock()
		for gwID, ref := range s.tidal.tracks {
			add(gwID, ref.track)
		}
		s.tidal.mu.Unlock()
	}

	if gwPath := filepath.Join(s.offlineStateDir(), "gateway-tracks.json"); gwPath != "" {
		if b, err := os.ReadFile(gwPath); err == nil {
			var saved savedTracks
			if json.Unmarshal(b, &saved) == nil {
				for _, r := range saved.Tracks {
					add(r.ID, r.Track)
				}
			}
		}
	}

	for k, e := range byKey {
		sort.Slice(e.GWIDs, func(i, j int) bool { return e.GWIDs[i] > e.GWIDs[j] })
		byKey[k] = e
	}
	for k, e := range byID {
		sort.Slice(e.GWIDs, func(i, j int) bool { return e.GWIDs[i] > e.GWIDs[j] })
		byID[k] = e
	}
	return byKey, byID
}

func loadOfflineSTMTrackMeta() map[int64]offlineSTMTrackMeta {
	out := map[int64]offlineSTMTrackMeta{}
	db, err := openReadOnlySQLite(filepath.Join(offlineEngineDBDir(), "stm.db"))
	if err != nil {
		return out
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	colRows, err := db.QueryContext(ctx, `PRAGMA table_info('Track')`)
	if err != nil {
		return out
	}
	cols := map[string]bool{}
	for colRows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if colRows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk) == nil {
			cols[strings.ToLower(name)] = true
		}
	}
	colRows.Close()
	if !cols["uri"] || !cols["title"] {
		return out
	}

	artistExpr := "''"
	if cols["artist"] {
		artistExpr = "COALESCE(artist, '')"
	}
	albumExpr := "''"
	if cols["album"] {
		albumExpr = "COALESCE(album, '')"
	}
	lenExpr := "0"
	if cols["length"] {
		lenExpr = "COALESCE(length, 0)"
	}
	bpmExpr := "0"
	switch {
	case cols["bpmanalyzed"] && cols["bpm"]:
		bpmExpr = "COALESCE(bpmAnalyzed, bpm, 0)"
	case cols["bpmanalyzed"]:
		bpmExpr = "COALESCE(bpmAnalyzed, 0)"
	case cols["bpm"]:
		bpmExpr = "COALESCE(bpm, 0)"
	}

	q := fmt.Sprintf(
		`SELECT COALESCE(uri, ''), COALESCE(title, ''), %s, %s, %s, %s FROM Track WHERE uri LIKE 'streaming://TIDAL/Track/%%'`,
		artistExpr, albumExpr, lenExpr, bpmExpr,
	)
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var uri, title, artist, album string
		var dur int
		var bpm float64
		if rows.Scan(&uri, &title, &artist, &album, &dur, &bpm) != nil {
			continue
		}
		rawID, ok := strings.CutPrefix(uri, "streaming://TIDAL/Track/")
		if !ok {
			continue
		}
		gwID, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil || gwID <= 0 {
			continue
		}
		out[gwID] = offlineSTMTrackMeta{
			Title:    strings.TrimSpace(title),
			Artist:   strings.TrimSpace(artist),
			Album:    strings.TrimSpace(album),
			Duration: dur,
			BPM:      bpm,
		}
	}
	return out
}

func isBareNumericAudioBase(base string) bool {
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if stem == "" {
		return false
	}
	for i := 0; i < len(stem); i++ {
		if stem[i] < '0' || stem[i] > '9' {
			return false
		}
	}
	return true
}

func isPlaceholderOfflineTitle(title, id, base string) bool {
	t := strings.TrimSpace(title)
	if t == "" {
		return true
	}
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if t == base || t == stem {
		return true
	}
	if id != "" && t == id && isBareNumericAudioBase(base) {
		return true
	}
	return false
}

func offlineSafeDir(service, id, fallbackBase string) string {
	raw := strings.TrimSpace(id)
	if raw == "" {
		raw = strings.TrimSuffix(fallbackBase, filepath.Ext(fallbackBase))
	}
	if svc := strings.TrimSpace(service); svc != "" {
		raw = svc + "-" + raw
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.TrimLeft(b.String(), ".")
	if out == "" || out == "." || out == ".." {
		sum := sha1.Sum([]byte(raw))
		return "track-" + hex.EncodeToString(sum[:8])
	}
	if len(out) > 128 {
		sum := sha1.Sum([]byte(raw))
		out = out[:111] + "-" + hex.EncodeToString(sum[:8])
	}
	return out
}

func encodeOfflineRBXA1(p offlinePerfBlobs) ([]byte, bool) {
	if len(p.TrackData) <= 4 || len(p.Overview) <= 4 || len(p.Beats) <= 4 {
		return nil, false
	}
	blobs := [][]byte{p.TrackData, p.Overview, p.Beats, p.QuickCues, p.Loops}
	total := len(offlineRBXA1Magic)
	for _, b := range blobs {
		if len(b)+4 > offlineRBXA1MaxBytes-total {
			return nil, false
		}
		total += 4 + len(b)
	}
	out := make([]byte, 0, total)
	out = append(out, offlineRBXA1Magic...)
	var sz [4]byte
	for _, b := range blobs {
		binary.LittleEndian.PutUint32(sz[:], uint32(len(b)))
		out = append(out, sz[:]...)
		out = append(out, b...)
	}
	return out, true
}

func queryPerfRow(ctx context.Context, db *sql.DB, query string, args ...any) (offlinePerfBlobs, bool) {
	var p offlinePerfBlobs
	err := db.QueryRowContext(ctx, query, args...).Scan(&p.TrackData, &p.Overview, &p.Beats, &p.QuickCues, &p.Loops)
	if err != nil {
		return offlinePerfBlobs{}, false
	}
	if len(p.TrackData) <= 4 || len(p.Overview) <= 4 || len(p.Beats) <= 4 {
		return offlinePerfBlobs{}, false
	}
	return p, true
}

func lookupOfflinePerfData(gwIDs []int64, realPath, title, artist string) (offlinePerfBlobs, bool) {
	dbDir := offlineEngineDBDir()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// 1. Primary: read-only stm.db (never require t.isAnalyzed = 1 because Engine
	// leaves isAnalyzed = 0 on analyzed stm.db streaming tracks).
	if db, err := openReadOnlySQLite(filepath.Join(dbDir, "stm.db")); err == nil {
		defer db.Close()
		for _, gwID := range gwIDs {
			if gwID <= 0 {
				continue
			}
			uri := fmt.Sprintf("streaming://TIDAL/Track/%d", gwID)
			if p, ok := queryPerfRow(ctx, db, `
				SELECT p.trackData, p.overviewWaveFormData, p.beatData, p.quickCues, p.loops
				FROM Track t
				JOIN PerformanceData p ON p.trackId = t.id
				WHERE t.uri = ?
				  AND length(p.trackData) > 4
				  AND length(p.overviewWaveFormData) > 4
				  AND length(p.beatData) > 4
				ORDER BY t.id DESC
				LIMIT 1`, uri); ok {
				return p, true
			}
		}
		if title != "" {
			if artist != "" {
				if p, ok := queryPerfRow(ctx, db, `
					SELECT p.trackData, p.overviewWaveFormData, p.beatData, p.quickCues, p.loops
					FROM Track t
					JOIN PerformanceData p ON p.trackId = t.id
					WHERE t.title = ? AND t.artist = ?
					  AND length(p.trackData) > 4
					  AND length(p.overviewWaveFormData) > 4
					  AND length(p.beatData) > 4
					ORDER BY t.id DESC
					LIMIT 1`, title, artist); ok {
					return p, true
				}
			} else {
				if p, ok := queryPerfRow(ctx, db, `
					SELECT p.trackData, p.overviewWaveFormData, p.beatData, p.quickCues, p.loops
					FROM Track t
					JOIN PerformanceData p ON p.trackId = t.id
					WHERE t.title = ? AND COALESCE(t.artist, '') = ''
					  AND length(p.trackData) > 4
					  AND length(p.overviewWaveFormData) > 4
					  AND length(p.beatData) > 4
					ORDER BY t.id DESC
					LIMIT 1`, title); ok {
					return p, true
				}
			}
		}
	}

	// 2. Fallback: read-only m.db by path basename suffix or exact (title, artist).
	if db, err := openReadOnlySQLite(filepath.Join(dbDir, "m.db")); err == nil {
		defer db.Close()
		base := filepath.Base(realPath)
		suffix := "/" + base
		suffixRunes := utf8.RuneCountInString(suffix)
		if base != "" {
			if p, ok := queryPerfRow(ctx, db, `
				SELECT p.trackData, p.overviewWaveFormData, p.beatData, p.quickCues, p.loops
				FROM Track t
				JOIN PerformanceData p ON p.trackId = t.id
				WHERE (t.path = ? OR (length(t.path) >= ? AND substr(t.path, length(t.path) - ? + 1) = ?))
				  AND length(p.trackData) > 4
				  AND length(p.overviewWaveFormData) > 4
				  AND length(p.beatData) > 4
				ORDER BY t.id DESC
				LIMIT 1`, base, suffixRunes, suffixRunes, suffix); ok {
				return p, true
			}
		}
		if title != "" {
			if artist != "" {
				if p, ok := queryPerfRow(ctx, db, `
					SELECT p.trackData, p.overviewWaveFormData, p.beatData, p.quickCues, p.loops
					FROM Track t
					JOIN PerformanceData p ON p.trackId = t.id
					WHERE t.title = ? AND t.artist = ?
					  AND length(p.trackData) > 4
					  AND length(p.overviewWaveFormData) > 4
					  AND length(p.beatData) > 4
					ORDER BY t.id DESC
					LIMIT 1`, title, artist); ok {
					return p, true
				}
			} else {
				if p, ok := queryPerfRow(ctx, db, `
					SELECT p.trackData, p.overviewWaveFormData, p.beatData, p.quickCues, p.loops
					FROM Track t
					JOIN PerformanceData p ON p.trackId = t.id
					WHERE t.title = ? AND COALESCE(t.artist, '') = ''
					  AND length(p.trackData) > 4
					  AND length(p.overviewWaveFormData) > 4
					  AND length(p.beatData) > 4
					ORDER BY t.id DESC
					LIMIT 1`, title); ok {
					return p, true
				}
			}
		}
	}

	return offlinePerfBlobs{}, false
}

func (s *Server) scanOfflineLibrary() offlineSnapshot {
	streamDir := s.offlineStreamDir()
	snap := offlineSnapshot{
		StreamDir: streamDir,
		ByService: map[string][]offlineTrackView{},
		Playlists: map[string][]offlinePlaylistView{},
	}

	s.offline.mu.Lock()
	store := s.loadOfflineStoreLocked()
	activeCopy := make(map[string]bool, len(s.offline.active))
	for k, v := range s.offline.active {
		activeCopy[k] = v
	}
	s.offline.mu.Unlock()

	gwByKey, gwByID := s.loadOfflineGatewayMeta()

	// Resolve real streamDir if it exists on disk.
	type diskFile struct {
		path string
		base string
		info os.FileInfo
	}
	filesByBase := map[string]diskFile{}
	filesByPath := map[string]diskFile{}
	if entries, err := os.ReadDir(streamDir); err == nil {
		for _, ent := range entries {
			if ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
				continue
			}
			ext := strings.ToLower(filepath.Ext(ent.Name()))
			if _, ok := offlineAudioExts[ext]; !ok {
				continue
			}
			realPath, info, err := resolveOfflineFilePath(streamDir, filepath.Join(streamDir, ent.Name()))
			if err != nil || info.Size() == 0 {
				continue
			}
			df := diskFile{path: realPath, base: filepath.Base(realPath), info: info}
			filesByBase[df.base] = df
			filesByPath[df.path] = df
		}
	}

	// Read .sources.json (maps "provider:id" -> filename) if present.
	sourcesMap := map[string]string{}
	if b, err := os.ReadFile(filepath.Join(streamDir, sourcesFile)); err == nil {
		_ = json.Unmarshal(b, &sourcesMap)
		delete(sourcesMap, sourcesRootKey)
	}

	// Index store metadata by path/base and collect files claimed by non-Deezer services
	// so Deemix backing files (e.g. NetEase/Spotify -> <deezerId>.flac) never duplicate under Deezer.
	storeByPath := map[string]offlineTrackRec{}
	storeByBase := map[string]offlineTrackRec{}
	nonDeezerClaimedPaths := map[string]bool{}
	resolveRecFile := func(rec offlineTrackRec) (diskFile, bool) {
		if rec.Path != "" {
			if d, ok := filesByPath[rec.Path]; ok {
				return d, true
			}
			if d, ok := filesByBase[filepath.Base(rec.Path)]; ok {
				return d, true
			}
		}
		if name := sourcesMap[offlineTrackKey(rec.Service, rec.ID)]; name != "" {
			if d, ok := filesByBase[filepath.Base(name)]; ok {
				return d, true
			}
		}
		return diskFile{}, false
	}
	for _, rec := range store.Tracks {
		if !isOfflineService(rec.Service) || !isSafeOfflineID(rec.ID) {
			continue
		}
		df, ok := resolveRecFile(rec)
		if !ok {
			continue
		}
		if rec.Service != "deezer" {
			nonDeezerClaimedPaths[df.path] = true
		}
		if prev, exists := storeByPath[df.path]; !exists || (isPlaceholderOfflineTitle(prev.Title, prev.ID, df.base) && !isPlaceholderOfflineTitle(rec.Title, rec.ID, df.base)) {
			storeByPath[df.path] = rec
			storeByBase[df.base] = rec
		}
	}
	for k, name := range sourcesMap {
		svc, id, ok := strings.Cut(k, ":")
		if !ok || !isOfflineService(svc) || !isSafeOfflineID(id) || svc == "deezer" {
			continue
		}
		if df, exists := filesByBase[filepath.Base(name)]; exists {
			nonDeezerClaimedPaths[df.path] = true
		}
	}

	var stmLoaded bool
	var stmMeta map[int64]offlineSTMTrackMeta
	getSTMMeta := func() map[int64]offlineSTMTrackMeta {
		if !stmLoaded {
			stmLoaded = true
			stmMeta = loadOfflineSTMTrackMeta()
		}
		return stmMeta
	}

	// Track entries keyed by "<service>:<id>".
	tracksByKey := map[string]offlineTrackView{}
	usedFiles := map[string]bool{}
	uniqueCountedPaths := map[string]int64{}

	buildTrack := func(svc, id string, df diskFile, rec *offlineTrackRec) (offlineTrackView, bool) {
		key := offlineTrackKey(svc, id)
		tv := offlineTrackView{
			ID:        id,
			Service:   svc,
			Format:    formatLabelForPath(df.path),
			SizeBytes: df.info.Size(),
			Path:      df.path,
			Cached:    true,
		}
		applyRec := func(r offlineTrackRec) {
			if tv.Title == "" && !isPlaceholderOfflineTitle(r.Title, r.ID, df.base) {
				tv.Title = strings.TrimSpace(r.Title)
			}
			if tv.Artist == "" {
				tv.Artist = strings.TrimSpace(r.Artist)
			}
			if tv.Album == "" {
				tv.Album = strings.TrimSpace(r.Album)
			}
			if tv.Duration == 0 && r.Duration > 0 {
				tv.Duration = r.Duration
			}
			if tv.BPM == 0 && r.BPM > 0 {
				tv.BPM = r.BPM
			}
			if tv.Key == "" && r.Key != "" {
				tv.Key = r.Key
			}
			if tv.ArtURL == "" && r.ArtURL != "" && !isPlaceholderOfflineTitle(r.Title, r.ID, df.base) {
				tv.ArtURL = r.ArtURL
			}
		}
		if rec != nil {
			applyRec(*rec)
		}
		if r, ok := storeByPath[df.path]; ok {
			applyRec(r)
		} else if r, ok := storeByBase[df.base]; ok {
			applyRec(r)
		}

		var gwIDs []int64
		applyGW := func(e offlineGWEntry) {
			gm := e.Track
			if tv.Title == "" && !isPlaceholderOfflineTitle(gm.Title, id, df.base) {
				tv.Title = strings.TrimSpace(gm.Title)
			}
			if tv.Artist == "" {
				tv.Artist = offlineTrackArtist(gm)
			}
			if tv.Album == "" {
				tv.Album = strings.TrimSpace(gm.Album)
			}
			if tv.Duration == 0 && gm.DurationMS > 0 {
				tv.Duration = int(gm.DurationMS / 1000)
			}
			if tv.BPM == 0 && gm.BPM > 0 {
				tv.BPM = gm.BPM
			}
			if tv.Key == "" && gm.Key != "" {
				tv.Key = gm.Key
			}
			for _, gid := range e.GWIDs {
				if !slices.Contains(gwIDs, gid) {
					gwIDs = append(gwIDs, gid)
				}
			}
		}
		if e, ok := gwByKey[key]; ok {
			applyGW(e)
		}
		if e, ok := gwByID[id]; ok {
			applyGW(e)
		}

		if (tv.Title == "" || tv.Artist == "" || tv.Duration == 0 || tv.BPM == 0) && len(gwIDs) > 0 {
			sm := getSTMMeta()
			for _, gid := range gwIDs {
				m, ok := sm[gid]
				if !ok {
					continue
				}
				if tv.Title == "" && !isPlaceholderOfflineTitle(m.Title, id, df.base) {
					tv.Title = m.Title
				}
				if tv.Artist == "" && m.Artist != "" {
					tv.Artist = m.Artist
				}
				if tv.Album == "" && m.Album != "" {
					tv.Album = m.Album
				}
				if tv.Duration == 0 && m.Duration > 0 {
					tv.Duration = m.Duration
				}
				if tv.BPM == 0 && m.BPM > 0 {
					tv.BPM = m.BPM
				}
			}
		}

		if tv.Title == "" || tv.Artist == "" || tv.Duration == 0 {
			tags := readBasicAudioTags(df.path)
			if tv.Title == "" && !isPlaceholderOfflineTitle(tags.Title, id, df.base) {
				tv.Title = tags.Title
			}
			if tv.Artist == "" && tags.Artist != "" {
				tv.Artist = tags.Artist
			}
			if tv.Album == "" && tags.Album != "" {
				tv.Album = tags.Album
			}
			if tv.Duration == 0 && tags.Duration > 0 {
				tv.Duration = tags.Duration
			}
		}

		hasRealTitle := strings.TrimSpace(tv.Title) != ""
		if tv.Title == "" {
			if rec != nil && strings.TrimSpace(rec.Title) != "" {
				tv.Title = strings.TrimSpace(rec.Title)
			} else {
				tv.Title = strings.TrimSuffix(df.base, filepath.Ext(df.base))
			}
		}
		if tv.ArtURL == "" {
			tv.ArtURL = buildOfflineArtURL(tv.Title, tv.Artist)
		}
		return tv, hasRealTitle
	}

	commitTrack := func(svc, id string, df diskFile, tv offlineTrackView) {
		key := offlineTrackKey(svc, id)
		tracksByKey[key] = tv
		usedFiles[df.path] = true
		uniqueCountedPaths[df.path] = df.info.Size()
	}

	// 1. Reconcile recorded offline-library.json tracks against files still on disk.
	for _, rec := range store.Tracks {
		if !isOfflineService(rec.Service) || !isSafeOfflineID(rec.ID) {
			continue
		}
		df, found := resolveRecFile(rec)
		if !found {
			continue
		}
		if rec.Service == "deezer" && nonDeezerClaimedPaths[df.path] && isPlaceholderOfflineTitle(rec.Title, rec.ID, df.base) {
			continue
		}
		r := rec
		tv, _ := buildTrack(rec.Service, rec.ID, df, &r)
		commitTrack(rec.Service, rec.ID, df, tv)
	}

	// 2. Discover files referenced by .sources.json not yet in offline-library.json.
	for k, name := range sourcesMap {
		svc, id, ok := strings.Cut(k, ":")
		if !ok || !isOfflineService(svc) || !isSafeOfflineID(id) {
			continue
		}
		if _, exists := tracksByKey[offlineTrackKey(svc, id)]; exists {
			continue
		}
		df, exists := filesByBase[filepath.Base(name)]
		if !exists {
			continue
		}
		if svc == "deezer" && nonDeezerClaimedPaths[df.path] {
			continue
		}
		tv, _ := buildTrack(svc, id, df, nil)
		commitTrack(svc, id, df, tv)
	}

	// 3. Synthesize entries for any remaining cached files in Stream/.
	for _, df := range filesByPath {
		if usedFiles[df.path] {
			continue
		}
		svc, id, ok := inferServiceFromFilename(df.base)
		if !ok {
			continue
		}
		if _, exists := tracksByKey[offlineTrackKey(svc, id)]; exists {
			continue
		}
		tv, hasRealTitle := buildTrack(svc, id, df, nil)
		if svc == "deezer" && isBareNumericAudioBase(df.base) && !hasRealTitle {
			continue
		}
		commitTrack(svc, id, df, tv)
	}

	// Group by service and sort deterministically.
	for _, tv := range tracksByKey {
		snap.ByService[tv.Service] = append(snap.ByService[tv.Service], tv)
	}
	for svc := range snap.ByService {
		list := snap.ByService[svc]
		sort.Slice(list, func(i, j int) bool {
			li := strings.ToLower(list[i].Title)
			lj := strings.ToLower(list[j].Title)
			if li != lj {
				return li < lj
			}
			return list[i].ID < list[j].ID
		})
		snap.ByService[svc] = list
	}

	// Build playlist summaries per service.
	for _, pl := range store.Playlists {
		if !isOfflineService(pl.Service) || !isSafeOfflineID(pl.ID) {
			continue
		}
		cachedCount := 0
		for _, tid := range pl.TrackIDs {
			if _, ok := tracksByKey[offlineTrackKey(pl.Service, tid)]; ok {
				cachedCount++
			}
		}
		downloading := activeCopy[offlinePlaylistKey(pl.Service, pl.ID)]
		snap.Playlists[pl.Service] = append(snap.Playlists[pl.Service], offlinePlaylistView{
			ID:          pl.ID,
			Name:        pl.Name,
			TrackCount:  len(pl.TrackIDs),
			CachedCount: cachedCount,
			Downloading: downloading,
		})
	}
	for svc := range snap.Playlists {
		pls := snap.Playlists[svc]
		sort.Slice(pls, func(i, j int) bool {
			li := strings.ToLower(pls[i].Name)
			lj := strings.ToLower(pls[j].Name)
			if li != lj {
				return li < lj
			}
			return pls[i].ID < pls[j].ID
		})
		snap.Playlists[svc] = pls
	}

	snap.TotalTracks = len(uniqueCountedPaths)
	for _, sz := range uniqueCountedPaths {
		snap.TotalBytes += sz
	}
	return snap
}

func (s *Server) handleOfflineOverview(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRequest(r) {
		fail(w, http.StatusForbidden, errors.New("offline library is local to the deck"))
		return
	}
	snap := s.scanOfflineLibrary()

	s.uiMu.Lock()
	ui := s.loadUI()
	s.uiMu.Unlock()

	services := make([]offlineServiceView, 0, len(offlineServiceDefs))
	for _, def := range offlineServiceDefs {
		tracks := snap.ByService[def.ID]
		playlists := snap.Playlists[def.ID]
		loggedIn := s.offlineServiceLoggedIn(def.ID)
		if def.ID == "tidal" && !loggedIn && len(tracks) == 0 && len(playlists) == 0 {
			continue
		}
		var svcBytes int64
		for _, t := range tracks {
			svcBytes += t.SizeBytes
		}
		if playlists == nil {
			playlists = []offlinePlaylistView{}
		}
		services = append(services, offlineServiceView{
			ID:            def.ID,
			Name:          def.Name,
			Enabled:       slices.Contains(ui.Sources, def.ID),
			LoggedIn:      loggedIn,
			TrackCount:    len(tracks),
			PlaylistCount: len(playlists),
			TotalBytes:    svcBytes,
			Playlists:     playlists,
		})
	}
	respond(w, offlineOverviewResp{
		Services:    services,
		TotalTracks: snap.TotalTracks,
		TotalBytes:  snap.TotalBytes,
		StreamDir:   snap.StreamDir,
	})
}

func (s *Server) handleOfflineTracks(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRequest(r) {
		fail(w, http.StatusForbidden, errors.New("offline library is local to the deck"))
		return
	}
	q := r.URL.Query()
	svc := strings.TrimSpace(q.Get("service"))
	if !isOfflineService(svc) {
		fail(w, http.StatusBadRequest, errors.New("unknown or missing service"))
		return
	}
	playlistID := strings.TrimSpace(q.Get("playlist"))
	if playlistID != "" && !isSafeOfflineID(playlistID) {
		fail(w, http.StatusBadRequest, errors.New("invalid playlist id"))
		return
	}

	snap := s.scanOfflineLibrary()
	tracks := snap.ByService[svc]
	if tracks == nil {
		tracks = []offlineTrackView{}
	}

	if playlistID != "" {
		s.offline.mu.Lock()
		store := s.loadOfflineStoreLocked()
		pl, ok := store.Playlists[offlinePlaylistKey(svc, playlistID)]
		s.offline.mu.Unlock()
		if !ok {
			fail(w, http.StatusNotFound, errors.New("offline playlist not found"))
			return
		}
		byID := make(map[string]offlineTrackView, len(tracks))
		for _, t := range tracks {
			byID[t.ID] = t
		}
		filtered := make([]offlineTrackView, 0, len(pl.TrackIDs))
		for _, tid := range pl.TrackIDs {
			if tv, exists := byID[tid]; exists {
				filtered = append(filtered, tv)
			}
		}
		tracks = filtered
	}

	respond(w, offlineTracksResp{
		Service:   svc,
		Playlist:  playlistID,
		StreamDir: snap.StreamDir,
		Tracks:    tracks,
	})
}

func (s *Server) handleOfflineRemove(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRequest(r) {
		fail(w, http.StatusForbidden, errors.New("offline library is local to the deck"))
		return
	}
	var req offlineRemoveReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, errors.New("invalid JSON request"))
		return
	}
	req.Service = strings.TrimSpace(req.Service)
	req.ID = strings.TrimSpace(req.ID)
	req.Path = strings.TrimSpace(req.Path)

	streamDir := s.offlineStreamDir()
	var targets []string
	var removeKeys []string

	switch {
	case req.All:
		if !isOfflineService(req.Service) {
			fail(w, http.StatusBadRequest, errors.New("valid service is required when all=true"))
			return
		}
		snap := s.scanOfflineLibrary()
		for _, t := range snap.ByService[req.Service] {
			targets = append(targets, t.Path)
			removeKeys = append(removeKeys, offlineTrackKey(req.Service, t.ID))
		}
	case req.Path != "":
		realPath, _, err := resolveOfflineFilePath(streamDir, req.Path)
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		targets = append(targets, realPath)
		if isOfflineService(req.Service) && isSafeOfflineID(req.ID) {
			removeKeys = append(removeKeys, offlineTrackKey(req.Service, req.ID))
		}
	case req.Service != "" && req.ID != "":
		if !isOfflineService(req.Service) || !isSafeOfflineID(req.ID) {
			fail(w, http.StatusBadRequest, errors.New("invalid service or track id"))
			return
		}
		snap := s.scanOfflineLibrary()
		for _, t := range snap.ByService[req.Service] {
			if t.ID == req.ID {
				targets = append(targets, t.Path)
				break
			}
		}
		removeKeys = append(removeKeys, offlineTrackKey(req.Service, req.ID))
		if len(targets) == 0 {
			fail(w, http.StatusNotFound, errors.New("cached track not found"))
			return
		}
	default:
		fail(w, http.StatusBadRequest, errors.New("specify service+id, path, or service with all=true"))
		return
	}

	removedPaths := map[string]bool{}
	var removed int
	var freed int64
	var rootReal string
	if rr, err := filepath.EvalSymlinks(streamDir); err == nil {
		if abs, err := filepath.Abs(rr); err == nil {
			rootReal = abs
		}
	}

	if len(targets) > 0 {
		if rootReal == "" {
			fail(w, http.StatusInternalServerError, errors.New("offline: stream directory unavailable"))
			return
		}
		root, err := os.OpenRoot(rootReal)
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		defer root.Close()
		for _, cand := range targets {
			realPath, st, err := resolveOfflineFilePath(rootReal, cand)
			if err != nil {
				continue
			}
			if removedPaths[realPath] {
				continue
			}
			rel, err := filepath.Rel(rootReal, realPath)
			if err != nil || !filepath.IsLocal(rel) {
				continue
			}
			sz := st.Size()
			if err := root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
				fail(w, http.StatusInternalServerError, err)
				return
			}
			removedPaths[realPath] = true
			removed++
			freed += sz
			if s.jobs != nil {
				s.jobs.forgetCachedPath(realPath)
			}
		}
	}

	cleanupDirs := map[string]bool{}
	addCleanupKey := func(k string) {
		if svc, id, ok := strings.Cut(k, ":"); ok && isOfflineService(svc) && isSafeOfflineID(id) {
			cleanupDirs[offlineSafeDir(svc, id, "")] = true
		}
	}
	for _, k := range removeKeys {
		addCleanupKey(k)
	}
	for p := range removedPaths {
		base := filepath.Base(p)
		if svc, id, ok := inferServiceFromFilename(base); ok {
			cleanupDirs[offlineSafeDir(svc, id, base)] = true
		}
	}

	s.offline.mu.Lock()
	store := s.loadOfflineStoreLocked()
	for _, k := range removeKeys {
		delete(store.Tracks, k)
	}
	for k, rec := range store.Tracks {
		if removedPaths[rec.Path] {
			addCleanupKey(k)
			delete(store.Tracks, k)
		}
	}
	if req.All && isOfflineService(req.Service) {
		for k, rec := range store.Tracks {
			if rec.Service == req.Service {
				addCleanupKey(k)
				delete(store.Tracks, k)
			}
		}
		for pk, pl := range store.Playlists {
			if pl.Service == req.Service {
				delete(store.Playlists, pk)
			}
		}
	}
	err := s.saveOfflineStoreLocked(store)
	s.offline.mu.Unlock()
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}

	// Clean up prepared hardlink + .analysis directories inside <streamDir>/Offline/<safeDir>.
	if rootReal != "" && (len(cleanupDirs) > 0 || (req.All && isOfflineService(req.Service))) {
		s.offline.prepMu.Lock()
		if root, err := os.OpenRoot(rootReal); err == nil {
			for dirName := range cleanupDirs {
				rel := filepath.Join(offlinePreparedSubdir, dirName)
				if filepath.IsLocal(rel) {
					_ = root.RemoveAll(rel)
				}
			}
			if req.All && isOfflineService(req.Service) {
				prefix := req.Service + "-"
				if entries, err := os.ReadDir(filepath.Join(rootReal, offlinePreparedSubdir)); err == nil {
					for _, ent := range entries {
						if strings.HasPrefix(ent.Name(), prefix) {
							rel := filepath.Join(offlinePreparedSubdir, ent.Name())
							if filepath.IsLocal(rel) {
								_ = root.RemoveAll(rel)
							}
						}
					}
				}
			}
			_ = root.Close()
		}
		s.offline.prepMu.Unlock()
	}

	respond(w, offlineRemoveResp{
		OK:         true,
		Removed:    removed,
		FreedBytes: freed,
	})
}

func (s *Server) handleOfflinePrepare(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRequest(r) {
		fail(w, http.StatusForbidden, errors.New("offline library is local to the deck"))
		return
	}
	var req offlinePrepareReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, errors.New("invalid JSON request"))
		return
	}
	req.Service = strings.TrimSpace(req.Service)
	req.ID = strings.TrimSpace(req.ID)
	req.Path = strings.TrimSpace(req.Path)

	if req.Service != "" && !isOfflineService(req.Service) {
		fail(w, http.StatusBadRequest, errors.New("unknown service"))
		return
	}
	if req.ID != "" && !isSafeOfflineID(req.ID) {
		fail(w, http.StatusBadRequest, errors.New("invalid track id"))
		return
	}

	streamDir := s.offlineStreamDir()
	candidate := req.Path
	if candidate == "" {
		if req.Service == "" || req.ID == "" {
			fail(w, http.StatusBadRequest, errors.New("path or service+id is required"))
			return
		}
		snap := s.scanOfflineLibrary()
		for _, t := range snap.ByService[req.Service] {
			if t.ID == req.ID {
				candidate = t.Path
				break
			}
		}
		if candidate == "" {
			fail(w, http.StatusNotFound, errors.New("cached track not found"))
			return
		}
	}

	realPath, realSt, err := resolveOfflineFilePath(streamDir, candidate)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	ext := filepath.Ext(realPath)
	if _, ok := offlineAudioExts[strings.ToLower(ext)]; !ok {
		fail(w, http.StatusBadRequest, errors.New("offline: unsupported audio format"))
		return
	}
	base := filepath.Base(realPath)

	// 1. Resolve real title, artist, album, service, id, and gateway IDs from all local read-only sources.
	s.offline.mu.Lock()
	store := s.loadOfflineStoreLocked()
	s.offline.mu.Unlock()

	svc := req.Service
	id := req.ID
	if svc == "" || id == "" {
		for _, rec := range store.Tracks {
			if rec.Path == realPath || filepath.Base(rec.Path) == base {
				if svc == "" && isOfflineService(rec.Service) {
					svc = rec.Service
				}
				if id == "" && isSafeOfflineID(rec.ID) {
					id = rec.ID
				}
				if svc != "" && svc != "deezer" && id != "" {
					break
				}
			}
		}
	}
	if svc == "" || id == "" {
		if b, err := os.ReadFile(filepath.Join(streamDir, sourcesFile)); err == nil {
			sourcesMap := map[string]string{}
			if json.Unmarshal(b, &sourcesMap) == nil {
				delete(sourcesMap, sourcesRootKey)
				var fallbackSvc, fallbackID string
				for k, name := range sourcesMap {
					if filepath.Base(name) != base {
						continue
					}
					s2, id2, ok := strings.Cut(k, ":")
					if !ok || !isOfflineService(s2) || !isSafeOfflineID(id2) {
						continue
					}
					if s2 != "deezer" {
						if svc == "" {
							svc = s2
						}
						if id == "" {
							id = id2
						}
						break
					}
					fallbackSvc, fallbackID = s2, id2
				}
				if svc == "" {
					svc = fallbackSvc
				}
				if id == "" {
					id = fallbackID
				}
			}
		}
	}
	if svc == "" || id == "" {
		if s2, id2, ok := inferServiceFromFilename(base); ok {
			if svc == "" {
				svc = s2
			}
			if id == "" {
				id = id2
			}
		}
	}

	var title, artist, album string
	applyMeta := func(t, a, al string) {
		if title == "" && !isPlaceholderOfflineTitle(t, id, base) {
			title = strings.TrimSpace(t)
		}
		if artist == "" && strings.TrimSpace(a) != "" {
			artist = strings.TrimSpace(a)
		}
		if album == "" && strings.TrimSpace(al) != "" {
			album = strings.TrimSpace(al)
		}
	}

	if svc != "" && id != "" {
		if rec, ok := store.Tracks[offlineTrackKey(svc, id)]; ok {
			applyMeta(rec.Title, rec.Artist, rec.Album)
		}
	}
	for _, rec := range store.Tracks {
		if rec.Path == realPath || filepath.Base(rec.Path) == base {
			applyMeta(rec.Title, rec.Artist, rec.Album)
		}
	}

	tags := readBasicAudioTags(realPath)
	applyMeta(tags.Title, tags.Artist, tags.Album)

	gwByKey, gwByID := s.loadOfflineGatewayMeta()
	var gwIDs []int64
	collectGW := func(e offlineGWEntry) {
		applyMeta(e.Track.Title, e.Track.Artist, e.Track.Album)
		for _, gid := range e.GWIDs {
			if !slices.Contains(gwIDs, gid) {
				gwIDs = append(gwIDs, gid)
			}
		}
	}
	if svc != "" && id != "" {
		if e, ok := gwByKey[offlineTrackKey(svc, id)]; ok {
			collectGW(e)
		}
	}
	if id != "" {
		if e, ok := gwByID[id]; ok {
			collectGW(e)
		}
	}
	if (title == "" || artist == "" || album == "") && len(gwIDs) > 0 {
		sm := loadOfflineSTMTrackMeta()
		for _, gid := range gwIDs {
			if m, ok := sm[gid]; ok {
				applyMeta(m.Title, m.Artist, m.Album)
			}
		}
	}

	// 2. Embed real metadata tags in place so Engine reads proper TITLE/ARTIST/ALBUM.
	if title != "" {
		if _, err := deemixclient.TagInPlace(realPath, title, artist, album); err != nil {
			log.Printf("offline: tag in place failed for %s: %v", base, err)
		} else if st2, err := os.Stat(realPath); err == nil {
			realSt = st2
		}
	}

	// 3. Create deterministic 0-extra-space hardlink in <streamDir>/Offline/<safeDir>/<fileName><ext>.
	rootReal, err := filepath.EvalSymlinks(streamDir)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	rootReal, err = filepath.Abs(rootReal)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}

	safeDir := offlineSafeDir(svc, id, base)
	fileName := stemsFileName(artist, title, ext+".analysis")
	if fileName == "" && title != "" {
		fileName = stemsFileName("", title, ext+".analysis")
	}
	if fileName == "" {
		fileName = strings.TrimLeft(strings.TrimSuffix(base, ext), ".")
	}
	if fileName == "" || fileName == "." || fileName == ".." {
		fileName = safeDir
	}
	preparedName := fileName + ext
	safeRelDir := filepath.Join(offlinePreparedSubdir, safeDir)
	safeDirPath := filepath.Join(rootReal, safeRelDir)
	preparedPath := filepath.Join(safeDirPath, preparedName)

	linked := false
	hasAnalysis := false
	s.offline.prepMu.Lock()
	defer s.offline.prepMu.Unlock()

	relSrc, relErr := filepath.Rel(rootReal, realPath)
	var dirRoot *os.Root
	if relErr != nil || relSrc == "" || relSrc == "." || strings.HasPrefix(relSrc, "..") {
		log.Printf("offline: relative path fallback for %s: %v", base, relErr)
		preparedPath = realPath
	} else if root, rErr := os.OpenRoot(rootReal); rErr != nil {
		log.Printf("offline: open root fallback for %s: %v", safeDir, rErr)
		preparedPath = realPath
	} else {
		defer root.Close()
		var openErr error
		dirRoot, openErr = openOfflinePrepareDirRoot(root, safeDir)
		if openErr != nil {
			log.Printf("offline: prepare dir fallback for %s: %v", safeDir, openErr)
			preparedPath = realPath
		} else {
			defer dirRoot.Close()
			if prepSt, statErr := dirRoot.Lstat(preparedName); statErr == nil && prepSt.Mode().IsRegular() && os.SameFile(realSt, prepSt) {
				linked = true
				cleanOfflineDirRoot(dirRoot, preparedName, preparedName+".analysis")
			} else {
				cleanOfflineDirRoot(dirRoot, "", "")
				if linkErr := root.Link(relSrc, filepath.Join(safeRelDir, preparedName)); linkErr == nil {
					linked = true
				} else {
					log.Printf("offline: hardlink fallback for %s: %v", base, linkErr)
					preparedPath = realPath
				}
			}
		}
	}

	// 4. Write zero-reanalysis RBXA1 sidecar (<preparedPath>.analysis) when PerformanceData exists.
	if linked && dirRoot != nil {
		sidecarName := preparedName + ".analysis"
		if perf, ok := lookupOfflinePerfData(gwIDs, realPath, title, artist); ok {
			if rbxa1, ok := encodeOfflineRBXA1(perf); ok {
				if st, err := dirRoot.Lstat(sidecarName); err == nil && st.Mode().IsRegular() {
					if old, err := dirRoot.ReadFile(sidecarName); err == nil && bytes.Equal(old, rbxa1) {
						hasAnalysis = true
					}
				}
				if !hasAnalysis {
					if err := writeAtomicInRoot(dirRoot, sidecarName, rbxa1); err == nil {
						hasAnalysis = true
					} else {
						log.Printf("offline: write analysis sidecar failed for %s: %v", sidecarName, err)
					}
				}
			}
		} else {
			_ = dirRoot.Remove(sidecarName)
		}
	}

	respond(w, offlinePrepareResp{
		OK:          true,
		Path:        preparedPath,
		Title:       title,
		Artist:      artist,
		HasAnalysis: hasAnalysis,
	})
}

// openOfflinePrepareDirRoot opens <root>/Offline/<safeDir> as a confined *os.Root,
// rejecting symlinks at either directory level so prepare writes can never escape root.
func openOfflinePrepareDirRoot(root *os.Root, safeDir string) (*os.Root, error) {
	if st, err := root.Lstat(offlinePreparedSubdir); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return nil, errors.New("offline prepare root is not a real directory")
		}
	} else if os.IsNotExist(err) {
		if mkErr := root.Mkdir(offlinePreparedSubdir, 0o755); mkErr != nil && !os.IsExist(mkErr) {
			return nil, mkErr
		}
	} else {
		return nil, err
	}
	offlineRoot, err := root.OpenRoot(offlinePreparedSubdir)
	if err != nil {
		return nil, err
	}
	defer offlineRoot.Close()

	if st, err := offlineRoot.Lstat(safeDir); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return nil, errors.New("offline prepare subdir is not a real directory")
		}
	} else if os.IsNotExist(err) {
		if mkErr := offlineRoot.Mkdir(safeDir, 0o755); mkErr != nil && !os.IsExist(mkErr) {
			return nil, mkErr
		}
	} else {
		return nil, err
	}
	return offlineRoot.OpenRoot(safeDir)
}

func cleanOfflineDirRoot(dirRoot *os.Root, keepA, keepB string) {
	f, err := dirRoot.Open(".")
	if err != nil {
		return
	}
	entries, _ := f.ReadDir(-1)
	_ = f.Close()
	for _, ent := range entries {
		name := ent.Name()
		if name == keepA || name == keepB {
			continue
		}
		_ = dirRoot.Remove(name)
	}
}

func writeAtomicInRoot(dirRoot *os.Root, name string, data []byte) error {
	tmp := "." + name + ".tmp"
	_ = dirRoot.Remove(tmp)
	f, err := dirRoot.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil {
		_ = dirRoot.Remove(tmp)
		return werr
	}
	if cerr != nil {
		_ = dirRoot.Remove(tmp)
		return cerr
	}
	if err := dirRoot.Rename(tmp, name); err != nil {
		_ = dirRoot.Remove(tmp)
		return err
	}
	return nil
}

func (s *Server) handleOfflineDownload(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRequest(r) {
		fail(w, http.StatusForbidden, errors.New("offline library is local to the deck"))
		return
	}
	var req offlineDownloadReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 512<<10)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, errors.New("invalid JSON request"))
		return
	}
	req.Service = strings.TrimSpace(req.Service)
	req.PlaylistID = strings.TrimSpace(req.PlaylistID)
	req.PlaylistName = strings.TrimSpace(req.PlaylistName)
	if !isOfflineService(req.Service) || req.Service == "tidal" {
		fail(w, http.StatusBadRequest, errors.New("unsupported service for offline download"))
		return
	}
	if !isSafeOfflineID(req.PlaylistID) {
		fail(w, http.StatusBadRequest, errors.New("invalid playlistId"))
		return
	}
	if req.PlaylistName == "" {
		req.PlaylistName = req.PlaylistID
	}
	if len(req.Tracks) == 0 {
		fail(w, http.StatusBadRequest, errors.New("tracks list is required"))
		return
	}
	if len(req.Tracks) > offlineMaxDownloadTracks {
		req.Tracks = req.Tracks[:offlineMaxDownloadTracks]
	}

	tracks := make([]providers.Track, 0, len(req.Tracks))
	trackIDs := make([]string, 0, len(req.Tracks))
	seen := map[string]bool{}
	for _, rt := range req.Tracks {
		tid := strings.TrimSpace(rt.ID)
		if !isSafeOfflineID(tid) || seen[tid] {
			continue
		}
		seen[tid] = true
		durMS := rt.DurationMS
		if durMS == 0 && rt.Duration > 0 {
			durMS = int64(rt.Duration) * 1000
		}
		tracks = append(tracks, providers.Track{
			ID:         tid,
			Title:      strings.TrimSpace(rt.Title),
			Artist:     strings.TrimSpace(rt.Artist),
			Album:      strings.TrimSpace(rt.Album),
			DurationMS: durMS,
			Provider:   req.Service,
			BPM:        rt.BPM,
			Key:        strings.TrimSpace(rt.Key),
			ISRC:       strings.TrimSpace(rt.ISRC),
			CoverURL:   strings.TrimSpace(rt.CoverURL),
		})
		trackIDs = append(trackIDs, tid)
	}
	if len(tracks) == 0 {
		fail(w, http.StatusBadRequest, errors.New("no valid tracks to download"))
		return
	}

	plKey := offlinePlaylistKey(req.Service, req.PlaylistID)

	s.offline.mu.Lock()
	store := s.loadOfflineStoreLocked()
	store.Playlists[plKey] = offlinePlaylistRec{
		ID:        req.PlaylistID,
		Service:   req.Service,
		Name:      req.PlaylistName,
		TrackIDs:  trackIDs,
		UpdatedAt: time.Now().Unix(),
	}
	saveErr := s.saveOfflineStoreLocked(store)
	alreadyActive := s.offline.active[plKey]
	if saveErr == nil && !alreadyActive && s.jobs != nil {
		s.offline.active[plKey] = true
		s.offline.wg.Add(1)
	}
	s.offline.mu.Unlock()
	if saveErr != nil {
		fail(w, http.StatusInternalServerError, saveErr)
		return
	}
	if s.jobs == nil {
		fail(w, http.StatusServiceUnavailable, errors.New("download pipeline unavailable"))
		return
	}
	if alreadyActive {
		respond(w, offlineDownloadResp{OK: true, PlaylistID: req.PlaylistID, Queued: len(tracks), Active: true})
		return
	}

	go s.runOfflinePlaylistDownload(plKey, tracks)
	respond(w, offlineDownloadResp{OK: true, PlaylistID: req.PlaylistID, Queued: len(tracks), Active: true})
}

func (s *Server) runOfflinePlaylistDownload(plKey string, tracks []providers.Track) {
	defer func() {
		s.offline.mu.Lock()
		delete(s.offline.active, plKey)
		s.offline.mu.Unlock()
		s.offline.wg.Done()
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-s.closed:
			cancel()
		case <-ctx.Done():
		}
	}()

	var wg sync.WaitGroup
loop:
	for _, tr := range tracks {
		select {
		case <-ctx.Done():
			break loop
		case s.offline.sem <- struct{}{}:
		}
		if ctx.Err() != nil {
			<-s.offline.sem
			break loop
		}
		wg.Add(1)
		t := tr
		go func() {
			defer func() {
				<-s.offline.sem
				wg.Done()
			}()
			tctx, tcancel := context.WithTimeout(ctx, 2*time.Minute)
			defer tcancel()
			if p, err := s.jobs.FetchNoImport(tctx, t); err == nil && p != "" {
				s.recordOfflineTrack(t, p)
			}
		}()
	}
	wg.Wait()
}
