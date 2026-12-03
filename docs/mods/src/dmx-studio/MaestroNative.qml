import QtQuick 2.12
import QtQuick.Layouts 1.12
import QtQml.Models 2.12
import EngineOS.UI.Style 1.0
import "qrc:/Skins/Embedded/Views/ControlCenter/Tabs/Preferences" as Prefs

// The MaestroDMX tab built like Engine's own Settings tab: the band above the sub-tabs, then
// Engine's sub-tab bar with one scrolling list of settings rows per sub-tab. DMX Studio's own
// direct DMX output is left out: with Maestro, Maestro drives the fixtures.
ColumnLayout {
    id: page
    objectName: "maestroNative"
    property var panel
    readonly property alias model: maestro
    readonly property alias tabView: tabs
    spacing: 0

    MaestroModel {
        id: maestro
        status: page.panel && page.panel.helperOnline ? (page.panel.state.maestro || {}) : ({})
        available: !!page.panel && page.panel.helperOnline && !!page.panel.state.maestro
        onCommand: function(body) { page.panel.request(body) }
    }

    // Engine's Settings tab keeps 64 px above its sub-tabs; Profile puts its actions there.
    // MaestroDMX shows its live state there, so it stays in view on every sub-tab.
    Item {
        Layout.fillWidth: true
        Layout.preferredHeight: 64
        Row {
            objectName: "maestroStatusBand"
            anchors {
                right: parent.right
                rightMargin: tabs.narrow ? 24 : 88
                verticalCenter: parent.verticalCenter
            }
            spacing: 28
            Repeater {
                model: [
                    {text: maestro.connection, tone: maestro.linked ? 1 : maestro.connection === "Feedback off" ? 0 : 2},
                    {text: maestro.oscState, tone: maestro.armed ? 1 : !maestro.available || maestro.status.starting ? 2 : 0},
                    {text: page.panel && page.panel.actionError ? page.panel.actionError : "", tone: 2}
                ]
                delegate: Row {
                    visible: modelData.text.length > 0
                    spacing: 10
                    Rectangle {
                        anchors.verticalCenter: parent.verticalCenter
                        width: 10
                        height: 10
                        radius: 5
                        color: modelData.tone === 1 ? Style.active01Color : modelData.tone === 2 ? Style.systemOrange01Color : Style.font02Color
                    }
                    Text {
                        anchors.verticalCenter: parent.verticalCenter
                        text: modelData.text
                        color: modelData.tone === 2 ? Style.systemOrange01Color : Style.font02Color
                        font.family: Style.fontH2.family
                        font.pixelSize: 18
                    }
                }
            }
        }
    }

    Prefs.PreferencesTabView {
        id: tabs
        objectName: "maestroTabs"
        tabs: ListModel {
            ListElement { display: "Show" }
            ListElement { display: "Live" }
            ListElement { display: "Decks" }
            ListElement { display: "Tags" }
            ListElement { display: "Brightness" }
            ListElement { display: "Settings" }
        }
        views: ObjectModel {
            NativeShow { model: maestro }
            LivePanel { status: maestro.status; online: maestro.available }
            NativeDecks { model: maestro }
            NativeTags { model: maestro }
            NativeBrightness { model: maestro }
            NativeSettings { model: maestro }
        }
    }
}
