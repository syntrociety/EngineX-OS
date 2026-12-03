package webui

import (
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/lighting"
	"github.com/Cd1s/EngineX-OS/pkg/rekordbox"
)

func TestLightingTagOnSourceAndPeerClock(t *testing.T) {
	root := t.TempDir()
	audio := filepath.Join(root, "USB", "Music", "track.wav")
	dir := filepath.Join(root, "USB", "Engine Library", "Database2")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TABLE Track (id INTEGER, path TEXT, comment TEXT); INSERT INTO Track VALUES (1,'../Music/track.wav','notes [licht:peak]')"); err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(audio), 0755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(audio, nil, 0600); err != nil {
		t.Fatal(err)
	}
	sh := shadowState{mediaRoot: root, dataRoot: t.TempDir()}
	tag, _ := sh.lightTag(1, audio, "track")
	if tag != "peak" {
		t.Fatalf("library tag %q", tag)
	}
	decorated := filepath.Join(root, "USB (USB 1)", "Music", "track.wav")
	if got, _ := sh.lightTag(2, decorated, "usb"); got != tag {
		t.Fatalf("USB slot label: tag was %q, want %q", got, tag)
	}
	if err = os.Mkdir(filepath.Join(root, "USB (USB 1)"), 0755); err != nil {
		t.Fatal(err)
	}
	if got, _ := sh.lightTag(3, decorated, "literal-label"); got != "" {
		t.Fatalf("different mounted volume picked up tag %q", got)
	}
	d := deckState{Deck: 1, Key: "track", LightTag: tag}
	now := time.Now()
	clock := carriedClockDeck(d, "peer", "peer:B:1", now, now)
	if clock.TrackKey != "track" || clock.LightTag != "peak" {
		t.Fatalf("peer: %+v", clock)
	}
	if oneLightTag("[licht:one] [licht:two]") != "" || oneLightTag("[licht:one] [licht:one]") != "one" {
		t.Fatal("ambiguous or repeated tags")
	}
}

// Both decks use the USB on the sender. For a track loaded over Engine Link
// the other player can send title, net and position but no file key or tag.
func TestPeerClockResolvesTrackFromSendersUSB(t *testing.T) {
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	sh := s.shadow
	sh.mediaRoot = t.TempDir()
	root := filepath.Join(sh.mediaRoot, "DJ")
	for _, dir := range []string{"Music", "Engine Library/Database2"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	const name = " Selected Mix.mp3"
	file := filepath.Join(root, "Music", name)
	if err := os.WriteFile(file, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(root, "Engine Library", "Database2", "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TABLE Track(id INTEGER, path TEXT, comment TEXT); INSERT INTO Track VALUES(1, ?, '[licht:abc123]');", "../Music/"+name); err != nil {
		t.Fatal(err)
	}
	const track = "net://media-owner/DJ (USB 1)/Music/" + name
	readClock := func(d deckState, age time.Duration) []clockDeck {
		t.Helper()
		now := time.Now()
		sh.mu.Lock()
		sh.own = []deckState{{Deck: 1, Link: "{Media-Owner}", Key: "left", LightTag: "left-tag"}}
		sh.ownAt = now
		d.Link = "{other-player}"
		sh.peerDecks = map[int]peerDeck{d.Deck: {deckState: d, at: now.Add(-age)}}
		sh.mu.Unlock()
		w := httptest.NewRecorder()
		s.deckClockGet(w, httptest.NewRequest("GET", "/v1/enginex/clock", nil))
		var reply struct{ Decks []clockDeck }
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		if reply.Decks[0].TrackKey != "left" || reply.Decks[0].LightTag != "left-tag" {
			t.Fatal(reply.Decks[0])
		}
		return reply.Decks[1:]
	}
	right := deckState{Deck: 2, Title: "Selected Mix", Net: track, PositionMS: 103839}
	c := readClock(right, 0)[0]
	if c.Source != "peer" || c.TrackKey == "" || c.LightTag != "abc123" || c.PositionMS != right.PositionMS || c.Deck != 2 {
		t.Fatalf("network-loaded track: %+v", c)
	}
	if next := readClock(right, 0)[0]; next.TrackKey != c.TrackKey {
		t.Fatal("unstable key")
	}
	right.Deck = 4
	if c := readClock(right, 0)[0]; c.Deck != 4 || c.LightTag != "abc123" {
		t.Fatalf("layer B: %+v", c)
	}
	if old := readClock(right, 3*time.Second); len(old) != 0 {
		t.Fatalf("stale: %+v", old)
	}
	right.Net = "net://unrelated/DJ (USB 1)/Music/" + name
	if c := readClock(right, 0)[0]; c.LightTag != "" || c.TrackKey != "" {
		t.Fatalf("foreign volume: %+v", c)
	}
	right.Net = track
	right.Key = "from-source"
	right.LightTag = "other-tag"
	if c := readClock(right, 0)[0]; c.LightTag != "other-tag" || c.TrackKey != "from-source" {
		t.Fatalf("source tag: %+v", c)
	}
	right.LightTag = ""
	if c := readClock(right, 0)[0]; c.LightTag != "abc123" || c.TrackKey != "from-source" {
		t.Fatalf("source key: %+v", c)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	right.Key = ""
	if c := readClock(right, 0)[0]; c.LightTag != "" || c.TrackKey != "" {
		t.Fatalf("missing recording: %+v", c)
	}
}

func TestLibraryMarkersFrom25000Recordings(t *testing.T) {
	root := t.TempDir()
	lib := filepath.Join(root, "DJ", "Engine Library", "Database2")
	if err := os.MkdirAll(lib, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(lib, "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE Track(id INTEGER PRIMARY KEY,path TEXT UNIQUE,comment TEXT);
		CREATE TABLE PerformanceData(trackId INTEGER PRIMARY KEY, trackData BLOB, quickCues BLOB, loops BLOB);
		WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<25000)
		INSERT INTO Track SELECT i,printf('../Music/%d.wav',i),'DJ notes [licht:core]' FROM n;`)
	if err != nil {
		t.Fatal(err)
	}
	for i, code := range []string{"F02", "P01"} {
		r, err := enginedb.EncodePerformance(rekordbox.Track{Duration: 120, SampleRate: 48000}, &rekordbox.Analysis{
			Cues: []rekordbox.Cue{
				{HotCue: 1, TimeMS: 12345, Name: "Drop [L:" + code + "]"},
				{HotCue: 2, TimeMS: 15000, Name: "DJ only"},
				{TimeMS: 20000, EndMS: 25000, Loop: true, Name: "Loop [L:S01]"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(`INSERT INTO PerformanceData SELECT id,?,?,? FROM Track WHERE id%2=?`, r.TrackData, r.QuickCues, r.Loops, i); err != nil {
			t.Fatal(err)
		}
	}
	sh := shadowState{mediaRoot: root, dataRoot: t.TempDir()}
	for _, n := range []int{1, 128, 129, 24999, 25000} {
		key := strconv.Itoa(n)
		file := filepath.Join(root, "DJ", "Music", key+".wav")
		tag, got := sh.lightTag(1, file, key)
		want := []lighting.Marker{{AtMS: 12345, Code: []string{"F02", "P01"}[n%2]}, {AtMS: 20000, Code: "S01"}}
		if tag != "core" || !slices.Equal(got, want) {
			t.Fatalf("recording %d: tag %q markers %+v", n, tag, got)
		}
		if n == 25000 {
			if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte{0}, 0600); err != nil {
				t.Fatal(err)
			}
			c := clockDeck{Deck: 4, TrackKey: "peer-supplied-key", LightTag: "core"}
			sh.peerClockLighting(&c, "net://owner/DJ/Music/"+key+".wav", "owner")
			if !slices.Equal(c.LightCues, want) || c.TrackKey != "peer-supplied-key" {
				t.Fatal(c)
			}
			d := carriedClockDeck(deckState{Deck: 2, LightTag: tag, LightCues: got}, "peer", "peer:2", time.Now(), time.Now())
			if !slices.Equal(d.LightCues, want) {
				t.Fatal(d)
			}
		}
	}
}
