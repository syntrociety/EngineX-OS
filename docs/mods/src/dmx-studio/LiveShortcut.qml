import QtQuick 2.12
import QtQuick.Controls 2.12
import QtQuick.Layouts 1.12
import EngineOS.UI.Style 1.0
import UIKit.Compounds 1.0 as Compounds
import UIKit.Icons 1.0 as Icons

Compounds.StatusBarButton {
    id: shortcut
    objectName: "maestroLiveShortcut"
    dividerVisible: true
    iconSize: 42
    iconItem: Icons.ColoredImage {
        objectName: "maestroLightingIcon"
        source: "qrc:/Skins/Embedded/Views/ControlCenter/Tabs/ControlCenter/UberEntries/Entries/img/icon_lighting.png"
    }
    checked: overlay.visible
    foregroundColor: checked || pressed ? Style.active01Color : Style.icon02Color
    Accessible.name: "Open Maestro live lighting controls"
    onClicked: overlay.open()
    Popup {
        id: overlay
        onOpened: if (liveLoader.item) liveLoader.item.openShows()
        objectName: "maestroLiveOverlay"
        parent: Overlay.overlay
        x: 0
        y: 0
        width: parent ? parent.width : 0
        height: parent ? parent.height : 0
        modal: true
        focus: true
        padding: 8
        closePolicy: Popup.CloseOnEscape
        background: Rectangle { color: Style.surface01Color }
        contentItem: FocusScope {
            focus: true
            Keys.onBackPressed: overlay.close()
            ColumnLayout {
                anchors.fill: parent
                RowLayout {
                    Layout.fillWidth: true
                    Layout.leftMargin: overlay.width < 900 ? 12 : 20
                    Layout.rightMargin: Layout.leftMargin
                    Label { text: "Maestro Live"; font: Style.fontH0; color: Style.font01Color; Layout.fillWidth: true }
                    LiveButton {
                        objectName: "liveBackToDeck"
                        text: "Back to deck"
                        Layout.preferredWidth: 168
                        Layout.preferredHeight: 56
                        onClicked: overlay.close()
                    }
                }
                Loader {
                    id: liveLoader
                    // Closing hides the panel immediately. Keep its sender alive until the last reply.
                    property bool sending: false
                    active: overlay.visible || sending
                    clip: true
                    Layout.fillWidth: true
                    Layout.fillHeight: true
                    Layout.minimumHeight: 0
                    sourceComponent: Component {
                        Panel {
                            liveOnly: true
                            onLiveSendingChanged: liveLoader.sending = liveSending
                        }
                    }
                }
            }
        }
    }
}
