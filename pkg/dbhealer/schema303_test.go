package dbhealer

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
)

// Engine 5.4.0 m.db and hm.db are schema 3.0.3: m.db adds OfflineStreamingMetadata, hm.db only
// bumps the patch number. Every heal path must keep both as they are.

func addOfflineRows(t *testing.T, path string, ids ...int) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	testlibrary.Schema303(t, db)
	for _, id := range ids {
		mustExec(t, db, `INSERT INTO OfflineStreamingMetadata(trackId,offlineValidUntil,offlineRevalidateAt,manifestHash,licenseSecurityToken,productId,productType,audioQuality,audioMode)
			VALUES(?,1900000000,1800000000,'h','tok','p','TRACK','LOSSLESS','STEREO')`, id)
	}
}

// schema303State is Information's patch, the OfflineStreamingMetadata row count (-1 without the
// table) and the foreign-key violations.
func schema303State(t *testing.T, path string) (patch, offline, fkBad int) {
	t.Helper()
	db, err := Open(path, true)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer db.Close()
	if err = db.QueryRow(`SELECT schemaVersionPatch FROM Information`).Scan(&patch); err != nil {
		t.Fatal(err)
	}
	offline = -1
	var has int
	if err = db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='OfflineStreamingMetadata'`).Scan(&has); err != nil {
		t.Fatal(err)
	}
	if has == 1 {
		if err = db.QueryRow(`SELECT count(*) FROM OfflineStreamingMetadata`).Scan(&offline); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := db.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		fkBad++
	}
	return patch, offline, fkBad
}

func writeHistory303(t *testing.T, mount string, patch int) string {
	t.Helper()
	hm := filepath.Join(mount, "Engine Library", "Database2", "hm.db")
	hdb, err := sql.Open("sqlite", hm)
	if err != nil {
		t.Fatal(err)
	}
	defer hdb.Close()
	schema, err := os.ReadFile("../../docs/re-report/ENGINE-5.0.4-hm.db-schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, hdb, strings.ReplaceAll(string(schema), "CREATE TABLE sqlite_sequence(name,seq);", ""))
	mustExec(t, hdb, "INSERT INTO Information(id,uuid,schemaVersionMajor,schemaVersionMinor,schemaVersionPatch) VALUES(1,'hist-303',3,0,?)", patch)
	return hm
}

func TestHealMountKeepsSchema303AndOfflineRows(t *testing.T) {
	mount, dbPath := seedPopulatedS4Mount(t, 24, 4)
	addOfflineRows(t, dbPath, 1, 7, 24)
	hm := writeHistory303(t, mount, 3)

	for _, heal := range []struct {
		name string
		run  func(string, int) (Report, error)
	}{{"data-only", HealMountDataOnly}, {"full", HealMount}} {
		if r, err := heal.run(mount, 0); err != nil || !r.Healthy {
			t.Fatalf("%s heal of 3.0.3: %+v %v", heal.name, r, err)
		}
		if patch, offline, fk := schema303State(t, dbPath); patch != 3 || offline != 3 || fk != 0 {
			t.Fatalf("%s heal m.db: patch=%d offline=%d fk=%d, want 3/3/0", heal.name, patch, offline, fk)
		}
		if patch, _, _ := schema303State(t, hm); patch != 3 {
			t.Fatalf("%s heal hm.db: patch=%d, want 3", heal.name, patch)
		}
	}

	// The rolling snapshot is the 3.0.3 file: a restore brings back the table and its rows.
	if err := os.WriteFile(dbPath, []byte("not-a-sqlite-database-at-all"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := HealMountDataOnly(mount, 0)
	if err != nil || !r.Healthy || !r.RestoredFromBackup {
		t.Fatalf("restore of 3.0.3 snapshot: %+v %v", r, err)
	}
	if patch, offline, fk := schema303State(t, dbPath); patch != 3 || offline != 3 || fk != 0 {
		t.Fatalf("restored m.db: patch=%d offline=%d fk=%d, want 3/3/0", patch, offline, fk)
	}
	if tracks, playlists, entities := queryCounts(t, dbPath); tracks != 24 || playlists != 4 || entities != 24 {
		t.Fatalf("restored counts=(%d,%d,%d), want (24,4,24)", tracks, playlists, entities)
	}
}

// 3.0.2 libraries stay 3.0.2: no OfflineStreamingMetadata is invented for Engine 5.0-5.3.
func TestHealMountKeepsSchema302(t *testing.T) {
	mount, dbPath := seedPopulatedS4Mount(t, 8, 2)
	hm := writeHistory303(t, mount, 2)
	if r, err := HealMount(mount, 0); err != nil || !r.Healthy {
		t.Fatalf("heal: %+v %v", r, err)
	}
	if patch, offline, _ := schema303State(t, dbPath); patch != 2 || offline != -1 {
		t.Fatalf("m.db: patch=%d offline=%d, want 2 and no table", patch, offline)
	}
	if patch, _, _ := schema303State(t, hm); patch != 2 {
		t.Fatalf("hm.db: patch=%d, want 2", patch)
	}
}

func TestHealMountRefusesUnknownSchemas(t *testing.T) {
	for _, v := range [][3]int{{3, 0, 4}, {3, 0, 1}, {3, 1, 0}, {4, 0, 0}} {
		mount, dbPath := seedPopulatedS4Mount(t, 4, 1)
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `UPDATE Information SET schemaVersionMajor=?,schemaVersionMinor=?,schemaVersionPatch=?`, v[0], v[1], v[2])
		db.Close()
		before, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = HealMountDataOnly(mount, 0); err == nil || !strings.Contains(err.Error(), "unsupported library schema") {
			t.Fatalf("m.db %v: want unsupported library schema, got %v", v, err)
		}
		if after, _ := os.ReadFile(dbPath); string(after) != string(before) {
			t.Fatalf("m.db %v was modified", v)
		}
	}
	// A 3.0.3 m.db next to an hm.db from a newer Engine: the history file is refused, not rewritten.
	mount, dbPath := seedPopulatedS4Mount(t, 4, 1)
	addOfflineRows(t, dbPath, 1)
	hm := writeHistory303(t, mount, 4)
	if _, err := HealMountDataOnly(mount, 0); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("hm.db 3.0.4: want unsupported schema, got %v", err)
	}
	if patch, _, _ := schema303State(t, hm); patch != 4 {
		t.Fatalf("hm.db 3.0.4 rewritten to patch %d", patch)
	}
}

func TestSchemaGatesAcceptOnly302And303(t *testing.T) {
	for _, c := range []struct {
		v  [3]int
		ok bool
	}{{[3]int{3, 0, 2}, true}, {[3]int{3, 0, 3}, true}, {[3]int{3, 0, 4}, false}, {[3]int{3, 1, 3}, false}, {[3]int{4, 0, 0}, false}} {
		_, err := validateLibraryIdentityRows([]libraryInfoRow{{id: 1, uuid: "u", major: c.v[0], minor: c.v[1], patch: c.v[2]}})
		if (err == nil) != c.ok {
			t.Fatalf("validateLibraryIdentityRows(%v) = %v", c.v, err)
		}
		if !c.ok && !strings.Contains(err.Error(), "supported 3.0.2, 3.0.3") {
			t.Fatalf("error %q does not name the supported schemas", err)
		}
	}
}

// The page-reserve rebuild copies a new library table by table: OfflineStreamingMetadata and
// the 3.0.3 patch number must come through with every row.
func TestNormalizeReserveRebuildKeepsSchema303(t *testing.T) {
	path := reserve12Library(t)
	addOfflineRows(t, path, 5, 16, 27)
	if r, ok, err := Reserve(path); err != nil || !ok || r != 12 {
		t.Fatalf("setup: reserve %d ok=%v err=%v", r, ok, err)
	}
	if fixed, err := NormalizeReserve(path); err != nil || !fixed {
		t.Fatalf("fixed=%v err=%v", fixed, err)
	}
	if r, _, _ := Reserve(path); r != 0 {
		t.Fatalf("reserve after repair = %d", r)
	}
	if patch, offline, fk := schema303State(t, path); patch != 3 || offline != 3 || fk != 0 {
		t.Fatalf("rebuilt: patch=%d offline=%d fk=%d, want 3/3/0", patch, offline, fk)
	}
	db, err := Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ddl string
	if err = db.QueryRow(`SELECT sql FROM sqlite_master WHERE name='OfflineStreamingMetadata'`).Scan(&ddl); err != nil || !strings.Contains(ddl, "ON DELETE CASCADE") {
		t.Fatalf("rebuilt DDL %q %v", ddl, err)
	}
	if _, err = Heal(db); err != nil {
		t.Fatalf("heal after rebuild: %v", err)
	}
}

func TestHealMountLocalizesDropboxOnSchema303(t *testing.T) {
	dbPath, root, db := testlibrary.Create(t)
	full := filepath.Join(root, "Music", "track.mp3")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO Track(id,path,filename,fileBytes,streamingSource,uri,streamingFlags,isAnalyzed) VALUES(1,'../Music/track.mp3','track.mp3',5,'Dropbox','streaming://Dropbox/Track/track.mp3',5,1)`)
	db.Close()
	addOfflineRows(t, dbPath, 1)
	got, err := HealMountDataOnly(root, 0)
	if err != nil || got.DropboxLocalized != 1 {
		t.Fatalf("3.0.3 dropbox track not localized: %+v %v", got, err)
	}
	if patch, offline, fk := schema303State(t, dbPath); patch != 3 || offline != 1 || fk != 0 {
		t.Fatalf("after localizing: patch=%d offline=%d fk=%d, want 3/1/0", patch, offline, fk)
	}
}
