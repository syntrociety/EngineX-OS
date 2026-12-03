import QtQuick 2.12
import QtQuick.Layouts 1.12
import QtQml.Models 2.12
import EngineOS.UI.Style 1.0
import "qrc:/Skins/Embedded/Views/ControlCenter/Tabs/Preferences" as Prefs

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

    // The native tab view exposes its tab bar by objectName on both r2 player layouts.
    property Item menuBar: null
    readonly property int statusInset: 12
    readonly property bool statusFits: !!menuBar && menuBar.availableHeight > 0 &&
        menuBar.width >= menuBar.contentItem.implicitWidth + indicators.implicitWidth + 3 * statusInset
    Component.onCompleted: {
        for (var i = 0; i < tabs.children.length; i++) {
            if (tabs.children[i].objectName === "ControlCenter_SubTabBar") {
                menuBar = tabs.children[i]
                break
            }
        }
    }
    Binding {
        target: page.menuBar
        property: "rightPadding"
        when: page.statusFits
        value: indicators.implicitWidth + 2 * page.statusInset
    }

    Item {
        id: statusFallback
        visible: !page.statusFits
        Layout.fillWidth: true
        Layout.preferredHeight: indicators.implicitHeight + 8
        Row {
            id: indicators
            objectName: "maestroStatusBand"
            parent: page.statusFits ? page.menuBar : statusFallback
            z: 3
            anchors.right: parent.right
            anchors.rightMargin: page.statusFits ? page.statusInset : (tabs.narrow ? 24 : 88)
            anchors.verticalCenter: parent.verticalCenter
            spacing: 16
            Repeater {
                model: [
                    {text: maestro.linked ? "Maestro" : maestro.connection, tone: maestro.linked ? 1 : maestro.connection === "Feedback off" ? 0 : 2},
                    {text: maestro.oscState, tone: maestro.armed ? 1 : !maestro.available || maestro.status.starting ? 2 : 0}
                ]
                delegate: Row {
                    spacing: 7
                    Rectangle {
                        anchors.verticalCenter: parent.verticalCenter
                        width: 10
                        height: 10
                        radius: 5
                        color: modelData.tone === 1 ? Style.systemGreen01Color : modelData.tone === 2 ? Style.systemOrange01Color : Style.font02Color
                    }
                    Text {
                        text: modelData.text
                        color: modelData.tone === 2 ? Style.systemOrange01Color : Style.font02Color
                        font.family: Style.fontH2.family
                        font.pixelSize: 18
                    }
                }
            }
        }
    }
    Text {
        Layout.fillWidth: true
        Layout.leftMargin: tabs.narrow ? 24 : 88
        Layout.rightMargin: Layout.leftMargin
        visible: text.length > 0
        text: page.panel ? page.panel.actionError : ""
        textFormat: Text.PlainText
        wrapMode: Text.WordWrap
        color: Style.systemOrange01Color
        font: Style.fontH2
    }

    Prefs.PreferencesTabView {
        id: tabs
        objectName: "maestroTabs"
        Layout.topMargin: 12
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
