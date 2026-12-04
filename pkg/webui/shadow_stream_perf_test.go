package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/providers"
	"github.com/Cd1s/EngineX-OS/pkg/rekordbox"
)

func writeStreamLibWithTrack(t *testing.T, dst, relPath, rowURI, title, artist string, bpm float64, analyzed int, firstBeatMS, edit int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	p, err := enginedb.EncodePerformance(rekordbox.Track{Duration: 396, SampleRate: 44100}, &rekordbox.Analysis{
		Beats: []rekordbox.Beat{
			{TimeMS: uint32(firstBeatMS), BPM: bpm, Number: 1},
			{TimeMS: uint32(firstBeatMS) + 472, BPM: bpm, Number: 2},
		},
		Waveforms: []rekordbox.Waveform{{Tag: "PWV7", EntryBytes: 3, Data: []byte{100, 50, 25}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	dbFile, _, db := testlibrary.Create(t)
	if _, err := db.Exec(`INSERT INTO Track(path,filename,uri,title,artist,length,bpmAnalyzed,isAnalyzed) VALUES(?,?,?,?,?,396,?,?)`,
		relPath, filepath.Base(relPath), rowURI, title, artist, bpm, analyzed); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE PerformanceData SET trackData=?,overviewWaveFormData=?,beatData=?,quickCues=?,loops=?`, p.TrackData, p.Overview, p.Beats, p.QuickCues, p.Loops); err != nil {
		t.Fatal(err)
	}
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

func TestShadowStreamedRowLibrariesSkipStaleAndNonLibraryDirs(t *testing.T) {
	dataRoot, mediaRoot := t.TempDir(), t.TempDir()
	// Six stale/non-library dirs sorting before real drives: exceeds the old streamLibMax=6 cap.
	for _, dir := range []string{"A_STALE1", "A_STALE2", "A_STALE3", "A_STALE4", "KDATA KF328", "az01-internal"} {
		if err := os.MkdirAll(filepath.Join(mediaRoot, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sdMDB := filepath.Join(mediaRoot, "SD", "Engine Library", "Database2", "m.db")
	hfsMDB := filepath.Join(mediaRoot, "enginex-hfs", "Engine Library", "Database2", "m.db")
	const amURI = "streaming://TIDAL/Track/427402395"
	const amTitle = "Movement 1"
	const amRel = "../../../data/downloads/TIDAL/44d40ae496c92d38e37e418d3f1a467981f7c9a1.flac"
	writeStreamLibWithTrack(t, sdMDB, amRel, amURI, amTitle, "Al Wootton", 127, 0, 250, 2000)

	// stm.db only holds Engine's in-flight .temp row with NULL PerformanceData.
	stmPath := filepath.Join(dataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2/stm.db")
	if err := os.MkdirAll(filepath.Dir(stmPath), 0o755); err != nil {
		t.Fatal(err)
	}
	tmpDB, _, db := testlibrary.Create(t)
	if _, err := db.Exec(`INSERT INTO Track(path,filename,uri,title,artist,isAnalyzed) VALUES('../../../../downloads/TIDAL/44d40ae496c92d38e37e418d3f1a467981f7c9a1.temp','Movement 1.temp',?,?,?,0)`, amURI, amTitle, "Al Wootton"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM PerformanceData`); err != nil {
		t.Fatal(err)
	}
	dbBytes, err := os.ReadFile(tmpDB)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stmPath, dbBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Second real drive for peer fallback (source browsed this deck's drive over Link).
	const linkURI = "streaming://TIDAL/Track/427402396"
	const linkTitle = "The Edge"
	writeStreamLibWithTrack(t, hfsMDB, "", linkURI, linkTitle, "Chimpo", 137, 1, 300, 3000)
	execLib(t, hfsMDB, `UPDATE Track SET path = NULL, isAvailable = 0`)

	libs := streamedRowLibraries(dataRoot, mediaRoot)
	var hasSD, hasHFS bool
	for _, p := range libs {
		if p == sdMDB {
			hasSD = true
		}
		if p == hfsMDB {
			hasHFS = true
		}
	}
	if !hasSD || !hasHFS {
		t.Fatalf("streamedRowLibraries missed real drives past stale dirs: %v", libs)
	}

	// Source deck with Apple Music cached file served via /peer/decks/{n}/perf and /display.
	streamDir := t.TempDir()
	cachedFLAC := filepath.Join(streamDir, "applemusic-a.6827563564.flac")
	if err := os.WriteFile(cachedFLAC, []byte("fLaC audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.beacon = false
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
	s.shadow.mu.Lock()
	s.shadow.own = []deckState{{
		Deck: 1, Key: "am-k1", Path: cachedFLAC, Title: amTitle, Artist: "Al Wootton",
		DurationMS: 396040, Service: "applemusic", streamURI: amURI,
		loadedAt: time.Now().Add(-2 * shadowStreamAnalysisWait),
	}}
	s.shadow.mu.Unlock()

	wantNative, wantEXPF, _, err := dbPerfPairByCol(context.Background(), sdMDB, "uri", amURI)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query string
		want  []byte
	}{
		{"&format=native", wantNative},
		{"", wantEXPF},
	} {
		req := httptest.NewRequest("GET", "/peer/decks/1/perf?key=am-k1"+tc.query, nil)
		req.SetPathValue("n", "1")
		w := httptest.NewRecorder()
		s.peerPerfGet(w, req)
		if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), tc.want) {
			t.Fatalf("/peer/decks/1/perf%s: status=%d len=%d (body=%q), want 200 len=%d", tc.query, w.Code, w.Body.Len(), w.Body.String(), len(tc.want))
		}
	}

	// /peer/decks/{n}/display also resolves streamed tracks stored in SD m.db.
	dreq := httptest.NewRequest("GET", "/peer/decks/1/display?key=am-k1&detail=0", nil)
	dreq.SetPathValue("n", "1")
	dw := httptest.NewRecorder()
	s.peerDisplayGet(dw, dreq)
	if dw.Code != http.StatusOK {
		t.Fatalf("/peer/decks/1/display for streamed track in SD m.db: status=%d body=%q, want 200", dw.Code, dw.Body.String())
	}
	var asset shadowDisplayAsset
	if err := json.Unmarshal(dw.Body.Bytes(), &asset); err != nil || asset.Title != amTitle || len(asset.Overview.Bands) == 0 {
		t.Fatalf("unexpected display asset: err=%v asset=%+v", err, asset)
	}

	// Peer fallback finds Link-stored streamed row on enginex-hfs past the 6 stale dirs.
	wantLinkNative, wantLinkEXPF, _, err := dbPerfPairByCol(context.Background(), hfsMDB, "uri", linkURI)
	if err != nil {
		t.Fatal(err)
	}
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not analysed", http.StatusNotFound)
	}))
	defer src.Close()
	pair, err := s.peerAnalysisPair(context.Background(), src.URL+"/peer/decks/1/perf?key=k2", peerDeck{
		deckState: deckState{Deck: 1, Key: "k2", Title: linkTitle, DurationMS: 284000, StreamURI: linkURI},
	})
	if err != nil || !bytes.Equal(pair.expf, wantLinkEXPF) {
		t.Fatalf("peerAnalysisPair past stale dirs: err=%v expf=%d", err, len(pair.expf))
	}
	if shadowIsPlayerBoard() && !bytes.Equal(pair.native, wantLinkNative) {
		t.Fatalf("peerAnalysisPair native: %d bytes, want %d", len(pair.native), len(wantLinkNative))
	}
}

func TestShadowGatewayTrackIDRejectsNonTIDALBuiltInProviders(t *testing.T) {
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	dir := t.TempDir()
	amFile := filepath.Join(dir, "am.flac")
	if err := os.WriteFile(amFile, []byte("fLaC"), 0o644); err != nil {
		t.Fatal(err)
	}
	id := s.tidal.addTrack(trackRef{
		track: providers.Track{ID: "a.1", Provider: "applemusic", Title: "AM Song"},
		file:  amFile,
		drive: dir,
	})
	rbxID := s.tidal.addTrack(trackRef{
		track: providers.Track{ID: "1\x00192.168.1.50\x0077", Provider: rekordboxScope, Title: "RBX Song"},
		file:  amFile,
		drive: dir,
	})
	idStr := strconv.FormatInt(id, 10)
	rbxStr := strconv.FormatInt(rbxID, 10)

	for _, bad := range []string{
		"streaming://Beatport/Track/" + idStr,
		"streaming://SoundCloud/Track/" + idStr,
		"streaming://Dropbox/Track/" + idStr,
		"streaming://AppleMusic/Track/" + idStr,
		"streaming://TIDAL/Track/" + idStr + "/extra",
		"streaming://TIDAL/Track/" + idStr + "?foo=bar",
		"streaming://TIDAL/Track/" + idStr + "#frag",
		"streaming://tidal/track/",
		"streaming://tidal/track/0",
		"streaming://tidal/track/-1",
	} {
		if got := s.tidal.streamedFile(bad); got != "" {
			t.Fatalf("streamedFile(%q) = %q, want empty", bad, got)
		}
		if got := s.tidal.streamedTitle(bad); got != "" {
			t.Fatalf("streamedTitle(%q) = %q, want empty", bad, got)
		}
		if _, _, _, ok := s.tidal.streamedMeta(bad); ok {
			t.Fatalf("streamedMeta(%q) matched gateway track", bad)
		}
	}
	if _, _, ok := s.tidal.rekordboxLoaded("streaming://Dropbox/Track/" + rbxStr); ok {
		t.Fatalf("rekordboxLoaded matched non-TIDAL URI")
	}

	for _, good := range []string{
		"streaming://TIDAL/Track/" + idStr,
		"streaming://tidal/track/" + idStr,
		"STREAMING://TiDaL/TrAcK/" + idStr,
	} {
		if gotID, ok := gatewayTrackID(good); !ok || gotID != id {
			t.Fatalf("gatewayTrackID(%q) = (%d, %v), want (%d, true)", good, gotID, ok, id)
		}
		if got := s.tidal.streamedFile(good); got != amFile {
			t.Fatalf("streamedFile(%q) = %q, want %q", good, got, amFile)
		}
		if got := s.tidal.streamedTitle(good); got != "AM Song" {
			t.Fatalf("streamedTitle(%q) = %q, want AM Song", good, got)
		}
		if gotID, prov, isLocal, ok := s.tidal.streamedMeta(good); !ok || gotID != id || prov != "applemusic" || !isLocal {
			t.Fatalf("streamedMeta(%q) = (%d, %q, %v, %v)", good, gotID, prov, isLocal, ok)
		}
	}
	for _, rbxGood := range []string{
		"streaming://TIDAL/Track/" + rbxStr,
		"streaming://tidal/track/" + rbxStr,
	} {
		if ip, tid, ok := s.tidal.rekordboxLoaded(rbxGood); !ok || ip != "192.168.1.50" || tid != 77 {
			t.Fatalf("rekordboxLoaded(%q) = (%q, %d, %v)", rbxGood, ip, tid, ok)
		}
	}
}

func TestShadowBuiltInStreamingDownloadFromSelectedDriveMDB(t *testing.T) {
	dataRoot, mediaRoot := t.TempDir(), t.TempDir()
	// Beatport LINK download (with extension) and SoundCloud Go+ download (extensionless path in drive m.db).
	bpFile := filepath.Join(dataRoot, "downloads", "Beatport LINK", "bp1234.flac")
	scFile := filepath.Join(dataRoot, "downloads", "SoundCloud", "sc5678.mp3")
	for _, f := range []string{bpFile, scFile} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("AUDIO"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Traversal target outside downloads/dataRoot must never be accepted.
	if got := resolveStreamingAudioPath(filepath.Join(mediaRoot, "SD", "Engine Library", "Database2", "m.db"), "../../../data/downloads/../../etc/passwd", dataRoot); got != "" {
		t.Fatalf("resolveStreamingAudioPath accepted traversal: %q", got)
	}

	sdMDB := filepath.Join(mediaRoot, "SD", "Engine Library", "Database2", "m.db")
	writeStreamLibWithTrack(t, sdMDB, "../../../data/downloads/Beatport LINK/bp1234.flac", "streaming://Beatport/Track/1", "BP Track", "BP Artist", 128, 1, 250, 2000)

	// Second drive with extensionless SoundCloud path.
	usbMDB := filepath.Join(mediaRoot, "USB", "Engine Library", "Database2", "m.db")
	writeStreamLibWithTrack(t, usbMDB, "../../../data/downloads/SoundCloud/sc5678", "streaming://SoundCloud/Track/2", "SC Track", "SC Artist", 130, 0, 250, 2500)

	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.beacon = false
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot

	// Register colliding gateway IDs 1 and 2 to ensure built-in Beatport/SoundCloud URIs never hit them.
	gwFile := filepath.Join(t.TempDir(), "wrong.flac")
	if err := os.WriteFile(gwFile, []byte("WRONG"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.tidal.addTrack(trackRef{track: providers.Track{ID: "x1", Provider: "spotify", Title: "Wrong 1"}, file: gwFile, drive: filepath.Dir(gwFile)})
	s.tidal.addTrack(trackRef{track: providers.Track{ID: "x2", Provider: "spotify", Title: "Wrong 2"}, file: gwFile, drive: filepath.Dir(gwFile)})

	body := `[{"deck":1,"net":"streaming://Beatport/Track/1","bpm":128},{"deck":3,"net":"streaming://SoundCloud/Track/2","bpm":130}]`
	w := httptest.NewRecorder()
	s.decksPost(w, httptest.NewRequest("POST", "/v1/enginex/decks", strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("decksPost: %d %q", w.Code, w.Body.String())
	}

	s.shadow.mu.Lock()
	own := append([]deckState(nil), s.shadow.own...)
	s.shadow.mu.Unlock()
	if len(own) != 2 || own[0].Path != bpFile || own[0].Title != "BP Track" || own[0].PerfGen == "" {
		t.Fatalf("deck 1 (Beatport LINK on SD m.db): %+v, want path=%s", own, bpFile)
	}
	if own[1].Path != scFile || own[1].Title != "SC Track" || own[1].PerfGen == "" {
		t.Fatalf("deck 3 (SoundCloud extensionless on USB m.db): %+v, want path=%s", own[1], scFile)
	}

	for _, d := range own {
		req := httptest.NewRequest("GET", "/peer/decks/"+strconv.Itoa(d.Deck)+"/perf?key="+d.Key+"&format=native", nil)
		req.SetPathValue("n", strconv.Itoa(d.Deck))
		pw := httptest.NewRecorder()
		s.peerPerfGet(pw, req)
		if pw.Code != http.StatusOK || pw.Body.Len() == 0 {
			t.Fatalf("deck %d /perf: %d %q, want 200", d.Deck, pw.Code, pw.Body.String())
		}
	}

	// Evicted/deleted download invalidates the streamingDownload cache entry.
	if err := os.Remove(bpFile); err != nil {
		t.Fatal(err)
	}
	if st := s.shadow.streamingDownload(context.Background(), "streaming://Beatport/Track/1"); st.path != "" {
		t.Fatalf("streamingDownload returned deleted cached file %q", st.path)
	}
}

func TestShadowGatewayTrackKeepsStablePathAcrossReloadWhenDownloadExists(t *testing.T) {
	dataRoot, mediaRoot := t.TempDir(), t.TempDir()
	dlFile := filepath.Join(dataRoot, "downloads", "TIDAL", "44d40ae496c92d38e37e418d3f1a467981f7c9a1.flac")
	if err := os.MkdirAll(filepath.Dir(dlFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dlFile, []byte("fLaC downloaded"), 0o644); err != nil {
		t.Fatal(err)
	}
	streamDir := t.TempDir()
	cachedFile := filepath.Join(streamDir, "applemusic-a.6827563564.flac")
	if err := os.WriteFile(cachedFile, []byte("fLaC cached"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.beacon = false
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
	gid := s.tidal.addTrack(trackRef{
		track: providers.Track{ID: "a.6827563564", Provider: "applemusic", Title: "Movement 1", Artist: "Al Wootton"},
		file:  cachedFile,
		drive: streamDir,
	})
	uri := "streaming://TIDAL/Track/" + strconv.FormatInt(gid, 10)
	sdMDB := filepath.Join(mediaRoot, "SD", "Engine Library", "Database2", "m.db")
	writeStreamLibWithTrack(t, sdMDB, "../../../data/downloads/TIDAL/44d40ae496c92d38e37e418d3f1a467981f7c9a1.flac", uri, "Movement 1", "Al Wootton", 127, 1, 250, 2000)

	post := func(net string) deckState {
		body := `[{"deck":1,"net":` + strconv.Quote(net) + `,"title":"Movement 1","artist":"Al Wootton","durationMs":396040,"service":"applemusic","bpm":127}]`
		w := httptest.NewRecorder()
		s.decksPost(w, httptest.NewRequest("POST", "/v1/enginex/decks", strings.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("decksPost: %d", w.Code)
		}
		s.shadow.mu.Lock()
		defer s.shadow.mu.Unlock()
		return s.shadow.own[0]
	}

	first := post(uri)
	if first.Path != cachedFile || first.PerfGen == "" {
		t.Fatalf("first load: path=%q perfGen=%q, want %q and non-empty perfGen", first.Path, first.PerfGen, cachedFile)
	}
	post("") // unload
	reload := post(uri)
	if reload.Path != cachedFile || stableTrackKey(reload.Key) != stableTrackKey(first.Key) {
		t.Fatalf("reload drifted path/baseKey: first=(%q,%q) reload=(%q,%q)", first.Path, first.Key, reload.Path, reload.Key)
	}
	s.shadow.mu.Lock()
	peerDecks := s.shadow.ownForPeer(time.Now())
	s.shadow.mu.Unlock()
	if len(peerDecks) != 1 || peerDecks[0].StreamURI != uri || peerDecks[0].PerfGen == "" {
		t.Fatalf("ownForPeer missing StreamURI/PerfGen: %+v", peerDecks)
	}
}

func TestShadowPeerServiceWithoutStreamURIUsesStreamPendingBudget(t *testing.T) {
	// Zero package-global mutations so this test never races with lingering goroutines from other tests.
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not analysed", http.StatusNotFound)
	}))
	defer src.Close()
	u, _ := url.Parse(src.URL)
	port, _ := strconv.Atoi(u.Port())

	s := New(Config{UIDir: filepath.Join(t.TempDir(), "ui"), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.beacon = false
	s.shadow.peerPort = port
	s.shadow.copyRetry = time.Millisecond

	waitIdle := func(key string) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
			s.shadow.mu.Lock()
			busy := s.shadow.busy[key]
			s.shadow.mu.Unlock()
			if !busy {
				return
			}
		}
		t.Fatalf("copy %s stayed busy", key)
	}

	// 1. shadowFetchPeer wires Service!="" (without StreamURI) to the stream wait deadline.
	s.shadow.mu.Lock()
	s.shadowFetchPeer("peer:am-old-peer", peerDeck{
		deckState: deckState{Deck: 1, Key: "am-old-peer", Ext: ".flac", Name: "Movement 1.flac", Title: "Movement 1", Service: "applemusic"},
		ip:        "127.0.0.1",
	})
	amDeadline := s.shadow.copies["peer:am-old-peer"].analysisDeadline.Sub(s.shadow.copies["peer:am-old-peer"].pendingSince)
	s.shadowFetchPeer("peer:local-peer", peerDeck{
		deckState: deckState{Deck: 1, Key: "local-peer", Ext: ".flac", Name: "Track.flac", Title: "Track"},
		ip:        "127.0.0.1",
	})
	localDeadline := s.shadow.copies["peer:local-peer"].analysisDeadline.Sub(s.shadow.copies["peer:local-peer"].pendingSince)
	s.shadow.mu.Unlock()
	waitIdle("peer:am-old-peer")
	waitIdle("peer:local-peer")
	if amDeadline != shadowStreamPendingTimeout {
		t.Fatalf("streamed peer without StreamURI deadline = %v, want %v", amDeadline, shadowStreamPendingTimeout)
	}
	if localDeadline != shadowPendingTimeout {
		t.Fatalf("non-streamed peer deadline = %v, want %v", localDeadline, shadowPendingTimeout)
	}

	// 2. shadowFetchForStreamed with streamed=true survives past shadowPendingMaxFails and finishes when ready.
	var streamTries atomic.Int32
	for attempt := 0; attempt < shadowPendingMaxFails+2; attempt++ {
		s.shadow.mu.Lock()
		if c := s.shadow.copies["peer:stream-svc"]; c != nil {
			if c.terminal {
				s.shadow.mu.Unlock()
				t.Fatalf("streamed copy went terminal prematurely after %d tries", streamTries.Load())
			}
			c.retry = time.Time{}
		}
		s.shadowFetchForStreamed("peer:stream-svc", "k1", "", "", true, func(context.Context, *shadowCopy) (string, error) {
			if streamTries.Add(1) <= int32(shadowPendingMaxFails+1) {
				return "", errPerfPending
			}
			return "/tmp/copy.flac", nil
		})
		s.shadow.mu.Unlock()
		waitIdle("peer:stream-svc")
	}
	s.shadow.mu.Lock()
	got := s.shadow.files["peer:stream-svc"]
	s.shadow.mu.Unlock()
	if got != "/tmp/copy.flac" || streamTries.Load() != int32(shadowPendingMaxFails+2) {
		t.Fatalf("streamed copy result=(%q, tries=%d), want (/tmp/copy.flac, %d)", got, streamTries.Load(), shadowPendingMaxFails+2)
	}

	// 3. Non-streamed copy still goes terminal after shadowPendingMaxFails.
	var localTries atomic.Int32
	for attempt := 0; attempt < shadowPendingMaxFails+1; attempt++ {
		s.shadow.mu.Lock()
		if c := s.shadow.copies["peer:non-stream"]; c != nil {
			c.retry = time.Time{}
		}
		s.shadowFetchForStreamed("peer:non-stream", "k2", "", "", false, func(context.Context, *shadowCopy) (string, error) {
			localTries.Add(1)
			return "", errPerfPending
		})
		s.shadow.mu.Unlock()
		waitIdle("peer:non-stream")
	}
	s.shadow.mu.Lock()
	lc := s.shadow.copies["peer:non-stream"]
	terminal, errText := lc != nil && lc.terminal, ""
	if lc != nil {
		errText = lc.err
	}
	s.shadow.mu.Unlock()
	if !terminal || errText != "no analysis yet" || localTries.Load() != int32(shadowPendingMaxFails) {
		t.Fatalf("non-streamed copy: terminal=%v err=%q tries=%d, want terminal after %d tries", terminal, errText, localTries.Load(), shadowPendingMaxFails)
	}
}

func TestShadowStreamingDownloadRejectsSymlinkEscape(t *testing.T) {
	dataRoot, mediaRoot, outsideDir := t.TempDir(), t.TempDir(), t.TempDir()
	outsideAudio := filepath.Join(outsideDir, "secret.mp3")
	if err := os.WriteFile(outsideAudio, []byte("ID3 outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	bpDir := filepath.Join(dataRoot, "downloads", "Beatport LINK")
	scDir := filepath.Join(dataRoot, "downloads", "SoundCloud")
	for _, dir := range []string{bpDir, scDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Symlink file inside dataRoot/downloads pointing to an audio file outside dataRoot.
	evilLink := filepath.Join(bpDir, "evil.mp3")
	if err := os.Symlink(outsideAudio, evilLink); err != nil {
		t.Fatal(err)
	}
	// Extensionless symlink target probed via shadowAudioExt must also be rejected.
	evilExtLink := filepath.Join(scDir, "evilnoext.mp3")
	if err := os.Symlink(outsideAudio, evilExtLink); err != nil {
		t.Fatal(err)
	}
	// Symlinked directory inside downloads pointing outside dataRoot.
	if err := os.Symlink(outsideDir, filepath.Join(dataRoot, "downloads", "escape-dir")); err != nil {
		t.Fatal(err)
	}

	sdMDB := filepath.Join(mediaRoot, "SD", "Engine Library", "Database2", "m.db")
	writeStreamLibWithTrack(t, sdMDB, "../../../data/downloads/Beatport LINK/evil.mp3", "streaming://Beatport/Track/901", "Evil", "Attacker", 128, 1, 250, 2000)

	if got := resolveStreamingAudioPath(sdMDB, "../../../data/downloads/Beatport LINK/evil.mp3", dataRoot); got != "" {
		t.Fatalf("resolveStreamingAudioPath accepted file symlink escape: %q", got)
	}
	if got := resolveStreamingAudioPath(sdMDB, "../../../data/downloads/SoundCloud/evilnoext", dataRoot); got != "" {
		t.Fatalf("resolveStreamingAudioPath accepted extensionless symlink escape: %q", got)
	}
	if got := resolveStreamingAudioPath(sdMDB, "../../../data/downloads/escape-dir/secret.mp3", dataRoot); got != "" {
		t.Fatalf("resolveStreamingAudioPath accepted dir symlink escape: %q", got)
	}

	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.beacon = false
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot

	if st := s.shadow.streamingDownload(context.Background(), "streaming://Beatport/Track/901"); st.path != "" {
		t.Fatalf("streamingDownload accepted symlink escape: %+v", st)
	}

	// Valid cached download later swapped for a symlink outside dataRoot must be rejected and evicted.
	legitFile := filepath.Join(bpDir, "legit.flac")
	if err := os.WriteFile(legitFile, []byte("fLaC legit"), 0o644); err != nil {
		t.Fatal(err)
	}
	usbMDB := filepath.Join(mediaRoot, "USB", "Engine Library", "Database2", "m.db")
	const legitURI = "streaming://Beatport/Track/902"
	writeStreamLibWithTrack(t, usbMDB, "../../../data/downloads/Beatport LINK/legit.flac", legitURI, "Legit", "Artist", 126, 1, 250, 3000)

	if st := s.shadow.streamingDownload(context.Background(), legitURI); st.path != legitFile {
		t.Fatalf("initial streamingDownload = %+v, want path %q", st, legitFile)
	}
	if err := os.Remove(legitFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideAudio, legitFile); err != nil {
		t.Fatal(err)
	}
	if st := s.shadow.streamingDownload(context.Background(), legitURI); st.path != "" {
		t.Fatalf("streamingDownload returned symlink-swapped cached entry: %+v", st)
	}
	s.shadow.mu.Lock()
	_, stillCached := s.shadow.streamFiles[legitURI]
	s.shadow.mu.Unlock()
	if stillCached {
		t.Fatalf("streamingDownload did not evict symlink-swapped cache entry for %q", legitURI)
	}
}

func TestShadowStreamDisplayEmptyMetadataFallback(t *testing.T) {
	fetchDisplay := func(t *testing.T, s *Server, d deckState) *httptest.ResponseRecorder {
		t.Helper()
		s.shadow.mu.Lock()
		s.shadow.own = []deckState{d}
		s.shadow.mu.Unlock()
		req := httptest.NewRequest("GET", "/peer/decks/1/display?key="+d.Key+"&detail=0", nil)
		req.SetPathValue("n", "1")
		w := httptest.NewRecorder()
		s.peerDisplayGet(w, req)
		return w
	}

	t.Run("stm.db serves untitled gateway track", func(t *testing.T) {
		dataRoot, mediaRoot, streamDir := t.TempDir(), t.TempDir(), t.TempDir()
		const uri = "streaming://TIDAL/Track/701"
		stmPath := filepath.Join(dataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2/stm.db")
		writeStreamLibWithTrack(t, stmPath, "../../../../downloads/TIDAL/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.flac", uri, "STM Empty Meta", "STM Artist", 124, 1, 250, 2000)
		// Deck file outside dataRoot forces libraryDisplay to miss and fall through to streamDisplay.
		cachedFile := filepath.Join(streamDir, "stream-701.flac")
		if err := os.WriteFile(cachedFile, []byte("fLaC"), 0o644); err != nil {
			t.Fatal(err)
		}

		s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
		defer s.Close()
		s.shadow.beacon = false
		s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot

		w := fetchDisplay(t, s, deckState{
			Deck: 1, Key: "k-stm", Path: cachedFile, Title: "",
			DurationMS: 396000, streamURI: uri,
		})
		if w.Code != http.StatusOK {
			t.Fatalf("peerDisplayGet for untitled stm.db row: status=%d body=%q, want 200", w.Code, w.Body.String())
		}
		var asset shadowDisplayAsset
		if err := json.Unmarshal(w.Body.Bytes(), &asset); err != nil || asset.Title != "STM Empty Meta" || len(asset.Overview.Bands) == 0 {
			t.Fatalf("unexpected stm.db display asset: err=%v asset=%+v", err, asset)
		}
	})

	t.Run("usb m.db TIDAL gateway ID requires matching download path when title empty", func(t *testing.T) {
		dataRoot, mediaRoot := t.TempDir(), t.TempDir()
		dlDir := filepath.Join(dataRoot, "downloads", "TIDAL")
		if err := os.MkdirAll(dlDir, 0o755); err != nil {
			t.Fatal(err)
		}
		mineDL := filepath.Join(dlDir, "1111111111111111111111111111111111111111.flac")
		otherDL := filepath.Join(dlDir, "2222222222222222222222222222222222222222.flac")
		for _, f := range []string{mineDL, otherDL} {
			if err := os.WriteFile(f, []byte("fLaC"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		// 1. Missing download file on USB m.db must not be served when Title is empty.
		missMDB := filepath.Join(mediaRoot, "USB_MISS", "Engine Library", "Database2", "m.db")
		writeStreamLibWithTrack(t, missMDB, "../../../data/downloads/TIDAL/9999999999999999999999999999999999999999.flac", "streaming://TIDAL/Track/702", "Wrong Missing", "Other", 125, 1, 250, 4000)

		// 2. Different download file on USB m.db must not be served when Title is empty.
		otherMDB := filepath.Join(mediaRoot, "USB_OTHER", "Engine Library", "Database2", "m.db")
		writeStreamLibWithTrack(t, otherMDB, "../../../data/downloads/TIDAL/2222222222222222222222222222222222222222.flac", "streaming://TIDAL/Track/703", "Wrong Other", "Other", 126, 1, 250, 5000)

		// 3. Matching download path on USB_MINE succeeds even alongside a newer colliding row on USB_COLLIDE.
		collideMDB := filepath.Join(mediaRoot, "USB_COLLIDE", "Engine Library", "Database2", "m.db")
		writeStreamLibWithTrack(t, collideMDB, "../../../data/downloads/TIDAL/2222222222222222222222222222222222222222.flac", "streaming://TIDAL/Track/704", "Colliding Newer", "Other", 130, 1, 250, 9000)
		mineMDB := filepath.Join(mediaRoot, "USB_MINE", "Engine Library", "Database2", "m.db")
		writeStreamLibWithTrack(t, mineMDB, "../../../data/downloads/TIDAL/1111111111111111111111111111111111111111.flac", "streaming://TIDAL/Track/704", "Mine Matched", "Mine Artist", 128, 1, 250, 2000)

		s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
		defer s.Close()
		s.shadow.beacon = false
		s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot

		if w := fetchDisplay(t, s, deckState{
			Deck: 1, Key: "k-miss", Path: mineDL, Title: "",
			DurationMS: 396000, streamURI: "streaming://TIDAL/Track/702",
		}); w.Code != http.StatusNotFound {
			t.Fatalf("colliding missing-file USB row served with empty title: status=%d body=%q, want 404", w.Code, w.Body.String())
		}

		if w := fetchDisplay(t, s, deckState{
			Deck: 1, Key: "k-other", Path: mineDL, Title: "",
			DurationMS: 396000, streamURI: "streaming://TIDAL/Track/703",
		}); w.Code != http.StatusNotFound {
			t.Fatalf("colliding different-file USB row served with empty title: status=%d body=%q, want 404", w.Code, w.Body.String())
		}

		w := fetchDisplay(t, s, deckState{
			Deck: 1, Key: "k-mine", Path: mineDL, Title: "",
			DurationMS: 396000, streamURI: "streaming://TIDAL/Track/704",
		})
		if w.Code != http.StatusOK {
			t.Fatalf("matching USB row with empty title: status=%d body=%q, want 200", w.Code, w.Body.String())
		}
		var asset shadowDisplayAsset
		if err := json.Unmarshal(w.Body.Bytes(), &asset); err != nil || asset.Title != "Mine Matched" || len(asset.Overview.Bands) == 0 {
			t.Fatalf("unexpected matching USB display asset: err=%v asset=%+v", err, asset)
		}
	})

	t.Run("non-TIDAL provider URI in USB m.db serves with empty title", func(t *testing.T) {
		dataRoot, mediaRoot, streamDir := t.TempDir(), t.TempDir(), t.TempDir()
		const uri = "streaming://Beatport/Track/555"
		usbMDB := filepath.Join(mediaRoot, "USB", "Engine Library", "Database2", "m.db")
		writeStreamLibWithTrack(t, usbMDB, "../../../data/downloads/Beatport LINK/bp555.flac", uri, "Beatport Untagged", "BP Artist", 129, 1, 250, 2000)
		deckFile := filepath.Join(streamDir, "bp-loaded.flac")
		if err := os.WriteFile(deckFile, []byte("fLaC"), 0o644); err != nil {
			t.Fatal(err)
		}

		s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
		defer s.Close()
		s.shadow.beacon = false
		s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot

		w := fetchDisplay(t, s, deckState{
			Deck: 1, Key: "k-bp", Path: deckFile, Title: "",
			DurationMS: 396000, streamURI: uri,
		})
		if w.Code != http.StatusOK {
			t.Fatalf("peerDisplayGet for untitled Beatport USB row: status=%d body=%q, want 200", w.Code, w.Body.String())
		}
		var asset shadowDisplayAsset
		if err := json.Unmarshal(w.Body.Bytes(), &asset); err != nil || asset.Title != "Beatport Untagged" || len(asset.Overview.Bands) == 0 {
			t.Fatalf("unexpected Beatport display asset: err=%v asset=%+v", err, asset)
		}
	})
}
