package dbhealer

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
)

// s18ChangeCounter reads the SQLite file change counter, which is all a saved ownership
// checkpoint knows about the database it was made from when there is no WAL.
func s18ChangeCounter(t *testing.T, dbPath string) uint32 {
	t.Helper()
	b, err := os.ReadFile(dbPath)
	if err != nil || len(b) < 28 {
		t.Fatalf("read the database header of %s: %v", dbPath, err)
	}
	return binary.BigEndian.Uint32(b[24:28])
}

// #336 S18, the batch-8 PE re-check's replacement-copy schedule. Another copy of the same
// library (same UUID, same SQLite change counter) replaces m.db between two mounts while
// an ownership checkpoint is saved. The copy has one more row, and that row names the
// recording the checkpoint's track is about to be given: through a FAT32 8.3 name that is
// reassigned between the mounts, or through a hard link. The row's id lies between the
// highest local row the checkpoint had seen and the end of the scan it had saved, so the
// resumed scan skipped it and the revalidation of the saved local bounds stopped before it:
// the track was rewritten onto a recording another row owns.
//
// A resumed mount now compares every local row from id 1 to the saved scan end on the live
// database and the live mount. The control without the checkpoint always saw the owner.
func TestS18ReplacedLibraryCopyIsCheckedFromTheFirstRow(t *testing.T) {
	const stale = "../Music/Evening Recording?.mp3"
	schedules := []struct {
		name      string
		ownerID   int // the row only the replacement library has
		deadlines int // commits the deadline cuts off after the first interrupted scan
	}{
		// The re-check's schedule: the cut-off commits leave a finished-scan checkpoint
		// (scan end 8047, highest local row 6000) and the replacement adds row 6001.
		{"finished-scan-checkpoint-owner-6001", 6001, 2},
		// A checkpoint from inside the scan (scan end 4547, highest local row 2500); the
		// replacement adds row 2501.
		{"mid-scan-checkpoint-owner-2501", 2501, 0},
	}
	for _, alias := range []string{"fat32-short-name", "hard-link"} {
		for _, sc := range schedules {
			for _, dropCursor := range []bool{false, true} {
				name := fmt.Sprintf("%s/%s/checkpoint-kept", alias, sc.name)
				if dropCursor {
					name = fmt.Sprintf("%s/%s/control-without-checkpoint", alias, sc.name)
				}
				t.Run(name, func(t *testing.T) {
					dbPath, root, db := testlibrary.Create(t)
					music := filepath.Join(root, "Music")
					if err := os.MkdirAll(music, 0o755); err != nil {
						t.Fatal(err)
					}
					target := filepath.Join(music, "Evening Recording.mp3")
					if err := os.WriteFile(target, []byte("A"), 0o644); err != nil {
						t.Fatal(err)
					}
					stamp := time.Unix(1700000000, 0)
					ownerName := "EVENIN~2.MP3" // names nothing until the directory is rebuilt
					if alias == "fat32-short-name" {
						if b, err := os.ReadFile(filepath.Join(music, "EVENIN~1.MP3")); err != nil || string(b) != "A" {
							t.Skip("requires a mounted FAT32 volume with 8.3 names")
						}
					} else {
						ownerName = "LiveAlias.mp3"
						if err := os.Link(target, filepath.Join(music, ownerName)); err != nil {
							t.Skipf("hard links unavailable on this file system: %v", err)
						}
					}
					if err := os.Chtimes(target, stamp, stamp); err != nil {
						t.Fatal(err)
					}

					r2Insert(t, db, 1, "Evening Recording?.mp3")
					r2Insert(t, db, 2, "Filler.mp3")
					r2Insert(t, db, 2500, "Filler2.mp3")
					if sc.ownerID > 6000 {
						r2Insert(t, db, 6000, "Later.mp3")
					}

					// Fork the library. Each copy then commits exactly one transaction, so
					// both end with the same change counter.
					forkPath := filepath.Join(root, "replacement-m.db")
					raw, err := os.ReadFile(dbPath)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(forkPath, raw, 0o644); err != nil {
						t.Fatal(err)
					}
					fork, err := sql.Open("sqlite", forkPath)
					if err != nil {
						t.Fatal(err)
					}
					tx, err := fork.Begin()
					if err != nil {
						t.Fatal(err)
					}
					insert := func(id int, file string) {
						t.Helper()
						if _, err := tx.Exec("INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(?,?,?,1,0)",
							id, "../Music/"+file, file); err != nil {
							t.Fatal(err)
						}
					}
					insert(sc.ownerID, ownerName)
					if sc.ownerID < 6000 {
						insert(6000, "Later.mp3")
					}
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
					if err := fork.Close(); err != nil {
						t.Fatal(err)
					}
					if sc.ownerID > 6000 {
						if _, err := db.Exec("UPDATE Track SET title='edited on the first copy' WHERE id=2"); err != nil {
							t.Fatal(err)
						}
					} else {
						r2Insert(t, db, 6000, "Later.mp3")
					}
					counter := s18ChangeCounter(t, dbPath)
					if other := s18ChangeCounter(t, forkPath); other != counter {
						t.Fatalf("prerequisite: the copies' change counters differ (%#x and %#x)", counter, other)
					}

					// Mount 1 on the first copy stops inside the ownership scan.
					{
						ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
						pages := 0
						ownershipScanPageHook = func() {
							if pages++; pages == 2 {
								cancel()
							}
						}
						var r Report
						_, err := normalizeTrackPaths(ctx, db, root, &r)
						ownershipScanPageHook = nil
						cancel()
						if err != nil || pages != 2 || r.PathsNormalized != 0 {
							t.Fatalf("mount 1: err=%v pages=%d fixed=%d", err, pages, r.PathsNormalized)
						}
					}
					// Then the real deadline passes between the ownership check and the commit.
					for i := 0; i < sc.deadlines; i++ {
						ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
						reached := 0
						ownershipBeforeResumeCommitHook = func() {
							reached++
							<-ctx.Done()
						}
						var r Report
						_, err := normalizeTrackPaths(ctx, db, root, &r)
						ownershipBeforeResumeCommitHook = nil
						cancel()
						if err != nil || reached != 1 || r.PathsNormalized != 0 {
							t.Fatalf("cut-off mount %d: err=%v reached=%d fixed=%d", i+1, err, reached, r.PathsNormalized)
						}
					}
					checkpoint, err := os.ReadFile(cleanProbeCursorPath(root))
					if err != nil {
						t.Fatalf("no checkpoint was saved: %v", err)
					}
					for _, want := range []string{"owner_track=1 ", fmt.Sprintf("owner_gen=%08x", counter)} {
						if !bytes.Contains(checkpoint, []byte(want)) {
							t.Fatalf("prerequisite: the checkpoint has no %q: %q", want, checkpoint)
						}
					}

					// The other copy replaces m.db; the checkpoint's keys still match it.
					if err := db.Close(); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(forkPath, dbPath); err != nil {
						t.Fatal(err)
					}
					replaced, err := sql.Open("sqlite", dbPath)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { replaced.Close() })
					if alias == "fat32-short-name" {
						// Rebuilding the directory makes the 8.3 name of the new row open the
						// candidate's recording, without changing its size or mtime.
						hold := filepath.Join(music, "Hold.mp3")
						if err := os.Rename(target, hold); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(music, "Evening Other.mp3"), []byte("B"), 0o644); err != nil {
							t.Fatal(err)
						}
						if err := os.Rename(hold, target); err != nil {
							t.Fatal(err)
						}
						if err := os.Chtimes(target, stamp, stamp); err != nil {
							t.Fatal(err)
						}
					}
					if b, err := os.ReadFile(filepath.Join(music, ownerName)); err != nil || string(b) != "A" {
						t.Fatalf("prerequisite: %s does not open the candidate's recording: %q %v", ownerName, b, err)
					}
					if dropCursor {
						if err := os.Remove(cleanProbeCursorPath(root)); err != nil {
							t.Fatal(err)
						}
					}

					var r Report
					_, err = normalizeTrackPaths(context.Background(), replaced, root, &r)
					got := r2Saved(t, replaced, 1)
					owner := r2Saved(t, replaced, sc.ownerID)
					if err != nil || r.PathsNormalized != 0 || got != stale || owner != "../Music/"+ownerName {
						t.Fatalf("track 1 was given the recording row %d of the replacement library owns: err=%v fixed=%d track 1 path=%q, row %d path=%q\n checkpoint %q",
							sc.ownerID, err, r.PathsNormalized, got, sc.ownerID, owner, checkpoint)
					}
				})
			}
		}
	}
}
