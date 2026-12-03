// Read-only feedback from MaestroDMX over its MCP endpoint. OSC stays the only
// way the helper changes anything on Maestro; this file only lists shows and
// reports what is playing, so the panel can confirm a request and name shows.
package dmxstudio

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/lighting"
)

type catalogShow struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Cues          int    `json:"cues"`
	Auto          bool   `json:"auto"`    // every cue has a finite duration: the show runs on after /show/play
	Seconds       int    `json:"seconds"` // sum of the cue durations when Auto
	Laser         bool   `json:"laser"`   // a cue lights a zone whose fixture group is named like a laser
	cueNames      []string
	firstCue      string
	firstCueTimed bool
	cueCodes      map[string]string
	holdCues      map[string]int
	allHold       bool
	Energy        []int `json:"energy"` // 0-100 per cue, in show order
}

type catalogPlaying struct {
	ShowID string `json:"showId"`
	Show   string `json:"show"`
	CueID  string `json:"cueId,omitempty"`
	Cue    string `json:"cue"`
	Index  int    `json:"index"` // 1-based position in the show
	Count  int    `json:"count"`
	Status string `json:"status"` // playing, paused or stopped
	Energy *int   `json:"energy,omitempty"`
}

type maestroCatalog struct {
	smokeOn   *bool
	smokeAt   time.Time
	CueNames  []string        `json:"cueNames,omitempty"`
	Zones     []mcpParam      `json:"zones,omitempty"`
	Selected  string          `json:"selected"`
	Reachable bool            `json:"reachable"`
	Shows     []catalogShow   `json:"shows"`
	Playing   *catalogPlaying `json:"playing"`
	Error     string          `json:"error,omitempty"`
}

const mcpReplyLimit = 4 << 20

type mcpClient struct {
	url     string
	client  *http.Client
	session string
	id      int
}

func newMCPClient(host string, port int) *mcpClient {
	return &mcpClient{
		url:    "http://" + net.JoinHostPort(host, strconv.Itoa(port)) + "/mcp",
		client: &http.Client{Timeout: 3 * time.Second},
	}
}

func (c *mcpClient) post(ctx context.Context, method string, params any, notify bool) (json.RawMessage, error) {
	payload := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if !notify {
		c.id++
		payload["id"] = c.id
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.session != "" {
		req.Header.Set("Mcp-Session-Id", c.session)
		req.Header.Set("MCP-Protocol-Version", "2025-03-26")
	}
	res, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if id := res.Header.Get("Mcp-Session-Id"); id != "" {
		c.session = id
	}
	if res.StatusCode/100 != 2 {
		return nil, fmt.Errorf("MCP returned HTTP %d", res.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, mcpReplyLimit+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > mcpReplyLimit {
		return nil, errors.New("MCP-antwoord is te groot")
	}
	if notify {
		return nil, nil
	}
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		raw = lastEventData(raw)
	}
	var reply struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err = json.Unmarshal(raw, &reply); err != nil {
		return nil, errors.New("onleesbaar MCP-antwoord")
	}
	if reply.Error != nil {
		return nil, errors.New("Maestro weigerde " + method + ": " + reply.Error.Message)
	}
	return reply.Result, nil
}

// lastEventData returns the final data payload of a server-sent event stream.
func lastEventData(raw []byte) []byte {
	var last []byte
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 64<<10), mcpReplyLimit)
	for scanner.Scan() {
		if line := scanner.Bytes(); bytes.HasPrefix(line, []byte("data:")) {
			last = append([]byte(nil), bytes.TrimSpace(line[5:])...)
		}
	}
	return last
}

func (c *mcpClient) open(ctx context.Context) error {
	_, err := c.post(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "EngineX DMX Studio", "version": "1"},
	}, false)
	if err != nil {
		return err
	}
	_, err = c.post(ctx, "notifications/initialized", map[string]any{}, true)
	return err
}

func (c *mcpClient) close() {
	if c.session == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.url, nil); err == nil {
		req.Header.Set("Mcp-Session-Id", c.session)
		if res, err := c.client.Do(req); err == nil {
			res.Body.Close()
		}
	}
	c.session = ""
}

// call runs a read-only tool and decodes the JSON text it returns.
func (c *mcpClient) call(ctx context.Context, name string, args map[string]any, out any) error {
	if args == nil {
		args = map[string]any{}
	}
	raw, err := c.post(ctx, "tools/call", map[string]any{"name": name, "arguments": args}, false)
	if err != nil {
		return err
	}
	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err = json.Unmarshal(raw, &result); err != nil || len(result.Content) == 0 {
		return errors.New("Maestro gaf geen antwoord op " + name)
	}
	if result.IsError {
		return errors.New("Maestro kon " + name + " niet uitvoeren")
	}
	return json.Unmarshal([]byte(result.Content[0].Text), out)
}

type mcpParam struct {
	Zone        int      `json:"zone"`
	PatternID   string   `json:"patternId"`
	Brightness  float64  `json:"brightness"`
	Background  *float64 `json:"background,omitempty"`
	Intensity   *float64 `json:"intensity"`
	Motion      *float64 `json:"motion"`
	MotionSpeed *float64 `json:"motionSpeed"`
	Blackout    bool     `json:"blackout"`
}

func (p mcpParam) lit() bool {
	return p.PatternID != "" && p.PatternID != "All Black" && p.Brightness > 0 && !p.Blackout
}

type mcpCue struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	Duration float64    `json:"duration"`
	Params   []mcpParam `json:"params"`
}

// cueEnergy rates how strong a cue looks, 0-100, from the cue's own settings:
// per lit zone the mean of brightness and whichever of intensity, motion and
// motion speed the zone has, averaged over the lit zones.
func cueEnergy(cue mcpCue) int {
	total, zones := 0.0, 0
	for _, p := range cue.Params {
		if !p.lit() {
			continue
		}
		sum, n := p.Brightness, 1.0
		for _, v := range []*float64{p.Intensity, p.Motion, p.MotionSpeed} {
			if v != nil {
				sum += math.Max(0, math.Min(1, *v))
				n++
			}
		}
		total += math.Min(1, sum/n)
		zones++
	}
	if zones == 0 {
		return 0
	}
	return int(math.Round(total / float64(zones) * 100))
}

type mcpShow struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	DefaultDuration float64  `json:"defaultDuration"`
	Cues            []mcpCue `json:"cues"`
}

// summarize turns a stored show into what the panel shows next to its name.
func summarize(show mcpShow, laserZones map[int]bool) catalogShow {
	out := catalogShow{ID: show.ID, Name: show.Name, Cues: len(show.Cues), Auto: len(show.Cues) > 0, Energy: make([]int, 0, len(show.Cues))}
	total := 0.0
	out.holdCues = map[string]int{}
	out.cueCodes = map[string]string{}
	out.allHold = len(show.Cues) > 0
	for i, cue := range show.Cues {
		out.cueNames = append(out.cueNames, cue.Name)
		duration := cue.Duration
		if duration == 0 {
			duration = show.DefaultDuration
		}
		if duration != -1 || cue.ID == "" {
			out.allHold = false
		}
		if _, exists := out.holdCues[cue.ID]; exists {
			out.allHold = false
			out.holdCues[cue.ID] = -1 // A duplicate ID cannot identify a cue.
		} else {
			out.holdCues[cue.ID] = i
		}
		if i == 0 {
			out.firstCue = cue.ID
			out.firstCueTimed = duration > 0
		}
		if words := strings.Fields(cue.Name); len(words) > 0 && lighting.ValidCode(words[0]) {
			code := words[0]
			if _, found := out.cueCodes[code]; found {
				out.cueCodes[code] = ""
			} else {
				out.cueCodes[code] = cue.ID
			}
		}
		if duration <= 0 {
			out.Auto = false
		} else {
			total += duration
		}
		for _, p := range cue.Params {
			if laserZones[p.Zone] && p.lit() {
				out.Laser = true
			}
		}
		out.Energy = append(out.Energy, cueEnergy(cue))
	}
	if out.Auto {
		out.Seconds = int(total + 0.5)
	}
	return out
}

type mcpGroup struct {
	Name    string `json:"name"`
	Zone    int    `json:"zone"`
	Enabled bool   `json:"enabled"`
}

func laserZonesOf(groups []mcpGroup) map[int]bool {
	zones := map[int]bool{}
	for _, g := range groups {
		if g.Enabled && strings.Contains(strings.ToLower(g.Name), "laser") {
			zones[g.Zone] = true
		}
	}
	return zones
}

func playbackStatus(s string) string {
	switch s {
	case "PATTERN_STATUS_PLAYING", "PATTERN_STATUS_CROSSFADING", "PATTERN_STATUS_TRANSITION_IN":
		return "playing"
	case "PATTERN_STATUS_PAUSED":
		return "paused"
	}
	return "stopped"
}

// Some controllers omit showId even in SHOW mode. A cue number or display
// name is shared by many shows. Require the exact cue UUID at that index
// in the selected show, and reject copies in the rest of the current list.
func (c maestroCatalog) uniquelyOwnsCue(id string, index int) bool {
	matched := false
	for _, show := range c.Shows {
		i, exists := show.holdCues[id]
		if !exists {
			continue
		}
		if i < 0 {
			return false
		}
		if i == index {
			if matched || show.ID != c.Selected {
				return false
			}
			matched = true
		}
	}
	return matched
}

// readCatalog asks Maestro for its shows and playback. Show details are cached
// by id and refreshed when full is true.
func readCatalog(ctx context.Context, host string, port int, cache map[string]catalogShow, full bool, verify ...string) (maestroCatalog, error) {
	c := newMCPClient(host, port)
	defer c.close()
	if err := c.open(ctx); err != nil {
		return maestroCatalog{}, err
	}
	type showList struct {
		Selected string `json:"selected"`
		Show     []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"show"`
	}
	var list showList
	if err := c.call(ctx, "get_show_list", nil, &list); err != nil {
		return maestroCatalog{}, err
	}
	var laserZones map[int]bool
	catalog := maestroCatalog{Reachable: true, Selected: list.Selected, Shows: []catalogShow{}}
	readShow := func(id string) (catalogShow, error) {
		if laserZones == nil {
			var groups struct {
				FixtureGroup []mcpGroup `json:"fixtureGroup"`
			}
			if err := c.call(ctx, "get_fixture_groups", nil, &groups); err != nil {
				return catalogShow{}, err
			}
			laserZones = laserZonesOf(groups.FixtureGroup)
		}
		var show mcpShow
		if err := c.call(ctx, "get_show", map[string]any{"show_id": id}, &show); err != nil {
			return catalogShow{}, err
		}
		if show.ID != id {
			return catalogShow{}, errors.New("Maestro returned details for another show")
		}
		known := summarize(show, laserZones)
		cache[id] = known
		return known, nil
	}
	detailsComplete := true
	selectedIndex, selectedFresh := -1, false
	for _, item := range list.Show {
		known, ok := cache[item.ID]
		if !ok || full || known.Name != item.Name || (len(verify) > 0 && item.ID == verify[0] && item.ID == list.Selected) {
			var err error
			known, err = readShow(item.ID)
			if err != nil {
				if ctx.Err() != nil {
					return maestroCatalog{}, ctx.Err()
				}
				detailsComplete = false
				delete(cache, item.ID)
				catalog.Shows = append(catalog.Shows, catalogShow{ID: item.ID, Name: item.Name})
				continue
			}
			if item.ID == list.Selected {
				selectedFresh = true
			}
		}
		if item.ID == list.Selected {
			selectedIndex = len(catalog.Shows)
		}
		catalog.Shows = append(catalog.Shows, known)
	}
	var state struct {
		Params     []mcpParam `json:"params"`
		Mode       string     `json:"mode"`
		Status     string     `json:"status"`
		ShowID     string     `json:"showId"`
		PlayIndex  *int       `json:"playIndex"`
		CurrentCue struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"currentCue"`
	}
	if err := c.call(ctx, "get_playback_state", nil, &state); err != nil {
		return maestroCatalog{}, err
	}
	if detailsComplete && state.Mode == "PATTERN_MODE_SHOW" && state.ShowID == "" && selectedIndex >= 0 && list.Selected != "" &&
		state.PlayIndex != nil && *state.PlayIndex >= 0 && planUUID.MatchString(state.CurrentCue.ID) {
		if !selectedFresh {
			show, err := readShow(list.Selected)
			if err != nil {
				if ctx.Err() != nil {
					return maestroCatalog{}, ctx.Err()
				}
				delete(cache, list.Selected)
				show = catalogShow{ID: list.Selected, Name: catalog.Shows[selectedIndex].Name}
			}
			catalog.Shows[selectedIndex] = show
		}
		if catalog.uniquelyOwnsCue(state.CurrentCue.ID, *state.PlayIndex) {
			// The controller can switch shows while we read their details and
			// transport. A later poll will see the new selection consistently.
			var after showList
			if err := c.call(ctx, "get_show_list", nil, &after); err != nil {
				return maestroCatalog{}, err
			}
			if after.Selected == list.Selected && slices.Equal(after.Show, list.Show) {
				state.ShowID = list.Selected
			}
		}
	}
	if selectedIndex >= 0 {
		catalog.CueNames = catalog.Shows[selectedIndex].cueNames
	}
	catalog.Zones = state.Params
	if state.Mode == "PATTERN_MODE_SHOW" && state.ShowID != "" {
		playing := &catalogPlaying{ShowID: state.ShowID, Cue: state.CurrentCue.Name, CueID: state.CurrentCue.ID, Status: playbackStatus(state.Status)}
		if state.PlayIndex != nil && *state.PlayIndex >= 0 {
			playing.Index = *state.PlayIndex + 1
		}
		if show, ok := cache[state.ShowID]; ok {
			playing.Show, playing.Count = show.Name, show.Cues
			if i := playing.Index - 1; i >= 0 && i < len(show.Energy) {
				energy := show.Energy[i]
				playing.Energy = &energy
			}
		}
		catalog.Playing = playing
	}
	// Older controllers can lack this optional tool. Their show and transport
	// catalogue stays usable even if trigger feedback fails or times out.
	triggerCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	catalog.smokeAt = time.Now()
	var triggers map[string]json.RawMessage
	if err := c.call(triggerCtx, "triggers_get_state", nil, &triggers); err == nil && triggers != nil {
		// Maestro's protobuf JSON omits false fields. A failed call, null
		// payload or a fog value of the wrong type does not confirm off.
		value, exists := triggers["fogActive"]
		if !exists || string(value) == "true" || string(value) == "false" {
			on := string(value) == "true"
			catalog.smokeOn = &on
		}
	}
	return catalog, nil
}

func readMaster(ctx context.Context, host string, port int) *int {
	c := newMCPClient(host, port)
	defer c.close()
	if err := c.open(ctx); err != nil {
		return nil
	}
	var response struct {
		Value *float64 `json:"value"`
	}
	if err := c.call(ctx, "get_brightness", nil, &response); err != nil || response.Value == nil {
		return nil
	}
	value := *response.Value
	if value < 0 || value > 1 {
		return nil
	}
	percent := int(math.Round(value * 100))
	return &percent
}

// Keep optional brightness feedback off the timing-sensitive show poll.
// One read every two seconds also bounds the controller load during a drag.
func (m *maestro) watchMaster(ctx context.Context) {
	for ctx.Err() == nil {
		m.mu.Lock()
		host, port, generation := m.cfg.Host, m.cfg.MCPPort, m.catalogGeneration
		m.mu.Unlock()
		if host != "" && port != 0 {
			sampled := time.Now()
			request, cancel := context.WithTimeout(ctx, time.Second)
			level := readMaster(request, host, port)
			cancel()
			m.mu.Lock()
			if generation == m.catalogGeneration {
				m.master.observe(level, sampled)
			}
			m.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// watch keeps the catalog fresh while a Maestro address and MCP port are set.
func (m *maestro) watch(stop <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-stop
		cancel()
	}()
	masterDone := make(chan struct{})
	go func() {
		defer close(masterDone)
		m.watchMaster(ctx)
	}()
	defer func() {
		cancel()
		<-masterDone
	}()
	cache := map[string]catalogShow{}
	var cacheGeneration uint64
	var lastFull time.Time
	for {
		m.mu.Lock()
		host, port, generation := m.cfg.Host, m.cfg.MCPPort, m.catalogGeneration
		targetPlan := ""
		if m.socket != nil && m.takeoverID == "" {
			targetPlan = m.follow.showID
		}
		started := time.Now()
		delay := 2 * time.Second
		if !m.takeoverAt.IsZero() || m.tagRequest.target.target != "" && m.tagRequest.attempts < 6 || targetPlan != "" && (!m.follow.load.IsZero() || (m.follow.asked.id != "" && (m.catalog.Playing == nil || m.catalog.Playing.CueID != m.follow.asked.id))) {
			delay = 250 * time.Millisecond
		}
		m.mu.Unlock()
		if generation != cacheGeneration {
			cacheGeneration, cache, lastFull = generation, map[string]catalogShow{}, time.Time{}
		}
		if host != "" && port != 0 {
			full := time.Since(lastFull) > time.Minute
			catalog, err := readCatalog(ctx, host, port, cache, full, targetPlan)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				catalog = maestroCatalog{Error: err.Error()}
			} else if full {
				lastFull = time.Now()
			}
			m.mu.Lock()
			if generation == m.catalogGeneration && host == m.cfg.Host && port == m.cfg.MCPPort {
				m.catalog = catalog
				m.catalogAt = started
				m.smoke.observe(catalog.smokeOn, catalog.smokeAt)
			}
			m.mu.Unlock()
		}
		select {
		case <-stop:
			return
		case <-m.catalogWake:
		case <-time.After(delay):
		}
	}
}
