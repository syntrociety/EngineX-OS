package webui

import (
	"bytes"
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/migration"
	"github.com/Cd1s/EngineX-OS/internal/testaudio"
	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
	"github.com/Cd1s/EngineX-OS/pkg/analyzer"
	"github.com/Cd1s/EngineX-OS/pkg/deemixclient"
	"github.com/Cd1s/EngineX-OS/pkg/providers"
	"github.com/Cd1s/EngineX-OS/pkg/resourceguard"
)

type tidalList struct {
	TotalNumberOfItems int               `json:"totalNumberOfItems"`
	Items              []json.RawMessage `json:"items"`
}
type tidalPlaylist struct {
	UUID           string `json:"uuid"`
	Title          string `json:"title"`
	NumberOfTracks int    `json:"numberOfTracks"`
}

func fakeDeezer(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/chart/0/playlists", "/search/playlist":
			io.WriteString(w, `{"data":[{"id":77,"title":"Top","nb_tracks":1}]}`)
		case "/search":
			io.WriteString(w, `{"data":[{"id":9,"title":"Found","duration":200,"artist":{"name":"Artist"}}]}`)
		default:
			io.WriteString(w, `{"error":{"message":"unexpected"}}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}
func tidalGet(t *testing.T, base, path string, status int, out any) []byte {
	t.Helper()
	resp, err := http.Get(base + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != status {
		t.Fatalf("GET %s: %d %s", path, resp.StatusCode, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			t.Fatalf("GET %s: %v %s", path, err, data)
		}
	}
	return data
}

func TestTidalGatewayLoginAndHint(t *testing.T) {
	uiDir := t.TempDir()
	ui := New(Config{AccessToken: "test-console-code", SpotifyClientID: testSpotifyClientID, DeezerURL: fakeDeezer(t).URL, StateDir: t.TempDir(), UIDir: uiDir}, nil)
	srv := httptest.NewServer(ui)
	defer srv.Close()
	for _, path := range []string{"/au/oauth2/device_authorization", "/au//oauth2/token"} {
		resp, err := http.Post(srv.URL+path, "application/x-www-form-urlencoded", strings.NewReader("client_id=engine"))
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !(bytes.Contains(data, []byte(`"deviceCode":"enginex-local"`)) || bytes.Contains(data, []byte(`"access_token":"enginex"`))) {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, data)
		}
	}
	tidalGet(t, srv.URL, "/v1//ping", 200, nil)
	var session map[string]any
	tidalGet(t, srv.URL, "/v1/sessions", 200, &session)
	if session["userId"] != float64(1) || session["countryCode"] != "US" {
		t.Fatal(session)
	}
	var sub map[string]any
	tidalGet(t, srv.URL, "/v1//users/1/subscription", 200, &sub)
	if sub["highestSoundQuality"] != "LOSSLESS" || sub["status"] != "ACTIVE" {
		t.Fatal(sub)
	}
	titles := func() []string {
		var lists tidalList
		tidalGet(t, srv.URL, "/v1/users/1/playlists?countryCode=US", 200, &lists)
		out := []string{}
		for _, raw := range lists.Items {
			var p tidalPlaylist
			json.Unmarshal(raw, &p)
			out = append(out, p.Title)
		}
		return out
	}
	// Each service answers alone: public Deezer charts, or a login hint.
	if got := titles(); len(got) != 1 || got[0] != "Top" {
		t.Fatalf("deezer titles=%q", got)
	}
	for _, scope := range []string{"netease", "spotify"} {
		resp, err := http.Post(srv.URL+"/v1/enginex/ui?scope="+scope, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("unlogged %s scope: got HTTP %d, want 409", scope, resp.StatusCode)
		}
		// A previously saved scope whose session later expired still renders the login hint.
		if err := os.WriteFile(filepath.Join(uiDir, "settings.conf"), []byte("scope="+scope+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := titles(); len(got) != 1 || !strings.Contains(got[0], lanHost()+":8080") || strings.Contains(got[0], "enginex.lan") {
			t.Fatalf("%s titles=%q", scope, got)
		}
	}
	// The gateway carries no console login, so it must stay local to the deck.
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/v1/sessions", nil)
	r.RemoteAddr = "192.0.2.10:4000"
	ui.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("remote gateway access: %d", w.Code)
	}
	// Console APIs keep requiring the access code.
	tidalGet(t, srv.URL, "/api/sessions", 401, nil)
}

func TestTidalGatewayPlaylistStreamAndImport(t *testing.T) {
	path, root, db := testlibrary.Create(t)
	lib, err := analyzer.OpenLibrary(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	file := filepath.Join(root, "42.flac")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	if err = testaudio.FLAC(f, testaudio.Song(8)); err != nil {
		t.Fatal(err)
	}
	f.Close()
	audio, _ := os.ReadFile(file)
	var enqueued atomic.Int32
	queue := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state := "queued"
		if r.Method == "GET" {
			state = "completed"
		} else {
			enqueued.Add(1)
		}
		json.NewEncoder(w).Encode(deemixclient.QueueStatus{ID: "q1", State: state, Progress: 1, Path: file})
	}))
	defer queue.Close()
	jobs := NewJobs(Pipeline{Guard: resourceguard.New(resourceguard.Config{Disabled: true}), Catalog: fixtureCatalog{}, Deemix: &deemixclient.Client{BaseURL: queue.URL, DownloadDir: root, PollInterval: time.Millisecond}, Library: lib})
	defer jobs.Close()
	uiDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(uiDir, "settings.conf"), []byte("scope=netease\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ui := New(Config{AccessToken: "test-console-code", SpotifyClientID: testSpotifyClientID, DeezerURL: fakeDeezer(t).URL, UIDir: uiDir, StateDir: t.TempDir(), Factory: func(string, bool, string) (providers.Provider, error) { return fixtureProvider{}, nil }}, jobs)
	srv := httptest.NewServer(ui)
	defer srv.Close()
	var s Session
	json.Unmarshal(request(t, srv.Client(), srv.URL, "POST", "/api/sessions", map[string]any{"provider": "netease"}, 200), &s)
	ui.mu.Lock()
	ui.sessions[s.ID].Ready = true
	ui.mu.Unlock()

	var lists tidalList
	tidalGet(t, srv.URL, "/v1/users/1/favorites/playlists", 200, &lists)
	var friend tidalPlaylist
	for _, raw := range lists.Items {
		var p struct {
			tidalPlaylist
			Item tidalPlaylist `json:"item"`
		}
		json.Unmarshal(raw, &p)
		if p.Item.UUID != p.UUID || strings.Contains(p.Title, "请登录") {
			t.Fatalf("favorite item %s", raw)
		}
		if p.Title == "Friend" {
			friend = p.tidalPlaylist
		}
	}
	if friend.UUID == "" || friend.NumberOfTracks != 1 {
		t.Fatalf("netease playlist missing: %+v", lists)
	}
	var tracks tidalList
	tidalGet(t, srv.URL, "/v1/playlists/"+friend.UUID+"/tracks?limit=100", 200, &tracks)
	var entry struct {
		Type string `json:"type"`
		Item struct {
			ID       int64  `json:"id"`
			Title    string `json:"title"`
			Duration int64  `json:"duration"`
		} `json:"item"`
	}
	var flat struct {
		ID int64 `json:"id"`
	}
	if len(tracks.Items) != 1 || json.Unmarshal(tracks.Items[0], &entry) != nil || entry.Type != "track" || entry.Item.ID <= 0 || entry.Item.Duration != 8 || json.Unmarshal(tracks.Items[0], &flat) != nil || flat.ID != entry.Item.ID {
		t.Fatalf("tracks %+v", tracks)
	}
	id := strconv.FormatInt(entry.Item.ID, 10)
	var again tidalList
	tidalGet(t, srv.URL, "/v1//playlists/"+friend.UUID+"/tracks", 200, &again)
	if !bytes.Equal(again.Items[0], tracks.Items[0]) {
		t.Fatal("track ID not stable")
	}
	var info struct {
		ManifestMimeType string `json:"manifestMimeType"`
		Manifest         string `json:"manifest"`
	}
	tidalGet(t, srv.URL, "/v1/tracks/"+id+"/playbackinfopostpaywall?audioquality=LOSSLESS", 200, &info)
	raw, _ := base64.StdEncoding.DecodeString(info.Manifest)
	var manifest struct {
		MimeType       string   `json:"mimeType"`
		EncryptionType string   `json:"encryptionType"`
		URLs           []string `json:"urls"`
	}
	json.Unmarshal(raw, &manifest)
	stream := srv.URL + "/v1/stream/" + id + ".flac"
	if info.ManifestMimeType != "application/vnd.tidal.bts" || manifest.MimeType != "audio/flac" || manifest.EncryptionType != "NONE" || len(manifest.URLs) != 1 || manifest.URLs[0] != stream {
		t.Fatalf("manifest %s %s", info.ManifestMimeType, raw)
	}
	var su map[string]any
	tidalGet(t, srv.URL, "/v1/tracks/"+id+"/streamurl", 200, &su)
	if su["url"] != stream || su["soundQuality"] != "LOSSLESS" {
		t.Fatal(su)
	}
	body := tidalGet(t, srv.URL, "/v1/stream/"+id+".flac", 200, nil)
	onDisk, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(body, onDisk) {
		t.Fatalf("stream body differs from cached file: err=%v len=%d want=%d", err, len(body), len(onDisk))
	}
	origAudio := filepath.Join(t.TempDir(), "orig.flac")
	if err := os.WriteFile(origAudio, audio, 0o644); err != nil {
		t.Fatal(err)
	}
	if same, err := deemixclient.SameAudio(origAudio, file); err != nil || !same {
		t.Fatalf("tagged stream audio differs from original download: same=%v err=%v", same, err)
	}
	if tags := readBasicAudioTags(file); tags.Title == "" || tags.Artist == "" {
		t.Fatalf("downloaded FLAC missing embedded tags: %+v", tags)
	}
	// Engine imports a copy named after the track, in the track's own directory,
	// not the cache's "42.flac": the library showed that number as the title.
	var src struct{ Path string }
	tidalGet(t, srv.URL, "/v1/enginex/stems/source?id="+id, 200, &src)
	named := src.Path
	if filepath.Dir(named) != filepath.Join(root, "Stems", "42") || filepath.Ext(named) != ".flac" || filepath.Base(named) == "42.flac" {
		t.Fatalf("stems source %q, want a named copy in %q", named, filepath.Join(root, "Stems", "42"))
	}
	if st, err := os.Stat(named); err != nil || !st.Mode().IsRegular() {
		t.Fatalf("stems source file: %v", err)
	}
	tidalGet(t, srv.URL, "/v1/enginex/stems/source?id=999999", 404, nil)
	// The stemmed row heads netease's own Stems list and no other service's.
	var stemLists tidalList
	tidalGet(t, srv.URL, "/v1/users/1/favorites/playlists", 200, &stemLists)
	var first tidalPlaylist
	if len(stemLists.Items) == 0 || json.Unmarshal(stemLists.Items[0], &first) != nil || first.UUID != stemsListID("netease") || first.Title != "Stems" || first.NumberOfTracks != 1 {
		t.Fatalf("first playlist %s", stemLists.Items[0])
	}
	var stemTracks tidalList
	tidalGet(t, srv.URL, "/v1/playlists/"+first.UUID+"/tracks", 200, &stemTracks)
	if len(stemTracks.Items) != 1 || json.Unmarshal(stemTracks.Items[0], &entry) != nil || entry.Item.ID <= 0 {
		t.Fatalf("stems tracks %+v", stemTracks)
	}
	if len(ui.stemmed("deezer")) != 0 || len(ui.stemmed("spotify")) != 0 {
		t.Fatal("stems list leaked into another service")
	}
	if tidalGet(t, srv.URL, "/v1/enginex/stems/local?id="+id, 200, &src); src.Path != named {
		t.Fatalf("stems local %q, want the file Engine imported %q", src.Path, named)
	}
	r, _ := http.NewRequest("GET", stream, nil)
	r.Header.Set("Range", "bytes=0-3")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	part, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	// 42.flac was already on disk, so nothing is downloaded.
	if resp.StatusCode != 206 || string(part) != "fLaC" || enqueued.Load() != 0 {
		t.Fatalf("range %d %q enqueued=%d", resp.StatusCode, part, enqueued.Load())
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		list := jobs.List()
		if len(list) == 1 && list[0].State == "done" {
			break
		}
		if len(list) == 1 && list[0].State == "error" || time.Now().After(deadline) {
			t.Fatalf("background import %+v", list)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if enqueued.Load() != 0 {
		t.Fatalf("background import downloaded again: %d", enqueued.Load())
	}
	var playlist string
	if err = db.QueryRow("SELECT p.title FROM Track t JOIN PlaylistEntity pe ON pe.trackId=t.id JOIN Playlist p ON p.id=pe.listId").Scan(&playlist); err != nil || playlist != providers.OwnerPlaylist {
		t.Fatalf("import %q %v", playlist, err)
	}

	// A guest playing the owner's download is imported again for the guest
	// playlist without a second download.
	ui.tidal.mu.Lock()
	ref := ui.tidal.tracks[entry.Item.ID]
	ui.tidal.mu.Unlock()
	for range 2 {
		if _, err = jobs.Fetch(context.Background(), "guest", ref.track, true); err != nil {
			t.Fatal(err)
		}
	}
	for deadline = time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		list := jobs.List()
		if len(list) == 2 && list[0].State == "done" && list[0].Playlist == providers.GuestPlaylist {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("guest import %+v", list)
		}
	}
	if enqueued.Load() != 0 {
		t.Fatalf("guest play downloaded again: %d", enqueued.Load())
	}

	var found struct {
		Tracks    tidalList `json:"tracks"`
		Playlists tidalList `json:"playlists"`
		Albums    tidalList `json:"albums"`
	}
	// Search follows the active service and only searches logged-in accounts.
	ui.mu.Lock()
	ui.sessions["deezer-search"] = &Session{ID: "deezer-search", Provider: "deezer", Ready: true, p: &providers.Deezer{BaseURL: ui.tidal.catalog.BaseURL, UserID: "fixture"}}
	ui.mu.Unlock()
	if resp, err := http.Post(srv.URL+"/v1/enginex/ui?scope=deezer", "", nil); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
	}
	tidalGet(t, srv.URL, "/v1/search?query=Found&types=TRACKS,PLAYLISTS", 200, &found)
	if found.Tracks.TotalNumberOfItems != 1 || found.Playlists.TotalNumberOfItems != 1 || found.Albums.Items == nil {
		t.Fatalf("search %+v", found)
	}
	tidalGet(t, srv.URL, "/v1/search", 400, nil)
	tidalGet(t, srv.URL, "/v1/tracks/999999", 404, nil)
	tidalGet(t, srv.URL, "/v1/stream/"+id+".exe", 404, nil)
}

func TestEveryCatalogPathAnswersValidJSON(t *testing.T) {
	ui := New(Config{AccessToken: "code", UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	srv := httptest.NewServer(ui)
	defer srv.Close()
	for _, path := range []string{"/v1/featured", "/v1/genres/", "/v1/moods", "/v1/rising"} {
		data := tidalGet(t, srv.URL, path, 200, nil)
		if strings.TrimSpace(string(data)) != "[]" {
			t.Fatalf("%s: %s", path, data)
		}
	}
	for _, path := range []string{"/v1/users/1/favorites/artists/", "/v1/users/1/favorites/albums", "/v1/genres/pop/playlists", "/v1/featured/new/tracks", "/v1/rising/new/albums", "/v1/artists/9/toptracks", "/v1/albums/9/tracks", "/v1/albums/9/items", "/v1/never/heard/of/this"} {
		var page tidalList
		tidalGet(t, srv.URL, path, 200, &page)
		if page.TotalNumberOfItems != 0 || page.Items == nil {
			t.Fatalf("%s: %+v", path, page)
		}
	}
}

func TestArtistAndAlbumIDsFitASigned32BitInteger(t *testing.T) {
	g := newTidalGateway(New(Config{AccessToken: "code", UIDir: t.TempDir(), StateDir: t.TempDir()}, nil))
	v := g.trackJSON(1, providers.Track{Title: "t", Artist: "Tromo", Album: "Robotek", Provider: "netease"})
	artist := v["artist"].(map[string]any)["id"].(uint32)
	album := v["album"].(map[string]any)["id"].(uint32)
	if artist > 1<<31-1 || artist == 0 || album > 1<<31-1 || album == 0 {
		t.Fatal(artist, album)
	}
}

func TestSearchAnswersLaterPagesWithoutAskingProviders(t *testing.T) {
	var calls atomic.Int32
	deezer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"data":[{"id":9,"title":"Found","duration":200,"artist":{"name":"Artist"}}]}`)
	}))
	defer deezer.Close()
	ui := New(Config{AccessToken: "code", UIDir: t.TempDir(), StateDir: t.TempDir(), DeezerURL: deezer.URL}, nil)
	ui.sessions["deezer-search"] = &Session{ID: "deezer-search", Provider: "deezer", Ready: true, p: &providers.Deezer{BaseURL: ui.tidal.catalog.BaseURL, UserID: "fixture"}}
	srv := httptest.NewServer(ui)
	defer srv.Close()
	var first struct{ Tracks tidalList }
	tidalGet(t, srv.URL, "/v1/search/?query=x&limit=100&offset=0&types=TRACKS", 200, &first)
	if first.Tracks.TotalNumberOfItems != 1 {
		t.Fatalf("%+v", first)
	}
	before := calls.Load()
	var later struct{ Tracks tidalList }
	tidalGet(t, srv.URL, "/v1/search/?query=x&limit=100&offset=100&types=TRACKS", 200, &later)
	if calls.Load() != before || later.Tracks.Items == nil || len(later.Tracks.Items) != 0 {
		t.Fatalf("%d %+v", calls.Load()-before, later)
	}
}

func TestTidalScopeGoesToTidalsOwnServers(t *testing.T) {
	var got []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, "api "+r.URL.RequestURI()+" "+r.Header.Get("Authorization"))
		io.WriteString(w, `{"from":"api"}`)
	}))
	defer api.Close()
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, "auth "+r.URL.RequestURI()+" "+string(body))
		io.WriteString(w, `{"from":"auth"}`)
	}))
	defer auth.Close()
	ui := New(Config{AccessToken: "c", UIDir: t.TempDir(), StateDir: t.TempDir(), TidalAPIURL: api.URL, TidalAuthURL: auth.URL}, nil)
	ui.mu.Lock()
	ui.sessions["owner-netease"] = &Session{ID: "owner-netease", Provider: "netease", Ready: true, p: &providers.Netease{UserID: 1, Cookie: "MUSIC_U=x"}, expires: time.Now().Add(time.Hour)}
	ui.mu.Unlock()
	srv := httptest.NewServer(ui)
	defer srv.Close()
	if r, err := http.Post(srv.URL+"/v1/enginex/ui?scope=tidal", "", nil); err != nil || r.StatusCode != 200 {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/v1//users/1/playlists/?countryCode=US", nil)
	req.Header.Set("Authorization", "Bearer real")
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	r, err = http.Post(srv.URL+"/au//oauth2/token", "application/x-www-form-urlencoded", strings.NewReader("grant=x"))
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if len(got) != 2 || got[0] != "api /v1/users/1/playlists/?countryCode=US Bearer real" || got[1] != "auth /v1/oauth2/token grant=x" {
		t.Fatalf("%q", got)
	}
	// The deck's own settings stay local, and other services stop going upstream.
	var settings struct{ Scope string }
	tidalGet(t, srv.URL, "/v1/enginex/ui", 200, &settings)
	if settings.Scope != "tidal" || len(got) != 2 {
		t.Fatalf("%+v %q", settings, got)
	}
	if r, err := http.Post(srv.URL+"/v1/enginex/ui?scope=netease", "", nil); err != nil || r.StatusCode != 200 {
		t.Fatal(err)
	}
	tidalGet(t, srv.URL, "/v1/genres", 200, nil)
	if len(got) != 2 {
		t.Fatalf("%q", got)
	}
}

func TestListRowsShowTempoAndKey(t *testing.T) {
	g := newTidalGateway(New(Config{AccessToken: "c", UIDir: t.TempDir(), StateDir: t.TempDir()}, nil))
	v := g.trackJSON(1, providers.Track{Title: "Song", BPM: 147.6, Key: "8A", Provider: "netease"})
	if v["title"] != "Song" || v["copyright"] != "网易云音乐 [148 BPM 8A]" || v["bpm"] != 0 { // Engine analyses a streamed track itself (shadow BPM, 2026-11-20); the label keeps the tempo
		t.Fatal(v)
	}
	if v := g.trackJSON(1, providers.Track{Title: "Song", Provider: "netease"}); v["copyright"] != "网易云音乐" {
		t.Fatal(v)
	}
}

func TestLoadedTrackShowsNoCatalogTempo(t *testing.T) {
	ui := New(Config{AccessToken: "c", UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	srv := httptest.NewServer(ui)
	defer srv.Close()
	id := ui.tidal.addTrack(trackRef{track: providers.Track{ID: "1", Title: "Song", BPM: 148, Key: "8A", Provider: "deezer"}})
	var v struct {
		Title string `json:"title"`
		BPM   int    `json:"bpm"`
	}
	tidalGet(t, srv.URL, "/v1/tracks/"+strconv.FormatInt(id, 10), 200, &v)
	if v.Title != "Song" || v.BPM != 0 {
		t.Fatalf("%+v", v)
	}
}

// #73: Engine keeps a listing's IDs while stream-sync restarts. They still play
// afterwards, and the new run never gives an old ID to a different track.
func TestTrackIDsSurviveARestart(t *testing.T) {
	cfg := Config{AccessToken: "c", UIDir: t.TempDir(), StateDir: t.TempDir()}
	song := providers.Track{ID: "1", Title: "Song", Artists: []string{"Artist"}, Provider: "deezer"}
	before := New(cfg, nil)
	id := before.tidal.addTrack(trackRef{track: song, session: "s"})
	before.Close()

	after := New(cfg, nil)
	defer after.Close()
	srv := httptest.NewServer(after)
	defer srv.Close()
	var v struct {
		Title string `json:"title"`
	}
	tidalGet(t, srv.URL, "/v1/tracks/"+strconv.FormatInt(id, 10), 200, &v)
	if v.Title != "Song" {
		t.Fatalf("%+v", v)
	}
	if again := after.tidal.addTrack(trackRef{track: song, session: "s"}); again != id {
		t.Fatalf("same track got ID %d, was %d", again, id)
	}
	if other := after.tidal.addTrack(trackRef{track: providers.Track{ID: "2", Provider: "deezer"}}); other <= id {
		t.Fatalf("new track reused ID %d (old %d)", other, id)
	}
	// A save after a change, without Close, also reaches the next run.
	after.tidal.saveTracks()
	if n := len(New(cfg, nil).tidal.tracks); n != 2 {
		t.Fatalf("%d tracks restored", n)
	}
}

// #73: after a restart the owner's login has a new session. A playlist Engine
// still shows is served by it, with the same playlist and track IDs.
func TestOwnerPlaylistSurvivesARestart(t *testing.T) {
	cfg := Config{AccessToken: "c", UIDir: t.TempDir(), StateDir: t.TempDir()}
	login := func(ui *Server, id string) {
		ui.mu.Lock()
		ui.sessions[id] = &Session{ID: id, Provider: "netease", Ready: true, p: fixtureProvider{}, tracks: map[string]providers.Track{}, expires: time.Now().Add(time.Hour)}
		ui.mu.Unlock()
	}
	list := providers.Playlist{ID: "p1", Title: "Friend", Count: 1}
	before := New(cfg, nil)
	login(before, "old")
	id := before.tidal.addPlaylist(playlistRef{"old", "netease", list, false})
	srv := httptest.NewServer(before)
	var tracks tidalList
	tidalGet(t, srv.URL, "/v1/playlists/"+id+"/tracks", 200, &tracks)
	srv.Close()
	before.Close()

	after := New(cfg, nil)
	defer after.Close()
	login(after, "new")
	srv = httptest.NewServer(after)
	defer srv.Close()
	var again tidalList
	tidalGet(t, srv.URL, "/v1/playlists/"+id+"/tracks", 200, &again)
	if len(tracks.Items) != 1 || len(again.Items) != 1 || !bytes.Equal(again.Items[0], tracks.Items[0]) {
		t.Fatalf("before %s, after %s", tracks.Items, again.Items)
	}
	if relisted := after.tidal.addPlaylist(playlistRef{"new", "netease", list, false}); relisted != id {
		t.Fatalf("playlist ID changed: %s, was %s", relisted, id)
	}
	// A guest's playlist stays the guest's own.
	if guest := after.tidal.addPlaylist(playlistRef{"g", "netease", list, true}); guest == id {
		t.Fatal("guest playlist shares the owner's ID")
	}
}

func TestThumbnailsPickEachServicesSmallSize(t *testing.T) {
	for _, c := range []struct {
		in   providers.Track
		want string
	}{
		{providers.Track{CoverURL: "https://p1.music.126.net/a.jpg?param=500y500"}, "https://p1.music.126.net/a.jpg?param=120y120"},
		{providers.Track{CoverURL: "https://cdn-images.dzcdn.net/images/cover/x/500x500-000000-80-0-0.jpg"}, "https://cdn-images.dzcdn.net/images/cover/x/120x120-000000-80-0-0.jpg"},
		{providers.Track{CoverURL: "https://i1.sndcdn.com/artworks-a-t500x500.jpg"}, "https://i1.sndcdn.com/artworks-a-t120x120.jpg"},
		{providers.Track{CoverURL: "https://i.scdn.co/image/big", ThumbURL: "https://i.scdn.co/image/small"}, "https://i.scdn.co/image/small"},
	} {
		if got := thumbURL(c.in); got != c.want {
			t.Fatalf("%s: %s", c.in.CoverURL, got)
		}
	}
}

// A list row the gateway answers 404 for is asked for again only when the gateway's count of covers
// learnt moved (2026-11-30: the left deck asked for the same eight missing covers every few seconds while
// the Stems list showed a render's progress; tools/ui-mod/test_row_art.py runs the list's side).
func TestArtGenMovesOnlyWhenATitleGetsACover(t *testing.T) {
	ui := New(Config{AccessToken: "c", UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	srv := httptest.NewServer(ui)
	defer srv.Close()
	gen := func() int64 {
		t.Helper()
		resp, err := http.Get(srv.URL + "/v1/enginex/art/gen")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var v struct {
			Gen *int64 `json:"gen"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&v); err != nil || resp.StatusCode != http.StatusOK || v.Gen == nil ||
			resp.Header.Get("Content-Type") != "application/json" || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("art/gen: %d %v %v %q", resp.StatusCode, err, v.Gen, resp.Header)
		}
		return *v.Gen
	}
	if g := gen(); g != 0 {
		t.Fatalf("a new gateway's count: %d", g)
	}
	song := providers.Track{ID: "1", Title: "Næste", Artist: "Søren Ø", Provider: "deezer", CoverURL: "https://cdn.example/song-500x500.jpg"}
	ui.tidal.addTrack(trackRef{track: song})
	learnt := gen()
	if learnt == 0 {
		t.Fatal("a title with a new cover did not move the count")
	}
	// The same listing again (a list refreshing, Engine asking once more): nothing new.
	ui.tidal.addTrack(trackRef{track: song})
	if g := gen(); g != learnt {
		t.Fatalf("an unchanged listing moved the count: %d -> %d", learnt, g)
	}
	// A row without a cover: nothing new for any row that had none.
	ui.tidal.addTrack(trackRef{track: providers.Track{ID: "2", Title: "Plain", Artist: "A", Provider: "deezer"}})
	if g := gen(); g != learnt {
		t.Fatalf("a row without a cover moved the count: %d -> %d", learnt, g)
	}
	// The same title with another cover: the rows that asked may get it now.
	song.CoverURL = "https://cdn.example/song-2-500x500.jpg"
	ui.tidal.addTrack(trackRef{track: song})
	if g := gen(); g <= learnt {
		t.Fatalf("a changed cover did not move the count: %d -> %d", learnt, g)
	}
}

func TestArtServesAKnownRowOnly(t *testing.T) {
	ui := New(Config{AccessToken: "c", UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	srv := httptest.NewServer(ui)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/v1/enginex/art?song=Unknown&artist=Nobody")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatal(resp.StatusCode)
	}
	// Only https artwork is ever fetched.
	ui.tidal.addTrack(trackRef{track: providers.Track{ID: "1", Title: "S", Artist: "A", Provider: "deezer", CoverURL: "http://169.254.169.254/x"}})
	resp, err = http.Get(srv.URL + "/v1/enginex/art?song=S&artist=A")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatal(resp.StatusCode)
	}
}

// #70: a logged-in source whose playlists fail (Spotify 403 for an account the
// app may not serve) says why in the menu instead of leaving it empty.
type refusedProvider struct{ fixtureProvider }

func (refusedProvider) Playlists(context.Context) ([]providers.Playlist, error) {
	return nil, providers.StatusError(403)
}

func TestTidalGatewaySaysWhyPlaylistsFailed(t *testing.T) {
	uiDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(uiDir, "settings.conf"), []byte("scope=spotify\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ui := New(Config{AccessToken: "test-console-code", SpotifyClientID: testSpotifyClientID, DeezerURL: fakeDeezer(t).URL, UIDir: uiDir, StateDir: t.TempDir(), Factory: func(string, bool, string) (providers.Provider, error) { return refusedProvider{}, nil }}, nil)
	srv := httptest.NewServer(ui)
	defer srv.Close()
	var s Session
	json.Unmarshal(request(t, srv.Client(), srv.URL, "POST", "/api/sessions", map[string]any{"provider": "spotify"}, 200), &s)
	ui.mu.Lock()
	ui.sessions[s.ID].Ready = true
	ui.mu.Unlock()
	var lists tidalList
	tidalGet(t, srv.URL, "/v1/users/1/playlists", 200, &lists)
	var titles []string
	for _, raw := range lists.Items {
		var p tidalPlaylist
		json.Unmarshal(raw, &p)
		titles = append(titles, p.Title)
	}
	if len(titles) != 1 || !strings.Contains(titles[0], "Spotify") || !strings.Contains(titles[0], "403") {
		t.Fatalf("menu: %q", titles)
	}
}

type sortMockProvider struct {
	tracks []providers.Track
}

func (s sortMockProvider) Playlists(context.Context) ([]providers.Playlist, error) {
	return []providers.Playlist{{ID: "sort-list", Title: "Sort Playlist", Count: len(s.tracks)}}, nil
}

func (s sortMockProvider) Tracks(_ context.Context, _ string) ([]providers.Track, error) {
	return slices.Clone(s.tracks), nil
}

func TestStreamingPlaylistSortByBPMKeyTitle(t *testing.T) {
	// 1. Direct unit test of sortStreamingTracks
	tracks := []trackRef{
		{track: providers.Track{Title: "Echoes", Artist: "Pink Floyd", BPM: 130, Key: "8B", DurationMS: 300000, Rating: 5}},
		{track: providers.Track{Title: "Abba Song", Artist: "Abba", BPM: 120, Key: "1A", DurationMS: 200000, Rating: 4}},
		{track: providers.Track{Title: "Zero BPM", Artist: "Ambient", BPM: 0, Key: "", DurationMS: 100000, Rating: 1}},
		{track: providers.Track{Title: "Negative BPM", Artist: "Glitch", BPM: -5, Key: "12B", DurationMS: 150000, Rating: 2}},
		{track: providers.Track{Title: "Zebra Beat", Artist: "Zulu", BPM: 125, Key: "1B", DurationMS: 250000, Rating: 3}},
	}

	// BPM Ascending: 120, 125, 130, followed by 0, -5
	bpmAsc := slices.Clone(tracks)
	sortStreamingTracks(bpmAsc, "bpm", "asc")
	if bpmAsc[0].track.BPM != 120 || bpmAsc[1].track.BPM != 125 || bpmAsc[2].track.BPM != 130 ||
		bpmAsc[3].track.BPM != 0 || bpmAsc[4].track.BPM != -5 {
		t.Fatalf("bpm asc: %+v", bpmAsc)
	}

	// BPM Descending: 130, 125, 120, followed by 0, -5
	bpmDesc := slices.Clone(tracks)
	sortStreamingTracks(bpmDesc, "bpm", "desc")
	if bpmDesc[0].track.BPM != 130 || bpmDesc[1].track.BPM != 125 || bpmDesc[2].track.BPM != 120 ||
		bpmDesc[3].track.BPM != 0 || bpmDesc[4].track.BPM != -5 {
		t.Fatalf("bpm desc: %+v", bpmDesc)
	}

	// Key Ascending: 1A, 1B, 8B, 12B, followed by ""
	keyAsc := slices.Clone(tracks)
	sortStreamingTracks(keyAsc, "key", "asc")
	if keyAsc[0].track.Key != "1A" || keyAsc[1].track.Key != "1B" || keyAsc[2].track.Key != "8B" ||
		keyAsc[3].track.Key != "12B" || keyAsc[4].track.Key != "" {
		t.Fatalf("key asc: %+v", keyAsc)
	}

	// Key Descending: 12B, 8B, 1B, 1A, followed by ""
	keyDesc := slices.Clone(tracks)
	sortStreamingTracks(keyDesc, "key", "desc")
	if keyDesc[0].track.Key != "12B" || keyDesc[1].track.Key != "8B" || keyDesc[2].track.Key != "1B" ||
		keyDesc[3].track.Key != "1A" || keyDesc[4].track.Key != "" {
		t.Fatalf("key desc: %+v", keyDesc)
	}

	// Title Ascending: Abba Song, Echoes, Negative BPM, Zebra Beat, Zero BPM
	titleAsc := slices.Clone(tracks)
	sortStreamingTracks(titleAsc, "song", "asc")
	if titleAsc[0].track.Title != "Abba Song" || titleAsc[1].track.Title != "Echoes" ||
		titleAsc[2].track.Title != "Negative BPM" || titleAsc[3].track.Title != "Zebra Beat" ||
		titleAsc[4].track.Title != "Zero BPM" {
		t.Fatalf("title asc: %+v", titleAsc)
	}

	// Title Descending
	titleDesc := slices.Clone(tracks)
	sortStreamingTracks(titleDesc, "title", "desc")
	if titleDesc[0].track.Title != "Zero BPM" || titleDesc[1].track.Title != "Zebra Beat" ||
		titleDesc[2].track.Title != "Negative BPM" || titleDesc[3].track.Title != "Echoes" ||
		titleDesc[4].track.Title != "Abba Song" {
		t.Fatalf("title desc: %+v", titleDesc)
	}

	// Artist Ascending
	artistAsc := slices.Clone(tracks)
	sortStreamingTracks(artistAsc, "artist", "asc")
	if artistAsc[0].track.Artist != "Abba" || artistAsc[1].track.Artist != "Ambient" ||
		artistAsc[2].track.Artist != "Glitch" || artistAsc[3].track.Artist != "Pink Floyd" ||
		artistAsc[4].track.Artist != "Zulu" {
		t.Fatalf("artist asc: %+v", artistAsc)
	}

	// Rating Descending: 5 (Echoes), 4 (Abba), 3 (Zebra), 2 (Negative), 1 (Zero)
	ratingDesc := slices.Clone(tracks)
	sortStreamingTracks(ratingDesc, "rating", "desc")
	if ratingDesc[0].track.Rating != 5 || ratingDesc[1].track.Rating != 4 || ratingDesc[2].track.Rating != 3 ||
		ratingDesc[3].track.Rating != 2 || ratingDesc[4].track.Rating != 1 {
		t.Fatalf("rating desc: %+v", ratingDesc)
	}

	// Length Ascending: 100000, 150000, 200000, 250000, 300000
	lengthAsc := slices.Clone(tracks)
	sortStreamingTracks(lengthAsc, "length", "asc")
	if lengthAsc[0].track.DurationMS != 100000 || lengthAsc[1].track.DurationMS != 150000 || lengthAsc[2].track.DurationMS != 200000 ||
		lengthAsc[3].track.DurationMS != 250000 || lengthAsc[4].track.DurationMS != 300000 {
		t.Fatalf("length asc: %+v", lengthAsc)
	}

	// 2. Integration test via /v1/playlists/{uuid}/tracks
	uiDir := t.TempDir()
	mockP := sortMockProvider{
		tracks: []providers.Track{
			{ID: "t1", Title: "Track One", Artist: "Artist B", BPM: 130, Key: "8B", DurationMS: 300000},
			{ID: "t2", Title: "Track Two", Artist: "Artist A", BPM: 120, Key: "1A", DurationMS: 200000},
			{ID: "t3", Title: "Track Three", Artist: "Artist C", BPM: 0, Key: "", DurationMS: 100000},
		},
	}
	ui := New(Config{
		AccessToken: "test-code",
		UIDir:       uiDir,
		StateDir:    t.TempDir(),
	}, nil)
	srv := httptest.NewServer(ui)
	defer srv.Close()

	// Seed session & playlist
	sessionID := "mock-session"
	ui.sessions[sessionID] = &Session{
		ID:       sessionID,
		Provider: "netease",
		Ready:    true,
		p:        mockP,
		tracks:   map[string]providers.Track{},
		expires:  time.Now().Add(time.Hour),
	}
	playlistUUID := "11111111-2222-3333-4444-555555555555"
	ui.tidal.lists[playlistUUID] = playlistRef{
		session:  sessionID,
		provider: "netease",
		list:     providers.Playlist{ID: "sort-list", Title: "Sort Playlist"},
	}

	type trackItem struct {
		Item struct {
			Title string `json:"title"`
			BPM   int    `json:"bpm"`
			Key   string `json:"key"`
		} `json:"item"`
	}

	getTitles := func(path string) []string {
		var list tidalList
		tidalGet(t, srv.URL, path, 200, &list)
		var titles []string
		for _, raw := range list.Items {
			var it trackItem
			json.Unmarshal(raw, &it)
			titles = append(titles, it.Item.Title)
		}
		return titles
	}

	// Query params: sort=bpm&order=asc
	titles := getTitles("/v1/playlists/" + playlistUUID + "/tracks?sort=bpm&order=asc")
	if len(titles) != 3 || titles[0] != "Track Two" || titles[1] != "Track One" || titles[2] != "Track Three" {
		t.Fatalf("HTTP sort by bpm asc failed: %v", titles)
	}

	// Query params: sort=bpm&order=desc
	titles = getTitles("/v1/playlists/" + playlistUUID + "/tracks?sort=bpm&order=desc")
	if len(titles) != 3 || titles[0] != "Track One" || titles[1] != "Track Two" || titles[2] != "Track Three" {
		t.Fatalf("HTTP sort by bpm desc failed: %v", titles)
	}

	// Query params: sort=artist&order=asc
	titles = getTitles("/v1/playlists/" + playlistUUID + "/tracks?sort=artist&order=asc")
	if len(titles) != 3 || titles[0] != "Track Two" || titles[1] != "Track One" || titles[2] != "Track Three" {
		t.Fatalf("HTTP sort by artist asc failed: %v", titles)
	}

	// Setting via loadUI(): StreamSortRole="bpm", StreamSortOrder="desc"
	ui.uiMu.Lock()
	v := ui.loadUI()
	v.StreamSortRole = "bpm"
	v.StreamSortOrder = "desc"
	_ = ui.saveUI(v)
	ui.uiMu.Unlock()

	// Without query params, should use configured UI sort
	titles = getTitles("/v1/playlists/" + playlistUUID + "/tracks")
	if len(titles) != 3 || titles[0] != "Track One" || titles[1] != "Track Two" || titles[2] != "Track Three" {
		t.Fatalf("Configured sort by bpm desc failed: %v", titles)
	}
}

func TestEnrichRatingsFromSTMAndMDB(t *testing.T) {
	dataDir := t.TempDir()
	dbDir := filepath.Join(dataDir, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Create stm.db with a rated streaming track
	stmPath := filepath.Join(dbDir, "stm.db")
	stmDB, err := sql.Open("sqlite", stmPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stmDB.Close()
	_, err = stmDB.Exec(`CREATE TABLE Track (id INTEGER PRIMARY KEY, originTrackId INTEGER, uri TEXT, title TEXT, artist TEXT, rating INTEGER)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = stmDB.Exec(`INSERT INTO Track (originTrackId, uri, title, artist, rating) VALUES (101, 'streaming://TIDAL/Track/101', 'Stream Song', 'Stream Artist', 5)`)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Create m.db with a rated local track
	mPath := filepath.Join(dbDir, "m.db")
	mDB, err := sql.Open("sqlite", mPath)
	if err != nil {
		t.Fatal(err)
	}
	defer mDB.Close()
	_, err = mDB.Exec(`CREATE TABLE Track (id INTEGER PRIMARY KEY, title TEXT, artist TEXT, rating INTEGER)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = mDB.Exec(`INSERT INTO Track (title, artist, rating) VALUES ('Local Title', 'Local Artist', 4)`)
	if err != nil {
		t.Fatal(err)
	}

	oldShadow := shadowDataRoot
	shadowDataRoot = dataDir
	defer func() { shadowDataRoot = oldShadow }()

	g := &tidalGateway{s: New(Config{}, nil)}
	tracks := []providers.Track{
		{ID: "101", Title: "Different Title", Artist: "Different Artist"},
		{ID: "999", Title: "Local Title", Artist: "Local Artist"},
		{ID: "777", Title: "Unrated", Artist: "Unrated"},
	}

	g.enrichRatingsFromDB(context.Background(), tracks)
	if tracks[0].Rating != 5 {
		t.Fatalf("expected track 101 to have rating 5 from stm.db, got %d", tracks[0].Rating)
	}
	if tracks[1].Rating != 4 {
		t.Fatalf("expected track 999 to have rating 4 from m.db by title/artist, got %d", tracks[1].Rating)
	}
	if tracks[2].Rating != 0 {
		t.Fatalf("expected track 777 to have rating 0, got %d", tracks[2].Rating)
	}
}

// #150: with lossy off, the manifest must still name the file the stream will serve.
func TestSoundCloudPlaybackInfoCodecMatchesStreamWhenLosslessOnly(t *testing.T) {
	var cdn *httptest.Server
	cdn = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/me": // the Go+ check
			w.WriteHeader(http.StatusNotFound)
		case "/tracks/5":
			w.Write([]byte(`{"id":5,"access":"playable"}`))
		case "/tracks/5/streams":
			w.Write([]byte(`{"http_mp3_128_url":"` + cdn.URL + `/stream"}`))
		case "/stream":
			http.Redirect(w, r, cdn.URL+"/cdn/stream.mp3", http.StatusFound)
		case "/cdn/stream.mp3":
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(testMP3(200)))
		default:
			t.Errorf("unexpected %s", r.URL)
		}
	}))
	defer cdn.Close()
	dir := t.TempDir()
	jobs := NewJobs(Pipeline{Catalog: fixtureCatalog{}, Deemix: &deemixclient.Client{DownloadDir: dir, AllowLossy: false}})
	defer jobs.Close()
	sc := &providers.SoundCloud{BaseURL: cdn.URL, ClientID: "cid", Secret: "shh", Token: "t"}
	ui := New(Config{AccessToken: "c", UIDir: t.TempDir(), StateDir: t.TempDir()}, jobs)
	jobs.mu.Lock()
	jobs.soundcloud = func() *providers.SoundCloud { return sc } // New wires its own
	jobs.mu.Unlock()
	srv := httptest.NewServer(ui)
	defer srv.Close()

	// A Spotify track whose Ogg is already on disk (Jobs.Fetch is covered elsewhere).
	ogg := filepath.Join(dir, "spotify-9.ogg")
	os.WriteFile(ogg, []byte("OggS"), 0o644)
	spotify := providers.Track{ID: "9", Provider: "spotify"}
	jobs.files[trackKey(spotify)] = fetched{dl: &deemixclient.Download{Path: ogg}}
	ui.tidal.mu.Lock()
	ui.tidal.tracks[1] = trackRef{track: providers.Track{ID: "5", Provider: "soundcloud"}}
	ui.tidal.tracks[2] = trackRef{track: spotify}
	ui.tidal.mu.Unlock()

	for id, want := range map[string][2]string{"1": {"audio/mpeg", ".mp3"}, "2": {"audio/ogg", ".mp3"}} {
		var info struct {
			Manifest string `json:"manifest"`
		}
		tidalGet(t, srv.URL, "/v1/tracks/"+id+"/playbackinfopostpaywall", 200, &info)
		raw, _ := base64.StdEncoding.DecodeString(info.Manifest)
		var m struct {
			MimeType string   `json:"mimeType"`
			URLs     []string `json:"urls"`
		}
		json.Unmarshal(raw, &m)
		if m.MimeType != want[0] || len(m.URLs) != 1 || !strings.HasSuffix(m.URLs[0], want[1]) {
			t.Fatalf("track %s: %s", id, raw)
		}
		resp, err := http.Get(m.URLs[0])
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != want[0] {
			t.Fatalf("track %s stream: %d %q", id, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
	}
}

// Review of #158: a streaming track's own rating beats a local file of the same
// name, and the full scan of both libraries is reused for ratingCacheTTL.
func TestRatingsStreamingWinsAndAreCached(t *testing.T) {
	dataDir := t.TempDir()
	dbDir := filepath.Join(dataDir, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mk := func(name, schema, insert string) *sql.DB {
		db, err := sql.Open("sqlite", filepath.Join(dbDir, name))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		if _, err := db.Exec(schema); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(insert); err != nil {
			t.Fatal(err)
		}
		return db
	}
	stm := mk("stm.db", `CREATE TABLE Track (id INTEGER PRIMARY KEY, originTrackId INTEGER, uri TEXT, title TEXT, artist TEXT, rating INTEGER)`,
		`INSERT INTO Track (originTrackId, uri, title, artist, rating) VALUES (5, 'streaming://TIDAL/Track/5', 'Same', 'Same', 5)`)
	mk("m.db", `CREATE TABLE Track (id INTEGER PRIMARY KEY, title TEXT, artist TEXT, rating INTEGER)`,
		`INSERT INTO Track (title, artist, rating) VALUES ('Same', 'Same', 2)`)

	oldRoot, oldTTL := shadowDataRoot, ratingCacheTTL
	shadowDataRoot, ratingCacheTTL = dataDir, time.Hour
	t.Cleanup(func() { shadowDataRoot, ratingCacheTTL = oldRoot, oldTTL })
	g := &tidalGateway{s: New(Config{}, nil)}
	rate := func() int {
		tr := []providers.Track{{ID: "x", Title: "Same", Artist: "Same"}}
		g.enrichRatingsFromDB(context.Background(), tr)
		return tr[0].Rating
	}
	if got := rate(); got != 5 {
		t.Fatalf("the streaming track's rating must win over the local file's 2, got %d", got)
	}
	if _, err := stm.Exec(`UPDATE Track SET rating = 1`); err != nil {
		t.Fatal(err)
	}
	if got := rate(); got != 5 {
		t.Fatalf("within the TTL the cached ratings are reused, got %d", got)
	}
	ratingCacheTTL = 0
	if got := rate(); got != 1 {
		t.Fatalf("after the TTL the libraries are read again, got %d", got)
	}
}

// stream-sync never writes Engine's live stm.db (LEFT, 2026-11-18: after its cover UPDATEs
// the deck's stm.db failed integrity_check and one track's analysis lay inside another's).
// The cover is staged; the UI hook sets it on Engine's own connection, on an empty row only.
func TestAlbumArtIsStagedNotWrittenIntoEnginesDatabase(t *testing.T) {
	oldDir := rbxAnalysisDir
	rbxAnalysisDir = t.TempDir()
	defer func() { rbxAnalysisDir = oldDir }()
	data := t.TempDir()
	old := shadowDataRoot
	shadowDataRoot = data
	defer func() { shadowDataRoot = old }()
	lib := filepath.Join(data, "AppDataUser/AIR Music Technology/Engine/Engine Library")
	if err := os.MkdirAll(filepath.Join(lib, "Database2"), 0o755); err != nil {
		t.Fatal(err)
	}
	stm := filepath.Join(lib, "Database2", "stm.db")
	db, err := sql.Open("sqlite", stm)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE AlbumArt (id INTEGER PRIMARY KEY, hash TEXT, albumArt BLOB)`,
		`CREATE TABLE Track (id INTEGER PRIMARY KEY, uri TEXT, albumArtId INTEGER)`,
		`INSERT INTO AlbumArt VALUES (1, 'image://streaming/', NULL), (2, 'keep', x'01')`,
		`INSERT INTO Track VALUES (1, 'streaming://TIDAL/Track/7', 1), (2, 'streaming://TIDAL/Track/8', 2)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	g := newTidalGateway(New(Config{AccessToken: "c", UIDir: t.TempDir(), StateDir: t.TempDir()}, nil))
	jpg := []byte{0xff, 0xd8, 0xff, 0xe0, 1, 2, 3}
	g.artCache["https://img.example/c.jpg"] = jpg
	tr := providers.Track{CoverURL: "https://img.example/c.jpg"}
	before, err := os.ReadFile(stm)
	if err != nil {
		t.Fatal(err)
	}
	if !g.stageAlbumArt(context.Background(), 7, tr) {
		t.Fatal("stageAlbumArt(7) returned false, want true")
	}
	if !g.stageAlbumArt(context.Background(), 8, tr) {
		t.Fatal("stageAlbumArt(8) returned false, want true")
	}
	// Idempotent repeat still returns true and keeps .cover-loading fresh.
	coverMark := filepath.Join(rbxAnalysisDir, ".cover-loading")
	past := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(coverMark, past, past); err != nil {
		t.Fatalf(".cover-loading missing after stageAlbumArt: %v", err)
	}
	if !g.stageAlbumArt(context.Background(), 7, tr) {
		t.Fatal("repeat stageAlbumArt(7) returned false, want true")
	}
	if st, err := os.Stat(coverMark); err != nil || !st.ModTime().After(past) {
		t.Fatalf(".cover-loading not touched on repeat stage: err=%v mtime=%v", err, st)
	}
	sum := sha1.Sum(jpg)
	if after, err := os.ReadFile(stm); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("stm.db was written: %v", err)
	}
	if _, err := os.Stat(stm + "-journal"); err == nil {
		t.Fatal("stm.db was opened for writing: a journal was left")
	}
	var hash string
	var art []byte
	if err := db.QueryRow(`SELECT hash, albumArt FROM AlbumArt WHERE id = 1`).Scan(&hash, &art); err != nil || hash != "image://streaming/" || art != nil {
		t.Fatalf("row 1: %q %x %v", hash, art, err)
	}
	var kept string
	if err := db.QueryRow(`SELECT hash FROM AlbumArt WHERE id = 2`).Scan(&kept); err != nil || kept != "keep" {
		t.Fatalf("row 2 was rewritten: %q %v", kept, err)
	}
	// Both tracks' covers are staged: "RBXC1", the JPEG's SHA-1, the JPEG. Which row is
	// still empty is for the hook to see, on Engine's connection.
	want := append(append([]byte("RBXC1"), sum[:]...), jpg...)
	for _, id := range []string{"7", "8"} {
		if staged, err := os.ReadFile(filepath.Join(rbxAnalysisDir, id+".cover")); err != nil || !bytes.Equal(staged, want) {
			t.Fatalf("track %s: staged cover %x %v", id, staged, err)
		}
	}
	if _, err := os.Stat(filepath.Join(lib, "Artwork", base64.RawURLEncoding.EncodeToString(sum[:])+".jpg")); err != nil {
		t.Fatal(err)
	}
	// A JPEG large enough to exceed the hook's single-statement budget is rejected before
	// a sidecar is created, so it cannot be retried forever on every bind.
	big := append([]byte{0xff, 0xd8, 0xff}, make([]byte, maxStagedArtBytes)...)
	g.artCache["https://img.example/large.jpg"] = big
	if g.stageAlbumArt(context.Background(), 9, providers.Track{CoverURL: "https://img.example/large.jpg"}) {
		t.Fatal("oversized stageAlbumArt(9) returned true, want false")
	}
	if _, err := os.Stat(filepath.Join(rbxAnalysisDir, "9.cover")); !os.IsNotExist(err) {
		t.Fatalf("oversized sidecar: %v", err)
	}
}

func TestHTTPSCover(t *testing.T) {
	tr := providers.Track{CoverURL: "http://p1.music.126.net/a.jpg", ThumbURL: "https://x/y.jpg"}
	httpsCover(&tr)
	if tr.CoverURL != "https://p1.music.126.net/a.jpg" || tr.ThumbURL != "https://x/y.jpg" {
		t.Fatalf("%+v", tr)
	}
}

// #224: exercise the real Engine HTTP boundary; the upstream is deliberately
// local so a placeholder credential reaching it is observable without a login.
func TestTidalSyntheticCredentialsNeverReachUpstream(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		for _, tok := range []string{"enginex", migration.Token, migration.RefreshToken, "enginex-token", "enginex-refresh", ""} {
			t.Run(strconv.FormatBool(disabled)+"/"+tok, func(t *testing.T) {
				var calls atomic.Int32
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(418) }))
				defer up.Close()
				s := New(Config{AccessToken: "code", UIDir: t.TempDir(), StateDir: t.TempDir(), TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil)
				srv := httptest.NewServer(s)
				defer srv.Close()
				uiPost(t, srv.URL, "scope=tidal")
				if disabled {
					uiPost(t, srv.URL, "sources=spotify,netease")
				}
				for _, endpoint := range []string{"/au//oauth2/token", "/v1//sessions"} {
					r := httptest.NewRequest("POST", endpoint, strings.NewReader("grant_type=refresh_token&refresh_token="+tok))
					r.RemoteAddr = "127.0.0.1:1234"
					r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					if strings.HasPrefix(endpoint, "/v1/") {
						r.Method = "GET"
						r.Header.Set("Authorization", "Bearer "+tok)
					}
					w := httptest.NewRecorder()
					s.ServeHTTP(w, r)
					want := 401
					if disabled {
						want = 200
					}
					if w.Code != want {
						t.Errorf("%s: status %d, want %d", endpoint, w.Code, want)
					}
				}
				if calls.Load() != 0 {
					t.Errorf("sent synthetic credential upstream %d times", calls.Load())
				}
			})
		}
	}
}

func TestTidalRealLoginSurvivesScopeSwitch(t *testing.T) {
	var refreshes atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/oauth2/device_authorization":
			io.WriteString(w, `{"deviceCode":"real-device"}`)
		case "/v1/oauth2/token":
			r.ParseForm()
			if r.Form.Get("grant_type") == "refresh_token" {
				if r.Form.Get("refresh_token") != "test-real-refresh" {
					t.Error("upstream did not receive saved real refresh token")
				}
				refreshes.Add(1)
				io.WriteString(w, `{"access_token":"rotated-access","refresh_token":"rotated-refresh"}`)
				return
			}
			io.WriteString(w, `{"access_token":"test-real-access","refresh_token":"test-real-refresh","expires_in":3600,"user":{"userId":42,"countryCode":"DE"}}`)
		case "/v1/sessions":
			if r.Header.Get("Authorization") != "Bearer rotated-access" {
				t.Error("upstream did not receive saved access token")
			}
			io.WriteString(w, `{"userId":42,"countryCode":"DE"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	dir := t.TempDir()
	s := New(Config{AccessToken: "code", UIDir: t.TempDir(), StateDir: dir, TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil)
	s.mu.Lock()
	s.sessions["owner-spotify"] = &Session{ID: "owner-spotify", Provider: "spotify", Ready: true, p: &providers.Spotify{Token: providers.Token{AccessToken: "tok"}}, expires: time.Now().Add(time.Hour)}
	s.mu.Unlock()
	srv := httptest.NewServer(s)
	defer srv.Close()
	post := func(endpoint, form string) []byte {
		t.Helper()
		resp, err := http.Post(srv.URL+endpoint, "application/x-www-form-urlencoded", strings.NewReader(form))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: HTTP %d", endpoint, resp.StatusCode)
		}
		return b
	}
	status := func(want bool) {
		t.Helper()
		var v map[string]any
		tidalGet(t, srv.URL, "/v1/enginex/ui", 200, &v)
		if v["tidalLoggedIn"] != want {
			t.Errorf("tidalLoggedIn = %v, want %v", v["tidalLoggedIn"], want)
		}
	}
	uiPost(t, srv.URL, "scope=tidal")
	status(false)
	post("/au//oauth2/device_authorization", "client_id=test")
	post("/au//oauth2/token", "grant_type=urn:ietf:params:oauth:grant-type:device_code&device_code=real-device")
	status(true)
	p := filepath.Join(dir, "tidal-auth.json")
	st, err := os.Stat(p)
	if err != nil {
		t.Errorf("real auth not persisted: %v", err)
	} else if st.Mode().Perm() != 0600 {
		t.Errorf("auth permissions = %o", st.Mode().Perm())
	}
	uiPost(t, srv.URL, "scope=spotify")
	if b := post("/au//oauth2/token", "grant_type=refresh_token&refresh_token=test-real-refresh"); !bytes.Contains(b, []byte(`"refresh_token":"enginex"`)) {
		t.Error("Spotify needs the local token")
	}
	// Reconstruct the gateway, as after a reboot; real auth must survive on disk.
	srv.Close()
	s.Close()
	s2 := New(s.cfg, nil)
	defer s2.Close()
	srv = httptest.NewServer(s2)
	defer srv.Close()
	uiPost(t, srv.URL, "scope=tidal")
	post("/au//oauth2/token", "grant_type=refresh_token&refresh_token=enginex-refresh")
	if refreshes.Load() != 1 {
		t.Error("saved real refresh token was not used")
	}
	r, _ := http.NewRequest("GET", srv.URL+"/v1/sessions", nil)
	r.Header.Set("Authorization", "Bearer enginex")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("saved bearer status=%d", resp.StatusCode)
	}
	status(true)
}

func TestTidalCaptureBeforeSyntheticReplyAndInvalidGrant(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		io.WriteString(w, `{"error":"invalid_grant"}`)
	}))
	defer up.Close()
	dir := t.TempDir()
	s := New(Config{AccessToken: "code", UIDir: t.TempDir(), StateDir: dir, TidalAuthURL: up.URL}, nil)
	srv := httptest.NewServer(s)
	defer srv.Close()
	uiPost(t, srv.URL, "scope=spotify")
	resp, err := http.Post(srv.URL+"/au//oauth2/token", "application/x-www-form-urlencoded", strings.NewReader("grant_type=refresh_token&refresh_token=test-migrated-refresh"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var v map[string]any
	tidalGet(t, srv.URL, "/v1/enginex/ui", 200, &v)
	if v["tidalLoggedIn"] != true {
		t.Error("real Engine refresh token lost during scope switch")
	}
	uiPost(t, srv.URL, "scope=tidal")
	resp, err = http.Post(srv.URL+"/au//oauth2/token", "application/x-www-form-urlencoded", strings.NewReader("grant_type=refresh_token&refresh_token=enginex"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("invalid grant response=%d, want 401", resp.StatusCode)
	}
	tidalGet(t, srv.URL, "/v1/enginex/ui", 200, &v)
	if v["tidalLoggedIn"] != false {
		t.Error("invalid real auth not cleared")
	}
	if _, err := os.Stat(filepath.Join(dir, "tidal-auth.json")); !os.IsNotExist(err) {
		t.Error("invalid real auth remains on disk")
	}
}

func TestTidalExpiredBearerRefreshesOnce(t *testing.T) {
	var apiCalls, refreshes atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/oauth2/token" {
			r.ParseForm()
			if r.Form.Get("refresh_token") != "fixture-refresh" || r.Form.Get("client_id") != "fixture-client" {
				t.Error("refresh lost real credentials or client ID")
			}
			refreshes.Add(1)
			io.WriteString(w, `{"access_token":"fixture-new-access","refresh_token":"fixture-new-refresh"}`)
			return
		}
		apiCalls.Add(1)
		if r.Header.Get("Authorization") == "Bearer fixture-old-access" {
			w.WriteHeader(401)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fixture-new-access" {
			t.Error("API received unexpected credential")
		}
		io.WriteString(w, `{"userId":42}`)
	}))
	defer up.Close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "tidal-auth.json"), []byte(`{"accessToken":"fixture-old-access","refreshToken":"fixture-refresh","clientId":"fixture-client"}`), 0600)
	s := New(Config{AccessToken: "code", UIDir: t.TempDir(), StateDir: dir, TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil)
	srv := httptest.NewServer(s)
	defer srv.Close()
	uiPost(t, srv.URL, "scope=tidal")
	r, _ := http.NewRequest("GET", srv.URL+"/v1/sessions", nil)
	r.Header.Set("Authorization", "Bearer enginex-token")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || apiCalls.Load() != 2 || refreshes.Load() != 1 {
		t.Errorf("retry status=%d API=%d refresh=%d", resp.StatusCode, apiCalls.Load(), refreshes.Load())
	}
}

func TestTidalBearerCapturedOutsideTidalScope(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{AccessToken: "code", UIDir: t.TempDir(), StateDir: dir}
	srv := httptest.NewServer(New(cfg, nil))
	defer srv.Close()
	uiPost(t, srv.URL, "scope=spotify")
	r, _ := http.NewRequest("GET", srv.URL+"/v1/sessions", nil)
	r.Header.Set("Authorization", "Bearer fixture-engine-access")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var v map[string]any
	tidalGet(t, srv.URL, "/v1/enginex/ui", 200, &v)
	if v["tidalLoggedIn"] != true {
		t.Error("Engine's real bearer was lost outside TIDAL scope")
	}
}

func TestTidalRefreshOnlyStoreWithSyntheticBearer(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 1 {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		}
		r.ParseForm()
		if r.Form.Get("refresh_token") != "fixture-refresh-only" {
			t.Error("real refresh token not restored")
		}
		if strings.Contains(r.Header.Get("Authorization"), "enginex") {
			t.Error("synthetic bearer reached token endpoint")
		}
		io.WriteString(w, `{"access_token":"fixture-real-access","refresh_token":"fixture-rotated-refresh"}`)
	}))
	defer up.Close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "tidal-auth.json"), []byte(`{"refreshToken":"fixture-refresh-only"}`), 0600)
	srv := httptest.NewServer(New(Config{AccessToken: "code", UIDir: t.TempDir(), StateDir: dir, TidalAuthURL: up.URL}, nil))
	defer srv.Close()
	uiPost(t, srv.URL, "scope=tidal")
	r, _ := http.NewRequest("POST", srv.URL+"/au//oauth2/token", strings.NewReader("grant_type=refresh_token&refresh_token=enginex-refresh"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Authorization", "Bearer enginex-token")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || calls.Load() != 1 {
		t.Errorf("refresh must happen once: HTTP %d, calls=%d", resp.StatusCode, calls.Load())
	}
}

// Engine stores each provider's credential JSON as a string in its account map.
func TestTidalSeedsRealAuthFromStreamingAccountsOnUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name, account       string
		loggedIn, synthetic bool
	}{
		{"real", `{"provider":"TIDAL","providerType":"TIDAL","accessToken":"upgrade-access","refreshToken":"upgrade-refresh","userId":42,"countryCode":"DE"}`, true, false},
		{"opaque", `encrypted-sso-session`, false, false},
		{"synthetic", `{"provider":"TIDAL","accessToken":"enginex","refreshToken":"enginex"}`, false, true},
		{"mixed", `{"provider":"TIDAL","accessToken":"enginex","sso":"opaque-real-session"}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			accounts := filepath.Join(t.TempDir(), "StreamingAccounts.json")
			data, _ := json.Marshal(map[string]string{"TIDAL": tc.account})
			if err := os.WriteFile(accounts, data, 0600); err != nil {
				t.Fatal(err)
			}
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer upgrade-access" {
					t.Error("seeded real bearer not used")
				}
				io.WriteString(w, `{"userId":42}`)
			}))
			defer up.Close()
			cfg := Config{AccessToken: "code", UIDir: t.TempDir(), StateDir: dir, TidalAPIURL: up.URL, StreamingAccountsPath: accounts}
			srv := httptest.NewServer(New(cfg, nil))
			defer srv.Close()
			var status map[string]any
			tidalGet(t, srv.URL, "/v1/enginex/ui", 200, &status)
			if status["tidalLoggedIn"] != tc.loggedIn || status["tidalSynthetic"] != tc.synthetic {
				t.Errorf("login=%v synthetic=%v; want %v/%v", status["tidalLoggedIn"], status["tidalSynthetic"], tc.loggedIn, tc.synthetic)
			}
			if tc.loggedIn {
				p := filepath.Join(dir, "tidal-auth.json")
				st, err := os.Stat(p)
				if err != nil {
					t.Fatal("real auth was not seeded")
				}
				if st.Mode().Perm() != 0600 {
					t.Errorf("seed permissions %o", st.Mode().Perm())
				}
				var saved tidalAuth
				b, _ := os.ReadFile(p)
				if json.Unmarshal(b, &saved) != nil || saved.AccessToken != "upgrade-access" || saved.RefreshToken != "upgrade-refresh" {
					t.Error("real auth not preserved")
				}
				uiPost(t, srv.URL, "scope=tidal")
				tidalGet(t, srv.URL, "/v1/sessions", 200, nil)
			}
			if after, err := os.ReadFile(accounts); err != nil || !bytes.Equal(data, after) {
				t.Error("Engine account file was modified")
			}
		})
	}
}

func TestTidalConcurrent401RefreshesOnce(t *testing.T) {
	var refreshes, expired atomic.Int32
	allExpired := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/oauth2/token" {
			r.ParseForm()
			n := refreshes.Add(1)
			time.Sleep(30 * time.Millisecond)
			if n != 1 || r.Form.Get("refresh_token") != "old-refresh" {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":"invalid_grant"}`)
				return
			}
			io.WriteString(w, `{"access_token":"new-access","refresh_token":"new-refresh"}`)
			return
		}
		if r.Header.Get("Authorization") == "Bearer old-access" {
			if expired.Add(1) == 8 {
				close(allExpired)
			}
			select {
			case <-allExpired:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(401)
			return
		}
		if r.Header.Get("Authorization") != "Bearer new-access" {
			t.Error("unexpected retry bearer")
		}
		io.WriteString(w, `{"userId":42}`)
	}))
	defer up.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tidal-auth.json"), []byte(`{"accessToken":"old-access","refreshToken":"old-refresh"}`), 0600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(Config{AccessToken: "code", UIDir: t.TempDir(), StateDir: dir, TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil))
	defer srv.Close()
	uiPost(t, srv.URL, "scope=tidal")
	results := make(chan int, 8)
	for i := 0; i < 8; i++ {
		go func() {
			client := &http.Client{Timeout: 5 * time.Second}
			r, _ := http.NewRequest("GET", srv.URL+"/v1/sessions", nil)
			r.Header.Set("Authorization", "Bearer enginex-token")
			resp, err := client.Do(r)
			if err != nil {
				results <- 0
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			results <- resp.StatusCode
		}()
	}
	for i := 0; i < 8; i++ {
		if code := <-results; code != 200 {
			t.Errorf("concurrent request HTTP %d", code)
		}
	}
	if refreshes.Load() != 1 {
		t.Errorf("refresh calls=%d, want 1", refreshes.Load())
	}
	var saved tidalAuth
	b, _ := os.ReadFile(filepath.Join(dir, "tidal-auth.json"))
	if json.Unmarshal(b, &saved) != nil || saved.RefreshToken != "new-refresh" {
		t.Error("rotated refresh token lost")
	}
}

func TestTidalCapturesMissingRefreshWithoutReplacingStoredAccess(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tidal-auth.json"), []byte(`{"accessToken":"stored-real-access"}`), 0600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(Config{AccessToken: "code", UIDir: t.TempDir(), StateDir: dir}, nil))
	defer srv.Close()
	uiPost(t, srv.URL, "scope=spotify")
	r, _ := http.NewRequest("POST", srv.URL+"/au//oauth2/token", strings.NewReader("grant_type=refresh_token&refresh_token=engine-real-refresh"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Authorization", "Bearer old-engine-access")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var saved tidalAuth
	b, _ := os.ReadFile(filepath.Join(dir, "tidal-auth.json"))
	if json.Unmarshal(b, &saved) != nil || saved.AccessToken != "stored-real-access" || saved.RefreshToken != "engine-real-refresh" {
		t.Error("missing real refresh was not captured, or stored bearer was replaced")
	}
}

func TestStageAlbumArtSyncFirstLoad(t *testing.T) {
	oldDir := rbxAnalysisDir
	rbxAnalysisDir = t.TempDir()
	t.Cleanup(func() { rbxAnalysisDir = oldDir })

	data := t.TempDir()
	oldShadow := shadowDataRoot
	shadowDataRoot = data
	t.Cleanup(func() { shadowDataRoot = oldShadow })

	lib := filepath.Join(data, "AppDataUser/AIR Music Technology/Engine/Engine Library")
	if err := os.MkdirAll(filepath.Join(lib, "Database2"), 0o755); err != nil {
		t.Fatal(err)
	}
	stmDB, err := sql.Open("sqlite", filepath.Join(lib, "Database2", "stm.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stmDB.Exec(`CREATE TABLE Track (id INTEGER PRIMARY KEY, uri TEXT, albumArtId INTEGER)`); err != nil {
		t.Fatal(err)
	}
	stmDB.Close()

	s := New(Config{AccessToken: "code", UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	g := s.tidal

	jpg := []byte{0xff, 0xd8, 0xff, 0xe0, 0x11, 0x22, 0x33}
	sum := sha1.Sum(jpg)
	wantStaged := append(append([]byte("RBXC1"), sum[:]...), jpg...)
	artFile := filepath.Join(lib, "Artwork", base64.RawURLEncoding.EncodeToString(sum[:])+".jpg")
	coverMark := filepath.Join(rbxAnalysisDir, ".cover-loading")

	// 1. playbackInfo stages cover synchronously before responding (first load).
	g.artCache["https://img.example/first-manifest.jpg"] = jpg
	id1 := g.addTrack(trackRef{
		track: providers.Track{
			ID:       "tr-1",
			Provider: "deezer",
			Title:    "First Manifest",
			Artist:   "DJ One",
			CoverURL: "https://img.example/first-manifest.jpg",
		},
	})
	if id1 <= 0 {
		t.Fatalf("expected positive gateway id1, got %d", id1)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/v1/tracks/"+strconv.FormatInt(id1, 10)+"/playbackinfopostpaywall", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("playbackInfo: %d %s", w.Code, w.Body.String())
	}
	if got, err := os.ReadFile(filepath.Join(rbxAnalysisDir, strconv.FormatInt(id1, 10)+".cover")); err != nil || !bytes.Equal(got, wantStaged) {
		t.Fatalf("playbackInfo did not stage cover before responding: err=%v len=%d", err, len(got))
	}
	if _, err := os.Stat(artFile); err != nil {
		t.Fatalf("Artwork file missing after playbackInfo: %v", err)
	}
	if _, err := os.Stat(coverMark); err != nil {
		t.Fatalf(".cover-loading missing after playbackInfo: %v", err)
	}

	// 2. streamURL also stages cover synchronously before responding.
	g.artCache["https://img.example/first-streamurl.jpg"] = jpg
	id2 := g.addTrack(trackRef{
		track: providers.Track{
			ID:       "tr-2",
			Provider: "spotify",
			Title:    "First StreamURL",
			Artist:   "DJ Two",
			CoverURL: "https://img.example/first-streamurl.jpg",
		},
	})
	if id2 <= 0 {
		t.Fatalf("expected positive gateway id2, got %d", id2)
	}
	w2 := httptest.NewRecorder()
	r2 := httptest.NewRequest("GET", "/v1/tracks/"+strconv.FormatInt(id2, 10)+"/streamurl", nil)
	r2.RemoteAddr = "127.0.0.1:1234"
	s.ServeHTTP(w2, r2)
	if w2.Code != http.StatusOK {
		t.Fatalf("streamURL: %d %s", w2.Code, w2.Body.String())
	}
	if got, err := os.ReadFile(filepath.Join(rbxAnalysisDir, strconv.FormatInt(id2, 10)+".cover")); err != nil || !bytes.Equal(got, wantStaged) {
		t.Fatalf("streamURL did not stage cover before responding: err=%v len=%d", err, len(got))
	}

	// 3. Rekordbox computer cover (ref.file != "" with rekordbox-art://) is NOT fetched synchronously in playbackInfo.
	localAudio := filepath.Join(t.TempDir(), "rbx.mp3")
	if err := os.WriteFile(localAudio, []byte("MP3"), 0o644); err != nil {
		t.Fatal(err)
	}
	idRbx := g.addTrack(trackRef{
		file: localAudio,
		track: providers.Track{
			ID:       "rbx-1",
			Provider: rekordboxScope,
			Title:    "RBX Track",
			CoverURL: rbxCoverScheme + "192.0.2.5/42",
		},
	})
	if idRbx <= 0 {
		t.Fatalf("expected positive gateway idRbx, got %d", idRbx)
	}
	if g.shouldStageAlbumArtSync(trackRef{file: localAudio, track: providers.Track{CoverURL: rbxCoverScheme + "192.0.2.5/42"}}) {
		t.Fatal("shouldStageAlbumArtSync must be false for rekordbox-art:// covers")
	}
	if _, err := os.Stat(filepath.Join(rbxAnalysisDir, strconv.FormatInt(idRbx, 10)+".cover")); !os.IsNotExist(err) {
		t.Fatalf("unexpected rbx cover sidecar: %v", err)
	}

	// 4. Cold timeout in stageAlbumArtSync returns false within budget and falls back to stageAlbumArtLater.
	var calls atomic.Int32
	slowArt := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			select {
			case <-time.After(400 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(jpg)
	}))
	defer slowArt.Close()
	oldClient := artClient
	artClient = slowArt.Client()
	t.Cleanup(func() { artClient = oldClient })

	id3 := g.addTrack(trackRef{
		track: providers.Track{
			ID:       "tr-3",
			Provider: "deezer",
			Title:    "Cold Cover",
			CoverURL: slowArt.URL + "/cover.jpg",
		},
	})
	if g.stageAlbumArtSync(context.Background(), id3, providers.Track{CoverURL: slowArt.URL + "/cover.jpg"}, 40*time.Millisecond) {
		t.Fatal("expected cold timeout to return false")
	}
	deadline := time.Now().Add(3 * time.Second)
	cover3 := filepath.Join(rbxAnalysisDir, strconv.FormatInt(id3, 10)+".cover")
	for time.Now().Before(deadline) {
		if got, err := os.ReadFile(cover3); err == nil && bytes.Equal(got, wantStaged) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got, err := os.ReadFile(cover3); err != nil || !bytes.Equal(got, wantStaged) {
		t.Fatalf("stageAlbumArtLater fallback did not stage cover: err=%v len=%d", err, len(got))
	}
}

func TestStageAlbumArtSyncCoalescesRetries(t *testing.T) {
	oldDir := rbxAnalysisDir
	rbxAnalysisDir = t.TempDir()
	defer func() { rbxAnalysisDir = oldDir }()
	data := t.TempDir()
	oldData := shadowDataRoot
	shadowDataRoot = data
	defer func() { shadowDataRoot = oldData }()
	lib := filepath.Join(data, "AppDataUser/AIR Music Technology/Engine/Engine Library")
	if err := os.MkdirAll(filepath.Join(lib, "Database2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lib, "Database2", "stm.db"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	var inFlight, maxInFlight atomic.Int32
	gate := make(chan struct{})
	var gateOnce sync.Once
	closeGate := func() { gateOnce.Do(func() { close(gate) }) }
	failArt := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)
		select {
		case <-gate:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failArt.Close()
	defer closeGate()
	oldClient := artClient
	artClient = failArt.Client()
	t.Cleanup(func() { artClient = oldClient })

	s := New(Config{AccessToken: "c", UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	t.Cleanup(func() { s.Close() })
	g := newTidalGateway(s)
	tr := providers.Track{CoverURL: failArt.URL + "/slow.jpg"}

	// Call stageAlbumArtLater repeatedly for the same track ID (simulating
	// repeated cold playbackInfo + streamURL fallbacks).
	for i := 0; i < 8; i++ {
		g.stageAlbumArtLater(42, tr)
	}
	time.Sleep(80 * time.Millisecond)
	g.coverRetryMu.Lock()
	active := len(g.coverRetrying)
	g.coverRetryMu.Unlock()
	if active != 1 {
		t.Fatalf("expected 1 coalesced retry entry for id 42, got %d", active)
	}
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("expected max 1 in-flight retry request for id 42, got %d", got)
	}
	s.Close()
	closeGate()
}
