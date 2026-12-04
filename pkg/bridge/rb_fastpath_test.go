package bridge

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
	"github.com/Cd1s/EngineX-OS/pkg/rekordbox"
	_ "modernc.org/sqlite"
)

func TestOnDemandBuildAndPostWriteBackUnchangedInsertFastpath(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	stageRoot := filepath.Join(base, "stage")
	t.Setenv(rbstate.StageEnv, stageRoot)
	stick := filepath.Join(base, "stick")
	testfixture.Export(t, stick)

	res := mountNow(t, stick, MountOptions{OnDemand: true})
	if res.Bypassed || res.Added == 0 {
		t.Fatalf("initial OnDemand ConvertAtMount = %+v, want Bypassed=false Added>0", res)
	}
	dir := dbDir(stick)
	if _, err := os.Stat(filepath.Join(dir, enginedb.MP3GridStampFile)); err != nil {
		t.Fatalf("initial build missing %s: %v", enginedb.MP3GridStampFile, err)
	}

	if _, err := FillInBackground(ctx, stick, FillOptions{OnDemand: true}); err != nil {
		t.Fatalf("FillInBackground(OnDemand): %v", err)
	}
	snap, err := rbstate.Load(dir)
	if err != nil {
		t.Fatalf("rbstate.Load: %v", err)
	}
	if !snap.Header.AllSettled {
		t.Fatalf("expected AllSettled=true after initial OnDemand fill, got %+v", snap.Header)
	}
	mdb := filepath.Join(dir, "m.db")
	defer func() { _ = os.Remove(stockOACleanPath(snap.LibraryUUID)) }()
	if !isStockOAClean(mdb, snap.LibraryUUID) {
		t.Fatalf("expected clean stock-OA stamp after OnDemand build+fill")
	}

	// Simulate an external SQLite sidecar appearing and disappearing: clean cache must reject while present.
	walPath := mdb + "-wal"
	if err := os.WriteFile(walPath, []byte("wal"), 0o644); err != nil {
		t.Fatal(err)
	}
	if isStockOAClean(mdb, snap.LibraryUUID) {
		t.Fatal("isStockOAClean accepted m.db with active -wal sidecar")
	}
	_ = os.Remove(walPath)
	if !isStockOAClean(mdb, snap.LibraryUUID) {
		t.Fatal("isStockOAClean stayed false after removing sidecar")
	}

	// Record an on-demand fill baseline (filled.jsonl) and simulate a deck hot-cue edit on two.flac.
	var target *rbstate.Track
	for _, cand := range snap.Tracks {
		if strings.HasSuffix(cand.Key, "two.flac") {
			target = cand
			break
		}
	}
	if target == nil || target.EngineID == 0 {
		t.Fatalf("missing target track two.flac in snapshot")
	}
	perf, err := enginedb.EncodePerformance(rekordbox.Track{
		Duration:    60,
		SampleRate:  44100,
		SampleCount: 60 * 44100,
		BPM:         128,
	}, &rekordbox.Analysis{
		Beats:     []rekordbox.Beat{{Number: 1, BPM: 128, TimeMS: 0}, {Number: 2, BPM: 128, TimeMS: 468}},
		Waveforms: []rekordbox.Waveform{{Tag: "PWV7", EntryBytes: 3, Data: []byte{20, 40, 60, 80, 100, 120}}},
		Cues:      []rekordbox.Cue{{HotCue: 1, TimeMS: 1000, Name: "intro"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sdir := filepath.Join(stageRoot, snap.LibraryUUID)
	if err := os.MkdirAll(sdir, 0o700); err != nil {
		t.Fatal(err)
	}
	entry, _ := json.Marshal(map[string]any{
		"id":   target.EngineID,
		"k":    target.Key,
		"wr":   base64.StdEncoding.EncodeToString(enginedb.WrittenDigest(perf.Beats, perf.QuickCues, perf.Loops)),
		"wrnm": base64.StdEncoding.EncodeToString(writtenDigestIgnoringMainCueTail(perf.Beats, perf.QuickCues, perf.Loops)),
	})
	if err := os.WriteFile(filepath.Join(sdir, "filled.jsonl"), append(entry, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", "file:"+mdb+"?_pragma=busy_timeout(2000)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE PerformanceData SET trackData=?, beatData=?, quickCues=?, loops=?, activeOnLoadLoops=0 WHERE trackId=?`,
		perf.TrackData, perf.Beats, perf.QuickCues, perf.Loops, target.EngineID); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	pos := 2000.0
	if err := enginedb.SetQuickCue(ctx, db, target.EngineID, 1, "FastCue", "#e83422", &pos); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE Track SET isAnalyzed=1, comment='FastCue', lastEditTime=1700000100 WHERE id=?`, target.EngineID); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_ = db.Close()

	if isStockOAClean(mdb, snap.LibraryUUID) {
		t.Fatal("isStockOAClean did not detect SQLite change-counter bump after PerformanceData update")
	}

	wb, err := WriteBackCues(ctx, stick, WriteBackOptions{
		SkipPreparingCheck: true,
		DateDir:            "2026-11-29",
	})
	if err != nil {
		t.Fatalf("WriteBackCues: %v", err)
	}
	if wb.TracksChanged != 1 {
		t.Fatalf("TracksChanged=%d, want 1", wb.TracksChanged)
	}

	postSnap, err := rbstate.Load(dir)
	if err != nil {
		t.Fatalf("post-writeback rbstate.Load: %v", err)
	}
	if postSnap.Header.BrowseStamp == "" || !rbstate.BrowseIndexMatches(dir, postSnap.Header) {
		t.Fatalf("browse index invalidated across write-back: hdr=%+v matches=%v", postSnap.Header, rbstate.BrowseIndexMatches(dir, postSnap.Header))
	}
	if !postSnap.Header.AllSettled {
		t.Fatalf("expected AllSettled=true after write-back on settled library")
	}

	browseBefore, err := os.ReadFile(filepath.Join(dir, rbstate.BrowseIndexName))
	if err != nil {
		t.Fatal(err)
	}

	// Re-inserting after write-back must hit the unchanged bypass fastpath, leave browse untouched, and re-seed stock-OA clean stamp.
	res2 := mountNow(t, stick, MountOptions{OnDemand: true})
	if !res2.Bypassed || res2.PlaylistsChanged || res2.Background || res2.Added != 0 || res2.Updated != 0 || res2.Removed != 0 {
		t.Fatalf("post-writeback ConvertAtMount = %+v, want Bypassed=true and no changes/background", res2)
	}
	browseAfter, err := os.ReadFile(filepath.Join(dir, rbstate.BrowseIndexName))
	if err != nil {
		t.Fatal(err)
	}
	if string(browseAfter) != string(browseBefore) {
		t.Fatal("post-writeback unchanged re-insert rewrote .rb-bridge-browse unnecessarily")
	}
	if !isStockOAClean(mdb, postSnap.LibraryUUID) {
		t.Fatal("post-writeback unchanged re-insert did not re-mark clean stock-OA stamp")
	}
}

func TestCueWatcherNeedsInitialSettleUsesHeaderFastPath(t *testing.T) {
	ctx := context.Background()
	stick := filepath.Join(t.TempDir(), "stick")
	testfixture.LargeExport(t, stick, 2)
	_ = mountNow(t, stick, MountOptions{OnDemand: true})
	if _, err := FillInBackground(ctx, stick, FillOptions{OnDemand: true}); err != nil {
		t.Fatalf("FillInBackground: %v", err)
	}

	dir := dbDir(stick)
	snapPath := filepath.Join(dir, rbstate.SnapshotName)
	origSnapBytes, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfterN(string(origSnapBytes), "\n", 2)
	if len(lines) != 2 {
		t.Fatalf("expected header + body lines in snapshot")
	}
	// Replace track body with corrupt JSON; header AllSettled=true must return false without loading tracks.
	if err := os.WriteFile(snapPath, []byte(lines[0]+"not-valid-json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if needsInitialSettle(stick) {
		t.Fatal("needsInitialSettle returned true when header.AllSettled=true; should fast-path from header alone")
	}

	// Restore valid snapshot with AllSettled=false and ensure needsInitialSettle falls back to scanning tracks.
	if err := os.WriteFile(snapPath, origSnapBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := rbstate.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	snap.Header.AllSettled = false
	for _, tr := range snap.Tracks {
		tr.Synced = nil
	}
	snap.Header.SettleCursor = 0
	if err := snap.Save(dir); err != nil {
		t.Fatal(err)
	}
	if !needsInitialSettle(stick) {
		t.Fatal("needsInitialSettle returned false for unsettled tracks when AllSettled=false")
	}
}
