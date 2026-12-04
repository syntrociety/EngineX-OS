package webui

import (
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBatchS10RestartWhileRefreshing(t *testing.T) {
	const childKey = "RV336_S10_CHILD"
	makeRequest := func(dir, upstream string) int {
		s := New(Config{StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: upstream, TidalAuthURL: upstream}, nil)
		defer s.Close()
		srv := httptest.NewServer(s)
		defer srv.Close()
		uiPost(t, srv.URL, "scope=tidal")
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/v1/sessions", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer fixture-access")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if dir := os.Getenv(childKey); dir != "" {
		makeRequest(dir, os.Getenv("RV336_S10_ORIGIN"))
		return
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "tidal-auth.json")
	if err := os.WriteFile(file, []byte(`{"accessToken":"fixture-access","refreshToken":"fixture-refresh"}`), 0600); err != nil {
		t.Fatal(err)
	}
	consumed, release := make(chan struct{}), make(chan struct{})
	var submits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/oauth2/token") {
			if submits.Add(1) == 1 {
				close(consumed)
				<-release
				w.WriteHeader(503)
				return
			}
			w.WriteHeader(400)
			io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		}
		w.WriteHeader(401)
		io.WriteString(w, `{"status":401,"subStatus":6001}`)
	}))
	defer up.Close()
	defer close(release)
	cmd := exec.Command(os.Args[0], "-test.run=^TestBatchS10RestartWhileRefreshing$")
	cmd.Env = append(os.Environ(), childKey+"="+dir, "RV336_S10_ORIGIN="+up.URL)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	select {
	case <-consumed:
	case <-time.After(10 * time.Second):
		t.Fatal("issuer never received first grant")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	status := makeRequest(dir, up.URL)
	_, statErr := os.Stat(file)
	if status != 503 || submits.Load() != 1 || statErr != nil {
		t.Fatalf("after restart: HTTP %d, issuer submissions %d, stored pair present %t", status, submits.Load(), statErr == nil)
	}
}

// TestS10RestartWhileRefreshingProxiedGrant covers the same mid-refresh SIGKILL
// crash boundary on the direct proxied POST /au/oauth2/token refresh_token route.
func TestS10RestartWhileRefreshingProxiedGrant(t *testing.T) {
	const childKey = "S10_PROXY_RESTART_CHILD"
	const initial = `{"accessToken":"fixture-access","refreshToken":"fixture-refresh"}`
	sendGrant := func(dir, upstream string) int {
		s := New(Config{StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: upstream, TidalAuthURL: upstream}, nil)
		defer s.Close()
		srv := httptest.NewServer(s)
		defer srv.Close()
		uiPost(t, srv.URL, "scope=tidal")
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"fixture-refresh"}}
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/au/oauth2/token", strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	if dir := os.Getenv(childKey); dir != "" {
		sendGrant(dir, os.Getenv("S10_PROXY_RESTART_ORIGIN"))
		return
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "tidal-auth.json")
	if err := os.WriteFile(file, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	consumed, release := make(chan struct{}), make(chan struct{})
	var submits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/oauth2/token") {
			if submits.Add(1) == 1 {
				close(consumed)
				<-release
				w.WriteHeader(503)
				return
			}
			w.WriteHeader(400)
			io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		}
		w.WriteHeader(401)
		io.WriteString(w, `{"status":401,"subStatus":6001}`)
	}))
	defer up.Close()
	defer close(release)

	cmd := exec.Command(os.Args[0], "-test.run=^TestS10RestartWhileRefreshingProxiedGrant$")
	cmd.Env = append(os.Environ(), childKey+"="+dir, "S10_PROXY_RESTART_ORIGIN="+up.URL)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	select {
	case <-consumed:
	case <-time.After(10 * time.Second):
		t.Fatal("issuer never received first proxied grant")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()

	// Fresh process: both direct grant refresh and ordinary API 401 must suppress replay.
	if status := sendGrant(dir, up.URL); status != http.StatusServiceUnavailable {
		t.Fatalf("after proxied crash, grant status = %d, want 503", status)
	}
	s2 := New(Config{StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil)
	defer s2.Close()
	srv2 := httptest.NewServer(s2)
	defer srv2.Close()
	uiPost(t, srv2.URL, "scope=tidal")
	req, err := http.NewRequest(http.MethodGet, srv2.URL+"/v1/sessions", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer fixture-access")
	resp, err := srv2.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	stored, err := os.ReadFile(file)
	if resp.StatusCode != http.StatusServiceUnavailable || submits.Load() != 1 || err != nil || string(stored) != initial {
		t.Fatalf("after proxied restart: api HTTP %d, submits=%d, err=%v, stored=%q", resp.StatusCode, submits.Load(), err, stored)
	}
}

// TestS10PreRequestMarkerPersistFailureFailsClosed proves that if the durable
// pre-request marker cannot be persisted (or an existing marker path is corrupt
// or non-regular), neither internal nor proxied refresh paths transmit the
// rotating grant upstream: both return 503, submit 0 grants, preserve
// tidal-auth.json byte-for-byte, and log keeping-session without leaking tokens.
func TestS10PreRequestMarkerPersistFailureFailsClosed(t *testing.T) {
	const keepMessage = "TIDAL refresh temporarily unavailable, keeping session"
	const initial = `{"accessToken":"failclosed-access","refreshToken":"failclosed-refresh"}`
	const initialRefreshOnly = `{"refreshToken":"failclosed-refresh"}`

	for _, mode := range []string{"persist_error", "marker_dir", "corrupt_marker"} {
		for _, route := range []string{"api_401", "api_synthetic", "proxied_grant"} {
			t.Run(mode+"_"+route, func(t *testing.T) {
				var submits atomic.Int32
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/oauth2/token") {
						submits.Add(1)
						w.WriteHeader(200)
						io.WriteString(w, `{"access_token":"should-never-happen","refresh_token":"should-never-happen"}`)
						return
					}
					w.WriteHeader(401)
					io.WriteString(w, `{"status":401,"subStatus":6001}`)
				}))
				defer up.Close()

				dir := t.TempDir()
				authFile := filepath.Join(dir, "tidal-auth.json")
				wantBytes := initial
				if route == "api_synthetic" {
					wantBytes = initialRefreshOnly
				}
				if err := os.WriteFile(authFile, []byte(wantBytes), 0600); err != nil {
					t.Fatal(err)
				}
				markerPath := filepath.Join(dir, "tidal-refresh-uncertain")
				switch mode {
				case "marker_dir":
					if err := os.Mkdir(markerPath, 0700); err != nil {
						t.Fatal(err)
					}
				case "corrupt_marker":
					if err := os.WriteFile(markerPath, []byte("not-a-digest\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}

				s := New(Config{AccessToken: "code", StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil)
				defer s.Close()
				if mode == "persist_error" {
					s.tidal.persistUncertain = func(string, string) error {
						return errors.New("simulated ENOSPC persisting refresh marker")
					}
				}
				srv := httptest.NewServer(s)
				defer srv.Close()
				uiPost(t, srv.URL, "scope=tidal")

				var logs lockedLogBuffer
				prev := log.Writer()
				log.SetOutput(&logs)
				defer log.SetOutput(prev)

				var req *http.Request
				switch route {
				case "proxied_grant":
					form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"failclosed-refresh"}}
					req, _ = http.NewRequest(http.MethodPost, srv.URL+"/au/oauth2/token", strings.NewReader(form.Encode()))
					req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				case "api_synthetic":
					req, _ = http.NewRequest(http.MethodGet, srv.URL+"/v1/sessions", nil)
					req.Header.Set("Authorization", "Bearer enginex-token")
				default:
					req, _ = http.NewRequest(http.MethodGet, srv.URL+"/v1/sessions", nil)
					req.Header.Set("Authorization", "Bearer failclosed-access")
				}
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()

				if resp.StatusCode != http.StatusServiceUnavailable {
					t.Fatalf("status = %d, want 503", resp.StatusCode)
				}
				if got := submits.Load(); got != 0 {
					t.Fatalf("upstream token submits = %d, want 0 (must fail closed before sending)", got)
				}
				gotBytes, err := os.ReadFile(authFile)
				if err != nil || string(gotBytes) != wantBytes {
					t.Fatalf("tidal-auth.json changed: got=%q err=%v want=%q", gotBytes, err, wantBytes)
				}
				diag := logs.String()
				if !strings.Contains(diag, keepMessage) {
					t.Fatalf("missing keeping-session log: %q", diag)
				}
				if strings.Contains(diag, "failclosed-access") || strings.Contains(diag, "failclosed-refresh") {
					t.Fatalf("credential leaked into log: %q", diag)
				}
			})
		}
	}
}

// TestS10SaveRotatedPairFailureKeepsMarkerAndSuppressesReplay verifies that if
// upstream returns 200 OK with a rotated token pair but persisting the new
// tidal-auth.json fails, the pre-request marker is KEPT on disk, the old
// tidal-auth.json is preserved byte-for-byte, 503 is returned, and a restarted
// gateway still suppresses resubmitting the consumed grant until fresh login.
func TestS10SaveRotatedPairFailureKeepsMarkerAndSuppressesReplay(t *testing.T) {
	const initial = `{"accessToken":"gen1-access","refreshToken":"gen1-refresh"}`
	for _, route := range []string{"api", "grant"} {
		t.Run(route, func(t *testing.T) {
			var submits atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/oauth2/token") {
					_ = r.ParseForm()
					if r.Form.Get("grant_type") == "urn:ietf:params:oauth:grant-type:device_code" {
						io.WriteString(w, `{"access_token":"gen2-access","refresh_token":"gen2-refresh"}`)
						return
					}
					if submits.Add(1) == 1 {
						w.Header().Set("Content-Type", "application/json")
						io.WriteString(w, `{"access_token":"lost-new-access","refresh_token":"lost-new-refresh"}`)
						return
					}
					w.WriteHeader(400)
					io.WriteString(w, `{"error":"invalid_grant"}`)
					return
				}
				if r.Header.Get("Authorization") == "Bearer gen2-access" {
					io.WriteString(w, `{"userId":42}`)
					return
				}
				w.WriteHeader(401)
				io.WriteString(w, `{"status":401,"subStatus":6001}`)
			}))
			defer up.Close()

			dir := t.TempDir()
			authFile := filepath.Join(dir, "tidal-auth.json")
			markerFile := filepath.Join(dir, "tidal-refresh-uncertain")
			if err := os.WriteFile(authFile, []byte(initial), 0600); err != nil {
				t.Fatal(err)
			}

			s1 := New(Config{AccessToken: "code", StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil)
			s1.tidal.persistAuth = func(string, []byte) error {
				return errors.New("simulated ENOSPC persisting tidal-auth.json")
			}
			srv1 := httptest.NewServer(s1)
			uiPost(t, srv1.URL, "scope=tidal")

			send := func(srv *httptest.Server, rRoute string) int {
				var req *http.Request
				if rRoute == "grant" {
					form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"gen1-refresh"}}
					req, _ = http.NewRequest(http.MethodPost, srv.URL+"/au/oauth2/token", strings.NewReader(form.Encode()))
					req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				} else {
					req, _ = http.NewRequest(http.MethodGet, srv.URL+"/v1/sessions", nil)
				}
				req.Header.Set("Authorization", "Bearer gen1-access")
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				return resp.StatusCode
			}

			if code := send(srv1, route); code != http.StatusServiceUnavailable {
				t.Fatalf("first request status = %d, want 503 when saving rotated pair fails", code)
			}
			srv1.Close()
			s1.Close()

			// Marker must remain on disk bound to gen1-refresh, and old auth must be intact.
			markerBytes, err := os.ReadFile(markerFile)
			if err != nil || strings.TrimSpace(string(markerBytes)) != refreshGrantDigest("gen1-refresh") {
				t.Fatalf("marker after failed auth save = %q err=%v, want digest for gen1-refresh", markerBytes, err)
			}
			authBytes, err := os.ReadFile(authFile)
			if err != nil || string(authBytes) != initial {
				t.Fatalf("tidal-auth.json changed on failed save: %q err=%v", authBytes, err)
			}

			// Restarted process (storage healthy again) must NOT replay the consumed gen1-refresh.
			s2 := New(Config{AccessToken: "code", StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil)
			defer s2.Close()
			srv2 := httptest.NewServer(s2)
			defer srv2.Close()
			uiPost(t, srv2.URL, "scope=tidal")
			if code := send(srv2, "api"); code != http.StatusServiceUnavailable {
				t.Fatalf("post-restart api status = %d, want 503", code)
			}
			if code := send(srv2, "grant"); code != http.StatusServiceUnavailable {
				t.Fatalf("post-restart grant status = %d, want 503", code)
			}
			if got := submits.Load(); got != 1 {
				t.Fatalf("total refresh submits = %d, want 1", got)
			}

			// Fresh device_code login persists gen2 and clears the marker cleanly.
			pairReq, _ := http.NewRequest(http.MethodPost, srv2.URL+"/au/oauth2/token", strings.NewReader("grant_type=urn:ietf:params:oauth:grant-type:device_code&device_code=dev-1"))
			pairReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			pairResp, err := srv2.Client().Do(pairReq)
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, pairResp.Body)
			pairResp.Body.Close()
			if pairResp.StatusCode != http.StatusOK {
				t.Fatalf("device_code re-pair status = %d, want 200", pairResp.StatusCode)
			}
			if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
				t.Fatalf("marker should be removed after fresh login, stat err=%v", err)
			}
			if code := send(srv2, "api"); code != http.StatusOK {
				t.Fatalf("post-login api status = %d, want 200", code)
			}
		})
	}
}

// TestS10CleanRestartRefreshAndRevocationControls verifies that confirmed safe
// outcomes (successful rotation, pre-connect dial/DNS failure, and clean
// invalid_grant revocation) clear the pre-request marker so clean restarts and
// genuine revocations work on both internal and proxied routes.
func TestS10CleanRestartRefreshAndRevocationControls(t *testing.T) {
	t.Run("clean_rotation_clears_marker_across_restart", func(t *testing.T) {
		var refreshes atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/oauth2/token") {
				switch refreshes.Add(1) {
				case 1:
					io.WriteString(w, `{"access_token":"gen2-access","refresh_token":"gen2-refresh"}`)
				case 2:
					io.WriteString(w, `{"access_token":"gen3-access","refresh_token":"gen3-refresh"}`)
				default:
					w.WriteHeader(500)
				}
				return
			}
			if r.Header.Get("Authorization") == "Bearer gen2-access" && refreshes.Load() == 1 {
				io.WriteString(w, `{"userId":42}`)
				return
			}
			if r.Header.Get("Authorization") == "Bearer gen3-access" {
				io.WriteString(w, `{"userId":42}`)
				return
			}
			w.WriteHeader(401)
			io.WriteString(w, `{"status":401,"subStatus":6001}`)
		}))
		defer up.Close()

		dir := t.TempDir()
		authFile := filepath.Join(dir, "tidal-auth.json")
		markerFile := filepath.Join(dir, "tidal-refresh-uncertain")
		if err := os.WriteFile(authFile, []byte(`{"accessToken":"gen1-access","refreshToken":"gen1-refresh"}`), 0600); err != nil {
			t.Fatal(err)
		}

		// Process 1: clean internal refresh gen1 -> gen2 clears marker.
		s1 := New(Config{AccessToken: "code", StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil)
		srv1 := httptest.NewServer(s1)
		uiPost(t, srv1.URL, "scope=tidal")
		req1, _ := http.NewRequest(http.MethodGet, srv1.URL+"/v1/sessions", nil)
		req1.Header.Set("Authorization", "Bearer gen1-access")
		res1, err := srv1.Client().Do(req1)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res1.Body)
		res1.Body.Close()
		srv1.Close()
		s1.Close()
		if res1.StatusCode != 200 {
			t.Fatalf("first clean refresh status = %d, want 200", res1.StatusCode)
		}
		if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
			t.Fatalf("marker left behind after clean rotation, stat err=%v", err)
		}

		// Process 2 (clean restart): proxied refresh gen2 -> gen3 succeeds and clears marker.
		s2 := New(Config{AccessToken: "code", StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil)
		defer s2.Close()
		srv2 := httptest.NewServer(s2)
		defer srv2.Close()
		uiPost(t, srv2.URL, "scope=tidal")
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"gen2-refresh"}}
		req2, _ := http.NewRequest(http.MethodPost, srv2.URL+"/au/oauth2/token", strings.NewReader(form.Encode()))
		req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res2, err := srv2.Client().Do(req2)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res2.Body)
		res2.Body.Close()
		if res2.StatusCode != 200 || refreshes.Load() != 2 {
			t.Fatalf("clean restart proxied refresh status=%d refreshes=%d, want 200/2", res2.StatusCode, refreshes.Load())
		}
		if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
			t.Fatalf("marker left behind after proxied clean rotation, stat err=%v", err)
		}
	})

	t.Run("preconnect_dial_failure_clears_marker_and_recovers_after_restart", func(t *testing.T) {
		var online atomic.Bool
		var submits atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/oauth2/token") {
				submits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"access_token":"recovered-access","refresh_token":"recovered-refresh"}`)
				return
			}
			w.WriteHeader(401)
			io.WriteString(w, `{"status":401,"subStatus":6001}`)
		}))
		defer up.Close()

		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/oauth2/token") && !online.Load() {
					return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("network is unreachable")}
				}
				return http.DefaultTransport.RoundTrip(r)
			}),
		}

		dir := t.TempDir()
		authFile := filepath.Join(dir, "tidal-auth.json")
		markerFile := filepath.Join(dir, "tidal-refresh-uncertain")
		if err := os.WriteFile(authFile, []byte(`{"accessToken":"old-access","refreshToken":"old-refresh"}`), 0600); err != nil {
			t.Fatal(err)
		}

		// Process 1: proxied refresh hits pre-connect dial error -> 503, 0 submits, marker cleared.
		s1 := New(Config{AccessToken: "code", StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: up.URL, TidalAuthURL: up.URL, HTTP: httpClient}, nil)
		srv1 := httptest.NewServer(s1)
		uiPost(t, srv1.URL, "scope=tidal")
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"old-refresh"}}
		req1, _ := http.NewRequest(http.MethodPost, srv1.URL+"/au/oauth2/token", strings.NewReader(form.Encode()))
		req1.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res1, err := srv1.Client().Do(req1)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res1.Body)
		res1.Body.Close()
		srv1.Close()
		s1.Close()
		if res1.StatusCode != 503 || submits.Load() != 0 {
			t.Fatalf("pre-connect proxied refresh status=%d submits=%d, want 503/0", res1.StatusCode, submits.Load())
		}
		if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
			t.Fatalf("marker left behind after confirmed pre-connect failure, stat err=%v", err)
		}

		// Process 2 (after restart, network restored): unspent grant rotates cleanly.
		online.Store(true)
		s2 := New(Config{AccessToken: "code", StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: up.URL, TidalAuthURL: up.URL, HTTP: httpClient}, nil)
		defer s2.Close()
		srv2 := httptest.NewServer(s2)
		defer srv2.Close()
		uiPost(t, srv2.URL, "scope=tidal")
		req2, _ := http.NewRequest(http.MethodPost, srv2.URL+"/au/oauth2/token", strings.NewReader(form.Encode()))
		req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res2, err := srv2.Client().Do(req2)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res2.Body)
		res2.Body.Close()
		if res2.StatusCode != 200 || submits.Load() != 1 {
			t.Fatalf("post-restart recovered refresh status=%d submits=%d, want 200/1", res2.StatusCode, submits.Load())
		}
		if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
			t.Fatalf("marker left behind after recovery, stat err=%v", err)
		}
	})

	for _, tc := range []struct {
		name  string
		route string
		code  int
	}{
		{"clean_api_invalid_grant_400", "api", 400},
		{"clean_grant_invalid_grant_401", "grant", 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var submits atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/oauth2/token") {
					submits.Add(1)
					w.WriteHeader(tc.code)
					io.WriteString(w, `{"error":"invalid_grant"}`)
					return
				}
				w.WriteHeader(401)
				io.WriteString(w, `{"status":401,"subStatus":6001}`)
			}))
			defer up.Close()

			dir := t.TempDir()
			authFile := filepath.Join(dir, "tidal-auth.json")
			markerFile := filepath.Join(dir, "tidal-refresh-uncertain")
			if err := os.WriteFile(authFile, []byte(`{"accessToken":"revoked-access","refreshToken":"revoked-refresh"}`), 0600); err != nil {
				t.Fatal(err)
			}
			s := New(Config{AccessToken: "code", StateDir: dir, UIDir: t.TempDir(), TidalAPIURL: up.URL, TidalAuthURL: up.URL}, nil)
			defer s.Close()
			srv := httptest.NewServer(s)
			defer srv.Close()
			uiPost(t, srv.URL, "scope=tidal")

			var req *http.Request
			if tc.route == "grant" {
				form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"revoked-refresh"}}
				req, _ = http.NewRequest(http.MethodPost, srv.URL+"/au/oauth2/token", strings.NewReader(form.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			} else {
				req, _ = http.NewRequest(http.MethodGet, srv.URL+"/v1/sessions", nil)
				req.Header.Set("Authorization", "Bearer revoked-access")
			}
			res, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, res.Body)
			res.Body.Close()

			if res.StatusCode != 401 || submits.Load() != 1 {
				t.Fatalf("clean revocation status=%d submits=%d, want 401/1", res.StatusCode, submits.Load())
			}
			if _, err := os.Stat(authFile); !os.IsNotExist(err) {
				t.Fatalf("tidal-auth.json should be removed on clean revocation, stat err=%v", err)
			}
			if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
				t.Fatalf("marker should be removed on clean revocation, stat err=%v", err)
			}
		})
	}
}
