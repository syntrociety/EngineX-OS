package webui

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Overridable paths for testing off the deck hardware.
var (
	audioXrunsStatePath = "/run/enginex/audio-xruns"
	procAsoundDir       = "/proc/asound"
)

// AudioPCMStatus describes an ALSA playback substream read from /proc/asound.
type AudioPCMStatus struct {
	Card        string `json:"card"`
	Device      string `json:"device"`
	Substream   string `json:"substream"`
	State       string `json:"state"`
	TriggerTime string `json:"triggerTime,omitempty"`
}

// AudioXrunsSnapshot captures the hook's live ALSA playback xrun counters
// alongside current /proc/asound playback substream states (#235).
type AudioXrunsSnapshot struct {
	HookActive       bool             `json:"hookActive"`
	PID              int              `json:"pid"`
	Xruns            uint64           `json:"xruns"`
	EBADFDRecoveries uint64           `json:"ebadfdRecoveries"`
	LastXrunAt       int64            `json:"lastXrunAt"`
	RateHz           uint32           `json:"rateHz"`
	UpdatedAt        int64            `json:"updatedAt,omitempty"`
	PCM              []AudioPCMStatus `json:"pcm"`
}

func sanitizeDiagField(s string) string {
	s = strings.TrimSpace(s)
	return strings.Map(func(r rune) rune {
		if r < 0x21 || r > 0x7e {
			return '_'
		}
		return r
	}, s)
}

func readAudioXruns() AudioXrunsSnapshot {
	snap := AudioXrunsSnapshot{PCM: []AudioPCMStatus{}}
	if b, err := os.ReadFile(audioXrunsStatePath); err == nil {
		if fi, statErr := os.Stat(audioXrunsStatePath); statErr == nil {
			snap.UpdatedAt = fi.ModTime().Unix()
		}
		var parsed bool
		for _, line := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
			if !ok {
				continue
			}
			switch k {
			case "pid":
				if n, err := strconv.Atoi(v); err == nil && n > 0 {
					snap.PID = n
					parsed = true
				}
			case "xruns":
				if n, err := strconv.ParseUint(v, 10, 64); err == nil {
					snap.Xruns = n
					parsed = true
				}
			case "ebadfd_recoveries":
				if n, err := strconv.ParseUint(v, 10, 64); err == nil {
					snap.EBADFDRecoveries = n
				}
			case "last_xrun_at":
				if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
					snap.LastXrunAt = n
				}
			case "rate":
				if n, err := strconv.ParseUint(v, 10, 32); err == nil {
					snap.RateHz = uint32(n)
				}
			}
		}
		snap.HookActive = parsed
	}
	snap.PCM = readProcAsoundPCM(procAsoundDir)
	return snap
}

func readProcAsoundPCM(root string) []AudioPCMStatus {
	out := []AudioPCMStatus{}
	if root == "" {
		return out
	}
	matches, err := filepath.Glob(filepath.Join(root, "card*", "pcm*p", "sub*", "status"))
	if err != nil || len(matches) == 0 {
		return out
	}
	slices.Sort(matches)
	for _, p := range matches {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		b, readErr := io.ReadAll(io.LimitReader(f, 4096))
		_ = f.Close()
		if readErr != nil {
			continue
		}
		sub := filepath.Dir(p)
		dev := filepath.Dir(sub)
		card := filepath.Dir(dev)
		st := AudioPCMStatus{
			Card:      filepath.Base(card),
			Device:    filepath.Base(dev),
			Substream: filepath.Base(sub),
			State:     "unknown",
		}
		for _, line := range strings.Split(string(b), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			if trimmed == "closed" {
				st.State = "closed"
				break
			}
			if k, v, ok := strings.Cut(trimmed, ":"); ok {
				key := strings.TrimSpace(k)
				val := strings.TrimSpace(v)
				switch key {
				case "state":
					if val != "" {
						st.State = sanitizeDiagField(val)
					}
				case "trigger_time":
					if val != "" {
						st.TriggerTime = sanitizeDiagField(val)
					}
				}
			}
		}
		out = append(out, st)
	}
	return out
}

func formatAudioXrunsHeader(snap AudioXrunsSnapshot) string {
	hook := "inactive"
	if snap.HookActive {
		hook = "active"
	}
	pcmParts := make([]string, 0, len(snap.PCM))
	for _, p := range snap.PCM {
		pcmParts = append(pcmParts, fmt.Sprintf("%s/%s/%s:%s",
			sanitizeDiagField(p.Card),
			sanitizeDiagField(p.Device),
			sanitizeDiagField(p.Substream),
			sanitizeDiagField(p.State)))
	}
	pcm := "none"
	if len(pcmParts) > 0 {
		pcm = strings.Join(pcmParts, ",")
	}
	return fmt.Sprintf("# audio-xruns: hook=%s xruns=%d ebadfd_recoveries=%d last_xrun_at=%d rate=%d pid=%d pcm=%s\n",
		hook, snap.Xruns, snap.EBADFDRecoveries, snap.LastXrunAt, snap.RateHz, snap.PID, pcm)
}

func (s *Server) audioXruns(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	respond(w, readAudioXruns())
}
