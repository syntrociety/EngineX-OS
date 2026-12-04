package dbhealer

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
)

type triggerDeadlineCtx struct {
	deadline time.Time
	done     chan struct{}
	expired  atomic.Bool
	once     sync.Once
	mu       sync.Mutex
	after    map[int]func()
	nextID   int
}

// newTriggerDeadlineCtx returns a context with a deadline and the function that makes it
// pass. When that function returns, every context derived from this one has expired too
// (see AfterFunc), so a hook that calls it knows which side of the deadline the code it
// returns to is on.
func newTriggerDeadlineCtx(budget time.Duration) (*triggerDeadlineCtx, func()) {
	c := &triggerDeadlineCtx{
		deadline: time.Now().Add(budget),
		done:     make(chan struct{}),
		after:    map[int]func(){},
	}
	return c, func() {
		c.once.Do(func() {
			c.mu.Lock()
			c.expired.Store(true)
			derived := c.after
			c.after = nil
			c.mu.Unlock()
			close(c.done)
			for _, expire := range derived {
				expire()
			}
		})
	}
}

// AfterFunc is how package context registers a derived context with a parent that is not
// one of its own types. Without it a derived context (the path sweep's probe context)
// learns of the expiry from a watcher goroutine some time later, and a test that expires
// the deadline inside a hook races the code it returns to.
func (c *triggerDeadlineCtx) AfterFunc(f func()) (stop func() bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.expired.Load() {
		go f()
		return func() bool { return false }
	}
	id := c.nextID
	c.nextID++
	c.after[id] = f
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, waiting := c.after[id]
		delete(c.after, id)
		return waiting
	}
}

func (c *triggerDeadlineCtx) Deadline() (time.Time, bool) { return c.deadline, true }
func (c *triggerDeadlineCtx) Done() <-chan struct{}       { return c.done }
func (c *triggerDeadlineCtx) Err() error {
	if c.expired.Load() {
		return context.DeadlineExceeded
	}
	return nil
}
func (c *triggerDeadlineCtx) Value(any) any { return nil }

func TestBatchS18ReassignedFATShortNameBetweenMounts(t *testing.T) {
	for _, pause := range []bool{false, true} {
		dbPath, root, db := testlibrary.Create(t)
		_ = dbPath
		dir := filepath.Join(root, "Music")
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, "Evening Recording.mp3")
		short1 := filepath.Join(dir, "EVENIN~1.MP3")
		short2 := filepath.Join(dir, "EVENIN~2.MP3")
		if err := os.WriteFile(target, []byte("A"), 0644); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(1700000000, 0)
		if err := os.Chtimes(target, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(short1); err != nil || string(b) != "A" {
			t.Skip("requires a mounted FAT32 volume with 8.3 names")
		}
		if _, err := os.Stat(short2); !os.IsNotExist(err) {
			t.Fatal("initial alias unexpectedly exists")
		}
		r2Insert(t, db, 1, "Evening Recording?.mp3")
		r2Insert(t, db, 2, "EVENIN~2.MP3")
		r2Insert(t, db, 4097, "Later.mp3")
		if pause {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			prev := ownershipScanPageHook
			ownershipScanPageHook = cancel
			var r Report
			_, err := normalizeTrackPaths(ctx, db, root, &r)
			cancel()
			ownershipScanPageHook = prev
			if err != nil {
				t.Fatal(err)
			}
			if _, err = os.Stat(cleanProbeCursorPath(root)); err != nil {
				t.Fatal("cursor checkpoint", err)
			}
		}
		// Rebuilding the directory between mounts changes which 8.3 alias names
		// the recording, without changing its database row, file size or mtime.
		tmp := filepath.Join(dir, "Hold.mp3")
		if err := os.Rename(target, tmp); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "Evening Other.mp3"), []byte("B"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, target); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(target, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(short2); err != nil || string(b) != "A" {
			t.Fatal("FAT alias sequence prerequisite failed")
		}
		var r Report
		if _, err := normalizeTrackPaths(context.Background(), db, root, &r); err != nil {
			t.Fatal(err)
		}
		got := r2Saved(t, db, 1)
		t.Logf("resumed=%v owner 2 opens A; candidate 1 path=%q", pause, got)
		if got != "../Music/Evening Recording?.mp3" {
			t.Errorf("resumed=%v: remount claimed track 2 through its 8.3 alias", pause)
		}
	}
}

// TestS18OwnershipRevalidationDeferralOnDeadline proves that when a resumed
// cross-mount ownership scan exhausts its context/budget during live-mount
// revalidation of earlier rows (id <= afterID), normalizeTrackPaths cleanly
// defers the rewrite without misattributing another track's file — covering
// FAT32 8.3 reassignment, cross-directory hard links and symlinks, clean
// next-mount recovery, and legacy v2 cursors lacking local-row bounds.
func TestS18OwnershipRevalidationDeferralOnDeadline(t *testing.T) {
	t.Run("fat32-reassigned-alias-deadline-defers", func(t *testing.T) {
		_, root, db := testlibrary.Create(t)
		dir := filepath.Join(root, "Music")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, "Evening Recording.mp3")
		short1 := filepath.Join(dir, "EVENIN~1.MP3")
		short2 := filepath.Join(dir, "EVENIN~2.MP3")
		if err := os.WriteFile(target, []byte("A"), 0o644); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(1700000000, 0)
		if err := os.Chtimes(target, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(short1); err != nil || string(b) != "A" {
			t.Skip("requires a mounted FAT32 volume with 8.3 names")
		}
		if _, err := os.Stat(short2); !os.IsNotExist(err) {
			t.Fatal("initial alias unexpectedly exists")
		}

		// Place the future alias owner on revalidation page 2 (id=2500 > 2+2047)
		// and a tail row at id=6000 so Mount 1 checkpoints after scanning 1..4547.
		r2Insert(t, db, 1, "Evening Recording?.mp3")
		r2Insert(t, db, 2, "Filler.mp3")
		r2Insert(t, db, 2500, "EVENIN~2.MP3")
		r2Insert(t, db, 6000, "Later.mp3")

		// Mount 1: advance forward scan past page 1 (1..2048) and page 2
		// (2500..4547), then stop before tail row 6000.
		{
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			pages := 0
			prev := ownershipScanPageHook
			ownershipScanPageHook = func() {
				pages++
				if pages == 2 {
					cancel()
				}
			}
			var r Report
			left, err := normalizeTrackPaths(ctx, db, root, &r)
			ownershipScanPageHook = prev
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			if r.PathsNormalized != 0 || left <= 0 {
				t.Fatalf("mount 1 expected deferred checkpoint: fixed=%d left=%d", r.PathsNormalized, left)
			}
			if _, err := os.Stat(cleanProbeCursorPath(root)); err != nil {
				t.Fatalf("mount 1 missing cursor checkpoint: %v", err)
			}
		}

		// Reassign 8.3 alias between mounts without touching m.db, size, or mtime.
		tmp := filepath.Join(dir, "Hold.mp3")
		if err := os.Rename(target, tmp); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "Evening Other.mp3"), []byte("B"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, target); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(target, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(short2); err != nil || string(b) != "A" {
			t.Fatal("FAT alias sequence prerequisite failed")
		}

		// Mount 2: tail scan finishes id=6000, then mount deadline expires
		// (context.DeadlineExceeded) after page 1 of live revalidation (BEFORE
		// reaching id=2500). Must defer cleanly without misattributing.
		{
			ctx, expire := newTriggerDeadlineCtx(5 * time.Second)
			revalPages := 0
			prevReval := ownershipRevalidatePageHook
			ownershipRevalidatePageHook = func() {
				revalPages++
				if revalPages == 1 {
					expire()
				}
			}
			var r Report
			left, err := normalizeTrackPaths(ctx, db, root, &r)
			ownershipRevalidatePageHook = prevReval
			expire()
			if err != nil {
				t.Fatal(err)
			}
			if revalPages != 1 {
				t.Fatalf("expected revalidation page hook to fire once, got %d", revalPages)
			}
			got := r2Saved(t, db, 1)
			if r.PathsNormalized != 0 || left <= 0 || got != "../Music/Evening Recording?.mp3" {
				t.Fatalf("mount 2 deadline expiry misattributed track 1: fixed=%d left=%d path=%q", r.PathsNormalized, left, got)
			}
			if _, err := os.Stat(cleanProbeCursorPath(root)); err != nil {
				t.Fatalf("mount 2 dropped cursor after deferral: %v", err)
			}
		}

		// Mount 3: unlimited budget completes live revalidation, detects id=2500
		// as the live 8.3 owner, and leaves track 1 untouched.
		{
			var r Report
			left, err := normalizeTrackPaths(context.Background(), db, root, &r)
			if err != nil {
				t.Fatal(err)
			}
			got := r2Saved(t, db, 1)
			if r.PathsNormalized != 0 || left != 0 || got != "../Music/Evening Recording?.mp3" {
				t.Fatalf("mount 3 claimed track 2 through reassigned 8.3 alias: fixed=%d left=%d path=%q", r.PathsNormalized, left, got)
			}
		}
	})

	for _, kind := range []string{"hardlink", "symlink"} {
		t.Run(kind+"-between-mounts-deadline-defers-and-catches", func(t *testing.T) {
			_, root, db := testlibrary.Create(t)
			musicDir := filepath.Join(root, "Music")
			otherDir := filepath.Join(root, "OtherDir")
			if err := os.MkdirAll(musicDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(otherDir, 0o755); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(musicDir, "Evening Recording.mp3")
			if err := os.WriteFile(target, []byte("A"), 0o644); err != nil {
				t.Fatal(err)
			}
			stamp := time.Unix(1700000000, 0)
			if err := os.Chtimes(target, stamp, stamp); err != nil {
				t.Fatal(err)
			}

			probeLink := filepath.Join(otherDir, ".link-probe")
			if kind == "hardlink" {
				if err := os.Link(target, probeLink); err != nil {
					t.Skipf("hard links unavailable on this filesystem: %v", err)
				}
			} else {
				if err := os.Symlink(target, probeLink); err != nil {
					t.Skipf("symlinks unavailable on this filesystem: %v", err)
				}
			}
			_ = os.Remove(probeLink)

			// id=2500 points to a file in OtherDir that does NOT exist on Mount 1.
			r2Insert(t, db, 1, "Evening Recording?.mp3")
			r2Insert(t, db, 2, "Filler.mp3")
			if _, err := db.Exec(`INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(2500,'../OtherDir/LinkAlias.mp3','LinkAlias.mp3',1,0)`); err != nil {
				t.Fatal(err)
			}
			r2Insert(t, db, 6000, "Later.mp3")

			// Mount 1 checkpoints after scanning 1..4547 (before tail id=6000).
			{
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				pages := 0
				prev := ownershipScanPageHook
				ownershipScanPageHook = func() {
					pages++
					if pages == 2 {
						cancel()
					}
				}
				var r Report
				_, err := normalizeTrackPaths(ctx, db, root, &r)
				ownershipScanPageHook = prev
				cancel()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(cleanProbeCursorPath(root)); err != nil {
					t.Fatalf("mount 1 missing cursor checkpoint: %v", err)
				}
			}

			// Create cross-directory hard link or symlink between mounts without
			// changing m.db, file size, or mtime.
			aliasPath := filepath.Join(otherDir, "LinkAlias.mp3")
			if kind == "hardlink" {
				if err := os.Link(target, aliasPath); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Symlink(filepath.Join("..", "Music", "Evening Recording.mp3"), aliasPath); err != nil {
					t.Fatal(err)
				}
			}

			// Mount 2 expires mid-revalidation (after page 1, before id=2500).
			{
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				revalPages := 0
				prevReval := ownershipRevalidatePageHook
				ownershipRevalidatePageHook = func() {
					revalPages++
					if revalPages == 1 {
						cancel()
					}
				}
				var r Report
				left, err := normalizeTrackPaths(ctx, db, root, &r)
				ownershipRevalidatePageHook = prevReval
				cancel()
				if err != nil {
					t.Fatal(err)
				}
				if revalPages != 1 {
					t.Fatalf("expected revalidation page hook to fire once, got %d", revalPages)
				}
				got := r2Saved(t, db, 1)
				if r.PathsNormalized != 0 || left <= 0 || got != "../Music/Evening Recording?.mp3" {
					t.Fatalf("mount 2 deadline expiry misattributed (%s): fixed=%d left=%d path=%q", kind, r.PathsNormalized, left, got)
				}
			}

			// Mount 3 finishes revalidation and rejects the rewrite because id=2500
			// owns the same recording on the live mount.
			{
				var r Report
				left, err := normalizeTrackPaths(context.Background(), db, root, &r)
				if err != nil {
					t.Fatal(err)
				}
				got := r2Saved(t, db, 1)
				if r.PathsNormalized != 0 || left != 0 || got != "../Music/Evening Recording?.mp3" {
					t.Fatalf("mount 3 failed to reject %s owner at id=2500: fixed=%d left=%d path=%q", kind, r.PathsNormalized, left, got)
				}
			}
		})
	}

	t.Run("clean-revalidation-defers-then-heals-on-next-mount", func(t *testing.T) {
		_, root, db := testlibrary.Create(t)
		dir := filepath.Join(root, "Music")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, "Evening Recording.mp3")
		if err := os.WriteFile(target, []byte("A"), 0o644); err != nil {
			t.Fatal(err)
		}
		r2Insert(t, db, 1, "Evening Recording?.mp3")
		r2Insert(t, db, 2, "Filler1.mp3")
		r2Insert(t, db, 2500, "Filler2.mp3")
		r2Insert(t, db, 6000, "Later.mp3")

		// Mount 1 pauses after page 2 (1..4547).
		{
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			pages := 0
			prev := ownershipScanPageHook
			ownershipScanPageHook = func() {
				pages++
				if pages == 2 {
					cancel()
				}
			}
			var r Report
			_, err := normalizeTrackPaths(ctx, db, root, &r)
			ownershipScanPageHook = prev
			cancel()
			if err != nil {
				t.Fatal(err)
			}
		}

		// Mount 2 hits deadline during revalidation -> must defer cleanly and keep cursor.
		{
			ctx, expire := newTriggerDeadlineCtx(5 * time.Second)
			revalPages := 0
			prevReval := ownershipRevalidatePageHook
			ownershipRevalidatePageHook = func() {
				revalPages++
				if revalPages == 1 {
					expire()
				}
			}
			var r Report
			left, err := normalizeTrackPaths(ctx, db, root, &r)
			ownershipRevalidatePageHook = prevReval
			expire()
			if err != nil {
				t.Fatal(err)
			}
			if revalPages != 1 {
				t.Fatalf("expected revalidation page hook to fire once, got %d", revalPages)
			}
			if got := r2Saved(t, db, 1); r.PathsNormalized != 0 || left <= 0 || got != "../Music/Evening Recording?.mp3" {
				t.Fatalf("mount 2 did not defer cleanly: fixed=%d left=%d path=%q", r.PathsNormalized, left, got)
			}
			cursorBytes, err := os.ReadFile(cleanProbeCursorPath(root))
			if err != nil {
				t.Fatalf("mount 2 missing deferred cursor: %v", err)
			}
			if !strings.Contains(string(cursorBytes), "owner_local_min=2") || !strings.Contains(string(cursorBytes), "owner_local_max=6000") {
				t.Fatalf("expected updated local bounds in deferred cursor, got %q", string(cursorBytes))
			}
		}

		// Mount 3 completes live revalidation with no conflicts and heals track 1.
		{
			var r Report
			left, err := normalizeTrackPaths(context.Background(), db, root, &r)
			if err != nil {
				t.Fatal(err)
			}
			got := r2Saved(t, db, 1)
			if r.PathsNormalized != 1 || left != 0 || got != "../Music/Evening Recording.mp3" {
				t.Fatalf("mount 3 failed to heal after clean revalidation: fixed=%d left=%d path=%q", r.PathsNormalized, left, got)
			}
			if _, err := os.Lstat(cleanProbeCursorPath(root)); !os.IsNotExist(err) {
				t.Fatalf("cursor not removed after completion: err=%v", err)
			}
		}
	})

	t.Run("legacy-v2-cursor-without-local-bounds-still-revalidates", func(t *testing.T) {
		_, root, db := testlibrary.Create(t)
		dir := filepath.Join(root, "Music")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, "Evening Recording.mp3")
		if err := os.WriteFile(target, []byte("A"), 0o644); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(dir, "LiveAlias.mp3")
		if err := os.Link(target, alias); err != nil {
			// On filesystems without hard links (e.g. FAT32/exFAT), use a
			// case-variant existing owner in the same directory instead.
			if _, serr := os.Stat(filepath.Join(dir, "EVENING RECORDING.MP3")); serr != nil {
				t.Skipf("neither hard links nor case aliases available: %v", err)
			}
			r2Insert(t, db, 1, "Evening Recording?.mp3")
			r2Insert(t, db, 2, "EVENING RECORDING.MP3")
		} else {
			r2Insert(t, db, 1, "Evening Recording?.mp3")
			r2Insert(t, db, 2, "LiveAlias.mp3")
		}
		r2Insert(t, db, 4097, "Later.mp3")

		st, err := os.Lstat(target)
		if err != nil {
			t.Fatal(err)
		}
		libUUID := queryLibraryUUID(context.Background(), db)
		dbGen := readDBChangeGen(root)
		// Write a pre-fix v2 cursor with no owner_local_min / owner_local_max.
		legacy := fmt.Sprintf("v2 last_id=0 uuid=%s owner_track=1 owner_scan_id=2048 owner_target=%s owner_dup=0 owner_size=%d owner_mtime=%d owner_gen=%s\n",
			libUUID, url.QueryEscape("Music/Evening Recording.mp3"), st.Size(), st.ModTime().UnixNano(), dbGen)
		if err := os.WriteFile(cleanProbeCursorPath(root), []byte(legacy), 0o644); err != nil {
			t.Fatal(err)
		}

		var r Report
		if _, err := normalizeTrackPaths(context.Background(), db, root, &r); err != nil {
			t.Fatal(err)
		}
		if got := r2Saved(t, db, 1); got != "../Music/Evening Recording?.mp3" || r.PathsNormalized != 0 {
			t.Fatalf("legacy v2 cursor bypassed live revalidation: fixed=%d path=%q", r.PathsNormalized, got)
		}
	})
}
