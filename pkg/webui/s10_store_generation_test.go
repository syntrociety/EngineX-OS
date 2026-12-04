package webui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// #336 S10, re-plan after the batch-8 PE re-check. The class behind the findings of all
// three rounds: the gateway decided on one generation of tidal-auth.json and acted on
// whatever was at the path when it acted. A re-pair installs a fresh file from outside by
// rename, which the gateway's mutex cannot see, so a fresh login could be deleted (a
// refused old grant), overwritten (the pair of a rotated old grant) or rolled back (a
// captured field merged into the file read earlier).
//
// Here TIDAL answers for the old grant, refusing it or rotating it, and a fresh login is
// installed at every point of the gateway's store change: while TIDAL is still answering,
// after the gateway opened the old file ("opened", the re-check's schedule), after it
// decided ("decided") and while the path is empty between the two steps ("taken"). The
// answer is about a login that is no longer the stored one: Engine gets the temporary
// 503, never the 401 that logs it out, and the fresh login is byte for byte as installed.
func TestS10StoreChangeAppliesOnlyToTheGenerationRead(t *testing.T) {
	const (
		oldPair   = `{"accessToken":"fixture-access","refreshToken":"fixture-refresh"}`
		freshPair = `{"accessToken":"fresh-access","refreshToken":"fresh-refresh"}`
	)
	for _, route := range []string{"api", "grant"} {
		for _, answer := range []string{"refused", "rotated"} {
			for _, when := range []string{"upstream", "opened", "decided", "taken"} {
				t.Run(route+"/"+answer+"/"+when, func(t *testing.T) {
					dir := t.TempDir()
					f := filepath.Join(dir, "tidal-auth.json")
					if err := os.WriteFile(f, []byte(oldPair), 0600); err != nil {
						t.Fatal(err)
					}
					installFresh := func() {
						tmp := filepath.Join(dir, "re-pair.tmp")
						if err := os.WriteFile(tmp, []byte(freshPair), 0600); err != nil {
							t.Error(err)
						}
						if err := os.Rename(tmp, f); err != nil {
							t.Error(err)
						}
					}
					var grants, freshCalls atomic.Int32
					var answered, installed atomic.Bool
					authStoreStepHook = func(step string) {
						// Only the store change that follows TIDAL's answer is of interest.
						if step == when && answered.Load() && installed.CompareAndSwap(false, true) {
							installFresh()
						}
					}
					defer func() { authStoreStepHook = nil }()
					up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						if strings.HasSuffix(r.URL.Path, "/oauth2/token") {
							grants.Add(1)
							if when == "upstream" && installed.CompareAndSwap(false, true) {
								installFresh()
							}
							answered.Store(true)
							if answer == "refused" {
								w.WriteHeader(http.StatusBadRequest)
								io.WriteString(w, `{"error":"invalid_grant"}`)
								return
							}
							io.WriteString(w, `{"access_token":"rotated-access","refresh_token":"rotated-refresh"}`)
							return
						}
						if r.Header.Get("Authorization") == "Bearer fresh-access" {
							freshCalls.Add(1)
							io.WriteString(w, `{}`)
							return
						}
						w.WriteHeader(http.StatusUnauthorized)
						io.WriteString(w, `{"status":401,"subStatus":6001}`)
					}))
					defer up.Close()
					s := New(Config{StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil)
					defer s.Close()
					app := httptest.NewServer(s)
					defer app.Close()
					uiPost(t, app.URL, "scope=tidal")

					req, _ := http.NewRequest(http.MethodGet, app.URL+"/v1/sessions", nil)
					req.Header.Set("Authorization", "Bearer fixture-access")
					if route == "grant" {
						v := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"fixture-refresh"}}
						req, _ = http.NewRequest(http.MethodPost, app.URL+"/au/oauth2/token", strings.NewReader(v.Encode()))
						req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					}
					res, err := app.Client().Do(req)
					if err != nil {
						t.Fatal(err)
					}
					res.Body.Close()

					if !installed.Load() {
						t.Fatalf("the store change never reached the step %q, so no fresh login was installed (HTTP %d)", when, res.StatusCode)
					}
					if res.StatusCode != http.StatusServiceUnavailable {
						t.Errorf("TIDAL %s the old grant and a fresh login arrived at %q: HTTP %d, want 503", answer, when, res.StatusCode)
					}
					if n := grants.Load(); n != 1 {
						t.Errorf("TIDAL saw the grant %d times, want once", n)
					}
					if b, err := os.ReadFile(f); err != nil || string(b) != freshPair {
						t.Errorf("the fresh login was lost or changed: %q (%v), want %q", b, err, freshPair)
					}
					if _, err := os.Lstat(filepath.Join(dir, "tidal-refresh-uncertain")); !os.IsNotExist(err) {
						t.Errorf("the old grant left its in-flight marker behind: %v", err)
					}
					left, _ := filepath.Glob(filepath.Join(dir, ".tidal-auth*"))
					if len(left) != 0 {
						t.Errorf("the store change left files behind: %v", left)
					}
					// The fresh login keeps working: Engine's next request goes out with it.
					next, _ := http.NewRequest(http.MethodGet, app.URL+"/v1/sessions", nil)
					next.Header.Set("Authorization", "Bearer fixture-access")
					nres, err := app.Client().Do(next)
					if err != nil {
						t.Fatal(err)
					}
					nres.Body.Close()
					if nres.StatusCode != http.StatusOK || freshCalls.Load() != 1 || grants.Load() != 1 {
						t.Errorf("after that the fresh login gave HTTP %d (%d calls with it, %d grants), want 200, 1, 1",
							nres.StatusCode, freshCalls.Load(), grants.Load())
					}
				})
			}
		}
	}
}

// A field captured from an Engine request is merged into the login that is stored when the
// merge is written, not into the one read before a re-pair replaced it.
func TestS10CapturedFieldIsMergedIntoTheGenerationReplaced(t *testing.T) {
	for _, when := range []string{"opened", "decided", "taken"} {
		t.Run(when, func(t *testing.T) {
			dir := t.TempDir()
			f := filepath.Join(dir, "tidal-auth.json")
			if err := os.WriteFile(f, []byte(`{"accessToken":"fixture-access","refreshToken":"fixture-refresh"}`), 0600); err != nil {
				t.Fatal(err)
			}
			s := New(Config{StateDir: dir, UIDir: t.TempDir()}, nil)
			defer s.Close()
			var installed atomic.Bool
			authStoreStepHook = func(step string) {
				if step == when && installed.CompareAndSwap(false, true) {
					tmp := filepath.Join(dir, "re-pair.tmp")
					if err := os.WriteFile(tmp, []byte(`{"accessToken":"fresh-access","refreshToken":"fresh-refresh"}`), 0600); err != nil {
						t.Error(err)
					}
					if err := os.Rename(tmp, f); err != nil {
						t.Error(err)
					}
				}
			}
			defer func() { authStoreStepHook = nil }()
			if err := s.tidal.updateRealAuth(tidalAuth{ClientID: "engine-client"}, true); err != nil {
				t.Fatal(err)
			}
			if !installed.Load() {
				t.Fatalf("the store change never reached the step %q", when)
			}
			var got tidalAuth
			b, err := os.ReadFile(f)
			if err != nil || json.Unmarshal(b, &got) != nil {
				t.Fatalf("stored login unreadable: %q %v", b, err)
			}
			if got.AccessToken != "fresh-access" || got.RefreshToken != "fresh-refresh" {
				t.Errorf("the captured field was written over the fresh login: %q", b)
			}
			if got.ClientID != "engine-client" {
				t.Errorf("the captured field is missing from the stored login: %q", b)
			}
			if a := s.tidal.realAuth(); a.AccessToken != got.AccessToken || a.RefreshToken != got.RefreshToken || a.ClientID != got.ClientID {
				t.Errorf("the gateway's cached login %+v is not the stored one %q", a, b)
			}
		})
	}
}
