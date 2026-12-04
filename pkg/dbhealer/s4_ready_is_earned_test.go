package dbhealer

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// #336 S4, re-plan after the batch-8 PE re-check. The class behind the findings since
// Round 2: "ready" was the default outcome of a mount, and the changed-library check had
// one result for "compared and fine" and for "could not compare". A mount is ready only
// when the check concluded on the library as it is when the mount decides; every other
// way out is deferred, and the report says so.

func wipeS4Playlists(t *testing.T, path string) {
	t.Helper()
	editS4DB(t, path, "DELETE FROM PlaylistEntity", "DELETE FROM Playlist", "DELETE FROM Track WHERE id>5")
}

// The re-check's first schedule: on a short budget another connection empties the library
// while the track pass runs, after the mount read the header and before the postponed
// check. The check must judge the library as it is then: it is restored on this mount.
func TestS4AWriteDuringTheTrackPassDoesNotEscapeThePostponedCheck(t *testing.T) {
	mount, path := seedVerifiedS4Library(t, 30, 4)
	wiped := false
	reached := takeShortMountPath(t, func() {
		if !wiped {
			wiped = true
			wipeS4Playlists(t, path)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r, err := HealMountDataOnlyContext(ctx, mount, 0)
	if *reached == 0 {
		t.Fatal("the mount did not take the short-budget order, so this test proved nothing")
	}
	tracks, lists, entries := queryCounts(t, path)
	if err != nil || r.Healthy && !r.BaseHealDeferred && (tracks != 30 || lists != 4 || entries != 30) {
		t.Fatalf("a library with %d tracks, %d playlists, %d entries (snapshot: 30/4/30) was reported ready: healthy=%v deferred=%v restored=%v err=%v",
			tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, err)
	}
	if tracks != 30 || lists != 4 || entries != 30 || !r.RestoredFromBackup {
		t.Fatalf("the library was not restored on this mount: %d/%d/%d restored=%v deferred=%v check=%q",
			tracks, lists, entries, r.RestoredFromBackup, r.BaseHealDeferred, r.LibraryCheck)
	}
}

// The same write later, on a normal budget: after the check, at the end of the mount's
// work. The check has passed, but the mount looks at the library once more when it
// decides. It is not ready, the verified snapshot is not replaced by the emptied library,
// and the next mount restores it.
func TestS4ALibraryEmptiedAfterTheCheckIsNotReady(t *testing.T) {
	for _, mode := range []string{"data-only", "full"} {
		t.Run(mode, func(t *testing.T) {
			mount, path := seedVerifiedS4Library(t, 30, 4)
			// The mount has work of its own, so its header no longer is the snapshot's.
			editS4DB(t, path, "UPDATE Track SET title='edited' WHERE id=1")
			wiped := false
			beforeMountDecision = func() {
				if !wiped {
					wiped = true
					wipeS4Playlists(t, path)
				}
			}
			defer func() { beforeMountDecision = nil }()
			heal := HealMountDataOnly
			if mode == "full" {
				heal = HealMount
			}
			r, err := heal(mount, 0)
			if !wiped {
				t.Fatal("the mount never reached its decision")
			}
			tracks, lists, entries := queryCounts(t, path)
			if err != nil || !r.Healthy || !r.BaseHealDeferred || !strings.Contains(r.LibraryCheck, "collapsed while it was mounted") {
				t.Fatalf("a library emptied to %d/%d/%d during the mount was reported ready: healthy=%v deferred=%v check=%q err=%v",
					tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.LibraryCheck, err)
			}
			if _, meta, verr := verifySnapshot(mount); verr != nil || meta.Tracks != 30 || meta.Playlists != 4 {
				t.Fatalf("the mount replaced the populated snapshot: %d tracks, %d playlists, err=%v", meta.Tracks, meta.Playlists, verr)
			}
			beforeMountDecision = nil
			r, err = HealMountDataOnly(mount, 0)
			tracks, lists, entries = queryCounts(t, path)
			if err != nil || !r.Healthy || r.BaseHealDeferred || !r.RestoredFromBackup || tracks != 30 || lists != 4 || entries != 30 {
				t.Fatalf("the next mount did not restore it: %d/%d/%d healthy=%v deferred=%v restored=%v check=%q err=%v",
					tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, r.LibraryCheck, err)
			}
		})
	}
}

// The re-check's second schedule: the library is emptied and the snapshot manifest cannot
// be read as a file. The mount cannot compare, so it is not ready and says why; the
// verified generation stays, and once the manifest can be read the library is restored.
func TestS4AnUnreadableManifestIsNotAPassedCheck(t *testing.T) {
	for _, short := range []bool{false, true} {
		name := "normal-budget"
		if short {
			name = "short-budget"
		}
		t.Run(name, func(t *testing.T) {
			mount, path := seedVerifiedS4Library(t, 30, 4)
			wipeS4Playlists(t, path)
			manifest := snapshotMetaPath(mount)
			if err := os.Rename(manifest, manifest+".kept"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(manifest, 0o755); err != nil {
				t.Fatal(err)
			}
			if short {
				takeShortMountPath(t, nil)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			r, err := HealMountDataOnlyContext(ctx, mount, 0)
			cancel()
			if err != nil || !r.Healthy || !r.BaseHealDeferred || !strings.Contains(r.LibraryCheck, "snapshot manifest cannot be read") {
				t.Fatalf("a mount that could not read its snapshot manifest was reported ready: healthy=%v deferred=%v check=%q warnings=%q err=%v",
					r.Healthy, r.BaseHealDeferred, r.LibraryCheck, r.Warnings, err)
			}
			b, _ := json.Marshal(r)
			if !strings.Contains(string(b), `"deferred":true`) || !strings.Contains(string(b), `"library_check":"`) {
				t.Fatalf("the report's JSON does not carry the deferral: %s", b)
			}
			if tracks, lists, entries := queryCounts(t, path); tracks != 5 || lists != 0 || entries != 0 {
				t.Fatalf("the mount changed the library to %d/%d/%d", tracks, lists, entries)
			}
			// The manifest is readable again: the verified generation is still there.
			if err := os.Remove(manifest); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(manifest+".kept", manifest); err != nil {
				t.Fatal(err)
			}
			shortBudgetCheckStart = nil
			r, err = HealMountDataOnly(mount, 0)
			tracks, lists, entries := queryCounts(t, path)
			if err != nil || !r.Healthy || r.BaseHealDeferred || !r.RestoredFromBackup || tracks != 30 || lists != 4 || entries != 30 {
				t.Fatalf("the next mount did not restore it: %d/%d/%d healthy=%v deferred=%v restored=%v err=%v",
					tracks, lists, entries, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, err)
			}
		})
	}
}

// A manifest whose content is corrupt is not evidence that a later mount could read: the
// mount is ready as before and writes a new one, so no library stays deferred for ever.
func TestS4ACorruptManifestDoesNotDeferForEver(t *testing.T) {
	mount, path := seedVerifiedS4Library(t, 30, 4)
	if err := os.WriteFile(snapshotMetaPath(mount), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := HealMountDataOnly(mount, 0)
	if err != nil || !r.Healthy || r.BaseHealDeferred || r.LibraryCheck != "" {
		t.Fatalf("healthy=%v deferred=%v check=%q err=%v", r.Healthy, r.BaseHealDeferred, r.LibraryCheck, err)
	}
	if tracks, lists, entries := queryCounts(t, path); tracks != 30 || lists != 4 || entries != 30 {
		t.Fatalf("counts %d/%d/%d, want 30/4/30", tracks, lists, entries)
	}
}
