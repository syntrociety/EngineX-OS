package webui

// Regression tests for the findings of the second and third deck-share reviews
// (re-check of bedace2d, check of 43a4bde8). Every test here drives the deck through
// its HTTP routes and its files only, so the file also builds on those commits,
// where the tests for the findings made against them fail.

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/providers"
)

const pePullBody = `{"action":"pull","peer":"127.0.0.1","code":"TEST-CODE"}`

type pePullResult struct {
	Summary deckShareSummary `json:"summary"`
	Undo    bool             `json:"undo"`
}

func pePull(t *testing.T, b *Server) (int, pePullResult, string) {
	t.Helper()
	w := copyTestRequest(b, http.MethodPost, "/v1/enginex/deck-share", pePullBody, "127.0.0.1:1234", "")
	var out pePullResult
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out, w.Body.String()
}

func peUndo(t *testing.T, b *Server) (int, []string, string) {
	t.Helper()
	w := copyTestRequest(b, http.MethodPost, "/v1/enginex/deck-share", `{"action":"undo"}`, "127.0.0.1:1234", "")
	var out struct {
		Kept []string `json:"kept"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out.Kept, w.Body.String()
}

func peUI(t *testing.T, s *Server) uiSettings {
	t.Helper()
	var st uiSettings
	w := copyTestRequest(s, http.MethodGet, "/v1/enginex/ui", "", "127.0.0.1:1234", "")
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// peSetting is the value of one settings.conf key, "" when the key is not there.
func peSetting(t *testing.T, s *Server, key string) string {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(s.uiDir(), "settings.conf"))
	for _, line := range strings.Split(string(raw), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && k == key {
			return v
		}
	}
	return ""
}

func peHasUndo(t *testing.T, s *Server) bool {
	t.Helper()
	w := copyTestRequest(s, http.MethodGet, "/v1/enginex/deck-share", "", "127.0.0.1:1234", "")
	var st struct {
		Undo bool `json:"undo"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	return st.Undo
}

func peWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func peServers(t *testing.T, s *Server, list ...savedServer) {
	t.Helper()
	raw, _ := json.Marshal(nasFile{WebDAV: list})
	peWrite(t, s.nasConfigPath(), raw)
}

// peSource is a source deck with a Deezer login and one WebDAV server.
func peSource(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	a, _ := copyTestServer(t)
	if err := providers.SaveJSON(a.deezerOwnerPath(), deezerOwner{UserID: "101", ARL: "arl-a"}); err != nil {
		t.Fatal(err)
	}
	peServers(t, a, savedServer{ID: "a1", Name: "A DAV", URL: "http://192.168.100.20:8080/a/", Username: "dj", Password: "dav-pass-a", Enabled: true})
	peWrite(t, filepath.Join(a.uiDir(), "settings.conf"), []byte("webdav=1\n"))
	srv := httptest.NewServer(a)
	t.Cleanup(srv.Close)
	return a, srv
}

// peReceiver is a receiving deck with nothing of its own but TIDAL switched on.
func peReceiver(t *testing.T, source *Server, sourceURL string) *Server {
	t.Helper()
	b, _ := copyTestServer(t)
	peWrite(t, filepath.Join(b.uiDir(), "settings.conf"), []byte("lang=en\nsources=tidal\nscope=tidal\n"))
	linkPeerForTest(t, b, source, sourceURL)
	return b
}

// ---- Item 2: no offline guessing from what the receiving deck sends ----

// bedace2dClientProof is the proof bedace2d's receiving deck sent for a code. This is
// the arithmetic of a unit that pretends to be the source deck, written out here so
// that it does not depend on the code under test: such a unit made the X25519 key
// pair itself, so the code was the only thing it did not know.
func bedace2dClientProof(code string, shared []byte, challengeID string, clientPub, serverPub, clientNonce, serverNonce []byte, token string) []byte {
	sh := sha256.New()
	sh.Write([]byte("enginex-deck-share-salt-v2\x00"))
	sh.Write(clientNonce)
	sh.Write(serverNonce)
	codeKey, _ := pbkdf2.Key(sha256.New, normalizeAccessCode(code), sh.Sum(nil), 100000, 32)
	th := sha256.New()
	th.Write([]byte("enginex-deck-share-v2\x00"))
	th.Write([]byte(challengeID))
	th.Write([]byte{0})
	th.Write(clientPub)
	th.Write(serverPub)
	th.Write(clientNonce)
	th.Write(serverNonce)
	transcript := th.Sum(nil)
	authKey, _ := hkdf.Key(sha256.New, append(append([]byte{}, shared...), codeKey...), transcript, "enginex-deck-share-v2-client-auth", 32)
	mac := hmac.New(sha256.New, authKey)
	mac.Write(transcript)
	mac.Write([]byte("|client|" + token))
	return mac.Sum(nil)
}

// A unit that pretends to be the source deck, and does not know the code, answers the
// receiving deck as bedace2d's source deck did. On bedace2d the receiving deck then
// sent a proof from which that unit confirms the code among its guesses offline, with
// no limit on the number of guesses. Now the receiving deck sends no proof into that
// exchange at all; what it sends into the new exchange is covered by
// TestDeckSharePAKEImpersonatorTestsOneGuess.
func TestDeckSharePEImpersonatorCannotGuessOffline(t *testing.T) {
	impostor, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	challengeID := strings.Repeat("5a", 16)
	serverNonce := bytes.Repeat([]byte{0x33}, 32)
	var mu sync.Mutex
	var hello, proof map[string]string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		strs := map[string]string{}
		for k, v := range body {
			if sv, ok := v.(string); ok {
				strs[k] = sv
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/peer/decks":
			w.Header().Set("X-EngineX-Peer", "1")
			_, _ = w.Write([]byte(`{"decks":[]}`))
		case "/peer/deck-share/challenge":
			mu.Lock()
			hello = strs
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{
				"challengeId": challengeID,
				"serverPub":   base64.StdEncoding.EncodeToString(impostor.PublicKey().Bytes()),
				"serverNonce": hex.EncodeToString(serverNonce),
				"board":       "JP07",
			})
		case "/peer/deck-share/request":
			mu.Lock()
			proof = strs
			mu.Unlock()
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid access code"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()

	b := peReceiver(t, nil, fake.URL)
	if code, _, body := pePull(t, b); code == http.StatusOK {
		t.Fatalf("a pull from a unit that does not know the code succeeded: %s", body)
	}
	if _, err := os.Stat(b.deckShareUndoPath()); !os.IsNotExist(err) {
		t.Fatalf("a refused pull left a journal behind (%v)", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if proof == nil {
		return // nothing made from the code went into that exchange
	}
	clientPub, _ := base64.StdEncoding.DecodeString(hello["clientPub"])
	clientNonce, _ := hex.DecodeString(hello["clientNonce"])
	peerKey, err := ecdh.X25519().NewPublicKey(clientPub)
	if err != nil {
		t.Fatalf("the receiving deck answered the old exchange with a proof, and its key does not parse: %v", err)
	}
	shared, err := impostor.ECDH(peerKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, guess := range []string{"AAAA-AAAA", "ZZZZ-9999", "TEST-CODE", "QQQQ-QQQQ"} {
		want := bedace2dClientProof(guess, shared, challengeID, clientPub, impostor.PublicKey().Bytes(), clientNonce, serverNonce, proof["token"])
		if hex.EncodeToString(want) == proof["clientProof"] {
			t.Fatalf("a unit that only pretended to be the source deck confirmed the code %q offline, from the proof the receiving deck sent it", guess)
		}
	}
	t.Fatal("the receiving deck sent a proof into the old exchange")
}

// ---- Item 3: an app-settings-only SoundCloud copy ----

func TestDeckSharePESoundCloudAppSettingsKeepReceiverLogin(t *testing.T) {
	// The source deck is logged in to SoundCloud through OAuth: its login cannot
	// move (single-use refresh token), only its app credentials are in the bundle.
	a, _ := copyTestServer(t)
	if err := providers.SaveJSON(a.soundCloudOwnerPath(), soundCloudOwner{UserID: 11, Username: "a-oauth", ClientID: "app-id-a", Secret: "app-sec-a"}); err != nil {
		t.Fatal(err)
	}
	if err := providers.SaveJSON(filepath.Join(a.cfg.StateDir, "soundcloud-token.json"), map[string]string{
		"client_id": "app-id-a", "user_access_token": "a-oauth-access", "user_refresh_token": "a-oauth-refresh",
	}); err != nil {
		t.Fatal(err)
	}
	srvA := httptest.NewServer(a)
	defer srvA.Close()

	// SoundCloud renews a login only for the app it was given to.
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("client_id") != "app-id-b" ||
			r.Form.Get("client_secret") != "app-sec-b" || r.Form.Get("refresh_token") != "b-oauth-refresh" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"b-renewed-access","refresh_token":"b-renewed-refresh","expires_in":3600}`))
	}))
	defer tokenSrv.Close()

	t.Run("receiver with its own login", func(t *testing.T) {
		b := peReceiver(t, a, srvA.URL)
		b.soundCloudAuth.TokenURL = tokenSrv.URL
		if err := providers.SaveJSON(b.soundCloudOwnerPath(), soundCloudOwner{UserID: 22, Username: "b-oauth", ClientID: "app-id-b", Secret: "app-sec-b"}); err != nil {
			t.Fatal(err)
		}
		tokPath := filepath.Join(b.cfg.StateDir, "soundcloud-token.json")
		if err := providers.SaveJSON(tokPath, map[string]string{
			"client_id": "app-id-b", "user_access_token": "b-oauth-access", "user_refresh_token": "b-oauth-refresh",
		}); err != nil {
			t.Fatal(err)
		}
		b.soundCloudAuth.Reload()
		ownerBefore, _ := os.ReadFile(b.soundCloudOwnerPath())
		tokenBefore, _ := os.ReadFile(tokPath)

		code, res, body := pePull(t, b)
		if code != http.StatusOK {
			t.Fatalf("pull: %d %s", code, body)
		}
		var owner soundCloudOwner
		raw, _ := os.ReadFile(b.soundCloudOwnerPath())
		if err := json.Unmarshal(raw, &owner); err != nil {
			t.Fatal(err)
		}
		if owner.ClientID != "app-id-b" || owner.Secret != "app-sec-b" {
			t.Fatalf("the copy replaced the app credentials this deck renews its SoundCloud login with: client id %q", owner.ClientID)
		}
		if !bytes.Equal(raw, ownerBefore) {
			t.Fatalf("the copy rewrote this deck's SoundCloud owner file")
		}
		if now, _ := os.ReadFile(tokPath); !bytes.Equal(now, tokenBefore) {
			t.Fatalf("the copy touched this deck's SoundCloud login")
		}
		if slices.Contains(res.Summary.Copied, "soundcloud") || slices.Contains(res.Summary.Copied, "soundcloud (app settings)") {
			t.Fatalf("SoundCloud reported as copied although nothing of it was taken: %v", res.Summary.Copied)
		}
		if !strings.Contains(strings.Join(res.Summary.Skipped, "\n"), "this deck keeps its own SoundCloud login") {
			t.Fatalf("the summary does not say SoundCloud was left alone: %v", res.Summary.Skipped)
		}

		// The login still renews: the next token request goes out with this deck's
		// own app credentials and is accepted.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		tok, err := b.soundCloudAuth.UserToken(ctx, owner.ClientID, owner.Secret)
		if err != nil || tok != "b-renewed-access" || !b.soundCloudAuth.HasUser() {
			t.Fatalf("this deck's SoundCloud login did not renew after the copy: token %q, logged in %v, err %v", tok, b.soundCloudAuth.HasUser(), err)
		}
	})

	// soundcloud-token.json also caches the app's own token. That is the app, not
	// somebody's login: with no OAuth user there is nothing to keep, and the app
	// settings are copied.
	t.Run("a cached app token is not a login", func(t *testing.T) {
		b := peReceiver(t, a, srvA.URL)
		if err := providers.SaveJSON(b.soundCloudOwnerPath(), soundCloudOwner{ClientID: "app-id-b", Secret: "app-sec-b"}); err != nil {
			t.Fatal(err)
		}
		if err := providers.SaveJSON(filepath.Join(b.cfg.StateDir, "soundcloud-token.json"), map[string]string{
			"client_id": "app-id-b", "access_token": "app-access", "refresh_token": "app-refresh",
		}); err != nil {
			t.Fatal(err)
		}
		b.soundCloudAuth.Reload()
		code, res, body := pePull(t, b)
		if code != http.StatusOK || !slices.Contains(res.Summary.Copied, "soundcloud (app settings)") {
			t.Fatalf("the app settings were not copied to a deck without a SoundCloud user: %d %s", code, body)
		}
		var owner soundCloudOwner
		raw, _ := os.ReadFile(b.soundCloudOwnerPath())
		_ = json.Unmarshal(raw, &owner)
		if owner.ClientID != "app-id-a" || owner.Secret != "app-sec-a" {
			t.Fatalf("app settings after the copy: client id %q", owner.ClientID)
		}
		// Undo puts this deck's own app settings back.
		if code, kept, body := peUndo(t, b); code != http.StatusOK || len(kept) != 0 {
			t.Fatalf("undo: %d %s", code, body)
		}
		raw, _ = os.ReadFile(b.soundCloudOwnerPath())
		_ = json.Unmarshal(raw, &owner)
		if owner.ClientID != "app-id-b" || owner.Secret != "app-sec-b" {
			t.Fatalf("app settings after undo: client id %q", owner.ClientID)
		}
	})

	t.Run("receiver without a login takes the app settings", func(t *testing.T) {
		b := peReceiver(t, a, srvA.URL)
		code, res, body := pePull(t, b)
		if code != http.StatusOK || !slices.Contains(res.Summary.Copied, "soundcloud (app settings)") {
			t.Fatalf("pull: %d %s", code, body)
		}
		var owner soundCloudOwner
		raw, _ := os.ReadFile(b.soundCloudOwnerPath())
		_ = json.Unmarshal(raw, &owner)
		if owner.ClientID != "app-id-a" || owner.Secret != "app-sec-a" {
			t.Fatalf("app settings not copied to a deck without a SoundCloud login: %+v", owner.ClientID)
		}
	})
}

// ---- Undo: by account, not by file bytes ----

// peRenewToken does to a saved Spotify token what a renewal does: a new access
// token and expiry, everything else carried over (providers.Spotify.doTokenRequest).
func peRenewToken(t *testing.T, path, access string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tok := map[string]any{}
	if err := json.Unmarshal(raw, &tok); err != nil {
		t.Fatal(err)
	}
	tok["access_token"] = access
	tok["expiry"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	if err := providers.SaveJSON(path, tok); err != nil {
		t.Fatal(err)
	}
}

func peSpotifySource(t *testing.T, a *Server) {
	t.Helper()
	if err := providers.SaveJSON(a.spotifyTokenFilePath(), providers.Token{
		AccessToken: "sp-access-a", RefreshToken: "sp-refresh-a", ClientID: providers.SpotifyBuiltinClientID,
	}); err != nil {
		t.Fatal(err)
	}
}

// A copied login is still the copied account after the service renewed its token,
// and after the DJ logged in to the same account again: undo removes it. This is
// the Spotify-only case too: nothing else was copied, and undo still works.
func TestDeckSharePEUndoRemovesARenewedLogin(t *testing.T) {
	a, _ := copyTestServer(t)
	peSpotifySource(t, a)
	srvA := httptest.NewServer(a)
	defer srvA.Close()
	b := peReceiver(t, a, srvA.URL)

	code, res, body := pePull(t, b)
	if code != http.StatusOK || !slices.Equal(res.Summary.Copied, []string{"spotify"}) {
		t.Fatalf("pull: %d %s", code, body)
	}
	peRenewToken(t, b.spotifyTokenFilePath(), "sp-access-renewed")

	code, kept, body := peUndo(t, b)
	if code != http.StatusOK || len(kept) != 0 {
		t.Fatalf("undo of a Spotify-only copy after a renewal: %d %s, want 200 and nothing kept", code, body)
	}
	if _, err := os.Stat(b.spotifyTokenFilePath()); !os.IsNotExist(err) {
		t.Fatalf("the copied Spotify login is still there after undo (%v)", err)
	}
	if st := peUI(t, b); slices.Contains(st.Sources, "spotify") || !slices.Contains(st.Sources, "tidal") {
		t.Fatalf("sources after undo = %v", st.Sources)
	}
	if peHasUndo(t, b) {
		t.Fatal("the journal is still there after undo")
	}

	// Deezer: the DJ logged in to the same account again (a new ARL).
	if err := providers.SaveJSON(a.deezerOwnerPath(), deezerOwner{UserID: "101", ARL: "arl-a"}); err != nil {
		t.Fatal(err)
	}
	if code, _, body := pePull(t, b); code != http.StatusOK {
		t.Fatalf("second pull: %d %s", code, body)
	}
	if err := providers.SaveJSON(b.deezerOwnerPath(), deezerOwner{UserID: "101", ARL: "arl-after-logging-in-again"}); err != nil {
		t.Fatal(err)
	}
	peRenewToken(t, b.spotifyTokenFilePath(), "sp-access-renewed-again")
	if code, kept, body := peUndo(t, b); code != http.StatusOK || len(kept) != 0 {
		t.Fatalf("undo with the same accounts still logged in: %d %s", code, body)
	}
	if _, err := os.Stat(b.deezerOwnerPath()); !os.IsNotExist(err) {
		t.Fatalf("the copied Deezer account is still there after undo (%v)", err)
	}
	if _, err := os.Stat(b.spotifyTokenFilePath()); !os.IsNotExist(err) {
		t.Fatalf("the copied Spotify login is still there after undo (%v)", err)
	}
}

// A login the DJ replaced with another account after the copy is not the copy's any
// more: undo leaves it alone and names it, and what is still the copy's goes back.
// When nothing is the copy's any more, undo says so once and the journal is gone.
func TestDeckSharePEUndoKeepsALoginTheDJReplaced(t *testing.T) {
	a, srvA := peSource(t)
	peSpotifySource(t, a)
	b := peReceiver(t, a, srvA.URL)
	if code, _, body := pePull(t, b); code != http.StatusOK {
		t.Fatalf("pull: %d %s", code, body)
	}
	// Another Deezer account, and a Spotify login of the DJ's own (a new login has
	// no mark of the copy).
	if err := providers.SaveJSON(b.deezerOwnerPath(), deezerOwner{UserID: "999", ARL: "the-dj-logged-in"}); err != nil {
		t.Fatal(err)
	}
	if err := providers.SaveJSON(b.spotifyTokenFilePath(), providers.Token{AccessToken: "dj-own", RefreshToken: "dj-own-refresh", ClientID: providers.SpotifyBuiltinClientID}); err != nil {
		t.Fatal(err)
	}

	code, kept, body := peUndo(t, b)
	if code != http.StatusOK || !slices.Equal(kept, []string{"deezer", "spotify"}) {
		t.Fatalf("undo: %d %s, want 200 with kept [deezer spotify]", code, body)
	}
	if raw, _ := os.ReadFile(b.deezerOwnerPath()); !strings.Contains(string(raw), "the-dj-logged-in") {
		t.Fatalf("undo overwrote the DJ's Deezer login: %s", raw)
	}
	if raw, _ := os.ReadFile(b.spotifyTokenFilePath()); !strings.Contains(string(raw), "dj-own") {
		t.Fatalf("undo overwrote the DJ's Spotify login: %s", raw)
	}
	if raw, _ := os.ReadFile(b.nasConfigPath()); strings.Contains(string(raw), "A DAV") {
		t.Fatalf("the copied server is still there: %s", raw)
	}
	if st := peUI(t, b); !slices.Contains(st.Sources, "deezer") || !slices.Contains(st.Sources, "spotify") {
		t.Fatalf("a kept login lost its source switch: %v", st.Sources)
	}
	if peHasUndo(t, b) {
		t.Fatal("the journal is still there after undo")
	}

	// Only replaced logins left: undo keeps them, restores nothing, and is done.
	if err := os.Remove(b.deezerOwnerPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(a.nasConfigPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(a.spotifyTokenFilePath()); err != nil {
		t.Fatal(err)
	}
	if code, res, body := pePull(t, b); code != http.StatusOK || !slices.Equal(res.Summary.Copied, []string{"deezer"}) {
		t.Fatalf("pull of Deezer alone: %d %s", code, body)
	}
	if err := providers.SaveJSON(b.deezerOwnerPath(), deezerOwner{UserID: "999", ARL: "the-dj-logged-in"}); err != nil {
		t.Fatal(err)
	}
	code, kept, body = peUndo(t, b)
	if code != http.StatusOK || !slices.Equal(kept, []string{"deezer"}) || !strings.Contains(body, `"restored":false`) {
		t.Fatalf("undo with every copied login replaced: %d %s, want 200, kept [deezer], restored false", code, body)
	}
	if raw, _ := os.ReadFile(b.deezerOwnerPath()); !strings.Contains(string(raw), "the-dj-logged-in") {
		t.Fatalf("undo overwrote the DJ's login: %s", raw)
	}
	if peHasUndo(t, b) {
		t.Fatal("an undo with nothing left to take back keeps offering itself")
	}
}

// Copies add up: one undo takes back everything copied since the last one. A login
// this deck already has is reported as already here, not as copied again, and a
// pull that changes nothing says that nothing was copied and leaves the journal as
// it is.
func TestDeckSharePECopiesAddUpAndIdenticalLoginsAreNotCopied(t *testing.T) {
	a, srvA := peSource(t)
	b := peReceiver(t, a, srvA.URL)
	if code, res, body := pePull(t, b); code != http.StatusOK || !res.Undo || !slices.Equal(res.Summary.Copied, []string{"deezer"}) {
		t.Fatalf("first pull: %d %s", code, body)
	}
	first, err := os.ReadFile(b.deckShareUndoPath())
	if err != nil {
		t.Fatal(err)
	}

	// The same again: nothing is copied.
	code, res, body := pePull(t, b)
	if code != http.StatusOK {
		t.Fatalf("second pull: %d %s", code, body)
	}
	if len(res.Summary.Copied) != 0 || len(res.Summary.WebDAV) != 0 || len(res.Summary.NAS) != 0 {
		t.Fatalf("a pull that changed nothing reports something as copied: %s", body)
	}
	skipped := strings.Join(res.Summary.Skipped, "\n")
	if !strings.Contains(skipped, "deezer (already on this deck)") || !strings.Contains(skipped, "A DAV (already on this deck)") {
		t.Fatalf("the summary does not say what was already here: %v", res.Summary.Skipped)
	}
	if now, _ := os.ReadFile(b.deckShareUndoPath()); !bytes.Equal(now, first) {
		t.Fatalf("a pull that changed nothing rewrote the journal")
	}
	if !res.Undo {
		t.Fatalf("the reply says there is nothing to undo: %s", body)
	}

	// The source deck logs in to NetEase; the next copy brings that alone.
	if err := providers.SaveJSON(filepath.Join(a.cfg.StateDir, "netease-owner.json"), struct {
		Cookie string
		UserID int64
	}{"MUSIC_U=ne-a;", 77}); err != nil {
		t.Fatal(err)
	}
	code, res, body = pePull(t, b)
	if code != http.StatusOK || !slices.Equal(res.Summary.Copied, []string{"netease"}) {
		t.Fatalf("third pull: %d %s, want netease alone under copied", code, body)
	}

	// The source deck has nothing to share any more: still nothing lost.
	for _, p := range []string{a.deezerOwnerPath(), a.nasConfigPath(), filepath.Join(a.cfg.StateDir, "netease-owner.json")} {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	if code, res, body := pePull(t, b); code != http.StatusOK || len(res.Summary.Copied) != 0 || !res.Undo {
		t.Fatalf("pull from a deck with nothing to share: %d %s", code, body)
	}

	// One undo takes back all of it.
	if code, kept, body := peUndo(t, b); code != http.StatusOK || len(kept) != 0 {
		t.Fatalf("undo: %d %s", code, body)
	}
	for _, p := range []string{b.deezerOwnerPath(), filepath.Join(b.cfg.StateDir, "netease-owner.json")} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s is still there after undo (%v)", filepath.Base(p), err)
		}
	}
	if raw, _ := os.ReadFile(b.nasConfigPath()); strings.Contains(string(raw), "A DAV") {
		t.Fatalf("the copied server is still there: %s", raw)
	}
	// Nothing but the copies touched settings.conf: it is back byte for byte.
	if now, _ := os.ReadFile(filepath.Join(b.uiDir(), "settings.conf")); string(now) != "lang=en\nsources=tidal\nscope=tidal\n" {
		t.Fatalf("settings.conf after undo: %q", now)
	}
	if peHasUndo(t, b) {
		t.Fatal("the journal is still there after undo")
	}
}

// Servers are undone one by one, by address and credentials: a server the DJ added
// after the copy stays, one of the copied servers he changed stays and is named,
// and the copied server he did not touch goes.
func TestDeckSharePEUndoServersOneByOne(t *testing.T) {
	a, _ := copyTestServer(t)
	peServers(t, a,
		savedServer{ID: "a1", Name: "Booth", URL: "http://192.168.100.20:8080/booth/", Username: "dj", Password: "p1", Enabled: true},
		savedServer{ID: "a2", Name: "Office", URL: "http://192.168.100.21:8080/office/", Username: "dj", Password: "p2", Enabled: true},
	)
	peWrite(t, filepath.Join(a.uiDir(), "settings.conf"), []byte("webdav=1\n"))
	srvA := httptest.NewServer(a)
	defer srvA.Close()
	b := peReceiver(t, a, srvA.URL)
	peWrite(t, filepath.Join(b.uiDir(), "settings.conf"), []byte("lang=en\nsources=tidal\nscope=tidal\nwebdav=1\n"))
	peServers(t, b, savedServer{ID: "b1", Name: "Mine", URL: "http://192.168.100.10:8080/mine/", Enabled: true})

	code, res, body := pePull(t, b)
	if code != http.StatusOK || !slices.Equal(res.Summary.WebDAV, []string{"Booth", "Office"}) {
		t.Fatalf("pull: %d %s", code, body)
	}
	var f nasFile
	raw, _ := os.ReadFile(b.nasConfigPath())
	if err := json.Unmarshal(raw, &f); err != nil || len(f.WebDAV) != 3 {
		t.Fatalf("nas.json after the pull: %s", raw)
	}
	for i := range f.WebDAV {
		if f.WebDAV[i].Name == "Office" {
			f.WebDAV[i].Password = "the-dj-changed-it"
		}
	}
	f.WebDAV = append(f.WebDAV, savedServer{ID: "b2", Name: "Added Later", URL: "http://192.168.100.30:8080/later/", Enabled: true})
	peServers(t, b, f.WebDAV...)

	code, kept, body := peUndo(t, b)
	if code != http.StatusOK || !slices.Equal(kept, []string{"Office"}) {
		t.Fatalf("undo: %d %s, want 200 with kept [Office]", code, body)
	}
	raw, _ = os.ReadFile(b.nasConfigPath())
	now := string(raw)
	if strings.Contains(now, "Booth") {
		t.Fatalf("the untouched copied server is still there: %s", now)
	}
	for _, want := range []string{"Mine", "Added Later", "the-dj-changed-it"} {
		if !strings.Contains(now, want) {
			t.Fatalf("undo lost %q: %s", want, now)
		}
	}
}

// The journal never stands in the way of the next pull, however large the files it
// has to remember, and neither does a large file a copy wrote.
func TestDeckSharePEBigJournalNeverBlocksTheNextPull(t *testing.T) {
	links := func(n int, tag string) []byte {
		items := []string{}
		for i := 0; i < n; i++ {
			items = append(items, `"https://open.spotify.com/playlist/`+tag+strings.Repeat("x", 46)+`"`)
		}
		return []byte("[" + strings.Join(items, ",") + "]")
	}
	for _, tc := range []struct {
		name         string
		theirs, mine int
	}{
		// 0.85 MiB of this deck's own, which the journal has to hold to put it
		// back: more than 1 MiB once it is in the journal.
		{"this deck's own large file is in the journal", 100, 10500},
		// More than 1 MiB written by the copy itself.
		{"the copy wrote a large file", 13000, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := copyTestServer(t)
			peSpotifySource(t, a)
			theirs := links(tc.theirs, "a")
			peWrite(t, filepath.Join(a.cfg.StateDir, "spotify-links.json"), theirs)
			srvA := httptest.NewServer(a)
			defer srvA.Close()

			b := peReceiver(t, a, srvA.URL)
			mine := links(tc.mine, "b")
			peWrite(t, filepath.Join(b.cfg.StateDir, "spotify-links.json"), mine)
			if err := providers.SaveJSON(b.spotifyTokenFilePath(), providers.Token{AccessToken: "dj-own", RefreshToken: "dj-own-refresh", ClientID: providers.SpotifyBuiltinClientID}); err != nil {
				t.Fatal(err)
			}
			ownToken, _ := os.ReadFile(b.spotifyTokenFilePath())

			if code, _, body := pePull(t, b); code != http.StatusOK {
				t.Fatalf("first pull: %d %s", code, body)
			}
			if now, _ := os.ReadFile(filepath.Join(b.cfg.StateDir, "spotify-links.json")); !bytes.Equal(now, theirs) {
				t.Fatalf("the links did not arrive (%d bytes)", len(now))
			}
			journal, err := os.Stat(b.deckShareUndoPath())
			if err != nil {
				t.Fatal(err)
			}
			if code, _, body := pePull(t, b); code != http.StatusOK {
				t.Fatalf("the pull after a large copy failed (journal %d bytes, copied file %d bytes): %d %s", journal.Size(), len(theirs), code, body)
			}
			if code, kept, body := peUndo(t, b); code != http.StatusOK || len(kept) != 0 {
				t.Fatalf("undo: %d %s", code, body)
			}
			if now, _ := os.ReadFile(filepath.Join(b.cfg.StateDir, "spotify-links.json")); !bytes.Equal(now, mine) {
				t.Fatalf("this deck's own links did not come back (%d bytes)", len(now))
			}
			if now, _ := os.ReadFile(b.spotifyTokenFilePath()); !bytes.Equal(now, ownToken) {
				t.Fatalf("this deck's own Spotify login did not come back: %s", now)
			}
		})
	}
}

// A pull cut off by a power loss is rolled back when the deck starts again, from a
// file of its own; the journal of the copies before it is not involved. Without a
// restart the next pull rolls it back first.
func TestDeckSharePEInterruptedPullIsRolledBack(t *testing.T) {
	a, srvA := peSource(t)
	b := peReceiver(t, a, srvA.URL)
	if code, _, body := pePull(t, b); code != http.StatusOK {
		t.Fatalf("first pull: %d %s", code, body)
	}
	journal, err := os.ReadFile(b.deckShareUndoPath())
	if err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(b.uiDir(), "settings.conf")
	pendingPath := filepath.Join(b.copyDir(), "deck-share-pending.json")
	settingsNow, _ := os.ReadFile(settingsPath)
	deezerNow, _ := os.ReadFile(b.deezerOwnerPath())
	cutOff := func() {
		t.Helper()
		pending, _ := json.Marshal(map[string]any{
			"version":  2,
			"journal":  sha256HexBytes(journal),
			"files":    map[string]copyFileSnapshot{b.deezerOwnerPath(): {Present: true, Mode: 0o600, Bytes: deezerNow}},
			"settings": copyFileSnapshot{Present: true, Mode: 0o600, Bytes: settingsNow},
		})
		peWrite(t, pendingPath, pending)
		if err := providers.SaveJSON(b.deezerOwnerPath(), deezerOwner{UserID: "202", ARL: "half-written"}); err != nil {
			t.Fatal(err)
		}
		peWrite(t, settingsPath, []byte("lang=en\nsources=tidal,deezer,netease\n"))
	}
	rolledBack := func(when string) {
		t.Helper()
		if now, _ := os.ReadFile(b.deezerOwnerPath()); !bytes.Equal(now, deezerNow) {
			t.Fatalf("%s: the interrupted pull was not rolled back: %s", when, now)
		}
		if now, _ := os.ReadFile(settingsPath); !bytes.Equal(now, settingsNow) {
			t.Fatalf("%s: settings.conf was not rolled back: %s", when, now)
		}
		if _, err := os.Stat(pendingPath); !os.IsNotExist(err) {
			t.Fatalf("%s: the pending file is still there", when)
		}
		if now, _ := os.ReadFile(b.deckShareUndoPath()); !bytes.Equal(now, journal) {
			t.Fatalf("%s: the journal of the earlier copy changed", when)
		}
	}

	cutOff()
	restarted := New(Config{UIDir: b.uiDir(), StateDir: b.cfg.StateDir, MediaRoot: b.cfg.MediaRoot, AccessToken: "TEST-CODE"}, nil)
	restarted.Close()
	rolledBack("after a restart")

	cutOff()
	code, res, body := pePull(t, b)
	if code != http.StatusOK || len(res.Summary.Copied) != 0 {
		t.Fatalf("a pull after a cut-off one: %d %s, want 200 with nothing new copied", code, body)
	}
	rolledBack("at the next pull")

	// A pull that had written its journal was complete: only the pending file was
	// left. Nothing is rolled back then.
	cutOff()
	stale, _ := os.ReadFile(pendingPath)
	peWrite(t, pendingPath, bytes.Replace(stale, []byte(sha256HexBytes(journal)), []byte(strings.Repeat("0", 64)), 1))
	if code, _, body := pePull(t, b); code != http.StatusOK {
		t.Fatalf("pull: %d %s", code, body)
	}
	if now, _ := os.ReadFile(settingsPath); bytes.Equal(now, settingsNow) {
		t.Fatalf("a pull that was complete was rolled back")
	}
	if _, err := os.Stat(pendingPath); !os.IsNotExist(err) {
		t.Fatalf("the pending file of a complete pull is still there")
	}
}

// ---- A server the receiving deck already has ----

func TestDeckSharePEServerAlreadyOnReceiver(t *testing.T) {
	a, _ := copyTestServer(t)
	shared := savedServer{ID: "a1", Name: "Club NAS", URL: "http://192.168.100.20:8080/music/", Username: "dj", Password: "same-pass", Enabled: true}
	peServers(t, a, shared)
	peWrite(t, filepath.Join(a.uiDir(), "settings.conf"), []byte("webdav=1\n"))
	srvA := httptest.NewServer(a)
	defer srvA.Close()

	b := peReceiver(t, a, srvA.URL)
	peWrite(t, filepath.Join(b.uiDir(), "settings.conf"), []byte("lang=en\nsources=tidal\nscope=tidal\nwebdav=1\n"))
	mine := shared
	mine.ID = "b7"
	peServers(t, b, mine)
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(b.nasConfigPath(), old, old); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(b.nasConfigPath())

	code, res, body := pePull(t, b)
	if code != http.StatusOK {
		t.Fatalf("pull: %d %s", code, body)
	}
	if len(res.Summary.WebDAV) != 0 || len(res.Summary.NAS) != 0 {
		t.Fatalf("a server this deck already had is reported as copied: %s", body)
	}
	if !strings.Contains(strings.Join(res.Summary.Skipped, "\n"), "Club NAS (already on this deck)") {
		t.Fatalf("the summary does not say the server was already here: %v", res.Summary.Skipped)
	}
	st, err := os.Stat(b.nasConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if now, _ := os.ReadFile(b.nasConfigPath()); !bytes.Equal(now, before) || !st.ModTime().Equal(old) {
		t.Fatalf("nas.json was rewritten for a server that did not change (mtime %s)", st.ModTime())
	}
	if res.Undo || peHasUndo(t, b) {
		t.Fatalf("a pull that changed nothing offers an undo: %s", body)
	}

	// With WebDAV switched off on this deck the copy switches it on, as it does for a
	// server it adds, and undo switches it off again. The server itself is untouched.
	peWrite(t, filepath.Join(b.uiDir(), "settings.conf"), []byte("lang=en\nsources=tidal\nscope=tidal\nwebdav=0\n"))
	code, res, body = pePull(t, b)
	if code != http.StatusOK || len(res.Summary.WebDAV) != 0 {
		t.Fatalf("pull with WebDAV off: %d %s", code, body)
	}
	if peSetting(t, b, "webdav") != "1" {
		t.Fatalf("the copy left WebDAV off for a server this deck already has (webdav=%q)", peSetting(t, b, "webdav"))
	}
	if !strings.Contains(strings.Join(res.Summary.Skipped, "\n"), "Club NAS (already on this deck, WebDAV switched on)") || !res.Undo {
		t.Fatalf("the summary does not say WebDAV was switched on, or no undo: %s", body)
	}
	if now, _ := os.ReadFile(b.nasConfigPath()); !bytes.Equal(now, before) {
		t.Fatalf("nas.json changed: %s", now)
	}
	if code, kept, body := peUndo(t, b); code != http.StatusOK || len(kept) != 0 {
		t.Fatalf("undo: %d %s", code, body)
	}
	if peSetting(t, b, "webdav") != "0" {
		t.Fatalf("undo left WebDAV on (webdav=%q)", peSetting(t, b, "webdav"))
	}
	if now, _ := os.ReadFile(b.nasConfigPath()); !bytes.Equal(now, before) {
		t.Fatalf("undo changed a server that was never copied: %s", now)
	}

	// The same server with a new password is a change, and is copied.
	peWrite(t, filepath.Join(b.uiDir(), "settings.conf"), []byte("lang=en\nsources=tidal\nscope=tidal\nwebdav=1\n"))
	changed := shared
	changed.Password = "new-pass"
	peServers(t, a, changed)
	code, res, body = pePull(t, b)
	if code != http.StatusOK || !slices.Contains(res.Summary.WebDAV, "Club NAS") || !res.Undo {
		t.Fatalf("pull after the password changed: %d %s", code, body)
	}
	if now, _ := os.ReadFile(b.nasConfigPath()); !strings.Contains(string(now), "new-pass") || !strings.Contains(string(now), `"b7"`) {
		t.Fatalf("the server's new password did not arrive, or its identity here changed: %s", now)
	}
	// Undo puts this deck's own entry back, password and all.
	if code, kept, body := peUndo(t, b); code != http.StatusOK || len(kept) != 0 {
		t.Fatalf("undo of the password change: %d %s", code, body)
	}
	if now, _ := os.ReadFile(b.nasConfigPath()); !strings.Contains(string(now), "same-pass") || strings.Contains(string(now), "new-pass") {
		t.Fatalf("this deck's own server entry did not come back: %s", now)
	}
}
