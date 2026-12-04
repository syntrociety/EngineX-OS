#!/usr/bin/env python3
"""A failed Eject always shows Engine's own "Failed to eject" prompt, also when two Ejects overlap.

Right deck, 2026-11-30: KDATA's Eject and the HFS+ stick's overlapped. Engine has one prompt for
every Eject: posted when EjectionInProgress turns true, dropped when it turns false. KDATA's end
dropped it while the HFS+ stick's Eject still ran, so that Eject's failure (EjectionFailed) had no
prompt to appear in, and the DJ saw nothing. Fails on 5bb6d3de, where the pack leaves the stock file
as it is. STOCK is the 5.4.0 qrc's own text; ENGINEX_QRC=<qrc root> checks it against a real qrc.
"""

from __future__ import annotations

import importlib.util
import json
import os
import re
import shutil
import subprocess
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
SPEC = importlib.util.spec_from_file_location("ui_mod_build_packs_eject", ROOT / "tools/ui-mod/build_packs.py")
bp = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(bp)

REL = "Skins/Embedded/Views/DriveSelect/EjectDialog.qml"
STOCK = """    visible: !PlanckGUI.views.outOfBoxUpdateScreenShowing
    onIsEjectionInProgressChanged: {
        if (PlanckGUI.views.outOfBoxUpdateScreenShowing) {
            return
        }
        if (isEjectionInProgress) {
            let messageObject = {
                id: "EjectDialog",
                type: Prompt.Warning,
                options: Prompt.NoButton,
            }
            let prompt = PlanckGUI.views.prompts.post(messageObject)
            prompt.title = Qt.binding(() =>
                ejectionFailed ? "Failed to eject" : ejectionBlocker === 0 ? `Ejecting ${nameOfDeviceBeingEjected}` : ""
            )
            prompt.message = Qt.binding(() => {
                let end =
                    ejectionConsequences.length === 1
                        ? ` ${ejectionConsequences[0][0].toLowerCase() + ejectionConsequences[0].substring(1)}.`
                        : ":"
                let consequences = (() => {
                    if (ejectionConsequences.length <= 1) {
                        return ""
                    }
                    let result = ""
                    ejectionConsequences.forEach(function (consequence) {
                        result += "<li>" + consequence + "</li>"
                    })
                    return "<ul>" + result + "</ul>"
                })()
                return ejectionFailed
                    ? `${nameOfDeviceBeingEjected} could not be ejected.`
                    : ejectionBlocker === 0
                      ? consequences
                      : `${nameOfDeviceBeingEjected}<br/> is currently in use. Ejecting it will${end}${consequences === "" ? "" : "<br>"}${consequences}`
            })
            prompt.busy = Qt.binding(() => (ejectionBlocker !== 0 && isForcingEjection) || ejectionBlocker === 0)
            Qt.callLater(() => {
                prompt.options = Qt.binding(() => {
                    let options = (() => {
                        if (ejectionFailed) {
                            return [{ text: "Ok", role: Prompt.AcceptRole }]
                        } else if (ejectionBlocker !== 0 && !isForcingEjection && !ejectionFailed) {
                            return [
                                { text: "Cancel", role: Prompt.RejectRole },
                                { text: "Eject anyway", role: Prompt.AcceptRole },
                            ]
                        } else if (!ejectionFailed) {
                            return []
                        }
                    })()
                    return prompt.convertOptions(options)
                })
            })

            prompt.finished.connect(role => {
                if (ejectionFailed) {
                    if (role === Prompt.AcceptRole) {
                        pCancelEjection.translator.state = true
                    }
                } else {
                    switch (role) {
                        case Prompt.AcceptRole:
                            pForceEjection.translator.state = true
                            break
                        case Prompt.RejectRole:
                            pCancelEjection.translator.state = true
                            break
                    }
                }
            })
            Planck.raise()
        } else if (!isEjectionInProgress) {
            PlanckGUI.views.prompts.drop("EjectDialog")
        }
    }
}
"""

_EDITS = {}


def patched() -> str:
    if not _EDITS:
        bp.ROOT = "Skins/Embedded/"
        _EDITS.update(bp.edits(False))
    text = STOCK
    for old, new in _EDITS.get(REL, []):
        text = bp.patch(text, old, new, REL)
    return text


def functions(text: str) -> str:
    out = []
    for name in ("scEjectFailedChanged", "scEjectProgressChanged", "scPostEjectPrompt"):
        m = re.search(r"\n    function " + name + r"\(\) \{\n.*?\n    \}\n", text, re.S)
        assert m, f"EjectDialog.{name}"
        out.append(m.group(0))
    return "".join(out)


HARNESS = """
let isEjectionInProgress = false, ejectionFailed = false, ejectionBlocker = 0, isForcingEjection = false
let nameOfDeviceBeingEjected = "", ejectionConsequences = [], scEjectPromptUp = false
const posted = [], dropped = []
const Prompt = {Warning: 2, NoButton: 0, AcceptRole: 1, RejectRole: 2}
const Qt = {binding: f => f, callLater: f => f()}
const Planck = {raise() {}}
const pCancelEjection = {translator: {state: false}}, pForceEjection = {translator: {state: false}}
const PlanckGUI = {views: {outOfBoxUpdateScreenShowing: false, prompts: {
    post(m) {
        const p = {id: m.id, done: [], finished: {connect(f) { p.done.push(f) }}, convertOptions: o => o}
        posted.push(p)
        return p
    },
    drop(id) { dropped.push(id) },
}}}
function shown(p) { return {title: p.title(), message: p.message(), options: p.options()} }
function press(p, role) { p.done.forEach(f => f(role)) }
"""


def node(script: str):
    r = subprocess.run(["node", "-e", HARNESS + functions(patched()) + script], capture_output=True, text=True, timeout=30)
    if r.returncode:
        raise AssertionError(r.stderr)
    return json.loads(r.stdout)


@unittest.skipUnless(shutil.which("node"), "node runs the patched QML JavaScript")
class EjectDialogTest(unittest.TestCase):
    def test_the_second_of_two_overlapping_ejects_shows_its_failure(self):
        got = node("""
            isEjectionInProgress = true; nameOfDeviceBeingEjected = "KDATA KF3281"; scEjectProgressChanged()
            nameOfDeviceBeingEjected = "enginex-hfs"                  // the second Eject's job starts
            isEjectionInProgress = false; scEjectProgressChanged()    // the first one's end drops the prompt
            ejectionFailed = true; scEjectFailedChanged()             // the second one fails
            const last = posted[posted.length - 1], view = shown(last)
            press(last, Prompt.AcceptRole)
            console.log(JSON.stringify({posts: posted.length, dropped, view, cancel: pCancelEjection.translator.state,
                                        up: scEjectPromptUp}))
        """)
        self.assertEqual(got, {"posts": 2, "dropped": ["EjectDialog"], "view": {
            "title": "Failed to eject", "message": "enginex-hfs could not be ejected.",
            "options": [{"text": "Ok", "role": 1}]}, "cancel": True, "up": False})

    def test_a_single_failure_shows_in_the_stock_prompt_once(self):
        got = node("""
            isEjectionInProgress = true; nameOfDeviceBeingEjected = "enginex-hfs"; scEjectProgressChanged()
            const progress = shown(posted[0])
            ejectionFailed = true; scEjectFailedChanged()
            const view = shown(posted[0])
            press(posted[0], Prompt.AcceptRole)
            ejectionFailed = false; scEjectFailedChanged()
            isEjectionInProgress = false; scEjectProgressChanged()
            console.log(JSON.stringify({posts: posted.length, progress: progress.title, view, cancel: pCancelEjection.translator.state}))
        """)
        self.assertEqual(got, {"posts": 1, "progress": "Ejecting enginex-hfs", "view": {
            "title": "Failed to eject", "message": "enginex-hfs could not be ejected.",
            "options": [{"text": "Ok", "role": 1}]}, "cancel": True})

    def test_a_working_eject_posts_and_drops_as_stock(self):
        got = node("""
            isEjectionInProgress = true; nameOfDeviceBeingEjected = "KDATA KF3281"; scEjectProgressChanged()
            const view = shown(posted[0])
            isEjectionInProgress = false; scEjectProgressChanged()
            console.log(JSON.stringify({posts: posted.length, dropped, view, up: scEjectPromptUp,
                                        cancel: pCancelEjection.translator.state, force: pForceEjection.translator.state}))
        """)
        self.assertEqual(got, {"posts": 1, "dropped": ["EjectDialog"], "view": {
            "title": "Ejecting KDATA KF3281", "message": "", "options": []}, "up": False, "cancel": False, "force": False})

    def test_a_stick_in_use_keeps_the_stock_choice(self):
        got = node("""
            ejectionBlocker = 1; ejectionConsequences = ["Unload tracks"]
            isEjectionInProgress = true; nameOfDeviceBeingEjected = "enginex-hfs"; scEjectProgressChanged()
            const view = shown(posted[0])
            press(posted[0], Prompt.AcceptRole)
            console.log(JSON.stringify({posts: posted.length, view, force: pForceEjection.translator.state}))
        """)
        self.assertEqual(got, {"posts": 1, "view": {
            "title": "", "message": "enginex-hfs<br/> is currently in use. Ejecting it will unload tracks.",
            "options": [{"text": "Cancel", "role": 2}, {"text": "Eject anyway", "role": 1}]}, "force": True})

    def test_a_failure_that_ends_without_ok_leaves_no_prompt(self):
        got = node("""
            ejectionFailed = true; scEjectFailedChanged()
            ejectionFailed = false; scEjectFailedChanged()
            console.log(JSON.stringify({posts: posted.length, dropped, up: scEjectPromptUp}))
        """)
        self.assertEqual(got, {"posts": 1, "dropped": ["EjectDialog"], "up": False})

    def test_nothing_is_posted_over_the_out_of_box_update(self):
        got = node("""
            PlanckGUI.views.outOfBoxUpdateScreenShowing = true
            ejectionFailed = true; scEjectFailedChanged()
            isEjectionInProgress = true; scEjectProgressChanged()
            console.log(JSON.stringify({posts: posted.length}))
        """)
        self.assertEqual(got, {"posts": 0})


class EjectDialogPatchTest(unittest.TestCase):
    def test_the_patch_keeps_every_other_stock_line(self):
        text = patched()
        anchors = "".join(old for old, _ in _EDITS[REL])
        kept = [line for line in STOCK.splitlines() if line.strip() and line not in anchors.splitlines()]
        for line in kept:
            self.assertIn(line + "\n", text)
        # STOCK starts inside the root Item, so it closes one brace more than it opens.
        for a, b in ("{}", "()"):
            self.assertEqual(text.count(a) - text.count(b), STOCK.count(a) - STOCK.count(b))

    @unittest.skipUnless(os.environ.get("ENGINEX_QRC"), "ENGINEX_QRC=<5.4.0 qrc root> checks the stock lines")
    def test_stock_lines_are_the_qrcs_own(self):
        real = (Path(os.environ["ENGINEX_QRC"]) / REL).read_text()
        self.assertIn(STOCK, real)
        patched()
        for old, _ in _EDITS[REL]:
            self.assertEqual(real.count(old), 1)


if __name__ == "__main__":
    unittest.main()
