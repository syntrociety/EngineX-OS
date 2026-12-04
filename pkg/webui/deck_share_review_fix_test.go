package webui

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/providers"
)

func TestDeckShareReviewFixEncryptedPeerAuthTransport(t *testing.T) {
	deckA, _ := copyTestServer(t)
	deckA.cfg.AccessToken = "SHOW-9876"
	if err := providers.SaveJSON(deckA.deezerOwnerPath(), deezerOwner{UserID: "101", ARL: "secret-arl-value"}); err != nil {
		t.Fatal(err)
	}
	rawNAS, _ := json.Marshal(nasFile{
		WebDAV: []savedServer{{ID: "dav1", Name: "A DAV", URL: "http://192.168.100.55:8080/dav/", Username: "davuser", Password: "dav-secret-pass", Enabled: true}},
	})
	if err := os.WriteFile(deckA.nasConfigPath(), rawNAS, 0o600); err != nil {
		t.Fatal(err)
	}
	srvA := httptest.NewServer(deckA)
	defer srvA.Close()

	var wireMu sync.Mutex
	var wireLog bytes.Buffer
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqBody, _ := io.ReadAll(r.Body)
		fwdReq, err := http.NewRequestWithContext(r.Context(), r.Method, srvA.URL+r.URL.RequestURI(), bytes.NewReader(reqBody))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		fwdReq.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(fwdReq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		respBody, _ := io.ReadAll(resp.Body)

		wireMu.Lock()
		fmt.Fprintf(&wireLog, ">>> %s %s\nauth=%s\n%s\n<<< %d\n%s\n",
			r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), string(reqBody), resp.StatusCode, string(respBody))
		wireMu.Unlock()

		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(respBody)
	}))
	defer proxy.Close()

	deckB, _ := copyTestServer(t)
	linkPeerForTest(t, deckB, deckA, proxy.URL)

	w := copyTestRequest(deckB, http.MethodPost, "/v1/enginex/deck-share", `{"action":"pull","peer":"127.0.0.1","code":"SHOW-9876"}`, "127.0.0.1:1234", "")
	if w.Code != http.StatusOK {
		t.Fatalf("deck share pull via proxy failed: %d %s", w.Code, w.Body.String())
	}

	wireMu.Lock()
	captured := wireLog.String()
	wireMu.Unlock()
	for _, secret := range []string{"SHOW-9876", "show9876", "secret-arl-value", "dav-secret-pass", "secret-arl", "davuser"} {
		if strings.Contains(captured, secret) {
			t.Fatalf("plaintext secret/code %q observed on LAN wire:\n%s", secret, captured)
		}
	}

	// Fake peer without the access code must fail authentication and never inject bundle data or error text.
	fakeSpoof := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/peer/decks":
			w.Header().Set("X-EngineX-Peer", "1")
			_, _ = w.Write([]byte(`{"decks":[]}`))
		case "/peer/deck-share/challenge":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"challengeId":"%s","serverPub":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","serverNonce":"%s"}`,
				strings.Repeat("11", 16), strings.Repeat("22", 32))
		case "/peer/deck-share/request":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"ok":true,"serverProof":"%s"}`, strings.Repeat("33", 32))
		case "/peer/deck-share/transfer":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":1,"board":"spoof"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeSpoof.Close()

	deckC, _ := copyTestServer(t)
	linkPeerForTest(t, deckC, nil, fakeSpoof.URL)
	wSpoof := copyTestRequest(deckC, http.MethodPost, "/v1/enginex/deck-share", `{"action":"pull","peer":"127.0.0.1","code":"SHOW-9876"}`, "127.0.0.1:1234", "")
	if wSpoof.Code == http.StatusOK {
		t.Fatalf("spoofed peer without access code succeeded: %d %s", wSpoof.Code, wSpoof.Body.String())
	}

	fakeErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/peer/decks" {
			w.Header().Set("X-EngineX-Peer", "1")
			_, _ = w.Write([]byte(`{"decks":[]}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"INJECTED_FAKE_PEER_ERROR"}`))
	}))
	defer fakeErr.Close()
	linkPeerForTest(t, deckC, nil, fakeErr.URL)
	wErr := copyTestRequest(deckC, http.MethodPost, "/v1/enginex/deck-share", `{"action":"pull","peer":"127.0.0.1","code":"SHOW-9876"}`, "127.0.0.1:1234", "")
	if strings.Contains(wErr.Body.String(), "INJECTED_FAKE_PEER_ERROR") {
		t.Fatalf("deck share echoed arbitrary peer error: %s", wErr.Body.String())
	}
}

func TestDeckShareReviewFixLinkBrowseRequiresVerifiedPeer(t *testing.T) {
	davAudio := testMP3(60)
	davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			if strings.TrimSuffix(r.URL.Path, "/") == "/music" {
				io.WriteString(w, davXML("/music/", "/music/House/"))
			} else {
				io.WriteString(w, davXML("/music/House/", "/music/House/a.mp3"))
			}
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(davAudio)
	}))
	defer davSrv.Close()

	nasCfg, _ := json.Marshal(nasFile{
		WebDAV: []savedServer{{Name: "A DAV", URL: davSrv.URL + "/music/", Username: "davuser", Password: "dav-secret-password", Enabled: true}},
	})
	rigA := newWebDAVRig(t, string(nasCfg), "sources=\nscope=\nwebdav=1\n")
	davID := rigA.s.servers(kindWebDAV)[0].ID

	// Note an arbitrary unverified LAN peer via beacon helper: it must still get 403 on all Link routes.
	rigA.s.noteSharePeer("192.168.100.77", time.Now())
	routes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/peer/servers"},
		{http.MethodGet, "/peer/servers/webdav/" + davID + "/playlists"},
		{http.MethodGet, "/peer/servers/webdav/" + davID + "/tracks?playlist=root"},
		{http.MethodGet, "/peer/servers/webdav/" + davID + "/search?q=a"},
		{http.MethodGet, "/peer/servers/webdav/" + davID + "/track?id=x"},
	}
	for _, remote := range []string{"192.168.100.77:1234", "10.99.0.5:1234", "127.0.0.1:1234"} {
		for _, rt := range routes {
			w := copyTestRequest(rigA.s, rt.method, rt.path, "", remote, "")
			if w.Code != http.StatusForbidden {
				t.Fatalf("unverified %s GET %s returned HTTP %d, want 403 (body=%s)", remote, rt.path, w.Code, w.Body.String())
			}
		}
	}
	if w := copyTestRequest(rigA.s, http.MethodPost, "/peer/deck-share/request", `{}`, "192.168.100.77:1234", ""); w.Code != http.StatusForbidden {
		t.Fatalf("unverified LAN POST /peer/deck-share/request returned %d, want 403", w.Code)
	}

	// Verified EngineX Link peer B browses and streams A without receiving A's credentials.
	uiB, stateB, dlB := t.TempDir(), t.TempDir(), t.TempDir()
	_ = os.WriteFile(filepath.Join(uiB, "settings.conf"), []byte("sources=\nscope=\n"), 0o600)
	rigB := newWebDAVRigAt(t, uiB, stateB, dlB)
	linkPeerForTest(t, rigB.s, rigA.s, rigA.gw.URL)
	rigB.s.refreshPeerServers(t.Context())

	var davScope string
	for _, lv := range rigB.status(t).LinkedServers {
		if lv.Kind == "webdav" {
			davScope = lv.Scope
		}
	}
	if davScope == "" {
		t.Fatal("verified peer B did not discover A's linked WebDAV")
	}
	lists := rigB.open(t, davScope)
	tr := rigB.tracks(t, lists["House"])["a"]
	if tr == nil {
		t.Fatal("missing track from verified peer Link browse")
	}
	if code, got := rigB.stream(t, rowID(tr)); code != http.StatusOK || !bytes.Equal(got, davAudio) {
		t.Fatalf("verified peer stream HTTP %d len=%d, want 200 len=%d", code, len(got), len(davAudio))
	}
}

func TestDeckShareReviewFixWebDAVOpaqueIDsNoSecretLeaksAndFixedErrors(t *testing.T) {
	davUser := "davuser"
	davPass := "davSecretLeak"
	davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte(davUser+":"+davPass))
		if r.Header.Get("Authorization") != want {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method == "PROPFIND" {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			if strings.TrimSuffix(r.URL.Path, "/") == "/music" {
				io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">
  <D:response><D:href>/music/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat></D:response>
  <D:response><D:href>/music/House/?sig=secret-pl-query</D:href><D:propstat><D:prop><D:displayname>House</D:displayname><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat></D:response>
</D:multistatus>`)
			} else {
				io.WriteString(w, davXML("/music/House/", "/music/House/a.mp3?sig=secret-tr-query"))
			}
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(testMP3(60))
	}))
	defer davSrv.Close()

	nasCfg, _ := json.Marshal(nasFile{
		WebDAV: []savedServer{{Name: "Signed DAV", URL: davSrv.URL + "/music/", Username: davUser, Password: davPass, Enabled: true}},
	})
	rigA := newWebDAVRig(t, string(nasCfg), "sources=\nscope=\nwebdav=1\n")
	davID := rigA.s.servers(kindWebDAV)[0].ID

	rigB := newWebDAVRig(t, "", "sources=\nscope=\n")
	linkPeerForTest(t, rigB.s, rigA.s, rigA.gw.URL)

	// 1. Source Link endpoints emit opaque p-/t- IDs only, zero signed queries, and reject raw paths.
	wPL := copyTestRequest(rigA.s, http.MethodGet, "/peer/servers/webdav/"+davID+"/playlists", "", "127.0.0.1:1234", "")
	if wPL.Code != http.StatusOK {
		t.Fatalf("playlists status=%d body=%s", wPL.Code, wPL.Body.String())
	}
	if strings.Contains(wPL.Body.String(), "secret-pl-query") || strings.Contains(wPL.Body.String(), "/music/House") {
		t.Fatalf("playlists leaked raw WebDAV path or query: %s", wPL.Body.String())
	}
	var plResp struct {
		Playlists []providers.Playlist `json:"playlists"`
	}
	if err := json.Unmarshal(wPL.Body.Bytes(), &plResp); err != nil {
		t.Fatal(err)
	}
	var houseOpaque string
	for _, pl := range plResp.Playlists {
		if !strings.HasPrefix(pl.ID, "p-") || len(pl.ID) != 34 {
			t.Fatalf("expected opaque p-<32hex> playlist ID, got %q", pl.ID)
		}
		if pl.Title == "House" {
			houseOpaque = pl.ID
		}
	}
	if houseOpaque == "" {
		t.Fatalf("missing House playlist in %+v", plResp.Playlists)
	}

	wRawPL := copyTestRequest(rigA.s, http.MethodGet, "/peer/servers/webdav/"+davID+"/tracks?playlist=/music/House/?sig=secret-pl-query", "", "127.0.0.1:1234", "")
	if wRawPL.Code != http.StatusNotFound {
		t.Fatalf("raw WebDAV playlist path accepted: HTTP %d, want 404", wRawPL.Code)
	}

	wTr := copyTestRequest(rigA.s, http.MethodGet, "/peer/servers/webdav/"+davID+"/tracks?playlist="+houseOpaque, "", "127.0.0.1:1234", "")
	if wTr.Code != http.StatusOK {
		t.Fatalf("opaque tracks status=%d body=%s", wTr.Code, wTr.Body.String())
	}
	if strings.Contains(wTr.Body.String(), "secret-tr-query") || strings.Contains(wTr.Body.String(), "a.mp3?") {
		t.Fatalf("tracks leaked raw WebDAV path or query: %s", wTr.Body.String())
	}
	var trResp struct {
		Tracks []providers.Track `json:"tracks"`
	}
	if err := json.Unmarshal(wTr.Body.Bytes(), &trResp); err != nil || len(trResp.Tracks) == 0 {
		t.Fatalf("bad tracks response: %v %s", err, wTr.Body.String())
	}
	if !strings.HasPrefix(trResp.Tracks[0].ID, "t-") || len(trResp.Tracks[0].ID) != 34 {
		t.Fatalf("expected opaque t-<32hex> track ID, got %q", trResp.Tracks[0].ID)
	}
	wRawTr := copyTestRequest(rigA.s, http.MethodGet, "/peer/servers/webdav/"+davID+"/track?id=/music/House/a.mp3?sig=secret-tr-query", "", "127.0.0.1:1234", "")
	if wRawTr.Code != http.StatusNotFound {
		t.Fatalf("raw WebDAV track path accepted: HTTP %d, want 404", wRawTr.Code)
	}

	// 2. Log source identifier strips queries, fragments, userinfo, and host.
	logged := playlistOpenSourceID(&playlistRef{
		provider: "webdav",
		list:     providers.Playlist{ID: "https://dj:topsecret@dav.example/music/House/?sig=secret-pl-query#frag"},
	})
	for _, leak := range []string{"topsecret", "secret-pl-query", "frag", "dav.example"} {
		if strings.Contains(logged, leak) {
			t.Fatalf("playlistOpenSourceID leaked %q: %s", leak, logged)
		}
	}

	// 3. B maps peer HTTP errors to fixed local messages instead of relaying peer error strings.
	injectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/peer/decks":
			w.Header().Set("X-EngineX-Peer", "1")
			_, _ = w.Write([]byte(`{"decks":[]}`))
		case "/peer/servers":
			_, _ = w.Write([]byte(`{"model":"SC5000","servers":[{"id":"0123456789abcdef0123456789abcdef","kind":"webdav","name":"Bad Peer DAV","targetHash":"h1"}]}`))
		case "/peer/servers/webdav/0123456789abcdef0123456789abcdef/playlists":
			_, _ = w.Write([]byte(`{"playlists":[{"id":"p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","title":"Injected List","count":1}]}`))
		case "/peer/servers/webdav/0123456789abcdef0123456789abcdef/tracks":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"INJECTED_PEER_TEXT_XYZ"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer injectSrv.Close()

	rigErr := newWebDAVRig(t, "", "sources=\nscope=\n")
	linkPeerForTest(t, rigErr.s, nil, injectSrv.URL)
	rigErr.s.refreshPeerServers(t.Context())
	var badScope string
	for _, lv := range rigErr.status(t).LinkedServers {
		if lv.Kind == "webdav" {
			badScope = lv.Scope
		}
	}
	if badScope == "" {
		t.Fatal("missing linked server for fixed-error test")
	}
	if code, _ := uiPost(t, rigErr.gw.URL, "scope="+url.QueryEscape(badScope)); code != http.StatusOK {
		t.Fatalf("set scope failed: %d", code)
	}
	wList := copyTestRequest(rigErr.s, http.MethodGet, "/v1/users/1/playlists?limit=50&offset=0", "", "127.0.0.1:1234", "")
	if wList.Code != http.StatusOK {
		t.Fatalf("playlists status=%d body=%s", wList.Code, wList.Body.String())
	}
	var plOut struct{ Items []gwItem }
	if err := json.Unmarshal(wList.Body.Bytes(), &plOut); err != nil || len(plOut.Items) == 0 {
		t.Fatalf("missing injected playlist row: %v %s", err, wList.Body.String())
	}
	injUUID := fmt.Sprint(plOut.Items[0]["uuid"])
	wTracks := copyTestRequest(rigErr.s, http.MethodGet, "/v1/playlists/"+injUUID+"/tracks?limit=50&offset=0", "", "127.0.0.1:1234", "")
	if wTracks.Code == http.StatusOK || strings.Contains(wTracks.Body.String(), "INJECTED_PEER_TEXT_XYZ") {
		t.Fatalf("B leaked or succeeded on peer error: HTTP %d body=%s", wTracks.Code, wTracks.Body.String())
	}
}

func TestDeckShareReviewFixPreserveOccupiedLegacySlotAndJournalFirst(t *testing.T) {
	// Part A: occupied Subsonic legacy slot and NAS Stems state on B are preserved when A has Plex slot.
	subSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","version":"1.16.1"}}`))
	}))
	defer subSrv.Close()

	plexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaContainer":{"size":0,"Metadata":[]}}`))
	}))
	defer plexSrv.Close()

	davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write([]byte(davXML("/music/")))
	}))
	defer davSrv.Close()

	bSubCfg := providers.NASConfig{Protocol: "subsonic", URL: subSrv.URL, Username: "u", Password: "p", Enabled: true}
	bNASBytes, _ := json.Marshal(nasFile{NASConfig: bSubCfg, Name: "B Subsonic"})
	rigB := newWebDAVRig(t, string(bNASBytes), "sources=\nscope=\nnas=1\n")

	// Seed B's NAS Stems list entry tied to B's Subsonic slot root.
	bRoot := nasRootID(bSubCfg)
	if err := saveState(rigB.s.stemsFile(), map[string][]stemmedTrack{
		"nas": {{
			Track:   providers.Track{ID: "sub-1", Title: "Local Stem", Provider: "nas"},
			Path:    "/tmp/sub-1.mp3",
			NASRoot: bRoot,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if len(rigB.s.stemmed("nas")) != 1 {
		t.Fatalf("expected initial NAS stem entry on B")
	}

	deckA, _ := copyTestServer(t)
	aNASBytes, _ := json.Marshal(nasFile{
		NASConfig: providers.NASConfig{Protocol: "plex", URL: plexSrv.URL, Token: "plex-tok", Enabled: true},
		Name:      "A Plex",
		WebDAV:    []savedServer{{ID: "dav-a", Name: "A WebDAV", URL: davSrv.URL + "/music/", Enabled: true}},
	})
	if err := os.WriteFile(deckA.nasConfigPath(), aNASBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deckA.uiDir(), "settings.conf"), []byte("webdav=1\nnas=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srvA := httptest.NewServer(deckA)
	defer srvA.Close()

	linkPeerForTest(t, rigB.s, deckA, srvA.URL)
	w := copyTestRequest(rigB.s, http.MethodPost, "/v1/enginex/deck-share", `{"action":"pull","peer":"127.0.0.1","code":"TEST-CODE"}`, "127.0.0.1:1234", "")
	if w.Code != http.StatusOK {
		t.Fatalf("pull failed: %d %s", w.Code, w.Body.String())
	}
	var pullRes struct {
		Summary deckShareSummary `json:"summary"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &pullRes); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pullRes.Summary.WebDAV, "A WebDAV") {
		t.Fatalf("expected A WebDAV added in summary, got %+v", pullRes.Summary)
	}
	if !strings.Contains(strings.Join(pullRes.Summary.Skipped, "\n"), "A Plex") {
		t.Fatalf("expected occupied slot skip reported for A Plex, got %+v", pullRes.Summary.Skipped)
	}
	rawGotNAS, err := os.ReadFile(rigB.s.nasConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	var gotNAS nasFile
	if err := json.Unmarshal(rawGotNAS, &gotNAS); err != nil {
		t.Fatal(err)
	}
	if gotNAS.Protocol != "subsonic" || gotNAS.URL != subSrv.URL {
		t.Fatalf("B occupied legacy slot clobbered: got %+v, want subsonic %s", gotNAS.NASConfig, subSrv.URL)
	}
	if gotStems := rigB.s.stemmed("nas"); len(gotStems) != 1 || gotStems[0].Track.ID != "sub-1" {
		t.Fatalf("B NAS Stems state lost after copy: %+v", gotStems)
	}

	wUndo := copyTestRequest(rigB.s, http.MethodPost, "/v1/enginex/deck-share", `{"action":"undo"}`, "127.0.0.1:1234", "")
	if wUndo.Code != http.StatusOK {
		t.Fatalf("undo failed: %d %s", wUndo.Code, wUndo.Body.String())
	}
	if gotStems := rigB.s.stemmed("nas"); len(gotStems) != 1 || gotStems[0].Track.ID != "sub-1" {
		t.Fatalf("B NAS Stems state lost after undo: %+v", gotStems)
	}

	// Part B: journal failure before mutation prevents partial or un-undoable writes (works under root via file-at-dir).
	deckA2, _ := copyTestServer(t)
	if err := providers.SaveJSON(deckA2.deezerOwnerPath(), deezerOwner{UserID: "101", ARL: "arl-a2"}); err != nil {
		t.Fatal(err)
	}
	srvA2 := httptest.NewServer(deckA2)
	defer srvA2.Close()

	deckB2, _ := copyTestServer(t)
	origSettings := []byte("lang=en\nsources=tidal\nscope=tidal\n")
	if err := os.WriteFile(filepath.Join(deckB2.uiDir(), "settings.conf"), origSettings, 0o600); err != nil {
		t.Fatal(err)
	}
	// Replace settings-copy dir with a regular file so journal creation fails with ENOTDIR even as root.
	if err := os.WriteFile(deckB2.copyDir(), []byte("block-journal"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPeerForTest(t, deckB2, deckA2, srvA2.URL)

	wFail := copyTestRequest(deckB2, http.MethodPost, "/v1/enginex/deck-share", `{"action":"pull","peer":"127.0.0.1","code":"TEST-CODE"}`, "127.0.0.1:1234", "")
	if wFail.Code == http.StatusOK {
		t.Fatalf("expected pull to fail when undo journal cannot be persisted")
	}
	if _, err := os.Stat(deckB2.deezerOwnerPath()); !os.IsNotExist(err) {
		t.Fatalf("deezer-owner.json was written even though undo journal failed")
	}
	if got, _ := os.ReadFile(filepath.Join(deckB2.uiDir(), "settings.conf")); !bytes.Equal(got, origSettings) {
		t.Fatalf("settings.conf mutated (%q) even though undo journal failed", got)
	}
}

func TestDeckShareReviewFixServerCapacityReporting(t *testing.T) {
	deckA, _ := copyTestServer(t)
	aNAS, _ := json.Marshal(nasFile{
		WebDAV: []savedServer{{ID: "extra", Name: "A Extra DAV", URL: "http://192.168.100.88:8080/dav/", Username: "u", Password: "p", Enabled: true}},
	})
	if err := os.WriteFile(deckA.nasConfigPath(), aNAS, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deckA.uiDir(), "settings.conf"), []byte("webdav=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srvA := httptest.NewServer(deckA)
	defer srvA.Close()

	deckB, _ := copyTestServer(t)
	fullList := make([]savedServer, maxServers)
	for i := range fullList {
		fullList[i] = savedServer{
			ID:      fmt.Sprintf("wd%02d", i+1),
			Name:    fmt.Sprintf("Local %02d", i+1),
			URL:     fmt.Sprintf("http://192.168.100.%d:8080/dav/", 10+i),
			Enabled: true,
		}
	}
	bNAS, _ := json.Marshal(nasFile{WebDAV: fullList})
	if err := os.WriteFile(deckB.nasConfigPath(), bNAS, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deckB.uiDir(), "settings.conf"), []byte("webdav=0\nnas=0\nsources=\nscope=\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPeerForTest(t, deckB, deckA, srvA.URL)

	w := copyTestRequest(deckB, http.MethodPost, "/v1/enginex/deck-share", `{"action":"pull","peer":"127.0.0.1","code":"TEST-CODE"}`, "127.0.0.1:1234", "")
	if w.Code != http.StatusOK {
		t.Fatalf("pull failed: %d %s", w.Code, w.Body.String())
	}
	var res struct {
		Summary deckShareSummary `json:"summary"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Summary.WebDAV) != 0 {
		t.Fatalf("capacity-skipped server reported in summary.WebDAV: %+v", res.Summary)
	}
	if !strings.Contains(strings.Join(res.Summary.Skipped, "\n"), "A Extra DAV") {
		t.Fatalf("capacity skip missing from summary.Skipped: %+v", res.Summary.Skipped)
	}
	var status uiSettings
	wUI := copyTestRequest(deckB, http.MethodGet, "/v1/enginex/ui", "", "127.0.0.1:1234", "")
	if err := json.Unmarshal(wUI.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.WebDAVOn {
		t.Fatalf("webdav switch turned on despite adding 0 WebDAV servers")
	}
}

func TestDeckShareReviewFixSoundCloudOAuthPreservesReceiverAccount(t *testing.T) {
	deckA, _ := copyTestServer(t)
	if err := providers.SaveJSON(deckA.soundCloudOwnerPath(), soundCloudOwner{
		UserID:   11,
		Username: "a-oauth",
		ClientID: "app-id-a",
		Secret:   "app-sec-a",
	}); err != nil {
		t.Fatal(err)
	}
	if err := providers.SaveJSON(filepath.Join(deckA.cfg.StateDir, "soundcloud-token.json"), map[string]string{
		"client_id":          "app-id-a",
		"user_access_token":  "a-oauth-access",
		"user_refresh_token": "a-oauth-refresh",
	}); err != nil {
		t.Fatal(err)
	}
	srvA := httptest.NewServer(deckA)
	defer srvA.Close()

	deckB, _ := copyTestServer(t)
	if err := os.WriteFile(filepath.Join(deckB.uiDir(), "settings.conf"), []byte("sources=tidal\nscope=tidal\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := providers.SaveJSON(deckB.soundCloudOwnerPath(), soundCloudOwner{
		UserID:   22,
		Username: "b-oauth",
		ClientID: "app-id-b",
		Secret:   "app-sec-b",
	}); err != nil {
		t.Fatal(err)
	}
	bTokPath := filepath.Join(deckB.cfg.StateDir, "soundcloud-token.json")
	if err := providers.SaveJSON(bTokPath, map[string]string{
		"client_id":          "app-id-b",
		"user_access_token":  "b-oauth-access",
		"user_refresh_token": "b-oauth-refresh",
	}); err != nil {
		t.Fatal(err)
	}
	linkPeerForTest(t, deckB, deckA, srvA.URL)

	w := copyTestRequest(deckB, http.MethodPost, "/v1/enginex/deck-share", `{"action":"pull","peer":"127.0.0.1","code":"TEST-CODE"}`, "127.0.0.1:1234", "")
	if w.Code != http.StatusOK {
		t.Fatalf("pull failed: %d %s", w.Code, w.Body.String())
	}
	var res struct {
		Summary deckShareSummary `json:"summary"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(res.Summary.Copied, "soundcloud") {
		t.Fatalf("summary reported \"soundcloud\" instead of app settings only: %+v", res.Summary.Copied)
	}
	// The receiving deck has its own OAuth login here, which it renews with its own
	// app credentials: the source deck's app settings are not copied over them
	// (second review; TestDeckSharePESoundCloudAppSettingsKeepReceiverLogin).
	if slices.Contains(res.Summary.Copied, "soundcloud (app settings)") {
		t.Fatalf("app settings copied over the credentials this deck renews its login with: %+v", res.Summary.Copied)
	}
	if !strings.Contains(strings.Join(res.Summary.Skipped, "\n"), "this deck keeps its own SoundCloud login") {
		t.Fatalf("expected the kept-login notice in %+v", res.Summary.Skipped)
	}
	if !strings.Contains(strings.Join(res.Summary.Skipped, "\n"), "soundcloud oauth") {
		t.Fatalf("expected skipped soundcloud oauth notice in %+v", res.Summary.Skipped)
	}
	rawBTok, err := os.ReadFile(bTokPath)
	if err != nil || !strings.Contains(string(rawBTok), "b-oauth-refresh") {
		t.Fatalf("B working SoundCloud OAuth token was deleted or clobbered (%v): %q", err, rawBTok)
	}
	rawBOwner, err := os.ReadFile(deckB.soundCloudOwnerPath())
	if err != nil {
		t.Fatal(err)
	}
	var gotOwner soundCloudOwner
	if err := json.Unmarshal(rawBOwner, &gotOwner); err != nil {
		t.Fatal(err)
	}
	if gotOwner.UserID != 22 || gotOwner.Username != "b-oauth" {
		t.Fatalf("B SoundCloud identity overwritten by A OAuth profile: %+v", gotOwner)
	}
	if gotOwner.ClientID != "app-id-b" || gotOwner.Secret != "app-sec-b" {
		t.Fatalf("B SoundCloud app credentials replaced: client id %q", gotOwner.ClientID)
	}
	var status uiSettings
	wUI := copyTestRequest(deckB, http.MethodGet, "/v1/enginex/ui", "", "127.0.0.1:1234", "")
	_ = json.Unmarshal(wUI.Body.Bytes(), &status)
	if slices.Contains(status.Sources, "soundcloud") {
		t.Fatalf("soundcloud was added to sources despite OAuth token skip: %v", status.Sources)
	}
}

func TestDeckShareReviewFixUndoIsolationWithSettingsCopy205(t *testing.T) {
	setupReceiver := func(t *testing.T) *Server {
		t.Helper()
		b, root := copyTestServer(t)
		oldScale := uiScaleEnvPath
		uiScaleEnvPath = filepath.Join(root, "ui-scale.env")
		t.Cleanup(func() { uiScaleEnvPath = oldScale })
		if err := os.WriteFile(filepath.Join(b.uiDir(), "settings.conf"),
			[]byte("# B baseline\nlang=en\nwaveform=denon\nuiScale=100\nsources=netease\nscope=netease\nwebdav=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := providers.SaveJSON(filepath.Join(b.cfg.StateDir, "netease-owner.json"), struct {
			Cookie string
			UserID int64
		}{"keep-ne", 55}); err != nil {
			t.Fatal(err)
		}
		rawNAS, _ := json.Marshal(nasFile{
			WebDAV: []savedServer{{ID: "b1", Name: "Keep Local DAV", URL: "http://192.168.100.10:8080/local/", Enabled: true}},
		})
		if err := os.WriteFile(b.nasConfigPath(), rawNAS, 0o600); err != nil {
			t.Fatal(err)
		}
		return b
	}

	makeDeckA := func(t *testing.T) (*Server, *httptest.Server) {
		t.Helper()
		a, _ := copyTestServer(t)
		if err := providers.SaveJSON(a.deezerOwnerPath(), deezerOwner{UserID: "101", ARL: "arl-a"}); err != nil {
			t.Fatal(err)
		}
		rawNAS, _ := json.Marshal(nasFile{
			WebDAV: []savedServer{{ID: "a1", Name: "A Extra DAV", URL: "http://192.168.100.20:8080/a/", Enabled: true}},
		})
		if err := os.WriteFile(a.nasConfigPath(), rawNAS, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(a.uiDir(), "settings.conf"), []byte("webdav=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(a)
		t.Cleanup(srv.Close)
		return a, srv
	}

	apply205 := func(t *testing.T, b *Server) {
		t.Helper()
		b.copyReceived = &copyBundle{
			Version:    1,
			ReceivedAt: time.Now(),
			Native:     map[string]json.RawMessage{"DisplayFileName": json.RawMessage(`{"type":1,"state":true}`)},
			UI:         map[string]json.RawMessage{"waveform": json.RawMessage(`"rgb"`), "uiScale": json.RawMessage(`85`)},
		}
		body := `{"action":"apply","confirmed":true,"playing":false,"bundleHash":"` + copyBundleHash(*b.copyReceived) + `","native":{"DisplayFileName":{"type":1,"state":false}},"entries":{"DisplayFileName":[]}}`
		if w := copyTestRequest(b, http.MethodPost, "/v1/enginex/settings-copy", body, "127.0.0.1:1234", ""); w.Code != http.StatusOK {
			t.Fatalf("#205 apply failed: %d %s", w.Code, w.Body.String())
		}
		if w := copyTestRequest(b, http.MethodPost, "/v1/enginex/settings-copy/prestart", `{}`, "127.0.0.1:1234", ""); w.Code != http.StatusOK {
			t.Fatalf("#205 prestart failed: %d %s", w.Code, w.Body.String())
		}
		fin := `{"action":"finish","id":"` + copyTestOpID(t, b) + `","native":{"DisplayFileName":{"type":1,"state":true}}}`
		if w := copyTestRequest(b, http.MethodPost, "/v1/enginex/settings-copy", fin, "127.0.0.1:1234", ""); w.Code != http.StatusOK {
			t.Fatalf("#205 finish failed: %d %s", w.Code, w.Body.String())
		}
	}

	undo205 := func(t *testing.T, b *Server) {
		t.Helper()
		if w := copyTestRequest(b, http.MethodPost, "/v1/enginex/settings-copy", `{"action":"undo","confirmed":true,"playing":false}`, "127.0.0.1:1234", ""); w.Code != http.StatusOK {
			t.Fatalf("#205 undo consent failed: %d %s", w.Code, w.Body.String())
		}
		if w := copyTestRequest(b, http.MethodPost, "/v1/enginex/settings-copy/prestart", `{}`, "127.0.0.1:1234", ""); w.Code != http.StatusOK {
			t.Fatalf("#205 undo prestart failed: %d %s", w.Code, w.Body.String())
		}
		fin := `{"action":"finish","id":"` + copyTestOpID(t, b) + `","native":{"DisplayFileName":{"type":1,"state":false}}}`
		if w := copyTestRequest(b, http.MethodPost, "/v1/enginex/settings-copy", fin, "127.0.0.1:1234", ""); w.Code != http.StatusOK {
			t.Fatalf("#205 undo finish failed: %d %s", w.Code, w.Body.String())
		}
	}

	readUI := func(t *testing.T, b *Server) uiSettings {
		t.Helper()
		var st uiSettings
		w := copyTestRequest(b, http.MethodGet, "/v1/enginex/ui", "", "127.0.0.1:1234", "")
		if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		return st
	}

	t.Run("DeckShare_then_205_then_DeckShareUndo_then_205Undo", func(t *testing.T) {
		a, srvA := makeDeckA(t)
		b := setupReceiver(t)
		linkPeerForTest(t, b, a, srvA.URL)

		if w := copyTestRequest(b, http.MethodPost, "/v1/enginex/deck-share", `{"action":"pull","peer":"127.0.0.1","code":"TEST-CODE"}`, "127.0.0.1:1234", ""); w.Code != http.StatusOK {
			t.Fatalf("deck share pull failed: %d %s", w.Code, w.Body.String())
		}
		apply205(t, b)

		if w := copyTestRequest(b, http.MethodPost, "/v1/enginex/deck-share", `{"action":"undo"}`, "127.0.0.1:1234", ""); w.Code != http.StatusOK {
			t.Fatalf("deck share undo failed: %d %s", w.Code, w.Body.String())
		}
		st := readUI(t, b)
		if st.Waveform != "rgb" || st.UIScale != 85 {
			t.Fatalf("deck share undo clobbered #205 preferences: waveform=%s uiScale=%d", st.Waveform, st.UIScale)
		}
		if slices.Contains(st.Sources, "deezer") || !slices.Contains(st.Sources, "netease") {
			t.Fatalf("unexpected sources after deck share undo: %v", st.Sources)
		}
		if _, err := os.Stat(b.deezerOwnerPath()); !os.IsNotExist(err) {
			t.Fatalf("deezer-owner.json remained after deck share undo")
		}
		if _, err := os.Stat(filepath.Join(b.cfg.StateDir, "netease-owner.json")); err != nil {
			t.Fatalf("existing netease-owner.json lost: %v", err)
		}

		undo205(t, b)
		st2 := readUI(t, b)
		if st2.Waveform != "denon" || st2.UIScale != 100 || !slices.Contains(st2.Sources, "netease") {
			t.Fatalf("state after #205 undo: %+v", st2)
		}
	})

	t.Run("205_then_DeckShare_then_205Undo_then_DeckShareUndo", func(t *testing.T) {
		a, srvA := makeDeckA(t)
		b := setupReceiver(t)
		linkPeerForTest(t, b, a, srvA.URL)

		apply205(t, b)
		if w := copyTestRequest(b, http.MethodPost, "/v1/enginex/deck-share", `{"action":"pull","peer":"127.0.0.1","code":"TEST-CODE"}`, "127.0.0.1:1234", ""); w.Code != http.StatusOK {
			t.Fatalf("deck share pull failed: %d %s", w.Code, w.Body.String())
		}
		undo205(t, b)
		st := readUI(t, b)
		if st.Waveform != "denon" || st.UIScale != 100 {
			t.Fatalf("#205 undo failed to restore prefs: waveform=%s uiScale=%d", st.Waveform, st.UIScale)
		}
		if !slices.Contains(st.Sources, "deezer") {
			t.Fatalf("#205 undo dropped copied deezer source: %v", st.Sources)
		}
		if w := copyTestRequest(b, http.MethodPost, "/v1/enginex/deck-share", `{"action":"undo"}`, "127.0.0.1:1234", ""); w.Code != http.StatusOK {
			t.Fatalf("deck share undo after #205 undo failed: %d %s", w.Code, w.Body.String())
		}
		st2 := readUI(t, b)
		if slices.Contains(st2.Sources, "deezer") || !slices.Contains(st2.Sources, "netease") || st2.Waveform != "denon" {
			t.Fatalf("state after second undo: %+v", st2)
		}
	})

	// Undo is per provider since the second review: the Deezer login the DJ changed
	// after the copy is left alone and named, the copied server still goes back.
	// Undo is refused only when everything changed
	// (TestDeckSharePEUndoRefusedWhenEverythingChanged).
	t.Run("EditedCopiedAccountIsKeptRestIsUndone", func(t *testing.T) {
		a, srvA := makeDeckA(t)
		b := setupReceiver(t)
		linkPeerForTest(t, b, a, srvA.URL)

		if w := copyTestRequest(b, http.MethodPost, "/v1/enginex/deck-share", `{"action":"pull","peer":"127.0.0.1","code":"TEST-CODE"}`, "127.0.0.1:1234", ""); w.Code != http.StatusOK {
			t.Fatalf("deck share pull failed: %d %s", w.Code, w.Body.String())
		}
		edited := deezerOwner{UserID: "999", ARL: "new-local-user-arl"}
		if err := providers.SaveJSON(b.deezerOwnerPath(), edited); err != nil {
			t.Fatal(err)
		}
		wUndo := copyTestRequest(b, http.MethodPost, "/v1/enginex/deck-share", `{"action":"undo"}`, "127.0.0.1:1234", "")
		if wUndo.Code != http.StatusOK || !strings.Contains(wUndo.Body.String(), `"kept":["deezer"]`) {
			t.Fatalf("undo with one copied account changed: %d %s, want 200 with kept [deezer]", wUndo.Code, wUndo.Body.String())
		}
		raw, _ := os.ReadFile(b.deezerOwnerPath())
		if !strings.Contains(string(raw), "new-local-user-arl") {
			t.Fatalf("undo overwrote the newer account: %s", raw)
		}
		rawNAS, _ := os.ReadFile(b.nasConfigPath())
		if strings.Contains(string(rawNAS), "A Extra DAV") || !strings.Contains(string(rawNAS), "Keep Local DAV") {
			t.Fatalf("servers after undo: %s", rawNAS)
		}
		if st := readUI(t, b); !slices.Contains(st.Sources, "deezer") || !slices.Contains(st.Sources, "netease") {
			t.Fatalf("the kept account lost its source switch: %v", st.Sources)
		}
	})

	// Deck share was never released: journals of 77048943 and bedace2d exist only on
	// test decks. They hold whole-file snapshots from before everything the DJ has
	// done since, so undo refuses them with a clear message, restores nothing and
	// removes them. A login and a server added afterwards and a later settings copy
	// (#205) all stay.
	for _, build := range []string{"77048943", "bedace2d"} {
		t.Run("OldJournalIsRefusedAndRestoresNothing/"+build, func(t *testing.T) {
			b := setupReceiver(t)
			settingsPath := filepath.Join(b.uiDir(), "settings.conf")
			settingsBefore, _ := os.ReadFile(settingsPath)
			nasBefore, _ := os.ReadFile(b.nasConfigPath())

			// What that build left behind after copying a Deezer login and a server.
			if err := providers.SaveJSON(b.deezerOwnerPath(), deezerOwner{UserID: "101", ARL: "arl-a"}); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(settingsPath, bytes.Replace(settingsBefore, []byte("sources=netease"), []byte("sources=netease,deezer"), 1), 0o600); err != nil {
				t.Fatal(err)
			}
			settingsSnap := copyFileSnapshot{Present: true, Mode: 0o600, Bytes: settingsBefore}
			files := map[string]copyFileSnapshot{
				b.deezerOwnerPath(): {Present: false},
				filepath.Join(b.cfg.StateDir, "spotify-token.json"): {Present: false},
				b.nasConfigPath(): {Present: true, Mode: 0o600, Bytes: nasBefore},
			}
			journal := map[string]any{
				"files":    files,
				"lastCopy": deckShareSummary{Peer: "192.168.100.20", Copied: []string{"deezer"}, WebDAV: []string{"A Extra DAV"}},
			}
			if build == "77048943" {
				// Whole files only, settings.conf among them.
				files[settingsPath] = settingsSnap
			} else {
				// Digests of what the copy wrote, and the settings fields it set.
				deezerNow, _ := os.ReadFile(b.deezerOwnerPath())
				journal["appliedFiles"] = map[string]any{b.deezerOwnerPath(): map[string]any{"present": true, "sha256": sha256HexBytes(deezerNow)}}
				journal["ui"] = map[string]any{"changed": true, "settingsBefore": settingsSnap, "addedSources": []string{"deezer"}}
			}
			raw, _ := json.Marshal(journal)
			if err := os.MkdirAll(b.copyDir(), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(b.deckShareUndoPath(), raw, 0o600); err != nil {
				t.Fatal(err)
			}

			// Since then: a Spotify login of the DJ's own, another server, and a
			// settings copy.
			if err := providers.SaveJSON(filepath.Join(b.cfg.StateDir, "spotify-token.json"), providers.Token{AccessToken: "dj-own", RefreshToken: "dj-own-refresh"}); err != nil {
				t.Fatal(err)
			}
			rawNAS, _ := json.Marshal(nasFile{WebDAV: []savedServer{
				{ID: "b1", Name: "Keep Local DAV", URL: "http://192.168.100.10:8080/local/", Enabled: true},
				{ID: "c1", Name: "A Extra DAV", URL: "http://192.168.100.20:8080/a/", Enabled: true},
				{ID: "d1", Name: "Added Later", URL: "http://192.168.100.30:8080/later/", Enabled: true},
			}})
			if err := os.WriteFile(b.nasConfigPath(), rawNAS, 0o600); err != nil {
				t.Fatal(err)
			}
			apply205(t, b)
			settingsNow, _ := os.ReadFile(settingsPath)

			w := copyTestRequest(b, http.MethodPost, "/v1/enginex/deck-share", `{"action":"undo"}`, "127.0.0.1:1234", "")
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "earlier test build") {
				t.Fatalf("undo of an old journal: %d %s, want 409 with the reason", w.Code, w.Body.String())
			}
			if raw, err := os.ReadFile(filepath.Join(b.cfg.StateDir, "spotify-token.json")); err != nil || !strings.Contains(string(raw), "dj-own") {
				t.Fatalf("the old journal deleted a login added after it (%v)", err)
			}
			if now, _ := os.ReadFile(b.nasConfigPath()); !bytes.Equal(now, rawNAS) {
				t.Fatalf("the old journal changed nas.json: %s", now)
			}
			if now, _ := os.ReadFile(settingsPath); !bytes.Equal(now, settingsNow) {
				t.Fatalf("the old journal changed settings.conf: %s", now)
			}
			if _, err := os.Stat(b.deezerOwnerPath()); err != nil {
				t.Fatalf("the old journal removed a login: %v", err)
			}
			if _, err := os.Stat(b.deckShareUndoPath()); !os.IsNotExist(err) {
				t.Fatalf("the old journal is still there after it was refused")
			}
			if st := copyTestRequest(b, http.MethodGet, "/v1/enginex/deck-share", "", "127.0.0.1:1234", ""); !strings.Contains(st.Body.String(), `"undo":false`) {
				t.Fatalf("status after the refusal: %s", st.Body.String())
			}

			undo205(t, b)
			if st := readUI(t, b); st.Waveform != "denon" || st.UIScale != 100 {
				t.Fatalf("state after #205 undo: waveform=%s uiScale=%d", st.Waveform, st.UIScale)
			}
		})
	}
}
