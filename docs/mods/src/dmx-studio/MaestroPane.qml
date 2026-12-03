import QtQuick 2.12
import QtQuick.Controls 2.5
import QtQuick.Layouts 1.12

Rectangle {
    id: desk
    color: desk.surface
    property bool lightMode: false
    property var status: ({})
    property bool available: false
    signal command(var body)
    signal toolsRequested()
    readonly property var cfg: status.config || ({})
    MaestroModel { id: deckRoutes; status: desk.status }
    readonly property var midi: status.midi || ({})
    readonly property bool fourFaders: !!cfg.deckCC && cfg.deckCC.length === 4
    readonly property var decks: status.decks || []
    // Read-only feedback from Maestro's MCP endpoint (empty when off or unreachable).
    readonly property var catalog: status.catalog || ({})
    // Brightness per fixture group (scaled on Maestro's Stage) and the global level sent over OSC.
    readonly property var dim: status.dim || ({})
    readonly property int masterLevel: available && typeof status.liveMaster === "number" ? status.liveMaster : -1
    readonly property var dimGroups: dim.groups || []
    readonly property var follow: status.deckFollow || null
    readonly property var playingDeck: decks.filter(function(d) { return d.sourceId === status.source })[0] || null
    readonly property bool linked: !!catalog.reachable
    readonly property var shows: catalog.shows || []
    readonly property var playing: linked && catalog.playing ? catalog.playing : null
    // Only replace the combo box model when the names change, so typing is never reset by a status refresh.
    readonly property string showKey: shows.map(function(s) { return s.name }).join("\n")
    property var showNames: []
    onShowKeyChanged: showNames = showKey ? showKey.split("\n") : []
    readonly property color surface: lightMode ? "#f2f5f7" : "#171c22"
    readonly property color foreground: lightMode ? "#172333" : "#f0f4f8"
    readonly property color accent: lightMode ? "#005d93" : "#80d8ff"
    readonly property color warn: lightMode ? "#8b4600" : "#ffba7c"
    readonly property color soft: lightMode ? "#465568" : "#b6c3d2"
    readonly property color ink: lightMode ? "#ffffff" : "#102332"
    readonly property color card: lightMode ? "#e5ebf0" : "#232c36"
    readonly property color cardLit: lightMode ? "#dce8f1" : "#2b3946"
    readonly property color line: lightMode ? "#a6b4c2" : "#48586b"
    readonly property color danger: lightMode ? "#8e2734" : "#ffaaa8"
    readonly property int gutter: 20
    readonly property int gap: 12
    readonly property int controlHeight: 48
    property alias screen: views.currentIndex
    property string editingTag: ""
    property bool settingUp: false
    // Beats until the next phrase boundary, counting the current beat (0 without a clock).
    readonly property int beatsLeft: status.valid && cfg.phrase ? cfg.phrase - status.beat + 1 : 0
    readonly property bool oscRequested: !!status.armed || !!status.starting

    function configure(changes) {
        var value = Object.assign({}, cfg, changes)
        command({action:"maestroConfigure", config:value})
    }
    // A saved show name or a Lightstage show id, resolved against Maestro's list.
    function showInfo(target) {
        if (!target) return null
        for (var i = 0; i < shows.length; i++)
            if (shows[i].name === target || shows[i].id === target) return shows[i]
        return null
    }
    function showLabel(target) {
        var info = showInfo(target)
        return info ? info.name : target
    }
    function clock(seconds) {
        var m = Math.floor(seconds / 60), s = seconds % 60
        return m + ":" + (s < 10 ? "0" : "") + s
    }
    // Calm blue, violet, amber, then red for the strongest cues. Every stop is
    // saturated, so no energy level turns into a muddy grey.
    readonly property var energyStops: [[0, 0.30, 0.56, 0.98], [0.40, 0.64, 0.42, 0.96], [0.70, 0.97, 0.67, 0.18], [1, 0.95, 0.30, 0.30]]
    function energyColor(energy) {
        var t = Math.max(0, Math.min(1, energy / 100))
        for (var i = 1; i < energyStops.length; i++) {
            var a = energyStops[i - 1], b = energyStops[i]
            if (t <= b[0]) {
                var f = (t - a[0]) / (b[0] - a[0])
                return Qt.rgba(a[1] + (b[1] - a[1]) * f, a[2] + (b[2] - a[2]) * f, a[3] + (b[3] - a[3]) * f, 1)
            }
        }
        return Qt.rgba(0.95, 0.30, 0.30, 1)
    }
    // Plain digits in spin boxes: ports and CC numbers, never "34,623".
    function plainNumber(value) { return String(value) }
    function parseNumber(text) { var n = parseInt(text, 10); return isNaN(n) ? 0 : n }
    function badges(target) {
        var info = showInfo(target)
        if (!info) return []
        var list = []
        if (info.laser) list.push({text:"Laser", fg:danger})
        list.push(info.auto ? {text:"Auto · " + clock(info.seconds), fg:accent}
                            : {text:"Manual", fg:soft})
        var range = energyRange(info)
        if (range) {
            var c = energyColor(Math.max.apply(null, info.energy))
            list.push({text:"Energy " + range, fg:lightMode ? Qt.darker(c, 1.6) : Qt.lighter(c, 1.35)})
        }
        list.push({text:info.cues + (info.cues === 1 ? " cue" : " cues"), fg:soft})
        return list
    }
    // Lowest and highest cue energy of a show (0-100, from Maestro's cue settings).
    function energyRange(info) {
        var e = info && info.energy ? info.energy : []
        if (!e.length) return ""
        var lo = Math.min.apply(null, e), hi = Math.max.apply(null, e)
        return lo === hi ? String(lo) : lo + "–" + hi
    }
    // Why a mapped show cannot be confirmed on Maestro, or "" when it can.
    function routeProblem(target) {
        if (!target || !linked || showInfo(target)) return ""
        return "Show not found on Maestro"
    }
    function editRoute(remove) {
        var shows = Object.assign({}, cfg.shows || {})
        var key = tagInput.text.trim()
        var name = showInput.editText.trim()
        if (!remove && (!/^[a-z0-9][a-z0-9_-]{0,31}$/.test(key) || !name)) {
            formError.text = "Enter a valid tag and a unique saved show name."
            return
        }
        if (!remove && key !== editingTag && Object.prototype.hasOwnProperty.call(shows, key)) {
            formError.text = "This tag is already assigned."
            return
        }
        if (editingTag) delete shows[editingTag]
        if (!remove) Object.defineProperty(shows, key, {enumerable:true, configurable:true, value:name})
        formError.text = ""
        configure({shows:shows})
        editingTag = ""; tagInput.text = ""; setShowInput("")
    }
    function dimSet(zone, percent) {
        command({action:"maestroDim", zone:zone, percent:Math.max(10, Math.min(100, Math.round(percent)))})
    }
    function globalSet(percent) {
        command({action:"maestroGlobal", percent:Math.max(10, Math.min(100, Math.round(percent)))})
    }
    function setShowInput(name) {
        showInput.currentIndex = showInput.find(name)
        showInput.editText = name
    }
    function openSettings() {
        host.text = cfg.host || ""
        port.value = cfg.port || 7672
        mcpPort.value = cfg.mcpPort === undefined ? 8888 : cfg.mcpPort
        lead.value = cfg.leadMs === undefined ? 300 : cfg.leadMs
        oscAutoStart.checked = !!cfg.autoStart
        phrase.currentIndex = cfg.phrase === 16 ? 0 : 1
        var options = [""].concat(midi.devices || [])
        if (cfg.device && options.indexOf(cfg.device) < 0) options.push(cfg.device)
        device.model = options
        device.currentIndex = Math.max(0, options.indexOf(cfg.device || ""))
        crossMode.currentIndex = cfg.cross === "local-X" ? 1 : cfg.cross === "local-Y" ? 2 : 0
        crossCC.value = cfg.crossCC === undefined ? 5 : cfg.crossCC
        channel.value = cfg.channel || 16
        localCC.value = cfg.localCC || 0
        peerCC.value = cfg.peerCC === undefined ? 1 : cfg.peerCC
        faderMode.currentIndex = fourFaders ? 1 : 0
        for (var index = 0; index < deckFaders.count; ++index) {
            var field = deckFaders.itemAt(index)
            if (field) field.value = fourFaders ? cfg.deckCC[index] : index
        }
        settingUp = true
    }
    function saveSettings() {
        var deckCC = []
        if (faderMode.currentIndex === 1) {
            for (var index = 0; index < deckFaders.count; ++index)
                deckCC.push(deckFaders.itemAt(index).value)
        }
        configure({host:host.text.trim(),port:port.value,mcpPort:mcpPort.value,phrase:phrase.currentIndex===0?16:32,
                   device:device.currentText,channel:channel.value,localCC:localCC.value,peerCC:peerCC.value,
                   deckCC:deckCC,cross:deckCC.length?"":["","local-X","local-Y"][crossMode.currentIndex],
                   crossCC:crossCC.value,leadMs:lead.value,autoStart:oscAutoStart.checked})
    }

    component BadgeFlow : Flow {
        id: badges
        property var items: []
        visible: items.length > 0
        spacing: 6
        Repeater {
            model: badges.items
            delegate: StatusPill {
                text: modelData.text
                tone: modelData.fg
            }
        }
    }

    component StatusPill : Rectangle {
        id: capsule
        property alias text: pillLabel.text
        property color tone: desk.soft
        implicitHeight: 28
        implicitWidth: pillLabel.implicitWidth + 18
        radius: 14
        color: Qt.tint(desk.card, Qt.rgba(tone.r, tone.g, tone.b, 0.10))
        border.width: 1
        border.color: Qt.tint(desk.line, Qt.rgba(tone.r, tone.g, tone.b, 0.26))
        Label {
            id: pillLabel
            anchors.centerIn: parent
            color: capsule.tone
            font.pixelSize: 14
            font.bold: false
        }
    }

    component DeckButton : Button {
        id: button
        property bool primary: false
        property bool danger: false
        implicitHeight: desk.controlHeight
        leftPadding: 14
        rightPadding: 14
        font.pixelSize: 17
        font.bold: button.primary || button.danger
        background: Rectangle {
            radius: 5
            color: button.down ? desk.cardLit : button.enabled && button.primary ? desk.accent : desk.card
            border.width: button.activeFocus ? 2 : 1
            border.color: button.activeFocus ? desk.accent : desk.line
        }
        contentItem: Label {
            text: button.text.replace(/&&/g, "&")
            font: button.font
            color: !button.enabled ? desk.soft : button.primary && !button.down ? desk.ink
                 : button.danger ? desk.danger : desk.foreground
            horizontalAlignment: Text.AlignHCenter
            verticalAlignment: Text.AlignVCenter
            elide: Text.ElideRight
        }
    }

    // Keep touch controls and popup text on the same palette in both modes.
    Control {
        anchors.fill: parent
        padding: desk.gutter
        font.pixelSize: 17
        palette.window: desk.surface
        palette.windowText: desk.foreground
        palette.base: desk.card
        palette.alternateBase: desk.cardLit
        palette.text: desk.foreground
        palette.button: desk.card
        palette.buttonText: desk.foreground
        palette.highlight: desk.accent
        palette.highlightedText: desk.ink
        palette.mid: desk.line
        palette.toolTipBase: desk.card
        palette.toolTipText: desk.foreground
        palette.link: desk.accent

        contentItem: ColumnLayout {
            spacing: desk.gap
            RowLayout {
                Layout.fillWidth: true; spacing: desk.gap
                Label {
                    Layout.fillWidth: true
                    Layout.minimumWidth: 0
                    elide: Text.ElideRight
                    text: desk.settingUp ? "Output & MIDI" : "MaestroDMX"
                    color: desk.foreground
                    font.pixelSize: 24
                    font.bold: true
                }
                StatusPill {
                    visible: desk.available && desk.width >= 800
                    text: !desk.cfg.host || !desk.cfg.mcpPort ? "Feedback off" : desk.linked ? "Maestro connected" : "Maestro unreachable"
                    tone: desk.linked ? desk.accent : !desk.cfg.host || !desk.cfg.mcpPort ? desk.soft : desk.warn
                }
                StatusPill {
                    text: !desk.available ? "Helper offline" : desk.status.armed ? "OSC active" : desk.status.starting ? "OSC starting" : "OSC off"
                    tone: !desk.available || desk.status.starting ? desk.warn : desk.status.armed ? desk.accent : desk.soft
                }
                DeckButton { visible: !desk.settingUp; text: "DMX Tools"; onClicked: desk.toolsRequested() }
                DeckButton { text: desk.settingUp ? "Back" : "Output && MIDI"; enabled: desk.available; onClicked: { if (desk.settingUp) desk.settingUp=false; else desk.openSettings() } }
            }
            TabBar {
                id: views; visible: !desk.settingUp; Layout.fillWidth: true; spacing: 4
                background: Item {}
                onCurrentIndexChanged: if (currentIndex === 3 && desk.available) desk.command({action:"maestroDimRead"})
                Repeater {
                    model: ["Show Control", "Deck Mix", "Tags & Shows", "Brightness", "Live"]
                    TabButton {
                        id: tab
                        text: modelData
                        background: Rectangle {
                            implicitHeight: desk.controlHeight
                            radius: 4
                            color: tab.checked || tab.down ? desk.cardLit : "transparent"
                            Rectangle {
                                anchors { left: parent.left; right: parent.right; bottom: parent.bottom }
                                height: tab.checked ? 3 : 1
                                color: tab.checked ? desk.accent : desk.line
                            }
                        }
                        contentItem: Label {
                            text: tab.text; font.pixelSize: 18; font.bold: tab.checked
                            color: tab.checked ? desk.accent : desk.foreground
                            horizontalAlignment: Text.AlignHCenter; verticalAlignment: Text.AlignVCenter
                        }
                    }
                }
            }
            StackLayout {
                Layout.fillWidth: true; Layout.fillHeight: true
                Layout.minimumWidth: 0; Layout.minimumHeight: 0
                clip: true
                currentIndex: desk.settingUp ? 5 : views.currentIndex

                Item {
                    objectName: "showControl"
                    Layout.fillWidth: true
                    Layout.fillHeight: true
                    ScrollView {
                        id: showScroll
                        anchors { top: parent.top; left: parent.left; right: parent.right; bottom: showActions.top }
                        anchors.bottomMargin: desk.gap
                        contentWidth: availableWidth
                        clip: true
                        ScrollBar.horizontal.policy: ScrollBar.AlwaysOff

                        Column {
                            objectName: "showDetails"
                            width: showScroll.availableWidth
                            spacing: desk.gap
                            Label {
                                width: parent.width
                                font.pixelSize: 16
                                color: desk.soft
                                text: desk.playing ? (desk.playing.status === "paused" ? "Paused on Maestro"
                                      : desk.playing.status === "stopped" ? "Stopped on Maestro" : "Playing on Maestro")
                                      : "Maestro playback"
                            }
                            Label {
                                width: parent.width
                                font.pixelSize: 30
                                font.bold: true
                                color: desk.foreground
                                wrapMode: Text.Wrap
                                text: desk.playing ? (desk.playing.show || desk.playing.showId)
                                      : desk.showLabel(desk.status.sent) || "Maestro Auto"
                            }
                            Label {
                                width: parent.width
                                wrapMode: Text.Wrap
                                color: desk.soft
                                text: desk.playing ? "Cue " + desk.playing.index + (desk.playing.count ? " / " + desk.playing.count : "")
                                      + (desk.playing.cue ? " · " + desk.playing.cue : "")
                                      + (desk.playing.energy !== undefined ? " · Energy " + desk.playing.energy : "")
                                      : desk.linked ? "No active show" : "Audio analysis on Maestro"
                            }
                            Item {
                                id: cueTimeline
                                objectName: "cueTimeline"
                                width: parent.width
                                height: 72
                                readonly property var info: desk.showInfo(desk.playing ? desk.playing.showId : desk.status.sent)
                                readonly property var energies: info && info.energy ? info.energy : []
                                readonly property int current: desk.playing && info && desk.playing.showId === info.id ? desk.playing.index : 0
                                readonly property real slot: width / Math.max(1, energies.length)
                                visible: energies.length > 0
                                clip: true
                                Repeater {
                                    model: cueTimeline.energies
                                    Rectangle {
                                        x: index * cueTimeline.slot
                                        width: cueTimeline.slot * 0.83
                                        height: 5 + 62 * modelData / 100
                                        anchors.bottom: parent.bottom
                                        radius: 2
                                        color: index + 1 === cueTimeline.current ? desk.accent : desk.energyColor(modelData)
                                        opacity: index + 1 === cueTimeline.current ? 1 : 0.68
                                    }
                                }
                            }
                            BadgeFlow {
                                width: parent.width
                                items: desk.badges(desk.playing ? desk.playing.showId : desk.status.sent)
                            }
                            Rectangle { width: parent.width; height: 1; color: desk.line }
                            Label {
                                width: parent.width
                                wrapMode: Text.Wrap
                                color: desk.foreground
                                font.pixelSize: 20
                                font.bold: true
                                text: desk.follow ? "Deck position  " + (desk.playingDeck ? desk.clock(Math.floor(desk.playingDeck.positionMs / 1000)) : "—")
                                      : "Next phrase  ·  " + (desk.showLabel(desk.status.next) || "No change queued")
                            }
                            Label {
                                width: parent.width
                                wrapMode: Text.Wrap
                                color: desk.soft
                                text: desk.playingDeck ? "Deck " + desk.playingDeck.deck + (desk.playingDeck.title ? " · " + desk.playingDeck.title : "")
                                      : desk.status.valid && !desk.follow ? desk.beatsLeft + " beats to next phrase" : "Waiting for a playing deck"
                            }
                            Item {
                                id: phraseTimeline
                                width: parent.width
                                height: 10
                                visible: !desk.follow && !!desk.status.valid
                                readonly property int beats: desk.cfg.phrase || 32
                                readonly property real slot: width / beats
                                Repeater {
                                    model: phraseTimeline.beats
                                    Rectangle {
                                        x: index * phraseTimeline.slot
                                        width: phraseTimeline.slot * 0.80
                                        height: phraseTimeline.height
                                        radius: 2
                                        color: index < desk.status.beat ? desk.accent : desk.line
                                    }
                                }
                            }
                            Label {
                                width: parent.width
                                wrapMode: Text.Wrap
                                color: desk.status.planError || desk.follow && !desk.follow.confirmed ? desk.warn : desk.soft
                                readonly property var requested: desk.showInfo(desk.status.sent)
                                readonly property bool confirmed: !!desk.playing && !!requested && requested.id === desk.playing.showId
                                readonly property string routeWarning: desk.routeProblem(desk.status.next)
                                text: desk.status.planError || (desk.follow ? desk.follow.message
                                      || (desk.follow.requested ? "Cue " + desk.follow.index + (desk.follow.confirmed ? " confirmed by Maestro" : " requested")
                                      : "Waiting for deck position") : routeWarning || (desk.status.sent
                                      ? (confirmed ? "Confirmed by Maestro" : "Requested " + desk.showLabel(desk.status.sent))
                                      : ""))
                                visible: text.length > 0
                            }
                        }
                    }
                    RowLayout {
                        id: showActions
                        objectName: "showActions"
                        anchors { left: parent.left; right: parent.right; bottom: parent.bottom }
                        spacing: desk.gap
                        DeckButton {
                            text: desk.oscRequested ? "Stop OSC" : "Enable OSC"
                            enabled: desk.available && (!!desk.cfg.host || desk.oscRequested)
                            primary: !desk.oscRequested
                            danger: desk.oscRequested
                            onClicked: desk.command({ action: desk.oscRequested ? "maestroStop" : "maestroStart" })
                        }
                        Label {
                            Layout.fillWidth: true
                            color: desk.soft
                            wrapMode: Text.Wrap
                            text: desk.status.error || (desk.cfg.host ? desk.cfg.host + " · OSC " + desk.cfg.port
                                  + (desk.cfg.mcpPort ? " · MCP " + desk.cfg.mcpPort : "")
                                  + (desk.cfg.leadMs ? " · " + desk.cfg.leadMs + " ms lead time" : "")
                                  : "Set the Maestro address in Output & MIDI.")
                        }
                    }
                }

                // ---------- Deck Mix ----------
                ColumnLayout {
                    Label { text: "Track Tags by Deck"; font.pixelSize: 20; color: desk.accent }
                    Label { visible: !desk.decks.length; text: "No decks reporting to the local clock."; color: desk.foreground }
                    GridView {
                        id: deckGrid; clip: true; Layout.fillWidth: true; Layout.fillHeight: true
                        cellWidth: Math.max(1, Math.floor(width / 2))
                        cellHeight: cellWidth < 350 ? 206 : 176
                        model: desk.decks
                        delegate: Rectangle {
                            width: deckGrid.cellWidth-6; height: deckGrid.cellHeight-6; radius: 8
                            readonly property bool leads: modelData.sourceId === desk.status.source
                            color: leads ? desk.cardLit : desk.card
                            border.width: leads ? 2 : 0; border.color: desk.accent
                            readonly property string mapped: deckRoutes.mappedShow(modelData)
                            // Channel fader from the Xone MIDI input (0-127), or -1 when unknown.
                            readonly property int fader: {
                                if (modelData.source !== "local" && modelData.source !== "peer") return -1
                                var v = desk.fourFaders ? (desk.midi.decks || [])[modelData.deck - 1]
                                      : modelData.source === "local" ? desk.midi.local : desk.midi.peer
                                return v === undefined || v === null ? -1 : v
                            }
                            Column {
                                anchors.fill: parent; anchors.margins: 10; spacing: 4
                                Label { color: desk.foreground; font.bold: true; text: "Deck "+modelData.deck+" · "+modelData.source+(leads ? " · FOLLOWING TAGS" : "") }
                                Label { width: parent.width; elide: Text.ElideRight; color: desk.foreground; font.pixelSize: 16; text: modelData.title || "Unknown track" }
                                Label {
                                    width: parent.width
                                    elide: Text.ElideRight
                                    color: desk.soft
                                    text: (modelData.cue ? "Cue preview" : modelData.playing ? "Playing" : "Paused")
                                          + (modelData.bpm > 0 ? " · " + Number(modelData.bpm).toFixed(1) + " BPM" : "")
                                          + " · " + (modelData.lightTag ? "[licht:"+modelData.lightTag+"]" : "No light tag")
                                }
                                Label {
                                    width: parent.width; elide: Text.ElideRight
                                    color: !modelData.lightTag && !modelData.planTag ? desk.soft : !mapped || desk.routeProblem(mapped) ? desk.warn : desk.accent
                                    text: deckRoutes.deckShowLabel(modelData, mapped)
                                }
                                BadgeFlow {
                                    width: parent.width
                                    items: desk.badges(mapped)
                                }
                                Item { width: 1; height: 4 }
                                Row {
                                    spacing: 8
                                    Label { text: "Fader"; color: desk.soft; font.pixelSize: 13; anchors.verticalCenter: parent.verticalCenter }
                                    Rectangle {
                                        visible: fader >= 0
                                        width: 160; height: 10; radius: 5; color: desk.line
                                        anchors.verticalCenter: parent.verticalCenter
                                        Rectangle { width: parent.width * Math.max(0, fader) / 127; height: parent.height; radius: 5; color: desk.accent }
                                    }
                                    Label {
                                        color: fader >= 0 ? desk.foreground : desk.soft; font.pixelSize: 13; anchors.verticalCenter: parent.verticalCenter
                                        text: fader >= 0 ? Math.round(fader * 100 / 127) + "%" : "unknown · no MIDI input"
                                    }
                                }
                            }
                        }
                    }
                    Label {
                        color: desk.foreground
                        text: desk.midi.ready ? "Deck selection follows Xone faders"
                              : desk.midi.connected ? "Move each assigned fader to start MIDI deck selection."
                              : "Deck selection follows the deck clock"
                    }
                    Label { color: desk.soft; text: desk.midi.last || desk.midi.error || "No MIDI CC received"; Layout.fillWidth: true; elide: Text.ElideRight }
                }

                Item {
                    id: assignments
                    Layout.fillWidth: true
                    Layout.fillHeight: true
                    readonly property real listWidth: Math.floor((width - desk.gap) * 0.42)
                    ListView {
                        id: routes
                        width: assignments.listWidth
                        height: parent.height
                        clip: true
                        spacing: 6
                        model: Object.keys(desk.cfg.shows || {}).sort()
                        ScrollBar.vertical: ScrollBar { }
                        Label {
                            anchors { left: parent.left; right: parent.right; top: parent.top; margins: 10 }
                            visible: routes.count === 0
                            color: desk.soft
                            text: "No manual assignments"
                            wrapMode: Text.Wrap
                        }
                        delegate: Rectangle {
                            width: routes.width
                            height: routeDetails.implicitHeight + 20
                            radius: 6
                            color: modelData === desk.editingTag ? desk.cardLit : desk.card
                            readonly property string target: desk.cfg.shows[modelData]
                            Column {
                                id: routeDetails
                                anchors { top: parent.top; left: parent.left; right: parent.right; margins: 10 }
                                spacing: 4
                                Label {
                                    width: parent.width
                                    elide: Text.ElideRight
                                    color: desk.foreground
                                    font.bold: true
                                    text: modelData
                                }
                                Label {
                                    width: parent.width
                                    elide: Text.ElideRight
                                    color: desk.routeProblem(target) ? desk.warn : desk.soft
                                    text: desk.routeProblem(target) || desk.showLabel(target)
                                }
                            }
                            TapHandler {
                                onTapped: {
                                    desk.editingTag = modelData
                                    tagInput.text = modelData
                                    desk.setShowInput(target)
                                    formError.text = ""
                                }
                            }
                        }
                    }
                    ScrollView {
                        id: assignmentScroll
                        anchors { top: parent.top; bottom: parent.bottom; right: parent.right; left: routes.right }
                        anchors.leftMargin: desk.gap
                        contentWidth: availableWidth
                        clip: true
                        ScrollBar.horizontal.policy: ScrollBar.AlwaysOff
                        Column {
                            width: assignmentScroll.availableWidth
                            spacing: 10
                            Label {
                                objectName: "assignmentTitle"
                                width: parent.width
                                color: desk.foreground
                                font.pixelSize: 22
                                font.bold: true
                                text: desk.editingTag ? "Edit Assignment" : "New Assignment"
                            }
                            TextField {
                                id: tagInput
                                width: parent.width
                                height: desk.controlHeight
                                placeholderText: "Track tag, for example warmup"
                                maximumLength: 32
                            }
                            ComboBox {
                                id: showInput
                                width: parent.width
                                height: desk.controlHeight
                                editable: true
                                model: desk.showNames
                            }
                            BadgeFlow {
                                objectName: "assignmentBadges"
                                width: parent.width
                                items: desk.badges(showInput.editText.trim())
                            }
                            Row {
                                objectName: "assignmentActions"
                                spacing: 8
                                DeckButton {
                                    text: "Save"
                                    enabled: desk.available && !desk.status.armed && !!tagInput.text.trim() && !!showInput.editText.trim()
                                    primary: true
                                    onClicked: desk.editRoute(false)
                                }
                                DeckButton {
                                    text: "Remove"
                                    enabled: !!desk.editingTag && desk.available && !desk.status.armed
                                    onClicked: desk.editRoute(true)
                                }
                                DeckButton {
                                    text: "New"
                                    onClicked: {
                                        desk.editingTag = ""
                                        tagInput.clear()
                                        desk.setShowInput("")
                                        formError.text = ""
                                    }
                                }
                            }
                            Label {
                                id: formError
                                width: parent.width
                                visible: text.length > 0
                                color: desk.warn
                                wrapMode: Text.Wrap
                            }
                            Label {
                                width: parent.width
                                wrapMode: Text.Wrap
                                color: desk.soft
                                text: desk.status.armed ? "Stop OSC to edit assignments."
                                      : "Add [licht:" + (tagInput.text.trim() || "warmup") + "] to the track comment."
                            }
                        }
                    }
                }

                // ---------- Brightness ----------
                ColumnLayout {
                    spacing: 8
                    Label {
                        Layout.fillWidth: true; wrapMode: Text.Wrap; color: desk.soft
                        text: "Applies to all shows. 100% restores the Stage's brightness."
                    }
                    // Global level over OSC: every light, the laser too.
                    Rectangle {
                        Layout.fillWidth: true; implicitHeight: 72; radius: 6; color: desk.cardLit
                        RowLayout {
                            anchors.fill: parent; anchors.leftMargin: 16; anchors.rightMargin: 12; spacing: 8
                            ColumnLayout {
                                spacing: 0; Layout.fillWidth: true; Layout.preferredWidth: 1
                                Label { Layout.fillWidth: true; text: "All Fixtures"; color: desk.foreground; font.pixelSize: 18; font.bold: true }
                                Label { Layout.fillWidth: true; elide: Text.ElideRight; text: "Global brightness over OSC, including the laser"; color: desk.soft; font.pixelSize: 12 }
                            }
                            DeckButton { text: "−"; font.pixelSize: 22; implicitWidth: 64; implicitHeight: desk.controlHeight; enabled: !!desk.cfg.host && desk.masterLevel > 10; onClicked: desk.globalSet(desk.masterLevel - 10) }
                            Label { text: desk.masterLevel < 0 ? "—" : desk.masterLevel + " %"; color: desk.masterLevel < 100 ? desk.warn : desk.foreground; font.pixelSize: 26; font.bold: true; horizontalAlignment: Text.AlignHCenter; Layout.preferredWidth: 90 }
                            DeckButton { text: "+"; font.pixelSize: 22; implicitWidth: 64; implicitHeight: desk.controlHeight; enabled: !!desk.cfg.host && desk.masterLevel >= 0 && desk.masterLevel < 100; onClicked: desk.globalSet(desk.masterLevel + 10) }
                            DeckButton { text: "100 %"; implicitWidth: 96; implicitHeight: desk.controlHeight; enabled: desk.available && !!desk.cfg.host; onClicked: desk.globalSet(100) }
                        }
                    }
                    ListView {
                        id: brightnessGroups
                        ScrollBar.vertical: ScrollBar { policy: ScrollBar.AsNeeded }
                        visible: count > 0
                        Layout.fillWidth: true
                        Layout.fillHeight: true
                        Layout.minimumHeight: 0
                        clip: true
                        spacing: 8
                        model: desk.dimGroups
                        delegate: Rectangle {
                            readonly property bool dimmable: modelData.fixtures > 0
                            width: brightnessGroups.width
                            height: 72
                            radius: 6
                            color: desk.card
                            RowLayout {
                                anchors.fill: parent; anchors.leftMargin: 16; anchors.rightMargin: 12; spacing: 8
                                ColumnLayout {
                                    spacing: 2; Layout.fillWidth: true; Layout.preferredWidth: 1
                                    Label { Layout.fillWidth: true; elide: Text.ElideRight; text: "Zone " + modelData.zone + " · " + modelData.name; color: desk.foreground; font.pixelSize: 18; font.bold: true }
                                    Label {
                                        Layout.fillWidth: true; elide: Text.ElideRight; color: desk.soft; font.pixelSize: 12
                                        text: dimmable ? modelData.fixtures + (modelData.fixtures === 1 ? " fixture" : " fixtures") + (modelData.skipped ? " · " + modelData.skipped + " without a brightness channel" : "")
                                                       : "No brightness channel. Use All Fixtures."
                                    }
                                    Rectangle {
                                        visible: dimmable; Layout.preferredWidth: 220; Layout.maximumWidth: 220; Layout.fillWidth: true; implicitHeight: 6; radius: 3; color: desk.line
                                        Rectangle { width: parent.width * Math.min(100, modelData.percent) / 100; height: parent.height; radius: 3; color: modelData.percent < 100 ? desk.warn : desk.accent }
                                    }
                                }
                                DeckButton { visible: dimmable; text: "−"; font.pixelSize: 22; implicitWidth: 64; implicitHeight: desk.controlHeight; enabled: desk.available; onClicked: desk.dimSet(modelData.zone, modelData.percent - 10) }
                                Label { visible: dimmable; text: modelData.percent + " %"; color: modelData.percent < 100 ? desk.warn : desk.foreground; font.pixelSize: 26; font.bold: true; horizontalAlignment: Text.AlignHCenter; Layout.preferredWidth: 90 }
                                DeckButton { visible: dimmable; text: "+"; font.pixelSize: 22; implicitWidth: 64; implicitHeight: desk.controlHeight; enabled: desk.available; onClicked: desk.dimSet(modelData.zone, modelData.percent + 10) }
                                DeckButton { visible: dimmable; text: "100 %"; implicitWidth: 96; implicitHeight: desk.controlHeight; enabled: desk.available; onClicked: desk.dimSet(modelData.zone, 100) }
                            }
                        }
                    }
                    Label {
                        visible: !desk.dimGroups.length; Layout.fillWidth: true; wrapMode: Text.Wrap; color: desk.soft
                        text: !desk.cfg.mcpPort ? "Enable MCP in Output & MIDI to adjust individual groups." : "No groups loaded."
                    }
                    Item { visible: !brightnessGroups.visible; Layout.fillHeight: true }
                    RowLayout {
                        DeckButton { text: "Refresh Groups"; enabled: desk.available && !!desk.cfg.host && !!desk.cfg.mcpPort; onClicked: desk.command({action:"maestroDimRead"}) }
                        Label { Layout.fillWidth: true; wrapMode: Text.Wrap; color: desk.warn; text: desk.dim.error || "" }
                    }
                }

                Loader {
                    id: legacyLive
                    property bool sending: false
                    active: (desk.screen === 4 && !desk.settingUp) || sending
                    source: "LivePanel.qml"
                    Connections {
                        target: legacyLive.item
                        onSendingChanged: legacyLive.sending = target.sending
                    }
                    Binding { target: legacyLive.item; property: "status"; value: desk.status; when: !!legacyLive.item }
                    Binding { target: legacyLive.item; property: "online"; value: desk.available; when: !!legacyLive.item }
                }

                // ---------- Output & MIDI ----------
                ColumnLayout {
                    spacing: desk.gap
                    ScrollView {
                        id: outputForm
                        Layout.fillWidth: true
                        Layout.fillHeight: true
                        Layout.minimumHeight: 0
                        contentWidth: availableWidth
                        clip: true
                        ScrollBar.horizontal.policy: ScrollBar.AlwaysOff
                        ColumnLayout {
                            width: outputForm.availableWidth
                            spacing: desk.gap
                            Label {
                                objectName: "maestroModVersion"
                                color: desk.foreground
                                text: "Mod version  " + (desk.available && desk.status.version ? desk.status.version : "Unavailable")
                            }
                            Label {
                                Layout.fillWidth: true
                                wrapMode: Text.Wrap
                                color: desk.soft
                                text: "Connect the player and Maestro to the same wired network. "
                                    + "Connect the mixer’s stereo line output to Maestro’s audio input."
                            }
                            GridLayout {
                                columns: 4; Layout.fillWidth: true; columnSpacing: 16; rowSpacing: 8
                                Label { Layout.preferredWidth: 138; color: desk.foreground; text: "Maestro IPv4" }
                                TextField { id: host; Layout.fillWidth: true; Layout.preferredWidth: 1; Layout.preferredHeight: desk.controlHeight; placeholderText: "10.0.0.50" }
                                Label { Layout.preferredWidth: 138; color: desk.foreground; text: "UDP Port" }
                                SpinBox { id: port; Layout.fillWidth: true; Layout.preferredWidth: 1; Layout.preferredHeight: desk.controlHeight; from: 1; to: 65535; editable: true; textFromValue: function(v) { return desk.plainNumber(v) }; valueFromText: function(t) { return desk.parseNumber(t) } }
                                Label { Layout.preferredWidth: 138; color: desk.foreground; text: "Phrase Length" }
                                ComboBox { id: phrase; Layout.fillWidth: true; Layout.preferredWidth: 1; Layout.preferredHeight: desk.controlHeight; model: ["16 beats","32 beats"] }
                                Label { Layout.preferredWidth: 138; color: desk.foreground; text: "MCP Port (0 = off)" }
                                SpinBox { id: mcpPort; Layout.fillWidth: true; Layout.preferredWidth: 1; Layout.preferredHeight: desk.controlHeight; from: 0; to: 65535; editable: true; textFromValue: function(v) { return desk.plainNumber(v) }; valueFromText: function(t) { return desk.parseNumber(t) } }
                                Label { Layout.preferredWidth: 138; color: desk.foreground; text: "MIDI Channel" }
                                SpinBox { id: channel; Layout.fillWidth: true; Layout.preferredWidth: 1; Layout.preferredHeight: desk.controlHeight; from: 1; to: 16; textFromValue: function(v) { return desk.plainNumber(v) }; valueFromText: function(t) { return desk.parseNumber(t) } }
                                Label { Layout.preferredWidth: 138; color: desk.foreground; text: "MIDI Input" }
                                ComboBox {
                                    id: device
                                    objectName: "maestroMidiInput"
                                    Layout.fillWidth: true; Layout.preferredWidth: 1; Layout.preferredHeight: desk.controlHeight
                                    displayText: currentText || "Off · follow deck clock"
                                }
                                Label { Layout.preferredWidth: 138; color: desk.foreground; text: "Fader Mapping" }
                                ComboBox {
                                    id: faderMode
                                    objectName: "maestroFaderMapping"
                                    Layout.fillWidth: true; Layout.preferredWidth: 1; Layout.preferredHeight: desk.controlHeight
                                    model: ["Two Players", "Four Paired Decks"]
                                }
                                Label { Layout.preferredWidth: 138; color: desk.foreground; text: "Lead Time (ms)" }
                                SpinBox { id: lead; Layout.fillWidth: true; Layout.preferredWidth: 1; Layout.preferredHeight: desk.controlHeight; from: 0; to: 1000; stepSize: 50; editable: true; textFromValue: function(v) { return desk.plainNumber(v) }; valueFromText: function(t) { return desk.parseNumber(t) } }
                            }
                            GridLayout {
                                visible: faderMode.currentIndex === 0
                                columns: 4; Layout.fillWidth: true; columnSpacing: 16; rowSpacing: 8
                                Label { Layout.preferredWidth: 138; color: desk.foreground; text: "Local CC" }
                                SpinBox { id: localCC; Layout.fillWidth: true; Layout.preferredWidth: 1; Layout.preferredHeight: desk.controlHeight; from: 0; to: 127 }
                                Label { Layout.preferredWidth: 138; color: desk.foreground; text: "Peer CC" }
                                SpinBox { id: peerCC; Layout.fillWidth: true; Layout.preferredWidth: 1; Layout.preferredHeight: desk.controlHeight; from: 0; to: 127; value: 1 }
                                Label { Layout.preferredWidth: 138; color: desk.foreground; text: "Crossfader" }
                                ComboBox { id: crossMode; Layout.fillWidth: true; Layout.preferredWidth: 1; Layout.preferredHeight: desk.controlHeight; model: ["Bypass","Local X / Peer Y","Local Y / Peer X"] }
                                Label { Layout.preferredWidth: 138; color: desk.foreground; text: "Crossfader CC" }
                                SpinBox { id: crossCC; Layout.fillWidth: true; Layout.preferredWidth: 1; Layout.preferredHeight: desk.controlHeight; from: 0; to: 127; value: 5 }
                            }
                            GridLayout {
                                visible: faderMode.currentIndex === 1
                                columns: 2; Layout.fillWidth: true; columnSpacing: 16; rowSpacing: 8
                                Repeater {
                                    id: deckFaders
                                    model: ["Deck 1 · Left A", "Deck 2 · Right A", "Deck 3 · Left B", "Deck 4 · Right B"]
                                    delegate: RowLayout {
                                        Layout.fillWidth: true; Layout.preferredWidth: 1; spacing: 16
                                        property alias value: controller.value
                                        Label { Layout.preferredWidth: 138; color: desk.foreground; text: modelData + " CC" }
                                        SpinBox {
                                            id: controller
                                            objectName: "maestroDeckCC" + (index + 1)
                                            Layout.fillWidth: true; Layout.preferredWidth: 1; Layout.preferredHeight: desk.controlHeight
                                            from: 0; to: 127; value: index
                                        }
                                    }
                                }
                            }
                            CheckBox {
                                id: oscAutoStart
                                objectName: "maestroAutoStart"
                                text: "Start OSC automatically"
                            }
                            Label {
                                Layout.fillWidth: true; wrapMode: Text.Wrap; color: desk.soft
                                text: "MCP reads the show list and playback status. OSC sends lighting commands. "
                                    + "Lead time compensates for Maestro’s response delay."
                            }
                            Label {
                                Layout.fillWidth: true
                                wrapMode: Text.Wrap
                                color: desk.soft
                                text: "For mixer faders, connect the mixer’s MIDI OUT through a USB-MIDI interface "
                                    + "to this player and select it under MIDI Input. Leave MIDI Input off to follow the deck clock."
                            }
                            Label { color: desk.soft; text: desk.midi.error || desk.midi.last || "Move each assigned channel fader after setup."; Layout.fillWidth: true; elide: Text.ElideRight }
                        }
                    }
                    DeckButton {
                        text: "Save Settings"; enabled: desk.available && !desk.status.armed
                        primary: true
                        onClicked: desk.saveSettings()
                    }
                }
            }
        }
    }
}
