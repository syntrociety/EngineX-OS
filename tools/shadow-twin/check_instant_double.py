#!/usr/bin/env python3
"""Instant Double in the 4-deck layout offers and takes real decks only, as on two stock players.

Run on a twin that is up in engine mode (SHADOW_TWIN_WORK set, packs of the tree under test):
  python3 -I tools/shadow-twin/check_instant_double.py
A plays track-a on deck 1, so B holds a silent copy of it in slot 1. Each press runs, in the GUI
engine, the action the controller runs for that deck (see press()). On b02aac10 the press
reaches Engine, which doubles B's copy, paused, onto B deck 2.
"""

import json
import os
import re
import shlex
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import twin  # noqa: E402

COPY = "/shadow-v3/peer-"
DP = "/Client/Librarian/DevicesController/"


def deck(side, n):
    return twin.evj(side, f"""(() => {{ const g = p => root.rtTr("/Engine/Deck{n}" + p) || {{}};
        return JSON.stringify({{loaded: !!g("/Track/SongLoaded").state, analyzed: !!g("/Track/SongAnalyzed").state,
            net: g("/Track/TrackNetworkPath").string || "", play: !!g("/PlayState").state,
            master: !!g("/DeckIsMaster").state, pos: g("/Track/TrackPosition").unnormalized || 0}}) }})()""", name="deck")


def picker(side):
    return twin.evj(side, """(() => {
        const rows = [], walk = (it, depth) => {
            if (!it || depth > 60) return
            if (it.itemData && it.globalIndex !== undefined && it.itemData.isValid)
                rows.push({player: String(it.itemData.playerNumber), deck: it.itemData.deckIndex, current: !!it.isCurrent,
                           copy: String(it.itemData.trackNetworkPath || "").indexOf("%s") >= 0})
            for (const c of it.children || []) walk(c, depth + 1)
            if (it.contentItem && (it.children || []).indexOf(it.contentItem) < 0) walk(it.contentItem, depth + 1)
        }
        walk(root.parent || root, 0)
        const t = p => Planck.getProperty(p).translator
        return JSON.stringify({show: t("/GUI/ShowRemoteDeckPicker").state, context: t("%sRemoteDeckPickerContext").unnormalized,
                               target: t("%sRemoteDeckPickerTargetDeck").unnormalized, rows: rows})
    })()""" % (COPY, DP, DP), name="picker")


def wait(what, fn, timeout=30.0):
    deadline = time.monotonic() + timeout
    while True:
        v = fn()
        if v:
            return v
        if time.monotonic() > deadline:
            raise AssertionError(f"timed out: {what}")
        time.sleep(0.3)


def check(cond, what, detail=None):
    if not cond:
        raise AssertionError(f"FAIL: {what}: {json.dumps(detail)}")
    print(f"PASS: {what}", flush=True)


def unload(side, decks):
    twin.ev(side, "(() => { for (const n of %s) { root.rtTr('/Engine/Deck' + n + '/Play').state = false;"
                  " const u = root.rtTr('/Engine/Deck' + n + '/Track/Unload'); u.state = true; u.state = false } return 'unloaded' })()"
            % json.dumps(decks), name="unload")


def load(side, n, path):
    twin.ev(side, f"root.rtTr('/Client/Librarian/AddToDatabaseAndLoadToDeck{n}').url = {json.dumps('file://' + path)}; 'load'", name="load")
    return wait(f"{side} deck {n} loads {path}", lambda: (d := deck(side, n))["loaded"] and d["analyzed"] and d["net"].endswith(path.split("/data")[-1]) and d)


def copy_ready(side, n):
    return wait(f"{side} slot {n} holds a loaded copy", lambda: (d := deck(side, n))["loaded"] and d["analyzed"] and COPY in d["net"] and d, 45)


def press(side, n):
    """What the controller runs for deck n's SYNC hold, LOAD or browse double press: the pack's
    GlobalAssignmentConfig.scInstantDoubleAction over stock's DeckAction.instantDouble, or the
    latter alone when the pack has no such helper (b02aac10)."""
    csm = "ControlSurfaceModules/ControlSurfaceModules/"
    stock = re.search(r"\n    function instantDouble\(\) \{\n.*?\n    \}\n", (twin.QRC_DIR / csm / "DeckAction.qml").read_text(), re.S).group(0)
    own = twin.WORK / side / "data/enginex/ui/packs/en" / csm / "GlobalAssignmentConfig.qml"
    helper = re.search(r"\n    function scInstantDoubleAction\(deck, stock(, how)?\) \{\n.*?\n    \}\n", own.read_text() if own.is_file() else "", re.S)
    twin.ev(side, "(() => { const deckConfig = {activeDeckIndex: %s, activeDeckPath: %s};"
                  " const pInstantDouble = Planck.getProperty(%s); let lastInstantDoubleTimestamp = 0;%s"
                  " const scGlobalConfig = {scInstantDoubleAt: {}};%s"
                  " (typeof scInstantDoubleAction === 'function' ? scInstantDoubleAction(deckConfig, instantDouble, 1) : instantDouble)();"
                  " return 'pressed' })()"
            % (json.dumps(str(n)), json.dumps(f"/Engine/Deck{n}/"), json.dumps(f"/Engine/Deck{n}/InstantDouble/Sync"), stock,
               helper.group(0) if helper else ""), name="press")


def rewind():
    """track-a is 90 s long: keep A deck 1 well before its end."""
    twin.ev("A", "root.rtTr('/Engine/Deck1/Track/SetSongPosition').value = 0.05; 'rewound'", name="rewind")
    time.sleep(0.5)


def debug(on, sides=("A", "B")):
    """debug_telemetry in both units' settings.conf (read live); wait until the pack on sides has it."""
    for side in ("A", "B"):
        conf = twin.WORK / side / "data/enginex/ui/settings.conf"
        lines = [l for l in conf.read_text().splitlines() if not l.startswith("debug_telemetry=")]
        conf.write_text("\n".join(lines + [f"debug_telemetry={int(on)}"]) + "\n")
    for side in sides:
        wait(f"{side} debug {on}", lambda: twin.evj(side, "JSON.stringify(!!root.scShadowDebug)") == on, 20)


def logs(side, since):
    """The pack's Instant Double lines in that unit's Engine log after offset since: one dict per line,
    "<step> k=v ..." or "<step>-deck here|link <player><layer> copy|real counted|not-counted[(<failed terms>)] [shown|hidden]
    playing|paused [unfilled] "title"."""
    out = []
    text = (twin.WORK / side / "logs/engine.log").read_text(errors="replace")[since:]
    for msg in re.findall(r"EngineX instant-double (.*?)\s+\[\d{4}-", text):
        words = shlex.split(msg)
        if words[0].endswith("-deck"):
            flags = set(words[3:-1])
            out.append({"step": words[0], "id": words[1] + "-" + words[2], "copy": "copy" in flags, "counted": "counted" in flags,
                        "shown": "shown" in flags, "playing": "playing" in flags, "unfilled": "unfilled" in flags,
                        "why": next((f[12:-1] for f in flags if f.startswith("not-counted(")), ""), "title": words[-1]})
        else:
            kv = dict(w.split("=", 1) for w in words[1:] if "=" in w)
            out.append(dict({k: {"true": True, "false": False}.get(v, v) for k, v in kv.items()}, step=words[0]))
    return out


def mark(side):
    return len((twin.WORK / side / "logs/engine.log").read_text(errors="replace"))


def close(side):
    twin.ev(side, "root.rtTr('/GUI/ShowRemoteDeckPicker').state = false; 'closed'", name="close")
    time.sleep(0.5)


def main():
    if not os.environ.get("SHADOW_TWIN_WORK"):
        raise SystemExit("set SHADOW_TWIN_WORK to the twin")
    unload("A", [1, 3])
    unload("B", [2, 4])
    time.sleep(3)
    load("A", 1, "/data/music/track-a.wav")
    twin.ev("A", "root.rtTr('/Engine/Deck1/Track/SetSongPosition').value = 0.05; root.rtTr('/Engine/Deck1/Play').state = true; 'play'", name="play")
    copy_ready("B", 1)

    # 1. B, empty deck 2: the copy of A's deck 1 is the only deck Engine would double. Debug off: no line.
    debug(False, sides=("B",))
    at = mark("B")
    press("B", 2)
    time.sleep(3)
    p, d2, a1 = picker("B"), deck("B", 2), deck("A", 1)
    print("B deck 2 rows:", json.dumps(p), flush=True)
    check(not d2["loaded"], "B: the copy is never taken without a list", d2)
    check(p["show"] and p["target"] == 2 and not any(r["copy"] for r in p["rows"]), "B: the list opens for deck 2 and offers no copy", p)
    check(a1["play"], "A deck 1 plays on", a1)
    check(not logs("B", at), "B: nothing is logged while debug_telemetry is off", logs("B", at))
    close("B")
    debug(True)

    # 2. A, deck 3, only real deck 1 holds a track: Engine's own Instant Double doubles at once.
    at = mark("A")
    press("A", 3)
    wait("A deck 3 loads", lambda: deck("A", 3)["loaded"], 10)
    time.sleep(1.5)
    d1, d3, p, lines = deck("A", 1), deck("A", 3), picker("A"), logs("A", at)
    print("A deck 3 (Engine at once):", json.dumps(d3), "log:", json.dumps(lines), flush=True)
    check(d3["play"] and abs(d3["pos"] - d1["pos"]) < 0.3 * 44100 and not p["show"], "A: Engine doubles its one real deck at once, playing", [d1, d3])
    steps = {l["step"]: l for l in lines}
    ids = lambda step, f=lambda l: True: [l["id"] for l in lines if l["step"] == step + "-deck" and f(l)]
    check(steps.get("press", {}).get("to") == "engine" and steps["press"].get("how") == "sync-hold" and ids("press") == ["here-1A"]
          and steps.get("result", {}).get("playing") is True, "A: the log names the gesture, Engine's one candidate and the playing result", lines)
    unload("A", [3])
    time.sleep(2)

    # 3. A, deck 3: real deck 1 and the copy of B's deck 2 hold the track. Engine lists both,
    # the list shows the real one only and takes it.
    load("B", 2, "/data/music/track-a.wav")
    copy_ready("A", 2)
    rewind()
    at = mark("A")
    press("A", 3)
    d3 = wait("A deck 3 loads", lambda: (d := deck("A", 3))["loaded"] and d, 10)
    time.sleep(1.5)
    d1, d3, p, lines = deck("A", 1), deck("A", 3), picker("A"), logs("A", at)
    print("A deck 3 (Engine list):", json.dumps(d3), "deck 1:", json.dumps(d1), "log:", json.dumps(lines), flush=True)
    check(COPY not in d3["net"] and d3["net"].endswith("/music/track-a.wav"), "A: the one real deck is taken, not the copy", d3)
    check(d3["play"] and d1["play"] and abs(d3["pos"] - d1["pos"]) < 0.3 * 44100, "A: deck 3 plays at deck 1's live position", [d1, d3])
    check(not p["show"], "A: one real deck needs no list", p)
    steps = {l["step"]: l for l in lines}
    check(steps.get("press", {}).get("to") == "engine" and steps["press"].get("candidates") == "2" and sorted(ids("press")) == ["here-1A", "here-1B"]
          and steps.get("list", {}).get("take") is True and ids("list", lambda l: l["shown"]) == ["here-1A"]
          and ids("list", lambda l: l["copy"] and l["counted"] and not l["shown"]) == ["here-1B"] and steps.get("chosen", {}).get("from") == "here-1A"
          and steps.get("result", {}).get("playing") is True,
          "A: the log shows Engine's two candidates, the copy left out, the taken row and the playing result", lines)

    # 4. A, deck 1 (playing): the only other holder on A is the copy, so no row and nothing taken.
    unload("A", [3])
    time.sleep(2)
    before = deck("A", 1)
    at = mark("A")
    press("A", 1)
    time.sleep(3)
    p, after, lines = picker("A"), deck("A", 1), logs("A", at)
    print("A deck 1 rows:", json.dumps(p), "log:", json.dumps(lines), flush=True)
    check(after["play"] and after["pos"] > before["pos"] and COPY not in after["net"], "A: a double never stops or replaces a playing deck", [before, after])
    check(p["show"] and not p["rows"], "A: no copy is offered, the list is empty as on stock with no deck to double", p)
    check([l.get("to") for l in lines if l["step"] == "press"] == ["list-without-copies"] and ids("press", lambda l: l["copy"]) == ["here-1B"],
          "A: the log says Engine's only deck was a copy", lines)
    close("A")

    # 5. The copies keep following, and none takes MASTER.
    rewind()
    press("A", 3)
    wait("A deck 3 loads again", lambda: deck("A", 3)["loaded"], 10)
    b3 = copy_ready("B", 3)
    masters = [deck("B", n)["master"] for n in (1, 3)] + [deck("A", 2)["master"]]
    check(not any(masters), "no copy holds MASTER", masters)
    check(deck("B", 1)["loaded"] and COPY in b3["net"], "B's copies follow A's decks 1 and 3", b3)
    print("INSTANT DOUBLE TWIN PASS", flush=True)


if __name__ == "__main__":
    main()
