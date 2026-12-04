package dbhealer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #336 S4, the finding that needs another writer during the mount. A connection reads the
// file it opened. When another file is renamed into place while the mount works, the mount
// goes on reading the old one: its check, its repairs and its last look are about a file
// that is no longer at the library's path, and the file that is there has not been looked
// at. Such a mount is not ready, and nothing it knows about the old file may be published
// under the new one.

// s4ReplaceOnce returns a function that renames the other copy into the library's place the
// first time it is called, and says whether it was.
func s4ReplaceOnce(t *testing.T, other, path string) (replace func(), done *bool) {
	t.Helper()
	did := false
	return func() {
		if !did {
			did = true
			s4Install(t, other, path)
		}
	}, &did
}

// The review's schedule. Just before the mount's last look an atomic rename puts a copy in
// place that has the verified snapshot's UUID, size and change counter and 5/0/0 rows where
// the snapshot has 30/4/30. Another connection already sees 5/0/0 at the path; the mount's
// own connection still reads the old playlists. The mount must not be ready; the snapshot
// stays, and the next insert restores the library.
func TestS4ACopyRenamedIntoPlaceBeforeTheLastLookIsNotReady(t *testing.T) {
	for _, tc := range []struct {
		name string
		heal func(mount string) (Report, error)
	}{
		{"data-only", func(mount string) (Report, error) { return HealMountDataOnly(mount, 0) }},
		{"full", func(mount string) (Report, error) { return HealMount(mount, 0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mount, path, other := s4ForkedCopies(t,
				[]string{"UPDATE Track SET title='edited on the first copy' WHERE id=1"}, s4CollapseTo5)
			before := s4Manifest(t, mount)
			replace, replaced := s4ReplaceOnce(t, other, path)
			beforeMountDecision = replace
			defer func() { beforeMountDecision = nil }()

			r, err := tc.heal(mount)
			beforeMountDecision = nil
			tracks, lists, entries := queryCounts(t, path)
			if !*replaced || tracks != 5 || lists != 0 || entries != 0 {
				t.Fatalf("prerequisite: the copy was not put in place before the last look: replaced=%v, %d/%d/%d at the path", *replaced, tracks, lists, entries)
			}
			if err != nil || !r.Healthy || !r.BaseHealDeferred || r.RestoredFromBackup {
				t.Fatalf("a library with 5/0/0 rows was renamed into place before the last look and the mount was reported ready: healthy=%v deferred=%v restored=%v check=%q err=%v",
					r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
			}
			if !strings.Contains(r.LibraryCheck, "replaced") {
				t.Fatalf("the report does not say the file was replaced: %q", r.LibraryCheck)
			}
			s4SameSnapshot(t, mount, before)

			r, err = tc.heal(mount)
			tracks, lists, entries = queryCounts(t, path)
			if err != nil || !r.Healthy || r.BaseHealDeferred || !r.RestoredFromBackup || tracks != 30 || lists != 4 || entries != 30 {
				t.Fatalf("the next insert did not restore the library: %d/%d/%d healthy=%v deferred=%v restored=%v check=%q err=%v",
					tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
			}
		})
	}
}

// The same copy put in place after the mount's last look, before its snapshot step. The
// header is the snapshot's and the mount's counts are the old file's, so the step took the
// library for unchanged. It reads the rows of the file that is there, finds a collapse the
// check would have restored, and the mount is not ready. Both ways the step runs.
func TestS4ACopyRenamedIntoPlaceBeforeTheSnapshotStepIsNotReady(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, mount string, replace func()) (Report, error)
	}{
		{"in-the-mount", func(t *testing.T, mount string, replace func()) (Report, error) {
			beforeSnapshotStep = replace
			defer func() { beforeSnapshotStep = nil }()
			return HealMountDataOnly(mount, 0)
		}},
		{"published-after-the-mount", func(t *testing.T, mount string, replace func()) (Report, error) {
			r, err := HealMountWithOptions(context.Background(), mount, MountOptions{DataOnly: true, DeferSnapshot: true})
			if err != nil || r.ReadOnly || r.BaseHealDeferred {
				return r, err
			}
			replace()
			PublishMountSnapshot(context.Background(), mount, &r)
			return r, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mount, path, other := s4ForkedCopies(t,
				[]string{"UPDATE Track SET title='edited on the first copy' WHERE id=1"}, s4CollapseTo5)
			before := s4Manifest(t, mount)
			replace, replaced := s4ReplaceOnce(t, other, path)

			r, err := tc.run(t, mount, replace)
			tracks, lists, entries := queryCounts(t, path)
			if !*replaced || tracks != 5 || lists != 0 || entries != 0 {
				t.Fatalf("prerequisite: the copy was not put in place before the snapshot step: replaced=%v, %d/%d/%d at the path", *replaced, tracks, lists, entries)
			}
			if err != nil || !r.Healthy || !r.BaseHealDeferred || r.RestoredFromBackup {
				t.Fatalf("a library with 5/0/0 rows was renamed into place before the snapshot step and the mount was reported ready: healthy=%v deferred=%v check=%q warnings=%q err=%v",
					r.Healthy, r.BaseHealDeferred, r.LibraryCheck, r.Warnings, err)
			}
			s4SameSnapshot(t, mount, before)

			r, err = HealMountDataOnly(mount, 0)
			tracks, lists, entries = queryCounts(t, path)
			if err != nil || !r.Healthy || r.BaseHealDeferred || !r.RestoredFromBackup || tracks != 30 || lists != 4 || entries != 30 {
				t.Fatalf("the next insert did not restore the library: %d/%d/%d healthy=%v deferred=%v restored=%v check=%q err=%v",
					tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
			}
		})
	}
}

// A snapshot is published under the row counts of the library that was copied. Here the
// library changed, so a snapshot is due; between the count and the copy another library
// (one more track) is renamed into place. The step must not publish that file under the
// counts of the one it counted.
func TestS4ASnapshotIsOfTheLibraryThatWasCounted(t *testing.T) {
	mount, path := seedVerifiedS4Library(t, 30, 4)
	before := s4Manifest(t, mount)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other-m.db")
	if err := os.WriteFile(other, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	s4Tx(t, other, "INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(31,'../Music/track-31.mp3','track-31.mp3',10,0)")
	if err := os.WriteFile(filepath.Join(mount, "Music", "track-31.mp3"), []byte("audio-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The library the mount sees changed since its snapshot, so the snapshot step copies it.
	s4Tx(t, path, "UPDATE Track SET title='a change that calls for a new snapshot' WHERE id=1")
	if a, errA := os.Stat(path); errA != nil {
		t.Fatal(errA)
	} else if b, errB := os.Stat(other); errB != nil || a.Size() != b.Size() {
		t.Fatalf("prerequisite: the two libraries differ in size (%d and %v, %v), so the copy would be refused for its size alone", a.Size(), b, errB)
	}

	replace, replaced := s4ReplaceOnce(t, other, path)
	realStatfs := statfsFreeBytesFn
	statfsFreeBytesFn = func(dir string) (uint64, error) {
		replace() // after the rows were counted, before the copy
		return realStatfs(dir)
	}
	defer func() { statfsFreeBytesFn = realStatfs }()

	r, err := HealMountDataOnly(mount, 0)
	statfsFreeBytesFn = realStatfs
	if err != nil || !*replaced {
		t.Fatalf("prerequisite: err=%v replaced=%v (the snapshot step did not get as far as its copy)", err, *replaced)
	}
	after := s4Manifest(t, mount)
	genPath, _, verr := verifyGeneration(context.Background(), mount, *after.Current)
	if verr != nil {
		t.Fatalf("the current snapshot does not verify: %v", verr)
	}
	tracks, lists, entries := queryCounts(t, genPath)
	if int64(tracks) != after.Current.Tracks || int64(lists) != after.Current.Playlists || int64(entries) != after.Current.PlaylistEntities {
		t.Fatalf("the snapshot was published under another library's counts: it says %d/%d/%d and holds %d/%d/%d",
			after.Current.Tracks, after.Current.Playlists, after.Current.PlaylistEntities, tracks, lists, entries)
	}
	// Nothing was published: the snapshot is the one from before, and the mount says why
	// it is not ready.
	s4SameSnapshot(t, mount, before)
	if !r.Healthy || !r.BaseHealDeferred || !strings.Contains(r.LibraryCheck, "changed while its snapshot was taken") {
		t.Fatalf("healthy=%v deferred=%v check=%q warnings=%q", r.Healthy, r.BaseHealDeferred, r.LibraryCheck, r.Warnings)
	}
}

// An ordinary insert, and an insert after a real change, are as ready as before: the file
// the mount opened is the file at the path.
func TestS4AnUnreplacedLibraryIsReadyAsBefore(t *testing.T) {
	mount, path := seedVerifiedS4Library(t, 30, 4)
	before := s4Manifest(t, mount)
	r, err := HealMountDataOnly(mount, 0)
	if err != nil || !r.Healthy || r.BaseHealDeferred || r.LibraryCheck != "" || len(r.Warnings) != 0 {
		t.Fatalf("unchanged library: healthy=%v deferred=%v check=%q warnings=%q err=%v", r.Healthy, r.BaseHealDeferred, r.LibraryCheck, r.Warnings, err)
	}
	s4SameSnapshot(t, mount, before)

	s4Tx(t, path, "UPDATE Track SET title='edited' WHERE id=1")
	r, err = HealMountDataOnly(mount, 0)
	if err != nil || !r.Healthy || r.BaseHealDeferred || r.LibraryCheck != "" {
		t.Fatalf("changed library: healthy=%v deferred=%v check=%q warnings=%q err=%v", r.Healthy, r.BaseHealDeferred, r.LibraryCheck, r.Warnings, err)
	}
	after := s4Manifest(t, mount)
	if after.Current.Generation <= before.Current.Generation || after.Current.Tracks != 30 || after.Current.Playlists != 4 {
		t.Fatalf("the changed library was not snapshotted: generation %d (was %d), %d tracks, %d playlists",
			after.Current.Generation, before.Current.Generation, after.Current.Tracks, after.Current.Playlists)
	}
}
