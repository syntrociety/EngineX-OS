package bridge

// Left SC5000, 2026-11-30 (small-1130): the watcher wrote track 13's grid back four times in a
// minute, `grid:anlz(orig=455 deck=455 bpm=132.29)` each time. These tests pin down what makes a
// grid "changed". Engine saving a track again without a grid edit (its own marker words, its 9-byte
// tail, another compression) never rewrites the export, and a pass that wrote a grid reads the
// same grid back next time, with or without a PQT2 section. Only a new grid in m.db is written,
// once per new grid. The change line says how far the grid moved: when a DJ only shifts a grid,
// its beat count and BPM stay the same, which is why the deck's four lines looked identical.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	"github.com/Cd1s/EngineX-OS/pkg/compat"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/rekordbox"
)

// engineResave is beatData as Engine 5.3.0 writes it when it saves a track: the markers it holds,
// its own words in each marker's last field, a NaN sentinel after an edited grid, its 9-byte zero
// tail, compressed again (stock rows on the left deck's card, 2026-11-30).
func engineResave(t *testing.T, sr, samples float64, def, adj []engineBeatMarker, salt uint32, sentinel bool) []byte {
	t.Helper()
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, sr)
	_ = binary.Write(&b, binary.BigEndian, samples)
	b.WriteByte(1)
	grid := func(ms []engineBeatMarker, nan bool) {
		n := uint64(len(ms))
		if nan {
			n++
		}
		_ = binary.Write(&b, binary.BigEndian, n)
		for i, m := range ms {
			_ = binary.Write(&b, binary.LittleEndian, m.pos)
			_ = binary.Write(&b, binary.LittleEndian, m.beatIndex)
			_ = binary.Write(&b, binary.LittleEndian, m.numBeats)
			_ = binary.Write(&b, binary.LittleEndian, salt*2654435761+uint32(i))
		}
		if nan {
			_ = binary.Write(&b, binary.LittleEndian, math.NaN())
			_ = binary.Write(&b, binary.LittleEndian, ms[len(ms)-1].beatIndex)
			_ = binary.Write(&b, binary.LittleEndian, uint32(0))
			_ = binary.Write(&b, binary.LittleEndian, salt)
		}
	}
	grid(def, false)
	grid(adj, sentinel)
	b.Write(make([]byte, 9))
	blob, err := enginedb.QCompress(b.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return blob
}

func shiftedMarkers(ms []engineBeatMarker, samples float64) []engineBeatMarker {
	out := append([]engineBeatMarker(nil), ms...)
	for i := range out {
		out[i].pos += samples
	}
	return out
}

type gridResaveStick struct {
	root, dat, ext, one string
	db                  *sql.DB
	sr, samples         float64
	def                 []engineBeatMarker
	edit                int64 // the row's lastEditTime at the last save
}

func newGridResaveStick(t *testing.T) *gridResaveStick {
	t.Helper()
	root := t.TempDir()
	dat, ext, _, _ := seedRealRekordboxOneLibraryStick(t, root)
	s := &gridResaveStick{
		root: root,
		dat:  filepath.Join(root, filepath.FromSlash(dat)),
		ext:  filepath.Join(root, filepath.FromSlash(ext)),
		one:  filepath.Join(root, "PIONEER", "rekordbox", "exportLibrary.db"),
	}
	db, err := sql.Open("sqlite", filepath.Join(root, "Engine Library", "Database2", "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s.db = db
	// The baseline pass the watcher makes after the import.
	if _, err := WriteBackCues(context.Background(), root, WriteBackOptions{}); err != nil {
		t.Fatalf("baseline pass: %v", err)
	}
	var blob []byte
	if err := db.QueryRow(`SELECT beatData FROM PerformanceData WHERE trackId=1`).Scan(&blob); err != nil {
		t.Fatal(err)
	}
	sr, samples, def, adj, err := parseEngineBeatDataMarkers(blob)
	if err != nil || len(def) < 2 || !engineBeatMarkersEqual(def, adj) {
		t.Fatalf("imported grid: %d/%d markers, err %v", len(def), len(adj), err)
	}
	s.sr, s.samples, s.def = sr, samples, def
	s.edit = time.Now().Unix() + 1000
	return s
}

// save writes beatData the way Engine saves a track. The stock trigger stamps lastEditTime with the
// second of the save; saves here come faster than Engine's (seconds apart, and a pass only after
// CueQuiet), so each gets a later stamp of its own.
func (s *gridResaveStick) save(t *testing.T, blob []byte) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE PerformanceData SET beatData=? WHERE trackId=1`, blob); err != nil {
		t.Fatal(err)
	}
	s.edit += 10
	if _, err := s.db.Exec(`UPDATE Track SET lastEditTime=? WHERE id=1`, s.edit); err != nil {
		t.Fatal(err)
	}
}

func (s *gridResaveStick) files(t *testing.T) [3][]byte {
	t.Helper()
	return [3][]byte{mustReadFile(t, s.dat), mustReadFile(t, s.ext), mustReadFile(t, s.one)}
}

func (s *gridResaveStick) pass(t *testing.T, label string) WriteBackResult {
	t.Helper()
	res, err := WriteBackCues(context.Background(), s.root, WriteBackOptions{})
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	return res
}

// exportGrid is the grid write-back reads from the export (readANLZPair): .DAT beats with the
// .EXT's sub-ms, and whether those cover every beat (the hasSubUS of buildChanges).
func exportGrid(t *testing.T, dat, ext []byte) ([]rekordbox.Beat, bool) {
	t.Helper()
	a, err := rekordbox.ParseAnalysis(dat)
	if err != nil {
		t.Fatal(err)
	}
	if e, err := rekordbox.ParseAnalysis(ext); err == nil {
		a.Merge(e)
	}
	return a.Beats, len(a.BeatSubUS) == len(a.Beats) && len(a.Beats) > 0
}

func TestWriteBackGridSavedAgainByEngineIsNeverRewritten(t *testing.T) {
	s := newGridResaveStick(t)
	before := s.files(t)

	// Engine saves the track again (a cue, a play, a load) without touching the grid.
	for k := uint32(1); k <= 3; k++ {
		s.save(t, engineResave(t, s.sr, s.samples, s.def, s.def, k, false))
		if res := s.pass(t, "unchanged save"); res.TracksChanged != 0 || res.FilesUpdated != 0 {
			t.Fatalf("save %d of an unchanged grid wrote the export: %+v", k, res)
		}
	}
	if after := s.files(t); !bytes.Equal(after[0], before[0]) || !bytes.Equal(after[1], before[1]) || !bytes.Equal(after[2], before[2]) {
		t.Fatal("an unchanged grid changed the export's files")
	}

	// Two real edits on the deck (Beat Grid Edit keeps the default grid, shifts the adjusted one):
	// each is written once, and Engine saving the same edit again writes nothing.
	at := 0.0
	for i, ms := range []float64{1.5, 2.0} {
		at += ms
		edit := shiftedMarkers(s.def, at*s.sr/1000)
		s.save(t, engineResave(t, s.sr, s.samples, s.def, edit, 10+uint32(i), true))
		res := s.pass(t, "edit")
		if res.TracksChanged != 1 || res.FilesUpdated == 0 || len(res.Changes) != 1 || !strings.Contains(strings.Join(res.Changes[0].Fields, ","), "grid:anlz(") {
			t.Fatalf("edit %d (+%.1f ms) not written once: %+v", i+1, at, res)
		}
		written := s.files(t)
		want, _, err := decodeEngineBeatGrid(engineResave(t, s.sr, s.samples, s.def, edit, 0, true), s.offset(t))
		if err != nil {
			t.Fatal(err)
		}
		if got, sub := exportGrid(t, written[0], written[1]); !beatsEquivalentAdjusted(got, want, sub) {
			t.Fatalf("edit %d: the export holds another grid than the deck's", i+1)
		}
		for k := uint32(1); k <= 3; k++ {
			s.save(t, engineResave(t, s.sr, s.samples, s.def, edit, 100*uint32(i+1)+k, k != 2))
			if res := s.pass(t, "edit saved again"); res.TracksChanged != 0 || res.FilesUpdated != 0 {
				t.Fatalf("edit %d saved again (%d) rewrote the export: %+v", i+1, k, res)
			}
		}
		if again := s.files(t); !bytes.Equal(again[0], written[0]) || !bytes.Equal(again[1], written[1]) || !bytes.Equal(again[2], written[2]) {
			t.Fatalf("edit %d: saving the same grid again changed the export's files", i+1)
		}
	}
}

func (s *gridResaveStick) offset(t *testing.T) float64 {
	t.Helper()
	r, err := compat.NewResolver(s.root)
	if err != nil {
		t.Fatal(err)
	}
	offset, ok := trackRekordboxOffset(r, "Contents/FixtureA/Track01.mp3")
	if !ok {
		t.Fatal("no rekordbox offset for the fixture track")
	}
	return offset
}

var gridMovedRE = regexp.MustCompile(`grid:anlz\(orig=\d+ deck=\d+ bpm=[0-9.]+ moved=([+-][0-9.]+)ms@(\d+)\)`)

func TestWriteBackGridChangeLineSaysHowFarTheGridMoved(t *testing.T) {
	s := newGridResaveStick(t)
	s.save(t, engineResave(t, s.sr, s.samples, s.def, shiftedMarkers(s.def, 3.0*s.sr/1000), 1, true))
	res := s.pass(t, "edit")
	if len(res.Changes) != 1 {
		t.Fatalf("edit not written: %+v", res)
	}
	line := strings.Join(res.Changes[0].Fields, ",")
	m := gridMovedRE.FindStringSubmatch(line)
	if m == nil {
		t.Fatalf("change line does not say how far the grid moved: %s", line)
	}
	// +3 ms on the deck, against an export that may keep whole milliseconds only: +2.0..+4.0 ms.
	if moved, _ := strconv.ParseFloat(m[1], 64); moved < 2.0 || moved > 4.0 {
		t.Fatalf("moved %s ms, want about +3 ms: %s", m[1], line)
	}
}

// withPQT2 adds a PQT2 section to an .EXT that has none, as rekordbox 6 and 7 export it.
func withPQT2(t *testing.T, ext []byte, beats []rekordbox.Beat) []byte {
	t.Helper()
	if len(ext) < 12 || string(ext[:4]) != "PMAI" {
		t.Fatal("not an ANLZ file")
	}
	out := append(append([]byte(nil), ext...), rekordbox.BuildPQT2(beats)...)
	binary.BigEndian.PutUint32(out[8:], uint32(len(out)))
	return out
}

func TestTrack13GridReadsBackAsWrittenWithAndWithoutPQT2(t *testing.T) {
	// Track 13's shape: AAC at 44.1 kHz with 2112 priming samples, 132.29 BPM, 454 beats, the
	// first at 116 ms. The export's beats are whole milliseconds, as rekordbox stores them.
	const sr, offset, bpm = 44100.0, 2112.0, 132.29
	var export []rekordbox.Beat
	for i := 0; i < 454; i++ {
		export = append(export, rekordbox.Beat{Number: uint16(i%4 + 1), BPM: bpm, TimeMS: uint32(math.Round(116 + float64(i)*60000/bpm))})
	}
	track := rekordbox.Track{ID: 13, BPM: bpm, SampleRate: 44100, StartOffsetSamples: int(offset), Duration: 205.89}
	fill, err := enginedb.EncodePerformance(track, &rekordbox.Analysis{Beats: export})
	if err != nil {
		t.Fatal(err)
	}
	// The import's own grid compared with the export it came from: unchanged, nothing to write.
	deck, adjDiff, err := decodeEngineBeatGrid(fill.Beats, offset)
	if err != nil || adjDiff || !beatsEquivalent(export, deck, 2.5, 0.05) {
		t.Fatalf("the import's grid reads as changed: adjDiff %v err %v", adjDiff, err)
	}
	// A DJ shifts it by 0.7 ms: written, then read back as the same grid, with and without PQT2.
	_, _, def, _, err := parseEngineBeatDataMarkers(fill.Beats)
	if err != nil {
		t.Fatal(err)
	}
	edited := engineResave(t, sr, 205.89*sr, def, shiftedMarkers(def, 0.7*sr/1000), 1, true)
	deck, adjDiff, err = decodeEngineBeatGrid(edited, offset)
	if err != nil || !adjDiff {
		t.Fatalf("edit: adjDiff %v err %v", adjDiff, err)
	}
	for _, pqt2 := range []bool{false, true} {
		// The export as rekordbox wrote it: the .DAT's PQTZ, and in rekordbox 6 and 7 a PQT2.
		dat, _, err := rekordbox.RewriteANLZGrid(testfixture.DAT(), export, false)
		if err != nil {
			t.Fatal(err)
		}
		ext := testfixture.EXT()
		if pqt2 {
			ext = withPQT2(t, ext, export)
		}
		orig, hasSubUS := exportGrid(t, dat, ext)
		if hasSubUS != pqt2 || !beatsEquivalent(orig, export, 1e-6, 1e-6) {
			t.Fatalf("pqt2=%v: export reads as %d beats, sub-ms %v", pqt2, len(orig), hasSubUS)
		}
		if beatsEquivalentAdjusted(orig, deck, hasSubUS) {
			t.Fatalf("pqt2=%v: a 0.7 ms shift reads as unchanged", pqt2)
		}
		newDAT, _, err := rekordbox.RewriteANLZGrid(dat, deck, false)
		if err != nil {
			t.Fatal(err)
		}
		newEXT, extFound, err := rekordbox.RewriteANLZGrid(ext, deck, true)
		if err != nil || extFound != pqt2 {
			t.Fatalf("pqt2=%v: EXT rewrite found=%v err %v", pqt2, extFound, err)
		}
		got, sub := exportGrid(t, newDAT, newEXT)
		if sub != pqt2 || !beatsEquivalentAdjusted(got, deck, sub) || !beatsEquivalent(got, deck, 2.5, 0.05) {
			t.Fatalf("pqt2=%v: the written grid reads back as another grid", pqt2)
		}
		// The next pass would write the same bytes, if it ever ran.
		again, _, _ := rekordbox.RewriteANLZGrid(newDAT, deck, false)
		againEXT, _, _ := rekordbox.RewriteANLZGrid(newEXT, deck, true)
		if !bytes.Equal(again, newDAT) || !bytes.Equal(againEXT, newEXT) {
			t.Fatalf("pqt2=%v: writing the same grid again changes the bytes", pqt2)
		}
	}
}
