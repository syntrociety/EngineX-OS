package dbhealer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// #336 S4: the three answers of an audio-file lookup, and what a sample of them decides.

func TestS4AudioLookupAnswers(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "recording.mp3")
	if err := os.WriteFile(file, []byte("audio-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(dir, "folder.mp3")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}

	// What the file system itself answers.
	for _, tc := range []struct {
		name string
		path string
		want audioLookup
	}{
		{"a regular file", file, audioPresent},
		{"a folder with the name", folder, audioGone},
		{"no such name", filepath.Join(dir, "gone.mp3"), audioGone},
		{"no such folder", filepath.Join(dir, "gone", "recording.mp3"), audioGone},
		{"a file where a folder should be", filepath.Join(file, "inner.mp3"), audioGone},
	} {
		got, err := lookUpTrackAudio(tc.path)
		if got != tc.want || err != nil {
			_, statErr := os.Stat(tc.path)
			t.Errorf("%s: got %d (%v), want %d; the lookup itself said %v", tc.name, got, err, tc.want, statErr)
		}
	}
	loop := filepath.Join(dir, "loop.mp3")
	if err := os.Symlink("loop.mp3", loop); err == nil {
		if got, err := lookUpTrackAudio(loop); got != audioUnknown || !errors.Is(err, syscall.ELOOP) {
			t.Errorf("a symlink to itself: got %d (%v), want no answer and ELOOP", got, err)
		}
	}

	// What it can answer on a stick: each error, as os.Stat returns it.
	defer func() { statTrackAudioFn = os.Stat }()
	for _, tc := range []struct {
		errno syscall.Errno
		want  audioLookup
	}{
		{syscall.ENOENT, audioGone},
		{syscall.ENOTDIR, audioGone},
		{syscall.EIO, audioUnknown},
		{syscall.EACCES, audioUnknown},
		{syscall.EPERM, audioUnknown},
		{syscall.ELOOP, audioUnknown},
		{syscall.ESTALE, audioUnknown},
		{syscall.ETIMEDOUT, audioUnknown},
		{syscall.ENOMEM, audioUnknown},
		{syscall.EINVAL, audioUnknown},
		{syscall.ENODEV, audioUnknown},
		// A name the file system refuses outright: exFAT and ext4 give these where FAT32
		// answers ENOENT. Not trusted as "not found" either.
		{syscall.ENAMETOOLONG, audioUnknown},
		{syscall.EILSEQ, audioUnknown},
	} {
		statTrackAudioFn = func(name string) (os.FileInfo, error) {
			return nil, &fs.PathError{Op: "stat", Path: name, Err: tc.errno}
		}
		got, err := lookUpTrackAudio(file)
		if got != tc.want || (tc.want == audioUnknown) != (err != nil) {
			t.Errorf("%v: got %d (%v), want %d", tc.errno, got, err, tc.want)
		}
	}
}

func TestS4MediaSampleVerdicts(t *testing.T) {
	eio := &fs.PathError{Op: "stat", Path: "/mount/Music/private name.mp3", Err: syscall.EIO}
	for _, tc := range []struct {
		name      string
		s         mediaSample
		still     bool // the recordings are there: the loss is damage, restore
		undecided bool // cannot be called a deletion
	}{
		{"every recording seen", mediaSample{sampled: 16, onDisk: 16, ok: true}, true, false},
		{"three in four seen", mediaSample{sampled: 16, onDisk: 12, ok: true}, true, false},
		{"three in four seen, the other lookups failed", mediaSample{sampled: 16, onDisk: 12, unknown: 4, firstErr: eio, ok: true}, true, true},
		{"one short of three in four, the others failed", mediaSample{sampled: 16, onDisk: 11, unknown: 5, firstErr: eio, ok: true}, false, true},
		{"one short of three in four, the others gone", mediaSample{sampled: 16, onDisk: 11, ok: true}, false, false},
		{"every lookup failed", mediaSample{sampled: 16, unknown: 16, firstErr: eio, ok: true}, false, true},
		{"one lookup failed, the others gone", mediaSample{sampled: 16, unknown: 1, firstErr: eio, ok: true}, false, true},
		{"every recording gone", mediaSample{sampled: 16, ok: true}, false, false},
		{"fewer than four looked up, all seen", mediaSample{sampled: 3, onDisk: 3, ok: true}, false, false},
		{"nothing to look up", mediaSample{ok: true}, false, false},
		{"the sample could not be taken", mediaSample{}, false, true},
	} {
		if got := tc.s.stillOnDisk(); got != tc.still {
			t.Errorf("%s: stillOnDisk=%v, want %v", tc.name, got, tc.still)
		}
		if got := tc.s.undecided(); got != tc.undecided {
			t.Errorf("%s: undecided=%v, want %v", tc.name, got, tc.undecided)
		}
		if tc.s.undecided() {
			why := tc.s.why()
			if !strings.Contains(why, "could not be looked up") || strings.Contains(why, "private name") {
				t.Errorf("%s: why=%q: it must say the lookups failed and must not name the user's files", tc.name, why)
			}
			if tc.s.unknown > 0 && !strings.Contains(why, syscall.EIO.Error()) {
				t.Errorf("%s: why=%q does not give the error", tc.name, why)
			}
		}
	}
}

// Failed lookups count neither way. Enough recordings that were seen restore the library
// although other lookups failed. Too few seen, with lookups failing, is not a deletion; the
// same sample with every lookup answered is one.
func TestS4SomeFailedAudioLookupsCountNeitherWay(t *testing.T) {
	failing := func(from, to int) func(string) bool {
		return func(base string) bool {
			for i := from; i <= to; i++ {
				if base == fmt.Sprintf("track-%02d.mp3", i) {
					return true
				}
			}
			return false
		}
	}

	t.Run("enough-recordings-are-seen", func(t *testing.T) {
		mount, path := seedVerifiedS4Library(t, 30, 4)
		editS4DB(t, path, s4CollapseTo5...)
		// Tracks 6 to 21 are sampled: 4 lookups fail, 12 recordings are seen.
		failed := s4FailAudioLookups(t, mount, syscall.EIO, failing(6, 9))
		r, err := HealMountDataOnly(mount, 0)
		tracks, lists, entries := queryCounts(t, path)
		if *failed == 0 || err != nil || !r.Healthy || r.BaseHealDeferred || !r.RestoredFromBackup || tracks != 30 || lists != 4 || entries != 30 {
			t.Fatalf("12 of 16 recordings seen, %d lookups failed: library %d/%d/%d healthy=%v deferred=%v restored=%v check=%q err=%v",
				*failed, tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
		}
	})

	t.Run("too-few-are-seen", func(t *testing.T) {
		mount, path := seedVerifiedS4Library(t, 30, 4)
		before := s4Manifest(t, mount)
		editS4DB(t, path, s4CollapseTo5...)
		// Of the 16 sampled: 8 recordings are gone, 4 lookups fail, 4 are seen.
		for i := 6; i <= 13; i++ {
			if err := os.Remove(filepath.Join(mount, "Music", fmt.Sprintf("track-%02d.mp3", i))); err != nil {
				t.Fatal(err)
			}
		}
		failed := s4FailAudioLookups(t, mount, syscall.EIO, failing(14, 17))
		r, err := HealMountDataOnly(mount, 0)
		tracks, lists, entries := queryCounts(t, path)
		if *failed == 0 || err != nil || !r.Healthy || !r.BaseHealDeferred || r.RestoredFromBackup || tracks != 5 || lists != 0 || entries != 0 {
			t.Fatalf("4 of 16 recordings seen, %d lookups failed: library %d/%d/%d healthy=%v deferred=%v restored=%v check=%q err=%v",
				*failed, tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
		}
		s4SameSnapshot(t, mount, before)

		// Every lookup is answered: 8 of 16 recordings are there, fewer than three in
		// four, so this is a removal. It is accepted, snapshotted and fenced, as before.
		statTrackAudioFn = os.Stat
		r, err = HealMountDataOnly(mount, 0)
		tracks, lists, entries = queryCounts(t, path)
		if err != nil || !r.Healthy || r.BaseHealDeferred || r.RestoredFromBackup || tracks != 5 || lists != 0 || entries != 0 {
			t.Fatalf("with every lookup answered: library %d/%d/%d healthy=%v deferred=%v restored=%v check=%q err=%v",
				tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
		}
		after := s4Manifest(t, mount)
		if after.Current.Tracks != 5 || after.Current.Generation <= before.Current.Generation || after.MinAutoRestoreGen != after.Current.Generation {
			t.Fatalf("the accepted removal was not snapshotted and fenced: current generation %d with %d tracks, lowest generation for automatic restore %d",
				after.Current.Generation, after.Current.Tracks, after.MinAutoRestoreGen)
		}
	})
}

// The review of the first fix. The snapshot step restores nothing, so for it recordings
// that were seen do not outweigh lookups that failed: a 10-track library emptied, 8
// recordings seen, 2 lookups failing, is not ready. Both ways the step runs.
func TestS4TheSnapshotStepIsNotReadyAfterAnyFailedAudioLookup(t *testing.T) {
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
	lastTwo := func(base string) bool { return base == "track-09.mp3" || base == "track-10.mp3" }
	for _, tc := range []struct {
		name  string
		errno syscall.Errno
	}{
		{"input-output-error", syscall.EIO},
		{"access-denied", syscall.EACCES},
	} {
		errno := tc.errno
		for _, step := range steps {
			t.Run(tc.name+"/"+step.name, func(t *testing.T) {
				mount, path := seedVerifiedS4Library(t, 10, 2)
				before := s4Manifest(t, mount)
				editS4DB(t, path, "DELETE FROM PlaylistEntity", "DELETE FROM Playlist", "DELETE FROM PerformanceData", "DELETE FROM Track")
				failed := s4FailAudioLookups(t, mount, errno, lastTwo)
				for insert := 1; insert <= 2; insert++ {
					r, err := step.run(mount)
					if *failed == 0 {
						t.Fatalf("prerequisite: no lookup failed: %+v err=%v", r, err)
					}
					if err != nil || !r.Healthy || !r.BaseHealDeferred || r.RestoredFromBackup || !strings.Contains(r.LibraryCheck, "2 of the 10") {
						t.Fatalf("insert %d: 8 of 10 recordings seen, 2 lookups failed (%v), nothing restored, and the mount was reported ready: healthy=%v deferred=%v restored=%v check=%q warnings=%q err=%v",
							insert, errno, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, r.Warnings, err)
					}
					s4SameSnapshot(t, mount, before)
				}
				statTrackAudioFn = os.Stat
				if r, err := step.run(mount); err != nil || !r.Healthy || r.BaseHealDeferred {
					t.Fatalf("after the fault: healthy=%v deferred=%v check=%q err=%v", r.Healthy, r.BaseHealDeferred, r.LibraryCheck, err)
				}
				s4SameSnapshot(t, mount, before)
			})
		}
	}
}
