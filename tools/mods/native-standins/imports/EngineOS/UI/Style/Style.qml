pragma Singleton
import QtQuick 2.12

// Stand-in for Engine's C++ Style singleton (dark theme), so the native MaestroDMX screens
// load outside Engine in the panel check. Only the names the screens use; values approximate.
QtObject {
    readonly property color base01Color: "#000000"
    readonly property color surface01Color: "#000000"
    readonly property color surface02Color: "#1b1b1b"
    readonly property color surface03Color: "#2b2b2b"
    readonly property color surface04Color: "#3b3b3b"
    readonly property color font01Color: "#dcdcdc"
    readonly property color font02Color: "#9a9a9a"
    readonly property color fontInverted02Color: "#1b1b1b"
    readonly property color active01Color: "#00d062"
    readonly property color active02Color: "#00d062"
    readonly property color icon01Color: "#00d062"
    readonly property color icon02Color: "#dcdcdc"
    readonly property color disabled01Color: "#555555"
    readonly property color systemGreen01Color: "#00d062"
    readonly property color systemOrange01Color: "#ff9f1a"
    readonly property color error01Color: "#ff4d4d"
    readonly property int colorAnimationDuration: 150
    readonly property font fontH0: Qt.font({family: "Roboto", pixelSize: 30})
    readonly property font fontH2: Qt.font({family: "Roboto", pixelSize: 20})
    readonly property font fontH3: Qt.font({family: "Roboto", pixelSize: 18})
    function mainFont(size, weight, capitalization) {
        return Qt.font({family: "Roboto", pixelSize: size, weight: weight, capitalization: capitalization})
    }
}
