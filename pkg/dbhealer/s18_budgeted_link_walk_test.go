package dbhealer

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
)

// #336 S18 (S18-1): on link-capable filesystems (ext4, HFS+, FUSE/lklfuse), active
// ownership link walks must never trigger idleCapExceeded() and starve a budgeted mount
// repair. The reviewer's 50,000-track ext4 case with 20 scattered broken tracks must
// repair all 20 on Mount 1 and finish in at most 2 inserts under a 15 s mount budget.

func seedLargeLinkFSBenchMount(t *testing.T, totalTracks, dirs int, brokenIDs map[int]bool, symlinkOwned map[int]int) string {
	t.Helper()
	_, root, db := testlibrary.Create(t)
	if !mountSupportsLinksOrSymlinks(root) {
		t.Skip("requires a link-capable filesystem (ext4/HFS+/FUSE)")
	}
	music := filepath.Join(root, "Music")
	for d := 0; d < dirs; d++ {
		if err := os.MkdirAll(filepath.Join(music, fmt.Sprintf("d%02d", d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	linkDir := filepath.Join(music, "Links")
	if len(symlinkOwned) > 0 {
		if err := os.MkdirAll(linkDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(?,?,?,?,0)`)
	if err != nil {
		t.Fatal(err)
	}
	for id := 1; id <= totalTracks; id++ {
		d := (id - 1) % dirs
		base := fmt.Sprintf("track-%05d.mp3", id)
		diskBase := base
		dbBase := base
		if brokenIDs[id] {
			diskBase = fmt.Sprintf("track_%05d.mp3", id)
			dbBase = fmt.Sprintf("track?%05d.mp3", id)
		}
		var relPath string
		if ownerFor, isOwner := symlinkOwned[id]; isOwner {
			ownerDir := (ownerFor - 1) % dirs
			targetRel := filepath.Join("..", fmt.Sprintf("d%02d", ownerDir), fmt.Sprintf("track_%05d.mp3", ownerFor))
			linkName := fmt.Sprintf("link-%05d.mp3", id)
			if serr := os.Symlink(targetRel, filepath.Join(linkDir, linkName)); serr != nil {
				t.Skipf("symlinks unavailable: %v", serr)
			}
			relPath = "../Music/Links/" + linkName
			dbBase = linkName
		} else {
			full := filepath.Join(music, fmt.Sprintf("d%02d", d), diskBase)
			if werr := os.WriteFile(full, []byte("a"), 0o644); werr != nil {
				t.Fatal(werr)
			}
			relPath = fmt.Sprintf("../Music/d%02d/%s", d, dbBase)
		}
		if _, eerr := stmt.Exec(id, relPath, dbBase, 1); eerr != nil {
			t.Fatal(eerr)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestS18LinkWalkDoesNotStarveBudgetedMountRepair(t *testing.T) {
	t.Run("50000-track-scattered-20", func(t *testing.T) {
		total := 50000
		wantBroken := 20
		budget := 15 * time.Second
		maxInserts := 2
		maxLoop := 14
		if s18RaceDetector {
			// Under -race, Go's race detector slows Lstat and pure-Go SQLite ~10x;
			// 12,000 rows with 6 scattered broken tracks still exceeds cleanPathProbeCap
			// on candidate 1 (> 500 ms) so cc331b35 starves to 1 track/insert,
			// while keeping pkg/dbhealer -race well within Go's default 10 m timeout.
			total = 12000
			wantBroken = 6
			budget = 60 * time.Second
			maxInserts = 6
			maxLoop = 8
		}
		broken := make(map[int]bool, wantBroken)
		for i := 0; i < wantBroken; i++ {
			broken[50+i*100] = true
		}
		root := seedLargeLinkFSBenchMount(t, total, 50, broken, nil)

		var mount1Fixed int
		var inserts int
		for inserts = 1; inserts <= maxLoop; inserts++ {
			ctx, cancel := context.WithTimeout(context.Background(), budget)
			t0 := time.Now()
			r, err := HealMountDataOnlyContext(ctx, root, 0)
			elapsed := time.Since(t0)
			cancel()
			if err != nil || !r.Healthy {
				t.Fatalf("insert %d failed: healthy=%v err=%v", inserts, r.Healthy, err)
			}
			_, curErr := os.Stat(cleanProbeCursorPath(root))
			t.Logf("insert %d: elapsed=%s fixed=%d cursor=%t reanalysis=%d", inserts, elapsed, r.PathsNormalized, curErr == nil, r.ReanalysisPending)
			if inserts == 1 {
				mount1Fixed = r.PathsNormalized
			}
			if os.IsNotExist(curErr) && r.ReanalysisPending > 0 {
				break
			}
		}

		dbPath := filepath.Join(root, "Engine Library", "Database2", "m.db")
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for id := range broken {
			d := (id - 1) % 50
			want := fmt.Sprintf("../Music/d%02d/track_%05d.mp3", d, id)
			if got := r2Saved(t, db, id); got != want {
				t.Fatalf("track %d=%q, want %q", id, got, want)
			}
		}
		if mount1Fixed != wantBroken {
			t.Fatalf("mount 1 repaired %d/%d scattered broken tracks (finished in %d inserts); link walk starved budgeted repair",
				mount1Fixed, wantBroken, inserts)
		}
		if inserts > maxInserts {
			t.Fatalf("finished in %d inserts (mount 1 fixed %d/%d), want <= %d inserts",
				inserts, mount1Fixed, wantBroken, maxInserts)
		}
	})

	t.Run("symlink-owned-candidates-before-repairable", func(t *testing.T) {
		total := 25000
		ownedIDs := []int{10, 20, 30, 40, 50, 60, 70, 80}
		repairable := []int{200, 300, 400, 500, 600, 700, 800, 900, 1000, 1100}
		budget := 15 * time.Second
		if s18RaceDetector {
			total = 8000
			ownedIDs = []int{10, 20, 30, 40}
			repairable = []int{200, 300, 400, 500}
			budget = 60 * time.Second
		}
		broken := make(map[int]bool, len(ownedIDs)+len(repairable))
		symlinkOwned := make(map[int]int, len(ownedIDs))
		for _, id := range ownedIDs {
			broken[id] = true
			symlinkOwned[id+1] = id
		}
		for _, id := range repairable {
			broken[id] = true
		}
		root := seedLargeLinkFSBenchMount(t, total, 20, broken, symlinkOwned)

		ctx, cancel := context.WithTimeout(context.Background(), budget)
		r, err := HealMountDataOnlyContext(ctx, root, 0)
		cancel()
		if err != nil || !r.Healthy {
			t.Fatalf("mount 1 failed: healthy=%v err=%v", r.Healthy, err)
		}
		if r.PathsNormalized != len(repairable) {
			t.Fatalf("mount 1 repaired %d/%d tracks after symlink-owned candidates; idle cap starved repairs",
				r.PathsNormalized, len(repairable))
		}
		dbPath := filepath.Join(root, "Engine Library", "Database2", "m.db")
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, id := range ownedIDs {
			d := (id - 1) % 20
			wantStale := fmt.Sprintf("../Music/d%02d/track?%05d.mp3", d, id)
			if got := r2Saved(t, db, id); got != wantStale {
				t.Fatalf("symlink-owned track %d was wrongly rewritten to %q", id, got)
			}
		}
		for _, id := range repairable {
			d := (id - 1) % 20
			want := fmt.Sprintf("../Music/d%02d/track_%05d.mp3", d, id)
			if got := r2Saved(t, db, id); got != want {
				t.Fatalf("repairable track %d=%q, want %q", id, got, want)
			}
		}
	})
}
