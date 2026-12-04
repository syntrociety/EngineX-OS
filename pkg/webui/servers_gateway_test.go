package webui

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testsmb"
	"github.com/Cd1s/EngineX-OS/pkg/deemixclient"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/providers"
)

// fakeDAV is a WebDAV server with the same folders as every other one here:
// /music/intro.mp3 and /music/House/{a,b}.mp3. Its audio says which server it is.
type fakeDAV struct {
	srv    *httptest.Server
	audio  []byte
	finds  atomic.Int32 // PROPFIND requests
	gets   atomic.Int32
	probes atomic.Int32
	active atomic.Int32 // requests being answered now
}

func newFakeDAV(t *testing.T, audio []byte, hold <-chan struct{}) *fakeDAV {
	t.Helper()
	d := &fakeDAV{audio: audio}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.active.Add(1)
		defer d.active.Add(-1)
		switch r.Method {
		case "PROPFIND":
			d.finds.Add(1)
			// Read to the end: only then does a client hang-up end r.Context().
			io.Copy(io.Discard, r.Body)
			if hold != nil { // a slow server
				select {
				case <-hold:
				case <-r.Context().Done():
					return
				}
			}
			var body string
			switch strings.TrimSuffix(r.URL.Path, "/") {
			case "/music":
				body = davXML("/music/", "/music/House/", "/music/intro.mp3")
			case "/music/House":
				body = davXML("/music/House/", "/music/House/a.mp3", "/music/House/b.mp3")
			default:
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			io.WriteString(w, body)
		case http.MethodGet:
			if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
				d.probes.Add(1)
				parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
				s, _ := strconv.Atoi(parts[0])
				e, _ := strconv.Atoi(parts[1])
				if s >= len(d.audio) {
					http.Error(w, "range", http.StatusRequestedRangeNotSatisfiable)
					return
				}
				if e >= len(d.audio) {
					e = len(d.audio) - 1
				}
				w.Header().Set("Content-Type", "audio/mpeg")
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, e, len(d.audio)))
				w.WriteHeader(http.StatusPartialContent)
				w.Write(d.audio[s : e+1])
				return
			}
			d.gets.Add(1)
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Write(d.audio)
		default:
			http.Error(w, "method", http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func davXML(hrefs ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:">`)
	for _, h := range hrefs {
		kind := ""
		if strings.HasSuffix(h, "/") {
			kind = "<d:collection/>"
		}
		b.WriteString(`<d:response><d:href>` + h + `</d:href><d:propstat><d:prop><d:resourcetype>` + kind + `</d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
	}
	b.WriteString(`</d:multistatus>`)
	return b.String()
}

type gwItem = map[string]any

// open selects a Sources entry and returns its lists by title.
func (r *webdavRig) open(t *testing.T, scope string) map[string]string {
	t.Helper()
	if code, _ := uiPost(t, r.gw.URL, "scope="+scope); code != http.StatusOK {
		t.Fatalf("scope=%s: HTTP %d", scope, code)
	}
	return r.lists(t)
}

func (r *webdavRig) lists(t *testing.T) map[string]string {
	t.Helper()
	var page struct{ Items []gwItem }
	tidalGet(t, r.gw.URL, "/v1/users/1/playlists?limit=100&offset=0", 200, &page)
	out := map[string]string{}
	for _, it := range page.Items {
		out[fmt.Sprint(it["title"])] = fmt.Sprint(it["uuid"])
	}
	return out
}

func (r *webdavRig) tracks(t *testing.T, uuid string) map[string]gwItem {
	t.Helper()
	var page struct{ Items []gwItem }
	tidalGet(t, r.gw.URL, "/v1/playlists/"+uuid+"/tracks?limit=100&offset=0", 200, &page)
	out := map[string]gwItem{}
	for _, it := range page.Items {
		out[fmt.Sprint(it["title"])] = it
	}
	return out
}

func rowID(it gwItem) int64 { return int64(it["id"].(float64)) }

func refOf(g *tidalGateway, id int64) trackRef {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tracks[id]
}

func rowAlbum(it gwItem) string {
	if al, ok := it["album"].(map[string]any); ok {
		return fmt.Sprint(al["title"])
	}
	return ""
}

// stream plays a row as the deck does and returns the status and the audio.
func (r *webdavRig) stream(t *testing.T, id int64) (int, []byte) {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("%s/v1/tracks/%d/playbackinfopostpaywall?audioquality=LOSSLESS&playbackmode=STREAM&assetpresentation=FULL", r.gw.URL, id))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	resp, err = http.Get(fmt.Sprintf("%s/v1/stream/%d.mp3", r.gw.URL, id))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

func (r *webdavRig) search(t *testing.T, query string) []gwItem {
	t.Helper()
	var res struct{ Tracks struct{ Items []gwItem } }
	tidalGet(t, r.gw.URL, "/v1/search?query="+url.QueryEscape(query)+"&limit=50&offset=0", 200, &res)
	return res.Tracks.Items
}

func webdavTitles(items []gwItem) []string {
	var out []string
	for _, it := range items {
		out = append(out, fmt.Sprint(it["title"])+"@"+rowAlbum(it))
	}
	slices.Sort(out)
	return out
}

func scopeOf(views []serverView, name string) string {
	for _, v := range views {
		if v.Name == name {
			return v.Scope
		}
	}
	return ""
}

// Two WebDAV servers with the same folders never mix (#335's root identity per
// server): each is its own entry in Sources under its name, their rows differ, each
// plays its own audio, and their downloads, tempo and Stems entries stay apart.
func TestServersTwoWebDAVWithTheSameFoldersNeverMix(t *testing.T) {
	a, b := newFakeDAV(t, testMP3(120), nil), newFakeDAV(t, testMP3(150), nil)
	r := newWebDAVRig(t, "", "sources=\nscope=\nomni_source=0\nwebdav=1\n")
	r.change(t, serverChange{Action: "add", Name: "Studio", URL: a.srv.URL + "/music/"}, 200)
	views := r.change(t, serverChange{Action: "add", Name: "Club", URL: b.srv.URL + "/music/"}, 200)
	studio, club := scopeOf(views, "Studio"), scopeOf(views, "Club")
	if v := r.status(t); !slices.Equal(serverSources(v), []string{studio, club}) {
		t.Fatalf("Sources = %v, want one entry per server [%s %s]", serverSources(v), studio, club)
	}
	la := r.open(t, studio)
	if la["Root"] == "" || la["House"] == "" {
		t.Fatalf("Studio's lists: %v", la)
	}
	ia := r.tracks(t, la["House"])["a"]
	ib := r.tracks(t, r.open(t, club)["House"])["a"]
	if ia == nil || ib == nil || rowID(ia) == rowID(ib) {
		t.Fatalf("same path on two servers is one row: %v %v", ia, ib)
	}
	if rowAlbum(ia) != "Studio" || rowAlbum(ib) != "Club" {
		t.Fatalf("rows do not name their server: %q %q", rowAlbum(ia), rowAlbum(ib))
	}
	if code, got := r.stream(t, rowID(ia)); code != 200 || len(got) != len(a.audio) {
		t.Fatalf("Studio's row: HTTP %d, %d bytes, want %d", code, len(got), len(a.audio))
	}
	if code, got := r.stream(t, rowID(ib)); code != 200 || len(got) != len(b.audio) {
		t.Fatalf("Club's row: HTTP %d, %d bytes, want %d (the other server's file?)", code, len(got), len(b.audio))
	}
	if a.gets.Load() != 1 || b.gets.Load() != 1 {
		t.Fatalf("downloads: Studio %d, Club %d", a.gets.Load(), b.gets.Load())
	}
	refA, refB := refOf(r.s.tidal, rowID(ia)), refOf(r.s.tidal, rowID(ib))
	// Each row carries its server's identity (round 3: given when the server is added,
	// not derived from its address).
	if refA.track.ID == refB.track.ID || !strings.HasPrefix(refA.track.ID, strings.TrimPrefix(studio, "webdav:")+":") ||
		!strings.HasPrefix(refB.track.ID, strings.TrimPrefix(club, "webdav:")+":") {
		t.Fatalf("track IDs: %q %q", refA.track.ID, refB.track.ID)
	}
	// Each row's Stems entry joins its own server's Stems list.
	for _, ref := range []trackRef{refA, refB} {
		if err := r.s.addStemmedAt(rowScope(ref.track), stemmedTrack{Track: ref.track, Session: ref.session, Path: "/x/" + ref.track.ID}, 0); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.s.stemmed(studio)) != 1 || len(r.s.stemmed(club)) != 1 {
		t.Fatalf("Stems lists per server: %d %d", len(r.s.stemmed(studio)), len(r.s.stemmed(club)))
	}
	if lists := r.open(t, studio); lists["Stems"] == "" {
		t.Fatal("Studio's entry has no Stems list")
	}
}

// Removing a server removes its Sources entry, rows, lists, Stems entries and search
// results; moving a server to another address does the same for its old rows. The
// other server keeps playing.
func TestServersRemovingAWebDAVServerRemovesItsRows(t *testing.T) {
	a, b := newFakeDAV(t, testMP3(120), nil), newFakeDAV(t, testMP3(150), nil)
	r := newWebDAVRig(t, "", "sources=\nscope=\nomni_source=1\nwebdav=1\n")
	r.change(t, serverChange{Action: "add", Name: "Studio", URL: a.srv.URL + "/music/"}, 200)
	views := r.change(t, serverChange{Action: "add", Name: "Club", URL: b.srv.URL + "/music/"}, 200)
	studio, club := scopeOf(views, "Studio"), scopeOf(views, "Club")
	ia := r.tracks(t, r.open(t, studio)["House"])["a"]
	ib := r.tracks(t, r.open(t, club)["House"])["a"]
	refA, refB := refOf(r.s.tidal, rowID(ia)), refOf(r.s.tidal, rowID(ib))
	for _, ref := range []trackRef{refA, refB} {
		if err := r.s.addStemmedAt(rowScope(ref.track), stemmedTrack{Track: ref.track, Session: ref.session, Path: "/x/" + ref.track.ID}, 0); err != nil {
			t.Fatal(err)
		}
	}
	// From Club's entry: its own search, and OmniSource's for the other servers.
	if got := webdavTitles(r.search(t, "a")); !slices.Equal(got, []string{"a@Club", "a@Studio"}) {
		t.Fatalf("search before the removal: %v", got)
	}
	r.change(t, serverChange{Action: "remove", ID: refA.track.ID[:32]}, 200)
	if code, _ := r.stream(t, rowID(ia)); code != http.StatusNotFound {
		t.Fatalf("a removed server's row: HTTP %d, want 404", code)
	}
	if code, got := r.stream(t, rowID(ib)); code != 200 || len(got) != len(b.audio) {
		t.Fatalf("the other server's row after the removal: HTTP %d", code)
	}
	if v := r.status(t); !slices.Equal(serverSources(v), []string{club}) {
		t.Fatalf("Sources after the removal: %v", serverSources(v))
	}
	if code, _ := uiPost(t, r.gw.URL, "scope="+studio); code != http.StatusConflict {
		t.Fatalf("scope of a removed server: HTTP %d, want 409", code)
	}
	if got := webdavTitles(r.search(t, "a")); !slices.Equal(got, []string{"a@Club"}) {
		t.Fatalf("search after the removal: %v", got)
	}
	if len(r.s.stemmed(studio)) != 0 || len(r.s.stemmed(club)) != 1 {
		t.Fatalf("Stems after the removal: %d %d", len(r.s.stemmed(studio)), len(r.s.stemmed(club)))
	}
	r.s.tidal.saveTracks()
	saved, _ := os.ReadFile(filepath.Join(r.s.cfg.StateDir, "gateway-tracks.json"))
	if strings.Contains(string(saved), serverRoot(kindWebDAV, a.srv.URL+"/music/")) {
		t.Fatal("gateway-tracks.json keeps rows of the removed server")
	}
	// Moving Club to another address: its old rows go too, the new entry lists.
	r.change(t, serverChange{Action: "edit", ID: refB.track.ID[:32], Name: "Club", URL: b.srv.URL + "/music/House/"}, 200)
	if code, _ := r.stream(t, rowID(ib)); code != http.StatusNotFound {
		t.Fatalf("a moved server's old row: HTTP %d, want 404", code)
	}
	v := r.status(t)
	if got := serverSources(v); len(got) != 1 || got[0] == club {
		t.Fatalf("Sources after the move: %v", got)
	}
	if got := r.open(t, serverSources(v)[0]); got["Root"] == "" {
		t.Fatalf("the moved server is not listed: %v", got)
	}
}

// A released deck: WebDAV in nas.json's slot, OmniSource's [NAS] rows of it in
// gateway-tracks.json and its download in the index (no NAS root recorded). After
// the upgrade the old row answers 404 once (maintainer 2026-11-27); the server is
// WebDAV server 1, its own entry in Sources, with no re-entry, and its rows play.
func TestServersWebDAVUpgradeFromAReleasedNASSetup(t *testing.T) {
	d := newFakeDAV(t, testMP3(120), nil)
	uiDir, stateDir, dlDir := t.TempDir(), t.TempDir(), t.TempDir()
	cfg := `{"protocol":"webdav","url":"` + d.srv.URL + `/music/","username":"dj","password":"wd-pw","enabled":true}`
	if err := os.WriteFile(filepath.Join(uiDir, "nas.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(uiDir, "settings.conf"), []byte("sources=deezer\nscope=deezer\nomni_source=1\nknown=tidal,netease,spotify,deezer,soundcloud,beatport,applemusic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := providers.Track{ID: "/music/House/a.mp3", Title: "a", Album: "/music/House/", Provider: webdavScope}
	writeReleasedState(t, stateDir, dlDir, webdavScope, old, "a.mp3", d.audio)
	r := newWebDAVRigAt(t, uiDir, stateDir, dlDir)
	if code, _ := r.stream(t, 1); code != http.StatusNotFound {
		t.Fatalf("the released [NAS] WebDAV row after the upgrade: HTTP %d, want 404", code)
	}
	v := r.status(t)
	if len(v.WebDAV) != 1 || !slices.Equal(serverSources(v), []string{v.WebDAV[0].Scope}) {
		t.Fatalf("no WebDAV entry after the upgrade: %v %+v", v.Sources, v.WebDAV)
	}
	row := r.tracks(t, r.open(t, v.WebDAV[0].Scope)["House"])["a"]
	if row == nil {
		t.Fatalf("the server's House list has no row a")
	}
	if code, got := r.stream(t, rowID(row)); code != 200 || len(got) != len(d.audio) {
		t.Fatalf("the server's row: HTTP %d", code)
	}
	if d.gets.Load() != 1 {
		t.Fatalf("downloads after the upgrade: %d, want 1 (the released entry is not used)", d.gets.Load())
	}
}

// A WebDAV server shows once: its own entry in Sources, not again in OmniSource's
// [NAS] lists (a released deck's slot) or as an [NAS: name] share (a WebDAV mount).
func TestServersWebDAVIsNotListedTwice(t *testing.T) {
	d := newFakeDAV(t, testMP3(120), nil)
	cfg := `{"protocol":"webdav","url":"` + d.srv.URL + `/music/","enabled":true}`
	r := newWebDAVRig(t, cfg, "sources=\nscope=\nomni_source=1\n")
	u, _ := url.Parse(d.srv.URL)
	mounts := []RemoteMount{{ID: "m1", Name: "Share", Protocol: "webdav", Host: u.Host, RemotePath: "/music/", MountPoint: t.TempDir(), Enabled: true}}
	if err := providers.SaveJSON(filepath.Join(r.s.cfg.StateDir, "mounts.json"), mounts); err != nil {
		t.Fatal(err)
	}
	if got := r.s.loadMounts(); len(got) != 1 {
		t.Fatalf("mount fixture not read: %+v", got)
	}
	var page struct{ Items []gwItem }
	tidalGet(t, r.gw.URL, "/v1/users/1/playlists?limit=100&offset=0", 200, &page)
	for _, it := range page.Items {
		if title := fmt.Sprint(it["title"]); strings.HasPrefix(title, "[NAS") {
			t.Fatalf("the WebDAV server is listed again in OmniSource: %q", title)
		}
	}
	v := r.status(t)
	if got := serverSources(v); len(got) != 1 || got[0] != v.WebDAV[0].Scope {
		t.Fatalf("Sources = %v, want the one WebDAV entry", got)
	}
	if got := r.open(t, v.WebDAV[0].Scope); got["House"] == "" {
		t.Fatalf("the WebDAV entry lists %v", got)
	}
}

// Search: OmniSource's search asks every enabled WebDAV and NAS server at once,
// each in the NAS search's time budget, so a slow server holds up nobody; a
// disabled server and a kind switched off are not searched; a server's own entry
// searches that server only. Every result says its server and plays from it.
func TestServersSearchEveryEnabledServerWithinTheBudget(t *testing.T) {
	hold := make(chan struct{})
	a, b := newFakeDAV(t, testMP3(120), nil), newFakeDAV(t, testMP3(150), nil)
	slow, off := newFakeDAV(t, testMP3(90), hold), newFakeDAV(t, testMP3(80), nil)
	t.Cleanup(func() { close(hold) }) // before the servers close
	nas := nasFile{WebDAV: []savedServer{
		{Name: "Studio", URL: a.srv.URL + "/music/", Enabled: true},
		{Name: "Slow", URL: slow.srv.URL + "/music/", Enabled: true},
		{Name: "Club", URL: b.srv.URL + "/music/", Enabled: true},
		{Name: "Off", URL: off.srv.URL + "/music/", Enabled: false},
	}}
	raw, _ := json.Marshal(nas)
	r := newWebDAVRig(t, string(raw), "sources=deezer\nscope=deezer\nomni_source=1\nwebdav=1\n")
	start := time.Now()
	got := webdavTitles(r.search(t, "intro"))
	if elapsed := time.Since(start); elapsed > searchTimeout+3*time.Second {
		t.Fatalf("a slow server held the search up for %v", elapsed)
	}
	if !slices.Equal(got, []string{"intro@Club", "intro@Studio"}) {
		t.Fatalf("OmniSource search found %v", got)
	}
	if off.finds.Load() != 0 {
		t.Fatal("a disabled server was searched")
	}
	views := r.status(t).WebDAV
	studio := scopeOf(views, "Studio")
	items := func() []gwItem { uiPost(t, r.gw.URL, "scope="+studio); return r.search(t, "intro") }()
	if got := webdavTitles(items); !slices.Equal(got, []string{"intro@Club", "intro@Studio"}) {
		// Studio's own search plus OmniSource's (which leaves Studio out): each once.
		t.Fatalf("Studio's search with OmniSource found %v", got)
	}
	uiPost(t, r.gw.URL, "omniSource=0")
	if got := webdavTitles(r.search(t, "intro")); !slices.Equal(got, []string{"intro@Studio"}) {
		t.Fatalf("Studio's own search found %v", got)
	}
	uiPost(t, r.gw.URL, "omniSource=1")
	for _, it := range r.search(t, "intro") {
		ref := refOf(r.s.tidal, rowID(it))
		server := map[string]string{"Studio": a.srv.URL, "Club": b.srv.URL}[rowAlbum(it)]
		if !strings.HasPrefix(ref.track.ID, serverRoot(kindWebDAV, server+"/music/")+":") {
			t.Fatalf("result %q carries %q, not its server", rowAlbum(it), ref.track.ID)
		}
		want := map[string]int{"Studio": len(a.audio), "Club": len(b.audio)}[rowAlbum(it)]
		if code, body := r.stream(t, rowID(it)); code != 200 || len(body) != want {
			t.Fatalf("result of %s plays %d bytes (HTTP %d), want %d", rowAlbum(it), len(body), code, want)
		}
	}
	uiPost(t, r.gw.URL, "webdav=0")
	before := a.finds.Load() + b.finds.Load()
	r.search(t, "zzz-not-cached")
	if a.finds.Load()+b.finds.Load() != before {
		t.Fatal("WebDAV switched off was still searched")
	}
}

// WebDAV rows are outside the NAS slot's generation and root (#335): when the
// console moves the SMB NAS to another share, WebDAV rows keep playing from their
// download and keep their Stems entries.
func TestServersWebDAVRowsSurviveAnSMBNASChange(t *testing.T) {
	d := newFakeDAV(t, testMP3(120), nil)
	nas := nasFile{NASConfig: providers.NASConfig{Protocol: "smb", URL: "smb://nas.example/a", Enabled: true},
		WebDAV: []savedServer{{Name: "Studio", URL: d.srv.URL + "/music/", Enabled: true}}}
	raw, _ := json.Marshal(nas)
	r := newWebDAVRig(t, string(raw), "sources=\nscope=\nomni_source=0\n")
	studio := r.status(t).WebDAV[0].Scope
	row := r.tracks(t, r.open(t, studio)["House"])["a"]
	if code, _ := r.stream(t, rowID(row)); code != 200 {
		t.Fatalf("WebDAV row before the NAS change: HTTP %d", code)
	}
	ref := refOf(r.s.tidal, rowID(row))
	if err := r.s.addStemmedAt(studio, stemmedTrack{Track: ref.track, Session: ref.session, Path: "/x/a"}, 0); err != nil {
		t.Fatal(err)
	}
	gen := r.s.jobs.NASGen()
	w := httptest.NewRecorder()
	r.s.handleNASConfig(w, httptest.NewRequest(http.MethodPost, "/api/nas", strings.NewReader(`{"protocol":"smb","url":"smb://nas.example/b","enabled":true}`)))
	if w.Code != 200 || r.s.jobs.NASGen() == gen {
		t.Fatalf("the SMB NAS did not move: HTTP %d, generation %d -> %d", w.Code, gen, r.s.jobs.NASGen())
	}
	if code, body := r.stream(t, rowID(row)); code != 200 || len(body) != len(d.audio) {
		t.Fatalf("WebDAV row after the SMB NAS moved: HTTP %d", code)
	}
	if n := d.gets.Load(); n != 1 {
		t.Fatalf("the WebDAV track downloaded %d times, want 1 (its download was dropped with the NAS)", n)
	}
	if got := r.s.stemmed(studio); len(got) != 1 {
		t.Fatalf("WebDAV Stems entries after the SMB NAS moved: %d, want 1", len(got))
	}
}

// smbTree fills an SMB fixture with the same tree as every other one here (Root
// track "Opener", folder "Set" with track "Closer"), with audio that says which
// server it is.
func smbTree(t *testing.T, srv *testsmb.Server, audio []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(srv.Root, "Set"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"Opener.mp3", "Set/Closer.mp3"} {
		if err := os.WriteFile(filepath.Join(srv.Root, p), audio, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// Several NAS (real smbd, needs `hostname localhost` in a private UTS namespace):
// the old NAS config is NAS server 1 ("nas"), an added one is "nas:<id>"; the two
// have the same tree and never mix; editing or removing one clears only its rows,
// Stems entries and search results; OmniSource search covers both in parallel and
// says which server a result is from.
func TestServersSeveralNASNeverMix(t *testing.T) {
	one, two := testsmb.Start(t), testsmb.Start(t)
	audio1, audio2 := testMP3(120), testMP3(150)
	smbTree(t, one, audio1)
	smbTree(t, two, audio2)
	slot := providers.NASConfig{Protocol: "smb", URL: one.URL, Username: one.User, Password: one.Password, Enabled: true}
	raw, _ := json.Marshal(nasFile{NASConfig: slot, Name: "Studio NAS"})
	r := newWebDAVRig(t, string(raw), "sources=\nscope=\nomni_source=1\n")
	views := r.changeKind(t, nasScope, serverChange{Action: "add", Name: "Club NAS", URL: two.URL, Username: two.User, Password: two.Password}, 200)
	club := scopeOf(views, "Club NAS")
	if scopeOf(views, "Studio NAS") != nasScope || !strings.HasPrefix(club, "nas:") || !isRootID(strings.TrimPrefix(club, "nas:")) {
		t.Fatalf("NAS servers: %+v", views)
	}
	if v := r.status(t); !slices.Contains(serverSources(v), nasScope) || !slices.Contains(serverSources(v), club) {
		t.Fatalf("Sources = %v, want both NAS servers", serverSources(v))
	}
	r1 := r.tracks(t, r.open(t, nasScope)["Set"])["Closer"]
	r2 := r.tracks(t, r.open(t, club)["Set"])["Closer"]
	if r1 == nil || r2 == nil || rowID(r1) == rowID(r2) {
		t.Fatalf("the same path on two NAS is one row: %v %v", r1, r2)
	}
	if rowAlbum(r2) != "Club NAS" {
		t.Fatalf("the added NAS's row does not name it: %q", rowAlbum(r2))
	}
	if code, got := r.stream(t, rowID(r1)); code != 200 || len(got) != len(audio1) {
		t.Fatalf("NAS 1's row: HTTP %d, %d bytes", code, len(got))
	}
	if code, got := r.stream(t, rowID(r2)); code != 200 || len(got) != len(audio2) {
		t.Fatalf("NAS 2's row: HTTP %d, %d bytes (the other server's file?)", code, len(got))
	}
	ref2 := refOf(r.s.tidal, rowID(r2))
	if err := r.s.addStemmedAt(rowScope(ref2.track), stemmedTrack{Track: ref2.track, Session: ref2.session, Path: "/x/2"}, 0); err != nil {
		t.Fatal(err)
	}
	// From Club NAS's entry: its own search, and OmniSource's for NAS 1.
	if got := webdavTitles(r.search(t, "Closer")); !slices.Equal(got, []string{"Closer@Club NAS", "Closer@Studio NAS"}) {
		t.Fatalf("search over both NAS: %v", got)
	}
	// Moving NAS 1 (the console's server) to another share: only its rows go; NAS 2 plays on.
	// Another address takes no saved password along (round 3), so the console sends it.
	w := httptest.NewRecorder()
	r.s.handleNASConfig(w, httptest.NewRequest(http.MethodPost, "/api/nas", strings.NewReader(`{"protocol":"smb","url":"`+one.URL+`/Set","username":"`+one.User+`","password":"`+one.Password+`","enabled":true}`)))
	if w.Code != 200 {
		t.Fatalf("console move of NAS 1: %d %s", w.Code, w.Body.String())
	}
	if code, _ := r.stream(t, rowID(r1)); code != http.StatusNotFound {
		t.Fatalf("NAS 1's old row after its move: HTTP %d, want 404", code)
	}
	if code, got := r.stream(t, rowID(r2)); code != 200 || len(got) != len(audio2) {
		t.Fatalf("NAS 2's row after NAS 1 moved: HTTP %d", code)
	}
	if len(r.s.stemmed(club)) != 1 {
		t.Fatal("NAS 2's Stems entry went with NAS 1's move")
	}
	// Removing NAS 2: its entry, rows, Stems and results go; NAS 1 stays.
	r.changeKind(t, nasScope, serverChange{Action: "remove", ID: ref2.track.ID[:32]}, 200)
	if code, _ := r.stream(t, rowID(r2)); code != http.StatusNotFound {
		t.Fatalf("a removed NAS's row: HTTP %d, want 404", code)
	}
	if v := r.status(t); slices.Contains(serverSources(v), club) || !slices.Contains(serverSources(v), nasScope) {
		t.Fatalf("Sources after removing NAS 2: %v", serverSources(v))
	}
	if len(r.s.stemmed(club)) != 0 {
		t.Fatal("a removed NAS keeps its Stems entry")
	}
	// NAS 1 moved to another share: the console's new address carries no name yet.
	if got := webdavTitles(r.search(t, "Closer")); !slices.Equal(got, []string{"Closer@" + serverHost(one.URL)}) {
		t.Fatalf("OmniSource search after removing NAS 2: %v", got)
	}
	// The NAS row off: no NAS entry, no NAS result.
	uiPost(t, r.gw.URL, "nas=0")
	if v := r.status(t); len(serverSources(v)) != 0 {
		t.Fatalf("Sources with NAS off: %v", serverSources(v))
	}
	if got := r.search(t, "Opener"); len(got) != 0 {
		t.Fatalf("search with NAS off found %v", webdavTitles(got))
	}
}

// Round 3 (review of the WebDAV branch, item 2): remove a server, replace its
// recording, add the same address again. On ed0e55a9 a fresh browse played the old
// audio with no new download, and a search returned the old filename with no request
// to the server: the download index and the search cache outlived the server under
// its address-derived ID. A server added again now has a new identity, and removal
// forgets its downloads.
func TestServersReAddedServerNeverPlaysTheOldRecording(t *testing.T) {
	d := newFakeDAV(t, testMP3(120), nil)
	old := d.audio
	r := newWebDAVRig(t, "", "sources=\nscope=\nomni_source=0\nwebdav=1\n")
	views := r.change(t, serverChange{Action: "add", Name: "Studio", URL: d.srv.URL + "/music/"}, 200)
	scope := scopeOf(views, "Studio")
	row := r.tracks(t, r.open(t, scope)["House"])["a"]
	if code, got := r.stream(t, rowID(row)); code != 200 || !bytes.Equal(got, old) {
		t.Fatalf("first play: HTTP %d, %d bytes", code, len(got))
	}
	found := r.search(t, "intro")
	if len(found) != 1 {
		t.Fatalf("first search: %d rows", len(found))
	}
	if code, got := r.stream(t, rowID(found[0])); code != 200 || !bytes.Equal(got, old) {
		t.Fatalf("first search result: HTTP %d, %d bytes", code, len(got))
	}
	// Removal clears that server's downloads: no file, queue mark or index entry is
	// kept for its rows (round 3, beside the new identity below).
	played := refOf(r.s.tidal, rowID(row)).track
	r.change(t, serverChange{Action: "remove", ID: views[0].ID}, 200)
	if p := r.s.jobs.File(played); p != "" {
		t.Errorf("the removed server's row still has its download: %s", p)
	}
	if index, err := os.ReadFile(filepath.Join(r.s.jobs.p.Deemix.DownloadDir, sourcesFile)); err == nil && strings.Contains(string(index), views[0].ID) {
		t.Errorf("the download index still names the removed server: %s", index)
	}
	d.audio = testMP3(150) // the recordings at the same paths are replaced
	gets := d.gets.Load()
	views = r.change(t, serverChange{Action: "add", Name: "Studio", URL: d.srv.URL + "/music/"}, 200)
	oldID := strings.TrimPrefix(scope, "webdav:")
	scope = scopeOf(views, "Studio")
	if code, _ := uiPost(t, r.gw.URL, "scope="+scope); code != http.StatusOK {
		t.Fatalf("scope=%s: HTTP %d", scope, code)
	}
	// A search right away asks the server again (no result cached for the removed one),
	// and its row plays the new recording.
	finds := d.finds.Load()
	found = r.search(t, "intro")
	if len(found) != 1 || d.finds.Load() == finds {
		t.Errorf("search after the server was added again: %d rows, %d requests to the server (the removed server's cached result?)", len(found), d.finds.Load()-finds)
	}
	if len(found) == 1 {
		if code, got := r.stream(t, rowID(found[0])); code != 200 || !bytes.Equal(got, d.audio) {
			t.Errorf("the search result plays %d bytes (HTTP %d), the old recording=%v", len(got), code, bytes.Equal(got, old))
		}
	}
	row = r.tracks(t, r.open(t, scope)["House"])["a"]
	if code, got := r.stream(t, rowID(row)); code != 200 || !bytes.Equal(got, d.audio) {
		t.Errorf("the browsed row plays %d bytes (HTTP %d), the old recording=%v", len(got), code, bytes.Equal(got, old))
	}
	if n := d.gets.Load() - gets; n != 2 {
		t.Errorf("downloads after the server was added again: %d, want 2 (each row once, nothing from before)", n)
	}
	if views[0].ID == oldID {
		t.Errorf("the server added again has its old identity %s", oldID)
	}
}

// Round 3 (review of the WebDAV branch, item 3): one held server held the ready
// results of the others for the whole 4 s budget, and switching WebDAV off during the
// search left its request running and still answered WebDAV rows. Ready rows now come
// back without waiting out a slow server; switching WebDAV off cancels its requests,
// and that search answers no WebDAV row.
func TestServersSlowServerNeverHoldsReadyResults(t *testing.T) {
	hold := make(chan struct{})
	fast, slow := newFakeDAV(t, testMP3(120), nil), newFakeDAV(t, testMP3(90), hold)
	t.Cleanup(func() { close(hold) })
	nas := nasFile{WebDAV: []savedServer{
		{Name: "Fast", URL: fast.srv.URL + "/music/", Enabled: true},
		{Name: "Slow", URL: slow.srv.URL + "/music/", Enabled: true},
	}}
	raw, _ := json.Marshal(nas)
	r := newWebDAVRig(t, string(raw), "sources=deezer\nscope=deezer\nomni_source=1\nwebdav=1\n")
	start := time.Now()
	got := webdavTitles(r.search(t, "intro"))
	if elapsed := time.Since(start); elapsed > searchTimeout/2 {
		t.Errorf("the fast server's result waited %v for the slow server", elapsed)
	}
	if !slices.Equal(got, []string{"intro@Fast"}) {
		t.Errorf("OmniSource search found %v", got)
	}

	// Switching WebDAV off cancels the request still running and adds no WebDAV row.
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	asked := slow.finds.Load()
	type answer struct {
		items []gwItem
	}
	done := make(chan answer, 1)
	go func() {
		var res struct{ Tracks struct{ Items []gwItem } }
		// "music" is in the fast server's cached paths (it answers at once) and new for
		// the slow one, which is asked again and held.
		resp, err := http.Get(r.gw.URL + "/v1/search?query=" + url.QueryEscape("music") + "&limit=50&offset=0")
		if err == nil {
			json.NewDecoder(resp.Body).Decode(&res)
			resp.Body.Close()
		}
		done <- answer{res.Tracks.Items}
	}()
	waitFor("the slow server to be asked", func() bool { return slow.finds.Load() > asked })
	if code, _ := uiPost(t, r.gw.URL, "webdav=0"); code != http.StatusOK {
		t.Fatalf("webdav=0: HTTP %d", code)
	}
	waitFor("the slow server's request to be cancelled", func() bool { return slow.active.Load() == 0 })
	a := <-done
	for _, it := range a.items {
		if al := rowAlbum(it); al == "Fast" || al == "Slow" {
			t.Fatalf("the search answered a WebDAV row after WebDAV was switched off: %v", webdavTitles(a.items))
		}
	}
}

func buildGatewayTestTrackData(sr float64, samples uint64) []byte {
	raw := make([]byte, 44)
	binary.BigEndian.PutUint64(raw[0:8], math.Float64bits(sr))
	binary.BigEndian.PutUint64(raw[8:16], samples)
	b, _ := enginedb.QCompress(raw)
	return b
}

func buildGatewayTestBeatData(sr, totalSamples, endSample float64, endBeat int64) []byte {
	var b bytes.Buffer
	var hdr [17]byte
	binary.BigEndian.PutUint64(hdr[0:8], math.Float64bits(sr))
	binary.BigEndian.PutUint64(hdr[8:16], math.Float64bits(totalSamples))
	hdr[16] = 1
	b.Write(hdr[:])
	writeGrid := func() {
		var cnt [8]byte
		binary.BigEndian.PutUint64(cnt[:], 2)
		b.Write(cnt[:])
		writeMarker := func(pos float64, beat int64, until uint32) {
			var m [24]byte
			binary.LittleEndian.PutUint64(m[0:8], math.Float64bits(pos))
			binary.LittleEndian.PutUint64(m[8:16], uint64(beat))
			binary.LittleEndian.PutUint32(m[16:20], until)
			b.Write(m[:])
		}
		writeMarker(0, 0, 1)
		writeMarker(endSample, endBeat, 0)
	}
	writeGrid()
	writeGrid()
	out, _ := enginedb.QCompress(b.Bytes())
	return out
}

func TestServersWebDAVCloudreveSaveListDownloadAndLogging(t *testing.T) {
	const (
		davPass     = "cloudreve-pass-99"
		signedQuery = "sig=signed-secret"
	)
	audioBytes := testMP3(1200) // ~31 s

	type reqSeen struct {
		path, auth, cookie, ref string
	}
	var mu sync.Mutex
	var storageReqs []reqSeen

	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		storageReqs = append(storageReqs, reqSeen{
			path:   r.URL.Path,
			auth:   r.Header.Get("Authorization"),
			cookie: r.Header.Get("Cookie"),
			ref:    r.Referer(),
		})
		mu.Unlock()
		switch r.URL.Path {
		case "/signed/intro.mp3":
			w.Header().Set("Content-Type", "audio/mpeg")
			if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
				parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
				s, _ := strconv.Atoi(parts[0])
				e, _ := strconv.Atoi(parts[1])
				if e >= len(audioBytes) {
					e = len(audioBytes) - 1
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, e, len(audioBytes)))
				w.WriteHeader(http.StatusPartialContent)
				w.Write(audioBytes[s : e+1])
				return
			}
			w.Write(audioBytes)
		case "/drop/bad.mp3":
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			panic(http.ErrAbortHandler)
		default:
			http.NotFound(w, r)
		}
	}))
	defer storage.Close()

	cloudreve := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PROPFIND" && (r.URL.Path == "/" || r.URL.Path == ""):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<!doctype html><html><title>Cloudreve</title></html>`)
		case r.Method == "PROPFIND" && strings.TrimSuffix(r.URL.Path, "/") == "/dav":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			io.WriteString(w, davXML("/dav/", "/dav/House/", "/dav/intro.mp3", "/dav/bad.mp3", "/dav/bad-loc.mp3"))
		case r.Method == http.MethodGet && r.URL.Path == "/dav/intro.mp3":
			http.Redirect(w, r, storage.URL+"/signed/intro.mp3?"+signedQuery, http.StatusFound)
		case r.Method == http.MethodGet && r.URL.Path == "/dav/bad.mp3":
			http.Redirect(w, r, storage.URL+"/drop/bad.mp3?"+signedQuery, http.StatusFound)
		case r.Method == http.MethodGet && r.URL.Path == "/dav/bad-loc.mp3":
			w.Header().Set("Location", "https://dj:locpw@cdn.example/drop%zz?tok=locsecret")
			w.WriteHeader(http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cloudreve.Close()

	webOnly := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" && (r.URL.Path == "/" || r.URL.Path == "") {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html>Just a website</html>`)
			return
		}
		http.NotFound(w, r)
	}))
	defer webOnly.Close()

	openlistDAV := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PROPFIND" && (r.URL.Path == "/" || r.URL.Path == ""):
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		case r.Method == "PROPFIND" && strings.TrimSuffix(r.URL.Path, "/") == "/dav":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			io.WriteString(w, davXML("/dav/", "/dav/House/"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer openlistDAV.Close()

	method405Only := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" && (r.URL.Path == "/" || r.URL.Path == "") {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		http.NotFound(w, r)
	}))
	defer method405Only.Close()

	var otherHostHits atomic.Int32
	otherServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "" {
			if _, pw, ok := r.BasicAuth(); !ok || pw != "" {
				otherHostHits.Add(1)
			}
		}
		http.NotFound(w, r)
	}))
	defer otherServer.Close()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{cloudreve.URL, storage.URL} {
		u, _ := url.Parse(raw)
		jar.SetCookies(u, []*http.Cookie{{Name: "session", Value: "secret-cookie"}})
	}

	uiDir, stateDir, dlDir := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(uiDir, "settings.conf"), []byte("sources=\nscope=\nomni_source=0\nwebdav=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	jobs := NewJobs(Pipeline{Catalog: noCatalog{}, Deemix: &deemixclient.Client{DownloadDir: dlDir, AllowLossy: true}})
	t.Cleanup(jobs.Close)
	s := New(Config{AccessToken: "code", UIDir: uiDir, StateDir: stateDir, HTTP: &http.Client{Jar: jar}}, jobs)
	t.Cleanup(s.Close)
	gw := httptest.NewServer(s)
	t.Cleanup(gw.Close)
	r := &webdavRig{s: s, gw: gw, uiDir: uiDir}

	// 1. Saving bare host auto-resolves /dav/, lists tracks with header-probed duration, and streams cleanly.
	views := r.change(t, serverChange{Action: "add", Name: "Cloudreve", URL: cloudreve.URL, Username: "dj", Password: davPass}, 200)
	if len(views) != 1 || views[0].URL != cloudreve.URL+"/dav/" {
		t.Fatalf("saved view = %+v, want %s/dav/", views, cloudreve.URL)
	}
	lists := r.open(t, views[0].Scope)
	tracks := r.tracks(t, lists["Root"])
	intro := tracks["intro"]
	if intro == nil {
		t.Fatalf("missing intro track in Root: %v", tracks)
	}
	if dur, _ := intro["duration"].(float64); dur < 29 || dur > 33 {
		t.Fatalf("intro duration = %v, want ~31s", intro["duration"])
	}
	if code, got := r.stream(t, rowID(intro)); code != http.StatusOK || !bytes.Equal(got, audioBytes) {
		t.Fatalf("Cloudreve stream = (HTTP %d, %d bytes), want 200 (%d bytes)", code, len(got), len(audioBytes))
	}
	mu.Lock()
	seenIntro := append([]reqSeen(nil), storageReqs...)
	storageReqs = nil
	mu.Unlock()
	if len(seenIntro) < 2 {
		t.Fatalf("expected >= 2 storage requests (range probe + download), got %d", len(seenIntro))
	}
	for _, sr := range seenIntro {
		if sr.auth != "" || sr.cookie != "" || sr.ref != "" {
			t.Fatalf("storage saw unexpected headers: %+v", sr)
		}
	}

	// 2. Saving a plain web page without /dav/ is refused with 422 and shown on phone page; OpenList 405 auto-resolves /dav/.
	r.change(t, serverChange{Action: "add", Name: "Web", URL: webOnly.URL}, http.StatusUnprocessableEntity)
	loginResp, err := http.Post(r.gw.URL+"/v1/enginex/login?provider=webdav", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var lf loginFlow
	_ = json.NewDecoder(loginResp.Body).Decode(&lf)
	loginResp.Body.Close()
	phoneURL, _ := url.Parse(lf.Target)
	formResp, err := http.PostForm(r.gw.URL+phoneURL.RequestURI(), url.Values{"action": {"add"}, "url": {webOnly.URL}})
	if err != nil {
		t.Fatal(err)
	}
	formBody, _ := io.ReadAll(formResp.Body)
	formResp.Body.Close()
	if !strings.Contains(string(formBody), tr(0, "wdNotDAV")) {
		t.Fatalf("phone page did not show wdNotDAV message: %.300s", formBody)
	}
	olViews := r.change(t, serverChange{Action: "add", Name: "OpenList", URL: openlistDAV.URL, Username: "dj", Password: davPass}, 200)
	var olView *serverView
	for i := range olViews {
		if olViews[i].Name == "OpenList" {
			olView = &olViews[i]
			break
		}
	}
	if olView == nil || olView.URL != openlistDAV.URL+"/dav/" {
		t.Fatalf("OpenList 405 bare host did not resolve /dav/: %+v", olViews)
	}
	r.change(t, serverChange{Action: "remove", ID: olView.ID}, 200)
	r.change(t, serverChange{Action: "add", Name: "Method405", URL: method405Only.URL}, http.StatusUnprocessableEntity)

	// 3. Unreachable WebDAV server still saves as today.
	deadSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := deadSrv.URL
	deadSrv.Close()
	r.change(t, serverChange{Action: "add", Name: "Offline", URL: deadURL + "/dav/"}, 200)

	// 4. Editing pre-saved bare-host keeps password on /dav/ upgrade, never leaks to changed host.
	preSaved := fmt.Sprintf(`{"webdav":[{"id":"0123456789abcdef0123456789abcdef","name":"LegacyCloud","url":%q,"username":"dj","password":%q,"enabled":true}]}`, cloudreve.URL, davPass)
	rEdit := newWebDAVRig(t, preSaved, "sources=\nscope=\nomni_source=0\nwebdav=1\n")
	edited := rEdit.change(t, serverChange{Action: "edit", ID: "0123456789abcdef0123456789abcdef", Name: "LegacyCloud", URL: cloudreve.URL, Username: "dj"}, 200)
	if edited[0].URL != cloudreve.URL+"/dav/" || !edited[0].HasPassword || rEdit.file(t).WebDAV[0].Password != davPass {
		t.Fatalf("auto-/dav/ edit did not preserve password: %+v file=%+v", edited, rEdit.file(t).WebDAV)
	}
	rEdit.change(t, serverChange{Action: "edit", ID: edited[0].ID, Name: "Moved", URL: otherServer.URL, Username: "dj"}, 200)
	if otherHostHits.Load() != 0 || rEdit.file(t).WebDAV[0].Password != "" {
		t.Fatalf("changed-host edit sent or kept old password: hits=%d pw=%q", otherHostHits.Load(), rEdit.file(t).WebDAV[0].Password)
	}

	// 5. List and download failures log once with query/credentials redacted.
	var logBuf bytes.Buffer
	log.SetOutput(&logBuf)
	defer log.SetOutput(os.Stderr)

	badTrack := tracks["bad"]
	if badTrack == nil {
		t.Fatalf("missing bad track in Root: %v", tracks)
	}
	code, _ := r.stream(t, rowID(badTrack))
	log.SetOutput(os.Stderr)
	if code == http.StatusOK {
		t.Fatalf("expected failed download status, got 200")
	}
	dlLog := logBuf.String()
	if strings.Count(dlLog, "stream-sync: webdav download failed") != 1 {
		t.Fatalf("expected 1 webdav download failure log, got:\n%s", dlLog)
	}
	if strings.Contains(dlLog, "signed-secret") || strings.Contains(dlLog, davPass) {
		t.Fatalf("download log leaked secret:\n%s", dlLog)
	}

	// Malformed Location redirect failure must also classify safely without logging Location/credentials.
	badLocTrack := tracks["bad-loc"]
	if badLocTrack == nil {
		t.Fatalf("missing bad-loc track in Root: %v", tracks)
	}
	logBuf.Reset()
	log.SetOutput(&logBuf)
	locCode, _ := r.stream(t, rowID(badLocTrack))
	log.SetOutput(os.Stderr)
	if locCode == http.StatusOK {
		t.Fatalf("expected failed download status for bad-loc, got 200")
	}
	locLog := logBuf.String()
	if strings.Count(locLog, "stream-sync: webdav download failed") != 1 {
		t.Fatalf("expected 1 bad-loc failure log, got:\n%s", locLog)
	}
	for _, secret := range []string{"locpw", "locsecret", "cdn.example", "%zz", davPass} {
		if strings.Contains(locLog, secret) {
			t.Fatalf("bad-loc failure log leaked %q:\n%s", secret, locLog)
		}
	}

	htmlRig := newWebDAVRig(t, fmt.Sprintf(`{"webdav":[{"url":%q,"username":"dj","password":%q,"enabled":true}]}`, webOnly.URL, davPass), "sources=\nscope=\nomni_source=0\nwebdav=1\n")
	htmlID := serverViews(kindWebDAV, htmlRig.file(t))[0].Scope
	logBuf.Reset()
	log.SetOutput(&logBuf)
	listMap := htmlRig.open(t, htmlID)
	log.SetOutput(os.Stderr)
	listLog := logBuf.String()
	foundHint := false
	for title := range listMap {
		if strings.Contains(title, "not a WebDAV address") {
			foundHint = true
		}
	}
	if !foundHint {
		t.Fatalf("expected not a WebDAV address hint title, got: %v", listMap)
	}
	if strings.Count(listLog, "stream-sync: server list failed") != 1 {
		t.Fatalf("expected 1 server list failure log, got:\n%s", listLog)
	}
	if strings.Contains(listLog, davPass) {
		t.Fatalf("list failure log leaked password:\n%s", listLog)
	}
}

func TestServersWebDAVStaleShortAnalysisGetsFreshID(t *testing.T) {
	audio := testMP3(4600) // ~120 s CBR 128 kbps
	d := newFakeDAV(t, audio, nil)

	libDir := t.TempDir()
	oldLib := idFloorLibrary
	idFloorLibrary = libDir
	t.Cleanup(func() { idFloorLibrary = oldLib })

	stmPath := filepath.Join(libDir, "stm.db")
	db, err := sql.Open("sqlite", stmPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE Track (id INTEGER PRIMARY KEY, uri TEXT, title TEXT, length INTEGER, isAnalyzed INTEGER);
		CREATE TABLE PerformanceData (trackId INTEGER PRIMARY KEY, trackData BLOB, beatData BLOB);
	`); err != nil {
		t.Fatal(err)
	}
	shortTrack := buildGatewayTestTrackData(44100, 44100*58)
	shortBeat := buildGatewayTestBeatData(44100, 44100*58, 44100*57.9, 100)
	midTrack := buildGatewayTestTrackData(44100, 44100*70)
	midBeat := buildGatewayTestBeatData(44100, 44100*70, 44100*70.0, 150)
	fullTrack := buildGatewayTestTrackData(44100, 44100*120)
	fullBeat := buildGatewayTestBeatData(44100, 44100*120, 44100*120.0, 256)
	outroBeat := buildGatewayTestBeatData(44100, 44100*120, 44100*80.0, 170)

	// Row 866: NULL length + 57.9s (<50%); 867: length=58 (<50%); 868: NULL length + 57.9s (<50%);
	// 898: 70s of 120s (>50%); 899: 120s audio + 80s outro beat; 900: full 120s; 901: NULL length + full 120s.
	if _, err := db.Exec(`INSERT INTO Track (id, uri, title, length, isAnalyzed) VALUES (1, 'streaming://TIDAL/Track/866', 'a', NULL, 1), (2, 'streaming://TIDAL/Track/867', 'a', 58, 1), (3, 'streaming://TIDAL/Track/868', 'd', NULL, 1), (4, 'streaming://TIDAL/Track/898', 'e', 70, 1), (5, 'streaming://TIDAL/Track/899', 'c', 120, 1), (6, 'streaming://TIDAL/Track/900', 'b', 120, 1), (7, 'streaming://TIDAL/Track/901', 'f', NULL, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO PerformanceData (trackId, trackData, beatData) VALUES (1, ?, ?), (2, ?, ?), (3, ?, ?), (4, ?, ?), (5, ?, ?), (6, ?, ?), (7, ?, ?)`,
		shortTrack, shortBeat, shortTrack, shortBeat, shortTrack, shortBeat, midTrack, midBeat, fullTrack, outroBeat, fullTrack, fullBeat, fullTrack, fullBeat); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	stmBefore, _ := os.ReadFile(stmPath)

	uiDir, stateDir, dlDir := t.TempDir(), t.TempDir(), t.TempDir()
	srvID := "0123456789abcdef0123456789abcdef"
	nasCfg := fmt.Sprintf(`{"webdav":[{"id":%q,"name":"Studio","url":%q,"enabled":true}]}`, srvID, d.srv.URL+"/music/")
	if err := os.WriteFile(filepath.Join(uiDir, "nas.json"), []byte(nasCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(uiDir, "settings.conf"), []byte("sources=\nscope=\nomni_source=0\nwebdav=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Pre-fix gateway-tracks.json (no webdavGridFix): row 866 is retired without touching stm.db.
	preFix := fmt.Sprintf(`{"next":866,"tracks":[{"id":866,"track":{"id":"%s:/music/House/a.mp3","title":"a","provider":"webdav","durationMs":0},"session":"webdav:%s"}],"lists":[]}`, srvID, srvID)
	if err := os.WriteFile(filepath.Join(stateDir, "gateway-tracks.json"), []byte(preFix), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newWebDAVRigAt(t, uiDir, stateDir, dlDir)
	if code, _ := r.stream(t, 866); code != http.StatusNotFound {
		t.Fatalf("retired row 866 status = %d, want 404", code)
	}
	rowA := r.tracks(t, r.open(t, "webdav:"+srvID)["House"])["a"]
	newID := rowID(rowA)
	if newID <= 901 {
		t.Fatalf("fresh WebDAV ID = %d, want > 901 (above stm.db floor)", newID)
	}
	if dur, _ := rowA["duration"].(float64); dur < 118 || dur > 122 {
		t.Fatalf("fresh listing duration = %v, want ~120s", rowA["duration"])
	}
	r.gw.Close()
	r.s.Close()
	r.s.jobs.Close()

	// 2. Post-fix gateway-tracks.json (webdavGridFix=1):
	// - short row 867 (<50%) and NULL-length short row 868 (<50%) are retired;
	// - 70s-of-120s row 898 (>50%), beatless-outro row 899, healthy row 900,
	//   and NULL-length full 120s row 901 are all preserved across restart.
	postFix := fmt.Sprintf(`{"next":901,"webdavGridFix":1,"tracks":[{"id":867,"track":{"id":"%s:/music/House/a.mp3","title":"a","provider":"webdav","durationMs":120000},"session":"webdav:%s"},{"id":868,"track":{"id":"%s:/music/House/d.mp3","title":"d","provider":"webdav","durationMs":120000},"session":"webdav:%s"},{"id":898,"track":{"id":"%s:/music/House/e.mp3","title":"e","provider":"webdav","durationMs":120000},"session":"webdav:%s"},{"id":899,"track":{"id":"%s:/music/House/c.mp3","title":"c","provider":"webdav","durationMs":120000},"session":"webdav:%s"},{"id":900,"track":{"id":"%s:/music/House/b.mp3","title":"b","provider":"webdav","durationMs":120000},"session":"webdav:%s"},{"id":901,"track":{"id":"%s:/music/House/f.mp3","title":"f","provider":"webdav","durationMs":120000},"session":"webdav:%s"}],"lists":[]}`, srvID, srvID, srvID, srvID, srvID, srvID, srvID, srvID, srvID, srvID, srvID, srvID)
	if err := os.WriteFile(filepath.Join(stateDir, "gateway-tracks.json"), []byte(postFix), 0o600); err != nil {
		t.Fatal(err)
	}
	r2 := newWebDAVRigAt(t, uiDir, stateDir, dlDir)
	for _, retiredID := range []int64{867, 868} {
		if code, _ := r2.stream(t, retiredID); code != http.StatusNotFound {
			t.Fatalf("short-analysis row %d status = %d, want 404", retiredID, code)
		}
	}
	for _, tc := range []struct {
		id     int64
		suffix string
	}{
		{898, ":/music/House/e.mp3"},
		{899, ":/music/House/c.mp3"},
		{900, ":/music/House/b.mp3"},
		{901, ":/music/House/f.mp3"},
	} {
		if got := refOf(r2.s.tidal, tc.id); got.track.ID != srvID+tc.suffix {
			t.Fatalf("healthy/valid row %d was unexpectedly dropped: %+v", tc.id, got)
		}
	}
	rowA2 := r2.tracks(t, r2.open(t, "webdav:"+srvID)["House"])["a"]
	if rowID(rowA2) <= 901 {
		t.Fatalf("reassigned short row ID = %d, want > 901", rowID(rowA2))
	}
	if stmAfter, _ := os.ReadFile(stmPath); !bytes.Equal(stmBefore, stmAfter) {
		t.Fatal("stm.db was unexpectedly modified on disk")
	}
}
