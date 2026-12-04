package providers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Token.LoginID stays with one login through its renewals and is gone with a new
// login. Deck share relies on both: undo removes a copied login that Spotify has
// renewed, and never one the DJ made afterwards.
func TestSpotifyLoginIDFollowsRenewalsNotNewLogins(t *testing.T) {
	var grants []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		grants = append(grants, r.Form.Get("grant_type"))
		if r.Form.Get("login_id") != "" {
			t.Errorf("the mark was sent to Spotify")
		}
		w.Header().Set("Content-Type", "application/json")
		// A rotated refresh token, as some grants get, and no word about the mark.
		_, _ = w.Write([]byte(`{"access_token":"access-` + r.Form.Get("grant_type") + `","refresh_token":"rotated","expires_in":3600,"login_id":"from-the-server"}`))
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "spotify-token.json")
	saved := func() Token {
		t.Helper()
		var tok Token
		raw, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(raw, &tok) != nil {
			t.Fatalf("token file: %v", err)
		}
		return tok
	}
	expired := Token{AccessToken: "old", RefreshToken: "refresh-1", ClientID: "fixture-client", Expiry: time.Now().Add(-time.Hour), LoginID: "copied-login"}
	if err := SaveJSON(path, expired); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// A renewal: the login is the same one.
	s := &Spotify{ClientID: "fixture-client", AccountsURL: srv.URL, TokenPath: path, Token: expired}
	if _, err := s.authorization(ctx); err != nil {
		t.Fatalf("renewal: %v", err)
	}
	if got := saved(); got.AccessToken != "access-refresh_token" || got.RefreshToken != "rotated" || got.LoginID != "copied-login" {
		t.Fatalf("after a renewal: access %q, refresh %q, mark %q; want the mark kept", got.AccessToken, got.RefreshToken, got.LoginID)
	}

	// A new login over it: not the copied login any more.
	if err := s.CompletePKCE(ctx, "code", "verifier", "http://127.0.0.1/callback"); err != nil {
		t.Fatalf("new login: %v", err)
	}
	if got := saved(); got.AccessToken != "access-authorization_code" || got.LoginID != "" {
		t.Fatalf("after a new login: access %q, mark %q; want no mark", got.AccessToken, got.LoginID)
	}
	if len(grants) != 2 {
		t.Fatalf("token requests: %v", grants)
	}
}
