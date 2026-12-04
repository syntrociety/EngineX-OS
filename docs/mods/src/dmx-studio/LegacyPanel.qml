import QtQuick 2.12
import QtQuick.Controls 2.5
import QtQuick.Layouts 1.12

// The MaestroDMX panel before the native screens. Panel.qml loads it when Engine's own
// Settings parts are unavailable (an older Engine, or Qt without them).
Rectangle {
    id: root
    implicitWidth: 1024
    implicitHeight: 640
    color: maestroPane.surface
    property bool showTools: false
    property var state: ({})
    property string lastText: ""
    property var config: ({})
    property string message: "DMX Studio is unavailable."
    property int universe: 1
    property bool initialized: false
    property bool helperOnline: false
    property string actionError: ""
    property string toolsError: ""
    readonly property bool compactTools: width < 860
    readonly property bool outputConfigured: !!state.config && !!state.config.outputs && state.config.outputs.length > 0
    property bool lightMode: hostAppearance.item ? hostAppearance.item.lightMode : false

    // The deck's style module reports Day Mode. The panel also runs in standalone Qt.
    Loader {
        id: hostAppearance
        active: Qt.resolvedUrl("Panel.qml").toString().indexOf("/data/enginex/") >= 0
        source: active ? "HostAppearance.qml" : ""
    }

    function explainError(value) {
        if (!value || typeof value.error !== "string" || !value.error)
            return "DMX Studio did not respond. Try again."
        if (value.error === "configure an output first")
            return "Add and apply an output in Fixtures & Output before starting DMX."
        return value.error
    }
    // #209 beat clock: the Go helper polls stream-sync directly (no deck Panel
    // required). Toggling the panel switch sends `follow` without writing show.json.
    property bool followDeck: true
    property string clockText: "Beat: manual BPM"
    function formatClock(c) {
        if (!c) return "Beat: manual BPM"
        if (c.source === "deck") {
            var origin = c.sourceOrigin ? " (" + c.sourceOrigin + ")" : ""
            var st = c.playing ? "" : " (paused, holding)"
            var ph = c.phrase ? " · phrase " + c.phrase : ""
            return "Beat: Deck " + c.deck + origin + st + " · " + Number(c.bpm || 0).toFixed(1) + " BPM · beat " + (Math.floor(c.beat || 0) + 1) + ph
        }
        return "Beat: manual " + (c.bpm || 120) + " BPM" + (c.phrase ? " · phrase " + c.phrase : "")
    }
    StatusPoll {
        id: statusPoll
        onTimedOut: {
            root.helperOnline = false
            root.message = "DMX Studio is unavailable."
        }
    }

    function request(body) {
        var xhr = body ? new XMLHttpRequest() : statusPoll.begin()
        if (!xhr) return
        xhr.open(body ? "POST" : "GET", "http://127.0.0.1:17834/" + (body ? "action" : "status"))
        if (body) xhr.setRequestHeader("Content-Type", "application/json")
        xhr.onreadystatechange = function() {
            if (xhr.readyState !== XMLHttpRequest.DONE) return
            if (!body && !statusPoll.finish(xhr)) return
            var value = null
            try { value = JSON.parse(xhr.responseText) } catch (error) { }
            if (xhr.status !== 200 || !value) {
                if (!body) {
                    root.helperOnline = false
                    root.message = "DMX Studio is unavailable."
                } else if (body.action.indexOf("maestro") === 0) {
                    root.actionError = root.explainError(value)
                } else {
                    root.toolsError = root.explainError(value)
                }
                    return
            }
            root.helperOnline = true
            if (body && body.action.indexOf("maestro") === 0) root.actionError = ""
            if (body && body.action.indexOf("maestro") !== 0) root.toolsError = ""
            if (value.clock) {
                root.clockText = root.formatClock(value.clock)
                if (value.clock.followDeck !== undefined) root.followDeck = !!value.clock.followDeck
            }
            if (!value.config) return
            var changed = xhr.responseText !== root.lastText
            root.lastText = xhr.responseText
            root.state = value
            root.message = value.error || (value.running ? "OUTPUT LIVE — 30 Hz" : "Output stopped / preview only")
            if (!root.initialized) {
                root.config = value.config
                outputs.text = JSON.stringify(value.config.outputs, null, 2)
                patch.text = JSON.stringify(value.config.patch, null, 2)
                root.followDeck = value.config.followDeck !== false
                root.initialized = true
            }
            if (changed) stage.requestPaint()
        }
        xhr.send(body ? JSON.stringify(body) : "")
    }
    function apply() {
        try {
            config.outputs = JSON.parse(outputs.text); config.patch = JSON.parse(patch.text)
            config.bpm = bpm.value; config.effect = effect.currentText
            config.followDeck = root.followDeck
            config.phraseBeats = phraseBeats.value
            config.midiClock = midiClock.checked
            config.intensity = intensity.value; config.red = red.value; config.green = green.value; config.blue = blue.value
            config.smokeLevel = smoke.value; config.smokeInterval = interval.value; config.smokeDuration = duration.value
            config.smokeArmed = armed.checked
            request({action:"configure", config:config})
        } catch (error) { root.toolsError = "Check the JSON in Outputs and Fixture Patch." }
    }
    component ToolAction : Button {
        id: action
        implicitHeight: 48
        leftPadding: 14
        rightPadding: 14
        font.pixelSize: 16
        background: Rectangle {
            radius: 5
            color: action.down ? maestroPane.cardLit : maestroPane.card
            border.color: action.activeFocus ? maestroPane.accent : maestroPane.line
            border.width: 1
        }
        contentItem: Label {
            text: action.text
            font: action.font
            color: action.enabled ? maestroPane.foreground : maestroPane.soft
            horizontalAlignment: Text.AlignHCenter
            verticalAlignment: Text.AlignVCenter
        }
    }

    Component.onCompleted: request(null)
    Timer { interval: 500; running: root.visible; repeat: true; onTriggered: root.request(null) }
    Timer { interval: 150; running: flash.down; repeat: true; onTriggered: root.request({action:"flash", held:true}) }
    Control {
        anchors.fill: parent
        padding: root.showTools ? 16 : 0
        palette.window: maestroPane.surface
        palette.windowText: maestroPane.foreground
        palette.base: maestroPane.card
        palette.text: maestroPane.foreground
        palette.button: maestroPane.card
        palette.buttonText: maestroPane.foreground
        palette.highlight: maestroPane.accent
        palette.highlightedText: maestroPane.ink
        palette.mid: maestroPane.line

        contentItem: ColumnLayout {
            spacing: 10
            Label {
                objectName: "panelNotice"
                visible: root.showTools || root.actionError.length > 0
                text: root.showTools ? root.toolsError || (root.helperOnline && !root.outputConfigured
                      ? "Add and apply an output in Fixtures & Output to start direct DMX." : root.message) : root.actionError
                color: root.showTools && !root.toolsError ? maestroPane.soft : maestroPane.warn
                wrapMode: Text.Wrap
                Layout.fillWidth: true
                Layout.margins: root.showTools ? 0 : 12
            }
            RowLayout {
                Layout.fillWidth: true
                visible: root.showTools
                ToolAction { text: "Apply Settings"; enabled: root.initialized; onClicked: root.apply() }
                ToolAction {
                    objectName: "startDirectDMX"
                    text: "Start DMX"
                    enabled: root.helperOnline && root.outputConfigured && !root.state.running
                    onClicked: root.request({action:"start"})
                }
                ToolAction { text: "Blackout"; enabled: !!root.state.running; onClicked: { armed.checked = false; root.request({action:"stop"}) } }
                Item { Layout.fillWidth: true }
                Label { text: "Monitor universe"; color: maestroPane.foreground }
                SpinBox { from: 1; to: 32768; value: 1; onValueModified: root.universe = value }
            }
            TabBar {
                id: tabs
                visible: root.showTools
                Layout.fillWidth: true
                background: Item {}
                onCurrentIndexChanged: if (currentIndex === 0) root.showTools = false
                Repeater {
                    model: ["Back to MaestroDMX", "Fixtures & Output", "BPM / EFX / Smoke", "2D Stage", "Channel Monitor"]
                    TabButton {
                        id: toolTab
                        text: modelData
                        readonly property string compactText: ["‹ MaestroDMX", "Fixtures", "BPM & Effects", "2D Stage", "Monitor"][index]
                        leftPadding: 4
                        rightPadding: 4
                        background: Rectangle {
                            implicitHeight: 48
                            color: toolTab.checked ? maestroPane.cardLit : "transparent"
                            Rectangle {
                                anchors { left: parent.left; right: parent.right; bottom: parent.bottom }
                                height: toolTab.checked ? 3 : 1
                                color: toolTab.checked ? maestroPane.accent : maestroPane.line
                            }
                        }
                        contentItem: Label {
                            text: root.compactTools ? toolTab.compactText : toolTab.text
                            horizontalAlignment: Text.AlignHCenter
                            verticalAlignment: Text.AlignVCenter
                            elide: Text.ElideRight
                            color: toolTab.checked ? maestroPane.accent : maestroPane.foreground
                            font.pixelSize: 17
                        }
                    }
                }
            }
            StackLayout {
                Layout.minimumWidth: 0
                Layout.minimumHeight: 0
                clip: true
                currentIndex: root.showTools ? tabs.currentIndex : 0
                Layout.fillWidth: true
                Layout.fillHeight: true
                MaestroPane {
                    id: maestroPane
                    lightMode: root.lightMode
                    status: root.helperOnline ? (root.state.maestro || {}) : ({})
                    available: root.helperOnline && !!root.state.maestro
                    onCommand: function(body) { root.request(body) }
                    onToolsRequested: {
                        tabs.currentIndex = 1
                        root.showTools = true
                    }
                }
                ScrollView {
                    id: fixtureForm
                    clip: true
                    contentWidth: availableWidth
                    ScrollBar.horizontal.policy: ScrollBar.AlwaysOff
                    ColumnLayout {
                        width: fixtureForm.availableWidth
                        spacing: 10
                        Label { text: "Outputs JSON · select host/device explicitly; internal universe 1 → Art-Net 0"; color: maestroPane.foreground }
                        TextArea {
                            id: outputs; Layout.fillWidth: true; Layout.preferredHeight: 125; selectByMouse: true; color: maestroPane.foreground
                            placeholderText: '[{"protocol":"artnet","universe":1,"host":"192.168.1.50"}]'
                            background: Rectangle { color: maestroPane.card; border.color: maestroPane.line; radius: 5 }
                            wrapMode: TextEdit.Wrap
                        }
                        Label { text: "USB route: ftdi + device:/dev/ttyUSB0, or udmx + bus:1,address:2. sACN uses host/universe."; color: maestroPane.soft; wrapMode: Text.Wrap; Layout.fillWidth: true }
                        RowLayout {
                            ComboBox { id: profile; model: ["LED Par", "LED Bar", "Moving Head Beam", "Moving Head Wash", "Moving Head Spot", "Moving Head 3-in-1", "Smoke"] }
                            Label { text: "Address"; color: maestroPane.foreground }
                            SpinBox { id: address; from: 1; to: 512 }
                            ToolAction {
                                text: "Add Fixture"
                                onClicked: {
                                    try {
                                        var fixtures = JSON.parse(patch.text || "[]")
                                        fixtures.push({profile:profile.currentText, address:address.value, universe:root.universe, x:0.5, y:0.5, gobo:0, beam:0, mode:0})
                                        patch.text = JSON.stringify(fixtures, null, 2)
                                    } catch (error) { root.message = String(error) }
                                }
                            }
                        }
                        TextArea { id: patch; Layout.fillWidth: true; Layout.preferredHeight: 160; selectByMouse: true; color: maestroPane.foreground; wrapMode: TextEdit.Wrap; placeholderText: "[]"; background: Rectangle { color: maestroPane.card; border.color: maestroPane.line; radius: 5 } }
                        Label { text: "Generic profiles: verify channel order with your fixture manual. x/y: 0..1 stage position; gobo/beam/mode/strobe: 0..255. Stop before editing routes/patch."; color: maestroPane.soft; wrapMode: Text.Wrap; Layout.fillWidth: true }
                    }
                }
                ScrollView {
                    id: effectsForm
                    clip: true
                    contentWidth: availableWidth
                    ScrollBar.horizontal.policy: ScrollBar.AlwaysOff
                    ColumnLayout {
                        width: effectsForm.availableWidth
                        spacing: 10
                        RowLayout {
                            Layout.fillWidth: true
                            spacing: 8
                            Label { text: "BPM"; color: maestroPane.foreground }
                            SpinBox { id: bpm; from: 20; to: 300; value: root.config.bpm || 120 }
                            ComboBox { id: effect; model: ["Circle", "8-Figure", "Pan-Tilt Sweep", "Static"] }
                            CheckBox { text: "Follow MASTER deck beat"; checked: root.followDeck; onToggled: { root.followDeck = checked; root.request({action:"follow", enabled:checked}) } }
                            Item { Layout.fillWidth: true }
                        }
                        Label { text: root.followDeck ? root.clockText : "BPM is manually set."; color: maestroPane.soft; Layout.fillWidth: true; wrapMode: Text.Wrap }
                        RowLayout {
                            Label { text: "Phrase beats (0=off)"; color: maestroPane.foreground }
                            SpinBox { id: phraseBeats; from: 0; to: 256; value: root.config.phraseBeats || 0 }
                            CheckBox { id: midiClock; text: "MIDI clock out (24 PPQN)"; checked: !!root.config.midiClock }
                        }
                        Label { text: "Master intensity"; color: maestroPane.foreground }
                        Slider { id: intensity; from: 0; to: 255; stepSize: 1; value: root.config.intensity || 0; Layout.fillWidth: true }
                        RowLayout {
                            Label { text: "RGB"; color: maestroPane.foreground }
                            SpinBox { id: red; from: 0; to: 255; value: root.config.red === undefined ? 255 : root.config.red }
                            SpinBox { id: green; from: 0; to: 255; value: root.config.green === undefined ? 255 : root.config.green }
                            SpinBox { id: blue; from: 0; to: 255; value: root.config.blue === undefined ? 255 : root.config.blue }
                        }
                        Label { text: "Smoke level · mapped only to fixtures with the Smoke profile"; color: maestroPane.foreground }
                        Slider { id: smoke; from: 0; to: 255; stepSize: 1; value: root.config.smokeLevel || 0; Layout.fillWidth: true }
                        RowLayout {
                            Label { text: "Interval seconds"; color: maestroPane.foreground }
                            SpinBox { id: interval; from: 1; to: 3600; value: root.config.smokeInterval || 30 }
                            Label { text: "Duration seconds"; color: maestroPane.foreground }
                            SpinBox { id: duration; from: 0; to: 60; value: root.config.smokeDuration || 0 }
                            CheckBox { id: armed; text: "Arm smoke"; checked: false }
                            ToolAction {
                                id: flash; text: "Hold for Smoke Flash"; enabled: armed.checked && !!root.state.running
                                onPressed: root.request({action:"flash", held:true})
                                onReleased: root.request({action:"flash", held:false})
                                onCanceled: root.request({action:"flash", held:false})
                            }
                        }
                        Label { text: "Apply after changing controls. Set duration to 0 for flash-only. Flash expires within 0.5s without a held heartbeat. Smoke disarms on restart/blackout."; color: maestroPane.soft; wrapMode: Text.Wrap; Layout.fillWidth: true }
                    }
                }
                Canvas {
                    id: stage
                    onVisibleChanged: if (visible) requestPaint()
                    Connections {
                        target: root
                        function onLightModeChanged() { stage.requestPaint() }
                    }
                    Label {
                        anchors.centerIn: parent
                        visible: !root.state.config || !root.state.config.patch || !root.state.config.patch.length
                        text: "No fixtures in the patch"
                        color: maestroPane.soft
                    }
                    onPaint: {
                        var ctx = getContext("2d")
                        ctx.fillStyle = maestroPane.card; ctx.fillRect(0, 0, width, height)
                        var fixtures = root.state.config && root.state.config.patch || []
                        for (var i = 0; i < fixtures.length; ++i) {
                            var f = fixtures[i], x = (f.x === undefined ? 0.5 : f.x) * width, y = (f.y === undefined ? 0.5 : f.y) * height
                            var frame = root.state.frames && root.state.frames[String(f.universe)] || []
                            ctx.fillStyle = root.state.running ? "#52e8b0" : "#63738a"
                            ctx.beginPath(); ctx.arc(x, y, 12, 0, Math.PI * 2); ctx.fill()
                            ctx.fillStyle = maestroPane.foreground; ctx.fillText(f.profile + " U" + f.universe + ":" + f.address, x + 16, y)
                            if (f.profile.indexOf("Moving Head") === 0) {
                                var pan = ((frame[f.address - 1] || 0) * 256 + (frame[f.address] || 0)) / 65535
                                var tilt = ((frame[f.address + 1] || 0) * 256 + (frame[f.address + 2] || 0)) / 65535
                                ctx.strokeStyle = "#52e8b0"; ctx.beginPath(); ctx.moveTo(x, y); ctx.lineTo(x + (pan - 0.5) * 160, y + (tilt - 0.5) * 160); ctx.stroke()
                            }
                        }
                    }
                }
                ScrollView {
                    id: channelMonitor
                    clip: true
                    contentWidth: availableWidth
                    ScrollBar.horizontal.policy: ScrollBar.AlwaysOff
                    Grid {
                        id: channelGrid
                        width: channelMonitor.availableWidth
                        columns: Math.max(1, Math.min(16, Math.floor((width + spacing) / (52 + spacing))))
                        spacing: 3
                        Repeater {
                            model: 512
                            Rectangle {
                                width: Math.floor((channelGrid.width + channelGrid.spacing) / channelGrid.columns) - channelGrid.spacing
                                height: 34
                                property int level: root.state.frames && root.state.frames[String(root.universe)] ? root.state.frames[String(root.universe)][index] : 0
                                color: Qt.tint(maestroPane.card, Qt.rgba(maestroPane.accent.r, maestroPane.accent.g, maestroPane.accent.b, level / 700))
                                Label { anchors.centerIn: parent; text: (index + 1) + ": " + parent.level; font.pixelSize: 10; color: maestroPane.foreground }
                            }
                        }
                    }
                }
            }
        }
    }
}
