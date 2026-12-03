import QtQuick 2.12
import QtQuick.Controls 2.12
import QtQuick.Layouts 1.12
import EngineOS.UI.Style 1.0
import "qrc:/Skins/Embedded/Views/ControlCenter/Tabs/Preferences/Base" as PrefsBase
import "qrc:/Skins/Embedded/Views/ControlCenter/Tabs/Preferences/Entries/Base" as Entry

// Brightness: every light at once over OSC, and per fixture group on Maestro's Stage.
PrefsBase.FlickableTabContent {
    id: tab
    objectName: "maestroBrightnessTab"
    property QtObject model
    readonly property int global: model.available && typeof model.status.liveMaster === "number" ? model.status.liveMaster : -1
    readonly property bool canGlobal: model.available && !!model.cfg.host
    onVisibleChanged: if (visible && model.available) model.refreshGroups()

    content: [
        NativeSection {
            first: true
            label: "All fixtures"
            Entry.PrefsSliderEntry {
                id: globalSlider
                objectName: "maestroGlobalSlider"
                text: "Brightness"
                enabled: tab.canGlobal
                from: 10
                to: 100
                stepSize: 10
                snapMode: Slider.SnapAlways
                property int requested: -1
                function sendRequested() {
                    if (requested < 0) return
                    globalSend.stop()
                    tab.model.globalSet(requested)
                }
                sliderValue: pressed && requested >= 0 ? requested : Math.max(from, tab.global)
                sliderValueText: pressed ? Math.round(value) + " %" : tab.global < 0 ? "—" :
                    tab.global + (tab.model.status.liveMasterConfirmed ? " %" : " % (sent)")
                onSliderMoved: {
                    requested = Math.round(value)
                    globalSend.restart()
                }
                onPressedChanged: {
                    if (pressed) requested = -1
                    else if (globalSend.running) sendRequested()
                }
                Timer {
                    id: globalSend
                    interval: 250
                    onTriggered: globalSlider.sendRequested()
                }
            }
            NativeHint {
                text: "Every light, the laser too, in every show. 100 % is the brightness of the Stage."
            }
        },
        NativeSection {
            label: "Fixture groups"
            Repeater {
                model: tab.model.dimGroups
                delegate: Item {
                    // One group: a slider when it has a brightness channel, otherwise a note.
                    readonly property var group: modelData
                    readonly property bool dimmable: group.fixtures > 0
                    Layout.fillWidth: true
                    Layout.preferredWidth: 540
                    Layout.preferredHeight: column.implicitHeight
                    ColumnLayout {
                        id: column
                        width: parent.width
                        spacing: 4
                        Entry.PrefsSliderEntry {
                            id: groupSlider
                            objectName: "maestroGroupSlider_" + group.zone
                            visible: dimmable
                            text: "Zone " + group.zone + " · " + group.name
                            enabled: tab.model.available
                            from: 10
                            to: 100
                            stepSize: 10
                            snapMode: Slider.SnapAlways
                            sliderValue: group.percent
                            sliderValueText: Math.round(value) + " %"
                            onSliderMoved: groupSend.restart()
                            Timer {
                                id: groupSend
                                interval: 250
                                onTriggered: tab.model.dimSet(group.zone, groupSlider.value)
                            }
                        }
                        Entry.PrefsValueEntry {
                            visible: !dimmable
                            text: "Zone " + group.zone + " · " + group.name
                            value: "No brightness channel"
                            textItem.color: Style.font02Color
                        }
                        NativeHint {
                            text: dimmable ? group.fixtures + (group.fixtures === 1 ? " fixture" : " fixtures")
                                + (group.skipped ? " · " + group.skipped + " without a brightness channel" : "")
                                : "Use All fixtures for this group."
                        }
                    }
                }
            }
            Entry.PrefsValueEntry {
                visible: !tab.model.dimGroups.length
                text: !tab.model.cfg.mcpPort ? "Turn on the MCP port under Settings" : "No groups loaded"
                textColor: Style.font02Color
            }
            NativeHint {
                text: tab.model.dim.error || ""
                warning: true
            }
        },
        NativeSection {
            labelVisible: false
            Entry.PrefsButtonEntry {
                objectName: "maestroResetBrightness"
                text: "Everything back to 100 %"
                buttonText: "Reset"
                enabled: tab.canGlobal
                onClicked: {
                    tab.model.globalSet(100)
                    for (var i = 0; i < tab.model.dimGroups.length; i++)
                        if (tab.model.dimGroups[i].fixtures > 0 && tab.model.dimGroups[i].percent !== 100)
                            tab.model.dimSet(tab.model.dimGroups[i].zone, 100)
                }
            }
            Entry.PrefsButtonEntry {
                text: "Read groups from Maestro again"
                buttonText: "Refresh"
                enabled: tab.model.available && !!tab.model.cfg.host && !!tab.model.cfg.mcpPort
                onClicked: tab.model.refreshGroups()
            }
        },
        Item { Layout.preferredHeight: 32 }
    ]
}
