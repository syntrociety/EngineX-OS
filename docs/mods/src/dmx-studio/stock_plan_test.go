package dmxstudio

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStockR2DedicatedPlanHandoff(t *testing.T) {
	eleven := &trackPlan{ShowID: "f43c087b-41a2-5f9a-bd8b-8e160835447e", DurationMS: 384390, Titles: []string{"Eleven (Original Mix)", "26. Aalson - Eleven (Original Mix).mp3"}, Markers: []planMarker{{0, "opening-11"}}}
	energy := &trackPlan{ShowID: "81c4102a-486d-50cc-9bcc-197ba5da9760", DurationMS: 515760, Titles: []string{"Café Del Mar (Tale Of Us Renaissance Remix)", "Energy_52-Cafe_del_Mar-Tale_Of_Us_Renaissance_Remix-79070025.mp3"}, Markers: []planMarker{{0, "opening-52"}, {20000, "drop-52"}}}
	m, _ := newMaestro(t.TempDir())
	tag := func(p *trackPlan) string { return strings.ReplaceAll(p.ShowID, "-", "") }
	m.plans = map[string]*trackPlan{tag(eleven): eleven, tag(energy): energy}
	m.catalog = maestroCatalog{Reachable: true, Selected: eleven.ShowID, Shows: []catalogShow{
		{ID: eleven.ShowID, holdCues: map[string]int{"opening-11": 3}, allHold: true},
		{ID: energy.ShowID, holdCues: map[string]int{"opening-52": 0, "drop-52": 6}, allHold: true},
	}}
	rx, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer rx.Close()
	m.cfg.Host, m.cfg.Port = "127.0.0.1", rx.LocalAddr().(*net.UDPAddr).Port
	if err := m.action("maestroStart", nil, ""); err != nil {
		t.Fatal(err)
	}
	defer m.stop()
	f, err := NewFeature(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.maestro = m
	var mu sync.Mutex
	var clock deckSnapshot
	var row stockShadowDeck
	var age int64
	var dup bool
	var debugGets int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now().UnixMilli()
		switch r.URL.Path {
		case "/v1/enginex/clock":
			c := clock
			c.At = now
			json.NewEncoder(w).Encode(map[string]any{"clockApi": true, "decks": []deckSnapshot{c}})
		case "/v1/enginex/debug/shadow":
			debugGets++
			x := row
			x.At = now - age
			x.AgeMS = &age
			rows := []stockShadowDeck{x}
			if dup {
				rows = append(rows, x)
			}
			s := stockShadow{OwnAge: &age}
			if clock.Source == "local" {
				s.Own = rows
			} else {
				s.Peers = rows
			}
			json.NewEncoder(w).Encode(s)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	f.webUIURL = srv.URL
	load := func(source, id string, deck int, p *trackPlan, key string, pos float64) {
		mu.Lock()
		defer mu.Unlock()
		clock = deckSnapshot{Source: source, SourceID: id, Deck: deck, BPM: 125, Playing: true, PositionMS: pos}
		age, dup = 0, false
		row = stockShadowDeck{Deck: deck, Link: "owner", IP: "192.0.2.1", Key: key, Name: p.Titles[1], Net: "net://usb-player/USB 1/" + p.Titles[1], Title: p.Titles[0], DurationMS: float64(p.DurationMS), PositionMS: &pos, Playing: true}
	}
	poll := func(want []byte) {
		t.Helper()
		f.pollClockOnce()
		m.tick(time.Now())
		var buf [128]byte
		rx.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
		n, _, e := rx.ReadFromUDP(buf[:])
		if want == nil && e != nil {
			return
		}
		if e != nil || !bytes.Equal(buf[:n], want) {
			t.Fatalf("got %q, want %q (%v), follow=%+v", buf[:n], want, e, m.follow)
		}
	}
	load("local", "local:1", 1, eleven, "own-11", 500)
	poll(nil)
	poll(oscCue(3))
	// The peer reads the sending player's USB over Engine Link, so only Net
	// identifies the loaded file. The two samples also have to agree on position.
	load("peer", "peer:owner:1", 1, energy, "", 22415)
	poll(nil)
	poll(oscMessage("/show", energy.ShowID))
	m.catalog.Selected = energy.ShowID
	poll(oscCue(6))
	if m.decks[0].LightTag != "" || m.decks[0].PlanTag != tag(energy) {
		t.Fatalf("inferred plan reported as a tag: %+v", m.decks[0])
	}
	for _, tc := range []struct {
		name   string
		change func()
	}{
		{"stale", func() { row.Stale = true }}, {"old", func() { age = 2000 }}, {"load", func() { row.SongLoad = true }}, {"cue", func() { row.Cue = true }}, {"eject", func() { row.Key = ""; row.Net = "" }},
		{"seek race", func() { clock.PositionMS += 10000 }}, {"duplicate", func() { dup = true }}, {"other peer", func() { row.Link = "other" }},
		{"stale title", func() { row.Title = eleven.Titles[0] }}, {"other recording", func() { row.Net = "net://usb-player/USB/Another remix.mp3" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			load("peer", "peer:owner:1", 1, energy, "new-52", 500)
			mu.Lock()
			tc.change()
			mu.Unlock()
			poll(nil)
			poll(nil)
			if f.stockPlan.confirmed || m.follow.show.target != "" {
				t.Fatal("unverified source admitted")
			}
		})
	}
	// A rich clock remains authoritative, even with misleading shadow data.
	load("peer", "peer:owner:1", 1, eleven, "shadow-11", 500)
	mu.Lock()
	clock.TrackKey = "real-gateway-key"
	clock.Title = energy.Titles[0]
	clock.LightTag = tag(energy)
	before := debugGets
	mu.Unlock()
	poll(oscCue(0))
	mu.Lock()
	reads := debugGets - before
	mu.Unlock()
	if reads != 0 || m.decks[0].TrackKey != "real-gateway-key" || m.decks[0].PlanTag != "" {
		t.Fatal("rich gateway identity overwritten")
	}
}

func TestStockPlanRequiresUnambiguousRecording(t *testing.T) {
	p := &trackPlan{Titles: []string{"An exact mix", "Actual recording.flac"}, DurationMS: 210500}
	plans := map[string]*trackPlan{"a": p}
	row := stockShadowDeck{Title: p.Titles[0], DurationMS: 210500}
	if tag, _ := row.matchPlan(plans, ""); tag != "a" {
		t.Fatal("exact title and duration did not match")
	}
	row.DurationMS--
	if tag, _ := row.matchPlan(plans, ""); tag != "" {
		t.Fatal("accepted different duration by title")
	}
	plans["b"] = p
	if tag, _ := row.matchPlan(plans, p.Titles[1]); tag != "" {
		t.Fatal("ambiguous plan admitted")
	}
}
