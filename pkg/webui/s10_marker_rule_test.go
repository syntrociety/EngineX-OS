package webui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// #336 S10, the in-flight marker rule. tidal-refresh-uncertain names the refresh grants
// whose outcome is not settled. Every path that installs, restores or removes the TIDAL
// login follows one rule: none imports a grant the marker names into the store, restores
// it there or sends it, and none takes a grant out of the marker unless TIDAL answered for
// it or it never left; an answered grant whose rotation was not stored moves to the spent
// list. A device-code pairing moves every grant still in flight there.
// One test per path; the reviewer's restart schedule at f16f08a4 comes first.

const (
	ruleOld   = `{"accessToken":"fixture-access","refreshToken":"fixture-refresh"}`
	ruleFresh = `{"accessToken":"fresh-access","refreshToken":"fresh-refresh"}`
)

// ruleTidal is TIDAL for these tests. It counts every grant it is sent.
type ruleTidal struct {
	mu     sync.Mutex
	grants map[string]int
	// grant answers a refresh grant; nil refuses every one (they were spent).
	grant func(refresh string) (int, string)
	// ok lists the bearers TIDAL accepts; every other one is logged out.
	ok map[string]bool
}

func newRuleTidal(t *testing.T, ok ...string) (*ruleTidal, *httptest.Server) {
	f := &ruleTidal{grants: map[string]int{}, ok: map[string]bool{}}
	for _, b := range ok {
		f.ok[b] = true
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/oauth2/token") {
			_ = r.ParseForm()
			if r.PostForm.Get("grant_type") != "refresh_token" {
				io.WriteString(w, `{"access_token":"paired-access","refresh_token":"paired-refresh"}`)
				return
			}
			refresh := r.PostForm.Get("refresh_token")
			f.mu.Lock()
			f.grants[refresh]++
			answer := f.grant
			f.mu.Unlock()
			if answer != nil {
				code, body := answer(refresh)
				w.WriteHeader(code)
				io.WriteString(w, body)
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":"invalid_grant"}`)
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

func (f *ruleTidal) sent(refresh string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.grants[refresh]
}

// ruleGateway starts the gateway on dir as a restart does.
func ruleGateway(t *testing.T, dir string, up *httptest.Server) (*Server, *httptest.Server) {
	s := New(Config{StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil)
	t.Cleanup(s.Close)
	app := httptest.NewServer(s)
	t.Cleanup(app.Close)
	uiPost(t, app.URL, "scope=tidal")
	return s, app
}

func writeRuleMarker(t *testing.T, dir string, grants ...string) {
	t.Helper()
	var b strings.Builder
	for _, g := range grants {
		b.WriteString(refreshGrantDigest(g) + "\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "tidal-refresh-uncertain"), []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
}

// checkRuleMarker fails unless the marker names exactly grants (none: no marker).
func checkRuleMarker(t *testing.T, dir string, grants ...string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "tidal-refresh-uncertain"))
	if len(grants) == 0 {
		if !os.IsNotExist(err) {
			t.Errorf("the marker is still there: %q (%v), want none", b, err)
		}
		return
	}
	var want []string
	for _, g := range grants {
		want = append(want, refreshGrantDigest(g))
	}
	if got := strings.Fields(string(b)); err != nil || strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("the marker names %v (%v), want the grants %v", got, err, grants)
	}
}

// checkRuleStoreLacks fails when the stored login holds refresh as its grant.
func checkRuleStoreLacks(t *testing.T, dir, refresh string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "tidal-auth.json"))
	if err != nil {
		return
	}
	var a tidalAuth
	if json.Unmarshal(b, &a) != nil || a.RefreshToken == refresh {
		t.Errorf("the store took in the grant the marker names: %q", b)
	}
}

// Path 1, the restart seed from Engine's account file. The reviewer's schedule: the gateway
// was stopped after it removed the refused login and before it took the refused grant out
// of the marker. Engine's account file still holds that grant. The restart must not import
// it, must not clear the marker, and must never send the grant again; the login stays
// logged out, as it would have without the crash. An account whose grant is not named is
// still imported, and that import settles nothing either.
func TestS10SeedNeverImportsAGrantTheMarkerNames(t *testing.T) {
	for _, tc := range []struct{ name, route, account string }{
		{"refused-grant/api", "api", ruleOld},
		{"refused-grant/grant", "grant", ruleOld},
		{"other-grant/api", "api", ruleFresh},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRuleMarker(t, dir, "fixture-refresh")
			accounts, _ := json.Marshal(map[string]string{"TIDAL": tc.account})
			if err := os.WriteFile(filepath.Join(dir, "StreamingAccounts.json"), accounts, 0600); err != nil {
				t.Fatal(err)
			}
			tidal, up := newRuleTidal(t, "fresh-access")
			_, app := ruleGateway(t, dir, up)
			if tc.account == ruleFresh {
				if code := s10Request(t, app, tc.route, "fresh-access", ""); code != http.StatusOK {
					t.Errorf("an account whose grant the marker does not name: HTTP %d, want 200 with it", code)
				}
				checkRuleMarker(t, dir, "fixture-refresh")
				return
			}
			checkRuleStoreLacks(t, dir, "fixture-refresh")
			code := s10Request(t, app, tc.route, "fixture-access", "fixture-refresh")
			if n := tidal.sent("fixture-refresh"); n != 0 {
				t.Errorf("the refused grant was sent %d times after the restart, want never", n)
			}
			if code != http.StatusUnauthorized {
				t.Errorf("Engine's request after the restart: HTTP %d, want 401 (the refused login stays logged out)", code)
			}
			checkRuleStoreLacks(t, dir, "fixture-refresh")
			checkRuleMarker(t, dir, "fixture-refresh")
		})
	}
}

// Path 2, the recovery of a copy left beside the path. A crash during a store change of
// the login whose grant the marker names left that login in the retired file. It is not
// restored, the marker stays, and the grant is never sent. A copy whose grant the marker
// does not name is restored as before.
func TestS10RecoveryNeverRestoresAGrantTheMarkerNames(t *testing.T) {
	for _, tc := range []struct{ name, retired string }{
		{"named-grant", ruleOld},
		{"other-grant", ruleFresh},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRuleMarker(t, dir, "fixture-refresh")
			if err := os.WriteFile(filepath.Join(dir, tidalAuthRetiredName), []byte(tc.retired), 0600); err != nil {
				t.Fatal(err)
			}
			tidal, up := newRuleTidal(t, "fresh-access")
			_, app := ruleGateway(t, dir, up)
			b, err := os.ReadFile(filepath.Join(dir, "tidal-auth.json"))
			if tc.retired == ruleFresh {
				if err != nil || string(b) != ruleFresh {
					t.Errorf("a copy whose grant the marker does not name: store %q (%v), want it restored", b, err)
				}
			} else if !os.IsNotExist(err) {
				t.Errorf("the copy whose grant the marker names was restored: %q (%v)", b, err)
			}
			if _, err := os.Lstat(filepath.Join(dir, tidalAuthRetiredName)); !os.IsNotExist(err) {
				t.Errorf("the retired file is still there: %v", err)
			}
			checkRuleMarker(t, dir, "fixture-refresh")
			s10Request(t, app, "grant", "", "fixture-refresh")
			if n := tidal.sent("fixture-refresh"); n != 0 {
				t.Errorf("the grant the marker names was sent %d times, want never", n)
			}
		})
	}
}

// Path 3, pairing. A device-code pairing stores a whole new login; the grants still in
// flight belonged to the old one and move to the spent list, so the marker is gone, and
// the new login works.
func TestS10PairingSettlesEveryGrant(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tidal-auth.json"), []byte(ruleOld), 0600); err != nil {
		t.Fatal(err)
	}
	writeRuleMarker(t, dir, "fixture-refresh")
	_, up := newRuleTidal(t, "paired-access")
	_, app := ruleGateway(t, dir, up)
	req, _ := http.NewRequest(http.MethodPost, app.URL+"/au/oauth2/token",
		strings.NewReader("grant_type=urn:ietf:params:oauth:grant-type:device_code&device_code=dev-1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := app.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("pairing: HTTP %d, want 200", res.StatusCode)
	}
	checkRuleMarker(t, dir)
	if code := s10Request(t, app, "api", "fixture-access", ""); code != http.StatusOK {
		t.Errorf("after the pairing: HTTP %d, want 200 with the new login", code)
	}
}

// Paths 4 and 5, both refresh routes, rotation and refusal. The marker still names an older
// grant whose outcome was never settled (a crash, then a new login from outside). A
// refresh of the stored grant adds that grant to the marker and, once TIDAL answers,
// settles only that grant: the older one stays named. When Engine later offers the older
// grant to an empty store, it is not taken in and never sent.
func TestS10RefreshSettlesOnlyItsOwnGrant(t *testing.T) {
	for _, answer := range []string{"rotated", "refused"} {
		for _, route := range []string{"api", "grant"} {
			t.Run(answer+"/"+route, func(t *testing.T) {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "tidal-auth.json"), []byte(ruleOld), 0600); err != nil {
					t.Fatal(err)
				}
				writeRuleMarker(t, dir, "older-refresh")
				tidal, up := newRuleTidal(t, "rotated-access")
				tidal.grant = func(refresh string) (int, string) {
					if refresh == "fixture-refresh" && answer == "rotated" {
						return http.StatusOK, `{"access_token":"rotated-access","refresh_token":"rotated-refresh"}`
					}
					return http.StatusBadRequest, `{"error":"invalid_grant"}`
				}
				_, app := ruleGateway(t, dir, up)
				code := s10Request(t, app, route, "fixture-access", "fixture-refresh")
				want := http.StatusOK
				if answer == "refused" {
					want = http.StatusUnauthorized
				}
				if code != want || tidal.sent("fixture-refresh") != 1 {
					t.Fatalf("the refresh: HTTP %d after %d grants, want %d after 1", code, tidal.sent("fixture-refresh"), want)
				}
				checkRuleMarker(t, dir, "older-refresh")
				if answer == "refused" {
					s10Request(t, app, "grant", "", "older-refresh")
					checkRuleStoreLacks(t, dir, "older-refresh")
				}
				if n := tidal.sent("older-refresh"); n != 0 {
					t.Errorf("the older grant the marker names was sent %d times, want never", n)
				}
			})
		}
	}
}

// Path 6, the removal of a login without a refresh grant, on both routes. It settles no
// grant, so the marker keeps naming the grant whose outcome is open, and Engine offering
// that grant afterwards does not bring it back.
func TestS10PartialLoginRemovalSettlesNothing(t *testing.T) {
	for _, route := range []string{"api", "grant"} {
		t.Run(route, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "tidal-auth.json"), []byte(`{"accessToken":"partial-access"}`), 0600); err != nil {
				t.Fatal(err)
			}
			writeRuleMarker(t, dir, "fixture-refresh")
			tidal, up := newRuleTidal(t)
			_, app := ruleGateway(t, dir, up)
			if code := s10Request(t, app, route, "partial-access", "enginex-refresh"); code != http.StatusUnauthorized {
				t.Fatalf("the partial login: HTTP %d, want 401", code)
			}
			if _, err := os.Lstat(filepath.Join(dir, "tidal-auth.json")); !os.IsNotExist(err) {
				t.Fatalf("the partial login is still stored: %v", err)
			}
			checkRuleMarker(t, dir, "fixture-refresh")
			s10Request(t, app, "grant", "", "fixture-refresh")
			if n := tidal.sent("fixture-refresh"); n != 0 {
				t.Errorf("the grant the marker names was sent %d times, want never", n)
			}
			checkRuleStoreLacks(t, dir, "fixture-refresh")
		})
	}
}

// Path 7, the capture of credentials from Engine's requests. A grant the marker names is
// not taken into the store, so it is never sent; a grant it does not name is taken in as
// before.
func TestS10CaptureNeverImportsAGrantTheMarkerNames(t *testing.T) {
	for _, tc := range []struct{ name, grant string }{
		{"named-grant", "fixture-refresh"},
		{"other-grant", "fresh-refresh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRuleMarker(t, dir, "fixture-refresh")
			tidal, up := newRuleTidal(t)
			tidal.grant = func(string) (int, string) {
				return http.StatusOK, `{"access_token":"fresh-access-2","refresh_token":"fresh-refresh-2"}`
			}
			_, app := ruleGateway(t, dir, up)
			code := s10Request(t, app, "grant", "", tc.grant)
			if tc.grant == "fresh-refresh" {
				if code != http.StatusOK || tidal.sent("fresh-refresh") != 1 {
					t.Errorf("a grant the marker does not name: HTTP %d after %d grants, want 200 after 1", code, tidal.sent("fresh-refresh"))
				}
				checkRuleMarker(t, dir, "fixture-refresh")
				return
			}
			if code != http.StatusUnauthorized || tidal.sent("fixture-refresh") != 0 {
				t.Errorf("Engine offered the grant the marker names: HTTP %d after %d grants, want 401 after none", code, tidal.sent("fixture-refresh"))
			}
			checkRuleStoreLacks(t, dir, "fixture-refresh")
			checkRuleMarker(t, dir, "fixture-refresh")
		})
	}
}

// Path 8, an explicit logout. It removes the login and settles nothing.
func TestS10LogoutSettlesNothing(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tidal-auth.json"), []byte(ruleOld), 0600); err != nil {
		t.Fatal(err)
	}
	writeRuleMarker(t, dir, "fixture-refresh")
	tidal, up := newRuleTidal(t)
	s, app := ruleGateway(t, dir, up)
	if err := s.tidal.clearRealAuth(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "tidal-auth.json")); !os.IsNotExist(err) {
		t.Fatalf("the login is still stored after the logout: %v", err)
	}
	checkRuleMarker(t, dir, "fixture-refresh")
	s10Request(t, app, "grant", "", "fixture-refresh")
	if n := tidal.sent("fixture-refresh"); n != 0 {
		t.Errorf("the grant the marker names was sent %d times, want never", n)
	}
	checkRuleStoreLacks(t, dir, "fixture-refresh")
}
