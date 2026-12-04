package webui

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	"github.com/Cd1s/EngineX-OS/pkg/bridge"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
)

func buildTestPWV6Section(entries [][3]byte) []byte {
	payload := make([]byte, 8+3*len(entries))
	binary.BigEndian.PutUint32(payload[0:4], 3)
	binary.BigEndian.PutUint32(payload[4:8], uint32(len(entries)))
	pos := 8
	for _, e := range entries {
		payload[pos], payload[pos+1], payload[pos+2] = e[0], e[1], e[2]
		pos += 3
	}
	return testfixture.Section("PWV6", 20, payload)
}

func buildTestPWV4Section(entries [][6]byte) []byte {
	payload := make([]byte, 12+6*len(entries))
	binary.BigEndian.PutUint32(payload[0:4], 6)
	binary.BigEndian.PutUint32(payload[4:8], uint32(len(entries)))
	pos := 12
	for _, e := range entries {
		copy(payload[pos:pos+6], e[:])
		pos += 6
	}
	return testfixture.Section("PWV4", 24, payload)
}

func writeValidOnDemandMP3(t *testing.T, root, relPath string) {
	t.Helper()
	const mp3Frame = 417
	longMP3 := make([]byte, 120*mp3Frame)
	for i := 0; i < 120; i++ {
		copy(longMP3[i*mp3Frame:], []byte{0xff, 0xfb, 0x90, 0})
	}
	copy(longMP3[36:], "Xing")
	binary.BigEndian.PutUint32(longMP3[40:], 3)
	binary.BigEndian.PutUint32(longMP3[44:], 120)
	binary.BigEndian.PutUint32(longMP3[48:], uint32(len(longMP3)))
	copy(longMP3[52:], "LAME3.100")
	longMP3[73], longMP3[74], longMP3[75] = 0x24, 0, 0
	testfixture.Write(t, root, relPath, longMP3)
}

func TestShadowPeerRGBOnDemandPWV6AndPWV4(t *testing.T) {
	shadowBeaconOn = false
	defer func() { shadowBeaconOn = true }()
	oldMedia := shadowMediaRoot
	defer func() { shadowMediaRoot = oldMedia }()

	for _, tc := range []struct {
		name           string
		pwv6           bool
		shadowGlobalOK bool
	}{
		{name: "PWV6_From_2EX", pwv6: true, shadowGlobalOK: true},
		{name: "PWV4_Fallback_From_EXT", pwv6: false, shadowGlobalOK: true},
		{name: "ConfigMediaRootWithoutShadowGlobal", pwv6: true, shadowGlobalOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mediaRoot := t.TempDir()
			if tc.shadowGlobalOK {
				shadowMediaRoot = mediaRoot
			} else {
				shadowMediaRoot = t.TempDir()
			}

			vol := "ONDE_" + tc.name
			stick := filepath.Join(mediaRoot, vol)
			testfixture.LargeExport(t, stick, 1)
			relPath := testfixture.LargeTrackPath(1)
			writeValidOnDemandMP3(t, stick, relPath)

			anlzBase := "PIONEER/USBANLZ/P001/ANLZ0000"
			pwv7Body := make([]byte, 12+4096*3)
			binary.BigEndian.PutUint32(pwv7Body[0:4], 3)
			binary.BigEndian.PutUint32(pwv7Body[4:8], 4096)
			for i := 0; i < 4096; i++ {
				pwv7Body[12+i*3] = byte(10 + i%80)
				pwv7Body[12+i*3+1] = byte(20 + (i*3)%80)
				pwv7Body[12+i*3+2] = byte(30 + (i*5)%80)
			}
			pwv7Sec := testfixture.Section("PWV7", 24, pwv7Body)

			if tc.pwv6 {
				entries := make([][3]byte, 1200)
				for i := range entries {
					entries[i] = [3]byte{byte(15 + i%40), byte(25 + (i*2)%35), byte(35 + (i*3)%25)}
				}
				testfixture.Write(t, stick, anlzBase+".2EX", testfixture.PMAI(pwv7Sec, buildTestPWV6Section(entries)))
			} else {
				testfixture.Write(t, stick, anlzBase+".2EX", testfixture.PMAI(pwv7Sec))
				extRaw, err := os.ReadFile(filepath.Join(stick, anlzBase+".EXT"))
				if err != nil {
					t.Fatal(err)
				}
				entries4 := make([][6]byte, 1200)
				for i := range entries4 {
					entries4[i] = [6]byte{0, 0, 0, byte(40 + i%50), byte(20 + (i*3)%60), byte(30 + (i*5)%70)}
				}
				pwv4Sec := buildTestPWV4Section(entries4)
				// Rebuild .EXT with PWV4 appended after its 28-byte PMAI header.
				testfixture.Write(t, stick, anlzBase+".EXT", testfixture.PMAI(extRaw[28:], pwv4Sec))
			}

			if _, err := bridge.ConvertAtMount(context.Background(), stick, bridge.MountOptions{OnDemand: true}); err != nil {
				t.Fatalf("ConvertAtMount(OnDemand): %v", err)
			}
			snap, err := rbstate.Load(filepath.Join(stick, "Engine Library", "Database2"))
			if err != nil {
				t.Fatalf("rbstate.Load: %v", err)
			}
			tr, ok := snap.TrackAt("../" + relPath)
			if !ok || tr == nil {
				t.Fatalf("snapshot missing ../%s", relPath)
			}

			s := New(Config{
				UIDir:                 t.TempDir(),
				StateDir:              t.TempDir(),
				MediaRoot:             mediaRoot,
				RekordboxOnDemandSock: "-",
			}, nil)
			defer s.Close()
			srv := httptest.NewServer(s)
			defer srv.Close()

			var key string
			if tc.shadowGlobalOK {
				netPath := "net://u/" + vol + "/" + relPath
				dresp, err := http.Post(srv.URL+"/v1/enginex/decks", "application/json", strings.NewReader(`[{"deck":1,"net":`+strconv.Quote(netPath)+`,"bpm":120}]`))
				if err != nil || dresp.StatusCode != http.StatusOK {
					t.Fatalf("POST /v1/enginex/decks: %v %v", dresp, err)
				}
				dresp.Body.Close()

				gresp, err := http.Get(srv.URL + "/peer/decks")
				if err != nil {
					t.Fatal(err)
				}
				var peer struct{ Decks []deckState }
				_ = json.NewDecoder(gresp.Body).Decode(&peer)
				gresp.Body.Close()
				if len(peer.Decks) != 1 || peer.Decks[0].Key == "" {
					t.Fatalf("peer decks = %+v", peer.Decks)
				}
				key = peer.Decks[0].Key
			} else {
				deckPath := filepath.Join(stick, filepath.FromSlash(relPath))
				key = "cfg-k1"
				s.shadow.mu.Lock()
				s.shadow.own = []deckState{{
					Deck:        1,
					Path:        deckPath,
					libraryPath: deckPath,
					Key:         key,
					Playing:     true,
					loadedAt:    time.Now(),
				}}
				s.shadow.mu.Unlock()
			}

			odPayload, _ := json.Marshal(rbOnDemandRequest{
				Mount: stick,
				UUID:  snap.LibraryUUID,
				Path:  "../" + relPath,
				ID:    tr.EngineID,
				BPM:   120,
			})
			odReq := httptest.NewRequest(http.MethodPost, RekordboxOnDemandRoute, bytes.NewReader(odPayload))
			odReq.RemoteAddr = "127.0.0.1:4242"
			odRec := httptest.NewRecorder()
			s.ServeHTTP(odRec, odReq)
			if odRec.Code != http.StatusOK {
				t.Fatalf("on-demand status=%d body=%s", odRec.Code, odRec.Body.String())
			}

			for _, q := range []string{"", "&format=native", "&format=rgb"} {
				resp, err := http.Get(srv.URL + "/peer/decks/1/perf?key=" + url.QueryEscape(key) + q)
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("/peer/decks/1/perf%s status=%d body=%q", q, resp.StatusCode, body)
				}
				if q == "&format=rgb" {
					if !enginedb.ValidRGBOverview(body) {
						t.Fatalf("invalid RGB overview len=%d", len(body))
					}
					if len(body) != 3099 {
						t.Fatalf("unexpected uncompressed RGB len=%d, want 3099", len(body))
					}
				}
			}
			if got := s.rbOnDemandBuildCount.Load(); got != 1 {
				t.Fatalf("rbOnDemandBuildCount=%d across load + EXPF + native + rgb, want 1", got)
			}
		})
	}
}

func TestShadowPeerRGBOnDemandMonoAndNoWaveform(t *testing.T) {
	shadowBeaconOn = false
	defer func() { shadowBeaconOn = true }()
	oldMedia := shadowMediaRoot
	defer func() { shadowMediaRoot = oldMedia }()

	setupDeck := func(t *testing.T, vol string, setupANLZ func(stick, anlzBase string)) (*Server, *httptest.Server, string, int64, string, string) {
		t.Helper()
		mediaRoot := t.TempDir()
		shadowMediaRoot = mediaRoot
		stick := filepath.Join(mediaRoot, vol)
		testfixture.LargeExport(t, stick, 1)
		relPath := testfixture.LargeTrackPath(1)
		writeValidOnDemandMP3(t, stick, relPath)
		setupANLZ(stick, "PIONEER/USBANLZ/P001/ANLZ0000")

		if _, err := bridge.ConvertAtMount(context.Background(), stick, bridge.MountOptions{OnDemand: true}); err != nil {
			t.Fatalf("ConvertAtMount(OnDemand): %v", err)
		}
		snap, err := rbstate.Load(filepath.Join(stick, "Engine Library", "Database2"))
		if err != nil {
			t.Fatalf("rbstate.Load: %v", err)
		}
		tr, ok := snap.TrackAt("../" + relPath)
		if !ok || tr == nil {
			t.Fatalf("snapshot missing ../%s", relPath)
		}

		s := New(Config{
			UIDir:                 t.TempDir(),
			StateDir:              t.TempDir(),
			MediaRoot:             mediaRoot,
			RekordboxOnDemandSock: "-",
		}, nil)
		t.Cleanup(s.Close)
		srv := httptest.NewServer(s)
		t.Cleanup(srv.Close)

		netPath := "net://u/" + vol + "/" + relPath
		dresp, err := http.Post(srv.URL+"/v1/enginex/decks", "application/json", strings.NewReader(`[{"deck":1,"net":`+strconv.Quote(netPath)+`,"bpm":120}]`))
		if err != nil || dresp.StatusCode != http.StatusOK {
			t.Fatalf("POST /v1/enginex/decks: %v %v", dresp, err)
		}
		dresp.Body.Close()

		gresp, err := http.Get(srv.URL + "/peer/decks")
		if err != nil {
			t.Fatal(err)
		}
		var peer struct{ Decks []deckState }
		_ = json.NewDecoder(gresp.Body).Decode(&peer)
		gresp.Body.Close()
		if len(peer.Decks) != 1 || peer.Decks[0].Key == "" {
			t.Fatalf("peer decks = %+v", peer.Decks)
		}
		return s, srv, stick, tr.EngineID, snap.LibraryUUID, peer.Decks[0].Key
	}

	t.Run("MonoOnly_PWAV", func(t *testing.T) {
		s, srv, stick, engID, libUUID, key := setupDeck(t, "ONDE_MONO", func(stick, anlzBase string) {
			datRaw, err := os.ReadFile(filepath.Join(stick, anlzBase+".DAT"))
			if err != nil {
				t.Fatal(err)
			}
			const count = 400
			pwavPayload := make([]byte, 8+count)
			binary.BigEndian.PutUint32(pwavPayload[0:4], count)
			for i := 0; i < count; i++ {
				pwavPayload[8+i] = byte(10 + i%21)
			}
			testfixture.Write(t, stick, anlzBase+".DAT", testfixture.PMAI(datRaw[28:], testfixture.Section("PWAV", 20, pwavPayload)))
			_ = os.Remove(filepath.Join(stick, anlzBase+".EXT"))
			_ = os.Remove(filepath.Join(stick, anlzBase+".2EX"))
		})

		relPath := testfixture.LargeTrackPath(1)
		deckPath := filepath.Join(stick, filepath.FromSlash(relPath))
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := s.ownRGB(canceledCtx, deckState{
			Deck:        1,
			Path:        deckPath,
			libraryPath: deckPath,
			Key:         key,
			Playing:     true,
		}); err == nil {
			t.Fatal("expected ownRGB(canceledCtx) to fail")
		}

		odPayload, _ := json.Marshal(rbOnDemandRequest{
			Mount: stick,
			UUID:  libUUID,
			Path:  "../" + relPath,
			ID:    engID,
			BPM:   120,
		})
		odReq := httptest.NewRequest(http.MethodPost, RekordboxOnDemandRoute, bytes.NewReader(odPayload))
		odReq.RemoteAddr = "127.0.0.1:4242"
		odRec := httptest.NewRecorder()
		s.ServeHTTP(odRec, odReq)
		if odRec.Code != http.StatusOK {
			t.Fatalf("on-demand status=%d body=%s", odRec.Code, odRec.Body.String())
		}

		for _, q := range []string{"", "&format=native", "&format=rgb"} {
			resp, err := http.Get(srv.URL + "/peer/decks/1/perf?key=" + url.QueryEscape(key) + q)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("/peer/decks/1/perf%s status=%d body=%q", q, resp.StatusCode, body)
			}
			if q == "&format=rgb" {
				if !enginedb.ValidRGBOverview(body) || len(body) != 3099 {
					t.Fatalf("unexpected RGB overview valid=%v len=%d", enginedb.ValidRGBOverview(body), len(body))
				}
				litBins := 0
				for bin := 0; bin < 1024; bin++ {
					off := 24 + bin*3
					r, g, b := body[off], body[off+1], body[off+2]
					if r == 0 && g == 0 && b == 0 {
						continue
					}
					litBins++
					if b <= g || g < r || r != b/4 || g != b/2 {
						t.Fatalf("bin %d not rekordbox-blue tinted: rgb=(%d,%d,%d)", bin, r, g, b)
					}
				}
				if litBins < 100 {
					t.Fatalf("expected >=100 lit blue bins, got %d", litBins)
				}
			}
		}
		if got := s.rbOnDemandBuildCount.Load(); got != 1 {
			t.Fatalf("rbOnDemandBuildCount=%d across canceled transient error + load + EXPF + native + rgb, want 1", got)
		}
	})

	t.Run("NoWaveform", func(t *testing.T) {
		s, srv, stick, engID, libUUID, key := setupDeck(t, "ONDE_NOWAVE", func(stick, anlzBase string) {
			_ = os.Remove(filepath.Join(stick, anlzBase+".EXT"))
			_ = os.Remove(filepath.Join(stick, anlzBase+".2EX"))
		})

		relPath := testfixture.LargeTrackPath(1)
		odPayload, _ := json.Marshal(rbOnDemandRequest{
			Mount: stick,
			UUID:  libUUID,
			Path:  "../" + relPath,
			ID:    engID,
			BPM:   120,
		})
		odReq := httptest.NewRequest(http.MethodPost, RekordboxOnDemandRoute, bytes.NewReader(odPayload))
		odReq.RemoteAddr = "127.0.0.1:4242"
		odRec := httptest.NewRecorder()
		s.ServeHTTP(odRec, odReq)
		if odRec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("on-demand status=%d, want 422 ErrOnDemandDegraded (%s)", odRec.Code, odRec.Body.String())
		}
		if got := s.rbOnDemandBuildCount.Load(); got != 1 {
			t.Fatalf("rbOnDemandBuildCount=%d after degraded load, want 1", got)
		}

		for attempt := 1; attempt <= 2; attempt++ {
			resp, err := http.Get(srv.URL + "/peer/decks/1/perf?key=" + url.QueryEscape(key) + "&format=rgb")
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("attempt %d: /peer/decks/1/perf?format=rgb status=%d body=%q, want 404", attempt, resp.StatusCode, body)
			}
		}
		if got := s.rbOnDemandBuildCount.Load(); got != 2 {
			t.Fatalf("rbOnDemandBuildCount=%d after two degraded RGB requests, want 2 (2nd negative-cached)", got)
		}
	})
}

func TestRekordboxOnDemandSingleFlightLauncher(t *testing.T) {
	ctx := context.Background()
	mediaRoot := t.TempDir()
	stick := filepath.Join(mediaRoot, "WARM40")
	const nTracks = 40
	testfixture.LargeExport(t, stick, nTracks)
	rel40 := testfixture.LargeTrackPath(nTracks)
	writeValidOnDemandMP3(t, stick, rel40)

	if _, err := bridge.ConvertAtMount(ctx, stick, bridge.MountOptions{OnDemand: true}); err != nil {
		t.Fatalf("ConvertAtMount(OnDemand): %v", err)
	}
	snap, err := rbstate.Load(filepath.Join(stick, "Engine Library", "Database2"))
	if err != nil {
		t.Fatalf("rbstate.Load: %v", err)
	}
	tr40, ok := snap.TrackAt("../" + rel40)
	if !ok || tr40 == nil {
		t.Fatalf("snapshot missing ../%s", rel40)
	}

	s := New(Config{
		UIDir:                 t.TempDir(),
		StateDir:              t.TempDir(),
		MediaRoot:             mediaRoot,
		RekordboxOnDemandSock: "-",
	}, nil)
	defer s.Close()

	// Concurrent cold requests for track 40 must build exactly once and all succeed via singleflight.
	odPayload, _ := json.Marshal(rbOnDemandRequest{
		Mount: stick,
		UUID:  snap.LibraryUUID,
		Path:  "../" + rel40,
		ID:    tr40.EngineID,
		BPM:   120,
	})
	const callers = 6
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, RekordboxOnDemandRoute, bytes.NewReader(odPayload))
			req.RemoteAddr = "127.0.0.1:4242"
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !bytes.HasPrefix(rec.Body.Bytes(), []byte("RBXA1")) {
				errs <- context.DeadlineExceeded
				t.Errorf("concurrent caller status=%d len=%d", rec.Code, rec.Body.Len())
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := s.rbOnDemandBuildCount.Load(); got != 1 {
		t.Fatalf("rbOnDemandBuildCount=%d for %d concurrent callers, want 1", got, callers)
	}
}
