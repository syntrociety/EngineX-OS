import QtQuick 2.12

// Track only the background read. Operator commands can always use their own connection.
Timer {
    id: deadline
    interval: 4000
    property var pending: null
    signal timedOut()

    function begin() {
        if (pending) return null
        pending = new XMLHttpRequest()
        start()
        return pending
    }

    function finish(request) {
        if (pending !== request) return false
        stop()
        pending = null
        return true
    }

    function cancel() {
        var request = pending
        pending = null
        if (request) request.abort()
    }

    onTriggered: {
        cancel()
        timedOut()
    }
    Component.onDestruction: cancel()
}
