#!/usr/bin/env python3
"""Instant Double in the 4-deck layout offers and takes real decks only, as on two stock players.

Fails on b02aac10: there the press reaches Engine, which counts the silent copies (files
stream-sync copied to shadow-v3) and, with a copy as the only deck it can double, loads the copy
paused onto the deck (r2 deck test, reproduced in tools/shadow-twin/check_instant_double.py).
Also fails on dd43231d (round 1), which opened the picker itself instead of pressing Engine's
Instant Double, so a double from the other unit never ran (round 2 deck test).
The copy-by-slot, blocked-copy, four-deck list and two-copies tests fail on 5bb6d3de (id-1130):
there a copy was known by a shadow-v3 file path, but a copy of a track on the unit's own stick is
that very file, so Engine doubled it at once or the list offered it (also the other unit's copy of
the deck itself); the list held only VisibleDeckCount (2) of the unit's four decks; and the list
opened without Engine's press only when exactly one copy was counted.
The 2-deck tests fail on 0f82e13b (id-1130 round 4): there 2 Decks kept stock's own press, which needs the
other unit's drive picked in Source first, the pack logged no Instant Double line in 2 Decks, and with the press
through the pack it waited first for decks 3 and 4 a 2-deck unit never has.
The stock snippets are excerpts of the 5.4.0 qrc's own lines the pack patches.
"""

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

PICKER = "Skins/Embedded/Views/RemoteDeckPicker/"
CSM = "ControlSurfaceModules/ControlSurfaceModules/"
COPY_PATH = "net://b/c54d975471d04323/enginex/shadow-v3/peer-ce86e311329a1d37/track-a.wav"
REAL_PATH = "net://b/c54d975471d04323/music/track-a.wav"

STOCK = {
    CSM + "GlobalAssignmentConfig.qml": """    readonly property bool compactBrowserVisible: waveformIsForeground && waveformsAreVertical

    readonly property bool canLoadOrInstantDouble: trackSelectedInBrowseView || waveformIsForeground
    readonly property bool canLoad: trackSelectedInBrowseView || compactBrowserVisible
""",
    CSM + "Sync.qml": """                switch (module.syncHoldAction) {
                    case Action.InstantDouble:
                        return deckAction.instantDouble
                    case Action.KeySync:
""",
    CSM + "Load.qml": """            doubleAction: deckAction.instantDouble

            property string privateDeckIndex: deckConfig.activeDeckIndex
""",
    CSM + "private/ActionWithGridCueEdit.qml": """import InputAssignment 0.1

    property var hasCueEdit: true

    singleEnabled: true
    holdEnabled: true

    singleTarget: PropertyTarget {
""",
    PICKER + "LocalData.qml": """    property bool isStreamingValid: trackName.startsWith("streaming://")
    property bool isValid: isAnalyzed &&
        deckIndex !== targetDeck &&
        (isOnOwnDrive || trackDevice === sourceDevice || isStreamingValid)
}
""",
    PICKER + "RemoteData.qml": """    property string trackName: trackNameRetriever.result ? trackNameRetriever.result : ""

    property bool isValid: {
        let streamingOK = false
        if (trackName.startsWith("streaming://")) {
            streamingOK = true
        }
        isAnalyzed && (trackDevice === localSourceDevice || streamingOK)
    }
}
""",
    PICKER + "JsonRetriever.qml": """    Timer {
        interval: 250
        triggeredOnStart: true
        running: !pRemoteProperty
        repeat: true
        onTriggered: if (typeof getNecessaryProperty === "function") getNecessaryProperty()
    }
}
""",
    PICKER + "RemoteDeckPickerDeck.qml": """    function triggerSelection() {
        var jsonMessage =
            '{ "uuid": "' + entry.itemData.remoteUuid + '", "deckIndex": ' + entry.itemData.deckIndex + " }"
        pDeckInformation.translator.string = jsonMessage
    }
""",
    PICKER + "RemoteDeckPicker.qml": """                    listView.forceActiveFocus()
                    visualPositioningDelayer.restart()
                }
            }
        }

        Timer {
            id: globalIndexUpdateDelayer
            interval: 100
            repeat: false
            onTriggered: updateGlobalIndexes()
        }

            header: RemoteDeckPickerPlayer {
                width: listView.width
                itemDataComponent: LocalData {
                    targetDeck: selectionDialog.targetDeck
                }
                deckCount: visibleDeckCount
                onChanged: globalIndexUpdateDelayer.restart()
            }
            delegate: RemoteDeckPickerPlayer {
                width: listView.width
                itemDataComponent: RemoteData {
                    remoteUuid: uuid ? uuid : ""
                }
                deckCount: 4 // TODO: Replace with proper Property from remote!
                onChanged: globalIndexUpdateDelayer.restart()
            }
""",
}


_EDITS = {}


def patched(rel: str) -> str:
    if not _EDITS:
        bp.ROOT = "Skins/Embedded/"
        _EDITS.update(bp.edits(False))
    text = STOCK[rel]
    for old, new in _EDITS.get(rel, []):
        if old in text:  # other edits of the file anchor on lines these snippets leave out
            text = bp.patch(text, old, new, rel)
    return text


def node(script: str):
    r = subprocess.run(["node", "-e", script], capture_output=True, text=True, timeout=30)
    if r.returncode:
        raise AssertionError(r.stderr)
    return json.loads(r.stdout)


def picker_function(name: str) -> str:
    m = re.search(r"\n    function " + name + r"\(.*?\) \{\n.*?\n    \}\n", getattr(bp, "ID_PICKER", ""), re.S)
    assert m, f"RemoteDeckPicker.{name}"
    return m.group(0)


@unittest.skipUnless(shutil.which("node"), "node runs the patched QML JavaScript")
class InstantDoubleTest(unittest.TestCase):
    def action(self, is_player: bool, board: str, deck: str = "2", gui: bool = True):
        helper = re.search(r"\n    function scInstantDoubleAction\(deck, stock, how\) \{\n.*?\n    \}\n",
                           patched(CSM + "GlobalAssignmentConfig.qml"), re.S)
        self.assertIsNotNone(helper, "GlobalAssignmentConfig.scInstantDoubleAction")
        return node(f"""
            const writes = []
            const Planck = {{getProperty: p => {json.dumps(gui)} || !p.startsWith("/GUI/Scripted/") ? {{translator: new Proxy({{}},
                {{set(t, k, v) {{ writes.push([p, k, v]); return true }}}})}} : null}}
            const Config = {{device: {{isPlayer: {json.dumps(is_player)}, name: {json.dumps(board)}}}}}
            const scGlobalConfig = {{scInstantDoubleAt: {{}}}}
            {helper.group(0)}
            const stock = () => writes.push(["stock instantDouble"])
            const action = scInstantDoubleAction({{activeDeckIndex: {json.dumps(deck)}}}, stock, 3)
            action()
            action() // within a second: ignored, as stock
            console.log(JSON.stringify({{stock: action === stock, writes: writes}}))
        """)

    def test_four_deck_press_goes_to_the_gui_not_to_engine(self):
        for board in ("JP07", "JP08", "JP13", "JP14"):
            self.assertEqual(self.action(False, board, "4"), {"stock": False, "writes": [
                ["/GUI/Scripted/EngineXInstantDoubleHow", "value", 0.75],
                ["/GUI/Scripted/EngineXInstantDouble4", "state", False],
                ["/GUI/Scripted/EngineXInstantDouble4", "state", True],
            ]}, board)

    def test_four_deck_without_the_gui_side_presses_as_stock(self):
        self.assertEqual(self.action(False, "JP07", gui=False)["writes"], [["stock instantDouble"]] * 2)

    def test_stock_layouts_keep_stocks_own_action(self):
        # Round 5 (maintainer): 2 Decks on the four player boards goes through the pack too (the test below).
        # The consoles and the other all-in-ones, the 64-bit units (PRIME 4 G2 JP24, SYSTEM ONE RMZ2) and any
        # other board keep stock's own press, whatever isPlayer says.
        for is_player, board in ((False, "JC11"), (False, "JC16"), (False, "NH08"), (False, "JP11"), (False, "JP21"),
                                 (False, "JP24"), (True, "JP24"), (False, "RMZ2"), (True, "RMZ2"), (True, "JP99")):
            out = self.action(is_player, board)
            self.assertTrue(out["stock"], board)
            self.assertEqual(out["writes"], [["stock instantDouble"]] * 2, board)  # stock's own 1 s guard is in it

    def test_two_deck_press_goes_to_the_gui_too(self):
        # Round 5: in 2 Decks (isPlayer) the four player boards hand the press to the GUI as 4 Decks does,
        # so a SYNC hold there needs no drive picked in Source either.
        for board in ("JP07", "JP08", "JP13", "JP14"):
            self.assertEqual(self.action(True, board, "2"), {"stock": False, "writes": [
                ["/GUI/Scripted/EngineXInstantDoubleHow", "value", 0.75],
                ["/GUI/Scripted/EngineXInstantDouble2", "state", False],
                ["/GUI/Scripted/EngineXInstantDouble2", "state", True],
            ]}, board)
        self.assertEqual(self.action(True, "JP07", gui=False)["writes"], [["stock instantDouble"]] * 2)  # no GUI side: stock

    def test_sync_hold_load_double_and_browse_double_press_take_the_action(self):
        sync, load = patched(CSM + "Sync.qml"), patched(CSM + "Load.qml")
        hold = re.search(r"case Action.InstantDouble:\n\s*return (.*)\n", sync).group(1)
        double = re.search(r"doubleAction: (.*)\n", load).group(1)
        grid = re.search(r"Component.onCompleted: (.*?)\n    singleTarget", patched(CSM + "private/ActionWithGridCueEdit.qml"), re.S)
        self.assertIsNotNone(grid, "ActionWithGridCueEdit wraps the double press it is handed")
        out = node(f"""
            const deckConfig = {{activeDeckIndex: "2"}}, instantDouble = () => {{}}, deckAction = {{instantDouble: instantDouble}}
            let globalConfig = {{scInstantDoubleAction: (d, s, how) => "deck " + d.activeDeckIndex + " how " + how + (s === instantDouble ? " over stock" : "")}}
            const r = [{hold}, {double}]
            let doubleAction = instantDouble
            {grid.group(1)}
            r.push(doubleAction)
            doubleAction = undefined // Wheel, Slip and Vinyl hand it no double press
            {grid.group(1)}
            r.push(doubleAction === undefined)
            globalConfig = {{}} // a pack without the helper: stock
            r.push({hold} === instantDouble, {double} === instantDouble)
            console.log(JSON.stringify(r))
        """)
        self.assertEqual(out, ["deck 2 how 1 over stock", "deck 2 how 2 over stock", "deck 2 how 3 over stock", True, True, True])

    def test_the_gui_presses_engine_unless_every_deck_engine_counts_is_a_copy(self):
        # Two copies and no real deck: Engine would list them, and a list opened with one remaining copy
        # row was taken; 5bb6d3de pressed Engine there (it only held back for exactly one copy).
        fn = picker_function("scInstantDouble")
        out = node(f"""
            const RemoteDeckPickerContext = {{InstantDouble: 1}}
            function run(decks, selection) {{
                const writes = [], logs = []
                const rec = p => ({{translator: new Proxy({{}}, {{set(t, k, v) {{ writes.push([p, k, v]); return true }}}})}})
                const Planck = {{getProperty: p => p.endsWith("How") ? {{translator: {{value: 0.75}}}} : rec(p)}}
                const pScIdHow = Planck.getProperty("/GUI/Scripted/EngineXInstantDoubleHow"), pShow = rec("show")
                const scSelection = selection, scIdDecks = n => decks, scIdLog = (step, o) => logs.push(Object.assign({{step: step}}, o))
                let scIdResultDeck = 0
                const scIdResult = {{restart() {{ writes.push(["result in 1 s", scIdResultDeck]) }}}}
                const scIdAgain = {{deck: 0, restart() {{ writes.push(["again"]) }}, stop() {{}}}}  // no Link deck is unfilled here
                let scIdSwitch = null  // and no deck on another drive
                {fn}
                scInstantDouble(2)
                return {{writes: writes, to: logs[0].to, how: logs[0].how, candidates: logs[0].candidates, real: logs[0].real}}
            }}
            const copy = {{copy: true, counted: true}}, real = {{copy: false, counted: true}}, other = {{copy: false, counted: false}}
            console.log(JSON.stringify([run([copy, other], {{}}), run([real], {{}}), run([copy, real], {{}}), run([], {{}}), run([copy], null),
                                        run([copy, copy], {{}}), run([real, copy, real], {{}})]))
        """)
        dp = "/Client/Librarian/DevicesController/RemoteDeckPicker"
        engine = [["/Engine/Deck2/InstantDouble/Sync", "state", True], ["/Engine/Deck2/InstantDouble/Sync", "state", False],
                  ["result in 1 s", 2]]
        self.assertEqual(out[0], {"writes": [[dp + "TargetDeck", "unnormalized", 2], [dp + "Context", "unnormalized", 1],
                                             [dp + "SelectionIndex", "unnormalized", 0], ["show", "state", True],
                                             ["result in 1 s", 2]],
                                  "to": "list-without-copies", "how": "browse", "candidates": 1, "real": 0})
        self.assertEqual(out[1], {"writes": engine, "to": "engine", "how": "browse", "candidates": 1, "real": 1})  # Engine doubles at once
        self.assertEqual(out[2], {"writes": engine, "to": "engine", "how": "browse", "candidates": 2, "real": 1})  # Engine lists, the copy hidden
        self.assertEqual(out[3], {"writes": engine, "to": "engine", "how": "browse", "candidates": 0, "real": 0})  # Engine's empty list
        self.assertEqual(out[4]["writes"], engine)  # no list items yet: stock
        self.assertEqual(out[5]["to"], "list-without-copies")  # only copies: never Engine, which would list or take one
        self.assertEqual((out[5]["candidates"], out[5]["real"]), (2, 0))
        self.assertEqual(out[5]["writes"], out[0]["writes"])
        self.assertEqual(out[6], {"writes": engine, "to": "engine", "how": "browse", "candidates": 3, "real": 2})  # Engine's list of the real ones

    def test_engine_counts_decks_by_its_own_rule(self):
        # A copy is the item's slot rule (scCopy), whatever its file: deck 1 here is a copy of a track on this
        # unit's own stick, with that file's path. Engine leaves out the other unit's blocked copies (its own
        # InstantDoubleBlocked rule) and still counts this unit's. 5bb6d3de took the copy from the path.
        fn = picker_function("scIdDecks")
        out = node(f"""
            const L = (deck, o) => Object.assign({{targetDeck: 0, playerNumber: "2", deckIndex: deck, songTitle: "t", isAnalyzed: true,
                isOnOwnDrive: true, trackDevice: "own", sourceDevice: "usb", isStreamingValid: false, isPlaying: false,
                trackNetworkPath: "net://b/v/music/t.mp3", isValid: true}}, o)
            const R = (deck, o) => Object.assign({{playerNumber: "1", deckIndex: deck, songTitle: "t", isAnalyzed: true,
                trackDevice: "net://a/usb", localSourceDevice: "net://a/usb", trackName: "/media/usb/t.mp3", isPlaying: true,
                trackNetworkPath: "net://a/usb/t.mp3", isValid: true}}, o)
            const player = (n, ds) => ({{deckCount: n, getDeck: i => ds[i] ? {{itemData: ds[i]}} : null}})
            const scSelection = {{getPlayers: () => [
                player(4, [L(1, {{trackNetworkPath: "{REAL_PATH}", scCopy: true, isValid: false}}), L(2, {{}}), L(3, {{songTitle: "", isAnalyzed: false}}), L(4, {{}})]),
                player(4, [R(1, {{}}), R(2, {{trackDevice: "net://a/sd"}}), R(3, {{scCopy: true, scBlocked: true, isValid: false}}),
                           R(4, {{trackNetworkPath: "{COPY_PATH}", scCopy: true, isValid: false}})])]}}
            {fn}
            console.log(JSON.stringify(scIdDecks(2).map(x => [x.player + x.layer, x.counted, x.copy, x.shown])))
        """)
        self.assertEqual(out, [["2A", True, True, False], ["2B", False, False, True], ["2D", True, False, True],
                               ["1A", True, False, True], ["1B", False, False, True], ["1C", False, True, False], ["1D", True, True, False]])

    def test_logs_only_with_debug_telemetry(self):
        fn = picker_function("scIdLog")
        out = node(f"""
            const lines = [], posted = []
            console.warn = l => lines.push(l)
            const root = {{scShadowDebug: false, scShadowDbg: o => posted.push(o)}}
            const scRole = "13", scIdDebug = true // 4 Decks: the shadow poll's switch alone counts
            {fn}
            const deck = {{player: "1", layer: "A", local: false, copy: false, counted: true, shown: true, playing: true, title: "Leave The Body"}}
            const long = Object.assign({{}}, deck, {{local: true, copy: true, shown: false, playing: false, unfilled: true, title: "x".repeat(200)}})
            scIdLog("press", {{deck: 2, how: "sync-hold"}}, [deck])
            root.scShadowDebug = true
            const left = Object.assign({{}}, deck, {{counted: false, why: "an,dev", shown: false, unfilled: true}})
            scIdLog("press", {{deck: 2, how: "sync-hold", file: "A B.mp3", sync: ""}}, [deck, long, left])
            console.log(JSON.stringify([lines, posted]))
        """)
        lines, posted = out
        self.assertEqual(lines, [
            'EngineX instant-double press deck=2 how=sync-hold file="A B.mp3" sync=""',
            'EngineX instant-double press-deck link 1A real counted shown playing "Leave The Body"',
            'EngineX instant-double press-deck here 1A copy counted hidden paused unfilled "' + "x" * 28 + '"',
            'EngineX instant-double press-deck link 1A real not-counted(an,dev) hidden playing unfilled "Leave The Body"'])
        self.assertTrue(all(len(l) <= 110 for l in lines))  # Engine breaks longer messages across lines
        self.assertEqual(len(posted), 1)
        self.assertEqual((posted[0]["act"], posted[0]["step"], len(posted[0]["decks"]), posted[0]["deck"]), ("instant-double", "press", 3, 2))

    def test_a_two_deck_units_decks_3_and_4_are_not_waited_for_in_2_decks(self):
        # Round 5: stock's picker gives every Link unit four decks and a 2-deck unit never answers for 3 and 4, so
        # in 2 Decks every press waited 600 ms for them first (twin: "press ... to=refill", link-1C and 1D unfilled).
        # In 2 Decks they are left out once the unit's deck 1 or 2 answered; 4 Decks, and a unit that answered for
        # none (state that never arrived after its restart, round 3), keep them.
        fn = picker_function("scIdDecks")
        out = node(f"""
            const Rd = (deck, o) => Object.assign({{playerNumber: "1", deckIndex: deck, songTitle: "", isAnalyzed: false, trackDevice: "",
                localSourceDevice: "net://b/STICKB", trackName: "", isPlaying: false, scUnfilled: false, isValid: false, scRefill() {{}}}}, o)
            const player = ds => ({{getDeck: i => ds[i] ? {{itemData: ds[i]}} : null}})
            const playing = Rd(1, {{songTitle: "papa", isAnalyzed: true, trackDevice: "net://a/STICKA", trackName: "papa.wav", isPlaying: true}})
            const twoDeck = [playing, Rd(2, {{}}), Rd(3, {{scUnfilled: true}}), Rd(4, {{scUnfilled: true}})]
            const restarted = [1, 2, 3, 4].map(n => Rd(n, {{scUnfilled: true}}))
            const r = []
            let scRole = "", scSelection = null
            {fn}
            for (const [role, ds] of [["", twoDeck], ["13", twoDeck], ["", restarted]]) {{
                scRole = role
                scSelection = {{getPlayers: () => [player(ds)]}}
                r.push(scIdDecks(2).map(x => x.player + x.layer + (x.unfilled ? " unfilled" : "")))
            }}
            console.log(JSON.stringify(r))
        """)
        self.assertEqual(out, [["1A"], ["1A", "1C unfilled", "1D unfilled"], ["1A unfilled", "1B unfilled", "1C unfilled", "1D unfilled"]])

    def test_two_deck_logs_with_the_pickers_own_debug_switch(self):
        # 2 Decks runs no shadow poll, so root.scShadowDebug never turns on there: the picker's own switch
        # decides, and nothing goes to the shadow log nobody posts in 2 Decks.
        fn = picker_function("scIdLog")
        out = node(f"""
            const lines = [], posted = []
            console.warn = l => lines.push(l)
            const root = {{scShadowDebug: true, scShadowDbg: o => posted.push(o)}}
            const scRole = ""
            let scIdDebug = false
            {fn}
            scIdLog("press", {{deck: 2, how: "sync-hold", to: "engine"}})
            scIdDebug = true
            scIdLog("press", {{deck: 2, how: "sync-hold", to: "select-source", from: "none"}})
            console.log(JSON.stringify([lines, posted.length]))
        """)
        self.assertEqual(out, [["EngineX instant-double press deck=2 how=sync-hold to=select-source from=none"], 0])

    def test_two_deck_asks_stream_sync_for_the_debug_switch(self):
        # Until it has an answer (every 3 s from the picker's start) and at each press, in 2 Decks only.
        self.assertIn("    Timer {\n        interval: 3000\n        repeat: true\n        triggeredOnStart: true\n"
                      '        running: selectionDialog.scRole === "" && !selectionDialog.scIdDebugKnown\n'
                      "        onTriggered: selectionDialog.scIdAskDebug()\n    }\n", bp.ID_PICKER)
        for n in (1, 2, 3, 4):
            self.assertIn(f"        onChanged: selectionDialog.scIdPress({n})\n", bp.ID_PICKER)
        ask, press = picker_function("scIdAskDebug"), picker_function("scIdPress")
        out = node(f"""
            const asked = [], decided = []
            let answer = null
            class XMLHttpRequest {{
                open(method, url) {{ asked.push(method + " " + url) }}
                send() {{ this.readyState = 4; this.status = answer[0]; this.responseText = answer[1]; this.onreadystatechange() }}
            }}
            const selectionDialog = {{scIdDebug: false, scIdDebugKnown: false}}, r = []
            {ask}
            for (const a of [[500, ""], [200, "not json"], [200, '{{"role":"","decks":[],"ver":0,"debug":true}}'], [200, '{{"debug":false}}']]) {{
                answer = a
                scIdAskDebug()
                r.push([selectionDialog.scIdDebug, selectionDialog.scIdDebugKnown])
            }}
            let scRole = ""
            const scInstantDouble = n => decided.push([n, asked.length])
            {press}
            scIdPress(2)
            scRole = "24"
            scIdPress(4)
            console.log(JSON.stringify([asked[0], r, decided]))
        """)
        self.assertEqual(out, ["GET http://127.0.0.1:8080/v1/enginex/shadow", [[False, False], [False, False], [True, True], [False, True]],
                               [[2, 5], [4, 5]]])  # 2 Decks asks before it decides; 4 Decks never asks

    def test_no_copy_is_a_row_in_the_instant_double_list(self):
        # A copy is no row whatever its file: this unit's by its slot; the other unit's when that unit blocked
        # it, or when it sits in a slot of ours holding our deck's file (before its block). Key Sync and
        # every other layout keep stock rows. 5bb6d3de knew a copy only by a shadow-v3 path.
        ld, rd = patched(PICKER + "LocalData.qml"), patched(PICKER + "RemoteData.qml")

        def prop(text, name):
            m = re.search(r"property (?:bool|string|QObjProperty) " + name + r": (.*?)(?=\n    (?:readonly |property |function |JsonRetriever)|\n\})", text, re.S)
            self.assertIsNotNone(m, name)
            return m.group(1)

        remote_valid = re.search(r"property bool isValid: \{\n(.*?)\n    \}\n", rd, re.S).group(1).split("\n")
        remote_valid[-1] = "return " + remote_valid[-1].strip()
        scfile = re.search(r"\n    function scFile\(p\) \{\n.*?\n    \}\n", rd, re.S)
        self.assertIsNotNone(scfile, "RemoteData.scFile")
        out = node(f"""
            String.prototype.arg = function (v) {{ return this.replace("%1", v) }}
            const local = (role, deck, scNoCopies) => {{ const scRole = role, deckIndex = deck, isAnalyzed = true, targetDeck = 9,
                isOnOwnDrive = true, trackDevice = "", sourceDevice = "", isStreamingValid = false
                const scCopy = {prop(ld, "scCopy")}
                return {prop(ld, "isValid")} }}
            const remote = (role, deck, scNoCopies, blocked, path, ourLoaded, ourPath) => {{
                const scRole = role, deckIndex = deck, scBlocked = blocked, trackNetworkPath = path, isAnalyzed = true,
                    trackName = "", trackDevice = "d", localSourceDevice = "d"
                const Planck = {{getProperty: p => p.endsWith("/SongLoaded") ? {{translator: {{state: ourLoaded}}}} : {{translator: {{string: ourPath}}}}}}
                {scfile.group(0)}
                const scOurSlot = {prop(rd, "scOurSlot")}
                const pScOurLoaded = {prop(rd, "pScOurLoaded")}, pScOurPath = {prop(rd, "pScOurPath")}
                const scMirror = {prop(rd, "scMirror")}
                const scCopy = {prop(rd, "scCopy")}
                {chr(10).join(remote_valid)} }}
            console.log(JSON.stringify([
                [local("13", 2, true), local("13", 1, true), local("13", 3, true), local("13", 4, true), local("13", 2, false), local("", 2, true)],
                [remote("13", 1, true, false, "net://b/v/xray.wav", true, "net://b/v/xray.wav"),
                 remote("13", 1, true, false, "net://b/v/yank.wav", true, "net://b/v/xray.wav"),
                 remote("13", 2, true, true, "net://b/v/yank.wav", true, "net://b/v/yank.wav"),
                 remote("13", 2, true, false, "net://b/v/yank.wav", true, "net://b/v/yank.wav"),
                 remote("", 2, true, true, "net://b/v/yank.wav", true, ""),
                 remote("13", 1, false, true, "net://b/v/xray.wav", true, "net://b/v/xray.wav"),
                 remote("13", 3, true, false, "net://b/x/enginex/shadow-v3/peer-1/xray.wav", true, "net://a/STICKA/xray.wav"),
                 remote("13", 3, true, false, "net://b/v/xray.wav", false, "net://b/v/xray.wav"),
                 remote("13", 1, true, false, "net://b/v/Caf%C3%A9.wav", true, "net://a/v/Cafe\\u0301.wav")]]))
        """)
        # This unit (role 13): slots 2 and 4 are copies, no rows for Instant Double; Key Sync and no layout: stock.
        self.assertEqual(out[0], [False, True, True, False, True, True])
        # The other unit: its copy of our deck 1 (same file), a real deck in that slot with another track, a blocked
        # deck, its real deck 2, stock without the layout, Key Sync, a shadow-v3 copy of our stick's file, our deck
        # unloaded (its path stays), and a name in another Unicode form.
        self.assertEqual(out[1], [False, True, False, True, True, True, False, True, False])
        rdp = patched(PICKER + "RemoteDeckPicker.qml")
        self.assertEqual(rdp.count('scNoCopies: selectionDialog.scRole !== "" && selectionDialog.context === RemoteDeckPickerContext.InstantDouble\n'), 2)
        self.assertEqual(rdp.count("                    scRole: selectionDialog.scRole\n"), 2)
        self.assertIn('path: "/Engine/Deck%1/Track/InstantDoubleBlocked".arg(deckIndex)', rd)

    def test_the_list_holds_all_four_decks_of_the_unit(self):
        # Engine counts all four decks of the unit. Stock lists VisibleDeckCount, 2 in the 4-deck layout: this
        # unit's own Layer B (Deck 3 or 4) was no row, and a copy there was missing from the pack's count.
        rdp = patched(PICKER + "RemoteDeckPicker.qml")
        self.assertIn('                deckCount: selectionDialog.scRole !== "" ? 4 : visibleDeckCount\n', rdp)
        self.assertIn("                deckCount: 4 // TODO", rdp)  # the other units' four decks, as stock
        role = re.search(r"readonly property string scRole: (.*)\n", getattr(bp, "ID_PICKER", ""))
        self.assertIsNotNone(role, "RemoteDeckPicker.scRole")
        out = node(f"""
            const r = []
            for (const root of [{{scFourDeckRole: "13"}}, {{scFourDeckRole: ""}}, null]) r.push({role.group(1)})
            console.log(JSON.stringify(r))
        """)
        self.assertEqual(out, ["13", "", ""])

    def test_a_held_copy_is_blocked_for_the_other_units_instant_double(self):
        # The other unit's Engine leaves a deck out of its Instant Double while that deck's stock
        # /Engine/Deck<n>/Track/InstantDoubleBlocked is set (read over Link, twin id-1130); Engine clears it at
        # every load, so the copy sets it again each time it is checked as held.
        m = re.search(r"(?m)^\tfunction scShadowHolds\([^\n]*\) \{", bp.SERVICES_MAIN)
        self.assertIsNotNone(m, "scShadowHolds")
        fn = bp.SERVICES_MAIN[m.start():bp.SERVICES_MAIN.index("\n\t}", m.end()) + 3]
        out = node(f"""
            const props = {{}}
            for (const d of [2, 4]) {{
                props["/Engine/Deck" + d + "/Track/TrackLength"] = {{unnormalized: 4410000}}
                props["/Engine/Deck" + d + "/Track/SongLoading"] = {{state: false}}
                props["/Engine/Deck" + d + "/Track/InstantDoubleBlocked"] = {{state: false}}
            }}
            const scShadowEngineMask = (1 << 2) | (1 << 4), scShadowEmptyObject = {{}}
            let why = ""
            const root = {{scTr: p => props[p] || null, scShadowWrong: () => why, scShadowLoad: () => {{}}}}
            {fn}
            const flag = d => props["/Engine/Deck" + d + "/Track/InstantDoubleBlocked"].state
            const r = [], at = {{loadUntil: 0}}
            r.push(scShadowHolds(2, at, {{}}, 10000), flag(2))
            props["/Engine/Deck2/Track/InstantDoubleBlocked"].state = false // Engine cleared it at a load
            r.push(scShadowHolds(2, at, {{}}, 10500), flag(2)) // held: checked again only after a second
            r.push(scShadowHolds(2, at, {{}}, 11100), flag(2))
            why = "empty"
            r.push(scShadowHolds(4, {{loadUntil: 0, retryAt: 1e12}}, {{}}, 12000), flag(4)) // not the source's track yet
            console.log(JSON.stringify(r))
        """)
        self.assertEqual(out, [True, True, True, False, True, True, False, False])

    def test_a_path_that_never_fills_is_registered_again(self):
        # Stock registers each path of the other unit's state once; one registered while that unit was still
        # starting never fills, and its decks then counted for neither the list nor Engine, which reads the same
        # state (id-1130 round 3, decks and twin). The retriever registers it again until it fills: Unregister,
        # then Register, each cleared first (Planck takes a repeated value as no change), with a backoff.
        jr = patched(PICKER + "JsonRetriever.qml")
        fn = re.search(r"\n    function scRefill\(\) \{\n.*?\n    \}\n", jr, re.S)
        self.assertIsNotNone(fn, "JsonRetriever.scRefill")
        timer = re.search(r"    Timer \{\n        interval: (.*?)\n        running: (.*?)\n        repeat: true\n"
                          r"        onTriggered: scRefill\(\)\n        onRunningChanged: if \(!running\) scRefills = 0\n    \}\n", jr)
        self.assertIsNotNone(timer, "the refill Timer")
        out = node(f"""
            String.prototype.arg = function (v) {{ return this.replace("%1", v) }}
            const writes = []
            const prop = name => ({{translator: new Proxy({{}}, {{set(t, k, v) {{ writes.push([name, v]); return true }}}})}})
            const Planck = {{getProperty: p => p === "/RemoteState/{{u}}/Unregister" ? prop("unregister") : null}}
            const remoteUuid = "{{u}}", path = "/Engine/Deck1/Track/SongAnalyzed", pRemoteStateAdapterRegister = prop("register")
            let pRemoteProperty = {{}}, value = "", scRefills = 0
            {fn.group(0)}
            const running = () => {timer.group(2)}, interval = () => {timer.group(1)}
            const r = [running(), interval()]
            scRefill()
            r.push(writes.splice(0), scRefills, interval())
            for (let i = 0; i < 6; i++) scRefill()
            writes.splice(0)
            r.push(interval())
            value = '{{"state":true,"type":1}}'
            r.push(running())
            scRefill()
            r.push(writes.length)
            pRemoteProperty = null
            value = ""
            r.push(running())
            console.log(JSON.stringify(r))
        """)
        path = "/Engine/Deck1/Track/SongAnalyzed"
        self.assertEqual(out, [True, 1000, [["unregister", ""], ["unregister", path], ["register", ""], ["register", path]], 1, 2000,
                               30000, False, 0, False])

    def test_a_link_deck_whose_state_never_arrived_is_asked_for_again(self):
        # On the decks the other unit's real deck 1 was "link 1A real not-counted": its SongAnalyzed and
        # TrackNetworkPath never arrived, so the copy looked like the only candidate and the list opened empty.
        # Such a deck is flagged, its state asked for again, and the press decided once more 600 ms later.
        rd = patched(PICKER + "RemoteData.qml")
        unfilled = re.search(r"readonly property bool scUnfilled: (.*?)\n    function scRefill", rd, re.S)
        self.assertIsNotNone(unfilled, "RemoteData.scUnfilled")
        decks_fn, press_fn = picker_function("scIdDecks"), picker_function("scInstantDouble")
        out = node(f"""
            const R = (o) => Object.assign({{pRemoteProperty: {{}}, value: '{{"state":true}}'}}, o)
            const flag = (an, net, name, blk) => {{ const isAnalyzedRetriever = an, trackNetworkPathRetriever = net,
                trackNameRetriever = name, scBlockedRetriever = blk; return {unfilled.group(1)} }}
            const fills = [flag(R(), R(), R(), R()), flag(R({{value: ""}}), R(), R(), R()), flag(R({{pRemoteProperty: null, value: ""}}), R(), R(), R()),
                           flag(R(), R(), R(), R({{value: ""}}))]
            const refills = []
            const L = (deck, o) => Object.assign({{targetDeck: 0, playerNumber: "2", deckIndex: deck, songTitle: "t", isAnalyzed: true,
                isOnOwnDrive: true, trackDevice: "own", sourceDevice: "usb", isStreamingValid: false, isPlaying: false, scCopy: true, isValid: false}}, o)
            const Rd = (deck, o) => Object.assign({{playerNumber: "1", deckIndex: deck, songTitle: "t", isAnalyzed: false, trackDevice: "",
                localSourceDevice: "net://a/SD (SD)", trackName: "/media/x/t.m4a", isPlaying: true, scUnfilled: true, isValid: false,
                scRefill() {{ refills.push(deck) }}}}, o)
            const player = (n, ds) => ({{deckCount: n, getDeck: i => ds[i] ? {{itemData: ds[i]}} : null}})
            let scSelection = {{getPlayers: () => [player(4, [L(1, {{}}), null, null, null]),
                player(4, [Rd(1, {{}}), Rd(2, {{songTitle: "", scUnfilled: true}}), Rd(3, {{songTitle: "", scUnfilled: false}}), null])]}}
            {decks_fn}
            const listed = scIdDecks(2).map(x => [x.player + x.layer, x.unfilled, x.why])
            scSelection = {{getPlayers: () => [player(4, [L(1, {{}}), null, null, null]), player(4, [Rd(1, {{}}), null, null, null])]}}
            const writes = [], logs = []
            const rec = p => ({{translator: new Proxy({{}}, {{set(t, k, v) {{ writes.push([p, k, v]); return true }}}})}})
            const Planck = {{getProperty: p => p.endsWith("How") ? {{translator: {{value: 0.25}}}} : rec(p)}}
            const pScIdHow = Planck.getProperty("/GUI/Scripted/EngineXInstantDoubleHow"), pShow = rec("show")
            const scIdLog = (step, o, decks) => logs.push([o.to, o.real, (decks || []).map(d => !!d.unfilled)])
            const RemoteDeckPickerContext = {{InstantDouble: 1}}
            let scIdResultDeck = 0, again = []
            const scIdResult = {{restart() {{ writes.push(["result"]) }}}}
            const scIdAgain = {{deck: 0, restart() {{ again.push(this.deck) }}, stop() {{ again.push("stop" + this.deck) }}}}
            let scIdSwitch = null
            {press_fn}
            scInstantDouble(2)
            const first = [writes.splice(0), logs.splice(0), refills.splice(0), again.splice(0)]
            scInstantDouble(2, true)
            const second = [writes.splice(0).map(w => w[0]), logs.splice(0), again.splice(0)]
            scSelection = {{getPlayers: () => [player(4, [L(1, {{}}), L(3, {{scCopy: false, isValid: true}}), null, null]), player(4, [Rd(1, {{}}), null, null, null])]}}
            scInstantDouble(2)
            const withReal = [logs.splice(0).map(l => l[0]), refills.splice(0), again.splice(0)]
            console.log(JSON.stringify([fills, listed, first, second, withReal]))
        """)
        fills, listed, first, second, with_real = out
        self.assertEqual(fills, [False, True, False, True])  # not registered yet is not "never arrived"
        self.assertEqual(listed, [["2A", False, ""], ["1A", True, "an,dev"], ["1B", True, "an,dev"]])  # untitled but unfilled: asked too
        writes, logs, refills, again = first
        self.assertEqual((writes, refills, again), ([], [1], [2]))  # no press, no list: asked again, decided in 600 ms
        self.assertEqual(logs, [["refill", 0, [True]]])
        self.assertEqual(second[1], [["list-without-copies", 0, [False]]])  # still nothing real: stock's empty list
        self.assertEqual(second[2], [])
        self.assertIn("/Client/Librarian/DevicesController/RemoteDeckPickerTargetDeck", second[0])
        self.assertEqual(with_real, [["engine"], [], ["stop2"]])  # a real deck counts: no wait, no second decision

    SWITCH_STUBS = """
            const writes = [], logs = [], selects = [], timers = []
            const rec = p => ({translator: new Proxy({}, {set(t, k, v) { writes.push([p, k, v]); return true }})})
            const deckState = {}
            const prop = p => p in deckState ? {translator: deckState[p]} : rec(p)
            const rows = [{257: "net://A/SD (SD)", 265: false}, {257: "/media/USB", 265: true}, {257: "TIDAL", 265: false}]
            const model = {rowCount: () => rows.length, index: (i, c) => ({row: i}), data: (ix, r) => rows[ix.row][r]}
            const Planck = {getProperty: p => p.endsWith("How") ? {translator: {value: 0.25}} : prop(p),
                librarianController: {browserSourceControllerPtr: () => ({connectedSourceModel: () => model,
                    select: ix => { selects.push(ix.row); rows.forEach((r, i) => r[265] = i === ix.row) }})}}
            const pScIdHow = Planck.getProperty("/GUI/Scripted/EngineXInstantDoubleHow"), pShow = rec("show")
            const pScIdSourceNow = {translator: {string: "net://B/USB"}}
            const copy = {player: "2", layer: "A", local: true, copy: true, counted: true, why: "", device: "", title: "t", playing: false}
            const away = {player: "1", layer: "A", local: false, copy: false, counted: false, why: "dev", device: "net://A/SD (SD)", title: "t", playing: true}
            let decks = [copy, away]
            const scIdDecks = n => decks, scIdLog = (step, o) => logs.push(Object.assign({step: step}, o))
            const RemoteDeckPickerContext = {InstantDouble: 1}
            let scIdResultDeck = 0, scIdSwitch = null, shown = false
            const scSelection = {}
            const T = id => ({restart() { timers.push(id) }, stop() {}, deck: 0})
            const scIdResult = T("result"), scIdAgain = T("again"), scIdSourceWait = T("wait"), scIdSourceBack = T("back")
    """

    def switch_functions(self):
        return "".join(picker_function(f) for f in ("scInstantDouble", "scIdSourceList", "scIdSourceRow", "scIdSwitchTo",
                                                    "scIdSourceTick", "scIdSourceBackTick"))

    def test_the_other_units_deck_is_doubled_after_engine_selects_its_drive(self):
        # Round 4 (maintainer, decktest9): Engine counts the other unit's deck only while its drive is this unit's
        # browse source, so a SYNC hold while browsing another drive (or none) opened an empty list. Engine's own
        # source selection takes that drive first, Engine's own press follows once it is the source, and the DJ's
        # drive comes back once the deck holds the track. Nothing else is written.
        out = node(self.SWITCH_STUBS + self.switch_functions() + """
            const r = []
            scInstantDouble(2)
            r.push([selects.splice(0), writes.splice(0).length, timers.splice(0), logs.splice(0).map(l => [l.to, l.from]), scIdSwitch.back])
            scInstantDouble(2)
            r.push([selects.splice(0), writes.splice(0).length, logs.splice(0).map(l => l.to)])
            r.push(scIdSourceTick())
            pScIdSourceNow.translator.string = "net://A/SD (SD)"
            decks = [copy, Object.assign({}, away, {counted: true, why: ""})]
            deckState["/Engine/Deck2/Track/SongLoaded"] = {state: false}
            deckState["/Engine/Deck2/Track/TrackNetworkPath"] = {string: "net://B/USB/old.mp3"}
            r.push([scIdSourceTick(), logs.splice(0).map(l => [l.step, l.to || l.ok]), writes.splice(0).map(w => w[0] + "=" + w[2]), timers.splice(0)])
            r.push(scIdSourceBackTick())
            scInstantDouble(4)  // a press while the way back is pending is no busy one: A's drive is the source now
            r.push([logs.splice(0).map(l => l.to), selects.splice(0), writes.splice(0).length > 0, timers.splice(0)])
            deckState["/Engine/Deck2/Track/SongLoaded"].state = true
            deckState["/Engine/Deck2/Track/TrackNetworkPath"].string = "net://A/SD (SD)/x.mp3"
            r.push([scIdSourceBackTick(), selects.splice(0), logs.splice(0).map(l => [l.step, l.to]), scIdSwitch])
            console.log(JSON.stringify(r))
        """)
        sync = "/Engine/Deck2/InstantDouble/Sync"
        self.assertEqual(out[0], [[0], 0, ["wait"], [["select-source", "source"]], "/media/USB"])  # no press, no list yet
        self.assertEqual(out[1], [[], 0, ["busy"]])  # a second press while it switches changes nothing
        self.assertEqual(out[2], True)  # still the DJ's drive: it waits
        self.assertEqual(out[3], [False, [["source", True], ["press", "engine"]], [sync + "=true", sync + "=false"], ["result", "back"]])
        self.assertEqual(out[4], True)  # the deck holds no new track yet
        self.assertEqual(out[5], [["engine"], [], True, ["result"]])
        self.assertEqual(out[6], [False, [1], [["source-back", "back"]], None])

    def test_the_djs_source_comes_back_only_when_it_was_theirs_and_the_double_is_done(self):
        fns = "".join(picker_function(f) for f in ("scIdSourceList", "scIdSourceRow", "scIdSourceBackTick"))
        out = node(f"""
            const selects = [], logs = []
            const rows = [{{257: "net://A/SD (SD)", 265: true}}, {{257: "/media/USB", 265: false}}]
            const model = {{rowCount: () => rows.length, index: (i, c) => ({{row: i}}), data: (ix, r) => rows[ix.row][r]}}
            const st = {{SongLoaded: {{state: true}}, TrackNetworkPath: {{string: "net://A/SD (SD)/x.mp3"}}}}
            const Planck = {{getProperty: p => ({{translator: st[p.split("/").pop()]}}),
                librarianController: {{browserSourceControllerPtr: () => ({{connectedSourceModel: () => model, select: ix => selects.push(ix.row)}})}}}}
            const pScIdSourceNow = {{translator: {{string: "net://A/SD (SD)"}}}}
            const scIdLog = (step, o) => logs.push(o.to)
            let shown = false, scIdSwitch = null
            {fns}
            const sw = o => Object.assign({{deck: 2, device: "net://A/SD (SD)", back: "/media/USB", at: Date.now() - 3000,
                                            pressed: Date.now() - 100, was: false, path: ""}}, o)
            const r = []
            const run = (o, setup) => {{ scIdSwitch = sw(o); if (setup) setup(); const k = scIdSourceBackTick(); r.push([k, selects.splice(0), logs.splice(0), !!scIdSwitch]) }}
            run({{}})
            run({{back: ""}})
            run({{}}, () => pScIdSourceNow.translator.string = "/media/OTHER")
            pScIdSourceNow.translator.string = "net://A/SD (SD)"
            run({{}}, () => shown = true)
            shown = false
            run({{was: true, path: "net://A/SD (SD)/x.mp3"}})
            run({{was: true, path: "net://A/SD (SD)/x.mp3", pressed: Date.now() - 9000}})
            run({{back: "/media/GONE"}})
            run({{pressed: 0}})  // a new switch is on its way: its own press starts the way back again
            console.log(JSON.stringify(r))
        """)
        self.assertEqual(out, [
            [False, [1], ["back"], False],   # the DJ's drive again
            [False, [], ["kept"], False],    # no source before: the drive stays the source
            [False, [], ["left"], False],    # the DJ chose another source meanwhile: theirs stays
            [True, [], [], True],            # Engine's list is open: the DJ picks first
            [True, [], [], True],            # a loaded deck that still holds its old track: it waits
            [False, [1], ["back"], False],   # but not past 8 s
            [False, [], ["gone"], False],    # the DJ's drive left meanwhile
            [False, [], [], True],           # a new switch is on its way: nothing yet
        ])

    def test_stock_decides_when_engine_lists_no_such_drive_or_it_is_the_source(self):
        # Only the other unit's real decks that fail on the drive alone make Engine switch, and only to a drive
        # Engine lists that is not the source already; a deck of this unit (the local rules stay) never does.
        out = node(self.SWITCH_STUBS + self.switch_functions() + """
            const r = []
            for (const d of [{device: "net://A/USB 2"}, {device: "/media/USB"}, {why: "an,dev"}, {copy: true}, {local: true}]) {
                decks = [copy, Object.assign({}, away, d)]
                scInstantDouble(2)
                r.push([selects.splice(0), logs.splice(0).map(l => l.to), !!scIdSwitch])
                writes.splice(0); timers.splice(0)
            }
            console.log(JSON.stringify(r))
        """)
        self.assertEqual(out, [[[], ["list-without-copies"], False]] * 5)

    def test_a_switch_that_never_comes_still_decides_and_a_stale_one_never_blocks(self):
        out = node(self.SWITCH_STUBS + self.switch_functions() + """
            const r = []
            scInstantDouble(2)
            scIdSwitch.at -= 20001
            logs.splice(0); timers.splice(0)
            r.push([scIdSourceTick(), logs.splice(0).map(l => [l.step, l.to || l.ok]), timers.splice(0)])
            scIdSwitch = {deck: 4, device: "x", back: "", at: Date.now() - 180001, pressed: 0}
            decks = [copy]
            scInstantDouble(2)
            r.push([logs.splice(0).map(l => l.to), scIdSwitch])
            console.log(JSON.stringify(r))
        """)
        self.assertEqual(out[0], [False, [["source", False], ["press", "list-without-copies"]], ["result", "back"]])
        self.assertEqual(out[1], [["list-without-copies"], None])

    def test_the_source_switch_runs_on_two_timers_only_while_it_lasts(self):
        for name, ms, fn in (("scIdSourceWait", 50, "scIdSourceTick"), ("scIdSourceBack", 250, "scIdSourceBackTick")):
            self.assertIn(f"    Timer {{\n        id: {name}\n        interval: {ms}\n        repeat: true\n"
                          f"        onTriggered: if (!selectionDialog.{fn}()) stop()\n    }}\n", bp.ID_PICKER)
        self.assertIn('readonly property QObjProperty pScIdSourceNow: Planck.getProperty("/Client/Librarian/DevicesController/'
                      'CurrentDeviceNetworkPath")', bp.ID_PICKER)

    def test_every_pick_is_logged_before_engine_gets_it(self):
        deck = patched(PICKER + "RemoteDeckPickerDeck.qml")
        self.assertLess(deck.index("selectionDialog.scIdPicked(entry.itemData)"), deck.index("pDeckInformation.translator.string = jsonMessage"))
        fn = picker_function("scIdPicked")
        out = node(f"""
            const logs = [], targetDeck = 4, context = 1
            const scIdLog = (step, o) => logs.push([step, o.deck, o.from])
            let scIdResultDeck = 0
            const scIdResult = {{restart() {{ logs.push(["result in 1 s", scIdResultDeck]) }}}}
            {fn}
            scIdPicked({{targetDeck: 4, playerNumber: "2", deckIndex: 3}})
            scIdPicked({{playerNumber: "1", deckIndex: 1}})
            console.log(JSON.stringify(logs))
        """)
        self.assertEqual(out, [["chosen", 4, "here-2C"], ["result in 1 s", 4], ["chosen", 4, "link-1A"], ["result in 1 s", 4]])

    def test_one_real_row_is_taken_at_once_as_engine_does_with_one_deck(self):
        rdp = patched(PICKER + "RemoteDeckPicker.qml")
        self.assertIn("visualPositioningDelayer.restart()\n                    scOnlyRow.restart()\n", rdp)
        body = re.search(r"id: scOnlyRow\n.*?onTriggered: \{\n(.*?)\n            \}\n        \}", rdp, re.S).group(1)
        out = node(f"""
            const RemoteDeckPickerContext = {{InstantDouble: 1, KeySync: 2}}
            function run(shown, context, valid) {{
                const taken = [], selectionDialog = {{shown: shown, context: context, targetDeck: 2, scIdDecks: n => [],
                    scIdLog: (step, o) => taken.push(step + (o.take ? " take" : ""))}}
                const players = valid.map((decks, p) => ({{deckCount: decks.length, getDeck: i => ({{itemData: {{isValid: decks[i]}},
                    triggerSelection: () => taken.push(p + ":" + (i + 1))}})}}))
                const getPlayers = () => players
                ;(function () {{ {body} }})()
                return taken
            }}
            console.log(JSON.stringify([
                run(true, 1, [[false, false, false, false], [true, false, false, false]]),
                run(true, 1, [[true, false, false, false], [true, false, false, false]]),
                run(true, 1, [[false, false, false, false]]),
                run(true, 2, [[true, false, false, false]]),
                run(false, 1, [[true, false, false, false]]),
            ]))
        """)
        self.assertEqual(out, [["list take", "1:1"], ["list"], ["list"], [], []])


if __name__ == "__main__":
    unittest.main()
