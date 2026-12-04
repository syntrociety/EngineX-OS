package webui

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/lighting"
)

// Only the light tag and named lighting markers are shared with paired players.
var lightMarker = regexp.MustCompile(`\[licht:([a-z0-9][a-z0-9_-]{0,31})\]`)
var lightingUSBSlot = regexp.MustCompile(` \(USB [0-9]+\)$`)

func oneLightTag(comment string) string {
	var tag string
	for _, match := range lightMarker.FindAllStringSubmatch(comment, -1) {
		if tag != "" && tag != match[1] {
			return ""
		}
		tag = match[1]
	}
	return tag
}

type lightLookup struct {
	path, key, tag string
	cues           []lighting.Marker
	retry          time.Time
}

// Resolve changes on the source player. The read-only query runs without the
// shadow mutex; at most one lookup per deck is in flight.
func (sh *shadowState) lightTag(deck int, path, key string) (string, []lighting.Marker) {
	return sh.cachedLightTag(&sh.lightCache, deck, path, key)
}

func (sh *shadowState) cachedLightTag(cache *[5]*lightLookup, deck int, path, key string) (string, []lighting.Marker) {
	if deck < 1 || deck > 4 {
		return "", nil
	}
	sh.lightMu.Lock()
	prev := cache[deck]
	if path == "" {
		cache[deck] = nil
		sh.lightMu.Unlock()
		return "", nil
	}
	if prev != nil && prev.path == path && prev.key == key && (prev.retry.IsZero() || time.Now().Before(prev.retry)) {
		tag, cues := prev.tag, prev.cues
		sh.lightMu.Unlock()
		return tag, cues
	}
	entry := &lightLookup{path: path, key: key, retry: time.Now().Add(5 * time.Second)}
	cache[deck] = entry
	sh.lightMu.Unlock()
	file := sh.lightingFile(path)
	lib := engineLibrary(file, sh.dataRoot, sh.mediaRoot)
	rel, err := filepath.Rel(lib, file)
	if err != nil {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	for _, name := range []string{"m.db", "stm.db"} {
		db, e := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: filepath.Join(lib, "Database2", name)}).String()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(100)")
		if e != nil {
			continue
		}
		var comment string
		var id int64
		e = db.QueryRowContext(ctx, `SELECT id,coalesce(substr(comment,1,4096),'') FROM Track WHERE path=? ORDER BY id DESC LIMIT 1`, filepath.ToSlash(rel)).Scan(&id, &comment)
		var cues []lighting.Marker
		tag := oneLightTag(comment)
		var readErr error
		if e == nil && tag != "" {
			cues, readErr = libraryLightCues(ctx, db, id)
		}
		db.Close()
		if e == nil {
			sh.lightMu.Lock()
			if cache[deck] == entry {
				entry.tag, entry.cues = tag, cues
				if readErr == nil || readErr == sql.ErrNoRows {
					entry.retry = time.Time{}
				}
			}
			sh.lightMu.Unlock()
			return tag, cues
		}
	}
	return "", nil
}

func libraryLightCues(ctx context.Context, db *sql.DB, trackID int64) ([]lighting.Marker, error) {
	var track, pads, saved []byte
	err := db.QueryRowContext(ctx, `SELECT substr(trackData,1,4097),substr(quickCues,1,65537),substr(loops,1,65537)
		FROM PerformanceData WHERE trackId=? LIMIT 1`, trackID).Scan(&track, &pads, &saved)
	if err != nil {
		return nil, err
	}
	deck, err := enginedb.ParseDeckCuesAndLoops(track, pads, saved, 0)
	if err != nil {
		return nil, err
	}
	var markers []lighting.Marker
	add := func(label string, samples float64) {
		if code := lighting.CodeFromLabel(label); code != "" {
			markers = append(markers, lighting.Marker{AtMS: int(math.Round(samples * 1000 / deck.SampleRate)), Code: code})
		}
	}
	for _, cue := range deck.HotCues {
		if cue != nil {
			add(cue.Name, cue.Samples)
		}
	}
	for _, loop := range deck.Loops {
		if loop != nil {
			add(loop.Name, loop.StartSamples)
		}
	}
	return markers, nil
}

func (sh *shadowState) lightingFile(path string) string {
	file := path
	if rel, err := filepath.Rel(sh.mediaRoot, file); err == nil && filepath.IsLocal(rel) {
		volume, audio, ok := strings.Cut(rel, string(filepath.Separator))
		label := lightingUSBSlot.ReplaceAllString(volume, "")
		// A USB label can itself end in a slot-like suffix. Never substitute
		// another drive when the originally named mount is present.
		if ok && label != "" && label != volume {
			if _, err := os.Stat(filepath.Join(sh.mediaRoot, volume)); os.IsNotExist(err) {
				if candidate := filepath.Join(sh.mediaRoot, label, audio); regularAudioFile(candidate) {
					file = candidate
				}
			}
		}
	}
	return file
}

// A peer playing a network track can report only its net URL. When this
// player owns the source volume, recover the lighting identity for the Mod
// clock only. Shadow audio copies and /peer/decks keep their original keys.
func (sh *shadowState) peerClockLighting(c *clockDeck, netPath, owner string) {
	if c.TrackKey != "" && c.LightTag != "" && len(c.LightCues) > 0 || owner == "" {
		return
	}
	rest, ok := strings.CutPrefix(netPath, "net://")
	host, _, _ := strings.Cut(rest, "/")
	if !ok || !strings.EqualFold(strings.Trim(host, "{}"), strings.Trim(owner, "{}")) {
		return
	}
	raw := netPathFile(netPath, sh.dataRoot, sh.mediaRoot)
	if raw == "" || !slices.Contains(shadowAudioExt, strings.ToLower(filepath.Ext(raw))) {
		return
	}
	file := sh.lightingFile(raw)
	st, err := os.Stat(file)
	if err != nil || !st.Mode().IsRegular() {
		return
	}
	key := fmt.Sprintf("library:%x", fnvSum(fmt.Sprintf("%s %d %d", netPath, st.Size(), st.ModTime().UnixNano())))
	tag, cues := sh.cachedLightTag(&sh.peerLightCache, c.Deck, file, key)
	if tag == "" || c.LightTag != "" && c.LightTag != tag {
		return
	}
	c.LightTag = tag
	if len(c.LightCues) == 0 {
		c.LightCues = cues
	}
	if c.TrackKey == "" {
		c.TrackKey = key
	}
}
