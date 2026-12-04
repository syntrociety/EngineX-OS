package dbhealer

import (
	"context"
	"testing"
	"time"
)

// #336 S4, batch-8 re-check: a data-only mount with less than 250 ms left puts the
// changed-library check behind the track pass. It skipped the check altogether, so a
// library whose playlists were wiped came back "healthy" after a few milliseconds with
// most of the budget unused. The mount now either recovers the library or says that it
// did not finish.
func TestS4ShortBudgetNeverReportsACollapsedLibraryReady(t *testing.T) {
	const budget = 220 * time.Millisecond
	mount, path := seedVerifiedS4Library(t, 30, 4)
	editS4DB(t, path, "DELETE FROM PlaylistEntity", "DELETE FROM Playlist", "DELETE FROM Track WHERE id>5")

	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	start := time.Now()
	r, err := HealMountDataOnlyContext(ctx, mount, 0)
	elapsed := time.Since(start)
	expired := ctx.Err() != nil
	tracks, lists, entries := queryCounts(t, path)
	t.Logf("took %v of %v, expired=%v healthy=%v deferred=%v restored=%v counts=%d/%d/%d err=%v",
		elapsed, budget, expired, r.Healthy, r.BaseHealDeferred, r.RestoredFromBackup, tracks, lists, entries, err)

	if tracks == 30 && lists == 4 && entries == 30 {
		return // recovered from the verified snapshot
	}
	if err == nil && r.Healthy && !r.BaseHealDeferred {
		t.Fatalf("a library with %d tracks and %d playlists (snapshot: 30 and 4) was reported ready after %v of %v",
			tracks, lists, elapsed, budget)
	}
	if !expired {
		t.Fatalf("the library was not recovered with %v of the budget left: healthy=%v deferred=%v err=%v",
			budget-elapsed, r.Healthy, r.BaseHealDeferred, err)
	}
}
