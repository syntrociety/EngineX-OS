import QtQuick 2.12

// MaestroDMX state and actions for the native screens: one place for what the helper reports
// and what a screen may ask, so every sub-tab reads the same numbers.
QtObject {
    id: model
    property var status: ({})
    property bool available: false
    signal command(var body)

    readonly property var cfg: status.config || ({})
    readonly property var midi: status.midi || ({})
    readonly property bool fourFaders: !!cfg.deckCC && cfg.deckCC.length === 4
    readonly property var decks: status.decks || []
    // Read-only feedback from Maestro's MCP endpoint (empty when off or unreachable).
    readonly property var catalog: status.catalog || ({})
    // Brightness per fixture group (scaled on Maestro's Stage) and the global level sent over OSC.
    readonly property var dim: status.dim || ({})
    readonly property var dimGroups: dim.groups || []
    readonly property var follow: status.deckFollow || null
    readonly property var playingDeck: decks.filter(function(d) { return d.sourceId === status.source })[0] || null
    readonly property bool linked: !!catalog.reachable
    readonly property var shows: catalog.shows || []
    readonly property var playing: linked && catalog.playing ? catalog.playing : null
    readonly property bool armed: !!status.armed
    readonly property bool oscRequested: !!status.armed || !!status.starting
    // Beats until the next phrase boundary, counting the current beat (0 without a clock).
    readonly property int beatsLeft: status.valid && cfg.phrase ? cfg.phrase - status.beat + 1 : 0
    // Settings are read-only while OSC runs: the helper refuses them then.
    readonly property bool editable: available && !oscRequested

    readonly property string connection: !cfg.host || !cfg.mcpPort ? "Feedback off"
        : linked ? "Maestro connected" : "Maestro unreachable"
    readonly property string oscState: !available ? "Helper offline" : armed ? "OSC active"
        : status.starting ? "OSC starting" : "OSC off"
    readonly property string address: cfg.host ? cfg.host + " · OSC " + cfg.port
        + (cfg.mcpPort ? " · MCP " + cfg.mcpPort : "")
        + (cfg.leadMs ? " · " + cfg.leadMs + " ms lead time" : "") : "Not set"

    function configure(changes) {
        command({action: "maestroConfigure", config: Object.assign({}, cfg, changes)})
    }
    function setOsc(on) {
        command({action: on ? "maestroStart" : "maestroStop"})
    }
    // A saved show name or a Lightstage show id, resolved against Maestro's list.
    function showInfo(target) {
        if (!target) return null
        for (var i = 0; i < shows.length; i++)
            if (shows[i].name === target || shows[i].id === target) return shows[i]
        return null
    }
    function showLabel(target) {
        var info = showInfo(target)
        return info ? info.name : (target || "")
    }
    function clock(seconds) {
        var m = Math.floor(seconds / 60), s = seconds % 60
        return m + ":" + (s < 10 ? "0" : "") + s
    }
    // Lowest and highest cue energy of a show (0-100, from Maestro's cue settings).
    function energyRange(info) {
        var e = info && info.energy ? info.energy : []
        if (!e.length) return ""
        var lo = Math.min.apply(null, e), hi = Math.max.apply(null, e)
        return lo === hi ? String(lo) : lo + "–" + hi
    }
    // "Manual · Laser · 20 cues · Energy 13–65" for a show, or "" when Maestro does not know it.
    function summary(target) {
        var info = showInfo(target)
        if (!info) return ""
        var parts = [info.auto ? "Runs by itself · " + clock(info.seconds) : "Manual"]
        if (info.laser) parts.push("Laser")
        parts.push(info.cues + (info.cues === 1 ? " cue" : " cues"))
        var range = energyRange(info)
        if (range) parts.push("Energy " + range)
        return parts.join(" · ")
    }
    // Why a mapped show cannot be confirmed on Maestro, or "" when it can.
    function routeProblem(target) {
        if (!target || !linked || showInfo(target)) return ""
        return "Show not found on Maestro"
    }
    function mappedShow(deck) {
        if (!deck) return ""
        var tag = deck.lightTag || deck.planTag
        if (!tag) return deck.title || deck.trackKey ? cfg.fallbackShow || "" : ""
        if (deck.lightTag) {
            var manual = (cfg.shows || {})[tag]
            if (manual) return manual
        }
        return /^[0-9a-f]{32}$/.test(tag) ? tag.replace(/^(.{8})(.{4})(.{4})(.{4})(.{12})$/, "$1-$2-$3-$4-$5") : ""
    }
    function deckShowLabel(deck, target) {
        if (!deck.lightTag && !deck.planTag)
            return target ? "Default · " + showLabel(target) : "No show for this track"
        if (!target) return deck.lightTag ? "Tag not assigned" : "Recording plan · unknown show"
        var prefix = deck.lightTag ? "" : "Recording plan · "
        return prefix + showLabel(target) + (routeProblem(target) ? " · not on Maestro" : "")
    }
    // Channel fader from the Xone MIDI input (0-127), or -1 when unknown.
    function faderOf(deck) {
        if (!deck || deck.source !== "local" && deck.source !== "peer") return -1
        var v = fourFaders ? (midi.decks || [])[deck.deck - 1] : deck.source === "local" ? midi.local : midi.peer
        return v === undefined || v === null ? -1 : v
    }
    readonly property string deckSelection: midi.ready ? "Follows the Xone faders"
        : midi.connected ? "Move each assigned fader once" : "Follows the deck clock"
    // Saves or removes one manual tag assignment; returns an error message, or "".
    function saveRoute(previousTag, tag, show, remove) {
        var routes = Object.assign({}, cfg.shows || {})
        tag = (tag || "").trim()
        show = (show || "").trim()
        if (!remove && (!/^[a-z0-9][a-z0-9_-]{0,31}$/.test(tag) || !show))
            return "Enter a tag (a–z, 0–9, - or _) and choose a show."
        if (!remove && tag !== previousTag && Object.prototype.hasOwnProperty.call(routes, tag))
            return "This tag is already assigned."
        if (previousTag) delete routes[previousTag]
        if (!remove) Object.defineProperty(routes, tag, {enumerable: true, configurable: true, writable: true, value: show})
        configure({shows: routes})
        return ""
    }
    function dimSet(zone, percent) {
        command({action: "maestroDim", zone: zone, percent: Math.max(10, Math.min(100, Math.round(percent)))})
    }
    function globalSet(percent) {
        command({action: "maestroGlobal", percent: Math.max(10, Math.min(100, Math.round(percent)))})
    }
    function refreshGroups() {
        command({action: "maestroDimRead"})
    }
}
