package webui

import (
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

// #336 S10, batch-8 re-check: TIDAL refuses a refresh grant with invalid_grant, but while
// it was deciding, tidal-auth.json changed: a new pairing wrote a fresh pair, or the file
// became unreadable. The refusal is about the old grant, so it must not reach Engine as
// the 401 that logs the deck out of a login that still works. Only a refusal of the grant
// that is still stored (or of a grant when no refresh grant is stored) stays a 401.
func TestS10RefusedGrantLogsOutOnlyTheStoredLogin(t *testing.T) {
	const (
		oldPair   = `{"accessToken":"fixture-access","refreshToken":"fixture-refresh"}`
		freshPair = `{"accessToken":"fresh-access","refreshToken":"fresh-refresh"}`
		noRefresh = `{"accessToken":"other-access"}`
	)
	type want struct {
		status int
		store  string // "" means the file must be gone
	}
	wants := map[string]want{
		"fresh":      {http.StatusServiceUnavailable, freshPair},
		"unreadable": {http.StatusServiceUnavailable, "<directory>"},
		"same":       {http.StatusUnauthorized, ""},
		"norefresh":  {http.StatusUnauthorized, noRefresh},
	}
	for _, route := range []string{"api", "grant"} {
		for _, replacement := range []string{"fresh", "unreadable", "same", "norefresh"} {
			t.Run(route+"_"+replacement, func(t *testing.T) {
				dir := t.TempDir()
				f := filepath.Join(dir, "tidal-auth.json")
				if err := os.WriteFile(f, []byte(oldPair), 0600); err != nil {
					t.Fatal(err)
				}
				replace := func(content string) {
					tmp := f + ".new"
					if err := os.WriteFile(tmp, []byte(content), 0600); err != nil {
						t.Error(err)
					}
					if err := os.Rename(tmp, f); err != nil {
						t.Error(err)
					}
				}
				var grants, freshCalls atomic.Int32
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if strings.HasSuffix(r.URL.Path, "/oauth2/token") {
						grants.Add(1)
						// The store changes after TIDAL has the grant and before it answers.
						switch replacement {
						case "fresh":
							replace(freshPair)
						case "norefresh":
							replace(noRefresh)
						case "unreadable":
							if err := os.Rename(f, f+".previous"); err != nil {
								t.Error(err)
							}
							if err := os.Mkdir(f, 0700); err != nil {
								t.Error(err)
							}
						}
						w.WriteHeader(http.StatusBadRequest)
						io.WriteString(w, `{"error":"invalid_grant"}`)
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

				request := func() int {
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
					return res.StatusCode
				}

				w := wants[replacement]
				if got := request(); got != w.status {
					t.Errorf("TIDAL refused the old grant, store then %q: HTTP %d, want %d", replacement, got, w.status)
				}
				if n := grants.Load(); n != 1 {
					t.Errorf("TIDAL saw the grant %d times, want once", n)
				}
				switch w.store {
				case "":
					if _, err := os.Lstat(f); !os.IsNotExist(err) {
						t.Errorf("the refused login is still stored: %v", err)
					}
				case "<directory>":
					st, err := os.Lstat(f)
					prev, perr := os.ReadFile(f + ".previous")
					if err != nil || !st.IsDir() || perr != nil || string(prev) != oldPair {
						t.Errorf("the unreadable store was touched: %v, previous=%q %v", err, prev, perr)
					}
				default:
					if b, err := os.ReadFile(f); err != nil || string(b) != w.store {
						t.Errorf("the stored login changed to %q (%v), want %q", b, err, w.store)
					}
				}
				// The refused grant's own marker is gone, so it cannot block anything later.
				if _, err := os.Lstat(filepath.Join(dir, "tidal-refresh-uncertain")); !os.IsNotExist(err) {
					t.Errorf("the refused grant left its in-flight marker behind: %v", err)
				}
				if replacement == "fresh" {
					// The new pairing keeps working: Engine's next request goes out with it.
					req, _ := http.NewRequest(http.MethodGet, app.URL+"/v1/sessions", nil)
					req.Header.Set("Authorization", "Bearer fixture-access")
					res, err := app.Client().Do(req)
					if err != nil {
						t.Fatal(err)
					}
					res.Body.Close()
					if res.StatusCode != http.StatusOK || freshCalls.Load() != 1 || grants.Load() != 1 {
						t.Errorf("after the refusal the fresh login gave HTTP %d (%d calls with it, %d grants), want 200, 1, 1",
							res.StatusCode, freshCalls.Load(), grants.Load())
					}
				}
			})
		}
	}
}
