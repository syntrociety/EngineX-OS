package enginedb

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
)

func TestSupportedSchemaVersions(t *testing.T) {
	for _, c := range []struct {
		v  [3]int
		ok bool
	}{
		{[3]int{3, 0, 2}, true}, {[3]int{3, 0, 3}, true},
		{[3]int{3, 0, 1}, false}, {[3]int{3, 0, 4}, false}, {[3]int{3, 1, 0}, false},
		{[3]int{3, 1, 3}, false}, {[3]int{4, 0, 0}, false}, {[3]int{2, 0, 2}, false}, {[3]int{0, 0, 0}, false},
	} {
		if got := SupportedSchema(c.v[0], c.v[1], c.v[2]); got != c.ok {
			t.Errorf("SupportedSchema(%v) = %v, want %v", c.v, got, c.ok)
		}
	}
}

// schema303Library is an Engine 5.4.0 m.db: two tracks, each with an OfflineStreamingMetadata row.
func schema303Library(t *testing.T) (path, root string) {
	t.Helper()
	path, root, db := testlibrary.Create(t)
	testlibrary.Schema303(t, db)
	for _, q := range []string{
		`INSERT INTO Track(id,path,filename,isAnalyzed) VALUES(1,'../Music/a.mp3','a.mp3',1),(2,'../Music/b.mp3','b.mp3',1)`,
		`INSERT INTO OfflineStreamingMetadata(trackId,offlineValidUntil,productId,audioQuality) VALUES(1,1900000000,'p1','HIGH'),(2,1900000001,'p2','LOSSLESS')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path, root
}

func schemaPatchAndOffline(t *testing.T, path string) (patch int, offline string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.QueryRow(`SELECT schemaVersionPatch,(SELECT COALESCE(group_concat(trackId||':'||productId,','),'') FROM (SELECT trackId,productId FROM OfflineStreamingMetadata ORDER BY trackId)) FROM Information`).Scan(&patch, &offline); err != nil {
		t.Fatal(err)
	}
	return patch, offline
}

// Engine 5.4.0 decks showed "rb-bridge: unsupported Engine database schema 3.0.3": the bridge
// must open and write a 3.0.3 library, keep it 3.0.3, and let Engine's FK drop a deleted
// track's offline row.
func TestOpenLibraryWritesSchema303(t *testing.T) {
	ctx := context.Background()
	path, _ := schema303Library(t)
	lib, err := OpenLibrary(ctx, filepath.Dir(path))
	if err != nil {
		t.Fatalf("3.0.3 library refused: %v", err)
	}
	b, err := lib.Begin(ctx)
	if err != nil {
		lib.Close()
		t.Fatal(err)
	}
	if err = b.DeleteTrack(ctx, 2); err != nil {
		lib.Close()
		t.Fatal(err)
	}
	if err = b.Commit(ctx); err != nil {
		lib.Close()
		t.Fatal(err)
	}
	if err = lib.Close(); err != nil {
		t.Fatal(err)
	}
	if patch, offline := schemaPatchAndOffline(t, path); patch != 3 || offline != "1:p1" {
		t.Fatalf("after a bridge write: patch=%d offline=%q, want 3 and 1:p1", patch, offline)
	}
}

func TestOpenLibraryRejectsUnknownSchemas(t *testing.T) {
	ctx := context.Background()
	for _, v := range [][3]int{{3, 0, 1}, {3, 0, 4}, {3, 1, 0}, {4, 0, 0}} {
		path, _ := schema303Library(t)
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(`UPDATE Information SET schemaVersionMajor=?,schemaVersionMinor=?,schemaVersionPatch=?`, v[0], v[1], v[2]); err != nil {
			t.Fatal(err)
		}
		db.Close()
		lib, err := OpenLibrary(ctx, filepath.Dir(path))
		if err == nil {
			lib.Close()
			t.Fatalf("schema %v accepted", v)
		}
		if !strings.Contains(err.Error(), "supported 3.0.2, 3.0.3") {
			t.Fatalf("schema %v: error %q does not name the supported schemas", v, err)
		}
	}
}

func TestFixMP3GridsRunsOnSchema303(t *testing.T) {
	_, root := schema303Library(t)
	rep, err := FixMP3Grids(context.Background(), root, MP3GridOptions{})
	if err != nil || rep.Bypassed {
		t.Fatalf("3.0.3 bypassed: %+v %v", rep, err)
	}
	path, root := schema303Library(t)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE Information SET schemaVersionPatch=4`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if rep, err = FixMP3Grids(context.Background(), root, MP3GridOptions{}); err != nil || !rep.Bypassed {
		t.Fatalf("3.0.4 not bypassed: %+v %v", rep, err)
	}
}
