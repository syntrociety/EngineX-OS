package webui

// The patched Engine sends its built-in TidalAPI requests to
// http://127.0.0.1:8080/v1/ and /au//. This gateway answers them with the
// playlists of the logged-in NetEase/Spotify/Deezer sessions, so the deck's
// native TIDAL browser plays them. Audio comes from the Deemix pipeline.

import (
	"bytes"
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Cd1s/EngineX-OS/internal/migration"
	"hash/crc32"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/compat"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/providers"
	"github.com/google/uuid"
)

const hintPlaylist = "00000000-0000-5000-8000-000000005000"
const listNoticeProvider = "enginex-list-status"

func (g *tidalGateway) incompleteMessage(provider string, err error) (string, string) {
	title, hint := "List incomplete", "Wait a few seconds, then go back and reopen to retry."
	action, login := "go back and reopen to retry", "sign in again"
	g.s.uiMu.Lock()
	lang := g.s.loadUI().Language
	g.s.uiMu.Unlock()
	switch lang {
	case "zh-Hans":
		title, hint = "列表未完成", "请稍等几秒，然后返回并重新打开列表。"
		action, login = "返回后重新打开重试", "请重新登录"
	case "zh-Hant":
		title, hint = "清單未完成", "請稍等幾秒，然後返回並重新開啟清單。"
		action, login = "返回後重新開啟重試", "請重新登入"
	}
	var status providers.StatusError
	if errors.As(err, &status) && (status == 401 || status == 403) {
		title += fmt.Sprintf(" (%d)", status)
		action = login
		hint = sourceFailedTitle(provider, err) + ": http://" + lanHost() + ":8080"
		if lang == "zh-Hant" {
			label := providerLabels[provider]
			if provider == "netease" {
				label = "網易雲音樂"
			}
			reason := "請重新登入"
			if status == 403 {
				reason = "帳號未獲授權"
			}
			hint = fmt.Sprintf("%s: %s (%d): http://%s:8080", label, reason, status, lanHost())
		}
	}
	return title + " — " + action, hint
}

// Stock renders this as an unavailable track row. It is metadata, never audio;
// reopening the list after the existing failure backoff explicitly retries it.
func (g *tidalGateway) incompleteTrack(provider, key string, err error) any {
	title, hint := g.incompleteMessage(provider, err)
	return g.trackItems("", false, []providers.Track{{Provider: listNoticeProvider, ID: key, Title: title, Artist: hint}})[0]
}

// The deck shows NetEase, Spotify and Deezer as separate sources. They share
// Engine's single TIDAL client, so the source the user last opened (the UI
// "scope") decides what this gateway answers. Loaded tracks keep working after
// a switch because track IDs are global.
// The deck shows these hints; they name its LAN address, which phones can reach (#218).
func hintTitle(scope string) string { return "请登录：" + lanHost() + ":8080" }

// sourceFailedTitle stands in for a logged-in source whose playlists failed,
// so the menu says why instead of being empty. #70: Spotify answers 403 for an
// account the app is not allowed to serve. Data, not UI text, so in both
// languages.
func sourceFailedTitle(provider string, err error) string {
	label := providerLabels[provider]
	if label == "" {
		label = provider
	}
	if errors.Is(err, providers.ErrNotWebDAV) {
		return label + ": not a WebDAV address (try /dav/) / 不是 WebDAV 地址（试试 /dav/）"
	}
	var st providers.StatusError
	if !errors.As(err, &st) {
		return label + ": failed to load / 加载失败"
	}
	switch st {
	case 401:
		return label + ": log in again (401) / 请重新登录"
	case 403:
		return label + ": account not allowed (403) / 账号未获授权"
	case 429:
		// A limit the provider already waited on and that still holds (#227).
		var limited *providers.RateLimited
		if errors.As(err, &limited) && limited.RetryAfter > time.Minute {
			m := int(math.Ceil(limited.RetryAfter.Minutes()))
			return fmt.Sprintf("%s: busy, try again in %d min / 繁忙，请 %d 分钟后再试", label, m, m)
		}
		return label + ": busy, try again in a minute / 繁忙，请一分钟后再试"
	}
	return fmt.Sprintf("%s: failed to load (HTTP %d) / 加载失败", label, int(st))
}

var (
	tidalNS        = uuid.MustParse("6f1c5a52-3c55-4c2e-9d0b-5c5000000000")
	providerLabels = map[string]string{"netease": "网易云音乐", "spotify": "Spotify", "deezer": "Deezer", "soundcloud": "SoundCloud", "beatport": "Beatport", localProvider: "USB/SD", "applemusic": "Apple Music", rekordboxScope: "rekordbox", "nas": "NAS", "webdav": "WebDAV"}
	providerOrder  = map[string]int{"netease": 0, "spotify": 1, "deezer": 2, "soundcloud": 3, "beatport": 4, "applemusic": 5}
)

type trackRef struct {
	track   providers.Track
	session string // empty for the built-in Deezer catalog
	guest   bool
	// file is a drive track's audio on its drive (OmniSource, #62), drive the volume.
	file, drive string
	gen         uint64 // NAS generation when listed (#335)
	// listing is 1 + the NAS generation when the NAS listing this row comes from
	// began, 0 if it is not from one: addTrack makes no row if the NAS changed since.
	listing uint64
}
type playlistRef struct {
	session  string // empty for the built-in Deezer catalog
	provider string
	list     providers.Playlist
	guest    bool
}
type albumRef struct {
	session  string
	provider string
	listID   string
	guest    bool
}
type trackSearcher interface {
	Search(context.Context, string) ([]providers.Track, error)
}
type playlistSearcher interface {
	SearchPlaylists(context.Context, string) ([]providers.Playlist, error)
}
type tidalGateway struct {
	authMu           sync.Mutex
	authLoaded       bool
	authCache        tidalAuth
	authInfo         os.FileInfo
	uncertainGrant   string
	persistUncertain func(path, digest string) error      // nil except in tests injecting marker write failures
	persistAuth      func(path string, data []byte) error // optional writer for the login and spent history
	refreshMu        sync.Mutex                           // serializes rotating-token grants, including Engine requests
	browse           *browseCache
	searches         *searchCache
	s                *Server
	catalog          *providers.Deezer
	mux              *http.ServeMux
	mu               sync.Mutex
	ids              map[string]int64
	tracks           map[int64]trackRef
	lists            map[string]playlistRef
	albums           map[int64]albumRef
	albumIDs         map[string]int64
	next             int64
	// ceiling is the highest track ID both copies of the ceiling reserve, under mu: no
	// ID above it is handed out before they say so (gateway_ids.go, #335).
	ceiling int64
	// idsUnknown: the IDs still in use cannot be read yet; no new ID is handed out until
	// they can (retryBound, #335).
	idsUnknown bool
	// ceilingFailing: the last reservation could not be saved (logged once).
	ceilingFailing bool
	// webdavGridFix tracks whether pre-grid-fix WebDAV IDs have been retired.
	webdavGridFix int

	rbxBrowse rbxPrefetchQueue

	// pause is nil except in tests that pause a load at a point.
	pause func(point string)

	// nasRoot is the NAS root (nasRootID) the NAS rows belong to, under mu; the
	// saved file records it (#335).
	nasRoot string

	// Artwork for list rows, by what the row knows: title and artist.
	artURLs map[string]string
	// artGen moves whenever a title gets a cover it did not have: a row the gateway had
	// none for may have one now. The UI pack asks again only then (/v1/enginex/art/gen).
	artGen        atomic.Int64
	artMu         sync.Mutex
	artCache      map[string][]byte
	artAge        []string
	artCacheBytes int
	warming       atomic.Bool // a prewarmArt run is going
	coverRetryMu  sync.Mutex
	coverRetrying map[int64]struct{}

	// Last-use sequence numbers for evicting the least recently used refs.
	seq       int64
	trackSeen map[int64]int64
	listSeen  map[string]int64
	albumSeen map[int64]int64

	saving bool       // a save of the track IDs is scheduled
	saveMu sync.Mutex // keeps saves in order
}

// savedRef is a trackRef on disk. Engine keeps a listing's IDs while stream-sync
// restarts, so without them its next load is a 404, "Track not found" (#73).
type savedRef struct {
	ID      int64           `json:"id"`
	Track   providers.Track `json:"track"`
	Session string          `json:"session,omitempty"`
	Guest   bool            `json:"guest,omitempty"`
	File    string          `json:"file,omitempty"`
	Drive   string          `json:"drive,omitempty"`
}
type savedList struct {
	ID       string             `json:"id"`
	Session  string             `json:"session,omitempty"`
	Provider string             `json:"provider"`
	List     providers.Playlist `json:"list"`
	Guest    bool               `json:"guest,omitempty"`
}
type savedAlbum struct {
	ID       int64  `json:"id"`
	Session  string `json:"session,omitempty"`
	Provider string `json:"provider"`
	ListID   string `json:"listId"`
	Guest    bool   `json:"guest,omitempty"`
}
type savedTracks struct {
	Next   int64        `json:"next"`
	Tracks []savedRef   `json:"tracks"` // least recently used first
	Lists  []savedList  `json:"lists"`  // least recently used first
	Albums []savedAlbum `json:"albums,omitempty"`
	// Root is the NAS root (nasRootID) of its NAS rows (#335).
	Root string `json:"nasRoot,omitempty"`
	// WebDAVGridFix records that pre-grid-fix WebDAV gateway IDs were retired.
	WebDAVGridFix int `json:"webdavGridFix,omitempty"`
}

const trackSaveDelay = 3 * time.Second

// owner names a ref's login for its stable ID. An owner session gets a new
// random ID at every start, so it is named by its service; a guest by its session.
func owner(session string, guest bool) string {
	if session != "" && !guest {
		return "owner"
	}
	return session
}
func refKey(ref trackRef) string {
	return owner(ref.session, ref.guest) + "\x00" + ref.track.Provider + "\x00" + ref.track.ID
}

func (g *tidalGateway) tracksPath() string {
	if g.s.cfg.StateDir == "" {
		return ""
	}
	return filepath.Join(g.s.cfg.StateDir, "gateway-tracks.json")
}

// loadTracks restores the IDs of the previous run and the counter (gateway_ids.go), so
// an old ID never names a different track. When the NAS slot's root is not known
// (nas.json could not be read, or names no server in the slot: known is false), its
// rows are kept with the root they were saved under, and none of them is served until
// a save names the slot's server (WebDAV rounds 4 and 5).
func (g *tidalGateway) loadTracks(root string, known bool) {
	g.nasRoot = root
	path := g.tracksPath()
	if path == "" {
		return
	}
	b, err := readState(path)
	var v savedTracks
	if err == nil {
		err = json.Unmarshal(b, &v)
	}
	tableMax := int64(0)
	if err == nil {
		tableMax = countID(0, v.Next)
		for _, r := range v.Tracks {
			tableMax = countID(tableMax, r.ID)
		}
		if v.Next < 0 || v.Next > maxTrackID || slices.ContainsFunc(v.Tracks, func(r savedRef) bool { return r.ID <= 0 || r.ID > maxTrackID }) {
			log.Printf("stream-sync: the gateway file holds a track ID or counter out of range: ignored") // it bounds nothing (#335)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		log.Printf("stream-sync: gateway track IDs cannot be read (%T)", err)
	}
	g.loadCeiling(tableMax) // the file is one input of the bound, never the bound (#335 round 13)
	if err != nil {
		if !g.idsUnknown {
			g.webdavGridFix = 1
		}
		return
	}
	g.webdavGridFix = v.WebDAVGridFix
	// NAS rows of another root, or of a file from before the root was recorded, are
	// not used (#335; maintainer, 2026-11-27: browse the NAS again once).
	stale := v.Root == "" || v.Root != root
	if !known {
		g.nasRoot, stale = v.Root, false
	}
	retirePreFixWebDAV := !g.idsUnknown && g.webdavGridFix < 1
	var shortWebDAV map[int64]bool
	if !g.idsUnknown && !retirePreFixWebDAV {
		candidates := make(map[int64]int64)
		for _, r := range v.Tracks {
			if r.Track.Provider == webdavScope && !(stale && isNASTrackRef(trackRef{track: r.Track, session: r.Session})) {
				candidates[r.ID] = r.Track.DurationMS
			}
		}
		shortWebDAV = libraryShortAnalyzedWebDAV(engineLibraryDir(), candidates)
	}
	retiredWebDAV := false
	var secrets []string // cover URLs a released file saved with the NAS's auth
	for _, r := range v.Tracks {
		if clean := stripTrackAuth(r.Track); clean.CoverURL != r.Track.CoverURL {
			secrets = append(secrets, r.Track.CoverURL)
			r.Track = clean
		}
		ref := trackRef{track: r.Track, session: r.Session, guest: r.Guest, file: r.File, drive: r.Drive}
		if stale && isNASTrackRef(ref) {
			continue
		}
		if ref.track.Provider == webdavScope && (retirePreFixWebDAV || shortWebDAV[r.ID]) {
			retiredWebDAV = true
			continue
		}
		g.tracks[r.ID], g.ids[refKey(ref)] = ref, r.ID
		g.seq++
		g.trackSeen[r.ID] = g.seq
	}
	if retirePreFixWebDAV {
		g.webdavGridFix = 1
	}
	for _, l := range v.Lists {
		ref := playlistRef{l.Session, l.Provider, l.List, l.Guest}
		if stale && isNASListRef(ref) {
			continue
		}
		g.lists[l.ID] = ref
		g.seq++
		g.listSeen[l.ID] = g.seq
	}
	for _, al := range v.Albums {
		ref := albumRef{al.Session, al.Provider, al.ListID, al.Guest}
		g.albums[al.ID] = ref
		g.albumIDs[albumKey(ref)] = al.ID
		g.seq++
		g.albumSeen[al.ID] = g.seq
	}
	if len(secrets) > 0 {
		g.scrubTracks(path, b, secrets)
	} else if retiredWebDAV {
		g.saveTracks()
	}
}

// scrubTracks rewrites, at start-up, a gateway file whose rows hold NAS credentials
// without them (released versions saved cover URLs with the NAS's auth; #335). The
// write is atomic. When it fails (a full disk), the credentials are overwritten in
// place with as many 'x' (blankSecrets, no new space needed): the file keeps its rows
// and IDs, so it still bounds the IDs in use. Only when that fails too is the file
// emptied, which needs no space either: an empty file reads as one that cannot be
// read, and the ceiling (or, without one, the floor of IDs in use) keeps IDs from
// repeating. The rows stay in memory and are saved again.
func (g *tidalGateway) scrubTracks(path string, raw []byte, secrets []string) {
	err := g.writeTracks()
	if err == nil {
		return
	}
	if berr := blankSecrets(path, raw, secrets); berr == nil {
		log.Printf("stream-sync: gateway track IDs holding NAS credentials not rewritten (%T): credentials blanked in place", err)
	} else {
		log.Printf("stream-sync: gateway track IDs holding NAS credentials not rewritten (%T) nor blanked (%v): emptied", err, berr)
		if terr := os.Truncate(path, 0); terr != nil && !errors.Is(terr, fs.ErrNotExist) {
			log.Printf("stream-sync: gateway track IDs holding NAS credentials not emptied (%T)", terr)
		}
	}
	g.mu.Lock()
	g.scheduleSave()
	g.mu.Unlock()
}

// scheduleSave must be called with g.mu held.
func (g *tidalGateway) scheduleSave() {
	if !g.saving && g.tracksPath() != "" {
		g.saving = true
		time.AfterFunc(trackSaveDelay, g.saveTracks)
	}
}

// saveTracks writes the track IDs. Run by a timer after changes, and by Close.
func (g *tidalGateway) saveTracks() {
	if err := g.writeTracks(); err != nil {
		log.Printf("stream-sync: save gateway track IDs: %v", err)
	}
}

// writeTracks is saveTracks, reporting a failed write.
func (g *tidalGateway) writeTracks() error {
	path := g.tracksPath()
	if path == "" {
		return nil
	}
	g.saveMu.Lock()
	defer g.saveMu.Unlock()
	g.mu.Lock()
	g.saving = false
	v := savedTracks{Next: g.next, Root: g.nasRoot, WebDAVGridFix: g.webdavGridFix, Tracks: make([]savedRef, 0, len(g.tracks))}
	for id, ref := range g.tracks {
		v.Tracks = append(v.Tracks, savedRef{id, stripTrackAuth(ref.track), ref.session, ref.guest, ref.file, ref.drive})
	}
	sort.Slice(v.Tracks, func(a, b int) bool { return g.trackSeen[v.Tracks[a].ID] < g.trackSeen[v.Tracks[b].ID] })
	for id, ref := range g.lists {
		v.Lists = append(v.Lists, savedList{id, ref.session, ref.provider, ref.list, ref.guest})
	}
	sort.Slice(v.Lists, func(a, b int) bool { return g.listSeen[v.Lists[a].ID] < g.listSeen[v.Lists[b].ID] })
	for id, ref := range g.albums {
		v.Albums = append(v.Albums, savedAlbum{id, ref.session, ref.provider, ref.listID, ref.guest})
	}
	sort.Slice(v.Albums, func(a, b int) bool { return g.albumSeen[v.Albums[a].ID] < g.albumSeen[v.Albums[b].ID] })
	g.mu.Unlock()
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		return nil // the state dir is gone (a test that ended)
	}
	return saveState(path, v)
}

// resetNAS forgets the NAS rows (standalone NAS and OmniSource's [NAS] lists)
// and every cached search. IDs keep increasing, so an old track ID answers 404
// instead of naming another file (#335).
func (g *tidalGateway) resetNAS(root string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.nasRoot = root
	changed := false
	for id, ref := range g.tracks {
		if isNASTrackRef(ref) {
			delete(g.ids, refKey(ref))
			delete(g.tracks, id)
			delete(g.trackSeen, id)
			changed = true
		}
	}
	for id, ref := range g.lists {
		if isNASListRef(ref) {
			delete(g.lists, id)
			delete(g.listSeen, id)
			changed = true
		}
	}
	g.mu.Unlock()
	if g.searches != nil {
		g.searches.clear()
	}
	if changed {
		g.saveTracks()
	}
}

// adoptNAS ends a run that kept the NAS slot's rows under the root they were saved with
// (loadTracks, nas.json unreadable at start-up) once the root is read: they stay when
// that is root, as at a start-up with it, and go otherwise (WebDAV round 4).
func (g *tidalGateway) adoptNAS(root string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	same := g.nasRoot == root
	g.mu.Unlock()
	if !same {
		g.resetNAS(root)
		return
	}
	if g.searches != nil {
		g.searches.clear() // searches made while the slot was off
	}
}

// stripTrackAuth is t as it is saved: its cover URL without credentials (#335).
func stripTrackAuth(t providers.Track) providers.Track {
	t.CoverURL = providers.StripURLAuth(t.CoverURL, t.Provider == "subsonic")
	return t
}

func isNASTrackRef(ref trackRef) bool {
	return isNASTrack(ref.track.Provider, ref.track.ID) || ref.session == nasScope
}

// dropServers forgets the rows and lists of the WebDAV and NAS servers in gone
// (removed, or moved to another address): such an ID answers 404 and is browsed
// again.
func (g *tidalGateway) dropServers(gone map[string]bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	changed := false
	for id, ref := range g.tracks {
		if _, server, ok := rowServer(ref.track); ok && gone[server] {
			delete(g.ids, refKey(ref))
			delete(g.tracks, id)
			delete(g.trackSeen, id)
			changed = true
		}
	}
	for id, ref := range g.lists {
		_, isServer := kindOfProvider(ref.provider)
		if server, _, named := splitServerID(ref.list.ID); isServer && named && gone[server] {
			delete(g.lists, id)
			delete(g.listSeen, id)
			changed = true
		}
	}
	g.mu.Unlock()
	if changed {
		g.saveTracks()
	}
}

func isNASListRef(ref playlistRef) bool {
	return ref.provider == nasScope || (ref.provider == localProvider && strings.HasPrefix(ref.list.ID, "nas\x00"))
}

// Browse state is bounded. When full, the least recently used tenth is
// dropped; IDs keep increasing so a stale ID never names a different track.
// The track bound holds two of the largest accepted playlists, so a listing
// never evicts its own tracks.
const (
	maxPlaylistTracks = 20000
	maxLists          = 10000
	maxTracks         = 2 * maxPlaylistTracks
)

// evict must be called with g.mu held.
func evict[K comparable](seen map[K]int64, limit int, drop func(K)) {
	if len(seen) <= limit {
		return
	}
	keys := make([]K, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(a, b int) bool { return seen[keys[a]] < seen[keys[b]] })
	for _, k := range keys[:len(keys)-limit*9/10] {
		drop(k)
		delete(seen, k)
	}
}

func newTidalGateway(s *Server) *tidalGateway {
	g := &tidalGateway{browse: newBrowseCache(s.cfg.StateDir), artURLs: map[string]string{}, artCache: map[string][]byte{}, s: s, catalog: &providers.Deezer{BaseURL: s.cfg.DeezerURL, HTTP: s.cfg.HTTP}, mux: http.NewServeMux(), ids: map[string]int64{}, tracks: map[int64]trackRef{}, lists: map[string]playlistRef{}, albums: map[int64]albumRef{}, albumIDs: map[string]int64{}, trackSeen: map[int64]int64{}, listSeen: map[string]int64{}, albumSeen: map[int64]int64{}}
	g.searches = newSearchCache()
	loaded := g.rbxLoadedIDs
	rbxLoadedProvider.Store(&loaded)
	g.seedFromStreamingAccounts()
	_ = g.realAuth()
	s.stemsMu.Lock()
	root := s.stemsRoot // New's start-up read of nas.json
	s.stemsMu.Unlock()
	g.loadTracks(root, !s.slotUnknown.Load())
	g.mux.HandleFunc("POST /au/oauth2/device_authorization", g.deviceAuthorization)
	g.mux.HandleFunc("POST /au/oauth2/token", g.token)
	g.mux.HandleFunc("POST /v1/enginex/login", s.loginStart)
	g.mux.HandleFunc("GET /v1/enginex/login", s.loginStatus)
	g.mux.HandleFunc("GET /v1/enginex/login/qr", s.loginQR)
	g.mux.HandleFunc("GET /v1/enginex/console-qr", s.consoleQR)
	g.mux.HandleFunc("GET /v1/enginex/boot", s.bootGet)
	g.mux.HandleFunc("POST /v1/enginex/boot/ready", s.bootReady)
	s.registerAppleMusicHelper(g.mux, "/v1/enginex/applemusic")
	g.mux.HandleFunc("GET /v1/enginex/ui", s.uiStatus)
	g.mux.HandleFunc("GET /v1/enginex/audio-xruns", s.audioXruns)
	g.mux.HandleFunc("GET /v1/enginex/settings-copy", s.settingsCopyStatus)
	g.mux.HandleFunc("POST /v1/enginex/settings-copy", s.settingsCopyControl)
	g.mux.HandleFunc("POST /v1/enginex/settings-copy/prestart", s.settingsCopyPrestart)
	g.mux.HandleFunc("GET /v1/enginex/deck-share", s.deckShareStatus)
	g.mux.HandleFunc("POST /v1/enginex/deck-share", s.deckShareControl)
	g.mux.HandleFunc("GET /v1/enginex/update", s.update)
	g.mux.HandleFunc("POST /v1/enginex/ui", s.uiUpdate)
	g.mux.HandleFunc("POST /v1/enginex/remote-load", s.remoteLoadPoll)
	g.mux.HandleFunc("GET /v1/enginex/views", s.viewsGet)
	g.mux.HandleFunc("POST /v1/enginex/views", s.viewsPost)
	g.mux.HandleFunc("POST /v1/enginex/relocate", s.relocate)
	g.mux.HandleFunc("GET /v1/enginex/bpm", s.bpmConfigGet)
	g.mux.HandleFunc("POST /v1/enginex/bpm", s.bpmConfigPost)
	g.mux.HandleFunc("GET /v1/enginex/art", g.art)
	g.mux.HandleFunc("GET /v1/enginex/art/gen", g.artGenGet)
	g.mux.HandleFunc("GET /v1/enginex/hotcues", s.handleHotCues)
	g.mux.HandleFunc("POST /v1/enginex/hotcues", s.handleHotCues)
	g.mux.HandleFunc("POST /v1/enginex/track-metadata", s.handleTrackMetadata)
	g.mux.HandleFunc("GET /v1/enginex/bluetooth", s.handleBluetooth)
	g.mux.HandleFunc("POST /v1/enginex/bluetooth", s.handleBluetooth)
	g.mux.HandleFunc("GET /v1/enginex/nas", s.handleNASConfig)
	g.mux.HandleFunc("POST /v1/enginex/nas", s.handleNASConfig)
	g.mux.HandleFunc("POST /v1/enginex/nas/test", s.handleNASTest)
	g.mux.HandleFunc("GET /v1/enginex/servers/{kind}", s.handleServers)
	g.mux.HandleFunc("POST /v1/enginex/servers/{kind}", s.handleServers)
	g.mux.HandleFunc("GET /v1/enginex/mods", s.handleMods)
	g.mux.HandleFunc("POST /v1/enginex/mods", s.handleMods)
	g.mux.HandleFunc("POST /v1/enginex/mods/upload", s.handleModsUpload)
	g.mux.HandleFunc("GET /v1/enginex/ssh", s.handleSSH)
	g.mux.HandleFunc("POST /v1/enginex/ssh", s.handleSSH)
	// Every /v1/ path reaches this mux only (Server.ServeHTTP): a route
	// registered on s.mux alone answered with emptyPage (BH-GC2-3).
	g.mux.HandleFunc("GET /v1/enginex/unlock-gen2", s.handleUnlockGen2)
	g.mux.HandleFunc("POST /v1/enginex/unlock-gen2", s.handleUnlockGen2)
	g.mux.HandleFunc("POST /v1/enginex/uninstall-gen2", s.handleUninstallGen2)
	g.mux.HandleFunc("GET /v1/enginex/tailscale", s.handleTailscale)
	g.mux.HandleFunc("POST /v1/enginex/tailscale", s.handleTailscale)
	g.mux.HandleFunc("GET /v1/enginex/mounts", s.handleMounts)
	g.mux.HandleFunc("POST /v1/enginex/mounts", s.handleMounts)
	g.mux.HandleFunc("DELETE /v1/enginex/mounts", s.handleMounts)
	g.mux.HandleFunc("DELETE /v1/enginex/mounts/{id}", s.handleMounts)
	g.mux.HandleFunc("GET /v1/enginex/automix", s.handleAutomix)
	g.mux.HandleFunc("POST /v1/enginex/automix", s.handleAutomix)
	g.mux.HandleFunc("POST /v1/enginex/sampler/loop-to-pad", s.handleSamplerLoopToPad)
	g.mux.HandleFunc("POST /v1/enginex/rekordbox/writeback", s.handleRekordboxWriteback)
	g.mux.HandleFunc("POST /v1/enginex/rekordbox/priority", s.handleRekordboxPriority)
	g.mux.HandleFunc("POST "+RekordboxOnDemandRoute, s.handleRekordboxOnDemand)
	g.mux.HandleFunc("POST "+RekordboxOnDemandFilledRoute, s.handleRekordboxOnDemandFilled)
	g.mux.HandleFunc("GET /v1/enginex/usb-audio", s.handleUSBAudio)
	g.mux.HandleFunc("POST /v1/enginex/usb-audio", s.handleUSBAudio)
	g.mux.HandleFunc("GET /v1/enginex/stems/source", g.stemsSource)
	g.mux.HandleFunc("GET /v1/enginex/stems/local", g.stemsLocal)
	g.mux.HandleFunc("GET /v1/enginex/stems/track-id", g.stemsTrackID)
	g.mux.HandleFunc("GET /v1/enginex/offline", s.handleOfflineOverview)
	g.mux.HandleFunc("GET /v1/enginex/offline/tracks", s.handleOfflineTracks)
	g.mux.HandleFunc("POST /v1/enginex/offline/remove", s.handleOfflineRemove)
	g.mux.HandleFunc("POST /v1/enginex/offline/download", s.handleOfflineDownload)
	g.mux.HandleFunc("POST /v1/enginex/offline/prepare", s.handleOfflinePrepare)
	g.mux.HandleFunc("GET /v1/enginex/relay", s.relayConfigGet)
	g.mux.HandleFunc("POST /v1/enginex/relay", s.relayConfigPost)
	g.mux.HandleFunc("GET /v1/enginex/prolink", s.prolinkGet)
	g.mux.HandleFunc("GET /v1/enginex/prolink/diag", s.prolinkDiagGet)
	g.mux.HandleFunc("POST /v1/enginex/prolink", s.prolinkPost)
	g.mux.HandleFunc("POST /v1/enginex/decks", s.decksPost)
	g.mux.HandleFunc("POST /v1/enginex/shadow/position-feed", s.shadowPositionFeedPost)
	g.mux.HandleFunc("POST /v1/enginex/decks/alive", s.decksAlive)
	g.mux.HandleFunc("GET /v1/enginex/clock", s.deckClockGet)
	g.mux.HandleFunc("POST /v1/enginex/clock", s.deckClockPost)
	g.mux.HandleFunc("GET /v1/enginex/shadow", s.shadowGet)
	g.mux.HandleFunc("GET /v1/enginex/consolesend", s.consoleSendGet)
	g.mux.HandleFunc("GET /v1/enginex/shadow/display", s.shadowDisplayGet)
	g.mux.HandleFunc("GET /v1/enginex/shadow/waveform.png", s.shadowWaveformGet)
	g.mux.HandleFunc("GET /v1/enginex/shadow/artwork", s.shadowArtworkGet)
	g.mux.HandleFunc("GET /v1/enginex/debug/shadow", s.shadowDebugGet)
	g.mux.HandleFunc("POST /v1/enginex/debug/shadow", s.shadowDebugPost)
	g.mux.HandleFunc("GET /v1/enginex/broadcast", s.broadcastGet)
	g.mux.HandleFunc("POST /v1/enginex/broadcast", s.broadcastPost)
	g.mux.HandleFunc("POST /v1/enginex/broadcast/metadata", s.broadcastMetadataPost)
	g.mux.HandleFunc("GET /v1/ping", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("OK")) })
	g.mux.HandleFunc("GET /v1/sessions", g.session)
	g.mux.HandleFunc("GET /v1/users/{id}/subscription", g.subscription)
	g.mux.HandleFunc("GET /v1/users/{id}/playlists", g.playlists)
	g.mux.HandleFunc("GET /v1/users/{id}/favorites/playlists", g.playlists)
	g.mux.HandleFunc("GET /v1/users/{id}/favorites/tracks", g.favoriteTracks)
	g.mux.HandleFunc("GET /v1/users/{id}/favorites/albums", g.favoriteAlbums)
	g.mux.HandleFunc("GET /v1/albums/{id}/tracks", g.albumTracks)
	g.mux.HandleFunc("GET /v1/albums/{id}/items", g.albumTracks)
	g.mux.HandleFunc("GET /v1/playlists/{uuid}", g.playlist)
	g.mux.HandleFunc("GET /v1/playlists/{uuid}/tracks", g.playlistTracks)
	g.mux.HandleFunc("GET /v1/playlists/{uuid}/items", g.playlistTracks)
	g.mux.HandleFunc("GET /v1/search", g.search)
	g.mux.HandleFunc("GET /v1/tracks/{id}", g.trackInfo)
	g.mux.HandleFunc("GET /v1/tracks/{id}/playbackinfopostpaywall", g.playbackInfo)
	g.mux.HandleFunc("GET /v1/tracks/{id}/streamurl", g.streamURL)
	g.mux.HandleFunc("GET /v1/stream/{file}", g.stream)
	// Engine reads a category list as a JSON array and fails on anything else.
	for _, category := range []string{"featured", "genres", "moods", "rising"} {
		g.mux.HandleFunc("GET /v1/"+category, func(w http.ResponseWriter, r *http.Request) { respond(w, []any{}) })
	}
	g.mux.HandleFunc("/v1/", g.emptyPage)
	return g
}

// emptyPage answers what this gateway has no content for (albums, artists,
// category items). Engine reports any body it cannot parse as "Failed to parse
// server response", which interrupts the browser, so every other /v1 path is a
// valid empty listing.
func (g *tidalGateway) emptyPage(w http.ResponseWriter, r *http.Request) {
	log.Printf("stream-sync: gateway has no content for %s %s", r.Method, r.URL.Path)
	respond(w, page(r, 100, []any{}))
}

type tidalRetryTransport struct {
	base    http.RoundTripper
	backoff time.Duration
}

func (t *tidalRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	idempotent := req.Method == http.MethodGet || req.Method == http.MethodHead
	tokenGrant := req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/oauth2/token") && req.GetBody != nil
	maxAttempts := 1
	if idempotent {
		maxAttempts = 2
	} else if tokenGrant {
		base = tidalGrantTransport{base}
		maxAttempts = 3
	}
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		out := req
		if attempt > 0 {
			if !sleepContext(req.Context(), t.backoff*time.Duration(attempt)) {
				if lastErr != nil {
					return nil, lastErr
				}
				return nil, req.Context().Err()
			}
			out = req.Clone(req.Context())
			if req.GetBody != nil {
				body, err := req.GetBody()
				if err != nil {
					return nil, err
				}
				out.Body = body
			}
		}
		resp, err := base.RoundTrip(out)
		if err != nil {
			lastErr = err
			if attempt+1 < maxAttempts && req.Context().Err() == nil && (idempotent || errors.Is(err, errTidalNotSent)) {
				continue
			}
			return nil, err
		}
		// Only idempotent GET/HEAD requests may retry after receiving an HTTP
		// response. Rotating/single-use /oauth2/token grants must never retry on
		// 429/502/503/504 because the issuer may already have consumed the grant.
		if idempotent && attempt+1 < maxAttempts && isTransientUpstreamStatus(resp.StatusCode) {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			continue
		}
		return resp, nil
	}
	return nil, errors.New("could not reach TIDAL")
}

// proxyToTidal passes a request on untouched when the deck is showing TIDAL itself,
// so Engine talks to TIDAL's own servers with its own login and playback.
func (g *tidalGateway) proxyToTidal(w http.ResponseWriter, r *http.Request, clean string) {
	target := g.s.cfg.TidalAPIURL
	if target == "" {
		target = "https://api.tidal.com"
	}
	upstream := clean
	if rest, ok := strings.CutPrefix(clean, "/au"); ok {
		target = g.s.cfg.TidalAuthURL
		if target == "" {
			target = "https://auth.tidal.com"
		}
		upstream = "/v1" + rest
	}
	if strings.HasSuffix(r.URL.Path, "/") {
		upstream += "/"
	}
	base, err := url.Parse(target)
	if err != nil {
		fail(w, 500, errors.New("invalid upstream"))
		return
	}
	isRefreshGrant := r.Method == http.MethodPost && strings.HasSuffix(clean, "/oauth2/token") && r.Form.Get("grant_type") == "refresh_token"
	refreshTok := r.Form.Get("refresh_token")
	var refreshResponseReceived atomic.Bool
	if isRefreshGrant {
		if g.isRefreshUncertain(refreshTok) {
			tidalTemporarilyUnavailable(w)
			return
		}
		// Durably persist the in-flight/uncertain marker BEFORE transmitting the
		// rotating grant so a mid-refresh crash or SIGKILL cannot replay a consumed
		// grant on restart. Fail closed if persistence fails.
		if err := g.markRefreshUncertain(refreshTok); err != nil {
			log.Print("stream-sync: could not persist TIDAL refresh marker")
			tidalTemporarilyUnavailable(w)
			return
		}
	}
	transport := &tidalRetryTransport{base: g.tidalTransport(), backoff: tidalRetryBackoff}
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(out *httputil.ProxyRequest) {
			out.SetURL(base)
			out.Out.URL.Path, out.Out.URL.RawPath = upstream, ""
			out.Out.Host = base.Host
		},
		ModifyResponse: func(resp *http.Response) error {
			if strings.HasSuffix(clean, "/oauth2/token") {
				if isRefreshGrant {
					refreshResponseReceived.Store(true)
				}
				oauthErr, saved, err := g.tokenResponse(resp, r.Form.Get("grant_type"), refreshTok, r.Form.Get("client_id"))
				if err != nil {
					if isRefreshGrant {
						// Unreadable answers stay in flight. Unstored rotations are spent.
						return fmt.Errorf("%v: %w", err, errTidalTransient)
					}
					return err
				}
				if isRefreshGrant {
					if resp.StatusCode == http.StatusOK {
						if !saved {
							// The answer did not publish a usable login.
							return errTidalTransient
						}
						// Confirmed safe outcome: the refreshed login is stored.
						return nil
					}
					// For rotating refresh_token grants, only a confirmed invalid_grant
					// (400/401) on a clean first attempt indicates session revocation;
					// normalize it to HTTP 401 to match the internal clear-and-401
					// contract. Any other non-200 reply (429/5xx ambiguity, invalid_client,
					// malformed 400, transient 401) keeps stored credentials, keeps the
					// pre-request marker, and returns non-logout 503.
					if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized {
						if oauthErr == "invalid_grant" {
							resp.StatusCode = http.StatusUnauthorized
							resp.Status = fmt.Sprintf("%d %s", http.StatusUnauthorized, http.StatusText(http.StatusUnauthorized))
							return nil
						}
						logNonRevocationOAuthError(resp.StatusCode, oauthErr)
						return errTidalTransient
					}
					return errTidalTransient
				}
				return nil
			}
			// Handle session/token 401s without leaking transient Wi-Fi refresh
			// failures as 401: Engine's TidalAPI::handleErrors turns 401 + failed
			// refresh into StreamingLogoutEvent -> onLoggedOut -> unloadFromProvider,
			// ejecting all loaded TIDAL decks mid-playback (Forum #336 S10).
			if resp.StatusCode == http.StatusUnauthorized {
				b, readErr := io.ReadAll(io.LimitReader(resp.Body, 65537))
				resp.Body.Close()
				if readErr != nil || len(b) > 65536 {
					return errTidalTransient
				}
				resp.Body = io.NopCloser(bytes.NewReader(b))
				if isTidalSessionLogout401(b) {
					cur, state := g.loadRealAuth()
					if state == authStoreError {
						return errTidalTransient
					}
					if state == authStoreLoaded && (!isSyntheticTidalToken(cur.RefreshToken) || !isSyntheticTidalToken(cur.AccessToken)) {
						failedToken := strings.TrimSpace(strings.TrimPrefix(resp.Request.Header.Get("Authorization"), "Bearer "))
						a, err := g.refreshRealAuth(r.Context(), failedToken)
						if err != nil {
							if errors.Is(err, errTidalAuthInvalid) {
								return nil // genuine invalid_grant / confirmed missing refresh -> let Engine see 401
							}
							return errTidalTransient
						}
						if r.Method == http.MethodGet || r.Method == http.MethodHead {
							retry := resp.Request.Clone(r.Context())
							retry.Header.Set("Authorization", "Bearer "+a.AccessToken)
							next, err := transport.RoundTrip(retry)
							if err != nil {
								return errors.New("could not retry TIDAL request")
							}
							if next.StatusCode == http.StatusUnauthorized {
								nb, nextReadErr := io.ReadAll(io.LimitReader(next.Body, 65537))
								next.Body.Close()
								if nextReadErr != nil || len(nb) > 65536 {
									return errTidalTransient
								}
								next.Body = io.NopCloser(bytes.NewReader(nb))
								if isTidalSessionLogout401(nb) {
									// Replay after a fresh rotation still returned a session
									// 401 (or a bodyless HEAD 401 per RFC 9110 §9.3.2 where
									// track subStatus is unobservable): return non-logout 503
									// without looping or deleting the newly stored token pair.
									return errTidalTransient
								}
							}
							*resp = *next
							return nil
						}
						// Non-idempotent API request got a session 401 and we rotated to a
						// fresh token; return 503 so Engine stays logged in and keeps decks.
						return errTidalTransient
					}
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if isRefreshGrant && !refreshResponseReceived.Load() && !errors.Is(err, errTidalTransient) && errors.Is(err, errTidalNotSent) {
				// Confirmed pre-connect failure on every attempt: grant never reached upstream.
				g.clearUncertainIfGrant(refreshTok)
			}
			if errors.Is(err, errTidalTransient) || isRefreshGrant {
				tidalTemporarilyUnavailable(w)
				return
			}
			log.Print("stream-sync: TIDAL upstream request failed")
			fail(w, 502, errors.New("could not reach TIDAL"))
		},
	}
	http.NewResponseController(w).SetWriteDeadline(time.Time{})
	proxy.ServeHTTP(w, r)
}

// labelWithBPM carries tempo and key to each list row. Engine's TIDAL client reads
// no tempo field, and it copies a list row's title to the deck when a track loads,
// so they travel in the copyright field, which it only keeps for the list. The track
// list QML moves them to its BPM and Key columns. Display text only: this reaches
// neither the beat grid nor the library.
func labelWithBPM(t providers.Track) string {
	label := providerLabels[gatewayProvider(t.Provider)]
	if t.BPM <= 0 {
		return label
	}
	bpm := strconv.Itoa(int(math.Round(t.BPM)))
	if t.Provider == rekordboxScope {
		bpm = strconv.FormatFloat(t.BPM, 'f', -1, 64)
	}
	tempo := bpm + " BPM"
	if t.Key != "" {
		tempo += " " + t.Key
	}
	return label + " [" + tempo + "]"
}

// tidalNumericID hashes a name to an ID Engine can read: it parses them as signed
// 32-bit integers.
func tidalNumericID(name string) uint32 { return crc32.ChecksumIEEE([]byte(name)) & 0x7fffffff }

func isTidal(p string) bool { return strings.HasPrefix(p, "/v1/") || strings.HasPrefix(p, "/au/") }

// relayedFromOutside reports a request a tunnel on the deck carried in from elsewhere: it
// arrives from loopback, but with headers the tunnel's edge always adds and a caller cannot
// remove. Engine and the deck's own tools never send them.
func relayedFromOutside(r *http.Request) bool {
	for _, h := range []string{"Cf-Connecting-Ip", "Cf-Ray", "Cdn-Loop", "Tailscale-User-Login"} {
		if _, ok := r.Header[h]; ok {
			return true
		}
	}
	return false
}

// ServeHTTP folds the "/au//" and "/v1//" joins produced by the patched base
// URLs. The gateway has no console login, so only the deck itself may use it.
func (g *tidalGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() || relayedFromOutside(r) {
		if g.s != nil && isUIServicesRoute(path.Clean(r.URL.Path)) {
			g.s.failUI(w, 403, errors.New("the streaming gateway is local to the deck"))
		} else {
			fail(w, 403, errors.New("the streaming gateway is local to the deck"))
		}
		return
	}
	clean := path.Clean(r.URL.Path)
	if clean == migration.APIPrefix || strings.HasPrefix(clean, migration.APIPrefix+"/") {
		http.NotFound(w, r)
		return
	}
	if !isTidal(clean + "/") {
		http.NotFound(w, r)
		return
	}
	// An unpaired TIDAL browser must not turn a known gateway row into an
	// authentication failure. Paired TIDAL keeps its own numeric ID namespace.
	localTrack := false
	if rest, ok := strings.CutPrefix(clean, "/v1/tracks/"); ok && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		raw, endpoint, _ := strings.Cut(rest, "/")
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil && (endpoint == "" || endpoint == "playbackinfopostpaywall" || endpoint == "streamurl") {
			g.mu.Lock()
			ref, exists := g.tracks[id]
			localTrack = exists
			g.mu.Unlock()
			if ref.track.Provider == listNoticeProvider {
				fail(w, 404, errors.New("list notice is not audio"))
				return
			}
			log.Printf("stream-sync: load track=%d scope=%s step=request local=%t", id, g.s.scope(), localTrack)
		}
	}
	if !strings.HasPrefix(clean, "/v1/enginex/") && !strings.HasPrefix(clean, "/v1/stream/") {
		// Clone before changing headers or form bodies used by Engine.
		r = r.Clone(r.Context())
		form, err := g.captureAuth(r, clean)
		if err != nil {
			fail(w, 500, err)
			return
		}
		g.s.uiMu.Lock()
		v := g.s.loadUI()
		g.s.uiMu.Unlock()
		if v.Scope == "tidal" && slices.Contains(v.Sources, "tidal") && (!localTrack || g.hasRealAuth()) {
			// Only real TIDAL grants rotate tokens. Keep synthetic logins independent.
			if r.Method == http.MethodPost && strings.HasSuffix(clean, "/oauth2/token") {
				g.refreshMu.Lock()
				defer g.refreshMu.Unlock()
				parent := r.Context()
				if form.Get("grant_type") == "refresh_token" {
					// Finish storing a rotated token pair even if Engine times out mid-flight.
					parent = context.WithoutCancel(parent)
				}
				ctx, cancel := context.WithTimeout(parent, 30*time.Second)
				defer cancel()
				r = r.WithContext(ctx)
			}
			if !g.prepareRealAuth(w, r, clean, form) {
				return
			}
			r.Form = form
			g.proxyToTidal(w, r, clean)
			return
		}
	}
	u := *r.URL
	u.Path, u.RawPath = clean, ""
	r2 := r.Clone(r.Context())
	r2.URL = &u
	g.mux.ServeHTTP(w, r2)
}
func (g *tidalGateway) deviceAuthorization(w http.ResponseWriter, r *http.Request) {
	respond(w, map[string]any{"deviceCode": "enginex-local", "userCode": "ENGINEX", "verificationUri": lanHost() + ":8080", "verificationUriComplete": "http://" + lanHost() + ":8080", "expiresIn": 600, "interval": 1})
}
func (g *tidalGateway) token(w http.ResponseWriter, r *http.Request) {
	respond(w, map[string]any{"access_token": "enginex", "refresh_token": "enginex", "token_type": "Bearer", "expires_in": 86400, "user": map[string]any{"userId": 1, "countryCode": "US"}})
}
func (g *tidalGateway) session(w http.ResponseWriter, r *http.Request) {
	respond(w, map[string]any{"sessionId": "enginex-session", "userId": 1, "countryCode": "US"})
}
func (g *tidalGateway) subscription(w http.ResponseWriter, r *http.Request) {
	respond(w, map[string]any{"status": "ACTIVE", "subscription": map[string]any{"type": "PREMIUM_PLUS"}, "highestSoundQuality": "LOSSLESS"})
}

// sources returns ready sessions, restoring persisted owner logins after a
// restart so the deck works without opening the phone console first.
func (g *tidalGateway) sources() []*Session {
	return g.sourcesFor("")
}

// A search only needs the selected service. Do not restore unrelated accounts
// (or their credentials) on its critical path.
func (g *tidalGateway) sourcesFor(scope string) []*Session {
	s := g.s
	// Restoring a login can refresh tokens over the network (ready), so it runs
	// outside s.mu; only the session map is touched under the lock.
	s.prune()
	s.mu.Lock()
	var restore []string
	var pendingAM []*Session
	for _, name := range loginServices {
		if scope != "" && name != scope {
			continue
		}
		owned := false
		for _, v := range s.sessions {
			if !v.Guest && v.Provider == name {
				owned = true
				if name == "applemusic" && !v.Ready && !s.ownerDeleted[name] {
					pendingAM = append(pendingAM, v)
				}
			}
		}
		if !(owned || s.ownerDeleted[name]) {
			restore = append(restore, name)
		}
	}
	s.mu.Unlock()
	for _, v := range pendingAM {
		if am, ok := v.p.(*providers.AppleMusic); ok && !am.Ready() && am.HelperConfig().URL != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			_ = am.ProbeHelper(ctx, 30*time.Second)
			cancel()
		}
		if ready(v.p) {
			s.mu.Lock()
			if !s.ownerDeleted[v.Provider] {
				v.Ready = true
			}
			s.mu.Unlock()
		}
	}
	type restored struct {
		name string
		p    providers.Provider
	}
	var found []restored
	for _, name := range restore {
		if p, err := s.makeProvider(name, false, ""); err == nil {
			if am, ok := p.(*providers.AppleMusic); ok && !am.Ready() && am.HelperConfig().URL != "" {
				ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
				_ = am.ProbeHelper(ctx, 30*time.Second)
				cancel()
			}
			if ready(p) {
				found = append(found, restored{name, p})
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range found {
		owned := s.ownerDeleted[f.name]
		for _, v := range s.sessions {
			owned = owned || (!v.Guest && v.Provider == f.name)
		}
		if owned || len(s.sessions) >= 16 {
			continue
		}
		id := providers.RandomID()
		s.sessions[id] = &Session{ID: id, Provider: f.name, Ready: true, p: f.p, tracks: map[string]providers.Track{}, expires: time.Now().Add(8 * time.Hour)}
	}
	var out []*Session
	for _, v := range s.sessions {
		if v.Ready && (scope == "" || v.Provider == scope) {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Provider != b.Provider {
			return providerOrder[a.Provider] < providerOrder[b.Provider]
		}
		if a.Guest != b.Guest {
			return !a.Guest
		}
		return a.ID < b.ID
	})
	return out
}
func ready(p providers.Provider) bool {
	switch v := p.(type) {
	case *providers.Spotify:
		return v.HasToken() || v.HasStoredCredentials() || v.HasLinks()
	case *providers.Netease:
		return v.LoggedIn()
	case *providers.Deezer:
		return v.UserID != ""
	case *providers.SoundCloud:
		// Searching needs no account, so only a bound profile or a user's token is a
		// login: until then the deck still offers the QR code.
		return v.UserID != 0 || v.Token != ""
	case *providers.Beatport:
		return v.Ready()
	case *providers.AppleMusic:
		return v.Ready()
	}
	return false
}
func (g *tidalGateway) sessionByID(id string) *Session {
	g.s.prune()
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	return g.s.sessions[id]
}

// each runs fn for every input concurrently and keeps the successful results in
// input order. One provider failing must not empty the deck's browser.
func each[T, R any](ctx context.Context, in []T, fn func(context.Context, T) ([]R, error)) [][]R {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out := make([][]R, len(in))
	var wg sync.WaitGroup
	for i, v := range in {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					log.Printf("gateway: provider panic: %v", r)
				}
			}()
			r, err := fn(ctx, v)
			out[i] = r
			if err != nil {
				log.Printf("stream-sync: gateway source failed: %v", err)
			}
		}()
	}
	wg.Wait()
	return out
}
func (g *tidalGateway) addPlaylist(ref playlistRef) string { return g.addPlaylistAt(ref, 0) }

// addPlaylistAt is addPlaylist for a list from a NAS listing begun at NAS generation
// listing-1 (0: not from one). It keeps no list and returns "" if the NAS changed since.
func (g *tidalGateway) addPlaylistAt(ref playlistRef, listing uint64) string {
	id := uuid.NewSHA1(tidalNS, []byte(owner(ref.session, ref.guest)+"\x00"+ref.provider+"\x00"+ref.list.ID)).String()
	g.mu.Lock()
	defer g.mu.Unlock()
	if listing != 0 && g.s != nil && listing-1 != g.s.jobs.NASGen() {
		return ""
	}
	g.scheduleSave()
	g.lists[id] = ref
	g.seq++
	g.listSeen[id] = g.seq
	evict(g.listSeen, maxLists, func(id string) { delete(g.lists, id) })
	return id
}
func (g *tidalGateway) list(id string) (playlistRef, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	ref, ok := g.lists[id]
	if ok {
		g.seq++
		g.listSeen[id] = g.seq
	}
	return ref, ok
}

func albumKey(ref albumRef) string {
	return owner(ref.session, ref.guest) + "\x00" + ref.provider + "\x00" + ref.listID
}

func (g *tidalGateway) addAlbum(ref albumRef) int64 {
	key := albumKey(ref)
	g.mu.Lock()
	defer g.mu.Unlock()
	id := g.albumIDs[key]
	if id == 0 {
		id = int64(tidalNumericID(key))
		if id == 0 {
			id = 1
		}
		for {
			existing, taken := g.albums[id]
			if !taken || existing == ref {
				break
			}
			id++
			if id > 1<<31-1 {
				id = 1
			}
		}
		g.albumIDs[key] = id
	}
	g.scheduleSave()
	g.albums[id] = ref
	g.seq++
	g.albumSeen[id] = g.seq
	evict(g.albumSeen, maxLists, func(id int64) {
		r := g.albums[id]
		delete(g.albumIDs, albumKey(r))
		delete(g.albums, id)
	})
	return id
}

func (g *tidalGateway) album(id int64) (albumRef, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	ref, ok := g.albums[id]
	if ok {
		g.seq++
		g.albumSeen[id] = g.seq
	}
	return ref, ok
}

func (g *tidalGateway) dropAppleMusicBrowse(sessionID string) {
	if g == nil || g.browse == nil || sessionID == "" {
		return
	}
	g.browse.drop(browseKey("applemusic", sessionID, "lists", ""))
	g.browse.drop(browseKey("applemusic", sessionID, "tracks", providers.AppleMusicLikedID))
}

// addTrack assigns stable positive IDs per source track, kept across restarts.
func (g *tidalGateway) addTrack(ref trackRef) int64 {
	httpsCover(&ref.track)
	src := "" // a rekordbox row's cover has its own keys: it never replaces a service's
	if ref.track.Provider == rekordboxScope {
		src = rekordboxScope
	} else { // only the gateway's own rekordbox rows reach a computer
		for _, p := range []*string{&ref.track.CoverURL, &ref.track.ThumbURL} {
			if strings.HasPrefix(*p, rbxCoverScheme) {
				*p = ""
			}
		}
	}
	key := refKey(ref)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.s != nil {
		ref.gen = g.s.jobs.NASGen()
	}
	if ref.listing != 0 && ref.listing-1 != ref.gen {
		return 0 // no row: the NAS changed while its listing ran (#335)
	}
	id := g.ids[key]
	if id == 0 {
		id = g.nextID()
		g.ids[key] = id
	} else if ref.track.Provider == webdavScope && ref.track.DurationMS == 0 {
		if prev, ok := g.tracks[id]; ok && prev.track.DurationMS > 0 {
			ref.track.DurationMS = prev.track.DurationMS
		}
	}
	g.scheduleSave()
	g.tracks[id] = ref
	if address := thumbURL(ref.track); address != "" {
		if len(g.artURLs) > maxTracks {
			g.artURLs = map[string]string{}
		}
		learnt := false
		for _, k := range []string{artKey(src, ref.track.Title, ref.track.Artist), artKey(src, ref.track.Title, "")} {
			if g.artURLs[k] != address {
				g.artURLs[k], learnt = address, true
			}
		}
		if learnt {
			g.artGen.Add(1)
		}
	}
	g.seq++
	g.trackSeen[id] = g.seq
	evict(g.trackSeen, maxTracks, func(id int64) {
		r := g.tracks[id]
		delete(g.ids, refKey(r))
		delete(g.tracks, id)
	})
	return id
}
func artKey(src, title, artist string) string { return src + "\x00" + title + "\x00" + artist }

// thumbURL asks each service for its small size, so a list stays quick and light.
func thumbURL(t providers.Track) string {
	if t.ThumbURL != "" {
		return t.ThumbURL
	}
	address := strings.Replace(t.CoverURL, "?param=500y500", "?param=120y120", 1)
	address = strings.Replace(address, "/500x500-", "/120x120-", 1)
	return strings.Replace(address, "-t500x500.", "-t120x120.", 1)
}

const (
	maxArtEntries    = 64
	maxArtBytes      = 512 << 10
	maxArtCacheBytes = 4 << 20
	// The hook hex-encodes staged covers in one SQLite statement; keep that
	// statement below SQLite's default 1,000,000-byte SQL limit.
	maxStagedArtBytes = 480 << 10
)

// art serves a list row's thumbnail, keeping the most recently fetched in memory.
func (g *tidalGateway) art(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	order := []string{"", rekordboxScope} // the browsed source's cover first
	if g.s.scope() == rekordboxScope {
		order = []string{rekordboxScope, ""}
	}
	address := ""
	g.mu.Lock()
	for _, src := range order {
		if address = g.artURLs[artKey(src, q.Get("song"), q.Get("artist"))]; address == "" {
			address = g.artURLs[artKey(src, q.Get("song"), "")]
		}
		if address != "" {
			break
		}
	}
	g.mu.Unlock()
	data := g.artBytes(r.Context(), address)
	if data == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", http.DetectContentType(data))
	w.Write(data)
}

// artGenGet is how many times a title got a cover it did not have (artGen). A list
// remembers the rows the gateway answered 404 for and asks for them again only when
// this moved (the UI pack's AlbumArt.qml, scRowArt): Engine makes a list's rows again
// at every refresh, and each ask of a row with no cover was a request and a log line.
func (g *tidalGateway) artGenGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintf(w, "{\"gen\":%d}\n", g.artGen.Load())
}

// artClient pools connections: a list opens a dozen covers from one CDN at once. No
// redirect carries a Referer, and a cover URL that carries a credential (a signed NAS
// cover, marked by artBytes) follows redirects only within its own origin (#335).
var artClient = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 8
	return &http.Client{Timeout: 6 * time.Second, Transport: t, CheckRedirect: providers.CheckRedirect(false, nil)}
}()

// artBytes is the cover at address (https, the configured NAS's own origin, or a
// rekordbox computer's), from memory or fetched; nil on any failure.
func (g *tidalGateway) artBytes(ctx context.Context, address string) []byte {
	rbx := strings.HasPrefix(address, rbxCoverScheme)
	if !rbx && !strings.HasPrefix(address, "https://") && !g.s.onNASOrigin(address) {
		return nil
	}
	g.artMu.Lock()
	data := g.artCache[address]
	g.artMu.Unlock()
	if data != nil {
		return data
	}
	if rbx {
		data = g.rbxArt(ctx, address)
	} else {
		signed := g.s.nasAuthorize(address) // a saved row's NAS cover holds no credentials (#335)
		data = fetchArt(credentialContext(ctx, signed), signed)
	}
	if data == nil {
		return nil
	}
	g.artMu.Lock()
	defer g.artMu.Unlock()
	if _, ok := g.artCache[address]; !ok {
		for len(g.artAge) > 0 && (len(g.artCache) >= maxArtEntries || g.artCacheBytes+len(data) > maxArtCacheBytes) {
			victim := g.artAge[0]
			g.artAge = append(g.artAge[:0], g.artAge[1:]...) // keep the backing array bounded
			if old, exists := g.artCache[victim]; exists {
				g.artCacheBytes -= len(old)
				delete(g.artCache, victim)
			}
		}
		if g.artCacheBytes < 0 || len(g.artCache) == 0 {
			g.artCacheBytes = 0
		}
		g.artCache[address] = data
		g.artAge = append(g.artAge, address)
		g.artCacheBytes += len(data)
	}
	return data
}

func (g *tidalGateway) clearArtCache() {
	if g == nil {
		return
	}
	g.artMu.Lock()
	clear(g.artCache)
	g.artAge = nil
	g.artCacheBytes = 0
	g.artMu.Unlock()
}

// credentialContext marks ctx (providers.WithCredential) when address carries a
// credential, so its redirects stay within its origin.
func credentialContext(ctx context.Context, address string) context.Context {
	if providers.StripURLAuth(address, true) != address {
		return providers.WithCredential(ctx)
	}
	return ctx
}

func fetchArt(ctx context.Context, address string) []byte {
	req, err := http.NewRequestWithContext(ctx, "GET", address, nil)
	if err != nil {
		return nil
	}
	resp, err := artClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxArtBytes+1))
	if err != nil || resp.StatusCode != http.StatusOK || len(data) > maxArtBytes {
		return nil
	}
	return data
}

// prewarmArt fetches the first covers of a listing in the background so the rows
// and the jog wheel find them cached. One run at a time: a busy deck skips it.
func (g *tidalGateway) prewarmArt(refs []trackRef) {
	if !g.warming.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer g.warming.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, ref := range refs[:min(len(refs), 12)] {
			// Never a rekordbox computer's cover: its session goes to the analysis prefetch first,
			// and another source's row naming one is not the gateway's own (addTrack drops it).
			if address := thumbURL(ref.track); !strings.HasPrefix(address, rbxCoverScheme) {
				g.artBytes(ctx, address)
			}
		}
	}()
}

// rbxCoverMagic heads <gateway id>.cover in the analysis cache: then the JPEG's SHA-1
// (20 bytes, Engine's AlbumArt.hash) and the JPEG.
const (
	rbxCoverMagic       = "RBXC1"
	stageAlbumArtBudget = 1200 * time.Millisecond
)

func touchCoverLoading() {
	mark := filepath.Join(rbxAnalysisDir, ".cover-loading")
	if err := os.MkdirAll(rbxAnalysisDir, 0o755); err != nil {
		return
	}
	now := time.Now()
	if os.Chtimes(mark, now, now) != nil {
		_ = os.WriteFile(mark, nil, 0o644)
	}
}

func (g *tidalGateway) coverStaged(id int64) bool {
	if id <= 0 {
		return false
	}
	st, err := os.Stat(filepath.Join(rbxAnalysisDir, strconv.FormatInt(id, 10)+".cover"))
	return err == nil && st.Mode().IsRegular() && st.Size() > int64(len(rbxCoverMagic)+sha1.Size)
}

func (g *tidalGateway) shouldStageAlbumArtSync(ref trackRef) bool {
	address := ref.track.CoverURL
	if address == "" && ref.file == "" {
		address = thumbURL(ref.track)
	}
	return address != "" && !strings.HasPrefix(address, rbxCoverScheme)
}

// stageAlbumArt leaves a streaming track's cover for the row Engine inserted into stm.db:
// the picture as an Artwork file, and <gateway id>.cover for the UI hook to set on
// Engine's own connection. Engine writes the row as hash "image://streaming/" with no
// image and never reads the file's embedded picture for a row that already has an
// AlbumArt id, so the jog wheel (GET_ALBUM_ART) shows nothing. stream-sync used to
// UPDATE stm.db itself: Engine takes no lock on its library, and a deck's stm.db ended
// up with one track's analysis inside another's (LEFT, 2026-11-18).
// Returns true when <id>.cover is staged on disk (including if already identical).
func (g *tidalGateway) stageAlbumArt(ctx context.Context, id int64, t providers.Track) bool {
	address := t.CoverURL
	if address == "" {
		address = thumbURL(t)
	}
	data := g.artBytes(ctx, address)
	if len(data) < 3 || len(data) > maxStagedArtBytes || data[0] != 0xff || data[1] != 0xd8 { // Engine's Artwork files are JPEG
		return false
	}
	sum := sha1.Sum(data)
	lib := filepath.Join(shadowDataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library")
	if _, err := os.Stat(filepath.Join(lib, "Database2", "stm.db")); err != nil {
		return false
	}
	file := filepath.Join(lib, "Artwork", base64.RawURLEncoding.EncodeToString(sum[:])+".jpg")
	if _, err := os.Stat(file); err != nil {
		if os.MkdirAll(filepath.Dir(file), 0o755) != nil {
			return false
		}
		tmp := file + ".part"
		if os.WriteFile(tmp, data, 0o644) != nil || os.Rename(tmp, file) != nil {
			os.Remove(tmp)
			return false
		}
	}
	staged := append(append([]byte(rbxCoverMagic), sum[:]...), data...)
	out := filepath.Join(rbxAnalysisDir, strconv.FormatInt(id, 10)+".cover")
	if old, _ := os.ReadFile(out); bytes.Equal(old, staged) {
		touchCoverLoading()
		return true
	}
	if os.MkdirAll(rbxAnalysisDir, 0o755) == nil && rbxWriteCache(out, staged) {
		touchCoverLoading()
		log.Printf("stream-sync: cover staged for track %d", id)
		return true
	}
	return false
}

// stageAlbumArtSync stages <id>.cover within budget before returning playback
// metadata to Engine so first-load jog-wheel cover reads succeed immediately.
// When warmArt already cached the JPEG in memory, this finishes in <2ms. On a
// cold timeout or transient fetch failure it falls back to stageAlbumArtLater.
func (g *tidalGateway) stageAlbumArtSync(ctx context.Context, id int64, t providers.Track, budget time.Duration) bool {
	address := t.CoverURL
	if address == "" {
		address = thumbURL(t)
	}
	if address == "" || strings.HasPrefix(address, rbxCoverScheme) {
		return false
	}
	lib := filepath.Join(shadowDataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library")
	if _, err := os.Stat(filepath.Join(lib, "Database2", "stm.db")); err != nil {
		return false
	}
	if budget <= 0 {
		budget = stageAlbumArtBudget
	}
	tctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if g.stageAlbumArt(tctx, id, t) {
		return true
	}
	g.stageAlbumArtLater(id, t)
	return false
}

// httpsCover upgrades http:// cover links (NetEase serves them on both): the
// cover embed and the thumbnail proxy accept https only. A NAS track's cover keeps
// its scheme: it is a URL of the NAS the DJ configured, its credentials go to that
// exact origin only, and https on an http NAS's address can be another service (#335).
func httpsCover(t *providers.Track) {
	if isNASProvider(t.Provider) {
		return
	}
	for _, p := range []*string{&t.CoverURL, &t.ThumbURL} {
		if rest, ok := strings.CutPrefix(*p, "http://"); ok {
			*p = "https://" + rest
		}
	}
}

func tidalTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000-0700") }
func playlistJSON(id, title, description string, count int) map[string]any {
	now := tidalTime(time.Now())
	return map[string]any{"uuid": id, "title": title, "numberOfTracks": count, "numberOfVideos": 0, "description": description, "duration": 0, "lastUpdated": now, "created": now, "type": "USER", "publicPlaylist": false, "url": "http://enginex.lan:8080", "image": "", "squareImage": "", "popularity": 0}
}
func (g *tidalGateway) refJSON(id string, ref playlistRef) map[string]any {
	if _, server := kindOfProvider(ref.provider); server || isPeerServerProvider(ref.provider) || ref.provider == listNoticeProvider || ref.provider == rekordboxScope || ref.provider == nasScope {
		return playlistJSON(id, ref.list.Title, "", ref.list.Count)
	}
	label := providerLabels[ref.provider]
	return playlistJSON(id, ref.list.Title, label+" 歌单，经 EngineX OS 下载播放", ref.list.Count)
}
func page(r *http.Request, def int, items []any) map[string]any {
	q := r.URL.Query()
	offset, _ := strconv.Atoi(q.Get("offset"))
	limit, err := strconv.Atoi(q.Get("limit"))
	if err != nil || limit <= 0 {
		limit = def
	}
	offset = max(0, min(offset, len(items)))
	end := min(len(items), offset+min(limit, 10000))
	return map[string]any{"limit": limit, "offset": offset, "totalNumberOfItems": len(items), "items": items[offset:end]}
}
func (g *tidalGateway) playlists(w http.ResponseWriter, r *http.Request) {
	scope := g.s.scope()
	if scope == rekordboxScope { // a computer on the link: no service login to restore first
		g.rbxPlaylistsPage(w, r)
		return
	}
	if scope == nasScope {
		g.nasPlaylistsPage(w, r)
		return
	}
	if _, _, ok := serverScopeOf(scope); ok {
		g.serverPlaylistsPage(w, r, scope)
		return
	}
	if isPeerServerScope(scope) {
		g.peerServerPlaylistsPage(w, r, scope)
		return
	}
	sessions := []*Session{}
	for _, v := range g.sources() {
		if v.Provider == scope {
			sessions = append(sessions, v)
		}
	}
	var failedMu sync.Mutex
	failed := map[*Session]error{}
	lists := each(r.Context(), sessions, func(ctx context.Context, v *Session) ([]providers.Playlist, error) {
		l, err := g.browseLists(ctx, v)
		if err != nil {
			failedMu.Lock()
			failed[v] = err
			failedMu.Unlock()
		}
		return l, err
	})
	favorites := strings.HasSuffix(r.URL.Path, "/favorites/playlists")
	items := []any{}
	var partialErr error
	partialProvider := scope
	markPartial := func(provider string, err error) {
		if err != nil && (partialErr == nil || errors.Is(err, providers.StatusError(401)) || errors.Is(err, providers.StatusError(403))) {
			partialProvider, partialErr = provider, err
		}
	}
	add := func(v map[string]any) {
		if favorites {
			// Favourites wrap the playlist in "item"; flat fields also satisfy flat parsers.
			flat := map[string]any{"item": v}
			for k, f := range v {
				flat[k] = f
			}
			v = flat
		}
		items = append(items, v)
	}
	if n := len(g.s.stemmed(scope)); n > 0 {
		add(playlistJSON(stemsListID(scope), "Stems", "", n))
	}
	for i, v := range sessions {
		if err := failed[v]; err != nil && len(lists[i]) == 0 {
			add(playlistJSON(hintPlaylist, sourceFailedTitle(v.Provider, err), err.Error(), 0))
		} else {
			markPartial(v.Provider, err)
		}
		for _, p := range lists[i] {
			ref := playlistRef{v.ID, v.Provider, p, v.Guest}
			add(g.refJSON(g.addPlaylist(ref), ref))
		}
	}
	// Deezer's public charts need no login; the others explain how to log in.
	if scope == "deezer" {
		var chartErr error
		defaults := each(r.Context(), []*providers.Deezer{g.catalog}, func(ctx context.Context, d *providers.Deezer) ([]providers.Playlist, error) {
			data, err := g.browse.get(ctx, browseKey("deezer", "public", "charts", ""), func(ctx context.Context) (browseData, error) {
				lists, err := d.ChartPlaylists(ctx)
				return browseData{Lists: lists}, err
			})
			chartErr = err
			return data.Lists, err
		})
		for _, p := range defaults[0] {
			ref := playlistRef{"", "deezer", p, false}
			add(g.refJSON(g.addPlaylist(ref), ref))
		}
		if len(defaults[0]) > 0 {
			markPartial("deezer", chartErr)
		}
	}
	if g.s.omniSource() && !favorites && scope != "applemusic" {
		provider, err := g.omniPlaylists(r.Context(), scope, add)
		markPartial(provider, err)
	}
	if scope != "deezer" && len(sessions) == 0 {
		add(playlistJSON(hintPlaylist, hintTitle(scope), "手机打开 http://"+lanHost()+":8080 登录后，歌单会出现在这里", 0))
	}
	if partialErr != nil {
		title, hint := g.incompleteMessage(partialProvider, partialErr)
		ref := playlistRef{provider: listNoticeProvider, list: providers.Playlist{ID: scope, Title: title}}
		v := g.refJSON(g.addPlaylist(ref), ref)
		v["description"] = hint
		add(v)
	}
	respond(w, page(r, 100, items))
}
func (g *tidalGateway) playlist(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("uuid")
	if id == hintPlaylist {
		respond(w, playlistJSON(hintPlaylist, hintTitle(g.s.scope()), "", 0))
		return
	}
	if scope := g.s.scope(); isStemsListID(id, scope) {
		respond(w, playlistJSON(id, "Stems", "", len(g.s.stemmed(scope))))
		return
	}
	ref, ok := g.list(id)
	if !ok {
		err := errors.New("playlist not found")
		g.logPlaylistOpenFailure(r, http.StatusNotFound, id, nil, err)
		fail(w, http.StatusNotFound, err)
		return
	}
	respond(w, g.refJSON(id, ref))
}

func playlistOpenSession(ref *playlistRef) string {
	if ref == nil || ref.session == "" {
		return "none"
	}
	if ref.guest {
		return "guest"
	}
	return "owner"
}

func safeSourceLogID(raw string) string {
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		raw = raw[:i]
	}
	if idx := strings.Index(raw, "://"); idx >= 0 {
		if u, err := url.Parse(raw); err == nil {
			raw = u.Path
		} else {
			rest := raw[idx+3:]
			if slash := strings.IndexByte(rest, '/'); slash >= 0 {
				raw = rest[slash:]
			} else {
				raw = ""
			}
		}
	}
	base := path.Base(raw)
	if base == "" || base == "." || base == "/" {
		return "root"
	}
	return base
}

func playlistOpenSourceID(ref *playlistRef) string {
	if ref == nil {
		return "unresolved"
	}
	id := ref.list.ID
	if ref.provider == nasScope {
		return fmt.Sprintf("nas:%q", safeSourceLogID(id))
	}
	if k, ok := kindOfProvider(ref.provider); ok {
		return fmt.Sprintf("%s:%q", k.scope, safeSourceLogID(id))
	}
	if k, ok := kindOfPeerProvider(ref.provider); ok {
		if _, _, raw, ok := splitPeerServerScopedID(id); ok && isOpaquePeerPlaylistID(raw) {
			return fmt.Sprintf("link%s:%q", k.scope, raw)
		}
		return fmt.Sprintf("link%s:%q", k.scope, safeSourceLogID(id))
	}
	if ref.provider != localProvider {
		return safeSourceLogID(id)
	}
	parts := strings.Split(id, "\x00")
	if len(parts) == 1 {
		return "local"
	}
	switch parts[0] {
	case "nas", "mount", "djay":
		return fmt.Sprintf("%s:%q", parts[0], parts[len(parts)-1])
	default:
		return fmt.Sprintf("usb:%q", parts[len(parts)-1])
	}
}

func (g *tidalGateway) logPlaylistOpenFailure(r *http.Request, status int, id string, ref *playlistRef, err error) {
	provider := "unresolved"
	if ref != nil {
		provider = ref.provider
	}
	errText := sanitizeLogErr(err)
	log.Printf("stream-sync: playlist open failed route=%s status=%d scope=%s playlist=%s provider=%s session=%s source_id=%s error=%s", r.URL.Path, status, g.s.scope(), id, provider, playlistOpenSession(ref), playlistOpenSourceID(ref), errText)
}
func (g *tidalGateway) trackJSON(id int64, t providers.Track) map[string]any {
	// Engine shows the BPM it is given for the track and builds its grid on it. A service's
	// tempo is metadata, often another than the audio's (Supermanera: 84 here, 140 analysed),
	// and a shadow copy, a local file, gets Engine's own analysis: the two units showed
	// different BPMs and grids (2026-11-20). Engine analyses the stream instead, as it does
	// the copy; the row label and the gateway's sort keep the service's tempo. A rekordbox
	// Link track keeps its BPM: its analysis is replayed (#301).
	var bpm any = 0
	if t.Provider == rekordboxScope {
		bpm = t.BPM
	}
	names := t.Artists
	if len(names) == 0 && t.Artist != "" {
		names = []string{t.Artist}
	}
	artists := []any{}
	for i, name := range names {
		kind := "FEATURED"
		if i == 0 {
			kind = "MAIN"
		}
		artists = append(artists, map[string]any{"id": tidalNumericID(name), "name": name, "type": kind, "picture": nil})
	}
	var artist any
	if len(artists) > 0 {
		artist = artists[0]
	}
	return map[string]any{"id": id, "title": t.Title, "bpm": bpm, "duration": t.DurationMS / 1000, "replayGain": 0, "peak": 1, "allowStreaming": t.Provider != listNoticeProvider, "streamReady": t.Provider != listNoticeProvider, "premiumStreamingOnly": false, "trackNumber": 1, "volumeNumber": 1, "version": nil, "popularity": 0, "copyright": labelWithBPM(t), "url": "http://enginex.lan:8080", "isrc": t.ISRC, "editable": false, "explicit": false, "audioQuality": "LOSSLESS", "audioModes": []string{"STEREO"}, "artist": artist, "artists": artists, "album": map[string]any{"id": tidalNumericID(t.Album), "title": t.Album, "cover": nil, "vibrantColor": nil, "videoCover": nil}, "mixes": map[string]any{}}
}

// trackItems wraps each track as {"item":…,"type":"track"} (playlist items and
// favourites) and repeats its fields flat, as plain /tracks listings return them.
func (g *tidalGateway) trackItems(session string, guest bool, tracks []providers.Track) []any {
	refs := make([]trackRef, 0, len(tracks))
	for _, t := range tracks {
		refs = append(refs, trackRef{track: t, session: session, guest: guest})
	}
	return g.refItems(refs)
}
func (g *tidalGateway) refItems(refs []trackRef) []any {
	items := make([]any, 0, len(refs))
	for _, ref := range refs {
		id := g.addTrack(ref)
		if id == 0 {
			continue
		}
		v := g.trackJSON(id, ref.track)
		flat := map[string]any{"item": v, "type": "track"}
		for k, f := range v {
			flat[k] = f
		}
		items = append(items, flat)
	}
	g.prewarmArt(refs)
	return items
}
func camelotRank(k string) (int, bool) {
	n, m, ok := enginedb.Camelot(k)
	if !ok || n < 1 || n > 12 {
		return -1, false
	}
	offset := 0
	if m == 'B' {
		offset = 1
	}
	return (n-1)*2 + offset, true
}

func sortStreamingTracks(refs []trackRef, role, order string) {
	role = strings.ToLower(strings.TrimSpace(role))
	order = strings.ToLower(strings.TrimSpace(order))
	desc := order == "desc"
	switch role {
	case "bpm":
		sort.SliceStable(refs, func(i, j int) bool {
			a, b := refs[i].track.BPM, refs[j].track.BPM
			validA, validB := a > 0, b > 0
			if !validA && !validB {
				return false
			}
			if !validA {
				return false
			}
			if !validB {
				return true
			}
			if desc {
				return a > b
			}
			return a < b
		})
	case "key":
		sort.SliceStable(refs, func(i, j int) bool {
			rankA, okA := camelotRank(refs[i].track.Key)
			rankB, okB := camelotRank(refs[j].track.Key)
			if !okA && !okB {
				return false
			}
			if !okA {
				return false
			}
			if !okB {
				return true
			}
			if desc {
				return rankA > rankB
			}
			return rankA < rankB
		})
	case "rating":
		sort.SliceStable(refs, func(i, j int) bool {
			a, b := refs[i].track.Rating, refs[j].track.Rating
			if a == b {
				return strings.ToLower(refs[i].track.Title) < strings.ToLower(refs[j].track.Title)
			}
			if desc {
				return a > b
			}
			return a < b
		})
	case "length", "duration":
		sort.SliceStable(refs, func(i, j int) bool {
			a, b := refs[i].track.DurationMS, refs[j].track.DurationMS
			if desc {
				return a > b
			}
			return a < b
		})
	case "song", "title":
		sort.SliceStable(refs, func(i, j int) bool {
			a, b := strings.ToLower(refs[i].track.Title), strings.ToLower(refs[j].track.Title)
			if desc {
				return a > b
			}
			return a < b
		})
	case "artist":
		sort.SliceStable(refs, func(i, j int) bool {
			a, b := strings.ToLower(refs[i].track.Artist), strings.ToLower(refs[j].track.Artist)
			if desc {
				return a > b
			}
			return a < b
		})
	}
}

// ratingCacheTTL bounds how stale a rating may be; playlistTracks runs on every
// browse, and the two libraries are scanned in full (all rated rows), so the
// result is reused for a short while. Tests set it to 0.
var ratingCacheTTL = 30 * time.Second

var ratingCache struct {
	sync.Mutex
	dir          string
	at           time.Time
	ids, byNames map[string]int
}

// loadRatings reads every rated row of stm.db (by origin id and uri, then by
// title+artist) and m.db (by title+artist). ok is false when a library could
// not be read to the end, so the partial result is not cached.
func loadRatings(ctx context.Context, libDir string) (idRatings, nameRatings map[string]int, ok bool) {
	idRatings = make(map[string]int)
	nameRatings = make(map[string]int)
	ok = true

	readDB := func(dbName string, isStm bool) {
		p := filepath.Join(libDir, dbName)
		if _, err := os.Stat(p); err != nil {
			return
		}
		db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: p}).String()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(500)")
		if err != nil {
			ok = false
			return
		}
		defer db.Close()

		if isStm {
			rows, err := db.QueryContext(ctx, `SELECT COALESCE(originTrackId, 0), COALESCE(uri, ''), COALESCE(title, ''), COALESCE(artist, ''), rating FROM Track WHERE rating > 0`)
			if err != nil {
				ok = false
			} else {
				defer rows.Close()
				for rows.Next() {
					var origID int64
					var uri, title, artist string
					var rating int
					if err := rows.Scan(&origID, &uri, &title, &artist, &rating); err == nil && rating > 0 {
						if origID > 0 {
							idRatings[strconv.FormatInt(origID, 10)] = rating
						}
						if uri != "" {
							idRatings[uri] = rating
						}
						key := strings.ToLower(strings.TrimSpace(title)) + "\x00" + strings.ToLower(strings.TrimSpace(artist))
						nameRatings[key] = rating
					}
				}
				if rows.Err() != nil {
					ok = false
				}
			}
		} else {
			rows, err := db.QueryContext(ctx, `SELECT title, artist, rating FROM Track WHERE rating > 0`)
			if err != nil {
				ok = false
			} else {
				defer rows.Close()
				for rows.Next() {
					var title, artist string
					var rating int
					if err := rows.Scan(&title, &artist, &rating); err == nil && rating > 0 {
						key := strings.ToLower(strings.TrimSpace(title)) + "\x00" + strings.ToLower(strings.TrimSpace(artist))
						// A streaming track's own rating (stm.db) wins over a local file of the same name.
						if _, has := nameRatings[key]; !has {
							nameRatings[key] = rating
						}
					}
				}
				if rows.Err() != nil {
					ok = false
				}
			}
		}
	}

	readDB("stm.db", true)
	readDB("m.db", false)
	return idRatings, nameRatings, ok
}

func cachedRatings(ctx context.Context) (map[string]int, map[string]int) {
	libDir := filepath.Join(shadowDataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2")
	ratingCache.Lock()
	defer ratingCache.Unlock()
	if ratingCache.dir == libDir && time.Since(ratingCache.at) < ratingCacheTTL {
		return ratingCache.ids, ratingCache.byNames
	}
	ids, names, ok := loadRatings(ctx, libDir)
	if ok {
		ratingCache.dir, ratingCache.at, ratingCache.ids, ratingCache.byNames = libDir, time.Now(), ids, names
	}
	return ids, names
}

func (g *tidalGateway) enrichRatingsFromDB(ctx context.Context, tracks []providers.Track) {
	idRatings, nameRatings := cachedRatings(ctx)
	for i := range tracks {
		if tracks[i].Rating > 0 {
			continue
		}
		if r, ok := idRatings[tracks[i].ID]; ok {
			tracks[i].Rating = r
			continue
		}
		uri := "streaming://TIDAL/Track/" + tracks[i].ID
		if r, ok := idRatings[uri]; ok {
			tracks[i].Rating = r
			continue
		}
		key := strings.ToLower(strings.TrimSpace(tracks[i].Title)) + "\x00" + strings.ToLower(strings.TrimSpace(tracks[i].Artist))
		if r, ok := nameRatings[key]; ok {
			tracks[i].Rating = r
		}
	}
}

func (g *tidalGateway) playlistTracks(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("uuid")
	if id == hintPlaylist {
		respond(w, page(r, 500, []any{}))
		return
	}
	if scope := g.s.scope(); isStemsListID(id, scope) {
		g.stemsListTracks(w, r, scope)
		return
	}
	ref, ok := g.list(id)
	if !ok {
		err := errors.New("playlist not found")
		g.logPlaylistOpenFailure(r, http.StatusNotFound, id, nil, err)
		fail(w, http.StatusNotFound, err)
		return
	}
	if ref.provider == listNoticeProvider {
		respond(w, page(r, 500, []any{}))
		return
	}
	if ref.provider == rekordboxScope {
		g.rbxTracks(w, r, ref)
		return
	}

	q := r.URL.Query()
	sortParam := strings.ToLower(q.Get("sort"))
	orderParam := strings.ToLower(q.Get("order"))
	role := sortParam
	order := orderParam
	if role == "" && orderParam != "" && orderParam != "asc" && orderParam != "desc" {
		role = orderParam
		order = ""
	}
	if role == "" || role == "default" {
		g.s.uiMu.Lock()
		ui := g.s.loadUI()
		g.s.uiMu.Unlock()
		if role == "" {
			role = strings.ToLower(ui.StreamSortRole)
		}
		if order == "" {
			order = strings.ToLower(ui.StreamSortOrder)
		}
	}
	if order == "" {
		order = "asc"
	}

	if ref.provider == nasScope {
		g.nasTracks(w, r, id, ref, role, order)
		return
	}
	if _, ok := kindOfProvider(ref.provider); ok {
		g.serverTracks(w, r, id, ref, role, order)
		return
	}
	if isPeerServerProvider(ref.provider) {
		g.peerServerTracks(w, r, id, ref, role, order)
		return
	}
	if ref.provider == localProvider {
		refs, err := g.s.driveListTracks(r.Context(), ref.list.ID)
		if err != nil {
			g.logPlaylistOpenFailure(r, http.StatusNotFound, id, &ref, err)
			fail(w, http.StatusNotFound, err)
			return
		}
		localTracks := make([]providers.Track, len(refs))
		for i := range refs {
			localTracks[i] = refs[i].track
		}
		g.enrichRatingsFromDB(r.Context(), localTracks)
		for i := range refs {
			refs[i].track.Rating = localTracks[i].Rating
		}
		if role != "" && role != "default" {
			sortStreamingTracks(refs, role, order)
		}
		respond(w, page(r, 500, g.refItems(refs)))
		return
	}
	var p providers.Provider = g.catalog
	guest, session := false, ref.session
	if ref.session == "" && ref.provider == "soundcloud" {
		sc := g.s.ownerSoundCloud()
		if sc == nil {
			err := errors.New("soundcloud: not connected")
			g.logPlaylistOpenFailure(r, http.StatusNotFound, id, &ref, err)
			fail(w, http.StatusNotFound, err)
			return
		}
		p = sc
	} else if ref.session != "" {
		v := g.sessionByID(ref.session)
		if v == nil && !ref.guest { // the owner's login after a restart (#73)
			for _, o := range g.sources() {
				if !o.Guest && o.Provider == ref.provider {
					v = o
				}
			}
		}
		if v == nil {
			err := errors.New("login expired; sign in again at " + lanHost() + ":8080")
			g.logPlaylistOpenFailure(r, http.StatusNotFound, id, &ref, err)
			fail(w, http.StatusNotFound, err)
			return
		}
		p, guest, session = v.p, v.Guest, v.ID
	}
	tracks, err := g.browseTracks(r.Context(), ref.provider, session, p, ref.list.ID)
	if err != nil && len(tracks) == 0 {
		status := 502
		if errors.Is(err, errBrowseTooLarge) {
			status = 400
		}
		g.logPlaylistOpenFailure(r, status, id, &ref, err)
		fail(w, status, err)
		return
	}
	if len(tracks) > maxPlaylistTracks {
		err := errors.New("playlist too large")
		g.logPlaylistOpenFailure(r, http.StatusBadRequest, id, &ref, err)
		fail(w, http.StatusBadRequest, err)
		return
	}
	g.s.cfg.BPM.Enrich(r.Context(), tracks)
	g.enrichRatingsFromDB(r.Context(), tracks)

	refs := make([]trackRef, 0, len(tracks))
	for _, t := range tracks {
		refs = append(refs, trackRef{track: t, session: session, guest: guest})
	}
	if role != "" && role != "default" {
		sortStreamingTracks(refs, role, order)
	}
	items := g.refItems(refs)
	if err != nil {
		items = append(items, g.incompleteTrack(ref.provider, browseKey(ref.provider, session, "tracks", ref.list.ID), err))
	}
	respond(w, page(r, 500, items))
}

// favoriteTracks maps to the owner's NetEase "liked songs", which NetEase
// always returns as the first playlist of /user/playlist.
func (g *tidalGateway) favoriteTracks(w http.ResponseWriter, r *http.Request) {
	items := []any{}
	scope := g.s.scope()
	for _, v := range g.sources() {
		if v.Guest || v.Provider != scope {
			continue
		}
		var tracks []providers.Track
		var err error
		switch scope {
		case "netease":
			var lists []providers.Playlist
			if lists, err = g.browseLists(r.Context(), v); len(lists) > 0 {
				tracks, err = g.browseTracks(r.Context(), scope, v.ID, v.p, lists[0].ID)
			}
		case "spotify":
			tracks, err = g.browseTracks(r.Context(), scope, v.ID, v.p, providers.SpotifyLikedID)
		case "soundcloud":
			tracks, err = g.browseTracks(r.Context(), scope, v.ID, v.p, "likes")
		case "applemusic":
			tracks, err = g.browseTracks(r.Context(), scope, v.ID, v.p, providers.AppleMusicLikedID)
		}
		if err != nil && len(tracks) == 0 {
			status := 502
			if errors.Is(err, errBrowseTooLarge) {
				status = 400
			}
			fail(w, status, err)
			return
		}
		if len(tracks) > maxPlaylistTracks {
			fail(w, 400, errors.New("playlist too large"))
			return
		}
		if len(tracks) > 0 {
			g.s.cfg.BPM.Enrich(r.Context(), tracks)
			items = g.trackItems(v.ID, false, tracks)
			if err != nil {
				items = append(items, g.incompleteTrack(scope, browseKey(scope, v.ID, "favorites", ""), err))
			}
		}
		break
	}
	respond(w, page(r, 500, items))
}

// ownerNetease is the owner's NetEase session while the deck is showing NetEase.
func (g *tidalGateway) ownerNetease() (*Session, *providers.Netease) {
	if g.s.scope() != "netease" {
		return nil, nil
	}
	for _, v := range g.sources() {
		if n, ok := v.p.(*providers.Netease); ok && !v.Guest {
			return v, n
		}
	}
	return nil, nil
}

func albumJSON(id any, title, copyright string, count int, artistNames []string) map[string]any {
	names := []any{}
	for i, name := range artistNames {
		if name == "" {
			continue
		}
		kind := "FEATURED"
		if len(names) == 0 && i == 0 {
			kind = "MAIN"
		}
		names = append(names, map[string]any{"id": tidalNumericID(name), "name": name, "type": kind, "picture": nil})
	}
	var main any
	if len(names) > 0 {
		main = names[0]
	}
	v := map[string]any{"id": id, "title": title, "numberOfTracks": count, "numberOfVideos": 0, "numberOfVolumes": 1, "duration": 0, "releaseDate": "2000-01-01", "streamStartDate": "2000-01-01T00:00:00.000+0000", "cover": nil, "streamReady": true, "allowStreaming": true, "premiumStreamingOnly": false, "copyright": copyright, "explicit": false, "popularity": 0, "audioQuality": "LOSSLESS", "audioModes": []string{"STEREO"}, "type": "ALBUM", "url": "http://enginex.lan:8080", "artist": main, "artists": names}
	flat := map[string]any{"item": v, "created": tidalTime(time.Now())}
	for k, f := range v {
		flat[k] = f
	}
	return flat
}

func (g *tidalGateway) favoriteAlbums(w http.ResponseWriter, r *http.Request) {
	items := []any{}
	if _, n := g.ownerNetease(); n != nil {
		albums, err := n.FavoriteAlbums(r.Context())
		if err != nil {
			log.Printf("stream-sync: gateway source failed: %v", err)
			if len(albums) == 0 {
				fail(w, 502, err)
				return
			}
		}
		for _, a := range albums {
			artists := make([]string, 0, len(a.Artists))
			for _, artist := range a.Artists {
				artists = append(artists, artist.Name)
			}
			items = append(items, albumJSON(a.ID, a.Name, providerLabels["netease"], a.Size, artists))
		}
	} else if g.s.scope() == "applemusic" {
		for _, v := range g.sourcesFor("applemusic") {
			am, ok := v.p.(*providers.AppleMusic)
			if !ok || v.Guest {
				continue
			}
			albums, err := am.FavoriteAlbums(r.Context())
			if err != nil {
				log.Printf("stream-sync: gateway source failed: %v", err)
				if len(albums) == 0 {
					fail(w, 502, err)
					return
				}
			}
			for _, al := range albums {
				id := g.addAlbum(albumRef{session: v.ID, provider: "applemusic", listID: al.ListID, guest: v.Guest})
				items = append(items, albumJSON(id, al.Name, providerLabels["applemusic"], al.TrackCount, []string{al.ArtistName}))
			}
			break
		}
	}
	respond(w, page(r, 100, items))
}

func (g *tidalGateway) albumTracks(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if numID, parseErr := strconv.ParseInt(idStr, 10, 64); parseErr == nil {
		if ref, ok := g.album(numID); ok {
			v := g.sessionByID(ref.session)
			if v == nil && !ref.guest {
				for _, o := range g.sourcesFor(ref.provider) {
					if !o.Guest && o.Provider == ref.provider {
						v = o
					}
				}
			}
			if v == nil {
				fail(w, 404, errors.New("login expired; sign in again at "+lanHost()+":8080"))
				return
			}
			tracks, err := g.browseTracks(r.Context(), ref.provider, v.ID, v.p, ref.listID)
			if err != nil && len(tracks) == 0 {
				fail(w, 502, err)
				return
			}
			g.s.cfg.BPM.Enrich(r.Context(), tracks)
			g.enrichRatingsFromDB(r.Context(), tracks)
			items := g.trackItems(v.ID, v.Guest, tracks)
			if err != nil {
				items = append(items, g.incompleteTrack(ref.provider, browseKey(ref.provider, v.ID, "tracks", ref.listID), err))
			}
			respond(w, page(r, 500, items))
			return
		}
	}
	session, n := g.ownerNetease()
	if n == nil {
		respond(w, page(r, 100, []any{}))
		return
	}
	tracks, err := g.browseTracks(r.Context(), "netease", session.ID, n, "album:"+idStr)
	if err != nil && len(tracks) == 0 {
		fail(w, 502, err)
		return
	}
	g.s.cfg.BPM.Enrich(r.Context(), tracks)
	items := g.trackItems(session.ID, false, tracks)
	if err != nil {
		items = append(items, g.incompleteTrack("netease", browseKey("netease", session.ID, "tracks", "album:"+idStr), err))
	}
	respond(w, page(r, 500, items))
}

func (g *tidalGateway) search(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("query"))
	if query == "" || len(query) > 200 {
		fail(w, 400, errors.New("query required"))
		return
	}
	// Providers return one page, but Engine asks for six per keystroke. Answering
	// the rest locally keeps fast typing from tripping NetEase's rate limit, which
	// would empty the results of the query that counts.
	if offset, _ := strconv.Atoi(r.URL.Query().Get("offset")); offset > 0 {
		none := page(r, 50, []any{})
		respond(w, map[string]any{"tracks": none, "playlists": none, "albums": none, "artists": none})
		return
	}
	scope := g.s.scope()
	empty := map[string]any{"limit": 10, "offset": 0, "totalNumberOfItems": 0, "items": []any{}}
	if !g.s.omniSource() { // the selected source alone, as before
		trackItems, listItems := g.selectedSearch(r.Context(), query, scope)
		respond(w, map[string]any{"tracks": page(r, 50, trackItems), "playlists": page(r, 50, listItems), "albums": empty, "artists": empty})
		return
	}
	// OmniSource: the selected source is what the DJ searched. It is searched beside the
	// drives, djay and servers and is never cut: the answer waits for it, as without
	// OmniSource (WebDAV round 11b). OmniSource's extras add no time: the answer goes out
	// at the later of "selected source done" and OmniSource's deadline, and an extra still
	// running or waiting then (a drive, djay or a server) is left out (omniSearch).
	selected := make(chan struct{})
	var trackItems, listItems []any
	go func() {
		defer close(selected)
		trackItems, listItems = g.selectedSearch(r.Context(), query, scope)
	}()
	omni := g.omniSearch(r.Context(), query, selected) // returns once selected is done
	trackItems = append(omni, trackItems...)           // the DJ's own drives first
	respond(w, map[string]any{"tracks": page(r, 50, trackItems), "playlists": page(r, 50, listItems), "albums": empty, "artists": empty})
}

// selectedSearch searches the selected source (scope): a streaming service, the NAS
// slot's SMB server, or a server's own entry, within each source's own budget.
func (g *tidalGateway) selectedSearch(ctx context.Context, query, scope string) (trackItems, listItems []any) {
	type source struct {
		session, provider string
		guest             bool
		p                 any
	}
	sources := []source{}
	listing := uint64(0) // set for a NAS search, the only source then
	var slot *serverConn
	if scope == nasScope {
		listing = g.s.jobs.NASGen() + 1 // before the NAS settings are read (#335)
		// Through the slot's connection: switching NAS off, or another slot, drops it,
		// which cancels this search and closes its SMB connections (WebDAV round 4).
		if slot = g.s.ownerSMBConn(); slot != nil {
			sources = append(sources, source{session: nasScope, provider: nasScope, p: connSearcher{slot}})
		}
	} else {
		// Gateway search deliberately requires a login, including services whose
		// provider APIs also support anonymous/public search.
		for _, v := range g.sourcesFor(scope) {
			if v.Provider == scope {
				sources = append(sources, source{v.ID, v.Provider, v.Guest, v.p})
			}
		}
	}
	var tracks [][]providers.Track
	var lists [][]providers.Playlist
	if g.pause != nil {
		g.pause("search")
	}
	// A NAS search is cached under its generation: one begun before a NAS change is
	// never served after it, even when its load began after the reset cleared the cache.
	cacheSession := func(v source) string {
		if listing != 0 {
			return fmt.Sprintf("%s@%d", v.session, listing-1)
		}
		return v.session
	}
	var searches sync.WaitGroup
	searches.Add(2)
	go func() {
		defer searches.Done()
		tracks = each(ctx, sources, func(ctx context.Context, v source) ([]providers.Track, error) {
			if p, ok := v.p.(trackSearcher); ok {
				return g.searchTracks(ctx, v.provider, cacheSession(v), p, query)
			}
			return nil, nil
		})
	}()
	go func() {
		defer searches.Done()
		lists = each(ctx, sources, func(ctx context.Context, v source) ([]providers.Playlist, error) {
			if p, ok := v.p.(playlistSearcher); ok {
				return g.searchLists(ctx, v.provider, cacheSession(v), p, query)
			}
			return nil, nil
		})
	}()
	searches.Wait()
	if slot != nil && slot.ctx.Err() != nil {
		return []any{}, []any{} // NAS switched off (or the slot changed) during the search: nothing of it
	}
	trackItems, listItems = []any{}, []any{}
	for i, v := range sources {
		g.s.cfg.BPM.Enrich(ctx, tracks[i])
		for _, t := range tracks[i] {
			if id := g.addTrack(trackRef{track: t, session: v.session, guest: v.guest, listing: listing}); id != 0 {
				trackItems = append(trackItems, g.trackJSON(id, t))
			}
		}
		for _, p := range lists[i] {
			ref := playlistRef{v.session, v.provider, p, v.guest}
			if id := g.addPlaylistAt(ref, listing); id != "" {
				listItems = append(listItems, g.refJSON(id, ref))
			}
		}
	}
	if _, _, ok := serverScopeOf(scope); ok { // that server, in the NAS search's time budget
		var own []trackRef // one server: its rows are given once, before serverSearch returns
		g.serverSearch(ctx, query, scope, "", func(_, _ int, refs []trackRef, live func() bool) {
			if live() {
				own = refs
			}
		})
		for _, ref := range own {
			if id := g.addTrack(ref); id != 0 {
				trackItems = append(trackItems, g.trackJSON(id, ref.track))
			}
		}
	}
	if k, peerKey, serverID, ok := parsePeerServerScope(scope); ok {
		for _, ref := range g.peerServerSearchOne(ctx, query, k, peerKey, serverID) {
			if id := g.addTrack(ref); id != 0 {
				trackItems = append(trackItems, g.trackJSON(id, ref.track))
			}
		}
	}
	return trackItems, listItems
}
func (g *tidalGateway) lookup(w http.ResponseWriter, raw string) (int64, trackRef, bool) {
	id, err := strconv.ParseInt(raw, 10, 64)
	g.mu.Lock()
	ref, ok := g.tracks[id]
	if ok {
		g.seq++
		g.trackSeen[id] = g.seq
	}
	g.mu.Unlock()
	if err != nil || !ok || ref.track.Provider == listNoticeProvider {
		fail(w, 404, errors.New("track not found; browse it on the deck first"))
		return 0, trackRef{}, false
	}
	if g.pause != nil {
		g.pause("lookup")
	}
	return id, ref, true
}

// gatewayTrackID returns the numeric track ID when net is a TIDAL gateway URI
// (streaming://TIDAL/Track/<id>, matching the prefix case-insensitively),
// rejecting other built-in streaming providers (Beatport, SoundCloud, Dropbox,
// Apple Music, etc.) so their IDs never collide with gateway track IDs.
func gatewayTrackID(net string) (int64, bool) {
	if len(net) <= len(streamingTrackURI) || !strings.EqualFold(net[:len(streamingTrackURI)], streamingTrackURI) {
		return 0, false
	}
	rest := net[len(streamingTrackURI):]
	if rest == "" || strings.ContainsAny(rest, "/?#") {
		return 0, false
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// streamedFile is the local file of a row Engine loaded from the gateway
// (streaming://TIDAL/Track/<id>): the drive file of an OmniSource row, or the
// finished download. "" when there is none yet.
func (g *tidalGateway) streamedFile(net string) string {
	id, ok := gatewayTrackID(net)
	if !ok {
		return ""
	}
	g.mu.Lock()
	ref, ok := g.tracks[id]
	g.mu.Unlock()
	switch {
	case !ok:
		return ""
	case ref.file != "":
		p, _ := localFile(ref)
		return p
	case g.s.jobs != nil:
		return g.s.jobs.FileAt(ref.track, ref.gen)
	}
	return ""
}

// streamedTitle is the title this gateway gave Engine for a deck's streaming uri, "" when the ID is not one of its own.
// Engine stores it in the track's row, and IDs are per player, so it tells this player's row from another player's
// under the same ID.
func (g *tidalGateway) streamedTitle(net string) string {
	id, ok := gatewayTrackID(net)
	if !ok {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tracks[id].track.Title
}

// streamedMeta returns the gateway ID, provider, and whether the track is a local drive file
// for a streaming:// URI registered on this gateway.
func (g *tidalGateway) streamedMeta(net string) (id int64, provider string, isLocal bool, ok bool) {
	tid, found := gatewayTrackID(net)
	if !found {
		return 0, "", false, false
	}
	g.mu.Lock()
	ref, found := g.tracks[tid]
	g.mu.Unlock()
	if !found {
		return 0, "", false, false
	}
	return tid, ref.track.Provider, ref.file != "", true
}

// rekordboxLoaded is the computer's address and rekordbox track id behind a deck's
// streaming uri when that row came from the rekordbox source.
func (g *tidalGateway) rekordboxLoaded(net string) (ip string, id uint32, ok bool) {
	gid, found := gatewayTrackID(net)
	if !found {
		return "", 0, false
	}
	g.mu.Lock()
	ref, found := g.tracks[gid]
	g.mu.Unlock()
	parts := strings.Split(ref.track.ID, "\x00")
	if !found || ref.track.Provider != rekordboxScope || len(parts) != 3 {
		return "", 0, false
	}
	n, err := strconv.ParseUint(parts[2], 10, 32)
	return parts[1], uint32(n), err == nil
}

// playable is lookup for a row about to play: a rekordbox row first gets its audio file on
// the deck, which can take a while (a copy over the network), then it is a drive row.
func (g *tidalGateway) playable(w http.ResponseWriter, r *http.Request, raw string) (int64, trackRef, bool) {
	id, ref, ok := g.lookup(w, raw)
	if ok && ref.track.Provider == rekordboxScope {
		http.NewResponseController(w).SetWriteDeadline(time.Time{})
		var err error
		if ref, err = g.rbxPrepare(r.Context(), id, ref); err != nil {
			fail(w, 502, err)
			return 0, trackRef{}, false
		}
	}
	return id, ref, ok
}
func (g *tidalGateway) setWebDAVDuration(id int64, ref trackRef, durMS, fileSize int64, rawID string, sh *providers.SelfHostedProvider) trackRef {
	if durMS <= 0 {
		return ref
	}
	ref.track.DurationMS = durMS
	key := refKey(ref)
	g.mu.Lock()
	if cur, ok := g.tracks[id]; ok && refKey(cur) == key {
		cur.track.DurationMS = durMS
		g.tracks[id] = cur
		g.scheduleSave()
	}
	g.mu.Unlock()
	if sh != nil && rawID != "" {
		sh.CacheWebDAVDuration(rawID, durMS, fileSize)
	}
	return ref
}

func (g *tidalGateway) ensureWebDAVDuration(ctx context.Context, id int64, ref trackRef) trackRef {
	if ref.track.Provider != webdavScope || ref.track.DurationMS > 0 || g.s == nil || g.s.jobs == nil {
		return ref
	}
	rawID := ref.track.ID
	if _, _, ok := rowServer(ref.track); ok {
		_, rawID, _ = splitServerID(ref.track.ID)
	}
	sh := g.s.jobs.selfHostedFor(ref.track)
	if local := g.s.jobs.FileAt(ref.track, ref.gen); local != "" {
		if durMS := compat.AudioDurationFile(local); durMS > 0 {
			var fileSize int64
			if st, err := os.Stat(local); err == nil {
				fileSize = st.Size()
			}
			return g.setWebDAVDuration(id, ref, durMS, fileSize, rawID, sh)
		}
	}
	if sh == nil {
		return ref
	}
	if durMS := sh.ProbeWebDAVDurationMS(ctx, rawID); durMS > 0 {
		// ProbeWebDAVDurationMS already recorded both durMS and the GET Content-Range/Length size.
		return g.setWebDAVDuration(id, ref, durMS, 0, rawID, nil)
	}
	return ref
}

func (g *tidalGateway) trackInfo(w http.ResponseWriter, r *http.Request) {
	if id, ref, ok := g.lookup(w, r.PathValue("id")); ok {
		ref = g.ensureWebDAVDuration(r.Context(), id, ref)
		// Lists preview a catalog tempo. A track on a deck is Engine's to analyse.
		t := ref.track
		if t.Provider != rekordboxScope {
			t.BPM, t.Key = 0, ""
		}
		respond(w, g.trackJSON(id, t))
	}
}

// streamTarget returns the media URL and its manifest codec.
func (g *tidalGateway) streamTarget(r *http.Request, id int64, ref trackRef) (address, codec string) {
	codec = "flac"
	ext := "flac"
	// A cold Spotify match has no known format yet. Keep #269's nonblocking
	// carrier filename; once cached, advertise the actual file format.
	if ref.track.Provider == "spotify" {
		codec, ext = "mp3", "mp3"
	}
	if ref.file != "" {
		suffix := strings.ToLower(path.Ext(ref.file))
		codec = localCodecs[suffix]
		switch codec {
		case "mp3", "wav", "aiff":
			ext = strings.TrimPrefix(suffix, ".")
		case "flac":
		default:
			ext = "mp4"
		}
	} else if g.s.jobs != nil {
		switch strings.ToLower(path.Ext(g.s.jobs.FileAt(ref.track, ref.gen))) {
		case ".flac":
			codec, ext = "flac", "flac"
		case ".mp3":
			codec, ext = "mp3", "mp3"
		case ".ogg":
			codec, ext = "vorbis", "ogg"
			if ref.track.Provider == "spotify" {
				// #277: the recognized mp3 naming tag retains a filename; the
				// native reader still probes the legacy Vorbis bytes.
				codec, ext = "mp3", "mp3"
			}
		case ".mp4", ".m4a", ".aac":
			// Engine saves this codec as .mp4, which its AAC reader opens.
			codec, ext = "mp4a.40.2", "mp4"
		case ".wav":
			codec, ext = "wav", "wav"
		}
	}
	host := r.Host
	if host == "" {
		host = "127.0.0.1:8080"
	}
	return "http://" + host + "/v1/stream/" + strconv.FormatInt(id, 10) + "." + ext, codec
}

// Spotify defers a cold match to the media request to preserve #269 carrier
// isolation. Other variable-codec sources download before returning a manifest.
// fetchFailStatus: a NAS track listed before the NAS changed is gone (#335).
func fetchFailStatus(err error) int {
	if errors.Is(err, errNASChanged) || errors.Is(err, errServerGone) {
		return http.StatusNotFound
	}
	return http.StatusBadGateway
}

func (g *tidalGateway) knownCodec(w http.ResponseWriter, r *http.Request, ref trackRef) bool {
	return g.knownCodecAt(w, r, 0, ref)
}

func (g *tidalGateway) knownCodecAt(w http.ResponseWriter, r *http.Request, id int64, ref trackRef) bool {
	j := g.s.jobs
	if isNASKey(trackKey(ref.track)) && ref.gen != j.NASGen() { // also for a cached file (#335)
		fail(w, http.StatusNotFound, errNASChanged)
		return false
	}
	if !g.s.peerTrackLive(ref.track) {
		fail(w, http.StatusNotFound, errServerGone)
		return false
	}
	if g.pause != nil {
		g.pause("codec")
	}
	if ref.file != "" || ref.track.Provider == "spotify" || j == nil {
		return true
	}
	if local := j.FileAt(ref.track, ref.gen); local != "" {
		if ref.track.Provider == webdavScope && ref.track.DurationMS == 0 {
			if id == 0 {
				g.mu.Lock()
				id = g.ids[refKey(ref)]
				g.mu.Unlock()
			}
			if id != 0 {
				g.ensureWebDAVDuration(r.Context(), id, ref)
			}
		}
		return true
	}
	// These providers can deliver different codecs regardless of the quality setting.
	switch ref.track.Provider {
	case "soundcloud", "beatport", "webdav", "subsonic", "plex", "smb", peerWebDAVProvider, peerSMBProvider:
	default:
		if !j.Lossy() {
			return true
		}
	}
	http.NewResponseController(w).SetWriteDeadline(time.Time{})
	local, err := j.FetchAt(r.Context(), ref.session, ref.track, ref.guest, ref.gen)
	if err != nil {
		fail(w, fetchFailStatus(err), err)
		return false
	}
	if ref.track.Provider == webdavScope && ref.track.DurationMS == 0 && local != "" {
		if id == 0 {
			g.mu.Lock()
			id = g.ids[refKey(ref)]
			g.mu.Unlock()
		}
		if id != 0 {
			rawID := ref.track.ID
			if _, _, ok := rowServer(ref.track); ok {
				_, rawID, _ = splitServerID(ref.track.ID)
			}
			var fileSize int64
			if st, statErr := os.Stat(local); statErr == nil {
				fileSize = st.Size()
			}
			g.setWebDAVDuration(id, ref, compat.AudioDurationFile(local), fileSize, rawID, j.selfHostedFor(ref.track))
		}
	}
	return true
}
func (g *tidalGateway) playbackInfo(w http.ResponseWriter, r *http.Request) {
	id, ref, ok := g.playable(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	if ref.track.Provider == rekordboxScope {
		g.rbxRefreshLoad(r.Context(), id)
	}
	log.Printf("stream-sync: load track=%d provider=%s scope=%s step=request api=manifest", id, ref.track.Provider, g.s.scope())
	if !g.knownCodecAt(w, r, id, ref) {
		return
	}
	address, codec := g.streamTarget(r, id, ref)
	mime := "audio/flac"
	if codec == "mp3" {
		mime = "audio/mpeg"
	} else if ext := path.Ext(address); ext == ".mp4" {
		mime = "audio/mp4"
	} else if ext == ".ogg" {
		mime = "audio/ogg"
	}
	if ref.track.Provider == "spotify" && g.s.jobs != nil && strings.EqualFold(path.Ext(g.s.jobs.File(ref.track)), ".ogg") {
		mime = "audio/ogg" // #277: the naming tag does not change legacy Ogg bytes.
	}
	if ref.file != "" {
		mime = localMIMEs[localCodecs[strings.ToLower(path.Ext(ref.file))]]
	}
	manifest, _ := json.Marshal(map[string]any{"mimeType": mime, "codecs": codec, "encryptionType": "NONE", "urls": []string{address}})
	if ref.file == "" && ref.track.Provider != rekordboxScope && ref.track.Provider != localProvider && g.s.jobs != nil {
		if p := g.s.jobs.FileAt(ref.track, ref.gen); p != "" {
			g.s.enqueueStreamOverviewStep(id, ref.track.Provider, p, fmt.Sprintf("streaming://TIDAL/Track/%d", id), "manifest")
		} else {
			log.Printf("stream-sync: stream-overview track=%d provider=%s step=manifest result=skip reason=no-local-file", id, ref.track.Provider)
		}
	}
	if g.shouldStageAlbumArtSync(ref) {
		g.stageAlbumArtSync(r.Context(), id, ref.track, stageAlbumArtBudget)
	}
	log.Printf("stream-sync: load track=%d provider=%s step=manifest codec=%s mime=%s", id, ref.track.Provider, codec, mime)
	respond(w, map[string]any{"trackId": id, "assetPresentation": "FULL", "audioMode": "STEREO", "audioQuality": "LOSSLESS", "manifestMimeType": "application/vnd.tidal.bts", "manifestHash": "", "manifest": base64.StdEncoding.EncodeToString(manifest), "albumReplayGain": 0, "albumPeakAmplitude": 1, "trackReplayGain": 0, "trackPeakAmplitude": 1})
}
func (g *tidalGateway) streamURL(w http.ResponseWriter, r *http.Request) {
	if id, ref, ok := g.playable(w, r, r.PathValue("id")); ok && g.knownCodecAt(w, r, id, ref) {
		address, codec := g.streamTarget(r, id, ref)
		if ref.file == "" && ref.track.Provider != rekordboxScope && ref.track.Provider != localProvider && g.s.jobs != nil {
			if p := g.s.jobs.FileAt(ref.track, ref.gen); p != "" {
				g.s.enqueueStreamOverviewStep(id, ref.track.Provider, p, fmt.Sprintf("streaming://TIDAL/Track/%d", id), "streamurl")
			} else {
				log.Printf("stream-sync: stream-overview track=%d provider=%s step=streamurl result=skip reason=no-local-file", id, ref.track.Provider)
			}
		}
		if g.shouldStageAlbumArtSync(ref) {
			g.stageAlbumArtSync(r.Context(), id, ref.track, stageAlbumArtBudget)
		}
		log.Printf("stream-sync: load track=%d provider=%s scope=%s step=manifest api=streamurl codec=%s", id, ref.track.Provider, g.s.scope(), codec)
		respond(w, map[string]any{"url": address, "codec": codec, "soundQuality": "LOSSLESS", "trackId": id})
	}
}

// stemsSource returns the local file of a streamed row, downloading it if needed,
// so the deck can stem it as a local track. Only a Stems request calls this;
// playback keeps using stream.
func (g *tidalGateway) stemsSource(w http.ResponseWriter, r *http.Request) {
	_, ref, ok := g.playable(w, r, r.URL.Query().Get("id"))
	if !ok {
		return
	}
	if ref.file != "" { // a drive track is already local
		if p, err := localFile(ref); err != nil {
			fail(w, 404, err)
		} else {
			ids, err := internalTrackIDsSettled(r.Context(), p)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				fail(w, http.StatusServiceUnavailable, err)
				return
			}
			respond(w, map[string]any{"path": p, "trackId": ids[p]})
		}
		return
	}
	if g.s.jobs == nil {
		fail(w, 503, errors.New("worker unavailable"))
		return
	}
	if !g.s.peerTrackLive(ref.track) {
		fail(w, http.StatusNotFound, errServerGone)
		return
	}
	http.NewResponseController(w).SetWriteDeadline(time.Time{})
	p, err := g.s.jobs.FetchAt(r.Context(), ref.session, ref.track, ref.guest, ref.gen)
	if err != nil {
		fail(w, fetchFailStatus(err), err)
		return
	}
	if g.pause != nil {
		g.pause("stems-write")
	}
	// One import at a time: the sweep below must not meet another request's
	// file before its record is written.
	g.s.stemsImportMu.Lock()
	defer g.s.stemsImportMu.Unlock()
	cacheDir := filepath.Dir(p)
	var reserve int64
	if d := g.s.jobs.p.Deemix; d != nil {
		reserve = d.MinFree
	}
	p = stemsImportFile(p, ref.track, reserve)
	// The row joins the Stems list of the service it was stemmed from (a server's
	// row: that server's entry in Sources).
	stemsScope := gatewayProvider(ref.track.Provider)
	if scope := rowScope(ref.track); scope != "" {
		stemsScope = scope
	}
	if v := g.sessionByID(ref.session); v != nil && v.Provider != "" {
		stemsScope = v.Provider
	}
	if stemsScope == "" {
		stemsScope = g.s.scope()
	}
	if err = g.s.addStemmedAt(stemsScope, stemmedTrack{Track: ref.track, Session: ref.session, Guest: ref.guest, Path: p}, ref.gen); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, errNASChanged) {
			status = http.StatusNotFound
		}
		fail(w, status, err)
		return
	}
	g.s.sweepStemsSources(r.Context(), filepath.Join(cacheDir, "Stems"))
	ids, err := internalTrackIDsSettled(r.Context(), p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// A busy m.db is not "not imported": trackId 0 would start a second import. The UI retries.
		fail(w, http.StatusServiceUnavailable, err)
		return
	}
	// "row" is the id of this track's "Stems not ready" row in its service's
	// Stems list: the UI draws the render's progress on that row and on the
	// row that was tapped.
	respond(w, map[string]any{"path": p, "row": g.addTrack(trackRef{track: g.stemsNotice(ref.track)}), "trackId": ids[p]})
}

// stemsTrackID answers the internal library id of an imported file.
// The UI cannot resolve it itself: while a streaming collection is open, its
// collectionController does not see the internal m.db. Read-only (#49); 0 = not imported yet.
func (g *tidalGateway) stemsTrackID(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	if !filepath.IsAbs(p) || filepath.Base(p) == string(filepath.Separator) {
		fail(w, 400, errors.New("path required"))
		return
	}
	ids, err := internalTrackIDs(r.Context(), p)
	if err != nil {
		fail(w, 500, err)
		return
	}
	respond(w, map[string]any{"trackId": ids[p]})
}

// internalLibrary is Engine's library on the deck's own storage: a file under
// /data is imported there, and its Stems are written next to it.
func internalLibrary() string {
	return filepath.Join(shadowDataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library")
}

// internalTrackIDs looks up the internal library row of each imported file:
// the newest row whose own path is that file. A file name alone does not say
// which track it is, since two imports can both be "Artist - Title.flac" in
// different directories. Engine keeps a row's path relative to the library
// directory. Read-only (#49); a file that was not imported is absent from the
// answer.
func internalTrackIDs(ctx context.Context, paths ...string) (map[string]int64, error) {
	lib := internalLibrary()
	mdb := filepath.Join(lib, "Database2/m.db")
	if _, err := os.Stat(mdb); err != nil {
		return nil, err // os.ErrNotExist: a deck with no internal library yet
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: mdb}).String()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(500)")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	ids := map[string]int64{}
	for _, p := range paths {
		id, err := internalTrackID(ctx, db, lib, p)
		if err != nil {
			return nil, err
		}
		if id != 0 {
			ids[p] = id
		}
	}
	return ids, nil
}

// internalTrackIDsSettled retries internalTrackIDs a few times: Engine holds m.db's write
// lock while it imports or renders Stems. A missing m.db is final and comes back at once.
func internalTrackIDsSettled(ctx context.Context, paths ...string) (map[string]int64, error) {
	for try := 1; ; try++ {
		ids, err := internalTrackIDs(ctx, paths...)
		if err == nil || try == 3 || errors.Is(err, os.ErrNotExist) {
			return ids, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func internalTrackID(ctx context.Context, db *sql.DB, lib, p string) (int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, path FROM Track WHERE filename = ? ORDER BY id DESC`, filepath.Base(p))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	want, wantErr := os.Stat(p)
	for rows.Next() {
		var id int64
		var rel sql.NullString
		if err = rows.Scan(&id, &rel); err != nil {
			return 0, err
		}
		file := rel.String
		if !filepath.IsAbs(file) {
			file = filepath.Join(lib, file)
		}
		if file == filepath.Clean(p) {
			return id, nil
		}
		// The same file reached through a link in the path.
		if st, err := os.Stat(file); err == nil && wantErr == nil && os.SameFile(want, st) {
			return id, nil
		}
	}
	return 0, rows.Err()
}

// stemsPending tells which of the imported files have no Stems yet: Engine has
// that file in its internal library and has not written "<id> <library>.stems"
// for its row. A file it cannot find out about counts as done, so a deck whose
// library it cannot read keeps the list it had.
func stemsPending(ctx context.Context, paths []string) map[string]bool {
	ids, err := internalTrackIDs(ctx, paths...)
	pending := map[string]bool{}
	if err != nil {
		return pending
	}
	for p, id := range ids {
		done, _ := filepath.Glob(filepath.Join(internalLibrary(), "Stems", fmt.Sprintf("%d *.stems", id)))
		pending[p] = len(done) == 0
	}
	return pending
}

// stemsReady reports whether p already has a rendered "<id> *.stems" file in
// Engine's internal library. With no m.db at all (non-deck storage) it returns
// true to keep the swap behaviour; an m.db it cannot read (locked during an import
// or render) is "not ready": a premature true reloads a loaded track before its Stems exist.
func stemsReady(ctx context.Context, p string) bool {
	ids, err := internalTrackIDsSettled(ctx, p)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	id := ids[p]
	if id == 0 {
		return false
	}
	done, _ := filepath.Glob(filepath.Join(internalLibrary(), "Stems", fmt.Sprintf("%d *.stems", id)))
	return len(done) > 0
}

// stream serves a finished download (with Range support) or downloads it now;
// the CPU3 analysis/import job is queued by Jobs.Fetch and runs afterwards.
func (g *tidalGateway) stream(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	suffix := path.Ext(file)
	switch suffix {
	case ".flac", ".mp3", ".mp4", ".ogg", ".wav", ".aif", ".aiff", ".aifc":
	default:
		http.NotFound(w, r)
		return
	}
	id, ref, ok := g.playable(w, r, strings.TrimSuffix(file, suffix))
	if !ok {
		return
	}
	started := time.Now()
	log.Printf("stream-sync: load track=%d provider=%s scope=%s step=stream result=request", id, ref.track.Provider, g.s.scope())
	if ref.file != "" { // OmniSource: straight from the drive, with Range
		mime := localMIMEs[localCodecs[strings.ToLower(path.Ext(ref.file))]]
		w.Header().Set("Content-Type", mime)
		if ref.track.CoverURL != "" { // a rekordbox computer's cover
			g.stageAlbumArtLater(id, ref.track)
		}
		if cp := rbxRunning(ref.file); cp != nil { // a rekordbox track still being copied
			cp.serve(w, r)
			return
		}
		p, err := localFile(ref)
		if err != nil {
			fail(w, 404, err)
			return
		}
		http.ServeFile(w, r, p)
		return
	}
	if g.s.jobs == nil {
		fail(w, 503, errors.New("worker unavailable"))
		return
	}
	if !g.s.peerTrackLive(ref.track) {
		fail(w, http.StatusNotFound, errServerGone)
		return
	}
	// A first play waits for Deemix; lift the server's 2-minute write limit.
	http.NewResponseController(w).SetWriteDeadline(time.Time{})
	p, err := g.s.jobs.FetchAt(r.Context(), ref.session, ref.track, ref.guest, ref.gen)
	if err != nil {
		log.Printf("stream-sync: load track=%d provider=%s step=stream result=failed elapsed=%s canceled=%t error_type=%T", id, ref.track.Provider, time.Since(started).Round(time.Millisecond), r.Context().Err() != nil, err)
		fail(w, fetchFailStatus(err), err)
		return
	}
	w.Header().Set("Content-Type", "audio/flac")
	if strings.HasSuffix(strings.ToLower(p), ".mp4") {
		w.Header().Set("Content-Type", "audio/mp4")
	} else if strings.HasSuffix(strings.ToLower(p), ".mp3") {
		w.Header().Set("Content-Type", "audio/mpeg")
	} else if strings.HasSuffix(strings.ToLower(p), ".ogg") {
		w.Header().Set("Content-Type", "audio/ogg")
	} else if strings.HasSuffix(strings.ToLower(p), ".wav") {
		w.Header().Set("Content-Type", "audio/wav")
	}
	log.Printf("stream-sync: load track=%d provider=%s step=stream result=ready elapsed=%s canceled=%t mime=%s", id, ref.track.Provider, time.Since(started).Round(time.Millisecond), r.Context().Err() != nil, w.Header().Get("Content-Type"))
	g.s.enqueueStreamOverviewStep(id, ref.track.Provider, p, fmt.Sprintf("streaming://TIDAL/Track/%d", id), "stream")
	g.s.recordOfflineTrack(ref.track, p)
	if g.coverStaged(id) {
		touchCoverLoading()
	} else {
		g.stageAlbumArtLater(id, ref.track)
	}
	http.ServeFile(w, r, p)
}

const maxConcurrentCoverRetries = 16

// stageAlbumArtLater runs stageAlbumArt by the stream request. It retries a few times:
// a rekordbox computer's cover waits for the load to give the dbserver session back.
// Coalesced per track ID and bounded so repeated cold playbackInfo/streamURL calls
// cannot fan out unbounded retry goroutines.
func (g *tidalGateway) stageAlbumArtLater(id int64, t providers.Track) {
	if t.CoverURL == "" && thumbURL(t) == "" {
		return
	}
	g.coverRetryMu.Lock()
	if g.coverRetrying == nil {
		g.coverRetrying = make(map[int64]struct{})
	}
	if _, busy := g.coverRetrying[id]; busy || len(g.coverRetrying) >= maxConcurrentCoverRetries {
		g.coverRetryMu.Unlock()
		return
	}
	g.coverRetrying[id] = struct{}{}
	g.coverRetryMu.Unlock()

	var closed <-chan struct{}
	if g.s != nil {
		closed = g.s.closed
	}
	go func() {
		defer func() {
			g.coverRetryMu.Lock()
			delete(g.coverRetrying, id)
			g.coverRetryMu.Unlock()
		}()
		for _, wait := range []time.Duration{0, 800 * time.Millisecond, 1700 * time.Millisecond, 3500 * time.Millisecond} {
			if wait > 0 {
				select {
				case <-time.After(wait):
				case <-closed:
					return
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			ok := g.stageAlbumArt(ctx, id, t)
			cancel()
			if ok {
				return
			}
		}
	}()
}
