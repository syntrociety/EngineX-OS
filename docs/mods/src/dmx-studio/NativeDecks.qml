import QtQuick 2.12
import QtQuick.Layouts 1.12
import EngineOS.UI.Style 1.0
import "qrc:/Skins/Embedded/Views/ControlCenter/Tabs/Preferences/Base" as PrefsBase
import "qrc:/Skins/Embedded/Views/ControlCenter/Tabs/Preferences/Entries/Base" as Entry

// Decks: per deck the track, its light tag, the show that tag points to and the channel fader.
PrefsBase.FlickableTabContent {
    id: tab
    objectName: "maestroDecksTab"
    property QtObject model

    content: [
        NativeSection {
            first: true
            label: "Deck selection"
            Entry.PrefsValueEntry {
                objectName: "maestroDeckSelection"
                text: "Next show comes from"
                value: tab.model.deckSelection
            }
            NativeHint {
                text: tab.model.midi.error ? "MIDI input: " + tab.model.midi.error
                    : tab.model.midi.last || ""
                warning: !!tab.model.midi.error
            }
        },
        Entry.PrefsValueEntry {
            visible: !tab.model.decks.length
            text: "No decks reporting to the deck clock"
        },
        Repeater {
            model: tab.model.decks
            delegate: NativeSection {
                id: deckSection
                readonly property var deck: modelData
                readonly property bool leads: deck.sourceId === tab.model.status.source
                readonly property string mapped: tab.model.mappedShow(deck)
                readonly property int fader: tab.model.faderOf(deck)
                label: "Deck " + deck.deck + " · " + (deck.source === "local" ? "this player" : deck.source === "peer" ? "linked player" : deck.source)
                    + (leads ? " · following tags" : "")
                Entry.PrefsValueEntry {
                    text: "Track"
                    value: deck.title || "Unknown track"
                }
                Entry.PrefsValueEntry {
                    text: "State"
                    value: (deck.cue ? "Cue preview" : deck.playing ? "Playing" : "Paused")
                        + (deck.bpm > 0 ? " · " + Number(deck.bpm).toFixed(1) + " BPM" : "")
                }
                Entry.PrefsValueEntry {
                    text: "Light tag"
                    value: deck.lightTag ? "[licht:" + deck.lightTag + "]" : "None"
                    textItem.color: deck.lightTag ? Style.font01Color : Style.font02Color
                }
                Entry.PrefsValueEntry {
                    text: "Show"
                    value: tab.model.deckShowLabel(deck, deckSection.mapped)
                    textItem.color: !deck.lightTag && !deck.planTag ? Style.font02Color
                        : !deckSection.mapped || tab.model.routeProblem(deckSection.mapped) ? Style.systemOrange01Color : Style.font01Color
                }
                NativeLevelEntry {
                    text: "Channel fader"
                    visible: deck.source === "local" || deck.source === "peer"
                    level: deckSection.fader >= 0 ? deckSection.fader / 127 : -1
                    valueText: deckSection.fader >= 0 ? Math.round(deckSection.fader * 100 / 127) + " %" : "No MIDI"
                }
            }
        },
        Item { Layout.preferredHeight: 32 }
    ]
}
