package dbhealer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #336 S4-A: If another library copy is swapped into livePath after verifyCopiedSnapshot
// and os.Rename(tmpDB, genPath) succeed, while syncDirFn or writeSnapshotManifestAtomic
// is publishing the verified generation, the mount must be deferred rather than reported
// ready over the swapped-in file. Because the verified generation was already captured from
// the pre-swap library (and any confirmed-deletion fence recorded in newManifest remains
// valid for it), the next mount restores from that generation without resurrecting prior
// deleted tracks.
func TestS4ReplacementDuringSnapshotManifestPublishIsDeferredAndRestoredNextMount(t *testing.T) {
	scenarios := []struct {
		name         string
		prepareLive  func(t *testing.T, mount, livePath string)
		wantTracks   int
		wantMinGen   uint64
		wantFenceSet bool
	}{
		{
			name: "without-prior-deletion",
			prepareLive: func(t *testing.T, _, livePath string) {
				t.Helper()
				s4Tx(t, livePath, "UPDATE Track SET title='edited before publish' WHERE id=1")
			},
			wantTracks:   30,
			wantMinGen:   0,
			wantFenceSet: false,
		},
		{
			name: "after-confirmed-one-track-deletion",
			prepareLive: func(t *testing.T, mount, livePath string) {
				t.Helper()
				s4Tx(t, livePath,
					"DELETE FROM PlaylistEntity WHERE trackId=30",
					"DELETE FROM PerformanceData WHERE trackId=30",
					"DELETE FROM Track WHERE id=30",
				)
				if err := os.Remove(filepath.Join(mount, "Music", "track-30.mp3")); err != nil {
					t.Fatal(err)
				}
			},
			wantTracks:   29,
			wantMinGen:   2,
			wantFenceSet: true,
		},
	}

	callers := []struct {
		name string
		run  func(mount string) (Report, error)
	}{
		{
			name: "in-the-mount",
			run: func(mount string) (Report, error) {
				return HealMountDataOnly(mount, 0)
			},
		},
		{
			name: "published-after-the-mount",
			run: func(mount string) (Report, error) {
				r, err := HealMountWithOptions(context.Background(), mount, MountOptions{
					DataOnly:      true,
					DeferSnapshot: true,
				})
				if err != nil || r.ReadOnly || r.BaseHealDeferred {
					return r, err
				}
				PublishMountSnapshot(context.Background(), mount, &r)
				return r, nil
			},
		},
	}

	for _, sc := range scenarios {
		sc := sc
		t.Run(sc.name, func(t *testing.T) {
			for _, caller := range callers {
				caller := caller
				t.Run(caller.name, func(t *testing.T) {
					mount, path := seedPaddedVerifiedS4Library(t, 30, 4)
					other := makeEmptiedVacuumCopy(t, path)
					sc.prepareLive(t, mount, path)

					realSyncDir := syncDirFn
					defer func() { syncDirFn = realSyncDir }()
					replace, replaced := s4ReplaceOnce(t, other, path)
					gen2Path := filepath.Join(snapshotDir(mount), "m.db.gen-2")
					syncDirFn = func(dir string) error {
						if !*replaced {
							if _, err := os.Stat(gen2Path); err == nil {
								replace()
							}
						}
						return realSyncDir(dir)
					}

					r, err := caller.run(mount)
					syncDirFn = realSyncDir
					if !*replaced {
						t.Fatalf("prerequisite: publish-window swap did not fire for %s", gen2Path)
					}
					tracks, lists, entries := queryCounts(t, path)
					if tracks != 0 || lists != 0 || entries != 0 {
						t.Fatalf("prerequisite: expected swapped emptied DB (0/0/0), got %d/%d/%d", tracks, lists, entries)
					}
					if err != nil || !r.Healthy || !r.BaseHealDeferred || r.RestoredFromBackup ||
						!strings.Contains(r.LibraryCheck, "changed while its snapshot was taken") {
						t.Fatalf("mount reported ready despite publish-window swap: healthy=%v deferred=%v restored=%v check=%q warnings=%q err=%v",
							r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, r.Warnings, err)
					}

					after := s4Manifest(t, mount)
					if after.Current == nil || after.Current.Generation != 2 || int(after.Current.Tracks) != sc.wantTracks {
						t.Fatalf("manifest current mismatch: got %+v, want generation 2 with %d tracks", after.Current, sc.wantTracks)
					}
					if after.MinAutoRestoreGen != sc.wantMinGen || (after.DeletionFenceUUID != "") != sc.wantFenceSet {
						t.Fatalf("manifest fence mismatch: min_auto_restore_gen=%d (want %d) fence=%q (wantSet=%v)",
							after.MinAutoRestoreGen, sc.wantMinGen, after.DeletionFenceUUID, sc.wantFenceSet)
					}
					if _, _, verr := verifyGeneration(context.Background(), mount, *after.Current); verr != nil {
						t.Fatalf("published generation failed verification: %v", verr)
					}

					rNext, err := HealMountDataOnly(mount, 0)
					tracks, lists, entries = queryCounts(t, path)
					if err != nil || !rNext.Healthy || rNext.BaseHealDeferred || !rNext.RestoredFromBackup ||
						tracks != sc.wantTracks || lists != 4 || entries != sc.wantTracks {
						t.Fatalf("next mount did not restore verified gen-2 library (%d/4/%d): got %d/%d/%d healthy=%v deferred=%v restored=%v check=%q err=%v",
							sc.wantTracks, sc.wantTracks, tracks, lists, entries, rNext.Healthy, rNext.BaseHealDeferred, rNext.RestoredFromBackup, rNext.LibraryCheck, err)
					}
				})
			}
		})
	}
}
