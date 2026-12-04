package dbhealer

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestReviewS15InsertCost measures automatic HealPlaylistPersistence on healthy
// libraries across 0..100,000 PlaylistEntity rows. The guard scans Playlist
// only — O(N_playlists) rows, independent of PlaylistEntity and Track size —
// and makes zero writes.
func TestReviewS15InsertCost(t *testing.T) {
	for _, size := range [][2]int{{0, 0}, {10, 100}, {100, 100}, {200, 500}} {
		lists, perList := size[0], size[1]
		t.Run(fmt.Sprintf("%dlists_%dentities", lists, lists*perList), func(t *testing.T) {
			db, _ := newLibrary(t)
			if lists > 0 {
				const seq = "WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?) "
				mustExec(t, db, seq+"INSERT INTO Track(id,path,isAnalyzed) SELECT i,printf('music/%d.mp3',i),0 FROM n", perList)
				mustExec(t, db, seq+"INSERT INTO Playlist(id,title,parentListId,isPersisted,isExplicitlyExported,nextListId) SELECT i,printf('Set %d',i),0,1,1,CASE i WHEN ? THEN 0 ELSE i+1 END FROM n", lists, lists)
				mustExec(t, db, seq+`INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId)
				  SELECT i,1+(i-1)/?,1+(i-1)%?,'test-library',CASE i%? WHEN 0 THEN 0 ELSE i+1 END FROM n`, lists*perList, perList, perList, perList)
			}
			changes := func() int64 {
				var n int64
				if err := db.QueryRow("SELECT total_changes()").Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			before := changes()
			var times []time.Duration
			for i := 0; i < 8; i++ {
				start := time.Now()
				n, err := HealPlaylistPersistence(db)
				elapsed := time.Since(start)
				if err != nil || n != 0 {
					t.Fatalf("fixed=%d err=%v", n, err)
				}
				if i > 0 {
					times = append(times, elapsed)
				}
			}
			sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
			t.Logf("O(N_playlists) fixture=%dlists_%dentities min=%s median=%s max=%s rows_changed=%d", lists, lists*perList, times[0], times[3], times[6], changes()-before)
			if changes() != before {
				t.Fatal("healthy input was written")
			}
		})
	}
}

// TestReviewS15QueryPlanAvoidsMembershipJoin proves that both the automatic
// broken-parent fast path and the explicit stripped-recovery guard query
// operate strictly on Playlist without joining PlaylistEntity or Track.
func TestReviewS15QueryPlanAvoidsMembershipJoin(t *testing.T) {
	db, _ := newLibrary(t)
	for _, tc := range []struct {
		name  string
		query string
	}{
		{"automatic_broken_parent_guard", brokenParentExistsQuery},
		{"explicit_stripped_guard", strippedGuardQuery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := db.Query("EXPLAIN QUERY PLAN " + tc.query)
			if err != nil {
				t.Fatalf("EXPLAIN QUERY PLAN failed: %v", err)
			}
			defer rows.Close()
			var plan []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatal(err)
				}
				plan = append(plan, detail)
				upper := strings.ToUpper(detail)
				if strings.Contains(upper, "PLAYLISTENTITY") || strings.Contains(upper, "TRACK") {
					t.Fatalf("guard query unexpectedly touches membership/track table: %q", detail)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if len(plan) == 0 {
				t.Fatal("empty query plan")
			}
			t.Logf("plan: %s", strings.Join(plan, " | "))
		})
	}
}

// TestReviewS15WorstCaseFlaggedPosition exercises the O(N_playlists) worst case
// where the only flagged row sits at position 1 vs position N, verifying zero
// writes for both automatic HealPlaylistPersistence and explicit
// RecoverStrippedPlaylists without touching PlaylistEntity.
func TestReviewS15WorstCaseFlaggedPosition(t *testing.T) {
	for _, n := range []int{200, 2000} {
		for _, flagPos := range []int{1, n} {
			t.Run(fmt.Sprintf("n=%d_pos=%d", n, flagPos), func(t *testing.T) {
				db, _ := newLibrary(t)
				const seq = "WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i<?) "
				mustExec(t, db, seq+"INSERT INTO Playlist(id,title,parentListId,isPersisted,isExplicitlyExported,nextListId) SELECT i,printf('Set %d',i),0,CASE i WHEN ? THEN 1 ELSE 0 END,CASE i WHEN ? THEN 1 ELSE 0 END,CASE i WHEN ? THEN 0 ELSE i+1 END FROM seq", n, flagPos, flagPos, n)
				var before int64
				if err := db.QueryRow("SELECT total_changes()").Scan(&before); err != nil {
					t.Fatal(err)
				}
				startAuto := time.Now()
				fixedAuto, err := HealPlaylistPersistence(db)
				durAuto := time.Since(startAuto)
				if err != nil || fixedAuto != 0 {
					t.Fatalf("HealPlaylistPersistence fixed=%d err=%v", fixedAuto, err)
				}
				startExp := time.Now()
				fixedExp, err := RecoverStrippedPlaylists(db)
				durExp := time.Since(startExp)
				if err != nil || fixedExp != 0 {
					t.Fatalf("RecoverStrippedPlaylists fixed=%d err=%v", fixedExp, err)
				}
				var after int64
				if err := db.QueryRow("SELECT total_changes()").Scan(&after); err != nil {
					t.Fatal(err)
				}
				if after != before {
					t.Fatalf("guard wrote %d rows", after-before)
				}
				t.Logf("n=%d only_flagged_pos=%d auto=%s explicit_guard=%s rows_changed=0", n, flagPos, durAuto, durExp)
			})
		}
	}
}

func TestS15ReportCounterAndDirectHelpers(t *testing.T) {
	_, mount := seedStrippedDesktop500Library(t)

	// Automatic mount heal must report 0 changes on an ambiguous all-0/0 library.
	rAuto, err := HealMountDataOnly(mount, 0)
	if err != nil {
		t.Fatalf("HealMountDataOnly failed: %v", err)
	}
	if rAuto.PlaylistsPersisted != 0 {
		t.Fatalf("automatic PlaylistsPersisted=%d, want 0 (report=%+v)", rAuto.PlaylistsPersisted, rAuto)
	}

	// Explicit recovery reports the exact restored playlist count and warning.
	r, err := HealMountWithOptions(context.Background(), mount, MountOptions{
		DataOnly:                 true,
		RecoverStrippedPlaylists: true,
	})
	if err != nil {
		t.Fatalf("HealMountWithOptions(RecoverStrippedPlaylists) failed: %v", err)
	}
	if r.PlaylistsPersisted != 4 {
		t.Fatalf("PlaylistsPersisted=%d, want 4 (report=%+v)", r.PlaylistsPersisted, r)
	}
	foundWarn := false
	for _, w := range r.Warnings {
		if w == "restored persistence flags on 4 playlists" {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("expected persistence warning, got %v", r.Warnings)
	}

	r2, err := HealMountDataOnly(mount, 0)
	if err != nil {
		t.Fatal(err)
	}
	if r2.PlaylistsPersisted != 0 {
		t.Fatalf("second pass PlaylistsPersisted=%d, want 0", r2.PlaylistsPersisted)
	}
	for _, w := range r2.Warnings {
		if strings.Contains(w, "restored persistence flags") {
			t.Fatalf("unexpected second-pass persistence warning: %q", w)
		}
	}

	// Direct HealPlaylistPersistence and RecoverStrippedPlaylists on an hm.db
	// schema must both make zero edits.
	hmPath := filepath.Join(t.TempDir(), "hm.db")
	hdb, err := sql.Open("sqlite", hmPath)
	if err != nil {
		t.Fatal(err)
	}
	defer hdb.Close()
	ddl, err := os.ReadFile("../../docs/re-report/ENGINE-5.0.4-hm.db-schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, hdb, strings.ReplaceAll(string(ddl), "CREATE TABLE sqlite_sequence(name,seq);", ""))
	mustExec(t, hdb, "INSERT INTO Information(uuid,schemaVersionMajor,schemaVersionMinor,schemaVersionPatch) VALUES('hm',3,0,2)")
	mustExec(t, hdb, reviewTrack)
	mustExec(t, hdb, `INSERT INTO Playlist(id,title,parentListId,isPersisted,isExplicitlyExported,nextListId) VALUES(1,'History only',0,0,0,0);
		INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId) VALUES(1,1,1,'hm',0);`)
	if n, err := HealPlaylistPersistence(hdb); err != nil || n != 0 {
		t.Fatalf("direct HealPlaylistPersistence(hm.db) got fixed=%d err=%v, want 0 nil", n, err)
	}
	if n, err := RecoverStrippedPlaylists(hdb); err != nil || n != 0 {
		t.Fatalf("direct RecoverStrippedPlaylists(hm.db) got fixed=%d err=%v, want 0 nil", n, err)
	}
	if got := reviewFlags(t, hdb, 1); got != "0/0" {
		t.Fatalf("direct helpers on hm.db changed flags to %s", got)
	}
}
