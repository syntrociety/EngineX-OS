package cli

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// TestHelperDeemixd is the child the supervisor starts: it listens like
// enginex-deemixd until asked to exit.
func TestHelperDeemixd(t *testing.T) {
	addr := os.Getenv("CLI_HELPER_ADDR")
	if addr == "" {
		t.Skip("helper process")
	}
	if mark := os.Getenv("CLI_HELPER_MARK"); mark != "" {
		f, _ := os.OpenFile(mark, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		f.WriteString("start\n")
		f.Close()
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		os.Exit(3)
	}
	http.Serve(l, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { os.Exit(0) }))
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func shortPauses(t *testing.T) {
	p, h, b, m := deemixdPause, deemixdHealthyPause, deemixdMaxBackoff, deemixdMissing
	deemixdPause, deemixdHealthyPause, deemixdMaxBackoff, deemixdMissing = 20*time.Millisecond, 20*time.Millisecond, 50*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { deemixdPause, deemixdHealthyPause, deemixdMaxBackoff, deemixdMissing = p, h, b, m })
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

func starts(mark string) int {
	b, _ := os.ReadFile(mark)
	n := 0
	for _, c := range b {
		if c == '\n' {
			n++
		}
	}
	return n
}

func TestSuperviseDeemixdStartsAndRestarts(t *testing.T) {
	shortPauses(t)
	addr := freeAddr(t)
	mark := filepath.Join(t.TempDir(), "starts")
	t.Setenv("CLI_HELPER_ADDR", addr)
	t.Setenv("CLI_HELPER_MARK", mark)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { superviseDeemixd(ctx, addr, os.Args[0], "-test.run=^TestHelperDeemixd$"); close(done) }()
	waitFor(t, "downloader never came up", func() bool { return listening(addr) })
	http.Get("http://" + addr + "/") // the helper exits
	waitFor(t, "downloader was not restarted", func() bool { return starts(mark) >= 2 && listening(addr) })
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("supervisor kept running after cancel")
	}
	waitFor(t, "child outlived the supervisor", func() bool { return !listening(addr) })
}

func TestSuperviseDeemixdLeavesARunningCopyAlone(t *testing.T) {
	shortPauses(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go http.Serve(l, http.NotFoundHandler())
	mark := filepath.Join(t.TempDir(), "starts")
	t.Setenv("CLI_HELPER_ADDR", l.Addr().String())
	t.Setenv("CLI_HELPER_MARK", mark)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	superviseDeemixd(ctx, l.Addr().String(), os.Args[0], "-test.run=^TestHelperDeemixd$")
	if n := starts(mark); n != 0 {
		t.Fatalf("started %d copies beside a running one", n)
	}
	// A missing binary only waits.
	ctx, cancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	superviseDeemixd(ctx, freeAddr(t), filepath.Join(t.TempDir(), "missing"))
}

func TestSameDeemixd(t *testing.T) {
	for base, want := range map[string]bool{deemixdURL: true, "http://localhost:6595/": true, "http://10.0.0.2:6595": false, "http://127.0.0.1:7000": false, "%": false} {
		if sameDeemixd(base) != want {
			t.Fatal(base)
		}
	}
}

// First generation: stream-sync starts deemixd itself (no unit at boot), so the
// console's deemixd switch must reach this supervisor, not only the gen-2 units.
func TestSwitchedOffDeemixdIsNotSupervised(t *testing.T) {
	old := deemixdOff
	t.Cleanup(func() { deemixdOff = old })
	base := "http://" + deemixdAddr
	deemixdOff = func() bool { return false }
	if !supervisesDeemixd(defaultDeemixd, "", base) {
		t.Fatal("deemixd on: not supervised")
	}
	if supervisesDeemixd("", "", base) || supervisesDeemixd(defaultDeemixd, "/run/x.sock", base) || supervisesDeemixd(defaultDeemixd, "", "http://10.0.0.2:6595") {
		t.Fatal("supervised although left to others")
	}
	deemixdOff = func() bool { return true }
	if supervisesDeemixd(defaultDeemixd, "", base) {
		t.Fatal("deemixd switched off in hook-disable.conf, still supervised")
	}
}

func TestEmbeddedDeemixdLazyHealthzPauseAndDisable(t *testing.T) {
	oldOff := deemixdOff
	oldFlag := deemixdPausedFlag
	t.Cleanup(func() {
		deemixdOff = oldOff
		deemixdPausedFlag = oldFlag
	})

	flagPath := filepath.Join(t.TempDir(), "minimal-club-mode", "paused.json")
	deemixdPausedFlag = flagPath
	off := false
	deemixdOff = func() bool { return off }

	addr := freeAddr(t)
	mgr := newEmbeddedDeemixd(true, addr, t.TempDir(), t.TempDir())
	t.Cleanup(mgr.Stop)

	mgr.Reconcile()
	if !mgr.Running() {
		t.Fatal("expected embedded deemixd to run when enabled and unpaused")
	}
	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d", resp.StatusCode)
	}
	// Serving /healthz alone must NOT allocate download queue, semaphore, or HTTP client.
	if mgr.Server().ActiveAllocations() {
		t.Fatal("embedded deemixd allocated workers/queue on /healthz")
	}

	// minimal-club-mode pause immediately stops listener and frees server state.
	if err := os.MkdirAll(filepath.Dir(flagPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(flagPath, []byte(`{"active":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr.Reconcile()
	if mgr.Running() || listening(addr) {
		t.Fatal("embedded deemixd stayed alive after minimal-club-mode pause")
	}

	// Removing paused.json resumes lazy listener cleanly.
	if err := os.Remove(flagPath); err != nil {
		t.Fatal(err)
	}
	mgr.Reconcile()
	if !mgr.Running() || !listening(addr) {
		t.Fatal("embedded deemixd did not resume after unpause")
	}

	// hook-disable.conf off stops embedded deemixd cleanly.
	off = true
	mgr.Reconcile()
	if mgr.Running() || listening(addr) {
		t.Fatal("embedded deemixd did not stop when hook-disable.conf disabled deemixd")
	}
}

func TestEmbeddedDeemixdDefersToExternalListener(t *testing.T) {
	oldOff := deemixdOff
	oldFlag := deemixdPausedFlag
	t.Cleanup(func() {
		deemixdOff = oldOff
		deemixdPausedFlag = oldFlag
	})
	deemixdOff = func() bool { return false }
	deemixdPausedFlag = filepath.Join(t.TempDir(), "absent-paused.json")

	extLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer extLn.Close()
	go http.Serve(extLn, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))

	mgr := newEmbeddedDeemixd(true, extLn.Addr().String(), t.TempDir(), t.TempDir())
	t.Cleanup(mgr.Stop)
	mgr.Reconcile()
	if mgr.Running() {
		t.Fatal("embedded deemixd must defer when external listener already owns port")
	}
	resp, err := http.Get("http://" + extLn.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot {
		t.Fatalf("external listener status = %d, want %d", resp.StatusCode, http.StatusTeapot)
	}
}

func TestEmbeddedDeemixdRetriesAfterExternalListenerCloses(t *testing.T) {
	oldOff := deemixdOff
	oldFlag := deemixdPausedFlag
	oldBackoffs := embedRetryBackoffs
	t.Cleanup(func() {
		deemixdOff = oldOff
		deemixdPausedFlag = oldFlag
		embedRetryBackoffs = oldBackoffs
	})
	var off atomic.Bool
	deemixdOff = func() bool { return off.Load() }
	deemixdPausedFlag = filepath.Join(t.TempDir(), "absent-paused.json")
	embedRetryBackoffs = []time.Duration{15 * time.Millisecond, 25 * time.Millisecond, 40 * time.Millisecond}

	extLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := extLn.Addr().String()
	extClosed := false
	defer func() {
		if !extClosed {
			_ = extLn.Close()
		}
	}()

	mgr := newEmbeddedDeemixd(true, addr, t.TempDir(), t.TempDir())
	t.Cleanup(mgr.Stop)

	mgr.Reconcile()
	if mgr.Running() {
		t.Fatal("embedded deemixd must defer while external listener owns addr")
	}

	// Closing the external listener must allow automatic retry recovery without another Reconcile call.
	_ = extLn.Close()
	extClosed = true
	waitFor(t, "embedded deemixd did not recover after external listener closed", mgr.Running)

	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz after recovery: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz after recovery status = %d", resp.StatusCode)
	}
	if mgr.Server().ActiveAllocations() {
		t.Fatal("recovered embedded deemixd eagerly allocated download workers on /healthz")
	}

	// Disabling while a retry timer is armed cancels the retry cleanly.
	mgr.Stop()
	extLn2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr2 := extLn2.Addr().String()
	ext2Closed := false
	defer func() {
		if !ext2Closed {
			_ = extLn2.Close()
		}
	}()

	mgr2 := newEmbeddedDeemixd(true, addr2, t.TempDir(), t.TempDir())
	t.Cleanup(mgr2.Stop)
	mgr2.Reconcile()
	if mgr2.Running() {
		t.Fatal("expected mgr2 to defer on busy addr")
	}
	off.Store(true)
	mgr2.Reconcile()
	_ = extLn2.Close()
	ext2Closed = true
	time.Sleep(60 * time.Millisecond)
	if mgr2.Running() || listening(addr2) {
		t.Fatal("embedded deemixd started despite being disabled while retry timer was armed")
	}
}
