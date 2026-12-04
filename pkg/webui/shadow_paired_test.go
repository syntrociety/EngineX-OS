package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// #201: legacy pairedView query parameter still enables the 4-deck layout and
// sets the active view in views.json (never writing retired paired_view=1 to
// settings.conf); turning fourDeckWaveform off clears it.
func TestPairedViewSetting(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{UIDir: dir, StateDir: t.TempDir()}
	srv := httptest.NewServer(New(cfg, nil))
	defer srv.Close()
	conf := func() []string {
		b, _ := os.ReadFile(filepath.Join(dir, "settings.conf"))
		return splitLines(b)
	}
	readViews := func() uiViews {
		resp, err := http.Get(srv.URL + "/v1/enginex/views")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var v uiViews
		if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	if _, v := uiPost(t, srv.URL, ""); v.PairedView || v.FourDeckWaveform {
		t.Fatalf("default is the stock 2-deck view (Layer A / B): %+v", v)
	}
	if code, v := uiPost(t, srv.URL, "pairedView=1"); code != 200 || v.PairedView || !v.FourDeckWaveform {
		t.Fatalf("pairedView=1: %d paired=%v fourDeck=%v", code, v.PairedView, v.FourDeckWaveform)
	}
	if l := conf(); !slices.Contains(l, "four_deck_waveform=1") || slices.Contains(l, "paired_view=1") {
		t.Fatalf("expected four_deck_waveform=1 without paired_view=1, got %q", l)
	}
	if vw := readViews().Views["1"]; vw["deckCount"] != "2 Decks" || vw["waveformCount"] != "2 Waveforms" {
		t.Fatalf("pairedView=1 active view = %+v, want 2 Decks / 2 Waveforms", vw)
	}
	srv2 := httptest.NewServer(New(cfg, nil))
	defer srv2.Close()
	if _, v := uiPost(t, srv2.URL, ""); v.PairedView || !v.FourDeckWaveform {
		t.Fatalf("not reloaded: paired=%v fourDeck=%v", v.PairedView, v.FourDeckWaveform)
	}
	// Back to 4 Waveforms: no restart, fourDeckWaveform stays on, active view moves to 4 Decks / 4 Waveforms.
	if code, v := uiPost(t, srv.URL, "pairedView=0"); code != 200 || v.PairedView || !v.FourDeckWaveform {
		t.Fatalf("pairedView=0: %d paired=%v fourDeck=%v", code, v.PairedView, v.FourDeckWaveform)
	}
	if l := conf(); slices.Contains(l, "paired_view=1") || !slices.Contains(l, "four_deck_waveform=1") {
		t.Fatalf("pairedView=0 saved as %q", l)
	}
	if vw := readViews().Views["1"]; vw["deckCount"] != "4 Decks" || vw["waveformCount"] != "4 Waveforms" {
		t.Fatalf("pairedView=0 active view = %+v, want 4 Decks / 4 Waveforms", vw)
	}
	uiPost(t, srv.URL, "pairedView=1")
	if code, v := uiPost(t, srv.URL, "fourDeckWaveform=0"); code != 200 || v.PairedView || v.FourDeckWaveform {
		t.Fatalf("Show Linked Player off keeps pairedView or fourDeck: paired=%v fourDeck=%v", v.PairedView, v.FourDeckWaveform)
	}
	if l := conf(); slices.ContainsFunc(l, func(s string) bool {
		return strings.HasPrefix(s, "paired_view") || strings.HasPrefix(s, "four_deck_waveform")
	}) {
		t.Fatalf("stock again, yet saved %q", l)
	}
	// A stray key alone (hand edit, older writer) is not the paired view.
	if err := os.WriteFile(filepath.Join(dir, "settings.conf"), []byte("lang=en\npaired_view=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv3 := httptest.NewServer(New(cfg, nil))
	defer srv3.Close()
	if _, v := uiPost(t, srv3.URL, ""); v.PairedView || v.FourDeckWaveform {
		t.Fatalf("paired_view without four_deck_waveform: paired=%v fourDeck=%v", v.PairedView, v.FourDeckWaveform)
	}
	for _, bad := range []string{"pairedView=yes", "pairedView=2"} {
		if code, _ := uiPost(t, srv.URL, bad); code != 400 {
			t.Errorf("%s: %d, want 400", bad, code)
		}
	}
}

// #201: the other player's active layer reaches this player's QML on every
// shadow path (Engine, auto, CDJ display), an empty active deck included, and a
// layer switch alone wakes the long poll (a new version).
func TestShadowPeerActiveLayer(t *testing.T) {
	roleBefore := fourDeckRolePath
	fourDeckRolePath = filepath.Join(t.TempDir(), "role")
	defer func() { fourDeckRolePath = roleBefore }()
	os.WriteFile(fourDeckRolePath, []byte("13\n"), 0o644)
	for _, mode := range []string{"engine", "auto", "cdj"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			s := New(Config{UIDir: dir, StateDir: t.TempDir()}, nil)
			s.shadow.dataRoot, s.shadow.mediaRoot = t.TempDir(), t.TempDir()
			srv := httptest.NewServer(s)
			defer srv.Close()
			uiPost(t, srv.URL, "fourDeckWaveform=1&shadowMode="+mode)
			now := time.Now()
			// The peer (role 24) on Layer B: deck 4 active and empty, deck 2 idle.
			s.shadow.mu.Lock()
			s.shadow.takePeer("peer-b", []deckState{{Deck: 2}, {Deck: 4, Active: true}}, now)
			ver := s.shadow.ver
			s.shadow.mu.Unlock()
			active := func() []int {
				role, decks := shadowGetJSON(t, srv.URL+"/v1/enginex/shadow")
				if role != "13" {
					t.Fatalf("role %q", role)
				}
				var on []int
				for _, d := range decks {
					if d.Active {
						on = append(on, d.Deck)
					}
				}
				return on
			}
			if got := active(); !slices.Equal(got, []int{4}) {
				t.Fatalf("peer on Layer B: active %v, want [4]", got)
			}
			// The peer presses Layer: only the flag moves.
			s.shadow.mu.Lock()
			s.shadow.takePeer("peer-b", []deckState{{Deck: 2, Active: true}, {Deck: 4}}, now.Add(40*time.Millisecond))
			bumped := s.shadow.ver > ver
			s.shadow.mu.Unlock()
			if !bumped {
				t.Fatal("a layer switch alone did not wake the long poll")
			}
			if got := active(); !slices.Equal(got, []int{2}) {
				t.Fatalf("peer on Layer A: active %v, want [2]", got)
			}
		})
	}
}

// #201 Linked View: a paired_view=1 left in settings.conf without the 4-deck
// layout (hand edit, older writer) is not the paired view, neither on GET nor
// when Linked View then goes Stock -> 4 Decks: that is 4 Decks, not Paired Player.
func TestOrphanPairedViewIsNotPairedPlayer(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.conf"), []byte("lang=en\npaired_view=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(Config{UIDir: dir, StateDir: t.TempDir()}, nil))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/v1/enginex/ui")
	if err != nil {
		t.Fatal(err)
	}
	var got uiSettings
	json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	if got.PairedView || got.FourDeckWaveform {
		t.Fatalf("GET with an orphan paired_view: paired=%v fourDeck=%v", got.PairedView, got.FourDeckWaveform)
	}
	if code, v := uiPost(t, srv.URL, "fourDeckWaveform=1"); code != 200 || v.PairedView || !v.FourDeckWaveform {
		t.Fatalf("Stock -> 4 Decks from an orphan paired_view: %d paired=%v fourDeck=%v", code, v.PairedView, v.FourDeckWaveform)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "settings.conf"))
	if strings.Contains(string(b), "paired_view") {
		t.Fatalf("4 Decks saved as %q", b)
	}
}

// TestLinkedViewMigrationStockPairedAndFourDecks verifies one-shot migration
// from legacy Linked View (Stock / Paired Player / 4 Decks) to Show Linked
// Player (Off / On following Waveforms 2 vs 4). Fails before migration lands.
func TestLinkedViewMigrationStockPairedAndFourDecks(t *testing.T) {
	getUI := func(t *testing.T, base string) uiSettings {
		t.Helper()
		resp, err := http.Get(base + "/v1/enginex/ui")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var got uiSettings
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	getViews := func(t *testing.T, base string) uiViews {
		t.Helper()
		resp, err := http.Get(base + "/v1/enginex/views")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var v uiViews
		if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	postViews := func(t *testing.T, base string, v uiViews) {
		t.Helper()
		raw, _ := json.Marshal(v)
		resp, err := http.Post(base+"/v1/enginex/views", "application/json", strings.NewReader(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /v1/enginex/views: %d", resp.StatusCode)
		}
	}

	t.Run("stock_leaves_views_and_conf_alone", func(t *testing.T) {
		clSetBoard(t, "jp07")
		for _, conf := range []string{"lang=en\n", "lang=en\npaired_view=1\n"} {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "settings.conf"), []byte(conf), 0o644); err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(New(Config{UIDir: dir, StateDir: t.TempDir()}, nil))
			defer srv.Close()
			if got := getUI(t, srv.URL); got.FourDeckWaveform || got.PairedView {
				t.Fatalf("conf=%q -> fourDeck=%v paired=%v", conf, got.FourDeckWaveform, got.PairedView)
			}
			vw := getViews(t, srv.URL)
			if len(vw.Views) != 0 {
				t.Fatalf("stock touched views: %+v", vw)
			}
			if _, err := os.Stat(filepath.Join(dir, viewsFile)); !os.IsNotExist(err) {
				t.Fatalf("stock created views.json: %v", err)
			}
		}
	})

	t.Run("paired_player_migrates_to_2_waveforms_preserving_saved_view_and_conf", func(t *testing.T) {
		clSetBoard(t, "jp07")
		for _, withExistingViews := range []bool{false, true} {
			dir := t.TempDir()
			conf := "# keep comment\nfour_deck_waveform=1\nfour_deck_role=24\npaired_view=1\nfuture_key=keep\n"
			if err := os.WriteFile(filepath.Join(dir, "settings.conf"), []byte(conf), 0o644); err != nil {
				t.Fatal(err)
			}
			if withExistingViews {
				seed := `{"active":2,"views":{"2":{"deckCount":"4 Decks","waveformCount":"4 Waveforms","pads":true,"scWave":"rgb"}}}`
				if err := os.WriteFile(filepath.Join(dir, viewsFile), []byte(seed), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			srv := httptest.NewServer(New(Config{UIDir: dir, StateDir: t.TempDir()}, nil))
			if got := getUI(t, srv.URL); !got.FourDeckWaveform || got.PairedView {
				srv.Close()
				t.Fatalf("paired migration: fourDeck=%v paired=%v", got.FourDeckWaveform, got.PairedView)
			}
			vw := getViews(t, srv.URL)
			wantSlot := "1"
			if withExistingViews {
				wantSlot = "2"
			}
			slot := vw.Views[wantSlot]
			if slot["deckCount"] != "2 Decks" || slot["waveformCount"] != "2 Waveforms" {
				srv.Close()
				t.Fatalf("migrated slot %s = %+v, want 2 Decks / 2 Waveforms", wantSlot, slot)
			}
			if withExistingViews && (slot["pads"] != true || slot["scWave"] != "rgb") {
				srv.Close()
				t.Fatalf("lost existing view settings: %+v", slot)
			}
			rawConf, err := os.ReadFile(filepath.Join(dir, "settings.conf"))
			if err != nil {
				srv.Close()
				t.Fatal(err)
			}
			sConf := string(rawConf)
			if strings.Contains(sConf, "paired_view=") || !strings.Contains(sConf, "four_deck_waveform=1") || !strings.Contains(sConf, "# keep comment") || !strings.Contains(sConf, "future_key=keep") {
				srv.Close()
				t.Fatalf("settings.conf mismatch after paired migration:\n%s", sConf)
			}
			// Switching later to 4 Waveforms survives restart without re-migrating.
			slot["deckCount"] = "4 Decks"
			slot["waveformCount"] = "4 Waveforms"
			postViews(t, srv.URL, vw)
			srv.Close()

			srv2 := httptest.NewServer(New(Config{UIDir: dir, StateDir: t.TempDir()}, nil))
			vw2 := getViews(t, srv2.URL)
			srv2.Close()
			if vw2.Views[wantSlot]["waveformCount"] != "4 Waveforms" {
				t.Fatalf("4 Waveforms choice lost across restart: %+v", vw2.Views[wantSlot])
			}
		}
	})

	t.Run("four_decks_migrates_once_to_4_waveforms_and_survives_later_switch_to_2", func(t *testing.T) {
		clSetBoard(t, "jp07")
		for _, withStaleTwoWaveforms := range []bool{false, true} {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "settings.conf"), []byte("lang=en\nfour_deck_waveform=1\nfour_deck_role=13\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if withStaleTwoWaveforms {
				seed := `{"active":1,"views":{"1":{"deckCount":"2 Decks","waveformCount":"2 Waveforms","pads":true,"scWave":"3band"}}}`
				if err := os.WriteFile(filepath.Join(dir, viewsFile), []byte(seed), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			srv := httptest.NewServer(New(Config{UIDir: dir, StateDir: t.TempDir()}, nil))
			if got := getUI(t, srv.URL); !got.FourDeckWaveform || got.PairedView {
				srv.Close()
				t.Fatalf("4-deck migration: fourDeck=%v paired=%v", got.FourDeckWaveform, got.PairedView)
			}
			vw := getViews(t, srv.URL)
			slot := vw.Views["1"]
			if slot["deckCount"] != "4 Decks" || slot["waveformCount"] != "4 Waveforms" {
				srv.Close()
				t.Fatalf("migrated slot = %+v, want 4 Decks / 4 Waveforms", slot)
			}
			if withStaleTwoWaveforms && (slot["pads"] != true || slot["scWave"] != "3band") {
				srv.Close()
				t.Fatalf("lost existing view keys: %+v", slot)
			}
			// Now user switches to 2 Waveforms in Layout; a restart must NOT overwrite it back to 4 Waveforms.
			slot["deckCount"] = "2 Decks"
			slot["waveformCount"] = "2 Waveforms"
			postViews(t, srv.URL, vw)
			srv.Close()

			srv2 := httptest.NewServer(New(Config{UIDir: dir, StateDir: t.TempDir()}, nil))
			vw2 := getViews(t, srv2.URL)
			srv2.Close()
			if vw2.Views["1"]["deckCount"] != "2 Decks" || vw2.Views["1"]["waveformCount"] != "2 Waveforms" {
				t.Fatalf("2 Waveforms overwritten by repeated migration after restart: %+v", vw2.Views["1"])
			}
		}
	})

	t.Run("consoles_never_migrate_or_touch_views", func(t *testing.T) {
		for _, board := range []string{"jc11", "jp21", "jp24"} {
			clSetBoard(t, board)
			dir := t.TempDir()
			conf := "lang=en\nfour_deck_waveform=1\npaired_view=1\n"
			if err := os.WriteFile(filepath.Join(dir, "settings.conf"), []byte(conf), 0o644); err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(New(Config{UIDir: dir, StateDir: t.TempDir()}, nil))
			vw := getViews(t, srv.URL)
			srv.Close()
			if len(vw.Views) != 0 {
				t.Fatalf("board %s modified views: %+v", board, vw)
			}
			if _, err := os.Stat(filepath.Join(dir, viewsFile)); !os.IsNotExist(err) {
				t.Fatalf("board %s created views.json: %v", board, err)
			}
			raw, _ := os.ReadFile(filepath.Join(dir, "settings.conf"))
			if string(raw) != conf {
				t.Fatalf("board %s modified settings.conf: %q", board, string(raw))
			}
		}
	})
}
