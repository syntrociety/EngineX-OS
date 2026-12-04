package dbhealer

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// copiedLibrary makes a drive root holding Music/a.mp3 and a carry-over stage with an m.db whose
// tracks have the given paths (a "stream:" prefix marks a streaming track).
func copiedLibrary(t *testing.T, paths ...string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "STICK")
	stage := filepath.Join(root, ".enginex-carry-test")
	if err := os.MkdirAll(filepath.Join(stage, "Database2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "Music"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Music", "a.mp3"), []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(stage, "Database2", "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	schema, err := os.ReadFile("testdata/engine-5.0.4.sql")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, strings.ReplaceAll(string(schema), "CREATE TABLE sqlite_sequence(name,seq);", ""))
	mustExec(t, db, "INSERT INTO Information(uuid,schemaVersionMajor,schemaVersionMinor,schemaVersionPatch) VALUES('carry',3,0,2)")
	for i, p := range paths {
		source := ""
		if s, ok := strings.CutPrefix(p, "stream:"); ok {
			p, source = s, "tidal"
		}
		mustExec(t, db, "INSERT INTO Track(id,path,streamingSource) VALUES(?,?,NULLIF(?,''))", i+1, p, source)
	}
	return stage
}

func TestCheckCopyAcceptsPathsThatResolveOnTheStick(t *testing.T) {
	// Engine's own form, a file deleted on a PC since, and a streaming track with no file.
	r, err := CheckCopy(copiedLibrary(t, "../Music/a.mp3", "../Music/gone.mp3", "stream:tidal:123"))
	if err != nil || r.Tracks != 2 || r.Missing != 1 {
		t.Fatalf("CheckCopy = %+v, %v; want 2 tracks, 1 missing, no error", r, err)
	}
	if r, err = CheckCopy(copiedLibrary(t)); err != nil || r.Tracks != 0 {
		t.Fatalf("an empty library: %+v, %v", r, err)
	}
}

func TestCheckCopyRefusesPathsNotMadeForTheStick(t *testing.T) {
	for name, paths := range map[string][]string{
		"absolute":      {"../Music/a.mp3", "/media/OTHER/Music/a.mp3"},
		"leaves drive":  {"../Music/a.mp3", "../../OTHER/Music/a.mp3"},
		"none resolves": {"Music/a.mp3", "Music/b.mp3"}, // relative to something else than the library folder
		"absolute dots": {"../Music/a.mp3", "/../../x.mp3"},
	} {
		if r, err := CheckCopy(copiedLibrary(t, paths...)); err == nil {
			t.Errorf("%s: %v accepted (%+v)", name, paths, r)
		}
	}
}

func TestCheckCopyRefusesADamagedDatabase(t *testing.T) {
	stage := copiedLibrary(t, "../Music/a.mp3")
	db := filepath.Join(stage, "Database2", "m.db")
	b, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	// Overwrite every page but the header page: the b-trees no longer hold together.
	for i := 4096; i < len(b); i++ {
		b[i] = 0x5a
	}
	if err = os.WriteFile(db, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if r, err := CheckCopy(stage); err == nil {
		t.Fatalf("damaged m.db accepted: %+v", r)
	}
	if _, err := CheckCopy(filepath.Join(filepath.Dir(stage), "missing")); err == nil {
		t.Fatal("a stage without m.db accepted")
	}
}

func TestCheckCopyAcceptsEngineDJSyncManagerMusicInCarryBackStage(t *testing.T) {
	// Engine DJ Desktop Sync Manager places tracks under <root>/Engine Library/Music/...
	// with Track.path = "Music/..." (relative to Engine Library; see pkg/prolink/engine_bridge_test.go).
	// carry_database() stages only Database2 in <root>/.enginex-carry-XXXXXX and runs CheckCopy(stage).
	root := filepath.Join(t.TempDir(), "STICK")
	if err := os.MkdirAll(filepath.Join(root, "Engine Library", "Music", "Artist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Engine Library", "Music", "Artist", "Packed.wav"), []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(root, ".enginex-carry-test")
	if err := os.MkdirAll(filepath.Join(stage, "Database2"), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(stage, "Database2", "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	schema, err := os.ReadFile("testdata/engine-5.0.4.sql")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, strings.ReplaceAll(string(schema), "CREATE TABLE sqlite_sequence(name,seq);", ""))
	mustExec(t, db, "INSERT INTO Information(uuid,schemaVersionMajor,schemaVersionMinor,schemaVersionPatch) VALUES('syncmgr',3,0,2)")
	mustExec(t, db, "INSERT INTO Track(id,path,filename) VALUES(1,'Music/Artist/Packed.wav','Packed.wav')")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := CheckCopy(stage)
	if err != nil || r.Tracks != 1 || r.Missing != 0 {
		t.Fatalf("CheckCopy(stage) = %+v, %v; want 1 track, 0 missing, no error", r, err)
	}
}

// A Database2 carried back into the drive's own Engine Library: every layout Engine reads from there
// (Engine DJ Desktop's audio inside it, a rekordbox export's or a deck's beside it) resolves from the
// Engine Library, never from the stage, and paths made for another folder are still refused.
func TestCheckCopyResolvesFromTheDrivesOwnEngineLibrary(t *testing.T) {
	withLibrary := func(t *testing.T, paths ...string) string {
		stage := copiedLibrary(t, paths...)
		root := filepath.Dir(stage)
		for _, f := range []string{"Engine Library/Music/Artist/a.wav", "Contents/Artist/b.mp3"} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(root, f)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, f), []byte("audio"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// A file only the stage has must not count: the stage's Database2 moves into Engine Library.
		if err := os.MkdirAll(filepath.Join(stage, "Music"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stage, "Music", "staged.wav"), []byte("audio"), 0o644); err != nil {
			t.Fatal(err)
		}
		return stage
	}
	r, err := CheckCopy(withLibrary(t, "Music/Artist/a.wav", "../Contents/Artist/b.mp3", "../Music/a.mp3", "Music/gone.wav", "stream:tidal:1"))
	if err != nil || r.Tracks != 4 || r.Missing != 1 {
		t.Fatalf("CheckCopy = %+v, %v; want 4 tracks, 1 missing, no error", r, err)
	}
	for name, paths := range map[string][]string{
		"only in the stage": {"Music/staged.wav"},
		"none resolves":     {"Contents/Artist/b.mp3", "Artist/a.wav"},
		"leaves drive":      {"Music/Artist/a.wav", "../../OTHER/a.mp3"},
	} {
		if r, err := CheckCopy(withLibrary(t, paths...)); err == nil {
			t.Errorf("%s: %v accepted (%+v)", name, paths, r)
		}
	}
	// A symlink named Engine Library is not the drive's library (the hook opens it O_NOFOLLOW).
	stage := copiedLibrary(t, "Music/Artist/a.wav")
	root := filepath.Dir(stage)
	if err := os.MkdirAll(filepath.Join(root, "elsewhere", "Music", "Artist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "elsewhere", "Music", "Artist", "a.wav"), []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("elsewhere", filepath.Join(root, "Engine Library")); err != nil {
		t.Fatal(err)
	}
	if r, err := CheckCopy(stage); err == nil {
		t.Fatalf("a symlinked Engine Library was followed: %+v", r)
	}
}
