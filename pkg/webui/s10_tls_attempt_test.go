package webui

import (
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestS10TLSFailureBeforeAndAfterGrantTransmission(t *testing.T) {
	for _, route := range []string{"api", "grant"} {
		for _, phase := range []string{"handshake", "lost-reply"} {
			t.Run(route+"/"+phase, func(t *testing.T) {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "tidal-auth.json"), []byte(ruleOld), 0600); err != nil {
					t.Fatal(err)
				}
				issuer, api := newSpentTidal(t, func(_, _ string, _ int) (int, string) {
					return http.StatusOK, `{"access_token":"next-access","refresh_token":"next-refresh"}`
				}, "next-access")
				var offline atomic.Bool
				var rejected, consumed atomic.Int32
				offline.Store(true)
				auth := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if phase == "lost-reply" && offline.Load() {
						if r.FormValue("grant_type") != "refresh_token" {
							t.Error("expected a refresh request")
						}
						consumed.Add(1)
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						conn.Close()
						return
					}
					api.Config.Handler.ServeHTTP(w, r)
				}))
				auth.Config.ErrorLog = log.New(io.Discard, "", 0)
				auth.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
					if phase == "handshake" && offline.Load() {
						rejected.Add(1)
						return nil, errors.New("simulated handshake failure")
					}
					return nil, nil
				}}
				auth.StartTLS()
				defer auth.Close()
				cfg := Config{StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: api.URL, TidalAuthURL: auth.URL, HTTP: auth.Client()}
				s := New(cfg, nil)
				app := httptest.NewServer(s)
				uiPost(t, app.URL, "scope=tidal")
				first := s10Request(t, app, route, "fixture-access", "fixture-refresh")
				app.Close()
				s.Close()
				if first != http.StatusServiceUnavailable {
					t.Fatalf("first refresh returned HTTP %d", first)
				}
				offline.Store(false)
				s = New(cfg, nil)
				defer s.Close()
				app = httptest.NewServer(s)
				defer app.Close()
				got := s10Request(t, app, route, "fixture-access", "fixture-refresh")
				if phase == "handshake" {
					if rejected.Load() == 0 || got != http.StatusOK || consumed.Load() != 0 || issuer.sent("fixture-refresh") != 1 {
						t.Errorf("recovery after handshake failure: HTTP %d, rejected handshakes %d, issuer calls %d", got, rejected.Load(), issuer.sent("fixture-refresh"))
					}
				} else if got != http.StatusServiceUnavailable || consumed.Load() != 1 || issuer.sent("fixture-refresh") != 0 {
					t.Errorf("lost reply: HTTP %d, consumed %d, replayed %d", got, consumed.Load(), issuer.sent("fixture-refresh"))
				}
			})
		}
	}
}
