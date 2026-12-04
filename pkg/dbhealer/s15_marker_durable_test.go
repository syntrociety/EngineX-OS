package dbhealer

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// #336 S15, batch-8 re-check: the one-shot .recover-playlists marker was unlinked and the
// Database2 directory could then not be opened or synced (EIO). Both errors were dropped,
// so the mount reported the recovery complete while a power cut could still bring the
// marker back and run the recovery again over a later intentional demotion. The mount now
// fails, and its report keeps the committed m.db work apart from the marker's state.
func TestS15MarkerRemovalMustBeDurable(t *testing.T) {
	for _, fullHeal := range []bool{false, true} {
		for _, failing := range []string{"open", "sync"} {
			name := "data_only_" + failing
			if fullHeal {
				name = "full_heal_" + failing
			}
			t.Run(name, func(t *testing.T) {
				dbPath, mount := seedStrippedDesktop500Library(t)
				marker := RecoverPlaylistsMarkerPath(mount)
				if err := os.WriteFile(marker, []byte("recover\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				dir := filepath.Dir(marker)
				realSync := syncRecoverMarkerDir
				t.Cleanup(func() { syncRecoverMarkerDir = realSync })
				calls := 0
				syncRecoverMarkerDir = func(d string) error {
					if filepath.Clean(d) != dir {
						return realSync(d)
					}
					calls++
					if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("the directory was synced before the marker was unlinked: %v", err)
					}
					return &os.PathError{Op: failing, Path: d, Err: syscall.EIO}
				}

				var (
					r   Report
					err error
				)
				if fullHeal {
					r, err = HealMount(mount, 0)
				} else {
					r, err = HealMountDataOnly(mount, 0)
				}
				if calls != 1 {
					t.Fatalf("Database2 was synced %d times after the unlink, want once", calls)
				}
				if err == nil || r.Healthy {
					t.Fatalf("the marker's removal is not durable, but the mount reported success: healthy=%v err=%v", r.Healthy, err)
				}
				if !errors.Is(err, errRecoverMarkerNotDurable) || !errors.Is(err, syscall.EIO) {
					t.Fatalf("error does not name the marker and the cause: %v", err)
				}
				// What m.db got is reported apart from the marker: it is committed.
				restored := map[int64][2]int{
					1: {1, 1}, 2: {1, 1}, 3: {1, 1}, 4: {1, 1},
					5: {0, 0}, 6: {0, 0}, 7: {0, 0}, 8: {0, 0},
				}
				assertPlaylistFlags(t, dbPath, restored, 4)
				if r.PlaylistsPersisted != 4 {
					t.Fatalf("the report lost the committed recovery: playlists_persisted=%d, want 4", r.PlaylistsPersisted)
				}
				said := false
				for _, w := range r.Warnings {
					if strings.Contains(w, "m.db is committed (4 playlists restored)") && strings.Contains(w, RecoverPlaylistsMarker) {
						said = true
					}
				}
				if !said {
					t.Fatalf("no warning tells the committed recovery from the marker's state: %q", r.Warnings)
				}

				// A later mount on a directory that syncs has nothing left to do.
				syncRecoverMarkerDir = realSync
				r2, err := HealMountDataOnly(mount, 0)
				if err != nil || !r2.Healthy || r2.PlaylistsPersisted != 0 {
					t.Fatalf("next mount: healthy=%v playlists_persisted=%d err=%v", r2.Healthy, r2.PlaylistsPersisted, err)
				}
				assertPlaylistFlags(t, dbPath, restored, 4)
			})
		}
	}
}

// The real directory sync reports a directory it cannot open, and succeeds on one it can.
func TestS15RecoverMarkerDirSyncReportsErrors(t *testing.T) {
	dir := t.TempDir()
	if err := syncRecoverMarkerDir(dir); err != nil {
		t.Fatalf("sync of an existing directory: %v", err)
	}
	if err := syncRecoverMarkerDir(filepath.Join(dir, "gone")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sync of a missing directory: %v, want a not-exist error", err)
	}
}
