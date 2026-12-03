import QtQuick 2.12
import QtQuick.Controls 2.12
import QtQuick.Layouts 1.12
import EngineOS.UI.Style 1.0

// Stand-in for Engine's Settings sub-tabs: a tab bar and one view per tab.
FocusScope {
    id: tabView
    Layout.fillWidth: true
    Layout.fillHeight: true
    property alias tabs: tabBarRepeater.model
    property alias views: stackRepeater.model
    readonly property bool narrow: false
    property alias currentIndex: tabBar.currentIndex
    function tabIndex(name) {
        for (var index = 0; index < tabs.count; ++index)
            if (tabs.get(index).display === name) return index
        return -1
    }
    function selectTab(name) {
        var index = tabIndex(name)
        if (index >= 0) tabBar.currentIndex = index
    }
    TabBar {
        id: tabBar
        objectName: "ControlCenter_SubTabBar"
        anchors { left: parent.left; leftMargin: 88; right: parent.right; rightMargin: 88 }
        height: 64
        background: Rectangle { color: Style.surface02Color }
        Repeater {
            id: tabBarRepeater
            TabButton {
                text: model.display
                height: 64
                background: Rectangle { color: checked ? Style.surface03Color : Style.surface02Color }
                contentItem: Text { text: parent.text; font: Style.mainFont(20, Font.Normal, Font.AllUppercase); color: parent.checked ? Style.active01Color : Style.font01Color; horizontalAlignment: Text.AlignHCenter; verticalAlignment: Text.AlignVCenter }
            }
        }
    }
    StackLayout {
        anchors { left: parent.left; leftMargin: 88; right: parent.right; rightMargin: 88; top: tabBar.bottom; topMargin: 4; bottom: parent.bottom; bottomMargin: 29 }
        currentIndex: tabBar.currentIndex
        Repeater { id: stackRepeater }
    }
}
