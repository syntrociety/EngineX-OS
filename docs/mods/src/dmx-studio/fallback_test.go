package dmxstudio

import (
	"bytes"
	"testing"
	"time"
)

func TestUntaggedFallbackHandoff(t *testing.T) {
	m, _ := newMaestro(t.TempDir())
	m.cfg.FallbackShow = testShow
	m.catalog = maestroCatalog{Reachable: true, Selected: "previous", Shows: []catalogShow{{ID: testShow}}}
	now := time.Now()
	d := deckSnapshot{Deck: 4, Source: "peer", SourceID: "peer:4", Playing: true, BPM: 124, Title: "Linked track"}
	step := func(expected []byte) {
		t.Helper()
		for i := 0; i < 5; i++ {
			now = now.Add(250 * time.Millisecond)
			m.observe([]deckSnapshot{d}, now)
		}
		if m.fallback.since.IsZero() {
			if expected != nil {
				t.Fatal("no fallback")
			}
			return
		}
		m.catalogAt = now
		got := m.fallbackPackets(now)
		if expected == nil && len(got) == 0 {
			return
		}
		if len(got) != 1 || !bytes.Equal(got[0], expected) {
			t.Fatalf("got %q want %q", got, expected)
		}
	}
	d.Playing = false
	step(nil)
	d.Playing, d.Cue = true, true
	step(nil)
	d.Cue = false
	step(oscMessage("/show", testShow)) // network-loaded track has a title and no key
	m.catalog.Selected = testShow
	step(oscMessage("/show/play"))
	m.catalog.Playing = &catalogPlaying{ShowID: testShow, Status: "playing", CueID: "manual-cue"}
	step(nil)
	d.Title = "Next untagged track"
	step(nil)
	d.LightTag, d.TrackKey = "warmup", "file"
	m.cfg.Shows = map[string]string{"warmup": "Warm"}
	step(nil)
	if m.next.target != "Warm" {
		t.Fatal("tag lost precedence")
	}
	d.Deck, d.Source, d.SourceID = 1, "local", "local:1"
	d.LightTag = ""
	m.catalog.Selected = "Warm"
	step(oscMessage("/show", testShow))
	d.Stale = true
	step(nil)
	d.Stale = false
	d.TrackKey, d.Title = "", ""
	step(nil)
}
