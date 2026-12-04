package dbhealer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
)

// #336 S18, the finding that needs another writer during the mount. The ownership scan kept
// what it first saw of every row's path for the whole mount. A path in another directory
// that was a regular file, or was not there, when one candidate was checked and became a
// symlink to a later candidate's recording afterwards was left out of that later check, and
// the recording was given to a second track.

// The review's schedule, made exact with the scan's page hook: the first candidate's scan
// has looked at the owner's path, then an atomic rename puts a symlink to the second
// candidate's recording there. The second candidate must stay as it is. What the owner's
// path was before is one case each, as in the review, with the paths that do not change as
// controls.
func TestS18APathThatBecomesALinkLaterInTheMountIsSeen(t *testing.T) {
	const stale = "../Music/Evening Recording?.mp3"
	for _, tc := range []struct {
		name      string
		before    string // what the owner's path is when the mount first looks at it
		becomes   string // what replaces it after that look: a symlink to this, or ""
		wantFixed int    // tracks the mount repairs
	}{
		{"it-was-another-regular-file", "file", "../Evening Recording.mp3", 1},
		{"it-was-not-there", "", "../Evening Recording.mp3", 1},
		{"it-was-a-link-to-another-file-and-is-retargeted", "link-elsewhere", "../Evening Recording.mp3", 1},
		{"control-it-stays-another-regular-file", "file", "", 2},
		{"control-it-becomes-a-link-to-another-file", "file", "../Unrelated.mp3", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, root, db := testlibrary.Create(t)
			music := filepath.Join(root, "Music")
			collection := filepath.Join(music, "Collection")
			if err := os.MkdirAll(collection, 0o755); err != nil {
				t.Fatal(err)
			}
			for name, content := range map[string]string{"Evening Recording.mp3": "A", "First.mp3": "FF", "Unrelated.mp3": "U"} {
				if err := os.WriteFile(filepath.Join(music, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			owner := filepath.Join(collection, "Alternate.mp3")
			switch tc.before {
			case "file":
				if err := os.WriteFile(owner, []byte("Z"), 0o644); err != nil {
					t.Fatal(err)
				}
			case "link-elsewhere":
				if err := os.Symlink("../Unrelated.mp3", owner); err != nil {
					t.Skipf("symlinks unavailable on this file system: %v", err)
				}
			}
			// Track 1 is repaired first: its scan looks at every row and fills the index
			// that answers for track 2. Its file has another size than the others.
			if _, err := db.Exec("INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(1,'../Music/First?.mp3','First?.mp3',2,0)"); err != nil {
				t.Fatal(err)
			}
			r2Insert(t, db, 2, "Evening Recording?.mp3")
			if _, err := db.Exec("INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(3,'../Music/Collection/Alternate.mp3','Alternate.mp3',1,0)"); err != nil {
				t.Fatal(err)
			}
			r2Insert(t, db, 4, "Unrelated.mp3")
			// A row far behind them: the scan pages by id, and its hook runs between pages.
			r2Insert(t, db, 6000, "Later.mp3")

			pages := 0
			ownershipScanPageHook = func() {
				// After a page of the first candidate's scan: every row has been looked at.
				if pages++; pages != 1 || tc.becomes == "" {
					return
				}
				next := filepath.Join(collection, ".Alternate.mp3.next")
				if err := os.Symlink(tc.becomes, next); err != nil {
					t.Skipf("symlinks unavailable on this file system: %v", err)
				}
				if err := os.Rename(next, owner); err != nil {
					t.Errorf("rename into place: %v", err)
				}
			}
			defer func() { ownershipScanPageHook = nil }()

			var r Report
			_, err := normalizeTrackPaths(context.Background(), db, root, &r)
			ownershipScanPageHook = nil
			if pages == 0 {
				t.Fatalf("prerequisite: the first candidate's scan ran no page: err=%v fixed=%d", err, r.PathsNormalized)
			}
			if first := r2Saved(t, db, 1); first != "../Music/First.mp3" {
				t.Fatalf("prerequisite: the first candidate was not repaired, so the second was not answered from the index: %q (err=%v)", first, err)
			}
			got := r2Saved(t, db, 2)
			want := stale
			if tc.wantFixed == 2 {
				want = "../Music/Evening Recording.mp3"
			}
			if err != nil || got != want || r.PathsNormalized != tc.wantFixed {
				t.Fatalf("track 2 is %q, want %q; the mount repaired %d tracks, want %d (row 3 names %s, which %s when the mount first looked and is a link to %q now): err=%v",
					got, want, r.PathsNormalized, tc.wantFixed, "../Music/Collection/Alternate.mp3", map[string]string{"file": "was another regular file", "": "was not there", "link-elsewhere": "was a link to another file"}[tc.before], tc.becomes, err)
			}
		})
	}
}
