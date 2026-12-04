#!/usr/bin/env python3
"""Engine and a dropped Link (crash-1130): two units in 4 Decks with copies, both real decks playing, and the
Link between them dropped. On 11-30 the right SC5000's cable dropped (a USB drive plugged into it), the left logged a
burst of "Disconnecting stream to:" 4 s later and crashed (SEGV) 7 s after that. Each round drops the Link (mode
b-cable is that case: B's cable and address go with no goodbye while A keeps its carrier; the others are one way or
both ways, broadcast only, A's cable or address), watches both Engines for an exit, then brings the Link back and puts
the decks back. Once a second it samples, on each side, the Instant Double list's Link state (the JsonRetrievers of
every remote deck): how many hold a registered node, how many of those read empty, and how many times they asked for
their node again (scRefills, id-1130 round 3). Each ROUND line also counts the stock cascade on each unit (gRPC
listener that could not rebind, ETIMEDOUT saves, SQLITE_IOERR) and says whether its screen still answers.

  SHADOW_TWIN_WORK=/var/tmp/<fresh> python3 -I tools/shadow-twin/check_link_drop.py up
  SHADOW_TWIN_WORK=... python3 -I tools/shadow-twin/check_link_drop.py rounds --modes b-cable --holds 3 --dhcp 2 \\
      --after 20 --rounds 6 --fresh [--throttle 0.6]
  SHADOW_TWIN_WORK=... python3 -I tools/shadow-twin/check_link_drop.py restart [--hook-disable a,b] [--stock-retriever]
  SHADOW_TWIN_WORK=... python3 -I tools/shadow-twin/check_link_drop.py down
Run each under the host's sandbox lock (enginex-run sandbox -- ...). "rounds" exits 1 when an Engine exited; an
Engine core lands in the unit's overlay (upper/core.<pid>) when the host's core_pattern is a file name.
"""

import argparse
import json
import os
import re
import shutil
import subprocess
import sys
import threading
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import twin  # noqa: E402
import check_instant_double as cid  # noqa: E402
import check_instant_double_sticks as ids  # noqa: E402
import check_link_ondemand as clo  # noqa: E402

NETEM = "netem delay 2.0ms 1.1ms distribution paretonormal"
RETRIEVER = "Skins/Embedded/Views/RemoteDeckPicker/JsonRetriever.qml"
# Each unit plays from the other unit's stick (Link streams), so each unit's copy of the other's deck is the file on
# its own stick; "own": each plays from its own stick and the copies come from stream-sync (shadow-v3).
PLAYS = {"net": (("A", "STICKB", "xray.wav", 1), ("B", "STICKA", "papa.wav", 2)),
         "own": (("A", "STICKA", "papa.wav", 1), ("B", "STICKB", "yank.wav", 2))}
SAMPLE = """(() => { const rs = [], seen = [], walk = (it, depth) => {
    if (!it || depth > 60) return
    if (it.itemData && it.globalIndex !== undefined && it.itemData.targetDeck === undefined && seen.indexOf(it.itemData) < 0) {
      seen.push(it.itemData)
      for (const r of it.itemData.children || []) if (r.pRemoteStateAdapterRegister !== undefined) rs.push(r)
    }
    for (const c of it.children || []) walk(c, depth + 1)
    if (it.contentItem && (it.children || []).indexOf(it.contentItem) < 0) walk(it.contentItem, depth + 1)
  }
  walk(root.parent || root, 0)
  let reg = 0, empty = 0, refills = 0
  const uu = {}, what = {}
  for (const r of rs) {
    if (r.pRemoteProperty) { reg++; if (r.value === "") { empty++; const k = String(r.path).replace(/^.*\\//, ""); what[k] = (what[k] || 0) + 1 } }
    refills += r.scRefills || 0
    uu[String(r.remoteUuid).slice(0, 8)] = 1
  }
  let hosts = -1
  try { hosts = PlanckGUI.getHostModel().rowCount() } catch (e) {}
  return JSON.stringify({n: rs.length, reg: reg, empty: empty, refills: refills, uuids: Object.keys(uu), hosts: hosts, what: what})
})()"""


def side_args(s):
    return f"-extraDriveDir=/media/{ids.VOLS[s]}"


def children(pid):
    out = []
    for t in Path(f"/proc/{pid}/task").glob("*/children"):
        try:
            out += [int(c) for c in t.read_text().split()]
        except OSError:
            pass
    return out


def engine_pid(s):
    """The Engine process of side s (a descendant of the nsenter wrapper in engine.pid), or 0."""
    try:
        todo = [int((twin.WORK / s / "engine.pid").read_text().strip())]
    except (OSError, ValueError):
        return 0
    while todo:
        p = todo.pop()
        try:
            if Path(f"/proc/{p}/exe").resolve().name == "Engine":
                return p
        except OSError:
            pass
        todo += children(p)
    return 0


def alive(s):
    return clo._engine_pid_alive(twin.WORK / s)


def log_text(s):
    return (twin.WORK / s / "logs/engine.log").read_text(errors="replace")


def allow_core(s):
    """Let side s's Engine leave a core (core_pattern is "core": it lands in the Engine's working directory)."""
    p = engine_pid(s)
    if p:
        subprocess.run(["prlimit", "--pid", str(p), "--core=unlimited:unlimited"], check=False)
        try:
            return f"{p} cwd={os.readlink(f'/proc/{p}/cwd')}"
        except OSError:
            pass
    return p


def sample(s):
    if not alive(s):
        return {"dead": True}
    try:
        return twin.evj(s, SAMPLE, name="sample", timeout=4.0)
    except Exception as e:  # an eval can time out while Engine is busy
        return {"err": repr(e)[:80]}


def sysnet(s):
    return twin.WORK / s / "root/sys/class/net/eth0"


def fake_sysfs(s):
    """Engine's interface monitor reads /sys/class/net, and the twin shows it the host's (no eth0): give each unit
    its own eth0 and lo there (in its mount namespace), as the #336 lane did, so the stock gRPC server binds eth0."""
    ns = twin.SIDE_CFG[s]["netns"]
    mac = subprocess.run(["ip", "-n", ns, "-o", "link", "show", "eth0"], capture_output=True, text=True).stdout
    mac = re.search(r"link/ether ([0-9a-f:]{17})", mac).group(1)
    idx = subprocess.run(["ip", "netns", "exec", ns, "cat", "/sys/class/net/eth0/ifindex"], capture_output=True, text=True).stdout.strip() or "2"
    files = {"eth0": {"type": "1", "flags": "0x1003", "carrier": "1", "operstate": "up", "address": mac, "mtu": "1500",
                      "speed": "1000", "duplex": "full", "ifindex": idx, "iflink": idx, "carrier_changes": "0", "dormant": "0",
                      "addr_len": "6", "tx_queue_len": "1000", "dev_id": "0x0", "broadcast": "ff:ff:ff:ff:ff:ff"},
             "lo": {"type": "772", "flags": "0x9", "carrier": "1", "operstate": "unknown", "address": "00:00:00:00:00:00",
                    "mtu": "65536", "ifindex": "1", "iflink": "1"}}
    script = f'R="{twin.WORK / s / "root"}"; mountpoint -q "$R/sys/class/net/eth0" 2>/dev/null || mountpoint -q "$R/sys/class/net" || mount -t tmpfs tmpfs "$R/sys/class/net"; '
    for dev, kv in files.items():
        script += f'mkdir -p "$R/sys/class/net/{dev}"; '
        script += "".join(f'printf "%s\\n" "{v}" > "$R/sys/class/net/{dev}/{k}"; ' for k, v in kv.items())
    subprocess.run(["nsenter", "-t", str(twin.init_pid_of(s)), "-m", "--", "sh", "-c", script], check=True)


def set_carrier(s, on):
    script = (f'D="{sysnet(s)}"; printf "%s\\n" {"1" if on else "0"} > "$D/carrier"; printf "%s\\n" {"up" if on else "down"} > "$D/operstate"; '
              f'n=$(cat "$D/carrier_changes"); printf "%s\\n" $((n + 1)) > "$D/carrier_changes"')
    subprocess.run(["nsenter", "-t", str(twin.init_pid_of(s)), "-m", "--", "sh", "-c", script], check=False,
                   stderr=subprocess.DEVNULL)


DHCP_DELAY = [2.0]


def link(mode, up):
    """Drop (up=False) or restore the Link: "both"/"a-out"/"b-out" lose every packet leaving that side
    (netem loss 100 %), "down" pulls the cable (the veth goes down on both ends). "cable" is A's cable as Engine and
    connman see it: A's carrier goes (its sysfs eth0, after fake_sysfs) and its address is flushed; when the carrier
    comes back the address follows DHCP_DELAY seconds later."""
    ns = {s: twin.SIDE_CFG[s]["netns"] for s in twin.SIDES}
    if mode == "b-cable":  # the 11-30 deck: B's cable drops behind a switch (A keeps its carrier), B's address goes
        b, a = twin.SIDE_CFG["B"]["ip"], twin.SIDE_CFG["B"]["peer_ip"]  # with no goodbye, and comes back by DHCP
        if not up:
            for s in twin.SIDES:
                twin.sh(f"tc -n {ns[s]} qdisc change dev eth0 root {NETEM} loss 100%")
            twin.sh(f"ip -n {ns['B']} addr flush dev eth0", check=False)
            return
        for s in twin.SIDES:
            twin.sh(f"tc -n {ns[s]} qdisc change dev eth0 root {NETEM}")

        def b_lease():
            twin.sh(f"ip -n {ns['B']} addr add {b}/24 brd 192.168.100.255 dev eth0", check=False)
            twin.sh(f"ip -n {ns['B']} route replace default via {a} dev eth0", check=False)
            print(f"  (B's address back {DHCP_DELAY[0]} s after its carrier)", flush=True)
        threading.Timer(DHCP_DELAY[0], b_lease).start()
        return
    if mode == "cable":
        a, b = twin.SIDE_CFG["A"]["ip"], twin.SIDE_CFG["A"]["peer_ip"]
        if not up:
            set_carrier("A", False)
            twin.sh(f"ip -n {ns['A']} link set eth0 down")
            twin.sh(f"ip -n {ns['A']} addr flush dev eth0", check=False)
            return
        twin.sh(f"ip -n {ns['A']} link set eth0 up")
        set_carrier("A", True)

        def lease():
            twin.sh(f"ip -n {ns['A']} addr add {a}/24 brd 192.168.100.255 dev eth0", check=False)
            twin.sh(f"ip -n {ns['A']} route replace default via {b} dev eth0", check=False)
            print(f"  (A's address back {DHCP_DELAY[0]} s after its carrier)", flush=True)
        threading.Timer(DHCP_DELAY[0], lease).start()
        return
    if mode in ("a-bcast", "b-bcast", "bcast"):  # only broadcast and multicast leaving that side are lost (discovery,
        for s in {"a-bcast": "A", "b-bcast": "B", "bcast": "AB"}[mode]:  # beacons); unicast still goes both ways
            if up:
                twin.sh(f"ip netns exec {ns[s]} iptables -F OUTPUT", check=False)
                continue
            for dst in ("192.168.100.255", "255.255.255.255", "224.0.0.0/4"):
                twin.sh(f"ip netns exec {ns[s]} iptables -I OUTPUT -d {dst} -j DROP")
        return
    if mode in ("a-readdr", "a-newip"):  # A's own address goes (a lost lease), or moves to another one (a new lease)
        a, b = twin.SIDE_CFG["A"]["ip"], twin.SIDE_CFG["A"]["peer_ip"]
        new = a.rsplit(".", 1)[0] + ".11"
        if not up:
            twin.sh(f"ip -n {ns['A']} addr del {a}/24 dev eth0")
            if mode == "a-newip":
                twin.sh(f"ip -n {ns['A']} addr add {new}/24 brd 192.168.100.255 dev eth0")
                twin.sh(f"ip -n {ns['A']} route replace default via {b} dev eth0", check=False)
        else:
            twin.sh(f"ip -n {ns['A']} addr del {new}/24 dev eth0", check=False)
            twin.sh(f"ip -n {ns['A']} addr add {a}/24 brd 192.168.100.255 dev eth0", check=False)
            twin.sh(f"ip -n {ns['A']} route replace default via {b} dev eth0", check=False)
        return
    if mode == "down":
        twin.sh(f"ip -n {ns['A']} link set eth0 {'up' if up else 'down'}")
        if up:
            time.sleep(0.5)
            for s in twin.SIDES:
                twin.sh(f"ip -n {ns[s]} route replace default via {twin.SIDE_CFG[s]['peer_ip']} dev eth0", check=False)
        return
    for s in {"both": "AB", "a-out": "A", "b-out": "B"}[mode]:
        twin.sh(f"tc -n {ns[s]} qdisc change dev eth0 root {NETEM}{'' if up else ' loss 100%'}")


def restore_link():
    link("a-newip", up=True)
    link("bcast", up=True)
    b, a = twin.SIDE_CFG["B"]["ip"], twin.SIDE_CFG["B"]["peer_ip"]
    twin.sh(f"ip -n {twin.SIDE_CFG['B']['netns']} addr add {b}/24 brd 192.168.100.255 dev eth0 2>/dev/null", check=False)
    for s in twin.SIDES:
        ns = twin.SIDE_CFG[s]["netns"]
        twin.sh(f"ip -n {ns} link set eth0 up", check=False)
        set_carrier(s, True)  # a no-op without fake_sysfs (the host's /sys/class/net is read-only there)
        twin.sh(f"tc -n {ns} qdisc replace dev eth0 root {NETEM}", check=False)
    time.sleep(0.5)
    for s in twin.SIDES:
        twin.sh(f"ip -n {twin.SIDE_CFG[s]['netns']} route replace default via {twin.SIDE_CFG[s]['peer_ip']} dev eth0", check=False)


def src_dir():
    return twin.prepare_build_source(ref=None, fetch=False, local=True)


def start(s, src):
    clo.start_side_custom(s, src, extra_args=side_args(s))


def tree(pid):
    out, todo = [], [pid]
    while todo:
        p = todo.pop()
        out.append(p)
        todo += children(p)
    return out


def stop(s):
    """Stop side s's Engine and stream-sync (each with its nsenter wrapper); the namespace holder stays."""
    pids = []
    for f in ("engine.pid", "sync.pid"):
        pf = twin.WORK / s / f
        if pf.is_file():
            pids += tree(int(pf.read_text().strip()))
    for sig in ("-TERM", "-KILL"):
        for p in reversed(pids):
            subprocess.run(["kill", sig, str(p)], check=False, stderr=subprocess.DEVNULL)
        for _ in range(50):
            if not any(Path(f"/proc/{p}").exists() and clo._proc_stat_is_alive(Path(f"/proc/{p}/stat").read_text(errors="replace"))
                       for p in pids if Path(f"/proc/{p}/stat").exists()):
                break
            time.sleep(0.2)
    time.sleep(0.5)


def cores(s):
    """Cores Engine left: its working directory is in the chroot ("/" is the overlay's upper dir on the host)."""
    found = []
    for d in ("upper", "upper/usr/Engine", "tmp", "data"):
        found += [c for c in (twin.WORK / s / d).glob("core*") if c.is_file() and c.stat().st_size > 1 << 20]
    return [f"{c} {c.stat().st_size}" for c in found]


def keep_log(s, tag):
    """Engine's log is rewritten on every start: keep the old one."""
    lp = twin.WORK / s / "logs/engine.log"
    if lp.is_file() and lp.stat().st_size:
        shutil.copy2(lp, twin.WORK / s / f"logs/engine-{tag}-{int(time.time())}.log")


THROTTLE = [""]


def throttle(s):
    """Deck speed: cap side s's Engine and its children (OfflineAnalyzer) at THROTTLE CPUs (cgroup v2 cpu.max)."""
    if not THROTTLE[0] or not engine_pid(s):
        return
    cg = Path(f"/sys/fs/cgroup/crash1130-{s.lower()}")
    cg.mkdir(exist_ok=True)
    (cg / "cpu.max").write_text(f"{int(float(THROTTLE[0]) * 100000)} 100000\n")
    for p in tree(engine_pid(s)):
        try:
            (cg / "cgroup.procs").write_text(f"{p}\n")
        except OSError:
            pass


def restart(s, src, tag="restart"):
    stop(s)
    keep_log(s, tag)
    start(s, src)
    clo.wait_ui_pack_ready(s)
    allow_core(s)
    throttle(s)


def dismiss(s):
    """Close what the lost Link opened (the browser when the selected source was on the other unit, its dialogs), as
    the DJ does: copies load only while neither is open (scShadowLoad)."""
    try:
        twin.evj(s, twin.BOOTSTRAP_JS, name="dismiss", timeout=6.0)
        ids.close(s)
        ids.browser_off(s)
    except Exception as e:
        print("DISMISS-ERROR", s, repr(e)[:200], flush=True)


def scenario(kind, timeout=60):
    """Both real decks play; each unit's copy of the other's deck holds that deck's file."""
    for s in twin.SIDES:
        dismiss(s)
    for s, vol, name, n in PLAYS[kind]:
        d = ids.deck(s, n)
        if not (d["loaded"] and d["net"].endswith("/" + name)):
            ids.select(s, vol, name.split(".")[0])
            ids.load(s, name, n)
        if not ids.deck(s, n)["play"]:
            ids.play(s, n, 0.05)
    other = {"A": "B", "B": "A"}
    for s, vol, name, n in PLAYS[kind]:
        o = other[s]
        copy = lambda: (d := ids.deck(o, n))["loaded"] and d["an"] and d["net"].endswith("/" + name) and d  # noqa: E731
        try:
            clo.wait_for(copy, timeout=20, interval=0.5, label=f"{o}'s copy of {s} deck {n}")
            continue
        except AssertionError:
            pass
        # After a dropped Link the copy stays unloaded (its slot keeps the path): load the source deck again.
        print("COPY-NOT-BACK", json.dumps({"copy": o, "slot": n, "state": ids.deck(o, n)}), flush=True)
        cid.unload(s, [n])
        ids.select(s, vol, name.split(".")[0])
        ids.load(s, name, n)
        ids.play(s, n, 0.05)
        clo.wait_for(copy, timeout=timeout, interval=0.5, label=f"{o}'s copy of {s} deck {n} after a reload")
    for s, vol, name, n in PLAYS[kind]:
        if not ids.deck(s, n)["play"]:  # a track that played to its end
            ids.play(s, n, 0.05)


def relinked(timeout):
    """Both sides see the other unit again and every registered Link node of theirs has a value."""
    t0, last = time.time(), {}
    while time.time() - t0 < timeout:
        last = {s: sample(s) for s in twin.SIDES}
        if all(v.get("reg", 0) > 0 and v.get("empty", 1) == 0 for v in last.values()):
            return round(time.time() - t0, 1), last
        time.sleep(1.0)
    return None, last


def cmd_up(args):
    src, ver = src_dir()
    print("VERSION", json.dumps({k: ver.get(k) for k in ("commit", "line")}), flush=True)
    twin.ensure_base_artifacts(src, ver, build_suite=True, build_packs=True, build_hook=True)
    twin.setup_network(delay_ms=2.0, jitter_ms=1.1)
    for s in twin.SIDES:
        twin.write_instance_configs(s, "auto", src, ver)
        twin.start_namespace_holder(s, src)
    for s in twin.SIDES:
        ids.make_stick(s)
    for s in twin.SIDES:
        start(s, src)
    twin.both(clo.wait_ui_pack_ready)
    time.sleep(3)
    for s in twin.SIDES:  # each unit adds its own stick's tracks to the stick's library
        n = ids.OWN[s][0]
        for name in ids.TRACKS[s]:
            twin.ev(s, f"root.rtTr('/Client/Librarian/AddToDatabaseAndLoadToDeck{n}').url = {json.dumps('file:///media/' + ids.VOLS[s] + '/' + name)}; 'add'")
            ids.holds(s, n, name)
        cid.unload(s, [n])
    for s in twin.SIDES:
        print(s, "engine", allow_core(s), flush=True)
    print("UP", flush=True)


def cmd_restart(args):
    """Restart both units with a bisect variant: hook features off (hook-disable.conf, read once per process) and/or
    the stock JsonRetriever (the pack's copy removed, so the hook leaves stock's in place)."""
    src, ver = src_dir()
    for s in twin.SIDES:
        conf = twin.WORK / s / "data/enginex/hook-disable.conf"
        if args.hook_disable:
            conf.write_text("\n".join(x for x in args.hook_disable.split(",") if x) + "\n")
        else:
            conf.unlink(missing_ok=True)
        own = twin.WORK / s / "data/enginex/ui/packs/en" / RETRIEVER
        keep = twin.WORK / "packs/en" / RETRIEVER
        if args.stock_retriever:
            own.unlink(missing_ok=True)
        elif keep.is_file():
            shutil.copy2(keep, own)
        for cache in ("data/AppDataUser/AIR Music Technology/Engine/.cache/qml", "data/enginex/ui/qml-cache"):
            shutil.rmtree(twin.WORK / s / cache, ignore_errors=True)
    for s in twin.SIDES:
        stop(s)
        keep_log(s, "variant")
    restore_link()
    if args.fake_sysfs:
        for s in twin.SIDES:
            fake_sysfs(s)
    for s in twin.SIDES:
        start(s, src)
    twin.both(clo.wait_ui_pack_ready)
    time.sleep(5)
    for s in twin.SIDES:
        ss = subprocess.run(["ip", "netns", "exec", twin.SIDE_CFG[s]["netns"], "ss", "-ltnH"], capture_output=True, text=True).stdout
        print(s, "listening:", " ".join(sorted({ln.split()[3] for ln in ss.splitlines() if len(ln.split()) > 3})), flush=True)
    for s in twin.SIDES:
        feats = (twin.WORK / s / "run/enginex/hook-features")
        print(s, "engine", allow_core(s), "hook-features:", feats.read_text().strip().replace("\n", " | ")[:300] if feats.is_file() else "?",
              "retriever:", "pack" if (twin.WORK / s / "data/enginex/ui/packs/en" / RETRIEVER).is_file() else "stock", flush=True)
    print("RESTARTED", flush=True)


def one_round(i, mode, hold, after, kind, src):
    scenario(kind)
    time.sleep(2.0)
    before = {s: sample(s) for s in twin.SIDES}
    marks = {s: len(log_text(s)) for s in twin.SIDES}
    timeline, died, disc = [], {}, {}
    t0 = time.time()
    link(mode, up=False)
    up_at = None
    while True:
        t = time.time() - t0
        if up_at is None and t >= hold:
            link(mode, up=True)
            up_at = t
        if up_at is not None and t >= hold + after:
            break
        for s in twin.SIDES:
            if s not in died and not alive(s):
                died[s] = round(t, 1)
            if s not in disc and "Disconnecting stream to" in log_text(s)[marks[s]:]:
                disc[s] = round(t, 1)
        if int(t) >= len(timeline):
            timeline.append((int(t), {s: sample(s) for s in twin.SIDES}))
        if len(died) == 2:
            break
        time.sleep(0.15)
    crash, stock = {}, {}
    for s in died:
        tail = log_text(s)[marks[s]:]
        crash[s] = [ln[:200] for ln in tail.splitlines() if re.search(r"Crash|SEGV|SOFT RESET|Segmentation|Disconnecting stream|SSO provider", ln)][-12:]
    for s in twin.SIDES:  # the stock cascade: the gRPC listener that cannot rebind, Link calls that time out, a frozen screen
        tail = log_text(s)[marks[s]:]
        stock[s] = {"grpc-fail": tail.count("Failed to start gRPC server"), "etimedout": tail.count("EErrorCode: 110"),
                    "ioerr": tail.count("SQLITE_IOERR"), "answers": "err" not in sample(s)}
    res = {"round": i, "mode": mode, "hold": hold, "kind": kind, "died": died, "disconnect": disc, "stock": stock,
           "before": before, "crash": crash}
    print("ROUND", json.dumps(res), flush=True)
    for t, smp in timeline:
        print(f"  t={t:>3}s", " ".join(f"{s}:{json.dumps(v, separators=(',', ':'))}" for s, v in smp.items()), flush=True)
    for s in died:
        print(f"  {s} died at {died[s]}s; log lines:", flush=True)
        for ln in crash[s]:
            print("   ", ln, flush=True)
        print(f"  {s} cores:", cores(s), flush=True)
    restore_link()
    for s in died:
        restart(s, src, tag=f"crash-r{i}")
    t, last = relinked(90)
    print(f"  relinked after {t}s" if t is not None else f"  NOT relinked in 90 s: {json.dumps(last)}", flush=True)
    return died


def cmd_rounds(args):
    DHCP_DELAY[0] = args.dhcp
    THROTTLE[0] = args.throttle
    src, _ = src_dir()
    crashes, total = [], 0
    for mode in args.modes.split(","):
        for hold in [float(h) for h in args.holds.split(",")]:
            for r in range(args.rounds):
                total += 1
                try:
                    if args.fresh:  # each round from freshly started Engines: a dropped Link leaves stock state behind
                        restore_link()
                        twin.both(lambda s: restart(s, src, tag=f"fresh-r{total}"))
                    died = one_round(total, mode, hold, args.after, args.kind, src)
                except Exception as e:
                    print("ROUND-ERROR", total, mode, hold, repr(e)[:400], flush=True)
                    restore_link()
                    for s in twin.SIDES:
                        if not alive(s):
                            restart(s, src, tag=f"err-r{total}")
                    continue
                if died:
                    crashes.append((total, mode, hold, died))
    print(f"SUMMARY rounds={total} crashed={len(crashes)} " + json.dumps(crashes), flush=True)
    sys.exit(1 if crashes else 0)


def cmd_down(args):
    restore_link()
    ids.down()
    print("DOWN", flush=True)


def main():
    if not os.environ.get("SHADOW_TWIN_WORK"):
        raise SystemExit("set SHADOW_TWIN_WORK to a fresh work directory")
    ap = argparse.ArgumentParser()
    sub = ap.add_subparsers(dest="cmd", required=True)
    sub.add_parser("up").set_defaults(func=cmd_up)
    p = sub.add_parser("restart")
    p.add_argument("--hook-disable", default="", help="comma list for hook-disable.conf on both units")
    p.add_argument("--stock-retriever", action="store_true", help="stock JsonRetriever.qml (no round-3 re-registration)")
    p.add_argument("--fake-sysfs", action="store_true", help="give each unit its own /sys/class/net/eth0 (needed by mode cable)")
    p.set_defaults(func=cmd_restart)
    p = sub.add_parser("rounds")
    p.add_argument("--modes", default="both", help="comma list of both, a-out, b-out, down, a-readdr, a-newip, a-bcast, b-bcast, bcast, cable, b-cable")
    p.add_argument("--holds", default="25", help="comma list: seconds the Link stays dropped")
    p.add_argument("--after", type=float, default=12.0, help="seconds watched after the Link is back")
    p.add_argument("--rounds", type=int, default=3)
    p.add_argument("--kind", choices=tuple(PLAYS), default="net")
    p.add_argument("--dhcp", type=float, default=2.0, help="mode cable: seconds from carrier back to address back")
    p.add_argument("--fresh", action="store_true", help="restart both units before each round")
    p.add_argument("--throttle", default="", help="CPUs each unit's Engine may use after a restart (deck speed), e.g. 0.6")
    p.set_defaults(func=cmd_rounds)
    sub.add_parser("down").set_defaults(func=cmd_down)
    args = ap.parse_args()
    args.func(args)


if __name__ == "__main__":
    main()
