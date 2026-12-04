package webui

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Review 2026-11-29 (finding 6): the content fingerprint behind the reload memory is read once per downloaded file
// (same path, size and modification time). It was read, up to 128 KiB of audio and its SHA-256, on every streamed
// /perf request and on every deck post that resolved analysis.
func TestShadowStreamedFingerprintReadOncePerDownload(t *testing.T) {
	dataRoot, mediaRoot := t.TempDir(), t.TempDir()
	const sha = "e312428aae8d6889f9193baecb109df1e7f9c451"
	const uri = "streaming://TIDAL/Track/390326841"
	audio := filepath.Join(dataRoot, "downloads", "TIDAL", sha+".mp3")
	if err := os.MkdirAll(filepath.Dir(audio), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(audio, bytes.Repeat([]byte("ID3 audio "), 20<<10), 0o600); err != nil { // 200 KiB: both ends are read
		t.Fatal(err)
	}
	stick := filepath.Join(mediaRoot, "KDATA KF328", "Engine Library", "Database2", "m.db")
	writeStreamLib(t, stick, sha, uri, 250, 2000)
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	s.shadow.dataRoot, s.shadow.mediaRoot = dataRoot, mediaRoot
	oldEvery := perfGenEvery
	perfGenEvery = 0
	defer func() { perfGenEvery = oldEvery }()
	load := func(key string) deckState {
		d := deckState{Deck: 2, Key: key, Path: audio, Title: streamRowTitle, streamURI: uri, loadedAt: time.Now().Add(-2 * shadowStreamAnalysisWait)}
		s.shadow.mu.Lock()
		s.shadow.own = []deckState{d}
		s.shadow.mu.Unlock()
		return d
	}
	perf := func(key, format string) int {
		req := httptest.NewRequest("GET", "/peer/decks/2/perf?key="+key+format, nil)
		req.SetPathValue("n", "2")
		w := httptest.NewRecorder()
		s.peerPerfGet(w, req)
		return w.Code
	}
	d := load("download")
	if gen := s.perfGen(context.Background(), d); gen == "" {
		t.Fatal("the deck post found no analysis")
	}
	for i := 0; i < 5; i++ {
		if a, b := perf("download", "&format=native"), perf("download", ""); a != http.StatusOK || b != http.StatusOK {
			t.Fatalf("/perf: %d (native) and %d (EXPF), want 200", a, b)
		}
	}
	// Engine's stm.db appears: the library set changed, so the next deck post resolves the analysis again.
	encodes := s.shadow.deckEncodeCount.Load()
	stm := filepath.Join(dataRoot, "AppDataUser/AIR Music Technology/Engine/Engine Library/Database2/stm.db")
	writeStreamLib(t, stm, sha, uri, 900, 1000)
	s.shadow.streamLookupMu.Lock()
	s.shadow.streamLookup = nil // as a second later: the libraries are listed again
	s.shadow.streamLookupMu.Unlock()
	if gen := s.perfGen(context.Background(), d); gen == "" || s.shadow.deckEncodeCount.Load() == encodes {
		t.Fatalf("the deck post after a library change: generation %q, %d new encodings, want the analysis resolved again", gen, s.shadow.deckEncodeCount.Load()-encodes)
	}
	if n := s.shadow.streamFPReads.Load(); n != 1 {
		t.Fatalf("fingerprint reads for 2 resolving deck posts and 10 /perf requests of one download: %d, want 1", n)
	}
	// Another download at the same path (another size) is read once more.
	if err := os.WriteFile(audio, bytes.Repeat([]byte("ID3 other "), 21<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	load("replaced")
	for i := 0; i < 3; i++ {
		if code := perf("replaced", "&format=native"); code != http.StatusOK {
			t.Fatalf("/perf of the replaced download: %d, want 200", code)
		}
	}
	if n := s.shadow.streamFPReads.Load(); n != 2 {
		t.Fatalf("fingerprint reads after the download was replaced: %d, want 2", n)
	}
}
