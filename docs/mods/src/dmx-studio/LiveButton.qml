import QtQuick 2.12
import QtQuick.Controls 2.12
import EngineOS.UI.Style 1.0

// The full painted tile is the control, including its padding and selection border.
AbstractButton {
    id: button
    property bool accented: false
    property color activeFill: "transparent"
    readonly property bool filled: accented && activeFill.a > 0
    property bool wrapLabel: false
    implicitWidth: Math.max(64, label.implicitWidth + leftPadding + rightPadding)
    implicitHeight: 56
    leftPadding: 8
    rightPadding: 8
    topPadding: 2
    bottomPadding: 2
    font: Style.fontH2
    Accessible.name: text

    background: Rectangle {
        radius: 5
        color: button.filled ? (button.down ? Qt.darker(button.activeFill, 1.12) : button.activeFill) :
            button.down ? Style.surface04Color : button.accented ? Style.surface03Color : Style.surface02Color
        border.width: button.accented || button.visualFocus ? 2 : 1
        border.color: button.filled ? button.activeFill : button.accented || button.visualFocus ? Style.active01Color : Style.surface04Color
    }
    contentItem: Text {
        id: label
        text: button.text
        font: button.font
        color: button.filled ? Style.fontInverted02Color : !button.enabled ? Style.font02Color : button.accented ? Style.active01Color : Style.font01Color
        horizontalAlignment: Text.AlignHCenter
        verticalAlignment: Text.AlignVCenter
        wrapMode: button.wrapLabel ? Text.Wrap : Text.NoWrap
        maximumLineCount: button.wrapLabel ? 2 : 1
        elide: Text.ElideRight
        textFormat: Text.PlainText
    }
}
