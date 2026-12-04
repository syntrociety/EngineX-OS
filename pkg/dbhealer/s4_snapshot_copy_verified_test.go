package dbhealer

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #336 S4: Close the snapshot-step swap class (findings S4-1, S4-2, S4-3).
// The snapshot step publishes only a copy it has verified, on the copy itself, to be the
// library it counted: the same size and pages, zero page reserve, the same change
// counter, no pending WAL, intact SQLite structure, and the same UUID and row counts. On
// any mismatch it defers the mount with the reason, never moves the deletion fence, and
// never reports ready.

func seedPaddedVerifiedS4Library(t *testing.T, tracks, playlists int) (mount, path string) {
	t.Helper()
	mount, path = seedPopulatedS4Mount(t, tracks, playlists)
	// Give Track rows enough payload so an emptied VACUUMed copy is strictly smaller.
	editS4DB(t, path, "UPDATE Track SET comment=hex(zeroblob(1536))")
	if r, err := HealMountDataOnly(mount, 0); err != nil || !r.Healthy {
		t.Fatalf("initial heal: healthy=%v err=%v", r.Healthy, err)
	}
	if _, _, err := verifySnapshot(mount); err != nil {
		t.Fatalf("initial snapshot: %v", err)
	}
	return mount, path
}

func makeEmptiedVacuumCopy(t *testing.T, srcPath string) string {
	t.Helper()
	raw, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "emptied-vacuum-m.db")
	if err := os.WriteFile(other, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	s4Tx(t, other,
		"DELETE FROM PlaylistEntity",
		"DELETE FROM Playlist",
		"DELETE FROM PerformanceData",
		"DELETE FROM Track",
	)
	editS4DB(t, other, "VACUUM")
	return other
}

func swapBeforeSnapshotCopy(t *testing.T, other, livePath string) *bool {
	t.Helper()
	replace, replaced := s4ReplaceOnce(t, other, livePath)
	realStatfs := statfsFreeBytesFn
	statfsFreeBytesFn = func(dir string) (uint64, error) {
		replace()
		return realStatfs(dir)
	}
	t.Cleanup(func() { statfsFreeBytesFn = realStatfs })
	return replaced
}

func growDBToSize(t *testing.T, dbPath string, targetSize int64, chunk int) int64 {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS _Pad(b BLOB)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 256; i++ {
		st, serr := os.Stat(dbPath)
		if serr != nil {
			t.Fatal(serr)
		}
		if st.Size() >= targetSize {
			return st.Size()
		}
		if _, err := db.Exec(`INSERT INTO _Pad VALUES(zeroblob(?))`, chunk); err != nil {
			t.Fatal(err)
		}
	}
	st, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	return st.Size()
}

func bumpCounterTo(t *testing.T, dbPath string, want uint32) uint32 {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for i := 0; i < 256; i++ {
		_, ctr, ok, herr := readSQLiteHeader(dbPath)
		if herr != nil || !ok {
			t.Fatalf("readSQLiteHeader(%s): ok=%v err=%v", dbPath, ok, herr)
		}
		if ctr >= want {
			return ctr
		}
		if _, err := db.Exec(`UPDATE Track SET playOrder=COALESCE(playOrder,0)+1 WHERE id=1`); err != nil {
			t.Fatal(err)
		}
	}
	_, ctr, _, err := readSQLiteHeader(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	return ctr
}

func alignDBSizeAndCounter(t *testing.T, livePath, otherPath string, liveChunk, otherChunk int) (int64, uint32) {
	t.Helper()
	sLive, _, _, err := readSQLiteHeader(livePath)
	if err != nil {
		t.Fatal(err)
	}
	sOther, _, _, err := readSQLiteHeader(otherPath)
	if err != nil {
		t.Fatal(err)
	}
	wantSize := sLive
	if sOther > wantSize {
		wantSize = sOther
	}
	// Grow the larger-page copy first so the smaller-page copy can hit its exact byte size.
	sOther = growDBToSize(t, otherPath, wantSize, otherChunk)
	sLive = growDBToSize(t, livePath, sOther, liveChunk)
	if sLive != sOther {
		sOther = growDBToSize(t, otherPath, sLive, otherChunk)
		sLive = growDBToSize(t, livePath, sOther, liveChunk)
	}
	_, cLive, _, err := readSQLiteHeader(livePath)
	if err != nil {
		t.Fatal(err)
	}
	_, cOther, _, err := readSQLiteHeader(otherPath)
	if err != nil {
		t.Fatal(err)
	}
	wantCtr := cLive
	if cOther > wantCtr {
		wantCtr = cOther
	}
	cLive = bumpCounterTo(t, livePath, wantCtr)
	cOther = bumpCounterTo(t, otherPath, wantCtr)
	if sLive != sOther || cLive != cOther {
		t.Fatalf("prerequisite alignment failed: size %d/%d counter %d/%d", sLive, sOther, cLive, cOther)
	}
	return sLive, cLive
}

func seedEngine504Copy(t *testing.T, dstPath, uuidVal string, tracks, playlists, pageSize int, reserve12 bool) {
	t.Helper()
	var seedPath string
	if reserve12 {
		if pageSize != 4096 {
			t.Fatalf("reserve12 seed requires pageSize=4096, got %d", pageSize)
		}
		seedPath = reserve12Seed(t, "seed.db")
	} else {
		seedPath = filepath.Join(t.TempDir(), "seed.db")
	}
	db, err := sql.Open("sqlite", seedPath)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if !reserve12 && pageSize > 0 {
		mustExec(t, db, fmt.Sprintf("PRAGMA page_size=%d", pageSize))
	}
	schema, err := os.ReadFile("testdata/engine-5.0.4.sql")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, strings.ReplaceAll(string(schema), "CREATE TABLE sqlite_sequence(name,seq);", ""))
	mustExec(t, db, "INSERT INTO Information(uuid,schemaVersionMajor,schemaVersionMinor,schemaVersionPatch) VALUES(?,3,0,2)", uuidVal)
	for i := 1; i <= tracks; i++ {
		rel := fmt.Sprintf("../Music/track-%02d.mp3", i)
		mustExec(t, db, "INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(?,?,?,?,0)", i, rel, filepath.Base(rel), 10)
	}
	entityID := 1
	for p := 1; p <= playlists; p++ {
		nextList := p + 1
		if p == playlists {
			nextList = 0
		}
		mustExec(t, db, "INSERT INTO Playlist(id,title,parentListId,isPersisted,nextListId,lastEditTime,isExplicitlyExported) VALUES(?,?,0,1,?,1700000000,1)",
			p, fmt.Sprintf("Set %d", p), nextList)
		perList := tracks / playlists
		start := (p-1)*perList + 1
		end := start + perList - 1
		if p == playlists {
			end = tracks
		}
		for tid := start; tid <= end; tid++ {
			nextEnt := entityID + 1
			if tid == end {
				nextEnt = 0
			}
			mustExec(t, db, "INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId,membershipReference) VALUES(?,?,?,?,?,0)",
				entityID, p, tid, uuidVal, nextEnt)
			entityID++
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(seedPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dstPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// S4-1: If a different-sized 0/0/0 library is renamed into place after the snapshot step
// counts rows and before copyFileChunked, the mount must defer with the reason, never move
// the deletion fence, and never report ready.
func TestS4DifferentSizedReplacementBeforeSnapshotCopyIsDeferredAndNeverFenced(t *testing.T) {
	t.Run("without-prior-deletion", func(t *testing.T) {
		mount, path := seedPaddedVerifiedS4Library(t, 30, 4)
		before := s4Manifest(t, mount)
		other := makeEmptiedVacuumCopy(t, path)
		s4Tx(t, path, "UPDATE Track SET title='edited on live' WHERE id=1")

		liveInfo, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		otherInfo, err := os.Stat(other)
		if err != nil {
			t.Fatal(err)
		}
		if otherInfo.Size() >= liveInfo.Size() {
			t.Fatalf("prerequisite: emptied copy size %d >= live size %d", otherInfo.Size(), liveInfo.Size())
		}

		replaced := swapBeforeSnapshotCopy(t, other, path)
		r, err := HealMountDataOnly(mount, 0)
		statfsFreeBytesFn = statfsFreeBytes
		if !*replaced {
			t.Fatal("prerequisite: swap hook before snapshot copy did not fire")
		}
		if err != nil || !r.Healthy || !r.BaseHealDeferred || r.RestoredFromBackup || r.LibraryCheck == "" {
			t.Fatalf("different-sized replacement before snapshot copy was reported ready: healthy=%v deferred=%v restored=%v check=%q warnings=%q err=%v",
				r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, r.Warnings, err)
		}
		s4SameSnapshot(t, mount, before)

		r, err = HealMountDataOnly(mount, 0)
		tracks, lists, entries := queryCounts(t, path)
		if err != nil || !r.Healthy || r.BaseHealDeferred || !r.RestoredFromBackup || tracks != 30 || lists != 4 || entries != 30 {
			t.Fatalf("next mount did not restore 30/4/30: %d/%d/%d healthy=%v deferred=%v restored=%v check=%q err=%v",
				tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
		}
	})

	t.Run("after-confirmed-one-track-deletion", func(t *testing.T) {
		mount, path := seedPaddedVerifiedS4Library(t, 30, 4)
		before := s4Manifest(t, mount)
		other := makeEmptiedVacuumCopy(t, path)
		// Confirmed 1-track deletion (29/4/29) triggers confirmedDeletion == true.
		s4Tx(t, path,
			"DELETE FROM PlaylistEntity WHERE trackId=30",
			"DELETE FROM PerformanceData WHERE trackId=30",
			"DELETE FROM Track WHERE id=30",
		)
		if err := os.Remove(filepath.Join(mount, "Music", "track-30.mp3")); err != nil {
			t.Fatal(err)
		}
		liveInfo, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		otherInfo, err := os.Stat(other)
		if err != nil {
			t.Fatal(err)
		}
		if otherInfo.Size() >= liveInfo.Size() {
			t.Fatalf("prerequisite: emptied copy size %d >= live size %d", otherInfo.Size(), liveInfo.Size())
		}

		replaced := swapBeforeSnapshotCopy(t, other, path)
		r, err := HealMountDataOnly(mount, 0)
		statfsFreeBytesFn = statfsFreeBytes
		if !*replaced {
			t.Fatal("prerequisite: swap hook before snapshot copy did not fire")
		}
		if err != nil || !r.Healthy || !r.BaseHealDeferred || r.RestoredFromBackup || r.LibraryCheck == "" {
			t.Fatalf("different-sized replacement after confirmed deletion reported ready: healthy=%v deferred=%v restored=%v check=%q warnings=%q err=%v",
				r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, r.Warnings, err)
		}
		s4SameSnapshot(t, mount, before)

		// Next clean insert still has 29/30 recordings intact and must restore automatically.
		r, err = HealMountDataOnly(mount, 0)
		tracks, lists, entries := queryCounts(t, path)
		if err != nil || !r.Healthy || r.BaseHealDeferred || !r.RestoredFromBackup || tracks != 30 || lists != 4 || entries != 30 {
			t.Fatalf("deletion fence blocked auto-restore on next mount: %d/%d/%d healthy=%v deferred=%v restored=%v check=%q err=%v",
				tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
		}
	})
}

// S4-2: Installing a pending WAL collapse, corrupt header, or corrupt B-tree right before
// the snapshot step (both inside HealMountDataOnly and in deferred PublishMountSnapshot)
// must defer the mount with a reason and never report ready.
func TestS4PendingWALOrCorruptReplacementBeforeSnapshotStepIsDeferred(t *testing.T) {
	paths := []struct {
		name string
		run  func(t *testing.T, mount string, install func()) (Report, error)
	}{
		{"in-the-mount", func(t *testing.T, mount string, install func()) (Report, error) {
			beforeSnapshotStep = install
			defer func() { beforeSnapshotStep = nil }()
			return HealMountDataOnly(mount, 0)
		}},
		{"published-after-the-mount", func(t *testing.T, mount string, install func()) (Report, error) {
			r, err := HealMountWithOptions(context.Background(), mount, MountOptions{DataOnly: true, DeferSnapshot: true})
			if err != nil || r.ReadOnly || r.BaseHealDeferred {
				return r, err
			}
			install()
			PublishMountSnapshot(context.Background(), mount, &r)
			return r, nil
		}},
	}

	faults := []struct {
		name    string
		prepare func(t *testing.T, livePath string) func()
	}{
		{"wal-collapse", func(t *testing.T, livePath string) func() {
			walDir := t.TempDir()
			walDBPath := filepath.Join(walDir, "m.db")
			raw, err := os.ReadFile(livePath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(walDBPath, raw, 0o644); err != nil {
				t.Fatal(err)
			}
			wdb, err := sql.Open("sqlite", walDBPath)
			if err != nil {
				t.Fatal(err)
			}
			var mode string
			if err := wdb.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil || mode != "wal" {
				t.Fatalf("journal_mode=%q err=%v", mode, err)
			}
			tx, err := wdb.Begin()
			if err != nil {
				t.Fatal(err)
			}
			for _, q := range []string{"DELETE FROM PlaylistEntity", "DELETE FROM Playlist", "DELETE FROM Track WHERE id>5"} {
				if _, err := tx.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			// Snapshot the main DB + uncheckpointed -wal bytes while the connection is open.
			mainBytes, err := os.ReadFile(walDBPath)
			if err != nil {
				t.Fatal(err)
			}
			walBytes, err := os.ReadFile(walDBPath + "-wal")
			if err != nil || len(walBytes) == 0 {
				t.Fatalf("expected non-empty -wal before close: len=%d err=%v", len(walBytes), err)
			}
			_ = wdb.Close()
			done := false
			return func() {
				if done {
					return
				}
				done = true
				if err := os.WriteFile(livePath+"-wal", walBytes, 0o644); err != nil {
					t.Fatal(err)
				}
				tmp := filepath.Join(filepath.Dir(livePath), ".wal-install.tmp")
				if err := os.WriteFile(tmp, mainBytes, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(tmp, livePath); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{"corrupt-bytes", func(t *testing.T, livePath string) func() {
			done := false
			return func() {
				if done {
					return
				}
				done = true
				tmp := filepath.Join(filepath.Dir(livePath), ".corrupt-install.tmp")
				if err := os.WriteFile(tmp, []byte("not-sqlite"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(tmp, livePath); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{"corrupt-btree", func(t *testing.T, livePath string) func() {
			raw, err := os.ReadFile(livePath)
			if err != nil {
				t.Fatal(err)
			}
			// Bump change counter so header doesn't match prior snapshot, and corrupt page 2.
			ctr := binary.BigEndian.Uint32(raw[24:28]) + 1
			binary.BigEndian.PutUint32(raw[24:28], ctr)
			for i := 4096; i < len(raw) && i < 8192; i++ {
				raw[i] = 0xAA
			}
			done := false
			return func() {
				if done {
					return
				}
				done = true
				tmp := filepath.Join(filepath.Dir(livePath), ".corrupt-btree.tmp")
				if err := os.WriteFile(tmp, raw, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(tmp, livePath); err != nil {
					t.Fatal(err)
				}
			}
		}},
	}

	for _, p := range paths {
		for _, f := range faults {
			t.Run(f.name+"/"+p.name, func(t *testing.T) {
				mount, path := seedVerifiedS4Library(t, 30, 4)
				before := s4Manifest(t, mount)
				install := f.prepare(t, path)

				r, err := p.run(t, mount, install)
				if err != nil || !r.Healthy || !r.BaseHealDeferred || r.RestoredFromBackup || r.LibraryCheck == "" {
					t.Fatalf("fault %s before snapshot step (%s) was reported ready: healthy=%v deferred=%v restored=%v check=%q warnings=%q err=%v",
						f.name, p.name, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, r.Warnings, err)
				}
				s4SameSnapshot(t, mount, before)

				r, err = HealMountDataOnly(mount, 0)
				tracks, lists, entries := queryCounts(t, path)
				if err != nil || !r.Healthy || r.BaseHealDeferred || !r.RestoredFromBackup || tracks != 30 || lists != 4 || entries != 30 {
					t.Fatalf("next mount did not restore 30/4/30 after %s: %d/%d/%d healthy=%v deferred=%v restored=%v check=%q err=%v",
						f.name, tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
				}
			})
		}
	}
}

// S4-3: Snapshot publication verifies on the copied file itself that it matches the
// counted library's size, page geometry, zero page reserve, change counter, no pending
// WAL, integrity, and row counts.
func TestS4SnapshotCopyVerifiesHeaderCounterReserveAndPagesOnTheCopy(t *testing.T) {
	t.Run("different-change-counter", func(t *testing.T) {
		mount, path := seedVerifiedS4Library(t, 30, 4)
		before := s4Manifest(t, mount)
		s4Tx(t, path, "UPDATE Track SET title='edited-live' WHERE id=1")

		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		other := filepath.Join(t.TempDir(), "counter-m.db")
		if err := os.WriteFile(other, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		s4Tx(t, other, "UPDATE Track SET playOrder=COALESCE(playOrder,0)+1 WHERE id=1")

		s1, c1, _, err := readSQLiteHeader(path)
		if err != nil {
			t.Fatal(err)
		}
		s2, c2, _, err := readSQLiteHeader(other)
		if err != nil {
			t.Fatal(err)
		}
		if s1 != s2 || c1 == c2 {
			t.Fatalf("prerequisite: size (%d vs %d) counter (%d vs %d)", s1, s2, c1, c2)
		}

		replaced := swapBeforeSnapshotCopy(t, other, path)
		r, err := HealMountDataOnly(mount, 0)
		statfsFreeBytesFn = statfsFreeBytes
		if !*replaced {
			t.Fatal("prerequisite: swap did not fire")
		}
		if err != nil || !r.Healthy || !r.BaseHealDeferred || r.LibraryCheck == "" {
			t.Fatalf("published snapshot with mismatched ChangeCounter: healthy=%v deferred=%v check=%q warnings=%q err=%v",
				r.Healthy, r.BaseHealDeferred, r.LibraryCheck, r.Warnings, err)
		}
		s4SameSnapshot(t, mount, before)
	})

	t.Run("nonzero-page-reserve", func(t *testing.T) {
		mount, path := seedPaddedVerifiedS4Library(t, 30, 4)
		before := s4Manifest(t, mount)
		s4Tx(t, path, "UPDATE Track SET title='edited-live' WHERE id=1")

		other := filepath.Join(t.TempDir(), "reserve12-m.db")
		seedEngine504Copy(t, other, before.Current.UUID, 30, 4, 4096, true)
		liveSize, liveCounter := alignDBSizeAndCounter(t, path, other, 3500, 3500)

		otherSize, otherCounter, ok, err := readSQLiteHeader(other)
		res, resOK, resErr := reserveHeaderContext(context.Background(), other)
		ot, ol, oe := queryCounts(t, other)
		lt, ll, le := queryCounts(t, path)
		if err != nil || !ok || resErr != nil || !resOK || res != 12 || otherSize != liveSize || otherCounter != liveCounter || ot != lt || ol != ll || oe != le {
			t.Fatalf("prerequisite mismatch: size %d/%d ctr %d/%d res=%d counts %d/%d/%d vs %d/%d/%d err=%v/%v",
				otherSize, liveSize, otherCounter, liveCounter, res, ot, ol, oe, lt, ll, le, err, resErr)
		}

		replaced := swapBeforeSnapshotCopy(t, other, path)
		r, err := HealMountDataOnly(mount, 0)
		statfsFreeBytesFn = statfsFreeBytes
		if !*replaced {
			t.Fatal("prerequisite: swap did not fire")
		}
		if err != nil || !r.Healthy || !r.BaseHealDeferred || r.LibraryCheck == "" {
			t.Fatalf("published snapshot with nonzero page reserve=12: healthy=%v deferred=%v check=%q warnings=%q err=%v",
				r.Healthy, r.BaseHealDeferred, r.LibraryCheck, r.Warnings, err)
		}
		s4SameSnapshot(t, mount, before)
	})

	t.Run("different-page-layout", func(t *testing.T) {
		mount, path := seedPaddedVerifiedS4Library(t, 30, 4)
		before := s4Manifest(t, mount)
		s4Tx(t, path, "UPDATE Track SET title='edited-live' WHERE id=1")

		other := filepath.Join(t.TempDir(), "pages8192-m.db")
		seedEngine504Copy(t, other, before.Current.UUID, 30, 4, 8192, false)
		liveSize, liveCounter := alignDBSizeAndCounter(t, path, other, 3500, 7500)

		otherSize, otherCounter, _, err := readSQLiteHeader(other)
		ot, ol, oe := queryCounts(t, other)
		lt, ll, le := queryCounts(t, path)
		if err != nil || otherSize != liveSize || otherCounter != liveCounter || ot != lt || ol != ll || oe != le {
			t.Fatalf("prerequisite: page-layout fixture size %d/%d ctr %d/%d counts %d/%d/%d vs %d/%d/%d err=%v",
				otherSize, liveSize, otherCounter, liveCounter, ot, ol, oe, lt, ll, le, err)
		}

		replaced := swapBeforeSnapshotCopy(t, other, path)
		r, err := HealMountDataOnly(mount, 0)
		statfsFreeBytesFn = statfsFreeBytes
		if !*replaced {
			t.Fatal("prerequisite: swap did not fire")
		}
		if err != nil || !r.Healthy || !r.BaseHealDeferred || r.LibraryCheck == "" {
			t.Fatalf("published snapshot with different page layout (8192 vs 4096): healthy=%v deferred=%v check=%q warnings=%q err=%v",
				r.Healthy, r.BaseHealDeferred, r.LibraryCheck, r.Warnings, err)
		}
		s4SameSnapshot(t, mount, before)
	})
}
