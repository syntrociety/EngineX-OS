package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Cd1s/EngineX-OS/pkg/dbhealer"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
)

func TestFinalS4GridAfterSwapBeforeMarkers(t *testing.T) {
	m := t.TempDir()
	seedPreR4MP3Mount(t, m)
	if r, err := dbhealer.HealMountDataOnly(m, 0); err != nil || !r.Healthy {
		t.Fatalf("pre-grid snapshot: healthy=%v err=%v", r.Healthy, err)
	}
	if r, err := enginedb.FixMP3Grids(context.Background(), m, enginedb.MP3GridOptions{}); err != nil || r.Corrected != 1 {
		t.Fatalf("grid setup: corrected=%d err=%v", r.Corrected, err)
	}
	want := readFirstBeatOffset(t, m)
	dbdir := filepath.Join(m, "Engine Library", "Database2")
	gens, err := filepath.Glob(filepath.Join(m, ".enginex-backup", "db", "m.db.gen-*"))
	if err != nil || len(gens) != 1 {
		t.Fatalf("expected one pre-grid generation, got %d", len(gens))
	}
	data, err := os.ReadFile(gens[0])
	if err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dbdir, ".m.db.restore.tmp")
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		t.Fatal(err)
	}
	// Recreate the on-disk state after the atomic rename and before stamp reconciliation.
	if err := os.Rename(tmp, filepath.Join(dbdir, "m.db")); err != nil {
		t.Fatal(err)
	}
	r := runGuardianDataOnly(t, m)
	if got := readFirstBeatOffset(t, m); got != want {
		t.Fatalf("post-rename restart kept offset=%g instead of %g, grid bypassed=%v", got, want, r.MP3Grids != nil && r.MP3Grids.Bypassed)
	}
}
