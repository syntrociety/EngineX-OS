import QtQuick 2.12
import Planck 1.0

NativeSection {
    label: "Internal mixer"
    Repeater {
        model: 4
        NativeLevelEntry {
            readonly property int channel: index + 1
            readonly property var volume: Planck.getProperty("/Engine/Mixer/Channel" + channel + "/Volume/Level")
            readonly property var reading: volume && volume.translator ? volume.translator.value : null
            objectName: "prime4Fader" + channel
            text: "Channel " + channel
            level: typeof reading === "number" && reading >= 0 && reading <= 1 ? reading : -1
            valueText: level >= 0 ? Math.round(level * 100) + " %" : "Unavailable"
        }
    }
}
