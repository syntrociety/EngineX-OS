#!/usr/bin/env python3
"""Dual-Column Browser (#80): with the switch on, the track list's extra column shows for every sort.

Left SC5000, 2026-11-30: the switch changed nothing on the deck. Stock SortRole.qml shows its column only for a list
sorted by year, dateImported, genre or comment, and the pack only put the row's BPM in front of that text. So for
every other sort nothing showed, and for those four it repeated the BPM that BrowseViewBpm.qml always shows.

This applies the pack's own patches to the stock SortRole.qml of the 5.4.0 qrc and runs the patched
displayData block, visible binding and text binding in node. With the switch on: the sort field for those four
roles (stock), else Genre on a row that has one; no BPM in the text; Prepare, file lists, song-edit drags and
downloading or rendering rows stay stock. With it off the file behaves as stock. Fails on
origin/agent/5306-r2-int. The qrc is on the build host (ENGINEX_LAB, as in test_ui_mod.py).
"""

from __future__ import annotations

import importlib.util
import json
import re
import shutil
import subprocess
import sys
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(REPO / "tools/az01-packer"))
import legacy_names as legacy

LAB = Path(legacy.LAB)
VERSIONS = (("5.4.0", "Skins/Embedded/"),)


def pack_module(version: str):
    spec = importlib.util.spec_from_file_location("ui_mod_build_packs_dual_" + version.replace(".", "_"), REPO / "tools/ui-mod/build_packs.py")
    bp = importlib.util.module_from_spec(spec)
    assert spec.loader is not None
    spec.loader.exec_module(bp)
    return bp


def patched_sort_role(version: str, root: str) -> tuple[str, str]:
    rel = root + "Views/BrowseView/Components/Components/SortRole.qml"
    stock = (LAB / version / "qrc" / rel).read_text(encoding="utf-8")
    bp = pack_module(version)
    bp.ROOT = root
    text = stock
    for old, new in bp.edits(False).get(rel, []):
        text = bp.patch(text, old, new, rel)
    return stock, text


def block_after(text: str, head: str) -> str:
    """The balanced { } block that follows `head`."""
    start = text.index("{", text.index(head))
    depth = 0
    for i in range(start, len(text)):
        depth += {"{": 1, "}": -1}.get(text[i], 0)
        if depth == 0:
            return text[start:i + 1]
    raise AssertionError(head)


def bindings(text: str) -> dict:
    visible = re.search(r"\n\s*visible:(.*?)\n\s*\n", text, re.S)
    shown = re.search(r"\n\s*text: (.*)\n", text)
    roles = re.search(r"readonly property var rolesToShow: (\[.*?\])", text, re.S)
    assert visible and shown and roles, "SortRole.qml layout changed"
    return {"display": block_after(text, "readonly property string displayData:"), "visible": visible.group(1),
            "text": shown.group(1), "roles": roles.group(1)}


# Each case: the switch, the list's sort role, the row, and what the column must do.
CASES = [
    # off: stock
    dict(name="off, title sort", on=False, role="title", visible=False, display=""),
    dict(name="off, genre sort", on=False, role="genre", visible=True, display="House"),
    dict(name="off, year sort", on=False, role="year", visible=True, display="1999"),
    # on: every sort
    dict(name="on, title sort: Genre", on=True, role="title", visible=True, display="House"),
    dict(name="on, bpm sort: Genre", on=True, role="bpm", visible=True, display="House"),
    dict(name="on, key sort: Genre", on=True, role="key", visible=True, display="House"),
    dict(name="on, genre sort", on=True, role="genre", visible=True, display="House"),
    dict(name="on, year sort: the year", on=True, role="year", visible=True, display="1999"),
    dict(name="on, date sort: the date", on=True, role="dateImported", visible=True, display="2026-11-30"),
    dict(name="on, comment sort, empty comment (stock)", on=True, role="comment", row={"comment": ""}, visible=True, display=""),
    dict(name="on, title sort, no genre: Rating keeps its place", on=True, role="title", row={"genre": ""}, visible=False, display=""),
    dict(name="on, streamed row without genre", on=True, role="title", row={"genre": None}, visible=False, display=""),
    dict(name="on, Prepare", on=True, role="title", prepare=True, visible=False, display="House"),
    dict(name="on, downloading", on=True, role="title", row={"isDownloading": True}, visible=False, display="House"),
    dict(name="on, download queued", on=True, role="title", row={"isPreparingDownload": True}, visible=False, display="House"),
    dict(name="on, rendering Stems", on=True, role="title", row={"isRenderingStems": True}, visible=False, display="House"),
    dict(name="on, song edit drag", on=True, role="title", drag=True, visible=False, display="House"),
    dict(name="on, file list", on=True, role="title", files=True, visible=False, display=""),
    dict(name="on, outside Browse", on=True, role="title", browse=False, visible=False, display="House"),
]

HARNESS = r"""
const b = JSON.parse(process.argv[1]), cases = JSON.parse(process.argv[2]), out = []
for (const c of cases) {
    const modelData = Object.assign({genre: "House", year: "1999", dateImported: "2026-11-30", comment: "warm-up", bpm: "128.00", key: "8A"}, c.row || {})
    const row = {modelData, isDownloading: false, isPreparingDownload: false, isRenderingStems: false}
    for (const k of ["isDownloading", "isPreparingDownload", "isRenderingStems"]) if (c.row && k in c.row) row[k] = c.row[k]
    const env = {
        row, role: c.role, root: {scDualColumn: c.on}, trackList: {sortRole: c.role, isFileSystemList: !!c.files},
        inBrowseView: c.browse !== false, CollectionNamePreparelist: 7, currentCollection: c.prepare ? 7 : 1,
        songEditCheck: {checked: !!c.drag}, dragHandle: {isDragged: !!c.drag},
    }
    let r
    with (env) {
        env.rolesToShow = eval(b.roles)
        const displayData = eval(b.display)
        const visible = !!eval(b.visible)
        const parent = {displayData}
        const text = eval(b.text)
        r = {name: c.name, visible, display: displayData, text}
    }
    out.push(r)
}
console.log(JSON.stringify(out))
"""


def run(b: dict) -> list:
    r = subprocess.run(["node", "-e", HARNESS, json.dumps(b), json.dumps(CASES)], capture_output=True, text=True, timeout=30)
    if r.returncode:
        raise AssertionError(r.stderr)
    return json.loads(r.stdout)


@unittest.skipUnless(shutil.which("node"), "node runs the patched QML JavaScript")
class DualColumnTest(unittest.TestCase):
    def versions(self):
        for version, root in VERSIONS:
            if not (LAB / version / "qrc" / root).is_dir():
                self.skipTest(f"{LAB / version / 'qrc'} not found (run on the build host)")
            yield version, root

    def test_the_column_shows_for_every_sort_without_the_bpm(self):
        for version, root in self.versions():
            with self.subTest(version=version):
                _, text = patched_sort_role(version, root)
                got = {r["name"]: r for r in run(bindings(text))}
                for c in CASES:
                    r = got[c["name"]]
                    self.assertEqual(r["visible"], c["visible"], (version, r))
                    self.assertEqual(r["display"], c["display"], (version, r))
                    # The text is the column's own field: never the BPM, which stock shows in its own column.
                    self.assertEqual(r["text"], r["display"], (version, r))
                    self.assertNotIn("128", str(r["text"]), (version, r))

    def test_off_is_stock(self):
        for version, root in self.versions():
            with self.subTest(version=version):
                stock, text = patched_sort_role(version, root)
                want = {r["name"]: r for r in run(bindings(stock))}
                for r in run(bindings(text)):
                    if r["name"].startswith("off,"):
                        self.assertEqual(r, want[r["name"]], version)
                # The text binding and the hiding rules are stock's own lines.
                self.assertEqual(bindings(text)["text"], bindings(stock)["text"], version)
                for rule in ("CollectionNamePreparelist", "row.isDownloading", "row.isPreparingDownload", "row.isRenderingStems", "dragHandle.isDragged"):
                    self.assertIn(rule, bindings(text)["visible"], (version, rule))


if __name__ == "__main__":
    unittest.main()
