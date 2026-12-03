package dmxstudio

import (
	"bytes"
	"net"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/docs/mods/src/modkit"
)

func TestMaestroStatusReportsRunningBuildVersion(t *testing.T) {
	state := t.TempDir()
	if err := modkit.SaveJSON(filepath.Join(state, "maestro.json"), map[string]any{"version": "99.99.99"}); err != nil {
		t.Fatal(err)
	}
	f, err := NewFeature(state)
	if err != nil {
		t.Fatal(err)
	}
	status, err := f.Status()
	if err != nil {
		t.Fatal(err)
	}
	if got := status.(map[string]any)["maestro"].(map[string]any)["version"]; got != maestroModVersion {
		t.Fatalf("status version = %v, want running helper's build version %q", got, maestroModVersion)
	}
}

func TestMaestroShowIDTag(t *testing.T) {
	const tag = "3c8ff84c026e4e44a9e1869fa9ae35d7"
	cfg := maestroSettings{Shows: map[string]string{}}
	want := maestroShow{"/show", "3c8ff84c-026e-4e44-a9e1-869fa9ae35d7"}
	if got := cfg.showForTag(tag); got != want {
		t.Fatalf("show = %#v, want %#v", got, want)
	}
	cfg.Shows[tag] = "Explicit"
	if got := cfg.showForTag(tag); got != (maestroShow{"/show/name", "Explicit"}) {
		t.Fatalf("mapping was ignored: %#v", got)
	}
	if got := cfg.showForTag("unmapped"); got != (maestroShow{}) {
		t.Fatalf("unexpected show: %#v", got)
	}
}

func TestMaestroOSCStartupPreference(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config map[string]any
		want   bool
	}{
		{"legacy settings", map[string]any{"host": "127.0.0.1"}, defaultMaestroAutoStart == "on"},
		{"enabled", map[string]any{"host": "127.0.0.1", "autoStart": true}, true},
		{"disabled", map[string]any{"host": "127.0.0.1", "autoStart": false}, false},
		{"no destination", map[string]any{"autoStart": true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			if err := modkit.SaveJSON(filepath.Join(state, "maestro.json"), tc.config); err != nil {
				t.Fatal(err)
			}
			m, err := newMaestro(state)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(m.stop)
			now := time.Now()
			m.tick(now)
			if got := m.status()["armed"]; got != tc.want {
				t.Fatalf("armed = %v, want %v", got, tc.want)
			}
			if !tc.want {
				return
			}
			if err := m.action("maestroStop", nil, state); err != nil {
				t.Fatal(err)
			}
			m.tick(now.Add(3 * maestroRetryDelay))
			if status := m.status(); status["armed"] != false || status["starting"] != false {
				t.Fatal("manual stop did not cancel OSC for this session")
			}
			restarted, err := newMaestro(state)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(restarted.stop)
			restarted.tick(time.Now())
			if restarted.status()["armed"] != true {
				t.Fatal("restart did not honor the saved preference")
			}
		})
	}
}

func TestMaestroOSCStartupDoesNotSendWhilePaused(t *testing.T) {
	rx, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer rx.Close()
	state := t.TempDir()
	cfg := map[string]any{"host": "127.0.0.1", "port": rx.LocalAddr().(*net.UDPAddr).Port, "autoStart": true,
		"shows": map[string]string{"peak": "Peak"}}
	if err := modkit.SaveJSON(filepath.Join(state, "maestro.json"), cfg); err != nil {
		t.Fatal(err)
	}
	m, err := newMaestro(state)
	if err != nil {
		t.Fatal(err)
	}
	defer m.stop()
	now := time.Now()
	d := deckSnapshot{Deck: 1, Source: "local", SourceID: "local:1", TrackKey: "song", LightTag: "peak", BPM: 120}
	m.observe([]deckSnapshot{d}, now)
	m.tick(now)
	if m.status()["armed"] != true {
		t.Fatal("OSC did not arm")
	}
	rx.SetReadDeadline(time.Now().Add(30 * time.Millisecond))
	if n, _, _ := rx.ReadFromUDP(make([]byte, 256)); n > 0 {
		t.Fatal("auto-start sent OSC for a paused deck")
	}
}

func TestMaestroLiveClockToOSC(t *testing.T) {
	rx, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer rx.Close()
	state := t.TempDir()
	m, err := newMaestro(state)
	if err != nil {
		t.Fatal(err)
	}
	m.cfg.Host = "127.0.0.1"
	m.cfg.Port = rx.LocalAddr().(*net.UDPAddr).Port
	m.cfg.Shows["peak"] = "Peak"
	m.cfg.Phrase = 16
	if err = m.action("maestroStart", nil, state); err != nil {
		t.Fatal(err)
	}
	defer m.stop()
	start := time.Now()
	d := deckSnapshot{Deck: 1, Source: "peer", SourceID: "peer:B:1", TrackKey: "song", LightTag: "peak", BPM: 120, Playing: true, Master: true}
	for i := 0; i <= 160; i++ {
		at := start.Add(time.Duration(i) * 100 * time.Millisecond)
		d.Beat = float64(i%20) / 5
		d.PositionMS = float64(100 * i)
		m.observe([]deckSnapshot{d}, at)
		m.tick(at)
	}
	for _, want := range [][]byte{[]byte("/show/name\x00\x00,s\x00\x00Peak\x00\x00\x00\x00"), []byte("/show/play\x00\x00,\x00\x00\x00")} {
		rx.SetReadDeadline(time.Now().Add(time.Second))
		var buf [256]byte
		n, _, err := rx.ReadFromUDP(buf[:])
		if err != nil || !bytes.Equal(buf[:n], want) {
			t.Fatalf("OSC = %q, %v, want %q", buf[:n], err, want)
		}
	}
	rx.SetReadDeadline(time.Now().Add(30 * time.Millisecond))
	if n, _, _ := rx.ReadFromUDP(make([]byte, 256)); n > 0 {
		t.Fatal("same show restarted")
	}
}
func TestMaestroXoneSelection(t *testing.T) {
	m, err := newMaestro(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := deckSnapshot{Deck: 1, Source: "local", SourceID: "local:1", BPM: 128, Playing: true}
	b := a
	b.Source = "peer"
	b.SourceID = "peer:B:1"
	pair := []deckSnapshot{a, b}
	if m.selectDeck(pair) != nil {
		t.Fatal("ambiguous lead")
	}
	pair[0].Master = true
	if m.selectDeck(pair) != &pair[0] {
		t.Fatal("expected master")
	}
	m.cfg.Device = "/dev/snd/midiC1D0"
	m.midi.open = true
	m.midi.local = 0
	m.midi.peer = 100
	if m.selectDeck(pair) != &pair[1] {
		t.Fatal("peer fader open")
	}
	pair[1].Cue = true
	if m.selectDeck(pair) != nil {
		t.Fatal("preview and closed fader")
	}
	pair[1].Cue = false
	m.cfg.Cross = "local-X"
	m.midi.local = 127
	m.midi.peer = 127
	m.midi.cross = 127
	if m.selectDeck(pair) != &pair[1] {
		t.Fatal("crossfader Y")
	}
	m.midi.open = false
	if m.selectDeck(pair) != &pair[0] {
		t.Fatal("MIDI disconnect did not restore deck clock")
	}
}
func TestMaestroXoneFourPairedDecks(t *testing.T) {
	m, err := newMaestro(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.cfg.Device = "/dev/snd/midiC1D0"
	m.cfg.DeckCC = []int{0, 1, 2, 3}
	m.midi.open = true
	decks := []deckSnapshot{
		{Deck: 1, Source: "local", SourceID: "local:1", BPM: 124, Playing: true, Master: true},
		{Deck: 2, Source: "peer", SourceID: "peer:right:2", BPM: 124, Playing: true},
		{Deck: 3, Source: "local", SourceID: "local:3", BPM: 124, Playing: true},
		{Deck: 4, Source: "peer", SourceID: "peer:right:4", BPM: 124, Playing: true},
	}
	if m.midi.ready(m.cfg) || m.selectDeck(decks) != &decks[0] {
		t.Fatal("awaiting initial fader positions should use the deck clock")
	}
	for _, cc := range m.cfg.DeckCC {
		m.midi.levels[cc] = 0
	}
	if !m.midi.ready(m.cfg) || m.selectDeck(decks) != nil {
		t.Fatal("all four faders are closed")
	}
	for i, cc := range m.cfg.DeckCC {
		m.midi.levels[cc] = 127
		if m.selectDeck(decks) != &decks[i] {
			t.Fatalf("CC %d should select deck %d", cc, decks[i].Deck)
		}
		m.midi.levels[cc] = 0
	}
	m.midi.levels[0], m.midi.levels[3] = 60, 100
	if m.selectDeck(decks) != &decks[3] {
		t.Fatal("a clearly louder fader should override the master")
	}
	decks[3].Cue = true
	if m.selectDeck(decks) != &decks[0] {
		t.Fatal("a held cue should leave the other playing deck selected")
	}
	decks[3].Cue = false
	conflict := append(decks, deckSnapshot{Deck: 4, Source: "peer", SourceID: "peer:other:4"})
	if m.selectDeck(conflict) != &conflict[0] {
		t.Fatal("a duplicate clock deck number should not take over")
	}
	m.midi.reset()
	if m.midi.ready(m.cfg) || m.selectDeck(decks) != &decks[0] {
		t.Fatal("disconnect should clear all fader positions")
	}
	for _, invalid := range [][]int{{0, 1}, {0, 1, 1, 3}, {0, 1, 2, 128}} {
		m.cfg.DeckCC = invalid
		if m.cfg.validate() == nil {
			t.Fatalf("accepted invalid CCs %v", invalid)
		}
	}
}

func TestMixerRunningStatus(t *testing.T) {
	var parser ccParser
	var values [][3]int
	for _, b := range []byte{0xbf, 0, 64, 1, 0xf8, 127, 0x90, 0, 1, 5, 6, 0xbf, 5, 12} {
		parser.feed(b, func(ch, cc, v int) { values = append(values, [3]int{ch, cc, v}) })
	}
	if len(values) != 3 || values[0] != [3]int{16, 0, 64} || values[1] != [3]int{16, 1, 127} || values[2] != [3]int{16, 5, 12} {
		t.Fatalf("CCs: %v", values)
	}
}

func TestMixerReadsChannelFadersUntilDisconnect(t *testing.T) {
	path := filepath.Join(t.TempDir(), "midi-in")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	writer, err := syscall.Open(path, syscall.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	cfg := maestroSettings{Device: path, Channel: 16, LocalCC: 0, PeerCC: 1, Cross: "local-X", CrossCC: 5}
	var input mixerInput
	input.reset()
	defer input.close()
	now := time.Now()
	input.poll(cfg, now)
	if _, err = syscall.Write(writer, []byte{0xb0, 0, 42, 0xbf, 0, 127, 1, 64, 5, 0}); err != nil {
		syscall.Close(writer)
		t.Fatal(err)
	}
	input.poll(cfg, now)
	syscall.Close(writer)
	if !input.ready(cfg) || input.local != 127 || input.peer != 64 || input.cross != 0 || input.last != "CH 16 · CC 5 · 0" {
		t.Fatalf("received %+v", input)
	}
	input.poll(cfg, now)
	if input.ready(cfg) || input.open || input.peer != -1 {
		t.Fatal("stale fader positions after disconnect")
	}
}

// driveClock feeds a 120 BPM deck in 100 ms steps (0.2 beats each) from step
// from up to and including step to, like the live clock does.
func driveClock(m *maestro, d deckSnapshot, start time.Time, from, to int) {
	for i := from; i <= to; i++ {
		at := start.Add(time.Duration(i) * 100 * time.Millisecond)
		d.Beat = float64(i%20) / 5
		d.PositionMS = float64(100 * i)
		m.observe([]deckSnapshot{d}, at)
		m.tick(at)
	}
}

func listenOSC(t *testing.T) *net.UDPConn {
	t.Helper()
	rx, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rx.Close() })
	return rx
}

func received(rx *net.UDPConn) bool {
	rx.SetReadDeadline(time.Now().Add(30 * time.Millisecond))
	n, _, _ := rx.ReadFromUDP(make([]byte, 256))
	return n > 0
}

// The show is sent ahead of the phrase boundary by the lead time, so Maestro
// has started it when the boundary arrives. A zero lead keeps the old timing.
func TestMaestroLeadSendsBeforePhraseBoundary(t *testing.T) {
	for _, c := range []struct {
		lead       int
		quiet, hit int // last step without a send, first step with one
	}{
		{lead: 0, quiet: 79, hit: 81},   // boundary at beat 16 = step 80
		{lead: 600, quiet: 73, hit: 75}, // 600 ms = 1.2 beats early: beat 14.8 = step 74
	} {
		rx := listenOSC(t)
		state := t.TempDir()
		m, err := newMaestro(state)
		if err != nil {
			t.Fatal(err)
		}
		m.cfg.Host = "127.0.0.1"
		m.cfg.Port = rx.LocalAddr().(*net.UDPAddr).Port
		m.cfg.Shows["peak"] = "Peak"
		m.cfg.Phrase = 16
		m.cfg.LeadMS = c.lead
		if err = m.action("maestroStart", nil, state); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		d := deckSnapshot{Deck: 1, Source: "local", SourceID: "local:1", TrackKey: "song", LightTag: "peak", BPM: 120, Playing: true, Master: true}
		driveClock(m, d, start, 0, c.quiet)
		if received(rx) {
			t.Fatalf("lead %d ms: sent before step %d", c.lead, c.quiet+1)
		}
		driveClock(m, d, start, c.quiet+1, c.hit)
		if !received(rx) {
			t.Fatalf("lead %d ms: nothing sent by step %d", c.lead, c.hit)
		}
		m.stop()
	}
}

// After a restart of the helper, a saved address is not enough to send:
// OSC stays off until someone presses Schakel OSC in.
func TestMaestroStartsPausedAfterRestart(t *testing.T) {
	rx := listenOSC(t)
	state := t.TempDir()
	cfg := maestroSettings{Host: "127.0.0.1", Port: rx.LocalAddr().(*net.UDPAddr).Port, Phrase: 16, Channel: 16, PeerCC: 1, CrossCC: 5,
		LeadMS: 300, Shows: map[string]string{"peak": "Peak"}}
	if err := modkit.SaveJSON(filepath.Join(state, "maestro.json"), cfg); err != nil {
		t.Fatal(err)
	}
	m, err := newMaestro(state)
	if err != nil {
		t.Fatal(err)
	}
	if m.fault != "" || m.cfg.Host != "127.0.0.1" {
		t.Fatalf("saved config not loaded: %q %#v", m.fault, m.cfg)
	}
	d := deckSnapshot{Deck: 1, Source: "local", SourceID: "local:1", TrackKey: "song", LightTag: "peak", BPM: 120, Playing: true, Master: true}
	driveClock(m, d, time.Now(), 0, 200)
	if received(rx) || m.status()["armed"] != false {
		t.Fatal("helper sent OSC before OSC was switched on")
	}
}

func TestMaestroSettingsLead(t *testing.T) {
	m, err := newMaestro(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if m.cfg.LeadMS != 300 {
		t.Fatalf("default lead = %d", m.cfg.LeadMS)
	}
	cfg := m.cfg
	for _, lead := range []int{0, 300, 1000} {
		cfg.LeadMS = lead
		if err := cfg.validate(); err != nil {
			t.Fatalf("lead %d rejected: %v", lead, err)
		}
	}
	for _, lead := range []int{-1, 1001} {
		cfg.LeadMS = lead
		if cfg.validate() == nil {
			t.Fatalf("lead %d accepted", lead)
		}
	}
}
