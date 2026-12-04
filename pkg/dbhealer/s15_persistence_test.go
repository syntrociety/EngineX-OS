package dbhealer

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
)

func seedStrippedDesktop500Library(t *testing.T) (dbPath, mount string) {
	t.Helper()
	dbPath, mount, db := testlibrary.Create(t)
	var localUUID string
	if err := db.QueryRow(`SELECT COALESCE(uuid,'') FROM Information LIMIT 1`).Scan(&localUUID); err != nil {
		t.Fatal(err)
	}
	if localUUID == "" {
		localUUID = "s15-local-drive-uuid"
		if _, err := db.Exec(`UPDATE Information SET uuid=?`, localUUID); err != nil {
			t.Fatal(err)
		}
	}

	// Create 3 local tracks on disk.
	for i := 1; i <= 3; i++ {
		rel := filepath.ToSlash(filepath.Join("..", "Music", fmt.Sprintf("track-%d.mp3", i)))
		full := filepath.Join(mount, "Engine Library", filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("audio"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(
			`INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(?,?,?,?,0)`,
			i, rel, filepath.Base(rel), 5,
		); err != nil {
			t.Fatal(err)
		}
	}

	// Simulate an Engine DJ Desktop 5.0.0 Sync Manager export (t/70166, schema
	// 3.0.2) where every exported Playlist row had both isPersisted and
	// isExplicitlyExported stripped to 0 while the folder tree and local
	// PlaylistEntity track memberships remained intact.
	stmts := []string{
		// 1-4: 5.0.0-stripped nested hierarchy (MASTER > DEEP APERO > DEEP 1 > DEEP 1/2025).
		`INSERT INTO Playlist(id,title,parentListId,isPersisted,nextListId,lastEditTime,isExplicitlyExported) VALUES(1,'MASTER',0,0,5,1700000000,0)`,
		`INSERT INTO Playlist(id,title,parentListId,isPersisted,nextListId,lastEditTime,isExplicitlyExported) VALUES(2,'DEEP APERO',1,0,0,1700000000,0)`,
		`INSERT INTO Playlist(id,title,parentListId,isPersisted,nextListId,lastEditTime,isExplicitlyExported) VALUES(3,'DEEP 1',2,0,0,1700000000,0)`,
		`INSERT INTO Playlist(id,title,parentListId,isPersisted,nextListId,lastEditTime,isExplicitlyExported) VALUES(4,'DEEP 1/2025',3,0,0,1700000000,0)`,
		// 5-6: Legitimately deleted empty folder + empty child (0/0, zero tracks) -> must stay 0/0.
		`INSERT INTO Playlist(id,title,parentListId,isPersisted,nextListId,lastEditTime,isExplicitlyExported) VALUES(5,'Deleted Folder',0,0,7,1700000000,0)`,
		`INSERT INTO Playlist(id,title,parentListId,isPersisted,nextListId,lastEditTime,isExplicitlyExported) VALUES(6,'Deleted Empty List',5,0,0,1700000000,0)`,
		// 7: Foreign-drive stub playlist (0/0, entities reference another drive UUID) -> must stay 0/0.
		`INSERT INTO Playlist(id,title,parentListId,isPersisted,nextListId,lastEditTime,isExplicitlyExported) VALUES(7,'Foreign Drive Stub',0,0,8,1700000000,0)`,
		// 8: Orphan-entity tombstone (0/0, entity points to nonexistent Track 999) -> must stay 0/0.
		`INSERT INTO Playlist(id,title,parentListId,isPersisted,nextListId,lastEditTime,isExplicitlyExported) VALUES(8,'Orphan Entity Tombstone',0,0,0,1700000000,0)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}

	// Populate PlaylistEntity rows, including NULL and dangling listId rows to
	// ensure the active repair query skips them cleanly without aborting.
	if _, err := db.Exec(`INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId,membershipReference) VALUES(1,4,1,?,2,0),(2,4,2,?,0,0)`, localUUID, localUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId,membershipReference) VALUES(3,7,1,'other-drive-uuid',0,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId,membershipReference) VALUES(4,8,999,?,0,0)`, localUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId,membershipReference) VALUES(5,NULL,3,?,0,0)`, localUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA foreign_keys=OFF; INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId,membershipReference) VALUES(6,9999,3,?,0,0); PRAGMA foreign_keys=ON;`, localUUID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return dbPath, mount
}

func assertPlaylistFlags(t *testing.T, dbPath string, want map[int64][2]int, wantPersistedCount int) {
	t.Helper()
	checkDB, err := Open(dbPath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer checkDB.Close()

	for id, exp := range want {
		var p, e int
		if err := checkDB.QueryRow(`SELECT COALESCE(isPersisted,0), COALESCE(isExplicitlyExported,0) FROM Playlist WHERE id=?`, id).Scan(&p, &e); err != nil {
			t.Fatalf("id %d: %v", id, err)
		}
		if p != exp[0] || e != exp[1] {
			t.Errorf("Playlist id=%d got (isPersisted=%d, isExplicitlyExported=%d), want (%d, %d)", id, p, e, exp[0], exp[1])
		}
	}

	var persistedCount int
	if err := checkDB.QueryRow(`SELECT COUNT(*) FROM Playlist WHERE isPersisted = TRUE`).Scan(&persistedCount); err != nil {
		t.Fatal(err)
	}
	if persistedCount != wantPersistedCount {
		t.Fatalf("SELECT COUNT(*) FROM Playlist WHERE isPersisted = TRUE => %d, want %d", persistedCount, wantPersistedCount)
	}
}

func demoteAllPlaylists(t *testing.T, dbPath string) {
	t.Helper()
	db, err := Open(dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE Playlist SET isPersisted=0, isExplicitlyExported=0 WHERE parentListId=0`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE Playlist SET isPersisted=0, isExplicitlyExported=0`); err != nil {
		t.Fatal(err)
	}
}

func TestS15AutomaticMountPreservesAmbiguousAllZeroLibrary(t *testing.T) {
	wantFlags := map[int64][2]int{
		1: {0, 0}, 2: {0, 0}, 3: {0, 0}, 4: {0, 0},
		5: {0, 0}, 6: {0, 0}, 7: {0, 0}, 8: {0, 0},
	}

	// Sub-case 1: S3+S15 combined on seedStrippedDesktop500Library (which seeds
	// two orphan PlaylistEntity rows id=5,6 with listId=NULL and listId=9999).
	// S3 removes those two orphan rows on the first mount while S15 preserves all
	// 0/0 playlists; a second automatic pass is byte-identical.
	dbPath, mount := seedStrippedDesktop500Library(t)
	r, err := HealMountDataOnly(mount, 0)
	if err != nil {
		t.Fatalf("HealMountDataOnly failed: %v", err)
	}
	if !r.Healthy || r.PlaylistsPersisted != 0 || r.PlaylistEntityOrphans != 2 {
		t.Fatalf("expected Healthy=true PlaylistsPersisted=0 PlaylistEntityOrphans=2, got %+v", r)
	}
	assertPlaylistFlags(t, dbPath, wantFlags, 0)

	afterFirst, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := HealMountDataOnly(mount, 0)
	if err != nil {
		t.Fatalf("second HealMountDataOnly failed: %v", err)
	}
	if !r2.Healthy || r2.PlaylistsPersisted != 0 || r2.PlaylistEntityOrphans != 0 {
		t.Fatalf("expected Healthy=true PlaylistsPersisted=0 PlaylistEntityOrphans=0, got %+v", r2)
	}
	afterSecond, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterFirst, afterSecond) {
		t.Fatalf("second automatic HealMountDataOnly modified ambiguous all-0/0 m.db")
	}

	// Sub-case 2: clean ambiguous all-0/0 library without S3 orphan rows must
	// remain byte-identical on the very first automatic HealMountDataOnly pass.
	cleanDBPath, cleanMount := seedStrippedDesktop500Library(t)
	cleanDB, err := Open(cleanDBPath, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cleanDB.Exec(`DELETE FROM PlaylistEntity WHERE id IN (5, 6)`); err != nil {
		cleanDB.Close()
		t.Fatal(err)
	}
	if err := cleanDB.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(cleanDBPath)
	if err != nil {
		t.Fatal(err)
	}
	rClean, err := HealMountDataOnly(cleanMount, 0)
	if err != nil {
		t.Fatalf("clean HealMountDataOnly failed: %v", err)
	}
	if !rClean.Healthy || rClean.PlaylistsPersisted != 0 || rClean.PlaylistEntityOrphans != 0 {
		t.Fatalf("expected clean Healthy=true PlaylistsPersisted=0 PlaylistEntityOrphans=0, got %+v", rClean)
	}
	assertPlaylistFlags(t, cleanDBPath, wantFlags, 0)
	after, err := os.ReadFile(cleanDBPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("automatic HealMountDataOnly modified ambiguous all-0/0 m.db")
	}

	// Default full HealMount must also never auto-promote an ambiguous all-0/0 library.
	rFull, err := HealMount(cleanMount, 0)
	if err != nil {
		t.Fatalf("HealMount failed: %v", err)
	}
	if !rFull.Healthy || rFull.PlaylistsPersisted != 0 {
		t.Fatalf("expected full HealMount PlaylistsPersisted=0, got %+v", rFull)
	}
	assertPlaylistFlags(t, cleanDBPath, map[int64][2]int{
		1: {0, 0}, 2: {0, 0}, 3: {0, 0}, 4: {0, 0},
	}, 0)
}

func TestS15AutoHealsUnambiguousBrokenParentInvariant(t *testing.T) {
	dbPath, mount, db := testlibrary.Create(t)
	mustExec(t, db, `INSERT INTO Track(id,path,filename,isAnalyzed) VALUES(1,'../Music/song.mp3','song.mp3',0)`)

	// Suspend stock parent/child triggers to seed an unambiguous broken-parent
	// state (active isPersisted=1 descendants under isPersisted=0 ancestors)
	// alongside a stock-demoted subtree (0/0 -> 0/1) and a demoted sibling (0/0).
	var insertTrig, parentTrig, childTrig string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='trigger' AND name='trigger_after_insert_isPersist'`).Scan(&insertTrig); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='trigger' AND name='trigger_after_update_isPersistParent'`).Scan(&parentTrig); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='trigger' AND name='trigger_after_update_isPersistChild'`).Scan(&childTrig); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `DROP TRIGGER trigger_after_insert_isPersist;
		DROP TRIGGER trigger_after_update_isPersistParent;
		DROP TRIGGER trigger_after_update_isPersistChild;`)
	mustExec(t, db, `INSERT INTO Playlist(id,title,parentListId,isPersisted,nextListId,lastEditTime,isExplicitlyExported) VALUES
		(1,'Broken Root',0,0,4,1700000000,0),
		(2,'Broken Subfolder',1,0,6,1700000000,0),
		(3,'Active Leaf',2,1,0,1700000000,1),
		(4,'Broken Explicit Root',0,0,7,1700000000,1),
		(5,'Active Auto Leaf',4,1,0,1700000000,0),
		(6,'Demoted Sibling',1,0,0,1700000000,0),
		(7,'Stock Demoted Folder',0,0,9,1700000000,0),
		(8,'Stock Demoted Explicit Child',7,0,0,1700000000,1),
		(9,'Deleted Empty Folder',0,0,0,1700000000,0);`)
	mustExec(t, db, `INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId)
		SELECT 1,3,1,uuid,0 FROM Information UNION ALL
		SELECT 2,NULL,1,uuid,0 FROM Information;`)
	mustExec(t, db, insertTrig)
	mustExec(t, db, parentTrig)
	mustExec(t, db, childTrig)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Also seed hm.db with the same broken-parent shape to confirm automatic
	// heal never modifies history databases.
	hmPath := filepath.Join(filepath.Dir(dbPath), "hm.db")
	hdb, err := sql.Open("sqlite", hmPath)
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := os.ReadFile("../../docs/re-report/ENGINE-5.0.4-hm.db-schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, hdb, strings.ReplaceAll(string(ddl), "CREATE TABLE sqlite_sequence(name,seq);", ""))
	mustExec(t, hdb, "INSERT INTO Information(uuid,schemaVersionMajor,schemaVersionMinor,schemaVersionPatch) VALUES('hm',3,0,2)")
	mustExec(t, hdb, `DROP TRIGGER trigger_after_insert_isPersist;
		INSERT INTO Playlist(id,title,parentListId,isPersisted,nextListId,lastEditTime,isExplicitlyExported) VALUES
		(1,'Hist Folder',0,0,0,1700000000,0),
		(2,'Hist Child',1,1,0,1700000000,1);`)
	if err := hdb.Close(); err != nil {
		t.Fatal(err)
	}

	r, err := HealMountDataOnly(mount, 0)
	if err != nil {
		t.Fatalf("HealMountDataOnly failed: %v", err)
	}
	if !r.Healthy || r.PlaylistsPersisted != 3 {
		t.Fatalf("expected Healthy=true PlaylistsPersisted=3, got %+v", r)
	}
	want := map[int64][2]int{
		1: {1, 0}, // Repaired ancestor (keeps isExplicitlyExported=0)
		2: {1, 0}, // Repaired intermediate ancestor
		3: {1, 1}, // Active leaf untouched
		4: {1, 1}, // Repaired ancestor (preserves existing isExplicitlyExported=1)
		5: {1, 0}, // Active leaf untouched
		6: {0, 0}, // Demoted sibling untouched
		7: {0, 0}, // Stock-demoted folder untouched
		8: {0, 1}, // Stock-demoted explicit child untouched
		9: {0, 0}, // Empty deleted folder untouched
	}
	assertPlaylistFlags(t, dbPath, want, 5)
	assertPlaylistFlags(t, hmPath, map[int64][2]int{1: {0, 0}, 2: {1, 1}}, 1)

	afterFirst, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := HealMountDataOnly(mount, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !r2.Healthy || r2.PlaylistsPersisted != 0 {
		t.Fatalf("second pass expected Healthy=true PlaylistsPersisted=0, got %+v", r2)
	}
	afterSecond, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterFirst, afterSecond) {
		t.Fatalf("second automatic mount pass modified m.db bytes")
	}
}

func TestS15RestoresStrippedPlaylistPersistenceAndFolderHierarchy(t *testing.T) {
	dbPath, mount := seedStrippedDesktop500Library(t)

	// Explicit option restores the stripped Desktop 5.0.0 export.
	r, err := HealMountWithOptions(context.Background(), mount, MountOptions{
		DataOnly:                 true,
		RecoverStrippedPlaylists: true,
	})
	if err != nil {
		t.Fatalf("HealMountWithOptions(RecoverStrippedPlaylists) failed: %v", err)
	}
	if !r.Healthy || r.PlaylistsPersisted != 4 {
		t.Fatalf("expected Healthy=true PlaylistsPersisted=4, got %+v", r)
	}

	want := map[int64][2]int{
		1: {1, 1}, // MASTER
		2: {1, 1}, // DEEP APERO
		3: {1, 1}, // DEEP 1
		4: {1, 1}, // DEEP 1/2025
		5: {0, 0}, // Deleted folder stays 0
		6: {0, 0}, // Deleted empty list stays 0
		7: {0, 0}, // Foreign-drive stub stays 0
		8: {0, 0}, // Orphan-entity tombstone stays 0
	}
	assertPlaylistFlags(t, dbPath, want, 4)

	afterFirst, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	// Idempotent second mount pass (default automatic) must make zero further writes.
	r2, err := HealMountDataOnly(mount, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !r2.Healthy || r2.PlaylistsPersisted != 0 {
		t.Fatalf("second pass expected Healthy=true PlaylistsPersisted=0, got %+v", r2)
	}
	assertPlaylistFlags(t, dbPath, want, 4)
	afterSecond, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterFirst, afterSecond) {
		t.Fatalf("second mount pass modified m.db bytes")
	}

	// Post-recovery intentional re-demotion of all playlists must stay 0/0 on
	// subsequent automatic mounts.
	demoteAllPlaylists(t, dbPath)
	r3, err := HealMountDataOnly(mount, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !r3.Healthy || r3.PlaylistsPersisted != 0 {
		t.Fatalf("post-recovery demotion pass expected PlaylistsPersisted=0, got %+v", r3)
	}
	assertPlaylistFlags(t, dbPath, map[int64][2]int{
		1: {0, 0}, 2: {0, 0}, 3: {0, 0}, 4: {0, 0},
	}, 0)
}

func TestS15OneShotMarkerRecoversStrippedPlaylistsAndPreservesRedemotion(t *testing.T) {
	for _, fullHeal := range []bool{false, true} {
		name := "data_only"
		if fullHeal {
			name = "full_heal"
		}
		t.Run(name, func(t *testing.T) {
			dbPath, mount := seedStrippedDesktop500Library(t)
			marker := RecoverPlaylistsMarkerPath(mount)
			if err := os.WriteFile(marker, []byte("recover\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			var (
				r   Report
				err error
			)
			if fullHeal {
				r, err = HealMount(mount, 0)
			} else {
				r, err = HealMountDataOnly(mount, 0)
			}
			if err != nil {
				t.Fatalf("marker heal failed: %v", err)
			}
			if !r.Healthy || r.PlaylistsPersisted != 4 {
				t.Fatalf("expected Healthy=true PlaylistsPersisted=4, got %+v", r)
			}
			if _, statErr := os.Lstat(marker); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("one-shot marker was not removed after recovery: %v", statErr)
			}

			want := map[int64][2]int{
				1: {1, 1}, 2: {1, 1}, 3: {1, 1}, 4: {1, 1},
				5: {0, 0}, 6: {0, 0}, 7: {0, 0}, 8: {0, 0},
			}
			assertPlaylistFlags(t, dbPath, want, 4)

			if !fullHeal {
				afterFirst, err := os.ReadFile(dbPath)
				if err != nil {
					t.Fatal(err)
				}
				r2, err := HealMountDataOnly(mount, 0)
				if err != nil || !r2.Healthy || r2.PlaylistsPersisted != 0 {
					t.Fatalf("remount failed: %+v err=%v", r2, err)
				}
				afterSecond, err := os.ReadFile(dbPath)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(afterFirst, afterSecond) {
					t.Fatalf("remount after marker recovery modified m.db")
				}
			}

			// Intentional re-demotion after the one-shot marker was removed must
			// stay 0/0 -> 0/0 on the next mount.
			demoteAllPlaylists(t, dbPath)
			r3, err := HealMountDataOnly(mount, 0)
			if err != nil || !r3.Healthy || r3.PlaylistsPersisted != 0 {
				t.Fatalf("post-recovery demotion pass: %+v err=%v", r3, err)
			}
			assertPlaylistFlags(t, dbPath, map[int64][2]int{
				1: {0, 0}, 2: {0, 0}, 3: {0, 0}, 4: {0, 0},
			}, 0)
		})
	}
}

func TestS15OneShotMarkerConsumedOnHealthyAndPreservedOnReadOnly(t *testing.T) {
	// Healthy library with stale one-shot marker: m.db stays byte-identical,
	// marker is consumed so a later intentional demotion is never revived.
	dbPath, mount, db := testlibrary.Create(t)
	mustExec(t, db, `INSERT INTO Track(id,path,filename,isAnalyzed) VALUES(1,'../Music/song.mp3','song.mp3',0)`)
	mustExec(t, db, `INSERT INTO Playlist(id,title,parentListId,isPersisted,isExplicitlyExported,nextListId) VALUES(1,'Set',0,1,1,0)`)
	mustExec(t, db, `INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId) SELECT 1,1,1,uuid,0 FROM Information`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	marker := RecoverPlaylistsMarkerPath(mount)
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	r, err := HealMountDataOnly(mount, 0)
	if err != nil || !r.Healthy || r.PlaylistsPersisted != 0 {
		t.Fatalf("healthy marker mount failed: %+v err=%v", r, err)
	}
	after, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("healthy library with one-shot marker modified m.db")
	}
	if _, statErr := os.Lstat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("stale one-shot marker was not consumed: %v", statErr)
	}
	// Later intentional demotion of the sole playlist must stay 0/0 -> 0/0.
	demoteAllPlaylists(t, dbPath)
	if r2, err := HealMountDataOnly(mount, 0); err != nil || !r2.Healthy || r2.PlaylistsPersisted != 0 {
		t.Fatalf("post-consumption demotion mount failed: %+v err=%v", r2, err)
	}
	assertPlaylistFlags(t, dbPath, map[int64][2]int{1: {0, 0}}, 0)

	// Read-only mount must never remove the marker or modify m.db.
	roDBPath, roMount := seedStrippedDesktop500Library(t)
	roMarker := RecoverPlaylistsMarkerPath(roMount)
	if err := os.WriteFile(roMarker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roDBPath, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDBPath, 0o644) })
	rRO, err := HealMountDataOnly(roMount, 0)
	if err != nil || !rRO.ReadOnly || !rRO.Healthy {
		t.Fatalf("read-only mount failed: %+v err=%v", rRO, err)
	}
	if _, statErr := os.Lstat(roMarker); statErr != nil {
		t.Fatalf("read-only mount removed .recover-playlists marker: %v", statErr)
	}
	assertPlaylistFlags(t, roDBPath, map[int64][2]int{1: {0, 0}, 4: {0, 0}}, 0)
}

func TestS15ZeroWritesOnHealthyLibrary(t *testing.T) {
	dbPath, mount, db := testlibrary.Create(t)
	var localUUID string
	if err := db.QueryRow(`SELECT COALESCE(uuid,'') FROM Information LIMIT 1`).Scan(&localUUID); err != nil {
		t.Fatal(err)
	}
	rel := "../Music/a.mp3"
	full := filepath.Join(mount, "Engine Library", filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(1,?,?,5,0)`, rel, "a.mp3"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO Playlist(id,title,parentListId,isPersisted,nextListId,lastEditTime,isExplicitlyExported) VALUES(1,'Folder',0,1,0,1700000000,0),(2,'Set',1,1,0,1700000000,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId,membershipReference) VALUES(1,2,1,?,0,0)`, localUUID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	before, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	r, err := HealMountDataOnly(mount, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Healthy {
		t.Fatalf("healthy library got Healthy=false: %+v", r)
	}
	assertPlaylistFlags(t, dbPath, map[int64][2]int{
		1: {1, 0}, // Healthy auto-included folder untouched
		2: {1, 1}, // Healthy child untouched
	}, 2)
	after, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("healthy library m.db was modified on mount")
	}
}

func TestS15PreservesStockDemotionWithoutLiveSibling(t *testing.T) {
	dbPath, mount, db := testlibrary.Create(t)
	mustExec(t, db, `INSERT INTO Track(id,path,filename,isAnalyzed) VALUES(1,'../Music/song.mp3','song.mp3',0)`)
	mustExec(t, db, `INSERT INTO Playlist(id,title,parentListId,isPersisted,isExplicitlyExported,nextListId) VALUES
		(1,'Folder',0,1,1,0),(2,'Included',1,1,0,3),(3,'Explicit',1,1,1,0);
		INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId)
		SELECT id,id,1,(SELECT uuid FROM Information),0 FROM Playlist WHERE id IN (2,3);
		UPDATE Playlist SET isPersisted=0,isExplicitlyExported=0 WHERE id=1;`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	want := map[int64][2]int{1: {0, 0}, 2: {0, 0}, 3: {0, 1}}
	assertPlaylistFlags(t, dbPath, want, 0)
	r, err := HealMountDataOnly(mount, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Healthy {
		t.Fatalf("expected Healthy=true, got %+v", r)
	}
	assertPlaylistFlags(t, dbPath, want, 0)

	// Even with explicit recovery requested, a mixed-flag 0/1 witness keeps the
	// stock-demoted subtree untouched.
	rExp, err := HealMountWithOptions(context.Background(), mount, MountOptions{
		DataOnly:                 true,
		RecoverStrippedPlaylists: true,
	})
	if err != nil || !rExp.Healthy || rExp.PlaylistsPersisted != 0 {
		t.Fatalf("explicit recovery on stock demotion: %+v err=%v", rExp, err)
	}
	assertPlaylistFlags(t, dbPath, want, 0)
}

func TestS15PreservesUncheckedLeafWithLiveSibling(t *testing.T) {
	dbPath, mount, db := testlibrary.Create(t)
	mustExec(t, db, `INSERT INTO Track(id,path,filename,isAnalyzed) VALUES(1,'../Music/song.mp3','song.mp3',0)`)
	mustExec(t, db, `INSERT INTO Playlist(id,title,parentListId,isPersisted,isExplicitlyExported,nextListId) VALUES
		(1,'Unchecked',0,1,1,2),(2,'Live',0,1,1,0);
		INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId)
		SELECT 1,1,1,uuid,0 FROM Information;
		UPDATE Playlist SET isPersisted=0,isExplicitlyExported=0 WHERE id=1;`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	want := map[int64][2]int{1: {0, 0}, 2: {1, 1}}
	assertPlaylistFlags(t, dbPath, want, 1)
	r, err := HealMountDataOnly(mount, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Healthy {
		t.Fatalf("expected Healthy=true, got %+v", r)
	}
	assertPlaylistFlags(t, dbPath, want, 1)
}

// TestS15HealMountRespectsVolumeLock verifies R13 library-writer compliance:
// an S15 mount heal or explicit recovery refuses cleanly with rbstate.ErrLocked,
// writes zero bytes to m.db, and leaves the .recover-playlists marker intact
// while another holder holds the volume lock, then completes recovery and
// removes the marker once the lock is released.
func TestS15HealMountRespectsVolumeLock(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the volume lock is Linux only")
	}
	dbPath, mount := seedStrippedDesktop500Library(t)
	marker := RecoverPlaylistsMarkerPath(mount)
	if err := os.WriteFile(marker, []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	prev := HealLockWait
	HealLockWait = 120 * time.Millisecond
	defer func() { HealLockWait = prev }()

	unlock, err := rbstate.LockVolume(mount, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, dataOnlyErr := HealMountDataOnly(mount, 0)
	_, fullErr := HealMount(mount, 0)
	_, explicitErr := HealMountWithOptions(context.Background(), mount, MountOptions{
		DataOnly:                 true,
		RecoverStrippedPlaylists: true,
	})
	unlock()

	if !errors.Is(dataOnlyErr, rbstate.ErrLocked) {
		t.Fatalf("HealMountDataOnly under held volume lock: %v, want rbstate.ErrLocked", dataOnlyErr)
	}
	if !errors.Is(fullErr, rbstate.ErrLocked) {
		t.Fatalf("HealMount under held volume lock: %v, want rbstate.ErrLocked", fullErr)
	}
	if !errors.Is(explicitErr, rbstate.ErrLocked) {
		t.Fatalf("HealMountWithOptions(RecoverStrippedPlaylists) under held volume lock: %v, want rbstate.ErrLocked", explicitErr)
	}
	if afterLocked, rerr := os.ReadFile(dbPath); rerr != nil || !bytes.Equal(before, afterLocked) {
		t.Fatalf("refused S15 heal modified m.db (read err=%v)", rerr)
	}
	if _, statErr := os.Lstat(marker); statErr != nil {
		t.Fatalf("refused S15 heal removed .recover-playlists marker: %v", statErr)
	}
	assertPlaylistFlags(t, dbPath, map[int64][2]int{
		1: {0, 0}, 2: {0, 0}, 3: {0, 0}, 4: {0, 0},
	}, 0)

	// Once unlocked, S15 mount heal consumes the marker and restores the stripped hierarchy cleanly.
	r, err := HealMountDataOnly(mount, 0)
	if err != nil || !r.Healthy || r.PlaylistsPersisted != 4 {
		t.Fatalf("unlocked S15 heal failed: healthy=%v persisted=%d err=%v", r.Healthy, r.PlaylistsPersisted, err)
	}
	if _, statErr := os.Lstat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unlocked S15 heal left .recover-playlists marker behind: %v", statErr)
	}
	assertPlaylistFlags(t, dbPath, map[int64][2]int{
		1: {1, 1}, 2: {1, 1}, 3: {1, 1}, 4: {1, 1},
		5: {0, 0}, 6: {0, 0}, 7: {0, 0}, 8: {0, 0},
	}, 4)

	// Volume lock must be released after heal completes.
	if u, lerr := rbstate.LockVolume(mount, 0); lerr != nil {
		t.Fatalf("volume lock leaked after S15 heal: %v", lerr)
	} else {
		u()
	}
}
