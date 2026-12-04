package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	"github.com/Cd1s/EngineX-OS/pkg/compat"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
)

// Tests of the background job (fill.go, pace.go). The old job's tests checked the same
// behaviour through the stage m.db on the stick; each test names the ones it replaces.

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "rb-fill-stage-")
	if err != nil {
		panic(err)
	}
	os.Setenv(rbstate.StageEnv, dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

var uuidSeq struct {
	sync.Mutex
	n int
}

// fillStick is a LargeExport of n tracks with a snapshot as a window leaves it after the rows:
// every track has a row (Engine id = its place + 1) and no performance data yet.
func fillStick(t *testing.T, n int) (root string, snap *rbstate.Snapshot) {
	t.Helper()
	root = t.TempDir()
	testfixture.LargeExport(t, root, n)
	writeSnapshot(t, root, func(s *rbstate.Snapshot) {})
	snap = loadSnapshot(t, root)
	return root, snap
}

func dbDirOf(root string) string { return filepath.Join(root, "Engine Library", "Database2") }

// writeSnapshot makes a snapshot of the stick's view and lets edit change it before saving.
func writeSnapshot(t *testing.T, root string, edit func(*rbstate.Snapshot)) {
	t.Helper()
	r, err := compat.NewResolver(root)
	if err != nil {
		t.Fatal(err)
	}
	v, err := readJobView(context.Background(), r, root, rbstate.LayoutFolders, "")
	if err != nil {
		t.Fatal(err)
	}
	uuidSeq.Lock()
	uuidSeq.n++
	uuid := fmt.Sprintf("fill-test-%d-%d", os.Getpid(), uuidSeq.n)
	uuidSeq.Unlock()
	if old, err := rbstate.Load(dbDirOf(root)); err == nil {
		uuid = old.LibraryUUID
	}
	s := rbstate.New(uuid)
	s.Layout, s.Stamp, s.Tracks = rbstate.LayoutFolders, v.stamp, map[string]*rbstate.Track{}
	for i, vt := range v.tracks {
		rel, _ := compat.CleanRelative(vt.track.Path)
		s.Tracks[vt.key] = &rbstate.Track{Key: vt.key, EngineID: int64(i + 1), Rel: rel, Row: vt.hash}
	}
	edit(s)
	if err = os.MkdirAll(dbDirOf(root), 0o755); err != nil {
		t.Fatal(err)
	}
	if err = s.Save(dbDirOf(root)); err != nil {
		t.Fatal(err)
	}
}

func loadSnapshot(t *testing.T, root string) *rbstate.Snapshot {
	t.Helper()
	s, err := rbstate.Load(dbDirOf(root))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func stageOf(t *testing.T, s *rbstate.Snapshot) *rbstate.Stage {
	t.Helper()
	st, err := rbstate.OpenStage(s.LibraryUUID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Remove() })
	return st
}

func mustFill(t *testing.T, root string, o FillOptions) FillResult {
	t.Helper()
	res, err := FillInBackground(context.Background(), root, o)
	if err != nil {
		t.Fatalf("fill: %+v %v", res, err)
	}
	return res
}

// applyStage does what a window does with the stage: every record of the view's hash becomes
// the snapshot's Built, and the records are dropped.
func applyStage(t *testing.T, root string, st *rbstate.Stage) {
	t.Helper()
	entries, _, err := st.Entries()
	if err != nil {
		t.Fatal(err)
	}
	s := loadSnapshot(t, root)
	var keys []string
	for k, e := range entries {
		tr := s.Tracks[k]
		if tr == nil || e.Sig.Row != tr.Row {
			continue
		}
		tr.Built, tr.Perf = e.Sig, rbstate.PerfApplied
		if e.Degraded != "" {
			tr.Perf = rbstate.PerfDegraded
		}
		keys = append(keys, k)
	}
	if err = s.Save(dbDirOf(root)); err != nil {
		t.Fatal(err)
	}
	if err = st.Drop(keys...); err != nil {
		t.Fatal(err)
	}
}

// treeSums is the SHA-256 of every file under root.
func treeSums(t *testing.T, root string) map[string][32]byte {
	t.Helper()
	out := map[string][32]byte{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		out[filepath.ToSlash(rel)] = sha256.Sum256(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func indexOrder(t *testing.T, st *rbstate.Stage) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(st.Dir(), "index.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var l struct {
			K string `json:"k"`
		}
		if json.Unmarshal([]byte(line), &l) == nil && l.K != "" {
			keys = append(keys, l.K)
		}
	}
	return keys
}

// The job stages every track of the export and writes nothing on the stick but the mini
// waveforms of finished tracks: m.db, the snapshot and the exports stay byte for byte. Replaces
// TestImportInBackgroundConsumesAndAcksPriority (the job completes), TestPublishGeneratesAndPreservesRGBOverviews
// (every finished track gets its mini waveform) and pins the contract's "writes nothing else".
func TestFillStagesEveryTrackAndWritesNothingElseOnTheStick(t *testing.T) {
	t.Parallel()
	root, snap := fillStick(t, 12)
	testfixture.Write(t, root, "Engine Library/Database2/m.db", []byte("the live library, never opened"))
	before := treeSums(t, root)
	st := stageOf(t, snap)
	res := mustFill(t, root, FillOptions{Stage: st})
	if res.Staged != 12 || res.Degraded+res.Missing+res.Unread+res.Left != 0 || !res.Publish {
		t.Fatalf("fill: %+v", res)
	}
	after := treeSums(t, root)
	for p, sum := range before {
		if after[p] != sum {
			t.Errorf("the job changed %s", p)
		}
	}
	rgbDir := "Engine Library/Database2/OverviewData/" + snap.LibraryUUID + "/"
	for p := range after {
		if _, old := before[p]; old {
			continue
		}
		id, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(p, rgbDir), ".rgb"))
		if !strings.HasPrefix(p, rgbDir) || err != nil || id < 1 || id > 12 {
			t.Errorf("the job wrote %s", p)
		}
	}
	if n := len(after) - len(before); n != 12 {
		t.Fatalf("%d mini waveforms, want 12", n)
	}
	idx, _, err := st.Entries()
	if err != nil || len(idx) != 12 {
		t.Fatalf("stage index %d %v", len(idx), err)
	}
	for k, e := range idx {
		sig := e.Sig
		if tr := snap.Tracks[k]; tr == nil || sig.Row != tr.Row || sig.Rules != rbstate.Rules || sig.Audio.IsZero() || len(sig.ANLZ) != 3 {
			t.Fatalf("staged %s: %+v", k, sig)
		} else if e.EngineID != tr.EngineID || e.EngineID == 0 {
			t.Fatalf("staged %s names row %d, the snapshot %d", k, e.EngineID, tr.EngineID)
		}
		rec, err := st.Get(k)
		if err != nil || !rec.Perf.Complete || rec.Perf.Beats == nil || len(rec.RGB) == 0 || len(enginedb.DetailFiles(rec.Sig.ANLZ)) != 2 {
			t.Fatalf("record %s: %v", k, err)
		}
	}
	if st.Verified() != snap.Stamp {
		t.Fatalf("verified %q, want the snapshot's stamp", st.Verified())
	}
}

// A track the stage or the snapshot has for its files is not built again; once the stage has
// verified the stamp, a track the snapshot has built is not even stat'ed. #53: a degraded track
// is not read again while its files are unchanged. Replaces TestRepeatImportDoesNotReadUnneededAnalysis253,
// TestLegacyIdentityDoesNotReadAnalysisPayload and the second half of TestIssue53OneBadTrackKeepsTheRest.
func TestFillSkipsWhatIsStagedOrBuilt(t *testing.T) {
	root, snap := fillStick(t, 6)
	testfixture.Write(t, root, testfixture.LargeTrackPath(3), []byte("not an mp3 at all"))
	writeSnapshot(t, root, func(*rbstate.Snapshot) {})
	st := stageOf(t, snap)
	first := mustFill(t, root, FillOptions{Stage: st})
	if first.Staged != 5 || first.Degraded != 1 || !first.Publish {
		t.Fatalf("first job: %+v", first)
	}
	again := mustFill(t, root, FillOptions{Stage: st})
	if again.Staged+again.Degraded != 0 || again.Publish {
		t.Fatalf("second job, nothing applied meanwhile: %+v (the same records do not ask for another remount)", again)
	}
	// A window that had time only for rows' fields did something: the job asks for the next one,
	// once (the take-over of a large library spends its second window on the rows).
	writeSnapshot(t, root, func(s *rbstate.Snapshot) { s.Pending.Rows = 4 })
	if res := mustFill(t, root, FillOptions{Stage: st}); res.Staged+res.Degraded != 0 || !res.Publish {
		t.Fatalf("job after a window that updated rows only: %+v", res)
	}
	if res := mustFill(t, root, FillOptions{Stage: st}); res.Publish {
		t.Fatalf("job after a window that did nothing: %+v", res)
	}
	writeSnapshot(t, root, func(s *rbstate.Snapshot) { s.Pending.Rows = 0 })
	if res := mustFill(t, root, FillOptions{Stage: st}); !res.Publish {
		t.Fatalf("job after the window that finished the rows: %+v", res)
	}
	// The same holds for a track that is staged and waits for a window: with the stamp verified
	// its files are not stat'ed by the jobs in between (a large library takes many windows).
	waiting := filepath.Join(t.TempDir(), "waiting")
	if err := os.Rename(filepath.Join(root, testfixture.LargeTrackPath(1)), waiting); err != nil {
		t.Fatal(err)
	}
	if res := mustFill(t, root, FillOptions{Stage: st}); res.Staged+res.Missing+res.Unread != 0 {
		t.Fatalf("job while a staged track waits for its window: %+v", res)
	}
	if err := os.Rename(waiting, filepath.Join(root, testfixture.LargeTrackPath(1))); err != nil {
		t.Fatal(err)
	}
	applyStage(t, root, st)
	// With the stamp verified the built tracks are not looked at: not even a missing file shows.
	// The degraded track is (a file that is fixed is found without a re-export); it is unchanged.
	hidden := t.TempDir()
	for _, i := range []int{1, 2, 4, 5, 6} {
		if err := os.Rename(filepath.Join(root, testfixture.LargeTrackPath(i)), filepath.Join(hidden, strconv.Itoa(i))); err != nil {
			t.Fatal(err)
		}
	}
	third := mustFill(t, root, FillOptions{Stage: st})
	if third.Staged+third.Degraded+third.Missing+third.Unread != 0 || third.Publish {
		t.Fatalf("job after the window applied everything: %+v", third)
	}
	for _, i := range []int{1, 2, 4, 5, 6} {
		if err := os.Rename(filepath.Join(hidden, strconv.Itoa(i)), filepath.Join(root, testfixture.LargeTrackPath(i))); err != nil {
			t.Fatal(err)
		}
	}
	// A re-export (new stamp) is compared track by track: nothing changed, nothing is built,
	// the degraded track included.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(root, "PIONEER/rekordbox/export.pdb"), later, later); err != nil {
		t.Fatal(err)
	}
	writeSnapshot(t, root, func(s *rbstate.Snapshot) {
		for k, tr := range loadSnapshot(t, root).Tracks {
			s.Tracks[k].Built, s.Tracks[k].Perf = tr.Built, tr.Perf
		}
	})
	fourth := mustFill(t, root, FillOptions{Stage: st})
	if fourth.Staged+fourth.Degraded+fourth.Missing+fourth.Unread != 0 || fourth.Publish {
		t.Fatalf("re-export with unchanged files: %+v", fourth)
	}
	if st.Verified() != loadSnapshot(t, root).Stamp {
		t.Fatal("the re-export's stamp was not verified")
	}
	// One changed audio file: that track alone.
	if err := os.Chtimes(filepath.Join(root, testfixture.LargeTrackPath(5)), later, later); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(root, "PIONEER/rekordbox/export.pdb"), later.Add(time.Hour), later.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	writeSnapshot(t, root, func(s *rbstate.Snapshot) {
		for k, tr := range loadSnapshot(t, root).Tracks {
			s.Tracks[k].Built, s.Tracks[k].Perf = tr.Built, tr.Perf
		}
	})
	fifth := mustFill(t, root, FillOptions{Stage: st})
	if fifth.Staged != 1 || !fifth.Publish || indexOrder(t, st)[len(indexOrder(t, st))-1] != rbstate.FoldPath(testfixture.LargeTrackPath(5)) {
		t.Fatalf("one changed file: %+v", fifth)
	}
}

// setDeck writes stream-sync's deck-activity file as it is just now.
func setDeck(t *testing.T, active bool) {
	t.Helper()
	if err := writePrivateJSON(deckActivityPath(), DeckActivity{Active: active, UpdatedAtMS: time.Now().UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if IsDeckActive() != active {
		t.Fatalf("deck activity %v", active)
	}
}

// setLoading writes the deck-activity file of a deck that is, or is no longer, loading a track.
func setLoading(t *testing.T, loading bool) {
	t.Helper()
	if err := writePrivateJSON(deckActivityPath(), DeckActivity{Loading: loading, UpdatedAtMS: time.Now().UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if IsDeckLoading() != loading {
		t.Fatalf("deck loading %v", loading)
	}
}

// Priority first, newest request first, then every other track sorted by path. A path the view
// does not have is tried a bounded number of times and does not hold the job up; the acks
// survive a restarted queue. Replaces TestOrderTracksForPreparePriorityThenPathSorted,
// TestPriorityImportsTargetTrackFirstInBackground and TestImportInBackgroundConsumesAndAcksPriority.
func TestFillServesThePriorityQueueFirst(t *testing.T) {
	defer SetPriorityDirForTest(t.TempDir())()
	root, snap := fillStick(t, 12)
	q := NewPriorityQueue()
	if _, err := q.Enqueue(root, "../"+testfixture.LargeTrackPath(12), "deck", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Enqueue(root, "../Contents/does-not-exist.mp3", "focus", 0); err != nil {
		t.Fatal(err)
	}
	seq, err := q.Enqueue(root, "../"+strings.ToUpper(testfixture.LargeTrackPath(7)), "preview", 0)
	if err != nil {
		t.Fatal(err)
	}
	st := stageOf(t, snap)
	res := mustFill(t, root, FillOptions{Stage: st})
	if res.Staged != 12 || res.Left != 0 {
		t.Fatalf("fill: %+v", res)
	}
	order := indexOrder(t, st)
	var rest []string
	for i := 1; i <= 12; i++ {
		if i != 7 && i != 12 {
			rest = append(rest, rbstate.FoldPath(testfixture.LargeTrackPath(i)))
		}
	}
	slices.Sort(rest)
	want := append([]string{rbstate.FoldPath(testfixture.LargeTrackPath(7)), rbstate.FoldPath(testfixture.LargeTrackPath(12))}, rest...)
	if !slices.Equal(order, want) {
		t.Fatalf("stage order\n%q\nwant\n%q", order, want)
	}
	vk, _ := volumeIdentity(root)
	if ack := readAck(vk); ack.AckSeq < seq {
		t.Fatalf("ack %+v, want seq %d", ack, seq)
	}
	if p, _ := PendingPriority(root); len(p) != 1 || !strings.Contains(p[0].Path, "does-not-exist") {
		t.Fatalf("pending after the job: %+v (only the unknown path stays, for a later job)", p)
	}
	restarted := NewPriorityQueue()
	seq2, err := restarted.Enqueue(root, "../"+testfixture.LargeTrackPath(7), "deck", 2)
	if err != nil || seq2 <= readAck(vk).AckSeq {
		t.Fatalf("restarted queue seq %d %v, want past the ack", seq2, err)
	}
}

// A prioritized track's mini waveform reaches the live OverviewData at once, never over a valid
// file; an empty file is replaced. Replaces TestImportInBackgroundConsumesAndAcksPriority (the
// live .rgb before the remount) and TestRenameStagePreservesValidDestinationRGB.
func TestFillWritesTheMiniWaveformNeverOverAValidOne(t *testing.T) {
	t.Parallel()
	root, snap := fillStick(t, 3)
	dir := filepath.Join(dbDirOf(root), "OverviewData", snap.LibraryUUID)
	id := func(i int) int64 { return snap.Tracks[rbstate.FoldPath(testfixture.LargeTrackPath(i))].EngineID }
	path := func(i int) string { return filepath.Join(dir, strconv.FormatInt(id(i), 10)+".rgb") }
	raw := make([]byte, 24+3*1024+3)
	binary.BigEndian.PutUint64(raw, 1024)
	binary.BigEndian.PutUint64(raw[8:], 1024)
	raw[100] = 9
	engines, err := enginedb.QCompress(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path(1), engines, 0o644); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path(2), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	mustFill(t, root, FillOptions{Stage: stageOf(t, snap)})
	if b, _ := os.ReadFile(path(1)); !bytes.Equal(b, engines) {
		t.Fatal("a valid mini waveform was replaced")
	}
	for _, i := range []int{2, 3} {
		b, err := os.ReadFile(path(i))
		if err != nil {
			t.Fatal(err)
		}
		if raw, err := enginedb.QUncompress(b, 1<<20); err != nil || !enginedb.ValidRGBOverview(raw) {
			t.Fatalf("track %d: mini waveform %d bytes: %v", i, len(b), err)
		}
	}
}

// bigPWV7 gives the fixture's shared .2EX a 600 KB PWV7.
func bigPWV7(t *testing.T, root string) {
	wave := make([]byte, 12+3*200000)
	binary.BigEndian.PutUint32(wave, 3)
	binary.BigEndian.PutUint32(wave[4:], 200000)
	testfixture.Write(t, root, "PIONEER/USBANLZ/P001/ANLZ0000.2EX", testfixture.PMAI(testfixture.Section("PWV7", 24, wave)))
}

// With no deck playing the job reads at full speed; while one plays its reads are 64 KiB with a
// pause of at least playingReadGap after each, and a deck that starts playing slows the next
// track. Replaces TestBackgroundPassOptionsIdleVsPlaying and
// TestConfirmedRefsSkipsPacingWhenIdleAndPacesWhenPlaying.
func TestFillYieldsToAPlayingDeck(t *testing.T) {
	defer SetPriorityDirForTest(t.TempDir())()
	old, oldCache := playingReadGap, fromCache
	playingReadGap, fromCache = 10*time.Millisecond, 0 // the fixture's reads come from memory: count them all
	defer func() { playingReadGap, fromCache = old, oldCache }()
	run := func(active bool) time.Duration {
		root, snap := fillStick(t, 1)
		bigPWV7(t, root)
		writeSnapshot(t, root, func(*rbstate.Snapshot) {})
		setDeck(t, active)
		start := time.Now()
		res := mustFill(t, root, FillOptions{Stage: stageOf(t, snap)})
		if res.Staged != 1 {
			t.Fatalf("fill: %+v", res)
		}
		return time.Since(start)
	}
	idle := run(false)
	playing := run(true)
	// 600 KB in 64 KiB reads is 10 paced reads of the .2EX alone.
	if playing < 10*playingReadGap {
		t.Fatalf("with a deck playing the job took %s, want at least %s of pauses", playing, 10*playingReadGap)
	}
	if idle >= playing/2 {
		t.Fatalf("idle %s, playing %s: the idle job paused", idle, playing)
	}
}

// A stop ends the job at once and keeps what it staged; the next job goes on from there and
// only then verifies the stamp. The progress count never goes down and reaches the total.
// Replaces TestIssue253ChecksArePacedAndStopCleanly (the stop), TestSlowStickMakesProgressOnEveryImport
// and TestIssue328BackgroundJobCountsThroughout.
func TestFillStopsCleanlyAndGoesOnLater(t *testing.T) {
	defer SetPriorityDirForTest(t.TempDir())()
	old, oldCache := playingReadGap, fromCache
	playingReadGap, fromCache = 5*time.Millisecond, 0
	defer func() { playingReadGap, fromCache = old, oldCache }()
	root, snap := fillStick(t, 20)
	bigPWV7(t, root)
	writeSnapshot(t, root, func(*rbstate.Snapshot) {})
	setDeck(t, true)
	st := stageOf(t, snap)
	ctx, cancel := context.WithCancel(context.Background())
	var mu sync.Mutex
	var calls [][2]int
	progress := func(done, total int) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, [2]int{done, total})
		if done == 3 {
			cancel()
		}
	}
	res, err := FillInBackground(ctx, root, FillOptions{Stage: st, Progress: progress})
	if err != nil || res.Left == 0 || res.Staged < 3 || res.Staged+res.Left != 20 {
		t.Fatalf("stopped job: %+v %v", res, err)
	}
	if st.Verified() != "" {
		t.Fatal("a stopped job verified the stamp")
	}
	setDeck(t, false)
	next := mustFill(t, root, FillOptions{Stage: st, Progress: progress})
	if next.Staged != res.Left || next.Left != 0 || st.Verified() != snap.Stamp {
		t.Fatalf("next job: %+v after %+v", next, res)
	}
	last := -1
	for i, c := range calls {
		if c[1] != 20 {
			t.Fatalf("progress %v: total", c)
		}
		if i > 0 && c[0] < last && c[0] != 0 {
			t.Fatalf("progress went down: %v", calls)
		}
		last = c[0]
	}
	if calls[len(calls)-1] != [2]int{20, 20} {
		t.Fatalf("progress ended at %v", calls[len(calls)-1])
	}
}

// The job waits while a window holds the volume, and starts when it lets go.
func TestFillWaitsForTheWindow(t *testing.T) {
	t.Parallel()
	root, snap := fillStick(t, 2)
	unlock, err := rbstate.LockVolume(root, 0)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan FillResult, 1)
	go func() {
		res, _ := FillInBackground(context.Background(), root, FillOptions{Stage: stageOf(t, snap)})
		done <- res
	}()
	select {
	case res := <-done:
		unlock()
		t.Fatalf("the job ran beside a window: %+v", res)
	case <-time.After(300 * time.Millisecond):
	}
	unlock()
	select {
	case res := <-done:
		if res.Staged != 2 {
			t.Fatalf("after the window: %+v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the job did not start after the window")
	}
}

// Publish counts only what a window would apply: records of the view's current row hash for
// tracks the bridge writes. An Engine-made row (#252) is never staged.
func TestFillPublishesOnlyWhatAWindowWouldApply(t *testing.T) {
	t.Parallel()
	root, snap := fillStick(t, 3)
	native := rbstate.FoldPath(testfixture.LargeTrackPath(2))
	writeSnapshot(t, root, func(s *rbstate.Snapshot) { s.Tracks[native].Native = true })
	st := stageOf(t, snap)
	stale := &rbstate.Staged{Key: rbstate.FoldPath(testfixture.LargeTrackPath(1)), Sig: rbstate.TrackSig{Rules: rbstate.Rules, Row: "an older export"}}
	if err := st.Put(stale); err != nil {
		t.Fatal(err)
	}
	res := mustFill(t, root, FillOptions{Stage: st})
	if res.Staged != 2 || !res.Publish {
		t.Fatalf("fill: %+v", res)
	}
	if _, err := st.Get(native); err == nil {
		t.Fatal("Engine's own row was staged")
	}
	applyStage(t, root, st)
	if err := st.Put(stale); err != nil {
		t.Fatal(err)
	}
	if res = mustFill(t, root, FillOptions{Stage: st}); res.Publish || res.Staged != 0 {
		t.Fatalf("after the window, a record of an older export in the stage: %+v", res)
	}
}

// A track the volume refuses (here a symlink) is logged and left unstaged; it does not stop the
// job, which stages the others and still verifies the stamp: the track was looked at, and the next
// job looks at it again. Replaces TestPrepare252UnreadableFirstTrackCannotStarveResumedMounts (one
// bad track cannot hold the others up; its per-mount stat budget is gone with the deadline).
func TestFillGoesOnPastATrackItCannotRead(t *testing.T) {
	t.Parallel()
	root, snap := fillStick(t, 4)
	bad := filepath.Join(root, testfixture.LargeTrackPath(1))
	if err := os.Rename(bad, bad+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bad+".real", bad); err != nil {
		t.Fatal(err)
	}
	st := stageOf(t, snap)
	res := mustFill(t, root, FillOptions{Stage: st})
	if res.Unread != 1 || res.Staged != 3 || res.Left != 0 || st.Verified() != snap.Stamp {
		t.Fatalf("fill: %+v, verified %q", res, st.Verified())
	}
	if err := os.Remove(bad); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(bad+".real", bad); err != nil {
		t.Fatal(err)
	}
	if res = mustFill(t, root, FillOptions{Stage: st}); res.Staged != 1 || res.Unread != 0 {
		t.Fatalf("after the file is back: %+v", res)
	}
}

// While a deck plays, a read that went to the stick is followed by a pause as long as it took and
// at least playingReadGap; one the page cache served is not; a stop ends the pause at once.
func TestPacerPausesOnlyAfterTheStick(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	p := &pacer{ctx: ctx, active: func() bool { return true }}
	opts, playing := p.readOptions()
	if !playing || opts.Chunk != 64<<10 || opts.Pause == nil {
		t.Fatalf("playing: %+v", opts)
	}
	measure := func(took time.Duration) time.Duration {
		start := time.Now()
		if err := opts.Pause(1, took); err != nil {
			t.Fatal(err)
		}
		return time.Since(start)
	}
	if d := measure(100 * time.Microsecond); d > playingReadGap/2 {
		t.Fatalf("a read from the cache paused %s", d)
	}
	if d := measure(fromCache); d < playingReadGap {
		t.Fatalf("a read of the stick paused %s, want at least %s", d, playingReadGap)
	}
	if d := measure(3 * playingReadGap); d < 3*playingReadGap {
		t.Fatalf("a slow read paused %s, want as long as it took", d)
	}
	if p.pauses != 2 {
		t.Fatalf("%d pauses counted", p.pauses)
	}
	cancel()
	start := time.Now()
	if err := opts.Pause(1, time.Hour); err == nil || time.Since(start) > time.Second {
		t.Fatalf("a stopped job paused: %v after %s", err, time.Since(start))
	}
	if _, playing = (&pacer{ctx: context.Background(), active: func() bool { return false }}).readOptions(); playing {
		t.Fatal("no deck playing, yet paced")
	}
}

// With /data at the stage's floor the job stops, says what it staged so a window applies and
// drops it, and does not fail: the next job goes on.
func TestFillStopsAtAFullStageAndPublishesWhatItHas(t *testing.T) {
	root, snap := fillStick(t, 6)
	st := stageOf(t, snap)
	old := putStaged
	defer func() { putStaged = old }()
	puts := 0
	putStaged = func(s *rbstate.Stage, rec *rbstate.Staged) error {
		if puts++; puts > 2 {
			return rbstate.ErrStageFull
		}
		return old(s, rec)
	}
	res := mustFill(t, root, FillOptions{Stage: st})
	if res.Staged != 2 || res.Left != 4 || !res.Publish || st.Verified() != "" {
		t.Fatalf("full stage: %+v, verified %q", res, st.Verified())
	}
	putStaged = old
	applyStage(t, root, st)
	if res = mustFill(t, root, FillOptions{Stage: st}); res.Staged != 4 || res.Left != 0 || st.Verified() != snap.Stamp {
		t.Fatalf("after the window: %+v", res)
	}
}

// A file that was missing comes back without a re-export: the next job finds it, though the
// stage has verified the stamp. Built tracks are still not stat'ed.
func TestFillFindsAMissingFileThatCameBack(t *testing.T) {
	t.Parallel()
	root, snap := fillStick(t, 3)
	gone := filepath.Join(root, testfixture.LargeTrackPath(2))
	saved, err := os.ReadFile(gone)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	st := stageOf(t, snap)
	if res := mustFill(t, root, FillOptions{Stage: st}); res.Missing != 1 || res.Staged != 2 {
		t.Fatalf("first job: %+v", res)
	}
	applyStage(t, root, st)
	s := loadSnapshot(t, root)
	key := rbstate.FoldPath(testfixture.LargeTrackPath(2))
	s.Tracks[key].Perf, s.Tracks[key].EngineID = rbstate.PerfMissing, 0 // as the window leaves it
	if err = s.Save(dbDirOf(root)); err != nil {
		t.Fatal(err)
	}
	if res := mustFill(t, root, FillOptions{Stage: st}); res.Staged+res.Missing != 0 || res.Publish {
		t.Fatalf("still missing: %+v", res)
	}
	testfixture.Write(t, root, testfixture.LargeTrackPath(2), saved)
	if res := mustFill(t, root, FillOptions{Stage: st}); res.Staged != 1 || !res.Publish {
		t.Fatalf("the file came back: %+v", res)
	}
}

// A FAT32 folder holds 65,536 entries and a list waveform file takes two of them, so Engine's
// folder of them is full at about 32,700 tracks (50,000 synthetic tracks on the replica: 17,000
// failed writes, each a search of the full folder). The job stops writing them at the first
// refusal, says so once and stages every track all the same.
func TestFillStopsWritingListWaveformsWhenTheirFolderIsFull(t *testing.T) {
	root, snap := fillStick(t, 12)
	tries := 0
	real := writeRGBFile
	defer func() { writeRGBFile = real }()
	writeRGBFile = func(dir, uuid string, id int64, body []byte) error {
		if tries++; tries > 4 {
			return &os.LinkError{Op: "rename", Old: "tmp", New: "rgb", Err: syscall.ENOSPC}
		}
		return real(dir, uuid, id, body)
	}
	out := captureLog(t)
	if res := mustFill(t, root, FillOptions{Stage: stageOf(t, snap)}); res.Staged != 12 || res.Unread != 0 {
		t.Fatalf("fill: %+v", res)
	}
	files, _ := filepath.Glob(filepath.Join(dbDirOf(root), "OverviewData", snap.LibraryUUID, "*.rgb"))
	if tries != 5 || len(files) != 4 || strings.Count(out.String(), "takes no more files") != 1 || strings.Contains(out.String(), "mini waveform of track") {
		t.Fatalf("%d tries, %d files written; log:\n%s", tries, len(files), out)
	}
}

// Finding 4.1: while any deck is loading a track (/Track/SongLoading -> loading:true in
// rb-deck-activity.json), even when all decks are paused (active:false), FillInBackground
// must do zero stick I/O until loading clears.
func TestFillHaltsStickIOWhileDeckLoadingOnPausedDeck(t *testing.T) {
	defer SetPriorityDirForTest(t.TempDir())()
	root, snap := fillStick(t, 8)
	writeLoading := func(loading bool) {
		raw := fmt.Sprintf(`{"active":false,"loading":%v,"updatedAtMs":%d}`, loading, time.Now().UnixMilli())
		if err := writePrivate(deckActivityPath(), []byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	writeLoading(true)

	var rgbWrites atomic.Int64
	real := writeRGBFile
	defer func() { writeRGBFile = real }()
	writeRGBFile = func(dir, uuid string, id int64, body []byte) error {
		rgbWrites.Add(1)
		return real(dir, uuid, id, body)
	}

	var prog atomic.Int64
	done := make(chan FillResult, 1)
	go func() {
		res, err := FillInBackground(context.Background(), root, FillOptions{
			Stage:    stageOf(t, snap),
			Progress: func(d, _ int) { prog.Store(int64(d)) },
		})
		if err != nil {
			t.Errorf("fill: %v", err)
		}
		done <- res
	}()

	time.Sleep(150 * time.Millisecond)
	if w, p := rgbWrites.Load(), prog.Load(); w != 0 || p != 0 {
		writeLoading(false)
		<-done
		t.Fatalf("stick I/O ran while paused deck was loading: rgbWrites=%d progress=%d", w, p)
	}

	writeLoading(false)
	select {
	case res := <-done:
		if res.Staged != 8 || res.Left != 0 {
			t.Fatalf("after loading cleared: %+v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("fill did not resume after loading cleared")
	}
}

// Finding 4.4: readJobView and writeRGB must pace stick I/O while a deck is playing.
func TestFillPacesReadJobViewAndWriteRGB(t *testing.T) {
	defer SetPriorityDirForTest(t.TempDir())()
	oldGap, oldCache := playingReadGap, fromCache
	playingReadGap, fromCache = 12*time.Millisecond, 0
	defer func() { playingReadGap, fromCache = oldGap, oldCache }()

	root, snap := fillStick(t, 6)
	// Pad export.pdb to >256 KiB (trailing zero bytes are ignored by PDB header page count)
	// so paced 64 KiB reads execute >=4 chunks in readJobView.
	pdb := filepath.Join(root, "PIONEER/rekordbox/export.pdb")
	b, err := os.ReadFile(pdb)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 260<<10 {
		padded := make([]byte, 260<<10)
		copy(padded, b)
		if err := os.WriteFile(pdb, padded, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Mark every track as already built & verified in the stage, leaving only readJobView
	// and the staged->live RGB replay loop (6 files with mismatched EngineID) to run.
	st := stageOf(t, snap)
	first := mustFill(t, root, FillOptions{Stage: st})
	if first.Staged != 6 {
		t.Fatalf("seed fill: %+v", first)
	}
	// Remove written RGBs and mark snapshot as already PerfApplied with a new EngineID so
	// FillInBackground runs readJobView + the 6-file writeRGB loop and zero BuildTrack work.
	_ = os.RemoveAll(filepath.Join(dbDirOf(root), "OverviewData"))
	entries, _, err := st.Entries()
	if err != nil {
		t.Fatal(err)
	}
	writeSnapshot(t, root, func(s *rbstate.Snapshot) {
		for k, tr := range s.Tracks {
			if e := entries[k]; e != nil {
				tr.Perf = rbstate.PerfApplied
				tr.Built = e.Sig
				tr.EngineID = e.EngineID + 100
			}
		}
	})

	setDeck(t, true)
	var firstRGBAt time.Time
	rgbCount := 0
	real := writeRGBFile
	defer func() { writeRGBFile = real }()
	writeRGBFile = func(dir, uuid string, id int64, body []byte) error {
		if firstRGBAt.IsZero() {
			firstRGBAt = time.Now()
		}
		rgbCount++
		return real(dir, uuid, id, body)
	}
	start := time.Now()
	_ = mustFill(t, root, FillOptions{Stage: st})
	total := time.Since(start)
	if rgbCount != 6 {
		t.Fatalf("expected 6 rgb writes, got %d", rgbCount)
	}
	// readJobView must pace across >=4 chunks (>=48 ms) before the first RGB write,
	// and 6 RGB writes must pace >=6*12 ms (>=72 ms) after that.
	if readDur := firstRGBAt.Sub(start); readDur < 4*playingReadGap {
		t.Fatalf("readJobView was not paced while deck played: took %s, want >= %s", readDur, 4*playingReadGap)
	}
	if rgbDur := total - firstRGBAt.Sub(start); rgbDur < 6*playingReadGap {
		t.Fatalf("writeRGB loop was not paced while deck played: took %s, want >= %s", rgbDur, 6*playingReadGap)
	}
}

// Finding 4.1: IsEngineCopying detects Engine writing into /data/inMusicTempFiles/
// (O_WRONLY/O_RDWR, not O_RDONLY) and halts FillInBackground until the copy closes.
func TestIsEngineCopyingHaltsFill(t *testing.T) {
	proc := t.TempDir()
	copies := filepath.Join(t.TempDir(), "inMusicTempFiles")
	if err := os.MkdirAll(copies, 0o755); err != nil {
		t.Fatal(err)
	}
	pidDir := filepath.Join(proc, "4242")
	if err := os.MkdirAll(filepath.Join(pidDir, "fd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pidDir, "fdinfo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "comm"), []byte("Engine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	copyTarget := filepath.Join(copies, "track.mp3")
	if err := os.Symlink(copyTarget, filepath.Join(pidDir, "fd", "7")); err != nil {
		t.Fatal(err)
	}
	fdinfo := filepath.Join(pidDir, "fdinfo", "7")
	if err := os.WriteFile(fdinfo, []byte("pos:\t0\nflags:\t0100000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldProc, oldCopies := engineProcDir, engineCopiesDir
	engineProcDir, engineCopiesDir = proc, copies+"/"
	defer func() {
		engineProcDir, engineCopiesDir = oldProc, oldCopies
	}()
	if IsEngineCopying() {
		t.Fatal("O_RDONLY fd should not report IsEngineCopying")
	}
	if err := os.WriteFile(fdinfo, []byte("pos:\t0\nflags:\t0100001\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !IsEngineCopying() {
		t.Fatal("O_WRONLY fd in copies dir must report IsEngineCopying")
	}
	_ = os.Remove(filepath.Join(pidDir, "fd", "7"))
	if IsEngineCopying() {
		t.Fatal("closed fd should clear IsEngineCopying")
	}
}

// Finding 4.2, as the maintainer's rule of 2026-11-29 changed it ("background filling never waits
// for idle indefinitely"): the job writes nothing on the stick while a deck LOADS a track, and
// goes on when the load has ended. A playing deck no longer holds the next library: that wait
// left a stick inserted during a set without its lists for as long as the set lasted. While a
// deck plays the build's writes are small and paced (TestRBInstantJobFinishesWhileADeckPlays).
func TestFillDefersNextLibraryCopyWhileDeckPlaying(t *testing.T) {
	t.Run("first_insert_waits_for_a_load", func(t *testing.T) {
		defer SetPriorityDirForTest(t.TempDir())()
		base := t.TempDir()
		t.Setenv(rbstate.StageEnv, filepath.Join(base, "stage"))
		mount := filepath.Join(base, "stick")
		testfixture.LargeExport(t, mount, 40)

		setLoading(t, true)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		type outcome struct {
			res FillResult
			err error
		}
		doneCh := make(chan outcome, 1)
		go func() {
			r, e := FillInBackground(ctx, mount, FillOptions{})
			doneCh <- outcome{r, e}
		}()

		time.Sleep(180 * time.Millisecond)
		select {
		case out := <-doneCh:
			t.Fatalf("FillInBackground finished while a deck loaded: res=%+v err=%v", out.res, out.err)
		default:
		}
		if _, err := os.Stat(filepath.Join(dbDirOf(mount), nextDB)); err == nil {
			t.Fatal(".rb-next.db was written to the stick while a deck loaded")
		}
		if _, err := os.Stat(filepath.Join(dbDirOf(mount), rbstate.SwapName)); err == nil {
			t.Fatal(".rb-next.swap was written to the stick while a deck loaded")
		}

		setDeck(t, true) // the load has ended and the deck plays: the job goes on
		out := <-doneCh
		if out.err != nil || !out.res.Publish {
			t.Fatalf("after the load, the deck playing: res=%+v err=%v", out.res, out.err)
		}
		if _, err := os.Stat(filepath.Join(dbDirOf(mount), nextDB)); err != nil {
			t.Fatalf("expected .rb-next.db after the load: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dbDirOf(mount), rbstate.SwapName)); err != nil {
			t.Fatalf("expected .rb-next.swap after the load: %v", err)
		}
	})

	t.Run("existing_stick_makes_the_next_library_while_a_deck_plays", func(t *testing.T) {
		defer SetPriorityDirForTest(t.TempDir())()
		oldGap, oldCache := playingReadGap, fromCache
		playingReadGap, fromCache = 2*time.Millisecond, 0
		defer func() { playingReadGap, fromCache = oldGap, oldCache }()

		base := t.TempDir()
		t.Setenv(rbstate.StageEnv, filepath.Join(base, "stage"))
		mount := filepath.Join(base, "stick")
		testfixture.LargeExport(t, mount, 10)
		mountNow(t, mount, MountOptions{})

		// Re-export with 15 more tracks so Diff(view, snap).structural() is true.
		testfixture.LargeExport(t, mount, 25)
		later := time.Now().Add(time.Hour)
		_ = os.Chtimes(filepath.Join(mount, "PIONEER/rekordbox/export.pdb"), later, later)

		keepDeck(t, true, false)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		res, err := FillInBackground(ctx, mount, FillOptions{})
		if err != nil || !res.Publish {
			t.Fatalf("the next library was not made while a deck played: res=%+v err=%v", res, err)
		}
		if !IsDeckActive() {
			t.Fatal("the deck stopped playing during the test")
		}
		if _, err := os.Stat(filepath.Join(dbDirOf(mount), nextDB)); err != nil {
			t.Fatalf("expected .rb-next.db: %v", err)
		}
	})
}
