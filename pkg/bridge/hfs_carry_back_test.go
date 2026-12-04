package bridge_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	bridge "github.com/Cd1s/EngineX-OS/pkg/bridge"
	"github.com/Cd1s/EngineX-OS/pkg/bridge/bridgetest"
)

// carryCopy copies a Database2 folder file by file, as the mount hook's copy_tree does.
func carryCopy(t *testing.T, src, dst string) {
	t.Helper()
	if err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o600)
	}); err != nil {
		t.Fatal(err)
	}
}

// HFS+ eject lane, round 2 (2026-11-30). A rekordbox stick pulled while read-write comes back
// read-only: Engine keeps its library in a copy on /data, and the hot cues set then (on this unit,
// or over Link from the other: the unit holding the stick stores them) go into that copy. At the
// next writable mount the mount hook carries the copy's Database2 back onto the stick before Engine
// or the bridge sees it (edisksd_hook.c carry_database, test_hfs_carry_back). From there the
// bridge's own import and write-back must bring those cues to the stick's rekordbox export, also
// when rekordbox has rewritten the export meanwhile (the maintainer opened the stick on the Mac:
// export.pdb rewritten without a cue edit), and both from the watcher's pass and from an eject's.
func TestReadOnlyPeriodCuesReachTheExportAfterTheCarryBack(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rewrite bool
		eject   bool
	}{
		{"watcher pass", false, false},
		{"watcher pass after rekordbox rewrote the export", true, false},
		{"eject pass", false, true},
		{"eject pass after rekordbox rewrote the export", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mount := t.TempDir()
			testfixture.Export(t, mount)
			bridgetest.Import(t, mount)
			// In step with the export before the pull, as the watcher leaves a stick.
			if _, err := bridge.WriteBackCues(ctx, mount, bridge.WriteBackOptions{DateDir: "2026-11-29", SkipPreparingCheck: true}); err != nil {
				t.Fatal(err)
			}
			dbDir := filepath.Join(mount, "Engine Library", "Database2")

			// The read-only insert: the hook copies Database2 to /data; Engine writes the cue there.
			deck := t.TempDir()
			carryCopy(t, dbDir, filepath.Join(deck, "Engine Library", "Database2"))
			db := p3OpenDB(t, deck)
			p3DeckCue(t, db, p3FirstTrackID(t, db), "Set while read-only", 2, 1250)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			if tc.rewrite { // rekordbox on a computer rewrites the export without a cue edit
				pdb := filepath.Join(mount, "PIONEER", "rekordbox", "export.pdb")
				raw, err := os.ReadFile(pdb)
				if err != nil {
					t.Fatal(err)
				}
				testfixture.Write(t, mount, "PIONEER/rekordbox/export.pdb", raw)
				when := time.Now().Add(time.Hour)
				if err := os.Chtimes(pdb, when, when); err != nil {
					t.Fatal(err)
				}
			}

			// The next writable insert: the hook's carry-back replaces the stick's Database2 with the
			// deck's, then the deck converts what changed in the export, as at every insert.
			if err := os.RemoveAll(dbDir); err != nil {
				t.Fatal(err)
			}
			carryCopy(t, filepath.Join(deck, "Engine Library", "Database2"), dbDir)
			bridgetest.Import(t, mount)
			if p3AnalysisHas(t, mount, "Set while read-only") {
				t.Fatal("the export has the cue before any write-back")
			}

			res, err := bridge.WriteBackCues(ctx, mount, bridge.WriteBackOptions{DateDir: "2026-11-30", SkipPreparingCheck: true, OnEject: tc.eject})
			if err != nil {
				t.Fatal(err)
			}
			if res.TracksChanged != 1 || !p3AnalysisHas(t, mount, "Set while read-only") {
				t.Fatalf("the cue set while read-only did not reach the export: %+v", res)
			}

			// The insert after: the import keeps the deck's cue in m.db (a dropped one would be written
			// back as a deletion now), and nothing is left to write.
			bridgetest.Import(t, mount)
			again, err := bridge.WriteBackCues(ctx, mount, bridge.WriteBackOptions{DateDir: "2026-12-01", SkipPreparingCheck: true})
			if err != nil {
				t.Fatal(err)
			}
			if again.TracksChanged != 0 || !p3AnalysisHas(t, mount, "Set while read-only") {
				t.Fatalf("the cue did not stay: %+v", again)
			}
		})
	}
}
