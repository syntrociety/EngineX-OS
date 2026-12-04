package bridge_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	"github.com/Cd1s/EngineX-OS/pkg/bridge"
	"github.com/Cd1s/EngineX-OS/pkg/bridge/bridgetest"
	"github.com/Cd1s/EngineX-OS/pkg/compat"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/rekordbox"
	_ "modernc.org/sqlite"
)

func TestWriteBackUsesSnapshotPathAndSkipsTheSecondPass(t *testing.T) {
	mount := t.TempDir()
	testfixture.Export(t, mount)
	bridgetest.Import(t, mount)
	// #321: after a complete import no row has been written since the window noted it. The
	// first pass reads none of them (on a deck, reading 2,420 rows took the eject pass 11 s of
	// its 12) and leaves every file of the stick as it is.
	reads := bridge.CountLibraryReadsForTest(t)
	untouched, err := bridge.WriteBackCues(context.Background(), mount, bridge.WriteBackOptions{SkipPreparingCheck: true})
	if err != nil || untouched.TracksChecked != 5 || untouched.TracksRead != 0 || untouched.FilesUpdated != 0 || reads() != 0 {
		t.Fatalf("pass over an untouched import: %+v %v, %d export reads", untouched, err, reads())
	}

	resolver, err := compat.NewResolver(mount)
	if err != nil {
		t.Fatal(err)
	}
	files, err := bridge.FindSources(resolver, mount)
	if err != nil {
		t.Fatal(err)
	}
	libs, failed, err := bridge.ReadSources(context.Background(), resolver, mount, files, nil)
	if err != nil || len(failed) != 0 || len(libs) != 1 || len(libs[0].Lib.Tracks) == 0 {
		t.Fatalf("sources: libs=%d failed=%v err=%v", len(libs), failed, err)
	}
	rbTrack := libs[0].Lib.Tracks[0]
	analysisRel, err := resolver.Resolve(rbTrack.AnalysisPath)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(resolver.FullPath(analysisRel))
	if err != nil {
		t.Fatal(err)
	}
	analysis, err := rekordbox.ParseAnalysis(raw)
	if err != nil {
		t.Fatal(err)
	}
	analysis.Cues = append(analysis.Cues, rekordbox.Cue{HotCue: 3, TimeMS: 1500, Name: "v2 write-back"})
	perf, err := enginedb.EncodePerformance(rbTrack, analysis)
	if err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", filepath.Join(mount, "Engine Library", "Database2", "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	var engineID int64
	if err := db.QueryRow(`SELECT id FROM Track ORDER BY id LIMIT 1`).Scan(&engineID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE PerformanceData SET trackData=?,quickCues=?,loops=?,activeOnLoadLoops=?,thirdPartySourceId=NULL WHERE trackId=?`, perf.TrackData, perf.QuickCues, perf.Loops, perf.ActiveLoops, engineID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	// Engine's trigger has dated the row; the DJ's edit comes seconds after the import, not in
	// the second the window wrote the row.
	if _, err := db.Exec(`UPDATE Track SET lastEditTime=lastEditTime+7 WHERE id=?`, engineID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	_ = db.Close()

	first, err := bridge.WriteBackCues(context.Background(), mount, bridge.WriteBackOptions{SkipPreparingCheck: true})
	if err != nil {
		t.Fatal(err)
	}
	if first.TracksChanged != 1 || first.TracksRead != 1 || first.FilesUpdated == 0 {
		t.Fatalf("first pass: %+v", first)
	}
	// The second pass is the first one to see the backup the first pass made, so it reads the export once
	// to check the layout of the files EngineX wrote. That read of a few kilobytes takes under a
	// millisecond on a fast host, which the old "decrypt phase is 0 ms" check took for no read at all. Count
	// the reads instead: at most that one, and none on the pass after it.
	afterFirst := reads()
	second, err := bridge.WriteBackCues(context.Background(), mount, bridge.WriteBackOptions{SkipPreparingCheck: true})
	if err != nil {
		t.Fatal(err)
	}
	if second.TracksRead != 0 || second.TracksChanged != 0 || second.FilesUpdated != 0 || reads() > afterFirst+1 {
		t.Fatalf("second pass reread or decrypted: %+v, %d export reads after the first pass's %d", second, reads(), afterFirst)
	}
	afterSecond := reads()
	third, err := bridge.WriteBackCues(context.Background(), mount, bridge.WriteBackOptions{SkipPreparingCheck: true})
	if err != nil {
		t.Fatal(err)
	}
	if third.TracksRead != 0 || third.TracksChanged != 0 || third.FilesUpdated != 0 || reads() != afterSecond {
		t.Fatalf("third pass reread or decrypted: %+v, %d export reads after the second pass's %d", third, reads(), afterSecond)
	}
}
