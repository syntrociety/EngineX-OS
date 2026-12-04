package webui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// #336 S10, the reviewer's three schedules at 85a45ecc. A grant TIDAL answered for whose
// rotated pair was not stored is never sent again; a pairing is a whole new login and
// only a device-code answer is one; a copy beside the path that cannot be read, or whose
// grant cannot be checked, is never restored.

// spentTidal is TIDAL for these tests: each grant type has its own answer, and every grant
// it is sent is counted.
type spentTidal struct {
	mu     sync.Mutex
	grants map[string]int
	answer func(grantType, refresh string, n int) (int, string)
	ok     map[string]bool
}

func newSpentTidal(t *testing.T, answer func(grantType, refresh string, n int) (int, string), ok ...string) (*spentTidal, *httptest.Server) {
	f := &spentTidal{grants: map[string]int{}, answer: answer, ok: map[string]bool{}}
	for _, b := range ok {
		f.ok[b] = true
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/oauth2/token") {
			_ = r.ParseForm()
			refresh := r.PostForm.Get("refresh_token")
			f.mu.Lock()
			f.grants[refresh]++
			n := f.grants[refresh]
			f.mu.Unlock()
			code, body := f.answer(r.PostForm.Get("grant_type"), refresh, n)
			w.WriteHeader(code)
			io.WriteString(w, body)
			return
		}
		if f.ok[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] {
			io.WriteString(w, `{}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"status":401,"subStatus":6001}`)
	}))
	t.Cleanup(up.Close)
	return f, up
}

func (f *spentTidal) sent(refresh string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.grants[refresh]
}

func spentPost(t *testing.T, app *httptest.Server, form string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, app.URL+"/au/oauth2/token", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := app.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

// Schedule 1. TIDAL rotates the stored grant, but while it answers the unchanged login file
// cannot be read, so the pair is not stored. The grant is spent: once the file can be read
// again it is never sent a second time and the login is not deleted; requests answer 503.
func TestS10UnstoredRotationSpendsTheGrant(t *testing.T) {
	for _, route := range []string{"api", "grant"} {
		t.Run(route, func(t *testing.T) {
			dir := t.TempDir()
			f := filepath.Join(dir, "tidal-auth.json")
			side := filepath.Join(dir, "held-aside")
			if err := os.WriteFile(f, []byte(ruleOld), 0600); err != nil {
				t.Fatal(err)
			}
			tidal, up := newSpentTidal(t, func(grantType, refresh string, n int) (int, string) {
				if refresh == "fixture-refresh" && n == 1 {
					// The login file is unreadable while TIDAL answers: a directory stands in
					// its place, the file itself is kept aside unchanged.
					if err := os.Rename(f, side); err != nil {
						t.Error(err)
					}
					if err := os.Mkdir(f, 0700); err != nil {
						t.Error(err)
					}
					return http.StatusOK, `{"access_token":"rotated-access","refresh_token":"rotated-refresh"}`
				}
				return http.StatusBadRequest, `{"error":"invalid_grant"}` // the grant was spent
			}, "rotated-access")
			_, app := ruleGateway(t, dir, up)

			if code := s10Request(t, app, route, "fixture-access", "fixture-refresh"); code != http.StatusServiceUnavailable {
				t.Errorf("TIDAL rotated the grant and its pair could not be stored: HTTP %d, want 503", code)
			}
			if err := os.Remove(f); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(side, f); err != nil {
				t.Fatal(err)
			}
			if code := s10Request(t, app, route, "fixture-access", "fixture-refresh"); code != http.StatusServiceUnavailable {
				t.Errorf("once the file can be read again: HTTP %d, want 503", code)
			}
			if n := tidal.sent("fixture-refresh"); n != 1 {
				t.Errorf("the rotated grant was sent %d times, want once", n)
			}
			if b, err := os.ReadFile(f); err != nil || string(b) != ruleOld {
				t.Errorf("the login is %q (%v), want it kept as it was", b, err)
			}
		})
	}
}

// Schedule 2. Only a device-code answer is a pairing, and it is stored as a whole new
// login. An answer with only an access token keeps nothing of the old login; the old
// login's grants still in flight are never sent again. A client_credentials answer is not
// a login: the store and the marker stay as they are. A complete pair works.
func TestS10PairingIsAWholeNewLogin(t *testing.T) {
	const deviceCode = "grant_type=urn:ietf:params:oauth:grant-type:device_code&device_code=dev-1"
	for _, tc := range []struct{ name, form, answer, want string }{
		{"device-code-access-only", deviceCode, `{"access_token":"paired-access"}`, `{"accessToken":"paired-access"}`},
		{"client-credentials", "grant_type=client_credentials&client_id=engine-client", `{"access_token":"cc-access"}`, ruleOld},
		{"device-code-complete", deviceCode, `{"access_token":"paired-access","refresh_token":"paired-refresh"}`,
			`{"accessToken":"paired-access","refreshToken":"paired-refresh"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			f := filepath.Join(dir, "tidal-auth.json")
			if err := os.WriteFile(f, []byte(ruleOld), 0600); err != nil {
				t.Fatal(err)
			}
			writeRuleMarker(t, dir, "older-refresh", "fixture-refresh")
			tidal, up := newSpentTidal(t, func(grantType, refresh string, n int) (int, string) {
				if grantType != "refresh_token" {
					return http.StatusOK, tc.answer
				}
				return http.StatusBadRequest, `{"error":"invalid_grant"}`
			}, "paired-access")
			_, app := ruleGateway(t, dir, up)
			if code := spentPost(t, app, tc.form); code != http.StatusOK {
				t.Fatalf("the %s answer: HTTP %d, want 200", tc.name, code)
			}
			if b, err := os.ReadFile(f); err != nil || string(b) != tc.want {
				t.Errorf("the stored login is %q (%v), want %q", b, err, tc.want)
			}
			if tc.name == "client-credentials" {
				checkRuleMarker(t, dir, "older-refresh", "fixture-refresh")
			}
			// Engine then uses what it has: its new access token, which TIDAL does not
			// accept when it is the client_credentials one, and its old grant.
			s10Request(t, app, "api", "paired-access", "")
			s10Request(t, app, "api", "fixture-access", "")
			spentPost(t, app, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"fixture-refresh"}}.Encode())
			for _, g := range []string{"fixture-refresh", "older-refresh"} {
				if n := tidal.sent(g); n != 0 {
					t.Errorf("the grant %s, in flight before the %s answer, was sent %d times, want never", g, tc.name, n)
				}
			}
		})
	}
}

// Schedule 3. A crash left the login whose grant the marker names beside the path. When
// that copy or the marker cannot be read, the copy is not restored: it stays beside the
// path, requests answer 503 and the grant is never sent. Once both can be read, the copy
// is recognised and removed, not restored.
func TestS10UnreadableCopyIsNeverRestored(t *testing.T) {
	for _, tc := range []string{"copy-read-eio", "marker-damaged-line", "copy-not-json"} {
		t.Run(tc, func(t *testing.T) {
			dir := t.TempDir()
			f := filepath.Join(dir, "tidal-auth.json")
			retired := filepath.Join(dir, tidalAuthRetiredName)
			copyBytes := ruleOld
			if tc == "copy-not-json" {
				copyBytes = `{"accessToken":"fixture-access","refreshToken":`
			}
			if err := os.WriteFile(retired, []byte(copyBytes), 0600); err != nil {
				t.Fatal(err)
			}
			marker := refreshGrantDigest("fixture-refresh") + "\n"
			if tc == "marker-damaged-line" {
				marker += "not-a-digest\n"
			}
			if err := os.WriteFile(filepath.Join(dir, "tidal-refresh-uncertain"), []byte(marker), 0600); err != nil {
				t.Fatal(err)
			}
			var broken sync.Mutex
			failing := tc == "copy-read-eio"
			readAuthCopy = func(name string) ([]byte, error) {
				broken.Lock()
				defer broken.Unlock()
				if failing {
					return nil, &os.PathError{Op: "read", Path: name, Err: syscall.EIO}
				}
				return os.ReadFile(name)
			}
			defer func() { readAuthCopy = os.ReadFile }()
			tidal, up := newSpentTidal(t, func(string, string, int) (int, string) {
				return http.StatusBadRequest, `{"error":"invalid_grant"}`
			})
			s, app := ruleGateway(t, dir, up)

			if _, err := os.Lstat(f); !os.IsNotExist(err) {
				t.Errorf("the copy was restored to the path: %v", err)
			}
			if b, err := os.ReadFile(retired); err != nil || string(b) != copyBytes {
				t.Errorf("the copy beside the path is %q (%v), want it kept", b, err)
			}
			if code := spentPost(t, app, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"fixture-refresh"}}.Encode()); code != http.StatusServiceUnavailable {
				t.Errorf("Engine's refresh while the copy waits: HTTP %d, want 503", code)
			}
			if n := tidal.sent("fixture-refresh"); n != 0 {
				t.Errorf("the grant was sent %d times, want never", n)
			}
			if tc != "copy-read-eio" {
				return
			}
			broken.Lock()
			failing = false
			broken.Unlock()
			_ = s.tidal.realAuth()
			if _, err := os.Lstat(f); !os.IsNotExist(err) {
				t.Errorf("once readable, the copy whose grant is never to be sent was restored: %v", err)
			}
			if _, err := os.Lstat(retired); !os.IsNotExist(err) {
				t.Errorf("once readable, the copy is still beside the path: %v", err)
			}
			checkRuleMarker(t, dir, "fixture-refresh")
		})
	}
}
