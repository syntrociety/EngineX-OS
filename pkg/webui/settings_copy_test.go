package webui

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestSettingsCopyAllowlistAndModel(t *testing.T) {
	source := uiSettings{SpotifySource: "auto", StemsTarget: "lan", Language: "en", Quality: qualityFLAC, Waveform: "rgb", ShadowMode: "auto", StreamSortRole: "default", StreamSortOrder: "asc", PioneerFx: "off", FxTimeMode: "beats", FxTimeMs: 500, LedBrightness: 100, UIScale: 100, BpmDecimals: 2, FourDeckRole: "13", Scope: "spotify", RelayURL: "https://private.invalid", GitHubRepo: "private/repo", VerboseLog: true, DebugTelemetry: true, UpfaderEcho: true, StemsEqMode: true, BeatJumpPads: true, SdHighSpeed: true, DeckBarAction: "slip"}
	payload := copyUIExport(source)
	for _, key := range []string{"fourDeckRole", "scope", "sources", "relayUrl", "githubRepo", "verboseLog", "debugTelemetry", "btOut", "loggedIn", "driveProtect"} {
		if _, found := payload[key]; found {
			t.Fatalf("private/identity key exported: %s", key)
		}
	}
	if copyUIAllowed("driveProtect") {
		t.Fatal("driveProtect must stay out of settings copy")
	}
	destination := source
	destination.FourDeckRole, destination.Scope = "24", "deezer"
	destination.StemsTarget = "auto"
	destination.MasterLimiter = true
	destination.SdHighSpeed = false
	got, skipped, err := copyUIMerge(destination, payload, "SC5000")
	if err != nil {
		t.Fatal(err)
	}
	if got.FourDeckRole != "24" || got.Scope != "deezer" || got.StemsTarget != "lan" || got.MasterLimiter || got.Waveform != "rgb" || !got.SdHighSpeed {
		t.Fatalf("copy lost identity/local values or false/default settings: %+v", got)
	}
	for _, key := range []string{"upfaderEcho", "stemsEqMode"} {
		if !slices.Contains(skipped, key) {
			t.Errorf("missing model skip %s: %v", key, skipped)
		}
	}
	// The players' Beat Jump pad mode (Shift + LOOP) is copied between players (TestSettingsCopyBeatJumpPadsBetweenPlayers).
	if slices.Contains(skipped, "beatJumpPads") || !got.BeatJumpPads {
		t.Errorf("SC5000 skipped beatJumpPads: %v", skipped)
	}
	if slices.Contains(skipped, "sdHighSpeed") || slices.Contains(skipped, "stemsTarget") {
		t.Errorf("sdHighSpeed or stemsTarget unexpectedly skipped on RK3288 board: %v", skipped)
	}
	az04Dest := destination
	az04Dest.StemsEqMode = false
	az04Got, az04Skipped, err := copyUIMerge(az04Dest, payload, "PRIME4G2")
	if err != nil {
		t.Fatal(err)
	}
	if !az04Got.StemsEqMode || slices.Contains(az04Skipped, "stemsEqMode") {
		t.Fatalf("stemsEqMode must be supported and copied on PRIME4G2: got=%+v skipped=%v", az04Got, az04Skipped)
	}
	if az04Got.SdHighSpeed || !slices.Contains(az04Skipped, "sdHighSpeed") {
		t.Fatalf("sdHighSpeed must be skipped on AZ04 board: got=%+v skipped=%v", az04Got, az04Skipped)
	}
	if az04Got.StemsTarget != "auto" || !slices.Contains(az04Skipped, "stemsTarget") {
		t.Fatalf("stemsTarget must be skipped on AZ04 board: got=%+v skipped=%v", az04Got, az04Skipped)
	}
	for _, tc := range []struct{ key, value string }{{"fourDeckRole", `"13"`}, {"scope", `"tidal"`}, {"stemsTarget", `"cloud"`}, {"stemsTarget", `""`}, {"uiScale", `88`}, {"waveform", `"unknown"`}, {"masterLimiter", `null`}, {"uiScale", `null`}, {"playhead", `2`}} {
		if _, _, err := copyUIMerge(destination, map[string]json.RawMessage{tc.key: json.RawMessage(tc.value)}, "SC5000"); err == nil {
			t.Errorf("accepted %s=%s", tc.key, tc.value)
		}
	}
}

func TestSettingsCopyStemsTargetModes(t *testing.T) {
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	for _, mode := range []string{"auto", "lan", "server", "local"} {
		original := s.loadUI()
		original.StemsTarget = mode
		exported := copyUIExport(original)
		if _, ok := exported["stemsTarget"]; !ok {
			t.Fatalf("stemsTarget (%s) dropped from settings_copy export", mode)
		}
		restored, skipped, err := copyUIMerge(uiSettings{StemsTarget: "auto"}, exported, "SC5000")
		if err != nil || slices.Contains(skipped, "stemsTarget") || restored.StemsTarget != mode {
			t.Fatalf("copy lost stemsTarget %s: got=%+v skipped=%v err=%v", mode, restored, skipped, err)
		}
		az04, az04Skipped, err := copyUIMerge(uiSettings{StemsTarget: "auto"}, exported, "SYSTEMONE")
		if err != nil || !slices.Contains(az04Skipped, "stemsTarget") || az04.StemsTarget != "auto" {
			t.Fatalf("AZ04 should skip stemsTarget %s: got=%+v skipped=%v err=%v", mode, az04, az04Skipped, err)
		}
	}
}

func TestSettingsCopySnapshotRestoresBytesModeAndAbsence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.conf")
	original := []byte("# preserve comments and ordering\r\nfour_deck_role=24\r\nwaveform=denon\nunknown_local_key=keep\n\n")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := snapshotCopyFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Exercise the actual disk JSON round trip used by the private undo record.
	b, _ := json.Marshal(snap)
	var reloaded copyFileSnapshot
	if err := json.Unmarshal(b, &reloaded); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("waveform=rgb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := restoreCopyFile(path, reloaded); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("undo changed bytes: %q, %v", got, err)
	}
	i, _ := os.Stat(path)
	if i.Mode().Perm() != 0o600 {
		t.Fatalf("undo changed permissions: %v", i.Mode())
	}
	missing := filepath.Join(t.TempDir(), "ui-scale.env")
	absent, err := snapshotCopyFile(missing)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(missing, []byte("ENGINEX_UI_SCALE=0.85\n"), 0o644)
	if err := restoreCopyFile(missing, absent); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("undo did not restore file absence")
	}
}

// #381: deckBarAction, rollHideTriplets, padModeSlots and mixstreamFx travel in a settings copy, validated like the POST.
func TestSettingsCopyDeckBarRollPadModeAndFx(t *testing.T) {
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	defer s.Close()
	source := s.loadUI()
	source.DeckBarAction = "beatjump"
	source.RollHideTriplets = true
	source.PadModeSlots = []string{"CUES", "LOOPS", "STEMS", "BEAT_JUMP"}
	source.MixstreamFx = []string{"Flanger (-)", "Reverb", "Crush", "BeatBreak"}
	payload := copyUIExport(source)
	for _, key := range []string{"deckBarAction", "rollHideTriplets", "padModeSlots", "mixstreamFx"} {
		if !copyUIAllowed(key) {
			t.Fatalf("%s is not on the settings-copy allow-list", key)
		}
		if _, ok := payload[key]; !ok {
			t.Fatalf("%s is not exported", key)
		}
	}
	for _, board := range []string{"SC5000", "MIXSTREAMPRO", "PRIME4", "PRIME4G2"} {
		got, skipped, err := copyUIMerge(s.loadUI(), payload, board)
		if err != nil {
			t.Fatalf("%s: %v", board, err)
		}
		for _, key := range []string{"deckBarAction", "rollHideTriplets", "padModeSlots", "mixstreamFx"} {
			if slices.Contains(skipped, key) {
				t.Fatalf("%s skipped %s: %v", board, key, skipped)
			}
		}
		if got.DeckBarAction != "beatjump" || !got.RollHideTriplets || !slices.Equal(got.PadModeSlots, source.PadModeSlots) || !slices.Equal(got.MixstreamFx, source.MixstreamFx) {
			t.Fatalf("%s: copy lost a value: %+v", board, got)
		}
	}
	// A list that was never set is left out, not exported as null: the destination keeps its own.
	unset := s.loadUI()
	unset.PadModeSlots, unset.MixstreamFx = nil, nil
	bare := copyUIExport(unset)
	for _, key := range []string{"padModeSlots", "mixstreamFx"} {
		if _, ok := bare[key]; ok {
			t.Fatalf("an unset %s was exported", key)
		}
	}
	kept := s.loadUI()
	kept.PadModeSlots = []string{"ROLL", "ROLL", "ROLL", "ROLL"}
	if got, _, err := copyUIMerge(kept, bare, "SC5000"); err != nil || !slices.Equal(got.PadModeSlots, kept.PadModeSlots) {
		t.Fatalf("destination list changed: %v err=%v", got.PadModeSlots, err)
	}
	// The same rules as the POST: nothing outside the enums, the counts or the booleans gets in.
	for _, tc := range []struct{ key, value string }{
		{"deckBarAction", `"bogus"`}, {"deckBarAction", `"Slip"`}, {"deckBarAction", `""`}, {"deckBarAction", `null`}, {"deckBarAction", `1`},
		{"rollHideTriplets", `"1"`}, {"rollHideTriplets", `null`}, {"rollHideTriplets", `2`},
		{"padModeSlots", `["CUES","LOOPS","AUTO"]`}, {"padModeSlots", `["CUES","LOOPS","AUTO","ROLL","SLICER"]`}, {"padModeSlots", `["CUES","LOOPS","AUTO","cues"]`},
		{"padModeSlots", `["CUES","LOOPS","AUTO",1]`}, {"padModeSlots", `null`}, {"padModeSlots", `"CUES,LOOPS,AUTO,ROLL"`}, {"padModeSlots", `[]`},
		{"mixstreamFx", `["Echo","Flanger","Delay"]`}, {"mixstreamFx", `["Echo","Flanger","Delay","Nope"]`}, {"mixstreamFx", `["echo","flanger","delay","phaser"]`}, {"mixstreamFx", `null`},
	} {
		if _, _, err := copyUIMerge(s.loadUI(), map[string]json.RawMessage{tc.key: json.RawMessage(tc.value)}, "SC5000"); err == nil {
			t.Errorf("accepted %s=%s", tc.key, tc.value)
		}
	}
}
