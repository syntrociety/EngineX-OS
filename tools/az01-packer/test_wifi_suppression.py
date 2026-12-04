import sys
from pathlib import Path
sys.path.insert(0, str(Path(__file__).resolve().parents[2] / 'tools/az01-packer'))
import legacy_names as legacy
import subprocess
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parent.parent
BUILD_PACKS = REPO / "tools" / "ui-mod" / "build_packs.py"
LAB = Path(legacy.LAB)


class WifiSuppressionTest(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix="wifi-test-"))

    def tearDown(self):
        subprocess.run(["rm", "-rf", str(self.tmp)], check=True)

    def test_wifi_and_streaming_suppression_540(self):
        qrc = LAB / "5.4.0" / "qrc"
        if not qrc.is_dir():
            self.skipTest(f"{qrc} not found")

        out = self.tmp / "packs_540"
        res = subprocess.run(
            ["python3", str(BUILD_PACKS), "--qrc", str(qrc), "--out", str(out)],
            capture_output=True,
            text=True,
        )
        self.assertEqual(res.returncode, 0, f"build_packs failed: {res.stderr}")

        # Check WifiLoginFailed.qml
        wifi_qml = out / "en" / "Skins" / "Embedded" / "Views" / "WifiSelect" / "WifiLoginFailed.qml"
        self.assertTrue(wifi_qml.is_file(), f"{wifi_qml} missing")
        content = wifi_qml.read_text(encoding="utf-8")
        self.assertIn("wifiVisible", content)
        self.assertIn("isPlaying", content)
        self.assertIn("if (!wifiVisible || isPlaying || reason === \"lost-connection\") return", content)

        # Check StreamingDialog.qml
        streaming_qml = out / "en" / "Skins" / "Embedded" / "Views" / "Streaming" / "StreamingDialog.qml"
        self.assertTrue(streaming_qml.is_file(), f"{streaming_qml} missing")
        s_content = streaming_qml.read_text(encoding="utf-8")
        self.assertIn("function onShowNoNetwork() {\n\t\t\treturn", s_content)
        self.assertIn("function onShowLostConnection() {\n\t\t\treturn", s_content)
        self.assertIn("isLoginVisible", s_content)
        self.assertIn("cancelLogoutSpinner", s_content)

        # Check SortMenu.qml & SortMenuDialog.qml
        sort_qml = out / "en" / "Skins" / "Embedded" / "Views" / "BrowseView" / "Components" / "SortMenu" / "SortMenu.qml"
        self.assertTrue(sort_qml.is_file(), f"{sort_qml} missing")
        sort_content = sort_qml.read_text(encoding="utf-8")
        self.assertIn("isStreamingProviderWithSort ||", sort_content)
        self.assertIn("readonly property bool isStreamingProviderWithSort: Boolean(collectionController && collectionController.isCurrentCollectionStreaming)", sort_content)
        self.assertIn("if (isStreamingProviderWithSort) return showPlayOrderRole ? [\"song\", \"bpm\", \"artist\", \"key\", \"rating\", \"length\", \"playOrder\"] : [\"song\", \"bpm\", \"artist\", \"key\", \"rating\", \"length\"]", sort_content)
        self.assertIn("scPostSortSettings()", sort_content)
        self.assertIn("onSortOrderChanged:", sort_content)
        self.assertIn("dialog.sortRow = sortRow", sort_content)

        sort_dialog_qml = out / "en" / "Skins" / "Embedded" / "Views" / "BrowseView" / "Components" / "SortMenu" / "SortMenuDialog.qml"
        self.assertTrue(sort_dialog_qml.is_file(), f"{sort_dialog_qml} missing")
        dialog_content = sort_dialog_qml.read_text(encoding="utf-8")
        self.assertIn("property var sortRow: null", dialog_content)
        self.assertIn("if (sortRow && sortRow.isStreamingProviderWithSort) {\n                            sortRow.sortRole = cell.role\n                        }", dialog_content)

        # Check UIKit SortMenuDialog.qml & SortOrderButton.qml
        uikit_dialog = out / "en" / "Skins" / "UIKit" / "Elements" / "StatusBar" / "SortMenuDialog.qml"
        self.assertTrue(uikit_dialog.is_file(), f"{uikit_dialog} missing")
        uikit_dialog_content = uikit_dialog.read_text(encoding="utf-8")
        self.assertIn("cc.isCurrentCollectionStreaming", uikit_dialog_content)
        self.assertIn('scReq.open("POST", "http://127.0.0.1:8080/v1/enginex/ui", true)', uikit_dialog_content)
        self.assertNotIn(', false)', uikit_dialog_content.split('scReq.open(', 1)[1].split('\n', 1)[0])
        self.assertTrue(uikit_dialog_content.index("http://127.0.0.1:8080/v1/enginex/ui") < uikit_dialog_content.index("selectField"))  # 5.4.0: selectRole -> selectField

        uikit_order = out / "en" / "Skins" / "UIKit" / "Elements" / "StatusBar" / "SortOrderButton.qml"
        self.assertTrue(uikit_order.is_file(), f"{uikit_order} missing")
        uikit_order_content = uikit_order.read_text(encoding="utf-8")
        self.assertIn("cc.isCurrentCollectionStreaming", uikit_order_content)
        self.assertIn('scReq.open("POST", "http://127.0.0.1:8080/v1/enginex/ui", true)', uikit_order_content)
        self.assertNotIn(', false)', uikit_order_content.split('scReq.open(', 1)[1].split('\n', 1)[0])
        self.assertTrue(uikit_order_content.index("http://127.0.0.1:8080/v1/enginex/ui") < uikit_order_content.index("toggleOrder"))


if __name__ == "__main__":
    unittest.main()
