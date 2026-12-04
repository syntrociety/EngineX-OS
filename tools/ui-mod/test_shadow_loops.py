#!/usr/bin/env python3
"""Regression tests for shadow deck loop display on waveforms and AutoLoop header."""

from __future__ import annotations

import importlib.util
import json
import re
import shutil
import subprocess
import sys
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
BUILD_PACKS = ROOT / "tools/ui-mod/build_packs.py"

sys.path.insert(0, str(ROOT / "tools/az01-packer"))
import legacy_names as legacy

SPEC = importlib.util.spec_from_file_location("ui_mod_build_packs_loops", BUILD_PACKS)
bp = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(bp)

LAB_QRC = Path(legacy.LAB) / "5.4.0/qrc"

STOCK_WAVEFORM_QML = """import QtQuick 2.0
import StateMap 1.0
import airQuick 1.0
import Planck 1.0
import EngineOS.UI.Style 1.0

WaveFormItem {
    id: waveformView
    property int deckIndex: 1
    readonly property var deckView: PlanckGUI.views.performanceViewController.deckController.deckViews[deckIndex - 1]
    readonly property var deckData: deckView && deckView.deckData

    property int numberOfStoredLoopsSameAsActiveLoop: 0

    property int nowLinePositionInSamples: positionItem ? positionItem.currentPosition : 0

    property real currentLoopInPosition: waveformView.deckData
        ? waveformView.deckData.loopRegions.currentLoopInPosition
        : -1
    property real currentLoopOutPosition: waveformView.deckData
        ? waveformView.deckData.loopRegions.currentLoopOutPosition
        : -1
    property int loopStatus: waveformView.deckData ? waveformView.deckData.loopRegions.currentLoopStatus : 0
    property int loopRegionCreationIndex: waveformView.deckData
        ? waveformView.deckData.loopRegions.loopRegionCreationIndex
        : -1

    Loop {
        id: activeLoop
        objectName: "Deck_Waveform_ActiveLoop"

        active: waveformView.deckData ? waveformView.deckData.loopRegions.loopEnableState : false

        view: waveformView
        show: waveformView.loopStatus != 0

        showLoopIn: waveformView.loopStatus & 0x01
        showLoopOut: waveformView.loopStatus & 0x02

        loopIn: {
            if (show) {
                showLoopIn ? parent.currentLoopInPosition : waveformView.nowLinePositionInSamples
            } else {
                0
            }
        }

        loopOut: {
            if (show) {
                showLoopOut ? parent.currentLoopOutPosition : waveformView.nowLinePositionInSamples
            } else {
                0
            }
        }
    }
}
"""

STOCK_WAVEFORM_OVERVIEW_QML = """import QtQuick 2.0
import Planck 1.0
import EngineOS.UI.Style 1.0

Item {
    id: waveformOverview
    objectName: "Deck_WaveformOverview"

    property int deckIndex: 1
    readonly property var deckView: PlanckGUI.views.performanceViewController.deckController.deckViews[deckIndex - 1]
    readonly property var deckData: deckView && deckView.deckData
    readonly property int trackLength: overview.trackData ? overview.trackData.lengthInSamples : 0

    readonly property bool isSlipModeActive: !isRemoteDeck && pSlipActive && pSlipActive.translator
        ? pSlipActive.translator.value
        : false
    readonly property int slipModePosition: isSlipModeActive && pSlipModePosition && pSlipModePosition.translator
        ? pSlipModePosition.translator.unnormalized
        : 0
    readonly property bool songLoaded: deckData?.songLoaded ?? false

    Item {
        id: waveformOverviewContainer

        TrackEndFlashWarning {
            deckIndex: waveformOverview.deckIndex
        }

        Rectangle {
            x: clippedLoopX
            width: clippedLoopWidth
            height: availableHeight
            visible: currentLoopStatus != 0 && waveformOverview.songLoaded

            color: Style.icon02Color
            opacity: loopEnableState ? 0.35 : 0.2

            readonly property bool clipping: proposedLoopX < overview.x
            readonly property int proposedLoopX: (loopInPosition / trackLength) * overview.width
            readonly property int proposedLoopWidth: ((loopOutPosition - loopInPosition) / trackLength) * overview.width
            readonly property int clippedLoopX: Math.max(overview.x, proposedLoopX)
            readonly property int clippedLoopWidth: clipping
                ? Math.max(0, proposedLoopWidth - Math.abs(overview.x - proposedLoopX))
                : proposedLoopWidth

            property real currentLoopInPosition: waveformOverview.deckData
                ? waveformOverview.deckData.loopRegions.currentLoopInPosition
                : -1
            property real currentLoopOutPosition: waveformOverview.deckData
                ? waveformOverview.deckData.loopRegions.currentLoopOutPosition
                : -1
            property bool loopEnableState: waveformOverview.deckData
                ? waveformOverview.deckData.loopRegions.loopEnableState
                : false
            property int currentLoopStatus: waveformOverview.deckData
                ? waveformOverview.deckData.loopRegions.currentLoopStatus
                : 0

            property double nowLinePositionInSamples: (nowLine.x / parent.width) * trackLength

            property double loopInPosition: currentLoopStatus & 0x01 ? currentLoopInPosition : nowLinePositionInSamples
            property double loopOutPosition: currentLoopStatus & 0x02
                ? currentLoopOutPosition
                : nowLinePositionInSamples
        }

        Repeater {
            model: 8

            WaveformOverviewQuickCueMarker {
                objectName: "Deck_WaveformOverview_QuickCueMarker"
                x: trackLength > 0 ? (quickCuePosition / trackLength) * parent.width - width / 2.0 : -width / 2.0
                height: availableHeight

                property int cueIndex: index + 1
                property var quickCue: waveformOverview.deckData && waveformOverview.deckData.getQuickCue(cueIndex)
                visible: quickCue ? quickCue.exists : false
                property real quickCuePosition: quickCue ? quickCue.position : 0
                markerColor: quickCue ? quickCue.color : "red"

                triangleScale: waveformOverview.markerScale
            }
        }
    }
}
"""

STOCK_AUTOLOOP_QML = """import QtQuick
import QtQuick.Layouts

import EngineOS.UI.Style
import EngineOS.UI.Controls
import UIKit.Icons

import Planck

RowLayout {
    id: autoLoop

    required property AutoLoopViewInterface view

    readonly property bool loopEnabled: !!view?.loopEnableState

    property alias textFont: autoLoopText.font
    property alias iconWidth: autoloopImage.implicitWidth
    property alias iconHeight: autoloopImage.implicitHeight

    readonly property bool showText: Config.device.hasAutoLoop || loopEnabled

    spacing: 6

    LoopLength {
        id: autoloopImage
        objectName: "Deck_AutoLoop_Icon"

        implicitWidth: 48
        implicitHeight: 25

        color: autoLoop.loopEnabled ? Style.active01Color : Style.icon01Color
        Behavior on color {
            ColorAnimation {
                duration: Style.colorAnimationDuration
            }
        }
    }

    Text {
        id: autoLoopText
        objectName: "Deck_AutoLoop_Text"

        Layout.alignment: Qt.AlignHCenter | Qt.AlignLeft
        Layout.preferredWidth: parent.Layout.preferredWidth
            ? parent.Layout.preferredWidth - parent.spacing - autoloopImage.width
            : -1

        horizontalAlignment: Text.AlignLeft
        verticalAlignment: Text.AlignVCenter
        textFormat: Text.StyledText

        font: Style.fontH0
        color: autoLoop.loopEnabled ? Style.active01Color : Style.font01Color
        Behavior on color {
            ColorAnimation {
                duration: Style.colorAnimationDuration
            }
        }

        text: parent.showText && autoLoop.view ? autoLoop.view.autoLoopLabel : "--"
    }
}
"""


def _apply_patches(rel: str, stock_text: str) -> str:
    old_root = bp.ROOT
    try:
        bp.ROOT = "Skins/Embedded/"
        patches = bp.edits(False)
    finally:
        bp.ROOT = old_root
    if rel not in patches:
        raise AssertionError(f"missing QML patch entry for {rel}")
    text = stock_text
    for old, new in patches[rel]:
        if old.startswith(("rgbMode ?", "colorHigh", "colorMid", "colorLow", "elapsed")):
            continue
        cnt = text.count(old)
        if cnt != 1:
            raise AssertionError(f"{rel}: expected 1 match for {old!r}, got {cnt}")
        text = text.replace(old, new, 1)
    return text


def _extract_services_shadow_js() -> str:
    names = (
        "scDeckLocked",
        "scPhaseMeterOf",
        "scWaveformPositionOf",
        "scShadowVisible",
        "scShadowDeckFor",
        "scShadowData",
        "scShadowRate",
        "scShadowPosition",
        "scShadowProperties",
        "scShadowTick",
        "scShadowPost",
        "scShadowPoll",
        "scShadowPollIdle",
        "scShadowDisplayFetch",
        "scShadowSameSample",
        "scShadowApplyDisplay",
        "scShadowCovers",
        "scShadowBusy",
        "scShadowApplyAll",
        "scShadowApply",
        "scShadowFeed",
        "scShadowEmpty",
        "scShadowScratchLine",
        "scShadowScratchRelease",
        "scShadowSpeed",
        "scShadowCues",
        "scShadowBeat",
        "scShadowLoad",
        "scShadowWrong",
        "scShadowHolds",
        "scShadowEndGap",
        "scShadowEnd",
        "scShadowSeek",
        "scShadowMirror",
        "scShadowMirrorOff",
        "scShadowLink",
        "scShadowLinkEdge",
        "scPress",
        "scShadowWake",
        "scShadowLine",
        "scShadowLandingSeek",
        "scShadowLandingTick",
        "scShadowBend",
        "scShadowBendEnd",
        "scShadowNudgeTick",
        "scShadowNudgeDrop",
        "scShadowNudgeEnd",
        "scShadowLoopTick",
        "scShadowMasterBack",
        "scPressWrite",
        "scMasterPresses",
        "scLayerPath",
        "scPairedLanes",
        "scPairedFollow",
        "scShadowHeldBy",
        "scShadowEngineHeld",
        "scConsoleSendDecks",
    )
    funcs = []
    for name in names:
        m = re.search(r"(?m)^\tfunction " + name + r"\([^\n]*\) \{", bp.SERVICES_MAIN)
        if not m:
            raise AssertionError(f"missing function {name} in SERVICES_MAIN")
        line_end = bp.SERVICES_MAIN.index("\n", m.start())
        if bp.SERVICES_MAIN[m.start() : line_end].rstrip().endswith("}"):
            end = line_end
        else:
            end = bp.SERVICES_MAIN.index("\n\t}", m.end()) + 3
        funcs.append(bp.SERVICES_MAIN[m.start() : end])
    return "\n".join(funcs)


def _extract_prop_expr(qml: str, decl_prefix: str) -> str:
    idx = qml.find(decl_prefix)
    if idx < 0:
        raise AssertionError(f"missing property prefix {decl_prefix!r}")
    rest = qml[idx + len(decl_prefix) :]
    lines = []
    for line in rest.splitlines():
        s = line.strip()
        if lines and (
            s == ""
            or s == "}"
            or s.startswith(("property ", "readonly property "))
            or re.match(r"^[A-Za-z_][A-Za-z0-9_.]*\s*[:{]", s)
        ):
            break
        lines.append(s)
    return " ".join(l for l in lines if l)


class ShadowLoopsQmlPatchTest(unittest.TestCase):
    def test_waveform_overview_and_autoloop_patches_have_zero_timers(self):
        wf = _apply_patches("Skins/Embedded/Views/Common/Waveform/Waveform.qml", STOCK_WAVEFORM_QML)
        ov = _apply_patches("Skins/Embedded/Views/Common/WaveformOverview/WaveformOverview.qml", STOCK_WAVEFORM_OVERVIEW_QML)
        al = _apply_patches("Skins/EngineOS/UI/CompositeControls/Deck/DeckItem/AutoLoop.qml", STOCK_AUTOLOOP_QML)

        for label, text in (("Waveform.qml", wf), ("WaveformOverview.qml", ov), ("AutoLoop.qml", al)):
            self.assertNotIn("Timer {", text, f"{label} must not add a QML Timer")
            self.assertNotIn("FrameAnimation", text, f"{label} must not add a FrameAnimation")

        self.assertIn("scHead", wf)
        self.assertIn("scHead", ov)
        self.assertIn("loopLabel", al)
        self.assertIn("deckIndex: scDisplay.deck\n                                        view: scHeader.dv ? scHeader.dv.autoLoopView : null", bp.SHADOW_LAYER)
        self.assertIn("deckIndex: scDisplay.deck\n                                view: scHeader.dv ? scHeader.dv.autoLoopView : null", bp.SHADOW_LAYER)

        if LAB_QRC.is_dir():
            old_root = bp.ROOT
            try:
                bp.ROOT = "Skins/Embedded/"
                patches = bp.edits(False)
                for rel in (
                    "Skins/Embedded/Views/Common/Waveform/Waveform.qml",
                    "Skins/Embedded/Views/Common/WaveformOverview/WaveformOverview.qml",
                    "Skins/EngineOS/UI/CompositeControls/Deck/DeckItem/AutoLoop.qml",
                ):
                    stock_text = (LAB_QRC / rel).read_text(encoding="utf-8")
                    text = stock_text
                    for old, new in patches[rel]:
                        text = bp.patch(text, old, new, rel)
                    self.assertEqual(text.count("Timer {"), stock_text.count("Timer {"))
                    self.assertEqual(text.count("FrameAnimation"), stock_text.count("FrameAnimation"))
            finally:
                bp.ROOT = old_root

    @unittest.skipUnless(shutil.which("node"), "node required for QML expression evaluation")
    def test_waveform_overview_and_autoloop_evaluate_shadow_and_local_states(self):
        wf = _apply_patches("Skins/Embedded/Views/Common/Waveform/Waveform.qml", STOCK_WAVEFORM_QML)
        ov = _apply_patches("Skins/Embedded/Views/Common/WaveformOverview/WaveformOverview.qml", STOCK_WAVEFORM_OVERVIEW_QML)
        al = _apply_patches("Skins/EngineOS/UI/CompositeControls/Deck/DeckItem/AutoLoop.qml", STOCK_AUTOLOOP_QML)

        wf_in_expr = _extract_prop_expr(wf, "property real currentLoopInPosition:")
        wf_out_expr = _extract_prop_expr(wf, "property real currentLoopOutPosition:")
        wf_status_expr = _extract_prop_expr(wf, "property int loopStatus:")
        wf_active_expr = _extract_prop_expr(wf[wf.index("id: activeLoop") :], "active:")

        ov_in_expr = _extract_prop_expr(ov, "property real currentLoopInPosition:")
        ov_out_expr = _extract_prop_expr(ov, "property real currentLoopOutPosition:")
        ov_enable_expr = _extract_prop_expr(ov, "property bool loopEnableState:")
        ov_status_expr = _extract_prop_expr(ov, "property int currentLoopStatus:")

        al_loop_expr = _extract_prop_expr(al, "readonly property bool scLoop:")
        al_text_expr = _extract_prop_expr(al, "text:")

        script = f"""
const assert = require("assert");
const heads = {{}};
const root = {{ scShadowHeadOf: d => heads[d] || ({{}}) }};
let deckIndex = 2;
const scSampleRate = 48000;
const deckData = {{
    loopRegions: {{
        currentLoopInPosition: 1000,
        currentLoopOutPosition: 2000,
        currentLoopStatus: 3,
        loopEnableState: true,
    }}
}};
const waveformView = {{ deckData }};
const waveformOverview = {{
    deckIndex, deckData, songLoaded: true, width: 1000,
    get scHead() {{ return root.scShadowHeadOf(deckIndex); }},
    get scHasShadowLoop() {{ return !!this.scHead && typeof this.scHead.loopStatus === "number"; }},
    get scSampleRate() {{ return scSampleRate; }},
}};
const Config = {{ device: {{ hasAutoLoop: false }} }};
const view = {{ loopEnableState: true, autoLoopLabel: "2" }};
let parent = {{
    get showText() {{ return Config.device.hasAutoLoop || evalLoop(); }},
    get scHead() {{ return heads[deckIndex] || null; }},
    get view() {{ return view; }},
}};
const autoLoop = parent; // 5.4.0: the Text's parent is the root RowLayout, id: autoLoop
function evalWaveform() {{
    const scHead = root.scShadowHeadOf(deckIndex);
    const scHasShadowLoop = !!scHead && typeof scHead.loopStatus === "number";
    waveformView.scHead = scHead;
    waveformView.scHasShadowLoop = scHasShadowLoop;
    const loopIn = {wf_in_expr};
    const loopOut = {wf_out_expr};
    const loopStatus = {wf_status_expr};
    const active = !!({wf_active_expr});
    return {{ loopIn, loopOut, loopStatus, active, show: loopStatus !== 0 }};
}}
function evalOverview() {{
    const currentLoopInPosition = {ov_in_expr};
    const currentLoopOutPosition = {ov_out_expr};
    const loopEnableState = !!({ov_enable_expr});
    const currentLoopStatus = {ov_status_expr};
    const trackLength = 48000 * 100;
    const x = Math.trunc((currentLoopInPosition / trackLength) * 1000);
    const width = Math.trunc(((currentLoopOutPosition - currentLoopInPosition) / trackLength) * 1000);
    return {{
        loopIn: currentLoopInPosition,
        loopOut: currentLoopOutPosition,
        loopEnableState,
        currentLoopStatus,
        visible: currentLoopStatus !== 0 && waveformOverview.songLoaded,
        opacity: loopEnableState ? 0.35 : 0.2,
        x,
        width,
    }};
}}
function evalLoop() {{
    return !!({al_loop_expr});
}}
function evalAutoLoopText() {{
    return {al_text_expr};
}}

// 1. Local deck (empty scShadowHead): uses stock deckData & view untouched.
assert.deepEqual(evalWaveform(), {{ loopIn: 1000, loopOut: 2000, loopStatus: 3, active: true, show: true }});
assert.deepEqual(evalOverview().loopIn, 1000);
assert.equal(evalLoop(), true);
assert.equal(evalAutoLoopText(), "2");

// 2. Shadow deck, 4-beat loop set (source true overrides or lights even when local view is false).
view.loopEnableState = false;
view.autoLoopLabel = "4";
heads[2] = {{ loop: true, loopStatus: 3, loopIn: 4000, loopOut: 6000, loopIndex: 7, loopLabel: "4" }};
assert.deepEqual(evalWaveform(), {{ loopIn: 192000, loopOut: 288000, loopStatus: 3, active: true, show: true }});
let ov4 = evalOverview();
assert.equal(ov4.visible, true);
assert.equal(ov4.opacity, 0.35);
assert.equal(ov4.loopIn, 192000);
assert.equal(ov4.loopOut, 288000);
assert.equal(ov4.width, 20);
assert.equal(evalLoop(), true);
assert.equal(evalAutoLoopText(), "4");

// 3. Shadow deck resized to 8-beat loop.
heads[2] = {{ loop: true, loopStatus: 3, loopIn: 4000, loopOut: 8000, loopIndex: 8, loopLabel: "8" }};
assert.deepEqual(evalWaveform(), {{ loopIn: 192000, loopOut: 384000, loopStatus: 3, active: true, show: true }});
let ov8 = evalOverview();
assert.equal(ov8.width, ov4.width * 2);
assert.equal(evalAutoLoopText(), "8");

// 4. Shadow deck moved loop.
heads[2] = {{ loop: true, loopStatus: 3, loopIn: 8000, loopOut: 12000, loopIndex: 8, loopLabel: "8" }};
assert.deepEqual(evalWaveform(), {{ loopIn: 384000, loopOut: 576000, loopStatus: 3, active: true, show: true }});
let ovMove = evalOverview();
assert.ok(ovMove.x > ov8.x);

// 5. Shadow deck loop exit: waveform & overview keep inactive region (opacity 0.2), AutoLoop icon turns inactive even if local were true.
view.loopEnableState = true;
Config.device.hasAutoLoop = true;
heads[2] = {{ loop: false, loopStatus: 3, loopIn: 8000, loopOut: 12000, loopIndex: 8, loopLabel: "8" }};
assert.deepEqual(evalWaveform(), {{ loopIn: 384000, loopOut: 576000, loopStatus: 3, active: false, show: true }});
let ovExit = evalOverview();
assert.equal(ovExit.visible, true);
assert.equal(ovExit.opacity, 0.2);
assert.equal(evalLoop(), false);
assert.equal(evalAutoLoopText(), "8");

// 6. Loop cleared (DeleteLoopIn -> loopStatus 0).
heads[2] = {{ loop: false, loopStatus: 0, loopIn: 0, loopOut: 0, loopIndex: 8, loopLabel: "8" }};
assert.deepEqual(evalWaveform(), {{ loopIn: -1, loopOut: -1, loopStatus: 0, active: false, show: false }});
assert.equal(evalOverview().visible, false);
"""
        res = subprocess.run(["node", "-e", script], capture_output=True, text=True)
        self.assertEqual(res.returncode, 0, f"node failed:\n{res.stderr}\n{res.stdout}")


@unittest.skipUnless(shutil.which("node"), "node required for shadow JS behavioral test")
class ShadowLoopsRuntimeBehaviorTest(unittest.TestCase):
    def test_sender_posts_set_resize_move_exit_immediately_on_decks_post_without_extra_requests(self):
        js_funcs = _extract_services_shadow_js()
        script = r'''
const assert = require("assert");
let now = 10000;
Date.now = () => now;
globalThis.root = globalThis;
Object.assign(globalThis, {
    scFourDeckRole: "13", scPlayer: true, scShadowDisplayOnly: false, scShadowEngineMask: 30, scShadowLineMask: 0,
    scShadowExpiryMs: 3000, scShadowAt: {}, scShadowDisplay: {}, scShadowEmptyArray: [], scShareLive: false,
    scShadowDisplayRequests: {}, scShadowDisplayText: {}, scShadowGridCache: {}, scShadowLiveCueCache: {},
    scShadowCdjMaster: false, scPressQueue: [], scMasterOwn: [0, 0, 0, 0, 0], scShadowEmptyObject: {}, scShadowHead: {},
    scShadowMineRole: "?", scShadowMine: [], scShadowSampleSpare: {}, scShadowDeckProperties: {}, scShadowOwn: [],
    scShadowPostRequest: null, scShadowPollRequest: null, scShadowResponseVersion: "", scShadowPostPending: false,
    scShadowLinkId: "{peer-a}", scShadowLinkAt: now, scShadowTextAt: {},
    scShadowSent: [], scShadowFullAt: 0, scShadowPostFull: true, scShadowLive: { seen: 0 },
    scShadowScratchTimer: { running: false, start() { this.running = true; }, stop() { this.running = false; } },
    scShadowNudgeTimer: { running: false, start() { this.running = true; }, stop() { this.running = false; } },
    scShadowLoopTimer: { running: false, start() { this.running = true; }, stop() { this.running = false; } },
    scShadowTickTimer: { interval: 40 }, scShadowBusyAt: 0, scShadowRoleDirty: true, scShadowPoll: () => {},
    scShadowPrev: {}, scShadowCueCache: {}, scShadowPostAt: 0, scShadowPollAt: now, scShadowDebug: false,
    scShadowActiveDeck: 1, scPairedOn: false, scPairedEmpty: 0, scPausedShadowFollow: false, scShadowFeedSent: {}, scShadowFeedPlaying: 0,
    scShadowLead: 0, scShadowPeerLead: 0, scShadowPeerPlaying: false, scShadowMasterAt: 0,
    scShadowGen: 0, scShadowVer: 0, scShadowIdle: false, scShadowLinePaths: [], scOwnPlayer: 1, scOwnService: () => "",
    scPhaseMeterOf: () => null, scWaveformPositionOf: () => null,
    scShadowLine: () => {}, scShadowLandingTick: () => {}, scShadowMasterBack: () => {},
    scShadowApplyDisplay: () => {}, scShadowCovers: () => [],
    scTr(path) {
        if (!props[path]) {
            const p = {
                state: false, value: 0, unnormalized: 0,
                string: path === "/Network/NetworkId" ? "{peer-a}" : path.endsWith("/SyncMode") ? "Off" : "",
                index: 0, stateTrueCount: 0,
                stateChanged: { connect(fn) { connected.push({ path, fn }); } },
            };
            props[path] = p;
        }
        return props[path];
    },
    Planck: { getProperty(path) { return { translator: scTr(path) }; } },
});
const props = {};
const connected = [];
const posts = [];
globalThis.XMLHttpRequest = class {
    open(method, url) { this.method = method; this.url = url; this.readyState = 1; }
    setRequestHeader() {}
    send(body) {
        posts.push({ url: this.url, body: body ? JSON.parse(body) : null, at: now });
        this.readyState = 4; this.status = 200;
        if (this.onreadystatechange) this.onreadystatechange();
    }
};
''' + js_funcs + r'''
const d1 = (suffix, fields) => Object.assign(scTr("/Engine/Deck1/" + suffix), fields);
d1("Track/SampleRate", { value: 44100 });
d1("Track/SongLoaded", { state: true });
d1("Track/TrackUri", { string: "file:///a.flac" });
d1("Track/SongName", { string: "Track A" });
d1("Track/ArtistName", { string: "Artist" });
d1("Track/TrackLength", { unnormalized: 200 * 44100 });
d1("OriginalBPM", { unnormalized: 128 });
d1("CurrentBPM", { unnormalized: 128 });
d1("SpeedState", { string: "0.0" });
d1("Track/AutoLoopIndex", { index: 7 });
d1("Track/CurrentLoopStatus", { unnormalized: 0 });
d1("Track/CurrentLoopInPosition", { value: -1 });
d1("Track/CurrentLoopOutPosition", { value: -1 });
d1("Track/LoopEnableState", { state: false });

scShadowTick();
assert.equal(posts.length, 1);
posts.length = 0;

// Resting deck cools to 200 ms without triggering any full post.
now += 2500;
scShadowTick();
assert.equal(scShadowTickTimer.interval, 200);
assert.equal(posts.filter(p => p.url.endsWith("/v1/enginex/decks")).length, 0);

const expectImmediateFullPost = (label, mutate) => {
    posts.length = 0;
    mutate();
    now += scShadowTickTimer.interval;
    scShadowTick();
    assert.equal(scShadowTickTimer.interval, 40, label + ": loop edge wakes tick interval to 40 ms");
    assert.equal(posts.length, 1, label + ": expected 1 immediate post, got " + JSON.stringify(posts));
    assert.equal(posts[0].url, "http://127.0.0.1:8080/v1/enginex/decks", label + ": must reuse existing deck post URL");
    return posts[0].body.find(x => x.deck === 1);
};

// 1. Set 4-beat loop.
const set4 = expectImmediateFullPost("set 4-beat", () => {
    d1("Track/LoopEnableState", { state: true });
    d1("Track/CurrentLoopStatus", { unnormalized: 3 });
    d1("Track/CurrentLoopInPosition", { value: 3750 * 44.1 });
    d1("Track/CurrentLoopOutPosition", { value: 5625 * 44.1 });
    d1("Track/AutoLoopIndex", { index: 7 });
});
assert.equal(set4.loop, true);
assert.equal(set4.loopStatus, 3);
assert.equal(set4.loopIndex, 7);
assert.equal(set4.loopIn, 3750);
assert.equal(set4.loopOut, 5625);

// 2. Resize to 8-beat loop.
const set8 = expectImmediateFullPost("resize 8-beat", () => {
    d1("Track/CurrentLoopOutPosition", { value: 7500 * 44.1 });
    d1("Track/AutoLoopIndex", { index: 8 });
});
assert.equal(set8.loopStatus, 3);
assert.equal(set8.loopIndex, 8);
assert.equal(set8.loopOut, 7500);

// 3. Move loop.
const moved = expectImmediateFullPost("move loop", () => {
    d1("Track/CurrentLoopInPosition", { value: 7500 * 44.1 });
    d1("Track/CurrentLoopOutPosition", { value: 11250 * 44.1 });
});
assert.equal(moved.loopIn, 7500);
assert.equal(moved.loopOut, 11250);

// 4. Exit loop: loop becomes false while loopStatus=3 keeps loopIn/loopOut for inactive waveform display.
const exited = expectImmediateFullPost("exit loop", () => {
    d1("Track/LoopEnableState", { state: false });
    d1("Track/CurrentLoopStatus", { unnormalized: 3 });
});
assert.equal(exited.loop, false);
assert.equal(exited.loopStatus, 3);
assert.equal(exited.loopIndex, 8);
assert.equal(exited.loopIn, 7500);
assert.equal(exited.loopOut, 11250);

// 5. Clear loop (DeleteLoopIn).
const cleared = expectImmediateFullPost("clear loop", () => {
    d1("Track/CurrentLoopStatus", { unnormalized: 0 });
    d1("Track/CurrentLoopInPosition", { value: -1 });
    d1("Track/CurrentLoopOutPosition", { value: -1 });
});
assert.equal(cleared.loop, false);
assert.equal(cleared.loopStatus, 0);
assert.equal(cleared.loopIn, 0);
assert.equal(cleared.loopOut, 0);
'''
        res = subprocess.run(["node", "-e", script], capture_output=True, text=True)
        self.assertEqual(res.returncode, 0, f"sender test failed:\n{res.stderr}\n{res.stdout}")

    def test_receiver_syncs_autoloop_index_and_exited_loop_never_fights_playback(self):
        js_funcs = _extract_services_shadow_js()
        script = r'''
const assert = require("assert");
let now = 20000;
Date.now = () => now;
globalThis.root = globalThis;
const props = {};
const forbiddenWrites = [];
const feeds = [];
Object.assign(globalThis, {
    scFourDeckRole: "13", scPlayer: true, scShadowDisplayOnly: false, scShadowEngineMask: 30, scShadowLineMask: 0,
    scShadowExpiryMs: 3000, scShadowAt: {}, scShadowDisplay: {}, scShadowEmptyArray: [], scShareLive: false,
    scShadowDisplayRequests: {}, scShadowDisplayText: {}, scShadowGridCache: {}, scShadowLiveCueCache: {},
    scShadowCdjMaster: false, scPressQueue: [], scMasterOwn: [0, 0, 0, 0, 0], scShadowEmptyObject: {}, scShadowHead: {},
    scShadowMineRole: "?", scShadowMine: [], scShadowSampleSpare: {}, scShadowDeckProperties: {}, scShadowOwn: [],
    scShadowPostRequest: null, scShadowPollRequest: null, scShadowResponseVersion: "", scShadowPostPending: false,
    scShadowLinkId: "", scShadowLinkAt: -Infinity, scShadowTextAt: {},
    scShadowSent: [], scShadowFullAt: 0, scShadowPostFull: true, scShadowLive: { seen: 0 },
    scShadowScratchTimer: { running: false, start() { this.running = true; }, stop() { this.running = false; } },
    scShadowNudgeTimer: { running: false, start() { this.running = true; }, stop() { this.running = false; } },
    scShadowLoopTimer: { running: false, start() { this.running = true; }, stop() { this.running = false; } },
    scShadowTickTimer: { interval: 40 }, scShadowBusyAt: 0, scShadowRoleDirty: true,
    scShadowPrev: {}, scShadowCueCache: {}, scShadowPostAt: 0, scShadowPollAt: now, scShadowDebug: false,
    scShadowActiveDeck: 0, scPairedOn: false, scPairedEmpty: 0, scPausedShadowFollow: true, scShadowFeedSent: {}, scShadowFeedPlaying: 0,
    scShadowLead: 0, scShadowPeerLead: 0, scShadowPeerPlaying: false, scShadowMasterAt: 0,
    scShadowGen: 0, scShadowVer: 0, scShadowIdle: false, scShadowLinePaths: [],
    scShadowHolds: () => true, scShadowEnd: () => false, scShadowMirror: () => {}, scShadowMirrorOff: () => {}, scShadowCues: () => {}, scShadowBeat: () => {},
    scTr(path) {
        if (!props[path]) {
            const p = {
                _state: path.endsWith("/SongLoaded") || path.endsWith("/PlayState"),
                _value: path.endsWith("/SampleRate") ? 48000 : path.endsWith("/Speed") ? 0.5 : 0,
                unnormalized: path.endsWith("/TrackLength") ? 48000 * 300 : path.endsWith("/TrackPosition") ? 48000 * 8 : 0,
                string: path.endsWith("/SyncMode") ? "Off" : path.endsWith("/SpeedRange") ? "8" : "",
                _index: 4,
                get state() { return this._state; },
                set state(v) {
                    if (/AutoLoopEnable|LoopEnableState|LoopIn|LoopOut|Reloop/.test(path)) forbiddenWrites.push(path);
                    this._state = v;
                },
                get value() { return this._value; },
                set value(v) { this._value = v; },
                get index() { return this._index; },
                set index(v) { this._index = v; },
            };
            props[path] = p;
        }
        return props[path];
    },
    Planck: { getProperty(path) { return { translator: scTr(path) }; } },
});
globalThis.XMLHttpRequest = class {
    open(method, url) { this.url = url; }
    setRequestHeader() {}
    send(body) { if (this.url.endsWith("/shadow/position-feed")) feeds.push(JSON.parse(body)); }
};
''' + js_funcs + r'''
scShadowAt[2] = { path: "/copy.flac", id: "track-a", pendingLoad: false, ready: true, sampleRate: 48000, seekAt: 0, jumps: 0 };
const sendDeck = (overrides) => {
    now += 40;
    scShadowApplyAll([Object.assign({
        deck: 2, path: "/copy.flac", id: "track-a", playing: true, scratch: false, stale: false,
        positionMs: 4000, at: now, pitch: 0, bpm: 128, currentBpm: 128, range: 8, keylock: false, cues: [], seq: now,
    }, overrides)], false);
};

// 1. Active 4-beat loop: syncs AutoLoopIndex=7 and arms feed loop wrapping.
sendDeck({ loop: true, loopStatus: 3, loopIn: 3750, loopOut: 5625, loopIndex: 7 });
assert.equal(scShadowHead[2].loop, true);
assert.equal(scShadowHead[2].loopStatus, 3);
assert.equal(scShadowHead[2].loopLabel, "4");
assert.equal(scTr("/Engine/Deck2/Track/AutoLoopIndex").index, 7);
assert.deepEqual([scShadowAt[2].loop.in, scShadowAt[2].loop.out], [3750, 5625]);
assert.equal(feeds[feeds.length - 1].loopInSamples, 3750 * 48);
assert.equal(feeds[feeds.length - 1].loopOutSamples, 5625 * 48);

// 2. Resized to 8-beat + moved forward.
sendDeck({ positionMs: 8200, loop: true, loopStatus: 3, loopIn: 7500, loopOut: 11250, loopIndex: 8 });
assert.equal(scShadowHead[2].loopLabel, "8");
assert.equal(scTr("/Engine/Deck2/Track/AutoLoopIndex").index, 8);
assert.deepEqual([scShadowAt[2].loop.in, scShadowAt[2].loop.out], [7500, 11250]);

// 3. Loop exited while playing past loopOut: scShadowHead keeps loopStatus=3 region, but at.loop & feed wrapping stop!
sendDeck({ positionMs: 11600, loop: false, loopStatus: 3, loopIn: 7500, loopOut: 11250, loopIndex: 8 });
assert.equal(scShadowHead[2].loop, false);
assert.equal(scShadowHead[2].loopStatus, 3);
assert.equal(scShadowHead[2].loopIn, 7500);
assert.equal(scShadowHead[2].loopOut, 11250);
assert.equal(scShadowHead[2].loopLabel, "8");
assert.equal(scShadowAt[2].loop, null, "exited loop must clear at.loop immediately");
assert.equal(scShadowAt[2].sourceTarget, 11600, "position past loopOut must not wrap back to loopIn");
assert.equal(feeds[feeds.length - 1].loopInSamples, 0);
assert.equal(feeds[feeds.length - 1].loopOutSamples, 0);
assert.deepEqual(forbiddenWrites, [], "copy deck C++ loop control must never be triggered");
'''
        res = subprocess.run(["node", "-e", script], capture_output=True, text=True)
        self.assertEqual(res.returncode, 0, f"receiver test failed:\n{res.stderr}\n{res.stdout}")


if __name__ == "__main__":
    unittest.main()
