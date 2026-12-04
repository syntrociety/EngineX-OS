package bridge

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
)

// Right deck, 2026-11-30: the Eject's pass and rb-bridge's start before the unmount let Engine open
// the HFS+ stick's library again, and every Eject try failed "target is busy". The watcher now
// leaves, for the edisksd hook, the identity of the m.db and snapshot it found in sync; the hook
// runs no pass for a stick that still has them (tools/edisksd-hook/test_edisksd_hook.c).

func inSyncLineNow(t *testing.T, mount string) string {
	t.Helper()
	dir := filepath.Join(mount, "Engine Library", "Database2")
	mdb, ok := readMDBCommitIdent(dir)
	snap, snapOK := statIdent(filepath.Join(dir, rbstate.SnapshotName))
	if !ok || !snapOK {
		t.Fatalf("stick identity: m.db %v, snapshot %v", ok, snapOK)
	}
	return cueInSyncLine(mdb, snap)
}

func inSyncLineOnDisk(mount string) (string, bool) {
	b, err := os.ReadFile(cueInSyncPath(mount))
	return string(b), err == nil
}

// edisksd_hook.c cues_in_sync parses exactly this line; its tests write the same format.
func TestCueInSyncLineIsTheHooksFormat(t *testing.T) {
	got := cueInSyncLine(
		mdbCommitIdent{file: fileIdent{dev: 2066, ino: 17, size: 1048576, mtimeNS: 1764468000000000000}, changeCounter: 41, versionValid: 41},
		fileIdent{dev: 2066, ino: 23, size: 9000, mtimeNS: 1764468000123456789})
	want := "enginex-cues-in-sync v1 mdb 2066 17 1048576 1764468000000000000 41 41 snap 2066 23 9000 1764468000123456789\n"
	if got != want {
		t.Fatalf("line\n got %q\nwant %q", got, want)
	}
	if p := cueInSyncPath("/media/REKORDBOX"); filepath.Base(p) != "rb-cues-in-sync-2531a9d305fa8897" {
		t.Fatalf("path %s: the hook hashes the mount path with FNV-1a 64", p)
	}
}

func TestInSyncLineFollowsThePassesAndEngineWrites(t *testing.T) {
	t.Cleanup(SetCueInSyncDirForTest(t.TempDir()))
	ctx := context.Background()
	root := t.TempDir()
	seedRealRekordboxOneLibraryStick(t, root)
	s := &CueSession{}
	if _, err := WriteBackCues(ctx, root, WriteBackOptions{Session: s}); err != nil {
		t.Fatal(err)
	}
	publishInSync(root, s)
	if got, ok := inSyncLineOnDisk(root); !ok || got != inSyncLineNow(t, root) {
		t.Fatalf("after a pass that left the stick in sync: line %q (%v), want %q", got, ok, inSyncLineNow(t, root))
	}

	// Engine commits a cue edit: the line no longer stands.
	db, err := sql.Open("sqlite", filepath.Join(root, "Engine Library", "Database2", "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{"UPDATE Track SET comment='Eject edit' WHERE id=1",
		"UPDATE Track SET lastEditTime=COALESCE(lastEditTime,0)+999 WHERE id=1"} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	publishInSync(root, s)
	if got, ok := inSyncLineOnDisk(root); ok {
		t.Fatalf("line %q kept after Engine wrote m.db", got)
	}

	// The pass that writes the edit back leaves the stick in sync for its new identity.
	res, err := WriteBackCues(ctx, root, WriteBackOptions{Session: s, Settled: func() error { return nil }})
	if err != nil || res.TracksChanged != 1 {
		t.Fatalf("write-back: changed %d, err %v", res.TracksChanged, err)
	}
	publishInSync(root, s)
	if got, ok := inSyncLineOnDisk(root); !ok || got != inSyncLineNow(t, root) {
		t.Fatalf("after writing the edit back: line %q (%v), want %q", got, ok, inSyncLineNow(t, root))
	}

	// No session, or one with nothing in sync, vouches for nothing.
	publishInSync(root, &CueSession{})
	if _, ok := inSyncLineOnDisk(root); ok {
		t.Fatal("a session that never found the stick in sync left a line")
	}
}

// A stick no edit has triggered a pass for gets one after cueBaselineDelay, so its first Eject finds
// it in sync too (the deck's 6,013-track KDATA had no watcher pass and took 693 ms at its Eject); a
// stale line of an earlier session goes at once, and the line goes when the stick does.
func TestWatcherGivesANewStickItsFirstPassAndForgetsItsLine(t *testing.T) {
	t.Cleanup(SetCueInSyncDirForTest(t.TempDir()))
	t.Cleanup(SetCueRunDirForTest(t.TempDir()))
	mount := t.TempDir()
	seedRealRekordboxOneLibraryStick(t, mount)
	if err := writeInSyncLine(cueInSyncPath(mount), "stale\n"); err != nil {
		t.Fatal(err)
	}
	var gone atomic.Bool
	w := CueWatcherForTest([]string{mount}, 50*time.Millisecond, time.Hour)
	w.mounts = func() []string {
		if gone.Load() {
			return nil
		}
		return []string{mount}
	}
	w.baseline = 50 * time.Millisecond
	var passes atomic.Int32
	WrapCuePassForTest(w, func(next CuePass) CuePass {
		return func(ctx context.Context, m string, o WriteBackOptions) (WriteBackResult, error) {
			passes.Add(1)
			return next(ctx, m, o)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = w.Run(ctx) }()
	defer func() { cancel(); <-done }()

	want := inSyncLineNow(t, mount)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got, ok := inSyncLineOnDisk(mount); ok && got == want {
			break
		}
		if time.Now().After(deadline) {
			got, _ := inSyncLineOnDisk(mount)
			t.Fatalf("no in-sync line after the first pass: %q, passes %d", got, passes.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	if n := passes.Load(); n != 1 {
		t.Fatalf("passes without an edit: %d, want 1", n)
	}

	gone.Store(true)
	deadline = time.Now().Add(5 * time.Second)
	for {
		if _, ok := inSyncLineOnDisk(mount); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the line stayed after the stick went")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
