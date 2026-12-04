package bridge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
	"github.com/Cd1s/EngineX-OS/pkg/rekordbox"
	_ "modernc.org/sqlite"
)

func issue381ANLZRel(idx int, ext string) string {
	return fmt.Sprintf("PIONEER/USBANLZ/P%03d/ANLZ%04d.%s", idx, idx, ext)
}

func issue381TrackRel(idx int) string {
	return fmt.Sprintf("Contents/Track%02d.wav", idx)
}

func issue381Str(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 4+2*len(u))
	b[0] = 0x90
	binary.LittleEndian.PutUint16(b[1:], uint16(len(b)))
	for i, v := range u {
		binary.LittleEndian.PutUint16(b[4+2*i:], v)
	}
	return b
}

func issue381PlaylistRow(id, parent, order uint32, name string) []byte {
	b := make([]byte, 20)
	binary.LittleEndian.PutUint32(b, parent)
	binary.LittleEndian.PutUint32(b[8:], order)
	binary.LittleEndian.PutUint32(b[12:], id)
	return append(b, issue381Str(name)...)
}

func issue381EntryRow(order, track, list uint32) []byte {
	b := make([]byte, 12)
	binary.LittleEndian.PutUint32(b, order)
	binary.LittleEndian.PutUint32(b[4:], track)
	binary.LittleEndian.PutUint32(b[8:], list)
	return b
}

// issue381BuildPDB creates a multi-track export.pdb where track i owns its own
// dedicated ANLZ file so individual track cue edits only alter that track's ANLZ.
func issue381BuildPDB(n int, fileSize uint32) []byte {
	le := binary.LittleEndian
	types := []uint32{0, 7, 8}
	rows := make([][][]byte, len(types))
	for i := 1; i <= n; i++ {
		b := make([]byte, 136)
		le.PutUint32(b[8:], 48000)
		le.PutUint32(b[16:], fileSize)
		le.PutUint32(b[56:], 12000)
		le.PutUint32(b[72:], uint32(i))
		le.PutUint16(b[82:], 24)
		le.PutUint16(b[84:], 2)
		for j := 0; j < 21; j++ {
			s := ""
			switch j {
			case 14:
				s = "/" + issue381ANLZRel(i, "DAT")
			case 17:
				s = fmt.Sprintf("Track %02d", i)
			case 20:
				s = "/" + issue381TrackRel(i)
			}
			le.PutUint16(b[94+2*j:], uint16(len(b)))
			b = append(b, issue381Str(s)...)
		}
		rows[0] = append(rows[0], b)
		rows[2] = append(rows[2], issue381EntryRow(uint32(i), uint32(i), 1))
	}
	rows[1] = [][]byte{issue381PlaylistRow(1, 0, 1, "Cue Sync Set")}

	out := make([]byte, testfixture.PageSize)
	le.PutUint32(out[4:], testfixture.PageSize)
	le.PutUint32(out[8:], uint32(len(types)))
	for ti, typ := range types {
		first := len(out) / testfixture.PageSize
		left := rows[ti]
		for len(left) > 0 {
			num := len(out) / testfixture.PageSize
			p := make([]byte, testfixture.PageSize)
			le.PutUint32(p[4:], uint32(num))
			le.PutUint32(p[8:], typ)
			p[27] = 0x24
			off, count := 40, 0
			for count < len(left) && off+len(left[count])+((count+16)/16)*36 <= testfixture.PageSize {
				row := left[count]
				copy(p[off:], row)
				base := testfixture.PageSize - (count/16)*36
				le.PutUint16(p[base-6-2*(count%16):], uint16(off-40))
				le.PutUint16(p[base-4:], le.Uint16(p[base-4:])|1<<uint(count%16))
				off += len(row)
				count++
			}
			if count == 0 {
				panic("issue381BuildPDB row exceeds page")
			}
			le.PutUint16(p[24:], uint16(count))
			le.PutUint16(p[30:], uint16(off-40))
			left = left[count:]
			if len(left) > 0 {
				le.PutUint32(p[12:], uint32(num+1))
			}
			out = append(out, p...)
		}
		h := out[28+16*ti:]
		le.PutUint32(h, typ)
		le.PutUint32(h[8:], uint32(first))
		le.PutUint32(h[12:], uint32(len(out)/testfixture.PageSize-1))
	}
	le.PutUint32(out[12:], uint32(len(out)/testfixture.PageSize))
	return out
}

func issue381WriteOneLibrary(t *testing.T, mount string, n int, cues map[int][]rekordbox.Cue, ts time.Time) {
	t.Helper()
	plainSrc := filepath.Join("..", "rekordbox", "testdata", "sqlcipher4_onelibrary_decrypted.db")
	encSrc := filepath.Join("..", "rekordbox", "testdata", "sqlcipher4_onelibrary.db")
	raw, err := os.ReadFile(plainSrc)
	if err != nil {
		t.Fatal(err)
	}
	plainPath := filepath.Join(t.TempDir(), "onelibrary.db")
	if err := os.WriteFile(plainPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", plainPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		PRAGMA journal_mode=DELETE;
		ALTER TABLE content ADD COLUMN analysisDataFilePath varchar;
		DELETE FROM content;
		DELETE FROM cue;
	`)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	cueID := 1
	for i := 1; i <= n; i++ {
		if _, err := db.Exec(
			`INSERT INTO content(content_id,title,bpmx100,length,path,samplingRate,djComment,analysisDataFilePath) VALUES(?,?,?,?,?,?,?,?)`,
			i, fmt.Sprintf("Track %02d", i), 12000, 3, "/"+issue381TrackRel(i), 48000, "", "/"+issue381ANLZRel(i, "DAT"),
		); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		for _, c := range cues[i] {
			isAct := 0
			if c.Active {
				isAct = 1
			}
			if _, err := db.Exec(
				`INSERT INTO cue(cue_id,content_id,kind,colorTableIndex,cueComment,isActiveLoop,beatLoopNumerator,beatLoopDenominator,inUsec,outUsec) VALUES(?,?,?,?,?,?,?,?,?,?)`,
				cueID, i, int(c.HotCue), int(c.ColorID), c.Name, isAct, 0, 0, int64(c.TimeMS)*1000, int64(c.EndMS)*1000,
			); err != nil {
				_ = db.Close()
				t.Fatal(err)
			}
			cueID++
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	salt, err := rekordbox.ReadSQLCipherSalt(encSrc)
	if err != nil {
		t.Fatal(err)
	}
	if len(salt) != 16 {
		var rnd [16]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			t.Fatal(err)
		}
		salt = rnd[:]
	}
	onePath := filepath.Join(mount, "PIONEER", "rekordbox", "exportLibrary.db")
	p2WriteEncryptedExport(t, onePath, plainPath, salt)
	if err := os.Chtimes(onePath, ts, ts); err != nil {
		t.Fatal(err)
	}
}

func issue381WriteTrackANLZ(t *testing.T, mount string, idx int, cues []rekordbox.Cue, ts time.Time) {
	t.Helper()
	datOut, _, err := rekordbox.RewriteANLZCues(testfixture.DAT(), cues, false, false)
	if err != nil {
		t.Fatalf("RewriteANLZCues DAT %d: %v", idx, err)
	}
	extOut, _, err := rekordbox.RewriteANLZCues(testfixture.EXT(), cues, true, false)
	if err != nil {
		t.Fatalf("RewriteANLZCues EXT %d: %v", idx, err)
	}
	for rel, raw := range map[string][]byte{
		issue381ANLZRel(idx, "DAT"): datOut,
		issue381ANLZRel(idx, "EXT"): extOut,
		issue381ANLZRel(idx, "2EX"): testfixture.EX2(),
	} {
		testfixture.Write(t, mount, rel, raw)
		if err := os.Chtimes(filepath.Join(mount, rel), ts, ts); err != nil {
			t.Fatal(err)
		}
	}
}

func issue381Stick(t *testing.T, n int, withOneLibrary bool, initTime time.Time) (string, map[int][]rekordbox.Cue) {
	t.Helper()
	base := t.TempDir()
	t.Setenv(rbstate.StageEnv, filepath.Join(base, "stage"))
	mount := filepath.Join(base, "stick")
	wav := testfixture.WAV(false)
	cues := make(map[int][]rekordbox.Cue, n)
	for i := 1; i <= n; i++ {
		testfixture.Write(t, mount, issue381TrackRel(i), wav)
		if err := os.Chtimes(filepath.Join(mount, issue381TrackRel(i)), initTime, initTime); err != nil {
			t.Fatal(err)
		}
		c := []rekordbox.Cue{{
			HotCue:    1,
			TimeMS:    500,
			Name:      "InitA",
			Color:     [4]byte{255, 0x30, 0x5a, 0xff},
			ColorCode: 1,
			ColorID:   1,
		}}
		cues[i] = c
		issue381WriteTrackANLZ(t, mount, i, c, initTime)
	}
	pdbRel := "PIONEER/rekordbox/export.pdb"
	testfixture.Write(t, mount, pdbRel, issue381BuildPDB(n, uint32(len(wav))))
	if err := os.Chtimes(filepath.Join(mount, pdbRel), initTime, initTime); err != nil {
		t.Fatal(err)
	}
	if withOneLibrary {
		issue381WriteOneLibrary(t, mount, n, cues, initTime)
	}
	return mount, cues
}

func issue381ReExportUpdatedCues(t *testing.T, mount string, n int, cues map[int][]rekordbox.Cue, updated []int, withOneLibrary bool, ts time.Time) {
	t.Helper()
	for _, idx := range updated {
		cues[idx] = []rekordbox.Cue{
			{
				HotCue:    1,
				TimeMS:    1200,
				Name:      "NewDrop",
				Color:     [4]byte{255, 0x00, 0xe0, 0xff},
				ColorCode: 9,
				ColorID:   9,
			},
			{
				HotCue:    2,
				TimeMS:    1800,
				Name:      "Drop2",
				Color:     [4]byte{255, 0x50, 0xb4, 0xff},
				ColorCode: 5,
				ColorID:   5,
			},
		}
		issue381WriteTrackANLZ(t, mount, idx, cues[idx], ts)
	}
	pdbRel := "PIONEER/rekordbox/export.pdb"
	testfixture.Write(t, mount, pdbRel, issue381BuildPDB(n, uint32(len(testfixture.WAV(false)))))
	if err := os.Chtimes(filepath.Join(mount, pdbRel), ts, ts); err != nil {
		t.Fatal(err)
	}
	if withOneLibrary {
		issue381WriteOneLibrary(t, mount, n, cues, ts)
	}
}

func issue381StageTracks(t *testing.T, mount string, indices ...int) {
	t.Helper()
	s := snapshot(t, mount)
	r, files := mustSources(t, mount)
	libs, _, err := ReadSources(context.Background(), r, mount, files, nil)
	if err != nil {
		t.Fatal(err)
	}
	view, err := BuildView(libs, s.Layout, "")
	if err != nil {
		t.Fatal(err)
	}
	byKey := make(map[string]ViewTrack, len(view.Tracks))
	for _, vt := range view.Tracks {
		byKey[vt.Key] = vt
	}
	stage, err := rbstate.OpenStage(s.LibraryUUID)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()

	for _, idx := range indices {
		key := rbstate.FoldPath(issue381TrackRel(idx))
		vt, ok := byKey[key]
		if !ok {
			t.Fatalf("missing ViewTrack for %s", key)
		}
		var merged *rekordbox.Analysis
		var anlzSigs []rbstate.FileSig
		for _, ext := range []string{"DAT", "EXT", "2EX"} {
			rel := issue381ANLZRel(idx, ext)
			p := filepath.Join(mount, rel)
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			a, err := rekordbox.ParseAnalysis(raw)
			if err != nil {
				t.Fatal(err)
			}
			if merged == nil {
				merged = a
			} else {
				merged.Merge(a)
			}
			anlzSigs = append(anlzSigs, rbstate.FileSig{Rel: rel, Size: info.Size(), MTimeNS: info.ModTime().UnixNano()})
		}
		auInfo, err := os.Stat(filepath.Join(mount, vt.Rel))
		if err != nil {
			t.Fatal(err)
		}
		tr := vt.Track
		tr.SampleRate, tr.Duration = 48000, 3
		perf, err := enginedb.EncodePerformance(tr, merged)
		if err != nil {
			t.Fatal(err)
		}
		rec := &rbstate.Staged{
			Key: key,
			Rel: vt.Rel,
			Sig: rbstate.TrackSig{
				Rules: rbstate.Rules,
				Row:   vt.Hash,
				Audio: rbstate.FileSig{Rel: vt.Rel, Size: auInfo.Size(), MTimeNS: auInfo.ModTime().UnixNano()},
				ANLZ:  anlzSigs,
			},
			Facts: rbstate.Facts{Duration: 3, SampleRate: 48000},
			Perf: rbstate.Perf{
				TrackData:   perf.TrackData,
				Overview:    perf.Overview,
				Beats:       perf.Beats,
				QuickCues:   perf.QuickCues,
				Loops:       perf.Loops,
				ActiveLoops: perf.ActiveLoops,
				Complete:    perf.Complete,
			},
			Digest: enginedb.WrittenDigest(perf.Beats, perf.QuickCues, perf.Loops),
		}
		if err := stage.Put(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := stage.MarkVerified(rbstate.Stamp(s.Layout, files, "")); err != nil {
		t.Fatal(err)
	}
}

func issue381AssertHotCue(t *testing.T, p rbstate.Perf, slot int, wantMS uint32, wantName string) {
	t.Helper()
	dc, err := enginedb.ParseDeckCuesAndLoops(p.TrackData, p.QuickCues, p.Loops, int64(p.ActiveLoops))
	if err != nil {
		t.Fatalf("ParseDeckCuesAndLoops: %v", err)
	}
	hc := dc.HotCues[slot-1]
	if hc == nil {
		t.Fatalf("slot %d hot cue missing (%+v)", slot, dc.HotCues)
	}
	gotMS := hc.Samples * 1000.0 / dc.SampleRate
	if math.Abs(gotMS-float64(wantMS)) > 2.0 || hc.Name != wantName {
		t.Fatalf("slot %d cue got=(%.1fms, %q), want=(%dms, %q)", slot, gotMS, hc.Name, wantMS, wantName)
	}
}

func issue381WriteDeckEditToDB(t *testing.T, mount string, trackID int64, timeMS uint32, name string, activeLoops int64) {
	t.Helper()
	deckPerf, err := enginedb.EncodePerformance(
		rekordbox.Track{SampleRate: 48000, Duration: 3},
		&rekordbox.Analysis{Cues: []rekordbox.Cue{{
			HotCue:    1,
			TimeMS:    timeMS,
			Name:      name,
			Color:     [4]byte{255, 0x10, 0x90, 0xff},
			ColorCode: 2,
			ColorID:   2,
		}}},
	)
	if err != nil {
		t.Fatal(err)
	}
	db := openStickDB(t, mount)
	defer db.Close()
	if _, err := db.Exec(
		`UPDATE PerformanceData SET quickCues=?, loops=?, activeOnLoadLoops=? WHERE trackId=?`,
		deckPerf.QuickCues, deckPerf.Loops, activeLoops, trackID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE Track SET isAnalyzed=1 WHERE id=?`, trackID); err != nil {
		t.Fatal(err)
	}
}

// TestIssue381OnDemandReExportSyncsUpdatedCuesAndPreservesDeckEdits covers Issue #381-2 in OnDemand
// mode across both Device Library and OneLibrary USB exports: updated Rekordbox cues invalidate
// PerfApplied and C-hook filled.jsonl rows (both pre-mount and promoted) plus stale stage entries,
// unchanged tracks stay intact, and deck-edited tracks (including C-hook+edit) keep their edits.
func TestIssue381OnDemandReExportSyncsUpdatedCuesAndPreservesDeckEdits(t *testing.T) {
	for _, tc := range []struct {
		name           string
		withOneLibrary bool
	}{
		{name: "DeviceLibrary", withOneLibrary: false},
		{name: "OneLibrary", withOneLibrary: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t0 := time.Unix(1700000000, 0)
			mount, cues := issue381Stick(t, 6, tc.withOneLibrary, t0)
			mountNow(t, mount, MountOptions{OnDemand: false, Publish: true})

			// Populate Tracks 1 and 3 via stage -> PerfApplied.
			issue381StageTracks(t, mount, 1, 3)
			mountNow(t, mount, MountOptions{OnDemand: false, Publish: true})

			s := snapshot(t, mount)
			uuid := s.LibraryUUID
			tr5 := trackOf(t, s, issue381TrackRel(5))
			p5Init := onDemandPerf(t, mount, uuid, tr5)
			issue381AssertHotCue(t, p5Init, 1, 500, "InitA")
			if !hookFill(t, mount, uuid, tr5, p5Init, rbstate.Rules) {
				t.Fatalf("hookFill Track 5 failed")
			}
			// Load Track 6 via hook, edit it on deck, stage 5 & 6, and apply via Full mount so 5 becomes PerfApplied and 6 PerfDeck.
			tr6 := trackOf(t, s, issue381TrackRel(6))
			p6Init := onDemandPerf(t, mount, uuid, tr6)
			if !hookFill(t, mount, uuid, tr6, p6Init, rbstate.Rules) {
				t.Fatalf("hookFill Track 6 failed")
			}
			issue381WriteDeckEditToDB(t, mount, tr6.EngineID, 2600, "Deck6", 0)
			issue381StageTracks(t, mount, 5, 6)
			mountNow(t, mount, MountOptions{OnDemand: false, Publish: true})

			s = snapshot(t, mount)
			if tr := trackOf(t, s, issue381TrackRel(5)); tr.Perf != rbstate.PerfApplied {
				t.Fatalf("Track 5 state=%v, want PerfApplied after Full commit mount", tr.Perf)
			}
			if tr := trackOf(t, s, issue381TrackRel(6)); tr.Perf != rbstate.PerfDeck {
				t.Fatalf("Track 6 state=%v, want PerfDeck before re-export", tr.Perf)
			}

			// Switch the stick to OnDemand mode for active session loads before eject.
			mountNow(t, mount, MountOptions{OnDemand: true, Publish: true})
			s = snapshot(t, mount)

			// Now simulate active OnDemand session before eject:
			// - Track 2: C-hook filled directly (stays in filled.jsonl without an intermediate applyStaged mount)
			// - Track 4: C-hook filled AND then edited by DJ on deck
			tr2 := trackOf(t, s, issue381TrackRel(2))
			p2Init := onDemandPerf(t, mount, uuid, tr2)
			issue381AssertHotCue(t, p2Init, 1, 500, "InitA")
			if !hookFill(t, mount, uuid, tr2, p2Init, rbstate.Rules) {
				t.Fatalf("hookFill Track 2 failed")
			}
			tr4 := trackOf(t, s, issue381TrackRel(4))
			p4Init := onDemandPerf(t, mount, uuid, tr4)
			if !hookFill(t, mount, uuid, tr4, p4Init, rbstate.Rules) {
				t.Fatalf("hookFill Track 4 failed")
			}
			issue381WriteDeckEditToDB(t, mount, tr4.EngineID, 2400, "Deck4", 0)

			// Seed stale stage entries for Track 2 and Track 5 too so re-export must drop them.
			issue381StageTracks(t, mount, 2, 5)

			tr3 := trackOf(t, s, issue381TrackRel(3))
			before3 := readPerfRow(t, mount, tr3.EngineID)
			before4 := readPerfRow(t, mount, tr4.EngineID)
			before6 := readPerfRow(t, mount, tr6.EngineID)
			if before3.untouched() || before4.untouched() || before6.untouched() {
				t.Fatalf("expected populated rows before re-export")
			}

			// Re-export USB in Rekordbox with updated Cue Points on Tracks 1, 2, 4, 5, 6 (Track 3 untouched).
			issue381ReExportUpdatedCues(t, mount, 6, cues, []int{1, 2, 4, 5, 6}, tc.withOneLibrary, t0.Add(15*time.Second))

			// Remount in OnDemand mode.
			mountNow(t, mount, MountOptions{OnDemand: true, Publish: true})
			after := snapshot(t, mount)

			// Tracks 1, 2, 5 must be reset to untouched stubs so OnDemand loads the updated Rekordbox cues,
			// with ExportRefresh cleared once the reset completed.
			for _, idx := range []int{1, 2, 5} {
				tr := trackOf(t, after, issue381TrackRel(idx))
				if row := readPerfRow(t, mount, tr.EngineID); !row.untouched() {
					t.Fatalf("Track %d m.db row not reset after re-export: analyzed=%v", idx, row.analyzed)
				}
				if tr.Perf != rbstate.PerfNone || tr.ExportRefresh {
					t.Fatalf("Track %d state=(perf=%v, er=%v), want (PerfNone, false)", idx, tr.Perf, tr.ExportRefresh)
				}
			}

			// Stale stage entries for updated tracks must have been dropped.
			stage, err := rbstate.OpenStage(after.LibraryUUID)
			if err != nil {
				t.Fatal(err)
			}
			for _, idx := range []int{1, 2, 5} {
				key := rbstate.FoldPath(issue381TrackRel(idx))
				if rec, gerr := stage.Get(key); gerr == nil && rec != nil {
					_ = stage.Close()
					t.Fatalf("Track %d stale stage entry still exists after re-export", idx)
				}
			}
			_ = stage.Close()

			// Unchanged Track 3 must keep its PerfApplied row untouched.
			if after3 := readPerfRow(t, mount, tr3.EngineID); !after3.same(before3) {
				t.Fatalf("Track 3 unchanged row was altered on re-export")
			}
			if tr := trackOf(t, after, issue381TrackRel(3)); tr.Perf != rbstate.PerfApplied || tr.ExportRefresh {
				t.Fatalf("Track 3 state=(perf=%v, er=%v), want (PerfApplied, false)", tr.Perf, tr.ExportRefresh)
			}

			// Deck-edited Track 4 (C-hook + edit) and Track 6 (PerfDeck) must preserve 100% of deck edits!
			if after4 := readPerfRow(t, mount, tr4.EngineID); !after4.same(before4) {
				t.Fatalf("Track 4 deck-edited row overwritten on re-export")
			}
			if tr := trackOf(t, after, issue381TrackRel(4)); tr.Perf != rbstate.PerfDeck {
				t.Fatalf("Track 4 state=%v, want PerfDeck", tr.Perf)
			}
			if after6 := readPerfRow(t, mount, tr6.EngineID); !after6.same(before6) {
				t.Fatalf("Track 6 PerfDeck row overwritten on re-export")
			}
			if tr := trackOf(t, after, issue381TrackRel(6)); tr.Perf != rbstate.PerfDeck {
				t.Fatalf("Track 6 state=%v, want PerfDeck", tr.Perf)
			}

			// Simulate loading updated Tracks 1, 2, and 5 via OnDemand hook: must receive NEW Rekordbox cues!
			for _, idx := range []int{1, 2, 5} {
				tr := trackOf(t, after, issue381TrackRel(idx))
				pNew := onDemandPerf(t, mount, after.LibraryUUID, tr)
				issue381AssertHotCue(t, pNew, 1, 1200, "NewDrop")
				issue381AssertHotCue(t, pNew, 2, 1800, "Drop2")
				if !hookFill(t, mount, after.LibraryUUID, tr, pNew, rbstate.Rules) {
					t.Fatalf("hookFill updated Track %d failed", idx)
				}
			}

			// Immediate subsequent unchanged OnDemand mount keeps Tracks 1, 2, 5 populated with the new cues.
			mountNow(t, mount, MountOptions{OnDemand: true, Publish: true})
			final := snapshot(t, mount)
			for _, idx := range []int{1, 2, 5} {
				tr := trackOf(t, final, issue381TrackRel(idx))
				if tr.ExportRefresh {
					t.Fatalf("Track %d post-load ExportRefresh=%v, want false", idx, tr.ExportRefresh)
				}
				pRow := readPerfRow(t, mount, tr.EngineID)
				if pRow.untouched() {
					t.Fatalf("Track %d unexpectedly reset on unchanged remount", idx)
				}
				issue381AssertHotCue(t, rbstate.Perf{QuickCues: pRow.cues, Loops: pRow.loops, ActiveLoops: uint32(pRow.active.Int64), TrackData: mustReadTrackData(t, mount, tr.EngineID)}, 1, 1200, "NewDrop")
			}
			if !readPerfRow(t, mount, tr3.EngineID).same(before3) || !readPerfRow(t, mount, tr4.EngineID).same(before4) || !readPerfRow(t, mount, tr6.EngineID).same(before6) {
				t.Fatalf("unexpected row mutation on subsequent unchanged mount")
			}
		})
	}
}

func mustReadTrackData(t *testing.T, mount string, id int64) []byte {
	t.Helper()
	db := openStickDB(t, mount)
	defer db.Close()
	var td []byte
	if err := db.QueryRow(`SELECT trackData FROM PerformanceData WHERE trackId=?`, id).Scan(&td); err != nil {
		t.Fatal(err)
	}
	return td
}

// TestIssue381OnDemandBackgroundNextSyncsUpdatedCues verifies FillInBackground in OnDemand mode
// prepares .rb-next.db with reset stubs when Rekordbox cues change on a re-exported USB stick.
func TestIssue381OnDemandBackgroundNextSyncsUpdatedCues(t *testing.T) {
	t0 := time.Unix(1700000100, 0)
	mount, cues := issue381Stick(t, 4, false, t0)
	mountNow(t, mount, MountOptions{OnDemand: false, Publish: true})
	issue381StageTracks(t, mount, 1, 3, 4)
	mountNow(t, mount, MountOptions{OnDemand: false, Publish: true})

	s := snapshot(t, mount)
	tr4 := trackOf(t, s, issue381TrackRel(4))
	issue381WriteDeckEditToDB(t, mount, tr4.EngineID, 2200, "DeckLoop4", 1)
	mountNow(t, mount, MountOptions{OnDemand: false, Publish: true})

	// Switch to OnDemand mode, then C-hook fill Track 2 before re-export.
	mountNow(t, mount, MountOptions{OnDemand: true, Publish: true})
	s = snapshot(t, mount)
	tr2 := trackOf(t, s, issue381TrackRel(2))
	p2 := onDemandPerf(t, mount, s.LibraryUUID, tr2)
	if !hookFill(t, mount, s.LibraryUUID, tr2, p2, rbstate.Rules) {
		t.Fatalf("hookFill Track 2 failed")
	}
	before3 := readPerfRow(t, mount, trackOf(t, s, issue381TrackRel(3)).EngineID)
	before4 := readPerfRow(t, mount, tr4.EngineID)

	// Re-export USB updating cues on Tracks 1, 2, 4 (Track 3 untouched) BEFORE mount runs.
	issue381ReExportUpdatedCues(t, mount, 4, cues, []int{1, 2, 4}, false, t0.Add(20*time.Second))

	fres, err := FillInBackground(context.Background(), mount, FillOptions{OnDemand: true})
	if err != nil {
		t.Fatalf("FillInBackground: %v", err)
	}
	if !fres.Publish {
		t.Fatalf("expected FillInBackground(OnDemand: true) to stage .rb-next.db for updated cues")
	}

	// Swap window publishes the prepared next library.
	mountNow(t, mount, MountOptions{OnDemand: true, Publish: true})
	after := snapshot(t, mount)

	for _, idx := range []int{1, 2} {
		tr := trackOf(t, after, issue381TrackRel(idx))
		if row := readPerfRow(t, mount, tr.EngineID); !row.untouched() {
			t.Fatalf("Track %d not reset by OnDemand background next publish", idx)
		}
		pNew := onDemandPerf(t, mount, after.LibraryUUID, tr)
		issue381AssertHotCue(t, pNew, 1, 1200, "NewDrop")
	}
	if !readPerfRow(t, mount, trackOf(t, after, issue381TrackRel(3)).EngineID).same(before3) {
		t.Fatalf("Track 3 unchanged row altered by OnDemand next publish")
	}
	if !readPerfRow(t, mount, tr4.EngineID).same(before4) {
		t.Fatalf("Track 4 PerfDeck row altered by OnDemand next publish")
	}
}

// TestIssue381FullModeReExportSyncsPerfAppliedAndFilledAndPreservesDeck covers Issue #381-2 in
// Full background mode: re-exported cues update PerfApplied and C-hook filled tracks while
// deck edits (including activeOnLoadLoops changes) are preserved as PerfDeck.
func TestIssue381FullModeReExportSyncsPerfAppliedAndFilledAndPreservesDeck(t *testing.T) {
	t0 := time.Unix(1700000200, 0)
	mount, cues := issue381Stick(t, 4, false, t0)
	mountNow(t, mount, MountOptions{Full: true, OnDemand: false, Publish: true})
	issue381StageTracks(t, mount, 1, 3)
	mountNow(t, mount, MountOptions{Full: true, OnDemand: false, Publish: true})

	s := snapshot(t, mount)
	tr2 := trackOf(t, s, issue381TrackRel(2))
	p2 := onDemandPerf(t, mount, s.LibraryUUID, tr2)
	if !hookFill(t, mount, s.LibraryUUID, tr2, p2, rbstate.Rules) {
		t.Fatalf("hookFill Track 2 failed")
	}
	// Track 4: C-hook filled + DJ toggled activeOnLoadLoops on the deck (active loops must stay protected!).
	tr4 := trackOf(t, s, issue381TrackRel(4))
	p4 := onDemandPerf(t, mount, s.LibraryUUID, tr4)
	if !hookFill(t, mount, s.LibraryUUID, tr4, p4, rbstate.Rules) {
		t.Fatalf("hookFill Track 4 failed")
	}
	engineWrites(t, mount, fmt.Sprintf(`UPDATE PerformanceData SET activeOnLoadLoops=1 WHERE trackId=%d`, tr4.EngineID))

	before3 := readPerfRow(t, mount, trackOf(t, s, issue381TrackRel(3)).EngineID)
	before4 := readPerfRow(t, mount, tr4.EngineID)

	// Re-export USB updating cues on Tracks 1, 2, 4 (Track 3 untouched).
	issue381ReExportUpdatedCues(t, mount, 4, cues, []int{1, 2, 4}, false, t0.Add(25*time.Second))

	// Initial Full mount notices the changed export without touching Track 4's deck edit.
	mountNow(t, mount, MountOptions{Full: true, OnDemand: false, Publish: true})
	if !readPerfRow(t, mount, tr4.EngineID).same(before4) {
		t.Fatalf("Track 4 deck-edited activeOnLoadLoops overwritten on mount")
	}

	// Background job re-fills updated Tracks 1 & 2 cleanly from the re-exported ANLZ, and Publish commits them.
	res, err := FillInBackground(context.Background(), mount, FillOptions{OnDemand: false})
	if err != nil {
		t.Fatalf("FillInBackground(Full): %v", err)
	}
	if !res.Publish {
		t.Fatalf("expected FillInBackground(Full) to publish updated tracks")
	}
	mountNow(t, mount, MountOptions{Full: true, OnDemand: false, Publish: true})

	after := snapshot(t, mount)
	for _, idx := range []int{1, 2} {
		tr := trackOf(t, after, issue381TrackRel(idx))
		if tr.Perf != rbstate.PerfApplied {
			t.Fatalf("Track %d state=%v, want PerfApplied after Full refill", idx, tr.Perf)
		}
		pRow := readPerfRow(t, mount, tr.EngineID)
		issue381AssertHotCue(t, rbstate.Perf{
			TrackData:   mustReadTrackData(t, mount, tr.EngineID),
			QuickCues:   pRow.cues,
			Loops:       pRow.loops,
			ActiveLoops: uint32(pRow.active.Int64),
		}, 1, 1200, "NewDrop")
	}
	if !readPerfRow(t, mount, trackOf(t, after, issue381TrackRel(3)).EngineID).same(before3) {
		t.Fatalf("Track 3 unchanged row altered in Full mode")
	}
	if tr := trackOf(t, after, issue381TrackRel(4)); tr.Perf != rbstate.PerfDeck {
		t.Fatalf("Track 4 state=%v, want PerfDeck (activeOnLoadLoops edit must not be overwritten)", tr.Perf)
	}
	if !readPerfRow(t, mount, tr4.EngineID).same(before4) {
		t.Fatalf("Track 4 PerfDeck row altered in Full mode")
	}
}
