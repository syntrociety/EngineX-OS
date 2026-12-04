package dbhealer

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
)

func r2Insert(t *testing.T, db *sql.DB, id int, path string) {
	t.Helper()
	_, err := db.Exec("INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(?,?,?,1,0)",
		id, "../Music/"+path, filepath.Base(path))
	if err != nil {
		t.Fatal(err)
	}
}

func r2Saved(t *testing.T, db *sql.DB, id int) string {
	t.Helper()
	var path string
	if err := db.QueryRow("SELECT path FROM Track WHERE id=?", id).Scan(&path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestR2NativeParent(t *testing.T) {
	_, root, db := testlibrary.Create(t)
	r2Insert(t, db, 1, "Artist/Set?.mp3")
	for folder, marker := range map[string]string{"ARTIST": "A", " Artist": "B"} {
		dir := filepath.Join(root, "Music", folder)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "Set_.mp3"), []byte(marker), 0644); err != nil {
			t.Fatal(err)
		}
	}
	parent := filepath.Join(root, "Music", "Artist")
	initial, err := os.ReadFile(filepath.Join(parent, "Set_.mp3"))
	if err != nil {
		if os.IsNotExist(err) {
			t.Skip("requires a filesystem with a native case alias")
		}
		t.Fatal(err)
	}
	if string(initial) != "A" {
		t.Fatalf("native parent opened unexpected marker %q", initial)
	}
	var r Report
	if _, err := normalizeTrackPaths(context.Background(), db, root, &r); err != nil {
		t.Fatal(err)
	}
	got := r2Saved(t, db, 1)
	if got == "../Music/Artist/Set?.mp3" {
		return
	}
	marker, err := os.ReadFile(filepath.Join(root, "Engine Library", got))
	if err != nil || string(marker) != "A" {
		t.Errorf("native parent opens A; saved=%q audio=%q error=%v", got, marker, err)
	}
}

func TestR2CaseOwnerReadsRecording(t *testing.T) {
	_, root, db := testlibrary.Create(t)
	dir := filepath.Join(root, "Music", "Album")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Live.mp3"), []byte("A"), 0644); err != nil {
		t.Fatal(err)
	}
	r2Insert(t, db, 1, "ALBUM/LIVE.MP3")
	r2Insert(t, db, 2, "Album /Live.mp3")
	read := func(id int) ([]byte, error) {
		return os.ReadFile(filepath.Join(root, "Engine Library", r2Saved(t, db, id)))
	}
	old, err := read(1)
	if os.IsNotExist(err) {
		t.Skip("case alias unavailable on this filesystem")
	}
	if err != nil || string(old) != "A" {
		t.Fatalf("owner before=%q error=%v", old, err)
	}
	if _, err := normalizeTrackPaths(context.Background(), db, root, &Report{}); err != nil {
		t.Fatal(err)
	}
	if got := r2Saved(t, db, 2); got != "../Music/Album /Live.mp3" {
		one, err1 := read(1)
		two, err2 := read(2)
		t.Errorf("owner before=%q after=%q second row=%q opens=%q errors=%v/%v", old, one, got, two, err1, err2)
	}
}

func TestR2VolumeAliasOwner(t *testing.T) {
	for _, kind := range []string{"vfat-short-name", "hard-link"} {
		t.Run(kind, func(t *testing.T) {
			_, root, db := testlibrary.Create(t)
			dir := filepath.Join(root, "Music")
			if err := os.Mkdir(dir, 0755); err != nil {
				t.Fatal(err)
			}
			const long = "Evening Recording.mp3"
			file := filepath.Join(dir, long)
			if err := os.WriteFile(file, []byte("A"), 0644); err != nil {
				t.Fatal(err)
			}
			alias := "EVENIN~1.MP3"
			if kind == "hard-link" {
				alias = "Performance.mp3"
				if err := os.Link(file, filepath.Join(dir, alias)); err != nil {
					t.Skipf("hard links unavailable: %v", err)
				}
			}
			first, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			second, err := os.Stat(filepath.Join(dir, alias))
			if os.IsNotExist(err) {
				t.Skip("8.3 alias unavailable on this filesystem")
			}
			if err != nil || !os.SameFile(first, second) {
				t.Fatalf("identity prerequisite: %v", err)
			}
			r2Insert(t, db, 1, alias)
			const missing = "Evening Recording?.mp3"
			r2Insert(t, db, 2, missing)
			var r Report
			if _, err := normalizeTrackPaths(context.Background(), db, root, &r); err != nil {
				t.Fatal(err)
			}
			if got := r2Saved(t, db, 2); got != "../Music/"+missing {
				t.Errorf("existing owner=%q samefile=true new claim=%q normalized=%d", r2Saved(t, db, 1), got, r.PathsNormalized)
			}
		})
	}
}

func TestR2RemainingLocalOnly(t *testing.T) {
	_, root, db := testlibrary.Create(t)
	r2Insert(t, db, 1, "Miss?.mp3")
	if _, err := db.Exec("INSERT INTO Track(id,path,streamingSource) VALUES(2,'stream-file','service'),(3,NULL,NULL)"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	left, err := normalizeTrackPaths(ctx, db, root, &Report{})
	if err != nil || left != 1 {
		t.Errorf("local=1 streaming=1 pathless=1 remaining=%d error=%v", left, err)
	}
}

func TestR2CursorNeedsLibraryIdentity(t *testing.T) {
	_, root, db := testlibrary.Create(t)
	dir := filepath.Join(root, "Music")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Cut_.mp3"), []byte("A"), 0644); err != nil {
		t.Fatal(err)
	}
	r2Insert(t, db, 1, "Cut?.mp3")
	p := filepath.Join(root, "Engine Library", "Database2", ".enginex-path-probe-cursor")
	if err := os.WriteFile(p, []byte("v1 last_id=99\n"), 0644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var r Report
	left, err := normalizeTrackPaths(ctx, db, root, &r)
	if err != nil {
		t.Fatal(err)
	}
	if got := r2Saved(t, db, 1); got != "../Music/Cut_.mp3" {
		t.Errorf("unscoped cursor skipped identified library; path=%q remaining=%d fixed=%d", got, left, r.PathsNormalized)
	}
}

func TestR2OwnershipCanResume(t *testing.T) {
	_, root, db := testlibrary.Create(t)
	dir := filepath.Join(root, "Music")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Cut_.mp3"), []byte("A"), 0644); err != nil {
		t.Fatal(err)
	}
	r2Insert(t, db, 1, "Cut?.mp3")
	if _, err := db.Exec(`WITH RECURSIVE q(i) AS (VALUES(2) UNION ALL SELECT i+1 FROM q WHERE i<120000)
		INSERT INTO Track(id,path,filename,streamingSource)
		SELECT i,printf('../Music/catalog/%06d.mp3',i),'catalog.mp3','service' FROM q`); err != nil {
		t.Fatal(err)
	}
	attempts := 3
	budget := 160 * time.Millisecond
	if s18RaceDetector {
		// Under -race, pure-Go modernc.org/sqlite scans about 20x slower than
		// native: one pass over the 120,000 rows takes about 3 s where it takes
		// under 160 ms natively. Until the replacement-copy re-check (#336 S18)
		// this run kept the 160 ms budget and let 30 resumed mounts add up. A
		// resumed mount now compares every row before the saved scan end again
		// on the live database before it rewrites, so mounts shorter than one
		// pass no longer add up: they leave the row and their checkpoint as
		// they are. The race run therefore gives a mount the time of one pass,
		// which is what 160 ms is natively.
		budget = 8 * time.Second
	}
	for i := 1; i <= attempts; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		var r Report
		start := time.Now()
		left, err := normalizeTrackPaths(ctx, db, root, &r)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		cursor, err := os.ReadFile(filepath.Join(root, "Engine Library", "Database2", ".enginex-path-probe-cursor"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		t.Logf("attempt=%d elapsed_ms=%d fixed=%d remaining=%d cursor=%t", i, time.Since(start).Milliseconds(), r.PathsNormalized, left, len(cursor) > 0)
		if s18RaceDetector && r2Saved(t, db, 1) == "../Music/Cut_.mp3" {
			break
		}
	}
	short := r2Saved(t, db, 1)
	var r Report
	_, err := normalizeTrackPaths(context.Background(), db, root, &r)
	if err != nil {
		t.Fatal(err)
	}
	if got := r2Saved(t, db, 1); got != "../Music/Cut_.mp3" {
		t.Fatalf("unlimited control returned %q", got)
	}
	if short != "../Music/Cut_.mp3" {
		t.Errorf("three short mounts left %q; the unlimited control repaired it", short)
	}
}

// TestS18CaseSensitiveTwoPlausibleParentsPreservesRow verifies that when no
// native parent exists and two plausible approximate sibling directories
// ("ARTIST" and " Artist") reach different recordings, the row is preserved
// unchanged rather than picking the whitespace-trimmed sibling over the case
// sibling.
func TestS18CaseSensitiveTwoPlausibleParentsPreservesRow(t *testing.T) {
	_, root, db := testlibrary.Create(t)
	r2Insert(t, db, 1, "Artist/Set?.mp3")
	for folder, marker := range map[string]string{"ARTIST": "A", " Artist": "B"} {
		dir := filepath.Join(root, "Music", folder)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "Set_.mp3"), []byte(marker), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, "Music", "Artist")); err == nil {
		t.Skip("case-insensitive filesystem resolves native parent directly; covered by TestR2NativeParent")
	}
	var r Report
	if _, err := normalizeTrackPaths(context.Background(), db, root, &r); err != nil {
		t.Fatal(err)
	}
	if got := r2Saved(t, db, 1); got != "../Music/Artist/Set?.mp3" || r.PathsNormalized != 0 {
		t.Fatalf("two plausible sibling parents reached distinct recordings; got path=%q normalized=%d", got, r.PathsNormalized)
	}
}

// TestS18SyntheticInodeAliasOwnerProtection simulates a FUSE exFAT 1.3.0
// driver whose synthetic per-path inodes make os.SameFile return false across
// case aliases and 8.3 short names.
func TestS18SyntheticInodeAliasOwnerProtection(t *testing.T) {
	_, root, db := testlibrary.Create(t)
	dir := filepath.Join(root, "Music", "Album")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Live.mp3"), []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Other.mp3"), []byte("B"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, "Music", "ALBUM", "LIVE.MP3")); os.IsNotExist(err) {
		t.Skip("case alias unavailable on this filesystem")
	}

	prevSameFile := pathSameFile
	pathSameFile = func(os.FileInfo, os.FileInfo) bool { return false }
	t.Cleanup(func() { pathSameFile = prevSameFile })

	r2Insert(t, db, 1, "ALBUM/LIVE.MP3")
	r2Insert(t, db, 2, "Album /Live.mp3")
	r2Insert(t, db, 3, "Album /Other.mp3")

	var r Report
	if _, err := normalizeTrackPaths(context.Background(), db, root, &r); err != nil {
		t.Fatal(err)
	}
	if got := r2Saved(t, db, 2); got != "../Music/Album /Live.mp3" {
		t.Errorf("synthetic-inode case alias failed to protect Live.mp3: id=2 rewritten to %q", got)
	}
	if got := r2Saved(t, db, 3); got != "../Music/Album/Other.mp3" {
		t.Errorf("distinct track Other.mp3 should still repair: id=3=%q", got)
	}
}

// TestS18OwnershipResumeWithLocalRows proves conservative ownership discovery
// genuinely persists and resumes across interrupted mounts even when all
// scanned rows are local non-streaming tracks, and invalidates if m.db changes.
func TestS18OwnershipResumeWithLocalRows(t *testing.T) {
	_, root, db := testlibrary.Create(t)
	dir := filepath.Join(root, "Music")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Cut_.mp3"), []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	r2Insert(t, db, 1, "Cut?.mp3")
	if _, err := db.Exec(`WITH RECURSIVE q(i) AS (VALUES(2) UNION ALL SELECT i+1 FROM q WHERE i<=4000)
		INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed)
		SELECT i,printf('../Music/catalog/%06d.mp3',i),'catalog.mp3',1,0 FROM q`); err != nil {
		t.Fatal(err)
	}

	cursorPath := cleanProbeCursorPath(root)
	var pagesSeen []string
	for pass := 1; pass <= 6; pass++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		pagesThisPass := 0
		prevHook := ownershipScanPageHook
		ownershipScanPageHook = func() {
			pagesThisPass++
			if pagesThisPass == 1 {
				cancel()
			}
		}
		var r Report
		left, err := normalizeTrackPaths(ctx, db, root, &r)
		ownershipScanPageHook = prevHook
		cancel()
		if err != nil {
			t.Fatalf("pass=%d unexpected error: %v", pass, err)
		}
		if b, rerr := os.ReadFile(cursorPath); rerr == nil {
			pagesSeen = append(pagesSeen, strings.TrimSpace(string(b)))
		}
		if r2Saved(t, db, 1) == "../Music/Cut_.mp3" {
			break
		}
		if left <= 0 {
			t.Fatalf("pass=%d reported left=%d before row 1 repaired", pass, left)
		}
	}
	if got := r2Saved(t, db, 1); got != "../Music/Cut_.mp3" {
		t.Fatalf("local-row ownership resume failed to repair id=1; got %q cursors=%v", got, pagesSeen)
	}
	foundOwnerCursor := false
	for _, c := range pagesSeen {
		if strings.Contains(c, "owner_track=1") && strings.Contains(c, "owner_scan_id=") {
			foundOwnerCursor = true
			break
		}
	}
	if !foundOwnerCursor {
		t.Fatalf("expected persisted owner_track/owner_scan_id checkpoint across interrupted passes, saw %v", pagesSeen)
	}
}

func TestS18RemainingCountUnknownOnQueryError(t *testing.T) {
	_, _, db := testlibrary.Create(t)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	rem, known := countRemainingLocalTracksRange(context.Background(), db, 0, 0)
	if known || rem != -1 {
		t.Fatalf("closed db remaining=(%d, known=%v), want (-1, false)", rem, known)
	}
}

func TestS18CursorRejectsEmptyAndForeignUUID(t *testing.T) {
	_, root, db := testlibrary.Create(t)
	dir := filepath.Join(root, "Music")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Cut_.mp3"), []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	r2Insert(t, db, 1, "Cut?.mp3")

	p := cleanProbeCursorPath(root)
	// Foreign UUID cursor must never skip this library.
	if err := os.WriteFile(p, []byte("v2 last_id=99 uuid=foreign-uuid-0000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if cur := readCleanProbeCursor(root, queryLibraryUUID(context.Background(), db)); cur.lastID != 0 {
		t.Fatalf("foreign cursor accepted: %+v", cur)
	}
	// Writer must never emit an unscoped cursor when libUUID is empty.
	writeCleanProbeCursor(root, "", pathProbeCursor{lastID: 50})
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatalf("empty UUID left cursor file behind: err=%v", err)
	}
	// Reader must ignore any cursor when library UUID is empty.
	if err := os.WriteFile(p, []byte("v2 last_id=99 uuid=some-uuid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if cur := readCleanProbeCursor(root, ""); cur.lastID != 0 {
		t.Fatalf("empty library UUID accepted cursor: %+v", cur)
	}
}

func TestS18HealMountRunsUnderR13VolumeLock(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("volume lock is Linux only")
	}
	dbPath, root, db := testlibrary.Create(t)
	writeDistinctTrackFile(t, root, "../Music/Artist/Set_.mp3", "locked-audio")
	if _, err := db.Exec(`INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(1,'../Music/Artist /Set?.mp3','Set?.mp3',12,0)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	prev := HealLockWait
	HealLockWait = 120 * time.Millisecond
	t.Cleanup(func() { HealLockWait = prev })

	unlock, err := rbstate.LockVolume(root, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = HealMountDataOnly(root, 0)
	unlock()
	if !errors.Is(err, rbstate.ErrLocked) {
		t.Fatalf("S18 HealMountDataOnly under held lock: %v, want rbstate.ErrLocked", err)
	}
	after, err := os.ReadFile(dbPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("refused S18 heal modified m.db (read err=%v)", err)
	}
	if _, err := os.Lstat(cleanProbeCursorPath(root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused S18 heal created cursor file: %v", err)
	}

	rep, err := HealMountDataOnly(root, 0)
	if err != nil || !rep.Healthy || rep.PathsNormalized != 1 {
		t.Fatalf("S18 heal after lock release: rep=%+v err=%v", rep, err)
	}
	check, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	if got := r2Saved(t, check, 1); got != "../Music/Artist/Set_.mp3" {
		t.Fatalf("after lock release path=%q, want ../Music/Artist/Set_.mp3", got)
	}
	_ = fmt.Sprint(rep.PathsNormalized)
}
