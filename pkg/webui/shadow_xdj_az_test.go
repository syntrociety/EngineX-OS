package webui

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	"github.com/Cd1s/EngineX-OS/pkg/prolink"
)

// Reproduces two SC6000s (1+3 and 2+4) linked to each other AND to an XDJ-AZ.
// Unloaded decks on the sibling SC6000 must yield their shadow slots to loaded
// or playing XDJ-AZ decks instead of starving them out, while loaded sibling
// SC6000 decks are never evicted.
func TestShadowTwoSC6000sWithXDJAZYieldsEmptyPeerSlots(t *testing.T) {
	oldBoard := deviceCompatiblePath
	deviceCompatiblePath = filepath.Join(t.TempDir(), "compatible")
	t.Cleanup(func() { deviceCompatiblePath = oldBoard })
	_ = os.WriteFile(deviceCompatiblePath, []byte("inmusic,jp13\x00"), 0o600)

	azUSB := t.TempDir()
	testfixture.Export(t, azUSB)
	nfs := &prolink.NFSServer{Root: azUSB}
	if err := nfs.Listen("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nfs.Close)

	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = t.TempDir(), t.TempDir()
	s.shadow.cdjPortmap = nfs.PortmapPort()
	now := time.Now()

	setSibling := func(d2Loaded, d4Loaded bool) {
		s.shadow.mu.Lock()
		defer s.shadow.mu.Unlock()
		p2 := peerDeck{deckState: deckState{Deck: 2, Active: true}, ip: "192.0.2.60", at: now}
		if d2Loaded {
			p2.Key, p2.Ext, p2.Name, p2.Title = "sc6000-2", ".flac", "sc2.flac", "SC6000 Track 2"
		}
		p4 := peerDeck{deckState: deckState{Deck: 4}, ip: "192.0.2.60", at: now}
		if d4Loaded {
			p4.Key, p4.Ext, p4.Name, p4.Title = "sc6000-4", ".flac", "sc4.flac", "SC6000 Track 4"
		}
		s.shadow.peerDecks[2] = p2
		s.shadow.peerDecks[4] = p4
	}
	setAZ := func(devs ...prolink.Device) {
		prolinkMu.Lock()
		postedDevices[s] = map[string]prolink.Device{}
		for _, d := range devs {
			postedDevices[s][deviceKey(d)] = d
		}
		prolinkMu.Unlock()
	}
	byDeck := func(out []deckState) map[int]deckState {
		m := map[int]deckState{}
		for _, d := range out {
			m[d.Deck] = d
		}
		return m
	}

	az1Playing := prolink.Device{Address: "127.0.0.1", Name: "XDJ-AZ", Number: 1, SourcePlayer: 1, SourceSlot: 3, TrackID: 2, PacketType: 0x0a, Playing: true, BPM: 124, Title: "AZ Deck 1", LastSeen: now}
	az2Idle := prolink.Device{Address: "127.0.0.1", Name: "XDJ-AZ", Number: 2, SourcePlayer: 0, SourceSlot: 0, TrackID: 0, PacketType: 0x0a, Playing: false, LastSeen: now}
	az2Loaded := prolink.Device{Address: "127.0.0.1", Name: "XDJ-AZ", Number: 2, SourcePlayer: 1, SourceSlot: 3, TrackID: 1, PacketType: 0x0a, Playing: false, BPM: 120, Title: "AZ Deck 2", LastSeen: now}

	// Case 1: Sibling SC6000 has both decks empty; XDJ-AZ Deck 1 is playing (Deck 2 idle).
	// Empty Deck 2 yields first so AZ Deck 1 lands on primary shadow Deck 2 (visible in both 2- and 4-waveform views).
	setSibling(false, false)
	setAZ(az1Playing, az2Idle)
	for name, out := range map[string][]deckState{
		"auto":    s.shadowCompose("13", now),
		"display": s.shadowComposeDisplay("13", now),
	} {
		got := byDeck(out)
		if got[2].Title != "AZ Deck 1" || !got[2].Playing {
			t.Fatalf("%s: expected XDJ-AZ Deck 1 on primary shadow Deck 2, got %+v", name, out)
		}
	}

	// Case 1b: Sibling SC6000 is on empty Layer B (Deck 4 active=true, Deck 2 empty active=false);
	// empty active Deck 4 yields so Paired Player (2 Waveforms) does not stay pinned to empty Deck 4.
	s.shadow.mu.Lock()
	s.shadow.peerDecks[2] = peerDeck{deckState: deckState{Deck: 2, Active: false}, ip: "192.0.2.60", at: now}
	s.shadow.peerDecks[4] = peerDeck{deckState: deckState{Deck: 4, Active: true}, ip: "192.0.2.60", at: now}
	s.shadow.mu.Unlock()
	setAZ(az1Playing, az2Idle)
	got := byDeck(s.shadowComposeDisplay("13", now))
	if got[4].Title != "AZ Deck 1" || !got[4].Playing || got[2].Active {
		t.Fatalf("empty active Deck 4 should yield to XDJ-AZ Deck 1: got %+v", got)
	}

	// Case 2: Sibling SC6000 empty; XDJ-AZ Decks 1 & 2 both loaded -> both shadow slots show XDJ-AZ.
	setSibling(false, false)
	setAZ(az1Playing, az2Loaded)
	got = byDeck(s.shadowComposeDisplay("13", now))
	if got[2].Title != "AZ Deck 2" || got[4].Title != "AZ Deck 1" {
		t.Fatalf("both XDJ-AZ decks should occupy empty sibling slots: got %+v", got)
	}

	// Case 3: Sibling SC6000 Deck 2 LOADED, Deck 4 EMPTY; XDJ-AZ Deck 1 playing & Deck 2 idle.
	// Loaded SC6000 Deck 2 stays on Deck 2; empty Deck 4 yields to PLAYING XDJ-AZ Deck 1 (not idle Deck 2).
	setSibling(true, false)
	setAZ(az1Playing, az2Idle)
	got = byDeck(s.shadowComposeDisplay("13", now))
	if got[2].Title != "SC6000 Track 2" || got[4].Title != "AZ Deck 1" || !got[4].Playing {
		t.Fatalf("loaded sibling must stay on Deck 2 while playing XDJ-AZ takes empty Deck 4: got %+v", got)
	}

	// Case 4: Sibling SC6000 BOTH decks loaded -> neither is evicted by XDJ-AZ.
	setSibling(true, true)
	setAZ(az1Playing, az2Loaded)
	got = byDeck(s.shadowComposeDisplay("13", now))
	if got[2].Title != "SC6000 Track 2" || got[4].Title != "SC6000 Track 4" {
		t.Fatalf("loaded sibling SC6000 decks must never be evicted: got %+v", got)
	}

	// Case 5: XDJ-AZ idle (no tracks loaded) -> empty sibling slots stay intact.
	setSibling(false, false)
	setAZ(az2Idle)
	got = byDeck(s.shadowCompose("13", now))
	if len(got) != 2 || got[2].Title != "" || got[4].Title != "" || got[2].DisplayOnly || got[4].DisplayOnly {
		t.Fatalf("idle XDJ-AZ must leave empty EngineX peer slots intact: got %+v", got)
	}

	// Case 6: XDJ-AZ reporting an unexposed internal SourcePlayer=4 still resolves its own IP
	// instead of falling back to "network" in auto mode.
	setSibling(false, false)
	azInternalSrc := az1Playing
	azInternalSrc.SourcePlayer = 4
	setAZ(azInternalSrc)
	got = byDeck(s.shadowCompose("13", now))
	if got[2].Fallback != "" || got[2].DisplayOnly || !got[2].Loading {
		t.Fatalf("XDJ-AZ internal SourcePlayer should resolve to AZ IP and start Engine fetch: got %+v", got[2])
	}
}

func TestCDJDecksPrioritizesPlayingOverIdle(t *testing.T) {
	now := time.Now()
	idle1 := prolink.Device{Number: 1, Name: "XDJ-AZ", Address: "10.0.0.9", LastSeen: now}
	playing2 := prolink.Device{Number: 2, Name: "XDJ-AZ", Address: "10.0.0.9", TrackID: 5, Playing: true, LastSeen: now}
	loaded3 := prolink.Device{Number: 3, Name: "CDJ-3000", Address: "10.0.0.10", TrackID: 9, Playing: false, LastSeen: now}

	got := cdjDecks([]prolink.Device{idle1, playing2}, []int{4}, now)
	if len(got) != 1 || got[4].Number != 2 {
		t.Fatalf("playing AZ deck 2 should beat idle AZ deck 1 for single free slot: %+v", got)
	}
	got = cdjDecks([]prolink.Device{idle1, playing2, loaded3}, []int{2, 4}, now)
	if len(got) != 2 || got[2].Number != 2 || got[4].Number != 3 {
		t.Fatalf("playing+loaded decks should win over idle deck: %+v", got)
	}
}

func TestProlinkLinkOnlyDiagAndRBBridgeGate(t *testing.T) {
	uiDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(uiDir, "settings.conf"), []byte("prolink_share=1\n"), 0o600)
	oldDisable := hookDisablePath
	hookDisablePath = filepath.Join(t.TempDir(), "hook-disable.conf")
	t.Cleanup(func() { hookDisablePath = oldDisable })

	// 1. Hook-disabled rb-bridge keeps AllowLinkOnly exporter stopped.
	_ = os.WriteFile(hookDisablePath, []byte("rb-bridge\n"), 0o600)
	sOff := New(Config{
		UIDir:    uiDir,
		StateDir: t.TempDir(),
		ProlinkExport: prolink.ExportConfig{
			AllowLinkOnly: true,
			IP:            net.IPv4(127, 64, 0, 51),
			MAC:           net.HardwareAddr{2, 0, 0, 0, 0, 51},
			DiscoveryAddr: "127.64.0.51:0",
			StatusAddr:    "127.64.0.51:0",
			AnnounceAddr:  "127.64.0.51:9",
			BeatAddr:      "127.64.0.51:0",
			ProbeDuration: time.Millisecond,
		},
	}, nil)
	defer sOff.Close()
	if sOff.prolinkExport.Status().Enabled {
		t.Fatal("AllowLinkOnly exporter started while rb-bridge is disabled in hook-disable.conf")
	}

	// 2. With rb-bridge enabled and no local USB, link-only exporter starts cleanly,
	// ProlinkExportActive stays false (no local USB root), and /api/prolink/diag passes
	// without flagging missing UDP 111 / TCP 12523.
	_ = os.Remove(hookDisablePath)
	oldProc := procNetDir
	procNetDir = t.TempDir()
	t.Cleanup(func() { procNetDir = oldProc })

	s := New(Config{
		UIDir:       uiDir,
		StateDir:    t.TempDir(),
		AccessToken: "diag-token",
		ProlinkExport: prolink.ExportConfig{
			AllowLinkOnly: true,
			IP:            net.IPv4(127, 64, 0, 52),
			MAC:           net.HardwareAddr{2, 0, 0, 0, 0, 52},
			DiscoveryAddr: "127.64.0.52:0",
			StatusAddr:    "127.64.0.52:0",
			AnnounceAddr:  "127.64.0.52:9",
			BeatAddr:      "127.64.0.52:0",
			ProbeDuration: time.Millisecond,
		},
	}, nil)
	defer s.Close()

	if !s.prolinkExport.Status().Enabled {
		t.Fatal("AllowLinkOnly exporter did not start")
	}
	if s.prolinkExport.Status().Root != "" {
		t.Fatalf("expected empty root in link-only mode, got %q", s.prolinkExport.Status().Root)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/enginex/ui", nil)
	req.RemoteAddr = "127.0.0.1:4000"
	s.ServeHTTP(rec, req)
	var ui uiSettings
	if err := json.Unmarshal(rec.Body.Bytes(), &ui); err != nil {
		t.Fatal(err)
	}
	if !ui.ProlinkShare || ui.ProlinkExportActive {
		t.Fatalf("link-only UI flags: share=%v exportActive=%v, want true/false", ui.ProlinkShare, ui.ProlinkExportActive)
	}

	diagRec := httptest.NewRecorder()
	diagReq := httptest.NewRequest(http.MethodGet, "/v1/enginex/prolink/diag", nil)
	diagReq.RemoteAddr = "127.0.0.1:4000"
	s.ServeHTTP(diagRec, diagReq)
	var d prolinkDiag
	if err := json.Unmarshal(diagRec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	sawLinkActive := false
	for _, c := range d.Checks {
		if c.Item == "Pro DJ Link active" && c.Level == "PASS" {
			sawLinkActive = true
		}
		if c.Item == "udp 111" || c.Item == "tcp 12523" {
			t.Fatalf("link-only diag should not require NFS/DB export sockets: %+v", c)
		}
	}
	if !sawLinkActive {
		t.Fatalf("missing PASS 'Pro DJ Link active' check in %+v", d.Checks)
	}
}
