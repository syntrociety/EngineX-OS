package dmxstudio

import (
	"bytes"
	"fmt"
	"net"
	"testing"
	"time"
)

func TestManualCueUsesSelectedShowWhileDeckIsStopped(t *testing.T) {
	rx, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer rx.Close()
	m, err := newMaestro(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.cfg.Host, m.cfg.Port = "127.0.0.1", rx.LocalAddr().(*net.UDPAddr).Port
	if err := m.action("maestroStart", nil, ""); err != nil {
		t.Fatal(err)
	}
	defer m.stop()

	show := mcpShow{ID: "selected"}
	for i := 1; i <= 130; i++ {
		show.Cues = append(show.Cues, mcpCue{Name: fmt.Sprintf("Cue %d", i)})
	}
	names := summarize(show, nil).cueNames
	if len(names) != 130 || names[129] != "Cue 130" {
		t.Fatalf("selected-show catalogue ends early: %d cue names", len(names))
	}
	m.catalog = maestroCatalog{Reachable: true, Selected: show.ID, CueNames: names}
	f := &Feature{maestro: m}
	choose := func(id string, cue int) error {
		_, err := f.Action(map[string]any{"action": "maestroLive", "control": "cue", "showId": id, "cue": cue})
		return err
	}
	var packet [64]byte
	for i, status := range []string{"stopped", "paused"} {
		cue := 129 + i
		m.catalog.Playing = &catalogPlaying{ShowID: show.ID, Index: 1, Status: status}
		m.observe(nil, time.Now())
		if err := choose(show.ID, cue); err != nil {
			t.Fatal(err)
		}
		m.tick(time.Now())
		rx.SetReadDeadline(time.Now().Add(time.Second))
		n, _, err := rx.ReadFromUDP(packet[:])
		if err != nil || !bytes.Equal(packet[:n], oscCue(cue-1)) || m.manual == nil {
			t.Fatalf("%s: cue command %q, manual=%t, err=%v", status, packet[:n], m.manual != nil, err)
		}
	}
	if choose("previous-show", 1) == nil || choose(show.ID, 131) == nil {
		t.Fatal("accepted a stale pad or a cue outside the selected show")
	}
	rx.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	if n, _, err := rx.ReadFromUDP(packet[:]); err == nil {
		t.Fatalf("unexpected transport command: %q", packet[:n])
	}
}

func TestLiveControllerPacketsAndHoldRelease(t *testing.T) {
	rx, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer rx.Close()
	m, err := newMaestro(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	act := func(control string, body map[string]any) error {
		body["control"] = control
		return m.action("maestroLive", body, "")
	}
	if act("strobe", map[string]any{"on": true}) == nil {
		t.Fatal("accepted strobe with output off")
	}
	m.cfg.Host, m.cfg.Port = "127.0.0.1", rx.LocalAddr().(*net.UDPAddr).Port
	if err := m.action("maestroStart", nil, ""); err != nil {
		t.Fatal(err)
	}
	defer m.stop()
	read := func(want []byte) {
		t.Helper()
		rx.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
		var b [128]byte
		n, _, err := rx.ReadFromUDP(b[:])
		if want == nil && err != nil {
			return
		}
		if err != nil || !bytes.Equal(b[:n], want) {
			t.Fatalf("packet %q, wanted %q: %v", b[:n], want, err)
		}
	}
	for _, tc := range []struct {
		control string
		args    map[string]any
		want    []byte
	}{
		{"cue", map[string]any{"cue": 18}, oscCue(17)},
		{"previous", map[string]any{}, oscMessage("/show/cue/previous")},
		{"next", map[string]any{}, oscMessage("/show/cue/next")},
		{"playPause", map[string]any{}, oscMessage("/show/play_pause")},
		{"master", map[string]any{"percent": 0}, oscFloat("/global/brightness", 0)},
		{"excitement", map[string]any{"zone": 4, "percent": 50}, oscFloat("/live/4/excitement", .5)},
		{"motion/range", map[string]any{"zone": 1, "percent": 100}, oscFloat("/live/1/motion/range", 1)},
		{"smoke", map[string]any{"on": true}, triggerPacket("fog", true)},
		{"smoke", map[string]any{"on": false}, triggerPacket("fog", false)},
	} {
		if err := act(tc.control, tc.args); err != nil {
			t.Fatal(err)
		}
		read(tc.want)
	}
	for _, control := range []string{"strobe", "blackout"} {
		if err := act(control, map[string]any{"on": true}); err != nil {
			t.Fatal(err)
		}
		read(triggerPacket(control, true))
		if err := act(control, map[string]any{"on": true}); err != nil {
			t.Fatal(err)
		}
		read(nil)
		m.tick(time.Now().Add(2 * time.Second))
		read(triggerPacket(control, false))
		if err := act(control, map[string]any{"on": true}); err != nil {
			t.Fatal(err)
		}
		read(triggerPacket(control, true))
		if err := act(control, map[string]any{"on": false}); err != nil {
			t.Fatal(err)
		}
		read(triggerPacket(control, false))
	}
	if act("strobe", map[string]any{"on": 1}) == nil || act("brightness", map[string]any{"zone": 3, "percent": 80}) == nil {
		t.Fatal("invalid mapping accepted")
	}
	read(nil)
}

func TestLiveShowTakeoverSurvivesTrackChangesAndRestart(t *testing.T) {
	state := t.TempDir()
	m, err := newMaestro(state)
	if err != nil {
		t.Fatal(err)
	}
	rx, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer rx.Close()
	m.cfg.Host, m.cfg.Port = "127.0.0.1", rx.LocalAddr().(*net.UDPAddr).Port
	if err = m.action("maestroStart", nil, state); err != nil {
		t.Fatal(err)
	}
	defer m.stop()
	id := "f43c087b-41a2-5f9a-bd8b-8e160835447e"
	m.catalog = maestroCatalog{Reachable: true, Selected: "old", Shows: []catalogShow{{ID: id, Cues: 2}}}
	if err = m.liveAction(map[string]any{"control": "show", "showId": id}); err != nil {
		t.Fatal(err)
	}
	read := func(want []byte) {
		t.Helper()
		rx.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
		var b [160]byte
		n, _, e := rx.ReadFromUDP(b[:])
		if want == nil && e != nil {
			return
		}
		if e != nil || !bytes.Equal(b[:n], want) {
			t.Fatalf("got %q (%v), want %q", b[:n], e, want)
		}
	}
	read(oscMessage("/show", id))
	m.tick(time.Now())
	read(nil)
	m.catalog.Selected = id
	m.catalogAt = time.Now()
	m.tick(time.Now())
	read(oscCue(0))
	m.catalog.Playing = &catalogPlaying{ShowID: id, Index: 1, Status: "playing"}
	m.catalogAt = time.Now()
	m.tick(time.Now())
	m.cfg.Shows["track A"] = "Automatic A"
	m.cfg.Shows["track B"] = "Automatic B"
	for _, key := range []string{"track A", "track B"} {
		now := time.Now()
		m.observe([]deckSnapshot{{Deck: 1, Source: "local", SourceID: "local:1", TrackKey: key, LightTag: key, Playing: true, BPM: 128, Beat: 1}}, now)
		m.follow.markerAt++
		m.boundary = -1 // A phrase-triggered show would otherwise start now.
		m.tick(now)
		if m.takeoverID != id || !m.takeoverAt.IsZero() {
			t.Fatal("lost takeover or unconfirmed")
		}
	}
	read(nil)
	restarted, err := newMaestro(state)
	if err != nil || restarted.takeoverID != id {
		t.Fatal("lost takeover after restart", err)
	}
	if err = m.liveAction(map[string]any{"control": "follow"}); err != nil {
		t.Fatal(err)
	}
	m.tick(time.Now())
	read(oscMessage("/show/name", "Automatic B"))
	// Play only after Maestro reports the newly selected show.
	m.catalog.Selected = "automatic-b"
	m.catalog.Shows = append(m.catalog.Shows, catalogShow{ID: "automatic-b", Name: "Automatic B"})
	now := time.Now().Add(1100 * time.Millisecond)
	m.seen, m.catalogAt = now, now
	m.tick(now)
	read(oscMessage("/show/play"))
	restarted, err = newMaestro(state)
	if err != nil || restarted.takeoverID != "" || m.takeoverID != "" {
		t.Fatal("resume did not release takeover", err)
	}
}
