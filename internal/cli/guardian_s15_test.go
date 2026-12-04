package cli

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Cd1s/EngineX-OS/pkg/dbhealer"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
)

func seedStrippedPlaylistMount(t *testing.T) (mount, dbPath string) {
	t.Helper()
	mount = mountFixture(t)
	dbPath = filepath.Join(mount, "Engine Library", "Database2", "m.db")
	audio := filepath.Join(mount, "Engine Library", "Music", "song.mp3")
	if err := os.MkdirAll(filepath.Dir(audio), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(audio, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`UPDATE Track SET path='../Music/song.mp3', filename='song.mp3', fileBytes=5, isAnalyzed=0 WHERE id=1`,
		`INSERT INTO Playlist(id,title,parentListId,isPersisted,nextListId,lastEditTime,isExplicitlyExported) VALUES
			(1,'MASTER',0,0,3,1700000000,0),
			(2,'DEEP 1',1,0,0,1700000000,0),
			(3,'Deleted Empty',0,0,0,1700000000,0)`,
		`INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId,membershipReference)
			SELECT 1,2,1,uuid,0,0 FROM Information`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return mount, dbPath
}

func readPlaylistFlag(t *testing.T, dbPath string, id int) string {
	t.Helper()
	db, err := dbhealer.Open(dbPath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var flags string
	if err := db.QueryRow(`SELECT printf('%d/%d', COALESCE(isPersisted,0), COALESCE(isExplicitlyExported,0)) FROM Playlist WHERE id=?`, id).Scan(&flags); err != nil {
		t.Fatal(err)
	}
	return flags
}

func TestGuardianRecoverPlaylistsFlagAndOneShotMarker(t *testing.T) {
	// 1. Default mount preserves an intentionally demoted sole playlist (0/0 -> 0/0)
	//    and does not auto-promote an ambiguous all-0/0 export.
	mount, dbPath := seedStrippedPlaylistMount(t)
	var out, errOut bytes.Buffer
	if code := Guardian([]string{"--heal-mount", mount, "--data-only"}, &out, &errOut); code != 0 {
		t.Fatalf("default mount code=%d out=%s err=%s", code, &out, &errOut)
	}
	var results []guardianResult
	if err := json.Unmarshal(out.Bytes(), &results); err != nil || len(results) != 1 || !results[0].Healthy || results[0].PlaylistsPersisted != 0 {
		t.Fatalf("default mount unexpected result=%s err=%v", &out, err)
	}
	if got := readPlaylistFlag(t, dbPath, 1); got != "0/0" {
		t.Fatalf("default mount promoted folder 1 to %s", got)
	}
	if got := readPlaylistFlag(t, dbPath, 2); got != "0/0" {
		t.Fatalf("default mount promoted playlist 2 to %s", got)
	}

	// 2. Explicit --recover-playlists recovers populated playlists and ancestors,
	//    leaves empty tombstones at 0/0, and a subsequent default mount after
	//    re-demotion preserves 0/0 -> 0/0.
	out.Reset()
	errOut.Reset()
	if code := Guardian([]string{"--heal-mount", mount, "--data-only", "--recover-playlists"}, &out, &errOut); code != 0 {
		t.Fatalf("--recover-playlists code=%d out=%s err=%s", code, &out, &errOut)
	}
	if err := json.Unmarshal(out.Bytes(), &results); err != nil || len(results) != 1 || !results[0].Healthy || results[0].PlaylistsPersisted != 2 {
		t.Fatalf("--recover-playlists unexpected result=%s err=%v", &out, err)
	}
	if got := readPlaylistFlag(t, dbPath, 1); got != "1/1" {
		t.Fatalf("folder 1=%s want 1/1", got)
	}
	if got := readPlaylistFlag(t, dbPath, 2); got != "1/1" {
		t.Fatalf("playlist 2=%s want 1/1", got)
	}
	if got := readPlaylistFlag(t, dbPath, 3); got != "0/0" {
		t.Fatalf("empty tombstone 3=%s want 0/0", got)
	}

	// Intentional re-demotion after --recover-playlists stays 0/0 on default mount.
	db, err := dbhealer.Open(dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE Playlist SET isPersisted=0, isExplicitlyExported=0`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	out.Reset()
	errOut.Reset()
	if code := Guardian([]string{"--heal-mount", mount, "--data-only"}, &out, &errOut); code != 0 {
		t.Fatalf("post-redemotion default mount code=%d out=%s err=%s", code, &out, &errOut)
	}
	if got := readPlaylistFlag(t, dbPath, 2); got != "0/0" {
		t.Fatalf("post-redemotion default mount promoted playlist 2 to %s", got)
	}

	// 3. One-shot .recover-playlists marker works via default mount hook command,
	//    removes the marker, and preserves subsequent intentional demotion.
	mount2, dbPath2 := seedStrippedPlaylistMount(t)
	marker := dbhealer.RecoverPlaylistsMarkerPath(mount2)
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := Guardian([]string{"--heal-mount", mount2, "--data-only"}, &out, &errOut); code != 0 {
		t.Fatalf("marker mount code=%d out=%s err=%s", code, &out, &errOut)
	}
	if err := json.Unmarshal(out.Bytes(), &results); err != nil || len(results) != 1 || !results[0].Healthy || results[0].PlaylistsPersisted != 2 {
		t.Fatalf("marker mount unexpected result=%s err=%v", &out, err)
	}
	if _, statErr := os.Lstat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("one-shot marker survived recovery: %v", statErr)
	}
	if got := readPlaylistFlag(t, dbPath2, 1); got != "1/1" {
		t.Fatalf("marker mount folder 1=%s want 1/1", got)
	}
	if got := readPlaylistFlag(t, dbPath2, 2); got != "1/1" {
		t.Fatalf("marker mount playlist 2=%s want 1/1", got)
	}
	if got := readPlaylistFlag(t, dbPath2, 3); got != "0/0" {
		t.Fatalf("marker mount tombstone 3=%s want 0/0", got)
	}
}

func TestGuardianRecoverPlaylistsFlagValidationAndVolumeLock(t *testing.T) {
	mount, dbPath := seedStrippedPlaylistMount(t)
	marker := dbhealer.RecoverPlaylistsMarkerPath(mount)
	if err := os.WriteFile(marker, []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, bad := range [][]string{
		{"--check-copy", mount, "--recover-playlists"},
		{"--boot-report", "--recover-playlists"},
		{"--heal-mount", mount, "--normalize-reserve", "--recover-playlists"},
	} {
		var out, errOut bytes.Buffer
		if code := Guardian(bad, &out, &errOut); code != 2 {
			t.Fatalf("%v: code=%d want 2 (out=%s err=%s)", bad, code, &out, &errOut)
		}
	}

	// --status stays strictly read-only even when --recover-playlists and marker are present.
	before, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := Guardian([]string{"--status", "--recover-playlists", "--heal-mount", mount}, &out, &errOut); code != 0 {
		t.Fatalf("--status --recover-playlists code=%d out=%s err=%s", code, &out, &errOut)
	}
	if after, rerr := os.ReadFile(dbPath); rerr != nil || !bytes.Equal(before, after) {
		t.Fatalf("--status --recover-playlists modified m.db (err=%v)", rerr)
	}
	if _, statErr := os.Lstat(marker); statErr != nil {
		t.Fatalf("--status removed .recover-playlists marker: %v", statErr)
	}

	// R13 volume lock: --recover-playlists refuses cleanly under a held lock and
	// touches neither m.db nor .recover-playlists.
	if runtime.GOOS == "linux" {
		unlock, err := rbstate.LockVolume(mount, 0)
		if err != nil {
			t.Fatal(err)
		}
		out.Reset()
		errOut.Reset()
		code := Guardian([]string{"--heal-mount", mount, "--data-only", "--recover-playlists", "--timeout", "400ms"}, &out, &errOut)
		unlock()
		var results []guardianResult
		if err := json.Unmarshal(out.Bytes(), &results); err != nil || len(results) != 1 {
			t.Fatalf("locked output %q: %v", &out, err)
		}
		if code != 1 || results[0].Healthy || !strings.Contains(results[0].Error, "locked") {
			t.Fatalf("locked --recover-playlists: code=%d healthy=%v err=%q", code, results[0].Healthy, results[0].Error)
		}
		if after, rerr := os.ReadFile(dbPath); rerr != nil || !bytes.Equal(before, after) {
			t.Fatalf("locked --recover-playlists modified m.db (err=%v)", rerr)
		}
		if _, statErr := os.Lstat(marker); statErr != nil {
			t.Fatalf("locked --recover-playlists removed .recover-playlists marker: %v", statErr)
		}
	}
}
