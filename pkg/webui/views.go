package webui

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// uiViews is the deck's five Layout Manager views (#99): Engine has three and
// forgets the selected one at every start, so the QML keeps its own here. A
// view is a snapshot of the layout settings, by name: strings (a setting's
// current name) and booleans (switches). Loopback only (/v1/).
type uiViews struct {
	Active int                       `json:"active"`
	Views  map[string]map[string]any `json:"views"`
}

const (
	viewsFile              = "views.json"
	linkedViewMigratedFile = "linked-view-migrated"
)

func (s *Server) isPlayerOrUnmockedBoard() bool {
	board := imagePrefix(deviceCompatible())
	return board == "" || playerBoards[board]
}

// readViewsLocked must be called with uiMu held.
func (s *Server) readViewsLocked() uiViews {
	v := uiViews{Active: 1}
	b, err := os.ReadFile(filepath.Join(s.uiDir(), viewsFile))
	if err == nil && (json.Unmarshal(b, &v) != nil || v.valid() != nil) {
		v = uiViews{Active: 1} // a damaged file: start over on View 1
	}
	if v.Views == nil {
		v.Views = map[string]map[string]any{}
	}
	return v
}

// setActiveViewWaveformsLocked ensures the active view in views.json records 2 or 4
// Decks/Waveforms so Show Linked Player starts on Paired Player (2) or 4 Decks (4).
// Caller holds uiMu.
func (s *Server) setActiveViewWaveformsLocked(two bool) error {
	v := s.readViewsLocked()
	key := strconv.Itoa(v.Active)
	snap := v.Views[key]
	if snap == nil {
		snap = map[string]any{"pads": false}
	}
	if two {
		snap["deckCount"] = "2 Decks"
		snap["waveformCount"] = "2 Waveforms"
	} else {
		snap["deckCount"] = "4 Decks"
		snap["waveformCount"] = "4 Waveforms"
	}
	v.Views[key] = snap
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeAtomic(s.uiDir(), viewsFile, b)
}

func (s *Server) markLinkedViewMigratedLocked() {
	_ = writeAtomic(s.uiDir(), linkedViewMigratedFile, []byte("1\n"))
}

func hasFourDeckWaveformConf(uiDir string) bool {
	b, _ := readSettingsBytes(uiDir)
	fourDeck := false
	for _, line := range strings.Split(string(b), "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && key == "four_deck_waveform" {
			fourDeck = val == "1" || strings.EqualFold(val, "true")
		}
	}
	return fourDeck
}

// migrateLinkedViewLocked performs the one-time upgrade from legacy Linked View
// (Stock / Paired Player / 4 Decks) to Show Linked Player (Off / On following
// Waveforms 2 vs 4). Caller holds uiMu.
func (s *Server) migrateLinkedViewLocked() {
	if !s.isPlayerOrUnmockedBoard() {
		return
	}
	confPath := filepath.Join(s.uiDir(), "settings.conf")
	b, err := os.ReadFile(confPath)
	if err != nil {
		return
	}
	lines := strings.Split(string(b), "\n")
	fourDeck, paired := false, false
	for _, line := range lines {
		key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "four_deck_waveform":
			fourDeck = val == "1" || strings.EqualFold(val, "true")
		case "paired_view":
			paired = val == "1" || strings.EqualFold(val, "true")
		}
	}
	if !fourDeck {
		return
	}
	if paired {
		if err := s.setActiveViewWaveformsLocked(true); err != nil {
			return
		}
		kept := make([]string, 0, len(lines))
		for _, line := range lines {
			if !strings.HasPrefix(strings.TrimSpace(line), "paired_view=") {
				kept = append(kept, line)
			}
		}
		if len(kept) != len(lines) {
			if err := writeAtomic(s.uiDir(), "settings.conf", []byte(strings.Join(kept, "\n"))); err != nil {
				return
			}
		}
		s.markLinkedViewMigratedLocked()
		return
	}
	if _, err := os.Stat(filepath.Join(s.uiDir(), linkedViewMigratedFile)); err == nil {
		return
	}
	if err := s.setActiveViewWaveformsLocked(false); err != nil {
		return
	}
	s.markLinkedViewMigratedLocked()
}

func (v uiViews) valid() error {
	if v.Active < 1 || v.Active > 5 {
		return errors.New("views: active must be 1..5")
	}
	for k, snap := range v.Views {
		if n, err := strconv.Atoi(k); err != nil || n < 1 || n > 5 || k != strconv.Itoa(n) {
			return errors.New("views: views are 1..5")
		}
		if len(snap) > 32 {
			return errors.New("views: too many settings")
		}
		for name, val := range snap {
			s, isString := val.(string)
			if _, isBool := val.(bool); len(name) == 0 || len(name) > 32 || !isBool && (!isString || len(s) > 64) {
				return errors.New("views: settings are short names with a string or a boolean")
			}
		}
	}
	return nil
}

func (s *Server) viewsGet(w http.ResponseWriter, r *http.Request) {
	s.uiMu.Lock()
	s.migrateLinkedViewLocked()
	v := s.readViewsLocked()
	s.uiMu.Unlock()
	respond(w, v)
}

func (s *Server) viewsPost(w http.ResponseWriter, r *http.Request) {
	var v uiViews
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&v); err != nil {
		fail(w, 400, err)
		return
	}
	if err := v.valid(); err != nil {
		fail(w, 400, err)
		return
	}
	b, _ := json.Marshal(v)
	s.uiMu.Lock()
	err := writeAtomic(s.uiDir(), viewsFile, b)
	if err == nil && s.isPlayerOrUnmockedBoard() && hasFourDeckWaveformConf(s.uiDir()) {
		s.markLinkedViewMigratedLocked()
	}
	s.uiMu.Unlock()
	if err != nil {
		fail(w, 500, err)
		return
	}
	respond(w, map[string]bool{"ok": true})
}

// writeAtomic replaces dir/name with data, never leaving a partial file.
func writeAtomic(dir, name string, data []byte) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o644)
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, name))
}
