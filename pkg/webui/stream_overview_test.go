package webui

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/analyzer"
	"github.com/Cd1s/EngineX-OS/pkg/deemixclient"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/providers"
	"github.com/Cd1s/EngineX-OS/pkg/rekordbox"
	"github.com/Cd1s/EngineX-OS/pkg/resourceguard"
)

func writeTestWAV(t *testing.T, path string, secs int) {
	t.Helper()
	sr := 44100
	n := sr * secs
	dataBytes := n * 4
	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 2)
	binary.LittleEndian.PutUint32(buf[24:28], uint32(sr))
	binary.LittleEndian.PutUint32(buf[28:32], uint32(sr*4))
	binary.LittleEndian.PutUint16(buf[32:34], 4)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))
	for i := 0; i < n; i++ {
		s := int16(18000 * math.Sin(2*math.Pi*200*float64(i)/float64(sr)))
		binary.LittleEndian.PutUint16(buf[44+i*4:], uint16(s))
		binary.LittleEndian.PutUint16(buf[44+i*4+2:], uint16(s))
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestStreamOverviewGatewayScope(t *testing.T) {
	tmp := t.TempDir()
	oldDir := streamOverviewDir
	streamOverviewDir = filepath.Join(tmp, "ov")
	defer func() { streamOverviewDir = oldDir }()

	wav := filepath.Join(tmp, "deezer.wav")
	writeTestWAV(t, wav, 5)
	mp4 := filepath.Join(tmp, "am.mp4")
	if err := os.WriteFile(mp4, []byte("\x00\x00\x00\x18ftypM4A \x00\x00\x00\x00M4A isom"), 0o644); err != nil {
		t.Fatal(err)
	}

	jobs := NewJobs(Pipeline{
		Guard:   resourceguard.New(resourceguard.Config{Disabled: true}),
		Catalog: &providers.Deezer{},
		Deemix:  &deemixclient.Client{DownloadDir: tmp},
	})
	defer jobs.Close()
	s := New(Config{StateDir: filepath.Join(tmp, "state")}, jobs)
	defer s.Close()

	// 1. Streamed non-rekordbox track produces a valid EXOV1 sidecar.
	deezerTrack := providers.Track{ID: "dz-1", Provider: "deezer", Title: "Song"}
	jobs.mu.Lock()
	jobs.files[trackKey(deezerTrack)] = fetched{matched: deezerTrack, dl: &deemixclient.Download{Path: wav}}
	jobs.mu.Unlock()
	id := s.tidal.addTrack(trackRef{track: deezerTrack})

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/stream/%d.wav", id), nil)
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	s.tidal.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("stream GET status %d: %s", rec.Code, rec.Body.String())
	}

	fp, err := analyzer.OverviewFileFingerprint(wav)
	if err != nil {
		t.Fatal(err)
	}
	sidecar := filepath.Join(streamOverviewDir, fp+".ov")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sidecar); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	b, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatalf("expected sidecar at %s for id=%d: %v", sidecar, id, err)
	}
	if _, _, err := analyzer.ParseOverviewSidecar(b); err != nil {
		t.Fatalf("invalid sidecar written by gateway: %v", err)
	}

	// 2. Drive track (ref.file != "") and rekordbox track MUST NOT write any sidecar.
	driveWav := filepath.Join(tmp, "drive.wav")
	writeTestWAV(t, driveWav, 4)
	s.enqueueStreamOverview(2, localProvider, driveWav)
	s.enqueueStreamOverview(3, rekordboxScope, driveWav)
	s.enqueueStreamOverview(4, "applemusic", mp4)
	s.stopStreamOverview()

	driveFP, _ := analyzer.OverviewFileFingerprint(driveWav)
	if _, err := os.Stat(filepath.Join(streamOverviewDir, driveFP+".ov")); !os.IsNotExist(err) {
		t.Fatalf("unexpected sidecar for local/rekordbox track")
	}
	mp4FP, _ := analyzer.OverviewFileFingerprint(mp4)
	if _, err := os.Stat(filepath.Join(streamOverviewDir, mp4FP+".ov")); !os.IsNotExist(err) {
		t.Fatalf("unexpected sidecar for mp4 track")
	}

	_ = context.Background()
}

// fakeEngineAnalysers makes one Engine analyser whose CPU time grows while busy is set.
func fakeEngineAnalysers(t *testing.T, grace, quiet, watch time.Duration, busy *atomic.Bool) {
	oldGrace, oldQuiet, oldWatch, oldPIDs, oldCPU := streamOverviewGrace, streamOverviewQuiet, streamOverviewWatch, engineAnalysers, analyserCPU
	t.Cleanup(func() {
		streamOverviewGrace, streamOverviewQuiet, streamOverviewWatch, engineAnalysers, analyserCPU = oldGrace, oldQuiet, oldWatch, oldPIDs, oldCPU
	})
	streamOverviewGrace, streamOverviewQuiet, streamOverviewWatch = grace, quiet, watch
	var ticks atomic.Int64
	engineAnalysers = func() []int { return []int{1} }
	analyserCPU = func([]int) int64 {
		if busy.Load() {
			return ticks.Add(100)
		}
		return ticks.Load()
	}
}

// Real decks, 2026-11-28: the peaks decode ran in stream-sync while Engine analysed the same WebDAV track, and Engine
// (which downloads the track from stream-sync) took 75-90 s instead of 30 s. The decode now waits for Engine.
func TestStreamOverviewWaitsForEngineAnalysers(t *testing.T) {
	tmp := t.TempDir()
	var busy atomic.Bool
	busy.Store(true)
	fakeEngineAnalysers(t, 0, time.Second, time.Second, &busy)
	wav := filepath.Join(tmp, "a.wav")
	writeTestWAV(t, wav, 5)
	fp, err := analyzer.OverviewFileFingerprint(wav)
	if err != nil {
		t.Fatal(err)
	}
	q := newStreamOverviewQueue(resourceguard.New(resourceguard.Config{Disabled: true}), filepath.Join(tmp, "ov"), &sync.WaitGroup{})
	done := make(chan bool, 1)
	go func() {
		done <- q.runOne(context.Background(), streamOverviewJob{id: 1, provider: "webdav", path: wav})
	}()
	select {
	case <-done:
		t.Fatal("the peaks decode ran while Engine was analysing")
	case <-time.After(1500 * time.Millisecond):
	}
	busy.Store(false)
	select {
	case again := <-done:
		if again {
			t.Fatal("decode with Engine idle asked for a retry")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the peaks decode never started after Engine went idle")
	}
	if _, err := os.Stat(filepath.Join(tmp, "ov", fp+".ov")); err != nil {
		t.Fatalf("no sidecar after Engine went idle: %v", err)
	}
}

// Engine starts analysing (another load) while the decode runs: the decode stops, writes nothing and asks for a retry.
func TestStreamOverviewPausesWhenEngineStartsAnalysing(t *testing.T) {
	tmp := t.TempDir()
	var busy atomic.Bool
	fakeEngineAnalysers(t, 0, 0, time.Millisecond, &busy)
	wav := filepath.Join(tmp, "long.wav")
	writeTestWAV(t, wav, 120)
	fp, err := analyzer.OverviewFileFingerprint(wav)
	if err != nil {
		t.Fatal(err)
	}
	sidecar := filepath.Join(tmp, "ov", fp+".ov")
	q := newStreamOverviewQueue(resourceguard.New(resourceguard.Config{Disabled: true}), filepath.Join(tmp, "ov"), &sync.WaitGroup{})
	job := streamOverviewJob{id: 1, provider: "webdav", path: wav}
	busy.Store(true)
	if again := q.runOne(context.Background(), job); !again {
		t.Fatal("a decode that overlapped Engine's analysis ran on; want it paused for a retry")
	}
	if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
		t.Fatalf("a paused decode left a sidecar: %v", err)
	}
	busy.Store(false)
	if again := q.runOne(context.Background(), job); again {
		t.Fatal("decode with Engine idle asked for a retry")
	}
	if _, err := os.Stat(sidecar); err != nil {
		t.Fatalf("no sidecar after the retry: %v", err)
	}
}

// Review P1: a corrupt or valid-CRC mismatched sidecar already on disk must not be
// treated as a cache hit; runOne must discard and regenerate a valid sidecar.
func TestStreamOverviewRegeneratesCorruptCachedSidecar(t *testing.T) {
	tmp := t.TempDir()
	wav := filepath.Join(tmp, "track.wav")
	writeTestWAV(t, wav, 4)
	fp, err := analyzer.OverviewFileFingerprint(wav)
	if err != nil {
		t.Fatal(err)
	}
	ovDir := filepath.Join(tmp, "ov")
	if err := os.MkdirAll(ovDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sidecar := filepath.Join(ovDir, fp+".ov")

	// Seed a valid-CRC sidecar with a mismatched compressed payload (inflates to 0 bytes).
	ov, err := analyzer.ComputeOverviewPeaks(context.Background(), wav, nil)
	if err != nil {
		t.Fatal(err)
	}
	emptyZ, err := enginedb.QCompress(nil)
	if err != nil {
		t.Fatal(err)
	}
	badBlob, err := analyzer.EncodeOverviewSidecar(ov.Raw[:], emptyZ)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidecar, badBlob, 0o644); err != nil {
		t.Fatal(err)
	}

	q := newStreamOverviewQueue(resourceguard.New(resourceguard.Config{Disabled: true}), ovDir, &sync.WaitGroup{})
	if again := q.runOne(context.Background(), streamOverviewJob{id: 1, provider: "deezer", path: wav}); again {
		t.Fatal("unexpected retry request")
	}

	got, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatalf("sidecar missing after regeneration: %v", err)
	}
	if _, _, err := analyzer.ParseOverviewSidecar(got); err != nil {
		t.Fatalf("corrupt cached sidecar was not regenerated: %v", err)
	}
	if len(got) == len(badBlob) {
		t.Fatalf("sidecar still has corrupt length %d", len(got))
	}
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureStreamOverviewLogs(t *testing.T) *syncLogBuffer {
	t.Helper()
	var buf syncLogBuffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

// Regression (real-deck finding): loading a second streamed track while Track 1 is
// deferred in waitEngineIdle must NOT preempt and silently discard Track 1. Both
// tracks must produce valid EXOV1 sidecars and log their queue lifecycle.
func TestStreamOverviewNoPreemptionDropDuringWait(t *testing.T) {
	tmp := t.TempDir()
	ovDir := filepath.Join(tmp, "ov")

	var busy atomic.Bool
	busy.Store(true)
	fakeEngineAnalysers(t, 0, time.Second, time.Second, &busy)
	logs := captureStreamOverviewLogs(t)

	wav1 := filepath.Join(tmp, "webdav1.wav")
	wav2 := filepath.Join(tmp, "webdav2.wav")
	writeTestWAV(t, wav1, 3)
	writeTestWAV(t, wav2, 4)
	fp1, err := analyzer.OverviewFileFingerprint(wav1)
	if err != nil {
		t.Fatal(err)
	}
	fp2, err := analyzer.OverviewFileFingerprint(wav2)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	q := newStreamOverviewQueue(resourceguard.New(resourceguard.Config{Disabled: true}), ovDir, &wg)
	q.enqueue(streamOverviewJob{id: 1, provider: "webdav", path: wav1})
	time.Sleep(150 * time.Millisecond) // Track 1 is now inside waitEngineIdle.
	q.enqueue(streamOverviewJob{id: 2, provider: "webdav", path: wav2})
	time.Sleep(100 * time.Millisecond)

	busy.Store(false)
	waitForFile(t, filepath.Join(ovDir, fp1+".ov"), 10*time.Second)
	waitForFile(t, filepath.Join(ovDir, fp2+".ov"), 10*time.Second)
	q.close()
	wg.Wait()

	out := logs.String()
	for _, want := range []string{
		"stream-overview track=1 provider=webdav",
		"stream-overview track=2 provider=webdav",
		"result=queued",
		"result=ready",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing log %q in:\n%s", want, out)
		}
	}
}

// Regression (real-deck finding): cancelling a job during waitEngineIdle must log a
// stream-overview exit line rather than disappearing silently.
func TestStreamOverviewWaitCancelLogsExit(t *testing.T) {
	tmp := t.TempDir()
	ovDir := filepath.Join(tmp, "ov")

	var busy atomic.Bool
	busy.Store(true)
	fakeEngineAnalysers(t, 0, time.Second, time.Second, &busy)
	logs := captureStreamOverviewLogs(t)

	wav := filepath.Join(tmp, "cancel.wav")
	writeTestWAV(t, wav, 2)

	var wg sync.WaitGroup
	q := newStreamOverviewQueue(resourceguard.New(resourceguard.Config{Disabled: true}), ovDir, &wg)
	q.enqueue(streamOverviewJob{id: 55, provider: "webdav", path: wav})
	time.Sleep(150 * time.Millisecond)
	q.close()
	wg.Wait()

	out := logs.String()
	if !strings.Contains(out, "track=55 provider=webdav") || !strings.Contains(out, "result=cancelled reason=waiting-idle") {
		t.Fatalf("waitEngineIdle cancel did not log exit line:\n%s", out)
	}
}

// Regression (real-deck finding): every queue exit must emit one stream-overview log line
// (excluded-provider, empty-path, duplicate, queue-full, waiting-idle cancel, shutdown drop, closed).
func TestStreamOverviewEveryExitLogsOneLine(t *testing.T) {
	tmp := t.TempDir()
	ovDir := filepath.Join(tmp, "ov")
	oldDir, oldPoll := streamOverviewDir, streamOverviewPoll
	streamOverviewDir = ovDir
	streamOverviewPoll = 20 * time.Millisecond
	t.Cleanup(func() { streamOverviewDir, streamOverviewPoll = oldDir, oldPoll })

	var busy atomic.Bool
	busy.Store(true)
	fakeEngineAnalysers(t, 0, 60*time.Millisecond, 20*time.Millisecond, &busy)
	logs := captureStreamOverviewLogs(t)

	s := New(Config{StateDir: filepath.Join(tmp, "state")}, nil)
	wav := filepath.Join(tmp, "a.wav")
	writeTestWAV(t, wav, 2)

	// Pre-queue exits: excluded provider and empty path.
	s.enqueueStreamOverview(10, rekordboxScope, wav)
	s.enqueueStreamOverview(11, localProvider, wav)
	s.enqueueStreamOverview(12, "webdav", "")

	// Queue active + duplicate + overflow (> streamOverviewQueueCap).
	s.enqueueStreamOverviewStep(100, "webdav", wav, "streaming://TIDAL/Track/100", "manifest")
	time.Sleep(60 * time.Millisecond) // track 100 now active in waitEngineIdle
	s.enqueueStreamOverviewStep(100, "webdav", wav, "streaming://TIDAL/Track/100", "stream")
	for i := 1; i <= streamOverviewQueueCap+1; i++ {
		p := filepath.Join(tmp, fmt.Sprintf("q-%d.wav", i))
		writeTestWAV(t, p, 1)
		s.enqueueStreamOverviewStep(int64(100+i), "webdav", p, "", "manifest")
	}

	// Shut down while track 100 is waiting for Engine idle and pending jobs are queued.
	s.Close()
	// Enqueue after close must log closed.
	s.enqueueStreamOverviewStep(999, "webdav", wav, "", "manifest")

	out := logs.String()
	for _, want := range []string{
		"track=10 provider=rekordbox step=enqueue result=skip reason=excluded-provider",
		"track=11 provider=local step=enqueue result=skip reason=excluded-provider",
		"track=12 provider=webdav step=enqueue result=skip reason=empty-path",
		"track=100 provider=webdav step=stream result=skip reason=duplicate",
		"track=101 provider=webdav step=manifest result=dropped reason=queue-full",
		"track=100 provider=webdav step=manifest result=cancelled reason=waiting-idle",
		"result=dropped reason=shutdown",
		"track=999 provider=webdav step=manifest result=skip reason=closed",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing exit log %q in:\n%s", want, out)
		}
	}
}

// Regression (real-deck finding): when Engine loads a cached WebDAV download directly
// (e.g. from stm.db/History/Collection or after stream-sync restarts and drops /run),
// decksPost must still queue Stage 1 and produce the sidecar without playbackInfo/stream.
func TestStreamOverviewDeckPostFallbackBuildsSidecar(t *testing.T) {
	tmp := t.TempDir()
	dataRoot, mediaRoot := filepath.Join(tmp, "data"), filepath.Join(tmp, "media")
	ovDir := filepath.Join(tmp, "ov")
	oldDir := streamOverviewDir
	streamOverviewDir = ovDir
	t.Cleanup(func() { streamOverviewDir = oldDir })

	const sha = "7e5595e4d16838776a7143b800e1e6c51ee22046"
	dlDir := filepath.Join(dataRoot, "downloads", "TIDAL")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	audio := filepath.Join(dlDir, sha+".wav")
	writeTestWAV(t, audio, 3)
	fp, err := analyzer.OverviewFileFingerprint(audio)
	if err != nil {
		t.Fatal(err)
	}

	s := New(Config{StateDir: filepath.Join(tmp, "state")}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
	id := s.tidal.addTrack(trackRef{track: providers.Track{ID: "srv1:/Sets/Track.wav", Provider: webdavScope, Title: "Track"}})
	uri := fmt.Sprintf("streaming://TIDAL/Track/%d", id)

	stm := filepath.Join(dataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2/stm.db")
	writeStreamLib(t, stm, sha, uri, 250, 2000)
	execLib(t, stm, `UPDATE Track SET path = ? WHERE uri = ?`, "../../../../downloads/TIDAL/"+sha+".wav", uri)

	body := fmt.Sprintf(`[{"deck":1,"net":%q,"playing":true,"at":%d}]`, uri, time.Now().UnixMilli())
	req := httptest.NewRequest(http.MethodPost, "/v1/enginex/decks", strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	s.decksPost(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("decksPost status %d: %s", rec.Code, rec.Body.String())
	}

	sidecar := filepath.Join(ovDir, fp+".ov")
	waitForFile(t, sidecar, time.Minute) // a bound on polling, not a duration the product promises
	b, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := analyzer.ParseOverviewSidecar(b); err != nil {
		t.Fatalf("invalid sidecar from decksPost fallback: %v", err)
	}
}

// Regression: when Engine becomes busy while Track 1 is decoding and Track 2 is already
// pending, Track 1 must be re-queued (not discarded) and both sidecars must be built.
func TestStreamOverviewRequeuesPausedJobWithPending(t *testing.T) {
	tmp := t.TempDir()
	ovDir := filepath.Join(tmp, "ov")

	var busy atomic.Bool
	fakeEngineAnalysers(t, 0, 0, time.Millisecond, &busy)
	logs := captureStreamOverviewLogs(t)

	wav1 := filepath.Join(tmp, "long1.wav")
	wav2 := filepath.Join(tmp, "short2.wav")
	writeTestWAV(t, wav1, 90)
	writeTestWAV(t, wav2, 2)
	fp1, err := analyzer.OverviewFileFingerprint(wav1)
	if err != nil {
		t.Fatal(err)
	}
	fp2, err := analyzer.OverviewFileFingerprint(wav2)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	q := newStreamOverviewQueue(resourceguard.New(resourceguard.Config{Disabled: true}), ovDir, &wg)
	q.enqueue(streamOverviewJob{id: 1, provider: "webdav", path: wav1})
	q.enqueue(streamOverviewJob{id: 2, provider: "webdav", path: wav2})
	time.Sleep(25 * time.Millisecond)
	busy.Store(true)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(logs.String(), "result=paused") {
		time.Sleep(10 * time.Millisecond)
	}
	busy.Store(false)

	waitForFile(t, filepath.Join(ovDir, fp1+".ov"), 10*time.Second)
	waitForFile(t, filepath.Join(ovDir, fp2+".ov"), 10*time.Second)
	q.close()
	wg.Wait()
	if !strings.Contains(logs.String(), "result=paused") {
		t.Fatalf("expected Track 1 to pause during decode; logs:\n%s", logs.String())
	}
}

// Task 2 Go side: after Stage 1 writes <fp>.ov, stream-sync reads Engine's analyzed
// streamed row read-only (including extensionless drive m.db paths), stages a valid
// EXPF v1 replay payload preserving Engine's BPM and beatData with our peak overview,
// writes <fp>.replay.arm, and notifies Engine's AnalysisQueue unixgram socket.
func TestStreamOverviewLiveReplayStagesEXPFAndNotifiesSocket(t *testing.T) {
	tmp := t.TempDir()
	dataRoot, mediaRoot := filepath.Join(tmp, "data"), filepath.Join(tmp, "media")
	ovDir := filepath.Join(tmp, "ov")
	settingsFile := filepath.Join(tmp, "settings.conf")
	sockPath := shortSockPath(t, "regrid.sock")

	oldDir, oldSettings, oldTries, oldWait := streamOverviewDir, streamOverviewSettingsPath, streamOverviewReplayTries, streamOverviewReplayWait
	streamOverviewDir = ovDir
	streamOverviewSettingsPath = settingsFile
	streamOverviewReplayTries = 1
	streamOverviewReplayWait = time.Millisecond
	t.Cleanup(func() {
		streamOverviewDir = oldDir
		streamOverviewSettingsPath = oldSettings
		streamOverviewReplayTries = oldTries
		streamOverviewReplayWait = oldWait
	})

	const sha = "7e5595e4d16838776a7143b800e1e6c51ee22046"
	const uri = "streaming://TIDAL/Track/9"
	dlDir := filepath.Join(dataRoot, "downloads", "TIDAL")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	audio := filepath.Join(dlDir, sha+".wav")
	writeTestWAV(t, audio, 4)
	fp, err := analyzer.OverviewFileFingerprint(audio)
	if err != nil {
		t.Fatal(err)
	}

	stick := filepath.Join(mediaRoot, "USB1", "Engine Library", "Database2", "m.db")
	writeStreamLib(t, stick, sha, uri, 250, 2000)
	// Populate a real multi-beat grid (matching Engine's analyzed PerformanceData) and
	// confirm stream-sync handles extensionless drive m.db paths and never mutates m.db.
	realPerf, err := enginedb.EncodePerformance(rekordbox.Track{Duration: 4, SampleRate: 44100}, &rekordbox.Analysis{
		Beats: []rekordbox.Beat{
			{TimeMS: 250, BPM: 126.5, Number: 1},
			{TimeMS: 724, BPM: 126.5, Number: 2},
			{TimeMS: 1199, BPM: 126.5, Number: 3},
			{TimeMS: 1673, BPM: 126.5, Number: 4},
		},
		Waveforms: []rekordbox.Waveform{{Tag: "PWV7", EntryBytes: 3, Data: []byte{20, 15, 10}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	execLib(t, stick, `UPDATE PerformanceData SET trackData=?, overviewWaveFormData=?, beatData=? WHERE trackId=1`,
		realPerf.TrackData, realPerf.Overview, realPerf.Beats)
	execLib(t, stick, `UPDATE Track SET path = ?, bpmAnalyzed = 126.5 WHERE uri = ?`, "../../../data/downloads/TIDAL/"+sha, uri)
	dbBefore, err := os.ReadFile(stick)
	if err != nil {
		t.Fatal(err)
	}

	// Bind mock Engine AnalysisQueue unixgram socket.
	pc, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sockPath, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	ov, err := analyzer.ComputeOverviewPeaks(context.Background(), audio, nil)
	if err != nil {
		t.Fatal(err)
	}

	s := New(Config{StateDir: filepath.Join(tmp, "state")}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
	s.shadow.regridSockPath = sockPath

	job := streamOverviewJob{id: 9, provider: "webdav", path: audio, uri: uri, step: "manifest"}
	if got := s.triggerStreamOverviewReplay(context.Background(), job, fp, ov); got != "sent" {
		t.Fatalf("triggerStreamOverviewReplay = %q, want sent", got)
	}

	// Verify datagram payload.
	buf := make([]byte, 512)
	_ = pc.SetReadDeadline(time.Now().Add(time.Second))
	n, err := pc.Read(buf)
	if err != nil {
		t.Fatalf("expected datagram on regrid socket: %v", err)
	}
	wantDgram := fmt.Sprintf("1\t%s", audio)
	if string(buf[:n]) != wantDgram {
		t.Fatalf("datagram = %q, want %q", string(buf[:n]), wantDgram)
	}

	// Verify staged EXPF v1 replay file and arm marker.
	replayBytes, err := os.ReadFile(filepath.Join(ovDir, fp+".replay"))
	if err != nil {
		t.Fatalf("missing .replay file: %v", err)
	}
	if !validPerf(replayBytes) {
		t.Fatal("staged .replay is not valid EXPF v1")
	}
	bpm, _, rawOv := parseEXPFOverviewAndBPM(t, replayBytes)
	if bpm != 126.5 {
		t.Fatalf("staged EXPF bpm = %v, want 126.5", bpm)
	}
	if !bytes.Equal(rawOv, ov.Raw[:]) {
		t.Fatal("staged EXPF overview does not match computed peak overview")
	}
	if _, err := os.Stat(filepath.Join(ovDir, fp+".replay.arm")); err != nil {
		t.Fatalf("missing .replay.arm marker: %v", err)
	}

	// Verify m.db was strictly read-only (zero bytes changed).
	dbAfter, err := os.ReadFile(stick)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(dbBefore, dbAfter) {
		t.Fatal("triggerStreamOverviewReplay mutated Engine m.db")
	}

	// RGB waveform mode must skip replay cleanly.
	if err := os.WriteFile(settingsFile, []byte("waveform=rgb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := s.triggerStreamOverviewReplay(context.Background(), job, fp, ov); got != "skip(rgb)" {
		t.Fatalf("RGB mode replay = %q, want skip(rgb)", got)
	}
	_ = os.Remove(settingsFile)

	// Already-upgraded row must report current without re-sending.
	execLib(t, stick, `UPDATE PerformanceData SET overviewWaveFormData = ? WHERE trackId = 1`, ov.Compressed)
	if got := s.triggerStreamOverviewReplay(context.Background(), job, fp, ov); got != "current" {
		t.Fatalf("current row replay = %q, want current", got)
	}
}

// Review 2026-11-29: an analyser that Engine starts after the decode began is seen within a look, and the decode
// pauses.
func TestStreamOverviewSeesALateAnalyser(t *testing.T) {
	tmp := t.TempDir()
	var busy atomic.Bool
	fakeEngineAnalysers(t, 0, 0, time.Millisecond, &busy)
	var looks atomic.Int32
	engineAnalysers = func() []int {
		if looks.Add(1) <= 2 { // the wait's look and the watcher's first: no analyser yet
			return nil
		}
		return []int{1}
	}
	busy.Store(true)
	wav := filepath.Join(tmp, "long.wav")
	writeTestWAV(t, wav, 120)
	q := newStreamOverviewQueue(resourceguard.New(resourceguard.Config{Disabled: true}), filepath.Join(tmp, "ov"), &sync.WaitGroup{})
	if again := q.runOne(context.Background(), streamOverviewJob{id: 1, provider: "webdav", path: wav}); !again {
		t.Fatal("an analyser that started during the decode was not seen; want the decode paused")
	}
}

// Review 2026-11-29: through the queue, a paused job runs again by itself once Engine is idle and writes its sidecar.
func TestStreamOverviewQueueRetriesAPausedJob(t *testing.T) {
	tmp := t.TempDir()
	var busy atomic.Bool
	busy.Store(true)
	fakeEngineAnalysers(t, 0, 0, time.Millisecond, &busy)
	wav := filepath.Join(tmp, "long.wav")
	writeTestWAV(t, wav, 60)
	fp, err := analyzer.OverviewFileFingerprint(wav)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	q := newStreamOverviewQueue(resourceguard.New(resourceguard.Config{Disabled: true}), filepath.Join(tmp, "ov"), &wg)
	q.enqueue(streamOverviewJob{id: 1, provider: "webdav", path: wav})
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(tmp, "ov", fp+".ov")); !os.IsNotExist(err) {
		t.Fatalf("a sidecar while Engine was analysing: %v", err)
	}
	busy.Store(false)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(tmp, "ov", fp+".ov")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	q.close()
	wg.Wait()
	if _, err := os.Stat(filepath.Join(tmp, "ov", fp+".ov")); err != nil {
		t.Fatalf("the paused job never ran again after Engine went idle: %v", err)
	}
}
