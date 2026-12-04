"""Exercise the shipped Qt 5 panels and native helper against a loopback deck clock.

The earlier panel runs as is. The native panel runs against stand-ins for Engine's Settings parts
(tools/mods/native-standins), served at Engine's own qrc paths, so its rows load as on a deck."""
import ctypes
import json
import os
import select
import socket
import struct
import subprocess
import sys
import tarfile
import tempfile
import threading
import urllib.request
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from PyQt5 import sip
from PyQt5.QtGui import QGuiApplication, QTouchDevice
from PyQt5.QtQml import QQmlEngine, QQmlExpression
from PyQt5.QtQuick import QQuickItem, QQuickView
from PyQt5.QtCore import QObject, QResource, QUrl, QPoint, QPointF, QRectF, Qt
from PyQt5.QtTest import QTest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import qrc_pack  # noqa: E402

STANDINS = Path(__file__).resolve().parent / "native-standins"

class Clock(BaseHTTPRequestHandler):
    started = time.monotonic()
    playing = True

    def do_GET(self):
        elapsed = time.monotonic() - self.started
        deck = dict(deck=1, source="local", sourceId="local:1", master=True,
                    playing=self.playing, bpm=240, beat=(elapsed * 4) % 4, positionMs=elapsed * 1000,
                    trackKey="test-usb-track", title="Testtrack", lightTag="warmup")
        peer = dict(deck=2, source="peer", sourceId="peer:2", playing=False, cue=True, bpm=128,
                    beat=0, trackKey="peer-usb-track", title="Volgende track", lightTag="peak")
        self.send_response(200)
        self.end_headers()
        self.wfile.write(json.dumps(dict(clockApi=True, decks=[deck, peer])).encode())

    def log_message(self, *unused):
        pass

class FakeMaestro(BaseHTTPRequestHandler):
    """Read-only MCP replies, so the panel can show Maestro's list and playback."""
    cue = lambda name, duration, laser: dict(name=name, duration=duration, params=[
        dict(zone=1, patternId="Beam", brightness=.3), dict(zone=3, patternId=laser, brightness=.6)])
    shows = [dict(id="amber", name="Amber", defaultDuration=60, cues=[cue("Gouden gloed", 45, "All Black")] * 8),
             dict(id="peak", name="Peak Time", defaultDuration=-1, cues=[cue("Peak", -1, "Party")] * 6)]
    selected_show = "amber"
    cue_index = 1
    playback = "PATTERN_STATUS_PLAYING"
    include_playing_show_id = True
    fog_active = False
    brightness = .8
    motion_range = .8
    motion_speed = .8
    groups = [dict(name="Motion", zone=1, enabled=True, fixtureId=["shark"]),
              dict(name="Wash", zone=2, enabled=True, fixtureId=["par1", "par2"]),
              dict(name="Laser", zone=3, enabled=True, fixtureId=["laser"])]
    dimmer = lambda value: dict(name="Dimmer", type="MASTER_DIMMER", staticValue=dict(value=value))
    fixtures = {"shark": [dimmer(60), dict(name="Red", type="RED")],
                "par1": [dimmer(255), dict(name="Red", type="RED")], "par2": [dimmer(255), dict(name="Red", type="RED")],
                "laser": [dict(name="Size X", type="DIMMER")]}

    def update(args):
        msg = json.loads(args["attr_json"])
        FakeMaestro.fixtures[msg["fixture_id"]][int(msg["index"])] = msg["attribute"]
        return msg["attribute"]

    def do_DELETE(self):
        self.send_response(200)
        self.end_headers()

    def playback_state(self):
        selected = self.selected_show
        index = self.cue_index
        cues = next((s["cues"] for s in self.shows if s["id"] == selected), [])
        return dict(mode="PATTERN_MODE_SHOW", status=self.playback, playIndex=index,
                    showId=selected if self.include_playing_show_id else "",
                    params=[dict(zone=1, patternId="Beam", brightness=.4,
                                 motion=self.motion_range, motionSpeed=self.motion_speed)],
                    currentCue=cues[index] if 0 <= index < len(cues) else {})

    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        result = {}
        if req["method"] == "tools/call":
            name, args = req["params"]["name"], req["params"].get("arguments", {})
            value = {
                "get_show_list": lambda: dict(selected=self.selected_show, show=[dict(id=s["id"], name=s["name"]) for s in self.shows]),
                "get_fixture_groups": lambda: dict(fixtureGroup=self.groups),
                "get_fixture": lambda: dict(id=args["fixture_id"], attribute=self.fixtures[args["fixture_id"]]),
                "update_fixture_attribute": lambda: FakeMaestro.update(args),
                "get_active_stage": lambda: dict(id="stage", name="Panel check"),
                "triggers_get_state": lambda: dict(strobeAllowed=True, blinderAllowed=True,
                                                   **({"fogActive": True} if self.fog_active else {})),
                "export_stage": lambda: dict(stage=dict(id=args.get("stage_id"))),
                "get_playback_state": self.playback_state,
                "get_brightness": lambda: dict(value=self.brightness),
                "get_show": lambda: next(s for s in self.shows if s["id"] == args.get("show_id")),
            }[name]()
            result = dict(content=[dict(type="text", text=json.dumps(value))])
            if name == "get_brightness" and value["value"] is None:
                result = dict(isError=True, content=[dict(type="text", text="Brightness unavailable")])
        body = json.dumps(dict(jsonrpc="2.0", id=req.get("id"), result=result)).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Mcp-Session-Id", "panel-check")
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *unused):
        pass

def check_stalled_status(tmp):
    """Both panel entry points stay usable when a helper status read stalls."""
    class SlowStatus(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def do_GET(self):
            self.server.reads += 1
            self.reply(stall=self.server.reads == 1)

        def do_POST(self):
            self.rfile.read(int(self.headers.get("Content-Length", 0)))
            self.server.commands += 1
            self.reply()

        def reply(self, stall=False):
            body = b'{"running":false}'
            self.send_response(200)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            if stall:
                self.server.release.wait(8)
            try:
                self.wfile.write(body)
            except OSError:
                pass  # The expired request has been cancelled by Qt.

        def log_message(self, *args):
            pass

    live = tmp / "PollTestLive.qml"
    live.write_text('import QtQuick 2.12\nPanel { liveOnly: true }\n')
    rcc = qrc_pack.from_directory(STANDINS / "qrc")
    assert QResource.registerResourceData(rcc)
    for page in [live, tmp / "LegacyPanel.qml"]:
        with ThreadingHTTPServer(("127.0.0.1", 17841), SlowStatus) as server:
            server.reads = server.commands = 0
            server.release = threading.Event()
            threading.Thread(target=server.serve_forever, daemon=True).start()
            view = QQuickView()
            view.engine().addImportPath(str(STANDINS / "imports"))
            try:
                view.setSource(QUrl.fromLocalFile(str(page)))
                assert view.status() == QQuickView.Ready, view.errors()
                view.show()
                root = view.rootObject()
                QTest.qWait(1700)
                assert server.reads == 1, (page.name, "overlapping status requests", server.reads)
                command = QQmlExpression(QQmlEngine.contextForObject(root), root,
                                         'request({action:"maestroStop"})')
                command.evaluate()
                assert not command.hasError(), command.error().toString()
                until = time.monotonic() + 1.5
                while server.commands == 0 and time.monotonic() < until:
                    QTest.qWait(50)
                assert server.commands == 1, "operator command blocked by pending read"
                deadline = time.monotonic() + 6
                while server.reads < 2 and time.monotonic() < deadline:
                    QTest.qWait(50)
                assert server.reads >= 2, "polling did not recover from a stalled read"
            finally:
                server.release.set()
                sip.delete(view)
                server.shutdown()
    assert QResource.unregisterResourceData(rcc)


def check_panel(tmp):
    app = QGuiApplication(sys.argv)
    with tarfile.open("maestro-dmx-studio.tar.gz") as archive:
        manifest = json.load(archive.extractfile("mod.json"))
        for name in list(manifest["qmlFiles"]) + ["bin/enginex-mod-helper-arm64"]:
            member = archive.getmember(name)
            assert member.isfile() and not Path(name).is_absolute() and ".." not in Path(name).parts
            target = tmp / name
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(archive.extractfile(member).read())
            target.chmod(member.mode & 0o755)
    # Its own id, folder and port: the official DMX Studio can sit next to it.
    assert manifest["id"] == "maestro-dmx-studio", manifest["id"]
    private_skin = {
        "AbstractStatusBar.qml": "Skins/Embedded/Views/StatusBar/AbstractStatusBar.qml",
        "ControlCenter.qml": "Skins/Embedded/Views/ControlCenter/ControlCenter.qml",
        "ControlCenterTabView.qml": "Skins/Embedded/Views/ControlCenter/ControlCenterTabView.qml",
    } if "AbstractStatusBar.qml" in manifest["qmlFiles"] else {}
    for name, dst in manifest["qmlFiles"].items():
        assert dst == private_skin.get(name, "EngineXMods/maestro-dmx-studio/" + name), (name, dst)
    assert private_skin.items() <= manifest["qmlFiles"].items()
    for name in ("Panel.qml", "LegacyPanel.qml", "LivePanel.qml"):
        assert "127.0.0.1:17841/" in (tmp / name).read_text(), name
    if "Prime4MixerReadout.qml" in manifest["qmlFiles"]:
        module = tmp / "Planck"
        module.mkdir()
        (module / "qmldir").write_text("module Planck\nsingleton Planck 1.0 Planck.qml\n")
        (module / "Planck.qml").write_text(r"""pragma Singleton
import QtQml 2.12
QtObject {
    function getProperty(path) {
        var match = /^\/Engine\/Mixer\/Channel([1-4])\/Volume\/Level$/.exec(path)
        if (!match || match[1] === "4") return null
        return {translator: {value: (Number(match[1]) - 1) / 2}}
    }
}""")
    check_stalled_status(tmp)
    clock = ThreadingHTTPServer(("127.0.0.1", 0), Clock)
    threading.Thread(target=clock.serve_forever, daemon=True).start()
    fake = ThreadingHTTPServer(("127.0.0.1", 0), FakeMaestro)
    threading.Thread(target=fake.serve_forever, daemon=True).start()
    binary = tmp / "bin/enginex-mod-helper-arm64"
    helper = subprocess.Popen([binary, "maestro-dmx-studio", "serve", tmp],
        env=dict(os.environ, ENGINEX_MOD_STATE=str(tmp), ENGINEX_WEBUI_URL="http://127.0.0.1:%d" % clock.server_port))
    try:
        subprocess.run([binary, "maestro-dmx-studio", "health", tmp], check=True)
        view = QQuickView()
        view.setSource(QUrl.fromLocalFile(str(tmp / "LegacyPanel.qml")))
        if view.status() != QQuickView.Ready:
            raise RuntimeError("\n".join(error.toString() for error in view.errors()))
        view.show()
        root = view.rootObject()
        def js(code):
            expr = QQmlExpression(QQmlEngine.contextForObject(root), root, code)
            result, unused = expr.evaluate()
            if expr.hasError():
                raise RuntimeError(expr.error().toString())
            return result
        def wait_until(condition, diagnostic):
            deadline = time.monotonic() + 8
            while time.monotonic() < deadline:
                app.processEvents()
                if condition():
                    return
                time.sleep(.015)
            raise RuntimeError("Timeout: " + diagnostic())
        def wait_for(code):
            wait_until(lambda: js(code), lambda: code + " / " + str(js("JSON.stringify([root.message,root.actionError,root.state.maestro])")))
        wait_for("root.helperOnline && root.state.maestro.valid")
        assert js("maestroPane.visible && !root.showTools")
        js("maestroPane.toolsRequested()")
        wait_for("root.showTools && tabs.currentIndex === 1 && !maestroPane.visible")
        js("tabs.currentIndex = 0")
        wait_for("maestroPane.visible && !root.showTools")
        js("root.request({action:'start'})")
        wait_for("root.toolsError.indexOf('Fixtures & Output') >= 0")
        assert js("!root.actionError && !root.outputConfigured")
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as rx:
            rx.bind(("127.0.0.1", 0))
            rx.settimeout(1)
            js("maestroPane.openSettings(); maestroPane.configure(Object.assign({}, {host:'127.0.0.1',port:%d,mcpPort:%d,phrase:16,shows:{warmup:'Amber',peak:'Peak Time',oud:'Removed Show'}})); maestroPane.settingUp=false" % (rx.getsockname()[1], fake.server_port))
            wait_for("root.state.maestro.config.shows.warmup === 'Amber'")
            js("maestroPane.command({action:'maestroStart'})")
            wait_for("root.state.maestro.sent === 'Amber'")
            # Amber is already playing. Once MCP is connected the helper confirms
            # this directly, without restarting its transport. A cold OSC-only
            # start may have emitted a selection/play pair before the first poll.
            while select.select([rx], [], [], .05)[0]:
                assert rx.recv(256) in (b"/show/name\0\0,s\0\0Amber\0\0\0", b"/show/play\0\0,\0\0\0")
            wait_for("root.state.maestro.catalog.reachable && root.state.maestro.catalog.shows.length === 2")
            assert js("maestroPane.playing.show === 'Amber' && maestroPane.playing.count === 8")
            assert js("maestroPane.showInfo('Amber').auto && maestroPane.showInfo('Amber').seconds === 360")
            assert js("maestroPane.showInfo('Peak Time').laser && !maestroPane.showInfo('Peak Time').auto")
            assert js("maestroPane.routeProblem('Removed Show') !== '' && maestroPane.routeProblem('Amber') === ''")
            assert js("root.state.maestro.config.leadMs === 300")
            assert js("maestroPane.energyRange(maestroPane.showInfo('Amber')) === '30' && maestroPane.energyRange(maestroPane.showInfo('Peak Time')) === '45'")
            assert js("maestroPane.playing.energy === 30")
            assert js("maestroPane.beatsLeft >= 1 && maestroPane.beatsLeft <= 16")
            assert js("maestroPane.energyColor(0).b > maestroPane.energyColor(0).r && maestroPane.energyColor(100).r > maestroPane.energyColor(100).b")
            js("maestroPane.dimSet(2, 70)")
            wait_for("maestroPane.dimGroups.length === 3 && maestroPane.dimGroups[1].percent === 70 && maestroPane.dimGroups[2].fixtures === 0")
            assert FakeMaestro.fixtures["par1"][0]["staticValue"]["value"] == 179
            assert FakeMaestro.fixtures["shark"][0]["staticValue"]["value"] == 60
            js("maestroPane.globalSet(80)")
            wait_for("root.state.maestro.dim.global === 80")
            assert rx.recv(256) == b"/global/brightness\0\0,f\0\0" + struct.pack(">f", 0.8)
            js("maestroPane.screen = 2; maestroPane.setShowInput('Peak Time')")
            badges = view.rootObject().findChild(QQuickItem, "assignmentBadges")
            actions = view.rootObject().findChild(QQuickItem, "assignmentActions")
            title = view.rootObject().findChild(QQuickItem, "assignmentTitle")
            wait_until(
                lambda: badges.isVisible() and badges.height() > 0
                and title.y() + title.height() < badges.y()
                and badges.y() + badges.height() <= actions.y(),
                lambda: "assignment layout (y, height): "
                + str([(item.y(), item.height()) for item in (title, badges, actions)]),
            )
            js("maestroPane.screen = 0")
            show = view.rootObject().findChild(QQuickItem, "showControl")
            details = view.rootObject().findChild(QQuickItem, "showDetails")
            footer = view.rootObject().findChild(QQuickItem, "showActions")
            wait_until(
                lambda: show.isVisible() and show.width() > 0
                and details.width() >= show.width() - 24
                and footer.width() == show.width(),
                lambda: "show control widths: " + str([item.width() for item in (show, details, footer)]),
            )
            for index, screen in enumerate(("show-control", "deck-mix", "tags", "brightness")):
                js("maestroPane.screen = %d" % index)
                app.processEvents()
                view.requestUpdate()
                for unused in range(6):
                    app.processEvents()
                    time.sleep(.02)
                assert view.grabWindow().save("maestro-" + screen + ".png")
            js("maestroPane.openSettings()")
            for unused in range(6):
                app.processEvents()
                time.sleep(.02)
            assert view.grabWindow().save("maestro-output.png")
            js("maestroPane.settingUp = false")
            js("maestroPane.command({action:'maestroStop'})")
            wait_for("!root.state.maestro.armed")
        view.close()
        # Qt retains a pointer to this byte buffer across both views.
        rcc = qrc_pack.from_directory(STANDINS / "qrc")
        assert QResource.registerResourceData(rcc), "stand-in resources not registered"
        check_native(app, tmp, manifest["version"])
        if private_skin:
            check_live_shortcut(app, tmp, fake.server_port)
        assert QResource.unregisterResourceData(rcc)
    finally:
        helper.terminate()
        helper.wait(timeout=5)
        clock.shutdown()
        clock.server_close()
        fake.shutdown()
        fake.server_close()

def check_native(app, tmp, version):
    """Panel.qml with Engine's Settings parts present loads the native page and drives the helper."""
    view = QQuickView()
    view.engine().addImportPath(str(STANDINS / "imports"))
    view.engine().addImportPath(str(tmp))
    view.resize(1280, 720)
    view.setSource(QUrl.fromLocalFile(str(tmp / "Panel.qml")))
    if view.status() != QQuickView.Ready:
        raise RuntimeError("\n".join(error.toString() for error in view.errors()))
    view.show()
    panel = view.rootObject()

    def js(code):
        expr = QQmlExpression(QQmlEngine.contextForObject(panel), panel, code)
        result, unused = expr.evaluate()
        if expr.hasError():
            raise RuntimeError(expr.error().toString())
        return result

    def wait_for(code):
        deadline = time.monotonic() + 8
        while time.monotonic() < deadline:
            app.processEvents()
            if js(code):
                return
            time.sleep(.015)
        raise RuntimeError("Timeout: " + code + " / " + str(js("JSON.stringify([panel.actionError, panel.toolsError, panel.state.maestro])")))

    def find(name):
        # Repeater rows have no QObject parent, so also walk the visual item tree.
        item = panel.findChild(QObject, name)
        stack = [panel]
        while item is None and stack:
            node = stack.pop()
            if node.objectName() == name:
                item = node
            stack.extend(node.childItems())
        assert item is not None, "no " + name
        return item

    def call(name, code):
        # Runs in the item's own QML context, as a tap on it would: emits its signal or calls its function.
        item = find(name)
        expr = QQmlExpression(QQmlEngine.contextForObject(item), item, code)
        expr.evaluate()
        if expr.hasError():
            raise RuntimeError(name + ": " + expr.error().toString())

    def tab(name):
        js("nativePage.item.tabView.selectTab(%s)" % json.dumps(name))
        for unused in range(6):
            app.processEvents()
            time.sleep(.02)

    wait_for("panel.nativeReady && panel.helperOnline && panel.state.maestro && panel.state.maestro.valid")
    assert js("!panel.usingLegacy"), "the earlier panel loaded instead of the native one"
    assert js("nativePage.item.tabView.tabs.count === 6")
    assert js("nativePage.item.tabView.tabIndex('DMX Tools') === -1"), "DMX Tools belongs to the earlier panel only"

    js("panel.request({action:'start'})")
    wait_for("panel.toolsError.indexOf('DMX output') >= 0")

    if (tmp / "Prime4MixerReadout.qml").exists():
        tab("Decks")
        values = [find("prime4Fader" + str(i)).property("valueText") for i in range(1, 5)]
        assert values == ["0 %", "50 %", "100 %", "Unavailable"], values

    tab("Settings")
    assert find("maestroModVersion").property("value") == version
    call("maestroFaderMapping", "selected(1)")
    wait_for("(panel.state.maestro.config.deckCC || []).length === 4")
    call("maestroFaderMapping", "selected(0)")
    wait_for("!(panel.state.maestro.config.deckCC || []).length")
    call("maestroMidiOff", "chosen()")
    wait_for("!panel.state.maestro.config.device")

    tab("Tags")
    call("maestroTagInput", "setText('club')")
    wait_for("nativePage.item.model.shows.length === 2")
    call("maestroShowChoice_1", "chosen()")
    call("maestroSaveAssignment", "clicked()")
    wait_for("(panel.state.maestro.config.shows || {}).club === 'Peak Time'")

    tab("Show")
    call("maestroOscSwitch", "clicked()")
    wait_for("panel.state.maestro.armed")
    tab("Settings")
    assert find("maestroSettingsLocked").property("text"), "settings should say why they are locked while OSC runs"
    assert find("maestroModVersion").property("value") == version

    tab("Live")
    def horizontal_edges(item):
        return (item.mapToScene(QPointF(0, 0)).x(), item.mapToScene(QPointF(item.width(), 0)).x())

    menu = find("ControlCenter_SubTabBar")
    assert menu.mapToItem(find("maestroNative"), QPointF(0, 0)).y() == 12
    indicators = find("maestroStatusBand")
    assert indicators.parentItem() == menu and indicators.isVisible()
    status_text = [item.property("text") for row in indicators.childItems() for item in row.childItems()]
    assert "Maestro" in status_text and "OSC active" in status_text, status_text
    assert horizontal_edges(menu.property("contentItem"))[1] < horizontal_edges(indicators)[0]
    assert view.grabWindow().save("maestro-native-live-favorites.png")
    tab_left, tab_right = horizontal_edges(find("ControlCenter_SubTabBar"))
    assert abs(horizontal_edges(find("liveBank4"))[0] - tab_left) <= 1
    assert abs(horizontal_edges(find("liveBank3"))[1] - tab_right) <= 1
    assert find("maestroLivePanel").property("bank") == 4
    assert find("liveEmptyShows").isVisible() and "Add favorites first" in find("liveEmptyShows").property("text")
    call("liveEditFavorites", "clicked()")
    app.processEvents()
    for i, name in enumerate(("Amber", "Peak Time")):
        tile = find("liveShow" + str(i))
        assert tile.property("text") == "☆  " + name and tile.isEnabled(), name
    call("liveBank0", "clicked()")
    call("liveCue1", "clicked()")
    wait_for("!!panel.state.maestro.manual")
    call("maestroLivePanel", "send('follow')")
    wait_for("!panel.state.maestro.manual")

    tab("Brightness")
    slider = find("maestroGlobalSlider")
    for level in (0, 25):
        FakeMaestro.brightness = level / 100
        wait_for("panel.state.maestro.liveMasterConfirmed && panel.state.maestro.liveMaster === %d" % level)
        assert slider.property("sliderValueText") == "%d %%" % level
    slider.setProperty("value", 60)
    call("maestroGlobalSlider", "sliderMoved()")
    wait_for("(panel.state.maestro.dim || {}).global === 60")
    FakeMaestro.brightness = .8

    for name in ("Show", "Live", "Decks", "Tags", "Brightness", "Settings"):
        tab(name)
        view.requestUpdate()
        for unused in range(6):
            app.processEvents()
            time.sleep(.02)
        assert view.grabWindow().save("maestro-native-" + name.lower().replace(" ", "-") + ".png")

    tab("Show")
    call("maestroOscSwitch", "clicked()")
    wait_for("!panel.state.maestro.armed")
    view.close()


def check_live_shortcut(app, tmp, feedback_port):
    # Exercise the shipped toolbar overlay at deck resolution. Only the vendor
    # context objects, left/right group widths and installed directory are simulated.
    view = QQuickView()
    view.setResizeMode(QQuickView.SizeRootObjectToView)
    view.engine().addImportPath(str(STANDINS / "imports"))
    icon_path = os.environ.get("MAESTRO_TEST_LIGHTING_ICON")
    if icon_path:
        view.rootContext().setContextProperty("maestroNativeLightingIcon", QUrl.fromLocalFile(icon_path))
    for module in ("Planck", "airQuick", "Common"):
        path = tmp / module
        if module == "Planck" and path.exists():
            continue
        path.mkdir()
        (path / "qmldir").write_text("module " + module + "\nStub 1.0 Stub.qml\n")
        (path / "Stub.qml").write_text("import QtQml 2.12\nQtObject {}\n")
    view.engine().addImportPath(str(tmp))
    name = tmp / "AbstractStatusBar.qml"
    text = name.read_text()
    prefix = "file:///data/enginex/ui/mods-overlay/EngineXMods/maestro-dmx-studio/"
    assert text.count(prefix + "LiveShortcut.qml") == 1
    # The deck registers Common without a version. Desktop Qt 5.15 requires one.
    name.write_text(text.replace(prefix, tmp.as_uri() + "/").replace("import Common\n", "import Common 1.0\n"))
    view.rootContext().setContextProperty("PlanckGUI", {"views":{"controlCenter":{"dragPosition":0,"isOpen":False}}})
    view.rootContext().setContextProperty("planckQuickView", {"defaultScreenSize":{"width":1280,"height":800}})
    host = tmp / "ToolbarFixture.qml"
    host.write_text("""import QtQuick 2.12
import QtQuick.Controls 2.12
Item {
    width: 1280; height: 800
    AbstractStatusBar {
        id: bar
        objectName: "testStatusBar"
        width: parent.width
        state: "performanceView"
        states: [State { name: "performanceView" }, State { name: "browserView" }]
        leftComponent: Rectangle { width: 390; height: 80 }
        rightComponent: Rectangle { width: 400; height: 80 }
    }
}
""")
    view.resize(1280, 800)
    view.setSource(QUrl.fromLocalFile(str(host)))
    assert view.status() == QQuickView.Ready, [err.toString() for err in view.errors()]
    view.show()
    def find(name):
        for item in view.contentItem().findChildren(QQuickItem):
            if item.objectName() == name and item.isVisible():
                return item
        stack = [view.contentItem()]
        while stack:
            item = stack.pop()
            if item.objectName() == name and item.isVisible():
                return item
            stack.extend(item.childItems())
    def wait(check):
        deadline = time.monotonic() + 4
        while time.monotonic() < deadline:
            app.processEvents()
            if check():
                return
            QTest.qWait(20)
        raise AssertionError("Shortcut check timed out at " + str(check.__code__.co_firstlineno))
    # PyQt5 exposes QTest.touchEvent but omits QtTest's fitting device factory.
    # Qt 5 registers the device with the platform when created this way.
    create_device = ctypes.CDLL("libQt5Gui.so.5")._ZN5QTest17createTouchDeviceEN12QTouchDevice10DeviceTypeE
    create_device.argtypes = [ctypes.c_int]
    create_device.restype = ctypes.c_void_p
    touch_device = sip.wrapinstance(create_device(int(QTouchDevice.TouchScreen)), QTouchDevice)

    def point(item, inset=None):
        pos = item.mapToScene(QPointF(inset, inset) if inset is not None
                              else QPointF(item.width()/2, item.height()/2))
        return QPoint(round(pos.x()),round(pos.y()))
    def tap(name, inset=None):
        wait(lambda: find(name) and find(name).isEnabled())
        pos = point(find(name), inset)
        QTest.touchEvent(view, touch_device).press(0, pos, view).commit()
        QTest.touchEvent(view, touch_device).release(0, pos, view).commit()
        app.processEvents()
    def api(body=None):
        data = json.dumps(body).encode() if body else None
        req = urllib.request.Request("http://127.0.0.1:17841/" + ("action" if body else "status"),data=data,
                                     headers={"Content-Type":"application/json"})
        return json.load(urllib.request.urlopen(req,timeout=2))
    with socket.socket(socket.AF_INET,socket.SOCK_DGRAM) as rx:
        rx.bind(("127.0.0.1",0))
        cfg = api()["maestro"]["config"]
        # No DJ transport or playing lighting show is required to choose a cue.
        Clock.playing = False
        FakeMaestro.playback = "PATTERN_STATUS_PAUSED"
        names = ["Safe Base","Invite Warm","Invite","Ground","Flow Organic","Flow Deep","Flow Bright","Connect",
                 "Convergence Warm","Lift","Drive","Safe Hold","Suspend","Break Moon","Peak White","Peak","Release","Afterglow"]
        FakeMaestro.cue_index = len(names) - 1
        FakeMaestro.include_playing_show_id = False
        FakeMaestro.fog_active = True
        FakeMaestro.selected_show = "f43c087b-41a2-5f9a-bd8b-8e160835447e"
        FakeMaestro.shows = [dict(id=FakeMaestro.selected_show, name="House lights", defaultDuration=-1,
                                  cues=[dict(id=f"00000000-0000-4000-8000-{n:012d}",name=name,duration=-1,params=[]) for n,name in enumerate(names)])]
        for n, preset in enumerate(("Morning", "Doors open", "Second room", "Closing",
                                    "Intermission", "Scene change", "Soundcheck"), 1):
            FakeMaestro.shows.append(dict(id=f"00000000-0000-4000-8020-{n:012d}", name=preset,
                                          defaultDuration=-1, cues=[dict(id=f"00000000-0000-4000-8030-{n:012d}", name="Start")]))
        cfg.update(host="127.0.0.1",port=rx.getsockname()[1],mcpPort=feedback_port,shows={},fallbackShow="")
        api({"action":"maestroConfigure","config":cfg})
        api({"action":"maestroStart"})
        def packet(address, args):
            rx.setblocking(False)
            expected = (address.encode()+b"\0")
            expected = expected.ljust((len(expected)+3)//4*4,b"\0") + args.ljust(4,b"\0")
            def got():
                try: data = rx.recv(256)
                except BlockingIOError: return False
                assert data == expected,(data, expected)
                return True
            wait(got)
        wait(lambda: find("maestroLightingIcon"))
        assert find("maestroLightingIcon").property("source").path().endswith("/Entries/img/icon_lighting.png")
        shortcut = find("maestroLiveShortcut")
        icon = find("maestroLightingIcon")
        assert (shortcut.width(), shortcut.height()) == (80, 80)
        assert (icon.width(), icon.height()) == (42, 42)
        if icon_path:
            wait(lambda: find("maestroNativeLightingImage").property("status") == 1)
        assert not find("liveSmoke") and not find("liveHold_strobe")
        bar = find("testStatusBar")
        bar.setProperty("state","browserView")
        wait(lambda: not find("maestroLiveShortcut"))
        bar.setProperty("state","performanceView")
        tap("maestroLiveShortcut", 5)
        wait(lambda: find("liveHold_strobe") and find("liveHold_strobe").isEnabled())
        wait(lambda: find("liveEmptyShows") and "Add favorites first" in find("liveEmptyShows").property("text"))
        assert not find("liveShow0") and not find("liveCue18")
        assert view.grabWindow().save("maestro-live-empty.png")
        tap("liveEditFavorites")
        wait(lambda: find("liveShow7") and find("liveShow7").isEnabled())
        assert view.grabWindow().save("maestro-show-picker.png")

        def right_edge(item):
            return item.mapToScene(QPointF(item.width(), 0)).x()

        for width, height in ((1024, 560), (1280, 800)):
            view.resize(width, height)
            QTest.qWait(120)
            last_column = 1 if find("maestroLivePanel").property("compact") else 2
            edge = right_edge(find("liveBank3"))
            assert abs(right_edge(find("liveShow" + str(last_column))) - edge) <= 2
            assert abs(right_edge(find("liveHold_blackout")) - edge) <= 2
            assert find("liveEditFavorites").property("leftPadding") >= 16
            assert find("liveEditFavorites").property("rightPadding") >= 16

        tap("liveShow1")
        wait(lambda: find("liveShow1").property("text").startswith("★"))
        tap("liveEditFavorites")
        wait(lambda: find("liveShow0") and find("liveShow0").property("text") == "★  Morning")
        assert not find("liveShow1")
        wait(lambda: abs(right_edge(find("liveShow0")) - right_edge(find("liveBank3"))) <= 2)
        assert abs(right_edge(find("liveBackToDeck")) - right_edge(find("liveBank3"))) <= 2
        assert view.grabWindow().save("maestro-favorite-shows.png")
        tap("liveEditFavorites")
        tap("liveShow1")
        wait(lambda: find("liveShow1").property("text").startswith("☆"))
        tap("liveEditFavorites")
        wait(lambda: find("liveEmptyShows") and not find("liveShow0"))
        tap("liveEditFavorites")
        tap("liveShow0")
        wait(lambda: find("liveShow0").property("text") == "★  House lights")
        tap("liveEditFavorites")
        wait(lambda: not find("liveShow1"))
        tap("liveShow0")
        packet("/show", b",s\0\0" + FakeMaestro.selected_show.encode() + bytes(4))
        packet("/show/cue", b",i\0\0" + struct.pack(">i",0))
        FakeMaestro.cue_index = 0
        FakeMaestro.playback = "PATTERN_STATUS_PLAYING"
        wait(lambda: "Manual takeover" in find("liveCueStatus").property("text"))
        wait(lambda: find("liveFollow").width() >= find("liveFollow").implicitWidth() - 1)
        assert view.grabWindow().save("maestro-manual-takeover.png")
        tap("liveFollow")
        wait(lambda: find("liveFollowStatus"))
        FakeMaestro.cue_index = 17
        FakeMaestro.playback = "PATTERN_STATUS_PAUSED"
        tap("liveBank0")
        wait(lambda: find("liveCue18") and find("liveCue18").property("accented") and find("liveFollowStatus"))
        def bounds(item):
            return QRectF(item.mapToScene(QPointF(0, 0)),
                          item.mapToScene(QPointF(item.width(), item.height())))

        def check_cues(labels, active):
            # Include the transport and bank controls: an overlapping button can still be "visible" to Qt.
            others = ["liveBank0", "liveBank1", "liveBank2", "liveBank3", "liveBackToDeck",
                      "liveCueStatus", "livePrevious", "liveNext", "livePlayPause", "liveSmoke",
                      "liveHold_strobe", "liveHold_blackout", "liveFollow", "liveFollowStatus"]
            occupied = {name: bounds(find(name)) for name in others if find(name)}
            viewport = QRectF(0, 0, view.width(), view.height())
            for number, label in enumerate(labels, 1):
                button = find("liveCue" + str(number))
                assert button and button.isEnabled(), (number, label)
                assert button.property("text") == label, (number, label, button.property("text"))
                assert button.property("accented") == (number == active), (number, active)
                rect = bounds(button)
                assert rect.width() >= 44 and rect.height() >= 44, (number, rect, viewport)
                assert viewport.contains(rect), (number, rect, viewport)
                ancestor = button.parentItem()
                while ancestor:
                    if ancestor.clip():
                        assert bounds(ancestor).contains(rect), (number, rect, bounds(ancestor))
                    ancestor = ancestor.parentItem()
                for other, area in occupied.items():
                    assert not rect.intersects(area), (number, other, rect, area)
                occupied[button.objectName()] = rect
            assert not find("liveCue" + str(len(labels) + 1))

        def touch_all_cues(labels):
            for index in range(len(labels)):
                tap("liveCue" + str(index + 1))
                packet("/show/cue", b",i\0\0" + struct.pack(">i", index))

        def check_targets(min_height):
            for name in ("liveBackToDeck", "liveBank0", "liveBank3", "livePrevious", "liveNext",
                         "livePlayPause", "liveSmoke", "liveHold_strobe", "liveHold_blackout"):
                item = find(name)
                assert item.height() >= min_height, (name, item.height())
                top_left = item.mapToScene(QPointF(0, 0))
                bottom_right = item.mapToScene(QPointF(item.width(), item.height()))
                assert top_left.x() >= 4 and top_left.y() >= 4, name
                assert bottom_right.x() <= view.width()-4 and bottom_right.y() <= view.height()-4, name
        check_targets(48)
        check_cues(names, 18)
        assert not find("liveFollow")
        tap("liveCue2", 5)
        packet("/show/cue", b",i\0\0" + struct.pack(">i",1))
        wait(lambda: "Requested cue 2" in find("liveCueStatus").property("text"))
        assert not find("liveCue2").property("accented")
        FakeMaestro.cue_index = 1
        FakeMaestro.playback = "PATTERN_STATUS_PLAYING"
        wait(lambda: find("liveCue2").property("accented"))
        tap("livePrevious", 5)
        packet("/show/cue/previous", b",")
        tap("liveNext", 5)
        packet("/show/cue/next", b",")
        tap("livePlayPause", 5)
        packet("/show/play_pause", b",")
        for trigger in ("strobe", "blackout"):
            hold = point(find("liveHold_" + trigger), 5)
            QTest.touchEvent(view, touch_device).press(0, hold, view).commit()
            packet("/triggers/" + trigger, b",T")
            QTest.touchEvent(view, touch_device).release(0, hold, view).commit()
            packet("/triggers/" + trigger, b",F")
        smoke = find("liveSmoke")
        wait(lambda: smoke.property("text") == "Rook aan" and smoke.property("accented"))
        for active in (False, True):
            tap("liveSmoke", 5)
            packet("/triggers/fog", b",T" if active else b",F")
            FakeMaestro.fog_active = active
            wait(lambda: smoke.property("text") == ("Rook aan" if active else "Rook uit"))
            assert smoke.property("accented") == active
            color = view.grabWindow().pixelColor(point(smoke, 10))
            assert (color.green() > max(color.red(), color.blue()) + 32) == active, color.name()
        def bank(number):
            tap("liveBank" + str(number), 5)
            wait(lambda: find("maestroLivePanel").property("bank") == number)

        def received():
            packets = []
            while True:
                try:
                    packets.append(rx.recv(256))
                except BlockingIOError:
                    return packets

        bank(2)
        assert find("liveFader_brightness") and not find("liveFader_master")
        bank(3)
        master = find("liveFader_master")
        assert master.property("text") == "Master (all zones)"
        for value, label in ((0, "0 %"), (None, "—"), (.37, "37 %")):
            FakeMaestro.brightness = value
            wait(lambda: master.property("sliderValueText") == label)
            status = api()["maestro"]
            assert status["liveMasterConfirmed"] == (value is not None)
            assert status["liveMaster"] == (None if value is None else round(value * 100))
        assert not received(), "Changing banks or receiving external feedback sent OSC"

        def drag_motion(key, first_level, last_level):
            bank(1)
            assert not find("liveFader_master")
            row = find("liveFader_" + key)
            slider = row.findChild(QQuickItem, "ControlCenterSlider")
            # The bank switch rebuilds the rows; let Qt polish their geometry
            # before converting the slider handle to touchscreen coordinates.
            QTest.qWait(80)
            handle = point(slider.property("handle"))
            start = point(slider)
            def at_edge(level):
                x = 2 if level == 0 else slider.width() - 2
                p = slider.mapToScene(QPointF(x, slider.height() / 2))
                return QPoint(round(p.x()), start.y())

            first = at_edge(first_level)
            last = at_edge(last_level)
            QTest.touchEvent(view, touch_device).press(0, handle, view).commit()
            QTest.touchEvent(view, touch_device).move(0, first, view).commit()
            QTest.qWait(120)
            assert row.property("pressed") and round(row.property("value")) == first_level, (key, handle, first, row.property("pressed"), row.property("value"))
            if key == "motion/range":
                # The controller polls while the finger stays down. A change to the same zone
                # must reach the panel without forcing the handle away from its touch position.
                FakeMaestro.motion_range = .37
                wait(lambda: row.property("measured") == 37)
                assert round(row.property("value")) == first_level
            QTest.touchEvent(view, touch_device).move(0, last, view).commit()
            QTest.touchEvent(view, touch_device).release(0, last, view).commit()
            # Switch banks before the 80 ms timer could flush the final move.
            bank(2)
            QTest.qWait(160)
            address = ("/live/1/" + key).encode() + b"\0"
            prefix = address.ljust((len(address) + 3) // 4 * 4, b"\0") + b",f\0\0"
            values = []
            for data in received():
                assert data[:-4] == prefix, (key, data)
                values.append(struct.unpack(">f", data[-4:])[0])
            assert first_level / 100 in values and values[-1] == last_level / 100, (key, values)

        drag_motion("motion/range", 0, 100)
        drag_motion("motion/speed", 100, 0)
        tap("liveBank0")
        wait(lambda: find("liveCue18"))
        touch_all_cues(names)
        FakeMaestro.cue_index = 17
        wait(lambda: find("liveCue18").property("accented"))
        tap("liveFollow", 5)
        wait(lambda: find("liveFollowStatus"))
        view.requestUpdate()
        tap("liveCue2")
        packet("/show/cue", b",i\0\0" + struct.pack(">i",1))
        # Keep the simulated controller on its old cue beyond the confirmation window.
        QTest.qWait(5250)
        assert "did not confirm cue 2" in find("liveCueStatus").property("text")
        assert not find("liveCue2").property("accented")
        FakeMaestro.cue_index = 1
        wait(lambda: find("liveCue2").property("accented"))
        assert "did not confirm" not in find("liveCueStatus").property("text")
        tap("liveFollow")
        wait(lambda: find("liveFollowStatus"))
        # A cue change from the external Maestro must appear without a tap or navigation.
        FakeMaestro.cue_index = 17
        wait(lambda: find("liveCue18").property("accented"))
        check_cues(names, 18)
        assert view.grabWindow().save("maestro-live-shortcut.png")
        view.resize(1024, 600)
        QTest.qWait(120)
        check_targets(48)
        check_cues(names, 18)
        FakeMaestro.cue_index = 12
        wait(lambda: find("liveCue13").property("accented"))
        check_cues(names, 13)
        FakeMaestro.cue_index = 17
        wait(lambda: find("liveCue18").property("accented"))
        assert view.grabWindow().save("maestro-live-shortcut-1024.png")
        touch_all_cues(names)

        # A longer show and an empty one arrive independently through Maestro's catalog.
        more_names = names + ["Extra cue %d" % n for n in range(19, 31)]
        larger_id = "733aaf48-74e5-40c8-833e-c80ebd7d4426"
        empty_id = "3b4477b5-eb09-4cf3-aa3c-e05cb83aa449"
        FakeMaestro.shows += [
            dict(id=larger_id, name="Long show", defaultDuration=-1,
                 cues=[dict(id=f"00000000-0000-4000-8001-{n:012d}", name=label, duration=-1, params=[])
                       for n, label in enumerate(more_names)]),
            dict(id=empty_id, name="Empty show", defaultDuration=-1, cues=[]),
        ]
        FakeMaestro.cue_index = 29
        FakeMaestro.selected_show = larger_id
        wait(lambda: find("liveCue30") and find("liveCue30").property("accented"))
        for width, height in ((1024, 600), (1280, 800)):
            view.resize(width, height)
            QTest.qWait(120)
            check_cues(more_names, 30)
            tap("liveCue30")
            packet("/show/cue", b",i\0\0" + struct.pack(">i", 29))
        FakeMaestro.selected_show = empty_id
        wait(lambda: find("maestroLivePanel").property("selectedShowId") == empty_id and not find("liveCue1"))
        assert any(item.isVisible() and item.property("text") == "No cues in the selected show"
                   for item in find("maestroLivePanel").findChildren(QQuickItem))
        tap("liveBackToDeck", 5)
        wait(lambda: not find("maestroLivePanel"))
        api({"action":"maestroStop"})
    view.close()


with tempfile.TemporaryDirectory() as directory:
    check_panel(Path(directory))
