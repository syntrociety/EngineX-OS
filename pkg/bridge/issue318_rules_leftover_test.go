package bridge

import (
	"context"
	"encoding/binary"
	"math"
	"testing"

	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
	"github.com/Cd1s/EngineX-OS/pkg/rekordbox"
)

// #318: when a row is the bridge's to give back its import stub, and what keeps the refresh that
// a window had no time for.

func TestIssue318BridgeWroteRowTakesOnlyTheBridgesData(t *testing.T) {
	perf, err := enginedb.EncodePerformance(rekordbox.Track{Duration: 60, SampleRate: 44100, SampleCount: 60 * 44100, BPM: 128}, &rekordbox.Analysis{
		Beats: []rekordbox.Beat{{Number: 1, BPM: 128, TimeMS: 0}, {Number: 2, BPM: 128, TimeMS: 468}},
		Cues:  []rekordbox.Cue{{HotCue: 1, TimeMS: 1000, Name: "intro"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	wr := enginedb.WrittenDigest(perf.Beats, perf.QuickCues, perf.Loops)
	wrnm := writtenDigestIgnoringMainCueTail(perf.Beats, perf.QuickCues, perf.Loops)
	three := int64(3)
	fill := &filledRules{ID: 1, WR: wr, WRNM: wrnm, V: rbstate.Rules - 1}
	row := enginedb.ImportRow{Beats: perf.Beats, QuickCues: perf.QuickCues, Loops: perf.Loops}
	// Engine's load sets the unadjusted main cue's tail (#321): still the bridge's.
	engineLoad := recodeCues(t, perf.QuickCues, func(raw []byte) {
		binary.BigEndian.PutUint64(raw[len(raw)-17:], math.Float64bits(12345))
		binary.BigEndian.PutUint64(raw[len(raw)-8:], math.Float64bits(12345))
	})
	// The DJ sets the main cue: adjusted, at another place.
	mainCue := recodeCues(t, perf.QuickCues, func(raw []byte) {
		binary.BigEndian.PutUint64(raw[len(raw)-17:], math.Float64bits(99999))
		raw[len(raw)-9] = 1
	})
	hotCue, err := enginedb.EncodePerformance(rekordbox.Track{Duration: 60, SampleRate: 44100, SampleCount: 60 * 44100, BPM: 128}, &rekordbox.Analysis{
		Beats: []rekordbox.Beat{{Number: 1, BPM: 128, TimeMS: 0}, {Number: 2, BPM: 128, TimeMS: 468}},
		Cues:  []rekordbox.Cue{{HotCue: 1, TimeMS: 1000, Name: "intro"}, {HotCue: 2, TimeMS: 5000, Name: "drop"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	moved, err := enginedb.EncodePerformance(rekordbox.Track{Duration: 60, SampleRate: 44100, SampleCount: 60 * 44100, BPM: 128, StartOffsetSamples: 441}, &rekordbox.Analysis{
		Beats: []rekordbox.Beat{{Number: 1, BPM: 128, TimeMS: 0}, {Number: 2, BPM: 128, TimeMS: 468}},
		Cues:  []rekordbox.Cue{{HotCue: 1, TimeMS: 1000, Name: "intro"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	with := func(f func(*enginedb.ImportRow)) enginedb.ImportRow { r := row; f(&r); return r }
	for _, tc := range []struct {
		name string
		c    rulesCandidate
		row  enginedb.ImportRow
		want bool
	}{
		{"hook fill as written", rulesCandidate{fill: fill}, row, true},
		{"hook fill, Engine set the unadjusted main cue", rulesCandidate{fill: fill}, with(func(r *enginedb.ImportRow) { r.QuickCues = engineLoad }), true},
		{"hook fill, only wrnm journaled", rulesCandidate{fill: &filledRules{ID: 1, WRNM: wrnm}}, row, true},
		{"hook fill, the DJ set the main cue", rulesCandidate{fill: fill}, with(func(r *enginedb.ImportRow) { r.QuickCues = mainCue }), false},
		{"hook fill, the DJ added a hot cue", rulesCandidate{fill: fill}, with(func(r *enginedb.ImportRow) { r.QuickCues = hotCue.QuickCues }), false},
		{"hook fill, the DJ moved the grid", rulesCandidate{fill: fill}, with(func(r *enginedb.ImportRow) { r.Beats = moved.Beats }), false},
		{"hook fill, the DJ turned a loop on at load", rulesCandidate{fill: fill}, with(func(r *enginedb.ImportRow) { r.ActiveLoops = 1 }), false},
		{"hook fill with its active loops", rulesCandidate{fill: &filledRules{ID: 1, WR: wr, AL: &three}}, with(func(r *enginedb.ImportRow) { r.ActiveLoops = 3 }), true},
		{"hook fill, active loops changed from the fill's", rulesCandidate{fill: &filledRules{ID: 1, WR: wr, AL: &three}}, row, false},
		{"window write as written", rulesCandidate{written: wr}, row, true},
		{"window write, the DJ added a hot cue", rulesCandidate{written: wr}, with(func(r *enginedb.ImportRow) { r.QuickCues = hotCue.QuickCues }), false},
		{"no record of the bridge's", rulesCandidate{}, row, false},
	} {
		if got := bridgeWroteRow(tc.c, tc.row); got != tc.want {
			t.Errorf("%s: bridgeWroteRow = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestIssue318RulesCandidatesSkipTheDecksAndWhatIsDone(t *testing.T) {
	s := rbstate.New("lib")
	add := func(key string, t rbstate.Track) { t.Key = key; s.Tracks[key] = &t }
	add("fill-old", rbstate.Track{EngineID: 1})
	add("fill-now", rbstate.Track{EngineID: 2})
	add("fill-other-row", rbstate.Track{EngineID: 3})
	add("deck", rbstate.Track{EngineID: 4, Perf: rbstate.PerfDeck, Written: []byte{1}})
	add("missing", rbstate.Track{EngineID: 5, Perf: rbstate.PerfMissing, Written: []byte{1}})
	add("native", rbstate.Track{EngineID: 6, Native: true, Written: []byte{1}})
	add("written-old", rbstate.Track{EngineID: 7, Written: []byte{1}})
	add("written-now", rbstate.Track{EngineID: 8, Perf: rbstate.PerfApplied, Written: []byte{1}, Built: rbstate.TrackSig{Rules: rbstate.Rules}})
	add("looked-at", rbstate.Track{EngineID: 9, Written: []byte{1}, Built: rbstate.TrackSig{Rules: rbstate.Rules}})
	add("never-loaded", rbstate.Track{EngineID: 10})
	add("no-row", rbstate.Track{Written: []byte{1}})
	fills := map[string]filledRules{
		"fill-old":       {ID: 1, WR: []byte{1}, V: rbstate.Rules - 1},
		"fill-now":       {ID: 2, WR: []byte{1}, V: rbstate.Rules},
		"fill-other-row": {ID: 33, WR: []byte{1}, V: rbstate.Rules - 1},
		"deck":           {ID: 4, WR: []byte{1}, V: rbstate.Rules - 1},
		"looked-at":      {ID: 9, WR: []byte{1}, V: rbstate.Rules - 1},
	}
	var got []string
	for _, c := range rulesResetCandidates(s, fills) {
		got = append(got, c.t.Key)
	}
	if want := []string{"fill-old", "written-old"}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("candidates %v, want %v", got, want)
	}
}

// staleFill is an on-demand stick of this build whose track 1 the hook filled under the rules
// before (journal v = Rules-1), with the snapshot's rules and pending set by the caller.
func staleFill(t *testing.T, rules, pendingPerf int) (mount string, tr *rbstate.Track) {
	t.Helper()
	mount, files := issue318Stick(t)
	mountNow(t, mount, MountOptions{OnDemand: true})
	s := snapshot(t, mount)
	tr = trackOf(t, s, files[0])
	if !hookFill(t, mount, s.LibraryUUID, tr, onDemandPerf(t, mount, s.LibraryUUID, tr), rbstate.Rules-1) {
		t.Fatal("fill refused")
	}
	s.Pending.Perf = pendingPerf
	if rules != rbstate.Rules {
		retagSnapshot(t, mount, s, rules)
	} else if err := s.Save(dbDir(mount)); err != nil {
		t.Fatal(err)
	}
	return mount, tr
}

// A window bumped the rules and had no time for the refresh: Pending.Perf holds it. The next
// insert of the unchanged stick must not count it settled (the stock repair's clear of on-demand
// pending work did), but run a window that does it.
func TestIssue318LeftoverRefreshRunsOnTheNextUnchangedInsert(t *testing.T) {
	mount, tr := staleFill(t, rbstate.Rules, 1)
	mountNow(t, mount, MountOptions{OnDemand: true})
	if r := readPerfRow(t, mount, tr.EngineID); !r.untouched() {
		t.Fatal("the row filled under other rules was not given its stub back on the next insert")
	}
	if s := snapshot(t, mount); !s.Pending.None() || staleRulesWork(s) != 0 {
		t.Fatalf("pending %+v, %d rows still wait", s.Pending, staleRulesWork(s))
	}
}

// The background job of an on-demand stick settles its pending counts. Rows waiting for the
// refresh go to a next library instead, whose window resets them, and the next insert swaps it
// in: for a stick whose window ran out of time (rules current, Pending.Perf set) and for a stick
// too large for any mount window (its snapshot still of the older rules).
func TestIssue318LeftoverRefreshByTheJobsNextLibrary(t *testing.T) {
	for _, tc := range []struct {
		name         string
		rules, perf  int
		wantPublish  bool
		wantUntouchd bool
	}{
		{"window cut short", rbstate.Rules, 1, true, true},
		{"never a window", rbstate.Rules - 1, 0, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mount, tr := staleFill(t, tc.rules, tc.perf)
			res, err := FillInBackground(context.Background(), mount, FillOptions{OnDemand: true})
			if err != nil {
				t.Fatal(err)
			}
			if res.Publish != tc.wantPublish {
				t.Fatalf("job asked for the remount %v, want %v", res.Publish, tc.wantPublish)
			}
			if r := readPerfRow(t, mount, tr.EngineID); r.untouched() {
				t.Fatal("the job wrote the stick's live library")
			}
			mountNow(t, mount, MountOptions{OnDemand: true})
			if r := readPerfRow(t, mount, tr.EngineID); r.untouched() != tc.wantUntouchd {
				t.Fatalf("after the swap: row untouched %v, want %v", r.untouched(), tc.wantUntouchd)
			}
			if s := snapshot(t, mount); s.Rules != rbstate.Rules || !s.Pending.None() || staleRulesWork(s) != 0 {
				t.Fatalf("after the swap: rules %d pending %+v, %d rows wait", s.Rules, s.Pending, staleRulesWork(s))
			}
		})
	}
}
