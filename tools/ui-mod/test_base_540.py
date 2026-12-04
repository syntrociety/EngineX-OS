#!/usr/bin/env python3
"""EngineX OS 5.4.0.1 builds its UI packs from the official 5.4.0 base only.

The 5.0.4 skin (Skins/EmbeddedCommon, MainWindow, UIKit.1) and the 5.3.0-only branches (v53()/v54(),
OneLibraryMessageBox, the StreamingDialog "= true" fix) are gone from build_packs.py, and so is #172
Hi-Fi Output: 5.4.0 resamples natively, the hook no longer has the feature, and the Playback page,
EmbeddedMain.qml's settings plumbing and i18n.tsv no longer carry it. An older qrc is refused with a
message instead of building a pack whose patches were written for another base.

Fails on the 5.4.0.1 baseline before the cleanup: it still had v53()/v54()/window(), the 504 constants,
HIFI_OUTPUT_ENTRY / scHifiOutput, the Hi-Fi Output i18n row, and it built a pack from the 5.3.0 qrc.
The qrc labs are on the build host (ENGINEX_LAB).
"""

from __future__ import annotations

import importlib.util
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
BUILD_PACKS = REPO / "tools/ui-mod/build_packs.py"
sys.path.insert(0, str(REPO / "tools/az01-packer"))
import legacy_names as legacy

LAB = Path(legacy.LAB)
SPEC = importlib.util.spec_from_file_location("ui_mod_build_packs_base540", BUILD_PACKS)
bp = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(bp)
SOURCE = BUILD_PACKS.read_text(encoding="utf-8")


class Base540OnlyTest(unittest.TestCase):
    def test_no_version_switches_or_504_names(self):
        for name in ("v53", "v54", "window", "V54", "TIDAL_OPEN_504", "LOGIN_LAYER_504", "ART_PLACEHOLDER_504",
                     "HIFI_OUTPUT_ENTRY", "art_source"):
            with self.subTest(name=name):
                self.assertFalse(hasattr(bp, name), name)
        for text in ("v53()", "v54()", "window()", "Skins/EmbeddedCommon", "UIKit.1", "MainWindow",
                     "OneLibraryMessageBox", "is_v53"):
            with self.subTest(text=text):
                self.assertNotIn(text, SOURCE)
        self.assertEqual(bp.ROOT, "Skins/Embedded/")
        self.assertEqual(bp.TRANSLATED, ("Skins/Embedded/", "Skins/JP22SideScreen/", "Skins/UIKit/"))

    def test_hifi_output_is_gone(self):
        for text in ("scHifiOutput", "hifiOutput", "hifi_output", "hifi-output", "Hi-Fi"):
            with self.subTest(text=text):
                self.assertNotIn(text, SOURCE)
        self.assertNotIn("Hi-Fi", bp.PLAYBACK_ENTRIES)
        rows = [line.split("\t")[0] for line in (REPO / "tools/ui-mod/i18n.tsv").read_text(encoding="utf-8").splitlines()]
        self.assertNotIn("Hi-Fi Output", rows)
        main = dict(bp.edits(False))[bp.ROOT + "EmbeddedMain.qml"]
        self.assertFalse(any("Hifi" in new for _, new in main))
        # Its neighbours on the Playback page stay.
        for row in ("Master Soft Clipper", "Auto-Gain", "Layer A Output", "Layer B Output"):
            self.assertIn(f'text: "{row}"', bp.PLAYBACK_ENTRIES)

    def test_kept_54_behaviour(self):
        # Fader Echo state still follows the native Transition FX; Pad.qml keeps its hidden-pad gating.
        self.assertIn("scUpfaderEcho", SOURCE)
        pad = dict(bp.edits(False))["Skins/EngineOS/UI/Controls/Pad.qml"]
        self.assertTrue(any("shouldFlash" in new for _, new in pad))
        self.assertTrue(any("Behavior on color" in old or "Behavior on color" in new for old, new in pad))
        self.assertTrue(bp.legacy_qml_fixes())

    def build(self, version: str):
        qrc = LAB / version / "qrc"
        if not qrc.is_dir():
            self.skipTest(f"{qrc} not found (run on the build host)")
        tmp = tempfile.TemporaryDirectory(prefix="base540-test-")
        self.addCleanup(tmp.cleanup)
        out = Path(tmp.name) / "packs"
        r = subprocess.run([sys.executable, str(BUILD_PACKS), "--qrc", str(qrc), "--out", str(out)],
                           capture_output=True, text=True)
        return r, out

    def test_older_bases_are_refused(self):
        for version, why in (("5.3.0", "LeadIndicator.qml"), ("5.0.4", "EmbeddedMain.qml")):
            with self.subTest(version=version):
                r, out = self.build(version)
                self.assertNotEqual(r.returncode, 0, r.stdout)
                self.assertIn(why, r.stderr)
                self.assertIn("5.4.0", r.stderr)
                self.assertFalse(out.exists())

    def test_54_pack_builds_without_hifi(self):
        r, out = self.build("5.4.0")
        self.assertEqual(r.returncode, 0, r.stderr)
        for lang in bp.LANGUAGES:
            with self.subTest(lang=lang):
                self.assertTrue(re.search(rf"^{re.escape(lang)} \d+ files$", r.stdout, re.M), r.stdout)
                main = (out / lang / bp.ROOT / "EmbeddedMain.qml").read_text(encoding="utf-8")
                self.assertNotIn("Hifi", main)
                self.assertIn("scUpfaderEcho", main)
                self.assertFalse((out / lang / "Skins/EmbeddedCommon").exists())


if __name__ == "__main__":
    unittest.main()
