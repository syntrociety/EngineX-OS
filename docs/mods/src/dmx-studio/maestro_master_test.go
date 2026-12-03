package dmxstudio

import (
	"context"
	"testing"
	"time"
)

func TestMasterReadFromMCP(t *testing.T) {
	tests := []struct {
		name  string
		reply any
		want  int // -1 when unavailable
	}{
		{"zero", map[string]any{"value": 0}, 0},
		{"rounded", map[string]any{"value": 0.629921257}, 63},
		{"full", map[string]any{"value": 1}, 100},
		{"negative", map[string]any{"value": -0.01}, -1},
		{"over range", map[string]any{"value": 1.01}, -1},
		{"null", map[string]any{"value": nil}, -1},
		{"empty", map[string]any{}, -1},
		{"string", map[string]any{"value": "0.4"}, -1},
		{"missing tool", nil, -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server, calls := fakeMaestroMCP(t, false, func(tools, shows map[string]any) {
				if tc.reply != nil {
					tools["get_brightness"] = tc.reply
				}
			})
			host, port := hostPort(t, server.URL)
			level := readMaster(context.Background(), host, port)
			if (level == nil) != (tc.want < 0) || level != nil && *level != tc.want {
				t.Fatalf("got %v, want %d", level, tc.want)
			}
			if len(*calls) != 1 || (*calls)[0] != "get_brightness" {
				t.Fatalf("unexpected actions: %v", *calls)
			}
		})
	}
}

func TestMasterRequestWaitsForFreshFeedback(t *testing.T) {
	m, err := newMaestro(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old, sent, external := 20, 37, 42
	check := func(want int, confirmed bool) {
		t.Helper()
		status := m.status()
		level := status["liveMaster"].(*int)
		if (level == nil) != (want < 0) || level != nil && *level != want || status["liveMasterConfirmed"] != confirmed {
			t.Fatalf("master %v confirmed %v, want %d %v", level, status["liveMasterConfirmed"], want, confirmed)
		}
	}
	check(-1, false)
	m.master.observe(&old, now.Add(-time.Second))
	check(20, true)
	m.master.request, m.master.requestAt = sent, now
	m.master.observe(&old, now.Add(-time.Millisecond))
	m.master.observe(&old, now.Add(50*time.Millisecond))
	check(37, false)
	m.master.observe(nil, now.Add(100*time.Millisecond))
	check(37, false)
	m.master.observe(&sent, now.Add(200*time.Millisecond))
	check(37, true)
	m.master.observe(&external, now.Add(time.Second))
	check(42, true)
	m.master.observe(nil, now.Add(2*time.Second))
	check(-1, false)
}

func TestStalledMasterFeedbackDoesNotDelayCatalog(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	server, _ := fakeMaestroMCP(t, false, func(tools, shows map[string]any) {
		tools["get_brightness"] = func() any {
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			return map[string]any{"value": 0.35}
		}
	})
	m, err := newMaestro(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.cfg.Host, m.cfg.MCPPort = hostPort(t, server.URL)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); m.watch(stop) }()
	defer func() { close(stop); close(release); <-done }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("no brightness read")
	}
	deadline := time.Now().Add(700 * time.Millisecond)
	for {
		m.mu.Lock()
		reachable := m.catalog.Reachable
		m.mu.Unlock()
		if reachable {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("show catalog blocked by stalled master feedback")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestMasterFeedbackClearedForNewController(t *testing.T) {
	dir := t.TempDir()
	m, err := newMaestro(dir)
	if err != nil {
		t.Fatal(err)
	}
	level := 65
	m.master.observe(&level, time.Now())
	m.dim.Global = 70
	cfg := m.cfg
	cfg.Host = "127.0.0.1"
	if err := m.action("maestroConfigure", map[string]any{"config": cfg}, dir); err != nil {
		t.Fatal(err)
	}
	status := m.status()
	if status["liveMaster"].(*int) != nil || status["liveMasterConfirmed"] != false || m.dim.Global != 0 {
		t.Fatal("new controller inherited the previous controller's brightness")
	}
}
