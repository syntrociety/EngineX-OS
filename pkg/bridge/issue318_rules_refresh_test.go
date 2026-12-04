package bridge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	"github.com/Cd1s/EngineX-OS/pkg/compat"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
	"github.com/Cd1s/EngineX-OS/pkg/rekordbox"
)

// #318 upgrade path on an on-demand stick: a replica of the reporter's sequence. A stick is
// imported by the build before last (5.3.0.5-r1, rules 5), tracks are loaded and filled by the
// deck's UI hook, the build before this one (r2, rules 6) bumps the rules and more tracks are
// loaded, and then this build (rules 7) mounts it. The rules of the two older builds are taken
// relative to rbstate.Rules, so the same test shows the bug on the code before the fix (where
// they are 4 and 5) and its fix on this one.

// hookFillSQL is sc_rbs_fill_sql (tools/ui-mod/rekordbox_stage.h): the fill only of a row as the
// insert left it (SC_RBS_UNTOUCHED, SC_RBS_INSERT_CUES), of the library uuid.
const hookFillSQL = `UPDATE PerformanceData SET trackData=?, overviewWaveFormData=?, beatData=?, quickCues=?, loops=?,
	activeOnLoadLoops=?, thirdPartySourceId=NULL
	WHERE trackId=? AND trackData IS NULL AND beatData IS NULL AND overviewWaveFormData IS NULL
	AND (thirdPartySourceId = 1 OR (thirdPartySourceId IS NULL AND quickCues IS NULL AND loops IS NULL))
	AND (SELECT uuid FROM Information) = ?`

func openStickDB(t *testing.T, mount string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dbDir(mount), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// hookFill is the UI hook's load of one track: the fill on Engine's connection, then the line of
// filled.jsonl it appends (sc_rbs_journal). It reports whether the row was filled.
func hookFill(t *testing.T, mount, uuid string, tr *rbstate.Track, p rbstate.Perf, rules int) bool {
	t.Helper()
	db := openStickDB(t, mount)
	defer db.Close()
	res, err := db.Exec(hookFillSQL, p.TrackData, p.Overview, p.Beats, p.QuickCues, p.Loops, int64(p.ActiveLoops), tr.EngineID, uuid)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false
	}
	if _, err = db.Exec(`UPDATE Track SET isAnalyzed=1 WHERE id=?`, tr.EngineID); err != nil {
		t.Fatal(err)
	}
	root, err := rbstate.StageRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, uuid)
	if err = os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	line, _ := json.Marshal(map[string]any{
		"id":   tr.EngineID,
		"k":    tr.Key,
		"wr":   base64.StdEncoding.EncodeToString(enginedb.WrittenDigest(p.Beats, p.QuickCues, p.Loops)),
		"wrnm": base64.StdEncoding.EncodeToString(writtenDigestIgnoringMainCueTail(p.Beats, p.QuickCues, p.Loops)),
		"al":   p.ActiveLoops,
		"v":    rules,
		"w":    tr.Row,
		"at":   1700000000,
	})
	f, err := os.OpenFile(filepath.Join(dir, "filled.jsonl"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = f.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	return true
}

// windowWrite is a window's applyStaged of an older build: the row and the snapshot's record.
func windowWrite(t *testing.T, mount string, tr *rbstate.Track, p rbstate.Perf, rules int) {
	t.Helper()
	db := openStickDB(t, mount)
	defer db.Close()
	if _, err := db.Exec(`UPDATE PerformanceData SET trackData=?, overviewWaveFormData=?, beatData=?, quickCues=?, loops=?, activeOnLoadLoops=?, thirdPartySourceId=NULL WHERE trackId=?`,
		p.TrackData, p.Overview, p.Beats, p.QuickCues, p.Loops, int64(p.ActiveLoops), tr.EngineID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE Track SET isAnalyzed=1 WHERE id=?`, tr.EngineID); err != nil {
		t.Fatal(err)
	}
	tr.Perf, tr.Written = rbstate.PerfApplied, enginedb.WrittenDigest(p.Beats, p.QuickCues, p.Loops)
	tr.Built = rbstate.TrackSig{Rules: rules, Row: tr.Row, Audio: rbstate.FileSig{Rel: tr.Rel, Size: 1, MTimeNS: 1}}
	tr.FastCues, tr.FastLoops, tr.FastActive, tr.FastKnown = nil, nil, 0, false
}

// perfAt is the track's performance data as a build that trims offset samples encodes it: the
// shared ANLZ fixture, the export's cues, the file's own header.
func perfAt(t *testing.T, mount string, vt *ViewTrack, offset int) rbstate.Perf {
	t.Helper()
	rt := vt.Track
	info, err := compat.AudioHeader(filepath.Join(mount, filepath.FromSlash(vt.Rel)))
	if err != nil {
		t.Fatal(err)
	}
	rt.SampleRate, rt.SampleCount, rt.Duration, rt.StartOffsetSamples = info.SampleRate, info.Samples, info.Duration, offset
	a, err := rekordbox.ParseAnalysis(testfixture.DAT())
	if err != nil {
		t.Fatal(err)
	}
	for _, more := range [][]byte{testfixture.EXT(), testfixture.EX2()} {
		b, err := rekordbox.ParseAnalysis(more)
		if err != nil {
			t.Fatal(err)
		}
		a.Merge(b)
	}
	if len(rt.Cues) > 0 {
		a.Merge(&rekordbox.Analysis{Cues: rt.Cues})
	}
	p, err := enginedb.EncodePerformance(rt, a)
	if err != nil {
		t.Fatal(err)
	}
	return rbstate.Perf{TrackData: p.TrackData, Overview: p.Overview, Beats: p.Beats, QuickCues: p.QuickCues, Loops: p.Loops, ActiveLoops: p.ActiveLoops, Complete: true}
}

// onDemandPerf is what this build's stream-sync answers the hook for the track (OnDemandBuilder).
func onDemandPerf(t *testing.T, mount, uuid string, tr *rbstate.Track) rbstate.Perf {
	t.Helper()
	got, err := NewOnDemandBuilder().Build(context.Background(), OnDemandRequest{Mount: mount, UUID: uuid, EnginePath: "../" + tr.Rel, EngineID: tr.EngineID, EngineKey: -1})
	if err != nil {
		t.Fatalf("on-demand build of %s: %v", tr.Rel, err)
	}
	if got.Rules != rbstate.Rules {
		t.Fatalf("on-demand build of %s: rules %d, want %d", tr.Rel, got.Rules, rbstate.Rules)
	}
	p, err := rbstate.DecodePerf(got.RBXA1)
	if err != nil {
		t.Fatal(err)
	}
	p.ActiveLoops = got.ActiveLoops
	return p
}

// firstMarker is the sample position of the first marker of a beatData's default grid.
func firstMarker(t *testing.T, beats []byte) float64 {
	t.Helper()
	raw, err := enginedb.QUncompress(beats, 8<<20)
	if err != nil || len(raw) < 17+8+24 || binary.BigEndian.Uint64(raw[17:]) == 0 {
		t.Fatalf("beatData without a grid: %v (%d bytes)", err, len(raw))
	}
	return math.Float64frombits(binary.LittleEndian.Uint64(raw[25:]))
}

type perfRow struct {
	trackData, overview, beats, cues, loops []byte
	active, mark                            sql.NullInt64
	analyzed                                int64
}

func readPerfRow(t *testing.T, mount string, id int64) perfRow {
	t.Helper()
	db := openStickDB(t, mount)
	defer db.Close()
	var r perfRow
	if err := db.QueryRow(`SELECT p.trackData, p.overviewWaveFormData, p.beatData, p.quickCues, p.loops, p.activeOnLoadLoops, p.thirdPartySourceId, COALESCE(t.isAnalyzed,0)
		FROM PerformanceData p JOIN Track t ON t.id=p.trackId WHERE p.trackId=?`, id).Scan(
		&r.trackData, &r.overview, &r.beats, &r.cues, &r.loops, &r.active, &r.mark, &r.analyzed); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r perfRow) untouched() bool { return r.trackData == nil && r.beats == nil && r.overview == nil }

func (r perfRow) same(o perfRow) bool {
	return bytes.Equal(r.trackData, o.trackData) && bytes.Equal(r.overview, o.overview) && bytes.Equal(r.beats, o.beats) &&
		bytes.Equal(r.cues, o.cues) && bytes.Equal(r.loops, o.loops) && r.active == o.active && r.mark == o.mark && r.analyzed == o.analyzed
}

// m4aWithEdits is an AAC .m4a header of 60 s at rate with the edit list edits ({duration,
// media_time}, rate 1.0): what FFmpeg's encoder (priming in the edit list only) or an editor's
// lead-in writes.
func m4aWithEdits(rate uint32, edits ...[2]int64) []byte {
	box := func(name string, parts ...[]byte) []byte {
		b := make([]byte, 8)
		copy(b[4:], name)
		for _, part := range parts {
			b = append(b, part...)
		}
		binary.BigEndian.PutUint32(b, uint32(len(b)))
		return b
	}
	mdhd := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhd[12:], rate)
	binary.BigEndian.PutUint32(mdhd[16:], rate*60)
	hdlr := make([]byte, 24)
	copy(hdlr[8:], "soun")
	stsd, mp4a := make([]byte, 8), make([]byte, 28)
	stsd[7], mp4a[17], mp4a[19] = 1, 2, 16
	binary.BigEndian.PutUint32(mp4a[24:], rate<<16)
	elst := make([]byte, 8)
	binary.BigEndian.PutUint32(elst[4:], uint32(len(edits)))
	for _, e := range edits {
		entry := make([]byte, 12)
		binary.BigEndian.PutUint32(entry[0:], uint32(e[0]))
		binary.BigEndian.PutUint32(entry[4:], uint32(int32(e[1])))
		binary.BigEndian.PutUint16(entry[8:], 1)
		elst = append(elst, entry...)
	}
	trak := box("trak", box("edts", box("elst", elst)), box("mdia", box("mdhd", mdhd), box("hdlr", hdlr),
		box("minf", box("stbl", box("stsd", stsd, box("mp4a", mp4a))))))
	return append(append(box("ftyp", []byte("M4A \x00\x00\x00\x00")), box("moov", trak)...), box("mdat", make([]byte, 4096))...)
}

// issue318Stick is the reporter's kind of stick: LAME and Lavc MP3s (real files from the #318
// click sets) and FFmpeg AAC M4As, imported in on-demand mode. tracks[i] is LargeTrackPath(i+1).
func issue318Stick(t *testing.T) (mount string, files []string) {
	t.Helper()
	base := t.TempDir()
	t.Setenv(rbstate.StageEnv, filepath.Join(base, "stage"))
	mount = filepath.Join(base, "stick")
	const n = 9
	testfixture.LargeExport(t, mount, n)
	src := filepath.Join("..", "..", "internal", "audioheader", "testdata")
	real := map[int]string{
		1: "01-lame-cbr-info-48000.mp3",       // LAME CBR (Info): r1 1105, r2 2257
		2: "10-lavc-vbr-xing-48000-noid3.mp3", // Lavc VBR (Xing): r1 2257, r2 1105
		4: "01-lame-cbr-info-44100.mp3",       // LAME CBR (Info) 44.1 kHz
		5: "07-lavc-cbr-info-48000-id3.mp3",   // Lavc CBR (Info) with ID3v2
		6: "08-lavc-cbr-info-48000-noid3.mp3",
		7: "09-lavc-vbr-xing-48000-id3.mp3",
		9: "03-lavc-vbr-xing-44100.mp3",
	}
	pdb := testfixture.LargePDB(n)
	for i := 1; i <= n; i++ {
		rel := testfixture.LargeTrackPath(i)
		switch i {
		case 3, 8:
			if err := os.Remove(filepath.Join(mount, rel)); err != nil {
				t.Fatal(err)
			}
			m4a := strings.TrimSuffix(rel, ".mp3") + ".m4a" // the same length: the PDB string stays valid
			pdb = bytes.ReplaceAll(pdb, utf16le(filepath.Base(rel)), utf16le(filepath.Base(m4a)))
			body := m4aWithEdits(44100, [2]int64{44100 * 60, 1024}) // FFmpeg AAC: priming in elst only
			if i == 8 {
				body = m4aWithEdits(48000, [2]int64{4800, -1}, [2]int64{48000 * 60, 1024}) // a lead-in empty edit first
			}
			testfixture.Write(t, mount, m4a, body)
			rel = m4a
		default:
			b, err := os.ReadFile(filepath.Join(src, real[i]))
			if err != nil {
				t.Fatal(err)
			}
			testfixture.Write(t, mount, rel, b)
		}
		files = append(files, rel)
	}
	testfixture.Write(t, mount, "PIONEER/rekordbox/export.pdb", pdb)
	return mount, files
}

func trackOf(t *testing.T, s *rbstate.Snapshot, rel string) *rbstate.Track {
	t.Helper()
	tr := s.Tracks[rbstate.FoldPath(rel)]
	if tr == nil || tr.EngineID == 0 {
		t.Fatalf("no row for %s in the snapshot", rel)
	}
	return tr
}

// retagSnapshot makes the stick's snapshot an older build's: its rules and its stamp's.
func retagSnapshot(t *testing.T, mount string, s *rbstate.Snapshot, rules int) {
	t.Helper()
	s.Rules = rules
	s.Stamp = fmt.Sprintf("v%d", rules) + s.Stamp[strings.Index(s.Stamp, " "):]
	if err := s.Save(dbDir(mount)); err != nil {
		t.Fatal(err)
	}
}

func TestIssue318OnDemandRulesUpgradeRefillsBridgeRowsAndKeepsDeckRows(t *testing.T) {
	r1, r2 := rbstate.Rules-2, rbstate.Rules-1 // 5.3.0.5-r1 and r2 when Rules is 7
	mount, files := issue318Stick(t)
	mountNow(t, mount, MountOptions{OnDemand: true})
	s := snapshot(t, mount)
	uuid := s.LibraryUUID
	if s.Mode != rbstate.ModeOnDemand || !s.Pending.None() {
		t.Fatalf("first on-demand import: mode %q pending %+v", s.Mode, s.Pending)
	}
	view := func() *View {
		r, sources := mustSources(t, mount)
		libs, _, err := ReadSources(context.Background(), r, mount, sources, nil)
		if err != nil {
			t.Fatal(err)
		}
		v, err := BuildView(libs, s.Layout, "")
		if err != nil {
			t.Fatal(err)
		}
		return v
	}()
	vt := func(rel string) *ViewTrack {
		v, ok := view.Track(rbstate.FoldPath(rel))
		if !ok {
			t.Fatalf("%s not in the view", rel)
		}
		return v
	}
	tr := func(i int) *rbstate.Track { return trackOf(t, s, files[i-1]) }

	// --- r1 (rules r1): the stick's snapshot is r1's; the DJ loads tracks.
	retagSnapshot(t, mount, s, r1)
	old := map[int]int{1: 1105, 3: 0, 4: 1105, 5: 1105, 6: 0, 7: 2257} // what each older build trimmed
	for _, i := range []int{1, 3, 5} {                                 // filled by the hook on load
		if !hookFill(t, mount, uuid, tr(i), perfAt(t, mount, vt(files[i-1]), old[i]), r1) {
			t.Fatalf("r1 hook fill of track %d refused", i)
		}
	}
	windowWrite(t, mount, tr(4), perfAt(t, mount, vt(files[3]), old[4]), r1) // a window wrote it (PerfApplied)
	windowWrite(t, mount, tr(7), perfAt(t, mount, vt(files[6]), old[7]), r1)
	// Track 6: the deck analysed it itself (PerfDeck), not the bridge.
	deck := perfAt(t, mount, vt(files[5]), 0)
	windowWrite(t, mount, tr(6), deck, r1)
	tr(6).Perf, tr(6).Written, tr(6).Built = rbstate.PerfDeck, nil, rbstate.TrackSig{}
	if err := s.Save(dbDir(mount)); err != nil {
		t.Fatal(err)
	}
	// The DJ edits on the deck: a hot cue added to hook-filled track 5, the grid of window-written
	// track 7 moved.
	db := openStickDB(t, mount)
	edited := perfAt(t, mount, vt(files[4]), old[5])
	cues := edited.QuickCues
	a, _ := rekordbox.ParseAnalysis(testfixture.DAT())
	a.Cues = append(a.Cues, rekordbox.Cue{HotCue: 8, TimeMS: 3000, Name: "deck cue"})
	{
		rt := vt(files[4]).Track
		info, _ := compat.AudioHeader(filepath.Join(mount, files[4]))
		rt.SampleRate, rt.SampleCount, rt.Duration, rt.StartOffsetSamples = info.SampleRate, info.Samples, info.Duration, old[5]
		p, err := enginedb.EncodePerformance(rt, a)
		if err != nil {
			t.Fatal(err)
		}
		cues = p.QuickCues
	}
	if bytes.Equal(cues, edited.QuickCues) {
		t.Fatal("the deck's cue edit changed nothing")
	}
	moved := perfAt(t, mount, vt(files[6]), old[7]+441)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE PerformanceData SET quickCues=? WHERE trackId=?`, []any{cues, tr(5).EngineID}},
		{`UPDATE PerformanceData SET beatData=? WHERE trackId=?`, []any{moved.Beats, tr(7).EngineID}},
		{`UPDATE Track SET lastEditTime=1700000500 WHERE id IN (?,?)`, []any{tr(5).EngineID, tr(7).EngineID}},
	} {
		if _, err := db.Exec(q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	// --- r2 (rules r2): its window bumped the rules as apply.go does (PerfNone, Built cleared), and
	// the DJ loads more tracks, now filled with r2's offsets. Track 1 keeps r1's data: the fill
	// is refused, the row is no longer the insert's. That is the bug.
	s = snapshot(t, mount)
	for _, x := range s.Tracks {
		x.Built = rbstate.TrackSig{}
		if x.Perf != rbstate.PerfDeck && x.Perf != rbstate.PerfMissing {
			x.Perf = rbstate.PerfNone
		}
	}
	retagSnapshot(t, mount, s, r2)
	if hookFill(t, mount, uuid, tr(1), onDemandPerf(t, mount, uuid, tr(1)), r2) {
		t.Fatal("the hook filled a row r1 had filled: SC_RBS_UNTOUCHED no longer holds")
	}
	r2perf := map[int]rbstate.Perf{2: perfAt(t, mount, vt(files[1]), 1105), 8: perfAt(t, mount, vt(files[7]), 0)}
	for _, i := range []int{2, 8} {
		if !hookFill(t, mount, uuid, tr(i), r2perf[i], r2) {
			t.Fatalf("r2 hook fill of track %d refused", i)
		}
	}
	old[2], old[8] = 1105, 0
	// The deck's stage still holds a line r2 staged for track 8: the hook would not fill from it,
	// nor ask stream-sync while it is there.
	stage, err := rbstate.OpenStage(uuid)
	if err != nil {
		t.Fatal(err)
	}
	staleLine := &rbstate.Staged{Key: tr(8).Key, EngineID: tr(8).EngineID, Sig: rbstate.TrackSig{Rules: r2, Row: tr(8).Row}, Perf: r2perf[8], Digest: enginedb.WrittenDigest(r2perf[8].Beats, r2perf[8].QuickCues, r2perf[8].Loops)}
	if err = stage.Put(staleLine); err != nil {
		t.Fatal(err)
	}
	stage.Close()

	before := map[int]perfRow{}
	for i := 1; i <= len(files); i++ {
		before[i] = readPerfRow(t, mount, tr(i).EngineID)
	}
	if !before[9].untouched() {
		t.Fatal("track 9 was never loaded and should be the insert's")
	}

	// --- this build: the stick is inserted again.
	mountNow(t, mount, MountOptions{OnDemand: true})
	s = snapshot(t, mount)
	if s.Rules != rbstate.Rules || !s.Pending.None() || s.Mode != rbstate.ModeOnDemand {
		t.Fatalf("upgraded snapshot: rules %d pending %+v mode %q", s.Rules, s.Pending, s.Mode)
	}
	after := map[int]perfRow{}
	for i := 1; i <= len(files); i++ {
		after[i] = readPerfRow(t, mount, tr(i).EngineID)
	}
	// The bridge's rows of r1 and r2, from the hook (1, 2, 3, 8) and from a window (4): the stub.
	for _, i := range []int{1, 2, 3, 4, 8} {
		r := after[i]
		if !r.untouched() || r.analyzed != 0 {
			t.Errorf("track %d (%s): not given its import stub back: untouched %v analyzed %d", i, files[i-1], r.untouched(), r.analyzed)
		}
		if got := tr(i); got.Perf != rbstate.PerfNone || got.Written != nil || got.Built.Rules != rbstate.Rules {
			t.Errorf("track %d: record perf %d written %x built rules %d", i, got.Perf, got.Written, got.Built.Rules)
		}
	}
	// The deck's rows: as they were, byte for byte, and the deck's from now on.
	for _, i := range []int{5, 6, 7} {
		if !after[i].same(before[i]) {
			t.Errorf("track %d (%s): the deck's row was changed by the upgrade", i, files[i-1])
		}
		if tr(i).Perf != rbstate.PerfDeck {
			t.Errorf("track %d: perf %d, want PerfDeck", i, tr(i).Perf)
		}
	}
	if !after[9].same(before[9]) || tr(9).Built.Rules == rbstate.Rules {
		t.Errorf("track 9, never loaded: row or record changed")
	}
	if stage, err = rbstate.OpenStage(uuid); err != nil {
		t.Fatal(err)
	}
	entries, _, _ := stage.Entries()
	stage.Close()
	for key, e := range entries {
		if e.Sig.Rules != rbstate.Rules {
			t.Errorf("stage still holds %s staged under rules %d", key, e.Sig.Rules)
		}
	}

	// The next load: the hook fills each reset row with this build's offsets.
	want := map[int]int{1: 2257, 2: 1105, 3: 1024, 4: 2257, 8: 1024}
	for _, i := range []int{1, 2, 3, 4, 8} {
		p := onDemandPerf(t, mount, uuid, tr(i))
		if !hookFill(t, mount, uuid, tr(i), p, rbstate.Rules) {
			t.Fatalf("track %d: the hook could not fill its reset row", i)
		}
		if shift := firstMarker(t, before[i].beats) - firstMarker(t, p.Beats); math.Abs(shift-float64(want[i]-old[i])) > 0.5 {
			t.Errorf("track %d (%s): grid moved %.1f samples, want %d (%d -> %d)", i, files[i-1], shift, want[i]-old[i], old[i], want[i])
		}
		if got := readPerfRow(t, mount, tr(i).EngineID); !bytes.Equal(got.beats, p.Beats) {
			t.Errorf("track %d: row not filled with this build's grid", i)
		}
	}

	// Inserted again: nothing of the above is looked at twice, and the new fills stay.
	filled := map[int]perfRow{}
	for i := 1; i <= len(files); i++ {
		filled[i] = readPerfRow(t, mount, tr(i).EngineID)
	}
	mountNow(t, mount, MountOptions{OnDemand: true})
	for i := 1; i <= len(files); i++ {
		if !readPerfRow(t, mount, tr(i).EngineID).same(filled[i]) {
			t.Errorf("track %d changed on the next insert", i)
		}
	}
	if s = snapshot(t, mount); staleRulesWork(s) != 0 || !s.Pending.None() {
		t.Errorf("after the refresh: %d rows still wait, pending %+v", staleRulesWork(s), s.Pending)
	}
}
