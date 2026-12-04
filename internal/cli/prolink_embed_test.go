package cli

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/prolink"
	"github.com/Cd1s/EngineX-OS/pkg/webui"
)

func TestEmbeddedProlinkFeatureGatedAndReleased(t *testing.T) {
	oldOff := rbBridgeOff
	t.Cleanup(func() { rbBridgeOff = oldOff })
	var off atomic.Bool
	rbBridgeOff = func() bool { return off.Load() }

	uiDir := t.TempDir()
	stateDir := t.TempDir()
	prolinkState := filepath.Join(t.TempDir(), "prolink.json")
	if err := os.WriteFile(filepath.Join(uiDir, "settings.conf"), []byte("prolink_share=0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ui := webui.New(webui.Config{AccessToken: "tok", UIDir: uiDir, StateDir: stateDir}, nil)
	t.Cleanup(ui.Close)

	var starts, stops atomic.Int32
	loopDone := make(chan struct{}, 4)

	mgr := newEmbeddedProlink(true, net.IPv4(127, 0, 0, 1), prolinkState, t.TempDir(), "", ui.SettingsConfPath(), ui)
	mgr.externalBusy = func() bool { return false }
	mgr.runLoop = func(ctx context.Context, opts prolinkRunOpts) error {
		starts.Add(1)
		_ = os.WriteFile(opts.StateFile, []byte(`{"devices":[]}`), 0o644)
		opts.StateWritten.Store(true)
		if opts.OnDevice != nil {
			opts.OnDevice(prolink.Device{
				Number:   2,
				Name:     "CDJ-3000",
				Address:  "127.0.0.2",
				BPM:      126,
				Playing:  true,
				LastSeen: time.Now(),
			})
		}
		<-ctx.Done()
		stops.Add(1)
		loopDone <- struct{}{}
		return nil
	}
	t.Cleanup(mgr.Stop)

	reconcileCh := make(chan struct{}, 4)
	ui.SetOnProlinkChange(func(bool) {
		select {
		case reconcileCh <- struct{}{}:
		default:
		}
	})

	// Idle/default prolink_share=0 must NOT start listener loop or allocate sockets.
	mgr.Reconcile()
	if mgr.Running() || starts.Load() != 0 {
		t.Fatalf("embedded prolink started while prolink_share=0: running=%v starts=%d", mgr.Running(), starts.Load())
	}

	// Flip prolink_share=1 via WebUI toggle -> fires OnProlinkChange and feeds UI in-process.
	req := httptest.NewRequest(http.MethodPost, "/v1/enginex/prolink?share=1", nil)
	req.RemoteAddr = "127.0.0.1:4000"
	rec := httptest.NewRecorder()
	ui.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable prolink: %d %s", rec.Code, rec.Body.String())
	}
	select {
	case <-reconcileCh:
	default:
		t.Fatal("toggling prolink_share=1 did not fire OnProlinkChange")
	}
	mgr.Reconcile()
	if !mgr.Running() {
		t.Fatalf("embedded prolink not running on prolink_share=1")
	}
	waitFor(t, "embedded prolink runner did not start", func() bool { return starts.Load() == 1 })

	waitFor(t, "in-process device observation never reached /api/prolink", func() bool {
		r := httptest.NewRequest(http.MethodGet, "/v1/enginex/prolink", nil)
		r.RemoteAddr = "127.0.0.1:4000"
		w := httptest.NewRecorder()
		ui.ServeHTTP(w, r)
		var resp struct {
			Decks map[string]prolink.Device `json:"decks"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return resp.Decks["2"].Name == "CDJ-3000"
	})

	// hook-disable.conf disabling rb-bridge must tear down running listener and clear stateFile.
	off.Store(true)
	mgr.Reconcile()
	if mgr.Running() || stops.Load() != 1 {
		t.Fatalf("rb-bridge disabled did not stop loop: running=%v stops=%d", mgr.Running(), stops.Load())
	}
	if _, err := os.Stat(prolinkState); !os.IsNotExist(err) {
		t.Fatalf("stale prolink state file remained after disable: %v", err)
	}

	// Re-enable rb-bridge, then turn off prolink_share=0 -> stops and clears embedded state.
	off.Store(false)
	mgr.Reconcile()
	if !mgr.Running() {
		t.Fatalf("embedded prolink did not restart after rb-bridge re-enabled")
	}
	waitFor(t, "embedded prolink runner did not restart", func() bool { return starts.Load() == 2 })
	req = httptest.NewRequest(http.MethodPost, "/v1/enginex/prolink?share=0", nil)
	req.RemoteAddr = "127.0.0.1:4000"
	rec = httptest.NewRecorder()
	ui.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable prolink: %d %s", rec.Code, rec.Body.String())
	}
	mgr.Reconcile()
	if mgr.Running() || stops.Load() != 2 {
		t.Fatalf("turning prolink_share=0 did not stop embedded prolink: running=%v stops=%d", mgr.Running(), stops.Load())
	}
}

func TestEmbeddedProlinkRetriesAfterEADDRINUSE(t *testing.T) {
	oldOff := rbBridgeOff
	oldBackoffs := embedRetryBackoffs
	t.Cleanup(func() {
		rbBridgeOff = oldOff
		embedRetryBackoffs = oldBackoffs
	})
	var off atomic.Bool
	rbBridgeOff = func() bool { return off.Load() }
	embedRetryBackoffs = []time.Duration{15 * time.Millisecond, 25 * time.Millisecond, 40 * time.Millisecond}

	holder, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	udpAddr := holder.LocalAddr().String()
	holderClosed := false
	defer func() {
		if !holderClosed {
			_ = holder.Close()
		}
	}()

	uiDir := t.TempDir()
	stateDir := t.TempDir()
	prolinkState := filepath.Join(t.TempDir(), "prolink.json")
	if err := os.WriteFile(filepath.Join(uiDir, "settings.conf"), []byte("prolink_share=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ui := webui.New(webui.Config{AccessToken: "tok", UIDir: uiDir, StateDir: stateDir}, nil)
	t.Cleanup(ui.Close)

	var attempts atomic.Int32
	mgr := newEmbeddedProlink(true, net.IPv4(127, 0, 0, 1), prolinkState, t.TempDir(), "", ui.SettingsConfPath(), ui)
	mgr.externalBusy = func() bool { return false }
	mgr.runLoop = func(ctx context.Context, opts prolinkRunOpts) error {
		attempts.Add(1)
		pc, lerr := net.ListenPacket("udp4", udpAddr)
		if lerr != nil {
			return lerr
		}
		defer pc.Close()
		if opts.OnDevice != nil {
			opts.OnDevice(prolink.Device{
				Number:   1,
				Name:     "CDJ-3000",
				Address:  "127.0.0.10",
				BPM:      128,
				Playing:  true,
				LastSeen: time.Now(),
			})
		}
		<-ctx.Done()
		return nil
	}
	t.Cleanup(mgr.Stop)

	mgr.Reconcile()
	waitFor(t, "embedded prolink did not enter deferred EADDRINUSE state", func() bool {
		return attempts.Load() >= 1 && mgr.Deferred() && !mgr.Running()
	})

	// Releasing the conflicting UDP socket triggers automatic retry recovery with zero Reconcile calls.
	_ = holder.Close()
	holderClosed = true
	waitFor(t, "embedded prolink did not recover after EADDRINUSE cleared", mgr.Running)
	waitFor(t, "recovered prolink did not publish observed device", func() bool {
		r := httptest.NewRequest(http.MethodGet, "/v1/enginex/prolink", nil)
		r.RemoteAddr = "127.0.0.1:4000"
		w := httptest.NewRecorder()
		ui.ServeHTTP(w, r)
		var resp struct {
			Decks map[string]prolink.Device `json:"decks"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return resp.Decks["1"].Name == "CDJ-3000"
	})

	// Turning prolink_share=0 while a retry timer is armed cancels pending retries.
	mgr.Stop()
	holder2, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	udpAddr2 := holder2.LocalAddr().String()
	h2Closed := false
	defer func() {
		if !h2Closed {
			_ = holder2.Close()
		}
	}()
	mgr2 := newEmbeddedProlink(true, net.IPv4(127, 0, 0, 1), filepath.Join(t.TempDir(), "p2.json"), t.TempDir(), "", ui.SettingsConfPath(), ui)
	mgr2.externalBusy = func() bool { return false }
	var starts2 atomic.Int32
	mgr2.runLoop = func(ctx context.Context, _ prolinkRunOpts) error {
		starts2.Add(1)
		pc, lerr := net.ListenPacket("udp4", udpAddr2)
		if lerr != nil {
			return lerr
		}
		defer pc.Close()
		<-ctx.Done()
		return nil
	}
	t.Cleanup(mgr2.Stop)
	mgr2.Reconcile()
	waitFor(t, "mgr2 did not enter deferred state", func() bool {
		return starts2.Load() >= 1 && mgr2.Deferred()
	})
	off.Store(true)
	mgr2.Reconcile()
	nBefore := starts2.Load()
	_ = holder2.Close()
	h2Closed = true
	time.Sleep(60 * time.Millisecond)
	if mgr2.Running() || starts2.Load() != nBefore {
		t.Fatalf("prolink retry fired after disable: running=%v starts=%d (before=%d)", mgr2.Running(), starts2.Load(), nBefore)
	}
}

func TestEmbeddedProlinkUnconditionalStaleSnapshotCleanup(t *testing.T) {
	oldOff := rbBridgeOff
	t.Cleanup(func() { rbBridgeOff = oldOff })
	var off atomic.Bool
	rbBridgeOff = func() bool { return off.Load() }

	const staleBody = `{"devices":[{"number":1,"name":"Phantom CDJ","address":"192.0.2.50"}]}`

	// 1. Disabled at boot with no external UDP 50000 owner -> stale snapshot removed immediately.
	uiDir := t.TempDir()
	stateDir := t.TempDir()
	snapPath := filepath.Join(t.TempDir(), "enginex-prolink.json")
	if err := os.WriteFile(filepath.Join(uiDir, "settings.conf"), []byte("prolink_share=0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snapPath, []byte(staleBody), 0o644); err != nil {
		t.Fatal(err)
	}
	ui := webui.New(webui.Config{AccessToken: "tok", UIDir: uiDir, StateDir: stateDir}, nil)
	t.Cleanup(ui.Close)

	var extBusy atomic.Bool
	mgr := newEmbeddedProlink(true, net.IPv4(127, 0, 0, 1), snapPath, t.TempDir(), "", ui.SettingsConfPath(), ui)
	mgr.externalBusy = func() bool { return extBusy.Load() }
	mgr.runLoop = func(ctx context.Context, _ prolinkRunOpts) error {
		<-ctx.Done()
		return nil
	}
	t.Cleanup(mgr.Stop)

	mgr.Reconcile()
	if _, err := os.Stat(snapPath); !os.IsNotExist(err) {
		t.Fatalf("stale snapshot kept at disabled boot with externalBusy=false: %v", err)
	}

	// 2. Disabled at boot with external UDP 50000 owner -> snapshot preserved.
	extBusy.Store(true)
	if err := os.WriteFile(snapPath, []byte(staleBody), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr.Reconcile()
	if _, err := os.Stat(snapPath); err != nil {
		t.Fatalf("external owner's snapshot unexpectedly deleted: %v", err)
	}

	// 3. Zero-packet enable->disable cycle unconditionally removes stale snapshot even when StateWritten is false.
	extBusy.Store(false)
	if err := os.WriteFile(filepath.Join(uiDir, "settings.conf"), []byte("prolink_share=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr.Reconcile()
	if !mgr.Running() {
		t.Fatal("expected embedded prolink running")
	}
	// Disable before any packet is written (StateWritten remains false).
	off.Store(true)
	mgr.Reconcile()
	if _, err := os.Stat(snapPath); !os.IsNotExist(err) {
		t.Fatalf("stale snapshot survived 0-packet enable->disable cycle: %v", err)
	}
}
