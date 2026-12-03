import QtQuick 2.12
import QtQuick.Controls 2.12
import QtQuick.Layouts 1.12
import EngineOS.UI.Style 1.0
import "qrc:/Skins/Embedded/Views/ControlCenter/Tabs/Preferences/Entries/Base" as Entry
import "qrc:/Skins/Embedded/Views/ControlCenter/Tabs/Preferences/Base" as PrefsBase

Rectangle {
    id: livePanel
    objectName: "maestroLivePanel"
    color: Style.surface01Color
    property var status: ({})
    property bool online: false
    property int bank: 4
    property var queue: []
    onVisibleChanged: if (!visible) { clearCueRequest(); editingFavorites = false }
    property bool sending: false
    property string errorText: ""
    readonly property var catalog: status.catalog || ({})
    readonly property var playing: catalog.playing || ({})
    readonly property bool armed: online && !!status.armed
    readonly property bool compact: width < 900 || height < 530
    readonly property int verticalInset: compact ? 12 : 20
    readonly property int gap: compact ? 6 : 12
    readonly property int buttonHeight: compact ? 48 : 68
    readonly property var cueNames: catalog.cueNames || []
    readonly property string selectedShowId: catalog.selected || ""
    readonly property var selectedShow: (catalog.shows || []).filter(function(show) { return show.id === livePanel.selectedShowId })[0] || ({})
    readonly property bool showingPlaying: online && !!catalog.reachable && !!playing.showId && playing.showId === selectedShowId
    property var requestedCue: null
    property bool cueTimedOut: false
    // Keep an acknowledged OSC state until the half-second status poll catches up.
    property var smokeAck: null
    property var queuedSmoke: null
    readonly property var smokeState: !online ? null : smokeAck ? smokeAck.on :
        typeof status.smokeOn === "boolean" ? status.smokeOn : null
    readonly property bool smokeConfirmed: !smokeAck && !!status.smokeConfirmed
    onStatusChanged: {
        if (requestedCue && confirmedCue(requestedCue)) clearCueRequest()
        if (smokeAck && status.smokeRevision >= smokeAck.revision) smokeAck = null
    }
    readonly property string cueRequestText: requestedCue ?
        (cueTimedOut ? "Maestro did not confirm cue " : "Requested cue ") + requestedCue.cue +
        (cueNames[requestedCue.cue - 1] ? "  ·  " + cueNames[requestedCue.cue - 1] : "") : ""
    onSelectedShowIdChanged: clearCueRequest()
    onArmedChanged: if (!armed) {
        smokeAck = null
        clearCueRequest()
    }
    readonly property var banks: ["Cues", "Motion", "Wash", "Environment", "Shows"]
    property bool editingFavorites: false
    onBankChanged: editingFavorites = false
    readonly property string controller: status.controller || ""
    onControllerChanged: editingFavorites = false
    readonly property var favorites: status.favoriteShows || []
    readonly property var availableShows: catalog.shows || []
    readonly property var shows: editingFavorites ? availableShows :
        availableShows.filter(function(show) { return livePanel.favorites.indexOf(show.id) >= 0 })
    onEditingFavoritesChanged: showGrid.positionViewAtBeginning()
    readonly property bool manualShowPlaying: !!status.manualShow && !status.showPending && !status.showError &&
        showingPlaying && playing.showId === status.manualShow && playing.status === "playing"
    readonly property int zone: [0, 1, 2, 4, 0][bank]
    readonly property var zoneState: (catalog.zones || []).filter(function(p) { return p.zone === livePanel.zone })[0] || ({})

    function pushCommand(body) {
        queue.push(body)
        if (!sending) flush()
    }
    function toggleSmoke() {
        if (!armed) return
        // The second tap can release fog even while its first request is still in flight.
        var previous = queuedSmoke ? queuedSmoke.on : smokeState
        queuedSmoke = {action: "maestroLive", control: "smoke", on: previous === false}
        pushCommand(queuedSmoke)
    }
    function confirmedCue(target) {
        var snapshot = status.catalog || {}
        return online && snapshot.reachable && snapshot.playing && snapshot.selected === target.showId &&
            snapshot.playing.showId === target.showId && snapshot.playing.index === target.cue
    }
    function clearCueRequest() {
        if (requestedCue) confirmTimer.stop()
        requestedCue = null
        cueTimedOut = false
    }
    function send(control, fields) {
        var body = Object.assign({action:"maestroLive", control:control}, fields || {})
        if (control === "cue") {
            errorText = ""
            clearCueRequest()
            requestedCue = body
            confirmTimer.restart()
        } else if (control === "previous" || control === "next" || control === "playPause" || control === "follow") {
            clearCueRequest()
        }
        pushCommand(body)
    }
    Timer {
        id: confirmTimer
        interval: 5000
        onTriggered: if (livePanel.requestedCue) livePanel.cueTimedOut = true
    }
    function flush() {
        if (!queue.length) {
            sending = false
            return
        }
        var body = queue.shift()
        sending = true
        var xhr = new XMLHttpRequest()
        xhr.open("POST", "http://127.0.0.1:17834/action")
        xhr.setRequestHeader("Content-Type", "application/json")
        xhr.onreadystatechange = function() {
            if (xhr.readyState !== XMLHttpRequest.DONE) return
            var value = {}
            try { value = JSON.parse(xhr.responseText) } catch (e) {}
            if (body.control === "smoke") {
                if (xhr.status === 200 && typeof value.smokeRevision === "number" &&
                        !(livePanel.status.smokeRevision >= value.smokeRevision))
                    smokeAck = {on: body.on, revision: value.smokeRevision}
                if (body === queuedSmoke) queuedSmoke = null
            }
            // The feedback in the header belongs to the last cue the DJ picked.
            if (body.control !== "cue" || body === requestedCue) {
                errorText = xhr.status === 200 ? "" : (value.error || "Lighting helper unavailable")
                if (body.control === "cue" && (xhr.status !== 200 || confirmedCue(body))) clearCueRequest()
            }
            flush()
        }
        xhr.send(JSON.stringify(body))
    }
    function level(key) {
        if (key === "master") return typeof status.liveMaster === "number" ? status.liveMaster : -1
        var field = ({"excitement":"intensity", "motion/range":"motion", "motion/speed":"motionSpeed"})[key] || key
        var value = zoneState[field]
        return typeof value === "number" ? Math.round(value * 100) : -1
    }

    ColumnLayout {
        anchors.fill: parent
        anchors.topMargin: livePanel.verticalInset
        anchors.bottomMargin: livePanel.verticalInset
        spacing: livePanel.gap
        RowLayout {
            Layout.fillWidth: true
            Layout.minimumHeight: livePanel.buttonHeight
            Layout.maximumHeight: livePanel.buttonHeight
            spacing: livePanel.gap
            Label {
                objectName: "liveCueStatus"
                color: livePanel.errorText || livePanel.cueTimedOut ? Style.systemOrange01Color : Style.font01Color
                font: Style.fontH2
                Layout.fillWidth: true
                Layout.minimumWidth: 0
                elide: Text.ElideRight
                textFormat: Text.PlainText
                text: livePanel.errorText || livePanel.status.showError || (livePanel.status.showPending ? "Starting show…" : "") || livePanel.cueRequestText || (!livePanel.online ? "Helper offline" : !livePanel.armed ? "OSC off"
                    : livePanel.showingPlaying ? [livePanel.manualShowPlaying ? "Manual takeover" : "", livePanel.playing.show, livePanel.playing.cue].filter(Boolean).join("  ·  ")
                    : livePanel.selectedShow.name || livePanel.playing.show || "Live controls")
            }
            LiveButton {
                objectName: "liveEditFavorites"
                visible: livePanel.bank === 4
                enabled: livePanel.editingFavorites || (livePanel.online && !!livePanel.catalog.reachable && livePanel.availableShows.length > 0)
                leftPadding: livePanel.compact ? 16 : 20
                rightPadding: leftPadding
                Layout.minimumWidth: implicitWidth
                Layout.fillHeight: true
                text: livePanel.editingFavorites ? "Done" : "Edit favorites"
                accented: livePanel.editingFavorites
                onClicked: livePanel.editingFavorites = !livePanel.editingFavorites
            }
            Label {
                visible: livePanel.bank === 4
                font: Style.fontH2
                color: livePanel.status.liveMaster === 0 ? Style.systemOrange01Color : Style.font02Color
                text: "Master " + (livePanel.online && typeof livePanel.status.liveMaster === "number"
                    ? livePanel.status.liveMaster + "%" + (livePanel.status.liveMasterConfirmed ? "" : " (sent)") : "—")
            }
            Label {
                objectName: "liveFollowStatus"
                visible: livePanel.armed && !livePanel.status.manual
                text: "Deck Follow on"
                font: Style.fontH2
                color: Style.active01Color
            }
            LiveButton {
                objectName: "liveFollow"
                visible: !livePanel.armed || !!livePanel.status.manual
                Layout.minimumWidth: implicitWidth
                Layout.preferredWidth: Math.max(implicitWidth, livePanel.compact ? 176 : 218)
                Layout.fillHeight: true
                text: livePanel.armed ? "Resume Deck Follow" : "Enable OSC"
                enabled: livePanel.online
                onClicked: livePanel.armed ? livePanel.send("follow") : livePanel.pushCommand({action:"maestroStart"})
            }
        }
        RowLayout {
            Layout.fillWidth: true
            Layout.minimumHeight: livePanel.buttonHeight
            Layout.maximumHeight: livePanel.buttonHeight
            spacing: livePanel.gap
            Repeater {
                model: [4, 0, 1, 2, 3]
                LiveButton {
                    Layout.fillWidth: true
                    Layout.fillHeight: true
                    Layout.preferredWidth: 1
                    Layout.minimumWidth: 0
                    text: livePanel.banks[modelData]
                    objectName: "liveBank" + modelData
                    accented: modelData === livePanel.bank
                    onClicked: livePanel.bank = modelData
                }
            }
        }
        GridView {
            id: showGrid
            visible: livePanel.bank === 4
            Layout.fillWidth: true
            Layout.fillHeight: true
            Layout.minimumHeight: 0
            clip: true
            boundsBehavior: Flickable.StopAtBounds
            readonly property int columns: Math.max(1, Math.min(count, livePanel.compact ? 2 : 3))
            cellWidth: width / columns
            cellHeight: livePanel.buttonHeight + livePanel.gap
            model: livePanel.shows.length
            ScrollBar.vertical: ScrollBar {}
            delegate: Item {
                width: showGrid.cellWidth
                height: showGrid.cellHeight
                LiveButton {
                    anchors.fill: parent
                    readonly property int column: index % showGrid.columns
                    anchors.leftMargin: livePanel.gap * column / showGrid.columns
                    anchors.rightMargin: livePanel.gap * (showGrid.columns - 1 - column) / showGrid.columns
                    anchors.bottomMargin: livePanel.gap
                    objectName: "liveShow" + index
                    readonly property var show: livePanel.shows[index] || ({})
                    readonly property string showId: show.id || ""
                    wrapLabel: true
                    readonly property bool favorite: livePanel.favorites.indexOf(showId) >= 0
                    text: (favorite ? "★  " : livePanel.editingFavorites ? "☆  " : "") + (show.name || showId)
                        + (show.cues > 0 ? "" : " · Unavailable")
                    enabled: livePanel.online && !!livePanel.catalog.reachable && !!showId && (livePanel.editingFavorites || (livePanel.armed && show.cues > 0))
                    accented: livePanel.showingPlaying && livePanel.playing.status === "playing" && livePanel.playing.showId === showId
                    property string pressedShow: ""
                    property string pressedController: ""
                    property bool editingOnPress: false
                    onPressed: {
                        pressedShow = showId
                        pressedController = livePanel.controller
                        editingOnPress = livePanel.editingFavorites
                    }
                    onCanceled: pressedShow = ""
                    onClicked: {
                        if (!pressedShow || pressedShow !== showId || pressedController !== livePanel.controller ||
                                editingOnPress !== livePanel.editingFavorites) return
                        if (editingOnPress)
                            livePanel.send("favorite", {controller: pressedController, showId: pressedShow, on: !favorite})
                        else livePanel.send("show", {showId: pressedShow, controller: pressedController})
                    }
                }
            }
            Label {
                anchors.centerIn: parent
                objectName: "liveEmptyShows"
                visible: !showGrid.count
                width: parent.width - 2 * livePanel.gap
                wrapMode: Text.WordWrap
                horizontalAlignment: Text.AlignHCenter
                text: !livePanel.online || !livePanel.catalog.reachable ? "Waiting for Maestro" :
                    !livePanel.availableShows.length ? "No shows on this Maestro" :
                    "Add favorites first. Tap Edit favorites to choose your shows."
                font: Style.fontH2
                color: Style.font02Color
            }
        }
        Item {
            visible: livePanel.bank === 0
            Layout.fillWidth: true
            Layout.fillHeight: true
            Layout.minimumHeight: 0
            Item {
                id: cueGrid
                anchors.fill: parent
                readonly property int cueCount: livePanel.cueNames.length
                // Start with readable pads, then add columns and rows together as a show grows.
                readonly property int regularColumns: Math.max(1, Math.floor((width + 8) / 192))
                readonly property int columns: Math.max(regularColumns, Math.ceil(Math.sqrt(cueCount * width / (2.4 * Math.max(1, height)))))
                readonly property int rowCount: Math.max(1, Math.ceil(cueCount / columns))
                readonly property int gap: Math.max(0, Math.min(8, Math.floor(Math.min(width / columns, height / rowCount) / 8)))
                readonly property real padWidth: Math.max(0, (width - gap * (columns - 1)) / columns)
                readonly property real padHeight: Math.max(0, Math.min(96, (height - gap * (rowCount - 1)) / rowCount))
                Repeater {
                    model: cueGrid.cueCount
                    LiveButton {
                        readonly property int cue: index + 1
                        objectName: "liveCue" + cue
                        x: (index % cueGrid.columns) * (cueGrid.padWidth + cueGrid.gap)
                        y: Math.floor(index / cueGrid.columns) * (cueGrid.padHeight + cueGrid.gap)
                        width: cueGrid.padWidth
                        height: cueGrid.padHeight
                        text: livePanel.cueNames[index] || "Cue " + cue
                        font: height < 54 || width < 132 ? Style.fontH3 : Style.fontH2
                        wrapLabel: true
                        enabled: livePanel.armed && !!livePanel.catalog.reachable
                        accented: livePanel.showingPlaying && livePanel.playing.index === cue
                        property var pressedCue: null
                        onPressed: pressedCue = {cue: cue, showId: livePanel.selectedShowId}
                        onCanceled: pressedCue = null
                        onClicked: {
                            var target = pressedCue || {cue: cue, showId: livePanel.selectedShowId}
                            pressedCue = null
                            if (target.cue === cue && target.showId === livePanel.selectedShowId)
                                livePanel.send("cue", target)
                        }
                    }
                }
            }
            Label {
                anchors.centerIn: parent
                visible: !livePanel.cueNames.length
                text: livePanel.catalog.reachable ? "No cues in the selected show" : "Waiting for Maestro cue names"
                color: Style.font02Color
                font: Style.fontH2
            }
        }
        PrefsBase.FlickableTabContent {
            visible: livePanel.bank > 0 && livePanel.bank < 4
            Layout.fillWidth: true
            Layout.fillHeight: true
            content: [
                NativeSection {
                    first: true
                    label: livePanel.banks[livePanel.bank]
                    Repeater {
                        model: livePanel.bank === 1 ? ["brightness","excitement","background","motion/range","motion/speed"]
                            : livePanel.bank === 3 ? ["master","brightness","excitement","background"]
                            : ["brightness","excitement","background"]
                        Entry.PrefsSliderEntry {
                            id: strip
                            objectName: "liveFader_" + key
                            property string key: modelData
                            readonly property int measured: livePanel.level(key)
                            text: ({"master":"Master (all zones)", "brightness":"Brightness", "excitement":"Energy",
                                "background":"Background", "motion/range":"Motion range", "motion/speed":"Motion speed"})[key]
                            enabled: livePanel.armed
                            from: 0
                            to: 100
                            stepSize: 1
                            sliderValue: pressed && dragLevel >= 0 ? dragLevel : Math.max(0, measured)
                            sliderValueText: pressed ? Math.round(value) + " %" : measured < 0 ? "—" :
                                measured + (key === "master" && !livePanel.status.liveMasterConfirmed ? " % (sent)" : " %")
                            property int dragLevel: -1
                            property int pendingLevel: -1
                            property int pendingZone: 0
                            function sendPending() {
                                if (pendingLevel < 0) return
                                transmit.stop()
                                var level = pendingLevel
                                pendingLevel = -1
                                livePanel.send(key, {zone: pendingZone, percent: level})
                            }
                            onSliderMoved: {
                                dragLevel = Math.round(value)
                                pendingLevel = dragLevel
                                pendingZone = livePanel.zone
                                if (!pressed) sendPending()
                                else if (!transmit.running) transmit.start()
                            }
                            onPressedChanged: {
                                if (pressed) dragLevel = Math.round(value)
                                else sendPending() // The row may disappear before the next timer tick.
                            }
                            Timer {
                                id: transmit
                                interval: 80
                                onTriggered: strip.sendPending()
                            }
                        }
                    }
                }
            ]
        }
        RowLayout {
            Layout.fillWidth: true
            Layout.minimumHeight: livePanel.buttonHeight
            Layout.maximumHeight: livePanel.buttonHeight
            enabled: livePanel.armed
            spacing: livePanel.gap
            Repeater {
                model: ["previous", "next", "playPause"]
                LiveButton {
                    objectName: ["livePrevious", "liveNext", "livePlayPause"][index]
                    text: ["Previous", "Next", "Play / Pause"][index]
                    Layout.fillWidth: true
                    Layout.fillHeight: true
                    Layout.preferredWidth: 1
                    Layout.minimumWidth: 0
                    wrapLabel: true
                    onClicked: livePanel.send(modelData)
                }
            }
            LiveButton {
                objectName: "liveSmoke"
                text: livePanel.smokeState === null ? "Rook uitzetten" :
                    (livePanel.smokeState ? "Rook aan" : "Rook uit") + (livePanel.smokeConfirmed ? "" : " · verstuurd")
                Layout.fillWidth: true
                Layout.fillHeight: true
                Layout.preferredWidth: 1
                Layout.minimumWidth: 0
                wrapLabel: true
                accented: livePanel.smokeState === true
                activeFill: Style.systemGreen01Color
                onClicked: livePanel.toggleSmoke()
            }
            Repeater {
                model: ["strobe", "blackout"]
                LiveButton {
                    id: hold
                    objectName: "liveHold_" + modelData
                    text: modelData === "strobe" ? "Hold strobe" : "Hold blackout"
                    Layout.fillWidth: true
                    Layout.fillHeight: true
                    Layout.preferredWidth: 1
                    Layout.minimumWidth: 0
                    wrapLabel: true
                    property bool holding: false
                    function releaseEffect() {
                        if (!holding) return
                        holding = false
                        livePanel.send(modelData, {on:false})
                    }
                    onPressed: { holding = true; livePanel.send(modelData, {on:true}) }
                    onReleased: releaseEffect()
                    onCanceled: releaseEffect()
                    onPressedChanged: if (!pressed) releaseEffect()
                    onVisibleChanged: if (!visible) releaseEffect()
                    onEnabledChanged: if (!enabled) releaseEffect()
                    Timer {
                        interval: 250
                        repeat: true
                        running: hold.holding && hold.visible && hold.enabled
                        onTriggered: if (!livePanel.sending) livePanel.send(modelData, {on:true})
                    }
                }
            }
        }
    }
}
