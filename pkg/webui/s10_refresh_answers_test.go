package webui

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const s10PairForm = "grant_type=" + tidalDeviceCodeGrant + "&device_code=device"

func TestS10DevicePairingSurvivesRotationsAndRestarts(t *testing.T) {
	checkS10DevicePairing(t, "rotate", "")
}

func TestS10DevicePairingSurvivesNonRotatingRefresh(t *testing.T) {
	for _, route := range []string{"api", "grant"} {
		t.Run(route, func(t *testing.T) { checkS10DevicePairing(t, "omit", route) })
	}
}

func TestS10DevicePairingSurvivesEchoedGrant(t *testing.T) {
	for _, route := range []string{"api", "grant"} {
		t.Run(route, func(t *testing.T) { checkS10DevicePairing(t, "echo", route) })
	}
}

func checkS10DevicePairing(t *testing.T, reply, fixedRoute string) {
	t.Helper()
	var generation, expired atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := generation.Load()
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/oauth2/token") {
			if n > expired.Load() && r.Header.Get("Authorization") == fmt.Sprintf("Bearer access-%d", n) {
				io.WriteString(w, `{}`)
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"status":401,"subStatus":6001}`)
			return
		}
		grantGeneration := n
		if reply != "rotate" {
			grantGeneration = 1
		}
		if (r.FormValue("grant_type") == tidalDeviceCodeGrant && n == 0 && r.FormValue("device_code") == "device") ||
			(r.FormValue("grant_type") == "refresh_token" && n > 0 && r.FormValue("refresh_token") == fmt.Sprintf("grant-%d", grantGeneration)) {
			n = generation.Add(1)
			switch {
			case reply == "omit" && n > 1:
				fmt.Fprintf(w, `{"access_token":"access-%d"}`, n)
			case reply == "echo" && n > 1:
				fmt.Fprintf(w, `{"access_token":"access-%d","refresh_token":%q}`, n, r.FormValue("refresh_token"))
			default:
				fmt.Fprintf(w, `{"access_token":"access-%d","refresh_token":"grant-%d"}`, n, n)
			}
			return
		}
		t.Error("issuer received a second pairing or a stale grant")
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"invalid_grant"}`)
	}))
	defer up.Close()

	dir := t.TempDir()
	s, app := ruleGateway(t, dir, up)
	if got := spentPost(t, app, s10PairForm); got != http.StatusOK {
		t.Fatalf("device pairing returned HTTP %d", got)
	}
	for i := int32(1); i <= 24; i++ {
		app.Close()
		s.Close()
		s, app = ruleGateway(t, dir, up)
		// Engine still has the bearer and grant from pairing. The gateway owns rotation.
		if got := s10Request(t, app, "api", "access-1", ""); got != http.StatusOK || generation.Load() != i {
			t.Fatalf("browse after restart %d returned HTTP %d, generation %d", i, got, generation.Load())
		}
		expired.Store(i)
		route := "api"
		if i%2 == 0 {
			route = "grant"
		}
		if fixedRoute != "" {
			route = fixedRoute
		}
		if got := s10Request(t, app, route, "access-1", "grant-1"); got != http.StatusOK || generation.Load() != i+1 {
			t.Fatalf("rotation %d on %s returned HTTP %d, generation %d", i, route, got, generation.Load())
		}
	}
	app.Close()
	s.Close()
	_, app = ruleGateway(t, dir, up)
	if got := s10Request(t, app, "api", "access-1", ""); got != http.StatusOK || generation.Load() != 25 {
		t.Fatalf("browse after the final restart returned HTTP %d, generation %d", got, generation.Load())
	}
	if reply != "rotate" {
		if _, err := os.Stat(filepath.Join(dir, "tidal-refresh-spent")); !os.IsNotExist(err) {
			t.Fatal("renewing a reusable grant should leave no spent history")
		}
	}
}

func requireS10Spent(t *testing.T, dir, grant string) {
	t.Helper()
	set, err := readGrantList(filepath.Join(dir, "tidal-refresh-spent"))
	if err != nil || !grantListHas(set, refreshGrantDigest(grant)) {
		t.Error("answered grant missing from durable spent history")
	}
}

func requireS10OldLogin(t *testing.T, dir string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "tidal-auth.json"))
	if err != nil || string(b) != ruleOld {
		t.Error("the original login changed")
	}
}

func TestS10IncompleteRefreshCannotReplay(t *testing.T) {
	for _, tc := range []struct{ name, answer string }{
		{"empty-grant", `{"access_token":"new-access","refresh_token":""}`},
		{"null-grant", `{"access_token":"new-access","refresh_token":null}`},
		{"non-string-grant", `{"access_token":"new-access","refresh_token":12}`},
		{"refresh-only", `{"refresh_token":"new-grant"}`},
		{"echo-without-access", `{"refresh_token":"fixture-refresh"}`},
		{"synthetic-grant", `{"access_token":"new-access","refresh_token":"enginex-refresh"}`},
		{"empty-pair", `{}`},
	} {
		for _, route := range []string{"api", "grant"} {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "tidal-auth.json"), []byte(ruleOld), 0600); err != nil {
					t.Fatal(err)
				}
				issuer, up := newSpentTidal(t, func(_, _ string, n int) (int, string) {
					if n == 1 {
						return http.StatusOK, tc.answer
					}
					return http.StatusBadRequest, `{"error":"invalid_grant"}`
				})
				s, app := ruleGateway(t, dir, up)
				if got := s10Request(t, app, route, "fixture-access", "fixture-refresh"); got != http.StatusServiceUnavailable {
					t.Errorf("incomplete rotation returned HTTP %d", got)
				}
				if tc.name == "empty-pair" || tc.name == "echo-without-access" {
					checkRuleMarker(t, dir, "fixture-refresh")
				} else {
					requireS10Spent(t, dir, "fixture-refresh")
				}
				app.Close()
				s.Close()
				_, app = ruleGateway(t, dir, up)
				if got := s10Request(t, app, route, "fixture-access", "fixture-refresh"); got != http.StatusServiceUnavailable {
					t.Errorf("after restart got HTTP %d", got)
				}
				if n := issuer.sent("fixture-refresh"); n != 1 {
					t.Errorf("issuer received the answered grant %d times", n)
				}
				requireS10OldLogin(t, dir)
			})
		}
	}
}

func TestS10RejectsReturnedBlockedGrant(t *testing.T) {
	for _, list := range []string{"tidal-refresh-spent", "tidal-refresh-uncertain"} {
		for _, route := range []string{"pair", "api", "grant"} {
			t.Run(list+"/"+route, func(t *testing.T) {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "tidal-auth.json"), []byte(ruleOld), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, list), []byte(refreshGrantDigest("blocked")+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				issuer, up := newSpentTidal(t, func(_, _ string, _ int) (int, string) {
					return http.StatusOK, `{"access_token":"returned-access","refresh_token":"blocked"}`
				})
				s, app := ruleGateway(t, dir, up)
				var code int
				if route == "pair" {
					code = spentPost(t, app, s10PairForm)
				} else {
					code = s10Request(t, app, route, "fixture-access", "fixture-refresh")
					requireS10Spent(t, dir, "fixture-refresh")
				}
				if code != http.StatusServiceUnavailable {
					t.Errorf("answer containing a blocked grant returned HTTP %d", code)
				}
				app.Close()
				s.Close()
				requireS10OldLogin(t, dir)
				_, app = ruleGateway(t, dir, up)
				// A rejected pairing must leave the previous login eligible to refresh.
				if got := s10Request(t, app, "grant", "", "enginex-refresh"); got != http.StatusServiceUnavailable {
					t.Errorf("post-restart refresh returned HTTP %d", got)
				}
				if issuer.sent("fixture-refresh") != 1 || issuer.sent("blocked") != 0 {
					t.Error("issuer received an unexpected grant after restart")
				}
			})
		}
	}
}

func TestS10FreshPairingRefreshesBeyondSpentListBoundary(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "tidal-refresh-spent")
	var history strings.Builder
	for i := 0; i < (1<<20)/65; i++ {
		fmt.Fprintf(&history, "%064x\n", i)
	}
	if err := os.WriteFile(p, []byte(history.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tidal-auth.json"), []byte(ruleOld), 0600); err != nil {
		t.Fatal(err)
	}
	issuer, up := newSpentTidal(t, func(kind, grant string, n int) (int, string) {
		if kind == tidalDeviceCodeGrant {
			return http.StatusOK, `{"access_token":"fresh-access","refresh_token":"fresh-refresh"}`
		}
		if grant == "fresh-refresh" && n == 1 {
			return http.StatusOK, `{"access_token":"next-access","refresh_token":"next-refresh"}`
		}
		return http.StatusBadRequest, `{"error":"invalid_grant"}`
	}, "next-access")
	s, app := ruleGateway(t, dir, up)
	if got := s10Request(t, app, "grant", "", "fixture-refresh"); got != http.StatusUnauthorized {
		t.Fatalf("issuer refusal returned HTTP %d", got)
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != history.String()+refreshGrantDigest("fixture-refresh")+"\n" {
		t.Fatal("spending the boundary grant lost history")
	}
	if got := spentPost(t, app, s10PairForm); got != http.StatusOK {
		t.Fatalf("pairing with a long history returned HTTP %d", got)
	}
	app.Close()
	s.Close()
	_, app = ruleGateway(t, dir, up)
	if got := s10Request(t, app, "api", "fresh-access", ""); got != http.StatusOK || issuer.sent("fresh-refresh") != 1 {
		t.Errorf("first refresh after pairing and restart returned HTTP %d, issuer calls %d", got, issuer.sent("fresh-refresh"))
	}
}

func TestS10FailedPublicationRecordsAnsweredGrant(t *testing.T) {
	for _, route := range []string{"api", "grant"} {
		t.Run(route, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "tidal-auth.json"), []byte(ruleOld), 0600); err != nil {
				t.Fatal(err)
			}
			issuer, up := newSpentTidal(t, func(_, _ string, _ int) (int, string) {
				return http.StatusOK, `{"access_token":"next-access","refresh_token":"next-refresh"}`
			})
			s, app := ruleGateway(t, dir, up)
			var armed atomic.Bool
			armed.Store(true)
			failed := failLinks(t, func() bool { return armed.Swap(false) })
			if got := s10Request(t, app, route, "fixture-access", "fixture-refresh"); got != http.StatusServiceUnavailable || failed.Load() != 1 {
				t.Fatalf("failed publication returned HTTP %d, link errors %d", got, failed.Load())
			}
			requireS10Spent(t, dir, "fixture-refresh")
			checkRuleMarker(t, dir)
			app.Close()
			s.Close()
			_, app = ruleGateway(t, dir, up)
			if got := s10Request(t, app, route, "fixture-access", "fixture-refresh"); got != http.StatusServiceUnavailable || issuer.sent("fixture-refresh") != 1 {
				t.Errorf("restart returned HTTP %d, issuer calls %d", got, issuer.sent("fixture-refresh"))
			}
			requireS10OldLogin(t, dir)
		})
	}
}

func TestS10CannotReimportReplacedGrant(t *testing.T) {
	for _, source := range []string{"seed", "capture"} {
		t.Run(source, func(t *testing.T) {
			dir := t.TempDir()
			login := filepath.Join(dir, "tidal-auth.json")
			if err := os.WriteFile(login, []byte(ruleOld), 0600); err != nil {
				t.Fatal(err)
			}
			issuer, up := newSpentTidal(t, func(_, _ string, n int) (int, string) {
				if n == 1 {
					return http.StatusOK, `{"access_token":"next-access","refresh_token":"next-refresh"}`
				}
				return http.StatusBadRequest, `{"error":"invalid_grant"}`
			}, "next-access")
			s, app := ruleGateway(t, dir, up)
			if got := s10Request(t, app, "api", "fixture-access", ""); got != http.StatusOK {
				t.Fatalf("initial rotation returned %d", got)
			}
			app.Close()
			s.Close()
			if err := os.Remove(login); err != nil {
				t.Fatal(err)
			}
			if source == "seed" {
				data, err := json.Marshal(map[string]string{"TIDAL": ruleOld})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "StreamingAccounts.json"), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			next, app := ruleGateway(t, dir, up)
			grant := "fixture-refresh"
			if source == "seed" {
				grant = "enginex-refresh"
			}
			if next.tidal.realAuth().RefreshToken == "fixture-refresh" {
				t.Error("restart imported a previously replaced grant")
			}
			if got := s10Request(t, app, "grant", "", grant); got != http.StatusUnauthorized || issuer.sent("fixture-refresh") != 1 {
				t.Errorf("stale %s returned %d with %d upstream submissions in total", source, got, issuer.sent("fixture-refresh"))
			}
		})
	}
}

func TestS10AccessOnlyWriteFailureKeepsReusableGrant(t *testing.T) {
	for _, route := range []string{"api", "grant"} {
		t.Run(route, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "tidal-auth.json"), []byte(ruleOld), 0600); err != nil {
				t.Fatal(err)
			}
			issuer, up := newSpentTidal(t, func(_, _ string, _ int) (int, string) {
				return http.StatusOK, `{"access_token":"next-access"}`
			}, "next-access")
			s, app := ruleGateway(t, dir, up)
			var armed atomic.Bool
			armed.Store(true)
			failed := failLinks(t, func() bool { return armed.Swap(false) })
			if got := s10Request(t, app, route, "fixture-access", "fixture-refresh"); got != http.StatusServiceUnavailable || failed.Load() != 1 {
				t.Fatalf("local write failure returned HTTP %d with %d failed links", got, failed.Load())
			}
			requireS10OldLogin(t, dir)
			app.Close()
			s.Close()
			_, app = ruleGateway(t, dir, up)
			if got := s10Request(t, app, route, "fixture-access", "fixture-refresh"); got != http.StatusOK || issuer.sent("fixture-refresh") != 2 {
				t.Errorf("usable grant after restart: HTTP %d, issuer calls %d", got, issuer.sent("fixture-refresh"))
			}
		})
	}
}
