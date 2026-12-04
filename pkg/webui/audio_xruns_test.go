package webui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setAudioXrunsPathsForTest(t *testing.T, statePath, asoundDir string) {
	t.Helper()
	oldState, oldProc := audioXrunsStatePath, procAsoundDir
	audioXrunsStatePath = statePath
	procAsoundDir = asoundDir
	t.Cleanup(func() {
		audioXrunsStatePath = oldState
		procAsoundDir = oldProc
	})
}

func TestReadAudioXrunsAndProcAsound(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "audio-xruns")
	asound := filepath.Join(dir, "asound")

	// Missing files return inactive defaults without failing.
	setAudioXrunsPathsForTest(t, state, asound)
	snap := readAudioXruns()
	if snap.HookActive || snap.Xruns != 0 || snap.EBADFDRecoveries != 0 || len(snap.PCM) != 0 {
		t.Fatalf("missing files snapshot = %+v", snap)
	}

	// Malformed file without pid/xruns stays inactive.
	if err := os.WriteFile(state, []byte("junk\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if snap := readAudioXruns(); snap.HookActive {
		t.Fatalf("malformed file marked HookActive: %+v", snap)
	}

	// Valid hook counter file + synthetic /proc/asound card/substream statuses.
	content := "pid=4321\nxruns=7\nebadfd_recoveries=2\nlast_xrun_at=1700000123\nrate=48000\n"
	if err := os.WriteFile(state, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	sub0 := filepath.Join(asound, "card0", "pcm0p", "sub0")
	sub1 := filepath.Join(asound, "card1", "pcm0p", "sub0")
	if err := os.MkdirAll(sub0, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub0, "status"), []byte("state: XRUN\nowner_pid   : 4321\ntrigger_time: 123.456789\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub1, "status"), []byte("closed\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	snap = readAudioXruns()
	if !snap.HookActive || snap.PID != 4321 || snap.Xruns != 7 || snap.EBADFDRecoveries != 2 || snap.LastXrunAt != 1700000123 || snap.RateHz != 48000 {
		t.Fatalf("parsed counter mismatch: %+v", snap)
	}
	if len(snap.PCM) != 2 || snap.PCM[0].Card != "card0" || snap.PCM[0].State != "XRUN" || snap.PCM[0].TriggerTime != "123.456789" {
		t.Fatalf("parsed sub0 mismatch: %+v", snap.PCM)
	}
	if snap.PCM[1].Card != "card1" || snap.PCM[1].State != "closed" {
		t.Fatalf("parsed sub1 mismatch: %+v", snap.PCM)
	}
	hdr := formatAudioXrunsHeader(snap)
	for _, want := range []string{"# audio-xruns: hook=active", "xruns=7", "ebadfd_recoveries=2", "last_xrun_at=1700000123", "rate=48000", "pid=4321", "pcm=card0/pcm0p/sub0:XRUN,card1/pcm0p/sub0:closed"} {
		if !strings.Contains(hdr, want) {
			t.Fatalf("header missing %q: %q", want, hdr)
		}
	}
}

func TestAudioXrunsEndpointsAndLogHeader(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "audio-xruns")
	asound := filepath.Join(dir, "asound")
	sub0 := filepath.Join(asound, "card0", "pcm0p", "sub0")
	if err := os.MkdirAll(sub0, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state, []byte("pid=99\nxruns=4\nebadfd_recoveries=1\nlast_xrun_at=1700000999\nrate=44100\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub0, "status"), []byte("state: RUNNING\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setAudioXrunsPathsForTest(t, state, asound)

	s := New(Config{AccessToken: "console-code", UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()

	// /api/audio-xruns requires console auth.
	unauth := httptest.NewRecorder()
	s.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, "/api/audio-xruns", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/audio-xruns: %d", unauth.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/audio-xruns", nil)
	req.Header.Set("Authorization", "Bearer console-code")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("/api/audio-xruns: %d %s", w.Code, w.Body.String())
	}
	var got AudioXrunsSnapshot
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || !got.HookActive || got.Xruns != 4 || got.EBADFDRecoveries != 1 || got.RateHz != 44100 || len(got.PCM) != 1 || got.PCM[0].State != "RUNNING" {
		t.Fatalf("/api/audio-xruns payload: %+v (err=%v)", got, err)
	}

	// /v1/enginex/audio-xruns is reachable on loopback through ServeHTTP without console auth.
	gwReq := httptest.NewRequest(http.MethodGet, "/v1/enginex/audio-xruns", nil)
	gwReq.RemoteAddr = "127.0.0.1:41234"
	gwRec := httptest.NewRecorder()
	s.ServeHTTP(gwRec, gwReq)
	if gwRec.Code != http.StatusOK {
		t.Fatalf("/v1/enginex/audio-xruns: %d %s", gwRec.Code, gwRec.Body.String())
	}
	var gw AudioXrunsSnapshot
	if err := json.Unmarshal(gwRec.Body.Bytes(), &gw); err != nil || !gw.HookActive || gw.Xruns != 4 {
		t.Fatalf("/v1/enginex/audio-xruns payload: %+v (err=%v)", gw, err)
	}

	// Log download prepends # audio-xruns: header while honoring logDownloadLimit.
	jdir := t.TempDir()
	fixture := filepath.Join(jdir, "engine.json")
	if err := os.WriteFile(fixture, bytes.Repeat(logEntry(strings.Repeat("v", 1000)), 6000), 0o600); err != nil {
		t.Fatal(err)
	}
	jscript := fmt.Sprintf("#!/bin/sh\ncat '%s'\n", fixture)
	if err := os.WriteFile(filepath.Join(jdir, "journalctl"), []byte(jscript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", jdir+":"+os.Getenv("PATH"))

	lreq := httptest.NewRequest(http.MethodGet, "/api/logs", nil)
	lreq.Header.Set("Authorization", "Bearer console-code")
	lw := httptest.NewRecorder()
	s.ServeHTTP(lw, lreq)
	body := lw.Body.String()
	if lw.Code != http.StatusOK || lw.Body.Len() > logDownloadLimit || !strings.HasPrefix(body, "# audio-xruns: hook=active xruns=4 ebadfd_recoveries=1") || !strings.HasSuffix(body, logTruncated) {
		t.Fatalf("/api/logs header/size failure: code=%d len=%d prefix=%q", lw.Code, lw.Body.Len(), body[:min(120, len(body))])
	}
}
