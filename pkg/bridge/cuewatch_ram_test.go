package bridge

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCueWatcherZeroAllocAndEjectRelease(t *testing.T) {
	t.Cleanup(SetCueInSyncDirForTest(t.TempDir()))
	var activeMounts []mountEntry

	w := NewCueWatcher(t.TempDir())
	w.mountsInfo = func() []mountEntry { return activeMounts }
	w.pass = func(context.Context, string, WriteBackOptions) (WriteBackResult, error) {
		return WriteBackResult{}, nil
	}

	// Zero mounts -> zero map allocations after rescan.
	w.rescan()
	w.mu.Lock()
	if w.sticks != nil || w.pendingReady != nil || w.settledOther != nil {
		w.mu.Unlock()
		t.Fatalf("CueWatcher allocated maps with zero mounts: sticks=%v pending=%v settled=%v",
			w.sticks != nil, w.pendingReady != nil, w.settledOther != nil)
	}
	w.mu.Unlock()

	// Mount a minimal Rekordbox stick, verify stick map allocates, then eject and verify release.
	stick := filepath.Join(t.TempDir(), "RBSTICK")
	if err := os.MkdirAll(filepath.Join(stick, "PIONEER", "rekordbox"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stick, "PIONEER", "rekordbox", "export.pdb"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	activeMounts = []mountEntry{{path: stick, id: "id-1"}}
	w.baseline = time.Minute
	w.rescan()

	w.mu.Lock()
	if len(w.sticks) != 1 {
		w.mu.Unlock()
		t.Fatalf("expected 1 watched stick, got %d", len(w.sticks))
	}
	w.mu.Unlock()

	// Unmount stick -> forget() must drop sticks map back to nil.
	activeMounts = nil
	w.rescan()
	w.mu.Lock()
	if w.sticks != nil {
		w.mu.Unlock()
		t.Fatal("CueWatcher did not release sticks map after unmount")
	}
	w.mu.Unlock()
}
