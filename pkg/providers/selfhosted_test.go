package providers

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestSelfHostedSubsonic(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		// Verify standard Subsonic params
		if q.Get("v") != "1.16.1" || q.Get("c") != "EngineX" || q.Get("f") != "json" {
			http.Error(w, "bad subsonic params", http.StatusBadRequest)
			return
		}
		if q.Get("u") != "testuser" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		salt := q.Get("s")
		token := q.Get("t")
		expectedHash := md5.Sum([]byte("testpass" + salt))
		if hex.EncodeToString(expectedHash[:]) != token {
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rest/getPlaylists.view":
			fmt.Fprint(w, `{
				"subsonic-response": {
					"status": "ok",
					"version": "1.16.1",
					"playlists": {
						"playlist": [
							{"id": "pl1", "name": "House Beats", "songCount": 12},
							{"id": "pl2", "name": "Chill Lounge", "songCount": 8}
						]
					}
				}
			}`)
		case "/rest/getPlaylist.view":
			if q.Get("id") != "pl1" {
				http.Error(w, "playlist not found", http.StatusNotFound)
				return
			}
			fmt.Fprint(w, `{
				"subsonic-response": {
					"status": "ok",
					"version": "1.16.1",
					"playlist": {
						"id": "pl1",
						"name": "House Beats",
						"songCount": 1,
						"entry": [
							{
								"id": "s1",
								"title": "Deep Groove",
								"artist": "DJ Sub",
								"album": "Club Session",
								"duration": 240,
								"bpm": 124.0,
								"coverArt": "art1"
							}
						]
					}
				}
			}`)
		case "/rest/search3.view":
			if q.Get("query") != "Deep" {
				http.Error(w, "bad query", http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{
				"subsonic-response": {
					"status": "ok",
					"version": "1.16.1",
					"searchResult3": {
						"song": [
							{
								"id": "s1",
								"title": "Deep Groove",
								"artist": "DJ Sub",
								"album": "Club Session",
								"duration": 240,
								"bpm": 124.0,
								"coverArt": "art1"
							}
						]
					}
				}
			}`)
		case "/rest/download.view":
			// Simulate download failing so it falls back to stream.view
			http.Error(w, "download not supported", http.StatusNotImplemented)
		case "/rest/stream.view":
			if q.Get("id") != "s1" || q.Get("format") != "raw" {
				http.Error(w, "bad stream request", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Header().Set("Content-Disposition", `attachment; filename="deep_groove.mp3"`)
			w.Write([]byte("FAKE-MP3-STREAM-DATA"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	cfg := NASConfig{
		Protocol: "subsonic",
		URL:      ts.URL,
		Username: "testuser",
		Password: "testpass",
		Enabled:  true,
	}
	p := NewSelfHostedProvider(cfg, ts.Client())

	ctx := context.Background()

	// 1. Playlists
	pls, err := p.Playlists(ctx)
	if err != nil {
		t.Fatalf("Playlists failed: %v", err)
	}
	if len(pls) != 2 || pls[0].ID != "pl1" || pls[0].Title != "House Beats" || pls[0].Count != 12 {
		t.Fatalf("unexpected playlists: %+v", pls)
	}

	// 2. PlaylistTracks & Tracks
	tracks, err := p.PlaylistTracks(ctx, "pl1")
	if err != nil {
		t.Fatalf("PlaylistTracks failed: %v", err)
	}
	if len(tracks) != 1 {
		t.Fatalf("expected 1 track, got %d", len(tracks))
	}
	tr := tracks[0]
	if tr.ID != "s1" || tr.Title != "Deep Groove" || tr.Artist != "DJ Sub" || tr.Album != "Club Session" || tr.DurationMS != 240000 || tr.BPM != 124.0 || tr.Provider != "subsonic" {
		t.Fatalf("unexpected track: %+v", tr)
	}
	if !strings.Contains(tr.CoverURL, "/rest/getCoverArt.view?") || !strings.Contains(tr.CoverURL, "id=art1") {
		t.Fatalf("unexpected cover URL: %s", tr.CoverURL)
	}

	// Tracks interface check
	var prov Provider = p
	t2, err := prov.Tracks(ctx, "pl1")
	if err != nil || len(t2) != 1 {
		t.Fatalf("Provider.Tracks failed: %v, len=%d", err, len(t2))
	}

	// 3. Search
	searchResults, err := p.Search(ctx, "Deep")
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(searchResults) != 1 || searchResults[0].ID != "s1" {
		t.Fatalf("unexpected search results: %+v", searchResults)
	}

	// 4. DownloadTrack (with fallback to stream.view)
	tmpDir := t.TempDir()
	outPath, err := p.DownloadTrack(ctx, "s1", tmpDir)
	if err != nil {
		t.Fatalf("DownloadTrack failed: %v", err)
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("failed to read downloaded file: %v", err)
	}
	if string(data) != "FAKE-MP3-STREAM-DATA" {
		t.Fatalf("unexpected file contents: %s", string(data))
	}
}

func TestSelfHostedSubsonicTokenAuth(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("p") != "my-api-token" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"subsonic-response": {
				"status": "ok",
				"version": "1.16.1",
				"playlists": {"playlist": []}
			}
		}`)
	}))
	defer ts.Close()

	cfg := NASConfig{
		Protocol: "subsonic",
		URL:      ts.URL,
		Token:    "my-api-token",
		Enabled:  true,
	}
	p := NewSelfHostedProvider(cfg, ts.Client())
	pls, err := p.Playlists(context.Background())
	if err != nil {
		t.Fatalf("Playlists with token failed: %v", err)
	}
	if len(pls) != 0 {
		t.Fatalf("expected 0 playlists, got %d", len(pls))
	}
}

func TestSelfHostedWebDAV(t *testing.T) {
	authHeaderSeen := ""
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaderSeen = r.Header.Get("Authorization")
		if r.Method == "PROPFIND" {
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(207) // Multi-Status
			switch r.URL.Path {
			case "/", "/music", "/music/":
				fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/music/</D:href>
    <D:propstat>
      <D:prop>
        <D:resourcetype><D:collection/></D:resourcetype>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/music/Electronic/</D:href>
    <D:propstat>
      <D:prop>
        <D:displayname>Electronic Hits</D:displayname>
        <D:resourcetype><D:collection/></D:resourcetype>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/music/root_track.flac</D:href>
    <D:propstat>
      <D:prop>
        <D:displayname>Root Anthem</D:displayname>
        <D:getcontentlength>1048576</D:getcontentlength>
        <D:resourcetype/>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			case "/music/Electronic", "/music/Electronic/":
				fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/music/Electronic/</D:href>
    <D:propstat>
      <D:prop>
        <D:resourcetype><D:collection/></D:resourcetype>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/music/Electronic/synths.mp3</D:href>
    <D:propstat>
      <D:prop>
        <D:displayname>Synths Everywhere</D:displayname>
        <D:getcontentlength>2097152</D:getcontentlength>
        <D:resourcetype/>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			default:
				http.NotFound(w, r)
			}
			return
		}

		if r.Method == http.MethodGet {
			switch r.URL.Path {
			case "/music/root_track.flac":
				w.Write([]byte("FAKE-FLAC-AUDIO"))
			case "/music/Electronic/synths.mp3", "/music/Other/synths.mp3":
				w.Write([]byte("FAKE-MP3-AUDIO"))
			default:
				http.NotFound(w, r)
			}
			return
		}

		http.Error(w, "bad method", http.StatusMethodNotAllowed)
	}))
	defer ts.Close()

	cfg := NASConfig{
		Protocol: "webdav",
		URL:      ts.URL + "/music/",
		Token:    "dav-token-123",
		Enabled:  true,
	}
	p := NewSelfHostedProvider(cfg, ts.Client())
	ctx := context.Background()

	// 1. Playlists: should return root + Electronic Hits
	pls, err := p.Playlists(ctx)
	if err != nil {
		t.Fatalf("WebDAV Playlists failed: %v", err)
	}
	if !strings.HasPrefix(authHeaderSeen, "Bearer dav-token-123") {
		t.Fatalf("expected Bearer token, got %q", authHeaderSeen)
	}
	if len(pls) != 2 {
		t.Fatalf("expected 2 playlists, got %d: %+v", len(pls), pls)
	}
	if pls[0].ID != "root" || pls[0].Count != 1 {
		t.Fatalf("expected root playlist with 1 track, got %+v", pls[0])
	}
	if pls[1].Title != "Electronic Hits" {
		t.Fatalf("expected Electronic Hits, got %+v", pls[1])
	}

	// 2. PlaylistTracks for root
	rootTracks, err := p.PlaylistTracks(ctx, "root")
	if err != nil {
		t.Fatalf("WebDAV PlaylistTracks(root) failed: %v", err)
	}
	if len(rootTracks) != 1 || rootTracks[0].Title != "Root Anthem" || rootTracks[0].Provider != "webdav" {
		t.Fatalf("unexpected root tracks: %+v", rootTracks)
	}

	// 3. PlaylistTracks for subfolder
	subTracks, err := p.PlaylistTracks(ctx, pls[1].ID)
	if err != nil {
		t.Fatalf("WebDAV PlaylistTracks(sub) failed: %v", err)
	}
	if len(subTracks) != 1 || subTracks[0].Title != "Synths Everywhere" || subTracks[0].Provider != "webdav" {
		t.Fatalf("unexpected sub tracks: %+v", subTracks)
	}

	// 4. Search
	sRes, err := p.Search(ctx, "synths")
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(sRes) != 1 || sRes[0].Title != "Synths Everywhere" {
		t.Fatalf("unexpected search results: %+v", sRes)
	}

	// 5. DownloadTrack
	tmpDir := t.TempDir()
	dlPath, err := p.DownloadTrack(ctx, "/music/Electronic/synths.mp3", tmpDir)
	if err != nil {
		t.Fatalf("WebDAV DownloadTrack failed: %v", err)
	}
	name := filepath.Base(dlPath)
	digest, hashErr := hex.DecodeString(strings.TrimSuffix(strings.TrimPrefix(name, "nas-"), ".mp3"))
	if filepath.Dir(dlPath) != filepath.Clean(tmpDir) || strings.ContainsAny(name, `/\`) ||
		!strings.HasPrefix(name, "nas-") || filepath.Ext(name) != ".mp3" || hashErr != nil || len(digest) != 32 {
		t.Fatalf("unexpected flat NAS cache filename: %s", dlPath)
	}
	again, err := p.DownloadTrack(ctx, "/music/Electronic/synths.mp3", tmpDir)
	if err != nil || again != dlPath {
		t.Fatalf("unstable cache name: first=%s again=%s error=%v", dlPath, again, err)
	}
	other, err := p.DownloadTrack(ctx, "/music/Other/synths.mp3", tmpDir)
	if err != nil || other == dlPath || filepath.Dir(other) != filepath.Clean(tmpDir) || filepath.Ext(other) != ".mp3" {
		t.Fatalf("same basename in another folder did not get a distinct flat MP3 name: %s, error=%v", other, err)
	}
	data, _ := os.ReadFile(dlPath)
	if string(data) != "FAKE-MP3-AUDIO" {
		t.Fatalf("unexpected downloaded content: %s", string(data))
	}
}

func TestSelfHostedPlex(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("X-Plex-Token")
		if token == "" {
			token = r.URL.Query().Get("X-Plex-Token")
		}
		if token != "plex-secret-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Accept") != "application/json" {
			http.Error(w, "must accept json", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/playlists":
			if r.URL.Query().Get("playlistType") != "audio" {
				http.Error(w, "bad playlistType", http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{
				"MediaContainer": {
					"size": 1,
					"Metadata": [
						{
							"ratingKey": "pl-plex-1",
							"title": "Summer Vibes",
							"leafCount": 5,
							"playlistType": "audio"
						}
					]
				}
			}`)
		case "/playlists/pl-plex-1/items":
			fmt.Fprint(w, `{
				"MediaContainer": {
					"size": 1,
					"Metadata": [
						{
							"ratingKey": "track-plex-101",
							"title": "Sunset Horizon",
							"grandparentTitle": "Sunset Duo",
							"parentTitle": "Golden Hour",
							"duration": 185000,
							"thumb": "/library/metadata/track-plex-101/thumb/123",
							"Media": [
								{
									"id": 201,
									"Part": [
										{
											"id": 301,
											"key": "/library/parts/301/sunset.flac",
											"file": "/media/sunset.flac"
										}
									]
								}
							]
						}
					]
				}
			}`)
		case "/hubs/search":
			query := r.URL.Query().Get("query")
			if query != "Sunset" {
				http.Error(w, "query mismatch", http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{
				"MediaContainer": {
					"size": 1,
					"Hub": [
						{
							"type": "track",
							"Metadata": [
								{
									"ratingKey": "track-plex-101",
									"title": "Sunset Horizon",
									"grandparentTitle": "Sunset Duo",
									"parentTitle": "Golden Hour",
									"duration": 185000,
									"Media": [
										{
											"id": 201,
											"Part": [
												{
													"id": 301,
													"key": "/library/parts/301/sunset.flac",
													"file": "/media/sunset.flac"
												}
											]
										}
									]
								}
							]
						}
					]
				}
			}`)
		case "/library/parts/301/sunset.flac":
			w.Header().Set("Content-Type", "audio/flac")
			w.Write([]byte("FAKE-PLEX-FLAC-STREAM"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	cfg := NASConfig{
		Protocol: "plex",
		URL:      ts.URL,
		Token:    "plex-secret-token",
		Enabled:  true,
	}
	p := NewSelfHostedProvider(cfg, ts.Client())
	ctx := context.Background()

	// 1. Playlists
	pls, err := p.Playlists(ctx)
	if err != nil {
		t.Fatalf("Plex Playlists failed: %v", err)
	}
	if len(pls) != 1 || pls[0].ID != "pl-plex-1" || pls[0].Title != "Summer Vibes" || pls[0].Count != 5 {
		t.Fatalf("unexpected playlists: %+v", pls)
	}

	// 2. PlaylistTracks
	tracks, err := p.PlaylistTracks(ctx, "pl-plex-1")
	if err != nil {
		t.Fatalf("Plex PlaylistTracks failed: %v", err)
	}
	if len(tracks) != 1 {
		t.Fatalf("expected 1 track, got %d", len(tracks))
	}
	tr := tracks[0]
	if tr.ID != "/library/parts/301/sunset.flac" || tr.Title != "Sunset Horizon" || tr.Artist != "Sunset Duo" || tr.Album != "Golden Hour" || tr.DurationMS != 185000 || tr.Provider != "plex" {
		t.Fatalf("unexpected Plex track: %+v", tr)
	}

	// 3. Search
	sRes, err := p.Search(ctx, "Sunset")
	if err != nil {
		t.Fatalf("Plex Search failed: %v", err)
	}
	if len(sRes) != 1 || sRes[0].Title != "Sunset Horizon" {
		t.Fatalf("unexpected search results: %+v", sRes)
	}

	// 4. DownloadTrack via Part.key
	tmpDir := t.TempDir()
	dlPath, err := p.DownloadTrack(ctx, tr.ID, tmpDir)
	if err != nil {
		t.Fatalf("Plex DownloadTrack failed: %v", err)
	}
	data, _ := os.ReadFile(dlPath)
	if string(data) != "FAKE-PLEX-FLAC-STREAM" {
		t.Fatalf("unexpected downloaded data: %s", string(data))
	}

	// 5. DownloadTrack via ratingKey (resolves through map)
	dlPath2, err := p.DownloadTrack(ctx, "track-plex-101", tmpDir)
	if err != nil {
		t.Fatalf("Plex DownloadTrack via ratingKey failed: %v", err)
	}
	data2, _ := os.ReadFile(dlPath2)
	if string(data2) != "FAKE-PLEX-FLAC-STREAM" {
		t.Fatalf("unexpected downloaded data: %s", string(data2))
	}
}

func TestSelfHostedSubsonicErrorNotSavedAndWebDAVRelativeBase(t *testing.T) {
	ctx := context.Background()

	// 1. Subsonic HTTP 200 JSON/XML errors must not be saved as .mp3 files.
	subSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/download.view":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			fmt.Fprint(w, `{"subsonic-response":{"status":"failed","error":{"code":70,"message":"Data not found"}}}`)
		case "/rest/stream.view":
			w.Header().Set("Content-Type", "text/xml")
			fmt.Fprint(w, `<subsonic-response status="failed"><error code="70" message="Stream not found"/></subsonic-response>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer subSrv.Close()

	sub := NewSelfHostedProvider(NASConfig{
		Protocol: "subsonic",
		URL:      subSrv.URL,
		Username: "dj",
		Password: "pw",
		Enabled:  true,
	}, subSrv.Client())
	destDir := t.TempDir()
	if gotPath, err := sub.DownloadTrack(ctx, "999", destDir); err == nil {
		t.Fatalf("Subsonic DownloadTrack saved error payload to %s without error", gotPath)
	}
	if entries, _ := os.ReadDir(destDir); len(entries) != 0 {
		t.Fatalf("Subsonic DownloadTrack left bogus files: %v", entries)
	}

	// 2. WebDAV base URL without trailing slash must preserve base path on relative IDs.
	var requested []string
	davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = append(requested, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == "PROPFIND" && r.URL.Path == "/music/sub":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			fmt.Fprint(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"><d:response><d:href>/music/sub/song.flac</d:href><d:propstat><d:prop><d:displayname>song.flac</d:displayname></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
		case r.Method == "GET" && r.URL.Path == "/music/sub/song.flac":
			w.Write([]byte("FLAC-DATA"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer davSrv.Close()

	dav := NewSelfHostedProvider(NASConfig{
		Protocol: "webdav",
		URL:      davSrv.URL + "/music", // no trailing slash
		Enabled:  true,
	}, davSrv.Client())
	if _, err := dav.PlaylistTracks(ctx, "sub"); err != nil {
		t.Fatalf("WebDAV PlaylistTracks relative failed: %v (requested=%v)", err, requested)
	}
	if _, err := dav.DownloadTrack(ctx, "sub/song.flac", t.TempDir()); err != nil {
		t.Fatalf("WebDAV DownloadTrack relative failed: %v (requested=%v)", err, requested)
	}
}

func TestSelfHostedErrorsRedactCredentials(t *testing.T) {
	dropSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		panic(http.ErrAbortHandler)
	}))
	defer dropSrv.Close()

	const (
		dummyUser  = "dummy-nas-user"
		dummyPass  = "dummy-nas-pass-999"
		dummyToken = "dummy-nas-token-999"
	)
	forbidden := []string{dummyPass, dummyToken, dummyUser, "t=", "s=", "p=", "X-Plex-Token", "?"}
	assertClean := func(t *testing.T, op string, err error, wantSubstr string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected error from dropped server, got nil", op)
		}
		msg := err.Error()
		for _, bad := range forbidden {
			if strings.Contains(msg, bad) {
				t.Errorf("%s error leaked %q: %s", op, bad, msg)
			}
		}
		if wantSubstr != "" && !strings.Contains(msg, wantSubstr) {
			t.Errorf("%s error missing expected path %q: %s", op, wantSubstr, msg)
		}
	}

	ctx := context.Background()
	t.Run("subsonic-password", func(t *testing.T) {
		p := NewSelfHostedProvider(NASConfig{
			Protocol: "subsonic",
			URL:      dropSrv.URL,
			Username: dummyUser,
			Password: dummyPass,
			Enabled:  true,
		}, dropSrv.Client())
		_, err := p.Playlists(ctx)
		assertClean(t, "Playlists", err, "/rest/getPlaylists.view")
		_, err = p.PlaylistTracks(ctx, "pl-1")
		assertClean(t, "PlaylistTracks", err, "/rest/getPlaylist.view")
		_, err = p.DownloadTrack(ctx, "tr-1", t.TempDir())
		assertClean(t, "DownloadTrack", err, "/rest/stream.view")
	})

	t.Run("subsonic-token", func(t *testing.T) {
		p := NewSelfHostedProvider(NASConfig{
			Protocol: "subsonic",
			URL:      dropSrv.URL,
			Username: dummyUser,
			Token:    dummyToken,
			Enabled:  true,
		}, dropSrv.Client())
		_, err := p.Playlists(ctx)
		assertClean(t, "Playlists", err, "/rest/getPlaylists.view")
		_, err = p.PlaylistTracks(ctx, "pl-1")
		assertClean(t, "PlaylistTracks", err, "/rest/getPlaylist.view")
		_, err = p.DownloadTrack(ctx, "tr-1", t.TempDir())
		assertClean(t, "DownloadTrack", err, "/rest/stream.view")
	})

	t.Run("plex-token", func(t *testing.T) {
		p := NewSelfHostedProvider(NASConfig{
			Protocol: "plex",
			URL:      dropSrv.URL,
			Token:    dummyToken,
			Enabled:  true,
		}, dropSrv.Client())
		_, err := p.Playlists(ctx)
		assertClean(t, "Playlists", err, "/playlists")
		_, err = p.PlaylistTracks(ctx, "pl-1")
		assertClean(t, "PlaylistTracks", err, "/playlists/pl-1/items")
		_, err = p.DownloadTrack(ctx, "/library/parts/1/song.flac", t.TempDir())
		assertClean(t, "DownloadTrack", err, "/library/parts/1/song.flac")
	})

	t.Run("webdav-userinfo-and-query", func(t *testing.T) {
		host := strings.TrimPrefix(dropSrv.URL, "http://")
		p := NewSelfHostedProvider(NASConfig{
			Protocol: "webdav",
			URL:      "http://" + dummyUser + ":" + dummyPass + "@" + host + "/music?X-Plex-Token=" + dummyToken,
			Enabled:  true,
		}, dropSrv.Client())
		_, err := p.Playlists(ctx)
		assertClean(t, "Playlists", err, "/music")
		_, err = p.DownloadTrack(ctx, "sub/song.flac", t.TempDir())
		assertClean(t, "DownloadTrack", err, "/music/sub/song.flac")
	})
}

// #335 rounds 9 and 10: a cover URL gets the NAS's credentials only on the configured
// server's exact origin (scheme, host, effective port): http://host and https://host
// (ports 80 and 443) are two origins, both ways; an explicit default port is the same as
// none; https on an http NAS's own port is another origin too (TLS there can be another
// service; round 10 drops round 9's https relaxation).
func TestAuthorizeURLKeepsToTheConfiguredOrigin(t *testing.T) {
	const token, pass = "plex-token-r9-335", "subsonic-pass-r9-335"
	cases := []struct {
		protocol, base, cover string
		want                  bool
	}{
		{"plex", "http://nas.example", "https://nas.example/library/metadata/7/thumb", false},
		{"plex", "https://nas.example", "http://nas.example/library/metadata/7/thumb", false},
		{"plex", "https://nas.example:80", "http://nas.example/library/metadata/7/thumb", false},
		{"plex", "https://nas.example:32400", "http://nas.example:32400/library/metadata/7/thumb", false},
		{"plex", "http://nas.example:32400", "http://nas.example/library/metadata/7/thumb", false},
		{"plex", "http://nas.example", "http://other.example/library/metadata/7/thumb", false},
		{"plex", "http://nas.example", "/library/metadata/7/thumb", false},
		{"plex", "http://nas.example", "http://nas.example/library/metadata/7/thumb", true},
		{"plex", "http://nas.example:80", "http://NAS.example/library/metadata/7/thumb", true},
		{"plex", "https://nas.example", "https://nas.example:443/library/metadata/7/thumb", true},
		{"plex", "http://nas.example:32400/", "http://nas.example:32400/library/metadata/7/thumb", true},
		{"plex", "http://nas.example:32400", "https://nas.example:32400/library/metadata/7/thumb", false},
		{"subsonic", "http://nas.example:4533", "https://nas.example:4533/rest/getCoverArt.view?id=cv-99", false},
		{"subsonic", "http://nas.example", "https://nas.example/rest/getCoverArt.view?id=cv-99", false},
		{"subsonic", "https://nas.example", "http://nas.example/rest/getCoverArt.view?id=cv-99", false},
		{"subsonic", "https://nas.example", "https://nas.example/rest/getCoverArt.view?id=cv-99", true},
	}
	// Round 10: a provider URL already signed for http://host (port 80) that reaches
	// https://host (port 443) keeps none of the credentials it carried.
	signed := NewSelfHostedProvider(NASConfig{Protocol: "plex", URL: "http://nas.example", Token: token}, nil)
	if got := signed.AuthorizeURL("https://nas.example/library/metadata/7/thumb?X-Plex-Token=" + token); strings.Contains(got, token) {
		t.Errorf("a URL signed for http://nas.example keeps its token on https://nas.example: %s", got)
	}
	sub := NewSelfHostedProvider(NASConfig{Protocol: "subsonic", URL: "http://nas.example", Username: "dj", Password: pass}, nil)
	if got := sub.AuthorizeURL("https://nas.example/rest/getCoverArt.view?id=cv&u=dj&t=tok&s=salt"); strings.Contains(got, "t=tok") || strings.Contains(got, "u=dj") {
		t.Errorf("a Subsonic URL signed for http://nas.example keeps its auth on https://nas.example: %s", got)
	}
	for _, c := range cases {
		p := NewSelfHostedProvider(NASConfig{Protocol: c.protocol, URL: c.base, Username: "dj", Password: pass, Token: token}, nil)
		got := p.AuthorizeURL(c.cover)
		authorized := strings.Contains(got, token) || strings.Contains(got, "t=") || strings.Contains(got, "u=dj")
		if authorized != c.want {
			t.Errorf("%s NAS %s, cover %s: authorized=%v (%s), want %v", c.protocol, c.base, c.cover, authorized, got, c.want)
		}
		if !c.want && got != c.cover {
			t.Errorf("%s NAS %s: a cover of another origin changed: %s -> %s", c.protocol, c.base, c.cover, got)
		}
		if p.OnOrigin(c.cover) != c.want {
			t.Errorf("%s NAS %s, cover %s: OnOrigin=%v, want %v", c.protocol, c.base, c.cover, !c.want, c.want)
		}
	}
}

func makeProviderTestCBRMP3(frames int) []byte {
	const frameLen = 417 // MPEG1 Layer III, 128 kbps, 44.1 kHz
	hdr := [4]byte{0xff, 0xfb, 0x90, 0x00}
	var b bytes.Buffer
	b.Grow(frames * frameLen)
	pad := make([]byte, frameLen-4)
	for range frames {
		b.Write(hdr[:])
		b.Write(pad)
	}
	return b.Bytes()
}

func makeProviderTestID3(payload int) []byte {
	out := make([]byte, 10+payload)
	copy(out[:3], "ID3")
	out[3] = 3
	out[6] = byte((payload >> 21) & 0x7f)
	out[7] = byte((payload >> 14) & 0x7f)
	out[8] = byte((payload >> 7) & 0x7f)
	out[9] = byte(payload & 0x7f)
	return out
}

func makeProviderTestFLAC(seconds int) []byte {
	sr := uint64(44100)
	samples := uint64(seconds) * sr
	var out [42]byte
	copy(out[:4], "fLaC")
	copy(out[4:8], []byte{0x80, 0x00, 0x00, 34}) // last metadata block = STREAMINFO
	packed := (sr << 44) | (1 << 41) | (15 << 36) | samples
	binary.BigEndian.PutUint64(out[18:], packed)
	return append(out[:], make([]byte, 200<<10)...)
}

func TestSelfHostedWebDAVCloudreveAndHTML(t *testing.T) {
	const (
		user        = "dav-dj"
		pass        = "pw-secret-cloudreve"
		signedQuery = "sig=signed-secret"
	)

	type recordedReq struct {
		path, query, rng, auth, cookie, ref string
	}
	var mu sync.Mutex
	var cdnReqs []recordedReq

	mp3Bytes := makeProviderTestCBRMP3(2300) // ~60 s CBR 128k MP3 (~959 KB)

	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cdnReqs = append(cdnReqs, recordedReq{
			path:   r.URL.Path,
			query:  r.URL.RawQuery,
			rng:    r.Header.Get("Range"),
			auth:   r.Header.Get("Authorization"),
			cookie: r.Header.Get("Cookie"),
			ref:    r.Referer(),
		})
		mu.Unlock()
		switch r.URL.Path {
		case "/storage/song.mp3":
			if r.URL.RawQuery != signedQuery {
				http.Error(w, "missing signature", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "audio/mpeg")
			if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
				parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
				s, _ := strconv.Atoi(parts[0])
				e, _ := strconv.Atoi(parts[1])
				if e >= len(mp3Bytes) {
					e = len(mp3Bytes) - 1
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, e, len(mp3Bytes)))
				w.WriteHeader(http.StatusPartialContent)
				w.Write(mp3Bytes[s : e+1])
				return
			}
			w.Write(mp3Bytes)
		case "/storage/fail.mp3":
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
	defer cdn.Close()

	var sameOriginSawAuth bool
	var sameOriginSawRef string
	cloudreve := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PROPFIND" && (r.URL.Path == "/" || r.URL.Path == ""):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `<!doctype html><html><body>Cloudreve Web UI</body></html>`)
		case r.Method == "PROPFIND" && strings.TrimSuffix(r.URL.Path, "/") == "/dav":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response><D:href>/dav/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
  <D:response><D:href>/dav/Tracks/</D:href><D:propstat><D:prop><D:displayname>Tracks</D:displayname><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
  <D:response><D:href>/dav/song.mp3</D:href><D:propstat><D:prop><D:displayname>Song</D:displayname><D:getcontentlength>%d</D:getcontentlength></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
</D:multistatus>`, len(mp3Bytes))
		case r.Method == http.MethodGet && r.URL.Path == "/dav/song.mp3":
			http.Redirect(w, r, cdn.URL+"/storage/song.mp3?"+signedQuery, http.StatusFound)
		case r.Method == http.MethodGet && r.URL.Path == "/dav/Tracks/alias.mp3":
			http.Redirect(w, r, "/dav/Tracks/real.mp3", http.StatusFound)
		case r.Method == http.MethodGet && r.URL.Path == "/dav/Tracks/real.mp3":
			u, pw, ok := r.BasicAuth()
			mu.Lock()
			sameOriginSawAuth = ok && u == user && pw == pass
			sameOriginSawRef = r.Referer()
			mu.Unlock()
			w.Write([]byte("SAME-ORIGIN-MP3"))
		case r.Method == http.MethodGet && r.URL.Path == "/dav/Tracks/fail.mp3":
			http.Redirect(w, r, cdn.URL+"/storage/fail.mp3?"+signedQuery, http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cloudreve.Close()

	ctx := context.Background()

	// 1. Bare HTML host and OpenList 405 root return ErrNotWebDAV and WebDAVProbeWebPage.
	bare := NewSelfHostedProvider(NASConfig{Protocol: "webdav", URL: cloudreve.URL + "/", Username: user, Password: pass, Enabled: true}, nil)
	if lists, err := bare.Playlists(ctx); !errors.Is(err, ErrNotWebDAV) || len(lists) != 0 {
		t.Fatalf("bare HTML host Playlists = (%v, %v), want ErrNotWebDAV", lists, err)
	}
	if got := bare.ProbeWebDAV(ctx); got != WebDAVProbeWebPage {
		t.Fatalf("ProbeWebDAV(/) = %v, want WebDAVProbeWebPage", got)
	}

	openlist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PROPFIND" && (r.URL.Path == "/" || r.URL.Path == ""):
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		case r.Method == "PROPFIND" && strings.TrimSuffix(r.URL.Path, "/") == "/dav":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			fmt.Fprint(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"><d:response><d:href>/dav/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response></d:multistatus>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer openlist.Close()
	olBare := NewSelfHostedProvider(NASConfig{Protocol: "webdav", URL: openlist.URL, Username: user, Password: pass, Enabled: true}, nil)
	if lists, err := olBare.Playlists(ctx); !errors.Is(err, ErrNotWebDAV) || len(lists) != 0 {
		t.Fatalf("405 bare host Playlists = (%v, %v), want ErrNotWebDAV", lists, err)
	}
	if got := olBare.ProbeWebDAV(ctx); got != WebDAVProbeWebPage {
		t.Fatalf("ProbeWebDAV(405 /) = %v, want WebDAVProbeWebPage", got)
	}
	olDAV := NewSelfHostedProvider(NASConfig{Protocol: "webdav", URL: openlist.URL + "/dav/", Username: user, Password: pass, Enabled: true}, nil)
	if got := olDAV.ProbeWebDAV(ctx); got != WebDAVProbeOK || !olDAV.ProbeWebDAVStrict207(ctx) {
		t.Fatalf("ProbeWebDAV(openlist /dav/) = %v, strict207=%v", got, olDAV.ProbeWebDAVStrict207(ctx))
	}

	// 2. Listing and download on Cloudreve /dav/ carry no credentials or cookies to CDN.
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{cloudreve.URL, cdn.URL} {
		u, _ := url.Parse(raw)
		jar.SetCookies(u, []*http.Cookie{{Name: "cloudreve_session", Value: "secret-cookie-val"}})
	}
	cli := &http.Client{Jar: jar}
	p := NewSelfHostedProvider(NASConfig{Protocol: "webdav", URL: cloudreve.URL + "/dav/", Username: user, Password: pass, Enabled: true}, cli)
	if got := p.ProbeWebDAV(ctx); got != WebDAVProbeOK || !p.ProbeWebDAVStrict207(ctx) {
		t.Fatalf("ProbeWebDAV(/dav/) = %v, strict207=%v", got, p.ProbeWebDAVStrict207(ctx))
	}
	tracks, err := p.PlaylistTracks(ctx, "root")
	if err != nil || len(tracks) != 1 || tracks[0].DurationMS < 59000 || tracks[0].DurationMS > 61000 {
		t.Fatalf("PlaylistTracks(/dav/) = (%+v, %v), want DurationMS ~60000", tracks, err)
	}
	dest, err := p.DownloadTrack(ctx, "/dav/song.mp3", t.TempDir())
	if err != nil {
		t.Fatalf("DownloadTrack(/dav/song.mp3) failed: %v", err)
	}
	gotBytes, _ := os.ReadFile(dest)
	if !bytes.Equal(gotBytes, mp3Bytes) {
		t.Fatalf("DownloadTrack len = %d, want %d", len(gotBytes), len(mp3Bytes))
	}
	mu.Lock()
	snapshot := append([]recordedReq(nil), cdnReqs...)
	mu.Unlock()
	if len(snapshot) != 2 {
		t.Fatalf("expected 2 CDN requests (1 range probe + 1 download), got %d: %+v", len(snapshot), snapshot)
	}
	for _, r := range snapshot {
		if r.auth != "" || r.cookie != "" || r.ref != "" {
			t.Fatalf("CDN received leaked headers: %+v", r)
		}
	}

	// 3. Same-origin redirect keeps Basic auth and strips Referer.
	dest2, err := p.DownloadTrack(ctx, "/dav/Tracks/alias.mp3", t.TempDir())
	if err != nil {
		t.Fatalf("same-origin DownloadTrack failed: %v", err)
	}
	mu.Lock()
	sawAuth, sawRef := sameOriginSawAuth, sameOriginSawRef
	mu.Unlock()
	if b, _ := os.ReadFile(dest2); string(b) != "SAME-ORIGIN-MP3" || !sawAuth || sawRef != "" {
		t.Fatalf("same-origin redirect mismatch: body=%q auth=%v ref=%q", b, sawAuth, sawRef)
	}

	// 4. Signed redirect transport failure redacts query secrets.
	_, err = p.DownloadTrack(ctx, "/dav/Tracks/fail.mp3", t.TempDir())
	if err == nil || strings.Contains(err.Error(), "signed-secret") || strings.Contains(err.Error(), pass) {
		t.Fatalf("failed download leaked secret or succeeded: %v", err)
	}
}

func TestSelfHostedWebDAVDurationProbeFromHeader(t *testing.T) {
	cbr120 := makeProviderTestCBRMP3(4600)                                           // ~120s
	id3Jump := append(makeProviderTestID3(140<<10), makeProviderTestCBRMP3(1800)...) // ~47s
	flac80 := makeProviderTestFLAC(80)

	var cbrGets, id3Gets, flacGets, brokenGets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response><D:href>/dav/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat></D:response>
  <D:response><D:href>/dav/cbr120.mp3</D:href><D:propstat><D:prop><D:getcontentlength>%d</D:getcontentlength></D:prop></D:propstat></D:response>
  <D:response><D:href>/dav/bigid3.mp3</D:href><D:propstat><D:prop><D:getcontentlength>%d</D:getcontentlength></D:prop></D:propstat></D:response>
  <D:response><D:href>/dav/track.flac</D:href><D:propstat><D:prop><D:getcontentlength>%d</D:getcontentlength></D:prop></D:propstat></D:response>
  <D:response><D:href>/dav/missing.mp3</D:href><D:propstat><D:prop><D:getcontentlength>1024</D:getcontentlength></D:prop></D:propstat></D:response>
</D:multistatus>`, len(cbr120), len(id3Jump), len(flac80))
		case http.MethodGet:
			serveBytes := func(data []byte, count *atomic.Int32, ignoreRange bool) {
				count.Add(1)
				if !ignoreRange {
					if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
						parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
						s, _ := strconv.Atoi(parts[0])
						e, _ := strconv.Atoi(parts[1])
						if s >= len(data) {
							http.Error(w, "range", http.StatusRequestedRangeNotSatisfiable)
							return
						}
						if e >= len(data) {
							e = len(data) - 1
						}
						w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, e, len(data)))
						w.WriteHeader(http.StatusPartialContent)
						w.Write(data[s : e+1])
						return
					}
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(data)))
				w.WriteHeader(http.StatusOK)
				w.Write(data)
			}
			switch r.URL.Path {
			case "/dav/cbr120.mp3":
				// Simulate a server that ignores Range and sends 200 OK; prober must still read only the header prefix.
				serveBytes(cbr120, &cbrGets, true)
			case "/dav/bigid3.mp3":
				serveBytes(id3Jump, &id3Gets, false)
			case "/dav/track.flac":
				serveBytes(flac80, &flacGets, false)
			case "/dav/missing.mp3":
				brokenGets.Add(1)
				http.NotFound(w, r)
			default:
				http.NotFound(w, r)
			}
		}
	}))
	defer srv.Close()

	p := NewSelfHostedProvider(NASConfig{Protocol: "webdav", URL: srv.URL + "/dav/", Enabled: true}, nil)
	tracks, err := p.PlaylistTracks(context.Background(), "root")
	if err != nil {
		t.Fatalf("PlaylistTracks failed: %v", err)
	}
	if len(tracks) != 4 {
		t.Fatalf("got %d tracks, want 4", len(tracks))
	}
	byID := map[string]Track{}
	for _, tr := range tracks {
		byID[tr.ID] = tr
	}
	if d := byID["/dav/cbr120.mp3"].DurationMS; d < 119000 || d > 121500 {
		t.Fatalf("cbr120 DurationMS = %d, want ~120000", d)
	}
	if d := byID["/dav/bigid3.mp3"].DurationMS; d < 46000 || d > 48000 {
		t.Fatalf("bigid3 DurationMS = %d, want ~47000", d)
	}
	if d := byID["/dav/track.flac"].DurationMS; d != 80000 {
		t.Fatalf("track.flac DurationMS = %d, want 80000", d)
	}
	if d := byID["/dav/missing.mp3"].DurationMS; d != 0 {
		t.Fatalf("missing.mp3 DurationMS = %d, want 0", d)
	}
	if id3Gets.Load() != 2 {
		t.Fatalf("bigid3 range fetches = %d, want 2 (prefix + post-ID3 jump)", id3Gets.Load())
	}

	// Repeat listing must use cached durations for resolved tracks with zero extra GETs for them.
	beforeCBR, beforeID3, beforeFLAC := cbrGets.Load(), id3Gets.Load(), flacGets.Load()
	if _, err := p.PlaylistTracks(context.Background(), "root"); err != nil {
		t.Fatalf("second PlaylistTracks failed: %v", err)
	}
	if cbrGets.Load() != beforeCBR || id3Gets.Load() != beforeID3 || flacGets.Load() != beforeFLAC {
		t.Fatalf("cache miss on second listing: cbr +%d id3 +%d flac +%d",
			cbrGets.Load()-beforeCBR, id3Gets.Load()-beforeID3, flacGets.Load()-beforeFLAC)
	}
}

func TestSelfHostedWebDAVReviewFixes(t *testing.T) {
	// 1. Strict 207 probe must reject non-DAV XML namespace.
	nonDAVSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprint(w, `<multistatus xmlns="urn:unrelated"/>`)
	}))
	defer nonDAVSrv.Close()
	nonDAV := NewSelfHostedProvider(NASConfig{Protocol: "webdav", URL: nonDAVSrv.URL + "/dav/", Enabled: true}, nil)
	if nonDAV.ProbeWebDAVStrict207(context.Background()) {
		t.Fatal("ProbeWebDAVStrict207 accepted non-DAV namespace")
	}
	if got := nonDAV.ProbeWebDAV(context.Background()); got == WebDAVProbeOK {
		t.Fatalf("ProbeWebDAV accepted non-DAV 207 response: %v", got)
	}

	// 2. ProbeWebDAVDurationMS records GET size and invalidates on file replacement with changed size.
	shortMP3 := makeProviderTestCBRMP3(80)   // ~2.09s
	longerMP3 := makeProviderTestCBRMP3(240) // ~6.27s
	var mu sync.Mutex
	curMP3 := shortMP3
	replSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		data := curMP3
		mu.Unlock()
		switch r.Method {
		case "PROPFIND":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			fmt.Fprintf(w, `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">
  <D:response><D:href>/dav/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat></D:response>
  <D:response><D:href>/dav/swap.mp3</D:href><D:propstat><D:prop><D:getcontentlength>%d</D:getcontentlength></D:prop></D:propstat></D:response>
  <D:response><D:href>/dav/unknownsz.mp3</D:href><D:propstat><D:prop><D:getcontentlength>%d</D:getcontentlength></D:prop></D:propstat></D:response>
</D:multistatus>`, len(data), len(data))
		case http.MethodGet:
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data)))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(data)
		}
	}))
	defer replSrv.Close()
	rp := NewSelfHostedProvider(NASConfig{Protocol: "webdav", URL: replSrv.URL + "/dav/", Enabled: true}, nil)
	d1 := rp.ProbeWebDAVDurationMS(context.Background(), "/dav/swap.mp3")
	if d1 < 2000 || d1 > 2200 {
		t.Fatalf("initial ProbeWebDAVDurationMS = %d, want ~2090", d1)
	}
	// Unknown-size CacheWebDAVDurationMS entry (v.size == 0) must still miss when PROPFIND reports size.
	rp.CacheWebDAVDurationMS("/dav/unknownsz.mp3", d1)
	mu.Lock()
	curMP3 = longerMP3
	mu.Unlock()
	tracks, err := rp.PlaylistTracks(context.Background(), "root")
	if err != nil || len(tracks) != 2 {
		t.Fatalf("PlaylistTracks after file replacement = (%+v, %v), want 2 tracks", tracks, err)
	}
	for _, tr := range tracks {
		if tr.DurationMS < 6000 || tr.DurationMS > 6500 {
			t.Fatalf("%s DurationMS = %d, want ~6270ms after size change/mismatch", tr.ID, tr.DurationMS)
		}
	}

	// 3. Follow-up range GET enforces 256 KiB total cap (chunk1 + chunk2 <= 256 KiB)
	// even when NextRangeHint requests a 256 KiB trailing moov atom after a 96 KiB prefix.
	box := func(kind string, payload []byte) []byte {
		out := make([]byte, 8+len(payload))
		binary.BigEndian.PutUint32(out[:4], uint32(len(out)))
		copy(out[4:8], kind)
		copy(out[8:], payload)
		return out
	}
	ftyp := box("ftyp", []byte("M4A \x00\x00\x00\x00M4A mp42isom"))
	mdat := box("mdat", make([]byte, 120<<10))
	moov := box("moov", box("free", make([]byte, 260<<10)))
	m4aTail := bytes.Join([][]byte{ftyp, mdat, moov}, nil)
	var totalBytesRead atomic.Int64
	capSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
		s, _ := strconv.Atoi(parts[0])
		e, _ := strconv.Atoi(parts[1])
		if e >= len(m4aTail) {
			e = len(m4aTail) - 1
		}
		chunk := m4aTail[s : e+1]
		totalBytesRead.Add(int64(len(chunk)))
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, e, len(m4aTail)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(chunk)
	}))
	defer capSrv.Close()
	cp := NewSelfHostedProvider(NASConfig{Protocol: "webdav", URL: capSrv.URL + "/dav/", Enabled: true}, nil)
	_ = cp.ProbeWebDAVDurationMS(context.Background(), "/dav/cap.m4a")
	if got := totalBytesRead.Load(); got > 256<<10 {
		t.Fatalf("duration probe fetched %d bytes across range requests, want <= %d", got, 256<<10)
	}

	// 4. RedactURLError scrubs nested URLs, relative Location errors, and quoted malformed URLs.
	for _, tc := range []struct {
		err    error
		forbid []string
	}{
		{
			err: &url.Error{
				Op:  "Get",
				URL: "https://dj:topsecret@webdav.example/track.mp3?sig=leak1",
				Err: fmt.Errorf(`parse "https://otheruser:othersecret@cdn.example/blob?token=leak2": invalid URL`),
			},
			forbid: []string{"topsecret", "leak1", "othersecret", "leak2"},
		},
		{
			err: &url.Error{
				Op:  "Get",
				URL: "https://dj:topsecret@webdav.example/track.mp3?sig=leak1",
				Err: errors.New(`failed to parse Location header "/signed/a.mp3?token=relsecret%zz": invalid URL escape "%zz"`),
			},
			forbid: []string{"topsecret", "leak1", "relsecret", "%zz"},
		},
		{
			err: &url.Error{
				Op:  "Get",
				URL: "https://webdav.example/track.mp3",
				Err: errors.New(`parse "https://u:spacepw@cdn.example/a b?tok=qsecret": net/url: invalid control character`),
			},
			forbid: []string{"spacepw", "qsecret"},
		},
	} {
		redacted := RedactURLError(tc.err).Error()
		for _, secret := range tc.forbid {
			if strings.Contains(redacted, secret) {
				t.Fatalf("RedactURLError(%q) leaked %q in %q", tc.err, secret, redacted)
			}
		}
	}
}

func TestSelfHostedWebDAVChunkedOverflowCleanup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			fmt.Fprint(w, `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">
  <D:response><D:href>/dav/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat></D:response>
  <D:response><D:href>/dav/big.mp3</D:href><D:propstat><D:prop><D:contenttype>audio/mpeg</D:contenttype></D:prop></D:propstat></D:response>
</D:multistatus>`)
			return
		}
		// Chunked response with no Content-Length exceeding the test limit.
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		chunk := bytes.Repeat([]byte("A"), 2048)
		for i := 0; i < 32; i++ {
			_, _ = w.Write(chunk)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	p := NewSelfHostedProvider(NASConfig{Protocol: "webdav", URL: srv.URL + "/dav/", Enabled: true}, nil)
	p.SetMaxDownloadBytes(4096)
	destDir := t.TempDir()
	_, err := p.DownloadTrack(context.Background(), "/dav/big.mp3", destDir)
	if !errors.Is(err, ErrDownloadTooLarge) {
		t.Fatalf("chunked overflow DownloadTrack err=%v, want ErrDownloadTooLarge", err)
	}
	entries, rerr := os.ReadDir(destDir)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if len(entries) != 0 {
		t.Fatalf("expected partial temp cleanup on overflow, left files: %v", entries)
	}
}
