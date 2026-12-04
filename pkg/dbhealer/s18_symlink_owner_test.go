package dbhealer

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
)

// #336 S18, after the re-plan review. The revalidated prefix looked at every local row on a
// file system that can hold links; the fresh scan, its indexed path and the forward scan
// behind a checkpoint did not. A row whose path is a symlink in another directory to the
// candidate's file was therefore seen as its owner only when it lay inside the saved scan
// range of a checkpoint. There is one ownership rule now, used by every scan.

// The review's schedule: the same-counter replacement library has one more row, a symlink in
// another directory to the recording track 1 is about to be given. Its id is the last row
// of the saved scan range (8047) or the first one behind it (8048), and the checkpoint is
// kept or removed. Track 1 must stay as it is in all four cases.
func TestS18SymlinkOwnerOnBothSidesOfTheSavedScanEnd(t *testing.T) {
	const stale = "../Music/Evening Recording?.mp3"
	for _, ownerID := range []int{8047, 8048} {
		for _, dropCursor := range []bool{false, true} {
			name := fmt.Sprintf("owner-%d/checkpoint-kept", ownerID)
			if dropCursor {
				name = fmt.Sprintf("owner-%d/checkpoint-removed", ownerID)
			}
			t.Run(name, func(t *testing.T) {
				dbPath, root, db := testlibrary.Create(t)
				collection := filepath.Join(root, "Music", "Collection")
				if err := os.MkdirAll(collection, 0o755); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(root, "Music", "Evening Recording.mp3")
				if err := os.WriteFile(target, []byte("A"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join("..", "Evening Recording.mp3"), filepath.Join(collection, "Alternate.mp3")); err != nil {
					t.Skipf("symlinks unavailable on this file system: %v", err)
				}
				stamp := time.Unix(1700000000, 0)
				if err := os.Chtimes(target, stamp, stamp); err != nil {
					t.Fatal(err)
				}
				r2Insert(t, db, 1, "Evening Recording?.mp3")
				r2Insert(t, db, 2, "Filler.mp3")
				r2Insert(t, db, 2500, "Filler2.mp3")
				r2Insert(t, db, 6000, "Later.mp3")

				// Two copies, one commit each: the same change counter.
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
				if _, err := fork.Exec("INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(?,'../Music/Collection/Alternate.mp3','Alternate.mp3',1,0)", ownerID); err != nil {
					t.Fatal(err)
				}
				if err := fork.Close(); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec("UPDATE Track SET title='edited on the first copy' WHERE id=2"); err != nil {
					t.Fatal(err)
				}
				if a, b := s18ChangeCounter(t, dbPath), s18ChangeCounter(t, forkPath); a != b {
					t.Fatalf("prerequisite: the copies' change counters differ (%#x and %#x)", a, b)
				}

				// Mount 1 stops inside the scan; two commits are then cut off by the deadline,
				// which leaves a finished-scan checkpoint that ends at id 8047.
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
				for i := 0; i < 2; i++ {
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
				if cp := string(checkpoint); err != nil || !strings.Contains(cp, "last_id=0 ") || !strings.Contains(cp, "owner_track=1 ") || !strings.Contains(cp, "owner_scan_id=8047 ") {
					t.Fatalf("prerequisite: the checkpoint does not end at id 8047: %q %v", checkpoint, err)
				}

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
				if dropCursor {
					if err := os.Remove(cleanProbeCursorPath(root)); err != nil {
						t.Fatal(err)
					}
				}

				var r Report
				_, err = normalizeTrackPaths(context.Background(), replaced, root, &r)
				got := r2Saved(t, replaced, 1)
				if err != nil || r.PathsNormalized != 0 || got != stale {
					t.Fatalf("track 1 was given the recording that row %d names through a symlink in another directory: err=%v fixed=%d path=%q",
						ownerID, err, r.PathsNormalized, got)
				}
			})
		}
	}
}

// One rule for every scan, without any checkpoint: the paged scan of the first candidate of
// a mount, and the indexed path that answers the candidates after it. Each way a row in
// another directory can name the recording is one case: a symlink to the file, a hard link
// to it, and a path through a directory that is itself a link.
func TestS18OwnerInAnotherDirectoryIsSeenByTheFreshAndTheIndexedScan(t *testing.T) {
	for _, kind := range []string{"symlink-to-the-file", "hard-link", "through-a-linked-directory"} {
		for _, scan := range []string{"first-candidate-paged", "second-candidate-indexed"} {
			t.Run(kind+"/"+scan, func(t *testing.T) {
				_, root, db := testlibrary.Create(t)
				music := filepath.Join(root, "Music")
				collection := filepath.Join(music, "Collection")
				if err := os.MkdirAll(collection, 0o755); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(music, "Evening Recording.mp3")
				if err := os.WriteFile(target, []byte("A"), 0o644); err != nil {
					t.Fatal(err)
				}
				ownerPath := "../Music/Collection/Alternate.mp3"
				switch kind {
				case "symlink-to-the-file":
					if err := os.Symlink(filepath.Join("..", "Evening Recording.mp3"), filepath.Join(collection, "Alternate.mp3")); err != nil {
						t.Skipf("symlinks unavailable on this file system: %v", err)
					}
				case "hard-link":
					if err := os.Link(target, filepath.Join(collection, "Alternate.mp3")); err != nil {
						t.Skipf("hard links unavailable on this file system: %v", err)
					}
				case "through-a-linked-directory":
					if err := os.Symlink("Music", filepath.Join(root, "LinkedMusic")); err != nil {
						t.Skipf("symlinks unavailable on this file system: %v", err)
					}
					ownerPath = "../LinkedMusic/Evening Recording.mp3"
				}
				candidate := 1
				if scan == "second-candidate-indexed" {
					// An earlier candidate with nothing in its way: its scan fills the
					// index that then answers for the row under test. Its file has
					// another size, so no row can be taken for a name of it.
					if err := os.WriteFile(filepath.Join(music, "First.mp3"), []byte("FF"), 0o644); err != nil {
						t.Fatal(err)
					}
					if _, err := db.Exec("INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(1,'../Music/First?.mp3','First?.mp3',2,0)"); err != nil {
						t.Fatal(err)
					}
					candidate = 2
				}
				stale := "../Music/Evening Recording?.mp3"
				r2Insert(t, db, candidate, "Evening Recording?.mp3")
				if _, err := db.Exec("INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(?,?,'Alternate.mp3',1,0)", candidate+1, ownerPath); err != nil {
					t.Fatal(err)
				}
				r2Insert(t, db, candidate+2, "Later.mp3")

				var r Report
				_, err := normalizeTrackPaths(context.Background(), db, root, &r)
				got := r2Saved(t, db, candidate)
				wantFixed := candidate - 1 // the earlier candidate, when there is one
				if err != nil || got != stale || r.PathsNormalized != wantFixed {
					t.Fatalf("track %d was given the recording that row %d names (%s): err=%v fixed=%d (want %d) path=%q",
						candidate, candidate+1, ownerPath, err, r.PathsNormalized, wantFixed, got)
				}
				if scan == "second-candidate-indexed" {
					if first := r2Saved(t, db, 1); first != "../Music/First.mp3" {
						t.Fatalf("the earlier candidate was not repaired, so the index was not used: %q", first)
					}
				}
			})
		}
	}
}
