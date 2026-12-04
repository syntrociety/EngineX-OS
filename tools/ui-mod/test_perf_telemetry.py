#!/usr/bin/env python3
"""Tests for step 2 performance telemetry: silent when debug_telemetry is off, <=110 chars when on."""

from __future__ import annotations

import importlib.util
import json
import re
import shutil
import subprocess
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
SPEC = importlib.util.spec_from_file_location("ui_mod_build_packs", ROOT / "tools/ui-mod/build_packs.py")
bp = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(bp)

ED = "Skins/Embedded/Views/Common/BeatGridEditView/Items/Buttons/Editor/"

STOCK = {
    "Skins/Embedded/Views/EmbeddedView.qml": """import QtQuick 2.0
import Planck 1.0
    Loader {
        id: beatGridEditView
        z: ZValues.Overlay
        anchors.fill: parent
        sourceComponent: BeatGridEditView {}
    }
    MainViewResponsiveWaveforms {
        id: mainViewLayoutResponsiveWaveforms
        visible: canToggleBrowseView && playerViewVisible && PlanckGUI.views.controlCenter.dragPosition !== 1
    }
""",
    "airAssignments/InputAssignment/IncDecValueOutput.qml": (
        # The 5.4.0 qrc's own lines (qmlformat output).
        "import airAssignments 1.0\n"
        "import QtQuick 2.0\n"
        "    function changeValue(channel, value) {\n"
        "        var t = target.get(channel, value)\n"
        "\n"
        "        if (!t || (t.editable !== undefined && !t.editable)) return\n"
        "\n"
        "        if (increaseValue) t.incValue(changeAmount, maximum, minimum, roundRobin, false)\n"
        "        else t.decValue(changeAmount, minimum, maximum, roundRobin, false)\n"
        "    }\n"
    ),
    ED + "ShiftGridLeft.qml": "    onPressedChanged: viewController.setShiftingGridLeft(pressed)\n",
    ED + "ShiftGridRight.qml": "    onPressedChanged: viewController.setShiftingGridRight(pressed)\n",
    ED + "ShiftDownbeatLeft.qml": "    onClicked: viewController.shiftDownbeatBackwards()\n",
    ED + "ShiftDownbeatRight.qml": "    onClicked: viewController.shiftDownbeatForwards()\n",
    ED + "IncreaseBpm.qml": "    onPressedChanged: viewController.setIncreasingBpm(pressed)\n",
    ED + "DecreaseBpm.qml": "    onPressedChanged: viewController.setDecreasingBpm(pressed)\n",
}

_EDITS = {}


def patched(rel: str) -> str:
    if not _EDITS:
        bp.ROOT = "Skins/Embedded/"
        _EDITS.update(bp.edits(False))
    text = STOCK[rel]
    for old, new in _EDITS.get(rel, []):
        if old in text:
            text = bp.patch(text, old, new, rel)
    return text


def service_function(name: str) -> str:
    m = re.search(r"\n\tfunction " + name + r"\([^)]*\) \{\n.*?\n\t\}\n", bp.SERVICES_MAIN, re.S)
    assert m, f"SERVICES_MAIN.{name}"
    return m.group(0)


def node(script: str):
    r = subprocess.run(["node", "-e", script], capture_output=True, text=True, timeout=30)
    if r.returncode:
        raise AssertionError(r.stderr)
    return json.loads(r.stdout)


class PerfTelemetryPatchTest(unittest.TestCase):
    def test_loader_and_buttons_stay_dormant_when_telemetry_off(self):
        ev = patched("Skins/Embedded/Views/EmbeddedView.qml")
        self.assertIn("import QtQuick.Window 2.15\n", ev)
        self.assertIn("id: scPerfTelemetry\n        active: typeof root !== \"undefined\" && !!root && !!root.scShadowDebug\n", ev)
        self.assertIn("ignoreUnknownSignals: true", ev)
        self.assertIn('Object.assign({}, ev, {mode: ev.act, act: "perf-grid"})', ev)
        # Ensure we did NOT alter beatGridEditView or mainViewLayoutResponsiveWaveforms visibility (problem must remain unfixed).
        self.assertIn("visible: canToggleBrowseView && playerViewVisible && PlanckGUI.views.controlCenter.dragPosition !== 1\n", ev)
        for btn in ("ShiftGridLeft.qml", "ShiftGridRight.qml", "ShiftDownbeatLeft.qml", "ShiftDownbeatRight.qml", "IncreaseBpm.qml", "DecreaseBpm.qml"):
            out = patched(ED + btn)
            self.assertIn("root.scShadowDebug", out, btn)


@unittest.skipUnless(shutil.which("node"), "node runs the patched QML JavaScript")
class PerfTelemetryRuntimeTest(unittest.TestCase):
    def test_silent_when_off_and_bounded_when_on(self):
        fns = "\n".join(service_function(n) for n in ("scPerfEmit", "scPerfPressAge", "scPerfCopyCount", "scPerfLayerLine", "scPerfGridLine"))
        out = node(f"""
            const lines = [], posted = []
            let flushes = 0
            console.warn = l => lines.push(l)
            const root = {{
                scShadowDebug: false,
                scFourDeckOn: false,
                scShadowEngineMask: 12, // bits 2 & 3 -> 2 copies
                scShadowVisible: d => false,
                scShadowDbg: o => posted.push(o),
                scShadowDbgFlush: () => flushes++,
            }}
            {fns}
            const layerEv = {{side: "L", from: 0, to: 1, ms: 9999, set: 8888, src: "btn", d4: true, copy: scPerfCopyCount(), pads: true, prx: false}}
            const gridEv = {{d: 1, act: "shift", max: 9999, o33: 999, fps: 120, bg: true, d4: true, copy: scPerfCopyCount(), j: 9999}}
            // Off: must emit absolutely nothing (0 console lines, 0 posts, 0 flushes).
            const rOff1 = scPerfEmit(scPerfLayerLine(layerEv), Object.assign({{act: "perf-layer"}}, layerEv))
            const rOff2 = scPerfEmit(scPerfGridLine(gridEv), Object.assign({{act: "perf-grid"}}, gridEv))
            const offCount = [lines.length, posted.length, flushes, rOff1, rOff2]

            // On (2-deck): logs <=110 chars and flushes immediately.
            root.scShadowDebug = true
            scPerfEmit(scPerfLayerLine(layerEv), Object.assign({{act: "perf-layer"}}, layerEv))
            root.scFourDeckOn = true // On (4-deck): relies on 4-deck tick flush
            scPerfEmit(scPerfGridLine(gridEv), Object.assign({{}}, gridEv, {{mode: gridEv.act, act: "perf-grid"}}))
            scPerfEmit("EngineX perf long " + "x".repeat(200), {{act: "perf-long"}})

            // Press age across 60000ms wrap-around.
            const a1 = scPerfPressAge(60120, ((59950 % 60000) || 1) / 60000)
            const a2 = scPerfPressAge(10000, 0)
            const a3 = scPerfPressAge(10000, ((1000 % 60000) || 1) / 60000)
            console.log(JSON.stringify({{offCount, lines, posted, flushes, ages: [a1, a2, a3]}}))
        """)
        self.assertEqual(out["offCount"], [0, 0, 0, "", ""])
        self.assertEqual(out["flushes"], 1)
        self.assertEqual(len(out["lines"]), 3)
        self.assertEqual(out["lines"][0], "EngineX perf layer side=L 0->1 ms=9999 set=8888 src=btn d4=1 copy=2 pads=1 prx=0")
        self.assertEqual(out["lines"][1], "EngineX perf grid d=1 act=shift max=9999 o33=999 fps=120 bg=1 d4=1 copy=2 j=9999")
        self.assertEqual(out["posted"][1]["act"], "perf-grid")
        self.assertEqual(out["posted"][1]["mode"], "shift")
        self.assertTrue(all(len(l) <= 110 for l in out["lines"]))
        self.assertEqual(len(out["posted"]), 3)
        self.assertEqual(out["ages"], [170, -1, -1])

    def test_inc_dec_layer_press_only_stamps_when_perf_debug_enabled(self):
        qml = patched("airAssignments/InputAssignment/IncDecValueOutput.qml")
        self.assertIn("import Planck 1.0\n", qml)
        self.assertIn("EngineXLayerPress", qml)  # the stamp patch matched the stock lines
        fn = re.search(r"    function changeValue\(channel, value\) \{.*?\n    \}\n", qml, re.S).group(0)
        out = node(f"""
            const props = {{
                "/GUI/Scripted/EngineXPerfDebug": {{translator: {{state: false}}}},
                "/GUI/Scripted/EngineXLayerPress": {{translator: {{value: 0}}}},
            }}
            const Planck = {{getProperty: p => props[p] || null}}
            const targetObj = {{incCount: 0, incValue() {{ this.incCount++ }}, decValue() {{}}}}
            let target = {{path: "/GUI/Decks/DeckLeft/Layer", get: () => targetObj}}
            const increaseValue = true, changeAmount = 1, maximum = 1, minimum = 0, roundRobin = true
            {fn}
            changeValue(0, 127)
            const vOff = props["/GUI/Scripted/EngineXLayerPress"].translator.value
            props["/GUI/Scripted/EngineXPerfDebug"].translator.state = true
            target = {{path: "/Engine/Mixer/Fx/Bank1/Button1", get: () => targetObj}}
            changeValue(0, 127)
            const vNonLayer = props["/GUI/Scripted/EngineXLayerPress"].translator.value
            target = {{path: "/GUI/Decks/DeckLeft/Layer", get: () => targetObj}}
            changeValue(0, 127)
            const vOn = props["/GUI/Scripted/EngineXLayerPress"].translator.value
            console.log(JSON.stringify({{vOff, vNonLayer, vOn, incCount: targetObj.incCount}}))
        """)
        self.assertEqual(out["vOff"], 0)
        self.assertEqual(out["vNonLayer"], 0)
        self.assertGreater(out["vOn"], 0)
        self.assertLessEqual(out["vOn"], 1)
        self.assertEqual(out["incCount"], 3)

    def test_settings_and_ui_poll_toggle_debug_telemetry(self):
        self.assertIn("if (v.debugTelemetry !== undefined) scShadowDebug = !!v.debugTelemetry", bp.SERVICES_MAIN)
        self.assertIn('else if (key === "debug_telemetry") root.scShadowDebug = val === "1" || val === "true"', bp.SERVICES_MAIN)


if __name__ == "__main__":
    unittest.main()
