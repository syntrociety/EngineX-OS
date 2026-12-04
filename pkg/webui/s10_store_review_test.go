package webui

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

// #336 S10, the reviewer's three findings at c5ed3f57: a restart seeded Engine's older
// account over a fresh login still beside the path; a failed link while putting a taken
// file back removed the only copy; a partial login replaced while it was being removed
// still answered the 401 that logs Engine out.

const (
	s10OldPair   = `{"accessToken":"fixture-access","refreshToken":"fixture-refresh"}`
	s10FreshPair = `{"accessToken":"fresh-access","refreshToken":"fresh-refresh"}`
)

// s10Upstream is TIDAL for these tests: the old grant was consumed and is refused, the
// fresh one rotates, the fresh access token works and any other bearer is logged out.
func s10Upstream(t *testing.T, oldGrants, freshGrants, freshCalls *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/oauth2/token") {
			_ = r.ParseForm()
			switch r.PostForm.Get("refresh_token") {
			case "fresh-refresh":
				freshGrants.Add(1)
				io.WriteString(w, `{"access_token":"fresh-access-2","refresh_token":"fresh-refresh-2"}`)
			default:
				oldGrants.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"error":"invalid_grant"}`)
			}
			return
		}
		if b := r.Header.Get("Authorization"); b == "Bearer fresh-access" || b == "Bearer fresh-access-2" {
			freshCalls.Add(1)
			io.WriteString(w, `{}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"status":401,"subStatus":6001}`)
	}))
}

// s10Request sends Engine's request on one of the two refresh routes: an API call whose
// bearer TIDAL logs out (the gateway refreshes internally), or Engine's own refresh grant.
func s10Request(t *testing.T, app *httptest.Server, route, bearer, refresh string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, app.URL+"/v1/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	if route == "grant" {
		v := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}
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

// Finding 1. The gateway was stopped after a store change took a fresh login from the
// path: the fresh login waits in the retired file, the old grant's in-flight marker is
// still there, and Engine's account map holds the older account with that old grant. The
// restart puts the fresh login back before it decides whether the store needs a seed, so
// the seed does not apply and the old grant is never submitted again.
func TestS10RestartFinishesTheStoreChangeBeforeSeeding(t *testing.T) {
	for _, route := range []string{"api", "grant"} {
		t.Run(route, func(t *testing.T) {
			dir := t.TempDir()
			f := filepath.Join(dir, "tidal-auth.json")
			if err := os.WriteFile(filepath.Join(dir, tidalAuthRetiredName), []byte(s10FreshPair), 0600); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256([]byte("fixture-refresh"))
			if err := os.WriteFile(filepath.Join(dir, "tidal-refresh-uncertain"), []byte(hex.EncodeToString(sum[:])+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			accounts, _ := json.Marshal(map[string]string{"TIDAL": `{"provider":"TIDAL","accessToken":"fixture-access","refreshToken":"fixture-refresh"}`})
			if err := os.WriteFile(filepath.Join(dir, "StreamingAccounts.json"), accounts, 0600); err != nil {
				t.Fatal(err)
			}
			var oldGrants, freshGrants, freshCalls atomic.Int32
			up := s10Upstream(t, &oldGrants, &freshGrants, &freshCalls)
			defer up.Close()
			s := New(Config{StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil)
			defer s.Close()
			if b, err := os.ReadFile(f); err != nil || string(b) != s10FreshPair {
				t.Errorf("after the restart the stored login is %q (%v), want the fresh one %q", b, err, s10FreshPair)
			}
			app := httptest.NewServer(s)
			defer app.Close()
			uiPost(t, app.URL, "scope=tidal")
			code := s10Request(t, app, route, "fixture-access", "enginex-refresh")
			if code != http.StatusOK {
				t.Errorf("Engine's request after the restart: HTTP %d, want 200 with the fresh login", code)
			}
			if n := oldGrants.Load(); n != 0 {
				t.Errorf("the old grant was submitted %d times after the restart, want never", n)
			}
			if route == "api" && (freshCalls.Load() != 1 || freshGrants.Load() != 0) {
				t.Errorf("the API call went out %d times with the fresh login and refreshed %d times, want 1 and 0",
					freshCalls.Load(), freshGrants.Load())
			}
			if route == "grant" && freshGrants.Load() != 1 {
				t.Errorf("Engine's refresh submitted the fresh grant %d times, want once", freshGrants.Load())
			}
			if _, err := os.Lstat(filepath.Join(dir, tidalAuthRetiredName)); !os.IsNotExist(err) {
				t.Errorf("the retired file is still there: %v", err)
			}
		})
	}
}

// failLinks makes linkAuthFile fail with EIO while armed reports true.
func failLinks(t *testing.T, armed func() bool) *atomic.Int32 {
	var failed atomic.Int32
	linkAuthFile = func(oldname, newname string) error {
		if armed() {
			failed.Add(1)
			return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EIO}
		}
		return os.Link(oldname, newname)
	}
	t.Cleanup(func() { linkAuthFile = os.Link })
	return &failed
}

// Finding 2, at start. A crash left the only copy of the login in the retired file. While
// linking it back fails with EIO it stays where it is, and the store reads as unreadable,
// not as empty (so nothing is seeded and Engine is not told it is logged out). Once the
// link works the login is back at the path and answers Engine's requests.
func TestS10FailedPutBackAtStartKeepsTheOnlyCopy(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "tidal-auth.json")
	retired := filepath.Join(dir, tidalAuthRetiredName)
	if err := os.WriteFile(retired, []byte(s10FreshPair), 0600); err != nil {
		t.Fatal(err)
	}
	var broken atomic.Bool
	broken.Store(true)
	failed := failLinks(t, broken.Load)
	var oldGrants, freshGrants, freshCalls atomic.Int32
	up := s10Upstream(t, &oldGrants, &freshGrants, &freshCalls)
	defer up.Close()
	s := New(Config{StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil)
	defer s.Close()
	if failed.Load() == 0 {
		t.Fatal("the start-up never linked the retired file back")
	}
	if b, err := os.ReadFile(retired); err != nil || string(b) != s10FreshPair {
		t.Fatalf("after the failed link the only copy is %q (%v), want it kept beside the path", b, err)
	}
	if _, state := s.tidal.loadRealAuth(); state != authStoreError {
		t.Errorf("while the login cannot be put back the store reads as %d, want unreadable (%d)", state, authStoreError)
	}
	broken.Store(false)
	app := httptest.NewServer(s)
	defer app.Close()
	uiPost(t, app.URL, "scope=tidal")
	if code := s10Request(t, app, "api", "fixture-access", ""); code != http.StatusOK || freshCalls.Load() != 1 {
		t.Errorf("once the link works: HTTP %d with %d calls on the fresh login, want 200 and 1", code, freshCalls.Load())
	}
	if b, err := os.ReadFile(f); err != nil || string(b) != s10FreshPair {
		t.Errorf("the stored login is %q (%v), want %q", b, err, s10FreshPair)
	}
	if _, err := os.Lstat(retired); !os.IsNotExist(err) {
		t.Errorf("the retired file is still there: %v", err)
	}
	if n := oldGrants.Load() + freshGrants.Load(); n != 0 {
		t.Errorf("%d grants were submitted, want none", n)
	}
}

// Finding 2, live. TIDAL answers for the old grant and a fresh login is installed after the
// gateway opened the old file, so the file the store change takes is the fresh one and is
// put back. That one link fails with EIO: the fresh login stays beside the path, Engine
// gets 503, and the next request puts it back and is answered with it.
func TestS10FailedPutBackKeepsTheFreshLogin(t *testing.T) {
	for _, route := range []string{"api", "grant"} {
		for _, answer := range []string{"refused", "rotated"} {
			t.Run(route+"/"+answer, func(t *testing.T) {
				dir := t.TempDir()
				f := filepath.Join(dir, "tidal-auth.json")
				if err := os.WriteFile(f, []byte(s10OldPair), 0600); err != nil {
					t.Fatal(err)
				}
				var grants, freshCalls atomic.Int32
				var answered, installed, armed atomic.Bool
				failed := failLinks(t, func() bool { return armed.CompareAndSwap(true, false) })
				authStoreStepHook = func(step string) {
					if step == "opened" && answered.Load() && installed.CompareAndSwap(false, true) {
						tmp := filepath.Join(dir, "re-pair.tmp")
						if err := os.WriteFile(tmp, []byte(s10FreshPair), 0600); err != nil {
							t.Error(err)
						}
						if err := os.Rename(tmp, f); err != nil {
							t.Error(err)
						}
						armed.Store(true) // the next link, the one that puts the fresh file back, fails
					}
				}
				defer func() { authStoreStepHook = nil }()
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if strings.HasSuffix(r.URL.Path, "/oauth2/token") {
						grants.Add(1)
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

				code := s10Request(t, app, route, "fixture-access", "fixture-refresh")
				if !installed.Load() || failed.Load() != 1 {
					t.Fatalf("the schedule did not run: installed=%v, failed links=%d (HTTP %d)", installed.Load(), failed.Load(), code)
				}
				if code != http.StatusServiceUnavailable {
					t.Errorf("TIDAL %s the old grant and putting the fresh login back failed: HTTP %d, want 503", answer, code)
				}
				b, err := os.ReadFile(filepath.Join(dir, tidalAuthRetiredName))
				if _, ferr := os.Lstat(f); err != nil || string(b) != s10FreshPair || !os.IsNotExist(ferr) {
					t.Fatalf("after the failed link the fresh login is %q (%v) beside the path (path: %v), want it kept there", b, err, ferr)
				}
				if code := s10Request(t, app, "api", "fixture-access", ""); code != http.StatusOK || freshCalls.Load() != 1 || grants.Load() != 1 {
					t.Errorf("the next request: HTTP %d, %d calls on the fresh login, %d grants; want 200, 1, 1", code, freshCalls.Load(), grants.Load())
				}
				if b, err := os.ReadFile(f); err != nil || string(b) != s10FreshPair {
					t.Errorf("the stored login is %q (%v), want %q", b, err, s10FreshPair)
				}
				if left, _ := filepath.Glob(filepath.Join(dir, ".tidal-auth*")); len(left) != 0 {
					t.Errorf("files left behind: %v", left)
				}
			})
		}
	}
}

// Finding 3. A login without a refresh grant is removed and Engine is told it is logged
// out. When a complete login is installed while the partial one is being removed, the
// complete one stays, and Engine must not be logged out of it: 503, and the next request
// is answered with the complete login without refreshing. Without a new login the 401
// stands, as before.
func TestS10SupersededPartialLoginIsNotALogout(t *testing.T) {
	for _, route := range []string{"api", "grant"} {
		for _, when := range []string{"opened", "decided", "taken", "never"} {
			t.Run(route+"/"+when, func(t *testing.T) {
				dir := t.TempDir()
				f := filepath.Join(dir, "tidal-auth.json")
				if err := os.WriteFile(f, []byte(`{"accessToken":"partial-access"}`), 0600); err != nil {
					t.Fatal(err)
				}
				var oldGrants, freshGrants, freshCalls atomic.Int32
				up := s10Upstream(t, &oldGrants, &freshGrants, &freshCalls)
				defer up.Close()
				s := New(Config{StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil)
				defer s.Close()
				app := httptest.NewServer(s)
				defer app.Close()
				uiPost(t, app.URL, "scope=tidal")
				var installed atomic.Bool
				authStoreStepHook = func(step string) {
					if step == when && installed.CompareAndSwap(false, true) {
						tmp := filepath.Join(dir, "re-pair.tmp")
						if err := os.WriteFile(tmp, []byte(s10FreshPair), 0600); err != nil {
							t.Error(err)
						}
						if err := os.Rename(tmp, f); err != nil {
							t.Error(err)
						}
					}
				}
				defer func() { authStoreStepHook = nil }()

				code := s10Request(t, app, route, "partial-access", "enginex-refresh")
				b, err := os.ReadFile(f)
				if when == "never" {
					if code != http.StatusUnauthorized || !os.IsNotExist(err) {
						t.Errorf("a partial login and no new one: HTTP %d, store %q (%v); want 401 and the login removed", code, b, err)
					}
					return
				}
				if !installed.Load() {
					t.Fatalf("the removal never reached the step %q (HTTP %d)", when, code)
				}
				if code != http.StatusServiceUnavailable {
					t.Errorf("a complete login arrived at %q while the partial one was removed: HTTP %d, want 503", when, code)
				}
				if err != nil || string(b) != s10FreshPair {
					t.Errorf("the complete login was lost or changed: %q (%v)", b, err)
				}
				authStoreStepHook = nil
				if code := s10Request(t, app, "api", "partial-access", ""); code != http.StatusOK || freshCalls.Load() != 1 {
					t.Errorf("the next request: HTTP %d with %d calls on the complete login, want 200 and 1", code, freshCalls.Load())
				}
				if n := oldGrants.Load() + freshGrants.Load(); n != 0 {
					t.Errorf("%d grants were submitted, want none", n)
				}
			})
		}
	}
}
