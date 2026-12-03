// Manual controls mirror the Flourish Live controller using Maestro's OSC input.
// The sending deck owns the temporary cue override and the blackout release timer.
package dmxstudio

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/Cd1s/EngineX-OS/docs/mods/src/modkit"
)

type livePosition struct {
	source, track string
	markerAt      int
}

// Both OSC controls can also change on another controller. Publish the last
// request until fresh MCP feedback arrives, then follow that controller state.
type liveFeedback[T comparable] struct {
	request    T
	requestAt  time.Time
	observed   T
	observedAt time.Time
}

func (s *liveFeedback[T]) observe(value *T, sampled time.Time) bool {
	if value == nil {
		s.observedAt = time.Time{}
		return false
	}
	// The MCP request may already be in flight when the DJ taps. OSC is UDP,
	// so allow a moment for an immediately following read to catch up too.
	if !s.requestAt.IsZero() && (sampled.Before(s.requestAt) ||
		(*value != s.request && sampled.Sub(s.requestAt) < 500*time.Millisecond)) {
		return false
	}
	s.observed, s.observedAt, s.requestAt = *value, sampled, time.Time{}
	return true
}

func (s *liveFeedback[T]) status(now time.Time) (*T, bool) {
	if !s.requestAt.IsZero() {
		value := s.request
		return &value, false
	}
	if !s.observedAt.IsZero() && now.Sub(s.observedAt) <= 6*time.Second {
		value := s.observed
		return &value, true
	}
	return nil, false
}

type smokeState struct {
	liveFeedback[bool]
	revision uint64
	owned    bool // this sender turned the fog on and still owes it a release
}

func (s *smokeState) observe(on *bool, sampled time.Time) {
	if s.liveFeedback.observe(on, sampled) && !*on {
		s.owned = false
	}
}

func (m *maestro) sendSmoke(on bool) error {
	if err := m.writeLive(triggerPacket("fog", on)); err != nil {
		return err
	}
	m.smoke.revision++
	m.smoke.request, m.smoke.requestAt, m.smoke.owned = on, time.Now(), on
	m.wakeCatalog()
	return nil
}

func (m *maestro) livePosition() livePosition {
	return livePosition{m.source, m.track, m.follow.markerAt}
}

func triggerPacket(name string, on bool) []byte {
	tag := ",F"
	if on {
		tag = ",T"
	}
	return oscString(oscString(nil, "/triggers/"+name), tag)
}

func (m *maestro) writeLive(packet []byte) error {
	if m.socket == nil {
		return modkit.Bad("Enable Send shows to Maestro on the sending deck")
	}
	if err := m.socket.SetWriteDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		return err
	}
	_, err := m.socket.Write(packet)
	return err
}

// A show takeover gates automatic output even after closing the panel or restarting the helper.
func (m *maestro) setTakeover(id string) error {
	if id != m.takeoverID {
		if err := modkit.SaveJSON(filepath.Join(m.dimmer.state, "manual-show.json"), id); err != nil {
			return err
		}
	}
	m.takeoverID, m.takeoverError = id, ""
	m.takeoverAt, m.takeoverCueAt = time.Time{}, time.Time{}
	return nil
}

func (m *maestro) chooseLiveShow(id string) error {
	if m.socket == nil || !m.catalog.Reachable || !planUUID.MatchString(id) {
		return modkit.Bad("Connect Maestro and enable OSC first")
	}
	for _, show := range m.catalog.Shows {
		if show.ID != id || show.Cues < 1 {
			continue
		}
		if err := m.setTakeover(id); err != nil {
			return err
		}
		m.takeoverAt = time.Now()
		if err := m.writeLive(oscMessage("/show", id)); err != nil {
			m.takeoverError = err.Error()
			m.takeoverAt = time.Time{}
			return err
		}
		m.wakeCatalog()
		return nil
	}
	return modkit.Bad("Show is unavailable on Maestro")
}

// Wait for fresh selection feedback before starting cue one. Never send the
// cue against the preceding show or repeatedly restart an automatic show.
func (m *maestro) tickTakeover(now time.Time) {
	if m.takeoverAt.IsZero() {
		return
	}
	if now.Sub(m.takeoverAt) > 10*time.Second {
		m.takeoverAt = time.Time{}
		m.takeoverError = "Show not confirmed. Tap the show to retry."
		return
	}
	if !m.catalog.Reachable || m.catalogAt.Before(m.takeoverAt) || m.catalog.Selected != m.takeoverID {
		return
	}
	if m.takeoverCueAt.IsZero() {
		if err := m.writeLive(oscCue(0)); err != nil {
			m.takeoverError, m.takeoverAt = err.Error(), time.Time{}
			return
		}
		m.takeoverCueAt = now
		m.wakeCatalog()
		return
	}
	p := m.catalog.Playing
	if !m.catalogAt.Before(m.takeoverCueAt) && p != nil && p.ShowID == m.takeoverID && p.Index == 1 && p.Status == "playing" {
		m.takeoverAt = time.Time{}
	}
}

func (m *maestro) liveAction(req map[string]any) error {
	control, _ := req["control"].(string)
	if !m.takeoverAt.IsZero() && (control == "cue" || control == "previous" || control == "next" || control == "playPause") {
		return modkit.Bad("Wait for the show to start")
	}
	var packet []byte
	override := false
	switch control {
	case "show":
		id, _ := req["showId"].(string)
		return m.chooseLiveShow(id)
	case "follow":
		if m.takeoverID != "" {
			if err := m.setTakeover(""); err != nil {
				return err
			}
			if beat, valid := m.phase(time.Now()); valid && m.cfg.Phrase > 0 {
				m.boundary = int((beat+float64(m.cfg.LeadMS)/1000*m.bpm/60)/float64(m.cfg.Phrase)) - 1
			}
		}
		m.resumeFollow()
		return nil
	case "cue":
		limit := 128 // OSC-only panels have no catalogue to supply a cue count.
		if show, present := req["showId"]; present {
			id, ok := show.(string)
			if !ok || id == "" || !m.catalog.Reachable || m.catalog.Selected != id {
				m.wakeCatalog()
				return modkit.Bad("The selected show has changed or is unavailable. Select its cue again")
			}
			if len(m.catalog.CueNames) == 0 {
				return modkit.Bad("The selected show has no available cues")
			}
		}
		if m.catalog.Reachable && len(m.catalog.CueNames) != 0 {
			limit = len(m.catalog.CueNames)
		}
		n, err := modkit.Integer(req["cue"], 1, float64(limit))
		if err != nil {
			return err
		}
		// /show/cue starts the indexed cue even when the show is paused.
		// A second transport message could change the cue the DJ just chose.
		packet, override = oscCue(n-1), true
	case "previous", "next":
		packet, override = oscMessage("/show/cue/"+control), true
	case "playPause":
		packet, override = oscMessage("/show/play_pause"), true
	case "smoke", "blackout", "strobe":
		on, ok := req["on"].(bool)
		if !ok {
			return modkit.Bad("Choose on or off")
		}
		if control == "smoke" {
			return m.sendSmoke(on)
		}
		until := &m.blackoutUntil
		if control == "strobe" {
			until = &m.strobeUntil
		}
		// Held-button heartbeats renew the lease without retriggering the effect.
		if !on || until.IsZero() || m.socket == nil {
			if err := m.writeLive(triggerPacket(control, on)); err != nil {
				return err
			}
		}
		*until = time.Time{}
		if on {
			*until = time.Now().Add(time.Second)
		}
		return nil
	case "master", "brightness", "excitement", "background", "motion/range", "motion/speed":
		level, err := modkit.Integer(req["percent"], 0, 100)
		if err != nil {
			return err
		}
		path := "/global/brightness"
		if control != "master" {
			zone, err := modkit.Integer(req["zone"], 1, 4)
			if err != nil || zone == 3 || ((control == "motion/range" || control == "motion/speed") && zone != 1) {
				return modkit.Bad("Choose a mapped lighting zone")
			}
			path = fmt.Sprintf("/live/%d/%s", zone, control)
			override = true
		}
		packet = oscFloat(path, float32(level)/100)
		if control == "master" {
			if err := m.writeLive(packet); err != nil {
				return err
			}
			m.master.request, m.master.requestAt = level, time.Now()
			m.dim.Global = level
			return nil
		}
	default:
		return modkit.Bad("Unknown live control")
	}
	if err := m.writeLive(packet); err != nil {
		return err
	}
	if override {
		pos := m.livePosition()
		m.manual = &pos
	}
	if control == "cue" || control == "next" || control == "previous" || control == "playPause" {
		m.wakeCatalog()
	}
	return nil
}

func (m *maestro) releaseHeld(name string, until *time.Time) {
	if until.IsZero() {
		return
	}
	if err := m.writeLive(triggerPacket(name, false)); err != nil {
		*until = time.Now().Add(250 * time.Millisecond)
		return
	}
	*until = time.Time{}
}

func (m *maestro) resumeFollow() {
	m.manual = nil
	m.last = maestroShow{}
	m.follow.asked = cueRequest{}
	m.fallback.done = false
}
