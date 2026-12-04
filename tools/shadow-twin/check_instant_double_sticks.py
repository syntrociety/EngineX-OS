#!/usr/bin/env python3
"""Instant Double when each unit plays from the other unit's stick over Engine Link (id-1130), as on two stock players.

A (left, role 13) and B (right, role 24) each hold a stick (a vfat loop image Engine shares through -extraDriveDir).
When A plays a track from B's stick, B's copy of A's deck is that very file on B's stick (stream-sync
resolveNetPathFile), with the real deck's path and no shadow-v3 in it. Each case is checked and the run goes on;
the exit code is 1 when any case failed. Run on a fresh work directory (it sets the twin up and takes it down):
  SHADOW_TWIN_WORK=/var/tmp/<fresh> flock /var/lock/enginex-heavy.lock python3 -I tools/shadow-twin/check_instant_double_sticks.py
On 5bb6d3de cases 1 to 5 fail: B doubles its own copy of A's deck 1 at once, paused (symptom 1); the lists offer the
copies, preselected on B (symptom 3); a SYNC hold on A's playing deck 1 doubles it from its own copy on B and stops it;
with A's Layer B (deck 3) unseen by the list, its single row is B's copy and is taken, paused (symptom 4a).
On 39480146 case 8 fails (round 3, the decks): with B's view of A deck 1 left empty, B counts only its own copy and
opens an empty list; nothing asks for that state again.
--two-deck: the 2-deck layout (no copies), round 5. On 0f82e13b 2 Decks kept stock's own press: cases 9a, 9b, 9d and the
two-library list 9c open Engine's empty list (the other unit's drive is not the source), and no case logs a line. With
the press through the pack but A's decks 3 and 4 still in the census (a 2-deck unit never answers for them), 9a, 9b and
9d first logged "press ... to=refill" and waited 600 ms.
"""

import argparse
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import time
import urllib.parse
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import twin  # noqa: E402
import check_instant_double as cid  # noqa: E402
import check_link_ondemand as clo  # noqa: E402

VOLS = {"A": "STICKA", "B": "STICKB"}
TRACKS = {"A": {"papa.wav": "track-b.wav", "quebec.wav": "track-a.wav"},
          "B": {"xray.wav": "track-a.wav", "yank.wav": "track-b.wav"}}
OWN = {"A": (1, 3), "B": (2, 4)}
DP = "/Client/Librarian/DevicesController/"
FAILS = []
FOUR = True  # the 4-deck layout with its copies; --two-deck checks the 2-deck layout (round 5)
SRC = []  # the tree the twin runs, for a unit's restart


LINK_DECK1 = ["/Engine/Deck1/Track/SongAnalyzed", "/Engine/Deck1/Track/TrackNetworkPath"]
LINK_WALK = """const rs = [], seen = [], walk = (it, depth) => {
    if (!it || depth > 60) return
    if (it.itemData && it.globalIndex !== undefined && it.itemData.targetDeck === undefined && seen.indexOf(it.itemData) < 0) {
      seen.push(it.itemData)
      for (const r of it.itemData.children || []) if (r.pRemoteStateAdapterRegister !== undefined && %s.indexOf(String(r.path)) >= 0) rs.push(r)
    }
    for (const c of it.children || []) walk(c, depth + 1)
    if (it.contentItem && (it.children || []).indexOf(it.contentItem) < 0) walk(it.contentItem, depth + 1)
  }
  walk(root.parent || root, 0)"""


def link_state(s, paths, how):
    """s's view of the other unit's state for paths, as the list's retrievers hold it ({path: value}). "break"
    unregisters them first: the node stays registered and empty, as one registered while that unit was still
    starting is on the decks (id-1130 round 3); "repair" registers them again (Unregister, then Register)."""
    return twin.evj(s, "(() => { " + LINK_WALK % json.dumps(paths) + """
      const v = {}
      for (const r of rs) {
        const u = Planck.getProperty("/RemoteState/" + r.remoteUuid + "/Unregister").translator, g = r.pRemoteStateAdapterRegister.translator
        if (%s) { u.string = ""; u.string = r.path }
        if (%s) { g.string = ""; g.string = r.path }
        v[String(r.path).split("/").pop()] = String(r.value).slice(0, 60)
      }
      return JSON.stringify(v) })()""" % ("true" if how in ("break", "repair") else "false", "true" if how == "repair" else "false"),
                    name="link-state")


def check(cond, what, detail=None):
    if cond:
        print(f"PASS: {what}", flush=True)
    else:
        FAILS.append(what)
        print(f"FAIL: {what}: {json.dumps(detail)[:900]}", flush=True)
    return cond


def deck(s, n):
    return twin.evj(s, """(() => { const g = p => root.rtTr("/Engine/Deck%d" + p) || {};
      const sr = g("/Track/SampleRate").value || 0;
      return JSON.stringify({loaded: !!g("/Track/SongLoaded").state, an: !!g("/Track/SongAnalyzed").state,
        net: String(g("/Track/TrackNetworkPath").string || ""), play: !!g("/PlayState").state, master: !!g("/DeckIsMaster").state,
        blocked: !!g("/Track/InstantDoubleBlocked").state,
        pos: sr > 0 ? Math.round((g("/Track/TrackPosition").unnormalized || 0) / sr * 100) / 100 : -1}) })()""" % n, name="deck")


def picker(s):
    """The Instant Double list's visible rows (this unit's or the Link unit's deck) and its state."""
    return twin.evj(s, """(() => {
      const rows = [], walk = (it, depth) => {
        if (!it || depth > 60) return
        if (it.itemData && it.globalIndex !== undefined && it.visible)
          rows.push({local: it.itemData.targetDeck !== undefined, deck: it.itemData.deckIndex, current: !!it.isCurrent})
        for (const c of it.children || []) walk(c, depth + 1)
        if (it.contentItem && (it.children || []).indexOf(it.contentItem) < 0) walk(it.contentItem, depth + 1)
      }
      walk(root.parent || root, 0)
      const t = p => Planck.getProperty(p).translator
      return JSON.stringify({show: !!t("/GUI/ShowRemoteDeckPicker").state, target: t("%sRemoteDeckPickerTargetDeck").unnormalized, rows: rows})
    })()""" % DP, name="picker")


def choose(s, local, n):
    return twin.ev(s, """(() => { let hit = null; const walk = (it, depth) => {
        if (!it || depth > 60 || hit) return
        if (it.itemData && it.globalIndex !== undefined && it.visible && (it.itemData.targetDeck !== undefined) === %s && it.itemData.deckIndex === %d) hit = it
        for (const c of it.children || []) walk(c, depth + 1)
        if (it.contentItem && (it.children || []).indexOf(it.contentItem) < 0) walk(it.contentItem, depth + 1)
      }
      walk(root.parent || root, 0)
      if (!hit) return "no-row"
      hit.triggerSelection(); return "chosen" })()""" % ("true" if local else "false", n), name="choose")


def make_stick(s):
    vol = VOLS[s]
    img = twin.WORK / f"{vol}.img"
    subprocess.run(["truncate", "-s", "256M", str(img)], check=True)
    loop = subprocess.run(["losetup", "-f", "--show", str(img)], check=True, capture_output=True, text=True).stdout.strip()
    (twin.WORK / f"{vol}.loop").write_text(loop)
    subprocess.run(["mkfs.vfat", "-F", "32", "-n", vol, loop], check=True, capture_output=True)
    stage = twin.WORK / s / "tmp/stage"
    stage.mkdir(parents=True, exist_ok=True)
    for name, src in TRACKS[s].items():
        shutil.copy2(twin.WORK / "music" / src, stage / name)
    minor = int(loop.replace("/dev/loop", ""))
    subprocess.run(twin.ns_chroot_cmd(s, f"mkdir -p /media/{vol} && {{ [ -e {loop} ] || mknod {loop} b 7 {minor}; }} && "
                                         f"mount -t vfat -o rw,utf8 {loop} /media/{vol} && cp /tmp/stage/*.wav /media/{vol}/ && sync && rm -rf /tmp/stage"),
                   check=True)


def holds(s, n, name, timeout=60):
    return clo.wait_for(lambda: (d := deck(s, n))["loaded"] and d["an"] and d["net"].endswith("/" + name) and d,
                        timeout=timeout, interval=0.4, label=f"{s} deck {n} holds {name}")


def browser_off(s):
    """A copy loads only while the browser is closed (scShadowLoad): close it after browsing."""
    twin.ev(s, 'root.rtTr("/GUI/ShowBrowseView").state = false; "closed"', name="browse-off")
    time.sleep(0.4)


def select(s, vol, must):
    clo.select_source(s, vol, 1, must)
    browser_off(s)


def load(s, name, n):
    """Load the browsed source's row onto deck n the stock way (a playing deck refuses a load: stop it first)."""
    twin.ev(s, f"root.rtTr('/Engine/Deck{n}/Play').state = false; 'stop'", name="stop")
    b = clo.browse_rows(s)
    hit = next((r for r in b["rows"] if name in json.dumps(r["vals"])), None)
    assert hit is not None, f"{s}: row {name} not in {b}"
    twin.ev(s, 'root.rtTr("/GUI/ShowBrowseView").state = true; "open"')
    time.sleep(0.25)
    twin.ev(s, f'root.rtTr("/Client/Librarian/{b["who"]}/CurrentIndex").unnormalized = {hit["i"]}; "idx"')
    time.sleep(0.2)
    twin.ev(s, f'root.rtPress("/Client/Librarian/LoadToDeck{n}"); "load"')
    d = holds(s, n, name)
    browser_off(s)
    return d


def play(s, n, at=0.05):
    twin.ev(s, f"root.rtTr('/Engine/Deck{n}/Track/SetSongPosition').value = {at}; root.rtTr('/Engine/Deck{n}/Play').state = true; 'play'", name="play")


def moving(s, n):
    a = deck(s, n)["pos"]
    time.sleep(1.0)
    return deck(s, n)["pos"] > a


def close(s):
    twin.ev(s, "root.rtTr('/GUI/ShowRemoteDeckPicker').state = false; 'closed'", name="close")
    time.sleep(0.4)


def blocked_copy(s, n, name):
    """The copy in slot n holds name and is blocked for the other unit's Instant Double (stock flag)."""
    try:
        return clo.wait_for(lambda: (d := deck(s, n))["loaded"] and d["net"].endswith("/" + name) and d["blocked"] and d,
                            timeout=20, interval=0.5, label=f"{s} copy {n} blocked")
    except AssertionError:
        return False


def press(s, n):
    at = cid.mark(s)
    cid.press(s, n)
    time.sleep(1.4)
    p = picker(s)
    time.sleep(1.2)
    return p, cid.logs(s, at)


def steps(lines):
    return {l["step"]: l for l in lines if not l["step"].endswith("-deck")}


def no_copy_master(label):
    m = {s: [deck(s, n)["master"] for n in (1, 2, 3, 4) if n not in OWN[s]] for s in twin.SIDES}
    check(not any(m["A"] + m["B"]), f"{label}: no copy holds MASTER", m)


def own_unblocked(label):
    b = {s: [deck(s, n)["blocked"] for n in OWN[s]] for s in twin.SIDES}
    check(not any(b["A"] + b["B"]), f"{label}: no real deck is blocked for Instant Double", b)


def ready(s):
    """check_link_ondemand.wait_ui_pack_ready, which takes the boot probe's 4-deck role as ready; 2 Decks has none."""
    def evj(side, js, name, timeout):
        r = twin.evj(side, js, name=name, timeout=timeout)
        return dict(r, role=r.get("role") or "2-decks") if isinstance(r, dict) and not FOUR else r
    return clo.wait_ui_pack_ready(s, evj_fn=evj)


def source_is(s, want, timeout=6.0):
    """The browse source becomes want (Engine takes about a second to switch)."""
    try:
        return clo.wait_for(lambda: source_now(s) == want, timeout=timeout, interval=0.3, label=f"{s} source")
    except AssertionError:
        return False


def source_now(s):
    """This unit's browse source (CurrentDeviceNetworkPath). Escaped in the eval: Engine's log hashes volume labels."""
    return urllib.parse.unquote(twin.evj(s, "JSON.stringify(escape(String((Planck.getProperty('" + DP + "CurrentDeviceNetworkPath') || {})"
                                            ".translator.string || '')))", name="source-now"))


def no_source(s):
    twin.ev(s, "const bsc = Planck.librarianController.browserSourceControllerPtr(); bsc.select(bsc.connectedSourceModel().index(-1, 0)); 'x'",
            name="no-source")
    time.sleep(1.5)


def restart_side(s):
    """A reboot of one unit: its Engine and its stream-sync start again (Source never opened since)."""
    holder = (twin.WORK / s / "sync.pid").read_text().strip()
    for p in os.listdir("/proc"):
        if not p.isdigit():
            continue
        try:
            cmd = open(f"/proc/{p}/cmdline", "rb").read().replace(b"\0", b" ").decode(errors="replace")
            ppid = open(f"/proc/{p}/stat").read().split()[3]
        except OSError:
            continue
        if (cmd.startswith("/usr/Engine/Engine") and f"/media/{VOLS[s]}" in cmd) or (cmd.startswith("/tmp/stream-sync") and ppid == holder):
            os.kill(int(p), signal.SIGTERM)
    time.sleep(6)
    clo.start_side_custom(s, SRC[0], extra_args=f"-extraDriveDir=/media/{VOLS[s]}")
    ready(s)


def unload(s, ns):
    """cid.unload on the decks the layout has: 2 Decks has no deck 3 or 4 in the pack's translators."""
    cid.unload(s, [n for n in ns if FOUR or n <= 2])


def hold_b2(label, timeout=25):
    """SYNC hold on B's empty deck 2: B deck 2, A deck 1, the lines, and the seconds to the deck's load."""
    at = cid.mark("B")
    t0 = time.time()
    cid.press("B", 2)
    try:
        clo.wait_for(lambda: deck("B", 2)["loaded"], timeout=timeout, interval=0.1, label=f"{label}: B deck 2 loads")
        secs = round(time.time() - t0, 1)
    except AssertionError:
        secs = None
    time.sleep(1.6)  # the result line, and the DJ's source back (once the deck holds the track)
    return deck("B", 2), deck("A", 1), cid.logs("B", at), secs


def took_a1(label, d2, a1, lines, back, secs):
    print(f"case {label}:", json.dumps({"secs": secs, "B2": d2, "A1": a1, "log": lines})[:1500], flush=True)
    check(d2["loaded"] and d2["play"] and d2["net"] == a1["net"] and abs(d2["pos"] - a1["pos"]) < 1.0,
          f"{label}: B deck 2 doubles A deck 1, playing, at its position", [d2, a1])
    presses = [l.get("to") for l in lines if l["step"] == "press"]
    src = [l for l in lines if l["step"] == "source"]
    sback = [l.get("to") for l in lines if l["step"] == "source-back"]
    check(presses == ["select-source", "engine"] and [l.get("ok") for l in src] == [True] and sback == [back],
          f"{label}: Engine selected A's drive, then Engine's own press; the source after: {back}", lines)


def setup():
    src_dir, ver = twin.prepare_build_source(ref=None, fetch=False, local=True)
    SRC.append(src_dir)
    print("VERSION", json.dumps({k: ver.get(k) for k in ("commit", "line")}), flush=True)
    twin.ensure_base_artifacts(src_dir, ver, build_suite=True, build_packs=True, build_hook=True)
    twin.setup_network(delay_ms=2.0, jitter_ms=1.1)
    for s in twin.SIDES:
        twin.write_instance_configs(s, "auto", src_dir, ver)
        if not FOUR:  # 2 Decks: no four_deck_waveform, so no copies, and the "2 Decks" view
            ui = twin.WORK / s / "data/enginex/ui"
            (ui / "settings.conf").write_text((ui / "settings.conf").read_text().replace("four_deck_waveform=1\n", "four_deck_waveform=0\n"))
            views = json.loads((ui / "views.json").read_text())
            views["active"] = 2
            (ui / "views.json").write_text(json.dumps(views, indent=2))
        twin.start_namespace_holder(s, src_dir)
    for s in twin.SIDES:
        make_stick(s)
    for s in twin.SIDES:
        clo.start_side_custom(s, src_dir, extra_args=f"-extraDriveDir=/media/{VOLS[s]}")
    twin.both(ready)
    time.sleep(3)
    for s in twin.SIDES:  # each unit adds its own stick's tracks to the stick's library
        n = OWN[s][0]
        for name in TRACKS[s]:
            twin.ev(s, f"root.rtTr('/Client/Librarian/AddToDatabaseAndLoadToDeck{n}').url = {json.dumps('file:///media/' + VOLS[s] + '/' + name)}; 'add'")
            holds(s, n, name)
        cid.unload(s, [n])
    time.sleep(3)


def down():
    for s in twin.SIDES:
        subprocess.run(twin.ns_chroot_cmd(s, f"umount -l /media/{VOLS[s]} 2>/dev/null; true"), check=False)
    loops = [(twin.WORK / f"{v}.loop").read_text().strip() for v in VOLS.values() if (twin.WORK / f"{v}.loop").is_file()]
    twin.cmd_down(argparse.Namespace(clean=True, purge=True), quiet=True)
    for loop in loops:
        subprocess.run(["losetup", "-d", loop], check=False)


def case0():
    # A deck 1 plays xray from B's stick; B's copy of it (slot 1) is that file on B's stick.
    select("A", VOLS["B"], "xray")
    load("A", "xray.wav", 1)
    play("A", 1)
    b1 = holds("B", 1, "xray.wav")
    check(b1["net"] == deck("A", 1)["net"] and "/shadow-v3/" not in b1["net"], "B's copy of A deck 1 is the file on B's own stick", b1)
    check(bool(blocked_copy("B", 1, "xray.wav")), "B's copy of A deck 1 is blocked for A's Instant Double", deck("B", 1))
    own_unblocked("start")


def case1():
    # Symptom 1: B browses A's stick, SYNC hold on empty B deck 2. Its only candidate is its own copy.
    cid.unload("B", [2, 4])
    select("B", VOLS["A"], "papa")
    play("A", 1)
    time.sleep(1.5)
    p, lines = press("B", 2)
    d2, st = deck("B", 2), steps(lines)
    print("case 1:", json.dumps({"B2": d2, "list": p, "log": lines})[:1500], flush=True)
    check(not d2["loaded"], "1: B never doubles its copy (deck 2 stays empty)", d2)
    check(p["show"] and p["target"] == 2 and not p["rows"], "1: B's list opens for deck 2 with no row, as stock with no deck to double", p)
    check(st.get("press", {}).get("to") == "list-without-copies" and st["press"].get("real") == "0", "1: the log says every candidate was a copy", lines)
    check(moving("A", 1), "1: A deck 1 plays on", deck("A", 1))


def case2():
    # Symptom 3 on B: B browses its own stick, SYNC hold on B deck 4. A's real deck 1 is the one real deck:
    # it is taken at once, playing at its live position; B's copy is no row.
    cid.unload("B", [2, 4])
    select("B", VOLS["B"], "xray")
    play("A", 1)
    time.sleep(1.5)
    p, lines = press("B", 4)
    d4, a1, st = deck("B", 4), deck("A", 1), steps(lines)
    print("case 2:", json.dumps({"B4": d4, "A1": a1, "list": p, "log": lines})[:1500], flush=True)
    check(d4["loaded"] and d4["play"] and abs(d4["pos"] - a1["pos"]) < 1.0 and not p["show"], "2: B deck 4 plays at A deck 1's live position", [d4, a1])
    check(st.get("list", {}).get("take") is True and st.get("chosen", {}).get("from", "").startswith("link-")
          and [l for l in lines if l["step"] == "list-deck" and l["copy"] and l["shown"]] == [], "2: the copy is no row; the Link row is taken", lines)


def case3():
    # Symptom 3 on A: SYNC hold on empty A deck 3. B's copy of A deck 1 is blocked, so Engine doubles deck 1 at once.
    cid.unload("B", [2, 4])
    cid.unload("A", [3])
    play("A", 1)
    time.sleep(2.5)
    p, lines = press("A", 3)
    d3, a1, st = deck("A", 3), deck("A", 1), steps(lines)
    print("case 3:", json.dumps({"A3": d3, "A1": a1, "list": p, "log": lines})[:1500], flush=True)
    check(d3["loaded"] and d3["play"] and abs(d3["pos"] - a1["pos"]) < 1.0 and not p["show"], "3: A deck 3 doubles A deck 1 at once, playing", [d3, a1])
    check(st.get("press", {}).get("candidates") == "1" and not any(l["step"] == "press-deck" and l["copy"] for l in lines),
          "3: Engine's one candidate is A deck 1, no copy", lines)


def case4():
    # The playing deck itself: SYNC hold on A deck 1. Its only other holder is its own copy on B: nothing is doubled.
    cid.unload("B", [2, 4])
    cid.unload("A", [3])
    play("A", 1)
    time.sleep(2.5)
    before = deck("A", 1)
    p, lines = press("A", 1)
    after = deck("A", 1)
    print("case 4:", json.dumps({"before": before, "after": after, "list": p, "log": lines})[:1500], flush=True)
    check(after["play"] and after["pos"] > before["pos"] and moving("A", 1), "4: A deck 1 plays on, never doubled from its own copy", [before, after])
    check(not p["rows"], "4: no row: the only other holder is the deck's own copy", p)


def case5():
    # Symptom 4(a): A's Layer B (deck 3) holds the track, deck 1 is empty. The list sees all four decks and
    # B's copy of deck 3 is blocked: Engine doubles deck 3 at once onto deck 1.
    cid.unload("B", [2, 4])
    cid.unload("A", [1, 3])
    time.sleep(2)
    load("A", "yank.wav", 3)
    play("A", 3)
    holds("B", 3, "yank.wav")
    check(bool(blocked_copy("B", 3, "yank.wav")), "5: B's copy of A deck 3 is blocked", deck("B", 3))
    time.sleep(1)
    p, lines = press("A", 1)
    a1, a3 = deck("A", 1), deck("A", 3)
    print("case 5:", json.dumps({"A1": a1, "A3": a3, "list": p, "log": lines})[:1500], flush=True)
    check(a1["loaded"] and a1["play"] and abs(a1["pos"] - a3["pos"]) < 1.0, "5: A deck 1 doubles A's Layer B (deck 3), playing", [a1, a3])
    check(not any(l["step"] == "press-deck" and l["copy"] for l in lines) and steps(lines).get("press", {}).get("candidates") == "1",
          "5: deck 3 is counted, the copy of it is not", lines)


def case6():
    # Several real decks: B deck 2 plays xray from its own stick, A deck 3 plays yank. Engine lists the two real
    # decks (no copy row); the pick of B's deck 2 plays at its position. Then the neighbours.
    cid.unload("A", [1])
    if not deck("A", 3)["net"].endswith("/yank.wav"):
        load("A", "yank.wav", 3)
    select("B", VOLS["B"], "xray")
    load("B", "xray.wav", 2)
    play("B", 2)
    holds("A", 2, "xray.wav")
    play("A", 3)
    time.sleep(2)
    p, lines = press("A", 1)
    rows = sorted((r["local"], r["deck"]) for r in p["rows"])
    print("case 6:", json.dumps({"list": p, "log": lines})[:1500], flush=True)
    check(p["show"] and rows == [(False, 2), (True, 3)], "6: two real decks, Engine's list shows both and no copy", p)
    chosen = choose("A", False, 2)
    time.sleep(2.5)
    a1, b2 = deck("A", 1), deck("B", 2)
    check(chosen == "chosen" and a1["loaded"] and a1["play"] and abs(a1["pos"] - b2["pos"]) < 1.0, "6: the pick of B deck 2 plays at its position", [a1, b2])
    no_copy_master("6")
    own_unblocked("6")
    # The manual MASTER handoff between two real decks (one per unit), and the copies follow.
    twin.ev("B", "root.rtPress('/Engine/Deck2/RequestMaster'); 'm'")
    time.sleep(2)
    m1 = [deck("A", 1)["master"], deck("A", 3)["master"], deck("B", 2)["master"]]
    twin.ev("A", "root.rtPress('/Engine/Deck3/RequestMaster'); 'm'")
    time.sleep(2)
    m2 = [deck("A", 1)["master"], deck("A", 3)["master"], deck("B", 2)["master"]]
    check(m1 == [False, False, True] and m2 == [False, True, False], "MASTER moves between the two units' real decks on request", [m1, m2])
    no_copy_master("MASTER handoff")
    follow = [deck("B", 1)["net"].endswith("/xray.wav"), deck("B", 3)["net"].endswith("/yank.wav"), deck("A", 2)["net"].endswith("/xray.wav")]
    check(all(follow), "the copies follow their source decks", follow)


def case7():
    # Symptom 2 stays stock: no source selected on A. With no copy counted, Engine opens its own empty list.
    cid.unload("B", [2, 4])
    cid.unload("A", [1])
    time.sleep(4)
    twin.ev("A", "const bsc = Planck.librarianController.browserSourceControllerPtr(); bsc.select(bsc.connectedSourceModel().index(-1, 0)); 'x'")
    time.sleep(1.5)
    p, lines = press("A", 1)
    st = steps(lines)
    print("case 7:", json.dumps({"list": p, "log": lines})[:1200], flush=True)
    check(p["show"] and not p["rows"] and not deck("A", 1)["loaded"] and st.get("press", {}).get("to") == "engine"
          and st["press"].get("candidates") == "0", "7: no source selected: Engine's own empty list, nothing loads", [p, lines])
    check(moving("A", 3), "7: A deck 3 plays on", deck("A", 3))


def case8():
    # Round 3 (decks): A deck 1 plays papa from A's own stick, B browses A's stick, SYNC hold on B's empty deck 2.
    # B's view of A deck 1 never filled (registered while A was starting), so it counted for neither B's list nor
    # Engine; B's copy was the only candidate and the list opened empty. B asks for that state again and doubles
    # A deck 1 at once, playing, at its position. (Engine's own press on an unregistered node ends Engine: the case
    # never presses it so, and puts the state back at the end.)
    cid.unload("B", [2, 4])
    cid.unload("A", [3])
    if not deck("A", 1)["net"].endswith("/papa.wav"):
        select("A", VOLS["A"], "papa")
        load("A", "papa.wav", 1)
    play("A", 1)
    holds("B", 1, "papa.wav")
    select("B", VOLS["A"], "papa")
    time.sleep(1.5)
    try:
        # The press follows at once (an eval takes 0.1-0.3 s): the list's own retry comes 1 s after the state emptied.
        v = link_state("B", LINK_DECK1, "break")
        at = cid.mark("B")
        cid.press("B", 2)
        check(v == {"SongAnalyzed": "", "TrackNetworkPath": ""}, "8: B's view of A deck 1 is empty, as on the decks", v)
        time.sleep(2.2)
        p = picker("B")
        time.sleep(1.2)
        lines = cid.logs("B", at)
        d2, a1 = deck("B", 2), deck("A", 1)
        print("case 8:", json.dumps({"B2": d2, "A1": a1, "list": p, "log": lines})[:1500], flush=True)
        check(d2["loaded"] and d2["play"] and d2["net"] == a1["net"] and abs(d2["pos"] - a1["pos"]) < 1.0 and not p["show"],
              "8: B deck 2 doubles A deck 1 at once, playing, at its position", [d2, a1, p])
        presses = [l.get("to") for l in lines if l["step"] == "press"]
        check(presses == ["refill", "engine"] and any(l["step"] == "press-deck" and l["unfilled"] for l in lines),
              "8: B asked for A deck 1's state again, then gave the press to Engine", lines)
        check(moving("A", 1), "8: A deck 1 plays on", deck("A", 1))
        # Without a press: the list's retriever asks for an empty state again by itself (first after 1 s).
        close("B")
        link_state("B", LINK_DECK1, "break")
        time.sleep(3.5)
        v = link_state("B", LINK_DECK1, "read")
        check(all(v.get(k, "").startswith("{") for k in ("SongAnalyzed", "TrackNetworkPath")), "8: an empty Link state is asked for again by itself", v)
    finally:
        link_state("B", LINK_DECK1, "repair")
        time.sleep(1.0)


def case9():
    # Round 4 (maintainer): no need to pick the other unit's drive first. A deck 1 plays papa from A's stick; B
    # browses its own stick, then nothing: a SYNC hold on B's empty deck 2 has Engine's own source selection take
    # A's stick, then Engine doubles A deck 1 at once, playing. B's own stick is the source again afterwards.
    second = 3 if FOUR else 2  # A's other deck: Layer B in 4 Decks, its second deck in 2 Decks
    unload("B", [2, 4])
    unload("A", [second])
    if not deck("A", 1)["net"].endswith("/papa.wav"):
        select("A", VOLS["A"], "papa")
        load("A", "papa.wav", 1)
    play("A", 1)
    if FOUR:
        holds("B", 1, "papa.wav")
    select("B", VOLS["B"], "xray")
    own = source_now("B")
    d2, a1, lines, secs = hold_b2("9a")
    took_a1("9a", d2, a1, lines, "back", secs)
    check(source_is("B", own), "9a: B's own stick is its browse source again", [own, source_now("B")])
    # Nothing selected on B: the drive stays the source afterwards (selecting none is not stock's way back).
    close("B")
    unload("B", [2])
    time.sleep(1.5)
    no_source("B")
    play("A", 1)
    d2, a1, lines, secs = hold_b2("9b")
    took_a1("9b", d2, a1, lines, "kept", secs)
    check(source_now("B").endswith("/" + VOLS["A"]), "9b: A's stick stays B's browse source", source_now("B"))
    # Several real decks of A on its stick: Engine's list with both, no copy row, nothing loads before a pick.
    close("B")
    unload("B", [2])
    select("A", VOLS["A"], "quebec")
    load("A", "quebec.wav", second)
    play("A", second)
    play("A", 1)
    if FOUR:
        holds("B", 3, "quebec.wav")
    select("B", VOLS["B"], "xray")
    at = cid.mark("B")
    cid.press("B", 2)
    time.sleep(4.5)
    p = picker("B")
    rows = sorted((r["local"], r["deck"]) for r in p["rows"])
    lines = cid.logs("B", at)
    print("case 9c:", json.dumps({"list": p, "log": lines})[:1500], flush=True)
    check(p["show"] and rows == [(False, 1), (False, second)] and not deck("B", 2)["loaded"],
          "9c: two real decks of A: Engine's list with both and no copy, nothing loads", [p, rows])
    close("B")
    time.sleep(9)
    check(source_is("B", own) and [l.get("to") for l in cid.logs("B", at) if l["step"] == "source-back"] == ["back"],
          "9c: B's own stick is the source again once the list closed", [source_now("B"), own])
    unload("A", [second])


def case9d():
    # The maintainer's addition: B's Engine has just started and Source was never opened there; A's drive and
    # library never loaded on B. A SYNC hold on B's empty deck 2 still doubles A deck 1, playing.
    unload("B", [2, 4])
    play("A", 1)
    restart_side("B")
    time.sleep(2)
    before = source_now("B")
    d2, a1, lines, secs = hold_b2("9d", timeout=40)
    took_a1("9d", d2, a1, lines, "back" if before else "kept", secs)
    print("9d: seconds from the press to B deck 2 loaded:", secs, "source before:", bool(before), flush=True)
    check(secs is not None, "9d: B deck 2 loads after a fresh start, Source never opened", secs)


def case9e():
    # Nothing on any unit qualifies (A's decks empty, B browses nothing): Engine's own empty list, no source switch.
    unload("A", [1, 3] if FOUR else [1, 2])
    unload("B", [2, 4])
    time.sleep(4)
    no_source("B")
    p, lines = press("B", 2)
    st = steps(lines)
    print("case 9e:", json.dumps({"list": p, "log": lines})[:1000], flush=True)
    check(p["show"] and not p["rows"] and not deck("B", 2)["loaded"] and st.get("press", {}).get("to") == "engine"
          and not any(l["step"] in ("source", "source-back") for l in lines), "9e: nothing qualifies: Engine's own empty list, no switch",
          [p, lines])


def case_two_deck():
    # Round 5 (maintainer): 2 Decks goes through the pack too. With A's drive already selected on B a SYNC hold
    # doubles A deck 1 at once, as stock does: Engine's own press, no switch, the press logged as in 4 Decks.
    unload("B", [2])
    unload("A", [2])
    if not deck("A", 1)["net"].endswith("/papa.wav"):
        select("A", VOLS["A"], "papa")
        load("A", "papa.wav", 1)
    play("A", 1)
    select("B", VOLS["A"], "papa")
    a_src = source_now("B")
    d2, a1, lines, secs = hold_b2("2d")
    print("case 2d, A's drive selected:", json.dumps({"secs": secs, "B2": d2, "A1": a1, "log": lines})[:900], flush=True)
    check(d2["loaded"] and d2["play"] and d2["net"] == a1["net"] and abs(d2["pos"] - a1["pos"]) < 1.0 and source_now("B") == a_src,
          "2d: with A's drive selected, A deck 1 is doubled at once, playing, at its position", [d2, a1])
    check([l.get("to") for l in lines if l["step"] == "press"] == ["engine"] and steps(lines).get("result", {}).get("playing") is True
          and not any(l["step"] in ("source", "source-back") for l in lines), "2d: logged: Engine's own press, no switch", lines)


def case_two_deck_own():
    # This unit's own deck keeps stock's local rule: B deck 1 plays xray from B's stick and A plays nothing; a SYNC
    # hold on B's empty deck 2 doubles B deck 1 at once, with no switch.
    unload("A", [1, 2])
    unload("B", [2])
    select("B", VOLS["B"], "xray")
    if not deck("B", 1)["net"].endswith("/xray.wav"):
        load("B", "xray.wav", 1)
    play("B", 1)
    time.sleep(1.5)
    own = source_now("B")
    d2, _, lines, secs = hold_b2("2o")
    b1 = deck("B", 1)
    print("case 2o, B's own deck:", json.dumps({"secs": secs, "B2": d2, "B1": b1, "log": lines})[:900], flush=True)
    check(d2["loaded"] and d2["play"] and d2["net"] == b1["net"] and abs(d2["pos"] - b1["pos"]) < 1.0 and source_now("B") == own,
          "2o: B's own deck 1 is doubled at once, playing, at its position, the source unchanged", [d2, b1])
    check([l.get("to") for l in lines if l["step"] == "press"] == ["engine"] and not any(l["step"] in ("source", "source-back") for l in lines),
          "2o: logged: Engine's own press, no switch", lines)
    unload("B", [1, 2])


def cases():
    run = (("0", case0), ("1", case1), ("2", case2), ("3", case3), ("4", case4), ("5", case5), ("6", case6), ("7", case7),
           ("8", case8), ("9", case9), ("9d", case9d), ("9e", case9e))
    two = (("2d", case_two_deck), ("9", case9), ("9d", case9d), ("9e", case9e), ("2o", case_two_deck_own))
    for name, fn in (run if FOUR else two):
        try:
            fn()
        except Exception as e:  # recorded, and the next case starts from its own state
            check(False, f"{name}: ran to the end", repr(e)[:400])
        for s in twin.SIDES:
            try:
                close(s)
                browser_off(s)
            except Exception:
                pass
    long = [l for s in twin.SIDES for l in re.findall(r"EngineX instant-double [^\[]*", (twin.WORK / s / "logs/engine.log").read_text(errors="replace"))
            if len(l.rstrip()) > 110]
    check(not long, "every Instant Double log line is at most 110 characters", long[:3])


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--keep", action="store_true", help="leave the twin up")
    ap.add_argument("--two-deck", action="store_true", help="the 2-deck layout (round 5; no copies there)")
    args = ap.parse_args()
    global FOUR
    FOUR = not args.two_deck
    if not os.environ.get("SHADOW_TWIN_WORK"):
        raise SystemExit("set SHADOW_TWIN_WORK to a fresh work directory")
    try:
        setup()
        cases()
    finally:
        if not args.keep:
            down()
    if FAILS:
        print(f"INSTANT DOUBLE STICKS TWIN FAIL ({len(FAILS)}): " + "; ".join(FAILS), flush=True)
        sys.exit(1)
    print("INSTANT DOUBLE STICKS TWIN PASS", flush=True)


if __name__ == "__main__":
    main()
