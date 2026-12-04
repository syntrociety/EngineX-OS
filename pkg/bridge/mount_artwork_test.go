package bridge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
)

// artworkStick exports n tracks, six playlists and several real covers. Paths in the
// export use PIONEER and NFC; the media uses .PIONEER, mixed case and NFD.
func artworkStick(t *testing.T, mount string, n int) {
	artworkStickCovers(t, mount, n, min(n, 22))
}

func artworkStickCovers(t *testing.T, mount string, n, covers int) {
	t.Helper()
	artworkStickLayout(t, mount, n, covers, func(i int) string { return fmt.Sprintf("/PIONEER/Artwork/Caf\u00e9/c%02d.jpg", i) },
		func(i int) string { return fmt.Sprintf("PIONEER/aRTWORK/Cafe\u0301/C%02d.JPG", i) }, 16, true)
}

// rekordboxArtworkStick is the layout rekordbox itself writes: /PIONEER/Artwork/00001/a<n>.jpg thumbnails of 80 px,
// named so in the export and on the stick; hidden puts them under .PIONEER, as on the deck's HFS+ stick.
func rekordboxArtworkStick(t *testing.T, mount string, n, covers int, hidden bool) {
	t.Helper()
	p := func(i int) string { return fmt.Sprintf("PIONEER/Artwork/00001/a%d.jpg", i+1) }
	artworkStickLayout(t, mount, n, covers, func(i int) string { return "/" + p(i) }, p, 80, hidden)
}

func artworkStickLayout(t *testing.T, mount string, n, covers int, export, media func(int) string, px int, hidden bool) {
	t.Helper()
	testfixture.LargeExport(t, mount, n)
	testfixture.Write(t, mount, "PIONEER/rekordbox/export.pdb", testfixture.LargePDBLists(n, 6))
	fix3WritePlainOneLibrary(t, mount)
	db, err := sql.Open("sqlite", filepath.Join(mount, "PIONEER/rekordbox/exportLibrary.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`ALTER TABLE content ADD COLUMN image_path varchar; DELETE FROM content`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := 1; i <= n; i++ {
		cover := (i - 1) % covers
		if _, err = tx.Exec(`INSERT INTO content(content_id,title,bpmx100,length,path,samplingRate,image_path) VALUES(?,?,12000,4,?,44100,?)`, i, fmt.Sprintf("Track %05d", i), "/"+testfixture.LargeTrackPath(i), export(cover)); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < covers; i++ {
		img := image.NewRGBA(image.Rect(0, 0, px, px))
		img.Set(0, 0, color.RGBA{R: uint8(i * 11), G: 120, A: 255})
		var b bytes.Buffer
		if err = jpeg.Encode(&b, img, nil); err != nil {
			t.Fatal(err)
		}
		testfixture.Write(t, mount, media(i), b.Bytes())
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if !hidden {
		return
	}
	if err = os.Rename(filepath.Join(mount, "PIONEER"), filepath.Join(mount, ".PIONEER")); err != nil {
		t.Fatal(err)
	}
}

func checkCoverTable(t *testing.T, mount string, want int) {
	t.Helper()
	db, err := openRO(filepath.Join(dbDir(mount), "m.db"), 1000)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT DISTINCT a.hash FROM AlbumArt a JOIN Track t ON t.albumArtId=a.id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	// The hook opens a table path exactly as written, one open (rekordbox_browse.h, review Finding 4): so
	// does this check, with no resolver of its own. On a case-sensitive, non-normalising test filesystem
	// that proves the mount wrote each cover's name as it is on the stick.
	if raw, err := os.ReadFile(filepath.Join(dbDir(mount), rbstate.BrowseIndexName)); err != nil || !strings.Contains(string(raw), "\nR\t1\n") {
		t.Fatalf("the browse table does not say its cover paths are the stick's (R row): %v", err)
	}
	n := 0
	for rows.Next() {
		var hash []byte
		if err = rows.Scan(&hash); err != nil {
			t.Fatal(err)
		}
		if len(hash) != 20 {
			t.Fatalf("AlbumArt hash of %d bytes; Engine and Link read a cover only by a 20-byte one", len(hash))
		}
		stem := base64.RawURLEncoding.EncodeToString(hash)
		onStick, ok := rbstate.BrowseArtworkPath(dbDir(mount), stem)
		if !ok {
			t.Fatalf("cover %s is not in the browse table", stem)
		}
		if b, err := os.ReadFile(filepath.Join(mount, filepath.FromSlash(strings.TrimPrefix(onStick, "/")))); err != nil || len(b) < 3 || b[0] != 0xFF || b[1] != 0xD8 {
			t.Fatalf("cover %s: %s does not open as written, or is no JPEG: %v", stem, onStick, err)
		}
		n++
	}
	if n != want {
		t.Fatalf("%d covers named, want %d", n, want)
	}
	if files, _ := os.ReadDir(filepath.Join(mount, "Engine Library/Artwork")); len(files) != 0 {
		t.Fatalf("%d files written to Engine Library/Artwork; covers are read from the export where they are", len(files))
	}
}

// 2026-11-29: covers missing on the stick's own deck (22 hashed covers, 1 file) and over Link. A
// cover is read where it is: every cover a track names maps through the browse table the mount
// writes to the export's picture, and nothing is written to the stick for it (51b9271d copied them
// into Engine Library/Artwork, which took minutes on a large FAT32 stick).
func TestCoversAreReadFromTheExport(t *testing.T) {
	for _, hidden := range []bool{false, true} {
		t.Setenv(rbstate.StageEnv, filepath.Join(t.TempDir(), "stage"))
		mount := filepath.Join(t.TempDir(), "stick")
		rekordboxArtworkStick(t, mount, 24, 22, hidden)
		started := 0
		res := mountNow(t, mount, MountOptions{OnDemand: true, Deadline: time.Now().Add(hookLeft), StartBackground: func() error { started++; return nil }})
		if res.Background || started != 0 {
			t.Fatalf("hidden=%v: the insert started a job for covers: %+v", hidden, res)
		}
		checkCoverTable(t, mount, 22)
	}
	// The odd names an export may carry (case, NFD, hidden .PIONEER): the table holds each as it is on
	// the stick, so the hook's one open finds it (round 3, review Finding 4: before, only Go's resolver did).
	t.Setenv(rbstate.StageEnv, filepath.Join(t.TempDir(), "stage"))
	mount := filepath.Join(t.TempDir(), "stick")
	artworkStick(t, mount, 24)
	mountNow(t, mount, MountOptions{OnDemand: true})
	checkCoverTable(t, mount, 22)
}

// 2026-11-29, left deck: a 2,440-track stick showed "Importing rekordbox library…" for the whole
// cover job, about 20 minutes. Covers are no work at all now: the insert of a large library starts
// no job for them, the second insert is a stat of the exports, and nothing is written for covers.
func TestCoversOfALargeStickStartNoJob(t *testing.T) {
	t.Setenv(rbstate.StageEnv, filepath.Join(t.TempDir(), "stage"))
	mount := filepath.Join(t.TempDir(), "stick")
	rekordboxArtworkStick(t, mount, 200, 180, false)
	started := 0
	start := func() error { started++; return nil }
	if res := mountNow(t, mount, MountOptions{OnDemand: true, Deadline: time.Now().Add(hookLeft), StartBackground: start}); res.Background || started != 0 {
		t.Fatalf("the insert of a large library started a job: %+v", res)
	}
	checkCoverTable(t, mount, 180)
	if res := mountNow(t, mount, MountOptions{OnDemand: true, Deadline: time.Now().Add(hookLeft), StartBackground: start}); !res.Bypassed || res.Background || started != 0 {
		t.Fatalf("the unchanged insert: %+v, starts=%d", res, started)
	}
	checkCoverTable(t, mount, 180)
}

// Right deck, 2026-11-29: the insert swapped in a next library with one row the deck had written
// (a cue), counted pending because a window cannot count it without the exports. The job built
// another next library for it, changing nothing, and asked a remount: "Waiting for other decks to
// finish…", then the read-write HFS+ volume was gone. The job counts the row with the exports and
// asks no remount; m.db is untouched and no cover is written.
func TestMountArtworkJobSettlesCarriedRowWithoutRemount(t *testing.T) {
	defer SetPriorityDirForTest(t.TempDir())()
	t.Setenv(rbstate.StageEnv, filepath.Join(t.TempDir(), "stage"))
	mount := filepath.Join(t.TempDir(), "stick")
	artworkStick(t, mount, 24)
	mountNow(t, mount, MountOptions{OnDemand: true})
	snap, err := rbstate.Load(dbDir(mount))
	if err != nil {
		t.Fatal(err)
	}
	snap.Pending.Rows = 1 // what the swap's carry counts for the deck's cue row
	if err = snap.Save(dbDir(mount)); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dbDir(mount), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	keepDeck(t, true, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := FillInBackground(ctx, mount, FillOptions{OnDemand: true})
	if err != nil || res.Publish {
		t.Fatalf("the job of an unchanged stick asked a remount: %+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(dbDir(mount), nextDB)); !os.IsNotExist(err) {
		t.Fatalf("the job of an unchanged stick built a next library: %v", err)
	}
	if head, err := rbstate.ReadHeader(dbDir(mount)); err != nil || !head.Pending.None() {
		t.Fatalf("pending after the job: %+v %v", head.Pending, err)
	}
	checkCoverTable(t, mount, 22)
	after, err := os.ReadFile(filepath.Join(dbDir(mount), "m.db"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("the job changed the live m.db")
	}
	if res := mountNow(t, mount, MountOptions{OnDemand: true, StartBackground: func() error { return nil }}); !res.Bypassed || res.Background {
		t.Fatalf("the next insert of the unchanged stick: %+v", res)
	}
}
