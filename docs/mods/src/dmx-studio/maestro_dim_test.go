package dmxstudio

import (
	"encoding/json"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

// fakeStage is a Maestro with three fixture groups: Wash with two PARs behind a
// static master dimmer and an LED decoder without one, and a laser with no
// brightness channel at all. It records every attribute write.
type fakeStage struct {
	mu       sync.Mutex
	fixtures map[string][]map[string]any
	writes   int
}

func newFakeStage() *fakeStage {
	par := func() []map[string]any {
		return []map[string]any{
			{"name": "Dimmer", "type": "MASTER_DIMMER", "range": map[string]any{"lowValue": 0.0, "highValue": 1.0}, "staticValue": map[string]any{"value": 255.0}},
			{"name": "Red", "type": "RED"}, {"name": "Green", "type": "GREEN"}, {"name": "Blue", "type": "BLUE"},
		}
	}
	return &fakeStage{fixtures: map[string][]map[string]any{
		"par1": par(), "par2": par(),
		"strip": {{"name": "Red", "type": "RED"}, {"name": "Green", "type": "GREEN"}, {"name": "Blue", "type": "BLUE"}},
		"laser": {{"name": "Modes", "type": "STATIC", "staticValue": map[string]any{"value": 200.0}}, {"name": "Size X", "type": "DIMMER"}},
		"shark": {{"name": "Dimmer", "type": "MASTER_DIMMER", "staticValue": map[string]any{"value": 60.0}}, {"name": "Red", "type": "RED"}},
	}}
}

func (s *fakeStage) serve(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			return
		}
		var req struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &req)
		w.Header().Set("Mcp-Session-Id", "dim")
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var value any = map[string]any{"protocolVersion": "2025-03-26"}
		if req.Method == "tools/call" {
			s.mu.Lock()
			switch req.Params.Name {
			case "get_fixture_groups":
				value = map[string]any{"fixtureGroup": []map[string]any{
					{"name": "Motion", "zone": 1, "enabled": true, "fixtureId": []string{"shark"}},
					{"name": "Wash", "zone": 2, "enabled": true, "fixtureId": []string{"par1", "par2", "strip"}},
					{"name": "Laser", "zone": 3, "enabled": true, "fixtureId": []string{"laser"}},
				}}
			case "get_fixture":
				id := req.Params.Arguments["fixture_id"].(string)
				value = map[string]any{"id": id, "attribute": s.fixtures[id]}
			case "update_fixture_attribute":
				var msg struct {
					FixtureID string         `json:"fixture_id"`
					Index     string         `json:"index"`
					Attribute map[string]any `json:"attribute"`
				}
				json.Unmarshal([]byte(req.Params.Arguments["attr_json"].(string)), &msg)
				i, _ := strconv.Atoi(msg.Index)
				s.fixtures[msg.FixtureID][i] = msg.Attribute
				s.writes++
				value = msg.Attribute
			case "get_active_stage":
				value = map[string]any{"id": "stage-1", "name": "Test"}
			case "export_stage":
				value = map[string]any{"stage": map[string]any{"id": req.Params.Arguments["stage_id"]}}
			}
			s.mu.Unlock()
			text, _ := json.Marshal(value)
			value = map[string]any{"content": []map[string]any{{"type": "text", "text": string(text)}}}
		}
		reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": value})
		w.Header().Set("Content-Type", "application/json")
		w.Write(reply)
	}))
	t.Cleanup(server.Close)
	return server
}

func (s *fakeStage) writeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes
}

func (s *fakeStage) value(id string, index int) any {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.fixtures[id][index]
	if sv, ok := a["staticValue"].(map[string]any); ok {
		return sv["value"]
	}
	if r, ok := a["range"].(map[string]any); ok {
		return r["highValue"]
	}
	return nil
}

func dimMaestro(t *testing.T, stage *fakeStage) (*maestro, string) {
	t.Helper()
	state := t.TempDir()
	m, err := newMaestro(state)
	if err != nil {
		t.Fatal(err)
	}
	host, port := hostPort(t, stage.serve(t).URL)
	m.cfg.Host, m.cfg.MCPPort = host, port
	return m, state
}

func group(m *maestro, zone int) dimGroup {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, g := range m.dim.Groups {
		if g.Zone == zone {
			return g
		}
	}
	return dimGroup{}
}

// Dimming the PARs to 70 % scales their master dimmer and the LED strip's
// colour range, leaves the laser alone, and 100 % restores the Stage exactly.
func TestMaestroDimGroupScalesAndRestores(t *testing.T) {
	stage := newFakeStage()
	m, state := dimMaestro(t, stage)
	if err := m.action("maestroDimRead", map[string]any{}, state); err != nil {
		t.Fatal(err)
	}
	if g := group(m, 2); g.Percent != 100 || g.Fixtures != 3 || g.Skipped != 0 {
		t.Fatalf("wash before = %#v", g)
	}
	if g := group(m, 3); g.Fixtures != 0 || g.Skipped != 1 {
		t.Fatalf("laser = %#v (want no brightness channel)", g)
	}
	// The panel's requests arrive as json.Number, like every helper request.
	if err := m.action("maestroDim", map[string]any{"zone": json.Number("2"), "percent": json.Number("70")}, state); err != nil {
		t.Fatal(err)
	}
	if v := stage.value("par1", 0); v != 179.0 {
		t.Fatalf("par dimmer = %v, want 179 (70 %% of 255)", v)
	}
	for i := 0; i < 3; i++ {
		if v := stage.value("strip", i); v != 0.7 {
			t.Fatalf("strip channel %d range high = %v, want 0.7", i, v)
		}
	}
	if v := stage.value("shark", 0); v != 60.0 {
		t.Fatalf("another group changed: shark dimmer = %v", v)
	}
	if g := group(m, 2); g.Percent != 70 {
		t.Fatalf("wash after = %#v", g)
	}
	// Twice the same step must not compound: 70 % stays 70 % of the baseline.
	if err := m.action("maestroDim", map[string]any{"zone": 2.0, "percent": 70.0}, state); err != nil {
		t.Fatal(err)
	}
	if v := stage.value("par1", 0); v != 179.0 {
		t.Fatalf("repeated 70 %% compounded: %v", v)
	}
	// A restarted helper still knows the baseline.
	m2, err := newMaestro(state)
	if err != nil {
		t.Fatal(err)
	}
	m2.cfg = m.cfg
	if err := m2.action("maestroDim", map[string]any{"zone": 2.0, "percent": 100.0}, state); err != nil {
		t.Fatal(err)
	}
	if v := stage.value("par2", 0); v != 255.0 {
		t.Fatalf("100 %% did not restore the dimmer: %v", v)
	}
	if v := stage.value("strip", 1); v != 1.0 {
		t.Fatalf("100 %% did not restore the strip range: %v", v)
	}
	if backups, _ := filepath.Glob(filepath.Join(state, "stage-backups", "stage-*.json")); len(backups) == 0 {
		t.Fatal("no Stage backup before the first write")
	}
}

func TestMaestroDimRejectsLaserAndBadPercent(t *testing.T) {
	stage := newFakeStage()
	m, state := dimMaestro(t, stage)
	if err := m.action("maestroDim", map[string]any{"zone": 3.0, "percent": 50.0}, state); err == nil {
		t.Fatal("laser group accepted a brightness")
	}
	for _, p := range []float64{0, 4, 101, 50.5} {
		if err := m.action("maestroDim", map[string]any{"zone": 2.0, "percent": p}, state); err == nil {
			t.Fatalf("percent %v accepted", p)
		}
	}
	if n := stage.writeCount(); n != 0 {
		t.Fatalf("%d writes for rejected requests", n)
	}
	if _, err := os.Stat(filepath.Join(state, dimFile)); err == nil {
		t.Fatal("baselines saved without a write")
	}
}

func TestMaestroGlobalBrightnessOSC(t *testing.T) {
	rx := listenOSC(t)
	state := t.TempDir()
	m, err := newMaestro(state)
	if err != nil {
		t.Fatal(err)
	}
	m.cfg.Host, m.cfg.Port = "127.0.0.1", rx.LocalAddr().(*net.UDPAddr).Port
	if err = m.action("maestroGlobal", map[string]any{"percent": 80.0}, state); err != nil {
		t.Fatal(err)
	}
	rx.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 64)
	n, _, err := rx.ReadFromUDP(buf)
	if err != nil {
		t.Fatal(err)
	}
	want := oscFloat("/global/brightness", 0.8)
	if string(buf[:n]) != string(want) {
		t.Fatalf("OSC = %q, want %q", buf[:n], want)
	}
	if got := math.Float32frombits(uint32(want[len(want)-4])<<24 | uint32(want[len(want)-3])<<16 | uint32(want[len(want)-2])<<8 | uint32(want[len(want)-1])); math.Abs(float64(got)-0.8) > 1e-6 {
		t.Fatalf("float argument = %v", got)
	}
	if m.status()["dim"].(dimState).Global != 80 {
		t.Fatal("global brightness not reported")
	}
	status := m.status()
	if got := status["liveMaster"].(*int); got == nil || *got != 80 || status["liveMasterConfirmed"] != false {
		t.Fatal("brightness action did not report the outstanding master request")
	}
}
