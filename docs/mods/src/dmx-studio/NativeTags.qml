import QtQuick 2.12
import QtQuick.Layouts 1.12
import EngineOS.UI.Style 1.0
import "qrc:/Skins/Embedded/Views/ControlCenter/Tabs/Preferences/Base" as PrefsBase
import "qrc:/Skins/Embedded/Views/ControlCenter/Tabs/Preferences/Entries/Base" as Entry

// Tags: which saved Maestro show a [licht:tag] in the track comment asks for.
PrefsBase.FlickableTabContent {
    id: tab
    objectName: "maestroTagsTab"
    property QtObject model
    property string editingTag: ""   // the assignment being edited, or "" for a new one
    property string chosenShow: ""
    property string error: ""
    readonly property var routes: model.cfg.shows || ({})
    readonly property var tags: Object.keys(routes).sort()

    function edit(tag) {
        editingTag = tag
        tagEntry.setText(tag)
        chosenShow = tag ? routes[tag] : ""
        error = ""
    }
    function save(remove) {
        error = model.saveRoute(editingTag, tagEntry.fieldText, chosenShow, remove)
        if (!error) edit("")
    }

    content: [
        NativeSection {
            first: true
            label: "Assigned tags"
            Entry.PrefsValueEntry {
                visible: !tab.tags.length
                text: "No tags assigned yet"
                textColor: Style.font02Color
            }
            Repeater {
                model: tab.tags
                delegate: NativeChoice {
                    objectName: "maestroTag_" + modelData
                    text: "[licht:" + modelData + "]"
                    selected: modelData === tab.editingTag
                    detail: tab.model.routeProblem(tab.routes[modelData]) || tab.model.showLabel(tab.routes[modelData])
                    textItem.color: tab.model.routeProblem(tab.routes[modelData]) ? Style.systemOrange01Color
                        : selected ? Style.active01Color : Style.font02Color
                    onChosen: tab.edit(modelData === tab.editingTag ? "" : modelData)
                }
            }
        },
        NativeSection {
            objectName: "maestroAssignmentForm"
            label: tab.editingTag ? "Edit [licht:" + tab.editingTag + "]" : "New assignment"
            enabled: tab.model.editable
            NativeTextEntry {
                id: tagEntry
                objectName: "maestroTagInput"
                text: "Tag"
                placeholder: "warmup"
                inputMethodHints: Qt.ImhPreferLowercase | Qt.ImhNoAutoUppercase
            }
            NativeHint {
                text: tab.model.editable ? "Put [licht:" + (tagEntry.fieldText.trim() || "warmup") + "] in the track comment. Add [L:P01] to a hot cue or saved loop to select cue P01 in this show."
                    : "Turn off Send shows to Maestro on the Show tab to change assignments."
                warning: !tab.model.editable && tab.model.available
            }
        },
        NativeSection {
            label: tab.model.linked ? "Show on Maestro" : "Show on Maestro · not connected"
            enabled: tab.model.editable
            Repeater {
                model: tab.model.shows
                delegate: NativeChoice {
                    objectName: "maestroShowChoice_" + index
                    text: modelData.name
                    detail: tab.model.summary(modelData.name)
                    selected: modelData.name === tab.chosenShow
                    onChosen: tab.chosenShow = modelData.name
                }
            }
            Entry.PrefsValueEntry {
                visible: !tab.model.shows.length
                text: tab.chosenShow || "No shows from Maestro"
                textColor: tab.chosenShow ? Style.active01Color : Style.font02Color
                value: tab.chosenShow ? "Saved name" : "Turn on the MCP port under Settings"
            }
        },
        NativeSection {
            labelVisible: false
            enabled: tab.model.editable
            Entry.PrefsButtonEntry {
                objectName: "maestroSaveAssignment"
                text: tab.editingTag ? "Save changes" : "Add assignment"
                buttonText: "Save"
                enabled: !!tagEntry.fieldText.trim() && !!tab.chosenShow
                onClicked: tab.save(false)
            }
            Entry.PrefsButtonEntry {
                objectName: "maestroRemoveAssignment"
                visible: !!tab.editingTag
                text: "Remove [licht:" + tab.editingTag + "]"
                buttonText: "Remove"
                onClicked: tab.save(true)
            }
            NativeHint {
                text: tab.error
                warning: true
            }
        },
        NativeSection {
            label: "Tracks without a light tag"
            Entry.PrefsValueEntry {
                text: "Default show"
                value: tab.model.showLabel(tab.model.cfg.fallbackShow) || "Off"
            }
            NativeHint {
                text: "For automatic cue changes on untagged tracks, choose a show marked 'Runs by itself'. A cue with unlimited duration waits for a cue command."
            }
            Entry.PrefsButtonEntry {
                text: "Use selected show as default"
                buttonText: "Set"
                enabled: tab.model.editable && !!tab.model.showInfo(tab.chosenShow)
                onClicked: tab.model.configure({fallbackShow: tab.model.showInfo(tab.chosenShow).id})
            }
            Entry.PrefsButtonEntry {
                visible: !!tab.model.cfg.fallbackShow
                enabled: tab.model.editable
                text: "Clear default show"
                buttonText: "Clear"
                onClicked: tab.model.configure({fallbackShow: ""})
            }
        },
        Item { Layout.preferredHeight: 32 }
    ]
}
