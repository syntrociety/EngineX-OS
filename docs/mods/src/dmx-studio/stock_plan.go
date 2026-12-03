package dmxstudio

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"path"
	"strings"
	"time"
)

// Stock r2 publishes a timing-only clock. Its existing linked-deck samples
// also contain track identity. Read that passive snapshot only for a playing
// deck that needs it, outside all clock, MIDI and OSC locks.
const stockPlanPoll = 250 * time.Millisecond

type stockShadowDeck struct {
	Deck       int      `json:"deck"`
	Link       string   `json:"link"`
	IP         string   `json:"ip"`
	Key        string   `json:"key"`
	Net        string   `json:"net"`
	Name       string   `json:"name"`
	Title      string   `json:"title"`
	Artist     string   `json:"artist"`
	DurationMS float64  `json:"durationMs"`
	PositionMS *float64 `json:"positionMs"`
	At         int64    `json:"at"`
	AgeMS      *int64   `json:"ageMs"`
	Playing    bool     `json:"playing"`
	Cue        bool     `json:"cue"`
	Stale      bool     `json:"stale"`
	Loading    bool     `json:"loading"`
	SongLoad   bool     `json:"songLoading"`
	Scratch    bool     `json:"scratch"`
}

type stockShadow struct {
	Own    []stockShadowDeck `json:"own"`
	OwnAge *int64            `json:"ownAgeMs"`
	Peers  []stockShadowDeck `json:"peerDecks"`
}

// source is the clock's local:N or peer:<Link UUID or IP>:N. Debug deck
// numbers are the original source numbers, before display-slot remapping.
func (s stockShadow) sample(d *deckSnapshot) (*stockShadowDeck, *int64) {
	rows := s.Own
	if d.Source == "peer" {
		rows = s.Peers
	}
	var match *stockShadowDeck
	age := s.OwnAge
	for i := range rows {
		r := &rows[i]
		if r.Deck != d.Deck {
			continue
		}
		source := fmt.Sprintf("local:%d", r.Deck)
		if d.Source == "peer" {
			owner := r.Link
			if owner == "" {
				owner = r.IP
			}
			if owner == "" {
				continue
			}
			source = fmt.Sprintf("peer:%s:%d", owner, r.Deck)
		}
		if source == d.SourceID {
			if match != nil {
				return nil, nil
			}
			match = r
			if d.Source == "peer" {
				age = r.AgeMS
			}
		}
	}
	return match, age
}

// r2 can synthesize Name from the display tags. The USB basename in Net is
// preferable when supplied. A peer loading a file from the other player's USB
// can have a network path but no local file key.
func (r stockShadowDeck) fileIdentity() (string, string) {
	key, name := r.Key, r.Name
	if strings.HasPrefix(r.Net, "net://") {
		authority, file, ok := strings.Cut(strings.TrimPrefix(r.Net, "net://"), "/")
		if !ok || authority == "" || file == "" || strings.HasSuffix(file, "/") {
			return "", ""
		}
		name = path.Base(file)
		if decoded, err := url.PathUnescape(name); err == nil && !strings.Contains(decoded, "/") {
			name = decoded
		}
		if key == "" {
			key = r.Net
		}
	}
	return key, name
}

// All available recording evidence must agree. Distinct filenames in an
// installed plan are explicit aliases, not a fuzzy match on the song name.
func (r stockShadowDeck) matchPlan(plans map[string]*trackPlan, name string) (tag, title string) {
	for k, plan := range plans {
		fileMatch := name != "" && plan.matches(name)
		titleMatch := r.Title != "" && plan.matches(r.Title)
		if (name != "" && !fileMatch) || (r.Title != "" && !titleMatch) {
			continue
		}
		if !fileMatch && !(titleMatch && r.DurationMS == float64(plan.DurationMS)) {
			continue
		}
		// With a known filename allow the subsecond padding of different
		// encodings of the same recording. A different length is a different cut.
		if r.DurationMS > 0 && math.Abs(r.DurationMS-float64(plan.DurationMS)) > 1000 {
			continue
		}
		if r.Name != "" && !plan.matches(r.Name) {
			generated := strings.TrimSpace(r.Artist+" - "+r.Title) + path.Ext(r.Name)
			if !titleMatch || !(strings.EqualFold(r.Name, generated) || strings.EqualFold(r.Name, r.Title+path.Ext(r.Name))) {
				continue
			}
		}
		if tag != "" {
			return "", "" // two plans identify the same recording
		}
		tag, title = k, r.Title
		if title == "" {
			title = name
		}
	}
	return tag, title
}

type stockPlanProbe struct {
	source, key, netPath, tag string
	reportAt                  int64
	checked                   time.Time
	confirmed                 bool
}

// A fresh clock and shadow sample must describe the same transport. Stock r2
// carries local positions from At, peer positions from local receipt time.
func (f *Feature) matchStockPlan(decks []deckSnapshot) bool {
	m := f.maestro
	m.mu.Lock()
	d := m.selectDeck(decks)
	armed, plans := m.socket != nil, m.plans // plans are immutable after startup
	m.mu.Unlock()
	previous := f.stockPlan
	f.stockPlan = stockPlanProbe{}
	if !armed || len(plans) == 0 || d == nil || (d.Source != "local" && d.Source != "peer") {
		return false
	}
	for i := range decks {
		row := &decks[i]
		if row.TrackKey != "" || row.LightTag != "" || row.Title != "" || len(row.LightCues) != 0 || (row != d && row.SourceID == d.SourceID) {
			return false // a richer gateway, or more than one row for this source
		}
	}
	addr, _, err := parseHTTPBase(f.webUIURL)
	host, _, splitErr := net.SplitHostPort(addr)
	if err != nil || splitErr != nil || !net.ParseIP(host).IsLoopback() {
		return false
	}
	var shadow stockShadow
	start := time.Now()
	if err := f.fetchJSON("/v1/enginex/debug/shadow", &shadow); err != nil {
		return true
	}
	now := time.Now()
	r, age := shadow.sample(d)
	if r == nil || age == nil || *age < 0 || *age > 750 || !r.Playing || r.Cue || r.Stale || r.Loading || r.SongLoad || r.Scratch || r.PositionMS == nil ||
		d.At > now.UnixMilli()+50 || now.UnixMilli()-d.At > 250 {
		return true
	}
	reportAt := now.UnixMilli() - *age
	anchor := reportAt
	if d.Source == "local" && r.At > 0 {
		anchor = r.At
	}
	rate := 1 + d.Pitch/100
	if d.Pitch == 0 && d.BPM > 0 && d.CurrentBPM > 0 {
		rate = d.CurrentBPM / d.BPM
	}
	if anchor > now.UnixMilli()+50 || rate <= 0 || *r.PositionMS < 0 ||
		math.Abs(*r.PositionMS+float64(d.At-anchor)*rate-d.PositionMS) > 85 {
		return true
	}
	key, name := r.fileIdentity()
	if key == "" {
		return true
	}
	tag, title := r.matchPlan(plans, name)
	if tag == "" {
		return true
	}
	f.stockPlan = stockPlanProbe{source: d.SourceID, key: key, netPath: r.Net, tag: tag, reportAt: reportAt, checked: now}
	if previous.source != d.SourceID || previous.key != key || previous.netPath != r.Net || previous.tag != tag || now.Sub(previous.checked) > 750*time.Millisecond {
		return true
	}
	// The gateway measured age somewhere between request and response. Use
	// non-overlapping bounds so two slow reads of one report cannot confirm it.
	if reportAt+2 < previous.reportAt {
		return true
	}
	f.stockPlan.confirmed = previous.confirmed || start.UnixMilli()-*age > previous.reportAt+2
	if f.stockPlan.confirmed {
		d.TrackKey, d.Title, d.PlanTag = key, title, tag
	}
	return true
}
