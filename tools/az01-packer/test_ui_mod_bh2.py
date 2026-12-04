import sys
from pathlib import Path
sys.path.insert(0, str(Path(__file__).resolve().parents[2] / 'tools/az01-packer'))
import legacy_names as legacy
import importlib.util
import re
from pathlib import Path
import subprocess
import tempfile
import unittest

REPO = Path(__file__).resolve().parent.parent.parent
BUILD_PACKS = REPO / "tools" / "ui-mod" / "build_packs.py"
LAB = Path(legacy.LAB)


def load_build_packs():
    spec = importlib.util.spec_from_file_location("build_packs", BUILD_PACKS)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def js_body(text, marker):
    start = text.index("{", text.index(marker)) + 1
    depth, end = 1, start
    while depth:
        depth += (text[end] == "{") - (text[end] == "}")
        end += 1
    return text[start:end - 1]


class UiModBH2Test(unittest.TestCase):
    def test_spotify_root_categories_compact_both_stock_spellings_279(self):
        bp = load_build_packs()
        for root in ("Skins/Embedded/",):
            bp.ROOT = root
            edits = bp.edits(False)
            key = root + "Views/BrowseView/Components/BreadcrumbView/BreadcrumbStackView.qml"
            patched = "\n".join(new for old, new in edits[key])
            count = js_body(patched, "readonly property int scVisibleRows:")
            hidden = re.search(r"readonly property bool scHidden: (.*)", patched).group(1)
            script = """
const assert=require('node:assert/strict');
const root={scScope:'spotify'}, breadcrumbView={isStreamingContent:true};
const categories=['My Playlists','My Collection','Featured','Genres','Moods',''];
const contentView={scModelRev:0,StackView:{index:0},rowCount:6,
 model:{roles(){return {display:0}},index(n){return n},data(n){return categories[n]}}};
let modelData;
function rows() {COUNT}
function hidden() {return HIDDEN;}
for (const spelling of ['TIDAL Rising','Tidal Rising']) {
    categories[5]=spelling;
    for (const [scope,expected] of [['spotify',1],['netease',2],['tidal',6]]) {
        root.scScope=scope;
        assert.equal(rows(),expected,scope+' / '+spelling);
        for (let n=0;n<categories.length;n++) {
            modelData={display:categories[n]};
            assert.equal(hidden(),n>=expected,scope+' / '+categories[n]);
        }
        contentView.StackView.index=1;
        assert.equal(rows(),6); assert.equal(hidden(),false);
        contentView.StackView.index=0;
    }
}
breadcrumbView.isStreamingContent=false;
assert.equal(rows(),6); assert.equal(hidden(),false);
""".replace("COUNT", count).replace("HIDDEN", hidden)
            result = subprocess.run(["node", "-e", script], capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)

    def test_playlist_entry_uses_stock_push_signal_279(self):
        bp = load_build_packs()
        timer = bp.SERVICES_MAIN[bp.SERVICES_MAIN.index("id: scEnterTimer"):]
        tick = js_body(timer, "onTriggered:").replace("@TIDAL_PAIRING@", "")
        script = """
const assert=require('node:assert/strict');
let pushed=0, stopped=0, scSelectPending=false, scEnterTries=8;
const uiContainer={};
let row={push(){pushed++;},clicked(mouse){throw Error('native click requires mouse.x/y');}};
function scFindMyPlaylists(){return row;}
function stop(){stopped++;}
function tick(){TICK}
tick(); assert.equal(pushed,1); assert.equal(stopped,1);
row=null; tick(); assert.equal(pushed,1); assert.equal(stopped,1); assert.equal(scEnterTries,7);
""".replace("TICK", tick)
        result = subprocess.run(["node", "-e", script], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_connected_accounts_dialog_suppressed_for_custom_services_bh2_a6_2(self):
        bp = load_build_packs()
        for root in ("Skins/Embedded/",):
            bp.ROOT = root
            edits = bp.edits(False)
            key = root + "Views/Streaming/StreamingConnectedAccountsDialog.qml"
            self.assertTrue(key in edits, key)
            joined = "\n".join(new for _old, new in edits[key])
            self.assertIn("root.scQuiet() || root.scUnasked(provider)", joined)

    def test_composite_artist_song_has_skip_keys_for_primego_mixstream_bh2_a6_3(self):
        bp = load_build_packs()
        bp.ROOT = "Skins/Embedded/"
        edits = bp.edits(False)
        key = "Skins/EngineOS/UI/CompositeControls/Deck/DeckItem/ArtistSong.qml"
        joined = "\n".join(new for _old, new in edits[key])
        self.assertIn("id: scSkipKeys", joined)
        self.assertIn("scNoSkipKeys", joined)
        self.assertIn("PreviousTrack", joined)
        self.assertIn("NextTrack", joined)
        self.assertIn("eventPoint.position.x >= scSkipKeys.x", joined)

    def test_update_model_clears_when_up_to_date_bh2_a6_4(self):
        bp = load_build_packs()
        block = bp.SERVICES_MAIN.split("if (v.updateAvailable && v.downloadUrl)", 1)[1].split("x.send()", 1)[0]
        self.assertIn("scUpdateModel.clear()", block)

    def test_connected_source_encoder_navigation_skips_hidden_and_reaches_footer_bh2_a6_5(self):
        bp = load_build_packs()
        for root, focus_node in (
            ("Skins/Embedded/", "Skins/Embedded/StateNodes/EmbeddedControlFocusNode.qml"),
        ):
            bp.ROOT = root
            edits = bp.edits(False)
            self.assertIn(focus_node, edits)
            focus_joined = "\n".join(new for _old, new in edits[focus_node])
            self.assertIn('name: "ScSourceIndex"', focus_joined)
            self.assertIn('name: "ScSourceSelect"', focus_joined)

            state_key = root + "StateNodes/States/SourceScreenState.qml"
            state_joined = "\n".join(new for _old, new in edits[state_key])
            self.assertIn('index: "/Qml/ControlFocus/ScSourceIndex"', state_joined)
            self.assertIn('action: "/Qml/ControlFocus/ScSourceSelect"', state_joined)

            conn_key = root + "Views/BrowserSource/ConnectedSource.qml"
            conn_joined = "\n".join(new for _old, new in edits[conn_key])
            self.assertIn("function scEntries()", conn_joined)
            self.assertIn("function scStep(", conn_joined)
            self.assertIn("function scActivate()", conn_joined)
            self.assertIn('connectedSource.scFocusKind === "footer"', conn_joined)

        js_body = bp.SOURCE_FOOTER.split("function scHiddenSourceName(name, typeText) {", 1)[1].split("\tConnections {\n\t\ttarget: PlanckGUI", 1)[0]
        script = """
const assert = require("assert");
let scFocusKind = "", scFocusRow = -1, scFocusService = "";
let opened = [], selectedConn = [];
// The footer repeater is reachable only through the footer item (QML component scope).
let footerRows = [];
const connectedSource = { expanded: false, parent: null, itemAtIndex: () => null, footerItem: { scRepeater: { itemAt: r => { footerRows.push(r); return null } } } };
const root = {
  scSourceNameRole: 257,
  scSourceTypeText: (model, row) => row < 2 ? "Streaming" : "Storage",
  scServices: [{ id: "tidal", name: "TIDAL" }, { id: "spotify", name: "Spotify" }, { id: "deezer", name: "Deezer" }],
  scSources: ["tidal", "spotify", "deezer"],
  scOpen: id => opened.push(id),
};
const connRows = ["TIDAL", "SoundCloud", "USB 1"];
const cm = { rowCount: () => connRows.length, index: r => r, data: r => connRows[r] };
const Planck = { librarianController: { browserSourceControllerPtr: () => ({ connectedSourceModel: () => cm, availableSourceModel: () => null, select: idx => selectedConn.push(idx) }) } };
function scHiddenSourceName(name, typeText) {
""" + js_body + """
scStep(1);
assert.strictEqual(scFocusKind, "conn");
assert.strictEqual(scFocusRow, 2); // skipped hidden TIDAL(0) and SoundCloud(1), landed on USB 1(2)
scStep(-1);
assert.strictEqual(scFocusKind, "conn");
assert.strictEqual(scFocusRow, 2); // turning up clamps at first visible row, never enters 0-height rows
scStep(1);
assert.strictEqual(scFocusKind, "footer");
assert.strictEqual(scFocusService, "tidal");
assert.deepStrictEqual(footerRows, [0]); // scrolled into view through the footer item
scStep(1);
assert.strictEqual(scFocusService, "spotify");
scActivate();
assert.deepStrictEqual(opened, ["spotify"]);
"""
        res = subprocess.run(["node", "-e", script], capture_output=True, text=True)
        self.assertEqual(res.returncode, 0, res.stderr)

    def test_breadcrumb_stack_view_bounds_encoder_above_hidden_rows_bh2_a6_6(self):
        bp = load_build_packs()
        for root in ("Skins/Embedded/",):
            bp.ROOT = root
            edits = bp.edits(False)
            stack_key = root + "Views/BrowseView/Components/BreadcrumbView/BreadcrumbStackView.qml"
            stack_joined = "\n".join(new for _old, new in edits[stack_key])
            self.assertIn("readonly property int scVisibleRows:", stack_joined)
            self.assertIn("if (currentRowIndex + 1 < scVisibleRows) currentRowIndex++", stack_joined)
            self.assertIn("currentRowIndex = Math.max(0, scVisibleRows - 1)", stack_joined)

            view_key = root + "Views/BrowseView/Components/BreadcrumbView/BreadcrumbView.qml"
            self.assertIn(view_key, edits)
            view_joined = "\n".join(new for _old, new in edits[view_key])
            self.assertIn("contentContainer.stackView.currentItem.scVisibleRows", view_joined)

    def test_connected_source_clears_sc_tidal_row_on_destruction_bh2_a6_7(self):
        bp = load_build_packs()
        for root in ("Skins/Embedded/",):
            bp.ROOT = root
            edits = bp.edits(False)
            key = root + "Views/BrowserSource/ConnectedSource.qml"
            joined = "\n".join(new for _old, new in edits[key])
            self.assertIn("Component.onDestruction: if (connectedSource.scTidalRow === this) connectedSource.scTidalRow = null", joined)

    def test_autoloop_show_text_uses_sc_loop_bh2_a6_10(self):
        bp = load_build_packs()
        bp.ROOT = "Skins/Embedded/"
        edits = bp.edits(False)
        key = "Skins/EngineOS/UI/CompositeControls/Deck/DeckItem/AutoLoop.qml"
        joined = "\n".join(new for _old, new in edits[key])
        # 5.4.0's stock showText reads loopEnabled, which the patch binds to scLoop.
        self.assertIn("readonly property bool loopEnabled: scLoop", joined)

    def test_jp07_sync_indicator_guards_null_controller_bh2_a6_11(self):
        bp = load_build_packs()
        bp.ROOT = "Skins/Embedded/"
        edits = bp.edits(False)
        key = "Skins/Embedded/Views/MainView/Components/JP07SyncIndicator.qml"
        joined = "\n".join(new for _old, new in edits[key])
        line = next(l for l in joined.splitlines() if "readonly property bool displayPhaseMeter:" in l)
        # A shadow deck reads the source's meter first; Engine's own binding stays guarded against a null controller.
        self.assertTrue(line.rstrip().endswith(": (!!controller && controller.enabled))"), line)

    def test_other_updates_hidden_to_prevent_stock_reflash_bh2_a6_12(self):
        bp = load_build_packs()
        for root in ("Skins/Embedded/",):
            bp.ROOT = root
            edits = bp.edits(False)
            key = root + "Views/ControlCenter/Tabs/Preferences/Entries/OtherUpdates.qml"
            self.assertTrue(key in edits, key)
            joined = "\n".join(new for _old, new in edits[key])
            self.assertIn("visible: false", joined)
            self.assertIn("model: []", joined)

        for ver in ("5.4.0",):
            qrc = LAB / ver / "qrc"
            if not qrc.is_dir():
                continue
            with tempfile.TemporaryDirectory(prefix=f"ui-bh2-{ver}-") as tmp:
                out = Path(tmp) / "packs"
                res = subprocess.run(
                    ["python3", str(BUILD_PACKS), "--qrc", str(qrc), "--out", str(out)],
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(res.returncode, 0, f"{ver}: {res.stderr}")


if __name__ == "__main__":
    unittest.main()
