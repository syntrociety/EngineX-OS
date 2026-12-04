package cli

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestCleanEngineTempKeepsOpenAndCurrentCopies(t *testing.T) {
	dir, proc := t.TempDir(), t.TempDir()
	boot := time.Now().Add(-time.Hour).Truncate(time.Second)
	started := boot.Add(30 * time.Minute) // Engine started 30 minutes ago
	write := func(name string, size int, mod time.Time) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, make([]byte, size), 0o644)
		os.Chtimes(p, mod, mod)
		return p
	}
	leftover := write("a_Song.mp3", 100, started.Add(-time.Minute))
	leftoverOpen := write("b_Song.mp3", 100, started.Add(-time.Minute))
	older := write("c_Other.flac", 100, started.Add(time.Minute))
	newer := write("d_Other.flac", 100, started.Add(2*time.Minute))

	os.WriteFile(filepath.Join(proc, "stat"), []byte("cpu 1 2 3\nbtime "+strconv.FormatInt(boot.Unix(), 10)+"\n"), 0o644)
	engine := filepath.Join(proc, "321")
	os.MkdirAll(filepath.Join(engine, "fd"), 0o755)
	os.WriteFile(filepath.Join(engine, "cmdline"), []byte("/usr/Engine/Engine\x00-x\x00"), 0o644)
	ticks := strconv.Itoa(30 * 60 * 100)
	os.WriteFile(filepath.Join(engine, "stat"), []byte("321 (EMain) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 9 0 "+ticks+" 0 0"), 0o644)
	os.Symlink(leftoverOpen, filepath.Join(engine, "fd", "7"))

	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	// Under budget: only the closed copy from an earlier Engine run goes.
	if n, _ := cleanEngineTemp(dir, proc, 1<<20, 0); n != 1 || exists(leftover) || !exists(leftoverOpen) || !exists(older) || !exists(newer) {
		t.Fatalf("removed %d", n)
	}
	// Over budget: the oldest closed copy of this run goes, the open one stays.
	if n, _ := cleanEngineTemp(dir, proc, 250, 0); n != 1 || exists(older) || !exists(newer) || !exists(leftoverOpen) {
		t.Fatalf("removed %d", n)
	}
	// Engine gone: every closed copy is a leftover.
	os.Remove(filepath.Join(engine, "cmdline"))
	if n, _ := cleanEngineTemp(dir, proc, 1<<20, 0); n != 1 || exists(newer) || !exists(leftoverOpen) {
		t.Fatalf("removed %d", n)
	}
}

func TestCleanEngineTempKeepsRecentClosedCopy(t *testing.T) {
	dir, proc := t.TempDir(), t.TempDir()
	now := time.Now().Truncate(time.Second)
	boot := now.Add(-2 * time.Hour)
	started := now.Add(-30 * time.Minute)
	write := func(name string, size int, mod time.Time) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, make([]byte, size), 0o644)
		os.Chtimes(p, mod, mod)
		return p
	}
	old := write("a_Old.wav", 100, now.Add(-25*time.Minute))
	recent := write("b_Recent.wav", 100, now.Add(-2*time.Minute))

	os.WriteFile(filepath.Join(proc, "stat"), []byte("cpu 1 2 3\nbtime "+strconv.FormatInt(boot.Unix(), 10)+"\n"), 0o644)
	engine := filepath.Join(proc, "321")
	os.MkdirAll(filepath.Join(engine, "fd"), 0o755)
	os.WriteFile(filepath.Join(engine, "cmdline"), []byte("/usr/Engine/Engine\x00-x\x00"), 0o644)
	ticks := strconv.Itoa(int(started.Sub(boot).Seconds()) * 100)
	os.WriteFile(filepath.Join(engine, "stat"), []byte("321 (EMain) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 9 0 "+ticks+" 0 0"), 0o644)

	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	if n, _ := cleanEngineTemp(dir, proc, 50, 0); n != 1 || exists(old) || !exists(recent) {
		t.Fatalf("removed %d oldExists=%v recentExists=%v", n, exists(old), exists(recent))
	}
}

func TestCleanEngineTempKeepsClosedCopyMatchingOpenSource(t *testing.T) {
	dir, proc := t.TempDir(), t.TempDir()
	now := time.Now().Truncate(time.Second)
	boot := now.Add(-2 * time.Hour)
	started := now.Add(-60 * time.Minute)
	write := func(name string, size int, mod time.Time) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, make([]byte, size), 0o644)
		os.Chtimes(p, mod, mod)
		return p
	}
	loaded := write("12345_Track.wav", 100, now.Add(-40*time.Minute))
	other := write("12346_Other.wav", 100, now.Add(-35*time.Minute))

	os.WriteFile(filepath.Join(proc, "stat"), []byte("cpu 1 2 3\nbtime "+strconv.FormatInt(boot.Unix(), 10)+"\n"), 0o644)
	engine := filepath.Join(proc, "321")
	os.MkdirAll(filepath.Join(engine, "fd"), 0o755)
	os.WriteFile(filepath.Join(engine, "cmdline"), []byte("/usr/Engine/Engine\x00-x\x00"), 0o644)
	ticks := strconv.Itoa(int(started.Sub(boot).Seconds()) * 100)
	os.WriteFile(filepath.Join(engine, "stat"), []byte("321 (EMain) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 9 0 "+ticks+" 0 0"), 0o644)
	os.Symlink("/media/STICKHFS/Track.wav", filepath.Join(engine, "fd", "9"))

	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	if n, _ := cleanEngineTemp(dir, proc, 150, 0); n != 1 || !exists(loaded) || exists(other) {
		t.Fatalf("removed %d loadedExists=%v otherExists=%v", n, exists(loaded), exists(other))
	}
}

func TestCleanEngineTempKeepsFreshCopiesWhenStartTimeUnavailable(t *testing.T) {
	dir, proc := t.TempDir(), t.TempDir()
	now := time.Now().Truncate(time.Second)
	write := func(name string, size int, mod time.Time) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
		return p
	}
	freshCue := write("1_cue.mp3", 100, now.Add(-time.Minute))
	freshOther := write("2_fresh.mp3", 100, now.Add(-time.Minute))
	oldCue := write("3_cue.mp3", 100, now.Add(-30*time.Minute))
	oldUnref := write("4_old.mp3", 100, now.Add(-30*time.Minute))

	engine := filepath.Join(proc, "123")
	if err := os.MkdirAll(filepath.Join(engine, "fd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(engine, "cmdline"), []byte("/usr/Engine/Engine\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/media/DJUSB/cue.mp3", filepath.Join(engine, "fd", "5")); err != nil {
		t.Fatal(err)
	}
	// Missing proc/123/stat and proc/stat: Engine start time is unavailable.

	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	if n, _ := cleanEngineTempAt(dir, proc, 1<<20, 0, now); n != 0 ||
		!exists(freshCue) || !exists(freshOther) || !exists(oldCue) || !exists(oldUnref) {
		t.Fatalf("under budget removed %d freshCue=%v freshOther=%v oldCue=%v oldUnref=%v",
			n, exists(freshCue), exists(freshOther), exists(oldCue), exists(oldUnref))
	}
	if n, _ := cleanEngineTempAt(dir, proc, 250, 0, now); n != 1 ||
		!exists(freshCue) || !exists(freshOther) || !exists(oldCue) || exists(oldUnref) {
		t.Fatalf("over budget removed %d freshCue=%v freshOther=%v oldCue=%v oldUnref=%v",
			n, exists(freshCue), exists(freshOther), exists(oldCue), exists(oldUnref))
	}
}
