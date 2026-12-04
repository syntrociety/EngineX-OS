package dbhealer

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
)

// The S18 deadline tests expire a context inside a hook and then assert what the path
// sweep does next. That is only a fixed schedule when the sweep's derived probe context
// has expired by the time the hook returns.
func TestS18TriggerDeadlineReachesDerivedContextsAtOnce(t *testing.T) {
	ctx, expire := newTriggerDeadlineCtx(time.Hour)
	probe, cancelProbe := context.WithTimeout(ctx, 30*time.Minute)
	defer cancelProbe()
	inner, cancelInner := context.WithCancel(probe)
	defer cancelInner()
	released, cancelReleased := context.WithCancel(ctx)
	cancelReleased() // a derived context that is gone must not be called back
	if ctx.Err() != nil || probe.Err() != nil || inner.Err() != nil {
		t.Fatalf("expired before the trigger: %v %v %v", ctx.Err(), probe.Err(), inner.Err())
	}
	expire()
	if ctx.Err() != context.DeadlineExceeded || probe.Err() != context.DeadlineExceeded || inner.Err() != context.DeadlineExceeded {
		t.Fatalf("after the trigger returned: parent=%v probe=%v inner=%v, want all three expired (this Go version no longer registers derived contexts through AfterFunc; the S18 deadline tests need another trigger)",
			ctx.Err(), probe.Err(), inner.Err())
	}
	if released.Err() != context.Canceled {
		t.Fatalf("released context: %v", released.Err())
	}
}

// #336 S18, batch-8 re-check: a resumed ownership check allows the rewrite while the
// budget is still live, and the real deadline passes before the row is committed. The
// row is not rewritten, so its checkpoint must survive: it was dropped (and for row 1 the
// whole cursor was removed), which made the next mount start the ownership scan from
// nothing again. The finished scan is saved instead, as an interrupted one is. The next
// mount resumes from it and revalidates ownership on the live mount before it rewrites.
func TestS18DeadlineBetweenOwnershipCheckAndCommitKeepsTheCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name      string
		candidate int // Track id of the row to repair
		newOwner  int // Track id of a row that comes to own the file before the next mount (0: none)
	}{
		{"row-1", 1, 0},
		{"row-5-after-a-clean-row", 5, 0},
		{"row-1-owner-appears-before-the-next-mount", 1, 2500},
		// Only mount 2 reached row 6000. Mount 3 scans nothing behind the saved
		// checkpoint, so its revalidation of the live mount alone can see this owner.
		{"row-1-owner-appears-in-the-tail-only-mount-2-scanned", 1, 6000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, root, db := testlibrary.Create(t)
			music := filepath.Join(root, "Music")
			other := filepath.Join(root, "OtherDir")
			for _, d := range []string{music, other} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			target := filepath.Join(music, "Evening Recording.mp3")
			if err := os.WriteFile(target, []byte("A"), 0o644); err != nil {
				t.Fatal(err)
			}
			stamp := time.Unix(1700000000, 0)
			if err := os.Chtimes(target, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(other, "LinkAlias.mp3")
			if tc.newOwner != 0 {
				if err := os.Symlink(target, alias); err != nil {
					t.Skipf("symlinks unavailable on this file system: %v", err)
				}
				if err := os.Remove(alias); err != nil {
					t.Fatal(err)
				}
			}
			if tc.candidate > 1 {
				if err := os.WriteFile(filepath.Join(music, "Clean.mp3"), []byte("C"), 0o644); err != nil {
					t.Fatal(err)
				}
				r2Insert(t, db, 1, "Clean.mp3")
			}
			const stale = "../Music/Evening Recording?.mp3"
			r2Insert(t, db, tc.candidate, "Evening Recording?.mp3")
			r2Insert(t, db, tc.candidate+1, "Filler.mp3")
			// One of rows 2500 and 6000 names a file that does not exist during mounts 1
			// and 2: the row that may come to own the candidate's file afterwards. The
			// library takes track ids in ascending order only.
			aliasRow := 2500
			if tc.newOwner == 6000 {
				aliasRow = 6000
			}
			for _, id := range []int{2500, 6000} {
				if id != aliasRow {
					r2Insert(t, db, id, "Later.mp3")
					continue
				}
				if _, err := db.Exec(`INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(?,'../OtherDir/LinkAlias.mp3','LinkAlias.mp3',1,0)`, id); err != nil {
					t.Fatal(err)
				}
			}

			// Mount 1 stops inside the ownership scan and saves its checkpoint.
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
			checkpoint, err := os.ReadFile(cleanProbeCursorPath(root))
			if err != nil || !bytes.Contains(checkpoint, []byte("owner_")) {
				t.Fatalf("mount 1 saved no ownership checkpoint: %q %v", checkpoint, err)
			}

			// Mount 2: the ownership check passes inside the budget; the real deadline
			// passes at the boundary under test, before the commit.
			{
				ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
				reached := 0
				ownershipBeforeResumeCommitHook = func() {
					reached++
					<-ctx.Done()
				}
				var r Report
				left, err := normalizeTrackPaths(ctx, db, root, &r)
				ownershipBeforeResumeCommitHook = nil
				cancel()
				if reached != 1 {
					t.Fatalf("mount 2 reached the commit of a resumed row %d times, want once (err=%v)", reached, err)
				}
				if got := r2Saved(t, db, tc.candidate); err != nil || r.PathsNormalized != 0 || left <= 0 || got != stale {
					t.Fatalf("mount 2 did not defer: err=%v fixed=%d left=%d path=%q", err, r.PathsNormalized, left, got)
				}
				after, err := os.ReadFile(cleanProbeCursorPath(root))
				if err != nil {
					t.Fatalf("mount 2 dropped the saved cursor: %v", err)
				}
				// Nothing was committed, so the cursor has not moved; the checkpoint is
				// still this row's, and it is the finished scan: the tail row 6000,
				// which only mount 2 reached, is inside its bounds.
				lastID := bytes.Fields(checkpoint)[1]
				for _, want := range []string{string(lastID) + " ", fmt.Sprintf("owner_track=%d ", tc.candidate), "owner_local_max=6000"} {
					if !bytes.Contains(after, []byte(want)) {
						t.Fatalf("mount 2 lost the checkpoint of the row it could not commit (no %q):\n before %q\n after  %q", want, checkpoint, after)
					}
				}
			}

			if tc.newOwner != 0 {
				// Without touching m.db or the file's size and mtime, that row now owns it.
				if err := os.Symlink(filepath.Join("..", "Music", "Evening Recording.mp3"), alias); err != nil {
					t.Fatal(err)
				}
			}

			// Mount 3 uses the kept checkpoint, but only after looking at the live mount.
			{
				var r Report
				left, err := normalizeTrackPaths(context.Background(), db, root, &r)
				got := r2Saved(t, db, tc.candidate)
				if tc.newOwner != 0 {
					if err != nil || r.PathsNormalized != 0 || left != 0 || got != stale {
						t.Fatalf("mount 3 rewrote a row whose file row %d owns by now: err=%v fixed=%d left=%d path=%q", tc.newOwner, err, r.PathsNormalized, left, got)
					}
					return
				}
				if err != nil || r.PathsNormalized != 1 || left != 0 || got != "../Music/Evening Recording.mp3" {
					t.Fatalf("mount 3 did not repair the row: err=%v fixed=%d left=%d path=%q", err, r.PathsNormalized, left, got)
				}
				if _, err := os.Lstat(cleanProbeCursorPath(root)); !os.IsNotExist(err) {
					t.Fatalf("cursor not removed after completion: %v", err)
				}
			}
		})
	}
}
