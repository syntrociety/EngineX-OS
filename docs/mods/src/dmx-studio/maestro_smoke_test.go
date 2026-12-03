package dmxstudio

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"
)

func TestSmokeFeedbackDoesNotBreakCatalog(t *testing.T) {
	tests := []struct {
		name      string
		reply     any
		known, on bool
	}{
		{"on", map[string]any{"fogActive": true}, true, true},
		{"off", map[string]any{"fogActive": false}, true, false},
		{"omitted proto default", map[string]any{"strobeAllowed": true}, true, false},
		{"null body", nil, false, false},
		{"bad field", map[string]any{"fogActive": "true"}, false, false},
		{"null field", map[string]any{"fogActive": nil}, false, false},
		{"missing tool", nil, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := fakeMaestroMCP(t, false, func(tools, shows map[string]any) {
				if tc.name != "missing tool" {
					tools["triggers_get_state"] = tc.reply
				}
			})
			host, port := hostPort(t, server.URL)
			c, err := readCatalog(context.Background(), host, port, map[string]catalogShow{}, false)
			if err != nil || c.Playing == nil || !c.Reachable || (c.smokeOn != nil) != tc.known || tc.known && *c.smokeOn != tc.on {
				t.Fatalf("catalog playing=%v, fog=%v, err=%v", c.Playing, c.smokeOn, err)
			}
		})
	}
}

func TestSmokeRequestsAndExternalChanges(t *testing.T) {
	rx, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer rx.Close()
	m, err := newMaestro(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &Feature{maestro: m}
	send := func(on bool) (any, error) {
		return f.Action(map[string]any{"action": "maestroLive", "control": "smoke", "on": on})
	}
	state := func(at time.Time, known, on, confirmed bool) {
		t.Helper()
		got, ok := m.smoke.status(at)
		if (got != nil) != known || ok != confirmed || known && *got != on {
			t.Fatalf("fog %v (confirmed %v), wanted known=%t on=%t confirmed=%t", got, ok, known, on, confirmed)
		}
	}
	read := func(want []byte) {
		t.Helper()
		rx.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
		var b [64]byte
		n, _, err := rx.ReadFromUDP(b[:])
		if err != nil && want == nil {
			return
		}
		if err != nil || !bytes.Equal(b[:n], want) {
			t.Fatalf("packet %q, want %q; err=%v", b[:n], want, err)
		}
	}
	now := time.Now()
	state(now, false, false, false)
	if _, err := send(true); err == nil || m.smoke.revision != 0 {
		t.Fatal("failed send changed the state")
	}
	m.cfg.Host, m.cfg.Port = "127.0.0.1", rx.LocalAddr().(*net.UDPAddr).Port
	if err := m.action("maestroStart", nil, ""); err != nil {
		t.Fatal(err)
	}
	defer m.stop()
	on, off := true, false
	m.smoke.observe(&on, now)
	state(now, true, true, true)
	read(nil) // observing an external trigger never actuates it
	for i, desired := range []bool{false, true, false, false, true} {
		result, err := send(desired)
		if err != nil || result.(map[string]any)["smokeRevision"] != uint64(i+1) {
			t.Fatalf("action ack %v, %v", result, err)
		}
		read(triggerPacket("fog", desired))
		state(time.Now(), true, desired, false)
	}
	sent := m.smoke.requestAt
	m.smoke.observe(&off, sent.Add(-time.Millisecond))
	m.smoke.observe(&off, sent.Add(50*time.Millisecond))
	state(sent, true, true, false)
	m.smoke.observe(&on, sent.Add(100*time.Millisecond))
	state(sent.Add(time.Second), true, true, true)
	m.smoke.observe(&off, sent.Add(time.Second))
	state(sent.Add(time.Second), true, false, true)
	m.smoke.observe(&on, sent.Add(2*time.Second))
	state(sent.Add(9*time.Second), false, false, false)
	m.smoke.observe(nil, sent.Add(10*time.Second))
	state(sent.Add(10*time.Second), false, false, false)
	m.stop()
	read(nil) // the external controller now owns the effect
	if err := m.action("maestroStart", nil, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := send(true); err != nil {
		t.Fatal(err)
	}
	read(triggerPacket("fog", true))
	m.stop()
	read(triggerPacket("fog", false))
	state(time.Now(), true, false, false)
}
