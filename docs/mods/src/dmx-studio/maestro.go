// Maestro is an optional control output. The controller continues to render DMX
// and analyse audio. Only a change of selected show produces a network command.
package dmxstudio

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Cd1s/EngineX-OS/docs/mods/src/modkit"
)

type maestroSettings struct {
	FallbackShow string            `json:"fallbackShow"` // saved show UUID for tracks with no light tag
	Host         string            `json:"host"`
	Port         int               `json:"port"`
	Phrase       int               `json:"phrase"`
	Shows        map[string]string `json:"shows"`  // comment tag -> unique saved show name
	Device       string            `json:"device"` // optional Linux raw MIDI input
	Channel      int               `json:"channel"`
	LocalCC      int               `json:"localCC"`
	PeerCC       int               `json:"peerCC"`
	DeckCC       []int             `json:"deckCC,omitempty"` // CCs for paired clock decks 1 through 4
	Cross        string            `json:"cross"`            // off (empty), local-X or local-Y
	CrossCC      int               `json:"crossCC"`
	MCPPort      int               `json:"mcpPort"`   // read-only feedback from Maestro MCP; 0 = off
	LeadMS       int               `json:"leadMs"`    // send a show this long before the phrase boundary, so it lands on the beat
	AutoStart    bool              `json:"autoStart"` // arm OSC when the helper starts
}

// Builds can enable this default at link time. A saved setting takes precedence.
var defaultMaestroAutoStart = "off"
var defaultMaestroFallbackShow string

// The Maestro package builder embeds the same version it writes to mod.json.
var maestroModVersion string

const maestroRetryDelay = 2 * time.Second

// maxLeadMS is at most 4 beats even at 240 BPM, so the lead never reaches past a 16-beat phrase.
const maxLeadMS = 1000

var tagKey = regexp.MustCompile("^[a-z0-9][a-z0-9_-]{0,31}$")
var showIDTag = regexp.MustCompile("^[0-9a-f]{32}$")
var midiDevice = regexp.MustCompile("^/dev/snd/midiC[0-9]+D[0-9]+$")

type maestroShow struct {
	address string
	target  string
}

func (c maestroSettings) showForTag(tag string) maestroShow {
	if name := c.Shows[tag]; name != "" {
		return maestroShow{"/show/name", name}
	}
	if showIDTag.MatchString(tag) {
		id := tag[:8] + "-" + tag[8:12] + "-" + tag[12:16] + "-" + tag[16:20] + "-" + tag[20:]
		return maestroShow{"/show", id}
	}
	return maestroShow{}
}

func (c maestroSettings) validate() error {
	if c.FallbackShow != "" && !planUUID.MatchString(c.FallbackShow) {
		return modkit.Bad("Choose a saved fallback show")
	}
	ip := net.ParseIP(c.Host)
	if c.Host != "" && (ip.To4() == nil || strings.Contains(c.Host, ":") || !(ip.IsGlobalUnicast() || ip.IsLinkLocalUnicast() || ip.IsLoopback())) {
		return modkit.Bad("Use Maestro's unicast IPv4 address")
	}
	if c.Port < 1 || c.Port > 65535 || c.MCPPort < 0 || c.MCPPort > 65535 || (c.Phrase != 16 && c.Phrase != 32) {
		return modkit.Bad("Invalid port or phrase length")
	}
	if c.LeadMS < 0 || c.LeadMS > maxLeadMS {
		return modkit.Bad("Lead time must be between 0 and 1000 ms")
	}
	if c.Channel < 1 || c.Channel > 16 || c.LocalCC < 0 || c.LocalCC > 127 || c.PeerCC < 0 || c.PeerCC > 127 || c.LocalCC == c.PeerCC || (c.Device != "" && !midiDevice.MatchString(c.Device)) {
		return modkit.Bad("Check the MIDI input, channel and two distinct CC numbers")
	}
	if c.Cross != "" && ((c.Cross != "local-X" && c.Cross != "local-Y") || c.CrossCC < 0 || c.CrossCC > 127 || c.CrossCC == c.LocalCC || c.CrossCC == c.PeerCC) {
		return modkit.Bad("Invalid crossfader assignment")
	}
	if len(c.DeckCC) != 0 {
		if len(c.DeckCC) != 4 || c.Cross != "" {
			return modkit.Bad("Assign four deck faders with the crossfader on Bypass")
		}
		var seen [128]bool
		for _, cc := range c.DeckCC {
			if cc < 0 || cc >= len(seen) || seen[cc] {
				return modkit.Bad("Assign a distinct MIDI CC to each deck")
			}
			seen[cc] = true
		}
	}
	if c.Shows == nil || len(c.Shows) > 64 {
		return modkit.Bad("Maximum of 64 tag assignments")
	}
	for k, v := range c.Shows {
		if !tagKey.MatchString(k) || strings.TrimSpace(v) != v || len(v) == 0 || len(v) > 128 || strings.ContainsRune(v, 0) {
			return modkit.Bad("Invalid tag or show name")
		}
	}
	return nil
}

type maestro struct {
	favorites            map[string][]string // keyed by the configured OSC and feedback endpoint
	master               liveFeedback[int]
	smoke                smokeState
	takeoverID           string // last confirmed manual selection
	pendingShow          string
	tagRequest           tagPlayback
	catalogGeneration    uint64
	takeoverAt           time.Time
	takeoverCueAt        time.Time
	takeoverError        string
	manual               *livePosition
	blackoutUntil        time.Time
	strobeUntil          time.Time
	mu                   sync.Mutex
	sendMu               sync.Mutex // serializes sends with stop/reconfigure, independent of fixture output
	cfg                  maestroSettings
	socket               *net.UDPConn
	autoStartRetry       time.Time
	decks                []deckSnapshot
	seen                 time.Time
	source, track, fault string
	next, last           maestroShow
	fallback             fallbackPlayback
	bpm, beats, position float64
	boundary             int
	midi                 mixerInput
	catalog              maestroCatalog
	dimMu                sync.Mutex // serializes brightness writes to Maestro
	plans                map[string]*trackPlan
	follow               deckFollow
	planError            string
	catalogAt            time.Time
	catalogWake          chan struct{}
	dimmer               dimmer
	dim                  dimState
	done                 chan struct{}
}

func newMaestro(state string) (*maestro, error) {
	m := &maestro{cfg: maestroSettings{FallbackShow: defaultMaestroFallbackShow, Port: 7672, Phrase: 32, Channel: 16, PeerCC: 1, CrossCC: 5, MCPPort: 8888, LeadMS: 300, AutoStart: defaultMaestroAutoStart == "on", Shows: map[string]string{}}}
	m.catalogWake = make(chan struct{}, 1)
	m.midi.reset()
	m.dimmer = dimmer{state: state}
	m.dimmer.load()
	if err := modkit.LoadJSON(filepath.Join(state, "manual-show.json"), &m.takeoverID); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read manual show: %w", err)
	}
	if err := modkit.LoadJSON(filepath.Join(state, "favorite-shows.json"), &m.favorites); err != nil && !os.IsNotExist(err) {
		m.fault = "Could not read favorite shows: " + err.Error()
	}
	saved := m.cfg
	saved.Shows = map[string]string{}
	err := modkit.LoadJSON(filepath.Join(state, "maestro.json"), &saved)
	if err == nil {
		err = saved.validate()
	}
	if err != nil && !os.IsNotExist(err) {
		m.fault = "Could not load Maestro settings: " + err.Error()
	} else if err == nil {
		m.cfg = saved
		if saved.AutoStart && saved.Host != "" {
			m.autoStartRetry = time.Now()
		}
	}
	return m, nil
}
func (m *maestro) stop() {
	m.sendMu.Lock()
	defer m.sendMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.releaseHeld("blackout", &m.blackoutUntil)
	m.releaseHeld("strobe", &m.strobeUntil)
	if m.smoke.owned {
		m.sendSmoke(false)
	}
	m.manual = nil
	m.pendingShow = ""
	m.takeoverAt = time.Time{}
	m.autoStartRetry = time.Time{}
	if m.socket != nil {
		m.socket.Close()
		m.socket = nil
	}
	m.clearClock()
	m.last = maestroShow{}
}

// startOSCLocked is shared by the manual button and the automatic startup attempt.
func (m *maestro) startOSCLocked() error {
	if m.socket != nil {
		return nil
	}
	if m.cfg.Host == "" {
		return modkit.Bad("Set Maestro's IP address first")
	}
	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.ParseIP(m.cfg.Host), Port: m.cfg.Port})
	if err != nil {
		return err
	}
	m.socket = conn
	m.autoStartRetry = time.Time{}
	m.clearClock()
	m.last = maestroShow{}
	m.fault = ""
	return nil
}
func (m *maestro) clearClock() {
	m.tagRequest = tagPlayback{}
	m.follow = deckFollow{}
	m.fallback = fallbackPlayback{}
	m.source = ""
	m.track = ""
	m.next = maestroShow{}
	m.beats = 0
}
func (m *maestro) action(action string, req map[string]any, state string) error {
	if action == "maestroStop" {
		m.stop()
		return nil
	}
	if action == "maestroDim" || action == "maestroDimRead" || action == "maestroGlobal" {
		return m.dimAction(action, req)
	}
	m.sendMu.Lock()
	defer m.sendMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	switch action {
	case "maestroLive":
		return m.liveAction(req)
	case "maestroConfigure":
		if m.socket != nil {
			return modkit.Bad("Stop OSC to change settings")
		}
		b, err := json.Marshal(req["config"])
		if err != nil {
			return err
		}
		c := maestroSettings{AutoStart: m.cfg.AutoStart, FallbackShow: m.cfg.FallbackShow}
		if err = json.Unmarshal(b, &c); err != nil {
			return modkit.Bad("Invalid Maestro settings")
		}
		if err = c.validate(); err != nil {
			return err
		}
		if err = modkit.SaveJSON(filepath.Join(state, "maestro.json"), c); err != nil {
			return err
		}
		if c.Device != m.cfg.Device || c.Channel != m.cfg.Channel || c.LocalCC != m.cfg.LocalCC || c.PeerCC != m.cfg.PeerCC || c.Cross != m.cfg.Cross || c.CrossCC != m.cfg.CrossCC || !slices.Equal(c.DeckCC, m.cfg.DeckCC) {
			m.midi.close()
		}
		if c.Host != m.cfg.Host || c.Port != m.cfg.Port || c.MCPPort != m.cfg.MCPPort {
			m.catalogGeneration++
			m.catalog = maestroCatalog{}
			m.catalogAt = time.Time{}
			m.wakeCatalog()
			m.master = liveFeedback[int]{}
			m.dim.Global = 0
			m.smoke = smokeState{revision: m.smoke.revision}
		}
		m.cfg = c
		if !c.AutoStart || c.Host == "" {
			m.autoStartRetry = time.Time{}
		}
		m.clearClock()
		m.fault = ""
	case "maestroStart":
		return m.startOSCLocked()
	default:
		return modkit.Bad("Unknown Maestro action")
	}
	return nil
}

func (d deckSnapshot) eligibleForMaestro() bool {
	return d.Deck >= 1 && d.Deck <= 4 && !d.Stale && d.Playing && !d.Cue &&
		d.effectiveBPM() > 0 && d.Beat >= 0 && d.Beat < 4 && d.SourceID != ""
}

// Four faders belong to the paired deck numbers. Ignore a number if two real
// sources report it: a mixer fader cannot identify which player it controls.
func (m *maestro) fourDeckFaders(decks []deckSnapshot) (levels [5]int, dominant int) {
	var count [5]int
	for _, d := range decks {
		if !d.Stale && d.Deck >= 1 && d.Deck <= 4 && (d.Source == "local" || d.Source == "peer") {
			count[d.Deck]++
		}
	}
	highest, second := 0, 0
	for _, d := range decks {
		if !d.eligibleForMaestro() || count[d.Deck] != 1 || (d.Source != "local" && d.Source != "peer") {
			continue
		}
		level := m.midi.levels[m.cfg.DeckCC[d.Deck-1]]
		levels[d.Deck] = level
		if level > highest {
			second, highest, dominant = highest, level, d.Deck
		} else if level > second {
			second = level
		}
	}
	if highest <= second+12 {
		dominant = 0
	}
	return levels, dominant
}

func (m *maestro) selectDeck(decks []deckSnapshot) *deckSnapshot {
	var best *deckSnapshot
	bestRank := 0
	mapped := m.cfg.Device != "" && m.midi.ready(m.cfg)
	fourDeck := mapped && len(m.cfg.DeckCC) == 4
	var levels [5]int
	var dominant int
	if fourDeck {
		levels, dominant = m.fourDeckFaders(decks)
	}
	for i := range decks {
		d := &decks[i]
		if !d.eligibleForMaestro() {
			continue
		}
		rank := 1
		if d.Master || d.Lead {
			rank = 2
		}
		if fourDeck {
			if levels[d.Deck] < 8 || (d.Source != "local" && d.Source != "peer") {
				continue
			}
			if d.Deck == dominant {
				rank += 4
			}
		} else if mapped {
			// CH faders represent the local and paired players, routed outside X/Y.
			level, other := m.midi.weights(m.cfg)
			switch d.Source {
			case "local":
			case "peer":
				level, other = other, level
			default:
				continue
			}
			if level < 8 {
				continue
			}
			if level > other+12 {
				rank += 4
			}
		}
		if rank > bestRank {
			best = d
			bestRank = rank
		} else if rank == bestRank {
			best = nil
		}
	}
	return best
}
func (m *maestro) observe(decks []deckSnapshot, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.decks = decks
	d := m.selectDeck(decks)
	if d == nil {
		m.clearClock()
		m.seen = now
		return
	}
	dt := now.Sub(m.seen).Seconds()
	fresh := d.SourceID == m.source && d.TrackKey == m.track && dt >= 0 && dt <= 0.5
	if fresh && d.PositionMS > 0 && m.position > 0 {
		speed := 1 + d.Pitch/100
		if d.BPM > 0 {
			speed = d.effectiveBPM() / d.BPM
		}
		fresh = math.Abs(d.PositionMS-m.position-dt*1000*speed) < 220
	}
	if fresh {
		predicted := m.beats + dt*m.bpm/60
		delta := wrapBar(d.Beat - predicted)
		if math.Abs(delta) > 0.75 {
			fresh = false
		} else {
			m.beats = predicted + delta
		}
	}
	if !fresh {
		m.beats = d.Beat
		m.boundary = 0
	}
	m.observeFollow(d, now)
	fallback := m.cfg.FallbackShow != "" && d.LightTag == "" && d.PlanTag == "" && (d.TrackKey != "" || strings.TrimSpace(d.Title) != "")
	if !fallback {
		m.fallback = fallbackPlayback{}
	} else if m.fallback.since.IsZero() || m.source != d.SourceID || now.Sub(m.seen) > 500*time.Millisecond {
		m.fallback = fallbackPlayback{since: now}
	}
	m.source = d.SourceID
	m.track = d.TrackKey
	m.bpm = d.effectiveBPM()
	m.position = d.PositionMS
	m.seen = now
	previousTarget := m.next
	m.next = maestroShow{}
	if fallback {
		m.next = maestroShow{"/show", m.cfg.FallbackShow}
	} else if d.PlanTag != "" {
		m.next = m.follow.show
	} else if d.TrackKey != "" {
		m.next = m.cfg.showForTag(d.LightTag)
	}
	if previousTarget != m.next || fallback || m.follow.show.target != "" {
		m.tagRequest = tagPlayback{}
	}
}
func oscString(packet []byte, s string) []byte {
	packet = append(packet, s...)
	packet = append(packet, 0)
	for len(packet)%4 != 0 {
		packet = append(packet, 0)
	}
	return packet
}
func oscMessage(address string, args ...string) []byte {
	packet := oscString(nil, address)
	packet = oscString(packet, ","+strings.Repeat("s", len(args)))
	for _, arg := range args {
		packet = oscString(packet, arg)
	}
	return packet
}
func (m *maestro) phase(now time.Time) (float64, bool) {
	age := now.Sub(m.seen)
	if m.source == "" || age < 0 || age > 500*time.Millisecond {
		return 0, false
	}
	return m.beats + age.Seconds()*m.bpm/60, true
}

// Let the tag lookup settle on a handoff. Once the fallback is playing, its
// cues belong to the DJ until another track with an assignment takes over.
type fallbackPlayback struct {
	since, requested time.Time
	done             bool
}

func (m *maestro) fallbackPackets(now time.Time) [][]byte {
	f := &m.fallback
	if f.done || now.Sub(f.since) < time.Second || (!f.requested.IsZero() && now.Sub(f.requested) < time.Second) {
		return nil
	}
	show := m.cfg.FallbackShow
	if m.cfg.MCPPort == 0 {
		f.done = true
		if m.last == m.next {
			return nil
		}
		return [][]byte{oscMessage("/show", show), oscMessage("/show/play")}
	}
	if !m.catalog.Reachable || m.catalogAt.Before(f.since) || m.catalogAt.Before(f.requested) {
		return nil
	}
	if m.catalog.Selected == show {
		if p := m.catalog.Playing; p != nil && p.ShowID == show && p.Status == "playing" {
			f.done = true
			m.last = m.next
			return nil
		}
		f.requested = now
		m.wakeCatalog()
		return [][]byte{oscMessage("/show/play")}
	}
	for _, entry := range m.catalog.Shows {
		if entry.ID == show {
			f.requested = now
			m.wakeCatalog()
			return [][]byte{oscMessage("/show", show)}
		}
	}
	return nil
}

// A plain tag starts at a phrase boundary. When MCP is available, wait for
// selection before play and verify the resulting transport on a later poll.
type tagPlayback struct {
	sentPlay bool
	target   maestroShow
	attempts int
	sent     time.Time
}

func (m *maestro) tagPacket(now time.Time) []byte {
	r := &m.tagRequest
	if r.target.target == "" || !m.catalog.Reachable || m.catalogAt.Before(r.sent) {
		return nil
	}
	selected := m.catalog.Selected == r.target.target && r.target.address == "/show"
	if r.target.address == "/show/name" {
		for _, show := range m.catalog.Shows {
			if show.Name == r.target.target && show.ID == m.catalog.Selected {
				selected = true
				break
			}
		}
	}
	if p := m.catalog.Playing; selected && p != nil && p.ShowID == m.catalog.Selected && p.Status == "playing" {
		m.last = r.target
		m.fault = ""
		m.tagRequest = tagPlayback{}
		return nil
	}
	if r.attempts >= 6 {
		m.fault = "Track show not confirmed: " + r.target.target
		// Keep following the current track if feedback or OSC recovers mid-set.
		// Retry slowly after the initial burst, polling at the normal cadence.
		if now.Sub(r.sent) < 10*time.Second {
			return nil
		}
	}
	if r.sentPlay == selected && !r.sent.IsZero() && now.Sub(r.sent) < time.Second {
		return nil
	}
	if r.attempts < 6 {
		r.attempts++
	}
	r.sentPlay = selected
	r.sent = now
	m.wakeCatalog()
	if selected {
		return oscMessage("/show/play")
	}
	return oscMessage(r.target.address, r.target.target)
}

func (m *maestro) tick(now time.Time) {
	m.sendMu.Lock()
	defer m.sendMu.Unlock()
	m.mu.Lock()
	if !m.autoStartRetry.IsZero() && !now.Before(m.autoStartRetry) {
		if err := m.startOSCLocked(); err != nil {
			m.fault = "OSC auto-start: " + err.Error()
			m.autoStartRetry = now.Add(maestroRetryDelay)
		}
	}
	if !m.blackoutUntil.IsZero() && !now.Before(m.blackoutUntil) {
		m.releaseHeld("blackout", &m.blackoutUntil)
	}
	if !m.strobeUntil.IsZero() && !now.Before(m.strobeUntil) {
		m.releaseHeld("strobe", &m.strobeUntil)
	}
	if m.takeoverID != "" || m.pendingShow != "" {
		m.tickTakeover(now)
		m.mu.Unlock()
		return
	}
	if m.manual != nil {
		pos := m.livePosition()
		if pos.source == "" || (m.follow.show.target != "" && !m.follow.positionOK) || pos == *m.manual {
			m.mu.Unlock()
			return
		}
		m.resumeFollow()
	}
	beat, valid := m.phase(now)
	if valid && m.midi.ready(m.cfg) {
		current := m.selectDeck(m.decks)
		if current == nil || current.SourceID != m.source {
			m.clearClock()
			m.mu.Unlock()
			return
		}
	}
	if !m.fallback.since.IsZero() {
		if !valid || m.socket == nil {
			m.mu.Unlock()
			return
		}
		packets := m.fallbackPackets(now)
		socket, show := m.socket, m.next
		m.mu.Unlock()
		if len(packets) > 0 {
			m.sendPackets(socket, packets, show)
		}
		return
	}
	if m.follow.show.target != "" {
		if !valid || m.socket == nil {
			m.mu.Unlock()
			return
		}
		packets := m.followPackets(now)
		socket := m.socket
		show := maestroShow{"/show", m.follow.showID}
		m.mu.Unlock()
		if len(packets) > 0 {
			m.sendPackets(socket, packets, show)
		}
		return
	}
	if valid && m.socket != nil && m.tagRequest.target.target != "" {
		packet := m.tagPacket(now)
		socket := m.socket
		m.mu.Unlock()
		if packet != nil {
			m.sendPackets(socket, [][]byte{packet}, maestroShow{})
		}
		return
	}
	// Look ahead by the lead time: Maestro needs a moment to load and start a show.
	ahead := beat + float64(m.cfg.LeadMS)/1000*m.bpm/60
	idx := int(math.Floor(ahead / float64(m.cfg.Phrase)))
	if !valid || m.socket == nil || idx <= m.boundary {
		m.mu.Unlock()
		return
	}
	previous := m.boundary
	m.boundary = idx
	show, socket := m.next, m.socket
	if idx != previous+1 || show.target == "" || show == m.last {
		m.mu.Unlock()
		return
	}
	if m.cfg.MCPPort != 0 && m.catalog.Reachable {
		m.tagRequest = tagPlayback{target: show}
		packet := m.tagPacket(now)
		m.mu.Unlock()
		if packet != nil {
			m.sendPackets(socket, [][]byte{packet}, maestroShow{})
		}
		return
	}
	if m.cfg.MCPPort != 0 {
		m.tagRequest = tagPlayback{target: show, attempts: 1, sent: now}
		m.wakeCatalog()
	}
	m.mu.Unlock()
	m.sendPackets(socket, [][]byte{oscMessage(show.address, show.target), oscMessage("/show/play")}, show)
}

func (m *maestro) sendPackets(socket *net.UDPConn, packets [][]byte, show maestroShow) {
	var err error
	for _, packet := range packets {
		if err = socket.SetWriteDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
			break
		}
		if _, err = socket.Write(packet); err != nil {
			break
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.fault = err.Error()
		socket.Close()
		m.socket = nil
		if m.cfg.AutoStart {
			m.autoStartRetry = time.Now().Add(maestroRetryDelay)
		}
		return
	}
	m.last = show
	m.fault = ""
}
func (m *maestro) run(stop <-chan struct{}) {
	defer close(m.done)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		m.watch(stop)
	}()
	defer func() { <-watched }()
	ticker := time.NewTicker(time.Second / 40)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			m.stop()
			m.mu.Lock()
			m.midi.close()
			m.mu.Unlock()
			return
		case now := <-ticker.C:
			m.mu.Lock()
			m.midi.poll(m.cfg, now)
			m.mu.Unlock()
			m.tick(now)
		}
	}
}
func (m *maestro) status() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	beat, valid := m.phase(now)
	decks := m.decks
	if now.Sub(m.seen) > 500*time.Millisecond {
		decks = nil
	}
	var source, next string
	if valid {
		source = m.source
		if m.socket != nil && m.next != m.last {
			next = m.next.target
		}
	}
	smokeOn, smokeConfirmed := m.smoke.status(now)
	master, masterConfirmed := m.master.status(now)
	return map[string]any{"controller": m.cfg.controllerKey(), "favoriteShows": m.favorites[m.cfg.controllerKey()], "version": maestroModVersion, "smokeOn": smokeOn, "smokeConfirmed": smokeConfirmed, "smokeRevision": m.smoke.revision,
		"liveMaster": master, "liveMasterConfirmed": masterConfirmed, "manual": m.manual != nil || m.takeoverID != "" || m.pendingShow != "", "manualShow": m.takeoverID, "showPending": !m.takeoverAt.IsZero(), "showError": m.takeoverError, "config": m.cfg, "armed": m.socket != nil, "starting": !m.autoStartRetry.IsZero(), "decks": decks, "source": source, "bpm": m.bpm,
		"beat": int(math.Floor(math.Mod(beat, float64(m.cfg.Phrase)))) + 1, "valid": valid, "next": next, "sent": m.last.target, "error": m.fault, "midi": m.midi.status(m.cfg), "catalog": m.catalog, "deckFollow": m.followStatus(), "planError": m.planError, "dim": m.dim}
}
