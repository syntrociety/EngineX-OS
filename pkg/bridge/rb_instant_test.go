package bridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	"github.com/Cd1s/EngineX-OS/pkg/compat"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
	"github.com/Cd1s/EngineX-OS/pkg/rekordbox"
)

// Regression tests of "a rekordbox stick reads at once" (the right deck's HFS+ stick, 2026-11-29:
// 24 tracks, both libraries, inserted while a deck played):
//
//  1. the mount's estimate priced a 5.8 s key derivation also for a key that was in the cache, and
//     a stick whose key was in no cache yet got no library at mount when the window was short (the
//     hook's fsck of the HFS+ volume had left 7460 ms);
//  2. the job then waited for idle decks, which never came during a set;
//  3. the job, killed, left "conversion is in progress" behind, and cue write-back waited for it
//     until the eject.
//
// This file uses only what the code before the fix has, so each test fails there by what it sees.

// hookLeft is what the hook had left for the window on that stick.
const hookLeft = 7460 * time.Millisecond

// instantStick is a stick as rekordbox 7 exports it: a Device Library of n tracks and an encrypted
// OneLibrary with a salt of its own, so no cache has its key.
func instantStick(t *testing.T, n int) string {
	t.Helper()
	mount := filepath.Join(t.TempDir(), "stick")
	testfixture.LargeExport(t, mount, n)
	var salt [16]byte
	if _, err := rand.Read(salt[:]); err != nil {
		t.Fatal(err)
	}
	p2WriteEncryptedExport(t, filepath.Join(mount, "PIONEER/rekordbox/exportLibrary.db"),
		filepath.Join("..", "rekordbox", "testdata", "sqlcipher4_onelibrary_decrypted.db"), salt[:])
	return mount
}

func instantSources(t *testing.T, mount string) (*compat.Resolver, []rbstate.FileSig) {
	t.Helper()
	r, err := compat.NewResolver(mount)
	if err != nil {
		t.Fatal(err)
	}
	files, err := FindSources(r, mount)
	if err != nil || len(files) != 2 {
		t.Fatalf("the stick's two libraries: %v %v", files, err)
	}
	return r, files
}

// libraryRows counts the rows Engine would show: the tracks of the stick's m.db.
func libraryRows(t *testing.T, mount string) int {
	t.Helper()
	db, err := openRO(filepath.Join(dbDirOf(mount), "m.db"), 1000)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err = db.QueryRow(`SELECT COUNT(*) FROM Track`).Scan(&n); err != nil {
		t.Fatalf("the stick has no library to show: %v", err)
	}
	return n
}

// deviceRows counts the Device Library's n tracks that have a row in the snapshot.
func deviceRows(snap *rbstate.Snapshot, n int) int {
	rows := 0
	for i := 1; i <= n; i++ {
		if tr := snap.Tracks[rbstate.FoldPath(testfixture.LargeTrackPath(i))]; tr != nil && tr.EngineID != 0 {
			rows++
		}
	}
	return rows
}

// deckState writes stream-sync's deck-activity file.
func deckState(active, loading bool) error {
	return writePrivateJSON(deckActivityPath(), DeckActivity{Active: active, Loading: loading, UpdatedAtMS: time.Now().UnixMilli()})
}

// keepDeck keeps a deck in one state for the whole test, as a set does: the file is written again
// well inside its lifetime, so the job never sees an idle deck. The returned function changes it.
func keepDeck(t *testing.T, active, loading bool) (set func(active, loading bool)) {
	t.Helper()
	var mu sync.Mutex
	if err := deckState(active, loading); err != nil {
		t.Fatal(err)
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				mu.Lock()
				_ = deckState(active, loading)
				mu.Unlock()
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
	return func(a, l bool) {
		mu.Lock()
		active, loading = a, l
		_ = deckState(a, l)
		mu.Unlock()
	}
}

// 1a. The estimate. A key the cache has costs no derivation: with what the hook had left, the
// window reads both libraries and makes the whole library, where it used to leave the stick to the
// job ("reading them would take about 6405 ms of the 7460 ms left").
func TestRBInstantMountDoesNotPriceAKeyTheCacheHas(t *testing.T) {
	for _, onDemand := range []bool{true, false} {
		t.Run(fmt.Sprintf("onDemand=%v", onDemand), func(t *testing.T) {
			defer SetPriorityDirForTest(t.TempDir())()
			t.Setenv(rbstate.StageEnv, filepath.Join(t.TempDir(), "stage"))
			mount := instantStick(t, 24)
			r, files := instantSources(t, mount)
			// An earlier insert, or the job, derived the key: it is in the process's cache, as it
			// is in the deck's persistent one.
			if _, failed, err := ReadSources(context.Background(), r, mount, files, nil); err != nil || len(failed) != 0 {
				t.Fatalf("read: %v %v", failed, err)
			}
			derived := rekordbox.KeyDerivations()
			began := time.Now()
			res, err := ConvertAtMount(context.Background(), mount, MountOptions{
				Deadline: time.Now().Add(hookLeft), OnDemand: onDemand,
				StartBackground: func() error { return nil },
			})
			if err != nil {
				t.Fatalf("mount: %+v %v", res, err)
			}
			if got := rekordbox.KeyDerivations() - derived; got != 0 {
				t.Fatalf("the window derived %d keys the cache had", got)
			}
			snap, err := rbstate.Load(dbDirOf(mount))
			if err != nil {
				t.Fatalf("the window left a 24-track stick to the job although its key was in the cache: %+v (%v)", res, err)
			}
			if snap.Stamp == "" || deviceRows(snap, 24) != 24 || libraryRows(t, mount) < 24 {
				t.Fatalf("stamp %q, %d of 24 rows in the snapshot, %d in the library", snap.Stamp, deviceRows(snap, 24), libraryRows(t, mount))
			}
			if !slices.ContainsFunc(snap.Sources, func(f rbstate.FileSig) bool { return strings.HasSuffix(f.Rel, "exportLibrary.db") }) {
				t.Fatalf("the OneLibrary was not read: %+v", snap.Sources)
			}
			t.Logf("24 tracks, key in the cache, %s left: library made in %s", hookLeft, time.Since(began).Round(time.Millisecond))
		})
	}
}

// 1b. A stick this deck sees for the first time. Its OneLibrary's key is in no cache, and the DJ
// does not wait for it: the window reads the Device Library, which needs no key, and the stick's
// tracks are there at mount. The window derives nothing; the job does, while a deck plays, and
// the window of its remount brings the OneLibrary in.
func TestRBInstantFirstInsertShowsTheDeviceLibraryAtOnce(t *testing.T) {
	defer SetPriorityDirForTest(t.TempDir())()
	t.Setenv(rbstate.StageEnv, filepath.Join(t.TempDir(), "stage"))
	mount := instantStick(t, 24)
	keepDeck(t, true, false)
	derived := rekordbox.KeyDerivations()
	started := 0
	began := time.Now()
	res, err := ConvertAtMount(context.Background(), mount, MountOptions{
		Deadline: time.Now().Add(hookLeft), OnDemand: true,
		StartBackground: func() error { started++; return nil },
	})
	took := time.Since(began)
	if err != nil {
		t.Fatalf("mount: %+v %v", res, err)
	}
	if got := rekordbox.KeyDerivations() - derived; got != 0 {
		t.Fatalf("the window derived %d keys: the DJ waited for them", got)
	}
	snap, err := rbstate.Load(dbDirOf(mount))
	if err != nil {
		t.Fatalf("nothing to browse after the mount: %+v (%v)", res, err)
	}
	if rows := libraryRows(t, mount); deviceRows(snap, 24) != 24 || rows != 24 {
		t.Fatalf("%d of the 24 tracks in the snapshot, %d rows in the library", deviceRows(snap, 24), rows)
	}
	if started == 0 || !res.Background {
		t.Fatalf("no job was started for the OneLibrary: %+v", res)
	}
	if snap.Stamp != "" {
		t.Fatalf("an import without the OneLibrary looks complete (stamp %q): the next insert would not read it, and write-back would run", snap.Stamp)
	}
	t.Logf("first insert, key in no cache, a deck playing: 24 tracks to browse %s after the window began", took.Round(time.Millisecond))

	// The job: the key, both libraries, the next library. The deck plays all along.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	began = time.Now()
	fr, err := FillInBackground(ctx, mount, FillOptions{OnDemand: true})
	if err != nil || !fr.Publish {
		t.Fatalf("the job did not bring the OneLibrary in while a deck played: %+v %v", fr, err)
	}
	if !IsDeckActive() {
		t.Fatal("the deck stopped playing during the test")
	}
	if got := rekordbox.KeyDerivations() - derived; got != 1 {
		t.Fatalf("the job derived %d keys, want 1", got)
	}
	t.Logf("the job, a deck playing: key and next library in %s", time.Since(began).Round(time.Millisecond))
	// The window of the remount.
	if res, err = ConvertAtMount(context.Background(), mount, MountOptions{Deadline: time.Now().Add(17 * time.Second), OnDemand: true, Publish: true}); err != nil {
		t.Fatalf("remount window: %+v %v", res, err)
	}
	snap = loadSnapshot(t, mount)
	both := 0
	for _, tr := range snap.Tracks {
		if slices.ContainsFunc(tr.Refs, func(r rbstate.SourceRef) bool { return r.Kind == rbstate.OneLibrary }) {
			both++
		}
	}
	if snap.Stamp == "" || deviceRows(snap, 24) != 24 || both == 0 {
		t.Fatalf("after the remount: stamp %q, %d of 24 device rows, %d OneLibrary tracks", snap.Stamp, deviceRows(snap, 24), both)
	}
}

// 1b, the neighbour that stays: a Device Library that cannot be read does not hide the OneLibrary.
// The window reads it after all when it has the time for the key, and nothing is removed for the
// library that was not read.
func TestRBInstantUnreadableDeviceLibraryStillGivesTheOneLibrary(t *testing.T) {
	defer SetPriorityDirForTest(t.TempDir())()
	t.Setenv(rbstate.StageEnv, filepath.Join(t.TempDir(), "stage"))
	mount := instantStick(t, 4)
	if err := os.WriteFile(filepath.Join(mount, "PIONEER/rekordbox/export.pdb"), []byte("not a Device Library"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ConvertAtMount(context.Background(), mount, MountOptions{
		Deadline: time.Now().Add(17 * time.Second), OnDemand: true,
		StartBackground: func() error { return nil },
	})
	if err != nil {
		t.Fatalf("mount: %+v %v", res, err)
	}
	snap, err := rbstate.Load(dbDirOf(mount))
	if err != nil {
		t.Fatalf("the OneLibrary was not imported: %+v (%v)", res, err)
	}
	one := 0
	for _, tr := range snap.Tracks {
		if tr.EngineID != 0 && slices.ContainsFunc(tr.Refs, func(r rbstate.SourceRef) bool { return r.Kind == rbstate.OneLibrary }) {
			one++
		}
	}
	if one == 0 || libraryRows(t, mount) != one {
		t.Fatalf("%d OneLibrary tracks in the snapshot, %d rows in the library", one, libraryRows(t, mount))
	}
	if snap.Stamp != "" {
		t.Fatalf("an import without the Device Library looks complete (stamp %q)", snap.Stamp)
	}
}

// 1c. A first library is built on the deck's disk and copied to the stick once. While its lists
// were built, the window kept the time of a commit on the stick in reserve (6 ms a list, 150 us an
// entry), a commit the build does not make: a window that had asked for the build's time and got
// it gave up with the rows built and nothing to show. Seen with a real export of 2,320 tracks and
// 159 lists in the 7.5 s an HFS+ stick leaves: stopped after 2 s, no library at mount. Here: 300
// tracks in 40 lists of 300, and a window whose last commit could start 2.25 s after its begin,
// where that reserve is 2.3 s.
func TestRBInstantFirstLibraryWithManyListEntriesIsBuiltInTheWindow(t *testing.T) {
	defer SetPriorityDirForTest(t.TempDir())()
	t.Setenv(rbstate.StageEnv, filepath.Join(t.TempDir(), "stage"))
	mount := filepath.Join(t.TempDir(), "stick")
	testfixture.LargeExport(t, mount, 300)
	testfixture.Write(t, mount, "PIONEER/rekordbox/export.pdb", testfixture.LargePDBLists(300, 40))
	// The window is a count of what the code asks, not a race with the host: on the bubble's clock
	// the build costs no time, so only the reserve can make the window give up (see inBubble).
	var res MountResult
	var err error
	hostBegan := time.Now()
	inBubble(t, func(t *testing.T) {
		res, err = ConvertAtMount(context.Background(), mount, MountOptions{
			Deadline: time.Now().Add(commitReserve + 2250*time.Millisecond), OnDemand: true,
			StartBackground: func() error { return nil },
		})
	})
	if err != nil {
		t.Fatalf("mount: %+v %v", res, err)
	}
	snap, err := rbstate.Load(dbDirOf(mount))
	if err != nil {
		t.Fatalf("the window gave up the first library: %+v (%v)", res, err)
	}
	if rows := libraryRows(t, mount); deviceRows(snap, 300) != 300 || rows != 300 || len(snap.Lists) != 40 {
		t.Fatalf("%d of 300 rows in the snapshot, %d in the library, %d of 40 lists", deviceRows(snap, 300), rows, len(snap.Lists))
	}
	t.Logf("300 tracks, 40 lists, 12,000 entries: library at mount (%s on this host)", time.Since(hostBegan).Round(time.Millisecond))
}

// 2. The job during a set. A deck plays from before the insert to the end, so the job never sees
// an idle deck. A first library the window left to it is made all the same, in paced steps; it
// used to wait in waitIdle for as long as the deck played (four minutes on the deck, then killed).
func TestRBInstantJobFinishesWhileADeckPlays(t *testing.T) {
	for _, onDemand := range []bool{true, false} {
		t.Run(fmt.Sprintf("onDemand=%v", onDemand), func(t *testing.T) {
			defer SetPriorityDirForTest(t.TempDir())()
			t.Setenv(rbstate.StageEnv, filepath.Join(t.TempDir(), "stage"))
			mount := instantStick(t, 24)
			keepDeck(t, true, false)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			began := time.Now()
			res, err := FillInBackground(ctx, mount, FillOptions{OnDemand: onDemand})
			if err != nil || !res.Publish {
				t.Fatalf("the job did not make the library while a deck played (%s): %+v %v", time.Since(began).Round(time.Millisecond), res, err)
			}
			if !IsDeckActive() {
				t.Fatal("the deck stopped playing during the test")
			}
			for _, name := range []string{nextDB, rbstate.SwapName} {
				if _, err := os.Stat(filepath.Join(dbDirOf(mount), name)); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
			}
			t.Logf("first library of 24 tracks made by the job in %s, a deck playing all along", time.Since(began).Round(time.Millisecond))
		})
	}
}

// 2, the neighbour that stays: while a deck loads a track the job writes nothing on the stick. A
// load ends, and the job goes on while the deck then plays.
func TestRBInstantJobStillWaitsForALoad(t *testing.T) {
	defer SetPriorityDirForTest(t.TempDir())()
	t.Setenv(rbstate.StageEnv, filepath.Join(t.TempDir(), "stage"))
	mount := instantStick(t, 24)
	set := keepDeck(t, true, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	type outcome struct {
		res FillResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		r, e := FillInBackground(ctx, mount, FillOptions{OnDemand: true})
		done <- outcome{r, e}
	}()
	time.Sleep(400 * time.Millisecond)
	select {
	case out := <-done:
		t.Fatalf("the job ran through a load: %+v %v", out.res, out.err)
	default:
	}
	if entries, _ := os.ReadDir(dbDirOf(mount)); len(entries) != 0 {
		t.Fatalf("the job wrote %d files on the stick during a load", len(entries))
	}
	set(true, false) // loaded: the deck plays on
	if out := <-done; out.err != nil || !out.res.Publish {
		t.Fatalf("after the load: %+v %v", out.res, out.err)
	}
}

// selfStart is this process's start time, as its stat file gives it (field 22).
func selfStart(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Skipf("no /proc: %v", err)
	}
	f := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:]))
	if len(f) < 20 {
		t.Fatalf("stat: %q", b)
	}
	return f[19]
}

// 3. A job that was killed (SIGQUIT on the deck) cannot remove its status. The status names the
// process that wrote it: once that process is gone it is no conversion in progress, and cue
// write-back does not wait for the eject. A status whose writer runs still holds write-back.
func TestRBInstantAKilledJobLeavesNoConversionInProgress(t *testing.T) {
	status := filepath.Join(t.TempDir(), "enginex-usb-preparing")
	oldPath := setUSBPreparingFlagPath(status)
	defer setUSBPreparingFlagPath(oldPath)
	mount := t.TempDir() // no import at all: past the status the gate has nothing to do, and says so without an error

	// A writer that runs: this process.
	live := fmt.Sprintf(`{"state":"importing","kind":"usb","owner":"drive-1","pid":%d,"start":%s}`, os.Getpid(), selfStart(t))
	if err := os.WriteFile(status, []byte(live), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteBackCues(context.Background(), mount, WriteBackOptions{}); !errors.Is(err, errConverting) {
		t.Fatalf("write-back ran beside a running conversion: %v", err)
	}
	if _, err := os.Stat(status); err != nil {
		t.Fatalf("the status of a running job was removed: %v", err)
	}

	// A writer that was killed: a process that has ended.
	child := exec.Command(os.Args[0], "-test.run=^$")
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
	dead := fmt.Sprintf(`{"state":"importing","kind":"usb","owner":"drive-1","pid":%d,"start":1}`, child.Process.Pid)
	if err := os.WriteFile(status, []byte(dead), 0o644); err != nil {
		t.Fatal(err)
	}
	// Written just now: the window's last line, while the job runs on and writes its own within
	// its 2 s refresh. That is a conversion in progress.
	if _, err := WriteBackCues(context.Background(), mount, WriteBackOptions{}); !errors.Is(err, errConverting) {
		t.Fatalf("write-back ran right after a window ended, before the job's own status: %v", err)
	}
	// Nobody has written it for a while: the job was killed.
	old := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(status, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteBackCues(context.Background(), mount, WriteBackOptions{}); err != nil {
		t.Fatalf("write-back still waits for a job that was killed: %v", err)
	}
	if _, err := os.Stat(status); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the killed job's status is still there: %v", err)
	}

	// A status that names no process (an earlier build's) holds write-back, as before.
	if err := os.WriteFile(status, []byte(`{"state":"loading","kind":"usb"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteBackCues(context.Background(), mount, WriteBackOptions{}); !errors.Is(err, errConverting) {
		t.Fatalf("a status without a process no longer holds write-back: %v", err)
	}
}
