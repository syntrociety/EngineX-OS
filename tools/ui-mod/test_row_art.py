#!/usr/bin/env python3
"""A list row the gateway has no cover for is asked for once, not at every refresh of its list.

Left deck, 2026-11-30: while the Stems list showed a render's progress, the journal repeated every few
seconds, for the same eight rows, `QML AlbumArt: Error transferring http://127.0.0.1:8080/v1/enginex/art?...
- server replied: Not Found`. Engine makes a list's rows again at every refresh, Qt keeps only the covers
that loaded, and nothing remembered a miss, so every refresh asked for every missing cover again.

This runs the pack's own AlbumArt.qml binding and handlers and the root's helpers in node, on a list of
ten streamed rows (two with a cover) made again every 3 s, and counts the gateway requests per minute.
Fails on origin/agent/5306-r2-int, where every refresh asks for all eight again (160 a minute). STOCK is
the 5.4.0 qrc's own AlbumArt.qml; ENGINEX_QRC=<qrc root> checks it against a real qrc.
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
SPEC = importlib.util.spec_from_file_location("ui_mod_build_packs_row_art", ROOT / "tools/ui-mod/build_packs.py")
bp = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(bp)

REL = "Skins/Embedded/Views/BrowseView/Components/Components/AlbumArt.qml"
STOCK = """import QtQuick 2.0

Image {
    anchors.left: playOrderItem.visible ? playOrderItem.right : parent.left
    width: parent.height
    height: parent.height
    sourceSize.width: parent.height
    sourceSize.height: parent.height
    source: row.modelData.albumArt ? row.modelData.albumArt : ""
    fillMode: Image.PreserveAspectCrop
    smooth: true
    asynchronous: true
    opacity: trackLoadPossible && trackLoadPermitted ? 1 : 0.3
    visible: !pSongEditMode.translator.state && !row.dragging && !(songEditCheck.checked && dragHandle.isDragged)
}
"""

_EDITS: dict = {}


def patched() -> str:
    if not _EDITS:
        bp.ROOT = "Skins/Embedded/"
        _EDITS.update(bp.edits(False))
    text = STOCK
    for old, new in _EDITS.get(REL, []):
        text = bp.patch(text, old, new, REL)
    return text


def handler(text: str, name: str) -> str:
    """The Image's own (four-space) binding or handler `name`, as a JavaScript expression."""
    m = re.search(r"(?m)^    " + re.escape(name) + r": (.*)$", text)
    return m.group(1) if m else ""


def services() -> str:
    """The root's helpers the rows call (those this pack has), as node source run inside `with (root)`."""
    main = bp.SERVICES_MAIN.replace("@ART_PLACEHOLDER@", getattr(bp, "ART_PLACEHOLDER_53", "AlbumArtPlaceholder.png"))
    out = []
    for m in re.finditer(r"(?m)^\tproperty (?:var|int|real|bool|string) (scArt\w+): (.*?)(?: //.*)?$", main):
        out.append(f"root.{m.group(1)} = {m.group(2)}\n")
    for name in ("scPlainTitle", "scRowArt", "scRowArtSeen", "scRowArtCheck"):
        m = re.search(r"(?m)^\tfunction " + name + r"\([^\n]*\) \{", main)
        if not m:
            continue
        line_end = main.index("\n", m.start())
        end = line_end if main[m.start():line_end].rstrip().endswith("}") else main.index("\n\t}", m.end()) + 3
        out.append(main[m.start():end] + "\n" + f"root.{name} = {name}\n")
    return "with (root) {\n" + "".join(out) + "}\n"


HARNESS = """
let now = 1796025600000
Date.now = () => now
const Image = {Null: 0, Ready: 1, Loading: 2, Error: 3}
const GATEWAY = "http://127.0.0.1:8080/v1/enginex/art?"
let gen = 0
const covers = new Set() // the gateway's answers that are a cover
const loaded = new Set() // Qt's pixmap cache: covers that loaded
const count = {art: 0, misses: 0, gen: 0}
const pending = []
class XMLHttpRequest {
    open(method, url) { this.url = url }
    send() { if (this.url !== "http://127.0.0.1:8080/v1/enginex/art/gen") throw new Error(this.url); count.gen++; pending.push(this) }
}
function flush() {
    while (pending.length) {
        const r = pending.shift()
        r.readyState = 4; r.status = 200; r.responseText = JSON.stringify({gen})
        if (r.onreadystatechange) r.onreadystatechange()
    }
}
const root = {scScope: "deezer", scPlainTitle: s => s}
"""

SCRIPT = """
const rows = []
for (let i = 0; i < 10; i++) rows.push({song: "Song " + i, artist: "S\\u00f8ren \\u00d8"})
const urlOf = r => GATEWAY + "song=" + encodeURIComponent(r.song) + "&artist=" + encodeURIComponent(r.artist)
covers.add(urlOf(rows[0])); covers.add(urlOf(rows[1]))
function make(r) {
    const row = {streamingProviderName: "Deezer", modelData: {albumArt: "", song: r.song, artist: r.artist}}
    const src = String(binding(row))
    let status = Image.Ready // the qrc placeholder, or a cover in the pixmap cache
    if (src.indexOf(GATEWAY) === 0 && !loaded.has(src)) {
        count.art++
        if (covers.has(src)) loaded.add(src)
        else { count.misses++; status = Image.Error }
    }
    completed()
    statusChanged(src, status)
    return {src, status}
}
function refresh() { const states = rows.map(make); flush(); return states }
function minute() {
    const before = Object.assign({}, count)
    for (let k = 0; k < 20; k++) { refresh(); now += 3000 }
    return {art: count.art - before.art, misses: count.misses - before.misses, gen: count.gen - before.gen}
}
const out = {}
out.first = minute()
out.second = minute()
// The gateway learns a cover for a row it had none for.
covers.add(urlOf(rows[2])); gen++
const learnt = now, missesThen = count.misses
out.shownAfterMs = -1
for (let k = 0; k < 20 && out.shownAfterMs < 0; k++) {
    const s = refresh()[2]
    if (s.status === Image.Ready && s.src === urlOf(rows[2])) out.shownAfterMs = now - learnt
    now += 3000
}
out.afterLearning = minute()
out.missesSinceLearning = count.misses - missesThen
// Another source is browsed.
root.scScope = "soundcloud"
out.otherSource = minute()
out.otherSourceNext = minute()
// Ten minutes later (a cover server that failed for a while).
now += 600000
out.tenMinutes = minute()
// Covers that exist still show, at every refresh.
out.coversShown = refresh().slice(0, 3).every((s, i) => s.status === Image.Ready && s.src === urlOf(rows[i]))
console.log(JSON.stringify(out))
"""


def run_rows() -> dict:
    text = patched()
    binding = handler(text, "source")
    status = handler(text, "onStatusChanged")
    completed = handler(text, "Component.onCompleted")
    js = HARNESS + services()
    js += f"function binding(row) {{ return {binding} }}\n"
    js += f"function statusChanged(source, status) {{ {status} }}\n"
    js += f"function completed() {{ {completed} }}\n"
    r = subprocess.run(["node", "-e", js + SCRIPT], capture_output=True, text=True, timeout=30)
    if r.returncode:
        raise AssertionError(r.stderr)
    return json.loads(r.stdout)


@unittest.skipUnless(shutil.which("node"), "node runs the patched QML JavaScript")
class RowArtTest(unittest.TestCase):
    def test_stock_file_is_the_qrc_one(self):
        qrc = os.environ.get("ENGINEX_QRC")
        if not qrc:
            self.skipTest("ENGINEX_QRC not set")
        self.assertEqual((Path(qrc) / REL).read_text(encoding="utf-8"), STOCK)
        self.assertTrue((Path(qrc) / getattr(bp, "ART_PLACEHOLDER_53", "AlbumArtPlaceholder.png")).is_file())

    def test_a_row_without_a_cover_is_asked_for_once(self):
        got = run_rows()
        msg = json.dumps(got)
        # The first minute: each of the eight rows once (and the two covers), and a look at the gateway's
        # count about every 20 s of refreshes; the second minute nothing at all.
        self.assertEqual(got["first"]["misses"], 8, msg)
        self.assertEqual(got["first"]["art"], 10, msg)
        self.assertLessEqual(got["first"]["gen"], 4, msg)
        self.assertEqual(got["second"]["art"], 0, msg)
        self.assertEqual(got["second"]["misses"], 0, msg)
        self.assertLessEqual(got["second"]["gen"], 3, msg)
        self.assertTrue(got["coversShown"], msg)

    def test_a_cover_that_arrives_later_shows(self):
        got = run_rows()
        msg = json.dumps(got)
        # Within a look at the gateway's count and a refresh; the seven others are asked for once more.
        self.assertGreaterEqual(got["shownAfterMs"], 0, msg)
        self.assertLessEqual(got["shownAfterMs"], 24000, msg)
        self.assertEqual(got["missesSinceLearning"], 7, msg)
        self.assertEqual(got["afterLearning"]["art"], 0, msg)

    def test_another_source_or_ten_minutes_ask_once_more(self):
        got = run_rows()
        msg = json.dumps(got)
        self.assertEqual(got["otherSource"]["misses"], 7, msg)
        self.assertEqual(got["otherSourceNext"]["misses"], 0, msg)
        self.assertEqual(got["tenMinutes"]["misses"], 7, msg)


if __name__ == "__main__":
    unittest.main()
