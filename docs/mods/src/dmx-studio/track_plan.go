package dmxstudio

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/lighting"
)

type planMarker struct {
	AtMS  int    `json:"atMs"`
	CueID string `json:"cueId"`
}
type trackPlan struct {
	Version    int          `json:"version"`
	ShowID     string       `json:"showId"`
	DurationMS int          `json:"durationMs"`
	Titles     []string     `json:"titles"`
	Markers    []planMarker `json:"markers"`
}

var planUUID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

func readTrackPlan(path string) (*trackPlan, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil {
		return nil, err
	}
	var p trackPlan
	if len(data) > 1<<20 || json.Unmarshal(data, &p) != nil || p.Version != 1 || !planUUID.MatchString(p.ShowID) ||
		p.DurationMS <= 0 || p.DurationMS > 24*60*60*1000 || len(p.Markers) == 0 || len(p.Markers) > 4096 ||
		p.Markers[0].AtMS != 0 || len(p.Titles) == 0 || len(p.Titles) > 16 {
		return nil, errors.New("invalid track plan")
	}
	for _, t := range p.Titles {
		if strings.TrimSpace(t) == "" || len(t) > 512 {
			return nil, errors.New("invalid track name")
		}
	}
	previous := -1
	for _, s := range p.Markers {
		if s.AtMS <= previous || s.AtMS >= p.DurationMS || !planUUID.MatchString(s.CueID) {
			return nil, errors.New("invalid lighting cue")
		}
		previous = s.AtMS
	}
	return &p, nil
}
func (m *maestro) loadPlans(dirs ...string) error {
	plans := map[string]*trackPlan{}
	for _, dir := range dirs {
		entries, err := os.ReadDir(filepath.Join(dir, "track-plans"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, e := range entries {
			if !e.Type().IsRegular() || filepath.Ext(e.Name()) != ".json" {
				continue
			}
			p, err := readTrackPlan(filepath.Join(dir, "track-plans", e.Name()))
			if err != nil {
				return err
			}
			tag := strings.ReplaceAll(p.ShowID, "-", "")
			if seen[tag] || len(plans) >= 128 && plans[tag] == nil {
				return errors.New("duplicate track plan or too many track plans")
			}
			seen[tag] = true
			plans[tag] = p
		}
	}
	m.plans = plans
	return nil
}

func (p *trackPlan) cueAt(ms float64) (string, int) {
	if ms < 0 || ms >= float64(p.DurationMS) || math.IsNaN(ms) {
		return "", -1
	}
	i := sort.Search(len(p.Markers), func(i int) bool { return float64(p.Markers[i].AtMS) > ms })
	if i == 0 {
		return "", -1
	}
	return p.Markers[i-1].CueID, p.Markers[i-1].AtMS
}
func (p *trackPlan) matches(title string) bool {
	for _, s := range p.Titles {
		if strings.EqualFold(strings.TrimSpace(title), s) {
			return true
		}
	}
	return false
}

type cueRequest struct {
	id    string
	index int
	at    time.Time
}
type deckFollow struct {
	markerAt   int
	plan       *trackPlan
	show       maestroShow
	showID     string
	code       string
	positionOK bool
	cue        string
	message    string
	asked      cueRequest
	load       time.Time
}

// A library plan belongs to this particular deck load. An empty code before its
// first marker selects the opening cue of the tagged show.
func libraryCodeAt(markers []lighting.Marker, ms float64) (string, int, bool) {
	if len(markers) > 16 || !(ms >= 0 && ms < 86400000) {
		return "", -1, false
	}
	at, code, unique := -1, "", true
	for _, marker := range markers {
		if marker.AtMS < 0 || marker.AtMS >= 86400000 || !lighting.ValidCode(marker.Code) {
			return "", -1, false
		}
		if float64(marker.AtMS) > ms || marker.AtMS < at {
			continue
		}
		if marker.AtMS == at {
			unique = unique && code == marker.Code
		} else {
			at, code, unique = marker.AtMS, marker.Code, true
		}
	}
	return code, at, unique
}

func (m *maestro) observeFollow(d *deckSnapshot, now time.Time) {
	var plan *trackPlan
	var show maestroShow
	if d.PlanTag != "" {
		plan = m.plans[d.PlanTag]
		if plan != nil {
			show = maestroShow{"/show", plan.ShowID}
		}
	} else if d.TrackKey != "" && d.LightTag != "" {
		if len(d.LightCues) > 0 {
			show = m.cfg.showForTag(d.LightTag)
		} else if m.cfg.Shows[d.LightTag] == "" {
			plan = m.plans[d.LightTag]
			if plan != nil {
				show = maestroShow{"/show", plan.ShowID}
			}
		}
	}
	f := &m.follow
	if f.plan != plan || f.show != show || m.source != d.SourceID || m.track != d.TrackKey {
		*f = deckFollow{plan: plan, show: show}
	}
	if show.target == "" {
		return
	}
	f.positionOK = d.At == 0 || (now.UnixMilli()-d.At <= 500 && d.At <= now.UnixMilli()+100)
	if !f.positionOK {
		f.cue = ""
		return
	}
	if plan != nil {
		f.cue = ""
		if plan.matches(d.Title) {
			f.cue, f.markerAt = plan.cueAt(d.PositionMS)
		}
		return
	}
	f.code, f.markerAt, f.positionOK = libraryCodeAt(d.LightCues, d.PositionMS)
}

func oscCue(index int) []byte {
	data := oscString(oscString(nil, "/show/cue"), ",i")
	return binary.BigEndian.AppendUint32(data, uint32(index))
}

// followPackets runs under mu. It uses the deck position sampled by observe, including backwards
// jumps. Never advance time here: extrapolating into a cue just beyond a loop end would flash it.
func (m *maestro) followPackets(now time.Time) [][]byte {
	f := &m.follow
	if f.show.target == "" {
		return nil
	}
	f.message = ""
	if !f.positionOK || (f.plan != nil && f.cue == "") {
		f.cue = ""
		f.message = "Check track position or conflicting lighting markers"
		return nil
	}
	if !m.catalog.Reachable {
		f.message = "Waiting for Maestro MCP"
		return nil
	}
	var info *catalogShow
	for i := range m.catalog.Shows {
		item := &m.catalog.Shows[i]
		if (f.show.address == "/show" && item.ID == f.show.target) || (f.show.address == "/show/name" && item.Name == f.show.target) {
			if info != nil {
				f.cue = ""
				f.message = "More than one Maestro show matches this tag"
				return nil
			}
			info = item
		}
	}
	if info == nil {
		f.message = "Track show is missing from Maestro"
		return nil
	}
	if f.showID != info.ID {
		f.showID, f.asked, f.load = info.ID, cueRequest{}, time.Time{}
	}
	if f.plan == nil {
		f.cue = info.firstCue
		if f.code != "" {
			f.cue = info.cueCodes[f.code]
			if f.cue == "" {
				f.message = "Missing or duplicate cue code " + f.code + " in " + info.Name
				return nil
			}
		}
	}
	index, ok := info.holdCues[f.cue]
	if !ok || !info.allHold {
		f.message = "Check cue IDs and hold times on Maestro"
		return nil
	}
	if m.catalog.Selected != info.ID {
		f.asked = cueRequest{}
		if f.load.IsZero() || now.Sub(f.load) >= 1500*time.Millisecond {
			f.load = now
			m.wakeCatalog()
			return [][]byte{oscMessage("/show", info.ID)}
		}
		f.message = "Loading track show"
		return nil
	}
	f.load = time.Time{}
	playing := m.catalog.Playing
	confirmed := playing != nil && playing.Status == "playing" && playing.ShowID == info.ID && playing.CueID == f.cue
	if f.asked.id == f.cue && f.asked.index == index {
		if confirmed || m.catalogAt.Before(f.asked.at) || now.Sub(f.asked.at) < 700*time.Millisecond {
			return nil
		}
	}
	// A fresh cue following a jump must be sent even if the last (older) MCP reply
	// happened to name it: the intervening OSC request may already have changed the desk.
	f.asked = cueRequest{id: f.cue, index: index, at: now}
	m.wakeCatalog()
	return [][]byte{oscCue(index)}
}
func (m *maestro) wakeCatalog() {
	select {
	case m.catalogWake <- struct{}{}:
	default:
	}
}
func (m *maestro) followStatus() map[string]any {
	f := m.follow
	if f.show.target == "" {
		return nil
	}
	confirmed := f.asked.id != "" && f.asked.id == f.cue && f.message == "" && !m.catalogAt.Before(f.asked.at) && m.catalog.Reachable && m.catalog.Playing != nil &&
		m.catalog.Playing.ShowID == f.showID && m.catalog.Playing.CueID == f.asked.id && m.catalog.Playing.Status == "playing"
	return map[string]any{"requested": f.asked.id, "index": f.asked.index + 1, "confirmed": confirmed, "message": f.message, "target": f.cue}
}
