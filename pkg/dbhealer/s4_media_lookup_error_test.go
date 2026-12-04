package dbhealer

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// #336 S4, after the second-pass review. Looking up the audio file of a track the library
// lost has three answers: the file is there, it is not there, or the lookup failed. Only
// "not there" is evidence of a deletion. A lookup that failed (an I/O error, access
// denied) says nothing: counted as "not there" it made a damaged library an accepted
// deletion, which was then snapshotted and fenced, so the library was never restored.

// s4FailAudioLookups makes the lookup of every audio file under the mount's Music folder
// for which fail says so return errno, as os.Stat would. It returns the number of lookups
// it failed.
func s4FailAudioLookups(t *testing.T, mount string, errno syscall.Errno, fail func(base string) bool) *int {
	t.Helper()
	failed := 0
	prefix := filepath.Join(mount, "Music") + string(filepath.Separator)
	statTrackAudioFn = func(name string) (os.FileInfo, error) {
		if strings.HasPrefix(name, prefix) && fail(filepath.Base(name)) {
			failed++
			return nil, &fs.PathError{Op: "stat", Path: name, Err: errno}
		}
		return os.Stat(name)
	}
	t.Cleanup(func() { statTrackAudioFn = os.Stat })
	return &failed
}

func s4Manifest(t *testing.T, mount string) dbSnapshotManifest {
	t.Helper()
	manifest, ok, err := loadSnapshotManifest(mount)
	if err != nil || !ok || manifest.Current == nil {
		t.Fatalf("no snapshot manifest: ok=%v err=%v", ok, err)
	}
	return manifest
}

// s4SameSnapshot fails the test when the mount published a snapshot or moved the deletion
// fence: automatic restore must still be available from the generation it had.
func s4SameSnapshot(t *testing.T, mount string, before dbSnapshotManifest) {
	t.Helper()
	after := s4Manifest(t, mount)
	if after.Current.Generation != before.Current.Generation || after.Current.Tracks != before.Current.Tracks ||
		after.Current.Playlists != before.Current.Playlists || after.NextGen != before.NextGen ||
		after.MinAutoRestoreGen != before.MinAutoRestoreGen || after.DeletionFenceUUID != before.DeletionFenceUUID {
		t.Fatalf("the snapshot changed: current generation %d (%d tracks, %d playlists), next %d, lowest generation for automatic restore %d, fence %q; before: generation %d (%d tracks, %d playlists), next %d, lowest %d, fence %q",
			after.Current.Generation, after.Current.Tracks, after.Current.Playlists, after.NextGen, after.MinAutoRestoreGen, after.DeletionFenceUUID,
			before.Current.Generation, before.Current.Tracks, before.Current.Playlists, before.NextGen, before.MinAutoRestoreGen, before.DeletionFenceUUID)
	}
	if _, _, err := verifyGeneration(context.Background(), mount, *after.Current); err != nil {
		t.Fatalf("the snapshot generation no longer verifies: %v", err)
	}
}

var s4CollapseTo5 = []string{"DELETE FROM PlaylistEntity", "DELETE FROM Playlist",
	"DELETE FROM PerformanceData WHERE trackId>5", "DELETE FROM Track WHERE id>5"}

// The review's schedule. A library collapsed from 30/4/30 to 5/0/0 with all 30 recordings
// still on the stick; for one insert every lookup of a lost track's audio file fails. The
// mount is not ready, publishes no snapshot and leaves the fence alone. On the next
// insert, with the fault gone, the library is restored.
func TestS4AFailedAudioLookupIsNotADeletion(t *testing.T) {
	for _, tc := range []struct {
		name  string
		errno syscall.Errno
	}{
		{"input-output-error", syscall.EIO},
		{"access-denied", syscall.EACCES},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mount, path := seedVerifiedS4Library(t, 30, 4)
			before := s4Manifest(t, mount)
			editS4DB(t, path, s4CollapseTo5...)
			failed := s4FailAudioLookups(t, mount, tc.errno, func(string) bool { return true })

			r, err := HealMountDataOnly(mount, 0)
			tracks, lists, entries := queryCounts(t, path)
			if *failed == 0 {
				t.Fatalf("prerequisite: the mount looked up no audio file: %+v err=%v", r, err)
			}
			if err != nil || !r.Healthy || !r.BaseHealDeferred || r.RestoredFromBackup || tracks != 5 || lists != 0 || entries != 0 {
				t.Fatalf("after %d failed lookups (%v) of the lost tracks' audio files the mount was reported ready, or did more than wait: library %d/%d/%d healthy=%v deferred=%v restored=%v check=%q warnings=%q err=%v",
					*failed, tc.errno, tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, r.Warnings, err)
			}
			if !strings.Contains(r.LibraryCheck, "could not be looked up") || !strings.Contains(r.LibraryCheck, tc.errno.Error()) {
				t.Fatalf("the report does not say what failed: %q", r.LibraryCheck)
			}
			s4SameSnapshot(t, mount, before)

			// The fault lasts for another insert: nothing gets worse.
			if r, err = HealMountDataOnly(mount, 0); err != nil || !r.Healthy || !r.BaseHealDeferred || r.RestoredFromBackup {
				t.Fatalf("second insert with the fault: healthy=%v deferred=%v restored=%v check=%q err=%v",
					r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
			}
			s4SameSnapshot(t, mount, before)

			// The fault is gone: every recording can be looked up, and the library is restored.
			statTrackAudioFn = os.Stat
			r, err = HealMountDataOnly(mount, 0)
			tracks, lists, entries = queryCounts(t, path)
			if err != nil || !r.Healthy || r.BaseHealDeferred || !r.RestoredFromBackup || tracks != 30 || lists != 4 || entries != 30 {
				t.Fatalf("after the fault the library was not restored: %d/%d/%d healthy=%v deferred=%v restored=%v check=%q err=%v",
					tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
			}
		})
	}
}

// The same with an error the kernel gives by itself, no seam: each lost track's audio path
// is a symlink to itself, so its lookup ends in "too many levels of symbolic links".
func TestS4AnAudioLookupTheKernelRefusesIsNotADeletion(t *testing.T) {
	mount, path := seedVerifiedS4Library(t, 30, 4)
	before := s4Manifest(t, mount)
	editS4DB(t, path, s4CollapseTo5...)
	music := filepath.Join(mount, "Music")
	kept := t.TempDir()
	for i := 6; i <= 30; i++ {
		name := fmt.Sprintf("track-%02d.mp3", i)
		if err := os.Rename(filepath.Join(music, name), filepath.Join(kept, name)); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(name, filepath.Join(music, name)); err != nil {
			t.Skipf("symlinks unavailable on this file system: %v", err)
		}
	}
	if _, err := os.Stat(filepath.Join(music, "track-06.mp3")); err == nil || os.IsNotExist(err) {
		t.Fatalf("prerequisite: the lookup of a symlink to itself gave %v, want an error other than not-found", err)
	}

	r, err := HealMountDataOnly(mount, 0)
	tracks, lists, entries := queryCounts(t, path)
	if err != nil || !r.Healthy || !r.BaseHealDeferred || r.RestoredFromBackup || tracks != 5 || lists != 0 || entries != 0 {
		t.Fatalf("lookups that the kernel refused were taken for an answer: library %d/%d/%d healthy=%v deferred=%v restored=%v check=%q warnings=%q err=%v",
			tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, r.Warnings, err)
	}
	s4SameSnapshot(t, mount, before)

	for i := 6; i <= 30; i++ {
		name := fmt.Sprintf("track-%02d.mp3", i)
		if err := os.Remove(filepath.Join(music, name)); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(kept, name), filepath.Join(music, name)); err != nil {
			t.Fatal(err)
		}
	}
	r, err = HealMountDataOnly(mount, 0)
	tracks, lists, entries = queryCounts(t, path)
	if err != nil || !r.Healthy || r.BaseHealDeferred || !r.RestoredFromBackup || tracks != 30 || lists != 4 || entries != 30 {
		t.Fatalf("with the recordings back the library was not restored: %d/%d/%d healthy=%v deferred=%v restored=%v check=%q err=%v",
			tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
	}
}

// The snapshot step looks the audio files up too, also for a library the mount's check
// does not compare: one too small for automatic restore, emptied. With its lookups failing
// it must not record a confirmed deletion: the populated snapshot stays current, the fence
// does not move, and the mount says it is not ready. Both ways the step runs: inside the
// mount, and after it as engine-guardian does (the mount with the snapshot put off, then
// PublishMountSnapshot on the mount's report).
func TestS4AFailedAudioLookupInTheSnapshotStepIsNotADeletion(t *testing.T) {
	steps := []struct {
		name string
		run  func(mount string) (Report, error)
	}{
		{"in-the-mount", func(mount string) (Report, error) { return HealMountDataOnly(mount, 0) }},
		{"published-after-the-mount", func(mount string) (Report, error) {
			r, err := HealMountWithOptions(context.Background(), mount, MountOptions{DataOnly: true, DeferSnapshot: true})
			if err == nil && !r.ReadOnly && !r.BaseHealDeferred {
				PublishMountSnapshot(context.Background(), mount, &r)
			}
			return r, err
		}},
	}
	for _, tc := range []struct {
		name  string
		errno syscall.Errno
	}{
		{"input-output-error", syscall.EIO},
		{"access-denied", syscall.EACCES},
	} {
		for _, step := range steps {
			t.Run(tc.name+"/"+step.name, func(t *testing.T) {
				mount, path := seedVerifiedS4Library(t, 10, 2)
				before := s4Manifest(t, mount)
				if before.Current.Tracks != 10 || before.MinAutoRestoreGen != 0 {
					t.Fatalf("prerequisite: snapshot of %d tracks, lowest generation for automatic restore %d", before.Current.Tracks, before.MinAutoRestoreGen)
				}
				editS4DB(t, path, "DELETE FROM PlaylistEntity", "DELETE FROM Playlist", "DELETE FROM PerformanceData", "DELETE FROM Track")
				failed := s4FailAudioLookups(t, mount, tc.errno, func(string) bool { return true })

				r, err := step.run(mount)
				if *failed == 0 {
					t.Fatalf("prerequisite: the snapshot step looked up no audio file: %+v err=%v", r, err)
				}
				if err != nil || !r.Healthy || !r.BaseHealDeferred || r.RestoredFromBackup {
					t.Fatalf("after %d failed lookups (%v) in the snapshot step the mount was reported ready: healthy=%v deferred=%v check=%q warnings=%q err=%v",
						*failed, tc.errno, r.Healthy, r.BaseHealDeferred, r.LibraryCheck, r.Warnings, err)
				}
				if !strings.Contains(r.LibraryCheck, "could not be looked up") {
					t.Fatalf("the report does not say what failed: %q", r.LibraryCheck)
				}
				s4SameSnapshot(t, mount, before)

				// The fault is gone, the recordings are there: the populated snapshot is
				// kept, as for any emptied library whose audio is intact, and nothing is
				// fenced.
				statTrackAudioFn = os.Stat
				if r, err = step.run(mount); err != nil || !r.Healthy || r.BaseHealDeferred {
					t.Fatalf("after the fault: healthy=%v deferred=%v check=%q err=%v", r.Healthy, r.BaseHealDeferred, r.LibraryCheck, err)
				}
				s4SameSnapshot(t, mount, before)
			})
		}
	}
}
