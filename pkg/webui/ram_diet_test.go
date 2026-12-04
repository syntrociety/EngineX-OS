package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/prolink"
)

func TestBroadcastIdleZeroAlloc(t *testing.T) {
	s := New(Config{AccessToken: "tok", UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.RegisterBroadcastRoutes()

	if s.BroadcastEnabled() {
		t.Fatal("broadcast unexpectedly enabled by default")
	}
	if s.loadedBroadcaster() != nil {
		t.Fatal("BroadcastEnabled instantiated Broadcaster while disabled")
	}

	req := httptest.NewRequest(http.MethodGet, "/api/broadcast", nil)
	req.Header.Set("Authorization", "Bearer tok")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/broadcast: %d %s", w.Code, w.Body.String())
	}
	if s.loadedBroadcaster() != nil {
		t.Fatal("GET /api/broadcast instantiated Broadcaster while disabled")
	}

	req = httptest.NewRequest(http.MethodGet, "/live.wav", nil)
	w = httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /live.wav while disabled = %d, want 503", w.Code)
	}
	if s.loadedBroadcaster() != nil {
		t.Fatal("GET /live.wav instantiated Broadcaster while disabled")
	}
}

func TestArtCacheTotalByteBudgetAndClear(t *testing.T) {
	e := newRbxEnv(t, nil)
	bigCover := append(bytes.Clone(testJPEG), make([]byte, 350<<10)...)
	art := map[uint32][]byte{}
	for i := uint32(1); i <= 20; i++ {
		art[i] = bigCover
	}
	useArtLink(nil, art)
	g := e.s.tidal
	for i := 1; i <= 20; i++ {
		if g.artBytes(context.Background(), "rekordbox-art://127.0.0.1/"+strconv.Itoa(i)) == nil {
			t.Fatalf("cover %d fetch failed", i)
		}
	}
	g.artMu.Lock()
	totalBytes := g.artCacheBytes
	entries := len(g.artCache)
	ages := len(g.artAge)
	g.artMu.Unlock()
	if totalBytes > maxArtCacheBytes || entries != ages {
		t.Fatalf("artCache exceeded budget: bytes=%d max=%d entries=%d ages=%d", totalBytes, maxArtCacheBytes, entries, ages)
	}
	g.clearArtCache()
	g.artMu.Lock()
	if len(g.artCache) != 0 || len(g.artAge) != 0 || g.artCacheBytes != 0 {
		g.artMu.Unlock()
		t.Fatal("clearArtCache did not empty cache")
	}
	g.artMu.Unlock()
}

func TestBrowseAndSearchCacheBoundsAndClear(t *testing.T) {
	if browseMemoryBytes > 4<<20 {
		t.Fatalf("browseMemoryBytes = %d, want <= 4MiB", browseMemoryBytes)
	}
	sc := newSearchCache()
	blob := make([]byte, 256<<10)
	for i := 0; i < searchCacheMaxEntries+8; i++ {
		sc.mu.Lock()
		sc.insert(browseKey("spotify", "s", "tracks", strconv.Itoa(i)), &browseEntry{data: blob, used: time.Now()})
		sc.mu.Unlock()
	}
	sc.mu.Lock()
	if sc.bytes > searchCacheMaxBytes || len(sc.entries) > searchCacheMaxEntries {
		sc.mu.Unlock()
		t.Fatalf("searchCache exceeded budget: bytes=%d entries=%d", sc.bytes, len(sc.entries))
	}
	sc.mu.Unlock()

	sc.clearMemory()
	sc.mu.Lock()
	if len(sc.entries) != 0 || sc.bytes != 0 {
		sc.mu.Unlock()
		t.Fatal("searchCache.clearMemory did not release entries")
	}
	sc.mu.Unlock()
}

func TestShadowLazyDebugAndRelease(t *testing.T) {
	uiDir := t.TempDir()
	os.WriteFile(filepath.Join(uiDir, "settings.conf"), []byte("four_deck_waveform=1\n"), 0o600)
	s := New(Config{AccessToken: "tok", UIDir: uiDir, StateDir: t.TempDir()}, nil)
	defer s.Close()

	// Debug ring starts nil while debugTelemetry is off.
	s.shadow.dbg.mu.Lock()
	if s.shadow.dbg.ring != nil {
		s.shadow.dbg.mu.Unlock()
		t.Fatal("shadowDebug ring eagerly allocated at startup")
	}
	s.shadow.dbg.mu.Unlock()

	s.shadow.dbg.set(true)
	s.shadow.dbg.event("test", map[string]any{"ok": true})
	s.shadow.dbg.mu.Lock()
	if len(s.shadow.dbg.ring) != 400 {
		s.shadow.dbg.mu.Unlock()
		t.Fatalf("debug ring len = %d, want 400", len(s.shadow.dbg.ring))
	}
	s.shadow.dbg.mu.Unlock()

	s.shadow.dbg.set(false)
	s.shadow.dbg.mu.Lock()
	if s.shadow.dbg.ring != nil {
		s.shadow.dbg.mu.Unlock()
		t.Fatal("shadowDebug ring not cleared on disable")
	}
	s.shadow.dbg.mu.Unlock()

	// Turning FourDeckWaveform off releases display caches.
	s.shadow.display.mu.Lock()
	s.shadow.display.entries = map[string]*shadowDisplayEntry{"k": {at: time.Now()}}
	s.shadow.display.mu.Unlock()
	s.uiMu.Lock()
	v := s.loadUI()
	v.FourDeckWaveform = false
	err := s.saveUI(v)
	s.uiMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	s.shadow.display.mu.Lock()
	if s.shadow.display.entries != nil {
		s.shadow.display.mu.Unlock()
		t.Fatal("display cache not released when FourDeckWaveform disabled")
	}
	s.shadow.display.mu.Unlock()
}

func TestProlinkDiagOffDoesNotFailUDP50000(t *testing.T) {
	d := prolinkDiag{
		Interfaces: []diagIface{
			{Name: "eth0", Up: true, IPv4: "192.0.2.10"},
		},
		Ports: []diagPort{
			{Proto: "udp", Port: 50000, Role: "discovery", Listening: false},
			{Proto: "udp", Port: 50001, Role: "beat", Listening: false},
			{Proto: "udp", Port: 50002, Role: "status", Listening: false},
		},
	}
	d.Settings.ProlinkShare = false
	for _, c := range d.checks() {
		if c.Level == "FAIL" && (c.Item == "udp 50000" || c.Item == "udp 50001" || c.Item == "udp 50002") {
			t.Fatalf("closed port %s reported FAIL while prolink_share=0: %+v", c.Item, c)
		}
	}
	raw, err := json.Marshal(d.checks())
	if err != nil || bytes.Contains(raw, []byte("50000")) && net.ParseIP("192.0.2.10") == nil {
		t.Fatal(err)
	}
}

func TestProlinkDisabledIgnoresStaleLiveSnapshotAndDiagPeers(t *testing.T) {
	uiDir := t.TempDir()
	stateDir := t.TempDir()
	staleLive := filepath.Join(t.TempDir(), "enginex-prolink.json")
	t.Setenv("ENGINEX_PROLINK_STATE", staleLive)
	procNetDir = t.TempDir()
	t.Cleanup(func() { procNetDir = "/proc/net" })

	if err := os.WriteFile(filepath.Join(uiDir, "settings.conf"), []byte("prolink_share=0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapBytes, _ := json.Marshal(prolink.Snapshot{
		UpdatedAt: time.Now(),
		Devices: []prolink.Device{{
			Number:   1,
			Name:     "CDJ-3000",
			Address:  "192.0.2.44",
			BPM:      128,
			Playing:  true,
			LastSeen: time.Now(),
		}},
	})
	if err := os.WriteFile(staleLive, snapBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	s := New(Config{AccessToken: "tok", UIDir: uiDir, StateDir: stateDir}, nil)
	defer s.Close()
	s.SetEmbeddedProlinkManaged(true)

	req := httptest.NewRequest(http.MethodGet, "/v1/enginex/prolink", nil)
	req.RemoteAddr = "127.0.0.1:4000"
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /v1/enginex/prolink = %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Share   bool                      `json:"share"`
		Devices []prolink.Device          `json:"devices"`
		Decks   map[string]prolink.Device `json:"decks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Share || len(resp.Devices) != 0 || len(resp.Decks) != 0 {
		t.Fatalf("served stale snapshot while prolink_share=0: %+v", resp)
	}

	diagReq := httptest.NewRequest(http.MethodGet, "/api/prolink/diag", nil)
	diagReq.RemoteAddr = "192.0.2.9:1"
	diagReq.Header.Set("Authorization", "Bearer tok")
	diagW := httptest.NewRecorder()
	s.ServeHTTP(diagW, diagReq)
	if diagW.Code != http.StatusOK {
		t.Fatalf("GET /api/prolink/diag = %d: %s", diagW.Code, diagW.Body.String())
	}
	var diag prolinkDiag
	if err := json.Unmarshal(diagW.Body.Bytes(), &diag); err != nil {
		t.Fatal(err)
	}
	if len(diag.Peers) != 0 {
		t.Fatalf("diag exposed %d stale peers while prolink_share=0: %+v", len(diag.Peers), diag.Peers)
	}
	for _, c := range diag.Checks {
		if c.Level == "FAIL" && (c.Item == "udp 50000" || c.Item == "udp 50001" || c.Item == "udp 50002") {
			t.Fatalf("diag emitted UDP FAIL while prolink_share=0: %+v", c)
		}
	}

	// Enabling prolink_share resumes reading live snapshot cleanly.
	if err := os.WriteFile(filepath.Join(uiDir, "settings.conf"), []byte("prolink_share=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w2 := httptest.NewRecorder()
	s.ServeHTTP(w2, req)
	var resp2 struct {
		Share   bool                      `json:"share"`
		Devices []prolink.Device          `json:"devices"`
		Decks   map[string]prolink.Device `json:"decks"`
	}
	if err := json.Unmarshal(w2.Body.Bytes(), &resp2); err != nil {
		t.Fatal(err)
	}
	if !resp2.Share || len(resp2.Devices) != 1 || resp2.Decks["1"].Name != "CDJ-3000" {
		t.Fatalf("live snapshot not visible after enabling prolink_share=1: %+v", resp2)
	}
}

func TestProlinkToggleDoesNotDeadlockWithExportPeers(t *testing.T) {
	uiDir := t.TempDir()
	stateDir := t.TempDir()
	t.Setenv("ENGINEX_PROLINK_STATE", filepath.Join(t.TempDir(), "none.json"))
	if err := os.WriteFile(filepath.Join(uiDir, "settings.conf"), []byte("prolink_share=0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{AccessToken: "tok", UIDir: uiDir, StateDir: stateDir}, nil)
	defer s.Close()
	if s.prolinkExport == nil {
		t.Fatal("expected default non-nil prolinkExport")
	}
	s.SetEmbeddedProlinkManaged(true)

	call := func(target string) int {
		done := make(chan int, 1)
		go func() {
			req := httptest.NewRequest(http.MethodPost, target, nil)
			req.RemoteAddr = "127.0.0.1:4000"
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			done <- w.Code
		}()
		select {
		case code := <-done:
			return code
		case <-time.After(5 * time.Second):
			t.Fatalf("deadlock toggling %s with non-nil prolinkExport", target)
			return 0
		}
	}

	if code := call("/v1/enginex/prolink?share=1"); code != http.StatusOK {
		t.Fatalf("POST /v1/enginex/prolink?share=1 = %d", code)
	}
	if code := call("/v1/enginex/prolink?share=0"); code != http.StatusOK {
		t.Fatalf("POST /v1/enginex/prolink?share=0 = %d", code)
	}
	if code := call("/v1/enginex/ui?prolinkShare=1"); code != http.StatusOK {
		t.Fatalf("POST /v1/enginex/ui?prolinkShare=1 = %d", code)
	}
	if code := call("/v1/enginex/ui?prolinkShare=0"); code != http.StatusOK {
		t.Fatalf("POST /v1/enginex/ui?prolinkShare=0 = %d", code)
	}
}
