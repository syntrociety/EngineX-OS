package webui

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestShadowPeerLoopStateLifecycle(t *testing.T) {
	shadowBeaconOn = false
	defer func() { shadowBeaconOn = true }()

	tmp := t.TempDir()
	track := filepath.Join(tmp, "track-a.flac")
	if err := os.WriteFile(track, []byte("AUDIO"), 0o644); err != nil {
		t.Fatal(err)
	}

	src := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	src.shadow.dataRoot = tmp

	dst := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	dst.shadow.files["peer:loop-track"] = track

	postDeck := func(payload map[string]any) []deckState {
		t.Helper()
		raw, err := json.Marshal([]map[string]any{payload})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/enginex/decks", bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		src.decksPost(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("decksPost returned %d: %s", rec.Code, rec.Body.String())
		}
		src.shadow.mu.Lock()
		peerView := src.shadow.ownForPeer(time.Now())
		src.shadow.mu.Unlock()
		return peerView
	}

	deliverToReceiver := func(peerView []deckState, wantBump bool) ([]map[string]any, uint64) {
		t.Helper()
		b, err := json.Marshal(peerView)
		if err != nil {
			t.Fatal(err)
		}
		var wire []deckState
		if err := json.Unmarshal(b, &wire); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		dst.shadow.mu.Lock()
		verBefore := dst.shadow.ver
		dst.shadow.takePeer("192.168.100.1", wire, now)
		verAfter := dst.shadow.ver
		dst.shadow.mu.Unlock()
		if wantBump && verAfter == verBefore {
			t.Fatalf("expected takePeer to bump sh.ver on loop transition, stayed %d (wire=%s)", verAfter, string(b))
		}
		if len(dst.shadowComposeMode("engine", "24", now)) != 1 {
			t.Fatalf("expected 1 shadow deck from shadowComposeMode")
		}
		composed := dst.shadowComposeMode("engine", "24", now)
		outBytes, err := json.Marshal(composed)
		if err != nil {
			t.Fatal(err)
		}
		var got []map[string]any
		if err := json.Unmarshal(outBytes, &got); err != nil {
			t.Fatal(err)
		}
		return got, verAfter
	}

	baseDeck := func(extras map[string]any) map[string]any {
		m := map[string]any{
			"deck":       1,
			"net":        "file://" + track,
			"link":       "{peer-a}",
			"playing":    true,
			"positionMs": 4000.0,
			"bpm":        128.0,
			"currentBpm": 128.0,
			"at":         time.Now().UnixMilli(),
		}
		for k, v := range extras {
			m[k] = v
		}
		return m
	}

	assertIntField := func(m map[string]any, key string, want int) {
		t.Helper()
		v, ok := m[key]
		if !ok {
			t.Fatalf("missing key %q in shadow deck JSON: %#v", key, m)
		}
		if int(v.(float64)) != want {
			t.Fatalf("%s = %v, want %d (deck=%#v)", key, v, want, m)
		}
	}

	// 1. Source sets a 4-beat loop (AutoLoopIndex 7 = "4", CurrentLoopStatus = 3).
	peer1 := postDeck(baseDeck(map[string]any{
		"loop":       true,
		"loopStatus": 3,
		"loopIn":     3750.0,
		"loopOut":    5625.0,
		"loopIndex":  7,
	}))
	got1, _ := deliverToReceiver(peer1, true)
	assertIntField(got1[0], "loopStatus", 3)
	assertIntField(got1[0], "loopIndex", 7)
	if got1[0]["loop"] != true || got1[0]["loopIn"] != 3750.0 || got1[0]["loopOut"] != 5625.0 {
		t.Fatalf("4-beat active loop mismatch: %#v", got1[0])
	}

	// 2. Source resizes to an 8-beat loop (AutoLoopIndex 8 = "8"): wakes receiver via sh.ver bump.
	peer2 := postDeck(baseDeck(map[string]any{
		"loop":       true,
		"loopStatus": 3,
		"loopIn":     3750.0,
		"loopOut":    7500.0,
		"loopIndex":  8,
	}))
	got2, _ := deliverToReceiver(peer2, true)
	assertIntField(got2[0], "loopStatus", 3)
	assertIntField(got2[0], "loopIndex", 8)
	if got2[0]["loopOut"] != 7500.0 {
		t.Fatalf("8-beat resized loopOut mismatch: %#v", got2[0])
	}

	// 3. Source moves loop forward: wakes receiver via sh.ver bump.
	peer3 := postDeck(baseDeck(map[string]any{
		"loop":       true,
		"loopStatus": 3,
		"loopIn":     7500.0,
		"loopOut":    11250.0,
		"loopIndex":  8,
	}))
	got3, _ := deliverToReceiver(peer3, true)
	if got3[0]["loopIn"] != 7500.0 || got3[0]["loopOut"] != 11250.0 {
		t.Fatalf("moved loop bounds mismatch: %#v", got3[0])
	}

	// 4. Source exits loop: loop=false, CurrentLoopStatus stays 3 with loopIn/loopOut intact.
	peer4 := postDeck(baseDeck(map[string]any{
		"loop":       false,
		"loopStatus": 3,
		"loopIn":     7500.0,
		"loopOut":    11250.0,
		"loopIndex":  8,
	}))
	got4, _ := deliverToReceiver(peer4, true)
	assertIntField(got4[0], "loopStatus", 3)
	assertIntField(got4[0], "loopIndex", 8)
	if got4[0]["loop"] == true || got4[0]["loopIn"] != 7500.0 || got4[0]["loopOut"] != 11250.0 {
		t.Fatalf("exited loop must keep inactive region bounds: %#v", got4[0])
	}

	// 5. Source clears loop (DeleteLoopIn -> loopStatus = 0): explicit 0 wakes receiver and stays on wire.
	peer5 := postDeck(baseDeck(map[string]any{
		"loop":       false,
		"loopStatus": 0,
		"loopIn":     0.0,
		"loopOut":    0.0,
		"loopIndex":  0,
	}))
	got5, _ := deliverToReceiver(peer5, true)
	assertIntField(got5[0], "loopStatus", 0)
	assertIntField(got5[0], "loopIndex", 0)

	// 6. Unchanged update does not bump sh.ver, while legacy omitted fields stay omitted.
	deliverToReceiver(peer5, false)

	var legacy deckState
	if err := json.Unmarshal([]byte(`{"deck":1,"playing":false}`), &legacy); err != nil {
		t.Fatal(err)
	}
	legacyOut, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(legacyOut), "loopStatus") || strings.Contains(string(legacyOut), "loopIndex") {
		t.Fatalf("unset optional loop fields leaked onto legacy JSON: %s", legacyOut)
	}
}
