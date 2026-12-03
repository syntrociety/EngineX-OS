// Brightness per fixture group, set live from the deck when the floor says the
// lights are too bright. Maestro drives a fixture's colour channels; its master
// dimmer is a static channel whose value scales all of it, in every show and
// cue. The helper scales that value, or for a fixture without a master dimmer
// the output range of its colour channels, against a baseline it keeps, so
// 100 % always restores what the Stage had. This is the only place the helper
// writes to Maestro over MCP, and it touches nothing else.
package dmxstudio

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/Cd1s/EngineX-OS/docs/mods/src/modkit"
)

type dimGroup struct {
	Zone     int    `json:"zone"`
	Name     string `json:"name"`
	Percent  int    `json:"percent"`  // brightness against the baseline, 100 = as the Stage had it
	Fixtures int    `json:"fixtures"` // fixtures that follow the group's brightness
	Skipped  int    `json:"skipped"`  // fixtures without a brightness channel (a laser, a fogger)
}

type dimState struct {
	Groups []dimGroup `json:"groups"`
	Global int        `json:"global"` // last global brightness sent over OSC, 0 = never sent
	Error  string     `json:"error,omitempty"`
}

// dimBase is one brightness channel of a fixture at 100 %.
type dimBase struct {
	Index int     `json:"index"`
	Kind  string  `json:"kind"`  // "dimmer": static master dimmer value 0-255; "range": colour channel output range high 0-1
	Value float64 `json:"value"` // the value at 100 %
}

type dimBaselines map[string][]dimBase // fixture id -> its brightness channels

const dimFile = "maestro-dim.json"

var colourChannels = map[string]bool{"RED": true, "GREEN": true, "BLUE": true, "WHITE": true, "WARM_WHITE": true,
	"COOL_WHITE": true, "AMBER": true, "UV": true, "CYAN": true, "MAGENTA": true, "YELLOW": true, "LIME": true}

type mcpAttr struct {
	Type        string `json:"type"`
	StaticValue *struct {
		Value        *float64 `json:"value"`
		OverrideMode string   `json:"overrideMode"`
	} `json:"staticValue"`
	Range *struct {
		Low  float64 `json:"lowValue"`
		High float64 `json:"highValue"`
	} `json:"range"`
}

type mcpFixture struct {
	ID        string            `json:"id"`
	Attribute []json.RawMessage `json:"attribute"`
}

type mcpFixtureGroup struct {
	Name      string   `json:"name"`
	Zone      int      `json:"zone"`
	Enabled   bool     `json:"enabled"`
	FixtureID []string `json:"fixtureId"`
}

// brightnessChannels finds the channels that carry a fixture's brightness and
// their current value. A static master dimmer wins; without one, the colour
// channels Maestro drives are scaled through their output range.
func brightnessChannels(f mcpFixture) []dimBase {
	var dimmers, colours []dimBase
	for i, raw := range f.Attribute {
		var a mcpAttr
		if json.Unmarshal(raw, &a) != nil {
			continue
		}
		switch {
		case a.Type == "MASTER_DIMMER" && a.StaticValue != nil && a.StaticValue.Value != nil:
			dimmers = append(dimmers, dimBase{Index: i, Kind: "dimmer", Value: *a.StaticValue.Value})
		case colourChannels[a.Type] && (a.StaticValue == nil || a.StaticValue.Value == nil):
			high := 1.0
			if a.Range != nil {
				high = a.Range.High
			}
			colours = append(colours, dimBase{Index: i, Kind: "range", Value: high})
		}
	}
	if len(dimmers) > 0 {
		return dimmers
	}
	return colours
}

func dimTarget(b dimBase, percent int) float64 {
	if b.Kind == "dimmer" {
		return math.Max(0, math.Min(255, math.Round(b.Value*float64(percent)/100)))
	}
	return math.Max(0, math.Min(1, math.Round(b.Value*float64(percent)*100)/10000))
}

// currentPercent compares a fixture's live channels with its baseline.
func currentPercent(now, base []dimBase) (int, bool) {
	for _, n := range now {
		for _, b := range base {
			if n.Index == b.Index && n.Kind == b.Kind && b.Value > 0 {
				return int(math.Round(n.Value / b.Value * 100)), true
			}
		}
	}
	return 0, false
}

type dimmer struct {
	state string
	base  dimBaselines
	saved bool // a Stage backup was written in this helper run
}

func (d *dimmer) load() {
	d.base = dimBaselines{}
	var saved struct {
		Baselines dimBaselines `json:"baselines"`
	}
	if modkit.LoadJSON(filepath.Join(d.state, dimFile), &saved) == nil && saved.Baselines != nil {
		d.base = saved.Baselines
	}
}

func (d *dimmer) save() error {
	return modkit.SaveJSON(filepath.Join(d.state, dimFile), map[string]any{"baselines": d.base})
}

// read lists the fixture groups with their brightness against the baseline.
func (d *dimmer) read(ctx context.Context, c *mcpClient) ([]dimGroup, map[int][]mcpFixture, error) {
	var groups struct {
		FixtureGroup []mcpFixtureGroup `json:"fixtureGroup"`
	}
	if err := c.call(ctx, "get_fixture_groups", nil, &groups); err != nil {
		return nil, nil, err
	}
	out := []dimGroup{}
	fixtures := map[int][]mcpFixture{}
	for _, g := range groups.FixtureGroup {
		row := dimGroup{Zone: g.Zone, Name: g.Name, Percent: 100}
		percent := -1
		for _, id := range g.FixtureID {
			var f mcpFixture
			if err := c.call(ctx, "get_fixture", map[string]any{"fixture_id": id}, &f); err != nil {
				return nil, nil, err
			}
			f.ID = id
			now := brightnessChannels(f)
			if len(now) == 0 {
				row.Skipped++
				continue
			}
			row.Fixtures++
			fixtures[g.Zone] = append(fixtures[g.Zone], f)
			if percent < 0 {
				if p, ok := currentPercent(now, d.base[id]); ok {
					percent = p
				} else {
					percent = 100
				}
			}
		}
		if percent >= 0 {
			row.Percent = percent
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Zone < out[j].Zone })
	return out, fixtures, nil
}

// backup stores the active Stage once per helper run, before the first write.
func (d *dimmer) backup(ctx context.Context, c *mcpClient) error {
	if d.saved {
		return nil
	}
	var active struct {
		ID    string `json:"id"`
		Stage *struct {
			ID string `json:"id"`
		} `json:"stage"`
	}
	if err := c.call(ctx, "get_active_stage", nil, &active); err != nil {
		return err
	}
	id := active.ID
	if id == "" && active.Stage != nil {
		id = active.Stage.ID
	}
	var stage json.RawMessage
	if err := c.call(ctx, "export_stage", map[string]any{"stage_id": id}, &stage); err != nil {
		return err
	}
	dir := filepath.Join(d.state, "stage-backups")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	name := filepath.Join(dir, "stage-"+time.Now().UTC().Format("20060102-150405")+".json")
	if err := os.WriteFile(name, stage, 0o644); err != nil {
		return err
	}
	// Keep the five newest backups.
	if old, err := filepath.Glob(filepath.Join(dir, "stage-*.json")); err == nil && len(old) > 5 {
		sort.Strings(old)
		for _, p := range old[:len(old)-5] {
			os.Remove(p)
		}
	}
	d.saved = true
	return nil
}

// set scales every fixture in zone to percent of its baseline.
func (d *dimmer) set(ctx context.Context, c *mcpClient, zone, percent int) error {
	_, fixtures, err := d.read(ctx, c)
	if err != nil {
		return err
	}
	list := fixtures[zone]
	if len(list) == 0 {
		return modkit.Bad("This group has no brightness channel")
	}
	if err = d.backup(ctx, c); err != nil {
		return errors.New("Stage backup failed: " + err.Error())
	}
	for _, f := range list {
		now := brightnessChannels(f)
		if _, ok := d.base[f.ID]; !ok {
			// First touch: what the Stage has now is 100 %.
			d.base[f.ID] = now
			if err = d.save(); err != nil {
				return err
			}
		}
		for _, b := range d.base[f.ID] {
			if b.Index >= len(f.Attribute) {
				continue
			}
			var attr map[string]any
			if err = json.Unmarshal(f.Attribute[b.Index], &attr); err != nil {
				return err
			}
			v := dimTarget(b, percent)
			if b.Kind == "dimmer" {
				sv, _ := attr["staticValue"].(map[string]any)
				if sv == nil {
					sv = map[string]any{}
				}
				sv["value"] = v
				attr["staticValue"] = sv
			} else {
				low := 0.0
				if r, ok := attr["range"].(map[string]any); ok {
					low, _ = r["lowValue"].(float64)
				}
				attr["range"] = map[string]any{"lowValue": low, "highValue": v}
			}
			payload, _ := json.Marshal(map[string]any{"fixture_id": f.ID, "index": strconv.Itoa(b.Index), "attribute": attr})
			var reply json.RawMessage
			if err = c.call(ctx, "update_fixture_attribute", map[string]any{"attr_json": string(payload)}, &reply); err != nil {
				return err
			}
		}
	}
	return nil
}

// oscFloat encodes an OSC message with one float32 argument.
func oscFloat(address string, value float32) []byte {
	packet := oscString(nil, address)
	packet = oscString(packet, ",f")
	return binary.BigEndian.AppendUint32(packet, math.Float32bits(value))
}

// dimAction handles the brightness actions. Network calls run without m.mu.
func (m *maestro) dimAction(action string, req map[string]any) error {
	m.dimMu.Lock()
	defer m.dimMu.Unlock()
	m.mu.Lock()
	host, port, mcpPort := m.cfg.Host, m.cfg.Port, m.cfg.MCPPort
	m.mu.Unlock()
	if host == "" {
		return modkit.Bad("Set Maestro's IP address first")
	}
	percent := 0
	if action != "maestroDimRead" {
		p, ok := modkit.Float(req["percent"])
		if !ok || p != math.Trunc(p) || p < 5 || p > 100 {
			return modkit.Bad("Brightness must be between 5 and 100 %%")
		}
		percent = int(p)
	}
	if action == "maestroGlobal" {
		conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.ParseIP(host), Port: port})
		if err != nil {
			return err
		}
		defer conn.Close()
		conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
		if _, err = conn.Write(oscFloat("/global/brightness", float32(percent)/100)); err != nil {
			return err
		}
		m.mu.Lock()
		if host == m.cfg.Host && port == m.cfg.Port {
			m.dim.Global = percent
			m.master.request, m.master.requestAt = percent, time.Now()
		}
		m.mu.Unlock()
		return nil
	}
	if mcpPort == 0 {
		return modkit.Bad("Enable MCP in Output & MIDI to adjust individual groups")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c := newMCPClient(host, mcpPort)
	defer c.close()
	err := c.open(ctx)
	if err == nil && action == "maestroDim" {
		zone, ok := modkit.Float(req["zone"])
		if !ok || zone != math.Trunc(zone) || zone < 1 {
			return modkit.Bad("Select a group")
		}
		err = m.dimmer.set(ctx, c, int(zone), percent)
	}
	var groups []dimGroup
	if err == nil {
		groups, _, err = m.dimmer.read(ctx, c)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.dim.Error = err.Error()
		return modkit.Bad("%s", err.Error())
	}
	m.dim.Groups, m.dim.Error = groups, ""
	return nil
}
