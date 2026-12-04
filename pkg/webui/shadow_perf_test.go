package webui

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/prolink"
	"github.com/Cd1s/EngineX-OS/pkg/providers"
	"github.com/Cd1s/EngineX-OS/pkg/rekordbox"
)

func TestShadowScratchBumpsPollAndStopsForwardCarry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	old := peerDeck{
		deckState: deckState{Deck: 1, Key: "k1", Playing: true, Scratch: true, PositionMS: 10000, Pitch: 0},
		anchorPos: 10000,
		anchorAt:  now,
	}
	// A 1 ms hold while scratching at +100 ms later must NOT be treated as a +100 ms forward line:
	// old.anchorPos is 10000, d.PositionMS is 10000 (within 5 ms), whereas 100 ms later +1x would expect 10100.
	if !samePeerPicture(old, deckState{Deck: 1, Key: "k1", Playing: true, Scratch: true, PositionMS: 10002}, now.Add(100*time.Millisecond)) {
		t.Fatal("stationary platter while scratching must stay on anchor")
	}
	// Moving >= 6 ms while scratching bumps immediately.
	if samePeerPicture(old, deckState{Deck: 1, Key: "k1", Playing: true, Scratch: true, PositionMS: 9990}, now.Add(25*time.Millisecond)) {
		t.Fatal("10 ms backward scratch must wake long poll")
	}
	// Scratch edge always wakes long poll.
	if samePeerPicture(old, deckState{Deck: 1, Key: "k1", Playing: true, Scratch: false, PositionMS: 10000}, now) {
		t.Fatal("scratch edge must wake long poll")
	}

	sh := newShadowState()
	sh.own = []deckState{{Deck: 1, Playing: true, Scratch: true, PositionMS: 10000, At: now.UnixMilli(), BPM: 128}}
	sh.ownAt = now
	own := sh.ownForPeer(now.Add(100 * time.Millisecond))
	if len(own) != 1 || own[0].PositionMS != 10000 {
		t.Fatalf("ownForPeer extrapolated while scratching: %+v", own)
	}

	sh.takePeer("192.0.2.10", []deckState{{Deck: 1, Key: "k1", Playing: true, Scratch: true, PositionMS: 10000, Seq: 1, Sent: now.UnixMilli()}}, now)
	sh.takePeer("192.0.2.10", []deckState{{Deck: 1, Key: "k1", Playing: true, Scratch: true, PositionMS: 9980, Seq: 2, Sent: now.UnixMilli()}}, now.Add(50*time.Millisecond))
	if got := sh.peerDecks[1].PositionMS; got != 9980 {
		t.Fatalf("takePeer added late forward carry while scratching: got %v, want 9980", got)
	}

	// CDJ backward scratch on absolute position packets bumps version and sets Scratch.
	v0 := sh.ver
	sh.observeAt(prolink.Device{Number: 1, PacketType: 0x0b, PrecisePosition: true, PlayPositionMS: 20000, Pitch: 0}, now)
	sh.observeAt(prolink.Device{Number: 1, PacketType: 0x0b, PrecisePosition: true, PlayPositionMS: 19980, Pitch: 0}, now.Add(30*time.Millisecond))
	if sh.ver == v0 || !sh.cdj[1].scratch {
		t.Fatalf("CDJ backward scratch did not bump or mark scratch: ver %d->%d scratch=%v", v0, sh.ver, sh.cdj[1].scratch)
	}
}

func TestShadowLegacyReusesTrackPathAcrossReloads(t *testing.T) {
	var mu sync.Mutex
	audioCalls := map[string]int{}
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("key")
		if r.URL.Path == "/peer/decks/1/perf" {
			w.Write(validTestEXPF(128))
			return
		}
		if r.URL.Path == "/peer/decks/1/audio" {
			mu.Lock()
			audioCalls[key]++
			mu.Unlock()
			w.Write([]byte("AUDIO-TRACK-X"))
			return
		}
		http.NotFound(w, r)
	}))
	defer peer.Close()

	dir := t.TempDir()
	s := New(Config{UIDir: filepath.Join(dir, "ui"), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = t.TempDir(), t.TempDir()
	u, _ := url.Parse(peer.URL)
	s.shadow.peerPort, _ = strconv.Atoi(u.Port())

	load := func(key string) deckState {
		t.Helper()
		s.shadow.mu.Lock()
		s.shadow.peerDecks[1] = peerDeck{
			deckState: deckState{Deck: 1, Key: key, Ext: ".flac", Name: "track.flac", Title: "Track", DurationMS: 1000},
			ip:        "127.0.0.1",
			at:        time.Now(),
		}
		s.shadow.mu.Unlock()
		return until(t, func() deckState {
			out := s.shadowComposeLegacy("24", time.Now())
			if len(out) != 1 {
				t.Fatalf("compose: %+v", out)
			}
			return out[0]
		}, "load "+key, func(d deckState) bool { return d.Path != "" })
	}

	k1 := "665fb348dd6a106e-18e78ca266f65244"
	k2 := "665fb348dd6a106e-18e78cb900000001"
	d1 := load(k1)
	d2 := load(k2)
	if d1.ID != k1 || d2.ID != k2 {
		t.Fatalf("session IDs must distinguish reloads: %q vs %q", d1.ID, d2.ID)
	}
	if d1.Path != d2.Path {
		t.Fatalf("reloaded track got a new path %q instead of reusing %q", d2.Path, d1.Path)
	}
	mu.Lock()
	totalFetches := audioCalls[k1] + audioCalls[k2]
	mu.Unlock()
	if totalFetches != 1 {
		t.Fatalf("expected 1 audio download across reloads, got %d (%v)", totalFetches, audioCalls)
	}

	// Even after 2-minute cleanup removes the cached audio file, the next reload uses
	// the exact same shadow-v3 path so Engine hits its existing m.db entry.
	s.shadow.mu.Lock()
	s.shadow.used["peer:665fb348dd6a106e"] = time.Now().Add(-3 * time.Minute)
	s.shadowCleanCopies("")
	s.shadow.mu.Unlock()
	k3 := "665fb348dd6a106e-18e78cc000000002"
	d3 := load(k3)
	if d3.Path != d1.Path {
		t.Fatalf("post-cleanup reload changed path from %q to %q", d1.Path, d3.Path)
	}
}

func TestShadowInMusicTempFilesPreservesKeyAndPerf(t *testing.T) {
	dataRoot := t.TempDir()
	mediaRoot := t.TempDir()
	lib := filepath.Join(dataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library")
	if err := os.MkdirAll(filepath.Join(lib, "Database2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dataRoot, "Music"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dataRoot, "inMusicTempFiles"), 0o755); err != nil {
		t.Fatal(err)
	}
	orig := filepath.Join(dataRoot, "Music/song.wav")
	if err := os.WriteFile(orig, []byte("WAVDATA"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create m.db in lib with analyzed Track + PerformanceData for ../../../../Music/song.wav.
	tmpDBFile, _, tmpDB := testlibrary.Create(t)
	p, err := enginedb.EncodePerformance(rekordbox.Track{Duration: 4, SampleRate: 44100}, &rekordbox.Analysis{
		Beats:     []rekordbox.Beat{{TimeMS: 250, BPM: 128, Number: 1}},
		Waveforms: []rekordbox.Waveform{{Tag: "PWV7", EntryBytes: 3, Data: []byte{100, 50, 25}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tmpDB.Exec(`INSERT INTO Track(path,filename,bpmAnalyzed,isAnalyzed) VALUES('../../../../Music/song.wav','song.wav',128,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tmpDB.Exec(`UPDATE PerformanceData SET trackData=?,overviewWaveFormData=?,beatData=?,quickCues=?,loops=?`, p.TrackData, p.Overview, p.Beats, p.QuickCues, p.Loops); err != nil {
		t.Fatal(err)
	}
	mdbBytes, err := os.ReadFile(tmpDBFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lib, "Database2", "m.db"), mdbBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	temp1 := filepath.Join(dataRoot, "inMusicTempFiles/1111-aaaa_song.wav")
	temp2 := filepath.Join(dataRoot, "inMusicTempFiles/2222-bbbb_song.wav")
	if err := os.WriteFile(temp1, []byte("WAVDATA"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if err := os.WriteFile(temp2, []byte("WAVDATA"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot

	post := func(netPath string) deckState {
		body, _ := json.Marshal([]deckState{{Deck: 1, Net: netPath, Playing: false}})
		req := httptest.NewRequest("POST", "/v1/enginex/decks", bytes.NewReader(body))
		w := httptest.NewRecorder()
		s.decksPost(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("decksPost %d", w.Code)
		}
		s.shadow.mu.Lock()
		defer s.shadow.mu.Unlock()
		return s.shadow.own[0]
	}

	d1 := post("net://u/(Unknown)/inMusicTempFiles/1111-aaaa_song.wav")
	d2 := post("net://u/(Unknown)/inMusicTempFiles/2222-bbbb_song.wav")
	if d1.baseKey == "" || d1.baseKey != d2.baseKey {
		t.Fatalf("inMusicTempFiles changed baseKey across loads: %q vs %q", d1.baseKey, d2.baseKey)
	}
	req := httptest.NewRequest("GET", "/peer/decks/1/perf?key="+url.QueryEscape(d2.Key), nil)
	req.SetPathValue("n", "1")
	w := httptest.NewRecorder()
	s.peerPerfGet(w, req)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), "EXPF") {
		t.Fatalf("peerPerfGet failed for inMusicTempFiles copy: %d %q", w.Code, w.Body.String())
	}
}

func TestShadowDisplayReusesWaveformAcrossReloads(t *testing.T) {
	_, root, db := testlibrary.Create(t)
	path := filepath.Join(root, "Contents/song.wav")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	const rate = 8000
	const samples = 2 * rate
	var wav bytes.Buffer
	wav.WriteString("RIFF")
	binary.Write(&wav, binary.LittleEndian, uint32(36+samples*2))
	wav.WriteString("WAVEfmt ")
	for _, v := range []any{uint32(16), uint16(1), uint16(1), uint32(rate), uint32(rate * 2), uint16(2), uint16(16)} {
		binary.Write(&wav, binary.LittleEndian, v)
	}
	wav.WriteString("data")
	binary.Write(&wav, binary.LittleEndian, uint32(samples*2))
	for i := 0; i < samples; i++ {
		binary.Write(&wav, binary.LittleEndian, int16(16000*math.Sin(2*math.Pi*100*float64(i)/rate)))
	}
	if err := os.WriteFile(path, wav.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := enginedb.EncodePerformance(rekordbox.Track{Duration: 2, SampleRate: rate}, &rekordbox.Analysis{
		Beats:     []rekordbox.Beat{{TimeMS: 250, BPM: 120, Number: 1}},
		Waveforms: []rekordbox.Waveform{{Tag: "PWV7", EntryBytes: 3, Data: []byte{100, 50, 25}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO Track(path,filename,bpmAnalyzed,isAnalyzed) VALUES('../Contents/song.wav','song.wav',120,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE PerformanceData SET trackData=?,overviewWaveFormData=?,beatData=?,quickCues=?,loops=?`, p.TrackData, p.Overview, p.Beats, p.QuickCues, p.Loops); err != nil {
		t.Fatal(err)
	}

	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.mediaRoot = filepath.Dir(root)
	k1 := "665fb348dd6a106e-18e78ca266f65244"
	k2 := "665fb348dd6a106e-18e78cb900000001"
	s.shadow.own = []deckState{{Deck: 1, Key: k1, Path: path}}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		a, err := s.sourceDisplayAsset(context.Background(), path, k1, true)
		if err != nil {
			t.Fatal(err)
		}
		if !a.DetailPending {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("initial source envelope never completed")
		}
	}

	// Reload on another session key (k2) and empty own-deck worker guard: must hit cache immediately without re-decoding.
	s.shadow.own = []deckState{{Deck: 1, Key: k2, Path: path}}
	a2, err := s.sourceDisplayAsset(context.Background(), path, k2, true)
	if err != nil || a2.DetailPending || !a2.Detail || a2.Key != k2 || a2.Waveform == nil {
		t.Fatalf("reload did not reuse cached waveform: err=%v a=%+v", err, a2)
	}

	// A new load refreshes receiver metadata; the source envelope above remains cached.
	p1 := peerDeck{deckState: deckState{Deck: 1, Key: k1, Link: "{peer}"}, ip: "192.0.2.1"}
	p2 := peerDeck{deckState: deckState{Deck: 1, Key: k2, Link: "{peer}"}, ip: "192.0.2.1"}
	if displayPeerID(p1) == displayPeerID(p2) || displayTrackKey(p1) == displayTrackKey(p2) {
		t.Fatalf("display metadata identity did not change on reload: %q vs %q", displayPeerID(p1), displayPeerID(p2))
	}
}

// 11-28 real decks: with its USB stick selected as the library, the source deck's Engine keeps a streamed track's row
// in the stick's m.db, not in stm.db. The copy on the other deck got 404 for the WebDAV and Deezer tracks and showed
// "the source deck has no analysis data yet" instead of the scrolling waveform.
func TestShadowStreamedRowOnSelectedDriveServesPerf(t *testing.T) {
	dataRoot, mediaRoot := t.TempDir(), t.TempDir()
	const sha = "e312428aae8d6889f9193baecb109df1e7f9c451"
	const uri = "streaming://TIDAL/Track/390326841"
	dl := filepath.Join(dataRoot, "downloads", "TIDAL")
	if err := os.MkdirAll(dl, 0o755); err != nil {
		t.Fatal(err)
	}
	audio := filepath.Join(dl, sha+".mp3")
	if err := os.WriteFile(audio, []byte("ID3 audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeLib := func(dst, rowURI string, firstBeatMS, edit int64) {
		writeStreamLib(t, dst, sha, rowURI, firstBeatMS, edit)
	}
	stick := filepath.Join(mediaRoot, "KDATA KF328", "Engine Library", "Database2", "m.db")
	stm := filepath.Join(dataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2/stm.db")
	writeLib(stick, uri, 250, 2000)

	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
	setDeck := func(key, streamURI string) deckState {
		d := deckState{Deck: 2, Key: key, Path: audio, Title: streamRowTitle, streamURI: streamURI, loadedAt: time.Now().Add(-2 * shadowStreamAnalysisWait)}
		s.shadow.mu.Lock()
		s.shadow.own = []deckState{d}
		s.shadow.mu.Unlock()
		return d
	}
	perf := func(key, format string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/peer/decks/2/perf?key="+key+format, nil)
		req.SetPathValue("n", "2")
		w := httptest.NewRecorder()
		s.peerPerfGet(w, req)
		return w
	}
	d := setDeck("into-the-void", uri)
	want, _, _, err := dbPerfPairByCol(context.Background(), stick, "uri", uri)
	if err != nil {
		t.Fatal(err)
	}
	if w := perf("into-the-void", "&format=native"); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), want) {
		t.Fatalf("native analysis: %d (%d bytes), want the stick's row (%d bytes)", w.Code, w.Body.Len(), len(want))
	}
	if w := perf("into-the-void", ""); w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), "EXPF") {
		t.Fatalf("EXPF for a streamed row on the selected drive: %d %q", w.Code, w.Body.String())
	}
	// The 120 ms deck posts reach perfGen: an unchanged library set never runs the lookup and encoding again.
	before := s.shadow.deckEncodeCount.Load()
	for i := 0; i < 5; i++ {
		s.perfGen(context.Background(), d)
	}
	if n := s.shadow.deckEncodeCount.Load() - before; n != 0 {
		t.Fatalf("perfGen re-encoded %d times for an unchanged library set, want 0", n)
	}
	lookups := s.shadow.streamLookups.Load()
	for i := 0; i < 5; i++ {
		s.perfGen(context.Background(), d)
	}
	if n := s.shadow.streamLookups.Load() - lookups; n != 0 {
		t.Fatalf("perfGen ran %d SQLite lookups for an unchanged library set, want 0", n)
	}
	// An older row for the same track left in stm.db (played earlier with a Link source selected) never wins over the
	// stick's: the stm.db file appearing changes the library set, so the copy's next request reads the rows again.
	writeLib(stm, uri, 900, 1000)
	if w := perf("into-the-void", "&format=native"); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), want) {
		t.Fatalf("native analysis with an older stm.db row: %d (%d bytes), want the stick's newer row", w.Code, w.Body.Len())
	}
	// No library holds the uri: still a plain 404.
	setDeck("other", "streaming://TIDAL/Track/1")
	if w := perf("other", ""); w.Code != http.StatusNotFound {
		t.Fatalf("a uri no library holds: %d %q, want 404", w.Code, w.Body.String())
	}
}

// streamRowTitle is the title writeStreamLib gives its row. A source deck serves a streamed row only under the loaded
// track's title (review 2026-11-29), so the source decks in these tests carry it too.
const streamRowTitle = "Kangding Ray - Into The Void"

// writeStreamLib puts one analysed streamed row (download sha, title streamRowTitle, a 127 BPM grid from firstBeatMS,
// edited at edit) into the m.db/stm.db at dst.
func writeStreamLib(t *testing.T, dst, sha, rowURI string, firstBeatMS, edit int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	p, err := enginedb.EncodePerformance(rekordbox.Track{Duration: 4, SampleRate: 44100}, &rekordbox.Analysis{
		// Two beats: one alone encodes no grid, so every row looked alike and failed validPerf.
		Beats:     []rekordbox.Beat{{TimeMS: uint32(firstBeatMS), BPM: 127, Number: 1}, {TimeMS: uint32(firstBeatMS) + 472, BPM: 127, Number: 2}},
		Waveforms: []rekordbox.Waveform{{Tag: "PWV7", EntryBytes: 3, Data: []byte{100, 50, 25}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	dbFile, _, db := testlibrary.Create(t)
	if _, err := db.Exec(`INSERT INTO Track(path,filename,uri,title,bpmAnalyzed,isAnalyzed) VALUES(?,?,?,?,127,1)`,
		"../../../data/downloads/TIDAL/"+sha, sha, rowURI, streamRowTitle); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE PerformanceData SET trackData=?,overviewWaveFormData=?,beatData=?,quickCues=?,loops=?`, p.TrackData, p.Overview, p.Beats, p.QuickCues, p.Loops); err != nil {
		t.Fatal(err)
	}
	// Last: the schema's PerformanceData trigger stamps Track.lastEditTime with the current time.
	if _, err := db.Exec(`UPDATE Track SET lastEditTime=?`, edit); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Real decks, 2026-11-28: a WebDAV track loaded, replaced and loaded again plays Engine's in-memory analysis while
// Engine has deleted its row, so the source answered 404 and the copy showed "stopped waiting" forever.
func TestShadowStreamedReloadAfterRowDroppedServesPerf(t *testing.T) {
	dataRoot, mediaRoot := t.TempDir(), t.TempDir()
	const sha = "e1aae83a9366a92719431b6b0e9f775b0352c7d1"
	const uri = "streaming://TIDAL/Track/427401370"
	audio := filepath.Join(dataRoot, "downloads", "TIDAL", sha+".mp3")
	if err := os.MkdirAll(filepath.Dir(audio), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(audio, []byte("ID3 audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	stm := filepath.Join(dataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2/stm.db")
	writeStreamLib(t, stm, sha, uri, 250, 2000)
	// Engine's own library is always there; the streamed row is not in it.
	emptyLib, _, _ := testlibrary.Create(t)
	if b, err := os.ReadFile(emptyLib); err != nil {
		t.Fatal(err)
	} else if err := os.WriteFile(filepath.Join(filepath.Dir(stm), "m.db"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
	load := func(key, streamURI string, ago time.Duration) {
		s.shadow.mu.Lock()
		s.shadow.own = []deckState{{Deck: 1, Key: key, Path: audio, Title: streamRowTitle, streamURI: streamURI, loadedAt: time.Now().Add(-ago)}}
		s.shadow.mu.Unlock()
	}
	perf := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/peer/decks/1/perf?key="+key+"&format=native", nil)
		req.SetPathValue("n", "1")
		w := httptest.NewRecorder()
		s.peerPerfGet(w, req)
		return w
	}
	want, _, _, err := dbPerfPairByCol(context.Background(), stm, "uri", uri)
	if err != nil {
		t.Fatal(err)
	}
	load("first", uri, time.Minute)
	if w := perf("first"); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), want) {
		t.Fatalf("first load: %d (%d bytes), want the stm.db row", w.Code, w.Body.Len())
	}
	// The track left the deck: Engine deleted its row. A later reload of the same download plays without one.
	if err := os.Remove(stm); err != nil {
		t.Fatal(err)
	}
	load("reload", uri, 2*shadowStreamAnalysisWait)
	if w := perf("reload"); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), want) {
		t.Fatalf("reload after Engine dropped the row: %d %q, want the analysis read at the first load", w.Code, w.Body.String())
	}
	// Another file under the same id (a WebDAV file replaced on the server) never gets the old analysis.
	if err := os.WriteFile(audio, []byte("ID3 another, longer audio file"), 0o600); err != nil {
		t.Fatal(err)
	}
	load("replaced", uri, 2*shadowStreamAnalysisWait)
	if w := perf("replaced"); w.Code != http.StatusNotFound {
		t.Fatalf("a different download under the same id: %d %q, want 404", w.Code, w.Body.String())
	}
	if err := os.WriteFile(audio, []byte("ID3 AUDIO"), 0o600); err != nil { // the first file's size, other bytes
		t.Fatal(err)
	}
	load("same-size", uri, 2*shadowStreamAnalysisWait)
	if w := perf("same-size"); w.Code != http.StatusNotFound {
		t.Fatalf("another download of the same size under the same id: %d %q, want 404", w.Code, w.Body.String())
	}
	// A streamed track a minute into its analysis is still analysing (503), not missing (404): the copy keeps waiting.
	load("analysing", "streaming://TIDAL/Track/427401371", time.Minute)
	if w := perf("analysing"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("a streamed track one minute after its load: %d %q, want 503", w.Code, w.Body.String())
	}
}

// execLib runs one statement on the test library file at dst.
func execLib(t *testing.T, dst, stmt string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", dst)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(stmt, args...); err != nil {
		t.Fatal(err)
	}
}

// Real decks, 2026-11-28: Engine stored a WebDAV track's grid, overview and BPM on the selected stick but left
// isAnalyzed 0 (no key, no length), so the source answered 404 although the analysis was there.
func TestShadowStreamedRowWithoutAnalysedFlagServesPerf(t *testing.T) {
	dataRoot, mediaRoot := t.TempDir(), t.TempDir()
	const sha = "614fea745ebf7dfe0eea7b34c2193fb6d2317e2c"
	const uri = "streaming://TIDAL/Track/390326838"
	audio := filepath.Join(dataRoot, "downloads", "TIDAL", sha+".mp3")
	if err := os.MkdirAll(filepath.Dir(audio), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(audio, []byte("ID3 audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	stick := filepath.Join(mediaRoot, "KDATA KF328", "Engine Library", "Database2", "m.db")
	writeStreamLib(t, stick, sha, uri, 250, 2000)
	execLib(t, stick, `UPDATE Track SET isAnalyzed = 0, key = -1, length = NULL`)
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
	s.shadow.mu.Lock()
	s.shadow.own = []deckState{{Deck: 2, Key: "anta", Path: audio, Title: streamRowTitle, streamURI: uri, loadedAt: time.Now().Add(-time.Minute)}}
	s.shadow.mu.Unlock()
	req := httptest.NewRequest("GET", "/peer/decks/2/perf?key=anta&format=native", nil)
	req.SetPathValue("n", "2")
	w := httptest.NewRecorder()
	s.peerPerfGet(w, req)
	if w.Code != http.StatusOK || w.Body.Len() == 0 {
		t.Fatalf("a stored streamed analysis with isAnalyzed 0: %d %q, want 200", w.Code, w.Body.String())
	}
}

// Real decks, 2026-11-28: the left player browsed the right player's stick over Link, so its Engine stored its
// streamed rows on that stick; the left's source had none (404) and the right's copy waited forever. The copy reads
// the row from its own library, only for the same ID and title.
func TestShadowCopyReadsSourceStreamedRowFromOwnLibrary(t *testing.T) {
	dataRoot, mediaRoot := t.TempDir(), t.TempDir()
	const uri = "streaming://TIDAL/Track/427401372"
	stick := filepath.Join(mediaRoot, "KDATA KF328", "Engine Library", "Database2", "m.db")
	writeStreamLib(t, stick, "7e5595e4d16838776a7143b800e1e6c51ee22046", uri, 250, 2000)
	execLib(t, stick, `UPDATE Track SET title = ?, path = NULL, isAvailable = 0`, "Azu Tiwaline - Medium Time")
	want, wantEXPF, _, err := dbPerfPairByCol(context.Background(), stick, "uri", uri)
	if err != nil {
		t.Fatal(err)
	}
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not analysed", http.StatusNotFound)
	}))
	defer source.Close()
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
	perfURL := source.URL + "/peer/decks/1/perf?key=k"
	p := peerDeck{deckState: deckState{Deck: 1, Key: "k", Title: "Azu Tiwaline - Medium Time", StreamURI: uri}}
	pair, err := s.peerAnalysisPair(context.Background(), perfURL, p)
	if err != nil || !bytes.Equal(pair.expf, wantEXPF) {
		t.Fatalf("copy of a streamed track the source has no row of: %v (%d EXPF bytes), want this deck's stick row", err, len(pair.expf))
	}
	if shadowIsPlayerBoard() && !bytes.Equal(pair.native, want) {
		t.Fatalf("native analysis: %d bytes, want the stick row's %d", len(pair.native), len(want))
	}
	// Another player's track under the same ID (IDs are per player) is not taken.
	p.Title = "Someone Else - Another Track"
	if _, err := s.peerAnalysisPair(context.Background(), perfURL, p); !errors.Is(err, errAnalysisUnavailable) {
		t.Fatalf("a row under the same ID with another title: %v, want the source's 404", err)
	}
	// A deck the source does not stream: the source's answer stands.
	p.Title, p.StreamURI = "Azu Tiwaline - Medium Time", ""
	if _, err := s.peerAnalysisPair(context.Background(), perfURL, p); !errors.Is(err, errAnalysisUnavailable) {
		t.Fatalf("no stream ID: %v, want the source's 404", err)
	}
}

// Review 2026-11-29: the source tries every stored row newest first and skips one covering under half the track (the
// duration-0 WebDAV bug stored grids of 48 to 112 s).
func TestShadowStreamedRowMustCoverTheTrack(t *testing.T) {
	dataRoot, mediaRoot := t.TempDir(), t.TempDir()
	const sha = "614fea745ebf7dfe0eea7b34c2193fb6d2317e2c"
	const uri = "streaming://TIDAL/Track/390326838"
	audio := filepath.Join(dataRoot, "downloads", "TIDAL", sha+".mp3")
	if err := os.MkdirAll(filepath.Dir(audio), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(audio, []byte("ID3 audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	stick := filepath.Join(mediaRoot, "KDATA KF328", "Engine Library", "Database2", "m.db")
	writeStreamLib(t, stick, sha, uri, 250, 2000) // the fixture analyses 4 s
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
	perf := func(key string, durationMS float64) int {
		s.shadow.mu.Lock()
		s.shadow.own = []deckState{{Deck: 2, Key: key, Path: audio, Title: streamRowTitle, streamURI: uri, DurationMS: durationMS, loadedAt: time.Now().Add(-2 * shadowStreamAnalysisWait)}}
		s.shadow.mu.Unlock()
		req := httptest.NewRequest("GET", "/peer/decks/2/perf?key="+key+"&format=native", nil)
		req.SetPathValue("n", "2")
		w := httptest.NewRecorder()
		s.peerPerfGet(w, req)
		return w.Code
	}
	if code := perf("four-minutes", 240000); code != http.StatusNotFound {
		t.Fatalf("a 4 s analysis of a 4 min track: %d, want 404", code)
	}
	if code := perf("four-seconds", 4000); code != http.StatusOK {
		t.Fatalf("a 4 s analysis of a 4 s track: %d, want 200", code)
	}
}

// Review 2026-11-29: the copy matches the title and reads the very row it matched. A newer row of another player's
// track under the same ID, in another library or as an incomplete row, never hides the source's row; no title, no
// fallback.
func TestShadowCopyStreamedRowNeedsItsTitle(t *testing.T) {
	dataRoot, mediaRoot := t.TempDir(), t.TempDir()
	const uri = "streaming://TIDAL/Track/427401372"
	const title = "Azu Tiwaline - Medium Time"
	stick := filepath.Join(mediaRoot, "KDATA KF328", "Engine Library", "Database2", "m.db")
	writeStreamLib(t, stick, "7e5595e4d16838776a7143b800e1e6c51ee22046", uri, 250, 2000)
	execLib(t, stick, `UPDATE Track SET title = ?`, title)
	want, wantEXPF, _, err := dbPerfPairByCol(context.Background(), stick, "uri", uri)
	if err != nil {
		t.Fatal(err)
	}
	// A newer incomplete row with the same title on the stick, and a newer complete row of another track in stm.db.
	execLib(t, stick, `INSERT INTO Track(path, filename, uri, title, lastEditTime) VALUES('x', 'x', ?, ?, 9000)`, uri, title)
	stm := filepath.Join(dataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2/stm.db")
	writeStreamLib(t, stm, "aaaa", uri, 900, 5000)
	execLib(t, stm, `UPDATE Track SET title = 'Someone Else - Another Track'`)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not analysed", http.StatusNotFound)
	}))
	defer source.Close()
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
	perfURL := source.URL + "/peer/decks/1/perf?key=k"
	p := peerDeck{deckState: deckState{Deck: 1, Key: "k", Title: title, StreamURI: uri}}
	pair, err := s.peerAnalysisPair(context.Background(), perfURL, p)
	if err != nil || !bytes.Equal(pair.expf, wantEXPF) {
		t.Fatalf("the source's row under newer rows of the same ID: %v (%d EXPF bytes), want the stick's complete row", err, len(pair.expf))
	}
	if shadowIsPlayerBoard() && !bytes.Equal(pair.native, want) {
		t.Fatalf("native analysis: %d bytes, want the stick row's %d", len(pair.native), len(want))
	}
	p.Title = ""
	if _, err := s.peerAnalysisPair(context.Background(), perfURL, p); !errors.Is(err, errAnalysisUnavailable) {
		t.Fatalf("a peer deck without a title: %v, want the source's 404", err)
	}
}

// Review 2026-11-29: a grid refresh never takes this deck's own row. A source failing for a moment must not leave the
// advertised grid generation recorded as applied (in-place grid update, ee936389).
func TestShadowGridRefreshIgnoresOwnLibrary(t *testing.T) {
	dataRoot, mediaRoot := t.TempDir(), t.TempDir()
	const uri = "streaming://TIDAL/Track/427401372"
	const title = "Azu Tiwaline - Medium Time"
	stick := filepath.Join(mediaRoot, "KDATA KF328", "Engine Library", "Database2", "m.db")
	writeStreamLib(t, stick, "7e5595e4d16838776a7143b800e1e6c51ee22046", uri, 250, 2000)
	execLib(t, stick, `UPDATE Track SET title = ?`, title)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not analysed", http.StatusNotFound)
	}))
	defer source.Close()
	u, _ := url.Parse(source.URL)
	port, _ := strconv.Atoi(u.Port())
	s := New(Config{UIDir: filepath.Join(t.TempDir(), "ui"), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
	s.shadow.peerPort = port
	s.shadow.regridSockPath = filepath.Join(t.TempDir(), "none.sock")
	localDir := filepath.Join(s.shadowDir(), "peer-g7")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(localDir, "track.mp3")
	if err := os.WriteFile(local, []byte("ID3"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.shadow.mu.Lock()
	s.shadow.files["peer:k7"] = local
	s.shadow.copyTrackIDs = map[string]int64{local: 7}
	s.shadowRefreshPeerGrid("peer:k7", peerDeck{deckState: deckState{Deck: 1, Key: "k7", GridGen: "g7", Title: title, StreamURI: uri}, ip: "127.0.0.1"}, local)
	s.shadow.mu.Unlock()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		s.shadow.mu.Lock()
		busy := s.shadow.copyGridBusy["peer:k7"]
		s.shadow.mu.Unlock()
		if !busy {
			break
		}
	}
	s.shadow.mu.Lock()
	applied := s.shadow.copyGridGens["peer:k7"]
	s.shadow.mu.Unlock()
	for _, side := range []string{".perf", ".analysis", ".perf.regrid"} {
		if _, err := os.Stat(local + side); !os.IsNotExist(err) {
			t.Fatalf("grid refresh with the source failing wrote %s from this deck's own row: %v", side, err)
		}
	}
	if applied == "g7" {
		t.Fatal("grid refresh with the source failing recorded the source's grid as applied")
	}
}

// Review 2026-11-29: a streamed copy that stopped waiting tries again once one of its own libraries changes (the
// source's Engine stores the row on this deck's stick), and not otherwise.
func TestShadowStreamedCopyRetriesWhenItsLibraryChanges(t *testing.T) {
	dataRoot, mediaRoot := t.TempDir(), t.TempDir()
	const uri = "streaming://TIDAL/Track/427401372"
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
	old := shadowStreamLibsEvery
	shadowStreamLibsEvery = 0
	defer func() { shadowStreamLibsEvery = old }()
	var calls atomic.Int32
	fetch := func(context.Context, *shadowCopy) (string, error) {
		calls.Add(1)
		return "", errAnalysisUnavailable
	}
	run := func() {
		s.shadow.mu.Lock()
		s.shadowFetchFor("peer:k9", "k9", "", uri, fetch)
		s.shadow.mu.Unlock()
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			s.shadow.mu.Lock()
			busy := s.shadow.busy["peer:k9"]
			s.shadow.mu.Unlock()
			if !busy {
				return
			}
		}
	}
	run()
	run() // stopped waiting, nothing changed: no new attempt
	if n := calls.Load(); n != 1 {
		t.Fatalf("attempts before any library changed: %d, want 1", n)
	}
	stick := filepath.Join(mediaRoot, "KDATA KF328", "Engine Library", "Database2", "m.db")
	writeStreamLib(t, stick, "7e5595e4d16838776a7143b800e1e6c51ee22046", uri, 250, 2000)
	run()
	if n := calls.Load(); n != 2 {
		t.Fatalf("attempts after the stick's library appeared: %d, want 2", n)
	}
}

// Review 2026-11-29 (merge blocker): the source serves a streamed row only for the loaded track. The other player
// browsed this deck's stick over Link and stored its own track there under the same ID (IDs are per player). With no
// row of the loaded track, that row won by ID alone and the copy replayed another track's grid. The loaded track's
// title is the one this player's gateway gave Engine for the ID, or the one the deck posted.
func TestShadowSourceStreamedRowMustBeTheLoadedTrack(t *testing.T) {
	for _, known := range []string{"the deck's post", "the gateway"} {
		t.Run("title from "+known, func(t *testing.T) {
			dataRoot, mediaRoot := t.TempDir(), t.TempDir()
			const sha = "e312428aae8d6889f9193baecb109df1e7f9c451"
			audio := filepath.Join(dataRoot, "downloads", "TIDAL", sha+".mp3")
			if err := os.MkdirAll(filepath.Dir(audio), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(audio, []byte("ID3 audio"), 0o600); err != nil {
				t.Fatal(err)
			}
			s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
			defer s.Close()
			s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
			uri, posted := "streaming://TIDAL/Track/390326841", streamRowTitle
			if known == "the gateway" {
				gid := s.tidal.addTrack(trackRef{track: providers.Track{ID: "dav-1", Provider: "TIDAL", Title: streamRowTitle}, file: audio, drive: filepath.Dir(audio)})
				uri, posted = "streaming://TIDAL/Track/"+strconv.FormatInt(gid, 10), "" // Engine has not filled SongName yet
			}
			stick := filepath.Join(mediaRoot, "KDATA KF328", "Engine Library", "Database2", "m.db")
			writeStreamLib(t, stick, "7e5595e4d16838776a7143b800e1e6c51ee22046", uri, 900, 5000)
			execLib(t, stick, `UPDATE Track SET title = 'Someone Else - Another Track', path = NULL, isAvailable = 0`)
			other, _, _, err := dbPerfPairByCol(context.Background(), stick, "uri", uri)
			if err != nil {
				t.Fatal(err)
			}
			perf := func(key, title, streamURI string) *httptest.ResponseRecorder {
				s.shadow.mu.Lock()
				s.shadow.own = []deckState{{Deck: 2, Key: key, Path: audio, Title: title, streamURI: streamURI, loadedAt: time.Now().Add(-2 * shadowStreamAnalysisWait)}}
				s.shadow.mu.Unlock()
				req := httptest.NewRequest("GET", "/peer/decks/2/perf?key="+key+"&format=native", nil)
				req.SetPathValue("n", "2")
				w := httptest.NewRecorder()
				s.peerPerfGet(w, req)
				return w
			}
			if w := perf("mine", posted, uri); w.Code != http.StatusNotFound {
				t.Fatalf("only another track's row under the loaded track's ID: %d (the other track's analysis: %v), want 404", w.Code, bytes.Equal(w.Body.Bytes(), other))
			}
			// The loaded track's own row lands, edited before the other track's: it is the one served.
			stm := filepath.Join(dataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2/stm.db")
			writeStreamLib(t, stm, sha, uri, 250, 2000)
			want, _, _, err := dbPerfPairByCol(context.Background(), stm, "uri", uri)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(want, other) {
				t.Fatal("fixture: the two rows encode alike")
			}
			s.shadow.streamLookupMu.Lock()
			s.shadow.streamLookup = nil // as a second later: the libraries are listed again
			s.shadow.streamLookupMu.Unlock()
			if w := perf("mine-analysed", posted, uri); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), want) {
				t.Fatalf("the loaded track's row beside a newer row of another track: %d (the other track's analysis: %v), want the loaded track's", w.Code, bytes.Equal(w.Body.Bytes(), other))
			}
		})
	}
}

// Review 2026-11-29: a streamed deck whose title nobody knows (no post yet, and an ID that is not the gateway's) gets no
// row by ID: nothing tells its row from another track's.
func TestShadowSourceStreamedRowNeedsATitle(t *testing.T) {
	dataRoot, mediaRoot := t.TempDir(), t.TempDir()
	const sha = "e312428aae8d6889f9193baecb109df1e7f9c451"
	const uri = "streaming://TIDAL/Track/390326841"
	audio := filepath.Join(dataRoot, "downloads", "TIDAL", sha+".mp3")
	if err := os.MkdirAll(filepath.Dir(audio), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(audio, []byte("ID3 audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	stick := filepath.Join(mediaRoot, "KDATA KF328", "Engine Library", "Database2", "m.db")
	writeStreamLib(t, stick, sha, uri, 250, 2000)
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
	perf := func(key, title string, ago time.Duration) int {
		s.shadow.mu.Lock()
		s.shadow.own = []deckState{{Deck: 2, Key: key, Path: audio, Title: title, streamURI: uri, loadedAt: time.Now().Add(-ago)}}
		s.shadow.mu.Unlock()
		req := httptest.NewRequest("GET", "/peer/decks/2/perf?key="+key+"&format=native", nil)
		req.SetPathValue("n", "2")
		w := httptest.NewRecorder()
		s.peerPerfGet(w, req)
		return w.Code
	}
	// Just loaded: the copy is told to ask again, and is served once the deck has posted its title.
	if code := perf("untitled", "", time.Second); code != http.StatusServiceUnavailable {
		t.Fatalf("a streamed deck without a title, just loaded: %d, want 503", code)
	}
	if code := perf("untitled", streamRowTitle, 3*time.Second); code != http.StatusOK {
		t.Fatalf("the same deck once it has its title: %d, want 200", code)
	}
}

// Review 2026-11-29 (merge blocker): the row lands on this deck's stick during the copy's last backoff. The call that
// found the wait over recorded the libraries as they were by then, without looking for the row, so nothing changed
// afterwards and the copy stayed on "stopped waiting" for good.
func TestShadowStreamedCopyWakesForARowLandedInItsLastBackoff(t *testing.T) {
	dataRoot, mediaRoot := t.TempDir(), t.TempDir()
	const uri = "streaming://TIDAL/Track/427401372"
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
	old := shadowStreamLibsEvery
	shadowStreamLibsEvery = 0
	defer func() { shadowStreamLibsEvery = old }()
	var calls atomic.Int32
	fetch := func(context.Context, *shadowCopy) (string, error) {
		calls.Add(1)
		return "", errPerfPending
	}
	run := func() {
		s.shadow.mu.Lock()
		s.shadowFetchFor("peer:k10", "k10", "", uri, fetch)
		s.shadow.mu.Unlock()
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			s.shadow.mu.Lock()
			busy := s.shadow.busy["peer:k10"]
			s.shadow.mu.Unlock()
			if !busy {
				return
			}
		}
	}
	run() // the source is still analysing: the copy backs off
	if n := calls.Load(); n != 1 {
		t.Fatalf("attempts while the source analyses: %d, want 1", n)
	}
	// During that backoff the source's Engine stores the row on this deck's stick, and the wait runs out.
	stick := filepath.Join(mediaRoot, "KDATA KF328", "Engine Library", "Database2", "m.db")
	writeStreamLib(t, stick, "7e5595e4d16838776a7143b800e1e6c51ee22046", uri, 250, 2000)
	s.shadow.mu.Lock()
	c := s.shadow.copies["peer:k10"]
	c.pendingSince = time.Now().Add(-2 * shadowStreamPendingTimeout)
	c.retry = time.Time{}
	s.shadow.mu.Unlock()
	run() // finds the wait over and stops waiting, without an attempt
	s.shadow.mu.Lock()
	terminal := c.terminal
	s.shadow.mu.Unlock()
	if n := calls.Load(); !terminal || n != 1 {
		t.Fatalf("the call that finds the wait over: stopped %v after %d attempts, want stopped after 1", terminal, n)
	}
	run() // the next compose: the stick's library is new since the last attempt
	if n := calls.Load(); n != 2 {
		t.Fatalf("attempts after a row landed during the last backoff: %d, want 2 (the copy must look for the row)", n)
	}
}
