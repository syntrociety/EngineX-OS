#!/usr/bin/env python3
"""Covers of a rekordbox stick read directly, on its own Engine and over Engine Link (2026-11-29).

Unit A holds a stick (a loop image: vfat, exfat or hfsplus) with a rekordbox export and no Engine Library/Artwork files;
rb-bridge --mount-path builds its library (hash-only covers and the browse table). Engine A browses it; Engine B browses it
over Engine Link. Each row's cover URL is loaded through Engine's own image provider (a QML Image) and counted as shown
when it decodes. Nothing may be written to the stick's Artwork folder. With --strace, A's Engine is traced from the host
for its cover file calls, by thread name.

    SHADOW_TWIN_WORK=/var/tmp/<fresh> flock /var/lock/enginex-heavy.lock python3 tools/shadow-twin/check_link_covers.py \
        --fs vfat --export <dir written by TestWriteArtworkStick> [--strace]
"""

from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import twin  # noqa: E402
from check_link_ondemand import start_side_custom, wait_for, wait_ui_pack_ready, list_sources, browse_rows, deck_info  # noqa: E402

VOL = "RB_COVERS"


def cover_urls(side: str, limit: int):
    return twin.evj(
        side,
        '(() => {'
        ' const cc = Planck.librarianController.currentCollectionController;'
        ' const cm = cc ? cc.collectionModel : null;'
        ' const n = cm ? cm.rowCount() : 0;'
        ' const out = [];'
        f' for (let i = 0; i < n && i < {limit}; i++) {{'
        '   const idx = cm.index(i, 0); let url = "";'
        '   let role = -1; try { role = AbstractCollectionModel.AlbumArt; } catch (e) {}'
        '   if (role >= 0) { try { const v = cm.data(idx, role); if (v) url = String(v); } catch (e) {} }'
        '   for (let r = 0; r < 1600 && !url; r++) { try { const v = cm.data(idx, r); const s = v === undefined || v === null ? "" : String(v); if (/^(image|file|qrc):|Artwork|albumart/i.test(s)) url = s; } catch (e) {} }'
        '   out.push(url);'
        ' }'
        ' const dump = [];'
        ' if (n > 0) { const idx = cm.index(0, 0); for (let r = 0; r < 1600; r++) { try { const v = cm.data(idx, r); if (v !== undefined && v !== null && String(v) !== "" && typeof v !== "object") dump.push(r + "=" + String(v).slice(0, 60)); } catch (e) {} } }'
        ' let role = -1; try { role = AbstractCollectionModel.AlbumArt; } catch (e) {}'
        ' return JSON.stringify({n: n, urls: out, role: role, dump: dump.slice(0, 40)});'
        '})()',
        timeout=30,
    )


def load_covers(side: str, urls: list[str], tag: str = "") -> None:
    js = json.dumps(urls)
    twin.ev(
        side,
        '(() => { const urls = ' + js + ';'
        ' for (let i = 0; i < urls.length; i++) {'
        '   if (!urls[i]) continue;'
        '   const o = Qt.createQmlObject("import QtQuick 2.15; Image { asynchronous: true; cache: false; visible: false; objectName: \\"covprobe' + side + tag + '\\" }", root, "covprobe");'
        '   o.source = urls[i];'
        ' }'
        ' return "ok"; })()',
        timeout=30,
    )


def cover_status(side: str, tag: str = ""):
    return twin.evj(
        side,
        '(() => { const out = {ready: 0, error: 0, loading: 0, null: 0, sizes: []};'
        ' const kids = root.data || root.children;'
        ' for (let i = 0; i < kids.length; i++) { const o = kids[i];'
        f'   if (!o || o.objectName !== "covprobe{side}{tag}") continue;'
        '   if (o.status === 1 && o.implicitWidth > 0) { out.ready++; if (out.sizes.length < 4) out.sizes.push(o.implicitWidth + "x" + o.implicitHeight); }'
        '   else if (o.status === 3) out.error++; else if (o.status === 2) out.loading++; else out.null++;'
        ' }'
        ' return JSON.stringify(out); })()',
        timeout=30,
    )


def deck_cover(side: str, deck: int) -> str:
    """The cover a loaded deck shows: stock's deckViews[i].artistSongView.albumArtPath (DeckItem/AlbumArt.qml)."""
    return twin.evj(
        side,
        '(() => { let p = ""; try { const dv = PlanckGUI.views.performanceViewController.deckController.deckViews[' + str(deck - 1) + '];'
        ' p = dv && dv.artistSongView ? String(dv.artistSongView.albumArtPath || "") : ""; } catch (e) { p = "ERR " + e; }'
        ' return JSON.stringify({path: p}); })()',
    )["path"]


def load_row_to_deck(side: str, row: int, deck: int) -> dict:
    """Load the current list's row onto the deck the stock way, then wait for the deck's cover path to settle."""
    b = browse_rows(side)
    twin.ev(side, 'root.rtTr("/GUI/ShowBrowseView").state = true; "open"')
    time.sleep(0.25)
    twin.ev(side, f'root.rtTr("/Client/Librarian/{b["who"]}/CurrentIndex").unnormalized = {row}; "idx"')
    time.sleep(0.15)
    t0 = time.time()
    twin.ev(side, f'root.rtPress("/Client/Librarian/LoadToDeck{deck}"); "load"')
    info = wait_for(lambda: (d := deck_info(side, deck)) and d["loaded"] and d, timeout=45, interval=0.1, label=f"{side} deck {deck} loaded")
    path = deck_cover(side, deck)
    while (not path or "Placeholder" in path) and time.time() - t0 < 20:
        time.sleep(0.5)
        path = deck_cover(side, deck)
    out = {"fn": info.get("fn"), "loaded_ms": round((time.time() - t0) * 1000), "art": path[:120]}
    if path and "Placeholder" not in path and not path.startswith("ERR"):
        load_covers(side, [path], tag="deck")
        st = wait_for(lambda: (c := cover_status(side, "deck")) and c["loading"] == 0 and c["null"] == 0 and c, timeout=30, interval=0.2, label=f"{side} deck cover")
        out["decoded"] = st
    return out


def engine_pid(side: str) -> int:
    netns = twin.SIDE_CFG[side]["netns"]
    for d in Path("/proc").iterdir():
        if not d.name.isdigit():
            continue
        try:
            if not os.readlink(d / "exe").endswith("/usr/Engine/Engine"):
                continue
        except OSError:
            continue
        r = subprocess.run(["ip", "netns", "identify", d.name], capture_output=True, text=True)
        if r.stdout.strip() == netns:
            return int(d.name)
    raise RuntimeError(f"no Engine in {netns}")


def start_strace(pid: int, out: Path):
    return subprocess.Popen(["strace", "-f", "-tt", "-T", "-s", "256", "-e", "trace=" + os.environ.get("COVERS_STRACE_SET", "open,openat,statx,stat64,access,faccessat,faccessat2"),
                             "-o", str(out), "-p", str(pid)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def strace_summary(pid: int, path: Path) -> dict:
    """Per thread: cover-file calls that worked and failed, with a sample path of each."""
    out: dict[str, dict] = {}
    if not path.exists():
        return {}
    comms: dict[str, str] = {}
    for line in path.read_text(errors="replace").splitlines():
        if "Artwork" not in line or "resumed" in line:
            continue
        m = re.match(r"(\d+)\s+\S+\s+(\w+)\(", line)
        if not m:
            continue
        tid, call = m.group(1), m.group(2)
        if tid not in comms:
            try:
                comms[tid] = Path(f"/proc/{pid}/task/{tid}/comm").read_text().strip()
            except OSError:
                comms[tid] = "tid" + tid
        t = out.setdefault(comms[tid], {"ok": 0, "fail": 0})
        ok = bool(re.search(r"\) = \d+", line)) or "unfinished" in line
        t["ok" if ok else "fail"] += 1
        pm = re.search(r'"([^"]*Artwork[^"]*)"', line)
        key = "sample_ok" if ok else "sample_fail"
        if pm and key not in t:
            t[key] = call + " " + pm.group(1)[-90:] + ("" if ok else " " + line.rsplit("=", 1)[-1].strip()[:40])
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--fs", default="vfat", choices=["vfat", "exfat", "hfsplus"])
    ap.add_argument("--export", required=True, help="directory with the stick's export (TestWriteArtworkStick)")
    ap.add_argument("--rows", type=int, default=20)
    ap.add_argument("--strace", action="store_true")
    ap.add_argument("--keep", action="store_true", help="leave the twin up")
    ap.add_argument("--control", action="store_true", help="also put each cover in Engine Library/Artwork, as a stock library has it")
    ap.add_argument("--hybrid", action="store_true", help="put every other cover in Engine Library/Artwork, 100 bytes larger: "
                    "Engine's own file must win (its size in the cover URL), and no file may be added")
    args = ap.parse_args()
    assert os.environ.get("SHADOW_TWIN_WORK"), "set a fresh SHADOW_TWIN_WORK"

    src_dir, ver_info = twin.prepare_build_source(ref=None, fetch=False, local=True)
    twin.ensure_base_artifacts(src_dir, ver_info, build_suite=True, build_packs=True, build_hook=True)
    twin.setup_network(delay_ms=2.0, jitter_ms=1.1)
    for s in twin.SIDES:
        twin.write_instance_configs(s, "auto", src_dir, ver_info)
        twin.start_namespace_holder(s, src_dir)

    img = twin.WORK / "stick.img"
    loop = ""
    result = {"fs": args.fs, "commit": ver_info.get("commit")}
    try:
        subprocess.run(["truncate", "-s", "512M", str(img)], check=True)
        loop = subprocess.run(["losetup", "-f", "--show", str(img)], check=True, capture_output=True, text=True).stdout.strip()
        mkfs = {"vfat": ["mkfs.vfat", "-F", "32", "-n", VOL], "exfat": ["mkfs.exfat", "-L", VOL], "hfsplus": ["mkfs.hfsplus", "-v", VOL]}[args.fs]
        subprocess.run(mkfs + [loop], check=True, capture_output=True)
        minor = int(loop.replace("/dev/loop", ""))
        opts = {"vfat": "rw,utf8", "exfat": "rw", "hfsplus": "rw,force"}[args.fs]
        exp = twin.WORK / "A/tmp/export"
        subprocess.run(["rm", "-rf", str(exp)], check=True)
        subprocess.run(["cp", "-a", args.export, str(exp)], check=True)
        subprocess.run(twin.ns_chroot_cmd("A", f"mkdir -p /media/{VOL} && [ -e {loop} ] || mknod {loop} b 7 {minor}; "
                                               f"mount -t {args.fs} -o {opts} {loop} /media/{VOL} && cp -r /tmp/export/. /media/{VOL}/ && sync && rm -rf /tmp/export"), check=True)
        subprocess.run(["cp", str(twin.WORK / "bin/enginex-suite"), str(twin.WORK / "A/tmp/rb-bridge-bin")], check=True)
        t0 = time.time()
        subprocess.run(twin.ns_chroot_cmd("A", f"ln -sf rb-bridge-bin /tmp/rb-bridge && ENGINEX_HOOK_REMAINING_MS=17000 /tmp/rb-bridge --mount-path /media/{VOL} >/tmp/rb-mount.out 2>/tmp/rb-mount.log"), check=True)
        result["insert_ms"] = round((time.time() - t0) * 1000)
        result["insert_log"] = [l[20:180] for l in (twin.WORK / "A/tmp/rb-mount.log").read_text().splitlines() if "rb-bridge:" in l][-4:]
        if args.control:
            lib = f"/media/{VOL}/Engine Library"
            subprocess.run(twin.ns_chroot_cmd("A", f"mkdir -p '{lib}/Artwork'; awk -F'\\t' '$1==\"A\" {{print $2\" \"$3}}' '{lib}/Database2/.rb-bridge-browse' | "
                                                   f"while read s p; do cp \"/media/{VOL}/$p\" '{lib}/Artwork/'\"$s.jpg\" || cp \"/media/{VOL}/.${{p#/}}\" '{lib}/Artwork/'\"$s.jpg\"; done; sync"), check=True)
            result["control"] = True
        if args.hybrid:
            lib = f"/media/{VOL}/Engine Library"
            subprocess.run(twin.ns_chroot_cmd("A", f"mkdir -p '{lib}/Artwork'; awk -F'\\t' '$1==\"A\" && (n++ % 2 == 0) {{print $2\" \"$3}}' '{lib}/Database2/.rb-bridge-browse' | "
                                                   f"while read s p; do {{ cat \"/media/{VOL}/${{p#/}}\" && printf '%0100d' 0; }} > '{lib}/Artwork/'\"$s.jpg\"; done; sync"), check=True)
            out = subprocess.run(twin.ns_chroot_cmd("A", f"ls '{lib}/Artwork' | wc -l"), capture_output=True, text=True).stdout.strip()
            result["hybrid_real_files"] = int(out or 0)
            # 100 bytes after the picture's end (no /dev in the chroot): its size tells Engine's own file apart.
            sizes = subprocess.run(twin.ns_chroot_cmd("A", f"cd '{lib}/Artwork' && cat ./*.jpg | wc -c"), capture_output=True, text=True).stdout.strip()
            result["hybrid_real_bytes"] = int(sizes or 0)

        start_side_custom("A", src_dir, extra_args=f"-extraDriveDir=/media/{VOL}")
        start_side_custom("B", src_dir, extra_args="")
        twin.both(wait_ui_pack_ready)
        time.sleep(2.5)
        pid, pid_b = engine_pid("A"), engine_pid("B")
        keep = Path(os.environ.get("COVERS_TRACE_DIR", "/var/tmp"))
        trace, trace_b = keep / f"rba2-{args.fs}-a.strace", keep / f"rba2-{args.fs}-b.strace"
        tracers = [start_strace(pid, trace), start_strace(pid_b, trace_b)] if args.strace else []
        time.sleep(0.5)
        for side in ("A", "B"):
            sel = wait_for(lambda: (s := list_sources(side)) and any(VOL in json.dumps(x) for x in s) and s, timeout=40, interval=0.5, label=f"{side} sees {VOL}")
            idx = next(x["i"] for x in sel if VOL in json.dumps(x))
            twin.ev(side, f'const bsc = Planck.librarianController.browserSourceControllerPtr(); bsc.select(bsc.connectedSourceModel().index({idx}, 0)); root.rtTr("/GUI/ShowBrowseView").state = true; "sel"')
            wait_for(lambda: (b := browse_rows(side)) and b["n"] >= 6 and b, timeout=40, interval=0.3, label=f"{side} rows")
            # The list of all tracks: the collection with the most rows.
            # A remote row's cover may come over Link after the row: wait for the roles to settle.
            t0 = time.time()
            got = cover_urls(side, args.rows)
            while sum(1 for u in got["urls"] if "Placeholder" in u) and time.time() - t0 < 25:
                time.sleep(1)
                got = cover_urls(side, args.rows)
            result[f"{side}_role_wait_ms"] = round((time.time() - t0) * 1000)
            result[f"{side}_rows"] = got["n"]
            result[f"{side}_urls"] = sum(1 for u in got["urls"] if u)
            result[f"{side}_placeholders"] = sum(1 for u in got["urls"] if "Placeholder" in u)
            result[f"{side}_url_sample"] = next((u for u in got["urls"] if u), "")[:120]
            sizes: dict[str, int] = {}
            for u in got["urls"]:
                m = re.search(r"[?&]size=(\d+)", u or "")
                sizes[m.group(1) if m else "none"] = sizes.get(m.group(1) if m else "none", 0) + 1
            result[f"{side}_url_sizes"] = sizes
            result[f"{side}_role"] = got.get("role")
            result[f"{side}_dump"] = got.get("dump")
            t1 = time.time()
            load_covers(side, [u for u in got["urls"] if "Placeholder" not in u])
            st = wait_for(lambda: (c := cover_status(side)) and c["loading"] == 0 and c["null"] == 0 and c, timeout=30, interval=0.2, label=f"{side} covers settle") if result[f"{side}_placeholders"] < len(got["urls"]) else {"ready": 0, "error": 0, "loading": 0, "null": 0, "sizes": []}
            st["ms"] = round((time.time() - t1) * 1000)
            result[f"{side}_covers"] = st
        # The loaded deck: A loads its own stick's first row on Deck 1, B the same row over Link on Deck 2 (as load_b_row).
        for side, deck in (("A", 1), ("B", 2)):
            try:
                result[f"{side}_deck"] = load_row_to_deck(side, 0, deck)
            except Exception as e:  # reported, not fatal: the list results above stand on their own
                result[f"{side}_deck"] = {"error": str(e)[:200]}
        if tracers:
            time.sleep(0.5)
            for tr in tracers:
                tr.terminate()
                tr.wait(timeout=10)
            result["a_engine_cover_calls"] = strace_summary(pid, trace)
            result["b_engine_cover_calls"] = strace_summary(pid_b, trace_b)
        art = subprocess.run(twin.ns_chroot_cmd("A", f"ls '/media/{VOL}/Engine Library/Artwork' 2>/dev/null | wc -l"), capture_output=True, text=True).stdout.strip()
        result["artwork_files_on_stick"] = int(art or 0)
    finally:
        print("RESULT " + json.dumps(result), flush=True)
        if not args.keep:
            try:
                subprocess.run(twin.ns_chroot_cmd("A", f"umount /media/{VOL}"), check=False)
            except Exception:
                pass
            twin.cmd_down(argparse.Namespace(clean=False, purge=True), quiet=True)
            if loop:
                subprocess.run(["losetup", "-d", loop], check=False)
            img.unlink(missing_ok=True)


if __name__ == "__main__":
    main()
