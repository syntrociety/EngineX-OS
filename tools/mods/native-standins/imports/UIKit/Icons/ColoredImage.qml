import QtQuick 2.12

// A firmware test may supply the original icon from its own local fixture.
Item {
    id: icon
    property url source
    property color color: "white"
    onColorChanged: bulb.requestPaint()
    Image {
        id: original
        objectName: "maestroNativeLightingImage"
        anchors.fill: parent
        fillMode: Image.PreserveAspectFit
        source: typeof maestroNativeLightingIcon !== "undefined" ? maestroNativeLightingIcon : ""
        visible: status === Image.Ready
    }
    Canvas {
        id: bulb
        anchors.fill: parent
        visible: !original.visible
        onPaint: {
            var ctx = getContext("2d")
            ctx.clearRect(0, 0, width, height)
            ctx.save()
            ctx.scale(width / 48, height / 48)
            ctx.strokeStyle = icon.color
            ctx.lineWidth = 3.5
            ctx.lineCap = "round"
            ctx.beginPath()
            ctx.moveTo(18, 30)
            ctx.bezierCurveTo(18, 25, 12, 24, 12, 16)
            ctx.bezierCurveTo(12, 1, 36, 1, 36, 16)
            ctx.bezierCurveTo(36, 24, 30, 25, 30, 30)
            ctx.closePath()
            ctx.stroke()
            ctx.beginPath()
            ctx.moveTo(19, 35)
            ctx.lineTo(29, 35)
            ctx.moveTo(21, 40)
            ctx.lineTo(27, 40)
            ctx.stroke()
            ctx.restore()
        }
    }
}
