#!/usr/bin/env python3
"""Build the Maestro build of DMX Studio as its own Mod: id maestro-dmx-studio.

It shares the DMX Studio source but never its id, folder, panel port or update path, so
the official DMX Studio can neither replace it nor collide with it on a deck. On its first
start the helper takes over the settings saved under the old shared id (dmx-studio).

    python3 tools/mods/build_maestro_mod.py --version 2.0.0 --out maestro-dmx-studio.tar.gz \
        [--track-plan demo.json=/path/demo.live-plan.json] [--autostart]
"""
import argparse
import hashlib
import tarfile
import json
import os
import subprocess
import sys
import tempfile
import uuid
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import build_official_mods as b  # noqa: E402

MOD_ID = "maestro-dmx-studio"
SOURCE_ID = "dmx-studio"
NAME = "Maestro DMX Studio"
DESCRIPTION = ("MaestroDMX show selection from the decks: lighting tags, deck clock, "
               "Xone faders, cue feedback and per-group brightness.")
# Matches the helper's port table (docs/mods/src/helper/main.go).
OFFICIAL_PORT, MAESTRO_PORT = 17834, 17841
PACKAGE = "github.com/Cd1s/EngineX-OS/docs/mods/src/dmx-studio"


CONTROL_CENTER = "Skins/Embedded/Views/ControlCenter/ControlCenter.qml"


def control_center(engine_qrc):
    """EngineX's Control Center (Engine's file plus the UI pack's patches from tools/ui-mod) with the
    MaestroDMX tab that knows this mod's own id. A mod's QML file wins over the UI pack, so a deck
    whose UI pack only opens the tab for dmx-studio gets it for maestro-dmx-studio too.

    Engine's QML is inMusic's: this is built from the deck's own firmware for that deck and is
    never committed or published."""
    sys.path.insert(0, str(b.ROOT / "tools/ui-mod"))
    import build_packs as packs
    packs.ROOT = "Skins/Embedded/"
    text = (Path(engine_qrc) / CONTROL_CENTER).read_text(encoding="utf-8")
    for old, new in packs.edits(False)[CONTROL_CENTER]:
        text = packs.patch(text, old, new, CONTROL_CENTER)
    if f'"{MOD_ID}"' not in text or "scUpdateMaestroTab" not in text:
        raise SystemExit("the UI pack's Control Center has no MaestroDMX tab for " + MOD_ID)
    return text.encode()


def build_helpers(out, version, autostart, fallback_show=None):
    """Embed the package version and Maestro defaults in each player executable."""
    flags = f"-s -w -buildid= -X {PACKAGE}.maestroModVersion={version}"
    if autostart:
        flags += f" -X {PACKAGE}.defaultMaestroAutoStart=on"
    if fallback_show:
        flags += f" -X {PACKAGE}.defaultMaestroFallbackShow={fallback_show}"
    helpers = {}
    for arch, env in b.HELPERS.items():
        target = out / f"enginex-mod-helper-{arch}"
        subprocess.run(["go", "build", "-trimpath", "-buildvcs=false", f"-ldflags={flags}",
                        "-o", str(target), "./docs/mods/src/helper"], cwd=b.ROOT, check=True,
                       env=dict(os.environ, CGO_ENABLED="0", GOOS="linux", GOFLAGS="", **env))
        helpers[arch] = target.read_bytes()
    return helpers


def maestro_files(version, helpers, plans=(), homepage="https://github.com/syntrociety/EngineX-OS", shared_id=False, engine_qrc=None):
    """shared_id: keep the id, folder and port of DMX Studio (dmx-studio, 17834), for decks whose
    UI pack only opens the MaestroDMX tab for that id. A higher version upgrades it in place."""
    mod_id = SOURCE_ID if shared_id else MOD_ID
    source = next(m for m in b.MODS if m["id"] == SOURCE_ID)
    files = b.package_files(source, helpers)
    manifest = json.loads(files["mod.json"])
    manifest.update(id=mod_id, version=version, name=NAME, description=DESCRIPTION, official=False,
                    homepage=homepage, author="syntrociety / EngineX DMX Studio contributors",
                    qmlFiles={src: f"EngineXMods/{mod_id}/{src}" for src in manifest["qmlFiles"]})
    files["mod.json"] = b.json_bytes(manifest)
    files["DMX-Studio-guide.md"] = files["README.md"]
    files["README.md"] = (b.SRC / SOURCE_ID / "Maestro-install.md").read_bytes()
    files["start.sh"] = (b.SRC / "start.sh").read_bytes().replace(b"@MOD_ID@", mod_id.encode())
    # A screen file left out of the package makes the deck fall back to the earlier panel.
    missing = sorted(q.name for q in (b.SRC / SOURCE_ID).glob("*.qml") if q.name not in manifest["qmlFiles"])
    if missing:
        raise SystemExit(f"QML files not packaged (add them to EXTRA_QML in build_official_mods.py): {missing}")
    # Every screen that talks to the helper (the native panel and the earlier one) uses this port.
    old, port = f"127.0.0.1:{OFFICIAL_PORT}/".encode(), f"127.0.0.1:{MAESTRO_PORT}/".encode()
    talking = [name for name in manifest["qmlFiles"] if old in files[name]]
    if "Panel.qml" not in talking or "LegacyPanel.qml" not in talking:
        raise SystemExit(f"expected the helper URL on port {OFFICIAL_PORT} in Panel.qml and LegacyPanel.qml, found it in {talking}")
    for name in talking if not shared_id else []:
        files[name] = files[name].replace(old, port)
    if engine_qrc:
        if shared_id:
            raise SystemExit("--engine-qrc is for the own id: under dmx-studio the UI pack's tab already opens")
        files["ControlCenter.qml"] = control_center(engine_qrc)
        manifest["qmlFiles"]["ControlCenter.qml"] = CONTROL_CENTER
        files["mod.json"] = b.json_bytes(manifest)
    for name, path in plans:
        data = Path(path).read_bytes()
        json.loads(data)
        files[f"track-plans/{name}"] = data
    b.validate(files)
    return files


SC6000_R2_PACK_SHA256 = "44f5c429d6020cf3e07294ecfa7955d2750ebd7a2628b1b347b10112b9c08c6d"
SC6000_5401_PACK_SHA256 = "decd0fbde12dc8d97a26de5bafeaf2e931175afce62f49e9037473ffb831a7ef"


def add_shortcut(files, packs_path, expected_digest):
    """Build the private shortcut overlay from the exact English skin the player already runs."""
    digest = hashlib.sha256(packs_path.read_bytes()).hexdigest()
    if digest != expected_digest:
        raise ValueError("UI pack does not match the firmware selected on the command line")
    from build_packs import MAESTRO_CONTROL_CENTER
    manifest = json.loads(files["mod.json"])
    mod_id = manifest["id"]
    base = "Skins/Embedded/Views/"
    marker = "        Loader {\n            id: rightLoader"
    shortcut = f'''        Loader {{
            id: maestroShortcut
            anchors.left: leftLoader.right
            anchors.verticalCenter: leftLoader.verticalCenter
            z: leftLoader.z
            width: statusBar.height
            height: statusBar.height
            active: statusBar.state === "performanceView" && statusBar.height >= 64
                && rightLoader.x - leftLoader.width >= width && leftLoader.enabled
            visible: active
            source: active ? "file:///data/enginex/ui/mods-overlay/EngineXMods/{mod_id}/LiveShortcut.qml" : ""
        }}

'''
    edits = {
        "StatusBar/AbstractStatusBar.qml": [(marker, shortcut + marker)],
        "ControlCenter/ControlCenter.qml": [
            ("    // Only to reset the GUI state", MAESTRO_CONTROL_CENTER + "    // Only to reset the GUI state"),
            ("    onOpenedChanged: {", "    onOpenedChanged: {\n        if (opened) scUpdateMaestroTab()"),
        ],
        "ControlCenter/ControlCenterTabView.qml": [
            ("modelData.toLowerCase()", '(modelData === "MaestroDMX" ? "settings" : modelData.toLowerCase())'),
        ],
    }
    with tarfile.open(packs_path, "r:xz") as pack:
        for rel, changes in edits.items():
            text = pack.extractfile("packs/en/" + base + rel).read().decode()
            for before, after in changes:
                if text.count(before) != 1:
                    raise ValueError("Unexpected firmware UI layout in " + rel)
                text = text.replace(before, after)
            filename = Path(rel).name
            files[filename] = text.encode()
            manifest["qmlFiles"][filename] = base + rel
    files["mod.json"] = b.json_bytes(manifest)
    b.validate(files)


def add_prime4_readout(files):
    name = "Prime4MixerReadout.qml"
    manifest = json.loads(files["mod.json"])
    manifest["qmlFiles"][name] = f"EngineXMods/{manifest['id']}/{name}"
    files[name] = Path(__file__).with_name(name).read_bytes()
    marker = b"        Item { Layout.preferredHeight: 32 }"
    if files["NativeDecks.qml"].count(marker) != 1:
        raise ValueError("Unexpected Maestro Decks layout")
    files["NativeDecks.qml"] = files["NativeDecks.qml"].replace(marker, b"        Prime4MixerReadout {},\n" + marker)
    files["mod.json"] = b.json_bytes(manifest)
    b.validate(files)


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--version", required=True, help="numeric, e.g. 2.0.0 (a newer one upgrades in place)")
    ap.add_argument("--out", type=Path, required=True)
    ap.add_argument("--track-plan", action="append", default=[], metavar="NAME=PATH",
                    help="bundle a track plan as track-plans/NAME")
    ap.add_argument("--autostart", action="store_true", help="arm OSC when the helper starts (a saved setting wins)")
    ap.add_argument("--fallback-show", type=uuid.UUID, help="default show UUID for an untagged playing track")
    ap.add_argument("--homepage", default="https://github.com/syntrociety/EngineX-OS")
    ap.add_argument("--engine-qrc", type=Path, metavar="DIR",
                    help="Engine's extracted qrc from the deck's firmware: adds the Control Center with the MaestroDMX "
                         "tab for this id (a deck build; never publish it)")
    packs = ap.add_mutually_exclusive_group()
    packs.add_argument("--sc6000-r2-packs", type=Path, help="Private JP13 toolbar build from its r2 UI pack")
    packs.add_argument("--sc6000-5401-packs", type=Path, help="Private JP13 toolbar build from the 5.4.0.1 UI pack")
    packs.add_argument("--prime4-r2-packs", type=Path, help="Private JC11 toolbar build with internal mixer readout")
    ap.add_argument("--shared-id", action="store_true",
                    help="build under the id dmx-studio, for decks whose UI pack only knows that id")
    args = ap.parse_args()
    if not all(part.isdigit() for part in args.version.split(".")):
        raise SystemExit("--version must be numeric dot-separated, e.g. 2.0.0")
    plans = []
    for spec in args.track_plan:
        name, sep, path = spec.partition("=")
        if not sep or not name.endswith(".json") or "/" in name:
            raise SystemExit(f"--track-plan expects NAME.json=PATH, got {spec!r}")
        plans.append((name, path))
    with tempfile.TemporaryDirectory() as tmp:
        helpers = build_helpers(Path(tmp), args.version, args.autostart, args.fallback_show)
    files = maestro_files(args.version, helpers, plans, args.homepage, args.shared_id, args.engine_qrc)
    skin_pack = args.sc6000_5401_packs or args.sc6000_r2_packs or args.prime4_r2_packs
    if skin_pack:
        sys.path.insert(0, str(b.ROOT / "tools/ui-mod"))
        expected = SC6000_5401_PACK_SHA256 if args.sc6000_5401_packs else SC6000_R2_PACK_SHA256
        add_shortcut(files, skin_pack, expected)
    if args.prime4_r2_packs:
        add_prime4_readout(files)
    blob = b.archive(files)
    args.out.write_bytes(blob)
    print(f"{json.loads(files['mod.json'])['id']} {args.version}: {len(files)} files, {len(blob)} bytes, sha256={hashlib.sha256(blob).hexdigest()}")


if __name__ == "__main__":
    main()
