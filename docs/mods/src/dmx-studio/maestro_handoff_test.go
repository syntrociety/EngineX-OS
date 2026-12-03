package dmxstudio

import (
	"context"
	"net"
	"slices"
	"testing"
	"time"
)

const handoffShow = "11111111-2222-4333-8444-555555555555"

func handoffSender(t *testing.T) (*maestro, *net.UDPConn, string) {
	t.Helper()
	dir := t.TempDir()
	m, err := newMaestro(dir)
	if err != nil {
		t.Fatal(err)
	}
	rx := listenOSC(t)
	m.cfg.Host = "127.0.0.1"
	m.cfg.Port = rx.LocalAddr().(*net.UDPAddr).Port
	if err = m.action("maestroStart", nil, dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.stop)
	m.catalog = maestroCatalog{Reachable: true, Selected: "previous", Shows: []catalogShow{{ID: handoffShow, Cues: 2, firstCueTimed: true}}}
	return m, rx, dir
}

func TestHandoffUnconfirmedTakeover(t *testing.T) {
	m, _, dir := handoffSender(t)
	m.last = maestroShow{"/show", "previous"}
	if err := m.chooseLiveShow(handoffShow); err != nil {
		t.Fatal(err)
	}
	m.tick(m.takeoverAt.Add(11 * time.Second))
	if m.takeoverError == "" || m.last.target != "" {
		t.Fatal("expected timeout")
	}
	restarted, err := newMaestro(dir)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.takeoverID != "" {
		t.Fatal("show never confirmed; manual lock still active after restart")
	}
}

func TestHandoffFastFirstCue(t *testing.T) {
	m, _, _ := handoffSender(t)
	if err := m.chooseLiveShow(handoffShow); err != nil {
		t.Fatal(err)
	}
	now := m.takeoverAt.Add(time.Millisecond)
	m.catalog.Selected = handoffShow
	m.catalogAt = now
	m.tick(now)
	if m.takeoverCueAt.IsZero() {
		t.Fatal("did not send first cue")
	}
	m.catalog.Playing = &catalogPlaying{ShowID: handoffShow, Index: 2, Status: "playing"}
	m.catalogAt = now.Add(time.Second)
	m.tick(m.catalogAt)
	m.tick(now.Add(11 * time.Second))
	if m.takeoverError != "" {
		t.Fatal("correct show playing cue 2; reported:", m.takeoverError)
	}
}

func TestHandoffOldCatalogueAfterEndpointChange(t *testing.T) {
	m, _, dir := handoffSender(t)
	m.catalog.Selected = handoffShow
	m.catalog.CueNames = []string{"Intro", "Finale"}
	m.stop()
	newRx := listenOSC(t)
	cfg := m.cfg
	cfg.Port = newRx.LocalAddr().(*net.UDPAddr).Port
	cfg.MCPPort++
	if err := m.action("maestroConfigure", map[string]any{"config": cfg}, dir); err != nil {
		t.Fatal(err)
	}
	if err := m.action("maestroStart", nil, dir); err != nil {
		t.Fatal(err)
	}
	err := m.liveAction(map[string]any{"control": "cue", "showId": handoffShow, "cue": 2})
	if err == nil || received(newRx) {
		t.Fatal("previous controller's cue accepted before feedback from the new controller")
	}
}

func TestHandoffAutomaticShowWithoutAck(t *testing.T) {
	m, rx, _ := handoffSender(t)
	m.cfg.Shows["peak"] = "New show"
	m.cfg.Phrase = 16
	m.cfg.LeadMS = 0
	start := time.Now()
	d := deckSnapshot{Deck: 1, Source: "local", SourceID: "local:1", TrackKey: "song", LightTag: "peak", BPM: 120, Playing: true, Master: true}
	driveClock(m, d, start, 0, 81)
	if !received(rx) || received(rx) {
		t.Fatal("expected only the show selection before acknowledgement")
	}
	m.catalog.Playing = &catalogPlaying{ShowID: "previous", Status: "playing"}
	m.catalogAt = start.Add(9 * time.Second)
	driveClock(m, d, start, 82, 250)
	if !received(rx) {
		t.Fatal("old show still reported as playing; no correction at subsequent phrase boundaries")
	}
}

func TestHandoffOneUnavailableUnselectedShow(t *testing.T) {
	srv, _ := fakeMaestroMCP(t, false, func(_ map[string]any, shows map[string]any) { delete(shows, "a") })
	defer srv.Close()
	host, port := hostPort(t, srv.URL)
	c, err := readCatalog(context.Background(), host, port, map[string]catalogShow{}, true)
	if err != nil || !c.Reachable || c.Selected != "b" || len(c.Shows) != 2 || c.Shows[0].Cues != 0 || c.Shows[1].Cues != 3 {
		t.Fatalf("unselected show a unreadable, healthy selected show b missing; entire catalogue unavailable: %v", err)
	}
}

func TestFavoriteShowsAreLocalToController(t *testing.T) {
	m, rx, dir := handoffSender(t)
	key := m.cfg.controllerKey()
	req := map[string]any{"control": "favorite", "controller": key, "showId": handoffShow, "on": true}
	for i := 0; i < 2; i++ {
		if err := m.action("maestroLive", req, dir); err != nil {
			t.Fatal(err)
		}
	}
	if received(rx) || m.pendingShow != "" || m.takeoverID != "" {
		t.Fatal("editing favorites affected the lights")
	}
	m, err := newMaestro(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.favorites[key], []string{handoffShow}) {
		t.Fatal("favorite missing or duplicated after restart")
	}
	if len(m.favorites[m.cfg.controllerKey()]) != 0 {
		t.Fatal("favorites leaked to another controller")
	}
	m.catalog = maestroCatalog{Reachable: true, Shows: []catalogShow{{ID: handoffShow}}}
	if err = m.liveAction(req); err == nil {
		t.Fatal("stale controller accepted")
	}
	m.cfg.Host = "127.0.0.1"
	m.cfg.Port = rx.LocalAddr().(*net.UDPAddr).Port
	req["on"] = false
	if err = m.liveAction(req); err != nil {
		t.Fatal(err)
	}
	reopened, err := newMaestro(dir)
	if err != nil || len(reopened.favorites[key]) != 0 {
		t.Fatalf("unpin was not persisted: %v", err)
	}
}

func TestHandoffRecoversAfterRepeatedPacketLoss(t *testing.T) {
	m, _, _ := handoffSender(t)
	now := time.Now()
	target := maestroShow{"/show", handoffShow}
	m.tagRequest = tagPlayback{target: target, attempts: 6, sent: now}
	m.catalogAt = now
	if packet := m.tagPacket(now.Add(time.Second)); packet != nil {
		t.Fatal("retry storm")
	}
	later := now.Add(10 * time.Second)
	m.catalogAt = later
	if !slices.Equal(m.tagPacket(later), oscMessage("/show", handoffShow)) {
		t.Fatal("stopped retrying the active track")
	}
	m.catalog.Selected = handoffShow
	m.catalog.Playing = &catalogPlaying{ShowID: handoffShow, Status: "playing"}
	if packet := m.tagPacket(later); packet != nil || m.tagRequest.target.target != "" || m.fault != "" {
		t.Fatal("did not confirm recovery")
	}
}
