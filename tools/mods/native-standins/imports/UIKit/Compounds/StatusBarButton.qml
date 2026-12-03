import QtQuick 2.12
import QtQuick.Controls 2.12
import EngineOS.UI.Style 1.0

Button {
    id: control
    property bool dividerVisible: false
    property int iconSize: 40
    property alias iconItem: iconLoader.sourceComponent
    property color foregroundColor: pressed ? Style.active01Color : Style.icon02Color
    background: Rectangle { color: "transparent" }
    contentItem: Item {
        Loader {
            id: iconLoader
            anchors.centerIn: parent
            onLoaded: {
                item.color = Qt.binding(function() { return control.foregroundColor })
                item.implicitWidth = control.iconSize
                item.implicitHeight = control.iconSize
            }
        }
    }
}
