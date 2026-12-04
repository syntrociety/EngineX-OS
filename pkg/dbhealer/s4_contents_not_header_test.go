package dbhealer

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// #336 S4, after the re-plan review. A library's UUID, file size and SQLite change counter
// do not say what it contains: another copy of the same library with as many commits
// shares all three, and a commit that still sits in the WAL does not move the main file's
// header. Whether a library is a collapse of its verified snapshot is read from its rows.

// s4Tx runs the statements in one transaction on its own connection, so the file's
// change counter moves by exactly one.
func s4Tx(t *testing.T, path string, statements ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range statements {
		if _, err := tx.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// s4ForkedCopies returns a mount whose verified snapshot is the first of two copies of one
// library, and the path of the second copy, which has the same UUID, size and change
// counter as that snapshot. Each copy got its own statements in one transaction.
func s4ForkedCopies(t *testing.T, first, second []string) (mount, path, other string) {
	t.Helper()
	mount, path = seedVerifiedS4Library(t, 30, 4)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	other = filepath.Join(t.TempDir(), "other-copy-m.db")
	if err := os.WriteFile(other, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	s4Tx(t, path, first...)
	s4Tx(t, other, second...)
	if r, err := HealMountDataOnly(mount, 0); err != nil || !r.Healthy || r.BaseHealDeferred {
		t.Fatalf("snapshotting the first copy: healthy=%v deferred=%v err=%v", r.Healthy, r.BaseHealDeferred, err)
	}
	manifest, ok, err := loadSnapshotManifest(mount)
	if err != nil || !ok || manifest.Current == nil {
		t.Fatalf("no snapshot of the first copy: %v", err)
	}
	// The mount of the first copy may have written to it; the second copy catches up
	// with writes that change nothing.
	for i := 0; i < 64; i++ {
		_, counter, _, err := readSQLiteHeader(other)
		if err != nil {
			t.Fatal(err)
		}
		if counter >= manifest.Current.ChangeCounter {
			break
		}
		s4Tx(t, other, "UPDATE Information SET uuid=uuid")
	}
	size, counter, _, err := readSQLiteHeader(other)
	if err != nil || size != manifest.Current.Size || counter != manifest.Current.ChangeCounter {
		t.Fatalf("prerequisite: the second copy's header (size %d, counter %d, %v) is not the snapshot's (size %d, counter %d)",
			size, counter, err, manifest.Current.Size, manifest.Current.ChangeCounter)
	}
	return mount, path, other
}

func s4Install(t *testing.T, other, path string) {
	t.Helper()
	raw, err := os.ReadFile(other)
	if err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(t.TempDir(), "install-m.db")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		// Another file system: replace the bytes in place.
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// The re-plan review's first schedule. Two copies of one library, one transaction each: a
// title edit, and the removal of the playlists and of 25 tracks. The first is snapshotted,
// the second installed. Its header is the snapshot's; its rows are a collapse of it. The
// first insert restores it.
//
// Two removals. The first takes the tracks' performance rows with it, as Engine's own
// removal does: the mount finds nothing to repair, writes nothing, and the header stays the
// snapshot's to the end. That is the review's run: 14c4e0b6 reported such a library ready
// on every insert. The second leaves those rows behind: the mount repairs them, which moves
// the header, so 14c4e0b6 noticed at the end of the mount and restored one insert late.
func TestS4AReplacementBehindTheSnapshotsHeaderIsJudgedByItsRows(t *testing.T) {
	for _, tc := range []struct {
		name    string
		removal []string
	}{
		{"the mount has nothing to repair", []string{"DELETE FROM PlaylistEntity", "DELETE FROM Playlist",
			"DELETE FROM PerformanceData WHERE trackId>5", "DELETE FROM Track WHERE id>5"}},
		{"the mount repairs rows the removal left", []string{"DELETE FROM PlaylistEntity", "DELETE FROM Playlist",
			"DELETE FROM Track WHERE id>5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mount, path, other := s4ForkedCopies(t,
				[]string{"UPDATE Track SET title='edited on the first copy' WHERE id=1"}, tc.removal)
			s4Install(t, other, path)
			if tracks, lists, entries := queryCounts(t, path); tracks != 5 || lists != 0 || entries != 0 {
				t.Fatalf("prerequisite: the installed copy has %d/%d/%d, want 5/0/0", tracks, lists, entries)
			}
			for insert := 1; insert <= 2; insert++ {
				r, err := HealMountDataOnly(mount, 0)
				tracks, lists, entries := queryCounts(t, path)
				if err != nil || !r.Healthy || r.BaseHealDeferred || tracks != 30 || lists != 4 || entries != 30 {
					t.Fatalf("insert %d: a library with %d tracks, %d playlists, %d entries behind the header of a 30/4/30 snapshot: healthy=%v deferred=%v restored=%v check=%q err=%v",
						insert, tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
				}
				if r.RestoredFromBackup != (insert == 1) {
					t.Fatalf("insert %d: restored=%v", insert, r.RestoredFromBackup)
				}
			}
		})
	}
}

// A replacement that is not a collapse is ready, and the snapshot follows it: the snapshot
// writer compares the row counts it recorded before it takes a matching header for "this
// is the library I have".
func TestS4AReplacementBehindTheSnapshotsHeaderIsSnapshotted(t *testing.T) {
	// The second copy has one more track, with its file, and nothing for the mount to
	// repair: the mount does not write to it, so its header stays the snapshot's.
	mount, path, other := s4ForkedCopies(t,
		[]string{"UPDATE Track SET title='edited on the first copy' WHERE id=1"},
		[]string{"INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(31,'../Music/track-31.mp3','track-31.mp3',10,0)"})
	if err := os.WriteFile(filepath.Join(mount, "Music", "track-31.mp3"), []byte("audio-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	s4Install(t, other, path)
	tracks, lists, entries := queryCounts(t, path)
	if tracks != 31 || lists != 4 {
		t.Fatalf("prerequisite: the installed copy has %d/%d/%d, want 31 tracks and 4 playlists", tracks, lists, entries)
	}
	r, err := HealMountDataOnly(mount, 0)
	if err != nil || !r.Healthy || r.BaseHealDeferred || r.RestoredFromBackup {
		t.Fatalf("healthy=%v deferred=%v restored=%v check=%q err=%v", r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
	}
	if got, gotLists, gotEntries := queryCounts(t, path); got != tracks || gotLists != lists || gotEntries != entries {
		t.Fatalf("the mount changed the library to %d/%d/%d", got, gotLists, gotEntries)
	}
	_, meta, verr := verifySnapshot(mount)
	if verr != nil || int(meta.Tracks) != tracks || int(meta.Playlists) != lists || int(meta.PlaylistEntities) != entries {
		t.Fatalf("the verified snapshot still is the other copy's: %d/%d/%d, want %d/%d/%d (err=%v)",
			meta.Tracks, meta.Playlists, meta.PlaylistEntities, tracks, lists, entries, verr)
	}
}

// The re-plan review's second schedule. While the mount works, another connection commits
// the removals, and the commit stays in the WAL: the main file's header does not move. The
// mount's last look reads the rows through SQLite and sees it.
func TestS4ACommitThatSitsInTheWALIsSeenAtTheEnd(t *testing.T) {
	mount, path := seedVerifiedS4Library(t, 30, 4)
	setup, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := setup.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode=%q err=%v", mode, err)
	}
	if err := setup.Close(); err != nil {
		t.Fatal(err)
	}
	if r, err := HealMountDataOnly(mount, 0); err != nil || !r.Healthy || r.BaseHealDeferred {
		t.Fatalf("snapshotting the WAL-mode library: healthy=%v deferred=%v err=%v", r.Healthy, r.BaseHealDeferred, err)
	}

	var other *sql.DB
	var counterBefore, counterAfter uint32
	beforeMountDecision = func() {
		if other != nil {
			return
		}
		_, counterBefore, _, _ = readSQLiteHeader(path)
		other, err = sql.Open("sqlite", path)
		if err != nil {
			t.Error(err)
			return
		}
		tx, err := other.Begin()
		if err != nil {
			t.Error(err)
			return
		}
		for _, q := range []string{"DELETE FROM PlaylistEntity", "DELETE FROM Playlist", "DELETE FROM Track WHERE id>5"} {
			if _, err := tx.Exec(q); err != nil {
				t.Error(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Error(err)
		}
		_, counterAfter, _, _ = readSQLiteHeader(path)
	}
	defer func() { beforeMountDecision = nil }()
	r, err := HealMountDataOnly(mount, 0)
	if other == nil {
		t.Fatal("the mount never reached its decision")
	}
	var seen int
	if qerr := other.QueryRow("SELECT count(*) FROM Playlist").Scan(&seen); qerr != nil || seen != 0 {
		t.Fatalf("prerequisite: another reader sees %d playlists (%v), want 0", seen, qerr)
	}
	if counterAfter != counterBefore {
		t.Fatalf("prerequisite: the commit moved the main file's change counter (%d -> %d), so it did not stay in the WAL", counterBefore, counterAfter)
	}
	if err != nil || !r.Healthy || !r.BaseHealDeferred || !strings.Contains(r.LibraryCheck, "collapsed while it was mounted") {
		t.Fatalf("a library emptied by a commit in the WAL was reported ready: healthy=%v deferred=%v check=%q err=%v", r.Healthy, r.BaseHealDeferred, r.LibraryCheck, err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	beforeMountDecision = nil
	r, err = HealMountDataOnly(mount, 0)
	tracks, lists, entries := queryCounts(t, path)
	if err != nil || !r.Healthy || r.BaseHealDeferred || !r.RestoredFromBackup || tracks != 30 || lists != 4 || entries != 30 {
		t.Fatalf("the next mount did not restore it: %d/%d/%d healthy=%v deferred=%v restored=%v check=%q err=%v",
			tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
	}
}

// The re-plan review's third schedule. The last look finds the collapse, and the deadline
// passes while the intact snapshot is being verified. Not verified is not the same as not
// restorable: the mount is deferred, and the next one restores.
func TestS4ACollapseThatCouldNotBeVerifiedInTimeIsNotReady(t *testing.T) {
	mount, path := seedVerifiedS4Library(t, 30, 4)
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	wiped, waited := false, false
	beforeMountDecision = func() {
		if !wiped {
			wiped = true
			wipeS4Playlists(t, path)
		}
	}
	beforeCollapseVerify = func() {
		waited = true
		<-ctx.Done()
	}
	defer func() { beforeMountDecision, beforeCollapseVerify = nil, nil }()
	r, err := HealMountDataOnlyContext(ctx, mount, 0)
	if !wiped || !waited {
		t.Fatalf("the mount did not reach the verification of the collapse: wiped=%v waited=%v (healthy=%v deferred=%v err=%v)", wiped, waited, r.Healthy, r.BaseHealDeferred, err)
	}
	tracks, lists, entries := queryCounts(t, path)
	if err != nil || !r.Healthy || !r.BaseHealDeferred || !strings.Contains(r.LibraryCheck, "could not be read in the time") {
		t.Fatalf("a collapse (%d/%d/%d) whose verification the deadline cut off was reported ready: healthy=%v deferred=%v check=%q err=%v",
			tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.LibraryCheck, err)
	}
	if _, meta, verr := verifySnapshot(mount); verr != nil || meta.Tracks != 30 || meta.Playlists != 4 {
		t.Fatalf("the mount replaced the populated snapshot: %d tracks, %d playlists, err=%v", meta.Tracks, meta.Playlists, verr)
	}
	beforeMountDecision, beforeCollapseVerify = nil, nil
	r, err = HealMountDataOnly(mount, 0)
	tracks, lists, entries = queryCounts(t, path)
	if err != nil || !r.Healthy || r.BaseHealDeferred || !r.RestoredFromBackup || tracks != 30 || lists != 4 || entries != 30 {
		t.Fatalf("the next mount did not restore it: %d/%d/%d healthy=%v deferred=%v restored=%v err=%v",
			tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, err)
	}
}
