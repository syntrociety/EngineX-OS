package dbhealer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
)

// #336 S18 (S18-A): missing rows that have no matching candidate on disk (resolveRowCandidate
// returns ok == false) must still count toward the 500 ms cleanPathProbeCap idle probe cap.
// Excluding !ok lookups from cleanSweepElapsed turned bounded mount sweeps on libraries with
// missing files into uncapped full-library sweeps on the first insert and every steady-state
// re-insert afterward.

func seedMissingNoCandidateMount(t *testing.T, totalTracks, dirs int, isMissing func(id int) bool) (string, string) {
	t.Helper()
	_, root, db := testlibrary.Create(t)
	music := filepath.Join(root, "Music")
	for d := 0; d < dirs; d++ {
		if err := os.MkdirAll(filepath.Join(music, fmt.Sprintf("d%02d", d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	var libUUID string
	if err := db.QueryRow(`SELECT COALESCE(uuid,'') FROM Information LIMIT 1`).Scan(&libUUID); err != nil {
		t.Fatal(err)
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
		if isMissing(id) {
			// File intentionally exists nowhere on disk (resolveRowCandidate returns ok=false).
			base = fmt.Sprintf("absent-%05d.mp3", id)
		} else {
			full := filepath.Join(music, fmt.Sprintf("d%02d", d), base)
			if werr := os.WriteFile(full, []byte("a"), 0o644); werr != nil {
				t.Fatal(werr)
			}
		}
		rel := fmt.Sprintf("../Music/d%02d/%s", d, base)
		if _, eerr := stmt.Exec(id, rel, base, 1); eerr != nil {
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
	return root, libUUID
}

func TestS18MissingRowsWithoutCandidateHonorIdleProbeCap(t *testing.T) {
	t.Run("missing-prefix-caps-inside-prefix", func(t *testing.T) {
		total := 50000
		missingPrefix := 10000
		budget := 15 * time.Second
		maxLoop := 96
		if s18RaceDetector {
			// Under -race, pure-Go SQLite + filesystem checks run ~10x slower;
			// 3,000 missing rows + 1,000 clean rows takes >500 ms inside the prefix
			// (causing f87dc371 to sweep all 4,000 rows on Mount 1 without a cursor)
			// while finishing cleanly in ~6-10 inserts (~6-8 s total) after the fix.
			total = 4000
			missingPrefix = 3000
			budget = 60 * time.Second
		}
		root, libUUID := seedMissingNoCandidateMount(t, total, 50, func(id int) bool {
			return id <= missingPrefix
		})

		ctx1, cancel1 := context.WithTimeout(context.Background(), budget)
		t0 := time.Now()
		r1, err := HealMountDataOnlyContext(ctx1, root, 0)
		d1 := time.Since(t0)
		cancel1()
		if err != nil || !r1.Healthy {
			t.Fatalf("insert 1 failed: healthy=%v err=%v", r1.Healthy, err)
		}
		if r1.PathsNormalized != 0 {
			t.Fatalf("insert 1 unexpectedly rewrote %d rows without candidates", r1.PathsNormalized)
		}
		cur1 := readCleanProbeCursor(root, libUUID)
		t.Logf("insert 1: elapsed=%s last_id=%d reanalysis=%d", d1, cur1.lastID, r1.ReanalysisPending)
		if cur1.lastID <= 0 || cur1.lastID >= int64(missingPrefix) {
			t.Fatalf("insert 1 swept past/without cursor (last_id=%d, missingPrefix=%d, reanalysis=%d, elapsed=%s); missing rows without candidate bypassed 500 ms idle cap",
				cur1.lastID, missingPrefix, r1.ReanalysisPending, d1)
		}
		if r1.ReanalysisPending != 0 {
			t.Fatalf("insert 1 did not defer base heal while probe capped (reanalysis=%d)", r1.ReanalysisPending)
		}

		completed := false
		for inserts := 2; inserts <= maxLoop; inserts++ {
			ctx, cancel := context.WithTimeout(context.Background(), budget)
			tN := time.Now()
			rN, err := HealMountDataOnlyContext(ctx, root, 0)
			dN := time.Since(tN)
			cancel()
			if err != nil || !rN.Healthy {
				t.Fatalf("insert %d failed: healthy=%v err=%v", inserts, rN.Healthy, err)
			}
			_, curErr := os.Stat(cleanProbeCursorPath(root))
			curN := readCleanProbeCursor(root, libUUID)
			t.Logf("insert %d: elapsed=%s cursor=%t last_id=%d reanalysis=%d",
				inserts, dN, curErr == nil, curN.lastID, rN.ReanalysisPending)
			if os.IsNotExist(curErr) && rN.ReanalysisPending > 0 {
				completed = true
				break
			}
		}
		if !completed {
			t.Fatalf("resumed sweep did not finish within %d inserts", maxLoop)
		}

		// Steady state: a subsequent insert re-starts at 0 and must also honor
		// the 500 ms idle cap instead of sweeping all missing rows every insert.
		ctxSteady, cancelSteady := context.WithTimeout(context.Background(), budget)
		tS := time.Now()
		rS, err := HealMountDataOnlyContext(ctxSteady, root, 0)
		dS := time.Since(tS)
		cancelSteady()
		if err != nil || !rS.Healthy {
			t.Fatalf("steady insert failed: healthy=%v err=%v", rS.Healthy, err)
		}
		curS := readCleanProbeCursor(root, libUUID)
		t.Logf("steady insert: elapsed=%s last_id=%d reanalysis=%d", dS, curS.lastID, rS.ReanalysisPending)
		if curS.lastID <= 0 || curS.lastID >= int64(missingPrefix) {
			t.Fatalf("steady insert bypassed 500 ms idle cap (last_id=%d, missingPrefix=%d, reanalysis=%d, elapsed=%s)",
				curS.lastID, missingPrefix, rS.ReanalysisPending, dS)
		}
		if rS.ReanalysisPending != 0 {
			t.Fatalf("steady insert ran uncapped base heal (reanalysis=%d)", rS.ReanalysisPending)
		}
	})

	t.Run("50000-track-10000-scattered-missing", func(t *testing.T) {
		if s18RaceDetector {
			t.Skip("50,000-track scattered-missing timing benchmark runs in non-race mode; missing-prefix-caps-inside-prefix covers -race")
		}
		const total = 50000
		const budget = 15 * time.Second
		root, libUUID := seedMissingNoCandidateMount(t, total, 50, func(id int) bool {
			return id%5 == 0 // 10,000 missing rows across all 50 directories
		})

		ctx1, cancel1 := context.WithTimeout(context.Background(), budget)
		t0 := time.Now()
		r1, err := HealMountDataOnlyContext(ctx1, root, 0)
		d1 := time.Since(t0)
		cancel1()
		if err != nil || !r1.Healthy {
			t.Fatalf("insert 1 failed: healthy=%v err=%v", r1.Healthy, err)
		}
		if r1.PathsNormalized != 0 {
			t.Fatalf("insert 1 unexpectedly rewrote %d rows", r1.PathsNormalized)
		}
		cur1 := readCleanProbeCursor(root, libUUID)
		t.Logf("insert 1: elapsed=%s last_id=%d reanalysis=%d", d1, cur1.lastID, r1.ReanalysisPending)
		if cur1.lastID <= 0 || cur1.lastID >= total/2 {
			t.Fatalf("insert 1 swept too far into 50,000-track library without stopping at 500 ms cap (last_id=%d, reanalysis=%d, elapsed=%s)",
				cur1.lastID, r1.ReanalysisPending, d1)
		}
		if r1.ReanalysisPending != 0 {
			t.Fatalf("insert 1 did not defer base heal (reanalysis=%d)", r1.ReanalysisPending)
		}

		completed := false
		for inserts := 2; inserts <= 96; inserts++ {
			ctx, cancel := context.WithTimeout(context.Background(), budget)
			tN := time.Now()
			rN, err := HealMountDataOnlyContext(ctx, root, 0)
			dN := time.Since(tN)
			cancel()
			if err != nil || !rN.Healthy {
				t.Fatalf("insert %d failed: healthy=%v err=%v", inserts, rN.Healthy, err)
			}
			_, curErr := os.Stat(cleanProbeCursorPath(root))
			curN := readCleanProbeCursor(root, libUUID)
			t.Logf("insert %d: elapsed=%s cursor=%t last_id=%d reanalysis=%d",
				inserts, dN, curErr == nil, curN.lastID, rN.ReanalysisPending)
			if os.IsNotExist(curErr) && rN.ReanalysisPending > 0 {
				completed = true
				break
			}
		}
		if !completed {
			t.Fatalf("scattered missing sweep did not finish within 96 inserts")
		}

		// Steady-state next insert must also stop at the 500 ms probe cap.
		ctxSteady, cancelSteady := context.WithTimeout(context.Background(), budget)
		tS := time.Now()
		rS, err := HealMountDataOnlyContext(ctxSteady, root, 0)
		dS := time.Since(tS)
		cancelSteady()
		if err != nil || !rS.Healthy {
			t.Fatalf("steady insert failed: healthy=%v err=%v", rS.Healthy, err)
		}
		curS := readCleanProbeCursor(root, libUUID)
		t.Logf("steady insert: elapsed=%s last_id=%d reanalysis=%d", dS, curS.lastID, rS.ReanalysisPending)
		if curS.lastID <= 0 || curS.lastID >= total || rS.ReanalysisPending != 0 {
			t.Fatalf("steady insert bypassed 500 ms probe cap (last_id=%d, reanalysis=%d, elapsed=%s)",
				curS.lastID, rS.ReanalysisPending, dS)
		}
	})
}
