import QtQuick 2.12
import QtQuick.Controls 2.12
import QtQuick.Layouts 1.12
import EngineOS.UI.Style 1.0
import "qrc:/Skins/Embedded/Views/ControlCenter/Tabs/Preferences/Base" as PrefsBase
import "qrc:/Skins/Embedded/Views/ControlCenter/Tabs/Preferences/Entries/Base" as Entry

// Settings: where Maestro is and how the mixer's faders reach this player. Every choice
// applies at once, as in Engine's own Settings. The helper refuses changes while OSC runs.
PrefsBase.FlickableTabContent {
    id: tab
    objectName: "maestroSettingsTab"
    property QtObject model
    readonly property var cfg: model.cfg
    readonly property bool editable: model.editable
    // Engine's option rows switch to a − value + stepper for longer lists of short values.
    readonly property int stepper: 1

    function numbers(from, to) {
        var list = []
        for (var i = from; i <= to; i++) list.push(String(i))
        return list
    }
    function set(changes) { if (editable) model.configure(changes) }
    function setPort(key, text, min, max) {
        var n = parseInt(text, 10)
        if (isNaN(n) || n < min || n > max) return false
        var change = {}
        change[key] = n
        set(change)
        return true
    }
    readonly property var deckCC: cfg.deckCC && cfg.deckCC.length === 4 ? cfg.deckCC : [0, 1, 2, 3]
    function setDeckCC(index, value) {
        var list = deckCC.slice()
        list[index] = value
        set({deckCC: list, cross: ""})
    }

    content: [
        NativeSection {
            first: true
            label: "Maestro"
            Entry.PrefsValueEntry {
                objectName: "maestroModVersion"
                text: "Mod version"
                value: tab.model.available && tab.model.status.version ? tab.model.status.version : "Unavailable"
            }
        },
        NativeHint {
            objectName: "maestroSettingsLocked"
            text: tab.model.available && !tab.editable ? "Turn off Send shows to Maestro on the Show tab to change these settings." : ""
            warning: true
        },
        NativeSection {
            label: "Connection"
            enabled: tab.editable
            NativeTextEntry {
                objectName: "maestroHost"
                text: "Maestro address"
                value: tab.cfg.host || ""
                placeholder: "10.0.0.50"
                inputMethodHints: Qt.ImhPreferNumbers | Qt.ImhNoPredictiveText
                onCommitted: function(text) { tab.set({host: text}) }
            }
            NativeTextEntry {
                objectName: "maestroOscPort"
                text: "OSC port"
                value: String(tab.cfg.port || 7672)
                fieldWidth: 160
                inputMethodHints: Qt.ImhDigitsOnly
                onCommitted: function(text) { if (!tab.setPort("port", text, 1, 65535)) setText(value) }
            }
            NativeTextEntry {
                objectName: "maestroMcpPort"
                text: "Feedback port (MCP)"
                value: String(tab.cfg.mcpPort === undefined ? 8888 : tab.cfg.mcpPort)
                fieldWidth: 160
                inputMethodHints: Qt.ImhDigitsOnly
                onCommitted: function(text) { if (!tab.setPort("mcpPort", text, 0, 65535)) setText(value) }
            }
            NativeHint {
                text: "MCP reads the show list and what plays; 0 turns it off. OSC sends the show requests."
            }
            Entry.ListEntry {
                objectName: "maestroPhrase"
                text: "Phrase length"
                values: ["16 beats", "32 beats"]
                currentValue: tab.cfg.phrase === 16 ? "16 beats" : "32 beats"
                onSelected: function(index) { tab.set({phrase: index === 0 ? 16 : 32}) }
            }
            Entry.PrefsSliderEntry {
                id: lead
                objectName: "maestroLeadTime"
                text: "Lead time"
                from: 0
                to: 1000
                stepSize: 50
                snapMode: Slider.SnapAlways
                sliderValue: tab.cfg.leadMs === undefined ? 300 : tab.cfg.leadMs
                sliderValueText: Math.round(value) + " ms"
                onSliderMoved: leadSend.restart()
                Timer {
                    id: leadSend
                    interval: 400
                    onTriggered: tab.set({leadMs: Math.round(lead.value)})
                }
            }
            NativeHint {
                text: "Sends the show this much before the phrase starts, so it lands on the beat."
            }
            Entry.SwitchEntry {
                objectName: "maestroAutoStart"
                text: "Start sending after a restart"
                checkedExternally: !!tab.cfg.autoStart
                onClicked: tab.set({autoStart: !tab.cfg.autoStart})
            }
        },
        NativeSection {
            label: "Mixer faders (MIDI)"
            enabled: tab.editable
            Entry.ListEntry {
                objectName: "maestroFaderMapping"
                text: "Fader mapping"
                values: ["Two players", "Four decks"]
                currentValue: tab.model.fourFaders ? "Four decks" : "Two players"
                onSelected: function(index) {
                    tab.set(index === 1 ? {deckCC: tab.deckCC, cross: ""} : {deckCC: []})
                }
            }
            Entry.ListEntry {
                objectName: "maestroMidiChannel"
                text: "MIDI channel"
                style: tab.stepper
                values: tab.numbers(1, 16)
                currentValue: String(tab.cfg.channel || 16)
                onSelected: function(index) { tab.set({channel: index + 1}) }
            }
            Repeater {
                model: tab.model.fourFaders ? ["Deck 1 · left A", "Deck 2 · right A", "Deck 3 · left B", "Deck 4 · right B"] : []
                delegate: Entry.ListEntry {
                    objectName: "maestroDeckCC" + (index + 1)
                    text: modelData + " fader CC"
                    style: tab.stepper
                    values: tab.numbers(0, 127)
                    currentValue: String((tab.deckCC || [0, 1, 2, 3])[index])
                    onSelected: function(value) { tab.setDeckCC(index, value) }
                }
            }
            Entry.ListEntry {
                visible: !tab.model.fourFaders
                text: "This player's fader CC"
                style: tab.stepper
                values: tab.numbers(0, 127)
                currentValue: String(tab.cfg.localCC || 0)
                onSelected: function(value) { tab.set({localCC: value}) }
            }
            Entry.ListEntry {
                visible: !tab.model.fourFaders
                text: "Linked player's fader CC"
                style: tab.stepper
                values: tab.numbers(0, 127)
                currentValue: String(tab.cfg.peerCC === undefined ? 1 : tab.cfg.peerCC)
                onSelected: function(value) { tab.set({peerCC: value}) }
            }
            Entry.ListEntry {
                visible: !tab.model.fourFaders
                text: "Crossfader"
                values: ["Bypass", "Left = this", "Left = linked"]
                currentValue: tab.cfg.cross === "local-X" ? "Left = this" : tab.cfg.cross === "local-Y" ? "Left = linked" : "Bypass"
                onSelected: function(index) { tab.set({cross: ["", "local-X", "local-Y"][index]}) }
            }
            Entry.ListEntry {
                visible: !tab.model.fourFaders && !!tab.cfg.cross
                text: "Crossfader CC"
                style: tab.stepper
                values: tab.numbers(0, 127)
                currentValue: String(tab.cfg.crossCC === undefined ? 5 : tab.cfg.crossCC)
                onSelected: function(value) { tab.set({crossCC: value}) }
            }
        },
        NativeSection {
            objectName: "maestroMidiInputs"
            label: "MIDI input"
            enabled: tab.editable
            NativeChoice {
                objectName: "maestroMidiOff"
                text: "Off"
                detail: "follow the deck clock"
                selected: !tab.cfg.device
                onChosen: tab.set({device: ""})
            }
            Repeater {
                model: tab.model.midi.devices || []
                delegate: NativeChoice {
                    objectName: "maestroMidiDevice_" + index
                    text: modelData.replace("/dev/snd/", "")
                    detail: "USB-MIDI"
                    selected: modelData === tab.cfg.device
                    onChosen: tab.set({device: modelData})
                }
            }
            NativeChoice {
                // A saved input that is no longer plugged in.
                visible: !!tab.cfg.device && (tab.model.midi.devices || []).indexOf(tab.cfg.device) < 0
                text: (tab.cfg.device || "").replace("/dev/snd/", "")
                detail: "not connected"
                selected: true
                textItem.color: Style.systemOrange01Color
            }
            NativeHint {
                text: tab.model.midi.error ? "MIDI: " + tab.model.midi.error
                    : tab.model.midi.last || "Move each assigned channel fader once after choosing an input."
                warning: !!tab.model.midi.error
            }
        },
        Item { Layout.preferredHeight: 32 }
    ]
}
