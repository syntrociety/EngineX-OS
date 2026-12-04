#!/usr/bin/env python3
"""Layout -> ENGINEX VIEW PRESET: the note lines under Beat Jump Pad Bank and Dual-Column Browser (small-1130).

Beat Jump Pad Bank changes nothing visible until a DJ presses Shift + LOOP on one of the four players (SC5000,
SC5000M, SC6000, SC6000M: JP07, JP08, JP13, JP14), or looks at the Mixstream's on-screen pads. So a grey note line
under the switch, in the style of the page's other notes, says what it does on each kind of board. Dual-Column
Browser gets one for what its column shows. Each note has a row in i18n.tsv, and the built Layout page carries
the translated line in every language. Fails on origin/agent/5306-r2-int, which has none of these lines.
"""

from __future__ import annotations

import importlib.util
import json
import re
import subprocess
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(REPO / "tools/az01-packer"))
import legacy_names as legacy

LAB = Path(legacy.LAB)
SPEC = importlib.util.spec_from_file_location("ui_mod_build_packs_layout_notes", REPO / "tools/ui-mod/build_packs.py")
bp = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(bp)

PLAYERS = "Shift + LOOP: Pad 1 jumps back, Pad 2 jumps forward"
MIXSTREAM = "On-screen pads: Jump −, Jump +, ½ and ×2"
DUAL = "Track lists show Genre for every sort, or Year, Date Added or Comment when sorted by it"


def note(qml: str, text: str) -> str:
    """The @HEADLINE@ block whose text is `text`."""
    m = re.search(r'\t\t@HEADLINE@ \{\n(?:\t\t\t[^\n]*\n)*?\t\t\ttext: "' + re.escape(text) + r'"\n\t\t\},', qml)
    return m.group(0) if m else ""


def i18n_rows() -> dict:
    rows = {}
    for line in (REPO / "tools/ui-mod/i18n.tsv").read_text(encoding="utf-8").splitlines():
        cells = line.split("\t")
        rows[cells[0]] = cells
    return rows


class LayoutNotesTest(unittest.TestCase):
    def test_beat_jump_note_follows_the_switch_on_each_board(self):
        view = bp.VIEW_ENTRIES
        switch = view.index('text: "Beat Jump Pad Bank"')
        players, mixstream = note(view, PLAYERS), note(view, MIXSTREAM)
        self.assertTrue(players and mixstream, "the Beat Jump notes are missing")
        # Directly under the switch, before the next row of the page.
        nxt = view.index('text: "Pitch Bend → Beat Jump"')
        self.assertLess(switch, view.index(players), "note above its switch")
        self.assertLess(view.index(players), view.index(mixstream))
        self.assertLess(view.index(mixstream), nxt, "note below the next row")
        # Shift + LOOP is every non-Mixstream board's mode; the Mixstream line is its own.
        self.assertIn("visible: !root.scIsMixstream\n", players)
        self.assertIn("visible: root.scIsMixstream\n", mixstream)
        self.assertIn('["JP07", "JP08", "JP13", "JP14"].indexOf(scBoard)', bp.SERVICES_MAIN)
        for block in (players, mixstream):
            for line in ('leftPadding: 24; rightPadding: 24', "wrapMode: Text.WordWrap", "Layout.preferredHeight: implicitHeight", 'color: "#9a9a9a"'):
                self.assertIn(line, block)

    def test_dual_column_note_follows_its_switch(self):
        view = bp.VIEW_ENTRIES
        block = note(view, DUAL)
        self.assertTrue(block, "the Dual-Column note is missing")
        self.assertLess(view.index('text: "Dual-Column Browser"'), view.index(block))
        self.assertLess(view.index(block), view.index('text: "Beat Jump Pad Bank"'))
        self.assertNotIn("BPM", DUAL)  # stock shows BPM and Key in every row already

    def test_each_note_is_translated(self):
        rows = i18n_rows()
        for text in (PLAYERS, MIXSTREAM, DUAL):
            with self.subTest(text=text):
                self.assertIn(text, rows)
                cells = rows[text]
                self.assertEqual(len(cells), len(bp.LANGUAGES), cells)  # English, then one column per other pack
                self.assertTrue(all(c.strip() for c in cells), cells)
                self.assertNotEqual(cells[1], text)
                self.assertNotEqual(cells[2], text)

    def test_built_layout_page_has_each_line_in_each_language(self):
        rows = i18n_rows()
        for version, skin in (("5.4.0", "Embedded"),):
            qrc = LAB / version / "qrc"
            with self.subTest(version=version):
                if not qrc.is_dir():
                    self.skipTest(f"{qrc} not found (run on the build host)")
                with tempfile.TemporaryDirectory(prefix="layout-notes-test-") as tmp:
                    out = Path(tmp) / "packs"
                    r = subprocess.run(["python3", str(REPO / "tools/ui-mod/build_packs.py"), "--qrc", str(qrc), "--out", str(out)],
                                       capture_output=True, text=True)
                    self.assertEqual(r.returncode, 0, r.stderr)
                    with tarfile.open(out.with_suffix(".tar.gz")) as archive:
                        for i, lang in enumerate(bp.LANGUAGES):
                            page = archive.extractfile(f"packs/{lang}/Skins/{skin}/Views/ControlCenter/Tabs/LayoutManagerTab.qml").read().decode()
                            for text in (PLAYERS, MIXSTREAM, DUAL):
                                want = text if lang == "en" else rows[text][i]
                                # Live translation wraps it (Math.scI18n.t): the literal is there either way.
                                self.assertIn(json.dumps(want, ensure_ascii=False), page, (version, lang, text))


if __name__ == "__main__":
    unittest.main()
