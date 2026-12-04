#!/usr/bin/env python3
"""Tests for the production layer-switch fast path across 2-deck, 4-deck, and AZ04 layouts."""

from __future__ import annotations

import importlib.util
import json
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
BUILD_PACKS = ROOT / "tools/ui-mod/build_packs.py"
SPEC = importlib.util.spec_from_file_location("ui_mod_build_packs", BUILD_PACKS)
bp = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(bp)

sys.path.insert(0, str(ROOT / "tools/az01-packer"))
import legacy_names as legacy

LAB = Path(legacy.LAB) / "5.4.0/qrc"
LAB = LAB if LAB.is_dir() else None

STOCK = {
    "Skins/EngineOS/UI/CompositeControls/DeckPads/DeckPads.qml": """import QtQuick 2.12
import QtQuick.Controls 2.12
import QtQuick.Layouts 1.12
import EngineOS.UI.Style 1.0
import Embedded

Control {
    id: deckPads

    objectName: "DeckPads"

    implicitWidth: 300

    required property var padsModel
    required property bool decksSwapped

    contentItem: GridLayout {
        columns: 2
        columnSpacing: 2

        layoutDirection: decksSwapped ? Qt.RightToLeft : Qt.LeftToRight
        Repeater {
            objectName: "DeckPadsRepeater"
            model: deckPads.padsModel

            Pads {
                required property string modelData

                Layout.fillWidth: true
                Layout.preferredWidth: 400
                deckIndex: modelData
            }
        }
    }

    background: Rectangle {
        color: Style.surface03Color
    }
}
""",
    "Skins/EngineOS/UI/CompositeControls/PerformanceView/MainViewResponsiveWaveforms.qml": """import QtQuick 2.15
    readonly property int deckGroupMode: deckControl.deckGroupMode
        Decks {
            decksSwapped: responsiveWaveform.deckControl.decksSwapped
            deckViewsModel: responsiveWaveform.deckControl.topDeckViews(planckQuickView.screenLocation)
        }
        Waveforms {
            decksSwapped: responsiveWaveform.deckControl.decksSwapped
            playheadPosition: responsiveWaveform.control.waveformController.playheadPosition.toFixed(4)
        }
        Decks {
            decksSwapped: responsiveWaveform.deckControl.decksSwapped
            deckViewsModel: responsiveWaveform.deckControl.bottomDeckViews(planckQuickView.screenLocation)
        }
        Loader {
            Layout.fillWidth: true

            active: responsiveWaveform.padViewController &&
                (!bottomDecks.visible ||
                    Config.device.hasSideScreens ||
                    responsiveWaveform.deckControl.useLayoutProxyDeck)
            visible: active && responsiveWaveform.padViewController.visible

            sourceComponent: DeckPads {
                id: bottomPads
                padsModel: responsiveWaveform.padViewController.bottomPadsIndexes(planckQuickView.screenLocation)
                decksSwapped: responsiveWaveform.deckControl.decksSwapped
            }
        }
""",
    "Skins/EngineOS/UI/CompositeControls/Decks/Decks.qml": """import QtQuick 2.12
                Loader {
                    Layout.fillWidth: true
                    Layout.preferredWidth: 400

                    active: control.padsVisible &&
                        deckLayout.deckView.deckGroupMode === PerformanceViewDeckControllerInterface.Split &&
                        deckLayout.deckView.deckSizeMode === PerformanceViewDeckInterface.Mini &&
                        !Config.device.hasSideScreens &&
                        !control.useLayoutProxyDeck &&
                        PlanckGUI.views.performanceViewController.layoutController.layoutType !==
                            PerformanceViewLayoutControllerInterface.SingleDeck
                    visible: active

                    sourceComponent: DeckPads {
                        padsModel: [deckLayout.deckData.deckIndex]
                        decksSwapped: control.decksSwapped
                    }
                }
""",
    "Skins/Embedded/Items/Pads/Pads.qml": """Control {
    id: pads
    objectName: "Deck_Pads"
    required property int deckIndex
    readonly property bool isWideLayout: width > 700
    readonly property bool isPadLayoutMirrored: !Config.ui.hasFixedPadLayout && deckIndex % 2 == 1

    PadModeSelectDialogue {
        deckIndex: pads.deckIndex
        padViewDeckModeSelect: pads.padViewDeckModeSelect
    }

    MouseArea {
        enabled: pads.padViewDeckModeSelect.showModeSelectUI
        anchors.fill: parent
        onClicked: pads.padViewDeckModeSelect.show()
    }

    contentItem: RowLayout {
        GridLayout {
            id: padsLayout
            objectName: "Deck_Pads_Layout"

            columns: isWideLayout ? 8 : 4
            columnSpacing: 4
            rowSpacing: 4
            Layout.leftMargin: padViewDeckModeSelect.showModeSelectUI && !isPadLayoutMirrored ? 0 : 16
            Layout.rightMargin: padViewDeckModeSelect.showModeSelectUI && isPadLayoutMirrored ? 0 : 16
            Layout.topMargin: 16
            Layout.bottomMargin: 16
            Layout.fillWidth: true

            readonly property string padViewMode: padViewDeckModeSelect.padViewMode

            Repeater {
                model: pads.padViewDeckModeSelect.padViews.length

                Pad {
                    objectName: "Deck_Pad"
                    Layout.fillWidth: true
                    implicitHeight: 32

                    required property int index
                    readonly property PadViewInterface view: pads.padViewDeckModeSelect.padViews[index]
                    model: view.model
                    padStyle: view.padStyle
                }
            }
        }
    }
}
""",
    "Skins/EngineOS/UI/Controls/Pad.qml": """Control {
    id: pad
            Rectangle {
                id: activeBackgroundLayer
                property bool shouldFlash: model.flash &&
                    (pad.padStyle === PadViewInterface.Verbal || pad.padStyle === PadViewInterface.Iconographic)
                NumberAnimation {
                    id: flashAnimation
                    target: activeBackgroundLayer
                    property: "opacity"
                    duration: 525
                    from: 1
                    to: 0.3
                }

                Behavior on color {
                    ColorAnimation {
                        duration: Style.colorAnimationDuration
                    }
                }
            }
            OpacityMask {
                visible: model.activeSymbol
            }
            Text {
                objectName: "Deck_Pad_Label"
                color: model.backgroundActive ? Style.font02Color : Style.font01Color
                Behavior on color {
                    ColorAnimation {
                        duration: Style.colorAnimationDuration
                    }
                }
            }
}
""",
    "Skins/EngineOS/UI/CompositeControls/DeckTrackData/DeckTrackData.qml": """Control {
    id: control
    contentItem: Loader {
        id: contentLoader
    }

    states: [
        State {
            name: "Portrait"
            when: control.visible && control.isPortrait
            PropertyChanges {
                target: contentLoader
                sourceComponent: portraitDeckComp
            }
        },
        State {
            name: "Grouped_Main"
            when: control.visible && !control.isPortrait
            PropertyChanges {
                target: contentLoader
                sourceComponent: groupedMainDeckComp
            }
        },
        State {
            name: "Grouped_Mini"
            when: control.visible && !control.isPortrait
            PropertyChanges {
                target: contentLoader
                sourceComponent: groupedMiniDeckComp
            }
        },
        State {
            name: "Split_Main"
            when: control.visible && !control.isPortrait
            PropertyChanges {
                target: contentLoader
                sourceComponent: splitMainDeckComp
            }
        },
        State {
            name: "Split_Mini"
            when: control.visible && !control.isPortrait
            PropertyChanges {
                target: contentLoader
                sourceComponent: splitMiniDeckComp
            }
        }
    ]
}
""",
    "Skins/EngineOS/UI/CompositeControls/DeckOverview/DeckOverview.qml": """Control {
    id: control
                    view: control.deckView.beatJumpView
                    view: control.deckView.autoLoopView
        Loader {
            id: rightComponentLoader

            Layout.fillHeight: true

            active: false
            visible: active && control.deckData.songLoaded
        }
        State {
            name: "Player_Mini"
            PropertyChanges {
                target: rightComponentLoader
                active: true
            }
        }
}
""",
    "Skins/Embedded/Items/TimeInfo.qml": """Item {
    id: control
    readonly property TimeInfoInterface timeInfo: deckIndex > 0
        ? PlanckGUI.views.timeInfoViewController.timeInfoViews[deckIndex - 1]
        : null
                Loader {
                    id: floatText
                    anchors {
                        left: parent.right
                        bottom: parent.bottom
                        bottomMargin: control.floatBottomMargin
                    }
                    active: control.showMilliseconds && control.visible && showing
                    sourceComponent: Text {
                        objectName: "Deck_TimeInfo_FloatTextItem"
                        text: ".%1".arg(control.timeInfo.milliseconds)
                        textFormat: Text.PlainText
                        color: control.floatColor
                        font: control.floatFont
                    }
                }
}
""",
}

_EDITS = {}


def patched(rel: str) -> str:
    if not _EDITS:
        old_root = bp.ROOT
        try:
            bp.ROOT = "Skins/Embedded/"
            _EDITS.update(bp.edits(False))
        finally:
            bp.ROOT = old_root
    text = (LAB / rel).read_text(encoding="utf-8") if LAB is not None else STOCK[rel]
    for old, new in _EDITS.get(rel, []):
        text = bp.patch(text, old, new, rel)
    return text


def node(script: str):
    r = subprocess.run(["node", "-e", script], capture_output=True, text=True, timeout=30)
    if r.returncode:
        raise AssertionError(r.stderr)
    return json.loads(r.stdout)


class LayerSwitchFastTest(unittest.TestCase):
    def test_deck_pads_persistent_slots_and_two_deck_console_safety(self):
        dp = patched("Skins/EngineOS/UI/CompositeControls/DeckPads/DeckPads.qml")
        self.assertIn("import Planck 1.0", dp)
        self.assertIn("property bool persistent: false", dp)
        self.assertIn('/GUI/Decks/Decks', dp)

        if not shutil.which("node"):
            self.skipTest("node required for JS logic checks")

        m_decks = re.search(r"readonly property var scPersistentDecks:\s*(\{[\s\S]*?\n    \})", dp)
        m_slots = re.search(r"readonly property var scActiveSlots:\s*(\{[\s\S]*?\n    \})", dp)
        self.assertIsNotNone(m_decks)
        self.assertIsNotNone(m_slots)
        m_vis = re.search(r"visible:\s*([^\n]+)", dp)
        m_col = re.search(r"Layout\.column:\s*([^\n]+)", dp)
        self.assertIsNotNone(m_vis)
        self.assertIsNotNone(m_col)

        out = node(
            f"""
const assert = require('node:assert/strict');
function sim(entries, isPlayer, numberOfDecks, persistent, padsModel, decksSwapped) {{
    const Config = {{ device: {{ isPlayer }}, audio: {{ numberOfDecks }} }};
    const Planck = {{ getProperty(p) {{ return entries ? {{ translator: {{ entries }} }} : null; }} }};
    const deckPads = {{ padsModel, persistent }};
    const scPersistentDecks = (() => {m_decks.group(1)})();
    const scActiveSlots = (() => {m_slots.group(1)})();
    const model = deckPads.persistent ? scPersistentDecks : deckPads.padsModel;
    const rows = [];
    for (let index = 0; index < model.length; index++) {{
        const modelData = model[index];
        const scDeckNum = Number(modelData);
        const scSlot = deckPads.persistent
            ? (scActiveSlots[scDeckNum] !== undefined ? scActiveSlots[scDeckNum] : -1)
            : -2;
        const visible = {m_vis.group(1)};
        const col = {m_col.group(1)};
        rows.push({{ deck: scDeckNum, slot: scSlot, visible, col, dir: decksSwapped ? 'RTL' : 'LTR' }});
    }}
    return {{ model, rows }};
}}

// 2-deck player: only decks 1 and 2 created, visibility switches between [1] and [2]
let a = sim(["1", "2"], true, 2, true, ["1"], false);
let b = sim(["1", "2"], true, 2, true, ["2"], false);
assert.deepEqual(a.model, [1, 2]);
assert.deepEqual(b.model, [1, 2]);
assert.deepEqual(a.rows.map(r => [r.deck, r.visible, r.col]), [[1, true, 0], [2, false, 0]]);
assert.deepEqual(b.rows.map(r => [r.deck, r.visible, r.col]), [[1, false, 0], [2, true, 0]]);

// 4-deck unit (JP07 4-deck, JC11, JP21, 64-bit JP24): all 4 persisted, active slots keep columns 0 and 1
for (const pm of [["1", "2"], ["3", "2"], ["3", "4"], ["1", "4"]]) {{
    const r = sim(["1", "2", "3", "4"], false, 4, true, pm, true);
    assert.deepEqual(r.model, [1, 2, 3, 4]);
    const vis = r.rows.filter(x => x.visible).sort((x, y) => x.col - y.col).map(x => String(x.deck));
    assert.deepEqual(vis, pm);
}}

// 2-deck console (RMZ2 / NH08 / JC16 / JP11 / JP20, isPlayer=false): NEVER instantiates decks 3 or 4
const rmz = sim(["1", "2"], false, 2, true, ["1", "2"], false);
assert.deepEqual(rmz.model, [1, 2]);
const rmzFallback = sim(null, false, 2, true, ["1", "2"], false);
assert.deepEqual(rmzFallback.model, [1, 2]);

// Split-mode single-deck Decks.qml call stays non-persistent
const splitOne = sim(["1", "2"], true, 2, false, [2], false);
assert.deepEqual(splitOne.rows.map(r => [r.deck, r.visible, r.col]), [[2, true, 0]]);

console.log(JSON.stringify({{ ok: true }}));
"""
        )
        self.assertTrue(out["ok"])

    def test_main_view_responsive_waveforms_gates_hidden_pads_and_uses_persistent(self):
        mw = patched("Skins/EngineOS/UI/CompositeControls/PerformanceView/MainViewResponsiveWaveforms.qml")
        self.assertIn(
            "active: responsiveWaveform.padViewController && responsiveWaveform.padViewController.visible &&\n"
            "                (!bottomDecks.visible ||\n"
            "                    Config.device.hasSideScreens ||\n"
            "                    responsiveWaveform.deckControl.useLayoutProxyDeck)\n",
            mw,
        )
        self.assertIn("id: bottomPads\n                persistent: true\n", mw)

    def test_decks_split_mini_pads_stay_active_without_persistent_multiplication(self):
        dk = patched("Skins/EngineOS/UI/CompositeControls/Decks/Decks.qml")
        loader = dk.split("sourceComponent: DeckPads", 1)[0].rsplit("Loader {", 1)[1]
        self.assertIn("control.padsVisible", loader)
        self.assertIn("PerformanceViewDeckControllerInterface.Split", loader)
        self.assertNotIn("PerformanceViewDeckInterface.Mini", loader.split("visible:", 1)[0])
        self.assertIn("visible: active &&\n                        deckLayout.deckView.deckSizeMode === PerformanceViewDeckInterface.Mini", loader)
        inner = dk.split("sourceComponent: DeckPads", 1)[1]
        self.assertNotIn("persistent: true", inner)

    def test_pads_gates_dialogue_touch_and_preserves_mixstream_45e7f40f(self):
        ps = patched("Skins/Embedded/Items/Pads/Pads.qml")
        self.assertIn("onVisibleChanged: if (!visible && padViewDeckModeSelect && padViewDeckModeSelect.visible) padViewDeckModeSelect.hide()", ps)
        # PadModeSelectDialogue.qml hides on Component.onCompleted, so it must remain directly instantiated inside Pads.
        self.assertIn("    PadModeSelectDialogue {\n        deckIndex: pads.deckIndex", ps)
        self.assertIn("enabled: pads.visible && pads.padViewDeckModeSelect.showModeSelectUI", ps)
        # Ensure #222 Mixstream gating from 45e7f40f stays intact.
        self.assertIn('objectName: "MixstreamSweepFx" + pads.deckIndex', ps)
        self.assertIn("active: pads.scMixstream", ps)
        self.assertIn("model: pads.scBeatJumpBank ? [", ps)

    def test_pad_gates_flash_animations_colors_and_mask_when_hidden(self):
        pd = patched("Skins/EngineOS/UI/Controls/Pad.qml")
        self.assertIn(
            "onScPadVisibleChanged: if (!scPadVisible && flashAnimation.running) { flashAnimation.stop(); opacity = Qt.binding(function() { return model.empty ? 1 : 0.3 }) }",
            pd,
        )
        self.assertIn("property bool shouldFlash: pad.visible && model.flash &&", pd)
        self.assertEqual(pd.count("Behavior on color {\n                    enabled: pad.visible\n"), 2)
        self.assertIn("visible: pad.visible && model.activeSymbol", pd)

    def test_deck_track_data_dual_headers_and_two_deck_mini_gating(self):
        dt = patched("Skins/EngineOS/UI/CompositeControls/DeckTrackData/DeckTrackData.qml")
        self.assertNotIn("target: contentLoader", dt)
        self.assertIn("id: mainLoader", dt)
        self.assertIn("id: miniLoader", dt)
        self.assertIn("id: portraitLoader", dt)
        self.assertIn("active: control.scCanMini", dt)

        if not shutil.which("node"):
            self.skipTest("node required for JS logic checks")

        m_grp = re.search(r"readonly property bool scGrouped:\s*([^\n]+)", dt)
        m_spl = re.search(r"readonly property bool scSplit:\s*([^\n]+)", dt)
        m_mini = re.search(r"readonly property bool scCanMini:\s*([\s\S]*?)\n\n", dt)
        self.assertIsNotNone(m_grp)
        self.assertIsNotNone(m_spl)
        self.assertIsNotNone(m_mini)

        out = node(
            f"""
const assert = require('node:assert/strict');
const PerformanceViewDeckControllerInterface = {{ Grouped: 0, Split: 1 }};
const PerformanceViewDeckInterface = {{ Main: 0, Mini: 1 }};
function evalHdr(groupMode, sizeMode, isPortrait, deckCount, ctrlVisible) {{
    const deckView = {{ deckGroupMode: groupMode, deckSizeMode: sizeMode }};
    const scGroupMode = groupMode, scSizeMode = sizeMode;
    const PlanckGUI = {{ views: {{ performanceViewController: {{ deckController: {{ deckViews: new Array(deckCount) }} }} }} }};
    const scGrouped = {m_grp.group(1)};
    const scSplit = {m_spl.group(1)};
    const scCanMini = {m_mini.group(1)};
    return {{
        scGrouped, scSplit, scCanMini,
        mainActive: scGrouped || scSplit,
        mainVis: (scGrouped || scSplit) && ctrlVisible && scSizeMode === 0,
        miniActive: scCanMini,
        miniVis: scCanMini && ctrlVisible && scSizeMode === 1,
        portraitActive: isPortrait,
        portraitVis: isPortrait && ctrlVisible,
    }};
}}

// 4-deck Grouped: both main and mini stay active across Main <-> Mini toggles
const gMain = evalHdr(0, 0, false, 4, true);
const gMini = evalHdr(0, 1, false, 4, true);
assert.equal(gMain.mainActive && gMain.miniActive, true);
assert.equal(gMini.mainActive && gMini.miniActive, true);
assert.deepEqual([gMain.mainVis, gMain.miniVis], [true, false]);
assert.deepEqual([gMini.mainVis, gMini.miniVis], [false, true]);

// Hidden deck hides all child header loaders
const gHid = evalHdr(0, 0, false, 4, false);
assert.deepEqual([gHid.mainVis, gHid.miniVis, gHid.portraitVis], [false, false, false]);

// 2-deck console (RMZ2 / NH08 / JC16): Grouped Main skips unused Mini instantiation
const c2 = evalHdr(0, 0, false, 2, true);
assert.equal(c2.mainActive, true);
assert.equal(c2.miniActive, false);

// Split mode (players): keeps both Main and Mini active
const sMain = evalHdr(1, 0, false, 2, true);
assert.equal(sMain.mainActive && sMain.miniActive, true);

console.log(JSON.stringify({{ ok: true }}));
"""
        )
        self.assertTrue(out["ok"])

    def test_deck_overview_split_right_component_and_time_info_float_binding(self):
        do = patched("Skins/EngineOS/UI/CompositeControls/DeckOverview/DeckOverview.qml")
        self.assertNotIn("target: rightComponentLoader", do)
        self.assertIn("active: control.deckView.deckGroupMode === PerformanceViewDeckControllerInterface.Split", do)
        self.assertIn("visible: active && control.deckView.deckSizeMode === PerformanceViewDeckInterface.Mini && control.deckData.songLoaded", do)

        ti = patched("Skins/Embedded/Items/TimeInfo.qml")
        # timeInfo must NOT flip to null on hide (prevents ScrollableTimeInfo null-deref & Flipable spin)
        self.assertIn("readonly property TimeInfoInterface timeInfo: deckIndex > 0", ti)
        self.assertIn("active: control.showMilliseconds && showing", ti)
        self.assertIn("visible: active && control.visible", ti)
        self.assertIn("when: control.visible && showing", ti)

    @unittest.skipIf(LAB is None, "5.4.0 QRC lab not present")
    def test_full_pack_build_and_translations(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "packs"
            subprocess.run(
                ["python3", str(BUILD_PACKS), "--qrc", str(LAB), "--out", str(out)],
                check=True,
                capture_output=True,
                text=True,
            )
            for lang in ("en", "zh-Hans", "zh-Hant", "es"):
                dp_path = out / lang / "Skins/EngineOS/UI/CompositeControls/DeckPads/DeckPads.qml"
                self.assertTrue(dp_path.is_file(), f"missing {dp_path}")
                dp = dp_path.read_text(encoding="utf-8")
                ps = (out / lang / "Skins/Embedded/Items/Pads/Pads.qml").read_text(encoding="utf-8")
                ti = (out / lang / "Skins/Embedded/Items/TimeInfo.qml").read_text(encoding="utf-8")
                self.assertIn("scPersistentDecks", dp, lang)
                self.assertIn("padViewDeckModeSelect.hide()", ps, lang)
                self.assertIn("active: control.showMilliseconds && showing", ti, lang)

    def test_check_layer_switch_fast_fails_baseline_and_passes_fixed(self):
        verifier = ROOT / "tools/az01-packer/check_layer_switch_fast.py"
        ts = " [2026-11-30T12:53:13.705Z] [EMain          ] [qml                     ]"
        with tempfile.TemporaryDirectory() as tmp:
            census_dir = Path(tmp) / "census"
            timing_dir = Path(tmp) / "timing"
            census_dir.mkdir()
            timing_dir.mkdir()
            # Test wrapped [W] multi-line stock LSW NEW logs in census_dir + clean timing in timing_dir.
            (census_dir / "engine-stock-1.log").write_text(
                "\n".join([
                    f"[W] LSW T0|0|Left|1001500|set=110|from=0|to=1|cpuset=97|{ts}",
                    f"[W] LSW {ts}",
                    f"[W]  NEW|0|QQuickRectangle=320,QQui{ts}",
                    f"[W] ckText=140|{ts}",
                    f"[W] LSW T0|1|Right|1003500|set=121|from=0|to=1|cpuset=110|{ts}",
                    f"[W] LSW NEW|1|QQuickRectangle=318,QQuickText=138|{ts}",
                ]) + "\n"
            )
            (census_dir / "engine-pack-1.log").write_text(
                "\n".join([
                    f"[W] LSW T0|0|Left|1001500|set=50|from=0|to=1|cpuset=42|{ts}",
                    f"[W] LSW NEW|0||{ts}",
                    f"[W] LSW T0|1|Right|1003500|set=48|from=0|to=1|cpuset=40|{ts}",
                    f"[W] LSW NEW|1|QQmlConnections=2,QQuickItem=1|{ts}",
                ]) + "\n"
            )
            (timing_dir / "engine-stock-1.log").write_text(
                "\n".join([
                    f"[W] LSW T0|0|Left|2001500|set=100|from=0|to=1|cpuset=70|{ts}",
                    f"[W] LSW T0|1|Right|2003500|set=105|from=0|to=1|cpuset=96|{ts}",
                ]) + "\n"
            )
            (timing_dir / "engine-pack-1.log").write_text(
                "\n".join([
                    f"[W] LSW T0|0|Left|2001500|set=49|from=0|to=1|cpuset=42|{ts}",
                    f"[W] LSW T0|1|Right|2003500|set=52|from=0|to=1|cpuset=40|{ts}",
                ]) + "\n"
            )
            fail = subprocess.run(
                ["python3", str(verifier), str(census_dir), "--timing-dir", str(timing_dir), "--arm", "stock", "--baseline", "stock"],
                capture_output=True, text=True, check=False,
            )
            self.assertNotEqual(fail.returncode, 0, fail.stdout + fail.stderr)
            self.assertIn("LAYER_FAST_CHECK FAIL", fail.stdout, fail.stderr)
            self.assertIn("rebuilt_median=458>", fail.stdout, fail.stderr)

            ok = subprocess.run(
                ["python3", str(verifier), str(census_dir), "--timing-dir", str(timing_dir), "--arm", "pack", "--baseline", "stock"],
                capture_output=True, text=True, check=False,
            )
            self.assertEqual(ok.returncode, 0, ok.stdout + ok.stderr)
            self.assertIn("LAYER_FAST_CHECK PASS", ok.stdout)
            self.assertIn("rebuilt_med=1.5", ok.stdout)


if __name__ == "__main__":
    unittest.main()
