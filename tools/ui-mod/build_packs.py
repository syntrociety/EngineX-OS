#!/usr/bin/env python3
"""Build the UI packs engine_ui_hook.c loads into Engine (see README.md)."""
import argparse
import json
import os
import re
import shutil
import subprocess
import tarfile
from pathlib import Path

BOOT_READY = r'''
                    id: scBootSplash
                    Timer {
                        id: scBootReadyTimer
                        property bool sent: false
                        property var request: null
                        property double requestAt: 0
                        interval: 1000; repeat: true
                        running: !scBootSplash.active && planckQuickView.isMainScreen && !sent
                        onTriggered: {
                            if (request) {
                                if (Date.now() - requestAt > 5000) {
                                    const old = request; request = null; old.abort()
                                }
                                return
                            }
                            const x = new XMLHttpRequest()
                            request = x; requestAt = Date.now()
                            x.onreadystatechange = function() {
                                if (x.readyState !== XMLHttpRequest.DONE || request !== x) return
                                request = null
                                if (x.status !== 200 || scBootSplash.active) return
                                let token = ""
                                try { token = JSON.parse(x.responseText).token || "" } catch (e) { return }
                                if (!token) return
                                const ack = new XMLHttpRequest()
                                request = ack; requestAt = Date.now()
                                ack.onreadystatechange = function() {
                                    if (ack.readyState !== XMLHttpRequest.DONE || request !== ack) return
                                    request = null
                                    if (ack.status === 200 || ack.status === 204) sent = true
                                }
                                ack.open("POST", "http://127.0.0.1:8080/v1/enginex/boot/ready", true)
                                ack.setRequestHeader("Content-Type", "application/json")
                                ack.send(JSON.stringify({token: token}))
                            }
                            x.open("GET", "http://127.0.0.1:8080/v1/enginex/boot", true)
                            x.send()
                        }
                    }
'''

def verify_boot_ready_loader(text):
    """Fail a new vendor base before emitting a duplicate QML id."""
    blocks = [m.group(1) for m in re.finditer(
        r'\bSplashScreen\s*\{(.*?)\n[ \t]*\}', text, re.S)
        if 'objectName: "SplashScreenLoader"' in m.group(1)]
    if len(blocks) != 1 or re.search(r'(?m)^\s*id\s*:', blocks[0]):
        raise ValueError("boot-ready: stock splash loader is missing or already declares an id")


FX_CONTROLLER = r'''
    property var scFxControllers: []
    property bool scFxMsSending: false
    property int scFxMsRequest: 0
    Timer { id: scFxMsTimeout; interval: 2000; onTriggered: root.scFxMsExpire() }
    function scFxMsExpire() {
        ++scFxMsRequest
        scFxMsSending = false; scFxMsSent = -1
        if (scFxTimeMode !== "ms") { scFxMsWanted = -1; return }
        if (scFxMsWanted >= 10) scFxMsFlush()
    }
    property int scFxMsWanted: -1
    property int scFxMsSent: -1
    function scFxMsFlush() {
        if (scFxMsSending) return
        if (scFxTimeMode !== "ms") { scFxMsWanted = -1; return }
        if (scFxMsWanted < 10) return
        const ms = scFxMsWanted
        scFxMsWanted = -1; scFxMsSent = ms; scFxMsSending = true
        const request = ++scFxMsRequest
        if (typeof scUiQueue === "undefined") scFxMsTimeout.restart()
        scCall("fxTimeMs=" + ms, function() {
            if (request !== scFxMsRequest) return
            scFxMsTimeout.stop()
            scFxMsSending = false; scFxMsSent = -1
            if (scFxMsWanted === scFxTimeMs) scFxMsWanted = -1
            scFxMsFlush()
        }, function() {
            if (request === scFxMsRequest) scFxMsTimeout.restart()
        })
    }
    function scFxMsSet(ms) {
        scFxMsWanted = ms
        scFxMsFlush()
    }
    function scFxMsController(parameter) {
        if (scFxTimeMode !== "ms" || !parameter) return null
        for (let i = 0; i < scFxControllers.length; ++i) {
            const c = scFxControllers[i]
            if (!c || !c.djFxView || c.scFxBusy) continue
            const mode = c.scFxSelected - c.scFxStock.length + 1
            if ((mode === 1 || mode === 2 || mode === 4) && c.djFxView.variantParameters[0] === parameter) return c
        }
        return null
    }
    function scFxMsStep(parameter, delta) {
        if (!scFxMsController(parameter)) return false
        const base = scFxMsWanted >= 10 ? scFxMsWanted : (scFxMsSending ? scFxMsSent : scFxTimeMs)
        scFxMsSet(Math.max(10, Math.min(4000, base + delta * 10)))
        return true
    }
    function scFxMsKnob(parameter) {
        if (!scFxMsController(parameter)) return
        // The verified native Rate dispatcher has exactly eleven positions.
        const rates = [1/16, 1/8, 1/4, 1/2, 3/4, 1, 2, 4, 8, 16, 32]
        const milliseconds = [10, 18, 33, 60, 110, 200, 364, 663, 1207, 2197, 4000]
        const index = rates.indexOf(parameter.value)
        if (index >= 0) scFxMsSet(milliseconds[index])
    }
    Repeater {
        model: root.scFxSelectorAvailable ? 6 : 0
        delegate: Item {
            id: scCtrl
            width: 0; height: 0; visible: false

    // Scripted actions cross QQmlEngine/context boundaries through Planck.
    readonly property int scFxUnit: index + 1
    property var djFxView: null
    readonly property string scFxPath: Config.audio.fx.sendEffectSlots > 0
        ? "/Engine/Mixer/DJFxUnit" + scFxUnit + "/"
        : "/Engine/Mixer/Channel" + (scFxUnit - 2) + "/DJFx/"
    readonly property var scFxType: Planck.getProperty(scFxPath + "Type")
    readonly property string scFxTypeName: scFxType && scFxType.translator ? scFxType.translator.string : ""
    onScFxTypeNameChanged: {
        if (scFxSelected >= 0 && !scFxBusy && scFxTypeName !== "Flanger") {
            scFxSelected = -1; scFxIndex = djFxView ? djFxView.selectionIndex : -1
            scFxPublishIndex()
            root.scCall("fxUnit=" + scFxUnit + "&fxMode=0")
        }
    }
    Connections {
        target: scCtrl.djFxView
        function onSelectionIndexChanged() {
            if (scCtrl.djFxView && scCtrl.scFxSelected < 0 && !scCtrl.scFxBusy && !scCtrl.scFxBrowsing) {
                scCtrl.scFxIndex = scCtrl.djFxView.selectionIndex
                scCtrl.scFxPublishIndex()
            }
        }
        function onSelectionPopoutVisibleChanged() {
            if (scCtrl.djFxView && !scCtrl.djFxView.selectionPopoutVisible) {
                scFxAutoCommit.stop()
                scCtrl.scFxBrowsing = false
                scCtrl.scFxTurnAccum = 0
                scCtrl.scFxTurnDir = 0
                scCtrl.scFxIndex = scCtrl.scFxSelected
                scCtrl.scFxPublishIndex()
            }
        }
    }
    readonly property string scFxBus: "EngineXFx" + scFxUnit
    readonly property var scFxProps: [
        Planck.createProperty(scFxBus + "Plus", false, 3),
        Planck.createProperty(scFxBus + "Minus", false, 3),
        Planck.createProperty(scFxBus + "Accept", false, 3),
        Planck.createProperty(scFxBus + "Ready", false, 1),
        Planck.createProperty(scFxBus + "Index", 0.0, 0)]
    readonly property var scFxReady: scFxProps && Planck.getProperty("/GUI/Scripted/" + scFxBus + "Ready")
    readonly property var scFxIndexProp: scFxProps && Planck.getProperty("/GUI/Scripted/" + scFxBus + "Index")
    function scFxPublishIndex() {
        if (scFxIndexProp && scFxIndexProp.translator) {
            const idx = scFxIndex >= 0 ? scFxIndex : (scFxSelected >= 0 ? scFxSelected : (djFxView ? djFxView.selectionIndex : -1))
            scFxIndexProp.translator.value = idx >= 0 ? (idx + 1) / 32.0 : 0.0
        }
    }
    readonly property var scFxStock: djFxView ? Array.from(djFxView.effectsNames) : []
    readonly property bool scFxEnabled: !!root.scFxSelectorAvailable && scFxStock.indexOf("Flanger") >= 0
    readonly property var scFxNames: scFxEnabled ? scFxStock.concat([
        "Spiral (PX)", "Pitch Echo (PX)", "Slip Roll (PX)", "Dub Echo (PX)", "Space (PX)", "Jet Flanger (PX)"]) : scFxStock
    readonly property var scFxTimeParameter: djFxView && djFxView.variantParameters.length ? djFxView.variantParameters[0] : null
    Connections {
        target: scCtrl.scFxTimeParameter
        function onValueChanged() { root.scFxMsKnob(scCtrl.scFxTimeParameter) }
    }
    property int scFxIndex: -1
    property int scFxSelected: -1
    property int scFxRequest: 0
    property bool scFxBusy: false
    property bool scFxBrowsing: false
    property int scFxQueued: -1
    property int scFxTurnAccum: 0
    property int scFxTurnDir: 0
    Timer {
        interval: 2000; running: scCtrl.scFxBusy
        onTriggered: {
            ++scCtrl.scFxRequest
            scCtrl.scFxBusy = false; scCtrl.scFxQueued = -1
            scCtrl.scFxIndex = scCtrl.scFxSelected
            scCtrl.scFxPublishIndex()
        }
    }
    Timer {
        id: scFxAutoCommit
        interval: root.scFxSelectTimeoutMs > 0 ? root.scFxSelectTimeoutMs : 3000
        onTriggered: {
            if (root.scFxSelectTimeoutMs > 0 && scCtrl.scFxBrowsing && scCtrl.scFxIndex >= 0) {
                scCtrl.scFxAccept(scCtrl.scFxIndex)
            }
        }
    }
    Connections {
        target: root
        function onScFxSelectTimeoutMsChanged() {
            if (root.scFxSelectTimeoutMs <= 0) scFxAutoCommit.stop()
        }
    }
    function scFxStopAutoCommit() { scFxAutoCommit.stop() }
    function scFxSetReady() {
        if (scFxReady && scFxReady.translator) scFxReady.translator.state = scFxEnabled
    }
    onScFxEnabledChanged: scFxSetReady()
    Component.onCompleted: {
        const next = root.scFxControllers.slice(); next[index] = scCtrl
        root.scFxControllers = next
        scFxSetReady()
    }
    Component.onDestruction: {
        if (scFxHandshakePhase && scFxMix && scFxMix.translator) scFxMix.translator.value = scFxSavedWet
        if (scFxReady && scFxReady.translator) scFxReady.translator.state = false
    }
    function scFxTurn(delta) {
        if (!scFxEnabled || !djFxView || !delta) return
        const dir = delta > 0 ? 1 : -1
        const step = Math.max(1, root.scFxKnobStep || 3)
        if (!scFxBrowsing) {
            let cur = scFxIndex >= 0 ? scFxIndex : (scFxSelected >= 0 ? scFxSelected : djFxView.selectionIndex)
            scFxIndex = cur
            scFxPublishIndex()
            scFxBrowsing = true
            if (djFxView) djFxView.selecting()
            if (root.scFxSelectTimeoutMs > 0) scFxAutoCommit.restart()
            else scFxAutoCommit.stop()
            scFxTurnDir = dir
            if (step === 1) {
                scFxTurnAccum = 0
                const next = Math.max(0, Math.min(scFxNames.length - 1, cur + dir))
                if (next !== cur) {
                    scFxIndex = next
                    scFxPublishIndex()
                }
            } else {
                scFxTurnAccum = 1
            }
            return
        }
        if (root.scFxSelectTimeoutMs > 0) scFxAutoCommit.restart()
        else scFxAutoCommit.stop()
        if (scFxTurnDir !== dir) {
            scFxTurnDir = dir
            scFxTurnAccum = 0
        }
        scFxTurnAccum += 1
        if (scFxTurnAccum < step) return
        scFxTurnAccum = 0
        let at = scFxIndex >= 0 ? scFxIndex : (scFxSelected >= 0 ? scFxSelected : djFxView.selectionIndex)
        const next = Math.max(0, Math.min(scFxNames.length - 1, at + dir))
        if (next === at) return
        scFxIndex = next
        scFxPublishIndex()
    }
    function scFxAccept(index) {
        if (!djFxView || index < 0 || index >= scFxNames.length) return
        scFxAutoCommit.stop()
        scFxTurnAccum = 0
        scFxTurnDir = 0
        if (!scFxEnabled) { djFxView.selectEffect(index); return }
        const mode = index >= scFxStock.length ? index - scFxStock.length + 1 : 0
        if (!mode && scFxSelected < 0) {
            scFxIndex = index
            scFxSelected = -1
            scFxBrowsing = false
            scFxPublishIndex()
            djFxView.selectEffect(index)
            djFxView.abortSelecting()
            return
        }
        if (scFxBusy) { scFxQueued = index; return }
        const request = ++scFxRequest
        scFxIndex = index
        scFxBusy = true
        scFxPublishIndex()
        // The hook acknowledgement is a barrier: mapping ALWAYS precedes Type.
        root.scCall("fxUnit=" + scFxUnit + "&fxMode=" + mode, function(reply) {
            if (request !== scFxRequest || !djFxView) {
                if (scFxQueued >= 0) scFxFinish()
                return
            }
            scFxSelected = mode ? index : -1
            scFxBrowsing = false
            scFxPublishIndex()
            if (!mode || reply.fxBind) djFxView.selectEffect(mode ? scFxStock.indexOf("Flanger") : index)
            if (mode && reply.fxBind) {
                scFxMix = Planck.getProperty(scFxPath + "Mix")
                if (!scFxMix || !scFxMix.translator) { scFxBusy = false; return }
                scFxSavedWet = scFxMix.translator.value
                scFxChallengeB = reply.fxChallengeB
                scFxMix.translator.value = reply.fxChallengeA
                scFxHandshakePhase = 1
                scFxHandshake.start()
            } else scFxFinish()
            djFxView.abortSelecting()
        })
    }
    property var scFxMix: null
    property real scFxSavedWet: 0
    property real scFxChallengeB: 0
    property int scFxHandshakePhase: 0
    Connections {
        target: scCtrl.scFxMix ? scCtrl.scFxMix.translator : null
        function onValueChanged() {
            const value = target.value
            if (scCtrl.scFxHandshakePhase && (value === 0 || value > 0.0001)) scCtrl.scFxSavedWet = value
        }
    }
    Timer {
        id: scFxHandshake
        interval: 40; repeat: true
        onTriggered: {
            if (!scCtrl.scFxMix || !scCtrl.scFxMix.translator) { stop(); scCtrl.scFxFinish(); return }
            if (scCtrl.scFxHandshakePhase === 1) {
                scCtrl.scFxMix.translator.value = scCtrl.scFxChallengeB
                scCtrl.scFxHandshakePhase = 2
            } else {
                scCtrl.scFxMix.translator.value = scCtrl.scFxSavedWet
                stop(); scCtrl.scFxFinish()
            }
        }
    }
    function scFxFinish() {
        scFxHandshakePhase = 0
        scFxBusy = false
        if (scFxQueued >= 0) { const next = scFxQueued; scFxQueued = -1; scFxAccept(next) }
    }
    ActionTranslatorStateChangeNotifier {
        prop: scCtrl.scFxProps && Planck.getProperty("/GUI/Scripted/" + scCtrl.scFxBus + "Plus")
        enabled: scCtrl.scFxEnabled
        onChanged: scCtrl.scFxTurn(1)
    }
    ActionTranslatorStateChangeNotifier {
        prop: scCtrl.scFxProps && Planck.getProperty("/GUI/Scripted/" + scCtrl.scFxBus + "Minus")
        enabled: scCtrl.scFxEnabled
        onChanged: scCtrl.scFxTurn(-1)
    }
    ActionTranslatorStateChangeNotifier {
        prop: scCtrl.scFxProps && Planck.getProperty("/GUI/Scripted/" + scCtrl.scFxBus + "Accept")
        enabled: scCtrl.scFxEnabled
        onChanged: {
            if (!scCtrl.djFxView) return
            scFxAutoCommit.stop()
            scCtrl.scFxTurnAccum = 0
            scCtrl.scFxTurnDir = 0
            if (!scCtrl.djFxView.selectionPopoutVisible) {
                if (scCtrl.scFxIndex < 0) scCtrl.scFxIndex = scCtrl.scFxSelected >= 0 ? scCtrl.scFxSelected : scCtrl.djFxView.selectionIndex
                scCtrl.scFxBrowsing = true
                scCtrl.scFxPublishIndex()
                scCtrl.djFxView.selecting()
            } else if (scCtrl.scFxIndex >= 0) scCtrl.scFxAccept(scCtrl.scFxIndex)
        }
    }

        }
    }
'''

FX_SELECTOR = r'''
    readonly property int scFxUnit: Config.audio.fx.sendEffectSlots > 0 ? (indicator === "2" ? 2 : 1) : 3
    readonly property var scFxController: root.scFxControllers[scFxUnit - 1] || null
    readonly property bool scMixFxOpen: Config.audio.fx.hasNHFx && typeof root !== "undefined" && !!root && !!root.scMixstreamFxOpen
    property int scMixFxTargetSlot: 0
    readonly property var scMixFxList: (typeof root !== "undefined" && root && root.scMixstreamFxAll && root.scMixstreamFxAll.length > 0)
        ? root.scMixstreamFxAll
        : ["Echo", "Echo Out", "Swell Verb", "Delay", "Flanger", "Phaser", "Hold Echo",
           "Ping Pong", "Recycler", "Roll", "Stutter Out", "Riser", "Pitch Down",
           "Scale Down", "Reverb", "LFO Verb", "Reverb Drop", "Reverse Verb",
           "Reverb Rise", "Flanger (-)", "Flex Gate", "BeatBreak", "LFO Filter",
           "Backspin", "Brake", "Crush"]
    readonly property var scFxNames: scMixFxOpen ? scMixFxList : (scFxController ? scFxController.scFxNames : (djFxView ? Array.from(djFxView.effectsNames) : []))
    readonly property int scFxIndex: scFxController ? scFxController.scFxIndex : -1
    readonly property int scFxSelected: scFxController ? scFxController.scFxSelected : -1
    function scFxRegister() { if (scFxController && djFxView) scFxController.djFxView = djFxView }
    onScFxControllerChanged: scFxRegister()
    onDjFxViewChanged: scFxRegister()
    Component.onCompleted: scFxRegister()
    function scToEngineFx(name) { return name === "Flanger (-)" ? "Flanger (\u2013)" : name }
    function scFromEngineFx(name) { return name === "Flanger (\u2013)" ? "Flanger (-)" : name }
    function scMixFxCurrentIndex() {
        const slotFx = (typeof root !== "undefined" && root && root.scMixstreamFx && root.scMixstreamFx[scMixFxTargetSlot]) ? String(root.scMixstreamFx[scMixFxTargetSlot]) : ""
        const curName = slotFx || scFromEngineFx(djFxView && djFxView.selectParameter ? String(djFxView.selectParameter.valueText || "") : "")
        const lo = curName.toLowerCase()
        for (let i = 0; i < scFxNames.length; i++) {
            if (String(scFxNames[i]).toLowerCase() === lo) return i
        }
        return 0
    }
    function scMixFxOpenPopup() {
        if (typeof root === "undefined" || !root) return
        let activeSlot = -1
        const pActive = Planck.getProperty("/GUI/Scripted/EngineXMixstreamFxActiveSlot")
        if (pActive && pActive.translator && pActive.translator.value > 0) {
            const decoded = Math.round(pActive.translator.value * 8.0) - 1
            if (decoded >= 0 && decoded < 4) activeSlot = decoded
        }
        let slot = activeSlot
        const slots = Array.isArray(root.scMixstreamFx) && root.scMixstreamFx.length === 4 ? root.scMixstreamFx : ["Echo", "Flanger", "Delay", "Phaser"]
        const cur = scFromEngineFx(djFxView && djFxView.selectParameter ? String(djFxView.selectParameter.valueText || "") : "").toLowerCase()
        if (cur && (slot < 0 || String(slots[slot]).toLowerCase() !== cur)) {
            for (let i = 0; i < slots.length; i++) {
                if (String(slots[i]).toLowerCase() === cur) { slot = i; break }
            }
        }
        scMixFxTargetSlot = slot >= 0 && slot < 4 ? slot : 0
        root.scMixstreamFxOpen = true
    }
    Component {
        id: scMixFxSlotBarComp
        Item {
            height: 68
            RowLayout {
                anchors {
                    horizontalCenter: parent.horizontalCenter
                    bottom: parent.bottom
                    bottomMargin: 12
                }
                width: Math.min(parent.width - 32, 860)
                height: 48
                spacing: 12
                Repeater {
                    model: 4
                    Button {
                        objectName: "EngineX_MixstreamFxSlotBtn_" + (index + 1)
                        Layout.fillWidth: true
                        Layout.fillHeight: true
                        readonly property bool selected: djFx.scMixFxTargetSlot === index
                        readonly property string fxLabel: (typeof root !== "undefined" && root && root.scMixstreamFx && root.scMixstreamFx[index]) ? root.scMixstreamFx[index] : ""
                        background: Rectangle {
                            radius: 12
                            color: parent.selected ? Style.active01Color : (parent.down ? Style.surface03Color : Style.surface02Color)
                            border.width: 2
                            border.color: parent.selected ? Style.active01Color : Style.surface03Color
                        }
                        contentItem: Text {
                            horizontalAlignment: Text.AlignHCenter
                            verticalAlignment: Text.AlignVCenter
                            elide: Text.ElideRight
                            font: Style.fontH2
                            color: parent.selected ? Style.surface01Color : Style.font02Color
                            text: (typeof root !== "undefined" && root.scT ? root.scT("Slot %1") : "Slot %1").arg(index + 1) + ": " + parent.fxLabel
                        }
                        onClicked: djFx.scMixFxTargetSlot = index
                    }
                }
            }
        }
    }
    function scFxAccept(index) {
        if (scMixFxOpen) {
            const fxName = (index >= 0 && index < scFxNames.length) ? scFxNames[index] : ""
            if (fxName) {
                const engineFx = scToEngineFx(fxName)
                for (let ch = 1; ch <= 2; ch++) {
                    const p = Planck.getProperty("/Engine/Mixer/Channel" + ch + "/DJFx/Type")
                    if (p && p.translator) p.translator.string = engineFx
                }
                const pSlot = Planck.getProperty("/GUI/Scripted/EngineXMixstreamFxActiveSlot")
                if (pSlot && pSlot.translator) pSlot.translator.value = (scMixFxTargetSlot + 1) / 8.0
                if (typeof root !== "undefined" && root && root.scCall) {
                    root.scCall("mixstreamFx" + (scMixFxTargetSlot + 1) + "=" + encodeURIComponent(fxName))
                }
            }
            if (typeof root !== "undefined" && root) root.scMixstreamFxOpen = false
            return
        }
        if (scFxController && scFxController.scFxEnabled) scFxController.scFxAccept(index)
        else if (djFxView) djFxView.selectEffect(index)
    }
    function scFxAbort() {
        if (scMixFxOpen) {
            if (typeof root !== "undefined" && root) root.scMixstreamFxOpen = false
            return
        }
        if (scFxController) {
            scFxController.scFxStopAutoCommit()
            scFxController.scFxBrowsing = false
            scFxController.scFxTurnAccum = 0
            scFxController.scFxTurnDir = 0
            scFxController.scFxIndex = scFxController.scFxSelected
            scFxController.scFxPublishIndex()
        }
        if (djFxView) djFxView.abortSelecting()
    }
'''

# #276: on the SC LIVE 2 / SC LIVE 4 the hardware FX selector picks where the effect goes, and the screen did not
# say which. The stock assignment files (JP20 / JP21 `FxAssignmentConfig` + `DJFxAssign`, CC 40) set exactly one of
# /Engine/Mixer/<Channel1..4|Main>/DJFx/Assigned; this badge in front of the effect name only reads them.
FX_ASSIGN_BADGE = r'''    Item {
        id: scFxAssign
        objectName: `DJFx${djFx.indicator}_Assign`
        readonly property var scTargets: ({
            "JP20": ["Channel1", "Channel2", "Main"],
            "JP21": ["Channel1", "Channel2", "Channel3", "Channel4", "Main"]
        })[Config.device.name] || []
        readonly property var scProps: scTargets.map(t => Planck.getProperty(`/Engine/Mixer/${t}/DJFx/Assigned`))
        readonly property var scAssigned: {
            const out = []
            for (let i = 0; i < scProps.length; i++) {
                const p = scProps[i]
                if (p && p.translator && p.translator.state) out.push(scTargets[i])
            }
            return out
        }
        readonly property string scLabel: scAssigned.length === 0 ? "–" : scAssigned.map(t => t === "Main"
            ? (typeof root !== "undefined" && root.scT ? root.scT("Main") : "Main")
            : t.slice(7)).join(" ")
        visible: scTargets.length > 0
        Layout.minimumWidth: visible ? 72 : 0
        Layout.maximumWidth: visible ? 72 : 0
        Layout.fillHeight: true
        Layout.leftMargin: visible ? 12 : 0
        Layout.topMargin: 10
        Layout.bottomMargin: 10
        Rectangle {
            anchors.fill: parent
            color: "transparent"
            radius: 4
            border.width: 2
            border.color: scFxAssign.scAssigned.length > 0 ? Style.font02Color : Style.disabled01Color
        }
        Column {
            anchors.centerIn: parent
            width: parent.width - 8
            Text {
                width: parent.width
                horizontalAlignment: Text.AlignHCenter
                text: "FX"
                color: Style.disabled01Color
                font: Style.mainFont(12, Font.Normal, Font.AllUppercase)
            }
            Text {
                objectName: `DJFx${djFx.indicator}_Assign_Target`
                width: parent.width
                horizontalAlignment: Text.AlignHCenter
                fontSizeMode: Text.HorizontalFit
                minimumPixelSize: 10
                text: scFxAssign.scLabel
                color: scFxAssign.scAssigned.length > 0 ? Style.font02Color : Style.disabled01Color
                font: Style.mainFont(22, Font.Bold, Font.AllUppercase)
            }
        }
    }

'''

FX_KNOB = r'''
            readonly property int scFxUnit: fxConfig.hasSendStyleEffects ? Number(modelData) : 3 + Math.max(0, Number(String(modelData).replace("Channel", "")) - 1)
            readonly property string scFxBus: "/GUI/Scripted/EngineXFx" + scFxUnit
            readonly property var scFxReady: Planck.getProperty(scFxBus + "Ready")
            property bool scFxPushOwned: false
            function scFxCanUse() {
                const ready = scFxReady && scFxReady.translator
                return ready && ready.state && Planck.getProperty(scFxBus + "Plus").translator &&
                    Planck.getProperty(scFxBus + "Minus").translator && Planck.getProperty(scFxBus + "Accept").translator
            }
            function scFxAction(suffix) { Planck.getProperty(scFxBus + suffix).translator.state = true }
            function scFxMove(direction, amount) {
                if (!(amount > 0)) return // MIDI zero means no movement.
                // Stock EffectIndex.translator.incValue/decValue steps one entry per
                // call for any positive amount (verified in JC11 sandbox).
                scFxAction(direction > 0 ? "Plus" : "Minus")
            }
'''

FX_JOG_TARGET = r'''
                target: QtObject {
                    property QtObject px: QtObject {
                        readonly property bool editable: true
                        function incValue(amount) { scFxMove(1, amount) }
                        function decValue(amount) { scFxMove(-1, amount) }
                    }
                    function get(channel, value) {
                        return scFxCanUse() ? px : fxConfig.channel[modelData].pEffectIndex.translator
                    }
                }
'''

HERE = Path(__file__).resolve().parent
SETTINGS_COPY_MAIN = (HERE / "settings_copy.qml").read_text(encoding="utf-8")
# The deck skin of the official 5.4.0 base (main checks the qrc has it).
ROOT = "Skins/Embedded/"
# Engine's own placeholder of a list row without a cover, in the qrc (AlbumArt.qml, scRowArt).
ART_PLACEHOLDER_53 = "AlbumArtPlaceholder.png"
# The Instant Double side of the stock deck picker (RemoteDeckPicker.qml), see edits().
ID_PICKER = r'''
    // EngineX: Instant Double on the player boards, 2 Decks and 4 Decks (GlobalAssignmentConfig.scInstantDoubleAction).
    property Item scSelection: null
    readonly property var scIdProps: [1, 2, 3, 4].map(n => Planck.createProperty("EngineXInstantDouble" + n, false, 3))
        .concat([Planck.createProperty("EngineXInstantDoubleHow", 0.0, 0)])
    readonly property QObjProperty pScIdHow: scIdProps ? Planck.getProperty("/GUI/Scripted/EngineXInstantDoubleHow") : null
    // The unit's own decks in the 4-deck layout ("13", "24"; "" in any other): its other slots hold the
    // silent copies, as the hook's MASTER rule tells them apart. Never the file: a copy of a track on this
    // unit's own stick is that very file (stream-sync resolveNetPathFile).
    readonly property string scRole: typeof root !== "undefined" && root && root.scFourDeckRole ? String(root.scFourDeckRole) : ""
    property int scIdResultDeck: 0
    // Debug telemetry only (debug_telemetry=1 or /tmp/enginex-debug): the shadow debug log, and Engine's
    // journal in short key=value lines (Engine breaks a longer one across lines), one more per deck.
    // The 4-deck layout learns the switch from its shadow poll. 2 Decks runs none, so there the picker asks
    // GET /shadow itself (with no 4-deck role it answers at once and does no shadow work): until it has an
    // answer, and again at each press. The journal lines only: nothing posts the shadow log there.
    property bool scIdDebug: false
    property bool scIdDebugKnown: false
    function scIdAskDebug() {
        const x = new XMLHttpRequest()
        x.onreadystatechange = function () {
            if (x.readyState !== 4 || x.status !== 200) return
            try {
                selectionDialog.scIdDebug = !!JSON.parse(x.responseText).debug
                selectionDialog.scIdDebugKnown = true
            } catch (e) {}
        }
        x.open("GET", "http://127.0.0.1:8080/v1/enginex/shadow")
        x.send()
    }
    Timer {
        interval: 3000
        repeat: true
        triggeredOnStart: true
        running: selectionDialog.scRole === "" && !selectionDialog.scIdDebugKnown
        onTriggered: selectionDialog.scIdAskDebug()
    }
    function scIdLog(step, o, decks) {
        if (typeof root === "undefined" || !root || !(scRole === "" ? scIdDebug : root.scShadowDebug)) return
        const v = x => typeof x === "string" && (x === "" || /\s/.test(x)) ? JSON.stringify(x.slice(0, 40)) : x
        console.warn(("EngineX instant-double " + step + " " + Object.keys(o).map(k => k + "=" + v(o[k])).join(" ")).slice(0, 110))
        for (const d of decks || [])
            console.warn(("EngineX instant-double " + step + "-deck " + (d.local ? "here " : "link ") + d.player + d.layer + (d.copy ? " copy" : " real")
                + (d.counted ? " counted" : " not-counted" + (d.why ? "(" + d.why + ")" : "")) + (d.shown === undefined ? "" : d.shown ? " shown" : " hidden") + (d.playing ? " playing " : " paused ")
                + (d.unfilled ? "unfilled " : "")
                + JSON.stringify(d.title.slice(0, 28))).slice(0, 110))
        if (root.scShadowDbg && scRole !== "") root.scShadowDbg(Object.assign({act: "instant-double", step: step, decks: decks || []}, o))
    }
    // Every loaded deck of the picker's players (this unit's four in the 4-deck layout): does Engine count
    // it for target deck n (its own rule: the LocalData/RemoteData isValid without the copy rule, and
    // another unit's deck only while that unit has not blocked it), is it a copy, does the list show it.
    function scIdDecks(n) {
        const out = []
        if (!scSelection) return out
        for (const player of scSelection.getPlayers()) {
            if (typeof player.getDeck !== "function") continue
            const count = player.deckCount !== undefined ? player.deckCount : 4
            // Stock's picker gives every Link unit four decks (its TODO). A unit whose deck 1 or 2 answered but
            // whose 3 and 4 never do has none there (a 2-deck unit): in 2 Decks those are left out, so a press
            // never waits for them (round 5). 4 Decks keeps round 3's rule for them.
            const answered = [0, 1].some(i => { const x = player.getDeck(i), y = x && x.itemData; return !!y && y.targetDeck === undefined && !y.scUnfilled })
            for (let i = 0; i < count; ++i) {
                const deck = player.getDeck(i), d = deck && deck.itemData
                if (!d || !(d.songTitle || d.isAnalyzed || d.scUnfilled)) continue
                if (i >= 2 && d.targetDeck === undefined && d.scUnfilled && answered && scRole === "") continue
                const local = d.targetDeck !== undefined
                const dev = local ? d.isOnOwnDrive || d.trackDevice === d.sourceDevice || d.isStreamingValid
                    : d.trackDevice === d.localSourceDevice || String(d.trackName).startsWith("streaming://")
                // The terms that fail, for the log: not analyzed, the target deck itself, blocked, another device.
                const why = [!d.isAnalyzed && "an", local && d.deckIndex === n && "self", !local && !!d.scBlocked && "blk", !dev && "dev"].filter(x => x)
                out.push({player: String(d.playerNumber), layer: "ABCD"[d.deckIndex - 1] || "?", local: local,
                          title: String(d.songTitle), playing: !!d.isPlaying, copy: !!d.scCopy, counted: !why.length, why: why.join(","),
                          shown: !!d.isValid, unfilled: !local && !!d.scUnfilled, refill: local ? null : () => d.scRefill(),
                          device: local ? "" : String(d.trackDevice || "")})
            }
        }
        return out
    }
    // Engine's own Instant Double: it doubles at once when it counts one deck and lists them otherwise.
    // It counts this unit's copies (the other unit's are blocked for it). When every deck it would count
    // is a copy, the list opens here without them, empty, as stock shows with no deck to double: no
    // deck is ever doubled from a copy, so none from its own copy on the other unit either.
    // again: true after a refill, "source" once Engine made the other unit's drive this unit's browse source.
    function scInstantDouble(n, again) {
        const how = ["?", "sync-hold", "load", "browse"][Math.round((pScIdHow && pScIdHow.translator ? pScIdHow.translator.value : 0) * 4)] || "?"
        if (scIdSwitch && !scIdSwitch.pressed && again !== "source") { // Engine is still switching for a press
            if (Date.now() - scIdSwitch.at < 180000) {
                scIdLog("press", {deck: n, how: how, to: "busy"})
                return
            }
            scIdSwitch = null // left by a press that never finished: it never blocks Instant Double for good
        }
        const decks = scIdDecks(n), counted = decks.filter(x => x.counted), real = counted.filter(x => !x.copy)
        // A Link deck whose state never arrived (registered while that unit was still starting) counts
        // for neither this list nor Engine, which reads the same state: ask for it again, decide once more.
        const unfilled = real.length ? [] : decks.filter(x => x.unfilled)
        if (unfilled.length && !again) {
            scIdLog("press", {deck: n, how: how, candidates: counted.length, real: 0, to: "refill"},
                    unfilled.map(x => ({player: x.player, layer: x.layer, local: false, title: x.title, playing: x.playing, copy: x.copy,
                                       why: x.why, unfilled: true})))
            for (const x of unfilled) x.refill()
            scIdAgain.deck = n
            scIdAgain.restart()
            return
        }
        if (!again && scIdAgain.deck === n) scIdAgain.stop()
        // The other unit's real decks Engine leaves out only because their drive is not this unit's browse
        // source (RemoteData.isValid and Engine's own count alike): Engine's own source selection takes that
        // drive first, Engine presses once it is the source, and the DJ's source comes back after the double.
        const away = again === "source" ? [] : decks.filter(x => !x.local && !x.copy && x.why === "dev" && x.device)
        if (away.length && scIdSwitchTo(n, how, away, counted.length, real.length)) return
        const copyOnly = !!scSelection && counted.length > 0 && real.length === 0
        scIdLog("press", {deck: n, how: how, candidates: counted.length, real: real.length, to: copyOnly ? "list-without-copies" : "engine"},
                counted.map(x => ({player: x.player, layer: x.layer, local: x.local, title: x.title, playing: x.playing, copy: x.copy, counted: true})))
        if (copyOnly) {
            const t = k => Planck.getProperty("/Client/Librarian/DevicesController/RemoteDeckPicker" + k).translator
            t("TargetDeck").unnormalized = n
            t("Context").unnormalized = RemoteDeckPickerContext.InstantDouble
            t("SelectionIndex").unnormalized = 0
            pShow.translator.state = true
        } else {
            const p = Planck.getProperty("/Engine/Deck" + n + "/InstantDouble/Sync").translator
            p.state = true
            p.state = false
        }
        scIdResultDeck = n
        scIdResult.restart()
        if (again === "source" && scIdSwitch) {
            scIdSwitch.pressed = Date.now()
            scIdSourceBack.restart()
        }
    }
    property var scIdSwitch: null
    readonly property QObjProperty pScIdSourceNow: Planck.getProperty("/Client/Librarian/DevicesController/CurrentDeviceNetworkPath")
    function scIdSourceList() {
        const lc = Planck.librarianController, bsc = lc && lc.browserSourceControllerPtr ? lc.browserSourceControllerPtr() : null
        return {bsc: bsc, model: bsc ? bsc.connectedSourceModel() : null}
    }
    // A row of Engine's source list: the one whose path (role 257) is path, or with path "" the selected one (265).
    function scIdSourceRow(s, path) {
        for (let i = 0; s.model && i < s.model.rowCount(); ++i) {
            const ix = s.model.index(i, 0)
            if (path ? String(s.model.data(ix, 257)) === path : String(s.model.data(ix, 265)) === "true") return i
        }
        return -1
    }
    // The drive most of those decks are on. False when Engine lists no such drive or it is the source already:
    // then stock's decision stands.
    function scIdSwitchTo(n, how, away, candidates, real) {
        const per = {}
        for (const x of away) per[x.device] = (per[x.device] || 0) + 1
        const device = Object.keys(per).sort((a, b) => per[b] - per[a])[0]
        const s = scIdSourceList(), row = scIdSourceRow(s, device), was = scIdSourceRow(s, "")
        if (row < 0 || row === was) return false
        // A switch whose way back is still pending keeps the DJ's source as the way back.
        const back = scIdSwitch ? scIdSwitch.back : was >= 0 ? String(s.model.data(s.model.index(was, 0), 257)) : ""
        scIdSwitch = {deck: n, device: device, back: back, at: Date.now(), pressed: 0, was: false, path: ""}
        scIdLog("press", {deck: n, how: how, candidates: candidates, real: real, to: "select-source", from: was >= 0 ? "source" : "none"},
                away.map(x => ({player: x.player, layer: x.layer, local: false, title: x.title, playing: x.playing, copy: false, why: x.why})))
        s.bsc.select(s.model.index(row, 0))
        scIdSourceWait.restart()
        return true
    }
    // Every 50 ms while Engine switches: once the drive is the browse source (or after 20 s), decide again.
    function scIdSourceTick() {
        const w = scIdSwitch
        if (!w || w.pressed) return false
        const now = pScIdSourceNow && pScIdSourceNow.translator ? String(pScIdSourceNow.translator.string) : ""
        const ms = Date.now() - w.at
        if (now !== w.device && ms < 20000) return true
        scIdLog("source", {deck: w.deck, ok: now === w.device, secs: Math.round(ms / 100) / 10})
        const g = k => { const x = Planck.getProperty("/Engine/Deck" + w.deck + k); return x && x.translator ? x.translator : {} }
        w.was = !!g("/Track/SongLoaded").state // an unloaded deck keeps its last path
        w.path = String(g("/Track/TrackNetworkPath").string || "")
        scInstantDouble(w.deck, "source")
        return false
    }
    // Once the deck holds its new track (8 s at most) and Engine's list is closed (2 min at most): the DJ's
    // source again, unless they chose another one meanwhile. With no source before, the drive stays the source.
    function scIdSourceBackTick() {
        const w = scIdSwitch
        if (!w || !w.pressed) return false // none, or a new switch is on its way (its press starts this again)
        const g = k => { const x = Planck.getProperty("/Engine/Deck" + w.deck + k); return x && x.translator ? x.translator : {} }
        const ms = Date.now() - w.pressed
        const loaded = !!g("/Track/SongLoaded").state && (!w.was || String(g("/Track/TrackNetworkPath").string || "") !== w.path)
        if ((shown && ms < 120000) || (!loaded && ms < 8000)) return true
        scIdSwitch = null
        const now = pScIdSourceNow && pScIdSourceNow.translator ? String(pScIdSourceNow.translator.string) : ""
        const s = scIdSourceList(), row = w.back ? scIdSourceRow(s, w.back) : -1
        const to = !w.back ? "kept" : now !== w.device ? "left" : row < 0 ? "gone" : "back"
        if (to === "back") s.bsc.select(s.model.index(row, 0))
        scIdLog("source-back", {deck: w.deck, to: to, loaded: loaded, secs: Math.round((Date.now() - w.at) / 100) / 10})
        return false
    }
    Timer {
        id: scIdSourceWait
        interval: 50
        repeat: true
        onTriggered: if (!selectionDialog.scIdSourceTick()) stop()
    }
    Timer {
        id: scIdSourceBack
        interval: 250
        repeat: true
        onTriggered: if (!selectionDialog.scIdSourceBackTick()) stop()
    }
    Timer {
        id: scIdAgain
        property int deck: 0
        interval: 600
        onTriggered: selectionDialog.scInstantDouble(deck, true)
    }
    Timer {
        id: scIdResult
        interval: 1000
        onTriggered: {
            const n = selectionDialog.scIdResultDeck
            const g = k => { const x = Planck.getProperty("/Engine/Deck" + n + k); return x && x.translator ? x.translator : {} }
            const sr = g("/Track/SampleRate").value || 0
            selectionDialog.scIdLog("result", {deck: n, playing: !!g("/PlayState").state, sync: String(g("/SyncMode").string || ""),
                pos: sr > 0 ? Math.round((g("/Track/TrackPosition").unnormalized || 0) / sr * 100) / 100 : -1,
                list: !!selectionDialog.shown, file: String(g("/Track/FileName").string || "")})
        }
    }
    // A press the controller hands over (scInstantDoubleAction). 2 Decks asks for the debug switch again
    // at each press, for the lines after this one.
    function scIdPress(n) {
        if (scRole === "") scIdAskDebug()
        scInstantDouble(n)
    }
    // RemoteDeckPickerDeck.triggerSelection: the row a tap, the encoder or scOnlyRow picks.
    function scIdPicked(d) {
        scIdLog("chosen", {deck: targetDeck, context: context,
            from: (d.targetDeck !== undefined ? "here-" : "link-") + d.playerNumber + ("ABCD"[d.deckIndex - 1] || "?")})
        scIdResultDeck = targetDeck
        scIdResult.restart()
    }
    ActionTranslatorStateChangeNotifier {
        prop: selectionDialog.scIdProps ? Planck.getProperty("/GUI/Scripted/EngineXInstantDouble1") : null
        onChanged: selectionDialog.scIdPress(1)
    }
    ActionTranslatorStateChangeNotifier {
        prop: selectionDialog.scIdProps ? Planck.getProperty("/GUI/Scripted/EngineXInstantDouble2") : null
        onChanged: selectionDialog.scIdPress(2)
    }
    ActionTranslatorStateChangeNotifier {
        prop: selectionDialog.scIdProps ? Planck.getProperty("/GUI/Scripted/EngineXInstantDouble3") : null
        onChanged: selectionDialog.scIdPress(3)
    }
    ActionTranslatorStateChangeNotifier {
        prop: selectionDialog.scIdProps ? Planck.getProperty("/GUI/Scripted/EngineXInstantDouble4") : null
        onChanged: selectionDialog.scIdPress(4)
    }
'''
# Translated, and scanned for compared literals.
TRANSLATED = ("Skins/Embedded/", "Skins/JP22SideScreen/", "Skins/UIKit/")
# One pack per language; i18n.tsv has a column for each one after English.
LANGUAGES = ("en", "zh-Hans", "zh-Hant", "es")
# Engine OS widgets the deck skin shows (deck source names, crossfader calibration, profile
# card), translated live like Skins/Embedded/. Only these files: the rest of
# Skins/EngineOS/ has not been reviewed.
TRANSLATED_FILES = (
    "Skins/EngineOS/UI/CompositeControls/CrossfaderCalibration/CrossfaderCalibrationView.qml",
    "Skins/EngineOS/UI/CompositeControls/Deck/MicroDeck.qml",
    "Skins/EngineOS/UI/CompositeControls/MediaDeck/ComputerDeckInfo.qml",
    "Skins/EngineOS/UI/CompositeControls/MediaDeck/LineInDeckInfo.qml",
    "Skins/EngineOS/UI/Controls/IdCard.qml",
)
DEV_HARNESS = """
	Timer {
		interval: 500; running: true; repeat: true
		property string last: ""
		onTriggered: {
			const x = new XMLHttpRequest()
			x.open("GET", "file:///tmp/ui-eval.js")
			x.onreadystatechange = function() {
				if (x.readyState !== 4 || !x.responseText) return
				const n = x.responseText.indexOf("\\n")
				const id = x.responseText.slice(0, n)
				if (id === last) return
				last = id
				try { console.warn("SCEVAL " + id + " = " + eval(x.responseText.slice(n + 1))) }
				catch (e) { console.warn("SCEVAL " + id + " ERR " + e + " " + e.lineNumber) }
			}
			x.send()
		}
	}
"""


def anchor_pattern(old: str) -> str:
    """old as a regex that ignores layout only: Engine's QML is qmlformat output
    (tabs -> spaces, `if(` -> `if (`, wrapped lines). Tokens and their order must
    still match, and words that were apart stay apart."""
    out, prev, gap = [], "", False
    for tok in re.findall(r"\s+|\w+|[^\w\s]", old):
        if tok.isspace():
            gap = True
            continue
        if out:
            out.append(r"\s+" if gap and (prev[-1:].isalnum() or prev[-1:] == "_") and (tok[0].isalnum() or tok[0] == "_") else r"\s*")
        out.append(re.escape(tok))
        prev, gap = tok, False
    head = r"(?m:^)[ \t]*" if old[:1] in " \t" else ""
    tail = r"[ \t]*\n" if old.endswith("\n") else ""
    return head + "".join(out) + tail


def patch(text: str, old: str, new: str, path: str) -> str:
    if text.count(old) == 1:
        return text.replace(old, new)
    found = list(re.finditer(anchor_pattern(old), text))
    if text.count(old) or len(found) != 1:
        raise SystemExit(f"{path}: expected exactly one match for {old!r}, got {max(text.count(old), len(found))}")
    m = found[0]
    return text[:m.start()] + new + text[m.end():]


# The Profile/SSO provider APIs of the Engine UI (#224).
TIDAL_OPEN_530 = """	function scTidalProvider() {
		for (let i = 0; i < scProviders.count; i++) {
			const watcher = scProviders.objectAt(i)
			if (watcher && watcher.tidalProvider) return watcher.tidalProvider
		}
		return null
	}
	function scGatewayLogin(tp) {
		if (tp && !tp.loggedIn) {
			scTidalLogoutPending = false
			tp.loginToService(
				JSON.stringify({provider: tp.name, accessToken: "enginex", refreshToken: "enginex"}),
				1, "userInterfaceLogin")
		}
	}
	function scOpen(id) {
		if (!id || !scUiLoaded || scSources.indexOf(id) < 0) return
		const _ro = typeof root !== "undefined" && root ? root : null
		const pendingSource = typeof scSourceWritePending === "function" ? scSourceWritePending(id) : (!!(typeof scUiSending !== "undefined" && scUiSending && _ro && new RegExp("(?:^|&)(?:sources=|source_" + id + "=)").test(_ro.scUiSendingQuery || "")) || (typeof scUiQueue !== "undefined" && Array.isArray(scUiQueue) && scUiQueue.some(q => q && new RegExp("(?:^|&)(?:sources=|source_" + id + "=)").test(q.query || ""))))
		if (pendingSource) {
			if (_ro && id !== "rekordbox") _ro.scPendingTap = id
			return
		}
		if (_ro) _ro.scPendingTap = ""
		if (id !== "tidal" && scLoggedIn.indexOf(id) < 0) {
			if (id !== "rekordbox" && id !== "nas" && id.indexOf("linkwebdav:") !== 0 && id.indexOf("linknas:") !== 0) {
				root.scLoginOpen = id
				if (typeof scLogin === "undefined" || scLogin !== id || (typeof scLoginStatus !== "undefined" && (scLoginStatus === "expired" || scLoginStatus === "error"))) scLoginBegin(id)
			}
			return
		}
		root.scLoginOpen = ""
		scAskedAt = Date.now()
		scScope = id // before Engine's TIDAL client can raise a prompt; scApply confirms it
		if (id !== "tidal") scTidalLoginPending = false
		if (scScopePending) return // Send source changes in order; keep the latest intent.
		scEnsureTidal()
		scCall("scope=" + id, function() {
			if (scScope !== id || scSources.indexOf(id) < 0) {
				if (scScope && scScope !== id && scSources.indexOf(scScope) >= 0) scOpen(scScope)
				return
			}
			const tp = scTidalProvider()
			console.warn("EngineX load step=carrier action=open scope=" + id + " loggedIn=" + !!(tp && tp.loggedIn))
			scTidalLoginPending = !!(id === "tidal" && scUiLoaded && !root.scTidalLoggedIn && (root.scTidalSynthetic || (tp && !tp.loggedIn)))
			if (id !== "tidal" || root.scTidalLoggedIn) scGatewayLogin(tp)
			else if (scUiLoaded && root.scTidalSynthetic && tp && tp.loggedIn) {
				scTidalLogoutPending = true
				Planck.librarianController.streamingInterfaceController.logoutOfProvider(tp)
			}
			Planck.librarianController.streamingPlaylistsController.invalidateUI()
			scSelectPending = !scTidalLoginPending && !scSelectTidal()
			scEnterTries = 8
			scEnterTimer.start()
		})
	}
"""
TIDAL_SELECT_530 = """		const tp = scTidalProvider()
		if ((scScope !== "tidal" || scTidalLoggedIn) && tp && !tp.loggedIn) return false
"""
TIDAL_PAIRING_530 = """			// logoutOfProvider finishes asynchronously. Wait before selecting the
			// same carrier again, then request its stock login even if current.
			if (scTidalLoginPending) {
				if (scScope !== "tidal") { scTidalLoginPending = false; return }
				const tp = scTidalProvider()
				if (tp && !tp.loggedIn) {
					scTidalLoginPending = false
					scSelectTidal()
					Planck.librarianController.streamingInterfaceController.showAddAccountDialog(tp)
				}
				return
			}
"""

STREAMING_INTERNAL_SAVE = """
    property bool scInternalPending: false
    property bool scInternalReady: false
    property bool scInternalSelected: false
    property bool scInternalExpired: false
    property string scOriginalSource: ""
    property real scInternalEnded: 0 // when the last attempt ended
    property bool scSourceDrive: false // Engine's last hasSourceDriveChanged
    // The last source the browser showed other than the internal drive.
    property string scLastSource: ""
    readonly property var scSelectingDevice: Planck.getProperty("/Client/Librarian/DevicesController/IsSelectingDevice").translator
    function scCurrentSource() {
        const model = Planck.librarianController.browserSourceControllerPtr().model()
        // Native BrowserSource roles: Identifier = 257, IsCurrent = 265.
        for (let row = 0; row < model.rowCount(); row++) {
            const index = model.index(row, 0)
            if (model.data(index, 265)) return model.data(index, 257)
        }
        return ""
    }
    // The internal drive is Engine's save drive only: it holds nothing to browse and
    // is hidden from the Sources list. The browser goes back to the source it showed
    // before; with none left (start-up, that drive removed) the Sources list opens,
    // as when nothing is selected, and the user picks one.
    function scRestoreSource(back) {
        if (scCurrentSource() !== "/data/enginex/stream-save") return
        const sources = Planck.librarianController.browserSourceControllerPtr()
        const model = sources.model()
        for (let row = 0; back && row < model.rowCount(); row++) {
            const index = model.index(row, 0)
            if (model.data(index, 257) === back) {
                sources.forceSelect(index)
                return
            }
        }
        if (!PlanckGUI.views.sourceScreenView.visible) PlanckGUI.views.sourceScreenView.onQuickSourceButtonClicked()
    }
    // At start-up, with nothing browsed and one local drive, browse it on every model.
    // To Engine the internal save drive is a second drive, so its own single-source
    // auto-select stopped and the Sources list opened at every start. The only drive is
    // a row whose identifier is a path (another deck's drive over Engine Link is
    // net://…), other than the internal drive and the read-only demo devices (type 6).
    // Re-check on each try within the 15 x 2 s window so a late-mounting drive is
    // picked and a second drive arriving during start-up stops selection; wait while
    // an internal save or native device selection is running, and stop once any real
    // source has been browsed. select() is what a tap does and loads the library.
    property int scStartTries: 0
    function scOnlyDrive() {
        const model = Planck.librarianController.browserSourceControllerPtr().model()
        let only = ""
        for (let row = 0; row < model.rowCount(); row++) {
            const index = model.index(row, 0)
            const id = String(model.data(index, 257) || "")
            if (!id.startsWith("/") || id === "/data/enginex/stream-save" || model.data(index, 259) === 6) continue
            if (only) return null
            only = id
        }
        return only
    }
    function scStartOnlyDrive() {
        const cur = scCurrentSource() || ""
        if (scLastSource !== "" || (cur !== "" && cur !== "/data/enginex/stream-save")) return
        scStartTries = 0
        scSelectStartDrive()
    }
    function scSelectStartDrive() {
        const cur = scCurrentSource() || ""
        if (scLastSource !== "" || (cur !== "" && cur !== "/data/enginex/stream-save") || scStartTries >= 15) return
        scStartTries++
        let multi = false
        if (!scInternalPending && !(scSelectingDevice && scSelectingDevice.state)) {
            const drive = scOnlyDrive()
            if (drive === null) multi = true
            else if (drive) {
                const sources = Planck.librarianController.browserSourceControllerPtr()
                const model = sources.model()
                for (let row = 0; row < model.rowCount(); row++) {
                    const index = model.index(row, 0)
                    if (model.data(index, 257) === drive) {
                        sources.select(index)
                        break
                    }
                }
            }
        }
        const after = scCurrentSource() || ""
        if (!multi && scStartTries < 15 && scLastSource === "" && (after === "" || after === "/data/enginex/stream-save")) scStartSelect.start()
    }
    Timer {
        id: scStartSelect
        interval: 2000
        onTriggered: scSelectStartDrive()
    }
    // Engine itself browses the internal drive (it remembered it at start-up, or the
    // drive being browsed went away): leave it unless our own selection is running.
    function scLeaveInternal() {
        if (!scInternalPending) scRestoreSource(scLastSource)
    }
    function scFinishInternal() {
        if (!scInternalPending) return
        if (!(scInternalReady && scInternalSelected) && (!scInternalExpired || scSelectingDevice.state)) return
        scSaveTimeout.stop()
        scRestoreSource(scOriginalSource || scLastSource)
        scInternalPending = false
        scInternalEnded = Date.now()
    }
    function scInternalFailed() {
        if (!scInternalPending) return
        scInternalExpired = true
        scRestoreSource(scOriginalSource || scLastSource)
        // Expiry cannot cancel a native job. Keep its restore target until
        // completion, while allowing the stock warning to report the failure.
        scInternalPending = scSelectingDevice.state
        scInternalEnded = Date.now()
        Planck.librarianController.streamingInterfaceController.checkSourceDriveAvailability()
    }
    // Every request Engine makes gets one attempt (NetEase opened several times in one
    // Engine run asks again each time the save drive was lost). A request within 3 s
    // of the last attempt's end is that attempt's own outcome, the warning raised
    // again after a failure or a drive that did not hold, and shows the stock warning
    // instead of trying again.
    function scTryInternalSave() {
        if (scInternalPending) return !scInternalExpired
        if (Date.now() - scInternalEnded < 3000) return false
        const librarian = Planck.librarianController
        const path = "/data/enginex/stream-save"
        if (!librarian.isDeviceRegistered(path) || !librarian.isStreamingStorageCandidate(path)) return false
        scInternalPending = true
        scInternalReady = false
        scInternalSelected = false
        scInternalExpired = false
        // Provider selection can emit no-source before its browser change completes.
        Qt.callLater(function() {
            const current = scCurrentSource()
            scOriginalSource = current === path ? "" : current
            scSaveTimeout.start()
            // Engine reports no change for what already holds: the drive browsed now,
            // or a save drive it has already accepted.
            scInternalSelected = current === path
            scInternalReady = scSourceDrive
            if (scInternalSelected && scInternalReady) scFinishInternal()
            else {
                if (scInternalSelected && librarian.streamingInterfaceController && librarian.streamingInterfaceController.checkSourceDriveAvailability)
                    librarian.streamingInterfaceController.checkSourceDriveAvailability()
                librarian.browserSourceControllerPtr().select(path)
            }
        })
        return true
    }
    Timer {
        id: scSaveTimeout
        interval: 10000
        onTriggered: scInternalFailed()
    }
    Connections {
        target: scSelectingDevice
        function onStateChanged() {
            if (!scSelectingDevice.state) Qt.callLater(scFinishInternal)
        }
    }
    Connections {
        target: Planck.librarianController.browserSourceControllerPtr()
        function onCurrentChanged(index) {
            const id = target.model().data(index, 257)
            if (id !== "/data/enginex/stream-save") {
                if (id) scLastSource = id
                if (scInternalPending) scOriginalSource = id
            } else if (scInternalPending) {
                scInternalSelected = true
                Qt.callLater(scFinishInternal)
            } else Qt.callLater(scLeaveInternal)
        }
    }
"""

SERVICES_MAIN = """
    property var scLightingBackend: null
    Item {
        Component.onCompleted: {
            // Resolve the native context object outside the SoundSwitch type/namespace.
            // This URL labels inline source; no extra resource file is loaded.
            try {
                const scopeUrl = "qrc:/Skins/Common/Items/" + "EngineLightingBackend.qml"
                const helper = Qt.createQmlObject('import QtQml 2.12; import SoundSwitchHost 1.0; QtObject { readonly property var backend: SoundSwitch }', root, scopeUrl)
                root.scLightingBackend = helper ? helper.backend : null
            } catch (e) {}

            if (typeof Config !== "undefined" && Config && Config.integrations && Config.integrations.soundSwitch && Config.integrations.soundSwitch.isLightingIntegrationToggleable === false) {
                const ssEn = Planck.getProperty("/GUI/SoundSwitchViewEnabled")
                if (ssEn && ssEn.translator) ssEn.translator.state = true
            }
        }
    }

	// EngineX UI mod: settings owned by stream-sync (see pkg/webui/ui_settings.go).
	property string scVersion: ""
	property string scLang: "@LANG@"
	property string scWave: "denon"
	property string scQuality: "flac"
	property string scNeteaseMode: "official"
	property string scSpotifySource: "auto"
	property string scStemsTarget: "auto"
	property bool scMasterLimiter: false // #58, applied by engine_ui_hook.c
	property bool scAutoGain: false // #64, applied by engine_ui_hook.c
	property string scPhonoA: "line" // native inverse-RIAA PHONO output Layer A (players only)
	property string scPhonoB: "line" // native inverse-RIAA PHONO output Layer B (players only)
	// #55: retain the saved preference, but fail closed until a bounded native
	// per-track adapter is verified. See AUTO_ANALYZE.md. No drive/toggle handler
	// may submit a whole-library scan or guess an ITrackDataPtr payload.
	property bool scAutoAnalyze: false
	readonly property bool scAutoAnalyzeAvailable: false
	property bool scOmniSource: false // #62, served by the streaming gateway
	property bool scRemoteLoad: false // LAN API loads a track onto an idle deck (off by default)
	property bool scProlinkShare: false // #59/#63, Pro DJ Link (announce + browse + export)
	property bool scSdHighSpeed: false // RK3288 SD High Speed (50 MHz), off by default
	property bool scSdHighSpeedPending: false
	// #49: the decks this player owns in the 4-deck layout ("13", "24", "12", "1", "2";
	// empty: no 4-deck layout). Engine refuses loading the others (LoadToDeckFilter).
	property string scFourDeckRole: ""
	// The board (device tree), not Config.device.isPlayer: the 4-deck layout turns a
	// player into a non-player inside Engine (#49).
	property bool scPlayer: false
	readonly property string scBoard: typeof Config !== "undefined" && Config && Config.device ? String(Config.device.name || "") : ""
	readonly property bool scIsPlayerBoard: scPlayer || ["JP07", "JP08", "JP13", "JP14"].indexOf(scBoard) >= 0
	readonly property bool scHasMixer: !scIsPlayerBoard
	// Hook features the running Engine has off (hook-disable.conf): their rows hide.
	// Empty when stream-sync does not know: every row stays.
	property var scFeaturesOff: []
	function scOff(name) { return scFeaturesOff.indexOf(name) >= 0 }
	// A shadow deck that stays paused while Engine's waveform follows the source's
	// position (the hook reads the feed stream-sync writes). Off, or on an Engine the
	// hook has not verified, the shadow deck plays as before.
	// Only when stream-sync says the running hook moves the line (GET /v1/enginex/ui): a
	// hook that does not know the feature lists it nowhere, and a copy left paused under it
	// would stand still.
	property bool scHookFollows: false
	readonly property bool scPausedShadowFollow: scHookFollows && !scOff("shadow-paused-follow")
	property var scShadowFeedSent: ({})
	// Bit d: Deck d is a paused copy fed a playing source. Engine moves it only at the follower's seeks, about once a
	// second, so TrackPosition and BeatNumber step two beats at a time there: its #151 count runs on the source's line,
	// stepped by this clock just past each beat line. No clock otherwise.
	property int scShadowFeedPlaying: 0
	Timer {
		interval: 250; repeat: true
		running: root.scShadowFeedPlaying !== 0 && root.scCueCountdown
		onTriggered: interval = root.scCueFeedTick()
	}
	function scCueFeedTick() {
		let wait = 250
		for (let d = 1; d <= 4; d++) {
			const t = d === 1 ? scCueTable1 : d === 2 ? scCueTable2 : d === 3 ? scCueTable3 : scCueTable4
			const f = t ? scCueFeedLine(d) : null
			if (!f) continue
			scCueStep(d)
			const bpm = t.p.bpm ? t.p.bpm.unnormalized : 0, beat = scCuePlayhead(t).beat
			if (bpm > 0 && beat >= 0) wait = Math.min(wait, (1 - (beat - Math.floor(beat))) * t.sr * 60 / bpm / f.rate)
		}
		return Math.max(20, Math.min(250, Math.ceil(wait) + 12))
	}
	// The source's line on a paused copy: samples now and samples per ms, or null (Engine's own playhead counts).
	function scCueFeedLine(d) {
		const at = scPausedShadowFollow && ((scShadowEngineMask >> d) & 1) ? scShadowAt[d] : null
		if (!at || !at.ready || !at.sourcePlaying || at.scratch || !(at.sampleRate > 0) || !(at.rate > 0) || !isFinite(at.sourceTarget)) return null
		const el = Date.now() - at.sourceAt
		if (!(el >= 0 && el <= 3000)) return null
		let ms = at.sourceTarget + el * at.rate
		if (at.loop && at.loop.out > at.loop.in && ms > at.loop.out) ms = at.loop.in + (ms - at.loop.in) % (at.loop.out - at.loop.in)
		return {pos: ms * at.sampleRate / 1000, rate: at.rate * at.sampleRate / 1000}
	}
	// The source's position as stream-sync sent it (at.feedMs at its own clock's
	// at.feedAt), not carried to now here: stream-sync dates the record by that clock, so
	// a busy GUI thread does not move the line. Sent when it changes, and every 250 ms.
	function scShadowFeed(d, e, at, rate) {
		const bit = 1 << d, fed = root.scPausedShadowFollow && !!at && at.ready && at.sourcePlaying && !at.scratch && at.sampleRate > 0 && isFinite(at.feedMs) && rate > 0
		if (((scShadowFeedPlaying & bit) !== 0) !== fed) scShadowFeedPlaying ^= bit
		if (!root.scPausedShadowFollow) return
		const sr = at && at.ready ? at.sampleRate : 0, now = Date.now()
		const on = sr > 0 && isFinite(at.feedMs) && isFinite(rate)
		const key = on ? String(e.id || e.path || "") : ""
		const loop = on && at.loop ? at.loop : null
		const sent = on ? key + " " + at.feedAt + " " + at.feedMs + " " + rate + " " + (loop ? loop.in + "-" + loop.out : "") + " " + Math.floor(now / 250) : "off"
		if (scShadowFeedSent[d] === sent || (!on && scShadowFeedSent[d] === undefined)) return
		scShadowFeedSent[d] = sent
		const req = new XMLHttpRequest()
		req.open("POST", "http://127.0.0.1:8080/v1/enginex/shadow/position-feed")
		req.setRequestHeader("Content-Type", "application/json")
		req.send(JSON.stringify(on ? {deck: Number(d), key: key, active: true, at: at.feedAt,
			positionSamples: at.feedMs * sr / 1000, rateSamplesPerSec: rate * sr,
			loopInSamples: loop ? loop.in * sr / 1000 : 0, loopOutSamples: loop ? loop.out * sr / 1000 : 0} : {deck: Number(d), active: false}))
	}
	readonly property bool scCanFourDeck: scIsPlayerBoard || ["JC11", "JC11S", "JP21", "JP24"].indexOf(scBoard) >= 0
	readonly property bool scHasAutoLoopKnob: typeof Config !== "undefined" && Config && Config.device && Config.device.hasAutoLoopKnob !== undefined ? !!Config.device.hasAutoLoopKnob : ["NH08", "NH08S", "NH10"].indexOf(scBoard) < 0
	readonly property bool scIsMixstream: typeof Config !== "undefined" && Config && Config.audio && Config.audio.fx && Config.audio.fx.hasNHFx !== undefined ? !!Config.audio.fx.hasNHFx : ["NH08", "NH08S", "NH10"].indexOf(scBoard) >= 0
	readonly property bool scHasStemsEq: scHasMixer && (typeof Config !== "undefined" && Config && Config.audio ? !!Config.audio.hasStemsLevel : false)
	readonly property bool scIsAZ04: ["JP24", "RMZ2"].indexOf(scBoard) >= 0
	readonly property bool scHasJogWheel: !scIsPlayerBoard && !(typeof Config !== "undefined" && Config && Config.device && Config.device.hasMotorizedPlatters) && ["JP08", "JP14", "RMZ2"].indexOf(scBoard) < 0
	readonly property var scTransitionFxView: typeof PlanckGUI !== "undefined" && PlanckGUI && PlanckGUI.views ? (PlanckGUI.views.transitionFx || null) : null
	readonly property bool scHasStockTransitionTile: typeof Config !== "undefined" && Config && Config.audio && Config.audio.fx && Config.device
		? (!!Config.audio.fx.hasTransitionFx && !Config.device.hasHardwareFaderFxButtons && !!scTransitionFxView)
		: false
	readonly property bool scHasHardwareFaderFxButtons: typeof Config !== "undefined" && Config && Config.device ? !!Config.device.hasHardwareFaderFxButtons : false
	Connections {
		target: root.scTransitionFxView
		ignoreUnknownSignals: true
		function onEnabledChanged() {
			if (!root.scUiLoaded || !root.scHasMixer || !root.scTransitionFxView) return
			const on = !!root.scTransitionFxView.enabled
			if (on !== root.scUpfaderEcho) {
				root.scUpfaderEcho = on
				root.scCall("upfaderEcho=" + (on ? "1" : "0"))
			}
		}
	}
	function scSetTransitionFx(vfx, on, upfaderOnly) {
		if (!vfx) return
		if (!on) {
			vfx.enabled = false
			return
		}
		const opts = vfx.triggerSourceOptions
		if (opts && opts.length > 0) {
			const idx = upfaderOnly ? 1 : 2
			const val = opts[idx] !== undefined ? opts[idx] : opts[opts.length - 1]
			if (val !== undefined) vfx.setTriggerSource(String(val))
		}
		vfx.enabled = true
	}
	readonly property string scPackBuildTag: @BUILD_TAG@
	property string scBuildTag: ""
	function scAboutBuildTag() {
		if (scBuildTag && scPackBuildTag && scBuildTag !== scPackBuildTag) return scBuildTag + " / ui " + scPackBuildTag
		return scBuildTag || scPackBuildTag
	}
	function scDeckLocked(deck) { const isLine = !!(scShadowDisplay[deck] && scShadowDisplay[deck].lineIn); return scFourDeckRole !== "" && (isLine || scFourDeckRole.indexOf(String(deck)) < 0) && (scPlayer || !!scShadowData(deck) || (((scShadowEngineMask >> deck) & 1) === 1 && !!(scShadowAt[deck] && scShadowAt[deck].path))) }
	// Swipe left loads the role's first deck, swipe right its second (0: stock).
	function scSwipeDeck(right) { return scFourDeckRole === "" ? 0 : parseInt(scFourDeckRole[right ? scFourDeckRole.length - 1 : 0]) }
	property bool scFourDeckOn: false // the saved switch; Engine applies it on restart
	property string scFourDeckRoleSetting: "auto"
	// #201 Show Linked Player: Off = Stock, On = the 4-deck layout where Decks picks
	// Paired Player (2 Decks) vs the 4-deck layout (4 Decks), and Waveforms independently
	// picks 2 or 4 lanes in the 4-deck layout.
	property bool scDecksTwo: false
	property bool scWaveformsTwo: false
	property bool scPairedRoleBlocked: false
	property bool scLinkedSyncing: false
	readonly property bool scPairedRoleOk: scPairedLanes(scFourDeckRole, 0, scShadowEmptyArray) !== null
	readonly property bool scPairedOn: scFourDeckRole !== "" && scIsPlayerBoard && scDecksTwo && scPairedRoleOk
	readonly property int scLinkedViewNoteIndex: !scIsPlayerBoard ? 0 : (scDecksTwo && scPairedRoleOk ? 1 : (scPairedRoleBlocked && !scPairedRoleOk && scFourDeckRole !== "" ? 3 : (scWaveformsTwo ? 2 : 0)))
	// #201: both units keep stock deck order (Deck 1/3 top & left, Deck 2/4 bottom & right) in every 2-lane layout.
	readonly property bool scPairedSwap: false
	property int scPairedEmpty: 0 // lane 2's deck while no other player is there: the lane says so
	// #201: active-role deck label for the layout shown ("1"/"2" in Paired Player; "1+3"/"2+4"/... in 4 Decks) and peer-role overlap mask.
	readonly property string scOwnDeckLabel: scFourDeckRole.length > 1 ? (scPairedOn ? scFourDeckRole[0] : scFourDeckRole[0] + "+" + scFourDeckRole[1]) : scFourDeckRole
	property int scRoleConflict: 0
	function scRoleConflictMask(role, conflict, decks) {
		if (!role || !scIsPlayerBoard) return 0
		let mask = 0
		if (Array.isArray(conflict)) {
			for (let i = 0; i < conflict.length; i++) {
				const d = conflict[i] | 0
				if (d >= 1 && d <= 4 && role.indexOf(String(d)) >= 0) mask |= 1 << d
			}
			return mask
		}
		if (Array.isArray(decks)) {
			for (let i = 0; i < decks.length; i++) {
				const e = decks[i]
				if (!e || e.lineIn || e.console) continue
				const d = e.src | 0
				if (d >= 1 && d <= 4 && role.indexOf(String(d)) >= 0) mask |= 1 << d
			}
		}
		return mask
	}
	function scRoleConflictText(mask, paired) {
		const out = []
		const use = paired && (mask & 6) ? (mask & 6) : mask
		for (let d = 1; d <= 4; d++) if ((use >> d) & 1) out.push(String(d))
		return out.join("+")
	}
	readonly property string scRoleConflictLabel: scRoleConflictText(scRoleConflict, scPairedOn)
	// Entering Paired Player (live from 4 Decks): the next /shadow answer goes through scShadowApplyAll even when
	// the peer did not change (an idle or All CDJ Mode reply is otherwise skipped), so lane 2 and "No paired player" show at once.
	onScPairedOnChanged: {
		if (!scPairedOn) scPairedEmpty = 0
		else {
			scShadowIdle = false; scShadowResponseVersion = ""; scShadowVer = 0
			if (typeof scShadowPoll === "function" && scFourDeckRole !== "") { scShadowPollAt = 0; scShadowPoll() }
		}
	}
	readonly property var scWaveformCountSetting: typeof PlanckGUI !== "undefined" && PlanckGUI && PlanckGUI.views && PlanckGUI.views.performanceViewController && PlanckGUI.views.performanceViewController.waveformController ? PlanckGUI.views.performanceViewController.waveformController.waveformCountSetting : null
	readonly property var scDeckCountSetting: typeof PlanckGUI !== "undefined" && PlanckGUI && PlanckGUI.views && PlanckGUI.views.performanceViewController && PlanckGUI.views.performanceViewController.deckController ? PlanckGUI.views.performanceViewController.deckController.deckCountSetting : null
	Connections {
		target: root.scWaveformCountSetting
		ignoreUnknownSignals: true
		function onSettingChanged() { root.scSyncLinkedWaveforms("waveform") }
	}
	Connections {
		target: root.scDeckCountSetting
		ignoreUnknownSignals: true
		function onSettingChanged() { root.scSyncLinkedWaveforms("deck") }
	}
	function scSettingIsTwo(set) {
		if (!set || !set.settingNames || set.settingNames.length < 2) return false
		return set.currentName ? String(set.currentName).indexOf("2 ") === 0 : set.currentIndex === 0
	}
	function scSyncLinkedWaveforms(source) {
		const m = typeof scViewControls === "function" ? scViewControls() : null
		const wc = m && m.waveformCount, dc = m && m.deckCount
		const hasWc = !!(wc && wc.settingNames && wc.settingNames.length >= 2)
		const hasDc = !!(dc && dc.settingNames && dc.settingNames.length >= 2)
		if (!hasWc && !hasDc) {
			scDecksTwo = false
			scWaveformsTwo = false
			scPairedRoleBlocked = false
			return false
		}
		if (scFourDeckRole === "") {
			scDecksTwo = hasDc && scSettingIsTwo(dc)
			scWaveformsTwo = hasWc && scSettingIsTwo(wc)
			scPairedRoleBlocked = false
			return true
		}
		if (scLinkedSyncing) return true
		scLinkedSyncing = true
		try {
			if (!scIsPlayerBoard) {
				if (hasDc) {
					const topDc = dc.settingNames.length - 1
					if (dc.currentIndex !== topDc) dc.setCurrentIndex(topDc)
				}
				if (hasWc) {
					const topWc = wc.settingNames.length - 1
					if (wc.currentIndex !== topWc) wc.setCurrentIndex(topWc)
				}
				scDecksTwo = false
				scWaveformsTwo = false
				scPairedRoleBlocked = false
				return true
			}
			let twoDc = hasDc && scSettingIsTwo(dc)
			let twoWc = hasWc && scSettingIsTwo(wc)
			let blocked = scPairedRoleBlocked
			if (source === "deck") {
				if (twoDc) {
					if (scPairedRoleOk) {
						if (hasWc && !twoWc) { wc.setCurrentIndex(0); twoWc = true }
						blocked = false
					} else {
						const topDc = dc.settingNames.length - 1
						if (dc.currentIndex !== topDc) dc.setCurrentIndex(topDc)
						twoDc = false
						blocked = true
					}
				} else {
					blocked = false
				}
			} else if (source === "waveform") {
				blocked = false
				if (!twoWc && twoDc && hasDc) {
					const topDc = dc.settingNames.length - 1
					if (dc.currentIndex !== topDc) dc.setCurrentIndex(topDc)
					twoDc = false
				}
			} else {
				if (twoDc && !scPairedRoleOk && hasDc) {
					const topDc = dc.settingNames.length - 1
					if (dc.currentIndex !== topDc) dc.setCurrentIndex(topDc)
					twoDc = false
					blocked = true
				} else if (twoDc && hasWc && !twoWc) {
					if (hasDc) {
						const topDc = dc.settingNames.length - 1
						if (dc.currentIndex !== topDc) dc.setCurrentIndex(topDc)
						twoDc = false
					}
					blocked = false
				} else {
					blocked = false
				}
			}
			scDecksTwo = twoDc
			scWaveformsTwo = twoWc
			scPairedRoleBlocked = blocked
			return true
		} finally {
			scLinkedSyncing = false
		}
	}
	property int scShadowActiveDeck: 0 // this unit's deck on its active layer, as last posted
	function scLayerPath(role) { return role === "24" || role === "2" ? "/GUI/Decks/DeckRight/Layer" : "/GUI/Decks/DeckLeft/Layer" }
	// role: this unit's 4-deck role; layer: its own side's Layer (0 A, 1 B); decks: the
	// /shadow reply. Lane 1 is this unit's active deck; lane 2 the other player's deck
	// on its active layer (active), else (a CDJ, an older EngineX) the first with a
	// track, else that side's Layer A deck; missing: no other player at all. null: the
	// role has no such pair (1+2, 3+4 keep the 4-deck view).
	function scPairedLanes(role, layer, decks) {
		const peer = {"13": [2, 4], "1": [2, 4], "24": [1, 3], "2": [1, 3]}[role]
		if (!peer) return null
		const lane1 = parseInt(role[layer === 1 ? role.length - 1 : 0])
		let lane2 = 0, seen = false
		for (const e of decks) if (peer.indexOf(e.deck) >= 0) { seen = true; if (e.active === true && !lane2) lane2 = e.deck }
		if (!lane2) for (const e of decks) if (peer.indexOf(e.deck) >= 0 && (e.key || e.path || e.loading)) { lane2 = e.deck; break }
		if (!lane2) lane2 = peer[0]
		return {lane1: lane1, lane2: lane2, side: scLayerPath(peer[0] === 2 ? "24" : "13"), layer: lane2 === peer[1] ? 1 : 0, missing: !seen}
	}
	// Puts the other player's side on its active layer; Engine's 2-deck view follows.
	function scPairedFollow(decks) {
		const own = root.scTr(scLayerPath(scFourDeckRole))
		if (scFourDeckRole.length === 1 && own && own.index !== 0) own.index = 0
		const m = scPairedLanes(scFourDeckRole, own && own.index === 1 ? 1 : 0, decks)
		if (!m) return
		const side = root.scTr(m.side)
		if (side && side.index !== m.layer) side.index = m.layer
		const empty = m.missing ? m.lane2 : 0
		if (empty !== scPairedEmpty) scPairedEmpty = empty
	}
	property string scShadowMode: "auto" // from /v1/enginex/ui: auto (each slot by its source), engine or cdj (every source down one path)
	property string scRbLibraryView: "folders" // folders, merged, device, onelibrary
	property int scShadowLineMask: 0 // Engine mode on a console: bit N = a CDJ is on Deck N's Line In, where only the display renderer draws its waveform
	property bool scShadowDisplayOnly: true // the /shadow response is authoritative; missing means the safe default. What a deck without its own displayOnly follows
	property int scShadowEngineMask: 0 // per slot: bit N = Deck N goes through Engine (load, seek, speed); clear = the display renderer draws it and Engine is left alone
	property var scShadowDisplay: ({})
	property var scShadowDisplayRequests: ({})
	property var scShadowGridCache: ({})
	property var scShadowLiveCueCache: ({})
	property int scShadowFrame: 0
	readonly property int scShadowExpiryMs: 3000
	// When stream-sync last confirmed the shadow state (an unchanged version counts):
	// a plain object, so no binding re-evaluates on every long-poll reply.
	readonly property var scShadowLive: ({seen: 0})
	// The display renderer draws deck d: a display slot, or an Engine slot it covers while the track is on its way (scShadowCovers).
	function scShadowVisible(d) { return d >= 1 && d <= 4 && (((scShadowEngineMask >> d) & 1) === 0 || !!scShadowDisplay[d]) && (scDeckLocked(d) || (!!root.scConsoleLine && ((root.scLineMask >> d) & 1) === 1 && !!scShadowDisplay[d] && !!scShadowDisplay[d].lineIn)) }
	function scShadowDeckFor(item) {
		// Stock skins put the deck on different wrappers (deckIndex / deckData / deckView).
		for (let p = item; p; p = p.parent) {
			for (const data of [p, p.deckData, p.deckView && p.deckView.deckData, p.view && p.view.deckData]) {
				const d = data && Number(data.deckIndex)
				if (d >= 1 && d <= 4) return d
			}
		}
		return 0
	}
	function scShadowData(d) { return scShadowDisplay[d] || null }
	// How fast a shadow deck's position runs on this player's clock: the rate stream-sync
	// measured (the other player's audio clock, its pitch beyond 0.01 %), else by the pitch.
	function scShadowRate(s) { return s.rate > 0 ? s.rate : Math.max(0, 1 + s.pitch / 100) }
	function scShadowPosition(s, now) {
		if (!s) return 0
		// Unchanged replies keep a sample alive: carry it on until 3 s after the last one.
		const alive = Math.max(s.at, scShadowLive.seen) + scShadowExpiryMs
		const elapsed = s.stale ? 0 : Math.max(0, Math.min(now, alive) - s.at)
		const pos = Math.max(0, s.positionMs + (s.playing && !s.scratch ? elapsed * scShadowRate(s) : 0))
		return s.meta && s.meta.durationMs > 0 ? Math.min(s.meta.durationMs, pos) : pos
	}
	// Binary searches keep the source grid and #151 independent of Engine's empty slots.
	function scShadowBeatIndex(beats, ms) {
		let lo = 0, hi = beats.length
		while (lo < hi) { const mid = (lo + hi) >> 1; if (beats[mid].ms < ms) lo = mid + 1; else hi = mid }
		return lo
	}
	function scShadowBeatAt(beats, ms) {
		if (beats.length < 2) return NaN
		const i = Math.max(0, Math.min(beats.length - 2, scShadowBeatIndex(beats, ms) - 1))
		const a = beats[i], b = beats[i + 1]
		if (!(b.ms > a.ms)) return NaN
		return a.number + (ms - a.ms) / (b.ms - a.ms) * (b.number - a.number)
	}
	function scShadowGrid(d, meta, start, end) {
		const beats = meta && meta.beats || []
		const a = scShadowBeatIndex(beats, start), b = Math.min(a + 512, scShadowBeatIndex(beats, end))
		const c = scShadowGridCache[d]
		if (c && c.beats === beats && c.a === a && c.b === b) return c.rows
		const rows = beats.slice(a, b)
		scShadowGridCache[d] = {beats: beats, a: a, b: b, rows: rows}
		return rows
	}
	function scShadowNextCue(d) {
		const s = scShadowData(d), m = s && s.meta
		if (!m) return null
		const pos = scShadowPosition(s, Date.now())
		let best = null
		const cues = scShadowCuesFor(d, s) // indexed: for...of allocates an iterator per 200 ms tick
		for (let i = 0; i < cues.length; i++) { const c = cues[i]; if (c.i > 0 && c.ms > pos + 50 && (!best || c.ms < best.ms)) best = c }
		if (!best) return null
		const beats = m.beats || []
		const totalBeats = scCueBeatsLeft(scShadowBeatAt(beats, pos), scShadowBeatAt(beats, best.ms))
		if (!(totalBeats >= 0 && totalBeats <= 2048)) return null
		const bars = Math.floor(totalBeats / 4)
		return {text: String(bars) + "." + ((Math.floor(totalBeats) % 4) + 1),
			label: String(best.n || "").slice(0, 32), color: best.c || "#26a6ff", urgent: bars < 4}
	}
	function scShadowCuesFor(d, s) {
		const m = s && s.meta
		if (!m) return scShadowEmptyArray
		if (!Array.isArray(s.liveCues) || !(m.sampleRate > 0)) return m.cues || scShadowEmptyArray
		const c = scShadowLiveCueCache[d], raw = s.liveCues
		let same = !!c && c.key === s.key && c.rate === m.sampleRate && c.cuePos === s.cuePos && c.raw.length === raw.length
		if (same) for (let i = 0; i < raw.length; i++) {
			const a = c.raw[i], b = raw[i]
			if (a.i !== b.i || a.p !== b.p || a.n !== b.n || a.c !== b.c) { same = false; break }
		}
		if (same) return c.rows
		const rows = []
		for (let i = 0; i < raw.length; i++) {
			const q = raw[i], ms = q.p / m.sampleRate * 1000
			if (q.i >= 1 && q.i <= 8 && isFinite(ms) && ms >= 0 && ms <= m.durationMs)
				rows.push({i: q.i, ms: ms, n: q.n || "", c: q.c || "#26a6ff"})
		}
		if (isFinite(s.cuePos) && s.cuePos >= 0 && s.cuePos / m.sampleRate * 1000 <= m.durationMs)
			rows.push({i: 0, ms: s.cuePos / m.sampleRate * 1000, n: "CUE", c: "#ffffff"})
		else if (s.cuePos === undefined) for (const q of m.cues || scShadowEmptyArray) if (q.i === 0) rows.push(q)
		for (const q of m.cues || scShadowEmptyArray) if (q.i === 9) rows.push(q)
		scShadowLiveCueCache[d] = {key: s.key, rate: m.sampleRate, cuePos: s.cuePos, raw: raw, rows: rows}
		return rows
	}
	function scShadowAsset(url) {
		// Assets are display resources served by the gateway, never Engine track paths.
		if (!url) return ""
		return url[0] === "/" ? "http://127.0.0.1:8080" + url : /^https?:/.test(url) ? url : ""
	}
	property var scShadowDisplayText: ({}) // per deck: the newest display reply applied
	function scShadowDisplayFetch(d, key) {
		const s = scShadowData(d)
		if (!scShadowVisible(d) || !s || !key || s.key !== key || s.metadataOnly) return
		const old = scShadowDisplayRequests[d]
		if (old && old.key === key && ((old.busy && Date.now() - old.started < 10000) || Date.now() < old.next)) return
		if (s.meta && !s.meta.detailPending) return // completed overview-only is a valid fallback
		const req = {key: key, busy: true, started: Date.now(), next: 0, tries: old && old.key === key ? old.tries + 1 : 1}
		scShadowDisplayRequests[d] = req
		const x = new XMLHttpRequest()
		x.open("GET", "http://127.0.0.1:8080/v1/enginex/shadow/display?deck=" + d + "&key=" + encodeURIComponent(key))
		x.onreadystatechange = function() {
			if (x.readyState !== 4 || root.scShadowDisplayRequests[d] !== req) return
			req.busy = false
			req.next = Date.now() + Math.min(8000, 500 * Math.pow(2, Math.min(req.tries - 1, 4)))
			const current = root.scShadowData(d)
			if (!root.scShadowVisible(d) || !current || current.key !== key) return
			try {
				if (x.status !== 200) return // including 404: retry this key on the metadata timer
				// A safety retry that brings the same pending reply: keep the meta object
				// (a new one re-creates every tile, grid and cue delegate for nothing).
				const text = x.responseText, last = root.scShadowDisplayText[d]
				if (current.meta && last && last.key === key && last.text === text) {
					if (current.meta.detailPending) req.next = Date.now() + Math.min(30000, 2000 * Math.pow(2, Math.min(req.tries - 1, 4)))
					return
				}
				const m = JSON.parse(text)
				if (m.key !== key) return
				root.scShadowDisplayText[d] = {key: key, text: text}
				// Pending detail: each reply is a 10+ kB JSON with every beat (hundreds of
				// objects). stream-sync says when the detail is ready (displayDetail),
				// which re-reads it at once; until then only a slow safety retry.
				if (m.detailPending) req.next = Date.now() + Math.min(30000, 2000 * Math.pow(2, Math.min(req.tries - 1, 4)))
				const next = Object.assign({}, root.scShadowDisplay)
				next[d] = Object.assign({}, current, {meta: m})
				root.scShadowDisplay = next
				root.scGcLoadSeq++ // the parse garbage of a 10+ kB display reply
			} catch (err) { console.warn("EngineX shadow display: " + err) }
		}
		x.send()
	}
	// The shadow decks' cue countdown clock: only while one of them plays. Every
	// tick re-evaluates each deck view's countdown (~36 V4 allocations). The count
	// changes on beats, so a tick lands just past the coming one: on a fixed 200 ms
	// tick a 120 BPM count moved 400 or 600 ms apart, never on the beat.
	function scShadowAnyPlaying(m) {
		for (let d = 1; d <= 4; d++) if (m[d] && m[d].playing && !m[d].stale) return true
		return false
	}
	Timer {
		interval: 200; repeat: true
		running: (root.scFourDeckRole !== "" || root.scLineLive) && root.scShadowEngineMask !== 30 && root.scShadowAnyPlaying(root.scShadowDisplay)
		onTriggered: root.scShadowFrame = (root.scShadowFrame + 1) & 0xffff
	}
	Timer {
		interval: 500; repeat: true; running: (root.scFourDeckRole !== "" || root.scLineLive) && root.scShadowEngineMask !== 30
		onTriggered: {
			for (let d = 1; d <= 4; d++) {
				const s = root.scShadowData(d)
				if (s && s.key) root.scShadowDisplayFetch(d, s.key)
			}
		}
	}
	// V4 collects stop-the-world on the GUI thread: 100-180 ms on SC5000 for the
	// stock heap plus ours, i.e. a visible hitch of every moving waveform. Start
	// each playback on a clean heap instead: collect once when every deck on this
	// screen (own and shadow) has stopped, and once after a track or its display
	// data finished loading while nothing plays. Never while a deck plays.
	property int scGcLoadSeq: 0
	property int scGcRuns: 0
	property real scGcLastMs: 0
	property var scGcProps: null
	property bool scGcIdle: false
	property var scGcState: ({armed: true, quietSince: 0, lastRun: -Infinity, loadSig: 0, loadSeq: 0, loadAt: 0, followAt: 0}) // start-up garbage counts as a stop
	function scGcCheck() {
		const now = Date.now(), g = scGcState
		let p = scGcProps
		if (!p) p = [{}, {}, {}, {}]
		let playing = false, sig = 0
		for (let d = 1; d <= 4; d++) {
			// Playing also means a held CUE preview: PlayState stays false while it
			// sounds and scrolls (scShadowTick's sample, own decks), or the Play command.
			const x = p[d - 1], s = scShadowDisplay[d], own = scShadowPrev[d]
			// Re-resolve handles a late-registering deck left null (#374); never cache null.
			if (!x.play) x.play = scTr("/Engine/Deck" + d + "/PlayState")
			if (!x.cmd) x.cmd = scTr("/Engine/Deck" + d + "/Play")
			if (!x.length) x.length = scTr("/Engine/Deck" + d + "/Track/TrackLength")
			if (d === 1) {
				if (!x.play || !x.cmd || !x.length) {
					if (typeof scGcIdle !== "undefined") scGcIdle = false
					return false // wait for deck 1 to build
				}
				scGcProps = p
			}
			if ((x.play && x.play.state) || (x.cmd && x.cmd.state) || (own && own.playing) || (s && s.playing && !s.stale)) playing = true
			sig = sig * 31 + (x.length ? x.length.unnormalized || 0 : 0)
		}
		if (sig !== g.loadSig || scGcLoadSeq !== g.loadSeq) { g.loadSig = sig; g.loadSeq = scGcLoadSeq; g.loadAt = now }
		if (playing) {
			g.armed = true; g.quietSince = 0; g.loadAt = 0; g.followAt = 0
			if (typeof scGcIdle !== "undefined") scGcIdle = false
			return false
		}
		if (!g.quietSince) g.quietSince = now
		// 1.5 s settle: a cue-play tap or a quick pause/play must not collect.
		const stopped = g.armed && now - g.quietSince >= 1500
		const loaded = g.loadAt > 0 && now - g.loadAt >= 1500
		// Engine keeps loading (waveform, analysis, library) for seconds after the
		// length is known: collect once more 6 s on if the deck still rests.
		const follow = g.followAt > 0 && now >= g.followAt
		// 3 s apart: a load and its display data arriving a moment later both count.
		if (!(stopped || loaded || follow) || now - g.lastRun < 3000) {
			if (typeof scGcIdle !== "undefined") scGcIdle = !g.armed && !g.loadAt && !g.followAt
			return false
		}
		g.followAt = loaded ? now + 6000 : 0
		g.armed = false; g.loadAt = 0; g.lastRun = now
		if (typeof scGcIdle !== "undefined") scGcIdle = !g.followAt
		gc()
		scGcRuns++; scGcLastMs = Date.now() - now
		return true
	}
	Timer { interval: root.scGcIdle ? 2000 : 500; repeat: true; running: true; onTriggered: root.scGcCheck() }
	// True when e shows exactly what s shows: the peer's 500 ms heartbeats and
	// steady playback then only move the extrapolation anchor (read imperatively
	// by the displays) instead of re-running every shadow binding per reply.
	function scShadowSameSample(s, key, e) {
		if (s.key !== key || s.name !== (e.name || "") || s.title !== (e.title || "") || s.artist !== (e.artist || "") || s.keyName !== (e.keyName || "") ||
			s.playing !== !!e.playing || s.scratch !== !!e.scratch || s.stale !== !!e.stale || s.metadataOnly !== !!e.metadataOnly || s.lineIn !== !!e.lineIn || s.pitch !== (Number(e.pitch) || 0) ||
			s.cuePos !== (typeof e.cuePos === "number" ? e.cuePos : undefined) || s.master !== !!e.master ||
			s.lead !== (e.lead !== undefined && e.lead !== null ? !!e.lead : !!e.master) || s.sync !== !!e.sync || s.keylock !== !!e.keylock ||
			s.bpm !== (Number(e.bpm) || 0) || s.currentBpm !== (Number(e.currentBpm) || 0) || s.range !== (Number(e.range) || 0) ||
			s.loading !== !!e.loading || s.displayDetail !== !!e.displayDetail || s.progress !== (Number(e.progress) || 0) || s.error !== (e.error || "") ||
			s.engine !== !!e.engine || s.copying !== !!e.copying || s.durationMs !== (Number(e.durationMs) || 0) || s.fallback !== (e.fallback || "") ||
			s.player !== (Number(e.player) || 0) || s.model !== (e.model || "") || s.console !== (Number(e.console) || 0)) return false
		if (Array.isArray(e.cues)) {
			const a = s.liveCues, b = e.cues
			if (!Array.isArray(a) || a.length !== b.length) return false
			for (let i = 0; i < b.length; i++) if (a[i].i !== b[i].i || a[i].p !== b[i].p || a[i].n !== b[i].n || a[i].c !== b[i].c) return false
		}
		return true
	}
	function scShadowApplyDisplay(decks) {
		const now = Date.now()
		let next = null // copied on the first real change only
		for (let d = 1; d <= 4; d++) {
			let e = null
			for (let i = 0; i < decks.length; i++) if (Number(decks[i].deck) === d) { e = decks[i]; break }
			const old = scShadowData(d)
			const isLine = !!(e && e.lineIn)
			// No role: only a console's Line In lane, while its channel is on Line / AUX, is kept.
			if (!e || (scFourDeckRole === "" && !(isLine && !!root.scConsoleLine && ((root.scLineMask >> d) & 1) === 1)) || (!isLine && scFourDeckRole.indexOf(String(d)) >= 0) || !(e.key || e.loading)) {
				if (old) { if (!next) next = Object.assign({}, scShadowDisplay); delete next[d] }
				delete scShadowDisplayRequests[d]; delete scShadowGridCache[d]; delete scShadowLiveCueCache[d]
				continue
			}
			const key = String(e.key || ""), pos = Number(e.positionMs) || 0, at = Number(e.at) || now
			const same = !!old && scShadowSameSample(old, key, e)
			if (same) {
				// Same picture: a paused deck at the same spot, or a playing one within
				// 12 ms of its line (the scroll keeps running within 12 ms too).
				// Refresh the anchor in place well before the 3 s expiry.
				const drift = old.playing && !old.scratch ? old.positionMs + (at - old.at) * scShadowRate(old) - pos : old.positionMs - pos
				if (Math.abs(drift) <= (old.playing ? (old.scratch ? 4 : 12) : 0)) {
					old.positionMs = pos; old.at = at; old.rate = Number(e.rate) || 0; old.beat = Number(e.beat) || 0
					continue
				}
			}
			// From the cover of an Engine load (header only, detail: false) to the display renderer, as on a
			// live switch to All CDJ Mode: start over, or the lane keeps the stretched overview for good.
			const fromCover = !!old && old.engine && !e.engine
			if (fromCover) { delete scShadowDisplayRequests[d]; delete scShadowDisplayText[d] }
			const sample = {key: key, name: e.name || "", title: e.title || "", artist: e.artist || "", keyName: e.keyName || "",
				playing: !!e.playing, scratch: !!e.scratch, stale: !!e.stale, metadataOnly: !!e.metadataOnly, positionMs: pos, at: at,
				pitch: Number(e.pitch) || 0, rate: Number(e.rate) || 0, lineIn: isLine, player: Number(e.player) || 0, model: e.model || "", console: Number(e.console) || 0,
				cuePos: typeof e.cuePos === "number" ? e.cuePos : undefined, master: !!e.master,
				lead: e.lead !== undefined && e.lead !== null ? !!e.lead : !!e.master, sync: !!e.sync, keylock: !!e.keylock,
				beat: Number(e.beat) || 0, bpm: Number(e.bpm) || 0, currentBpm: Number(e.currentBpm) || 0, range: Number(e.range) || 0, loading: !!e.loading, displayDetail: !!e.displayDetail,
				jumps: Number(e.jumps) || 0,
				progress: Number(e.progress) || 0, error: e.error || "", engine: !!e.engine, copying: !!e.copying, durationMs: Number(e.durationMs) || 0,
				fallback: e.fallback || "",
				meta: old && old.key === key && !fromCover ? old.meta : null,
				liveCues: Array.isArray(e.cues) ? (same ? old.liveCues : e.cues) : old && old.key === key ? old.liveCues : null}
			if (!next) next = Object.assign({}, scShadowDisplay)
			next[d] = sample
			if (!old || old.key !== key) delete scShadowDisplayRequests[d]
		}
		if (next) scShadowDisplay = next
		for (let d = 1; d <= 4; d++) {
			const s = scShadowDisplay[d]
			if (!s || !s.key || (s.meta && !s.meta.detailPending)) continue
			const r = scShadowDisplayRequests[d]
			if (s.meta && s.displayDetail && r && r.key === s.key && !r.busy) r.next = 0 // ready here now
			scShadowDisplayFetch(d, s.key)
		}
	}
	// #99: five Layout Manager views. Engine has three and forgets the selected one
	// at every start, and the 4-deck layout used to force its lanes over the user's
	// view. stream-sync keeps the active view and each one's layout (views.json);
	// Engine starts on the active view. A view never saved has the performance pads
	// off, and in the 4-deck layout four decks and four waveform lanes. Changes in
	// the Layout Manager go to the active view; Save View stores it at once.
	property bool scUiLoaded: false // scApply ran: the 4-deck role is known
	property int scViewActive: 1
	property var scViews: ({})
	property bool scViewsRead: false
	property bool scViewReady: false // the active view applied after this start
	property real scViewQuiet: 0 // no autosave until an applied view has settled
	property string scViewLast: ""
	// Assignment modules run in a separate QML engine. Send the shortcut here,
	// rather than through the stock policy's three-view/focus-dependent action.
	readonly property var scViewCycleRef: Planck.createProperty("EngineXCycleView", false, 3)
	readonly property var scViewCycleProperty: scViewCycleRef && Planck.getProperty("/GUI/Scripted/EngineXCycleView")
	// The button sets this action's state from the controller's QML engine (the MIDI
	// thread, its own property object), as stock's GlobalAction sets /GUI/CloseDialogs:
	// state = true stays latched until stock's notifier, enabled only while the state
	// is true, counts it and resets it. Presses made before that wait in the module
	// (scCyclePending) and are latched one by one, so each press is one step. A trigger() from
	// there is a pulse that is over before this engine reads the state, and its
	// "triggered" fires only on the calling object: neither reached this engine on
	// the left SC5000. The keyboard's trigger() runs in this engine and is seen.
	ActionTranslatorStateChangeNotifier {
		prop: root.scViewCycleProperty || null
		onChanged: root.scViewSelect(root.scViewActive % 5 + 1)
	}
	function scViewControls() {
		const c = PlanckGUI.views.performanceViewController
		if (!c || !c.deckController || !c.waveformController) return null
		return {deckStyle: c.deckController.deckStyleSetting, deckLayout: c.layoutController ? c.layoutController.layoutSetting : null,
			deckCount: c.deckController.deckCountSetting, waveformCount: c.waveformController.waveformCountSetting,
			waveformOrientation: c.waveformController.waveformOrientationSetting}
	}
	function scViewSnapshot() {
		const m = scViewControls()
		if (!m) return null
		const c = PlanckGUI.views.performanceViewController
		const s = {}
		for (const k in m) if (m[k] && m[k].currentName) s[k] = String(m[k].currentName)
		for (const [k, path] of [["pads", "/GUI/PadsViewEnabled"], ["fx", "/GUI/FxViewEnabled"]]) {
			const p = Planck.getProperty(path)
			if (p && p.translator) s[k] = !!p.translator.state
		}
		if (c.libraryView) s.library = !!c.libraryView.visibleSettingValue
		if (PlanckGUI.views.isPortrait) s.albumArt = !!c.deckController.albumArtVisible
		for (const [k] of scViewPrefs) {
			if (k === "scBeatJumpPads" && !scIsMixstream) continue // hardware Shift + LOOP mode is not part of a view (5.3.0.5 saved it Off)
			s[k] = typeof root[k] === "boolean" ? root[k] : String(root[k])
		}
		return s
	}
	// EngineX settings a view keeps too: [snapshot key = root property, /v1/enginex/ui query].
	readonly property var scViewPrefs: [["scWave", "waveform"], ["scUIScale", "uiScale"],
		["scTracklistWaveform", "tracklistWaveform"], ["scDualColumn", "browserDualColumn"], ["scCueCountdown", "cueCountdown"], ["scBeatJumpPads", "beatJumpPads"], ["scSwapLoopOrder", "swapLoopOrder"]]
	function scViewApply(s) {
		const m = scViewControls()
		if (!m || (scFourDeckRole !== "" && !(m.deckCount && m.deckCount.settingNames && m.deckCount.settingNames.length >= 2))) return false
		const c = PlanckGUI.views.performanceViewController
		const syncLinked = scFourDeckRole !== "" && typeof root.scSyncLinkedWaveforms === "function"
		if (syncLinked) root.scLinkedSyncing = true
		try {
			for (const k in m) {
				const set = m[k], i = set && set.settingNames && typeof s[k] === "string" ? set.settingNames.indexOf(s[k]) : -1
				if (i >= 0 && set.currentName !== s[k]) set.setCurrentIndex(i)
			}
		} finally {
			if (syncLinked) root.scLinkedSyncing = false
		}
		if (syncLinked) root.scSyncLinkedWaveforms("view")
		for (const [k, path] of [["pads", "/GUI/PadsViewEnabled"], ["fx", "/GUI/FxViewEnabled"]]) {
			const p = Planck.getProperty(path)
			if (typeof s[k] === "boolean" && p && p.translator && !!p.translator.state !== s[k]) p.translator.state = s[k]
		}
		if (typeof s.library === "boolean" && c.libraryView && !!c.libraryView.visibleSettingValue !== s.library) c.libraryView.performanceLibraryEnableClicked()
		if (typeof s.albumArt === "boolean" && PlanckGUI.views.isPortrait && !!c.deckController.albumArtVisible !== s.albumArt) c.deckController.onDisplayAlbumArtClicked()
		const q = [] // a view saved before these keys keeps the current settings
		for (const [k, key] of scViewPrefs) {
			if (k === "scBeatJumpPads" && !scIsMixstream) continue // a view saved by 5.3.0.5 holds it Off: it must not turn the mode off
			const want = s[k]
			if (typeof want === "boolean" && want !== !!root[k]) q.push(key + "=" + (want ? 1 : 0))
			else if (typeof want === "string" && want !== String(root[k])) q.push(key + "=" + encodeURIComponent(want))
		}
		if (q.length) scCall(q.join("&"))
		scViewQuiet = Date.now() + 3000
		scViewLast = ""; scViewDirty = true
		return true
	}
	property bool scViewSyncing: false
	readonly property var scViewCtrl: typeof PlanckGUI !== "undefined" && PlanckGUI && PlanckGUI.views && PlanckGUI.views.performanceViewController ? (PlanckGUI.views.performanceViewController.viewStateController || null) : null
	Connections {
		target: !root.scIsPlayerBoard && root.scViewReady ? root.scViewCtrl : null
		ignoreUnknownSignals: true
		function onCurrentViewChanged() {
			if (root.scViewSyncing || !root.scViewCtrl) return
			const idx = root.scViewCtrl.currentView
			if (idx < 0 || idx > 2) return
			const n = idx + 1
			root.scViewActive = n
			if (root.scViews[String(n)]) {
				root.scViewApply(root.scViews[String(n)])
			} else {
				root.scViewSyncing = true
				try {
					root.scViewCtrl.resetToDefault(idx)
				} finally {
					root.scViewSyncing = false
				}
				root.scViewQuiet = Date.now() + 3000
				root.scViewLast = ""; root.scViewDirty = true
			}
			root.scViewStore()
		}
	}
	function scViewOf(n) {
		const saved = scViews[String(n)]
		if (saved) {
			if (scFourDeckRole !== "" && (!saved.deckCount || !saved.waveformCount)) {
				return Object.assign({deckCount: "4 Decks", waveformCount: "4 Waveforms"}, saved)
			}
			return saved
		}
		return scFourDeckRole !== "" ? {pads: false, deckCount: "4 Decks", waveformCount: "4 Waveforms"} : {pads: false}
	}
	function scViewApplySlot(n) {
		const saved = scViews[String(n)]
		const c = PlanckGUI.views.performanceViewController
		if (!scIsPlayerBoard) {
			const vsc = c && c.viewStateController
			if (!vsc) return false
			if (!saved && n >= 1 && n <= 3) {
				scViewSyncing = true
				try {
					if (vsc.currentView !== n - 1) vsc.currentView = n - 1
					vsc.resetToDefault(n - 1)
				} finally {
					scViewSyncing = false
				}
				scViewQuiet = Date.now() + 3000
				scViewLast = ""; scViewDirty = true
				return true
			}
			if (saved && n >= 1 && n <= 3 && vsc.currentView !== n - 1) {
				scViewSyncing = true
				try {
					vsc.currentView = n - 1
				} finally {
					scViewSyncing = false
				}
			}
		}
		return scViewApply(scViewOf(n))
	}
	function scViewReset() {
		const c = PlanckGUI.views.performanceViewController
		const vsc = c && c.viewStateController
		if (scIsPlayerBoard) {
			if (vsc) vsc.resetToDefault(vsc.currentView)
			return
		}
		if (scViews[String(scViewActive)]) {
			const v = Object.assign({}, scViews)
			delete v[String(scViewActive)]
			scViews = v
			scViewStore()
		}
		scViewApplySlot(scViewActive)
	}
	function scViewStore() {
		const x = new XMLHttpRequest()
		x.open("POST", "http://127.0.0.1:8080/v1/enginex/views")
		x.send(JSON.stringify({active: scViewActive, views: scViews}))
	}
	function scViewSave() {
		const s = scViewSnapshot()
		if (!s) return
		const v = Object.assign({}, scViews)
		v[String(scViewActive)] = s
		scViews = v
		scViewLast = JSON.stringify(s)
		scViewStore()
	}
	function scViewSelect(n) {
		if (n === scViewActive) return
		scViewActive = n
		scViewApplySlot(n)
		scViewStore()
	}
	Timer {
		interval: (root.scUiLoaded && root.scViewsRead && root.scViewReady && root.scViewHooked && !root.scViewDirty) ? 30000 : 2000
		repeat: true; running: true
		onTriggered: {
			if (!root.scUiLoaded) return
			if (!root.scViewsRead) {
				root.scViewsRead = true
				const x = new XMLHttpRequest()
				x.open("GET", "http://127.0.0.1:8080/v1/enginex/views")
				x.onreadystatechange = function() {
					if (x.readyState !== 4) return
					try {
						const v = JSON.parse(x.responseText)
						if (v.active >= 1 && v.active <= 5) root.scViewActive = v.active
						root.scViews = v.views || {}
					} catch (err) {
						root.scViewsRead = x.status === 200 // retry when stream-sync was not up
					}
				}
				x.send()
				return
			}
			if (!root.scViewReady) {
				if (root.scFourDeckRole !== "") {
					const lb = Planck.getProperty("/GUI/ShowLayerB")
					if (!lb || !lb.translator) return
					if (!lb.translator.state) lb.translator.state = true
				}
				root.scViewReady = root.scViewApplySlot(root.scViewActive)
				return
			}
			root.scViewCheck(Date.now())
		}
	}
	// Autosave compares a snapshot of the view (setting names, Engine and EngineX
	// switches, JSON) with the last one: ~230 V4 allocations, every 2 s. Take it
	// only after a change signal, plus every 30 s should one be missed.
	property bool scViewDirty: true
	property bool scViewHooked: false
	property real scViewCheckAt: 0
	function scViewMark() { scViewDirty = true }
	onScWaveChanged: scViewDirty = true
	onScUIScaleChanged: scViewDirty = true
	onScTracklistWaveformChanged: scViewDirty = true
	onScDualColumnChanged: scViewDirty = true
	onScCueCountdownChanged: scViewDirty = true
	onScBeatJumpPadsChanged: scViewDirty = true
	onScSwapLoopOrderChanged: scViewDirty = true
	function scViewHook() {
		const m = scViewControls()
		if (!m) return
		for (const k in m) if (m[k] && m[k].settingChanged) m[k].settingChanged.connect(root.scViewMark)
		for (const path of ["/GUI/PadsViewEnabled", "/GUI/FxViewEnabled"]) {
			const p = Planck.getProperty(path)
			if (p && p.translator && p.translator.stateChanged) p.translator.stateChanged.connect(root.scViewMark)
		}
		const c = PlanckGUI.views.performanceViewController
		if (c.libraryView && c.libraryView.visibleSettingValueChanged) c.libraryView.visibleSettingValueChanged.connect(root.scViewMark)
		if (c.deckController && c.deckController.albumArtVisibleChanged) c.deckController.albumArtVisibleChanged.connect(root.scViewMark)
		scViewHooked = true
	}
	function scViewCheck(now) {
		if (now < scViewQuiet) return
		if (!scViewHooked) scViewHook()
		if (!scViewDirty && now - scViewCheckAt < 30000) return
		scViewDirty = false; scViewCheckAt = now
		const s = scViewSnapshot()
		const j = s ? JSON.stringify(s) : ""
		if (!j) return
		if (scViewLast === "") scViewLast = j // what the applied view settled to
		else if (j !== scViewLast) scViewSave()
	}
	// #49 shadow decks: post this player's decks for the other EngineX player and
	// drive the decks it does not play from GET /v1/enginex/shadow (a CDJ or the
	// other player); the hook keeps them silent. Units measured on a JP07:
	// TrackPosition/TrackLength are track samples, Speed is the fader (0.5 = 0 %,
	// 0..1 = the SpeedRange), Play is the play state. A seek flushes Engine's
	// decoder and waveform, and every fader write re-tunes the time stretcher, so
	// a playing shadow deck only takes the source's pitch and runs on its own audio
	// clock (crystals agree to ~20 ppm).
	// Latency: the sender samples its decks every 40 ms and posts at once on an
	// edge (play, CUE, a jump, pitch, track), else every 500 ms; its Go pushes the
	// post over UDP and the receiver's Go wakes the long poll below. The receiver
	// applies a play or stop edge on the first update, never behind a lock.
	property var scShadowAt: ({})
	property var scShadowPrev: ({}) // two reusable buffers per own deck
	property real scShadowPostAt: 0
	property real scShadowPollAt: 0
	property real scShadowVer: 0
	property int scShadowGen: 0
	// Planck.getProperty is a C++ lookup; the shadow code runs it thousands of times a second.
	property var scPropCache: ({})
	function scTr(path) {
		let t = scPropCache[path]
		if (t === undefined) {
			const p = Planck.getProperty(path)
			t = p ? p.translator : null
			if (t) scPropCache[path] = t
		}
		return t
	}
	// #151: CDJ-style BARS.BEATS countdown to the next hot cue ahead of the playhead, driven by Engine's own beat. Per deck:
	//   scCueTable<d>  the deck's hot cues (position, label, colour) and its resolved Engine properties: a binding on the track and its
	//                  cues only, so it is worked out once per load or edit. null (switched off, no track, no hot cue, a shadow
	//                  deck): nothing below is connected.
	//   scCueStep(d)   runs on each notification of Engine's beat counter: two reads and a few compares, no lookup, no allocation.
	//   scCueInfo<d>   the count, worked out when a step says it can have changed (once per beat): scCueShown<d>, one object per deck
	//                  for good, or null. A new count writes its fields, so a view that is shown re-evaluates the text that changed
	//                  and nothing else; a hidden view is not bound to it at all.
	// No Timer and no binding on the playhead: the count runs in change handlers, which subscribe to nothing they read.
	property int scCueProbe: 0
	function scProbeCueClocks() {
		if (!root.scCueCountdown) return
		// Reuse the existing settings poll to retry decks absent at startup (only their table bindings read scCueProbe).
		// Once every deck is found this does nothing; no extra polling Timer.
		for (let d = 1; d <= 4; d++)
			if (!scCuePropCache[d]) { root.scCueProbe = (root.scCueProbe + 1) & 0xffff; return }
	}
	property var scCuePropCache: ({})
	function scCueProps(d) {
		if (scCuePropCache[d]) return scCuePropCache[d]
		// Not there yet (Engine has not built the deck, or the model has no such deck): the settings poll asks again.
		void root.scCueProbe
		const prefix = "/Engine/Deck" + d
		const t = p => root.scTr(prefix + p)
		const loaded = t("/Track/SongLoaded")
		if (!loaded) return null
		const p = {prefix: prefix, loaded: loaded, position: t("/Track/TrackPosition"), sampleRate: t("/Track/SampleRate"), bpm: t("/OriginalBPM"), trackBpm: t("/Track/CurrentBPM"),
			beat: t("/BeatNumber"), play: t("/PlayState"), cues: []}
		for (let i = 1; i <= 8; i++) {
			const key = "/Track/QuickCue" + i
			p.cues.push({exists: t(key + "Exists"), position: t(key + "Position"), name: t(key + "Name"), color: t(key + "Color")})
		}
		if (!p.position || !p.cues.every(c => c.exists && c.position && c.name && c.color)) return null
		scCuePropCache[d] = p
		return p
	}
	function scCueTableOf(d) {
		if (!root.scCueCountdown || scShadowVisible(d)) return null
		const p = scCueProps(d)
		if (!p || !p.loaded.state) return null
		// Optional translators absent when the deck was first looked up: asked again per table, so at every track load (this binding
		// reads SongLoaded) and cue edit, never per beat.
		if (!p.beat) p.beat = root.scTr(p.prefix + "/BeatNumber")
		if (!p.play) p.play = root.scTr(p.prefix + "/PlayState")
		// The tempo at the playhead moves only at a tempo change of the grid: read here, a tempo edit under a resting playhead counts at once.
		if (p.bpm) void p.bpm.unnormalized
		const t = {d: d, p: p, sr: p.sampleRate ? p.sampleRate.value || 44100 : 44100, pos: [], label: [], color: []}
		for (let i = 0; i < 8; i++) {
			const cue = p.cues[i]
			if (!cue.exists.state) continue
			t.pos.push(cue.position.value)
			t.label.push((cue.name.string || "").slice(0, 32)); t.color.push(String(cue.color.color || "#26a6ff"))
		}
		return t.pos.length ? t : null
	}
	readonly property var scCueTable1: root.scCueTableOf(1)
	readonly property var scCueTable2: root.scCueTableOf(2)
	readonly property var scCueTable3: root.scCueTableOf(3)
	readonly property var scCueTable4: root.scCueTableOf(4)
	// Typed: writing the object it already holds notifies nobody (a var property notifies on every write).
	property QtObject scCueInfo1: null
	property QtObject scCueInfo2: null
	property QtObject scCueInfo3: null
	property QtObject scCueInfo4: null
	QtObject { id: scCueShown1; property string text; property string label; property string color; property bool urgent }
	QtObject { id: scCueShown2; property string text; property string label; property string color; property bool urgent }
	QtObject { id: scCueShown3; property string text; property string label; property string color; property bool urgent }
	QtObject { id: scCueShown4; property string text; property string label; property string color; property bool urgent }
	// Bit d: deck d has hot cues but no beat position (no grid), where Engine's beat counter is silent.
	property int scCueNoBeat: 0
	onScCueTable1Changed: scCueStep(1)
	onScCueTable2Changed: scCueStep(2)
	onScCueTable3Changed: scCueStep(3)
	onScCueTable4Changed: scCueStep(4)
	// Engine's beat counter: BeatNumber, the playhead's place in the bar (below 0 without a beat position). It notifies while the
	// playhead moves, PlayState or not (CUE preview, scratch).
	Connections { target: root.scCueTable1 ? root.scCueTable1.p.beat : null; function onUnnormalizedChanged() { root.scCueStep(1) } }
	Connections { target: root.scCueTable2 ? root.scCueTable2.p.beat : null; function onUnnormalizedChanged() { root.scCueStep(2) } }
	Connections { target: root.scCueTable3 ? root.scCueTable3.p.beat : null; function onUnnormalizedChanged() { root.scCueStep(3) } }
	Connections { target: root.scCueTable4 ? root.scCueTable4.p.beat : null; function onUnnormalizedChanged() { root.scCueStep(4) } }
	// The playhead itself is watched only where the beat counter cannot tell: on a deck that is not playing (a seek or a jump of
	// whole bars at rest leaves BeatNumber as it was) and on one without a beat position. A playing deck with a grid is not connected.
	function scCueWatch(t, noBeat) { return t && (noBeat || !(t.p.play && t.p.play.state)) ? t.p.position : null }
	Connections { target: root.scCueWatch(root.scCueTable1, root.scCueNoBeat & 2); function onUnnormalizedChanged() { root.scCueStep(1) } }
	Connections { target: root.scCueWatch(root.scCueTable2, root.scCueNoBeat & 4); function onUnnormalizedChanged() { root.scCueStep(2) } }
	Connections { target: root.scCueWatch(root.scCueTable3, root.scCueNoBeat & 8); function onUnnormalizedChanged() { root.scCueStep(3) } }
	Connections { target: root.scCueWatch(root.scCueTable4, root.scCueNoBeat & 16); function onUnnormalizedChanged() { root.scCueStep(4) } }
	// The playhead the count reads: Engine's, or on a paused copy the source's line with BeatNumber (the place in the bar)
	// carried there along the grid from Engine's last whole pair. Engine sends TrackPosition and BeatNumber as two
	// notifications: a pair is whole once both moved (a seek of whole bars keeps BeatNumber; the old pair stays on the grid).
	function scCuePlayhead(t) {
		const p = t.p, pos = p.position.unnormalized || 0, beat = p.beat ? p.beat.unnormalized : -1, f = scCueFeedLine(t.d)
		if (!t.pair || (pos !== t.pair.pos && beat !== t.pair.beat)) t.pair = {pos: pos, beat: beat}
		if (!f) return {pos: pos, beat: beat}
		const bpm = p.bpm ? p.bpm.unnormalized : 0, a = t.pair
		return {pos: f.pos, beat: a.beat >= 0 && bpm > 0 ? ((a.beat + (f.pos - a.pos) * bpm / (t.sr * 60)) % 4 + 4) % 4 : a.beat}
	}
	// Every notification lands here. The count can only have changed if the playhead is on another beat (or came to stand on the
	// line), passed a hot cue (hi / lo), jumped (more than two beats since the last notification: a jump of whole bars keeps
	// BeatNumber), or the grid moved under it (its beat no longer advances with its position: Beat Grid Edit). Anything else
	// returns here; CUE preview, scratch, reverse, loops and seeks all come through this.
	function scCueStep(d) {
		const t = d === 1 ? scCueTable1 : d === 2 ? scCueTable2 : d === 3 ? scCueTable3 : scCueTable4
		if (t) {
			const ph = scCuePlayhead(t), n = ph.beat, pos = ph.pos, f = Math.floor(n)
			let same = (n >= 0 ? 2 * f + (n > f ? 1 : 0) : -1) === t.k && pos < t.hi && pos > t.lo && Math.abs(pos - t.at) <= t.jump
			if (same && n >= 0) { const e = (pos - t.countAt) * t.perSample - (n - t.countBeat); same = Math.abs(e - 4 * Math.round(e / 4)) < t.margin }
			t.at = pos
			if (same) return
		}
		const info = scCueCount(t, d === 1 ? scCueShown1 : d === 2 ? scCueShown2 : d === 3 ? scCueShown3 : scCueShown4), bit = 1 << d
		if (((scCueNoBeat & bit) !== 0) !== (!!t && t.k === -1)) scCueNoBeat ^= bit
		if (d === 1) scCueInfo1 = info; else if (d === 2) scCueInfo2 = info; else if (d === 3) scCueInfo3 = info; else scCueInfo4 = info
	}
	function scCueTickFor(d) {
		// A resting shadow deck's countdown does not move: no clock dependency. A local deck has no tick: its views read scCueInfo<d>.
		return scShadowVisible(d) && scShadowDisplay[d] && scShadowDisplay[d].playing && !scShadowDisplay[d].stale ? scShadowFrame : 0
	}
	// The shadow countdown's beats left: the cue counts as sitting on its nearest line; one ahead whose line is behind counts 0.
	function scCueBeatsLeft(posBeat, cueBeat) { return Math.max(0, Math.round(cueBeat) - posBeat) }
	// Same object while text/label/color/urgent are unchanged, so bindings do not re-layout every tick.
	property var scCueInfoCache: ({})
	// The views (every layout variant) of a shadow frame evaluate on the same edge and share one count per deck and frame.
	property var scCueInfoMemo: ({})
	function scNextCueInfo(d, tick) {
		// A local deck: the count its last step left. Nothing is worked out per view.
		if (!scShadowVisible(d)) return d === 1 ? scCueInfo1 : d === 2 ? scCueInfo2 : d === 3 ? scCueInfo3 : scCueInfo4
		const memo = scCueInfoMemo[d], now = Date.now(), edge = typeof tick === "number" && tick > 0
		if (edge && memo && memo.tick === tick && now - memo.at < 50) return memo.info
		const info = scNextCueCompute(d)
		if (edge) {
			if (memo) { memo.tick = tick; memo.info = info; memo.at = now } else scCueInfoMemo[d] = {tick: tick, info: info, at: now}
		}
		return info
	}
	function scNextCueCompute(d) {
		if (!scShadowVisible(d)) return scCueCount(d === 1 ? scCueTable1 : d === 2 ? scCueTable2 : d === 3 ? scCueTable3 : scCueTable4)
		const info = scShadowNextCue(d)
		if (!info) { delete scCueInfoCache[d]; return null }
		const c = scCueInfoCache[d]
		if (c && c.text === info.text && c.label === info.label && c.color === info.color && c.urgent === info.urgent) return c
		scCueInfoCache[d] = info
		return info
	}
	// "bars.beat" for a whole number of beats, built once each.
	property var scCueTexts: []
	// #151: the beats left to the next hot cue, counted on Engine's beat grid: the lines between the playhead's beat (Engine's
	// BeatNumber, its place in the bar) and the cue's nearest line, so the count steps exactly where Engine's beat does and a cue
	// set off the grid counts on its line. Engine's QML has no beat index for a cue (Track/FirstDownbeatSamplePosition reads
	// undefined on 5.3.0), so the cue's line is its distance from the playhead in beats of the tempo at the playhead.
	// shortcut: a later tempo segment's cue is counted with the playhead segment's tempo, exact once the playhead is in that segment.
	// Left in t for the next steps: the beat counted on (k: twice the beat in the bar, + 1 past its line: a deck resting on a line
	// counts one beat more than one just past it; -1 no beat position), the playhead (at), where another hot cue becomes the next
	// one (lo, hi), two beats of samples (jump) and how far the grid may move under the playhead before a line changes (margin).
	// The answer goes into shown (the deck's scCueShown<d>; without one, a new object).
	function scCueCount(t, shown) {
		if (!t) return null
		const p = t.p, sr = t.sr
		const ph = scCuePlayhead(t), pos = ph.pos
		const bpm = (p.bpm ? p.bpm.unnormalized : 0) || (p.trackBpm ? p.trackBpm.unnormalized : 0) || 0
		const beat = ph.beat, line = Math.floor(beat)
		let best = -1, bestPos = Infinity, last = -Infinity
		for (let i = 0; i < t.pos.length; i++) {
			const cp = t.pos[i]
			if (!(cp > pos + sr * 0.05)) { if (cp > last) last = cp }
			else if (cp < bestPos) { best = i; bestPos = cp }
		}
		t.k = beat >= 0 ? 2 * line + (beat > line ? 1 : 0) : -1; t.at = t.countAt = pos; t.countBeat = beat
		t.hi = bestPos - sr * 0.05; t.lo = last - sr * 0.05
		t.perSample = bpm / (sr * 60); t.jump = bpm > 0 ? 2 / t.perSample : Infinity; t.margin = Infinity
		if (best < 0 || !(bpm > 0)) return null
		let totalBeats = (bestPos - pos) * t.perSample
		if (beat >= 0) {
			const f = beat - line, lines = Math.round(f + totalBeats)
			t.margin = 0.5 - Math.abs(f + totalBeats - lines)
			totalBeats = Math.max(0, lines - f)
		}
		const n = Math.floor(totalBeats)
		// No beat position (no grid): the count is a distance, and the next step is where it crosses a whole beat.
		if (!(beat >= 0)) { t.hi = Math.min(t.hi, pos + (totalBeats - n) / t.perSample); t.lo = Math.max(t.lo, pos - (n + 1 - totalBeats) / t.perSample) }
		if (!(totalBeats <= 2048)) return null
		const text = scCueTexts[n] || (scCueTexts[n] = Math.floor(n / 4) + "." + (n % 4 + 1))
		const o = shown || {}
		o.text = text; o.label = t.label[best]; o.color = t.color[best]; o.urgent = n < 16
		return o
	}
	property var scShadowCueCache: ({})
	// #209: lightweight local deck beat clock when 4-deck shadow mode is off.
	// Timer runs only while stream-sync reports deckClock=true; edge signals on
	// PlayState/SongLoading wake immediately so background imports never hit a 3 s blind spot.
	property bool scDeckClock: false
	// Track identity binding updates on a load/eject. Keep string translator reads
	// out of the high-frequency beat sampler.
	property var scLightTracks: {
		const paths = [""]
		if (scDeckClock && scFourDeckRole === "") {
			for (let d = 1; d <= 4; d++) {
				const prop = root.scTr("/Engine/Deck" + d + "/Track/TrackNetworkPath")
				paths[d] = prop ? prop.string : ""
			}
		}
		return paths
	}
	property bool scDeckClockWatched: false
	property var scShadowLoadingWatched: ({})
	property bool scDeckClockWasActive: false
	property bool scDeckClockDirty: false
	onScDeckClockChanged: if (scDeckClock && scFourDeckRole === "") scDeckClockTick()
	property var scDeckClockRequest: null
	property var scDeckClockProps: ({})
	property var scDeckClockProbeAt: ({})
	property var scDeckClockPrevPos: ({})
	property var scDeckClockPrevCue: ({})
	property var scDeckClockPrevLoaded: ({})
	property var scDeckClockPrevLen: ({})
	property var scDeckClockOut: []
	property real scDeckClockPostAt: 0
	property string scDeckClockSig: ""
	Timer {
		id: scDeckClockTimer
		interval: 100; repeat: true
		running: root.scDeckClock && root.scFourDeckRole === ""
		onTriggered: root.scDeckClockTick()
	}
	Timer {
		id: scDeckClockConfirmTimer
		interval: 500; repeat: false
		onTriggered: { if (!root.scDeckClock || root.scFourDeckRole !== "") return; root.scDeckClockSig = ""; root.scDeckClockTick() }
	}
	function scDeckClockDeckProps(d, now) {
		let g = scDeckClockProps[d]
		if (g) return g
		if (now - (scDeckClockProbeAt[d] || 0) < 3000) return null
		scDeckClockProbeAt[d] = now
		const play = root.scTr("/Engine/Deck" + d + "/PlayState")
		if (!play) return null
		const prefix = "/Engine/Deck" + d
		g = {
			play: play,
			loaded: root.scTr(prefix + "/Track/SongLoaded") || scShadowEmptyObject,
			loading: root.scTr(prefix + "/Track/SongLoading") || scShadowEmptyObject,
			length: root.scTr(prefix + "/Track/TrackLength") || scShadowEmptyObject,
			cueLED: root.scTr(prefix + "/Track/CueLEDState") || scShadowEmptyObject,
			master: root.scTr(prefix + "/DeckIsMaster") || scShadowEmptyObject,
			original: root.scTr(prefix + "/OriginalBPM") || scShadowEmptyObject,
			current: root.scTr(prefix + "/CurrentBPM") || scShadowEmptyObject,
			beat: root.scTr(prefix + "/BeatNumber") || scShadowEmptyObject,
			position: root.scTr(prefix + "/Track/TrackPosition") || scShadowEmptyObject,
			rate: root.scTr(prefix + "/Track/SampleRate") || scShadowEmptyObject,
			touch: root.scTr(prefix + "/ExternalScratchWheelTouch") || scShadowEmptyObject,
			platter: root.scTr(prefix + "/PlatterUserAction") || scShadowEmptyObject
		}
		for (const t of [g.play, g.cueLED, g.touch, g.platter, g.loading])
			if (t && t.stateChanged) t.stateChanged.connect(root.scDeckClockWake)
		scDeckClockProps[d] = g
		return g
	}
	function scDeckClockWake() {
		if (!scDeckClock || scFourDeckRole !== "") return
		if (scDeckClockTimer.interval !== 100) scDeckClockTimer.interval = 100
		scDeckClockTick()
	}
	function scDeckClockWatch() {
		if (scFourDeckRole !== "") {
			if (typeof scShadowProperties === "function") {
				for (let d = 1; d <= 4; d++) {
					if (scShadowLoadingWatched[d]) continue
					const p = scShadowProperties(d)
					if (p && p.loading && p.loading.stateChanged) {
						p.loading.stateChanged.connect(root.scShadowWake)
						scShadowLoadingWatched[d] = true
					}
				}
			}
			return
		}
		if (scDeckClockWatched) return
		const now = Date.now()
		let found = false
		for (let d = 1; d <= 4; d++) {
			if (scDeckClockDeckProps(d, now)) found = true
		}
		if (found) {
			scDeckClockWatched = true
			if (scDeckClock) scDeckClockTick()
		}
	}
	function scDeckClockTick() {
		if (!scDeckClock || scFourDeckRole !== "") return
		const now = Date.now()
		let x = scDeckClockRequest
		if (!x) {
			x = new XMLHttpRequest()
			x.onreadystatechange = function() {
				if (x.readyState === 4 && root.scDeckClockDirty) {
					root.scDeckClockDirty = false
					if (root.scDeckClock && root.scFourDeckRole === "") root.scDeckClockTick()
				}
			}
			scDeckClockRequest = x
		}
		if (x.readyState > 0 && x.readyState < 4) {
			if (now - scDeckClockPostAt < 2000) { scDeckClockDirty = true; return }
			x.abort()
		}
		const out = scDeckClockOut
		let count = 0, anyPlaying = false, anyLoading = false
		let sig = ""
		for (let d = 1; d <= 4; d++) {
			const g = scDeckClockDeckProps(d, now)
			if (!g) continue
			const ps = !!g.play.state
			const loaded = !!g.loaded.state
			const loading = !!g.loading.state
			const trackLen = loaded ? (g.length.unnormalized || 0) : 0
			const sameTrack = loaded && scDeckClockPrevLoaded[d] === true && scDeckClockPrevLen[d] === trackLen
			const sr = g.rate.value || 0
			const posMs = loaded && sr > 0 ? (g.position.unnormalized || 0) / sr * 1000 : 0
			const prevPos = scDeckClockPrevPos[d]
			const prevCue = !!scDeckClockPrevCue[d]
			const cue = !ps && sameTrack && !!g.cueLED.state && prevPos !== undefined && (posMs > prevPos + 0.5 || prevCue)
			const scratch = loaded && (!!g.touch.state || !!g.platter.state || (!ps && !cue && sameTrack && prevPos !== undefined && Math.abs(posMs - prevPos) > 5 && Math.abs(posMs - prevPos) < 2000))
			scDeckClockPrevLoaded[d] = loaded
			scDeckClockPrevLen[d] = trackLen
			scDeckClockPrevPos[d] = posMs
			scDeckClockPrevCue[d] = cue
			const playing = ps || cue
			if (playing || scratch) anyPlaying = true
			if (loading) anyLoading = true
			const master = !!g.master.state
			const bpm = g.original.unnormalized || 0
			const currentBpm = g.current.unnormalized || 0
			const beat = g.beat.unnormalized || 0
			const o = out[count] || (out[count] = {})
			o.net = loaded && root.scLightTracks ? (root.scLightTracks[d] || "") : ""
			o.deck = d; o.playing = playing; o.cue = cue; o.scratch = scratch; o.loading = loading; o.master = master; o.lead = master
			o.bpm = bpm; o.currentBpm = currentBpm; o.beat = beat; o.positionMs = posMs; o.at = now
			count++
			sig += d + ":" + (playing ? 1 : 0) + ":" + (scratch ? 1 : 0) + ":" + (loading ? 1 : 0) + ":" + (master ? 1 : 0) + ":" + Math.round(currentBpm * 100) + ":" + Math.round(beat * 1000) + ";"
		}
		out.length = count
		const rate = (anyPlaying || anyLoading) ? 100 : 500
		if (scDeckClockTimer.interval !== rate) scDeckClockTimer.interval = rate
		if (typeof scDeckClockConfirmTimer !== "undefined") {
			if (anyPlaying) {
				scDeckClockWasActive = true
				scDeckClockConfirmTimer.stop()
			} else if (scDeckClockWasActive) {
				scDeckClockWasActive = false
			}
		}
		if (!anyPlaying && !anyLoading && sig === scDeckClockSig && now - scDeckClockPostAt < 1000) return
		scDeckClockSig = sig
		scDeckClockPostAt = now
		x.open("POST", "http://127.0.0.1:8080/v1/enginex/clock")
		x.send(JSON.stringify(out))
	}
	// 25 Hz around every edge and a CUE preview, 12.5 Hz in steady playback (the
	// sender posts the filtered line twice a second anyway), 5 Hz while all own
	// decks rest. Each tick reads ~20 Engine properties, and every read allocates
	// on V4's heap: at 25 Hz this was a third of the idle allocation (GC trigger).
	// Play and CUE presses wake it at once.
	Timer {
		id: scShadowTickTimer
		interval: 40; repeat: true
		running: root.scFourDeckRole !== "" || (root.scConsoleLine && root.scConsoleAsked) || (root.scShareLive && root.scShareAsked)
		onTriggered: root.scShadowTick()
	}
	property real scShadowBusyAt: 0
	property bool scShadowRoleDirty: true
	onScFourDeckRoleChanged: { scShadowRoleDirty = true; if (!scFourDeckRole) scRoleConflict = 0 }
	function scShadowWake() {
		scShadowBusyAt = Date.now()
		if (scShadowTickTimer.interval !== 40) scShadowTickTimer.interval = 40
	}
	Timer {
		id: scShadowPollTimer
		onTriggered: if (root.scFourDeckRole !== "" || root.scLineLive) root.scShadowPoll()
	}
	// Console linking, stage 1 (console_line_view): a linked player or CDJ is shown on a mixer channel
	// while that channel's input is Line / AUX. Display only: no Engine deck is loaded, nothing is sent,
	// scFourDeckRole stays empty on a console, and a channel on its Engine input is never touched. Off,
	// or on with no channel on Line / AUX, nothing here runs: no timer, no request, no stream-sync loop.
	property bool scConsoleLine: false // the saved switch, honoured on the four consoles only
	property bool scShowConsole: false // a player: the row Show Console (stage 2)
	property bool scShareDecks: false // a player: the row Share Decks (#329)
	// Share Decks counts in the Stock layout only: in the 4-deck layout the player is a peer and is shown anyway.
	readonly property bool scShareLive: scShareDecks && !scFourDeckOn
	readonly property bool scConsoleLineBoard: ["JC11", "JC11S", "JP21", "JP24"].indexOf(scBoard) >= 0
	property int scLineMask: 0 // bit N: channel N's input is Line / AUX, as the mixer says (a signal, never polled)
	readonly property bool scLineLive: scConsoleLine && scLineMask !== 0
	function scLineSync() {
		let m = 0
		if (scConsoleLine) for (let d = 1; d <= 4; d++) { const p = scTr(scShadowLinePaths[d - 1]); if (p && p.state) m |= 1 << d }
		if (m !== scLineMask) scLineMask = m
	}
	// A channel back on its Engine input lets go of its lane at once, not at the next poll.
	function scLineTrim() {
		let next = null
		for (let d = 1; d <= 4; d++) {
			const old = scShadowDisplay[d]
			if (old && old.lineIn && ((scLineMask >> d) & 1) === 0) {
				if (!next) next = Object.assign({}, scShadowDisplay)
				delete next[d]
				delete scShadowDisplayRequests[d]; delete scShadowGridCache[d]; delete scShadowLiveCueCache[d]
			}
		}
		if (next) scShadowDisplay = next
	}
	onScConsoleLineChanged: {
		scLineSync()
		if (scConsoleLine) scConsoleAskPoll()
		else {
			scConsoleAskTimer.stop()
			const x = scConsoleAskRequest
			if (x && x.readyState > 0 && x.readyState < 4) x.abort()
			scConsoleAsked = false
		}
	}
	onScLineMaskChanged: {
		scLineTrim()
		scShadowResponseVersion = "" // the next answer is applied even if stream-sync's picture did not change
		// The new set of channels goes to stream-sync at once. Read from the two properties, not from scLineLive: this
		// handler may run before that binding has caught up with the mask.
		if (scConsoleLine && scLineMask !== 0) { scShadowPollAt = 0; scShadowPoll() }
		if (scConsoleLine && scConsoleAsked) scShadowWake() // a channel on Line leaves the next post: within one tick
	}
	onScLineLiveChanged: {
		if (scLineLive || scFourDeckRole !== "") return
		scShadowPollTimer.stop()
		const x = scShadowPollRequest
		if (x && x.readyState > 0 && x.readyState < 4) x.abort()
	}
	Connections { target: root.scConsoleLine ? root.scTr("/Engine/Mixer/Channel1/Line") : null; ignoreUnknownSignals: true; function onStateChanged() { root.scLineSync() } }
	Connections { target: root.scConsoleLine ? root.scTr("/Engine/Mixer/Channel2/Line") : null; ignoreUnknownSignals: true; function onStateChanged() { root.scLineSync() } }
	Connections { target: root.scConsoleLine ? root.scTr("/Engine/Mixer/Channel3/Line") : null; ignoreUnknownSignals: true; function onStateChanged() { root.scLineSync() } }
	Connections { target: root.scConsoleLine ? root.scTr("/Engine/Mixer/Channel4/Line") : null; ignoreUnknownSignals: true; function onStateChanged() { root.scLineSync() } }
	// Console linking, stage 2: a linked player can show this console's decks. The console samples and posts them
	// only while stream-sync says a player asks (a held request, below), with Line In on. Without an asker nothing
	// of this runs: no sampler, no post, one held request to this unit's own stream-sync, answered at most every 25 s.
	// What is sent: the decks of the channels on their own input (not Line / AUX) that have a track.
	property bool scConsoleAsked: false
	property var scConsoleAskRequest: null
	function scConsoleAskPoll() {
		if (!scConsoleLine) return
		let x = scConsoleAskRequest
		if (x && x.readyState > 0 && x.readyState < 4) return
		x = scConsoleAskRequest = new XMLHttpRequest()
		x.open("GET", "http://127.0.0.1:8080/v1/enginex/consolesend?asked=" + (scConsoleAsked ? 1 : 0))
		x.onreadystatechange = function() {
			if (x.readyState !== 4 || root.scConsoleAskRequest !== x || !root.scConsoleLine) return
			let ok = false
			if (x.status === 200) {
				try { const a = !!JSON.parse(x.responseText).asked; ok = true; if (a !== root.scConsoleAsked) root.scConsoleAsked = a } catch (err) { ok = false }
			}
			// The next one carries what we believe now, so stream-sync holds it: no loop. A failure waits.
			if (ok) root.scConsoleAskPoll(); else scConsoleAskTimer.restart()
		}
		x.send()
	}
	Timer { id: scConsoleAskTimer; interval: 5000; onTriggered: root.scConsoleAskPoll() }
	onScConsoleAskedChanged: {
		scShadowSent = []; scShadowMine = []; scShadowOwn.length = 0; scShadowPostFull = true; scShadowPostPending = true
		if (scConsoleAsked) scShadowWake()
	}
	function scConsoleSendDecks() {
		const out = []
		for (let d = 1; d <= 4; d++) if (((scLineMask >> d) & 1) === 0 && scShadowProperties(d).loaded.state) out.push(d)
		return out
	}
	// Share Decks (#329), the same channel the other way round: a player in the Stock layout is shown by a console's
	// Line In view. It samples and posts its two layers only while stream-sync says a Line In console asks (the same
	// held request). Without an asker nothing of this runs: no sampler, no post, one held request to this unit's own
	// stream-sync, answered at most every 25 s. The screen, the layout and every control stay stock.
	property bool scShareAsked: false
	property string scShareSession: "" // the run of asks the sampler works for: its posts carry it, stream-sync takes no other
	property var scShareAskRequest: null
	function scShareAskPoll() {
		if (!scShareLive) return
		let x = scShareAskRequest
		if (x && x.readyState > 0 && x.readyState < 4) return
		x = scShareAskRequest = new XMLHttpRequest()
		x.open("GET", "http://127.0.0.1:8080/v1/enginex/consolesend?asked=" + (scShareAsked ? 1 : 0) + "&session=" + scShareSession)
		x.onreadystatechange = function() {
			if (x.readyState !== 4 || root.scShareAskRequest !== x || !root.scShareLive) return
			let ok = false
			if (x.status === 200) {
				try {
					const r = JSON.parse(x.responseText), a = !!r.asked, session = a ? String(r.session || "") : ""
					ok = true
					// A new session while asked (the last ask ran out and another began) starts over, as a new ask does.
					if (a && root.scShareAsked && session !== root.scShareSession) { root.scShareSession = session; root.scShareRestart() }
					else root.scShareSession = session
					if (a !== root.scShareAsked) root.scShareAsked = a
				} catch (err) { ok = false }
			}
			// The next one carries what we believe now, so stream-sync holds it: no loop. A failure stops the sampler
			// (nobody can be told it asks) and waits.
			if (ok) root.scShareAskPoll()
			else { root.scShareAsked = false; root.scShareSession = ""; scShareAskTimer.restart() }
		}
		x.send()
	}
	// Everything the sampler sent belongs to the session before: the next post is a full one for the new session,
	// with the track read again (the sampler keeps a deck's track URI up to 500 ms while the deck stays loaded, and
	// Engine may have put another track on it in that time).
	function scShareRestart() {
		scShadowSent = []; scShadowMine = []; scShadowOwn.length = 0; scShadowPostFull = true; scShadowPostPending = true
		for (const d of [1, 2]) { const prev = scShadowPrev[d]; if (prev) prev.netAt = -Infinity }
		if (scShareAsked) scShadowWake()
	}
	Timer { id: scShareAskTimer; interval: 5000; onTriggered: root.scShareAskPoll() }
	onScShareLiveChanged: {
		if (scShareLive) scShareAskPoll()
		else {
			scShareAskTimer.stop()
			const x = scShareAskRequest
			if (x && x.readyState > 0 && x.readyState < 4) x.abort()
			scShareAsked = false
			scShareSession = ""
		}
	}
	onScShareAskedChanged: scShareRestart()
	// This unit's Engine Link player number, for its post: a console orders the units it shows by it. Read
	// when the role is known (or Share Decks is on) and again if the number changes; the sampler only copies it.
	readonly property int scOwnPlayer: {
		const t = scFourDeckRole !== "" || scShareLive ? scTr("/Client/Preferences/Player") : null
		const n = t ? parseInt(t.string) : 0
		return n >= 1 && n <= 8 ? n : 0
	}
	property bool scShadowCdjMaster: false // a CDJ on a shadow deck holds master
	// Engine Link hands master to a deck that still plays when the master stops, and
	// a copy plays on for the update's trip: it is left holding master. A copy is
	// never master: a real deck is, as on stock (where a stopped master keeps it).
	property int scShadowLead: 0 // our copy that holds master, told to the peer (shadowMaster)
	property int scShadowPeerLead: 0 // our deck whose copy on the peer holds master
	property bool scShadowPeerPlaying: false
	property real scShadowMasterAt: 0
	// The real deck that plays takes master, the copy's own first; none plays: the copy's.
	function scShadowMasterBack(mine, now) {
		if (now < scShadowMasterAt || (!scShadowLead && mine.indexOf(scShadowPeerLead) < 0)) return
		let playing = 0
		for (let n = 0; n < mine.length; n++) if (scShadowPrev[mine[n]].ps) { playing = mine[n]; break }
		const n = scShadowPeerLead, p = scShadowPrev[n]
		const want = scShadowLead ? (scShadowProperties(scShadowLead).play.state ? 0 : playing) : p.ps ? n : playing || (scShadowPeerPlaying || !p.loaded ? 0 : n)
		if (!want || scShadowPrev[want].master) return
		scPress("/Engine/Deck" + want + "/RequestMaster")
		scShadowMasterAt = now + 800
	}
	// Engine's buttons (RequestMaster, Sync, UnSync) act on false -> true and only
	// see the value between event-loop turns: release, press, release, 120 ms
	// apart. /Engine/DeckN/Play is not one of them: it is the play state itself
	// (true plays, false pauses), so it is written, not pressed.
	property var scPressQueue: []
	// unload: a press for a shadow slot Engine still holds while it is being unloaded (its source or Shadow
	// Deck Mode moved it to the display renderer): it goes through although the display now draws the slot.
	function scPress(path, unload) {
		const remote = /^[/]Engine[/]Deck([1-4])[/]/.exec(path)
		if (!unload && remote && ((scShadowEngineMask >> Number(remote[1])) & 1) === 0 && scShadowVisible(Number(remote[1]))) return
		scPressQueue = scPressQueue.concat([{path: path, step: 0, unload: !!unload}])
		scPressTimer.restart()
	}
	Timer {
		id: scPressTimer
		interval: 120
		onTriggered: {
			const next = []
			for (const e of root.scPressQueue) {
				const remote = /^[/]Engine[/]Deck([1-4])[/]/.exec(e.path)
				if (!e.unload && remote && ((root.scShadowEngineMask >> Number(remote[1])) & 1) === 0 && root.scShadowVisible(Number(remote[1]))) continue
				const t = root.scTr(e.path)
				if (!t) continue
				root.scPressWrite(t, e.path, e.step === 1)
				if (e.step < 2) next.push({path: e.path, step: e.step + 1, unload: e.unload})
			}
			root.scPressQueue = next
			if (next.length) restart()
		}
	}
	// #217: MASTER pressed on a deck that is Engine's master already changes nothing
	// in Engine, yet on a console it is how the DJ takes the Pro DJ Link master back
	// from a CDJ (stream-sync asks for it again). RequestMaster is an Action: its
	// state never reads true and stateChanged stays silent, Engine counts the presses
	// in stateTrueCount (stock ActionTranslatorStateChangeNotifier reads it too).
	// The presses we make ourselves do not count.
	property var scMasterOwn: [0, 0, 0, 0, 0]
	function scPressWrite(t, path, on) {
		const before = t.stateTrueCount
		t.state = on
		const m = /^[/]Engine[/]Deck([1-4])[/]RequestMaster$/.exec(path)
		if (m) scMasterOwn[Number(m[1])] += (t.stateTrueCount - before) || 0
	}
	function scMasterPresses(d, t) { return (t.stateTrueCount || 0) - scMasterOwn[d] }
	// Reuse the sampling buffers, translators and HTTP object after warm-up.
	readonly property var scShadowEmptyArray: []
	readonly property var scShadowEmptyObject: ({})
	readonly property var scShadowDecks: [1, 2, 3, 4]
	property string scShadowMineRole: "?"
	property var scShadowMine: []
	property var scShadowSampleSpare: ({})
	property var scShadowDeckProperties: ({})
	property var scShadowOwn: []
	property var scShadowPostRequest: null
	property var scShadowPollRequest: null
	property string scShadowResponseVersion: ""
	property bool scShadowIdle: false
	readonly property var scShadowLinePaths: ["/Engine/Mixer/Channel1/Line", "/Engine/Mixer/Channel2/Line", "/Engine/Mixer/Channel3/Line", "/Engine/Mixer/Channel4/Line"]
	property bool scShadowPostPending: false
	property string scShadowLinkId: ""
	property var scShadowSent: [] // per own deck: what the newest full post told the peer
	property real scShadowFullAt: 0
	property bool scShadowPostFull: true
	property real scShadowLinkAt: -Infinity
	// The stock phase meter controller of deck d, what this deck's header draws (null before Engine builds it).
	function scPhaseMeterOf(d) {
		return typeof PlanckGUI !== "undefined" && PlanckGUI && PlanckGUI.views && PlanckGUI.views.getPhaseMeter ? PlanckGUI.views.getPhaseMeter(d - 1) : null
	}
	// The stock waveform position item of deck d, what this deck's waveform draws (null before Engine builds it).
	function scWaveformPositionOf(d) {
		return typeof PlanckGUI !== "undefined" && PlanckGUI && PlanckGUI.waveformPositionItem ? PlanckGUI.waveformPositionItem(d) : null
	}
	property var scShadowTextAt: ({})
	function scShadowProperties(d) {
		let p = scShadowDeckProperties[d]
		if (p) return p
		p = {}
		const prefix = "/Engine/Deck" + d
		for (const pair of [["rate", "/Track/SampleRate"], ["shown", "/SpeedState"], ["original", "/OriginalBPM"],
			["current", "/CurrentBPM"], ["play", "/PlayState"], ["position", "/Track/TrackPosition"],
			["loaded", "/Track/SongLoaded"], ["loading", "/Track/SongLoading"], ["uri", "/Track/TrackUri"], ["net", "/Track/TrackNetworkPath"],
			["cueLED", "/Track/CueLEDState"], ["master", "/DeckIsMaster"], ["sync", "/SyncMode"],
			["beat", "/BeatNumber"], ["cuePosition", "/Track/CuePosition"], ["title", "/Track/SongName"],
			["trackName", "/Track/TrackName"], ["artist", "/Track/ArtistName"], ["length", "/Track/TrackLength"],
			["range", "/SpeedRange"], ["keylock", "/Track/KeyLock"], ["currentKey", "/Track/CurrentKey"],
			["loop", "/Track/LoopEnableState"], ["loopStatus", "/Track/CurrentLoopStatus"],
			["loopIndex", "/Track/AutoLoopIndex"], ["keyOffset", "/Track/KeyOffset"], ["stemmed", "/Track/Stemmed"],
			["loopIn", "/Track/CurrentLoopInPosition"], ["loopOut", "/Track/CurrentLoopOutPosition"],
			["slip", "/Track/SlipModeActive"], ["slipPosition", "/Track/SlipModePosition"], ["requestMaster", "/RequestMaster"],
			["touch", "/ExternalScratchWheelTouch"], ["platterTouch", "/PlatterUserAction"]])
			p[pair[0]] = root.scTr(prefix + pair[1]) || scShadowEmptyObject
		p.cues = []
		for (let i = 1; i <= 8; i++) {
			const q = prefix + "/Track/QuickCue" + i
			p.cues.push({exists: root.scTr(q + "Exists") || scShadowEmptyObject,
				position: root.scTr(q + "Position") || scShadowEmptyObject, name: root.scTr(q + "Name") || scShadowEmptyObject,
				color: root.scTr(q + "Color") || scShadowEmptyObject})
		}
		// Rare signals: a play or CUE press, or a hand on the platter, restores 25 Hz sampling at once
		// (at the 5 Hz of a resting deck a scratch began up to 200 ms late on the other player: measured).
		for (const t of [p.play, p.cueLED, p.touch, p.platterTouch]) if (t.stateChanged) t.stateChanged.connect(root.scShadowWake)
		scShadowDeckProperties[d] = p
		return p
	}
	function scShadowTick() {
		const now = Date.now()
		const consoleSend = scFourDeckRole === "" // no role: only a console in stage 2, while a player asks, or Share Decks
		const share = consoleSend && !!root.scShareLive // a player in the Stock layout, while a Line In console asks (#329)
		if (!consoleSend) {
			if (now - scShadowPollAt > 3000) scShadowPoll()
			scShadowLine(now)
			scShadowLandingTick(now)
		}
		if (share) {
			// Its two layers, both, loaded or not: the console shows the deck on the active layer, as the player does.
			if (scShadowMineRole !== "share" || scShadowMine.length !== 2) { scShadowMine = [1, 2]; scShadowOwn.length = 2; scShadowPostPending = true; scShadowPostFull = true }
			scShadowMineRole = "share"
		} else if (consoleSend) {
			const own = scConsoleSendDecks()
			if (own.join() !== scShadowMine.join()) { scShadowMine = own; scShadowOwn.length = own.length; scShadowPostPending = true; scShadowPostFull = true }
			scShadowMineRole = "console"
		} else if (scShadowRoleDirty) {
			scShadowRoleDirty = false
			scShadowMineRole = scFourDeckRole
			scShadowMine = scFourDeckRole.split("").map(c => parseInt(c))
			scShadowOwn.length = scShadowMine.length
		}
		const mine = scShadowMine
		let edge = scShadowPostPending, busy = false, moving = false, anyScratch = false
		for (let n = 0; n < mine.length; n++) {
			const d = mine[n], g = scShadowProperties(d), p = scShadowPrev[d]
			const s = scShadowSampleSpare[d] || {}
			const sr = g.rate.value
			const ob = g.original.unnormalized || 0, cb = g.current.unnormalized || 0
			// 25 Hz: every .string read allocates a JS string (and counts toward V4's
			// GC trigger). Re-read the strings only when they can have changed.
			if (p && p.bpm === ob && p.currentBpm === cb && now - p.pitchAt < 1000) { s.pitch = p.pitch; s.pitchAt = p.pitchAt }
			else {
				const shown = parseFloat(g.shown.string) || 0
				const exact = ob > 0 && cb > 0 ? Math.round(((cb / ob - 1) * 100) * 100) / 100 : NaN
				// SpeedState is capped at +/-100 even when native Sync runs faster.
				s.pitch = Math.abs(exact - shown) < 0.15 || (shown === 100 && exact > 100) ? exact : shown; s.pitchAt = now
			}
			s.ps = !!g.play.state
			s.posMs = sr > 0 ? g.position.unnormalized / sr * 1000 : 0
			s.rawPos = s.posMs
			s.bpm = ob; s.currentBpm = cb; s.at = now; s.jumps = p ? p.jumps : 0
			s.loaded = !!g.loaded.state
			s.songLoading = !!g.loading.state
			if (p && p.loaded === s.loaded && now - p.netAt < 500) { s.net = p.net; s.netAt = p.netAt }
			else { s.net = s.loaded ? g.uri.string || g.net.string || "" : ""; s.netAt = now }
			const touch = !!(g.touch.state || g.platterTouch.state)
			s.cue = !s.ps && !touch && !!g.cueLED.state && !!p && s.net === p.net && (s.posMs > p.posMs + 0.5 || p.cue)
			s.playing = s.ps || s.cue
			s.master = !!g.master.state
			s.loop = !!g.loop.state
			const rawLoopStatus = s.loaded ? (g.loopStatus.unnormalized | 0) : 0
			s.loopStatus = rawLoopStatus || (s.loop && sr > 0 && g.loopOut.value > g.loopIn.value && g.loopIn.value >= 0 ? 3 : 0)
			s.loopIn = (s.loopStatus & 1) && sr > 0 && g.loopIn.value >= 0 ? Math.round(g.loopIn.value / sr * 1e6) / 1e3 : 0
			s.loopOut = (s.loopStatus & 2) && sr > 0 && g.loopOut.value >= 0 ? Math.round(g.loopOut.value / sr * 1e6) / 1e3 : 0
			s.loopIndex = s.loaded && typeof g.loopIndex.index === "number" ? g.loopIndex.index : -1
			s.rawBackTicks = !s.loop && p && p.ps && s.net === p.net && now - p.at <= 150 && s.rawPos < p.rawPos - 1 ? (p.rawBackTicks || 0) + 1 : 0
			s.pausedMoveTicks = !s.loop && p && !s.ps && !p.ps && s.net === p.net && !s.cue && now - p.at <= 150 && Math.abs(s.rawPos - p.rawPos) > 1 ? (p.pausedMoveTicks || 0) + 1 : 0
			if (p && p.bpm === ob && p.currentBpm === cb && now - p.syncAt < 200) { s.sync = p.sync; s.syncAt = p.syncAt; s.range = p.range; s.rangeIndex = p.rangeIndex; s.keylock = p.keylock }
			else {
				s.sync = (g.sync.string || "Off") !== "Off"; s.syncAt = now; s.keylock = !!g.keylock.state
				// .string allocates: the range is read again only when its index moved.
				s.rangeIndex = g.range.index
				s.range = p && p.rangeIndex === s.rangeIndex ? p.range : parseFloat(g.range.string) || 0
			}
			const jumpThreshold = s.sync && p && p.playing ? 40 * Math.max(1, 1 + s.pitch / 100) : (p && p.playing ? 180 : 5)
			const rawDelta = p ? Math.abs(s.rawPos - (p.posMs + (p.playing ? (now - p.at) * (1 + p.pitch / 100) : 0))) : 0
			// Loop Roll also enables the stock loop state. Physical touch still wins.
			const motionScratch = !s.loop && p && s.net === p.net && now - p.at <= 150 && rawDelta <= jumpThreshold && (s.ps ? (p.ps && (s.rawPos < p.rawPos - 45 || s.rawBackTicks >= 2)) : (s.pausedMoveTicks >= 2))
			s.scratch = s.loaded && (touch || !!motionScratch)
			if (p && s.scratch !== !!p.scratch) edge = true
			const syncChange = p && s.sync && (!p.sync || Math.abs(s.pitch - p.pitch) > 0.02)
			s.syncUntil = !s.sync ? 0 : syncChange ? now + 2000 : p ? p.syncUntil || 0 : 0
			const syncMoving = s.ps && now < s.syncUntil
			const freshRaw = p && s.rawPos - p.rawPos > (now - p.at) * (1 + s.pitch / 100) * 0.5
			s.rawStillAt = freshRaw || !p || s.ps !== p.ps || s.net !== p.net ? undefined :
				isFinite(p.rawStillAt) ? p.rawStillAt : now
			if (syncChange) {
				// Keep the measured audio-block bias, not the old phase line.
				const bias = isFinite(p.env) && isFinite(p.avg) ? p.env - p.avg : 0
				s.syncBias = Math.max(0, Math.min(35 * (1 + s.pitch / 100), bias))
			} else s.syncBias = p ? p.syncBias || 0 : 0
			if (p) {
				const run = p.playing && !p.scratch ? (now - p.at) * (1 + p.pitch / 100) : 0, expect = p.posMs + run
				// A late tick (GC, a busy GUI thread) can run before Engine's queued position
				// update and read the position of before the stall (zs15-b: 340 ms behind,
				// counted as a jump back and a jump forward, each a seek on the peer).
				// Nothing is known then: the deck is where its speed puts it.
				// A delayed stream can keep advancing. Once it fell outside the
				// measured native Sync pull (up to ~27%, plus one audio block),
				// keep carrying it until it catches up or a normal tick resumes.
				const block = 35 * (1 + s.pitch / 100)
				s.lateGuard = syncMoving && now - p.at > 150 && s.rawPos <
					(p.lateGuard ? expect - block : p.rawPos + run - block - run * 0.3)
				if (now - p.at > 150 && s.ps && p.ps && s.net === p.net && !p.phaseHold && !touch &&
					!(syncMoving && freshRaw && !s.lateGuard)) s.posMs = expect
				// Sync phase steps can be smaller than 180 ms. Audio-block jitter is
				// measured in wall time, so allow it to grow with the deck's rate.
				const phaseMs = 40 * Math.max(1, 1 + s.pitch / 100)
				const jumpMs = s.sync && p.playing ? phaseMs : (p.playing ? 180 : 5)
				const delta = s.posMs - expect
				const phaseFresh = s.posMs - p.phasePos > (now - p.at) * (1 + s.pitch / 100) * 0.25
				const movingPhase = syncMoving && freshRaw && !s.lateGuard && isFinite(p.phase) &&
					delta * p.phase > 0 && Math.abs(delta - p.phase) > phaseMs
				// A large constant deficit under consecutive late callbacks can
				// still be an advancing queued stream. A ramp changes that deficit;
				// a standalone step waits for the next normal callback, as before.
				const latePhase = syncMoving && now - p.at > 150 && Math.abs(delta) > phaseMs + block && !movingPhase
				s.phase = undefined
				s.phasePos = s.posMs
				// A held platter is not an indefinitely stale GUI read. After
				// 500 ms use its real position once, then keep the normal jog line
				// until playback advances again; never seek on every held tick.
				s.phaseHold = !s.scratch && s.sync && s.ps && p.ps && s.net === p.net && !freshRaw &&
					(p.phaseHold || now - s.rawStillAt >= 500)
				if (s.phaseHold) s.posMs = s.rawPos
				if (s.phaseHold) { if (!p.phaseHold) s.jumps++ }
				else if (!s.scratch && s.playing === p.playing && s.net === p.net && Math.abs(delta) > jumpMs) {
					// A short GUI stall can also leave one stale audio block. Carry
					// the old line until a small Sync step persists on the next tick;
					// its queued recovery then never becomes a backward/forward seek.
					if (s.sync && p.playing && (Math.abs(delta) <= 180 || (isFinite(p.phase) && !phaseFresh)) &&
						!movingPhase && (latePhase || !isFinite(p.phase) || Math.abs(delta - p.phase) > phaseMs || !phaseFresh)) {
						s.phase = delta; s.phaseAt = isFinite(p.phase) ? p.phaseAt : now; s.posMs = expect
					} else s.jumps++
				} else if (s.scratch && p.scratch && s.net === p.net && Math.abs(s.rawPos - p.rawPos) > 500) {
					s.jumps++
				}
				if (s.jumps !== p.jumps || s.playing !== p.playing || s.songLoading !== p.songLoading || s.net !== p.net || Math.abs(s.pitch - p.pitch) > 0.02 || s.master !== p.master || s.sync !== p.sync || s.range !== p.range || s.keylock !== p.keylock) edge = true
				if (s.loop !== p.loop || s.loopStatus !== p.loopStatus || s.loopIn !== p.loopIn || s.loopOut !== p.loopOut || s.loopIndex !== p.loopIndex) edge = true
				if (!s.ps && s.posMs !== p.posMs) busy = true // scrub, seek or CUE preview while paused
			}
			if (s.cue || s.songLoading) busy = true
			if (s.ps) moving = true
			if (s.scratch) anyScratch = true
			// Engine moves TrackPosition in audio blocks: at 25 Hz a playing deck's raw
			// position is up to ~35 ms of track time behind (high pitch). With the speed
			// known, the upper envelope of position - speed * time is the newest block:
			// post that line (noise of a few ms), decaying 0.5 ms/s to follow pitch rounding.
			const speed = 1 + s.pitch / 100, raw = s.posMs - speed * now
			s.rise = false
			if (s.phaseHold || s.scratch) s.env = s.avg = raw
			else if (syncMoving) {
				// Native Sync pulls phase by changing the transport's instantaneous
				// speed for up to ~1.6 s. The nominal-pitch envelope would conceal
				// that ramp. Publish fresh progress directly during this transition;
				// stale reads still carry the preceding line and cannot seek backwards.
				const accepted = freshRaw && !s.lateGuard && !isFinite(s.phase)
				const pos = !accepted && p && p.ps && s.net === p.net ? p.posMs + (now - p.at) * (1 + p.pitch / 100) : s.rawPos
				s.avg = pos - speed * now; s.env = s.avg + s.syncBias
			}
			else if (s.ps && p && p.ps && p.net === s.net && p.pitch === s.pitch && p.sync === s.sync && p.jumps === s.jumps && isFinite(p.env)) {
				// A jog brake: the positions average ~17 ms of wall time behind the line
				// (25 at most in steady play). Further behind, the deck is slower than its
				// pitch: the line closes a fifth of the excess per tick. No step, so a late
				// position from a busy GUI thread costs a few ms, not a slip.
				s.avg = p.avg + (raw - p.avg) * 0.2
				const slow = p.env - s.avg - 25 * speed
				// One read in sixty comes 13 ms ahead of its block. Taken alone it held the line
				// up for the 26 s the decay needs, and the peer bent its copy ~12 ms ahead of
				// this deck: a lone rise lifts the line 2 ms, one the next read confirms (a jog
				// push) counts in full.
				s.rise = raw - p.env > 2
				s.env = Math.max(s.rise && !p.rise ? p.env + 2 : raw, p.env - (slow > 0 ? slow * 0.2 : 0.0005 * (now - p.at)))
			} else s.env = s.avg = raw
			// Engine's own playing waveform draws WaveFormPositionItem.currentPosition
			// (extrapolated on CLOCK_MONOTONIC_RAW on each render frame), while
			// TrackPosition lags ~19.5 ms even at 60 Hz. A 3-sample median over
			// wfMs - speed*now keeps zero bias against the rendered frame while
			// rejecting single-tick frame stalls without delaying jog nudges; keep
			// TrackPosition + s.env as the fallback when paused, scratching, held,
			// or when the item is missing or not yet on this track's timeline.
			let drawMs = NaN
			s.wf0 = s.wf1 = NaN
			if (s.ps && !s.scratch && !s.phaseHold && sr > 0) {
				const wf = scWaveformPositionOf(d)
				const wfPos = wf ? wf.currentPosition : NaN
				if (isFinite(wfPos)) {
					const ms = wfPos / sr * 1000
					if (Math.abs(ms - s.posMs) <= 250 * Math.max(1, speed)) {
						const rawWf = ms - speed * now
						const sameRun = p && p.ps && p.net === s.net && p.pitch === s.pitch && p.sync === s.sync && p.jumps === s.jumps
						if (sameRun && isFinite(p.wf0) && isFinite(p.wf1)) {
							const lateTick = now - p.at > scShadowTickTimer.interval + 20
							const cur = lateTick && rawWf < p.wf0 - 4 ? p.wf0 : rawWf
							const a = p.wf1, b = p.wf0, c = cur
							const med = a <= b ? (b <= c ? b : (a <= c ? c : a)) : (a <= c ? a : (b <= c ? c : b))
							s.wf1 = p.wf0; s.wf0 = cur
							drawMs = med + speed * now
						} else {
							s.wf0 = s.wf1 = rawWf
							drawMs = ms
						}
					}
				}
			}
			s.wfLive = isFinite(drawMs)
			s.lineMs = s.wfLive ? drawMs : (s.ps ? s.env + speed * now : s.posMs)
			// A jog nudge moves the line off the one the peer carries on: post it at once,
			// not at the next heartbeat (25 Hz for 2 s, so the peer follows the nudge).
			const sent = scShadowSent[n]
			if (s.ps && !s.scratch && sent && sent.playing && !sent.scratch && sent.deck === d && sent.net === s.net && sent.pitch === s.pitch && sent.jumps === s.jumps &&
				Math.abs(s.lineMs - sent.positionMs - (now - sent.at) * speed) > 15) edge = true
			if ((s.scratch || (sent && sent.scratch)) && sent && sent.deck === d && sent.net === s.net &&
				(s.scratch !== !!sent.scratch || Math.abs(s.lineMs - sent.positionMs) > 6)) edge = true
			const pm = typeof scPhaseMeterOf === "function" ? scPhaseMeterOf(d) : null
			if (pm && sent && sent.deck === d) {
				const pmAligned = !!pm.isAligned, pmActive = !!pm.active, pmEnabled = !!pm.enabled
				if (pmAligned !== !!sent.aligned || pmActive !== !!sent.phaseActive || pmEnabled !== !!sent.phaseMeter) edge = true
				else if (pmActive && !pmAligned && typeof sent.phase === "number" && now - scShadowPostAt >= 100) {
					const leadBpm = root.scTr ? ((root.scTr("/Engine/Master/MasterTempo") || scShadowEmptyObject).unnormalized || 0) : 0
					const srcBpm = s.currentBpm > 0 ? s.currentBpm : (s.bpm > 0 ? s.bpm * speed : 0)
					const predRate = s.playing && !s.scratch && leadBpm > 0 && srcBpm > 0 ? (leadBpm - srcBpm) / 60 : 0
					let perr = (Number(pm.phaseOffset) || 0) - (sent.phase + predRate * Math.max(0, now - sent.at) / 1000)
					perr -= Math.round(perr)
					if (Math.abs(perr) >= 0.025) edge = true
				}
			}
			scShadowPrev[d] = s
			scShadowSampleSpare[d] = p || {}
		}
		let lead = 0
		for (let d = 1; d <= 4 && root.scPlayer && !scShadowDisplayOnly; d++) if (mine.indexOf(d) < 0 && (scShadowAt[d] || scShadowEmptyObject).link && scShadowProperties(d).master.state) lead = d
		if (lead !== scShadowLead) { scShadowLead = lead; edge = true }
		// #201: a Layer press moves the other player's paired view at once. Share Decks: the stock screen's
		// own Layer (A: Deck 1, B: Deck 2), so a Layer press moves the console's Line In lane at once.
		const layer = share ? root.scTr("/GUI/Decks/Deck/Layer") : consoleSend ? null : root.scTr(scLayerPath(scShadowMineRole))
		const active = mine.length && (share || !consoleSend) ? mine[layer && layer.index === 1 ? mine.length - 1 : 0] : 0
		if (active !== scShadowActiveDeck) { scShadowActiveDeck = active; edge = true }
		if (!consoleSend) scShadowMasterBack(mine, now)
		// Every edge (play, CUE, jump, pitch, master, sync, track) posts at once. The
		// heartbeat only proves liveness (Go marks a peer stale after 2 s) and corrects
		// the peer's extrapolation, which runs on the exact pitch: 500 ms keeps 1.5 s of
		// margin for a busy GUI thread. Each post and the peer's reply are JS strings
		// that drive V4's GC trigger (250 ms here meant a GC every ~75-150 s of play).
		if (edge || now - scShadowPostAt >= 500) scShadowPost(mine, now, edge)
		if (edge || busy || anyScratch) scShadowBusyAt = now
		const rate = anyScratch ? 25 : now - scShadowBusyAt < 2000 ? 40 : moving ? 80 : 200
		if (scShadowTickTimer.interval !== rate) scShadowTickTimer.interval = rate
		if (scShadowDebug) scShadowDbgFlush(now)
	}
	function scShadowPost(mine, now, edge) {
		let post = scShadowPostRequest
		if (!post) {
			post = new XMLHttpRequest(); scShadowPostRequest = post
			// 409 on a ping: stream-sync restarted or our decks went stale there.
			post.onreadystatechange = function() { if (post.readyState === 4 && post.status === 409) root.scShadowPostFull = true }
		}
		if (post.readyState > 0 && post.readyState < 4) {
			scShadowPostPending = true
			if (now - scShadowPostAt < 3000) return
			post.abort()
		}
		const pNet = root.scTr("/Engine/Sync/Network/MasterStatus")
		const net = !!(pNet && pNet.state)
		let shadowLead = false, localMaster = false, lead = 0
		for (let d = 1; d <= 4; d++) {
			if (!scShadowProperties(d).master.state) continue
			if (mine.indexOf(d) < 0) shadowLead = true
			else localMaster = true
		}
		if (net && !shadowLead && !scShadowCdjMaster && !localMaster && scFourDeckRole !== "") {
			for (let i = 0; i < mine.length; i++) if (scShadowPrev[mine[i]].playing) { lead = mine[i]; break }
			if (!lead) lead = mine[0]
		}
		if (now - scShadowLinkAt >= 2000) { scShadowLinkId = (root.scTr("/Network/NetworkId") || scShadowEmptyObject).string || ""; scShadowLinkAt = now }
		const link = scShadowLinkId
		const own = scShadowOwn
		for (let n = 0; n < mine.length; n++) {
			const d = mine[n], s = scShadowPrev[d], g = scShadowProperties(d)
			let cc = scShadowCueCache[d]
			if (!cc) cc = scShadowCueCache[d] = {net: "?", at: 0, textAt: 0, rev: 0, cues: [], pool: []}
			if (cc.net !== s.net || now - cc.at >= 500) {
				// Names and colours are strings: re-read them with a new or moved cue, else every 2 s.
				const text = cc.net !== s.net || now - cc.textAt >= 2000
				let count = 0, changed = cc.net !== s.net
				for (let i = 0; s.net && i < 8; i++) {
					const q = g.cues[i]
					if (!q.exists.state) continue
					const c = cc.pool[i] || (cc.pool[i] = {})
					const pos = q.position.value
					if (text || c.i !== i + 1 || c.p !== pos || cc.cues[count] !== c) {
						const name = q.name.string || "", color = String(q.color.color || "#ffffff")
						if (name !== c.n || color !== c.c) changed = true
						c.n = name; c.c = color
					}
					if (c.i !== i + 1 || c.p !== pos || cc.cues[count] !== c) changed = true
					c.i = i + 1; c.p = pos
					cc.cues[count++] = c
				}
				if (count !== cc.cues.length) changed = true
				cc.cues.length = count; cc.net = s.net; cc.at = now
				if (text) cc.textAt = now
				if (changed) cc.rev++
			}
			const o = own[n] || (own[n] = {})
			// A track loaded over another: Engine names the file ~0.2 s before its title,
			// artist and length (o5-R2). Still the last track's within 1 s: not filled yet.
			if (o.net && s.net && o.net !== s.net) { cc.was = o.title; cc.wasBy = o.artist; cc.wasAt = now }
			const shift = g.keyOffset.unnormalized || 0 // a key shift: the key's name with it
			const fresh = o.net !== s.net || !(now - (scShadowTextAt[d] || 0) < 2000) || o.keyOffset !== shift
			o.deck = d; o.net = s.net; o.cues = s.net ? cc.cues : null; o.cuePos = s.net ? g.cuePosition.value : undefined
			o.masterPress = scMasterPresses(d, g.requestMaster)
			o.playing = s.playing; o.cue = s.cue; o.scratch = !!s.scratch; o.songLoading = !!s.songLoading; o.link = link; o.positionMs = s.lineMs; o.at = s.at; o.jumps = s.jumps
			o.pitch = s.pitch; o.master = s.master || d === lead; o.lead = s.master; o.bpm = s.bpm; o.currentBpm = s.currentBpm
			o.sync = s.sync; o.beat = g.beat.unnormalized || 0
			// The phase meter as this deck's header shows it: the peer's shadow header turns green with it (its copy is out of Sync).
			const pm = scPhaseMeterOf(d)
			o.phaseMeter = !!pm && !!pm.enabled; o.phaseActive = !!pm && !!pm.active; o.aligned = !!pm && !!pm.isAligned
			o.phase = o.aligned || !pm ? 0 : Math.round((Number(pm.phaseOffset) || 0) * 50) / 50
			o.active = d === scShadowActiveDeck // on this unit's active layer (#201)
			o.player = root.scOwnPlayer || undefined // a console showing this unit on a Line channel orders by it; absent when unknown
			o.range = s.range; o.keylock = s.keylock // the peer's shadow deck shows the same range and key lock
			o.service = s.net && root.scOwnService ? root.scOwnService(d) : "" // #305: the peer's shadow header shows this track's service mark
			// What this deck's header and overview show beside the track; the peer's shadow deck shows them, its copy takes none.
			o.loop = s.loop; o.loopStatus = s.loopStatus; o.keyOffset = shift; o.stems = !!g.stemmed.state
			if (s.loopIndex >= 0) o.loopIndex = s.loopIndex; else delete o.loopIndex
			// The loop's ends (track ms): the peer's shadow deck shows the loop region and turns where this one does (L4-2).
			o.loopIn = s.loopIn
			o.loopOut = s.loopOut
			o.slip = g.slip.state ? Math.max(1, g.slipPosition.unnormalized || 0) : 0 // slip active: its timeline, in samples
			o.shadowMaster = scShadowLead
			// Titles arrive after the load: re-read on a new track and every 2 s.
			if (fresh) {
				o.title = s.net ? g.title.string || g.trackName.string || "" : ""
				o.artist = s.net ? g.artist.string || "" : ""
				const last = now - cc.wasAt < 1000 && o.title === cc.was && o.artist === cc.wasBy
				if (last) o.title = o.artist = ""
				o.keyName = o.title ? g.currentKey.string || "-" : "" // with the title, as this deck's header writes it ("-": no key)
				const sr = g.rate.value, len = g.length.unnormalized
				o.durationMs = s.net && !last && sr > 0 && len > 0 ? Math.round(len / sr * 1000) : 0 // the peer tells its shadow deck's track by it
				scShadowTextAt[d] = !s.net || o.title ? now : 0 // Engine fills SongName after the load: retry until it does
			}
			o.dbg = ""
			// What the peer shows from this deck, as last sent in full.
			const sent = scShadowSent[n] || (scShadowSent[n] = {})
			// The peer carries the position on from the last full post at its pitch;
			// o.positionMs is the filtered line (scShadowTick), so a real slip only.
			let onLine = false
			if (sent.deck === d && sent.net === o.net && sent.playing === o.playing && !!sent.scratch === o.scratch && sent.pitch === o.pitch && sent.jumps === o.jumps) {
				if (o.scratch) {
					onLine = Math.abs(o.positionMs - sent.positionMs) <= 6
				} else {
					const expect = sent.positionMs + (o.playing ? (o.at - sent.at) * (1 + o.pitch / 100) : 0)
					onLine = Math.abs(o.positionMs - expect) <= (o.playing ? (s.wfLive ? 2 : 15) : 0.5)
				}
			}
			if (!onLine || sent.cue !== o.cue || sent.master !== o.master || sent.masterPress !== o.masterPress || sent.lead !== o.lead || sent.sync !== o.sync || sent.cuePos !== o.cuePos ||
				sent.title !== o.title || sent.artist !== o.artist || sent.keyName !== o.keyName || sent.durationMs !== o.durationMs || sent.link !== o.link || sent.bpm !== o.bpm || sent.currentBpm !== o.currentBpm || sent.range !== o.range || sent.keylock !== o.keylock || sent.service !== o.service || sent.cuesRev !== cc.rev || sent.active !== o.active ||
				sent.loop !== o.loop || sent.loopStatus !== o.loopStatus || sent.loopIndex !== o.loopIndex || sent.loopIn !== o.loopIn || sent.loopOut !== o.loopOut || sent.keyOffset !== o.keyOffset || sent.stems !== o.stems || sent.slip !== o.slip ||
				sent.aligned !== o.aligned || sent.phaseActive !== o.phaseActive || sent.phaseMeter !== o.phaseMeter ||
				(sent.phase !== o.phase && now - scShadowPostAt >= 100)) edge = true // slip's timeline runs on: in full at every heartbeat while it is active
		}
		scShadowPostAt = now; scShadowPostPending = false
		// Share Decks (#329): its posts carry their session; stream-sync drops one of another session or after the row
		// went off (never a peer's).
		const tag = scShadowMineRole === "share" ? "?share=" + scShareSession : ""
		// Nothing the peer shows changed: ping instead of serialising the decks again
		// (stream-sync keeps them live and extrapolated). Full post at least every 5 s.
		if (!edge && !scShadowPostFull && now - scShadowFullAt < 5000 && own.length === scShadowSent.length) {
			post.open("POST", "http://127.0.0.1:8080/v1/enginex/decks/alive" + tag)
			post.send()
			return
		}
		for (let n = 0; n < own.length; n++) {
			const o = own[n], sent = scShadowSent[n]
			sent.deck = o.deck; sent.net = o.net; sent.playing = o.playing; sent.cue = o.cue; sent.scratch = o.scratch; sent.jumps = o.jumps; sent.pitch = o.pitch
			sent.master = o.master; sent.masterPress = o.masterPress; sent.lead = o.lead; sent.sync = o.sync; sent.cuePos = o.cuePos; sent.title = o.title; sent.artist = o.artist; sent.keyName = o.keyName; sent.durationMs = o.durationMs
			sent.link = o.link; sent.bpm = o.bpm; sent.currentBpm = o.currentBpm; sent.range = o.range; sent.keylock = o.keylock; sent.service = o.service; sent.loop = o.loop; sent.loopStatus = o.loopStatus; sent.loopIndex = o.loopIndex; sent.loopIn = o.loopIn; sent.loopOut = o.loopOut; sent.keyOffset = o.keyOffset; sent.stems = o.stems; sent.slip = o.slip; sent.cuesRev = scShadowCueCache[o.deck].rev; sent.positionMs = o.positionMs; sent.at = o.at; sent.active = o.active
			sent.aligned = o.aligned; sent.phaseActive = o.phaseActive; sent.phaseMeter = o.phaseMeter; sent.phase = o.phase
		}
		scShadowSent.length = own.length
		scShadowFullAt = now; scShadowPostFull = false
		post.open("POST", "http://127.0.0.1:8080/v1/enginex/decks" + tag)
		post.send(JSON.stringify(own))
	}
	// One request at a time: Go holds it until the other player's state changes
	// (at most a second; 120 ms while CDJ positions refresh), so an edge arrives
	// here within a millisecond of its UDP.
	function scShadowPollIdle() {
		if (!scShadowIdle || scShadowDisplayOnly) return
		// A track can still be unloading locally after the peer is empty.
		const now = Date.now()
		for (let d = 1; d <= 4; d++) if (scFourDeckRole.indexOf(String(d)) < 0) root.scShadowEmpty(d, now)
	}
	function scShadowPoll() {
		let x = scShadowPollRequest
		if (!x) {
			x = new XMLHttpRequest()
			scShadowPollRequest = x
			x.onreadystatechange = function() {
				if (x.readyState !== 4) return
				let wait = 500
				try {
					if (x.status === 200) {
						const version = x.getResponseHeader("X-Shadow-State") || ""
						root.scShadowLive.seen = Date.now()
						if (root.scShadowDisplayOnly && version && version === root.scShadowResponseVersion && !root.scShadowEngineHeld()) {
							scShadowPollTimer.interval = 60; scShadowPollTimer.restart(); return
						}
						const unchanged = x.getResponseHeader("X-Shadow-Unchanged") === "1"
						const r = unchanged ? null : JSON.parse(x.responseText)
						if (unchanged || r.unchanged === true) {
							root.scShadowPollIdle()
							wait = 60
						} else {
							root.scShadowIdle = false
							root.scShadowResponseVersion = version
							root.scShadowDebug = !!r.debug
							root.scShadowApplyAll(r.decks || root.scShadowEmptyArray, r.displayOnly !== false)
							if (typeof root.scRoleConflictMask === "function") {
								const cm = root.scRoleConflictMask(r.role || root.scFourDeckRole, r.conflict, r.decks)
								if (cm !== root.scRoleConflict) root.scRoleConflict = cm
							}
							root.scShadowIdle = r.displayOnly === false && x.getResponseHeader("X-Shadow-Idle") === "1"
							const updated = r.ver !== undefined && r.ver !== root.scShadowVer
							const scratching = (r.decks || root.scShadowEmptyArray).some(d => !!d.scratch)
							wait = !r.role ? 500 : r.ver === undefined ? 120 : 60
							if (r.ver !== undefined && (updated || scratching)) wait = 1
							else if (r.ver === undefined && scratching) wait = 15
							if (r.ver !== undefined) root.scShadowVer = r.ver
						}
					}
				} catch (err) { console.warn("EngineX shadow decks: " + err) }
				scShadowPollTimer.interval = wait
				scShadowPollTimer.restart()
			}
		}
		if (x.readyState > 0 && x.readyState < 4) {
			if (Date.now() - scShadowPollAt < 3000) return
			x.abort()
		}
		++scShadowGen
		scShadowPollAt = Date.now()
		let scLines = null
		if (root.scConsoleLine && root.scLineMask !== 0) { // the console's Line In view: the channels the mixer says are on Line / AUX
			for (let d = 1; d <= 4; d++) if ((root.scLineMask >> d) & 1) (scLines || (scLines = [])).push(d)
		} else if (typeof root !== "undefined" && root && root.scTr) {
			for (let d = 1; d <= 4; d++) {
				try {
					const p = root.scTr(root.scShadowLinePaths[d - 1])
					if (p && p.state) (scLines || (scLines = [])).push(d)
				} catch (e) {}
			}
		}
		const scLineQuery = scLines ? "&line=" + scLines.join(",") : ""
		x.open("GET", "http://127.0.0.1:8080/v1/enginex/shadow?ver=" + scShadowVer + (scShadowIdle ? "&idle=1" : "") + scLineQuery)
		x.send()
	}
	// The Engine slots whose track is still on its way: stream-sync copies it, or
	// Engine loads it. Until Engine holds it (at.ready) the display renderer covers
	// the slot with the source's title, cover and the progress, as a stock deck
	// shows a track before its waveform; never "No Track Loaded" in between.
	function scShadowCovers(decks) {
		const out = []
		for (const e of decks) {
			const d = Number(e.deck), at = scShadowAt[d]
			if (e.displayOnly === true || e.lineIn || scFourDeckRole.indexOf(String(d)) >= 0 || !(e.path || e.loading)) continue
			if (e.path && at && at.ready && at.path === e.path) continue
			out.push({deck: d, key: e.key || "", title: e.title, artist: e.artist, bpm: e.bpm, pitch: e.pitch, durationMs: e.durationMs,
				loading: true, engine: true, copying: !e.path, progress: e.progress, error: e.error})
		}
		return out
	}
	// What a waveform lane says while it has nothing to draw: 0 nothing, 1 the copy
	// runs, 2 Engine loads the copy, 3 the source still computes the detail waveform,
	// 4-6 the copy failed (stream-sync tries again by itself): no file, no answer in time, other,
	// 7 the copy stopped waiting for source analysis (no further polling until the source updates).
	function scShadowBusy(s, meta, detailed) {
		if (!s || s.stale || s.metadataOnly) return 0
		if (s.engine) return !s.copying ? 2 : s.error === "" ? 1 : s.error === "unavailable" ? 4 : s.error === "timeout" ? 5 : (s.error === "no analysis yet" || s.error === "no analysis") ? 7 : 6
		return s.loading || !meta || (meta.detailPending && !detailed) ? 3 : 0
	}
	// Engine mode: what the source deck's header shows and its copy here cannot know. The copy stays
	// out of Sync and the master selection (Engine Link carries both), and it is a bare file: Engine
	// here names it by its file name and analyses a key the source's library may not have. So the
	// stock header items (BpmInfo, JP07SyncIndicator, ArtistSong, KeyInfo) read the source's here. Display only.
	property var scShadowHead: ({})
	property var scShadowPhaseAge: ({})
	function scShadowHeadOf(d) { return scShadowHead[d] || scShadowEmptyObject }
	function scShadowPhaseAgeOf(d) { return (scShadowPhaseAge && scShadowPhaseAge[d]) || 0 }
	// A shadow slot holding a track Engine loaded for it (not one of this unit's own decks).
	function scShadowHeldBy(d) { return scFourDeckRole.indexOf(String(d)) < 0 && !!scShadowAt[d] && !!scShadowAt[d].path }
	function scShadowEngineHeld() { return scShadowHeldBy(1) || scShadowHeldBy(2) || scShadowHeldBy(3) || scShadowHeldBy(4) }
	function scShadowApplyAll(decks, displayOnly) {
		scShadowDisplayOnly = displayOnly !== false
		if (scPairedOn) scPairedFollow(decks) // a GUI layer, no deck: every path
		const head = {}
		if (!scShadowDisplayOnly) for (const d of [1, 2, 3, 4]) {
			if (scFourDeckRole.indexOf(String(d)) >= 0) continue
			const e = decks.find(x => x.deck === d)
			if (e && e.path) {
				const h = head[d] = {master: typeof e.lead === "boolean" ? e.lead : e.master, sync: !!e.sync, title: e.title || "", artist: e.artist || "", keyName: e.keyName || "",
					loop: !!e.loop, keyOffset: e.keyOffset || 0, stems: !!e.stems, slip: e.slip || 0, service: e.service || ""}
				// The source's phase meter; a CDJ or an older sender sends none and the copy's own stays.
				if (typeof e.aligned === "boolean") {
					h.aligned = e.aligned; h.phaseActive = !!e.phaseActive; h.phaseMeter = !!e.phaseMeter
					if (typeof e.phase === "number") {
						h.phase = e.phase
						const pb = Number(e.currentBpm) > 0 ? Number(e.currentBpm) : (Number(e.bpm) > 0 ? Number(e.bpm) * (1 + (Number(e.pitch) || 0) / 100) : 0)
						if (pb > 0) h.phaseBpm = Math.round(pb * 1000) / 1000
						h.phaseRun = !!e.playing && !e.scratch
						if (typeof scShadowPhaseAge === "object" && scShadowPhaseAge) scShadowPhaseAge[d] = typeof e.phaseAgeMs === "number" && e.phaseAgeMs > 0 ? Math.min(2000, e.phaseAgeMs) : 0
					}
				}
				if (typeof e.loopStatus === "number" || e.loopOut > e.loopIn) {
					h.loopStatus = typeof e.loopStatus === "number" ? e.loopStatus : (e.loop ? 3 : 0)
					h.loopIn = Number(e.loopIn) || 0
					h.loopOut = Number(e.loopOut) || 0
				}
				if (typeof e.loopIndex === "number" && e.loopIndex >= 0 && e.loopIndex < 12) {
					h.loopIndex = e.loopIndex
					h.loopLabel = ["1/32", "1/16", "1/8", "1/4", "1/2", "1", "2", "4", "8", "16", "32", "64"][e.loopIndex] || ""
				}
			}
			// The last track is still on the deck (the next one's copy on its way, the peer gone): its
			// header stays until it is unloaded. Without it the header read the copy's file name and key.
			else if (scShadowHead[d] && (scShadowAt[d] || {}).path) head[d] = scShadowHead[d]
		}
		if (JSON.stringify(head) !== JSON.stringify(scShadowHead)) scShadowHead = head
		let peerLead = 0, peerPlaying = false
		for (const e of decks) { if (e.shadowMaster && !e.stale) peerLead = e.shadowMaster; if (e.playing && !e.cue && !e.stale) peerPlaying = true }
		scShadowPeerLead = peerLead; scShadowPeerPlaying = peerPlaying
		if (scShadowDisplayOnly) {
			// No Planck reads/writes or legacy helpers here, even when path is empty. The one
			// exception: Shadow Deck Mode switched live to All CDJ Mode while Engine still holds a
			// shadow track it loaded: that track goes, as when its source turns into a CDJ.
			// The poll keeps applying unchanged replies until it is gone (scShadowEngineHeld).
			const now = Date.now()
			for (const d of [1, 2, 3, 4]) if (scShadowHeldBy(d)) root.scShadowEmpty(d, now)
			scShadowCdjMaster = false // display flags must never suppress the real network master
			scShadowLineMask = 0
			scShadowEngineMask = 0
			scShadowApplyDisplay(decks)
			return
		}
		// Per slot: a deck with displayOnly (a CDJ whose file Engine cannot have, or on
		// a Line In channel) goes to the display renderer, the others (EngineX peers,
		// CDJs playing from a stick) through Engine. Both work side by side.
		let mask = 30, lineMask = 0, master = false
		for (const e of decks) {
			if (e.displayOnly === true) mask &= ~(1 << e.deck)
			else {
				if (e.lineIn) lineMask |= 1 << e.deck
				if (e.master) master = true // display flags must never suppress the real network master
			}
		}
		scShadowEngineMask = mask
		scShadowLineMask = lineMask
		root.scShadowCdjMaster = master
		for (const e of decks) if (e.displayOnly !== true) root.scShadowApply(e)
		scShadowApplyDisplay(decks.filter(e => e.displayOnly === true).concat(scShadowCovers(decks))) // the slots Engine holds are cleared there
		const now = Date.now()
		for (const d of [1, 2, 3, 4]) {
			if (scFourDeckRole.indexOf(String(d)) >= 0) continue
			const e = decks.find(x => x.deck === d)
			const at = scShadowAt[d]
			// A slot whose source became a CDJ falls through: scShadowEmpty unloads what Engine still holds.
			// loading: Go is still copying the track, wait for it. Not with the source's
			// previous track on the deck: that one goes now, as when the source ejects.
			if (e && e.displayOnly !== true && (e.path || e.loading) && !(!e.path && e.id && at && at.path && at.id !== e.id)) {
				if (at) at.emptyAt = 0
				continue
			}
			root.scShadowEmpty(d, now)
		}
	}
	// The other player went away (off, rebooting) or ejected its track: stop this
	// shadow deck and, after 350 ms (one dropped update must not eject), unload it
	// so no stale track or waveform stays, handing master back to our own deck.
	function scShadowEmpty(d, now) {
		// A display slot is Engine's business only while our own load is still on it.
		if ((scShadowDisplayOnly || ((scShadowEngineMask >> d) & 1) === 0) && !(scShadowAt[d] && scShadowAt[d].path)) return
		const at = scShadowAt[d] || (scShadowAt[d] = {path: ""})
		at.landing = undefined
		scShadowScratchRelease(d, at)
		scShadowNudgeDrop(at, now)
		root.scShadowFeed(d, null, null, 0)
		// On an all-in-one console (#160), leave Decks 3/4 alone unless a shadow peer loaded them.
		if (!root.scPlayer && !at.path) return
		const pPlay = root.scTr("/Engine/Deck" + d + "/Play")
		if (pPlay && pPlay.state) pPlay.state = false
		if (!at.emptyAt) at.emptyAt = now
		if (now - at.emptyAt < 350 || !(at.path || (root.scTr("/Engine/Deck" + d + "/Track/SongLoaded") || {}).state)) return
		// Standalone players share Sync/master through Engine Link; consoles (#160) need presses.
		if ((!at.link || !root.scPlayer || at.nativeSync) && (root.scTr("/Engine/Deck" + d + "/SyncMode") || {}).string !== "Off") scPress("/Engine/Deck" + d + "/UnSync", true)
		if ((!at.link || !root.scPlayer) && (root.scTr("/Engine/Deck" + d + "/DeckIsMaster") || {}).state) {
			const m0 = scFourDeckRole.split("")[0]
			if (m0) scPress("/Engine/Deck" + m0 + "/RequestMaster")
		}
		const u1 = root.scTr("/Engine/Deck" + d + "/Unload")
		if (u1) u1.state = true
		const u2 = root.scTr("/Engine/Deck" + d + "/Track/Unload")
		if (u2) u2.state = true
		scShadowMirrorOff(d, at.mirror)
		delete scShadowAt[d]
		if (scShadowHead[d]) { const head = Object.assign({}, scShadowHead); delete head[d]; scShadowHead = head }
	}
	function scShadowApply(e) {
		const d = e.deck
		if (((scShadowEngineMask >> d) & 1) === 0) return
		if (scFourDeckRole.indexOf(String(d)) >= 0 || !e.path) return
		const g = p => root.scTr("/Engine/Deck" + d + p)
		const now = Date.now()
		let at = scShadowAt[d] || {path: ""}
		// The source's key (e.id) says which track this is, not the path alone: the
		// same path can be another file, and a track loaded again is a new load.
		const id = e.id || e.path
		if (at.path !== e.path || at.id !== id) {
			scShadowScratchRelease(d, at)
			scShadowNudgeDrop(at, now)
			at = scShadowAt[d] = {path: e.path, id: id, pendingLoad: true, tries: 0, seekAt: 0, seeks: 0, loads: at.loads || 0, jumps: e.jumps, nativeSync: !!at.nativeSync, mirror: at.mirror}
		}
		if (at.pendingLoad) {
			root.scShadowFeed(d, e, null, 0) // the line is the new copy's own until it is loaded
			root.scShadowLoad(d, at, e, now)
			return
		}
		const wasScratch = !!at.scratch
		if (!e.scratch || e.stale) scShadowScratchRelease(d, at)
		if (!root.scShadowHolds(d, at, e, now)) return
		at.ready = true
		if (root.scShadowEnd(d, at, e, now)) return
		at.link = e.link || ""
		at.rate = scShadowRate(e)
		scShadowMirror(d, at, now)
		const nudgePath = at.link ? "/Engine/BeatInfoSenderControl/" + at.link + "/PositionInSamples" + (e.src >= 1 && e.src <= 4 ? e.src : d) : ""
		if (at.nudgePath !== nudgePath) { at.nudgePath = nudgePath; at.nudgeMirror = nudgePath ? root.scTr(nudgePath) : null }
		if (!root.scPausedShadowFollow && at.nudgeMirror && e.playing && !e.scratch && !e.sync && !scShadowNudgeTimer.running) scShadowNudgeTimer.start()
		at.loop = e.loop && e.loopOut > e.loopIn && e.loopIn >= 0 ? {in: e.loopIn, out: e.loopOut, pos: e.positionMs, at: e.at || now} : null
		if (!root.scPausedShadowFollow && at.loop && e.playing && !scShadowLoopTimer.running) scShadowLoopTimer.start()
		// In the source's loop its line runs on past the loop out: it is back at the loop in.
		const loopWrap = ms => at.loop && ms > at.loop.out ? at.loop.in + (ms - at.loop.in) % (at.loop.out - at.loop.in) : ms
		scShadowCues(d, at, e, now)
		if (typeof e.loopIndex === "number" && e.loopIndex >= 0 && e.loopIndex < 12 && at.loopIndex !== e.loopIndex) {
			const ai = g("/Track/AutoLoopIndex")
			if (ai && ai.index !== e.loopIndex) ai.index = e.loopIndex
			at.loopIndex = e.loopIndex
		}
		// Updates sent before an Engine Link edge arrive after it: skip them, or
		// they would undo the edge for a moment.
		if (now - (at.linkAt || 0) < 300 && (e.playing && !e.cue) !== at.linkPS) return
		if (e.cue && at.linkCueOff && now - at.linkCueOff < 300) return
		const local = !!g("/PlayState").state
		// Heartbeats can keep the same sequence. The landing observer still
		// needs their liveness and carried source line on every delivery.
		at.sourceTarget = loopWrap(e.positionMs + (e.playing && !e.scratch && e.at ? Math.max(0, now - e.at) * at.rate : 0))
		at.sourceAt = now; at.sourcePlaying = !!e.playing && !e.stale
		at.feedMs = loopWrap(e.positionMs); at.feedAt = e.at || 0
		const feedRate = e.playing && !e.scratch && !e.stale ? at.rate : 0
		if (!at.sourcePlaying || !e.sync || !e.link || !root.scPlayer || at.nativeSync || (e.sync && e.pitch > 100)) at.landing = undefined
		if (e.seq && e.seq === at.lastSeq && e.playing === local && !at.wantMaster && !at.check && !at.nativeSync && !e.scratch && !wasScratch) {
			if (!at.scratch) root.scShadowFeed(d, e, at, feedRate)
			return
		}
		at.lastSeq = e.seq
		const wasPreview = at.preview
		at.preview = !!e.cue
		if (!e.playing) at.pausedAt = e.positionMs
		// The CDJ took master: so does its shadow deck, and Engine drops it on ours
		// (one master). Only after the change (for 5 s), so pressing MASTER here
		// afterwards wins it back.
		// Standalone players share master through Engine Link; consoles (#160) need the shadow master.
		if ((!e.link || !root.scPlayer) && e.master && !at.master) at.wantMaster = now + 5000
		if (!e.master || (e.link && root.scPlayer)) at.wantMaster = 0
		at.master = !!e.master
		const sr = at.sampleRate || (at.sampleRate = g("/Track/SampleRate").value), len = g("/Track/TrackLength").unnormalized
		if (!(sr > 0 && len > 0)) return
		const syncEdge = !!e.sync && at.sourceSync === false
		const tempoStep = at.sourceRate !== undefined && Math.abs(at.rate - at.sourceRate) > 2e-4
		at.sourceSync = !!e.sync
		at.sourceRate = at.rate
		const seek = ms => root.scShadowSeek(d, at, ms)
		// e.at is when Go extrapolated e.positionMs; this runs later on a busy GUI
		// thread, so carry the target to now before comparing.
		const target = loopWrap(e.positionMs + (e.playing && !e.scratch && e.at ? Math.max(0, now - e.at) * scShadowRate(e) : 0))
		if (!at.scratch) root.scShadowFeed(d, e, at, feedRate)
		const posMs = g("/Track/TrackPosition").unnormalized / sr * 1000
		const drift = target - posMs // > 0: behind
		const meanReady = at.env !== undefined && now - at.envT0 >= 300
		const ownLine = meanReady ? at.env + at.envRate * (now - at.envT0 + 18) : posMs
		const phaseDrift = target - ownLine
		at.drift = drift
		const pSync = g("/SyncMode")
		const synced = !!pSync && pSync.string !== "" && pSync.string !== "Off"
		// CDJs and consoles (#160) need Engine Sync here. A standalone peer's synced deck
		// sends its exact rate (CurrentBPM), which the fader and the loop below follow.
		// The fader's native input is bounded to 0..1 (at most +100%).
		// Native Sync has its own rate modifier: use it for a linked source past
		// that stop. Keep ownership until its Sync is released, including a new
		// track. UnSync retains the native rate until the source moves its fader.
		if (e.link && root.scPlayer && e.sync && e.pitch > 100) at.nativeSync = true
		const wantSync = !!e.sync && (!e.link || !root.scPlayer || at.nativeSync)
		const phaseFollower = !!e.link && root.scPlayer && !at.nativeSync && !!e.sync
		if (at.nativeSync && !e.sync && !synced && e.pitch <= 100) at.nativeSync = false
		const dbg = act => { if (root.scShadowDebug) root.scShadowDbg({deck: d, act: act, posMs: Math.round(posMs), target: Math.round(target), drift: Math.round(drift), sd: Math.round(at.sd || 0), pitch: e.pitch, pll: at.pll || 0, range: g("/SpeedRange").string, sync: !!e.sync, synced: synced, bpm: e.bpm, currentBpm: e.currentBpm, beat: e.beat, jumps: e.jumps, seeks: at.seeks || 0, master: !!g("/DeckIsMaster").state, link: !!e.link}) }
		if (!e.playing) at.pll = 0
		// e.pitch is rounded to 0.01 %: at 138 BPM that alone slipped 4 ms a minute.
		// The fader goes to the source's tempo ratio, so the BPM shown is the source's.
		const exact = e.bpm > 0 && e.currentBpm > 0 ? (e.currentBpm / e.bpm - 1) * 100 : NaN
		// Native Sync can pull the source's phase in after its tempo changed.
		// Watch its posted line through a bounded transition, without confusing our own raw
		// decoder position with another source change. Heartbeats stay on line.
		const sourceDelta = target - at.phaseLine - (now - at.phaseAt) * at.phaseRate
		const phaseStep = now < (at.phaseUntil || 0) && Math.abs(sourceDelta) > 20 * at.rate
		// A separate large cue/jump remains an immediate transport command,
		// including after this transition spent its compensation budget.
		const newJump = e.jumps !== at.jumps && Math.abs(sourceDelta) > 180 * Math.max(1, at.rate)
		if (syncEdge || tempoStep || phaseStep) {
			if (syncEdge || tempoStep) {
				if (phaseFollower && (syncEdge || now >= (at.phaseHardUntil || 0))) {
					at.phaseHardUntil = now + 4000; at.transitionSeeks = 0
				}
				at.phaseUntil = phaseFollower ? Math.min(at.phaseHardUntil, now + 1000) : now + 1000
				if (at.landing && Math.abs(at.landing.rate - at.rate) > 2e-4) at.landing = undefined
			} else if (phaseFollower) at.phaseUntil = Math.min(at.phaseHardUntil, Math.max(at.phaseUntil, now + 500))
			at.phaseStableAt = now
			at.phaseLine = target; at.phaseAt = now; at.phaseRate = at.rate
			if (scShadowBent && scShadowBent.at === at) scShadowBendEnd()
			at.fine = undefined
		}
		if (newJump) {
			// Cues and loop wraps keep their original one-seek transport path.
			// They do not replenish or inherit Sync's compensation budget.
			at.landing = undefined; at.phaseHardUntil = 0; at.phaseUntil = 0; at.transitionSeeks = 0
			at.phaseLine = target; at.phaseAt = now; at.phaseRate = at.rate
		}
		// Paused follow too: the copy's fader is what its header shows (BPM, pitch %), and a paused deck does not move with it.
		if (!(wantSync && synced) && !(at.nativeSync && e.pitch > 100)) scShadowSpeed(d, Math.abs(exact - e.pitch) < 0.02 ? exact : e.pitch, e.range)
		const pKey = g("/Track/KeyLock")
		if (root.scPausedShadowFollow) {
			// The copy is display-only audio. Keep its transport paused, while the
			// native render hook follows the source feed. The stock overview/time
			// properties get a low-rate seek and jump edges get one immediately.
			if (pKey && pKey.state) pKey.state = false
			const jump = e.jumps !== at.pausedFollowJumps
			if (local) g("/Play").state = false
			if (jump || now - (at.pausedFollowSeekAt || 0) >= 1000) {
				seek(at.sourceTarget)
				at.pausedFollowSeekAt = now
			}
			at.pausedFollowJumps = e.jumps
			at.cmd = false
			if (e.scratch && !e.stale) {
				// The source's hand: its line (scShadowScratchTimer) goes into the feed with its
				// speed, backwards too. Nothing is written to this deck's scratch wheel.
				if (!at.scratch) {
					at.scratchMove = true; at.scratchPosition = g("/Track/TrackPosition")
					at.scratchMirror = at.link ? root.scTr("/Engine/BeatInfoSenderControl/" + at.link + "/PositionInSamples" + (e.src >= 1 && e.src <= 4 ? e.src : d)) : null
					at.scratchOwn = null; at.scratchPush = undefined
				}
				at.scratch = true
				if (e.positionMs !== at.scratchPush) { at.scratchPush = e.positionMs; at.scratchPushAt = e.at || now }
				scShadowScratchTimer.start()
			}
			return dbg("paused-follow")
		}
		if (typeof e.keylock === "boolean" && pKey && !!pKey.state !== e.keylock) pKey.state = e.keylock
		// Play, CUE held, pause, CUE released: on the first update that shows it.
		// at.cmd only stops rewriting the same state while Engine follows (a frame
		// or two); a change of the source's state always goes through.
		if (e.playing !== local) {
			at.landing = undefined
			if (scShadowBent && scShadowBent.at === at) scShadowBendEnd()
			if (at.cmd !== e.playing || now >= at.cmdUntil) {
				if (e.playing) {
					if (Math.abs(drift) > 25) seek(target)
					g("/Play").state = true
				} else {
					g("/Play").state = false
					// CUE released: back on the cue point. After a preview the sender's
					// TrackPosition may not have jumped back yet; the preview started there.
					const back = wasPreview && at.pausedAt !== undefined ? at.pausedAt : e.positionMs
					seek(back)
					at.target = back
					at.check = now + 60 // and where it landed once Engine stopped
				}
				at.cmd = e.playing
				at.cmdUntil = now + 250
				at.jumps = e.jumps
				at.sd = undefined
				dbg(e.playing ? "play" : "pause")
			}
			return
		}
		at.cmd = undefined
		// Engine ignores RequestMaster on a stopped deck: press it once this one
		// plays, again until it is master.
		if (at.wantMaster && now < at.wantMaster && !g("/DeckIsMaster").state && local && now >= (at.pressed || 0)) {
			scPress("/Engine/Deck" + d + "/RequestMaster")
			at.pressed = now + 800
		}
		if (g("/DeckIsMaster").state) at.wantMaster = 0
		// The CDJ's BEAT SYNC is Engine's own Sync on the shadow deck: Engine then
		// holds its tempo and phase to the master, so no fader and few seeks here.
		// Standalone players with an EngineX peer (e.link) share Engine Link sync natively,
		// and pressing Sync/UnSync on a shadow deck fought the stock SYNC and MASTER buttons.
		if ((!e.link || !root.scPlayer || at.nativeSync) && wantSync !== synced && now >= (at.syncAt || 0)) {
			scPress("/Engine/Deck" + d + (wantSync ? "/Sync" : "/UnSync"))
			at.syncAt = now + 800
		}
		if (e.scratch && !e.stale) {
			at.landing = undefined; at.phaseUntil = 0; at.env = undefined; at.fine = undefined; at.over = 0; at.wide = false
			if (scShadowBent && scShadowBent.at === at) scShadowBendEnd()
			const en = g("/ExternalScratchWheelScratchEnable"), tc = g("/ExternalScratchWheelTouch"), mv = g("/ExternalScratchWheelMove")
			if (!at.scratch) {
				at.scratchEnable = en ? !!en.state : undefined
				at.scratchTouch = tc ? !!tc.state : undefined
				at.scratchPosition = g("/Track/TrackPosition"); at.scratchMove = mv
				at.scratchMirror = at.link ? root.scTr("/Engine/BeatInfoSenderControl/" + at.link + "/PositionInSamples" + (e.src >= 1 && e.src <= 4 ? e.src : d)) : null
				at.scratchOwn = null; at.scratchPush = undefined
			}
			if (en && !en.state) en.state = true
			if (tc && !tc.state) tc.state = true
			at.scratch = true
			if (e.positionMs !== at.scratchPush) { at.scratchPush = e.positionMs; at.scratchPushAt = e.at || now }
			scShadowScratchTimer.start()
			at.jumps = e.jumps
			return dbg("scratch")
		}
		if (wasScratch) {
			// Let go while it plays, the deck plays on the frames' one sample behind (25-45 ms, measured).
			// Jog ticks sent with the release do nothing, and a pitch bend by the last samples' speed went
			// the wrong way when the source had just turned (both measured): one seek, as before.
			if (Math.abs(drift) > 35 && now - at.seekAt >= 80) {
				seek(target); at.jumps = e.jumps
				return dbg("scratch-end")
			}
			at.target = undefined // paused, it stopped that sample short: where the source rests is a new position, though it be the old one
		}
		if (!e.playing) {
			at.landing = undefined; at.phaseUntil = 0
			// Paused: seek once per source position (the cue point moved, jog
			// search) and check the landing once. It is off by a decoder frame, or
			// a beat with Quantize, and seeking again every tick replayed it.
			at.jumps = e.jumps
			const fresh = at.target === undefined || at.target === null || Math.abs(e.positionMs - at.target) > 5
			const check = at.check && now >= at.check
			at.sd = undefined
			if ((fresh || check) && Math.abs(drift) > 10 && now - at.seekAt >= 40) {
				seek(e.positionMs)
				at.target = e.positionMs
				at.check = fresh ? now + 60 : 0
				dbg("seek")
			} else if (check) at.check = 0
			scShadowBeat(d, at, e, drift, now)
			return
		}
		at.target = null
		// Playing: a seek flushes Engine's decoder and waveform (the visible snap), so
		// it is for source discontinuities, or a persistent gap past lim.
		// at.wide: two such seeks within 10 s did not land (Quantize snaps to a
		// beat). Steady drift below that is closed by the fader instead (at.pll).
		// A linked copy still follows the source's song position: native beat Sync
		// can choose another beat. Seeking drops it to native tempo Sync.
		const lim = wantSync && synced && !at.nativeSync ? 2000 : at.wide ? 800 : 300
		const jumpMs = e.link && root.scPlayer && e.sync ? 20 * Math.max(1, at.rate) : 60
		const jump = e.jumps !== at.jumps && Math.abs(drift) > jumpMs
		// A Sync edge or tempo step is a new phase/rate, not clock drift. Apply
		// it on this update, with the speed already set above. Keep small audio
		// block noise on the existing bend path and never snap on a heartbeat.
		const snap = (!wantSync || at.nativeSync) && (syncEdge || tempoStep || phaseStep) &&
			Math.abs(phaseFollower && meanReady ? phaseDrift : drift) > (phaseFollower && meanReady ? 35 : 20) * at.rate
		if (!jump) at.jumps = e.jumps
		at.over = Math.abs(drift) > lim ? (at.over || 0) + 1 : 0
		if (snap || (jump && now - at.seekAt >= 80) || (at.over >= 3 && now - at.seekAt >= 1000)) {
			// Coalesce new source positions while a native seek is outstanding.
			// A seek freezes the playing transport before it resumes; another
			// request would repeat that loss, not correct its landing.
			const observe = phaseFollower && !!at.line && now < (at.phaseHardUntil || 0)
			if (observe && (at.landing || (at.transitionSeeks || 0) >= 2)) {
				at.jumps = e.jumps; at.over = 0
				return dbg(at.landing ? "landing" : "transition")
			}
			if (!jump && !snap) {
				at.wide = at.wide || now - (at.lastSteady || 0) < 10000
				at.lastSteady = now
			}
			if (scShadowBent && scShadowBent.at === at) scShadowBendEnd()
			if (observe && (snap || jump)) root.scShadowLandingSeek(d, at, target, ownLine, now, 0, meanReady)
			else seek(target)
			at.jumps = e.jumps
			at.over = 0
			at.seeks = (at.seeks || 0) + 1
			at.pll = 0
			at.sd = undefined
			dbg(snap ? "snap" : jump ? "jump" : "seek")
			return
		}
		// Never steer /Engine/DeckN/Speed with a synthetic PLL: changing Speed alters
		// the displayed CurrentBPM on screen ("BPM moving back and forth") and forces
		// Engine's Elastique time-stretcher to re-tune every few seconds (3-5 s stutter).
		// Both SC5000 decks run on 20 ppm crystals at the exact unrounded tempo ratio.
		// What is left (a seek lands tens of ms off, the source was nudged or pulled
		// in by its Sync, the two clocks) was never closed below lim: 105 ms ahead on
		// one player, 38 ms behind on the other, under a green phase meter. It is
		// closed the way a DJ does, with Engine's PITCH BEND (scShadowBend), measured
		// against the deck's own line (scShadowLine). The source posts its newest
		// audio block, 18 ms of wall time ahead of the mean of its raw positions
		// (measured), and that line still moves +-6 ms: the gap is averaged over
		// 8 s (a step past 15 ms at once) and, while that average is under 10 s old,
		// only bent past 12 ms. At 6 ms on a 2 s old line the deck was bent 55 times
		// in six minutes, to and fro.
		if (wantSync && synced && !at.nativeSync) return dbg("sync")
		if (at.landing) return dbg("landing")
		if (now - at.seekAt < 300) return dbg("settle")
		// A nudge the mirror has shown (scShadowNudgeTick) reaches this line seconds later.
		if (now < (at.nudgeUntil || 0)) return dbg("nudge")
		at.sd = at.sd === undefined ? drift : at.sd * 0.85 + drift * 0.15
		at.pll = 0
		if (scShadowBent && scShadowBent.at === at) return dbg("bending")
		const age = at.env !== undefined ? now - at.envT0 : 0
		// A gap past 40 ms (a play start: the source's first line is 80-120 ms off the
		// one it settles on) is no noise: bent after 1 s, not left for 2 s more.
		const gap = age >= 1000 ? target - at.env - at.envRate * (now - at.envT0 + 18) : 0
		if (age >= 2000 || Math.abs(gap) > 40) {
			at.fine = at.fine === undefined || Math.abs(gap - at.fine) > 15 ? gap : at.fine + (gap - at.fine) * Math.min(1, (now - at.fineAt) / 8000)
			at.fineAt = now
			// 12 and 6 ms on screen and in the air: of the deck's own time at its rate
			// (at -50 % the copy stood 13, then 23 ms off the grid for 10 s, rec14-a).
			if (Math.abs(at.fine) > (age < 10000 ? 12 : 6) * at.rate && Math.abs(at.fine) <= lim) {
				scShadowBend(d, at, at.fine)
				return dbg("bend")
			}
		}
		dbg("steady")
	}
	// Seek loss is measured against the issued command, never against a source
	// that may still be pulling phase. Only one compensated correction is allowed.
	function scShadowLandingSeek(d, at, target, oldLine, now, loss, oldWarm) {
		const requested = target + loss
		const issued = root.scShadowSeek(d, at, requested)
		if (!isFinite(issued)) return
		at.transitionSeeks = (at.transitionSeeks || 0) + 1
		at.landing = {at: at.seekAt, target: issued, rate: at.rate, old: oldLine, uncertain: !oldWarm,
			lastAt: now, lastPos: oldLine, first: 0, values: [], learned: false}
	}
	function scShadowLandingTick(now) {
		for (const d in scShadowAt) {
			const at = scShadowAt[d], b = at.landing, l = at.line
			if (!b || !l) continue
			if (scShadowDisplayOnly || !root.scPlayer || !at.sourcePlaying || !at.link || at.nativeSync ||
				!l.play.state || (l.loaded && !l.loaded.state) || !(b.rate > 0) || !(l.sr.value > 0) ||
				((scShadowEngineMask >> d) & 1) === 0 || scFourDeckRole.indexOf(String(d)) >= 0 ||
				now - at.sourceAt > 1500 || (!b.learned && now - b.at > 1500) || now >= at.phaseHardUntil ||
				Math.abs(at.rate - b.rate) > 2e-4 || (scShadowBent && scShadowBent.at === at)) {
				at.landing = undefined; continue
			}
			const pos = l.pos.unnormalized / l.sr.value * 1000, dt = now - b.lastAt
			const progress = pos - b.lastPos
			b.lastAt = now; b.lastPos = pos
			if (now - b.at < 60 || dt <= 0 || progress <= dt * b.rate * 0.25 || Math.abs(pos - b.target) < 3 * b.rate) continue
			const sample = pos - (now - b.at) * b.rate
			// An old advancing line is not proof of landing. Reject its whole
			// audio-block uncertainty band, including the occasional high read.
			if (sample >= b.old - (b.uncertain ? 50 : 40) * b.rate && sample <= b.old + (b.uncertain ? 50 : 20) * b.rate) continue
			if (!b.first) b.first = now
			b.values.push(sample); if (b.values.length > 4) b.values.shift()
			if (b.values.length < 3 || now - b.first < 80) continue
			const sorted = b.values.slice().sort((a, c) => a - c)
			// Several samples must describe one new playback line; a seek's
			// discontinuity or a still-frozen decoder is not a loss estimate.
			if (sorted[sorted.length - 1] - sorted[0] > 40 * b.rate) continue
			// Use the follower's mean-line convention (+18 ms of audio-block
			// lag), rather than learning ordinary raw-read lag as seek loss.
			// The middle pair rejects one stale low or ahead-of-line sample.
			const mid = Math.floor(sorted.length / 2)
			const line = (sorted.length % 2 ? sorted[mid] : (sorted[mid - 1] + sorted[mid]) / 2) + 18 * b.rate
			const loss = b.target - line
			if (!(loss >= 0 && loss <= 500 * b.rate)) { at.landing = undefined; continue }
			if (!b.learned) {
				b.learned = true; at.env = undefined; at.fine = undefined
				at.seekLoss = loss; at.seekLossAt = now
				if (root.scShadowDebug) root.scShadowDbg({deck: Number(d), act: "landed", lossMs: loss / b.rate, samples: b.values.length})
			}
			if (now - at.phaseStableAt < 350) continue
			const source = at.sourceTarget + (now - at.sourceAt) * at.rate
			const observed = line + (now - b.at) * b.rate
			if (at.transitionSeeks >= 2) {
				at.landing = undefined; continue
			}
			// A first landing can temporarily coincide with the moving source.
			// Keep observing through this transition: a later phase update uses
			// the same correction budget and cannot become a second bare seek.
			if (Math.abs(source - observed) <= 20 * at.rate) continue
			root.scShadowLandingSeek(Number(d), at, source, observed, now, loss, true)
			at.seeks = (at.seeks || 0) + 1
			if (root.scShadowDebug) root.scShadowDbg({deck: Number(d), act: "trim", lossMs: loss / at.rate, target: source + loss})
		}
	}
	// The shadow deck's own line: the mean of position - rate * time over 5 s, in
	// at.env at the rate frozen in at.envRate since at.envT0. Not the upper envelope
	// the sender posts: that rides on the one raw position in sixty that reads
	// 13 ms ahead, so for seconds after every new line (a bend, a seek) it read
	// 4-10 ms low and the deck was bent forward, then back when the next one came.
	function scShadowLine(now) {
		if (scShadowDisplayOnly) return
		for (const d in scShadowAt) {
			const at = scShadowAt[d]
			if (!at.ready) continue
			const l = at.line || (at.line = {pos: root.scTr("/Engine/Deck" + d + "/Track/TrackPosition"), play: root.scTr("/Engine/Deck" + d + "/PlayState"), sr: root.scTr("/Engine/Deck" + d + "/Track/SampleRate"), loaded: root.scTr("/Engine/Deck" + d + "/Track/SongLoaded")})
			if (!l.play.state || !(at.rate > 0) || !(l.sr.value > 0)) { at.env = undefined; continue }
			// 60 ms off the line is no block of audio (22 ms at most) but a seek that
			// landed after the line began: averaged in, a start at 41 s read 800 ms.
			const pos = l.pos.unnormalized / l.sr.value * 1000
			const fresh = at.env === undefined || Math.abs(at.rate - at.envRate) > 2e-4 || Math.abs(pos - at.envRate * (now - at.envT0) - at.env) > 60
			if (fresh) { at.envT0 = now; at.envRate = at.rate; at.envN = 1; at.fine = undefined }
			const raw = pos - at.envRate * (now - at.envT0)
			at.env = fresh ? raw : at.env + (raw - at.env) * Math.max(1 / ++at.envN, (now - at.envAt) / 5000)
			at.envAt = now
		}
	}
	// Engine's pitch bend (the PITCH BEND buttons) runs a deck 7 % fast or slow
	// while held (measured on a JP07: 27 ms in 400 ms; 7 % of its own speed: at
	// -50 % a 1.36 s bend moved it 51 ms, not 95). No seek, which flushes the
	// decoder and snaps the waveform, and no Speed change: the BPM shown stays the
	// source's. One deck at a time, 80 % of the gap, 1.5 s at most; the line is
	// measured anew after it.
	property var scShadowBent: null
	Timer { id: scShadowBendTimer; onTriggered: root.scShadowBendEnd() }
	function scShadowBend(d, at, ms) {
		if (scShadowBent) return
		const p = root.scTr("/Engine/Deck" + d + "/Track/Nudge" + (ms > 0 ? "Forward" : "Backward"))
		if (!p) return
		p.state = true
		scShadowBent = {p: p, at: at}
		scShadowBendTimer.interval = Math.min(1500, Math.abs(ms) * 0.8 / (0.07 * (at.rate > 0 ? at.rate : 1)))
		scShadowBendTimer.restart()
	}
	function scShadowBendEnd() {
		const b = scShadowBent
		if (!b) return
		scShadowBent = null
		scShadowBendTimer.stop()
		b.p.state = false
		b.at.env = undefined
	}
	// A jog nudge on the source (its platter's edge turned while it plays) took seconds to show:
	// the sender posts it past 15 ms, Go wakes the peer past 12 ms (1 s poll), and the line above
	// is a 5 s mean bent past an 8 s average. Stock's mirror (scShadowMirror) has the source's
	// exact position every period. Read every frame, each period is seen with its own travel;
	// what the source travels past its fader line is bent into the shadow deck at once with
	// the PITCH BEND of scShadowBend (7 %) until it has gone as far, and the line holds off 2 s.
	// Travel more than a quarter off its periods' (a jump, a loop, a scratch, a stall) starts it anew.
	Timer { id: scShadowNudgeTimer; interval: 16; repeat: true; onTriggered: root.scShadowNudgeTick(Date.now()) }
	function scShadowNudgeTick(now) {
		let live = false
		for (const d in scShadowAt) {
			const at = scShadowAt[d], m = at.nudgeMirror, l = at.line
			let n = at.nudge
			let raw = -1
			if (m && at.ready && at.sourcePlaying && !at.sourceSync && !at.scratch && !at.landing && !scShadowDisplayOnly &&
				at.rate > 0 && at.sampleRate > 0 && l && l.play.state && now - at.seekAt >= 300) {
				live = true
				try { raw = m.value } catch (err) {}
			}
			// A lost mirror (-1, NaN, a throw) can no longer tell when a bend has gone far enough.
			if (!(typeof raw === "number" && isFinite(raw) && raw >= 0)) { scShadowNudgeDrop(at, now); continue }
			const pos = raw / at.sampleRate * 1000
			if (!n || n.rate !== at.rate) {
				if (n && n.dir) scShadowNudgeEnd(at, n, now)
				at.nudge = {raw: pos, seen: now, rate: at.rate, period: 0, step: 0, extra: 0, done: 0, dir: 0, prop: null, at: now, quiet: now, run: 0, active: false}
				continue
			}
			if (n.dir) n.done += n.dir * 0.07 * at.rate * (now - n.at)
			n.at = now
			if (pos !== n.raw) {
				// Engine counts the source's position in audio blocks: each change is a whole number of
				// periods, told by the travel and checked against the time (34.8 ms a period on a JP07).
				const gap = now - n.seen, travel = pos - n.raw
				const k = n.step ? Math.max(1, Math.round(travel / n.step)) : 1
				const r = n.step ? travel / k / n.step : 0
				n.raw = pos; n.seen = now
				if (!n.step || travel < n.step * 0.75 || Math.abs(r - 1) > 0.25 || (n.period && Math.abs(k - gap / n.period) > Math.max(1, k * 0.5))) {
					if (n.dir) scShadowNudgeEnd(at, n, now)
					n.step = travel > 0 && gap < 200 ? travel : 0; n.period = 0; n.extra = n.done = 0; n.run = 0; n.active = false
					continue
				}
				n.period = n.period ? n.period + (gap / k - n.period) * 0.1 : gap / k
				// A JP07 sends every third audio block: steady periods travel alike to a sample. A
				// stream that does not (the sandbox's null audio clock) is never taken for a nudge:
				// one counts only after 8 alike periods, and lasts until they are alike again.
				if (Math.abs(r - 1) < 0.005) {
					if (++n.run === 8 && root.scShadowDebug) root.scShadowDbg({deck: Number(d), act: "nudge-ready", step: n.step, period: n.period})
					if (!n.dir && Math.abs(n.extra - n.done) < 1) n.step += (travel / k - n.step) * 0.05
				} else if (n.active || n.run >= 8) { n.active = true; n.run = 0; n.quiet = now }
				else { n.run = 0; continue }
				if (n.active) n.extra += travel - k * n.step
			}
			const owe = n.extra - n.done
			if (n.dir && owe * n.dir <= 0) scShadowNudgeEnd(at, n, now)
			else if (!n.dir && Math.abs(owe) > 3) {
				const p = root.scTr("/Engine/Deck" + d + "/Track/Nudge" + (owe > 0 ? "Forward" : "Backward"))
				if (p) {
					if (scShadowBent && scShadowBent.at === at) scShadowBendEnd()
					p.state = true
					n.prop = p; n.dir = owe > 0 ? 1 : -1
					at.nudgeUntil = now + 2000
					if (root.scShadowDebug) root.scShadowDbg({deck: Number(d), act: "nudge", extra: n.extra, done: n.done})
				}
			} else if (!n.dir && now - n.quiet > 500 && Math.abs(owe) < 1) { n.extra = n.done = 0; n.active = false }
		}
		if (!live) scShadowNudgeTimer.stop()
	}
	// The source's loop on its shadow deck (L4-2). Stock places a loop only at the playhead (LoopIn,
	// LoopOut, AutoLoop; CurrentLoopIn/OutPosition and LoopEnableState do not take writes), and a loop
	// pressed a frame off would drift a frame each pass. So the deck turns at the source's loop out by
	// one seek, by the sample the source does, not when an update shows the source back at the loop in
	// (up to 200 ms past it). The nudge fast path stays on inside a loop: each turn starts it anew.
	Timer { id: scShadowLoopTimer; interval: 16; repeat: true; onTriggered: root.scShadowLoopTick() }
	function scShadowLoopTick() {
		let live = false
		for (const d in scShadowAt) {
			const at = scShadowAt[d], lp = at.loop, l = at.line
			if (!lp || !at.ready || !at.sourcePlaying || at.scratch || scShadowDisplayOnly || !l || !l.play.state || !(l.sr.value > 0)) continue
			live = true
			// TrackPosition moves a block of audio at a time (35 ms on a JP07): carry it on from its last step.
			const raw = l.pos.unnormalized / l.sr.value * 1000, now = Date.now()
			if (raw !== at.loopRaw) { at.loopRaw = raw; at.loopRawAt = now }
			const pos = raw + (now - at.loopRawAt) * at.rate
			// Half a tick early: it lands within 8 ms either side of the source's turn.
			if (pos >= lp.out - 8 * at.rate && pos < lp.out + 1000 && now - at.seekAt >= 80) {
				// It lands where the source's line is (carried round its loop), not on its own phase:
				// a frame lost each pass would add up.
				const src = lp.pos + (now - lp.at) * at.rate
				root.scShadowSeek(Number(d), at, src > lp.out ? lp.in + (src - lp.in) % (lp.out - lp.in) : lp.in + pos - lp.out)
				if (root.scShadowDebug) root.scShadowDbg({deck: Number(d), act: "loop", posMs: Math.round(pos), out: lp.out})
			}
		}
		if (!live) scShadowLoopTimer.stop()
	}
	function scShadowNudgeDrop(at, now) {
		if (at.nudge && at.nudge.dir) scShadowNudgeEnd(at, at.nudge, now)
		at.nudge = undefined
	}
	function scShadowNudgeEnd(at, n, now) {
		if (n.prop) n.prop.state = false
		n.prop = null; n.dir = 0
		at.env = undefined; at.fine = undefined; at.nudgeUntil = now + 2000
	}
	// Scratch follow, one step a frame. The source's playhead is stock's mirror (scShadowMirror)
	// and, until that runs or without Engine Link (a CDJ), our own update. The deck is moved with
	// jog ticks: 20 a track ms on a JP07, playing or paused, at 44.1 and 48 kHz, for 5 to 16000
	// ticks a frame (measured: 50x). It reports its position ~40 ms late, 29 times a second: steering
	// by that report at 35 ticks a ms overshot every stroke (a +-160 ms scratch drew +-800 ms,
	// a third of the time the wrong way). So the frames keep their own position, on the line
	// between the source's last two samples: one sample behind, at the speed the source had,
	// and nowhere it has not been (carried on from its newest sample at once, a stroke's end
	// drew 40 ms too far). A late sample is waited for half a sample longer on that line, then
	// the deck rests there; when the sample comes the deck is slowed, never turned back. The
	// mirror arrives once a period, which the frames only see to 16 ms: its speed is the travel
	// over the period itself. The report only trims what the ticks did not do, once the deck is
	// slow enough for it to tell.
	// A whip of the platter runs past 20x. Up to 60x over the time a sample spans (a stalled frame
	// misses one) it is motion like any other, the jog's: the seek is for a cue under the hand and
	// a copy 2 s off. (At 500 ms a sample it took every sample past 14x for a jump: the copy stood,
	// and went by 4 seeks a second.)
	Timer {
		id: scShadowScratchTimer
		interval: 16; repeat: true
		onTriggered: {
			const now = Date.now()
			for (let d = 1; d <= 4; d++) {
				const at = root.scShadowAt[d]
				if (!at || !at.scratch || !at.scratchMove) continue
				const posMs = at.scratchPosition.unnormalized / at.sampleRate * 1000
				// -1 until the stream runs. That, a read that fails or anything else that is no position: our own update.
				let raw = -1
				try { if (at.scratchMirror) raw = at.scratchMirror.value } catch (err) {}
				const live = typeof raw === "number" && isFinite(raw) && raw >= 0
				if (!at.scratchOwn) {
					at.scratchX = posMs; at.scratchRem = 0; at.scratchPeriod = 35; at.scratchPace = 0; at.scratchFrame = now
					at.scratchOwn = {}; at.scratchMir = {}; at.scratchWas = 0; at.scratchHold = 0; at.scratchLive = live
				}
				root.scShadowScratchLine(at, at.scratchOwn, at.scratchPush, at.scratchPushAt, now, false)
				if (live) {
					root.scShadowScratchLine(at, at.scratchMir, raw / at.sampleRate * 1000, now, now, true)
					// Back in the middle of a scratch, the mirror leads again once it has told a speed.
					if (at.scratchMir.span) at.scratchLive = true
				} else {
					// Our own update tells where the source was 40-80 ms before the mirror did: the deck is ahead of
					// that line, and waits for it there (100 ms at most, should the source have stopped short of it).
					if (at.scratchLive) { at.scratchHold = now + 100; at.scratchWay = at.scratchWas }
					at.scratchLive = false; at.scratchMir.raw = undefined
				}
				const l = at.scratchLive ? at.scratchMir : at.scratchOwn
				if (root.scPausedShadowFollow) {
					at.feedMs = l.src; at.feedAt = l.seen
					root.scShadowFeed(d, at, at, l.vel || 0)
					continue
				}
				const vel = l.vel, dt = Math.max(1, Math.min(50, now - at.scratchFrame))
				at.scratchFrame = now
				const target = l.src + vel * (Math.min(now - l.seen, l.span * 1.5) - l.span)
				const joining = !at.scratchLive && now < at.scratchHold, ahead = joining && (target - at.scratchX) * (vel || at.scratchWay) < 0
				at.drift = target - posMs
				if (root.scShadowDebug) root.scShadowDbg({deck: d, act: "scratch-frame", posMs: posMs, target: target, drift: at.drift, link: live})
				if (!ahead && Math.abs(target - at.scratchX) > 2000 + Math.abs(vel) * 100) {
					// Too far for the jog (a jump, or a deck that was not on the source): one seek, 4 a second at most.
					// A frame late in a whip is a sample of the source's own speed behind: that is not far.
					if (now - at.seekAt >= 250) { root.scShadowSeek(d, at, target); at.scratchX = target; at.scratchRem = 0 }
					continue
				}
				// The frame that first sees a turn carries no speed: the line went the old way for part of it.
				let step = vel * at.scratchWas < 0 ? 0 : vel * dt
				at.scratchWas = vel
				step += (target - at.scratchX - step) * 0.25
				if (step * vel < 0 || ahead) step = 0
				else if (joining && Math.abs(step) > Math.abs(target - at.scratchX)) step = target - at.scratchX // onto that line, not past it
				step = Math.max(-800, Math.min(800, step)) // no frame sends more than the jog was measured at
				at.scratchX += step
				// The report is up to 80 ms old, and knows nothing of this frame's ticks or the last one's: it says
				// what the ticks did only once the deck has been slow for a while. (It can be 3 ms older still: 1 ms
				// of track at 3.5x, but 11 ms past the stop of a whip at 24x. Past 10x it gets 100 ms; below, where
				// every scratch recorded ran (5.6x at most), the 80 a scratch was tuned with.)
				at.scratchPace = Math.max(Math.abs(step) / dt, at.scratchPace * 0.9)
				const slip = posMs - at.scratchX, tol = 3 + at.scratchPace * (at.scratchPace > 10 ? 100 : 80)
				// For a frame or two after a seek the report is still where the deck was before it (measured).
				if (Math.abs(slip) > tol && now - at.seekAt > 100) step = Math.max(-800, Math.min(800, step - (slip - (slip > 0 ? tol : -tol)) * 0.15))
				const ticks = Math.round(step * 20 + at.scratchRem)
				at.scratchRem += step * 20 - ticks
				if (ticks > 0) at.scratchMove.incValue(ticks, 0, 0, false, true, 0)
				else if (ticks < 0) at.scratchMove.decValue(-ticks, 0, 0, false, true, 0)
			}
		}
	}
	// One source's line l through its last two samples. The mirror and our own update each keep their
	// own: they tell different times, and one's sample after the other's read as a stroke back.
	function scShadowScratchLine(at, l, src, seen, now, mirror) {
		if (l.raw === undefined) {
			l.raw = l.src = src; l.seen = seen; l.vel = l.span = 0
		} else if (src !== l.raw) {
			const gap = seen - l.seen
			if (mirror && gap >= 20 && gap <= 60) at.scratchPeriod += (gap - at.scratchPeriod) * 0.05
			// After a rest the travel is one sample's; a cue or needle drop under the hand (faster than 60x) is no speed.
			const span = !l.span ? at.scratchPeriod : mirror ? Math.max(1, Math.round(gap / at.scratchPeriod)) * at.scratchPeriod : Math.max(20, Math.min(60, gap))
			l.span = Math.abs(src - l.raw) > span * 60 ? 0 : span
			l.vel = l.span ? (src - l.raw) / span : 0
			l.raw = l.src = src; l.seen = seen
		} else if (l.vel && (now - l.seen > l.span * 1.5 || Math.abs(l.vel) * (now - l.seen - l.span) > 60)) {
			// It rests where that line took the deck: half a sample past the newest one, and 60 ms of track
			// at most (what a scratch at 3.5x runs on; a whip stopped dead ran on 350 ms and came back).
			l.src += Math.max(-60, Math.min(60, l.vel * l.span * 0.5)); l.vel = l.span = 0
		}
	}
	function scShadowScratchRelease(d, at) {
		if (!at || !at.scratch) return
		const tc = root.scTr("/Engine/Deck" + d + "/ExternalScratchWheelTouch")
		const en = root.scTr("/Engine/Deck" + d + "/ExternalScratchWheelScratchEnable")
		if (tc && at.scratchTouch !== undefined && !!tc.state !== at.scratchTouch) tc.state = at.scratchTouch
		if (en && at.scratchEnable !== undefined && !!en.state !== at.scratchEnable) en.state = at.scratchEnable
		at.scratch = false; at.scratchTouch = undefined; at.scratchEnable = undefined
		let active = false
		for (let n = 1; n <= 4; n++) if (scShadowAt[n] && scShadowAt[n].scratch) active = true
		if (!active) scShadowScratchTimer.stop()
		at.env = undefined; at.fine = undefined; at.over = 0; at.wide = false
	}
	// Asks Engine for the source's track on shadow deck d. Engine answers nothing,
	// so scShadowHolds reads back what the deck holds and asks again.
	function scShadowLoad(d, at, e, now) {
		scShadowScratchRelease(d, at)
		if (((scShadowEngineMask >> d) & 1) === 0) return
		// Lock Playing Deck refuses a load onto a playing deck, and no other track
		// may play under the source's name: stop first, and ask again soon.
		const ps = root.scTr("/Engine/Deck" + d + "/PlayState"), play = root.scTr("/Engine/Deck" + d + "/Play")
		const playing = !!(ps && ps.state)
		if (playing && play) play.state = false
		// Stock handles this URL like a file dropped on a deck: it leaves the browser.
		// A live peer is polled even when paused; the next poll carries its latest track.
		at.pendingLoad = root.scBrowserVisible() || root.dialogOpen
		if (at.pendingLoad) { at.ready = false; return }
		root.scTr("/Client/Librarian/AddToDatabaseAndLoadToDeck" + d).url = "file://" + encodeURI(e.path)
		at.loads = (at.loads || 0) + 1
		at.tries = (at.tries || 0) + 1
		at.askedAt = now
		at.loadUntil = now + 1200
		at.retryAt = now + (playing ? 1500 : Math.min(30000, 3000 << Math.min(at.tries - 1, 4)))
		at.held = false
		at.ready = false
		if (root.scShadowDebug) root.scShadowDbg({deck: d, act: "load", path: e.path, id: at.id, loads: at.loads, tries: at.tries, why: at.why || ""})
	}
	// Why Engine's track on shadow deck d is not the source's (e), "" when it is.
	// Engine changes a deck's track without us: Continue loads the next one when a
	// deck plays out, a load can be refused or fail, two quick loads can finish in
	// the other order. The file Engine names decides; when Engine names none or
	// another, the track's length does, then title and BPM together. A title or
	// BPM alone does not: Engine's analysis of a copy, a CDJ's rekordbox title and
	// half or double tempo differ on the same audio.
	function scShadowWrong(d, e) {
		const g = p => root.scTr("/Engine/Deck" + d + p) || scShadowEmptyObject
		if (!g("/Track/SongLoaded").state) return "empty"
		const nfc = v => v.normalize ? v.normalize("NFC") : v
		// Engine names the file by volume ("net://<id>/<volume>/<path>"): compare below the mount point.
		const parts = String(e.path).split("/").filter(v => v !== "")
		const tail = nfc("/" + parts.slice(Math.max(Math.min(2, parts.length - 1), parts.length - 3)).join("/"))
		const name = g("/Track/TrackNetworkPath").string || g("/Track/TrackUri").string || ""
		let plain = name
		try { plain = decodeURIComponent(name) } catch (err) {}
		const file = name === "" ? 0 : nfc(name).endsWith(tail) || nfc(plain).endsWith(tail) ? 1 : -1
		if (file > 0) return ""
		const sr = g("/Track/SampleRate").value, len = g("/Track/TrackLength").unnormalized
		const length = e.durationMs > 0 && sr > 0 && len > 0 ? (Math.abs(len / sr * 1000 - e.durationMs) <= 2000 ? 1 : -1) : 0
		const heldTitle = g("/Track/SongName").string || g("/Track/TrackName").string || ""
		const title = e.title && heldTitle ? (e.title === heldTitle ? 1 : -1) : 0
		const ob = g("/OriginalBPM").unnormalized
		const ratio = e.bpm > 0 && ob > 0 ? e.bpm / ob : 0
		const bpm = ratio > 0 ? ([1, 2, 0.5].some(k => Math.abs(ratio / k - 1) <= 0.03) ? 1 : -1) : 0
		if (length < 0) return "length"
		// Another name: the same audio only when the length agrees and the title does not differ.
		if (file < 0 && !(length > 0 && title >= 0)) return "file"
		if (title < 0 && bpm < 0) return "title"
		return ""
	}
	// True once Engine holds the source's track on shadow deck d; only then is the
	// deck steered. Checked again when the track's length changes and every second
	// (strings), so a track Engine swapped in later is found and loaded again.
	function scShadowHolds(d, at, e, now) {
		if (((scShadowEngineMask >> d) & 1) === 0 || now < at.loadUntil) return false
		const len = (root.scTr("/Engine/Deck" + d + "/Track/TrackLength") || scShadowEmptyObject).unnormalized
		if (at.held && len === at.len && now - at.heldAt < 1000) return true
		// Engine is still loading (a long file, a slow drive): asking again would start it over.
		if ((root.scTr("/Engine/Deck" + d + "/Track/SongLoading") || scShadowEmptyObject).state && now - at.askedAt < 60000) {
			at.ready = false
			return false
		}
		const why = root.scShadowWrong(d, e)
		if (why === "") {
			at.held = true; at.heldAt = now; at.len = len; at.tries = 0; at.why = ""
			// The other unit's Instant Double leaves a copy out: stock InstantDoubleBlocked, which its
			// Engine reads over Link. Engine clears it at every load, so it is set again while held.
			const blocked = root.scTr("/Engine/Deck" + d + "/Track/InstantDoubleBlocked")
			if (blocked && !blocked.state) blocked.state = true
			return true
		}
		const ps = root.scTr("/Engine/Deck" + d + "/PlayState"), play = root.scTr("/Engine/Deck" + d + "/Play")
		if (why !== "empty" && ps && ps.state && play) play.state = false
		// It was ours until now (Engine swapped it): load at once. Else Engine may
		// still be loading: ask again after 3, 6, 12, 24, then every 30 s.
		if (at.held || now >= at.retryAt) {
			at.why = why
			root.scShadowLoad(d, at, e, now)
		}
		at.ready = false
		return false
	}
	// Continue (Engine's AutoPlay) loads and plays the next track when a deck plays
	// out, on a shadow deck too; a seek to the source's end position then ended
	// that one as well, and so on through the list. With Continue on, a shadow
	// deck stops 700 ms short of its end. True while it is parked there.
	function scShadowEndGap() {
		const p = root.scTr("/Client/Preferences/Profile/Application/AutoPlay")
		return p && p.state ? 700 : 0
	}
	function scShadowEnd(d, at, e, now) {
		const gap = root.scShadowEndGap()
		if (!gap) return false
		const g = p => root.scTr("/Engine/Deck" + d + p) || scShadowEmptyObject
		const sr = g("/Track/SampleRate").value, len = g("/Track/TrackLength").unnormalized
		if (!(sr > 0 && len > 0)) return false
		const endMs = len / sr * 1000 - gap
		const target = e.positionMs + (e.playing && e.at ? Math.max(0, now - e.at) * scShadowRate(e) : 0)
		const posMs = g("/Track/TrackPosition").unnormalized / sr * 1000
		const local = !!g("/PlayState").state
		if (target < endMs && !(local && posMs >= endMs)) return false
		if (local) g("/Play").state = false
		if (target < endMs) return false // ran ahead of the source: stopped, and scShadowApply lines it up again
		if (Math.abs(posMs - endMs) > 50 && now - at.seekAt >= 200) root.scShadowSeek(d, at, endMs)
		return true
	}
	// The shadow deck's fader at pitch percent, in the source's SpeedRange (want:
	// one of Engine's own entries) so the header reads the same. No range sent (a
	// CDJ) or a pitch beyond it: the range (8 % by default) is widened first, or
	// +11.1 % (a synced 126 BPM track at 140) stuck at +8 %.
	function scShadowSpeed(d, pitch, want) {
		if (((scShadowEngineMask >> d) & 1) === 0) return
		const pRange = root.scTr("/Engine/Deck" + d + "/SpeedRange"), pSpeed = root.scTr("/Engine/Deck" + d + "/Speed")
		if (!pRange || !pSpeed) return
		let range = parseFloat(pRange.string) || 8
		if (pRange.entries) {
			let i = want > 0 && Math.abs(pitch) <= want ? pRange.entries.findIndex(v => parseFloat(v) === want) : -1
			if (i < 0 && Math.abs(pitch) > range - 0.2) {
				i = pRange.entries.findIndex(v => parseFloat(v) >= Math.abs(pitch) + 0.2)
				if (i < 0) i = pRange.entries.length - 1
			}
			if (i >= 0 && parseFloat(pRange.entries[i]) !== range) {
				pRange.index = i
				range = parseFloat(pRange.string) || range
			}
		}
		const speed = Math.max(0, Math.min(1, 0.5 + pitch / (2 * range)))
		if (Math.abs(pSpeed.value - speed) * 2 * range > 0.002) pSpeed.value = speed
	}
	// Debug telemetry (debug_telemetry=1 or /tmp/enginex-debug, told by GET /shadow):
	// the receiver's decisions, posted in batches to Go's ring and log.
	property bool scShadowDebug: false
	property var scShadowDbgBuf: []
	property real scShadowDbgAt: 0
	function scShadowDbg(o) {
		o.t = Date.now()
		if (scShadowDbgBuf.length < 400) scShadowDbgBuf.push(o)
	}
	function scShadowDbgFlush(now) {
		if (!scShadowDbgBuf.length || now - scShadowDbgAt < 500) return
		scShadowDbgAt = now
		const x = new XMLHttpRequest()
		x.open("POST", "http://127.0.0.1:8080/v1/enginex/debug/shadow")
		x.send(JSON.stringify(scShadowDbgBuf))
		scShadowDbgBuf = []
	}
	// Performance telemetry (step 2, active only when debug_telemetry=1 or /tmp/enginex-debug).
	readonly property var scPerfPropRefs: [
		Planck.createProperty("EngineXPerfDebug", false, 1),
		Planck.createProperty("EngineXLayerPress", 0.0, 0)]
	property bool scPerfGridShift: false
	property int scPerfGridMut: 0
	function scSyncPerfDebug() {
		const p = root.scTr("/GUI/Scripted/EngineXPerfDebug")
		if (p) p.state = !!scShadowDebug
		if (!scShadowDebug) { scPerfGridShift = false; scPerfGridMut = 0 }
	}
	Connections {
		target: root
		function onScShadowDebugChanged() { root.scSyncPerfDebug() }
	}
	function scPerfEmit(line, obj) {
		if (!root.scShadowDebug) return ""
		const out = String(line).slice(0, 110)
		console.warn(out)
		if (root.scShadowDbg && obj) {
			root.scShadowDbg(obj)
			if (!root.scFourDeckOn && root.scShadowDbgFlush) root.scShadowDbgFlush(Date.now())
		}
		return out
	}
	function scPerfPressAge(now, norm) {
		if (!(norm > 0 && norm <= 1)) return -1
		const t0 = Math.round(norm * 60000)
		const age = ((Math.floor(now) % 60000) - t0 + 60000) % 60000
		return age < 5000 ? age : -1
	}
	function scPerfCopyCount() {
		let n = 0
		const m = root.scShadowEngineMask || 0
		for (let d = 1; d <= 4; d++) {
			if ((m >> d) & 1) n++
			else if (root.scShadowVisible && root.scShadowVisible(d)) n++
		}
		return n
	}
	function scPerfLayerLine(ev) {
		return ("EngineX perf layer side=" + ev.side + " " + ev.from + "->" + ev.to
			+ " ms=" + ev.ms + " set=" + ev.set + " src=" + ev.src
			+ " d4=" + (ev.d4 ? 1 : 0) + " copy=" + ev.copy
			+ " pads=" + (ev.pads ? 1 : 0) + " prx=" + (ev.prx ? 1 : 0)).slice(0, 110)
	}
	function scPerfGridLine(ev) {
		return ("EngineX perf grid d=" + ev.d + " act=" + ev.act
			+ " max=" + ev.max + " o33=" + ev.o33 + " fps=" + ev.fps
			+ " bg=" + (ev.bg ? 1 : 0) + " d4=" + (ev.d4 ? 1 : 0)
			+ " copy=" + ev.copy + " j=" + ev.j).slice(0, 110)
	}
	// The source's hot cues and CUE point (track samples), set through Engine's
	// own deck properties: Engine shows them on the waveform, the overview and
	// the pads, and stores them itself. Nothing else may write its m.db (it
	// holds it with an exclusive lock and its own page cache; a write broke it).
	function scShadowCues(d, at, e, now) {
		if (((scShadowEngineMask >> d) & 1) === 0) return
		if (!Array.isArray(e.cues)) return // a CDJ: no cues sent
		const sig = JSON.stringify(e.cues) + "/" + e.cuePos
		if (sig === at.cueSig && (at.cuePasses || 0) >= 2) return
		if (now < (at.cueAt || 0) + (sig === at.cueSig ? 1200 : 250)) return
		at.cueAt = now
		at.cuePasses = sig === at.cueSig ? (at.cuePasses || 0) + 1 : 1
		at.cueSig = sig
		const t = p => root.scTr("/Engine/Deck" + d + "/Track/" + p)
		const want = {}
		for (const c of e.cues)
			if (c && c.i >= 1 && c.i <= 8 && isFinite(c.p) && c.p >= 0) want[c.i] = c
		for (let i = 1; i <= 8; i++) {
			const q = "QuickCue" + i, w = want[i], has = !!t(q + "Exists").state
			if (!w) {
				if (has) scPress("/Engine/Deck" + d + "/Track/DeleteQuickCue" + i)
				continue
			}
			if (!has || Math.abs(t(q + "Position").value - w.p) > 0.5) t(q + "SetPosition").value = w.p
			const n = String(w.n || "").slice(0, 64)
			if (t(q + "Name").string !== n) t(q + "Name").string = n
			if (/^#[0-9a-f]{6,8}$/i.test(w.c || "") && String(t(q + "Color").color) !== w.c) t(q + "Color").color = w.c
		}
		if (isFinite(e.cuePos) && e.cuePos >= 0 && Math.abs(t("CuePosition").value - e.cuePos) > 0.5) t("CuePosition").value = e.cuePos
	}
	// The shadow deck's grid is Engine's own analysis of the copy. A whole beat
	// off (another downbeat) is fixed with Engine's OffsetPhase buttons, one
	// press per check: Forward moves BeatNumber back by one (measured on a
	// JP07). Part of a beat has no control short of the on-screen grid editor.
	function scShadowBeat(d, at, e, drift, now) {
		if (((scShadowEngineMask >> d) & 1) === 0) return
		if ((at.beatTries || 0) >= 4 || !(e.bpm > 0) || e.beat === undefined || Math.abs(drift) > 15 || now < (at.beatAt || 0)) return
		const local = (root.scTr("/Engine/Deck" + d + "/BeatNumber") || {}).unnormalized
		// Before the first grid marker BeatNumber is below 0: no bar phase there. A CUE set in a
		// rekordbox intro shifted the copy by a beat off the main deck, or spent this one calibration.
		if (!(e.beat >= 0) || !(local >= 0)) return
		const k = ((Math.round(e.beat - local) % 4) + 4) % 4
		const step = k === 3 ? -1 : k
		if (!step) {
			at.beatTries = 4
			return
		}
		scPress("/Engine/Deck" + d + "/Track/OffsetPhase" + (step > 0 ? "Backward" : "Forward"))
		at.beatTries = (at.beatTries || 0) + 1
		at.beatAt = now + 600
	}
	function scShadowSeek(d, at, ms) {
		at.landing = undefined
		if (((scShadowEngineMask >> d) & 1) === 0) return
		const g = p => root.scTr("/Engine/Deck" + d + p)
		const sr = g("/Track/SampleRate").value, len = g("/Track/TrackLength").unnormalized
		if (!(sr > 0 && len > 0)) return
		const lenMs = len / sr * 1000
		const target = Math.max(0, Math.min(ms, lenMs - root.scShadowEndGap()))
		g("/Track/SetSongPosition").value = target / lenMs
		at.seekAt = Date.now()
		at.env = undefined
		return target
	}
	// Stock's own mirror of the other player's playheads. Its Engine's BeatInfo stream, which
	// stock switches on for Instant Doubles between players, puts each of its decks' positions
	// (track samples, -1 until it runs) into /Engine/BeatInfoSenderControl/<its id>/
	// PositionInSamples<N> every third audio block: 34.8 ms on a JP07, exact through a scratch
	// and ~40 ms ahead of our own update (measured between two JP07). It starts 140 ms after the
	// switch, so it stays on while a deck of that player is held (under 1 % of EMain), checked
	// once a second: Engine switches it off itself when that player goes away and comes back.
	// at.mirror is the player this slot keeps it on for: it outlives the slot's next load, which
	// is not held yet when that player goes away.
	// No RemoteState/Register, whose subscription blocked the Librarian when the player went off.
	function scShadowMirror(d, at, now) {
		if (at.mirror === at.link && now - (at.mirrorAt || 0) < 1000) return
		if (at.mirror !== at.link) scShadowMirrorOff(d, at.mirror) // the slot went to another player's track
		at.mirror = at.link; at.mirrorAt = now
		const on = at.link ? root.scTr("/Engine/BeatInfoSenderControl/" + at.link + "/Enabled") : null
		if (on && !on.state) on.state = true
	}
	// Off again, once no other slot keeps that player's mirror.
	function scShadowMirrorOff(d, link) {
		if (!link) return
		for (const n in scShadowAt) if (Number(n) !== d && scShadowAt[n].mirror === link) return
		const on = root.scTr("/Engine/BeatInfoSenderControl/" + link + "/Enabled")
		if (on && on.state) on.state = false
	}
	// Engine Link already mirrors the other Engine's properties here, within a
	// few ms of that Engine changing them (measured: our own update arrives
	// 60-130 ms later, two GUI-thread XHR hops). So play/stop and the CUE LED
	// come from Engine Link; positions, jumps and pitch still from our updates.
	// Register takes one path per event-loop turn: one path per update.
	property var scShadowLinks: ({})
	function scShadowLink(d, uuid) {
		if (((scShadowEngineMask >> d) & 1) === 0) return
		const k = uuid + d, n = scShadowLinks[k] || 0
		const paths = ["/Engine/Deck" + d + "/PlayState", "/Engine/Deck" + d + "/Track/CueLEDState"]
		if (n >= paths.length) return
		const reg = Planck.getProperty("/RemoteState/" + uuid + "/Register")
		if (!reg || !reg.translator) return
		reg.translator.string = paths[n]
		const p = Planck.getProperty("/RemoteState/" + uuid + "/RemoteProperties" + paths[n])
		if (!p || !p.translator) return
		scShadowLinks[k] = n + 1
		const kind = n ? "cue" : "play"
		p.translator.stringChanged.connect(() => root.scShadowLinkEdge(d, uuid, kind, p.translator.string))
	}
	function scShadowLinkEdge(d, uuid, kind, json) {
		if (((scShadowEngineMask >> d) & 1) === 0) return
		const at = scShadowAt[d]
		if (!at || !at.ready || at.link !== uuid) return
		let on
		try { on = !!JSON.parse(json).state } catch (err) { return }
		const g = p => root.scTr("/Engine/Deck" + d + p)
		const now = Date.now()
		const local = !!g("/PlayState").state
		if (kind === "cue") {
			at.linkCueOff = on ? 0 : now
			if (!on && at.preview && local) { // CUE released after a preview
				g("/Play").state = false
				if (at.pausedAt !== undefined) scShadowSeek(d, at, at.pausedAt)
				at.target = at.pausedAt
				at.check = now + 60
				at.preview = false
				at.cmd = false
				at.cmdUntil = now + 250
			}
			return
		}
		at.linkAt = now
		at.linkPS = on
		if (on === local) return
		g("/Play").state = on
		at.cmd = on
		at.cmdUntil = now + 250
		at.target = null // the next update says where it stopped
	}
	function scRestartCall(query) {
		const prompt = PlanckGUI.views.prompts.post({
			type: Prompt.Warning,
			message: root.scT("Restart Engine to apply? Playback will stop."),
			options: Prompt.Cancel | Prompt.Ok
		})
		prompt.finished.connect(function(r) {
			if (r === Prompt.AcceptRole) scCall(query, function(reply, drained) {
				if (drained === false || (typeof scUiPending !== "undefined" && scUiPending > 0) || (typeof root !== "undefined" && root && root.scBtSending)) {
					if (typeof root !== "undefined" && root) root.scRestartPending = true
					return
				}
				if (typeof root !== "undefined" && root) root.scRestartPending = false
				Planck.quit(QuitReasons.AnalyticsChange, false)
			})
		})
	}
	property string scUpdateRepo: "Cd1s/EngineX-OS"
	// #79: only GET /v1/enginex/ui (loopback) carries these; shown in Settings -> About.
	property string scConsoleUrl: ""
	property string scAccessCode: ""
	property bool scRemoteAccess: false
	property string scRemoteAccessStatus: "stopped"
	property string scRemoteAccessUrl: ""
	property string scRemoteAccessError: ""
	property int scTunnelPending: 0
	property bool scTunnelSending: false
	property var scTunnelQueued: null
	property real scTunnelSendingAt: 0
	property int scTunnelSendToken: 0
	property var scTunnelSendXhr: null
	property int scTunnelWriteSeq: 0
	function scTunnelApply(v) {
		if (!v) return
		scRemoteAccess = !!v.enabled
		scRemoteAccessStatus = String(v.status || "stopped")
		scRemoteAccessUrl = String(v.publicUrl || "")
		scRemoteAccessError = String(v.error || "")
	}
	function scTunnelSend(next) {
		scTunnelSending = true
		scTunnelSendingAt = Date.now()
		const token = ++scTunnelSendToken
		const x = new XMLHttpRequest()
		scTunnelSendXhr = x
		x.open("POST", "http://127.0.0.1:8080/v1/enginex/tunnel")
		if (typeof x.setRequestHeader === "function") {
			x.setRequestHeader("Content-Type", "application/json")
			const cid = typeof scClientId !== "undefined" && scClientId ? scClientId : ""
			const seq = typeof scTunnelWriteSeq !== "undefined" ? ++scTunnelWriteSeq : 0
			if (cid && seq > 0) {
				x.setRequestHeader("X-UI-Client-Id", cid)
				x.setRequestHeader("X-UI-Write-Seq", String(seq))
			}
		}
		x.onreadystatechange = function() {
			if (x.readyState !== 4 || token !== scTunnelSendToken) return
			scTunnelSending = false
			scTunnelSendXhr = null
			if (scTunnelQueued !== null) {
				const queued = scTunnelQueued
				scTunnelQueued = null
				scTunnelSend(queued)
				return
			}
			scTunnelPending = 0
			if (typeof scUiWriteGen !== "undefined") scUiWriteGen++
			if (typeof scUiSyncPending === "function") scUiSyncPending()
			if (typeof root !== "undefined" && root && root.scScopeNeedRefresh && typeof scUiPending !== "undefined" && scUiPending === 0 && !scScopePending)
				root.scScopeNeedRefresh = false
			let v = null
			try {
				const parsed = JSON.parse(x.responseText)
				if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) v = parsed
			} catch (e) {}
			if (x.status === 200 && v) {
				root.scTunnelApply(v)
			} else if (v && v.error) {
				root.scRemoteAccessStatus = "error"; root.scRemoteAccessError = String(v.error)
			}
			if (typeof root !== "undefined" && root && root.scRestartPending) {
				if ((typeof scUiPending === "undefined" || scUiPending === 0) && !root.scBtSending) {
					root.scRestartPending = false
					if (typeof Planck !== "undefined" && Planck && typeof Planck.quit === "function")
						Planck.quit(QuitReasons.AnalyticsChange, false)
				}
				return
			}
			scUiDigest = ""
			root.scCall("")
		}
		x.send(JSON.stringify({enabled: !!next}))
	}
	function scTunnelToggle(next) {
		const want = !!next
		scRemoteAccess = want
		scRemoteAccessStatus = want ? "starting" : "stopped"
		scRemoteAccessError = ""
		if (typeof scUiWriteGen !== "undefined") scUiWriteGen++
		scTunnelPending = 1
		if (typeof scUiSyncPending === "function") scUiSyncPending()
		if (scTunnelSending && Date.now() - scTunnelSendingAt < 15000) {
			scTunnelQueued = want
			return
		}
		if (scTunnelSending) {
			scTunnelSendToken++
			if (scTunnelSendXhr) { try { scTunnelSendXhr.abort() } catch (e) {} }
			scTunnelSendXhr = null
			scTunnelSending = false
		}
		scTunnelQueued = null
		scTunnelSend(want)
	}
	function scTunnelHost(u) {
		return String(u || "").split("://").pop().split("/")[0]
	}
	function scRemoteAccessLine() {
		if (!scRemoteAccess && scRemoteAccessStatus !== "error") return root.scT("Off")
		if (scRemoteAccessStatus === "running") {
			const host = scTunnelHost(scRemoteAccessUrl)
			return host ? root.scT("On") + " · " + host : root.scT("On")
		}
		if (scRemoteAccessStatus === "installing" || scRemoteAccessStatus === "starting")
			return root.scT("Starting…")
		if (scRemoteAccessStatus === "error")
			return scRemoteAccessError ? scRemoteAccessError : root.scT("Error")
		return scRemoteAccess ? root.scT("Starting…") : root.scT("Off")
	}
	// #148: home enginex-stemsd / remote Stems status from stems-lan.json.
	property var scLanStemsInfo: null
	property string scLanStems: ""
	function scLanStemsLine(st, lang) {
		void lang
		const host = st && st.online ? String(st.hostname || st.endpoint || "") : ""
		if (!host) return scT("On-deck stems (basic quality). For high-quality stems, run the EngineX Stems service on a computer on the same network.")
		const sp = scLang === "zh-Hans" || scLang === "zh-Hant" ? "" : " "
		// #238: only the neural model is worth leaving the deck for. A service without it
		// offers hpss (so did every service that does not name its backend), and
		// stems-processor then separates on the deck: the line says which one is used.
		if (st.backend === "htdemucs") return scT("High-quality stems:") + sp + host + " (htdemucs)"
		return scT("On-deck stems (basic quality): %1 only offers hpss, which is not used.").replace("%1", () => host) + sp + scT("For high-quality stems, that computer needs the htdemucs model.")
	}
	property string scUpdateText: ""
	property bool scBroadcastOn: false
	property bool scUpfaderEcho: false
	readonly property bool scHasCrossfaderReverse: @STOCK_FADER_REVERSE@ && scHasMixer && scBoard !== "RMZ2"
	readonly property var scCrossfaderReverse: scHasCrossfaderReverse ? scTr("/Engine/Mixer/CrossfaderReverse") : null
	readonly property var scCrossfaderPosition: scCrossfaderReverse ? scTr("/Engine/Mixer/CrossfaderPosition") : null
	function scSetCrossfaderReverse(on) {
		const reverse = scCrossfaderReverse, position = scCrossfaderPosition
		if (!reverse || typeof reverse.state !== "boolean" || reverse.state === on
			|| !position || typeof position.unnormalized !== "number") return false
		reverse.state = on
		// Engine updates the gains on a position write, even with the fader at rest.
		position.unnormalized = position.unnormalized
		return true
	}
	property string scLastBroadcastTrack: ""
	property bool scDualColumn: false
	property bool scTracklistWaveform: true
	property bool scCueCountdown: true
	property bool scDriveProtect: true
	property int scBpmDecimals: 2
	property int scSyncGuardPct: 0
	property bool scSwapLoopOrder: false
	property bool scReverseJogLeft: false
	property bool scReverseJogRight: false
	property bool scReverseJogSynced: false
	readonly property var scReverseJogProps: [
		Planck.createProperty("EngineXJogInvertLeft", false, 1),
		Planck.createProperty("EngineXJogInvertRight", false, 1),
		Planck.createProperty("EngineXJogInvertReady", false, 1)]
	readonly property var scReverseJogLeftProp: scReverseJogProps && Planck.getProperty("/GUI/Scripted/EngineXJogInvertLeft")
	readonly property var scReverseJogRightProp: scReverseJogProps && Planck.getProperty("/GUI/Scripted/EngineXJogInvertRight")
	readonly property var scReverseJogReadyProp: scReverseJogProps && Planck.getProperty("/GUI/Scripted/EngineXJogInvertReady")
	function scSyncReverseJog(ready) {
		const pL = scReverseJogLeftProp && scReverseJogLeftProp.translator ? scReverseJogLeftProp : Planck.getProperty("/GUI/Scripted/EngineXJogInvertLeft")
		const pR = scReverseJogRightProp && scReverseJogRightProp.translator ? scReverseJogRightProp : Planck.getProperty("/GUI/Scripted/EngineXJogInvertRight")
		const pReady = scReverseJogReadyProp && scReverseJogReadyProp.translator ? scReverseJogReadyProp : Planck.getProperty("/GUI/Scripted/EngineXJogInvertReady")
		if (!(pL && pL.translator && pR && pR.translator)) {
			scReverseJogSynced = false
			return
		}
		pL.translator.state = scHasJogWheel && scReverseJogLeft
		pR.translator.state = scHasJogWheel && scReverseJogRight
		if (ready && pReady && pReady.translator) {
			pReady.translator.state = true
			scReverseJogSynced = true
		} else {
			scReverseJogSynced = false
		}
	}
	Timer {
		interval: 250; running: root.scUiLoaded && !root.scReverseJogSynced; repeat: true
		onTriggered: root.scSyncReverseJog(true)
	}
	readonly property var scPerfLibPropRef: Planck.createProperty("EngineXPerfLibVisible", false, 1)
	readonly property var scPerfLibStateProp: scPerfLibPropRef && Planck.getProperty("/GUI/Scripted/EngineXPerfLibVisible")
	readonly property var scPerfViewCtrl: typeof PlanckGUI !== "undefined" && PlanckGUI && PlanckGUI.views ? PlanckGUI.views.performanceViewController : null
	readonly property bool scPerfLibShown: !!(scPerfViewCtrl && scPerfViewCtrl.visible && scPerfViewCtrl.libraryView && scPerfViewCtrl.libraryView.visible)
	property bool scPerfLibSynced: false
	function scSyncPerfLib() {
		const p = scPerfLibStateProp && scPerfLibStateProp.translator ? scPerfLibStateProp : Planck.getProperty("/GUI/Scripted/EngineXPerfLibVisible")
		if (!p || !p.translator) { scPerfLibSynced = false; return }
		p.translator.state = scPerfLibShown
		scPerfLibSynced = true
	}
	onScPerfLibShownChanged: scSyncPerfLib()
	Timer {
		interval: 250; running: !root.scPerfLibSynced; repeat: true; triggeredOnStart: true
		onTriggered: root.scSyncPerfLib()
	}
	property int scLedBrightness: 100
	property int scUIScale: 100
	property bool scStemsEqMode: false
	property bool scStemsEqApplied: false
	property bool scStemsEqWatched: false
	function scSyncStemsEqChannel(ch) {
		if (!scHasStemsEq || !scStemsEqMode) return
		const st = root.scTr("/Engine/Deck" + ch + "/Track/Stemmed")
		if (!st || !st.state) return
		const m = root.scTr("/Engine/Mixer/Channel" + ch + "/ChannelStrip/Mode")
		if (m && m.index !== 1) m.index = 1
	}
	function scWatchStemsEq() {
		if (scStemsEqWatched) return
		scStemsEqWatched = true
		for (let ch = 1; ch <= 4; ch++) {
			const c = ch
			const st = root.scTr("/Engine/Deck" + c + "/Track/Stemmed")
			if (st && st.stateChanged) st.stateChanged.connect(() => root.scSyncStemsEqChannel(c))
			const ld = root.scTr("/Engine/Deck" + c + "/Track/SongLoaded")
			if (ld && ld.stateChanged) ld.stateChanged.connect(() => { if (ld.state) root.scSyncStemsEqChannel(c) })
			root.scSyncStemsEqChannel(c)
		}
	}
	onScHasStemsEqChanged: {
		if (!scHasStemsEq && scStemsEqApplied) {
			scStemsEqApplied = false
			for (let ch = 1; ch <= 4; ch++) {
				const m = root.scTr("/Engine/Mixer/Channel" + ch + "/ChannelStrip/Mode")
				if (m) m.index = 0
			}
		}
	}
	onScStemsEqModeChanged: {
		if (!scHasStemsEq || (!scUiLoaded && !scStemsEqMode)) return
		scStemsEqApplied = true
		for (let ch = 1; ch <= 4; ch++) {
			const m = root.scTr("/Engine/Mixer/Channel" + ch + "/ChannelStrip/Mode")
			if (m) m.index = scStemsEqMode ? 1 : 0
		}
	}
	property bool scBeatJumpPads: false
	// Beat Jump pad mode (Shift + LOOP on every non-Mixstream board) reads this setting in the controller engine from
	// /GUI/Scripted/EngineXBeatJumpPads (0.5 Off, 1 On; 0 until the settings are loaded): a change is instant there.
	property bool scBeatJumpPadsSynced: false
	readonly property var scBeatJumpPadsPropRef: !scIsMixstream && Planck.createProperty("EngineXBeatJumpPads", 0.0, 0)
	readonly property var scBeatJumpPadsProp: scBeatJumpPadsPropRef && Planck.getProperty("/GUI/Scripted/EngineXBeatJumpPads")
	function scSyncBeatJumpPads() {
		if (scIsMixstream) return
		const p = scBeatJumpPadsProp && scBeatJumpPadsProp.translator ? scBeatJumpPadsProp : Planck.getProperty("/GUI/Scripted/EngineXBeatJumpPads")
		if (!p || !p.translator || !scUiLoaded) { scBeatJumpPadsSynced = false; return }
		p.translator.value = scBeatJumpPads ? 1.0 : 0.5
		scBeatJumpPadsSynced = true
	}
	Timer {
		interval: 250; running: !root.scIsMixstream && root.scUiLoaded && !root.scBeatJumpPadsSynced; repeat: true; triggeredOnStart: true
		onTriggered: root.scSyncBeatJumpPads()
	}
	// Root keeps its one onScBeatJumpPadsChanged handler (views); a second one on root does not compile.
	Connections {
		target: root
		function onScBeatJumpPadsChanged() { root.scSyncBeatJumpPads() }
	}
	property bool scPitchBendBeatJump: false
	property bool scRestoreBpmOnUnsync: false
	// #289: the controller engine reads the setting from /GUI/Scripted/EngineXRestoreBpm (its
	// centre LED), written here on every change: instant, no poll field.
	property bool scRestoreBpmSynced: false
	readonly property var scRestoreBpmPropRef: Planck.createProperty("EngineXRestoreBpm", false, 1)
	readonly property var scRestoreBpmProp: scRestoreBpmPropRef && Planck.getProperty("/GUI/Scripted/EngineXRestoreBpm")
	function scSyncRestoreBpm() {
		const p = scRestoreBpmProp && scRestoreBpmProp.translator ? scRestoreBpmProp : Planck.getProperty("/GUI/Scripted/EngineXRestoreBpm")
		if (!p || !p.translator) { scRestoreBpmSynced = false; return }
		p.translator.state = scRestoreBpmOnUnsync
		scRestoreBpmSynced = true
	}
	onScRestoreBpmOnUnsyncChanged: scSyncRestoreBpm()
	Timer {
		interval: 250; running: !root.scRestoreBpmSynced; repeat: true; triggeredOnStart: true
		onTriggered: root.scSyncRestoreBpm()
	}
	property bool scBpmDecimalsSynced: false
	readonly property var scBpmDecimalsPropRef: Planck.createProperty("EngineXBpmDecimals", 0.0, 0)
	readonly property var scBpmDecimalsProp: scBpmDecimalsPropRef && Planck.getProperty("/GUI/Scripted/EngineXBpmDecimals")
	function scSyncBpmDecimals() {
		const p = scBpmDecimalsProp && scBpmDecimalsProp.translator ? scBpmDecimalsProp : Planck.getProperty("/GUI/Scripted/EngineXBpmDecimals")
		if (!p || !p.translator || !scUiLoaded) { scBpmDecimalsSynced = false; return }
		p.translator.value = scBpmDecimals === 2 ? 1.0 : 0.5
		scBpmDecimalsSynced = true
	}
	onScBpmDecimalsChanged: scSyncBpmDecimals()
	Timer {
		interval: 250; running: root.scUiLoaded && !root.scBpmDecimalsSynced; repeat: true; triggeredOnStart: true
		onTriggered: root.scSyncBpmDecimals()
	}
	// #325: the controller engine reads Pad LED Brightness from /GUI/Scripted/EngineXPadBrightness (its 500 ms
	// timer), so the pads follow the picker within a fraction of a second, not after its 10 s HTTP poll. The level
	// is published 200 ms after the last change (restarted by each pick): the hook's 80 ms settings poll must hold
	// the level before the controller resends the LEDs, or that resend would go out at the old one. 0 = not yet.
	property int scLedBrightnessSaved: 0
	property bool scPadBrightnessSynced: false
	readonly property var scPadBrightnessPropRef: Planck.createProperty("EngineXPadBrightness", 0.0, 0)
	readonly property var scPadBrightnessProp: scPadBrightnessPropRef && Planck.getProperty("/GUI/Scripted/EngineXPadBrightness")
	function scSyncPadBrightness() {
		const p = scPadBrightnessProp && scPadBrightnessProp.translator ? scPadBrightnessProp : Planck.getProperty("/GUI/Scripted/EngineXPadBrightness")
		if (!p || !p.translator || !scUiLoaded) { scPadBrightnessSynced = false; return }
		const saved = typeof scLedBrightnessSaved !== "undefined" && scLedBrightnessSaved > 0 ? scLedBrightnessSaved : scLedBrightness
		p.translator.value = Math.max(20, Math.min(100, saved)) / 100
		scPadBrightnessSynced = true
	}
	onScLedBrightnessChanged: scPadBrightnessDelay.restart()
	onScLedBrightnessSavedChanged: scPadBrightnessDelay.restart()
	Timer {
		id: scPadBrightnessDelay
		interval: 200; repeat: false
		onTriggered: root.scSyncPadBrightness()
	}
	Timer {
		interval: 250; running: root.scUiLoaded && !root.scPadBrightnessSynced; repeat: true; triggeredOnStart: true
		onTriggered: root.scSyncPadBrightness()
	}
	property var scMixstreamFx: ["Echo", "Flanger", "Delay", "Phaser"]
	property bool scMixstreamSweepOpen: false
	property bool scMixstreamFxOpen: false
	property string scDeckBarAction: "slip"
	property bool scRollHideTriplets: false
	property var scPadModeSlots: ["Default", "Default", "Default", "Default"]
	readonly property var scMixstreamFxAll: ["Echo", "Echo Out", "Swell Verb", "Delay", "Flanger", "Phaser", "Hold Echo", "Ping Pong", "Recycler", "Roll", "Stutter Out", "Riser", "Pitch Down", "Scale Down", "Reverb", "LFO Verb", "Reverb Drop", "Reverse Verb", "Reverb Rise", "Flanger (-)", "Flex Gate", "BeatBreak", "LFO Filter", "Backspin", "Brake", "Crush"]
	readonly property var scPadModeSlotAll: ["Default", "CUES", "LOOPS", "AUTO", "ROLL", "SLICER", "FIXED", "SAMPLER", "STEMS", "BEAT_JUMP"]
	property bool scMixstreamFxSynced: false
	readonly property var scMixstreamFxSlotPropRefs: [0, 1, 2, 3].map(i => Planck.createProperty("EngineXMixstreamFxSlot" + i, 0.0, 0))
	readonly property var scMixstreamFxActiveSlotPropRef: Planck.createProperty("EngineXMixstreamFxActiveSlot", 0.125, 0)
	function scSyncMixstreamFxSlots() {
		if (!scUiLoaded) { scMixstreamFxSynced = false; return }
		const cur = Array.isArray(scMixstreamFx) && scMixstreamFx.length === 4 ? scMixstreamFx : ["Echo", "Flanger", "Delay", "Phaser"]
		let ok = true
		for (let i = 0; i < 4; i++) {
			const p = Planck.getProperty("/GUI/Scripted/EngineXMixstreamFxSlot" + i)
			if (!p || !p.translator) { ok = false; continue }
			const idx = scMixstreamFxAll.indexOf(cur[i])
			if (idx >= 0) p.translator.value = (idx + 1) / 32.0
		}
		scMixstreamFxSynced = ok
	}
	onScMixstreamFxChanged: scSyncMixstreamFxSlots()
	Timer {
		interval: 250; running: root.scUiLoaded && !root.scMixstreamFxSynced; repeat: true; triggeredOnStart: true
		onTriggered: root.scSyncMixstreamFxSlots()
	}
	property bool scPadModeSlotsSynced: false
	readonly property var scPadModeSlotPropRefs: [0, 1, 2, 3].map(i => Planck.createProperty("EngineXPadModeSlot" + i, 0.0, 0))
	function scSyncPadModeSlots() {
		if (!scUiLoaded) { scPadModeSlotsSynced = false; return }
		const cur = Array.isArray(scPadModeSlots) && scPadModeSlots.length === 4 ? scPadModeSlots : ["Default", "Default", "Default", "Default"]
		let ok = true
		for (let i = 0; i < 4; i++) {
			const p = Planck.getProperty("/GUI/Scripted/EngineXPadModeSlot" + i)
			if (!p || !p.translator) { ok = false; continue }
			const idx = scPadModeSlotAll.indexOf(cur[i])
			p.translator.value = ((idx >= 0 ? idx : 0) + 1) / 16.0
		}
		scPadModeSlotsSynced = ok
	}
	onScPadModeSlotsChanged: scSyncPadModeSlots()
	Timer {
		interval: 250; running: root.scUiLoaded && !root.scPadModeSlotsSynced; repeat: true; triggeredOnStart: true
		onTriggered: root.scSyncPadModeSlots()
	}
	property string scPioneerFx: "off"
	property string scColorFxSlot: "echo"
	property string scFxTimeMode: "beats"
	property int scFxTimeMs: 500
	property int scFxSelectTimeoutMs: 3000
	property int scFxKnobStep: 3
	property bool scFxSelectorAvailable: false
	property bool scColorFxAvailable: false
	property bool scFxMasterBypassed: false
	readonly property bool scHasPxDelay: scFxSelectorAvailable
	// Offers this model's release image to EngineX's online updater.
	property ListModel scUpdateModel: ListModel {}
	property bool scUpdating: false
	Timer {
		id: scUpdatePollTimer
		interval: 500
		repeat: true
		running: root.scUpdating
		onTriggered: root.scFetchUpdate(false)
	}
	function scConfirmPhono(layer, nextVal) {
		const prev = layer === "A" ? scPhonoA : scPhonoB
		const key = layer === "A" ? "phonoA" : "phonoB"
		if (nextVal === prev) return
		if (prev !== "line" && nextVal !== "line") {
			if (layer === "A") scPhonoA = nextVal
			else scPhonoB = nextVal
			root.scCall(key + "=" + nextVal)
			return
		}
		const toPhono = nextVal !== "line"
		const title = scT(toPhono ? "Enable PHONO Output" : "Switch to LINE Output")
		const message = scT(toPhono
			? "Connect RCA to mixer PHONO input with amplifier muted first; Safe Mode or stock firmware restores full 2 Vrms Line level!"
			: "Switch back to full 2 Vrms LINE level? Mute the amplifier or switch to a LINE input first so the mixer PHONO preamp is not overloaded!")
		const acceptText = scT(toPhono ? "Enable PHONO" : "Switch to Line")
		try {
			let p = PlanckGUI.views.prompts.post({
				id: "EngineXPhonoConfirm" + layer,
				type: Prompt.Warning,
				title: title,
				options: [
					{text: scT("Cancel"), role: Prompt.RejectRole},
					{text: acceptText, role: Prompt.AcceptRole}
				]
			})
			if (!p || !p.finished || typeof p.finished.connect !== "function")
				throw new Error("phono prompt unavailable")
			p.message = message
			p.finished.connect(function(role) {
				if (role === Prompt.AcceptRole) {
					if (layer === "A") scPhonoA = nextVal
					else scPhonoB = nextVal
					root.scCall(key + "=" + nextVal)
				} else {
					if (layer === "A") { scPhonoA = ""; scPhonoA = prev }
					else { scPhonoB = ""; scPhonoB = prev }
				}
			})
		} catch (e) {
			console.warn("EngineX: PHONO confirmation prompt failed, keeping " + prev + ":", e)
			if (layer === "A") { scPhonoA = ""; scPhonoA = prev }
			else { scPhonoB = ""; scPhonoB = prev }
		}
	}
	function scConfirmUpdate(ver) {
		if (scUpdating) return
		try {
			let msg = {
				id: "FirmwareUpdateAvailable",
				type: Prompt.Info,
				title: scT("Update Now"),
				options: [
					{text: scT("Remind Later"), role: Prompt.RejectRole},
					{text: scT("Update"), role: Prompt.AcceptRole}
				]
			}
			let p = PlanckGUI.views.prompts.post(msg)
			p.message = scT("New release available:") + " EngineX OS " + (ver || "")
			p.finished.connect(function(role) {
				if (role === Prompt.AcceptRole)
					root.scApplyUpdate()
			})
		} catch (e) {
			root.scApplyUpdate()
		}
	}
	function scApplyUpdate() {
		if (scUpdating) return
		scUpdating = true
		scUpdateText = scT("Updating…")
		if (scUpdateModel.count > 0) {
			scUpdateModel.setProperty(0, "isEnabled", false)
			scUpdateModel.setProperty(0, "buttonLabel", scT("Updating…"))
			scUpdateModel.setProperty(0, "downloadProgress", 0.05)
		}
		scFetchUpdate(true)
	}
	function scUpdateFailed(err) {
		try {
			PlanckGUI.views.prompts.post({
				type: Prompt.Warning,
				title: scT("Update Failed"),
				message: scT(err),
				options: Prompt.Ok
			})
		} catch (e) {}
	}
	// EngineX checks its own GitHub repository, not Denon's firmware server.
	function scCheckUpdate() {
		if (scUpdating) return
		scUpdateText = scT("Checking GitHub…")
		scUpdateModel.clear()
		scFetchUpdate(false)
	}
	function scFetchUpdate(apply) {
		const x = new XMLHttpRequest()
		x.open("GET", "http://127.0.0.1:8080/v1/enginex/update" + (apply ? "?apply=1" : ""))
		x.onreadystatechange = function() {
			if (x.readyState !== 4) return
			if (x.status !== 200) {
				scUpdating = false
				scUpdateText = scT("GitHub unreachable")
				return
			}
			const v = JSON.parse(x.responseText)
			if (v.currentVersion && v.currentVersion !== "dev") scVersion = v.currentVersion
			const scWasUpdating = scUpdating
			scUpdating = !!v.updating
			scUpdateText = v.error ? scT(v.error) : v.updating ? scT("Updating…") + " " + Math.round((v.progress || 0.05) * 100) + "%" : v.updateAvailable ? scT("New release available:") + " " + v.latestVersion : scT("Up to date") + " (" + v.currentVersion + ")"
			// An update that failed (a release without a valid signature, a damaged download)
			// is told to the user in a prompt, not only in the small line of the About page.
			// "Update installed. Please reboot" also comes as an error text, with progress 1.
			if (scWasUpdating && !v.updating && v.error && !(v.progress >= 1)) scUpdateFailed(v.error)
			if (v.updateAvailable && v.downloadUrl) {
				const lbl = v.updating ? Math.round((v.progress || 0.05) * 100) + "%" : scT("Update")
				const prog = v.updating ? (v.progress || 0.05) : 0
				if (scUpdateModel.count < 1)
					scUpdateModel.append({ displayVersion: v.latestVersion, imageUrl: v.downloadUrl, buttonLabel: lbl, isEnabled: !v.updating, downloadProgress: prog })
				else {
					scUpdateModel.setProperty(0, "buttonLabel", lbl)
					scUpdateModel.setProperty(0, "isEnabled", !v.updating)
					scUpdateModel.setProperty(0, "downloadProgress", prog)
				}
			} else if (!v.updating) {
				scUpdateModel.clear()
			}
		}
		x.send()
	}
	property bool scPlayheadRestored: false
	// Engine resets this preference on every start, so settings.conf keeps it.
	function scKeepPlayhead(saved) {
		const p = Planck.getProperty("/Client/Preferences/PlayheadPosition")
		if (!p || !p.translator) return
		if (!scPlayheadRestored) {
			scPlayheadRestored = true
			if (saved > 0) p.translator.value = saved
		} else if (Math.abs(p.translator.value - saved) > 0.001) {
			scCall("playhead=" + p.translator.value)
		}
	}
	readonly property var scSearchFieldOrder: ["song", "artist", "album", "length", "key", "comment", "bpm", "genre", "label", "year", "dateImported", "filename"]
	property var scSearchFields: ["song", "artist"]
	property bool scSearchFieldsRestored: false
	property bool scSearchFieldsRetry: false
	property real scSearchFieldsRetryAt: 0
	property int scSearchFieldsVersion: 0
	property int scResetAllCount: 0
	readonly property var scResetAllProp: Planck.getProperty("/Client/Preferences/ResetAll")
	// S23 (#336): stock embedded Engine resets search-filter fields to Title+Artist on every boot.
	// settings.conf persists them across restarts while leaving /Client/Librarian/SearchAll to
	// stock PlanckClientState.json. Writes ride E4's single-flight scUiFlush queue (with
	// X-UI-Client-Id / X-UI-Write-Seq and epoch/rev gating) so rapid or delayed taps never revert.
	function scNormalizeSearchFields(raw) {
		const list = Array.isArray(raw) ? raw : (typeof raw === "string" ? raw.split(",") : [])
		const seen = {}
		for (let i = 0; i < list.length; i++) {
			const r = String(list[i] || "").trim()
			if (r) seen[r] = true
		}
		const out = []
		for (let i = 0; i < scSearchFieldOrder.length; i++) {
			const r = scSearchFieldOrder[i]
			if (seen[r]) out.push(r)
		}
		return out.length ? out : ["song", "artist"]
	}
	function scSearchFieldsWritePending() {
		const _r = typeof root !== "undefined" && root ? root : null
		const pat = /(?:^|&)(?:searchFields|search_fields)=/
		if (typeof scUiSending !== "undefined" && scUiSending && _r && pat.test(_r.scUiSendingQuery || "")) return true
		if (typeof scUiQueue !== "undefined" && Array.isArray(scUiQueue) && scUiQueue.some(q => q && pat.test(q.query || ""))) return true
		return false
	}
	function scSyncSearchFields(saved) {
		const sameAsCurrent = Array.isArray(saved) && scSameItems(scSearchFields, saved)
		if (typeof scSearchFieldsWritePending === "function" && scSearchFieldsWritePending()) return
		if (scSearchFieldsRetry) {
			const matches = sameAsCurrent || scSameItems(scSearchFields, scNormalizeSearchFields(saved))
			if (matches) {
				scSearchFieldsRetry = false
			} else if (Date.now() - scSearchFieldsRetryAt >= 3000) {
				scSearchFieldsRetryAt = Date.now()
				scCall("searchFields=" + encodeURIComponent(scSearchFields.join(",")))
			}
			return
		}
		if (sameAsCurrent && scSearchFieldsRestored) return
		const fields = sameAsCurrent ? scSearchFields : scNormalizeSearchFields(saved)
		const first = !scSearchFieldsRestored
		const changed = !sameAsCurrent && !scSameItems(scSearchFields, fields)
		if (changed) scSearchFields = fields
		scSearchFieldsRestored = true
		if (!first && !changed) return
		const ctrl = typeof Planck !== "undefined" && Planck ? Planck.librarianController : null
		if (!ctrl || typeof ctrl.searchConstraintRolesList !== "function" || typeof ctrl.setSearchConstraint !== "function") return
		const rawCur = ctrl.searchConstraintRolesList()
		if (Array.isArray(rawCur) && scSameItems(rawCur, fields)) return
		const cur = scNormalizeSearchFields(rawCur)
		if (!scSameItems(cur, fields)) {
			ctrl.setSearchConstraint(fields)
			scSearchFieldsVersion++
		}
	}
	function scSaveSearchFields(raw) {
		const fields = scNormalizeSearchFields(raw)
		if (!scSameItems(scSearchFields, fields)) scSearchFields = fields
		scSearchFieldsRestored = true
		scSearchFieldsRetry = true
		scSearchFieldsRetryAt = Date.now()
		if (typeof scUiDigest !== "undefined") scUiDigest = ""
		scCall("searchFields=" + encodeURIComponent(fields.join(",")))
	}
	function scResetSearchFields() {
		const ctrl = typeof Planck !== "undefined" && Planck ? Planck.librarianController : null
		if (ctrl && typeof ctrl.resetSearchConstraintsToDefaults === "function") {
			ctrl.resetSearchConstraintsToDefaults()
		}
		scSaveSearchFields(["song", "artist"])
		scSearchFieldsVersion++
	}
	Connections {
		target: root.scResetAllProp && root.scResetAllProp.translator ? root.scResetAllProp.translator : null
		function onStateChanged() {
			const tr = root.scResetAllProp ? root.scResetAllProp.translator : null
			if (!tr || !tr.state) return
			const n = tr.stateTrueCount || 0
			if (n === root.scResetAllCount) return
			root.scResetAllCount = n
			root.scResetSearchFields()
		}
	}
	// On a 4-deck unit this deck's own pair (12 / 24) wins; root.decks is undefined in Engine 5.3.0.
	function scDeckList() {
		if (root.scFourDeckRole !== "") return root.scFourDeckRole.split("").map(c => parseInt(c)).filter(d => d >= 1 && d <= 4)
		return (root.decks && root.decks.length ? root.decks : [1, 2]).map(d => parseInt(d))
	}
	// #49: when isPlayer is cleared for the 4-deck layout, Engine binds /Engine/Deck1..4/Color
	// to PlayerColor1..4 (which default to white #ffffff on 1/2 and black #000000 on 3/4 on JP07)
	// instead of PlayerColor{N}{A,B}. Mirror the player's Layer A/B colours into the 4 deck slots.
	function scPlayerColorOf(tag) {
		const p = Planck.getProperty("/Client/Preferences/Profile/Application/PlayerColor" + tag)
		return p && p.translator ? p.translator.color : "transparent"
	}
	readonly property bool scPlayerColorsSynced: {
		if (!Config.device.isPlayer && root.scIsPlayerBoard && root.scFourDeckRole !== "") {
			const pp = Planck.getProperty("/Client/Preferences/Player")
			const pn = (pp && pp.translator && parseInt(pp.translator.string)) || 1
			const role = root.scFourDeckRole || (pn === 2 ? "24" : "13")
			const tags = {1: "1A", 2: "2A", 3: "1B", 4: "2B"}
			const dA = parseInt(role[0])
			const dB = role.length > 1 ? parseInt(role[1]) : 0
			if (dA >= 1 && dA <= 4) tags[dA] = pn + "A"
			if (dB >= 1 && dB <= 4) tags[dB] = pn + "B"
			for (let d = 1; d <= 4; d++) {
				const c = scPlayerColorOf(tags[d])
				const dp = Planck.getProperty("/Client/Preferences/Profile/Application/PlayerColor" + d)
				if (dp && dp.translator && dp.translator.color !== c) dp.translator.color = c
				const dc = Planck.getProperty("/Engine/Deck" + d + "/Color")
				if (dc && dc.translator && dc.translator.color !== c) dc.translator.color = c
			}
		}
		return true
	}
	property var scSources: []
	property var scLoggedIn: []
	property bool scTidalLoggedIn: false
	property bool scTidalSynthetic: false
	property string scScope: ""
	property string scRekordboxName: "" // the computer with rekordbox on Pro DJ Link, while there is one
	// "Apple Music (EngineX)" is the third-party service on the gateway; Engine's own Apple Music is a row of its own and keeps its name (#323).
	// The Sources list shows these in this order after the drives and Link sources:
	// the computer with rekordbox and a configured NAS are local libraries, so they come before the services.
	readonly property var scServices: [
		{ id: "rekordbox", name: scRekordboxName ? "rekordbox (" + scRekordboxName + ")" : "rekordbox" },
		{ id: "nas", name: "NAS" },
		{ id: "webdav", name: "WebDAV" },
		{ id: "tidal", name: "TIDAL" },
		{ id: "netease", name: scT("NetEase Cloud Music") },
		{ id: "spotify", name: "Spotify" },
		{ id: "deezer", name: "Deezer" },
		{ id: "soundcloud", name: "SoundCloud" },
		{ id: "beatport", name: "Beatport" },
		{ id: "applemusic", name: "Apple Music (EngineX)" }
	]
	// The label the gateway puts on a streamed row (providerLabels in tidal_gateway.go) is the service's name except for these three.
	readonly property var scRowLabels: ({ "rekordbox": "rekordbox", "网易云音乐": "netease", "Apple Music": "applemusic" })
	// Keep inactive dictionaries as scalar JSON strings. Only the selected language
	// becomes a JS object/GC root; retain all spellings for live language switching.
	readonly property var scDicts: (@DICTS@)
	readonly property var scDict: JSON.parse(scDicts[scLang] || scDicts.en)
	function scT(s) { return scDict[s] || s }
	// Translated literals reach this through Math.scI18n: ids here are not visible from every file.
	QtObject {
		id: scI18n
		function t(s) { return root.scT(s) }
	}
	// Evaluated while this file's bindings are enabled, before any Loader below creates its content.
	readonly property bool scI18nShared: { Math.scI18n = scI18n; return true }
	function scIcon(id) {
		if (id === "tidal") return "qrc:/@ICONS@/SourceTIDALColored.png"
		if (id === "soundcloud") return "qrc:/@ICONS@/SourceSoundCloudColored.png"
		if (id === "beatport") return "qrc:/@ICONS@/SourceBeatport%20LINKColored.png"
		if (id === "rekordbox") return "qrc:/@ICONS@/SourceEngineRemoteLibrary.png"
		if (id === "nas") return "qrc:/@ICONS@/SourceNetwork.png"
		if (id.indexOf("nas:") === 0 || id.indexOf("linknas:") === 0) return "qrc:/@ICONS@/SourceNetwork.png" // the entry of a NAS server in Sources
		if (id.indexOf("webdav:") === 0 || id.indexOf("linkwebdav:") === 0) return "file:///data/enginex/ui/icons/webdav.png" // the entry of a WebDAV server
		return "file:///data/enginex/ui/icons/" + id + ".png"
	}
	// The gateway appends " [128 BPM 8A]" to a row's label; see labelWithBPM.
	// Catalog previews fill empty columns; rekordbox metadata enters the native Track.
	readonly property var scPreviewEmpty: ["", "", ""]
	function scPreview(label) {
		if (!label || label.charCodeAt(label.length - 1) !== 93) return scPreviewEmpty
		return /\\s\\[(\\d+(?:\\.\\d+)?) BPM(?: ([0-9]{1,2}[AB]))?\\]$/.exec(label) || scPreviewEmpty
	}

	// Deck art for a streamed track: Engine hands the 7" deck / MicroDeck "" or image://streaming/, so ask the gateway by title+artist.
	// Native song-name bindings invalidate on track changes; retry only while metadata is missing.
	function scDeckArtUrl(deck, path, tick, metadata) {
		const p = String(path || "")
		if (p !== "" && p !== "image://streaming/") return p
		const t = k => (root.scTr("/Engine/Deck" + deck + "/Track/" + k) || {})
		if (!t("SongLoaded").state) return p
		const title = scPlainTitle(t("SongName").string || "")
		if (title === "") return p
		return "http://127.0.0.1:8080/v1/enginex/art?song=" + encodeURIComponent(title) + "&artist=" + encodeURIComponent(t("ArtistName").string || "")
	}
	function scDeckArtPending(deck, path, url) {
		if (path !== "" && path !== "image://streaming/") return false
		const loaded = root.scTr("/Engine/Deck" + deck + "/Track/SongLoaded")
		return !!loaded && loaded.state && String(url).indexOf("http://127.0.0.1:8080/v1/enginex/art?") !== 0
	}
	// A list row's cover from the gateway (AlbumArt.qml). Engine makes a list's rows again at every refresh of the
	// list (every few seconds while a Stems render reports its progress), and Qt keeps only the covers that loaded,
	// so each row the gateway has no cover for was asked for, and its 404 logged, again at every refresh. Such a
	// row shows the placeholder without asking again until the gateway may know more: it has learnt a cover since
	// (its count, /v1/enginex/art/gen, looked at when rows are made again, at most every 20 s), another source is
	// browsed, or 10 minutes have passed (a cover server that failed for a while).
	property var scArtMisses: ({}) // scope|url -> {at, gen} of the gateway's 404
	property int scArtMissGen: 0 // moves when scArtMisses does, so the rows' bindings look again
	property int scArtGatewayGen: -1 // the gateway's count when last looked at; -1: not yet
	property real scArtCheckedAt: 0
	function scRowArt(title, artist, gen) {
		const url = "http://127.0.0.1:8080/v1/enginex/art?song=" + encodeURIComponent(title) + "&artist=" + encodeURIComponent(artist)
		const miss = scArtMisses[scScope + "|" + url]
		return miss && Date.now() - miss.at < 600000 ? "qrc:/@ART_PLACEHOLDER@" : url
	}
	function scRowArtSeen(url, failed) { // failed: the row's Image reached Image.Error (its own file has QtQuick's Image)
		if (!failed || String(url).indexOf("http://127.0.0.1:8080/v1/enginex/art?") !== 0) return
		const misses = Object.keys(scArtMisses).length < 512 ? scArtMisses : ({})
		misses[scScope + "|" + url] = {at: Date.now(), gen: scArtGatewayGen}
		scArtMisses = misses
		scArtMissGen = (scArtMissGen + 1) & 0xffffff
		if (scArtGatewayGen < 0) scRowArtCheck()
	}
	function scRowArtCheck() {
		const now = Date.now()
		if (now - scArtCheckedAt < 20000) return
		let anyMiss = false
		for (const k in scArtMisses) { anyMiss = true; break }
		if (!anyMiss) return
		scArtCheckedAt = now
		const req = new XMLHttpRequest()
		req.onreadystatechange = function() {
			if (req.readyState !== 4 || req.status !== 200) return
			let gen = -1
			try { gen = JSON.parse(req.responseText).gen } catch (e) { return }
			if (typeof gen !== "number") return
			const misses = {}
			let dropped = false
			for (const key of Object.keys(scArtMisses)) {
				const miss = scArtMisses[key]
				if (miss.gen < 0) miss.gen = gen // missed just before the first look: the count then
				if (miss.gen === gen) misses[key] = miss
				else dropped = true
			}
			scArtGatewayGen = gen
			if (dropped) {
				scArtMisses = misses
				scArtMissGen = (scArtMissGen + 1) & 0xffffff
			}
		}
		req.open("GET", "http://127.0.0.1:8080/v1/enginex/art/gen")
		req.send()
	}
	property int scMidiTargetDeck: 3
	property int scMidiLastAckSeq: 0
	property real scMidiLastApplyMs: 0
	property real scMidiSendAt: 0
	property bool scMidiActive: false
	property int scMidiFailCount: 0
	property var scMidiXhr: null
	function scMidiInitBridge() {
		if (!Math.scMidiBridge || !Math.scMidiBridge.installed) {
			Math.scMidiBridge = {
				installed: true,
				enabled: false,
				connected: false,
				helperOnline: false,
				lastError: "",
				wake: function() {
					root.scMidiFailCount = 0
					Math.scMidiBridge.enabled = true
					scMidiPollTimer.interval = 16
					scMidiPollTimer.restart()
				},
				stop: function() {
					root.scMidiActive = false
					Math.scMidiBridge.enabled = false
					scMidiPollTimer.stop()
				}
			}
		}
		const probe = new XMLHttpRequest()
		probe.onreadystatechange = function() {
			if (probe.readyState !== 4) return
			if (probe.status === 200) {
				try {
					const st = JSON.parse(probe.responseText)
					Math.scMidiBridge.helperOnline = true
					Math.scMidiBridge.connected = !!st.connected
					Math.scMidiBridge.enabled = !!st.enabled
					Math.scMidiBridge.lastError = st.error ? String(st.error) : ""
					if (st.targetDeck) root.scMidiTargetDeck = st.targetDeck
					if (st.enabled) Math.scMidiBridge.wake()
					return
				} catch (e) {}
			}
			Math.scMidiBridge.helperOnline = false
		}
		probe.open("GET", "http://127.0.0.1:17838/status")
		probe.send("")
	}
	function scMidiReadDeck(d) {
		const b = "/Engine/Deck" + d + "/"
		const tLoaded = root.scTr(b + "Track/SongLoaded"), tPlay = root.scTr(b + "PlayState")
		const tPos = root.scTr(b + "Track/TrackPosition"), tLen = root.scTr(b + "Track/TrackLength"), tSr = root.scTr(b + "Track/SampleRate")
		const tSpd = root.scTr(b + "Speed"), tRng = root.scTr(b + "SpeedRange"), tKey = root.scTr(b + "Track/KeyLock")
		const tSync = root.scTr(b + "Sync"), tLoop = root.scTr(b + "Track/LoopEnableState"), tBrw = root.scTr("/GUI/ShowBrowseView")
		const lenS = tLen ? (tLen.unnormalized || 0) : 0, posS = tPos ? (tPos.unnormalized || 0) : 0, sr = (tSr && tSr.value > 0) ? tSr.value : 44100
		return {
			songLoaded: !!(tLoaded && tLoaded.state), playing: !!(tPlay && tPlay.state),
			posNorm: lenS > 0 ? (posS / lenS) : 0.0, durationSec: lenS > 0 ? (lenS / sr) : 0.0,
			speed: tSpd ? tSpd.value : 0.5, speedRangeIndex: tRng ? tRng.index : 0,
			speedRangeCount: (tRng && tRng.entries) ? tRng.entries.length : 4,
			keylock: !!(tKey && tKey.state), sync: !!(tSync && tSync.state),
			loopEnabled: !!(tLoop && tLoop.state), browseOpen: !!(tBrw && tBrw.state)
		}
	}
	function scMidiApplyOps(r) {
		if (!r || !r.seq) return
		const d = r.targetDeck || 3, b = "/Engine/Deck" + d + "/", v = r.values || ({})
		if (v.vinylMode !== undefined) { const t = root.scTr(b + "ExternalScratchWheelScratchEnable"); if (t) t.state = !!v.vinylMode }
		if (v.jogTouch !== undefined) { const t = root.scTr(b + "ExternalScratchWheelTouch"); if (t) t.value = v.jogTouch ? 1.0 : 0.0 }
		if (v.jogMoveTicks !== undefined && v.jogMoveTicks !== 0) {
			const t = root.scTr(b + "ExternalScratchWheelMove")
			if (t) {
				if (v.jogMoveTicks > 0) t.incValue(v.jogMoveTicks, 0.0, 0.0, false, true, 0.0)
				else t.decValue(-v.jogMoveTicks, 0.0, 0.0, false, true, 0.0)
			} else if (v.setPosNorm !== undefined) { const tp = root.scTr(b + "Track/SetSongPosition"); if (tp) tp.value = v.setPosNorm }
		} else if (v.setPosNorm !== undefined) { const t = root.scTr(b + "Track/SetSongPosition"); if (t) t.value = v.setPosNorm }
		if (v.nudgeFwd !== undefined) { const t = root.scTr(b + "Track/NudgeForward"); if (t) t.value = v.nudgeFwd }
		if (v.nudgeBwd !== undefined) { const t = root.scTr(b + "Track/NudgeBackward"); if (t) t.value = v.nudgeBwd }
		if (v.speed !== undefined) { const t = root.scTr(b + "Speed"); if (t) t.setValue(v.speed, 1, 0) }
		if (v.speedOffsetUp !== undefined) { const t = root.scTr(b + "SpeedOffsetUp"); if (t) t.state = !!v.speedOffsetUp }
		if (v.speedOffsetDown !== undefined) { const t = root.scTr(b + "SpeedOffsetDown"); if (t) t.state = !!v.speedOffsetDown }
		if (v.speedNeutral !== undefined) { const t = root.scTr(b + "SpeedNeutral"); if (t) t.state = !!v.speedNeutral }
		if (v.play !== undefined) { const t = root.scTr(b + "Play"); if (t) t.state = !!v.play }
		if (v.cueHold !== undefined) { const t = root.scTr(b + "Track/CueAction"); if (t) t.value = v.cueHold ? 1.0 : 0.0 }
		const acts = r.actions || []
		for (let i = 0; i < acts.length; i++) {
			const a = acts[i].action
			if (a === "toggle_play") { const tp = root.scTr(b + "Play"), tps = root.scTr(b + "PlayState"); if (tp) tp.state = !(tps ? tps.state : tp.state) }
			else if (a === "track_next") { const t = root.scTr(b + "Track/NextTrack"); if (t) t.state = true }
			else if (a === "track_prev") { const t = root.scTr(b + "Track/PreviousTrack"); if (t) t.state = true }
			else if (a === "seek_forward") { const t = root.scTr(b + "Track/SeekForward"); if (t) t.state = true }
			else if (a === "seek_backward") { const t = root.scTr(b + "Track/SeekBackward"); if (t) t.state = true }
			else if (a === "loop_in") { const t = root.scTr(b + "Track/LoopIn"); if (t) t.state = true }
			else if (a === "loop_out") { const t = root.scTr(b + "Track/LoopOut"); if (t) t.state = true }
			else if (a === "reloop_exit") { const t = root.scTr(b + "Track/Reloop"); if (t) t.state = true }
			else if (a === "loop_halve") { const t = root.scTr(b + "Track/LoopHalveDouble"); if (t) t.decValue(0.1, 0.0, 1.0, false, false) }
			else if (a === "loop_double") { const t = root.scTr(b + "Track/LoopHalveDouble"); if (t) t.incValue(0.1, 0.0, 1.0, false, false) }
			else if (a === "cycle_tempo_range") { const t = root.scTr(b + "SpeedRange"); if (t) { const c = t.entries ? t.entries.length : 4; t.index = (t.index + 1) % c } }
			else if (a === "toggle_keylock") { const t = root.scTr(b + "Track/KeyLock"); if (t) t.state = !t.state }
			else if (a === "toggle_sync") { const ts = root.scTr(b + "Sync"), tu = root.scTr(b + "UnSync"); if (ts && !ts.state) ts.state = true; else if (tu) tu.state = true }
			else if (a === "load_selected_track") { const t = root.scTr("/Client/Librarian/LoadToDeck" + d); if (t) t.state = true }
			else if (a === "toggle_browse_view") { const t = root.scTr("/GUI/ShowBrowseView"); if (t) t.state = !t.state }
			else if (a === "browse_scroll") {
				const st = acts[i].steps || 0, t = root.scTr(st > 0 ? "/Qml/ControlFocus/Increment" : "/Qml/ControlFocus/Decrement")
				for (let s = 0; s < Math.min(8, Math.abs(st)); s++) if (t) t.state = true
			}
		}
		scMidiLastAckSeq = r.seq
	}
	Timer {
		id: scMidiPollTimer
		interval: 16; running: false; repeat: true
		onTriggered: {
			if (!root.scUiLoaded) return
			let x = root.scMidiXhr
			if (!x) {
				x = new XMLHttpRequest()
				root.scMidiXhr = x
				x.onreadystatechange = function() {
					if (x.readyState !== 4) return
					if (x.status === 200) {
						try {
							const r = JSON.parse(x.responseText)
							root.scMidiFailCount = 0
							root.scMidiActive = !!r.enabled
							if (Math.scMidiBridge) {
								Math.scMidiBridge.helperOnline = true
								Math.scMidiBridge.enabled = !!r.enabled
							}
							if (r.targetDeck) root.scMidiTargetDeck = r.targetDeck
							if (r.seq) {
								root.scMidiApplyOps(r)
								root.scMidiLastApplyMs = Math.max(0.5, (Date.now() - root.scMidiSendAt) * 0.5)
							}
							if (!r.enabled) {
								scMidiPollTimer.stop()
							} else {
								scMidiPollTimer.interval = 16
							}
							return
						} catch (e) {}
					}
					root.scMidiActive = false
					root.scMidiFailCount = (root.scMidiFailCount || 0) + 1
					if (Math.scMidiBridge) {
						Math.scMidiBridge.helperOnline = false
						Math.scMidiBridge.lastError = "MIDI Mapper helper unreachable"
					}
					if (root.scMidiFailCount >= 3) {
						scMidiPollTimer.stop()
					} else {
						scMidiPollTimer.interval = 2000
					}
				}
			}
			if (x.readyState > 0 && x.readyState < 4) return
			const body = { action: "poll", deckState: root.scMidiReadDeck(root.scMidiTargetDeck || 3) }
			if (root.scMidiLastAckSeq > 0) {
				body.ackSeq = root.scMidiLastAckSeq
				body.ackApplyMs = root.scMidiLastApplyMs
				root.scMidiLastAckSeq = 0
			}
			root.scMidiSendAt = Date.now()
			x.open("POST", "http://127.0.0.1:17838/action")
			x.setRequestHeader("Content-Type", "application/json")
			x.send(JSON.stringify(body))
		}
	}
	function scPlainTitle(song) {
		if (!song) return ""
		const s = String(song)
		return s.charCodeAt(s.length - 1) === 93 ? s.replace(/\\s\\[\\d+ BPM(?: [0-9]{1,2}[AB])?\\]$/, "") : s
	}
	// Engine's messages name its one streaming client; say which service is showing.
	// A deck's track says which service it is from when it has (scOwnService); otherwise the selected service speaks for it.
	function scBrand(s, deck) {
		const id = scOwnService(deck) || scScope
		const service = scServices.find(v => v.id === id)
		return s && service && id !== "tidal" ? String(s).replace(/TIDAL/gi, service.name) : s
	}
	// #305: every service rides Engine's TIDAL slot, so a deck's track reports the source "TIDAL" whoever it comes from, and Engine passes
	// nothing else about a loaded track to QML. scSwapStemmed records a service per deck as the track loads: the slot's own backend (the
	// selected service then; real TIDAL under the tidal scope while a TIDAL account is paired, whatever the gateway would say of a
	// coinciding id), which the gateway's answer to the lookup scSwapStemmed makes then replaces with the track's own (the gateway also
	// plays its known tracks in the tidal scope when no TIDAL account is paired, so there its valid answer counts). The deck header draws that service's mark (the same
	// icons as the Source list and the login dialogs); only a deck with no record (a track already loaded when the UI started) falls back to
	// the selected service.
	property var scDeckService: ({})
	property var scLoadSeq: ({}) // deck -> its load counter: only the answer to the deck's latest load counts
	function scNoteService(deck, id) {
		const all = Object.assign({}, scDeckService)
		all[deck] = id
		scDeckService = all
	}
	// The service the gateway named on an answer (the response header), read from the one header or, failing that, from the whole list;
	// only a whole, known service id counts.
	function scServiceOf(x) {
		const id = String(x.getResponseHeader("X-Enginex-Provider") || (/^x-enginex-provider:([^\\r\\n]*)/im.exec(x.getAllResponseHeaders() || "") || [])[1] || "").trim()
		return scServices.some(v => v.id === id) ? id : ""
	}
	function scOwnService(deck) {
		const id = deck > 0 ? scDeckService[deck] : ""
		return id && scServices.some(v => v.id === id) ? id : ""
	}
	function scSlotIcon(source, deck) {
		// A shadow deck's copy is a local file (no source): it shows the mark of the service its source deck plays from.
		const shadow = !source && deck > 0 && scShadowHead[deck] ? scShadowHead[deck].service || "" : ""
		if (shadow) return shadow === "tidal" || scServices.some(v => v.id === shadow) ? scIcon(shadow) : ""
		const id = scOwnService(deck) || scScope
		return source === "TIDAL" && id && id !== "tidal" ? scIcon(id) : ""
	}
	// #305: a browse row's mark. Engine draws the TIDAL slot's mark on every row the gateway serves (providerIconUri), so a row of another
	// service says TIDAL. The gateway names a row's own service in its provider label ("Deezer [128 BPM 8A]", labelWithBPM: the same
	// provider the header's lookup answers with), the row shows that service's mark; a row whose label names none (the services' mixed
	// lists, a drive row) takes the selected service's, as a deck with no service on record does. Real TIDAL keeps its own mark (the test
	// scSwapStemmed makes), and so does any mark that is not the slot's. "" keeps stock's mark.
	function scRowIcon(stock, label) {
		if (!stock || !/tidal/i.test(String(stock)) || (scScope === "tidal" && scTidalLoggedIn)) return ""
		const name = String(label || "").split(" [")[0]
		const own = scRowLabels.hasOwnProperty(name) ? scRowLabels[name] : (scServices.find(v => v.name === name) || {}).id
		return own ? (own === "tidal" ? "" : scIcon(own)) : scSlotIcon("TIDAL", 0)
	}
	// Capture manual and auto-detected IANA time zones via stock Planck.timeDateController
	// signals and persist them through stream-sync (/data/enginex/state/timezone) without
	// interposing setenv/unsetenv in Engine. Treat UTC as an unsolicited fallback only
	// shortly after boot and only while the time-zone picker has not been used; a UTC
	// chosen in the picker (or after the boot window) is saved like any zone.
	property bool scTimeZoneBootWindowOpen: true
	Timer {
		interval: 30000; running: true; repeat: false
		onTriggered: root.scTimeZoneBootWindowOpen = false
	}
	property string scLastGoodTimeZone: ""
	property string scPendingTimeZone: ""
	property bool scRestoringTimeZone: false
	property bool scTimeZonePickerUsed: false
	property bool scTimeZonePickerHooked: false
	function scHookTimeZonePicker() {
		if (scTimeZonePickerHooked || typeof Planck === "undefined" || !Planck) return
		const p = Planck.getProperty("/GUI/ShowTimeZoneView")
		if (!p || !p.translator) return
		scTimeZonePickerHooked = true
		if (p.translator.state) scTimeZonePickerUsed = true
		if (p.translator.stateChanged) {
			p.translator.stateChanged.connect(function() {
				if (p.translator.state) root.scTimeZonePickerUsed = true
			})
		}
	}
	function scCheckTimeZonePicker() {
		scHookTimeZonePicker()
		if (scTimeZonePickerUsed || typeof Planck === "undefined" || !Planck) return scTimeZonePickerUsed
		const p = Planck.getProperty("/GUI/ShowTimeZoneView")
		if (p && p.translator && p.translator.state) scTimeZonePickerUsed = true
		return scTimeZonePickerUsed
	}
	function scIsBadTimeZone(tz) {
		if (!tz || tz.length < 3 || tz.length > 63) return true
		if (tz === "UTC") return false
		if (tz.indexOf("/") <= 0) return true
		const parts = tz.split("/")
		for (let i = 0; i < parts.length; i++) {
			const s = parts[i]
			if (!s || s === "." || s === ".." || s.length > 32) return true
		}
		return false
	}
	function scNormalizeTimeZone(raw, utc) {
		const s = String(raw || "").trim().replace(/ /g, "_")
		if (utc) return s === "Etc/UTC" ? "Etc/UTC" : "UTC"
		return s
	}
	function scIsFallbackUtc(tz) {
		return tz === "UTC" || tz === "Etc/UTC" || tz === "Universal"
	}
	function scPostTimeZone(tz) {
		if (scIsBadTimeZone(tz)) return
		const x = new XMLHttpRequest()
		x.open("POST", "http://127.0.0.1:8080/v1/enginex/ui?timezone=" + encodeURIComponent(tz))
		x.onreadystatechange = function() {
			if (x.readyState !== 4) return
			if (x.status === 200 && root.scPendingTimeZone === tz) root.scPendingTimeZone = ""
		}
		x.send()
	}
	function scOnTimeZoneChanged() {
		if (scRestoringTimeZone || typeof Planck === "undefined" || !Planck || !Planck.timeDateController) return
		scCheckTimeZonePicker()
		const c = Planck.timeDateController
		const utc = !!c.isSystemTimeZoneUTC()
		const tz = scNormalizeTimeZone(c.getSystemTimeZone(), utc)
		if (scIsBadTimeZone(tz)) return
		if (utc && !scTimeZonePickerUsed && scTimeZoneBootWindowOpen) {
			if (!scRestoringTimeZone && scLastGoodTimeZone !== "" && !scIsFallbackUtc(scLastGoodTimeZone)) {
				scRestoringTimeZone = true
				c.setSystemTimeZone(scLastGoodTimeZone)
				scRestoringTimeZone = false
			}
			return
		}
		scLastGoodTimeZone = tz
		scPendingTimeZone = tz
		scPostTimeZone(tz)
	}
	Connections {
		target: typeof Planck !== "undefined" && Planck ? Planck.timeDateController : null
		ignoreUnknownSignals: true
		function onTimeZoneSelect() { root.scTimeZonePickerUsed = true }
		function onSystemTimeZoneSetSucceeded() { root.scOnTimeZoneChanged() }
	}
	// 5.3.0.5 Bluetooth speaker output: which output pair a connected speaker gets (GET/POST /v1/enginex/bluetooth, loopback).
	// The names are the API's; the panel shows them as the deck names its outputs.
	property var scBtLayers: []
	property string scBtLayer: ""
	property int scBtGen: 0
	property int scBtReadSeq: 0
	property int scBtAppliedReadSeq: 0
	property bool scBtSending: false
	property string scBtQueued: ""
	property real scBtSendingAt: 0
	property int scBtSendToken: 0
	property var scBtSendXhr: null
	property int scBtWriteSeq: 0
	property bool scBtReload: false
	function scBtLabel(name) { return name === "Master" ? "Main" : name }
	function scBtLabels(names) { return names.map(scBtLabel) }
	function scBtReply(x) {
		if (x.readyState !== 4 || x.status !== 200) return false
		let r = null
		try {
			const parsed = JSON.parse(x.responseText)
			if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) r = parsed
		} catch (e) {}
		if (!r) return false
		scBtLayers = r.layers || []
		scBtLayer = r.assignLayer || ""
		return true
	}
	function scBtLoad() {
		if (root.scBtSending) {
			if (Date.now() - (root.scBtSendingAt || 0) < 10000) {
				root.scBtReload = true
				return
			}
			root.scBtSendToken = (root.scBtSendToken || 0) + 1
			if (typeof root.scBtSendXhr !== "undefined" && root.scBtSendXhr) {
				try { root.scBtSendXhr.abort() } catch (e) {}
				root.scBtSendXhr = null
			}
			root.scBtSending = false
			root.scBtGen = (root.scBtGen || 0) + 1
			if (root.scBtQueued) {
				const queued = root.scBtQueued
				root.scBtQueued = ""
				root.scBtReload = true
				scBtSend(queued, root.scBtGen || 0)
				return
			}
			if (root.scRestartPending) {
				if (typeof scUiPending === "undefined" || scUiPending === 0) {
					root.scRestartPending = false
					if (typeof Planck !== "undefined" && Planck && typeof Planck.quit === "function")
						Planck.quit(QuitReasons.AnalyticsChange, false)
				}
				return
			}
		}
		const gen = root.scBtGen || 0
		const readSeq = (root.scBtReadSeq || 0) + 1
		root.scBtReadSeq = readSeq
		const x = new XMLHttpRequest()
		x.open("GET", "http://127.0.0.1:8080/v1/enginex/bluetooth")
		x.onreadystatechange = function() {
			if (x.readyState !== 4) return
			if ((root.scBtGen || 0) !== gen || root.scBtSending || readSeq <= (root.scBtAppliedReadSeq || 0) || x.status !== 200) return
			if (scBtReply(x)) root.scBtAppliedReadSeq = readSeq
		}
		x.send()
	}
	function scBtSend(name, gen) {
		root.scBtSending = true
		root.scBtSendingAt = Date.now()
		const token = (root.scBtSendToken || 0) + 1
		root.scBtSendToken = token
		const x = new XMLHttpRequest()
		root.scBtSendXhr = x
		x.open("POST", "http://127.0.0.1:8080/v1/enginex/bluetooth?assignLayer=" + encodeURIComponent(name))
		if (typeof x.setRequestHeader === "function") {
			const cid = typeof scClientId !== "undefined" && scClientId ? scClientId : (typeof root !== "undefined" && root && root.scClientId ? root.scClientId : "")
			const seq = typeof root.scBtWriteSeq !== "undefined" ? (root.scBtWriteSeq = (root.scBtWriteSeq || 0) + 1) : 0
			if (cid && seq > 0) {
				x.setRequestHeader("X-UI-Client-Id", cid)
				x.setRequestHeader("X-UI-Write-Seq", String(seq))
			}
		}
		x.onreadystatechange = function() {
			if (x.readyState !== 4 || token !== root.scBtSendToken) return
			root.scBtSending = false
			root.scBtSendXhr = null
			if (root.scBtQueued) {
				const queued = root.scBtQueued
				root.scBtQueued = ""
				scBtSend(queued, root.scBtGen || 0)
				return
			}
			const reload = !!root.scBtReload
			root.scBtReload = false
			let ok = false
			if (x.status === 200) {
				if ((root.scBtGen || 0) === gen) ok = scBtReply(x)
				else {
					try {
						const parsed = JSON.parse(x.responseText)
						ok = !!(parsed && typeof parsed === "object" && !Array.isArray(parsed))
					} catch (e) {}
				}
			}
			root.scBtGen = (root.scBtGen || 0) + 1
			if (root.scRestartPending) {
				if (typeof scUiPending === "undefined" || scUiPending === 0) {
					root.scRestartPending = false
					if (typeof Planck !== "undefined" && Planck && typeof Planck.quit === "function")
						Planck.quit(QuitReasons.AnalyticsChange, false)
				}
				return
			}
			if (!ok || reload) scBtLoad()
		}
		x.send()
	}
	function scBtSet(name) {
		const gen = (root.scBtGen || 0) + 1
		root.scBtGen = gen
		scBtLayer = name
		if (root.scBtSending && Date.now() - (root.scBtSendingAt || 0) < 10000) {
			root.scBtQueued = name
			return
		}
		if (root.scBtSending) {
			root.scBtSendToken = (root.scBtSendToken || 0) + 1
			if (typeof root.scBtSendXhr !== "undefined" && root.scBtSendXhr) {
				try { root.scBtSendXhr.abort() } catch (e) {}
				root.scBtSendXhr = null
			}
			root.scBtSending = false
		}
		root.scBtQueued = ""
		scBtSend(name, gen)
	}
	function scCall(query, done, onSend) {
		if (!query && !done) {
			if (typeof scUiSending !== "undefined" && scUiSending && Date.now() - scUiSendingAt >= 20000) {
				scUiSendToken++
				if (typeof scUiWriteGen !== "undefined") scUiWriteGen++
				if (scUiSendXhr) { try { scUiSendXhr.abort() } catch (e) {} }
				scUiSendXhr = null
				scUiSending = false
				if (typeof root !== "undefined" && root) {
					const abortedQuery = root.scUiSendingQuery || ""
					root.scUiSendingQuery = ""
					if (root.scPendingTap) {
						const pt = root.scPendingTap
						const touched = new RegExp("(?:^|&)(?:sources=|source_" + pt + "=)").test(abortedQuery)
						const ptPending = typeof scSourceWritePending === "function" ? scSourceWritePending(pt) : (typeof scUiQueue !== "undefined" && Array.isArray(scUiQueue) && scUiQueue.some(q => q && new RegExp("(?:^|&)(?:sources=|source_" + pt + "=)").test(q.query || "")))
						if (touched && !ptPending) root.scPendingTap = ""
					}
				}
				scUiHadError = true
				if (typeof scUiQueue !== "undefined" && scUiQueue.length > 0) {
					scUiFlush()
				} else {
					scUiHadError = false
					if (typeof scUiSyncPending === "function") scUiSyncPending()
					scUiDigest = ""
				}
			}
			if (typeof scTunnelSending !== "undefined" && scTunnelSending && Date.now() - scTunnelSendingAt >= 15000) {
				scTunnelSendToken++
				if (typeof scUiWriteGen !== "undefined") scUiWriteGen++
				if (typeof scTunnelSendXhr !== "undefined" && scTunnelSendXhr) { try { scTunnelSendXhr.abort() } catch (e) {} scTunnelSendXhr = null }
				scTunnelSending = false
				if (typeof scTunnelQueued !== "undefined" && scTunnelQueued !== null && typeof scTunnelSend === "function") {
					const queued = scTunnelQueued
					scTunnelQueued = null
					scTunnelSend(queued)
				} else {
					if (typeof scTunnelPending !== "undefined") scTunnelPending = 0
					if (typeof scUiSyncPending === "function") scUiSyncPending()
					scUiDigest = ""
				}
			}
			if (typeof root !== "undefined" && root && root.scBtSending && Date.now() - (root.scBtSendingAt || 0) >= 10000) {
				root.scBtSendToken = (root.scBtSendToken || 0) + 1
				root.scBtGen = (root.scBtGen || 0) + 1
				if (typeof root.scBtSendXhr !== "undefined" && root.scBtSendXhr) {
					try { root.scBtSendXhr.abort() } catch (e) {}
					root.scBtSendXhr = null
				}
				root.scBtSending = false
				if (root.scBtQueued && typeof scBtSend === "function") {
					const queued = root.scBtQueued
					root.scBtQueued = ""
					scBtSend(queued, root.scBtGen || 0)
				} else if (root.scRestartPending) {
					root.scBtReload = false
				} else if (typeof scBtLoad === "function") {
					root.scBtReload = false
					scBtLoad()
				}
			}
			if (typeof root !== "undefined" && root && root.scRestartPending) {
				if ((typeof scUiPending === "undefined" || scUiPending === 0) && !root.scBtSending) {
					root.scRestartPending = false
					if (typeof Planck !== "undefined" && Planck && typeof Planck.quit === "function")
						Planck.quit(QuitReasons.AnalyticsChange, false)
				}
				return
			}
			if (typeof scUiPending !== "undefined" && scUiPending > 0) return
			if (!scUiPoll) {
				scUiPoll = new XMLHttpRequest()
				scUiPoll.onreadystatechange = scUiPollReply
			}
			if (scUiPoll.readyState !== 0 && scUiPoll.readyState !== 4) {
				const stale = (typeof scUiWriteGen !== "undefined" && scUiPollGen !== scUiWriteGen) ||
					(typeof root !== "undefined" && root && (root.scUiPollEpochGen || 0) !== (root.scUiEpochGen || 0))
				if (!stale && Date.now() - scUiPollAt < 10000) return
				scUiPoll.abort()
			}
			scUiPollAt = Date.now()
			scUiPollScope = scScopePending ? "" : scScope
			if (typeof scUiWriteGen !== "undefined") scUiPollGen = scUiWriteGen
			if (typeof root !== "undefined" && root) root.scUiPollEpochGen = root.scUiEpochGen || 0
			scUiPoll.open("GET", "http://127.0.0.1:8080/v1/enginex/ui")
			scUiPoll.send()
			return
		}
		const scopeChange = query && query.indexOf("scope=") === 0
		const fxChange = query && (query.indexOf("fxUnit=") === 0 || query.indexOf("fxMode=") === 0)
		if (query && !scopeChange && !fxChange && typeof scUiQueue !== "undefined") {
			scUiWriteGen++
			if (typeof scApplyQuery === "function") scApplyQuery(query)
			const eq = query.indexOf("=")
			const canCoalesce = !done && !onSend && eq > 0 && query.indexOf("&") < 0 && scUiQueue.length > 0 && !scUiQueue[scUiQueue.length - 1].done && !scUiQueue[scUiQueue.length - 1].onSend
			if (canCoalesce && scUiQueue[scUiQueue.length - 1].query.indexOf("&") < 0 && scUiQueue[scUiQueue.length - 1].query.slice(0, eq + 1) === query.slice(0, eq + 1)) {
				scUiQueue[scUiQueue.length - 1].query = query
			} else {
				scUiQueue.push({query: query, done: done, onSend: onSend})
			}
			scUiSyncPending()
			scUiFlush()
			return
		}
		// An old source reply must not reopen real TIDAL and log out its carrier.
		const scope = scScopePending ? "" : scScope
		const _r = typeof root !== "undefined" && root ? root : null
		const reqEpochGen = _r ? (_r.scUiEpochGen || 0) : 0
		const readGen = typeof scUiWriteGen !== "undefined" ? scUiWriteGen : 0
		const startedDuringWrite = typeof scUiPending !== "undefined" && scUiPending > 0
		if (scopeChange) {
			if (_r) {
				_r.scScopeNeedRefresh = false
				_r.scLoginOpen = ""
				_r.scPendingTap = ""
			}
			scScopePending++
		}
		const x = new XMLHttpRequest()
		x.open(query ? "POST" : "GET", "http://127.0.0.1:8080/v1/enginex/ui" + (query ? "?" + query : ""))
		let settled = false
		x.onreadystatechange = function() {
			if (x.readyState !== 4 || settled) return
			settled = true
			if (scopeChange) scScopePending--
			let reply = null
			if (x.status === 200) {
				try {
					const parsed = JSON.parse(x.responseText)
					if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) reply = parsed
				} catch (e) {}
			}
			if (x.status !== 200 || !reply) {
				if (scopeChange) {
					if (scope !== scScope) scOpen(scScope)
					else {
						if (typeof scUiDigest !== "undefined") scUiDigest = ""
						if (typeof scUiPending !== "undefined" && scUiPending > 0) {
							if (_r) _r.scScopeNeedRefresh = true
						} else {
							scCall("", function() {})
						}
					}
				} else if (!query && done) {
					done(null, false, true)
				}
				return
			}
			if (reply.fxSelectorReady) {
				if (done) done(reply, typeof scUiWriteGen === "undefined" || readGen === scUiWriteGen)
				return
			}
			const revEnforced = !!(_r && typeof _r.scUiRev === "number")
			const rev = typeof scUiReplyRev === "function" ? scUiReplyRev(x, reply) : 0
			const bodyEp = reply && typeof reply.epoch === "string" ? reply.epoch.trim() : ""
			const hdrEp = typeof x.getResponseHeader === "function" ? String(x.getResponseHeader("X-UI-Epoch") || "").trim() : ""
			const epoch = bodyEp || hdrEp
			if (revEnforced && (rev <= 0 || (bodyEp && hdrEp && bodyEp !== hdrEp))) {
				if (typeof scUiDigest !== "undefined") scUiDigest = ""
				if (typeof scUiPending !== "undefined" && scUiPending > 0) {
					if (_r) _r.scScopeNeedRefresh = true
				} else {
					scCall("")
				}
				return
			}
			let versionAction = "accept"
			if (revEnforced) {
				const curEpoch = _r.scUiEpoch || ""
				const retired = _r.scRetiredEpochs || (_r.scRetiredEpochs = {})
				if (epoch) {
					if (retired[epoch]) versionAction = "stale"
					else if (curEpoch && epoch !== curEpoch) versionAction = reqEpochGen < (_r.scUiEpochGen || 0) ? "ambiguous" : "epoch_reset"
					else if (rev < (_r.scUiRev || 0)) versionAction = "stale"
				} else if (rev < (_r.scUiRev || 0)) {
					versionAction = "stale"
				}
			}
			if (versionAction === "stale") return
			if (versionAction === "ambiguous") {
				if (typeof scUiPending !== "undefined" && scUiPending > 0) {
					if (_r) _r.scScopeNeedRefresh = true
				} else {
					scCall("", function() {})
				}
				return
			}
			const scopeStripped = scope !== scScope || scScopePending > 0
			if (scopeStripped) delete reply.scope
			const freshForCallback = typeof scUiWriteGen === "undefined" || readGen === scUiWriteGen
			const freshRead = !startedDuringWrite && (typeof scUiPending === "undefined" || scUiPending === 0) && freshForCallback
			let pendingTap = ""
			if (freshRead) {
				if (revEnforced) {
					const curEpoch = _r.scUiEpoch || ""
					const retired = _r.scRetiredEpochs || (_r.scRetiredEpochs = {})
					if (versionAction === "epoch_reset") {
						if (curEpoch) retired[curEpoch] = true
						_r.scUiEpoch = epoch
						_r.scUiEpochGen = (_r.scUiEpochGen || 0) + 1
						_r.scUiRev = rev
						if (typeof scUiDigest !== "undefined") scUiDigest = ""
					} else {
						if (epoch && !curEpoch) {
							_r.scUiEpoch = epoch
							_r.scUiEpochGen = (_r.scUiEpochGen || 0) + 1
						}
						if (rev > (_r.scUiRev || 0)) _r.scUiRev = rev
					}
					_r.scUiLowPollCount = 0
					_r.scUiLowPollLast = 0
				}
				if (typeof scUiAppliedSeq !== "undefined") scUiAppliedSeq++
				const prevLoggedIn = typeof scLoggedIn !== "undefined" && Array.isArray(scLoggedIn) ? scLoggedIn.slice() : null
				scApply(reply)
				if (typeof scSyncLoginDialog === "function") scSyncLoginDialog(reply, prevLoggedIn)
				else if (typeof scLogin !== "undefined" && scLogin && ((Array.isArray(reply.sources) && reply.sources.indexOf(scLogin) < 0) || ((!Array.isArray(prevLoggedIn) || prevLoggedIn.indexOf(scLogin) < 0) && Array.isArray(reply.loggedIn) && reply.loggedIn.indexOf(scLogin) >= 0))) {
					scLogin = ""
					if (typeof scLoginOpen !== "undefined") scLoginOpen = ""
					if (_r) { _r.scLoginOpen = ""; _r.scLoginReqGen = (_r.scLoginReqGen || 0) + 1 }
				}
				const authSources = Array.isArray(reply.sources)
				const authLogin = Array.isArray(reply.loggedIn)
				if (_r && _r.scPendingTap) {
					const pt = _r.scPendingTap
					const ptPending = typeof scSourceWritePending === "function" ? scSourceWritePending(pt) : false
					if (!ptPending) {
						if (authSources && reply.sources.indexOf(pt) < 0) {
							_r.scPendingTap = ""
						} else if (authSources && authLogin && reply.sources.indexOf(pt) >= 0) {
							pendingTap = pt
							_r.scPendingTap = ""
						}
					}
				}
				const hasSources = reply.sources === undefined || authSources
				const hasLogin = typeof scLoggedIn === "undefined" || authLogin
				const sfRetry = typeof scSearchFieldsRetry !== "undefined" && scSearchFieldsRetry
				if (!pendingTap && !(_r && _r.scPendingTap) && !sfRetry && hasSources && hasLogin && !scopeStripped && !scScopePending && typeof x.getResponseHeader === "function") {
					const dig = x.getResponseHeader("X-UI-Digest") || ""
					if (dig && typeof scUiDigest !== "undefined") { scUiDigest = dig; scUiAppliedAt = Date.now() }
				} else if (((_r && _r.scPendingTap) || sfRetry || !hasSources || !hasLogin) && typeof scUiDigest !== "undefined") {
					scUiDigest = ""
				}
			}
			if (done) done(reply, freshForCallback)
			if (pendingTap) scOpen(pendingTap)
		}
		if (onSend) onSend()
		x.send()
	}
	property bool scUsbPreparing: false
	property string scUsbPrepareKind: "usb"
	property string scUsbPrepareState: ""
	property int scUsbPrepareDone: 0
	property int scUsbPrepareTotal: 0
	property string scUsbPrepareError: ""
	readonly property var scBrowseProp: Planck.getProperty("/GUI/ShowBrowseView")
	function scBrowserVisible() {
		return !!(root.scBrowseProp && root.scBrowseProp.translator && root.scBrowseProp.translator.state) ||
			!!(typeof PlanckGUI !== "undefined" && PlanckGUI.views && PlanckGUI.views.sourceScreenView && PlanckGUI.views.sourceScreenView.visible)
	}
	// Digits in groups of three. Not a zero-width global replace: Qt 6.7.2's V4 engine puts the separator in twice for that ("6,,031").
	function scFormatCount(n) {
		const s = "" + (n > 0 ? (n - (n % 1)) : 0)
		if (!/^\\d+$/.test(s)) return s
		let out = ""
		for (let i = 0; i < s.length; i++) out += (i > 0 && (s.length - i) % 3 === 0 ? "," : "") + s[i]
		return out
	}
	function scUsbLoadingText() {
		if (root.scUsbPrepareError) return root.scT(root.scUsbPrepareError)
		// A first import too large for the mount goes on after it, and a remount opens it (#301);
		// Waiting keeps the existing banner visible until publication is safe.
		if (root.scUsbPrepareState === "publishing") return root.scT("Opening rekordbox library…")
		if (root.scUsbPrepareState === "waiting") return root.scT("Waiting for other decks to finish…")
		const base = root.scUsbPrepareState === "importing" ? root.scT("Importing rekordbox library…") :
			root.scUsbPrepareKind === "sd" ? root.scT("Loading SD card…") : root.scT("Loading USB…")
		if (root.scUsbPrepareTotal > 0) return base + " (" + root.scFormatCount(root.scUsbPrepareDone) + " / " + root.scFormatCount(root.scUsbPrepareTotal) + ")"
		return base
	}
	Timer { interval: 2000; repeat: true; running: root.scUsbPreparing && root.scBrowserVisible(); onTriggered: root.scCall() }
	property var scUiPoll: null
	property int scScopePending: 0
	property bool scTidalLogoutPending: false
	property string scUiPollScope: ""
	property real scUiPollAt: 0
	property string scUiDigest: ""
	property real scUiAppliedAt: 0
	property string scClientId: "qml-" + Date.now() + "-" + Math.floor(Math.random() * 1000000)
	property int scUiWriteSeq: 0
	property int scUiAppliedSeq: 0
	property int scUiRev: 0
	property string scUiEpoch: ""
	property int scUiEpochGen: 0
	property int scUiPollEpochGen: 0
	property var scRetiredEpochs: ({})
	property int scUiLowPollCount: 0
	property int scUiLowPollLast: 0
	property int scLoginReqGen: 0
	property string scPendingTap: ""
	property bool scScopeNeedRefresh: false
	property int scUiWriteGen: 0
	property int scUiPollGen: 0
	property int scUiPending: 0
	property var scUiQueue: []
	property bool scUiSending: false
	property real scUiSendingAt: 0
	property int scUiSendToken: 0
	property var scUiSendXhr: null
	property string scUiSendingQuery: ""
	property bool scUiHadError: false
	property bool scRestartPending: false
	function scUiReplyRev(xhr, reply) {
		const parse = function(v) {
			if (typeof v === "number") return Number.isInteger(v) && v > 0 && v <= 9007199254740991 ? v : 0
			if (typeof v === "string") {
				const s = v.trim()
				if (!/^[1-9][0-9]*$/.test(s)) return 0
				const n = Number(s)
				return Number.isSafeInteger(n) && n > 0 ? n : 0
			}
			return 0
		}
		const hasBody = !!(reply && typeof reply === "object" && Object.prototype.hasOwnProperty.call(reply, "rev"))
		const bodyRev = hasBody ? parse(reply.rev) : 0
		const hdrRaw = xhr && typeof xhr.getResponseHeader === "function" ? String(xhr.getResponseHeader("X-UI-Rev") || "").trim() : ""
		const hdrRev = hdrRaw ? parse(hdrRaw) : 0
		if (hasBody && bodyRev <= 0) return 0
		if (hdrRaw && hdrRev <= 0) return 0
		if (bodyRev > 0 && hdrRev > 0 && bodyRev !== hdrRev) return 0
		return bodyRev > 0 ? bodyRev : hdrRev
	}
	function scSourceWritePending(id) {
		const _r = typeof root !== "undefined" && root ? root : null
		const pat = id ? new RegExp("(?:^|&)(?:sources=|source_" + id + "=)") : /(?:^|&)(?:sources=|source_)/
		if (typeof scUiSending !== "undefined" && scUiSending && _r && pat.test(_r.scUiSendingQuery || "")) return true
		if (typeof scUiQueue !== "undefined" && Array.isArray(scUiQueue) && scUiQueue.some(q => q && pat.test(q.query || ""))) return true
		return false
	}
	function scSyncLoginDialog(v, prevLoggedIn) {
		if (!v || typeof scLogin === "undefined" || !scLogin) return
		const id = scLogin
		const disabled = Array.isArray(v.sources) && v.sources.indexOf(id) < 0
		const wasIn = Array.isArray(prevLoggedIn) && prevLoggedIn.indexOf(id) >= 0
		const signedIn = !wasIn && Array.isArray(v.loggedIn) && v.loggedIn.indexOf(id) >= 0
		if (disabled || signedIn) {
			scLogin = ""
			if (typeof scLoginOpen !== "undefined") scLoginOpen = ""
			if (typeof root !== "undefined" && root) {
				root.scLoginOpen = ""
				root.scLoginReqGen = (root.scLoginReqGen || 0) + 1
			}
		}
	}
	function scUiSyncPending() {
		scUiPending = (scUiSending ? 1 : 0) + scUiQueue.length + (typeof scTunnelPending !== "undefined" ? scTunnelPending : 0)
	}
	function scApplyQuery(query) {
		if (!query) return
		const parts = String(query).split("&")
		for (let i = 0; i < parts.length; i++) {
			const eq = parts[i].indexOf("=")
			if (eq < 0) continue
			const key = parts[i].slice(0, eq)
			const val = decodeURIComponent(parts[i].slice(eq + 1))
			const on = val === "1" || val === "true"
			if (key === "lang" && val) scLang = val
			else if (key === "waveform" && val) scWave = val
			else if (key === "quality" && val) scQuality = val
			else if (key === "neteaseMode" && val) scNeteaseMode = val
			else if (key === "spotifySource" && val) scSpotifySource = val
			else if (key === "stemsTarget" && val) scStemsTarget = val
			else if (key === "broadcast") scBroadcastOn = on
			else if (key === "prolinkShare") scProlinkShare = on
			else if (key === "remoteLoad") scRemoteLoad = on
			else if (key === "bpmDecimals") scBpmDecimals = parseInt(val) === 1 ? 1 : 2
			else if (key === "restoreBpmOnUnsync") scRestoreBpmOnUnsync = on
			else if (key === "masterLimiter") scMasterLimiter = on
			else if (key === "autoGain") scAutoGain = on
			else if (key === "phonoA" || key === "phono_a") scPhonoA = scIsPlayerBoard ? (val || "line") : "line"
			else if (key === "phonoB" || key === "phono_b") scPhonoB = scIsPlayerBoard ? (val || "line") : "line"
			else if (key === "upfaderEcho") {
				scUpfaderEcho = on
				if (scHasMixer && scTransitionFxView && !!scTransitionFxView.enabled !== on)
					scTransitionFxView.enabled = on
			}
			else if (key === "stemsEqMode") scStemsEqMode = on
			else if (key === "pioneerFx") scPioneerFx = val || "off"
			else if (key === "colorFxSlot") { if (["echo", "wash", "noise", "filter", "all"].indexOf(val) >= 0) scColorFxSlot = val }
			else if (key === "fxTimeMode") scFxMsApply(val, scFxTimeMs)
			else if (key === "fxTimeMs") scFxMsApply(scFxTimeMode, val)
			else if (key === "fxSelectTimeoutMs") { const t = parseInt(val); if (!isNaN(t) && [0, 1500, 3000, 5000, 8000].indexOf(t) >= 0) scFxSelectTimeoutMs = t }
			else if (key === "fxKnobStep") { const s = parseInt(val); if (!isNaN(s) && [1, 2, 3, 4, 6].indexOf(s) >= 0) scFxKnobStep = s }
			else if (key === "beatJumpPads") scBeatJumpPads = on
			else if (key === "pitchBendBeatJump") scPitchBendBeatJump = on
			else if (key === "swapLoopOrder") scSwapLoopOrder = on
			else if (key === "syncGuardPct") scSyncGuardPct = parseInt(val) || 0
			else if (key === "browserDualColumn") scDualColumn = on
			else if (key === "tracklistWaveform") scTracklistWaveform = on
			else if (key === "omniSource") scOmniSource = on
			else if (key === "cueCountdown") scCueCountdown = on
			else if (key === "driveProtect") scDriveProtect = on
			else if (key === "uiScale") scUIScale = parseInt(val) || 100
			else if (key === "sdHighSpeed") scSdHighSpeed = on
			else if (key === "ledBrightness") scLedBrightness = parseInt(val) || 100
			else if (key === "shadowMode" && val) scShadowMode = val
			else if (key === "consoleLineView") scConsoleLine = scConsoleLineBoard && on
			else if (key === "consoleDecks") scShowConsole = scIsPlayerBoard && scFourDeckOn && on
			else if (key === "shareDecks") scShareDecks = scIsPlayerBoard && on
			else if (key === "rbLibraryView" && val) scRbLibraryView = val
			else if (key === "searchFields" || key === "search_fields") {
				if (typeof scNormalizeSearchFields === "function") {
					const next = scNormalizeSearchFields(val)
					if (!scSameItems(scSearchFields, next)) scSearchFields = next
					scSearchFieldsRestored = true
				}
			}
			else if (key === "jogInvertLeft") { scReverseJogLeft = on; if (typeof scSyncReverseJog === "function") scSyncReverseJog(true) }
			else if (key === "jogInvertRight") { scReverseJogRight = on; if (typeof scSyncReverseJog === "function") scSyncReverseJog(true) }
			else if (key === "sources") {
				const configurable = ["tidal", "netease", "spotify", "deezer", "soundcloud", "beatport", "applemusic"]
				const list = val ? val.split(",").filter(Boolean) : []
				const extras = Array.isArray(scSources) ? scSources.filter(s => configurable.indexOf(s) < 0 && list.indexOf(s) < 0) : []
				const next = list.concat(extras)
				if (!scSameItems(scSources, next)) scSources = next
			}
			else if (key.indexOf("source_") === 0) {
				const configurable = ["tidal", "netease", "spotify", "deezer", "soundcloud", "beatport", "applemusic"]
				const id = key.slice(7)
				if (configurable.indexOf(id) >= 0 && Array.isArray(scSources)) {
					const saved = scSources.filter(s => configurable.indexOf(s) >= 0 && s !== id)
					if (on) saved.push(id)
					const extras = scSources.filter(s => configurable.indexOf(s) < 0)
					const next = saved.concat(extras)
					if (!scSameItems(scSources, next)) scSources = next
				}
			}
			else if (key.indexOf("mixstreamFx") === 0 && key.length === 12) {
				const idx = parseInt(key.slice(11)) - 1
				if (idx >= 0 && idx < 4 && val) {
					const next = (scMixstreamFx && scMixstreamFx.length === 4 ? scMixstreamFx : ["Echo", "Flanger", "Delay", "Phaser"]).slice()
					next[idx] = val
					scMixstreamFx = next
				}
			}
			else if (key === "mixstreamFx" && val) {
				const fx = val.split(",").map(s => s.trim()).filter(Boolean)
				if (fx.length === 4) scMixstreamFx = fx
			}
			else if (key === "deckBarAction") {
				if (["slip", "beatjump", "off"].indexOf(val) >= 0) root.scDeckBarAction = val
			}
			else if (key === "rollHideTriplets") root.scRollHideTriplets = on
			else if (key.indexOf("padModeSlot") === 0 && key.length === 12) {
				const idx = parseInt(key.slice(11)) - 1
				const valid = ["Default", "CUES", "LOOPS", "AUTO", "ROLL", "SLICER", "FIXED", "SAMPLER", "STEMS", "BEAT_JUMP"]
				if (idx >= 0 && idx < 4 && valid.indexOf(val) >= 0) {
					const next = (root.scPadModeSlots && root.scPadModeSlots.length === 4 ? root.scPadModeSlots : ["Default", "Default", "Default", "Default"]).slice()
					next[idx] = val
					root.scPadModeSlots = next
				}
			}
			else if (key === "padModeSlots" && val) {
				const valid = ["Default", "CUES", "LOOPS", "AUTO", "ROLL", "SLICER", "FIXED", "SAMPLER", "STEMS", "BEAT_JUMP"]
				const pm = val.split(",").map(s => s.trim()).filter(Boolean)
				if (pm.length === 4 && pm.every(m => valid.indexOf(m) >= 0)) root.scPadModeSlots = pm
			}
		}
	}
	function scUiFlush() {
		if (scUiSending) {
			if (Date.now() - scUiSendingAt < 20000) return
			scUiSendToken++
			scUiWriteGen++
			if (scUiSendXhr) { try { scUiSendXhr.abort() } catch (e) {} }
			scUiSendXhr = null
			scUiSending = false
			if (typeof root !== "undefined" && root) {
				const abortedQuery = root.scUiSendingQuery || ""
				root.scUiSendingQuery = ""
				if (root.scPendingTap) {
					const pt = root.scPendingTap
					const touched = new RegExp("(?:^|&)(?:sources=|source_" + pt + "=)").test(abortedQuery)
					const ptPending = typeof scSourceWritePending === "function" ? scSourceWritePending(pt) : scUiQueue.some(q => q && new RegExp("(?:^|&)(?:sources=|source_" + pt + "=)").test(q.query || ""))
					if (touched && !ptPending) root.scPendingTap = ""
				}
			}
			scUiHadError = true
		}
		if (!scUiQueue.length) {
			scUiSyncPending()
			if (scUiPending === 0 && typeof root !== "undefined" && root && !root.scBtSending && root.scRestartPending) {
				root.scRestartPending = false
				if (typeof Planck !== "undefined" && Planck && typeof Planck.quit === "function")
					Planck.quit(QuitReasons.AnalyticsChange, false)
			}
			return
		}
		const item = scUiQueue.shift()
		scUiSending = true
		scUiSendingAt = Date.now()
		scUiSyncPending()
		const token = ++scUiSendToken
		const gen = scUiWriteGen
		const _rf = typeof root !== "undefined" && root ? root : null
		const reqEpochGen = _rf ? (_rf.scUiEpochGen || 0) : 0
		if (_rf) _rf.scUiSendingQuery = item.query || ""
		const scope = scScopePending ? "" : scScope
		const x = new XMLHttpRequest()
		scUiSendXhr = x
		x.open("POST", "http://127.0.0.1:8080/v1/enginex/ui?" + item.query)
		if (typeof x.setRequestHeader === "function") {
			const cid = typeof scClientId !== "undefined" && scClientId ? scClientId : ""
			const seq = typeof scUiWriteSeq !== "undefined" ? ++scUiWriteSeq : 0
			if (cid && seq > 0) {
				x.setRequestHeader("X-UI-Client-Id", cid)
				x.setRequestHeader("X-UI-Write-Seq", String(seq))
			}
		}
		x.onreadystatechange = function() {
			if (x.readyState !== 4 || token !== scUiSendToken) return
			scUiSending = false
			if (_rf) _rf.scUiSendingQuery = ""
			scUiSendXhr = null
			let reply = null
			if (x.status === 200) {
				try {
					const parsed = JSON.parse(x.responseText)
					if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) reply = parsed
				} catch (e) {}
			}
			if (x.status !== 200 || !reply) {
				if (_rf && _rf.scPendingTap) {
					const pt = _rf.scPendingTap
					const touchesTap = new RegExp("(?:^|&)(?:sources=|source_" + pt + "=)").test(item.query || "")
					const ptPending = typeof scSourceWritePending === "function" ? scSourceWritePending(pt) : scUiQueue.some(q => q && new RegExp("(?:^|&)(?:sources=|source_" + pt + "=)").test(q.query || ""))
					if (touchesTap && !ptPending) _rf.scPendingTap = ""
				}
				scUiHadError = true
				if (scUiQueue.length > 0) { scUiFlush(); return }
				scUiHadError = false
				scUiWriteGen++
				scUiSyncPending()
				if (typeof root !== "undefined" && root && root.scRestartPending) {
					if (scUiPending === 0 && !root.scBtSending) {
						root.scRestartPending = false
						if (typeof Planck !== "undefined" && Planck && typeof Planck.quit === "function")
							Planck.quit(QuitReasons.AnalyticsChange, false)
					}
					return
				}
				if (typeof root !== "undefined" && root && root.scScopeNeedRefresh) root.scScopeNeedRefresh = false
				scUiDigest = ""
				scCall("")
				return
			}
			if (reply.fxSelectorReady) {
				if (scUiQueue.length > 0) {
					if (item.done) item.done(reply, false)
					scUiFlush()
					return
				}
				scUiHadError = false
				scUiSyncPending()
				if (item.done) item.done(reply, true)
				if (typeof root !== "undefined" && root && root.scRestartPending) {
					if (scUiPending === 0 && !root.scBtSending) {
						root.scRestartPending = false
						if (typeof Planck !== "undefined" && Planck && typeof Planck.quit === "function")
							Planck.quit(QuitReasons.AnalyticsChange, false)
					}
					return
				}
				if (scUiPending === 0 && typeof root !== "undefined" && root && root.scScopeNeedRefresh && !scScopePending) {
					root.scScopeNeedRefresh = false
					scUiDigest = ""
					scCall("")
				}
				return
			}
			const revEnforced = !!(_rf && typeof _rf.scUiRev === "number")
			const rev = typeof scUiReplyRev === "function" ? scUiReplyRev(x, reply) : 0
			const bodyEp = reply && typeof reply.epoch === "string" ? reply.epoch.trim() : ""
			const hdrEp = typeof x.getResponseHeader === "function" ? String(x.getResponseHeader("X-UI-Epoch") || "").trim() : ""
			const epoch = bodyEp || hdrEp
			let versionAction = "accept"
			if (revEnforced) {
				if (rev <= 0 || (bodyEp && hdrEp && bodyEp !== hdrEp)) {
					versionAction = "invalid"
				} else {
					const curEpoch = _rf.scUiEpoch || ""
					const retired = _rf.scRetiredEpochs || (_rf.scRetiredEpochs = {})
					if (epoch) {
						if (retired[epoch]) versionAction = "stale"
						else if (curEpoch && epoch !== curEpoch) versionAction = reqEpochGen < (_rf.scUiEpochGen || 0) ? "ambiguous" : "epoch_reset"
						else if (rev < (_rf.scUiRev || 0)) versionAction = "stale"
					} else if (rev < (_rf.scUiRev || 0)) {
						versionAction = "stale"
					}
				}
			}
			if (versionAction === "invalid" || versionAction === "stale" || versionAction === "ambiguous") {
				if (scUiQueue.length > 0) { scUiFlush(); return }
				scUiHadError = false
				scUiWriteGen++
				scUiSyncPending()
				if (typeof root !== "undefined" && root && root.scRestartPending) {
					if (scUiPending === 0 && !root.scBtSending) {
						root.scRestartPending = false
						if (typeof Planck !== "undefined" && Planck && typeof Planck.quit === "function")
							Planck.quit(QuitReasons.AnalyticsChange, false)
					}
					return
				}
				if (versionAction === "ambiguous") {
					if (scUiPending > 0) {
						if (_rf) _rf.scScopeNeedRefresh = true
					} else {
						scCall("", function() {})
					}
				} else {
					scUiDigest = ""
					scCall("")
				}
				return
			}
			const scopeStripped = scope !== scScope || scScopePending > 0
			if (scopeStripped) delete reply.scope
			if (reply.ledBrightness !== undefined && typeof scLedBrightnessSaved !== "undefined") {
				const confirmedBrt = parseInt(reply.ledBrightness) || 100
				if (scLedBrightnessSaved !== confirmedBrt) {
					scLedBrightnessSaved = confirmedBrt
					if (typeof scPadBrightnessDelay !== "undefined" && scPadBrightnessDelay)
						scPadBrightnessDelay.restart()
				}
			}
			if (revEnforced) {
				const curEpoch = _rf.scUiEpoch || ""
				const retired = _rf.scRetiredEpochs || (_rf.scRetiredEpochs = {})
				if (versionAction === "epoch_reset") {
					if (curEpoch) retired[curEpoch] = true
					_rf.scUiEpoch = epoch
					_rf.scUiEpochGen = (_rf.scUiEpochGen || 0) + 1
					_rf.scUiRev = rev
					scUiDigest = ""
				} else {
					if (epoch && !curEpoch) {
						_rf.scUiEpoch = epoch
						_rf.scUiEpochGen = (_rf.scUiEpochGen || 0) + 1
					}
					if (rev > (_rf.scUiRev || 0)) _rf.scUiRev = rev
				}
				_rf.scUiLowPollCount = 0
				_rf.scUiLowPollLast = 0
			}
			if (scUiQueue.length > 0) {
				let openTarget = ""
				const prevLoggedIn = typeof scLoggedIn !== "undefined" && Array.isArray(scLoggedIn) ? scLoggedIn.slice() : null
				if (Array.isArray(reply.loggedIn) && typeof scLoggedIn !== "undefined" && (typeof scSameItems !== "function" || !scSameItems(scLoggedIn, reply.loggedIn)))
					scLoggedIn = reply.loggedIn
				if (typeof scSyncLoginDialog === "function") scSyncLoginDialog(reply, prevLoggedIn)
				else if (typeof scLogin !== "undefined" && scLogin && ((Array.isArray(reply.sources) && reply.sources.indexOf(scLogin) < 0) || ((!Array.isArray(prevLoggedIn) || prevLoggedIn.indexOf(scLogin) < 0) && Array.isArray(reply.loggedIn) && reply.loggedIn.indexOf(scLogin) >= 0))) {
					scLogin = ""
					if (typeof scLoginOpen !== "undefined") scLoginOpen = ""
					if (_rf) { _rf.scLoginOpen = ""; _rf.scLoginReqGen = (_rf.scLoginReqGen || 0) + 1 }
				}
				if (_rf && _rf.scPendingTap) {
					const pt = _rf.scPendingTap
					const ptPending = typeof scSourceWritePending === "function" ? scSourceWritePending(pt) : scUiQueue.some(q => q && new RegExp("(?:^|&)(?:sources=|source_" + pt + "=)").test(q.query || ""))
					if (!ptPending) {
						if (Array.isArray(reply.sources) && reply.sources.indexOf(pt) < 0) {
							_rf.scPendingTap = ""
						} else if (Array.isArray(reply.sources) && reply.sources.indexOf(pt) >= 0 && Array.isArray(reply.loggedIn)) {
							openTarget = pt
							_rf.scPendingTap = ""
						}
					}
				}
				if (item.done) item.done(reply, false)
				scUiFlush()
				if (openTarget) scOpen(openTarget)
				return
			}
			scUiHadError = false
			scUiSyncPending()
			let pendingTap = ""
			if (scUiPending === 0 && gen === scUiWriteGen) {
				scUiWriteGen++
				if (typeof scUiAppliedSeq !== "undefined") scUiAppliedSeq++
				const prevLoggedIn = typeof scLoggedIn !== "undefined" && Array.isArray(scLoggedIn) ? scLoggedIn.slice() : null
				scApply(reply)
				if (typeof scSyncLoginDialog === "function") scSyncLoginDialog(reply, prevLoggedIn)
				else if (typeof scLogin !== "undefined" && scLogin && ((Array.isArray(reply.sources) && reply.sources.indexOf(scLogin) < 0) || ((!Array.isArray(prevLoggedIn) || prevLoggedIn.indexOf(scLogin) < 0) && Array.isArray(reply.loggedIn) && reply.loggedIn.indexOf(scLogin) >= 0))) {
					scLogin = ""
					if (typeof scLoginOpen !== "undefined") scLoginOpen = ""
					if (_rf) { _rf.scLoginOpen = ""; _rf.scLoginReqGen = (_rf.scLoginReqGen || 0) + 1 }
				}
				const authSources = Array.isArray(reply.sources)
				const authLogin = Array.isArray(reply.loggedIn)
				const hasSources = reply.sources === undefined || authSources
				const hasLogin = typeof scLoggedIn === "undefined" || authLogin
				if (_rf && _rf.scPendingTap) {
					const pt = _rf.scPendingTap
					if (authSources && reply.sources.indexOf(pt) < 0) {
						_rf.scPendingTap = ""
					} else if (authSources && authLogin && reply.sources.indexOf(pt) >= 0) {
						pendingTap = pt
						_rf.scPendingTap = ""
					}
				}
				const sfRetry = typeof scSearchFieldsRetry !== "undefined" && scSearchFieldsRetry
				if (!pendingTap && !(_rf && _rf.scPendingTap) && !sfRetry && hasSources && hasLogin && !scopeStripped && !scScopePending && typeof x.getResponseHeader === "function") {
					const dig = x.getResponseHeader("X-UI-Digest") || ""
					if (dig && typeof scUiDigest !== "undefined") { scUiDigest = dig; scUiAppliedAt = Date.now() }
				} else if (((_rf && _rf.scPendingTap) || sfRetry || !hasSources || !hasLogin) && typeof scUiDigest !== "undefined") {
					scUiDigest = ""
				}
			}
			if (item.done) item.done(reply, true)
			if (typeof root !== "undefined" && root && root.scRestartPending) {
				if (scUiPending === 0 && !root.scBtSending) {
					root.scRestartPending = false
					if (typeof Planck !== "undefined" && Planck && typeof Planck.quit === "function")
						Planck.quit(QuitReasons.AnalyticsChange, false)
				}
				return
			}
			if (pendingTap) scOpen(pendingTap)
			if (scUiPending === 0 && typeof root !== "undefined" && root && root.scScopeNeedRefresh && !scScopePending) {
				root.scScopeNeedRefresh = false
				scUiDigest = ""
				scCall("")
			}
		}
		if (item.onSend) item.onSend()
		x.send()
	}
	function scUiPollReply() {
		if (scUiPoll.readyState !== 4 || scUiPoll.status !== 200) return
		if (typeof scUiPending !== "undefined" && (scUiPending > 0 || scUiPollGen !== scUiWriteGen)) return
		const scopeStripped = !!(scScopePending || scUiPollScope !== scScope)
		const _rp = typeof root !== "undefined" && root ? root : null
		const reqEpochGen = _rp ? (_rp.scUiPollEpochGen || 0) : 0
		const revEnforced = !!(_rp && typeof _rp.scUiRev === "number")
		const hdrEpoch = typeof scUiPoll.getResponseHeader === "function" ? String(scUiPoll.getResponseHeader("X-UI-Epoch") || "").trim() : ""
		const hdrRevRaw = typeof scUiPoll.getResponseHeader === "function" ? String(scUiPoll.getResponseHeader("X-UI-Rev") || "").trim() : ""
		const hdrRev = hdrRevRaw ? (typeof scUiReplyRev === "function" ? scUiReplyRev(scUiPoll, null) : (/^[1-9][0-9]*$/.test(hdrRevRaw) ? Number(hdrRevRaw) : 0)) : 0
		if (revEnforced) {
			const curEpoch = _rp.scUiEpoch || ""
			const retired = _rp.scRetiredEpochs || (_rp.scRetiredEpochs = {})
			if (hdrEpoch && retired[hdrEpoch]) return
			if (hdrRevRaw && hdrRev <= 0) {
				if (typeof scUiDigest !== "undefined") scUiDigest = ""
				if (typeof scCall === "function") scCall("")
				return
			}
			if (hdrRev > 0 && hdrRev < (_rp.scUiRev || 0) && (!hdrEpoch ? true : (!curEpoch || hdrEpoch === curEpoch))) {
				if (hdrEpoch || curEpoch) return
				const lowLast = _rp.scUiLowPollLast || 0
				const lowCnt = lowLast > 0 && hdrRev >= lowLast ? ((_rp.scUiLowPollCount || 0) + 1) : 1
				if (lowCnt < 3) {
					_rp.scUiLowPollLast = hdrRev
					_rp.scUiLowPollCount = lowCnt
					return
				}
			}
		}
		const epochChanged = !!(revEnforced && hdrEpoch && (_rp.scUiEpoch || "") && hdrEpoch !== _rp.scUiEpoch)
		const needTapSync = !!(_rp && _rp.scPendingTap)
		// Unchanged settings (stream-sync's digest): skip the parse and the writes,
		// but re-apply every 30 s in case a local change raced a reply.
		const digest = scUiPoll.getResponseHeader("X-UI-Digest") || "", now = Date.now()
		if (!scopeStripped && !needTapSync && !epochChanged && digest && digest === scUiDigest && now - scUiAppliedAt < 30000 && (!revEnforced || (hdrRev > 0 && hdrRev >= (_rp.scUiRev || 0)))) {
			if (revEnforced) { _rp.scUiLowPollCount = 0; _rp.scUiLowPollLast = 0 }
			scEnsureTidal(); if (typeof scDeckClockWatch === "function") scDeckClockWatch(); return
		}
		const prevScope = scScope
		const wasLoaded = typeof scUiLoaded !== "undefined" && scUiLoaded
		const wasIn = wasLoaded && prevScope && prevScope !== "tidal" && Array.isArray(scLoggedIn) ? scLoggedIn.indexOf(prevScope) >= 0 : null
		let reply = null
		try {
			const parsed = JSON.parse(scUiPoll.responseText)
			if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) reply = parsed
		} catch (e) {}
		if (!reply) return
		const rev = typeof scUiReplyRev === "function" ? scUiReplyRev(scUiPoll, reply) : 0
		const bodyEp = reply && typeof reply.epoch === "string" ? reply.epoch.trim() : ""
		const epoch = bodyEp || hdrEpoch
		if (revEnforced && (rev <= 0 || (bodyEp && hdrEpoch && bodyEp !== hdrEpoch))) {
			if (typeof scUiDigest !== "undefined") scUiDigest = ""
			if (typeof scCall === "function") scCall("")
			return
		}
		let versionAction = "accept"
		if (revEnforced) {
			const curEpoch = _rp.scUiEpoch || ""
			const retired = _rp.scRetiredEpochs || (_rp.scRetiredEpochs = {})
			if (epoch) {
				if (retired[epoch]) versionAction = "stale"
				else if (curEpoch && epoch !== curEpoch) versionAction = reqEpochGen < (_rp.scUiEpochGen || 0) ? "ambiguous" : "epoch_reset"
				else if (rev < (_rp.scUiRev || 0)) versionAction = "stale"
			} else if (rev < (_rp.scUiRev || 0)) {
				if (curEpoch) {
					versionAction = "stale"
				} else {
					const lowLast = _rp.scUiLowPollLast || 0
					const lowCnt = lowLast > 0 && rev >= lowLast ? ((_rp.scUiLowPollCount || 0) + 1) : 1
					_rp.scUiLowPollLast = rev
					_rp.scUiLowPollCount = lowCnt
					versionAction = lowCnt >= 3 ? "epoch_reset" : "stale"
				}
			}
		}
		if (versionAction === "stale") return
		if (versionAction === "ambiguous") {
			if (typeof scCall === "function") scCall("", function() {})
			return
		}
		if (scopeStripped) delete reply.scope
		if (revEnforced) {
			const curEpoch = _rp.scUiEpoch || ""
			const retired = _rp.scRetiredEpochs || (_rp.scRetiredEpochs = {})
			if (versionAction === "epoch_reset") {
				if (curEpoch) retired[curEpoch] = true
				if (epoch !== curEpoch) {
					_rp.scUiEpoch = epoch
					_rp.scUiEpochGen = (_rp.scUiEpochGen || 0) + 1
				}
				_rp.scUiRev = rev
				if (typeof scUiDigest !== "undefined") scUiDigest = ""
			} else {
				if (epoch && !curEpoch) {
					_rp.scUiEpoch = epoch
					_rp.scUiEpochGen = (_rp.scUiEpochGen || 0) + 1
				}
				if (rev > (_rp.scUiRev || 0)) _rp.scUiRev = rev
			}
			_rp.scUiLowPollCount = 0
			_rp.scUiLowPollLast = 0
		}
		if (typeof scUiAppliedSeq !== "undefined") scUiAppliedSeq++
		const prevLoggedIn = typeof scLoggedIn !== "undefined" && Array.isArray(scLoggedIn) ? scLoggedIn.slice() : null
		scApply(reply)
		if (typeof scSyncLoginDialog === "function") scSyncLoginDialog(reply, prevLoggedIn)
		else if (typeof scLogin !== "undefined" && scLogin && ((Array.isArray(reply.sources) && reply.sources.indexOf(scLogin) < 0) || ((!Array.isArray(prevLoggedIn) || prevLoggedIn.indexOf(scLogin) < 0) && Array.isArray(reply.loggedIn) && reply.loggedIn.indexOf(scLogin) >= 0))) {
			scLogin = ""
			if (typeof scLoginOpen !== "undefined") scLoginOpen = ""
			if (_rp) { _rp.scLoginOpen = ""; _rp.scLoginReqGen = (_rp.scLoginReqGen || 0) + 1 }
		}
		const authSources = Array.isArray(reply.sources)
		const authLogin = Array.isArray(reply.loggedIn)
		const hasSources = reply.sources === undefined || authSources
		const hasLogin = typeof scLoggedIn === "undefined" || authLogin
		let pendingTap = ""
		if (_rp && _rp.scPendingTap) {
			const pt = _rp.scPendingTap
			if (authSources && reply.sources.indexOf(pt) < 0) {
				_rp.scPendingTap = ""
			} else if (authSources && authLogin && reply.sources.indexOf(pt) >= 0) {
				pendingTap = pt
				_rp.scPendingTap = ""
			}
		}
		if (pendingTap) scOpen(pendingTap)
		if (!scopeStripped && wasIn !== null && scScope === prevScope && Array.isArray(scLoggedIn) && (scLoggedIn.indexOf(prevScope) >= 0) !== wasIn) {
			if (typeof Planck !== "undefined" && Planck && Planck.librarianController && Planck.librarianController.streamingPlaylistsController)
				Planck.librarianController.streamingPlaylistsController.invalidateUI()
		}
		const sfRetry = typeof scSearchFieldsRetry !== "undefined" && scSearchFieldsRetry
		if (!(_rp && _rp.scPendingTap) && !sfRetry && hasSources && hasLogin && !scopeStripped && !scScopePending) { scUiDigest = digest; scUiAppliedAt = now }
		else if ((_rp && _rp.scPendingTap) || sfRetry || !hasSources || !hasLogin) { scUiDigest = "" }
	}
	function scApply(v) {
		scUsbPreparing = !!v.usbPreparing
		const up = v.usbPrepare || null
		scUsbPrepareKind = (up && up.kind) ? String(up.kind) : "usb"
		scUsbPrepareState = (up && up.state) ? String(up.state) : ""
		scUsbPrepareDone = (up && up.done) ? Number(up.done) : 0
		scUsbPrepareTotal = (up && up.total) ? Number(up.total) : 0
		scUsbPrepareError = (up && up.state === "error" && up.error) ? String(up.error) : ""
		if (v.fxSelectorAvailable !== undefined) {
			scFxMasterBypassed = !!v.fxSelectorAvailable
			scFxSelectorAvailable = scFxMasterBypassed && (Config.audio.fx.hasDJFx || Config.audio.fx.hasNHFx)
		}
		if (v.colorFxAvailable !== undefined) scColorFxAvailable = !!v.colorFxAvailable
		scEnsureTidal()
		if (v.version) scVersion = v.version
		if (v.buildTag !== undefined) scBuildTag = String(v.buildTag || "")
		if (v.language) scLang = v.language
		if (v.waveform) scWave = v.waveform
		scQuality = v.quality || "flac"
		scNeteaseMode = v.neteaseMode || "official"
		scSpotifySource = v.spotifySource || "auto"
		scStemsTarget = v.stemsTarget || "auto"
		scUpdateRepo = v.githubRepo || scUpdateRepo
		if (v.accessCode) scAccessCode = v.accessCode
		if (v.consoleUrl !== undefined) scConsoleUrl = v.consoleUrl || ""
		if (v.tunnel) scTunnelApply(v.tunnel)
		if (v.accessCode || v.lanStems !== undefined) root.scLanStemsInfo = v.lanStems || null
		scLanStems = root.scLanStemsLine ? root.scLanStemsLine(root.scLanStemsInfo, scLang) : ""
		scMasterLimiter = !!v.masterLimiter
		scAutoGain = !!v.autoGain
		scPhonoA = scIsPlayerBoard ? (v.phonoA || "line") : "line"
		scPhonoB = scIsPlayerBoard ? (v.phonoB || "line") : "line"
		if (Array.isArray(v.featuresOff)) scFeaturesOff = v.featuresOff
		if (v.shadowPausedFollow !== undefined) scHookFollows = v.shadowPausedFollow === true
		scAutoAnalyze = !!v.autoAnalyze
		scOmniSource = !!v.omniSource
		scRemoteLoad = !!v.remoteLoad
		scProlinkShare = !!v.prolinkShare
		scPlayer = !!v.player
		scDeckClock = !!v.deckClock
		scFourDeckRole = scIsPlayerBoard && v.fourDeckWaveform ? (v.fourDeckRoleActive || "") : ""
		if (typeof scDeckClockWatch === "function") scDeckClockWatch()
		scFourDeckOn = scIsPlayerBoard && !!v.fourDeckWaveform
		scConsoleLine = scConsoleLineBoard && !!v.consoleLineView
		scShowConsole = scIsPlayerBoard && !!v.consoleDecks
		scShareDecks = scIsPlayerBoard && !!v.shareDecks
		scFourDeckRoleSetting = v.fourDeckRole || "auto"
		if (scViewReady && typeof scSyncLinkedWaveforms === "function") scSyncLinkedWaveforms("apply")
		scShadowMode = v.shadowMode || "auto"
		scRbLibraryView = v.rbLibraryView || "folders"
		scKeepPlayhead(v.playhead || 0)
		if (typeof scSyncSearchFields === "function") {
			if (v && v.searchFields !== undefined) scSyncSearchFields(v.searchFields)
			else if (v && v.search_fields !== undefined) scSyncSearchFields(v.search_fields)
		}
		if (Array.isArray(v.sources) && !scSameItems(scSources, v.sources)) scSources = v.sources
		if (Array.isArray(v.loggedIn) && !scSameItems(scLoggedIn, v.loggedIn)) scLoggedIn = v.loggedIn
		scTidalLoggedIn = !!v.tidalLoggedIn
		scTidalSynthetic = !!v.tidalSynthetic
		if (v.scope !== undefined) scScope = v.scope
		scRekordboxName = v.rekordboxName || ""
		scWebdavOn = !!v.webdavOn
		scNasOn = !!v.nasOn
		if (JSON.stringify(v.webdav || []) !== JSON.stringify(scWebdav)) scWebdav = v.webdav || []
		if (JSON.stringify(v.nas || []) !== JSON.stringify(scNasServers)) scNasServers = v.nas || []
		if (JSON.stringify(v.linkedServers || []) !== JSON.stringify(scLinkedServers)) scLinkedServers = v.linkedServers || []
		scBroadcastOn = !!v.broadcastEnabled
		const prevUpfaderEcho = scUpfaderEcho
		scUpfaderEcho = !!v.upfaderEcho
		if (scHasMixer && scTransitionFxView && (!scUiLoaded || scUpfaderEcho !== prevUpfaderEcho)) {
			if (!!scTransitionFxView.enabled !== scUpfaderEcho)
				scTransitionFxView.enabled = scUpfaderEcho
		}
		if (typeof v === "string") scParseSettingsConf(v)
		else if (v) {
			if (v.cueCountdown !== undefined) scCueCountdown = !!v.cueCountdown
			else if (v.cue_countdown !== undefined) scCueCountdown = v.cue_countdown !== "0" && v.cue_countdown !== 0 && v.cue_countdown !== false
			if (v.driveProtect !== undefined) scDriveProtect = !!v.driveProtect
			else if (v.drive_protect !== undefined) scDriveProtect = v.drive_protect !== "0" && v.drive_protect !== 0 && v.drive_protect !== false
			if (v.bpmDecimals !== undefined) scBpmDecimals = parseInt(v.bpmDecimals) === 1 ? 1 : 2
			else if (v.bpm_decimals !== undefined) scBpmDecimals = parseInt(v.bpm_decimals) === 1 ? 1 : 2
			if (v.browserDualColumn !== undefined) scDualColumn = !!v.browserDualColumn
			else if (v.browser_dual_column !== undefined) scDualColumn = v.browser_dual_column === "1" || v.browser_dual_column === 1 || v.browser_dual_column === true
			if (v.tracklistWaveform !== undefined) scTracklistWaveform = !!v.tracklistWaveform
			else if (v.tracklist_waveform !== undefined) scTracklistWaveform = v.tracklist_waveform === "1" || v.tracklist_waveform === 1 || v.tracklist_waveform === true
			if (v.syncGuardPct !== undefined) scSyncGuardPct = parseInt(v.syncGuardPct) || 0
			else if (v.sync_guard_pct !== undefined) scSyncGuardPct = parseInt(v.sync_guard_pct) || 0
			if (v.swapLoopOrder !== undefined) scSwapLoopOrder = !!v.swapLoopOrder
			else if (v.swap_loop_order !== undefined) scSwapLoopOrder = v.swap_loop_order === "1" || v.swap_loop_order === 1 || v.swap_loop_order === true
			if (v.jogInvertLeft !== undefined) scReverseJogLeft = !!v.jogInvertLeft
			else if (v.jog_invert_left !== undefined) scReverseJogLeft = v.jog_invert_left === "1" || v.jog_invert_left === 1 || v.jog_invert_left === true
			if (v.jogInvertRight !== undefined) scReverseJogRight = !!v.jogInvertRight
			else if (v.jog_invert_right !== undefined) scReverseJogRight = v.jog_invert_right === "1" || v.jog_invert_right === 1 || v.jog_invert_right === true
			if (v.sdHighSpeed !== undefined) scSdHighSpeed = !!v.sdHighSpeed
			else if (v.sd_high_speed !== undefined) scSdHighSpeed = v.sd_high_speed === "1" || v.sd_high_speed === 1 || v.sd_high_speed === true
			scSdHighSpeedPending = !!v.sdHighSpeedPending
			if (typeof scSyncReverseJog === "function") scSyncReverseJog(true)
			if (v.ledBrightness !== undefined) { const brt = parseInt(v.ledBrightness) || 100; scLedBrightness = brt; if (typeof scLedBrightnessSaved !== "undefined") scLedBrightnessSaved = brt }
			else if (v.led_brightness !== undefined) { const brt = parseInt(v.led_brightness) || 100; scLedBrightness = brt; if (typeof scLedBrightnessSaved !== "undefined") scLedBrightnessSaved = brt }
			if (v.uiScale !== undefined) scUIScale = parseInt(v.uiScale) || 100
			else if (v.ui_scale !== undefined) scUIScale = parseInt(v.ui_scale) || 100
			if (v.stemsEqMode !== undefined) scStemsEqMode = !!v.stemsEqMode
			else if (v.stems_eq_mode !== undefined) scStemsEqMode = v.stems_eq_mode === "1" || v.stems_eq_mode === 1 || v.stems_eq_mode === true
			if (v.beatJumpPads !== undefined) scBeatJumpPads = !!v.beatJumpPads
			else if (v.beat_jump_pads !== undefined) scBeatJumpPads = v.beat_jump_pads === "1" || v.beat_jump_pads === 1 || v.beat_jump_pads === true
			if (v.pitchBendBeatJump !== undefined) scPitchBendBeatJump = !!v.pitchBendBeatJump
			else if (v.pitch_bend_beat_jump !== undefined) scPitchBendBeatJump = v.pitch_bend_beat_jump === "1" || v.pitch_bend_beat_jump === 1 || v.pitch_bend_beat_jump === true
			if (v.restoreBpmOnUnsync !== undefined) scRestoreBpmOnUnsync = !!v.restoreBpmOnUnsync
			else if (v.restore_bpm_on_unsync !== undefined) scRestoreBpmOnUnsync = v.restore_bpm_on_unsync === "1" || v.restore_bpm_on_unsync === 1 || v.restore_bpm_on_unsync === true
			if (v.mixstreamFx && typeof v.mixstreamFx !== "string" && v.mixstreamFx.length === 4) {
				if (v.mixstreamFx.every(x => root.scMixstreamFxAll.indexOf(x) >= 0) && !scSameItems(root.scMixstreamFx, v.mixstreamFx)) root.scMixstreamFx = v.mixstreamFx
			} else if (typeof v.mixstream_fx === "string") {
				const fx = v.mixstream_fx.split(",").map(s => s.trim()).filter(Boolean)
				if (fx.length === 4 && fx.every(x => root.scMixstreamFxAll.indexOf(x) >= 0) && !scSameItems(root.scMixstreamFx, fx)) root.scMixstreamFx = fx
			}
			if (v.deckBarAction !== undefined) {
				if (["slip", "beatjump", "off"].indexOf(v.deckBarAction) >= 0) root.scDeckBarAction = v.deckBarAction
			} else if (v.deck_bar_action !== undefined) {
				if (["slip", "beatjump", "off"].indexOf(v.deck_bar_action) >= 0) root.scDeckBarAction = v.deck_bar_action
			}
			if (v.rollHideTriplets !== undefined) root.scRollHideTriplets = !!v.rollHideTriplets
			else if (v.roll_hide_triplets !== undefined) root.scRollHideTriplets = v.roll_hide_triplets === "1" || v.roll_hide_triplets === 1 || v.roll_hide_triplets === true || String(v.roll_hide_triplets).toLowerCase() === "true"
			if (v.padModeSlots && typeof v.padModeSlots !== "string" && v.padModeSlots.length === 4) {
				if (v.padModeSlots.every(x => root.scPadModeSlotAll.indexOf(x) >= 0) && !scSameItems(root.scPadModeSlots, v.padModeSlots)) root.scPadModeSlots = v.padModeSlots
			} else if (typeof v.pad_mode_slots === "string") {
				const pm = v.pad_mode_slots.split(",").map(s => s.trim()).filter(Boolean)
				if (pm.length === 4 && pm.every(x => root.scPadModeSlotAll.indexOf(x) >= 0) && !scSameItems(root.scPadModeSlots, pm)) root.scPadModeSlots = pm
			}
			scFxMsApply(v.fxTimeMode !== undefined ? v.fxTimeMode : v.fx_time_mode,
			            v.fxTimeMs !== undefined ? v.fxTimeMs : v.fx_time_ms)
			if (v.fxSelectTimeoutMs !== undefined) { const t = parseInt(v.fxSelectTimeoutMs); if (!isNaN(t) && [0, 1500, 3000, 5000, 8000].indexOf(t) >= 0) scFxSelectTimeoutMs = t }
			else if (v.fx_select_timeout_ms !== undefined) { const t = parseInt(v.fx_select_timeout_ms); if (!isNaN(t) && [0, 1500, 3000, 5000, 8000].indexOf(t) >= 0) scFxSelectTimeoutMs = t }
			if (v.fxKnobStep !== undefined) { const s = parseInt(v.fxKnobStep); if (!isNaN(s) && [1, 2, 3, 4, 6].indexOf(s) >= 0) scFxKnobStep = s }
			else if (v.fx_knob_step !== undefined) { const s = parseInt(v.fx_knob_step); if (!isNaN(s) && [1, 2, 3, 4, 6].indexOf(s) >= 0) scFxKnobStep = s }
			if (v.pioneerFx !== undefined) scPioneerFx = v.pioneerFx || "off"
			else if (v.pioneer_fx !== undefined) scPioneerFx = v.pioneer_fx || "off"
			if (v.colorFxSlot !== undefined) { if (["echo", "wash", "noise", "filter", "all"].indexOf(v.colorFxSlot) >= 0) scColorFxSlot = v.colorFxSlot }
			else if (v.color_fx_slot !== undefined) { if (["echo", "wash", "noise", "filter", "all"].indexOf(v.color_fx_slot) >= 0) scColorFxSlot = v.color_fx_slot }
			if (v.debugTelemetry !== undefined) scShadowDebug = !!v.debugTelemetry
			else if (v.debug_telemetry !== undefined) scShadowDebug = v.debug_telemetry === "1" || v.debug_telemetry === 1 || v.debug_telemetry === true
		}
		if (scHasStemsEq && scStemsEqMode && !scStemsEqApplied) {
			scStemsEqApplied = true
			for (let ch = 1; ch <= 4; ch++) {
				const m = root.scTr("/Engine/Mixer/Channel" + ch + "/ChannelStrip/Mode")
				if (m) m.index = 1
			}
		}
		const p = Planck.getProperty("/Client/Preferences/Profile/Application/WaveformStyle")
		if (p.translator && (p.translator.index == 1) !== (v.waveform === "rgb"))
			p.translator.index = v.waveform === "rgb" ? 1 : 0
		if (v && v.timezone && !scIsBadTimeZone(String(v.timezone))) {
			if (scLastGoodTimeZone === "") scLastGoodTimeZone = String(v.timezone)
		}
		const wasUiLoaded = scUiLoaded
		scUiLoaded = true
		if (typeof scSyncBpmDecimals === "function") scSyncBpmDecimals()
		if (typeof scSyncMixstreamFxSlots === "function") scSyncMixstreamFxSlots()
		if (typeof scSyncPadModeSlots === "function") scSyncPadModeSlots()
		if (!wasUiLoaded) {
		if (v.crossfaderReverse === true) scSetCrossfaderReverse(true)
			scWatchStemsEq()
			scMidiInitBridge()
			scHookTimeZonePicker()
			if (typeof Planck !== "undefined" && Planck && Planck.timeDateController) {
				const c = Planck.timeDateController
				const curUtc = !!c.isSystemTimeZoneUTC()
				const curTz = scNormalizeTimeZone(c.getSystemTimeZone(), curUtc)
				if (!curUtc && !scIsBadTimeZone(curTz)) {
					scLastGoodTimeZone = curTz
					if (!v || v.timezone !== curTz) {
						scPendingTimeZone = curTz
						scPostTimeZone(curTz)
					}
				} else if (curUtc && !scTimeZonePickerUsed && scLastGoodTimeZone !== "" && !scIsFallbackUtc(scLastGoodTimeZone)) {
					scRestoringTimeZone = true
					c.setSystemTimeZone(scLastGoodTimeZone)
					scRestoringTimeZone = false
				}
			}
		} else if (scPendingTimeZone !== "") {
			scPostTimeZone(scPendingTimeZone)
		}
		scProbeCueClocks()
	}
	function scSameItems(a, b) {
		if (a === b) return true
		if (!a || !b || a.length !== b.length) return false
		for (let i = 0; i < a.length; i++) if (a[i] !== b[i]) return false
		return true
	}
	function scFxMsApply(mode, value) {
		scFxTimeMode = mode === "ms" ? "ms" : "beats"
		scFxTimeMs = scFxMsInteger(value)
		if (scFxTimeMode !== "ms") scFxMsWanted = -1
	}
	function scFxMsInteger(value) {
		const text = String(value)
		if (!/^[0-9]+$/.test(text) || text.length > 10) return 500
		const n = Number(text)
		return n <= 4294967295 ? Math.max(10, Math.min(4000, n)) : 500
	}
	function scParseSettingsConf(text) {
		let fxMode = "beats", fxMs = 500
		scCueCountdown = true // default on: only an explicit cue_countdown=0 turns it off
		root.scDriveProtect = true // default on: only an explicit drive_protect=0 turns it off
		scBpmDecimals = 2
		scTracklistWaveform = true
		root.scRbLibraryView = "folders"
		root.scReverseJogLeft = false
		root.scReverseJogRight = false
		root.scSdHighSpeed = false
		root.scPhonoA = "line"
		root.scPhonoB = "line"
		root.scBeatJumpPads = false // off unless beat_jump_pads=1, on the four players too (they have physical Beat Jump buttons)
		root.scDeckBarAction = "slip"
		root.scRollHideTriplets = false
		root.scPadModeSlots = ["Default", "Default", "Default", "Default"]
		root.scShadowDebug = false
		let searchFields = ["song", "artist"]
		let restoreBpm = false // assigned once below: no Off/On blink on the controller's centre LED
		for (const line of (text || "").split("\\n")) {
			const eq = line.indexOf("=")
			if (eq < 0) continue
			const key = line.slice(0, eq).trim()
			const val = line.slice(eq + 1).trim()
			if (key === "browser_dual_column") root.scDualColumn = val === "1"
			else if (key === "tracklist_waveform") root.scTracklistWaveform = val !== "0" && val !== "false"
			else if (key === "rb_library_view") root.scRbLibraryView = (val === "folders" || val === "merged" || val === "device" || val === "onelibrary") ? val : "folders"
			else if (key === "cue_countdown") root.scCueCountdown = val !== "0"
			else if (key === "drive_protect") root.scDriveProtect = val !== "0" && val !== "false"
			else if (key === "bpm_decimals") root.scBpmDecimals = val === "1" ? 1 : 2
			else if (key === "sync_guard_pct") root.scSyncGuardPct = parseInt(val) || 0
			else if (key === "swap_loop_order") root.scSwapLoopOrder = val === "1"
			else if (key === "jog_invert_left") root.scReverseJogLeft = val === "1" || val === "true"
			else if (key === "jog_invert_right") root.scReverseJogRight = val === "1" || val === "true"
			else if (key === "sd_high_speed") root.scSdHighSpeed = val === "1" || val === "true"
			else if (key === "phono_a") root.scPhonoA = root.scIsPlayerBoard && ["line", "2mv", "5mv", "10mv", "20mv"].indexOf(val) >= 0 ? val : "line"
			else if (key === "phono_b") root.scPhonoB = root.scIsPlayerBoard && ["line", "2mv", "5mv", "10mv", "20mv"].indexOf(val) >= 0 ? val : "line"
			else if (key === "led_brightness") { const brt = parseInt(val) || 100; root.scLedBrightness = brt; if (typeof root.scLedBrightnessSaved !== "undefined") root.scLedBrightnessSaved = brt }
			else if (key === "ui_scale") root.scUIScale = parseInt(val) || 100
			else if (key === "stems_eq_mode") root.scStemsEqMode = val === "1"
			else if (key === "beat_jump_pads") root.scBeatJumpPads = val === "1"
			else if (key === "pitch_bend_beat_jump") root.scPitchBendBeatJump = val === "1" || val === "true"
			else if (key === "restore_bpm_on_unsync") restoreBpm = val === "1" || val === "true"
			else if (key === "mixstream_fx") {
				const fx = val.split(",").map(s => s.trim()).filter(Boolean)
				if (fx.length === 4 && fx.every(x => root.scMixstreamFxAll.indexOf(x) >= 0)) root.scMixstreamFx = fx
			}
			else if (key === "deck_bar_action") root.scDeckBarAction = ["slip", "beatjump", "off"].indexOf(val) >= 0 ? val : "slip"
			else if (key === "roll_hide_triplets") root.scRollHideTriplets = val === "1" || val.toLowerCase() === "true"
			else if (key === "pad_mode_slots") {
				const pm = val.split(",").map(s => s.trim()).filter(Boolean)
				if (pm.length === 4 && pm.every(x => root.scPadModeSlotAll.indexOf(x) >= 0)) root.scPadModeSlots = pm
			}
			else if (key === "fx_time_mode" && line.trim().indexOf("fx_time_mode=") === 0) fxMode = line.trim().slice(13) === "ms" ? "ms" : "beats"
			else if (key === "fx_time_ms" && line.trim().indexOf("fx_time_ms=") === 0) fxMs = scFxMsInteger(line.trim().slice(11))
			else if (key === "fx_select_timeout_ms") { const t = parseInt(val); if (!isNaN(t) && [0, 1500, 3000, 5000, 8000].indexOf(t) >= 0) root.scFxSelectTimeoutMs = t }
			else if (key === "fx_knob_step") { const s = parseInt(val); if (!isNaN(s) && [1, 2, 3, 4, 6].indexOf(s) >= 0) root.scFxKnobStep = s }
			else if (key === "pioneer_fx") root.scPioneerFx = val || "off"
			else if (key === "color_fx_slot") { if (["echo", "wash", "noise", "filter", "all"].indexOf(val) >= 0) root.scColorFxSlot = val }
			else if (key === "debug_telemetry") root.scShadowDebug = val === "1" || val === "true"
			else if (key === "search_fields") {
				const sf = val.split(",").map(s => s.trim()).filter(Boolean)
				if (sf.length > 0) searchFields = sf
			}
		}
		root.scRestoreBpmOnUnsync = restoreBpm
		if (typeof scSyncReverseJog === "function") scSyncReverseJog(true)
		if (typeof scSyncBpmDecimals === "function") scSyncBpmDecimals()
		if (typeof scSyncMixstreamFxSlots === "function") scSyncMixstreamFxSlots()
		if (typeof scSyncPadModeSlots === "function") scSyncPadModeSlots()
		if (typeof scSyncSearchFields === "function") scSyncSearchFields(searchFields)
		scFxMsApply(fxMode, fxMs)
	}
	function scSyncBroadcastMeta() {
		if (!scBroadcastOn) return
		const decks = (root.activeDecks || []).map(d => parseInt(d)).concat(root.scDeckList())
		for (const d of decks) {
			const play = Planck.getProperty("/Engine/Deck" + d + "/PlayState")
			if (!(play && play.translator && play.translator.state)) continue
			const pTitle = Planck.getProperty("/Engine/Deck" + d + "/Track/SongName")
			const pArtist = Planck.getProperty("/Engine/Deck" + d + "/Track/ArtistName")
			const title = scPlainTitle(pTitle && pTitle.translator ? pTitle.translator.string : "")
			const artist = pArtist && pArtist.translator ? pArtist.translator.string : ""
			if (!title && !artist) continue
			const key = artist + " - " + title
			if (key === scLastBroadcastTrack) return
			scLastBroadcastTrack = key
			const x = new XMLHttpRequest()
			x.open("POST", "http://127.0.0.1:8080/v1/enginex/broadcast/metadata?artist=" + encodeURIComponent(artist) + "&title=" + encodeURIComponent(title))
			x.send()
			return
		}
	}
	Timer {
		interval: 2000; repeat: true
		running: root.scBroadcastOn
		onTriggered: root.scSyncBroadcastMeta()
	}
	// Settings and the Control Center selector both switch the palette here.
	function scSetWave(id) {
		if (id === "rgb" && scWave !== "rgb") {
			PlanckGUI.views.prompts.post({
				type: Prompt.Default,
				title: "RGB Waveform Creation",
				message: "RGB Waveforms and Track Overviews will be built when loading to deck.",
				options: Prompt.Ok
			})
		}
		scWave = id
		scCall("waveform=" + id)
	}
	function scSetSource(id, on) {
		if (!scUiLoaded) return
		const configurable = ["tidal", "netease", "spotify", "deezer", "soundcloud", "beatport", "applemusic"]
		if (configurable.indexOf(id) < 0) return
		if (!on && typeof root !== "undefined" && root) {
			if (typeof scLogin !== "undefined" && scLogin === id) {
				scLogin = ""
				root.scLoginReqGen = (root.scLoginReqGen || 0) + 1
			}
			if (root.scLoginOpen === id) root.scLoginOpen = ""
			if (root.scPendingTap === id) root.scPendingTap = ""
		}
		const saved = scSources.filter(s => configurable.indexOf(s) >= 0 && s !== id)
		if (on) saved.push(id)
		const extras = scSources.filter(s => configurable.indexOf(s) < 0)
		scSources = saved.concat(extras)
		scCall("source_" + id + "=" + (on ? "1" : "0"))
	}
	// Every service is backed by Engine's TIDAL provider; the gateway follows the scope.
@TIDAL_OPEN@
	// Engine's own login and pairing prompts for that provider belong to a tap on a
	// service in the source list. Engine also raises them by itself, for instance
	// after a restart with TIDAL last shown or for a track from an old TIDAL login,
	// and then asked to log in to TIDAL again and again (#48). Close those as the
	// cross would.
	property double scAskedAt: 0
	// The local gateway logs Engine's TIDAL client in at once for every other service,
	// so its login, pairing and "Connecting to" boxes would only flash up with the
	// TIDAL name. They stay closed unless TIDAL itself is open.
	function scQuiet() { return scSources.indexOf("tidal") < 0 || (scScope !== "" && scScope !== "tidal") }
	// #323: those guards and the scope's logo are for the providers the pack carries or hides (Engine's TIDAL slot, which every EngineX service
	// rides; SoundCloud and Beatport LINK, which ours replace). Any other provider (Engine's own Apple Music) signs in as stock does, whatever
	// scope is selected; a provider the dialog does not name stays ours.
	function scCarries(provider) { return !provider || /^(tidal|soundcloud|beatport)/i.test(String(provider.name)) }
	function scBranded(provider) { return scCarries(provider) && scScope !== "" && scScope !== "tidal" }
	function scUnasked(provider) {
		if (Date.now() - scAskedAt < 120000) return false
		const c = Planck.librarianController.streamingInterfaceController
		if (provider && !provider.loggedIn && c.selectedProvider === provider) c.cancelPairing()
		c.restorePreviouslySelectedSource()
		return true
	}
	property string scLogin: ""
	property string scLoginOpen: ""
	property string scLoginStatus: ""
	property bool scLoginLocal: false
	property int scLoginSerial: 0
	function scLoginRequest(method, id, done) {
		const _rl = typeof root !== "undefined" && root ? root : null
		const gen = _rl ? (_rl.scLoginReqGen || 0) : 0
		const reqEpochGen = _rl ? (_rl.scUiEpochGen || 0) : 0
		const x = new XMLHttpRequest()
		x.open(method, "http://127.0.0.1:8080/v1/enginex/login?provider=" + id)
		x.onreadystatechange = function() {
			if (x.readyState !== 4 || scLogin !== id || (_rl && (_rl.scLoginReqGen || 0) !== gen)) return
			if (x.status !== 200) { scLoginStatus = "error"; return }
			let v = null
			try {
				const parsed = JSON.parse(x.responseText)
				if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) v = parsed
			} catch (e) {}
			if (!v) { scLoginStatus = "error"; return }
			const revEnforced = !!(_rl && typeof _rl.scUiRev === "number")
			const rev = typeof scUiReplyRev === "function" ? scUiReplyRev(x, v) : 0
			const bodyEp = v && typeof v.epoch === "string" ? v.epoch.trim() : ""
			const hdrEp = typeof x.getResponseHeader === "function" ? String(x.getResponseHeader("X-UI-Epoch") || "").trim() : ""
			const epoch = bodyEp || hdrEp
			if (revEnforced && (rev <= 0 || (bodyEp && hdrEp && bodyEp !== hdrEp))) {
				if (typeof scUiDigest !== "undefined") scUiDigest = ""
				if (typeof scCall === "function") scCall("")
				return
			}
			let versionAction = "accept"
			if (revEnforced) {
				const curEpoch = _rl.scUiEpoch || ""
				const retired = _rl.scRetiredEpochs || (_rl.scRetiredEpochs = {})
				if (epoch) {
					if (retired[epoch]) versionAction = "stale"
					else if (curEpoch && epoch !== curEpoch) versionAction = reqEpochGen < (_rl.scUiEpochGen || 0) ? "ambiguous" : "epoch_reset"
					else if (rev < (_rl.scUiRev || 0)) versionAction = "stale"
				} else if (rev < (_rl.scUiRev || 0)) {
					versionAction = "stale"
				}
			}
			if (versionAction === "stale") return
			if (versionAction === "ambiguous") {
				if (typeof scUiPending !== "undefined" && scUiPending > 0) {
					if (_rl) _rl.scScopeNeedRefresh = true
				} else if (typeof scCall === "function") {
					scCall("", function() {})
				}
				return
			}
			if (revEnforced) {
				const curEpoch = _rl.scUiEpoch || ""
				const retired = _rl.scRetiredEpochs || (_rl.scRetiredEpochs = {})
				if (versionAction === "epoch_reset") {
					if (curEpoch) retired[curEpoch] = true
					_rl.scUiEpoch = epoch
					_rl.scUiEpochGen = (_rl.scUiEpochGen || 0) + 1
					_rl.scUiRev = rev
					if (typeof scUiDigest !== "undefined") scUiDigest = ""
				} else {
					if (epoch && !curEpoch) {
						_rl.scUiEpoch = epoch
						_rl.scUiEpochGen = (_rl.scUiEpochGen || 0) + 1
					}
					if (rev > (_rl.scUiRev || 0)) _rl.scUiRev = rev
				}
				_rl.scUiLowPollCount = 0
				_rl.scUiLowPollLast = 0
			}
			done(v)
		}
		x.send()
	}
	function scLoginBegin(id) {
		if (typeof root !== "undefined" && root) {
			root.scLoginReqGen = (root.scLoginReqGen || 0) + 1
			root.scPendingTap = ""
		}
		scLogin = id
		scLoginStatus = "starting"
		scLoginRequest("POST", id, function(v) {
			scLoginSerial++
			scLoginStatus = v.status
			scLoginLocal = /:8080\\/m\\//.test(v.target || "")
		})
	}
	function scLoginDone() {
		const closedId = scLogin
		if (typeof root !== "undefined" && root) {
			root.scLoginReqGen = (root.scLoginReqGen || 0) + 1
			root.scLoginOpen = ""
			if (root.scPendingTap === closedId) root.scPendingTap = ""
		}
		scLogin = ""
		if (typeof scUiDigest !== "undefined") scUiDigest = ""
		scCall("")
	}
	Timer {
		interval: 2000; repeat: true
		// An expired code waits for a tap: renewing it here redrew the code every
		// two seconds whenever NetEase kept calling fresh ones expired.
		running: scLogin !== "" && ["starting", "error", "expired"].indexOf(scLoginStatus) < 0
		onTriggered: {
			const id = scLogin
			scLoginRequest("GET", id, function(v) {
				if (v.status === "done") scLoginDone()
				else scLoginStatus = v.status
			})
		}
	}
	// WebDAV and NAS servers (maintainer, 2026-11-27): several of each, each its own
	// entry in Sources under its name. They are added, edited and removed in the QR
	// panel: on the phone page the code opens, or here with the stock text input of
	// Engine, one field after another. The gateway keeps them, with their passwords, in
	// the owner settings.
	property bool scWebdavOn: false
	property bool scNasOn: false
	property var scWebdav: []
	property var scNasServers: []
	property var scLinkedServers: []
	property bool scServerTyping: false
	property var scServerDlgs: []
	property string scServerError: ""
	property string scServerKind: "webdav"
	property var scServerDraft: ({})
	property int scServerStep: 0
	readonly property var scServerSteps: ["url", "username", "password", "name"]
@SERVER_INPUT@
	function scServersOf(kind) { return kind === "nas" ? scNasServers : scWebdav }
	// The Sources list: the services switched on, and one entry per enabled server
	// (its Sources ID and its name) where its kind is listed.
	readonly property var scSourceEntries: {
		const out = []
		const linked = typeof scLinkedServers !== "undefined" ? scLinkedServers : []
		for (const s of scServices) {
			if (s.id === "nas" || s.id === "webdav") {
				for (const v of scServersOf(s.id)) {
					if (scSources.indexOf(v.scope) >= 0) out.push({id: v.scope, name: v.name, kind: s.id})
				}
				for (const lv of linked) {
					if (lv.kind === s.id && scSources.indexOf(lv.scope) >= 0) out.push({id: lv.scope, name: lv.name, kind: s.id, linked: true})
				}
			} else if (scSources.indexOf(s.id) >= 0) out.push({id: s.id, name: s.name, kind: s.id})
		}
		return out
	}
	function scFindObject(item, name) {
		if (!item) return null
		if (item.objectName === name) return item
		for (let i = 0; i < item.children.length; i++) {
			const found = scFindObject(item.children[i], name)
			if (found) return found
		}
		return null
	}
	// One step of the entry on the deck: title, label, text and placeholder of the field.
	function scServerField(field) {
		if (scServerKind === "deckshare") {
			const input = scFindObject(field, "EmbeddedTextInput")
			if (input) input.echoMode = TextInput.Normal
			field.title = root.scT("Copy logins from another deck")
			field.label = root.scT("Device code") + (scServerDraft.peer ? " (" + scServerDraft.peer + ")" : "")
			field.text = ""
			field.placeholder = "XXXX-XXXX"
			field.doneButtonTitle = root.scT("Copy")
			field.cancelButtonTitle = root.scT("Cancel")
			return
		}
		const d = scServerDraft, step = scServerSteps[scServerStep], nas = scServerKind === "nas"
		const scheme = nas ? "smb://" : "https://"
		field.title = root.scT(d.id ? (nas ? "Edit NAS server" : "Edit WebDAV server") : (nas ? "Add NAS server" : "Add WebDAV server"))
		field.label = root.scT({url: "Server address", username: "Username", password: "Password", name: "Name (optional)"}[step])
		field.text = step === "password" ? "" : String(d[step] || (step === "url" ? scheme : ""))
		// An empty password keeps the saved one only for the same address (the server
		// refuses to carry it to another one), so the hint shows only then.
		field.placeholder = step === "url" ? scheme : step === "password" && d.hasPassword && d.url === d.from ? root.scT("Leave empty to keep the saved password")
			: step === "name" ? String(d.url || "").replace(/^[a-z]+:\\/\\//i, "").split("/")[0] : ""
		field.doneButtonTitle = root.scT(scServerStep < scServerSteps.length - 1 ? "Next" : "Done")
		field.cancelButtonTitle = root.scT("Cancel")
		if (step === "password") {
			const input = scFindObject(field, "EmbeddedTextInput")
			if (input) input.echoMode = TextInput.Password
		}
	}
	// Add (no server) or edit a server of a kind on the deck.
	function scServerEdit(kind, server) {
		if (!scServerInput || root.isQuitting) return
		scServerKind = kind
		scServerError = ""
		scServerDraft = server ? {id: server.id, url: server.url || "", from: server.url || "", username: server.username || "", password: "", name: server.name || "", hasPassword: !!server.hasPassword}
			: {id: "", url: "", from: "", username: "", password: "", name: "", hasPassword: false}
		scServerStep = 0
		scServerTyping = true
		const dlg = scServerInput.createObject(root)
		if (dlg && scServerDlgs.indexOf(dlg) < 0) scServerDlgs = scServerDlgs.concat([dlg])
	}
	function scServerNext(text) {
		if (scServerKind === "deckshare") {
			scServerTyping = false
			if (typeof root.scShareSubmit === "function") root.scShareSubmit(scServerDraft.peer || "", String(text))
			return
		}
		const d = Object.assign({}, scServerDraft)
		d[scServerSteps[scServerStep]] = String(text)
		scServerDraft = d
		if (scServerStep < scServerSteps.length - 1) {
			scServerStep++
			Qt.callLater(function() {
				if (root.isQuitting || !scServerTyping) { scServerStop(); return }
				const dlg = scServerInput.createObject(root)
				if (dlg && scServerDlgs.indexOf(dlg) < 0) scServerDlgs = scServerDlgs.concat([dlg])
			})
			return
		}
		scServerTyping = false
		scServerSave(scServerKind, {action: d.id ? "edit" : "add", id: d.id, name: d.name, url: d.url, username: d.username, password: d.password})
	}
	function scServerStop() { scServerTyping = false }
	function scServerSave(kind, change) {
		const x = new XMLHttpRequest()
		x.open("POST", "http://127.0.0.1:8080/v1/enginex/servers/" + kind)
		x.setRequestHeader("Content-Type", "application/json")
		x.onreadystatechange = function() {
			if (x.readyState !== 4) return
			if (x.status === 200) {
				scServerError = ""
				const servers = JSON.parse(x.responseText).servers || []
				if (kind === "nas") scNasServers = servers
				else scWebdav = servers
				scCall("")
				return
			}
			scServerError = root.scT(x.status === 400 ? (kind === "nas" ? "Enter the server address with smb://" : "Enter the server address with http:// or https://")
				: x.status === 409 ? (String(x.responseText).indexOf("already") >= 0 ? "This server is already added" : "No more servers can be added")
				: x.status === 422 ? "This address is not a WebDAV server"
				: "Could not save the server")
		}
		x.send(JSON.stringify(change))
	}
	// The WebDAV and NAS rows in Settings > Services. Turned on with no server yet, a row opens the panel to add one.
	function scSwitchServers(kind, on) {
		scCall(kind + "=" + (on ? 1 : 0))
		if (on && scServersOf(kind).length === 0) {
			root.scLoginOpen = ""
			scLoginBegin(kind)
		}
	}
	// The playlists are one level down; open them so a source never looks empty.
	property int scEnterTries: 0
	property bool scSelectPending: false
@TIDAL_LOGIN_PENDING@
	// The row may not exist yet right after the provider is re-enabled, and a
	// delegate can be recycled, so find it in the model rather than the view.
	function scSelectTidal() {
@TIDAL_SELECT@
		const sources = Planck.librarianController.browserSourceControllerPtr()
		const model = sources.model()
		for (let i = 0; i < model.rowCount(); i++) {
			const index = model.index(i, 0)
			if (["TIDAL", "Tidal"].indexOf(model.data(index, scSourceNameRole)) >= 0) {
				sources.select(index)
				return true
			}
		}
		return false
	}
	readonly property int scSourceNameRole: 257
	function scSourceTypeText(model, row) {
		const roles = model && model.roles ? model.roles() : null
		if (row < 0 || !roles || roles.typeText === undefined) return ""
		return String(model.data(model.index(row, 0), roles.typeText) || "")
	}
	// Every service depends on Engine's TIDAL provider. A saved profile can turn it
	// off, which would leave all four service rows doing nothing.
	function scEnsureTidal() {
		for (let i = 0; i < scProviders.count; i++) {
			const watcher = scProviders.objectAt(i)
			if (watcher) watcher.ensure()
		}
	}
	function scFindMyPlaylists(item) {
		if (item.objectName === "Browser_Collection_StackView_ViewDelegate" && item.visible && item.modelData && item.modelData.display === "My Playlists")
			return item
		for (let i = 0; item.children && i < item.children.length; i++) {
			const found = scFindMyPlaylists(item.children[i])
			if (found) return found
		}
		return null
	}
	Timer {
		id: scEnterTimer
		interval: 300; repeat: true
		onTriggered: {
@TIDAL_PAIRING@
			if (scSelectPending) scSelectPending = !scSelectTidal()
			const row = scFindMyPlaylists(uiContainer)
			if (row) row.push()
			if (row || --scEnterTries <= 0) stop()
		}
	}
	Timer {
		interval: 3000; running: true; repeat: true; triggeredOnStart: true
		onTriggered: scCall("")
	}
	// Remote Load (LAN API, off by default): while the switch is on, tell webui
	// what this unit's decks hold and load the file a LAN client asked for onto
	// an idle deck this unit owns. Playback is never touched: a playing deck is
	// refused, checked again right before the load. Engine loads asynchronously;
	// play pressed in that window is refused only by Engine's Lock Playing Deck,
	// so a load is refused while that preference reads Off.
	property var scRemoteActive: null // {id, deck, file, path, until, before, fresh}: waiting for Engine to show the track
	property var scRemoteUpdates: [] // request results for the next poll
	property var scRemoteSent: [] // results in the poll in flight, queued again if it fails
	property var scRemoteXhr: null
	property real scRemoteAt: 0
	property var scRemotePositions: ({}) // deck -> position at the last look (scRemoteBusy)
	property var scRemoteMovedAt: ({}) // deck -> when its position last moved
	Timer {
		interval: 500; repeat: true; running: root.scRemoteLoad
		onTriggered: root.scRemotePoll()
		// Only when the switch turns off: no work at all while it stays off.
		onRunningChanged: if (!running) root.scRemoteReset()
	}
	function scRemoteReset() {
		if (scRemoteActive || scRemoteUpdates.length || scRemoteSent.length) { scRemoteActive = null; scRemoteUpdates = []; scRemoteSent = [] }
	}
	// Decks this unit may load: not held by a peer; on a player its own decks, on a
	// 2-deck console decks 1 and 2 only.
	function scRemoteLocal(d) { return !root.scDeckLocked(d) && (root.scIsPlayerBoard ? root.scDeckList().indexOf(d) >= 0 : root.scCanFourDeck || d <= 2) }
	// Busy: Engine plays the deck, or it is audible without PlayState. On a real
	// SC LIVE 4 PlayState stayed false with CUE held (preview), while scratching
	// and while searching, and a load replaced the previewed track. Those move the
	// position, so a position that moved in the last 1.5 s counts, and so does a
	// touched jog wheel or platter, which is about to move it.
	function scRemoteBusy(d) {
		const p = root.scShadowProperties(d)
		const now = Date.now()
		const pos = p.position.value
		// A first position (switch-on, a deck that just loaded) has no history and
		// counts as moved, so a CUE held right after a load is not missed.
		if (pos !== undefined && pos !== scRemotePositions[d]) scRemoteMovedAt[d] = now
		scRemotePositions[d] = pos
		return !!p.play.state || !!p.touch.state || !!p.platterTouch.state || now - (scRemoteMovedAt[d] || 0) < 1500
	}
	function scRemoteDecks() {
		const decks = []
		for (let d = 1; d <= 4; d++) {
			const p = root.scShadowProperties(d)
			decks.push({deck: d, local: root.scRemoteLocal(d), loaded: !!p.loaded.state, playing: root.scRemoteBusy(d),
				title: String(p.title.string || ""), artist: String(p.artist.string || "")})
		}
		return decks
	}
	// Engine's name for a track (file:// or net://<id>/<volume>/<path>, maybe
	// percent-encoded), decoded and in NFC like the requested path.
	function scRemoteName(name) {
		let s = String(name || "")
		try { s = decodeURIComponent(s) } catch (err) {}
		if (s.normalize) s = s.normalize("NFC")
		return s
	}
	// Engine's own "Lock Playing Deck" preference, read as stock QML reads it:
	// true for "On", false for "Off", null for anything else (not reported). Only Engine can refuse
	// a load that lands after the DJ pressed play: the load runs asynchronously.
	function scRemoteLock() {
		const t = root.scTr("/Client/Preferences/Profile/Application/LockPlayingDeck")
		const v = t ? String(t.string || "") : ""
		return v === "On" ? true : v === "Off" ? false : null
	}
	function scRemoteReport(id, status, reason) {
		scRemoteUpdates = scRemoteUpdates.concat([{id: id, status: status, reason: reason || ""}])
	}
	// The track Engine names on deck d as Engine names it (in NFC), "" when the deck is empty.
	function scRemoteHeld(d) {
		const p = root.scShadowProperties(d)
		const s = p.loaded.state ? String(p.net.string || p.uri.string || "") : ""
		return s.normalize ? s.normalize("NFC") : s
	}
	// Confirmation: the deck's track, as named or decoded (like scShadowWrong),
	// must end with "/" + the drive-relative path, and Engine must have loaded
	// since the request (fresh): the track differs from the one the deck held
	// before, or a check saw the deck empty or SongLoading set. A deck that
	// already held this very file and shows no load in between is not confirmed
	// and ends as "timeout" after 5 s. While SongLoading is set (a slow stick, a
	// long file) there is no timeout, and each poll names the request as active
	// so webui keeps it open. The deck UI stops waiting after 60 s, as the shadow loader does, so a
	// SongLoading flag that never clears does not block further loads.
	function scRemoteCheck(now) {
		const a = scRemoteActive
		if (!a) return
		const held = root.scRemoteHeld(a.deck)
		const loading = !!(root.scTr("/Engine/Deck" + a.deck + "/Track/SongLoading") || {}).state
		if (loading || held === "" || held !== a.before) a.fresh = true
		const tail = "/" + a.path
		let status = "", reason = ""
		if (a.fresh && !loading && held !== "" && (held.endsWith(tail) || root.scRemoteName(held).endsWith(tail))) status = "loaded"
		else if (held !== "" && held !== a.before && !loading) { status = "failed"; reason = "other track loaded" }
		else if (now > a.until && (!loading || now > a.until + 55000)) { status = "failed"; reason = "timeout" }
		if (!status) return
		scRemoteActive = null
		root.scRemoteReport(a.id, status, reason)
	}
	function scRemotePoll() {
		const now = Date.now()
		root.scRemoteCheck(now)
		let x = scRemoteXhr
		if (!x) {
			x = new XMLHttpRequest()
			x.onreadystatechange = root.scRemoteReply
			scRemoteXhr = x
		}
		if (x.readyState !== 0 && x.readyState !== 4) {
			if (now - scRemoteAt < 5000) return
			x.abort()
		}
		scRemoteSent = scRemoteSent.concat(scRemoteUpdates)
		scRemoteUpdates = []
		scRemoteAt = now
		x.open("POST", "http://127.0.0.1:8080/v1/enginex/remote-load")
		x.setRequestHeader("Content-Type", "application/json")
		// active: the request this deck still waits for, so webui keeps it "loading"
		// during a slow load instead of ending it with its 8 s backstop.
		x.send(JSON.stringify({decks: root.scRemoteDecks(), lockPlayingDeck: root.scRemoteLock(), updates: scRemoteSent,
			active: scRemoteActive ? scRemoteActive.id : ""}))
	}
	function scRemoteReply() {
		const x = scRemoteXhr
		if (!x || x.readyState !== 4) return
		if (x.status !== 200) return // scRemoteSent goes out again with the next poll
		scRemoteSent = []
		let req = null
		try { req = JSON.parse(x.responseText).request } catch (err) {}
		if (req && req.id && root.scRemoteLoad) root.scRemoteExecute(req)
	}
	function scRemoteExecute(req) {
		const deck = parseInt(req.deck)
		if (scRemoteActive) { root.scRemoteReport(req.id, "rejected", "busy"); return }
		if (!(deck >= 1 && deck <= 4) || !req.file || !req.path) { root.scRemoteReport(req.id, "failed", "bad request"); return }
		if (!root.scRemoteLocal(deck)) { root.scRemoteReport(req.id, "rejected", "deck locked"); return }
		const ps = root.scTr("/Engine/Deck" + deck + "/PlayState")
		const load = root.scTr("/Client/Librarian/AddToDatabaseAndLoadToDeck" + deck)
		if (!ps || !load) { root.scRemoteReport(req.id, "failed", "deck unavailable"); return }
		if (ps.state || root.scRemoteBusy(deck)) { root.scRemoteReport(req.id, "rejected", "deck playing"); return }
		// Without Engine's lock, play pressed while Engine loads would swap the playing track.
		// Unknown counts as off: the load goes ahead only while the deck reads On.
		const lock = root.scRemoteLock()
		if (lock !== true) { root.scRemoteReport(req.id, "rejected", lock === false ? "lock playing deck is off" : "lock playing deck unknown"); return }
		const before = root.scRemoteHeld(deck)
		// encodeURI keeps "#" and "?": in a file name they would start a fragment or query.
		load.url = "file://" + encodeURI(req.file).replace(/#/g, "%23").replace(/[?]/g, "%3F")
		let path = String(req.path)
		if (path.normalize) path = path.normalize("NFC")
		scRemoteActive = {id: req.id, deck: deck, file: String(req.file), path: path, until: Date.now() + 5000, before: before, fresh: false}
	}
	// Keep Engine's Performance Pads bar on screen and analytics off. ShowStemsList is
	// left to the user's Settings -> Profile -> Application toggle (#381).
	Timer {
		interval: 2000; running: true
		onTriggered: {
			const p = Planck.getProperty("/GUI/PadsViewEnabled")
			if (p && p.translator && !p.translator.state) p.translator.state = true
			const a = Planck.getProperty("/Client/AnalyticsEnabled")
			if (a && a.translator && a.translator.state) a.translator.state = false
		}
	}
	// Engine renders Stems only for library tracks and silently skips streamed rows.
	// A streamed row tapped for Stems is imported into the internal library in the
	// background without loading onto any deck (hook_load_track_to_deck), then queued.
	// Progress for a streamed row's Stems. Engine renders them from the imported
	// local copy and shows that render on the copy's own row only, so the row
	// that was tapped and the "Stems not ready" row of the service's Stems list
	// said nothing for minutes. scStemRows marks the gateway ids of those two
	// rows: "wait" while the file is downloaded and imported, "fail" when it
	// could not be downloaded, then the track's place (1, 2, ...) in this run of
	// Engine's render queue. The track list draws Engine's own queued icon,
	// spinner, progress bar and percentage on them from Engine's own queue
	// counters. Nothing is polled.
	//
	// Engine's queue runs in order: totalRenderStemsQueueCount is how many
	// tracks this run has taken, renderStemsQueueCount how many are left, the
	// one being rendered included (left deck: 1/1 while one track rendered, 0/0
	// after). Places up to scStemDone are over (rendered or failed) and show
	// nothing, the next one is rendered, later ones wait. The two counters are
	// read together once Engine is done (scStemSettle, Qt.callLater). A reading
	// in which the run's size did not change counts finished tracks at once; one
	// in which it changed counts them once it has held for a moment
	// (scStemSteady), so one counter published before the other never ends a
	// row, and a track that ended while another was added is still counted.
	//
	// Engine names each track it queues (enqueueTrackRenderJob: "<library>/<track
	// id> <library uuid>"), after both counters have grown. Only that makes a
	// streamed track placed: the queue can also grow for a local track queued in
	// the same moment. Its place is the run's size then. A refusal names no track,
	// so one streamed track at a time is handed over (scStemClaim) and the others
	// wait in scStemNext until Engine has answered it. Engine answers every
	// startRenderTracks, also a refusal (sandbox: an unknown id, counters
	// unchanged). An answer that left both counters as they were: refused, no
	// place. Any other answer (another track queued or ended) is not this one's:
	// its counters become the new reference. A track later named as queued gets
	// its place even so (scStemAsked).
	property var scStemRows: ({})
	property var scStemAsked: ({}) // handed over, not named as queued yet: track id -> rows
	property var scStemClaim: null // handed over, not answered yet: {id, total, left, heard}
	property var scStemNext: [] // waiting to be handed over: {id, rows}
	property int scStemHeard: 0 // Engine's queue answers so far
	property int scStemDone: 0 // tracks of this run that are over
	property int scStemSize: 0 // the run's size at the last reading
	readonly property var scStemQueue: Planck.librarianController.stemsQueueManager || null
	readonly property int scStemTotal: scStemQueue ? scStemQueue.totalRenderStemsQueueCount : 0
	readonly property int scStemCount: scStemQueue ? scStemQueue.renderStemsQueueCount : 0
	readonly property bool scStemRendering: scStemTotal > 0
	readonly property real scStemProgress: scStemRendering ? (scStemQueue.renderProgress || 0) : 0
	// Engine's progress is one number for its whole queue (left deck, two tracks:
	// the first ended at 50 %). The track being rendered has done the rest.
	readonly property real scStemOwn: scStemRendering ? Math.max(0, Math.min(1, scStemProgress * scStemTotal - scStemDone)) : 0
	// A streamed row's Stems are in Engine's queue: rendered now, or waiting in it.
	readonly property bool scStemStreamed: Object.keys(scStemRows).some(id => scStemRows[id] >= 1 && scStemPlace(scStemRows[id], scStemTotal, scStemDone) !== "")
	property var scStemSeen: null // when and where the rendering track's progress was first seen
	property string scStemLeft: ""
	property var scStemFailAt: ({})
	property int scStemImportSeq: 0
	property var scStemTurns: [] // imports that have their file and wait for the one in progress: {gid, run}, oldest first
	property var scStemAsking: ({}) // track id -> {at, gen} of its open request to the gateway for the file, until it answers or expires
	property int scStemGen: 0 // the last request's number: an answer counts only for the open request of its track (scStemAnswered)
	property bool scStemWait: false // the last Stems tap was turned away: this many imports are already on their way
	// Most tracks on their way through the import at once (asked for, waiting for their turn, importing): a list shows about 6 rows of 92 px
	// (TrackList.qml), so one screenful selected for Stems fits with room for the import in progress; the next tap says "Please wait...".
	readonly property int scStemMax: 8
	readonly property int scStemAskMs: 120000 // a request that never answers is given up after this long: its row stops waiting (scStemExpire)
	function scStemMark(ids, mark) {
		const rows = Object.assign({}, scStemRows)
		for (const id of ids) {
			if (!id) continue
			if (mark) rows[id] = mark
			else delete rows[id]
			if (mark === "fail") scStemFailAt[id] = Date.now()
			else delete scStemFailAt[id]
		}
		scStemRows = rows
	}
	function scStemFailSweep() {
		const now = Date.now()
		const expired = []
		let next = null
		for (const id of Object.keys(scStemFailAt)) {
			if (now - scStemFailAt[id] >= 10000) expired.push(id)
			else if (next === null || scStemFailAt[id] < next) next = scStemFailAt[id]
		}
		if (expired.length) scStemMark(expired, "")
		if (next !== null) {
			scStemFailed.interval = Math.max(1, 10000 - (now - next))
			scStemFailed.restart()
		} else {
			scStemFailed.interval = 10000
		}
	}
	// A streamed track's Stems for Engine's queue, `rows` its marked rows.
	function scStemHand(id, rows) {
		scStemNext = scStemNext.concat([{id: String(id), rows: rows}])
		scStemSend()
	}
	function scStemSend() {
		if (scStemClaim || !scStemNext.length || !scStemQueue) return
		const next = scStemNext[0]
		scStemNext = scStemNext.slice(1)
		// Read before Engine can change them: it may answer inside the call.
		const total = scStemQueue.totalRenderStemsQueueCount || 0, left = scStemQueue.renderStemsQueueCount || 0
		scStemAsked[next.id] = next.rows
		scStemClaim = {id: next.id, total: total, left: left, heard: scStemHeard}
		scStemQueue.startRenderTracks(next.id)
		scStemRefused.restart()
		Qt.callLater(scStemSettle)
	}
	Connections {
		target: root.scStemQueue
		function onRenderStemsQueueChanged() {
			root.scStemHeard++
			Qt.callLater(root.scStemSettle)
		}
		function onEnqueueTrackRenderJob(track) { root.scStemQueued(String(track)) }
	}
	// Our tracks are imported into the internal library (scStemImport).
	function scStemQueued(track) {
		const lib = "/data/AppDataUser/AIR Music Technology/Engine/Engine Library/"
		const id = track.indexOf(lib) === 0 ? (/^\\d+/.exec(track.slice(lib.length)) || [""])[0] : ""
		if (!(id in scStemAsked)) return
		scStemMark(scStemAsked[id], scStemQueue.totalRenderStemsQueueCount || 1)
		delete scStemAsked[id]
		if (scStemClaim && scStemClaim.id === id) {
			scStemClaim = null
			Qt.callLater(scStemSend)
		}
	}
	// Reads Engine's two counters together, after Engine has updated both.
	function scStemSettle() {
		const total = scStemTotal, left = scStemCount
		if (!(total > 0)) {
			// The queue is empty: every place of the run is over (rendered, cleared or
			// failed). A track not placed yet counts from an empty queue.
			scStemMark(Object.keys(scStemRows).filter(id => scStemRows[id] >= 1), "")
			scStemDone = 0
			scStemSize = 0
		} else {
			if (total === scStemSize) scStemFinished(total, left)
			else if (total - left > scStemDone) scStemSteady.restart()
			scStemSize = total
		}
		const c = scStemClaim
		if (!c || scStemHeard === c.heard) return // not answered yet
		if (total !== c.total || left !== c.left) {
			// Another track's answer: wait for this one's against the new counters.
			scStemClaim = {id: c.id, total: total, left: left, heard: scStemHeard}
			return
		}
		scStemMark(scStemAsked[c.id] || [], "")
		scStemClaim = null
		scStemSend()
	}
	// Finished tracks of the run from a reading of both counters.
	function scStemFinished(total, left) {
		if (left >= 0 && left <= total && total - left > scStemDone) scStemDone = total - left
	}
	// A reading in which the run grew has held: count what ended in it.
	Timer {
		id: scStemSteady
		interval: 1000
		onTriggered: if (root.scStemTotal === root.scStemSize) root.scStemFinished(root.scStemTotal, root.scStemCount)
	}
	onScStemTotalChanged: Qt.callLater(scStemSettle)
	// What a mark means now: "" (nothing, or its track is over), "wait", "render" or
	// "fail" (the file could not be downloaded).
	function scStemPlace(mark, total, done) {
		if (mark === "wait" || mark === "fail") return mark
		if (!(mark >= 1) || !(total > 0) || mark <= done) return ""
		return mark === done + 1 ? "render" : "wait"
	}
	// A track list row's state, by Engine's id for the row.
	// Engine serializes getTrackUrisFromUniversalIds lines as QUrl("<file>?databaseUuid=...&trackId=...&uri=<uri>#<encoded(uri)>").
	function scStemState(uid) {
		if (!uid || (typeof root !== "undefined" && root && root.scScope === "tidal" && root.scTidalLoggedIn)) return ""
		const rows = scStemRows
		let any = false
		for (const k in rows) { any = true; break }
		if (!any) return ""
		const total = scStemTotal, done = scStemDone
		const m = /(?:^|[?&\\r\\n])uri=streaming:\\/\\/TIDAL\\/Track\\/(\\d+)(?:#streaming%3A%2F%2FTIDAL%2FTrack%2F\\1)?(?:$|[\\r\\n])/.exec(Planck.librarianController.collectionController.getTrackUrisFromUniversalIds([uid]) || "")
		return m ? scStemPlace(rows[m[1]], total, done) : ""
	}
	// What is left at the speed seen so far; nothing before 10 s and 1 % of it.
	function scStemEta(done, seconds, left) {
		if (!(done >= 0.01) || !(seconds >= 10)) return ""
		const minutes = Math.round(left * seconds / done / 60)
		return minutes < 1 ? scT("<1 min") : scT("~%1 min").arg(minutes)
	}
	// The length cell of such a row: the rendering track's own percentage and time left.
	function scStemText(state, progress, left) {
		if (state === "fail") return scT("Download failed")
		if (state !== "render" || !(progress >= 0)) return scT("Stems") + "…"
		return Math.round(progress * 100) + "%" + (left ? " · " + left : "")
	}
	onScStemOwnChanged: {
		const p = scStemOwn, now = Date.now()
		if (!(p > 0)) { scStemSeen = null; scStemLeft = ""; return }
		if (!scStemSeen || p < scStemSeen.p) { scStemSeen = {t: now, p: p, step: -1}; scStemLeft = "" }
		else scStemLeft = scStemEta(p - scStemSeen.p, (now - scStemSeen.t) / 1000, 1 - p)
		const step = Math.floor(p * 4) // one journal line per quarter
		if (step !== scStemSeen.step) { scStemSeen.step = step; console.warn("EngineX stems progress=" + Math.round(p * 100) + "% left=" + scStemLeft) }
	}
	// One journal line per change of the queue: what Engine reported, and the places.
	onScStemCountChanged: {
		console.warn("EngineX stems queue=" + scStemCount + "/" + scStemTotal + " progress=" + Math.round(scStemProgress * 100) + "% rows=" + JSON.stringify(scStemRows))
		Qt.callLater(scStemSettle)
	}
	onScStemRenderingChanged: console.warn("EngineX stems step=" + (scStemRendering ? "render" : "idle") + " queue=" + scStemCount + "/" + scStemTotal + " rows=" + Object.keys(scStemRows).length)
	// The tapped row says the download failed for a while, then shows its length again.
	Timer {
		id: scStemFailed
		interval: 10000
		onTriggered: root.scStemFailSweep()
	}
	// No answer from Engine at all: the rows stop waiting, the next track goes.
	Timer {
		id: scStemRefused
		interval: 30000
		onTriggered: {
			if (root.scStemClaim) root.scStemMark(root.scStemAsked[root.scStemClaim.id] || [], "")
			root.scStemClaim = null
			root.scStemSend()
		}
	}
	function scStemStream(uid) {
		const lib = Planck.librarianController.collectionController
		const m = /(?:^|[?&\\r\\n])uri=streaming:\\/\\/TIDAL\\/Track\\/(\\d+)(?:#streaming%3A%2F%2FTIDAL%2FTrack%2F\\1)?(?:$|[\\r\\n])/.exec(lib.getTrackUrisFromUniversalIds([uid]) || "")
		if (!m) return false
		if (typeof root !== "undefined" && root && root.scScope === "tidal" && root.scTidalLoggedIn) return true
		// The service's track id from the row's uri: every row of one track, in any list, has it (the rows' own ids are per list),
		// so it is the one key of the row marks, the download and the queue.
		const gid = m[1]
		root.scStemWait = false
		// A track that is already on its way is not taken a second time: the row keeps showing where it is.
		const pending = root.scStemPending()
		if (pending[gid]) return true
		// Too many on their way: the tap starts nothing and the swipe says to wait (the answer is the "busy" one).
		root.scStemWait = Object.keys(pending).length >= root.scStemMax
		if (root.scStemWait) { console.warn("EngineX stems step=queue-full"); return "busy" }
		const gen = root.scStemAsk(gid)
		root.scStemMark([gid], "wait")
		const x = new XMLHttpRequest()
		x.open("GET", "http://127.0.0.1:8080/v1/enginex/stems/source?id=" + gid)
		x.onreadystatechange = function() {
			if (x.readyState !== 4) return
			// The request was given up (its row stopped waiting) or a later tap replaced it: this answer is stale. Otherwise the queue (or nothing, after a
			// failure) holds the track from here on.
			if (!root.scStemAnswered(gid, gen)) return
			// The service gave no full file (a NetEase track this account only previews,
			// no match, no network): say so on the row instead of dropping the tap.
			if (x.status !== 200) {
				console.warn("EngineX stems step=source-failed status=" + x.status)
				root.scStemMark([gid], "fail")
				if (!scStemFailed.running) { scStemFailed.interval = 10000; scStemFailed.restart() }
				return
			}
			const reply = JSON.parse(x.responseText)
			const rows = [gid, reply.row ? String(reply.row) : ""]
			root.scStemMark(rows, "wait")
			if (reply.trackId > 0) {
				root.scStemHand(reply.trackId, rows)
				return
			}
			const url = "file://" + encodeURI(reply.path).replace(/#/g, "%23").replace(/\\?/g, "%3F")
			// One import at a time: scStemImport holds one import's state, so a tap
			// that finds another one in progress waits for its turn (scStemTurn) and never
			// overwrites it. Its row keeps saying "wait".
			root.scStemTurn(gid, function() {
				// Trigger Engine's AddToDatabase step silently in the background: the C hook
				// intercepts loadTrackToDeck when the fragment starts with "enginex-import-only",
				// so the track enters m.db without touching any deck or refreshing the UI.
				Planck.getProperty("/Client/Librarian/AddToDatabaseAndLoadToDeck1").translator.url = url + "#enginex-import-only=" + (++root.scStemImportSeq)
				scStemImport.rows = rows
				root.scStemMark(scStemImport.rows, "wait")
				scStemImport.url = url
				scStemImport.path = reply.path
				scStemImport.tries = 40
				scStemImport.restart()
			})
		}
		x.send()
		return true
	}
	// An import has scStemImport to itself until Engine picks up the file:
	// the next one starts when it has stopped (or at once when it is idle).
	function scStemTurn(gid, run) {
		scStemTurns = scStemTurns.concat([{gid: gid, run: run}])
		scStemTurnNext()
	}
	function scStemTurnNext() {
		while (scStemTurns.length && !scStemImport.running) {
			const job = scStemTurns[0]
			scStemTurns = scStemTurns.slice(1)
			job.run()
		}
	}
	// The distinct tracks on their way through the import, by track id: asked for (the download), waiting for their turn, or importing.
	// Read at a tap, so nothing runs while idle.
	function scStemPending() {
		const ids = {}, now = Date.now()
		for (const id of Object.keys(scStemAsking)) if (now - scStemAsking[id].at < scStemAskMs) ids[id] = true
		for (const turn of scStemTurns) ids[turn.gid] = true
		if (scStemImport.running) ids[scStemImport.rows[0]] = true
		return ids
	}
	// The requests to the gateway: a tap opens one for its track (the number says which), the answer closes it. An answer to a request
	// that was given up or replaced by a later tap is dropped, so a late answer cannot queue the track a second time.
	function scStemAsk(gid) {
		const gen = ++scStemGen
		scStemAsking[gid] = {at: Date.now(), gen: gen}
		if (!scStemExpiry.running) { scStemExpiry.interval = scStemAskMs; scStemExpiry.restart() }
		return gen
	}
	function scStemAnswered(gid, gen) {
		const open = scStemAsking[gid]
		if (!open || open.gen !== gen) return false
		delete scStemAsking[gid]
		if (!Object.keys(scStemAsking).length) scStemExpiry.stop()
		return true
	}
	// Gives up the requests that did not answer in time: the row stops waiting. Runs from scStemExpiry, which waits for the oldest open
	// request and stops itself when none is open, so nothing runs while idle. The deck sets its clock from the network after boot: a request
	// can never have more than one period left, so more means the clock was set back and its deadline is counted again from now, once. Found
	// that way a second time it is given up at once. The wait is then at most two periods of the timer's own time, whatever the clock does,
	// and the timer is never armed for the length of a jump.
	function scStemExpire() {
		const now = Date.now()
		let next = -1
		for (const gid of Object.keys(scStemAsking)) {
			const open = scStemAsking[gid]
			if (open.at + scStemAskMs - now > scStemAskMs) {
				if (open.rebased) { delete scStemAsking[gid]; scStemMark([gid], ""); continue }
				open.at = now
				open.rebased = true
			}
			const left = open.at + scStemAskMs - now
			if (left <= 0) { delete scStemAsking[gid]; scStemMark([gid], "") }
			else if (next < 0 || left < next) next = left
		}
		if (next < 0) { scStemExpiry.stop(); return }
		scStemExpiry.interval = next
		scStemExpiry.restart()
	}
	Timer {
		id: scStemExpiry
		onTriggered: root.scStemExpire()
	}
	// The import lands in the internal m.db, but while a streaming collection is open
	// collectionController is that collection and cannot see it. So the gateway looks
	// the id up by file name; the controller scan (ids 1-2000) is only the fallback.
	Timer {
		id: scStemImport
		onRunningChanged: if (!running) Qt.callLater(root.scStemTurnNext)
		property string url: ""
		property string path: ""
		property int tries: 0
		property var trackIds: null
		property var rows: [] // the gateway ids of the rows this import is for (root.scStemRows)
		interval: 250; repeat: true
		function render(id) {
			if (!running) return // a slower reply after the render already started
			root.scStemHand(id, rows)
			stop()
		}
		onTriggered: {
			if (tries-- <= 0) { root.scStemMark(rows, ""); stop(); return } // Engine did not import the file
			const x = new XMLHttpRequest()
			x.open("GET", "http://127.0.0.1:8080/v1/enginex/stems/track-id?path=" + encodeURIComponent(path))
			x.onreadystatechange = function() {
				if (x.readyState !== 4) return
				if (x.status === 200) {
					const r = JSON.parse(x.responseText)
					if (r.trackId > 0) render(r.trackId)
					return
				}
				if (!trackIds) trackIds = Array.from({ length: 2000 }, (_, i) => i + 1)
				const lines = (Planck.librarianController.collectionController.getTrackUrisFromUniversalIds(trackIds) || "").split("\\n")
				const hit = lines.find(l => l.indexOf(encodeURI(path.replace("/data/", "/")).replace(/#/g, "%23").replace(/\\?/g, "%3F") + "?") >= 0)
				const id = hit && /[?&]trackId=(\\d+)/.exec(hit)
				if (id) render(id[1])
			}
			x.send()
		}
	}
	Instantiator {
		model: root.scDeckList()
		delegate: QtObject {
			readonly property int deckIdx: parseInt(modelData)
			// Pads stay in Engine's own mode (HOT CUE) when a track loads (#71): they
			// used to jump to STEMS for every stemmed track, which is every track.
			readonly property QObjProperty pUri: Planck.getProperty("/Engine/Deck%1/Track/TrackUri".arg(deckIdx))
			readonly property string uri: pUri && pUri.translator ? pUri.translator.string : ""
			onUriChanged: root.scSwapStemmed(deckIdx, uri)
		}
	}
	property var scPriorityXhr: null
	property string scPriorityLast: ""
	function scPrioritizeTrack(path, source, deck, net) {
		if (source === "focus" && typeof scUsbPreparing === "boolean" && !scUsbPreparing) return
		if (path && path.indexOf("file:///media/") === 0) {
			try { path = decodeURIComponent(path.slice(7)) } catch (e) { path = path.slice(7) }
		}
		const hasPath = !!path && path.indexOf("/media/") === 0
		const hasNet = !hasPath && !!net && net.indexOf("net://") === 0
		if (!hasPath && !hasNet) return
		const key = source + ":" + (deck || 0) + ":" + (hasPath ? path : net)
		if (key === scPriorityLast) return
		scPriorityLast = key
		if (!scPriorityXhr) scPriorityXhr = new XMLHttpRequest()
		if (scPriorityXhr.readyState > 0 && scPriorityXhr.readyState < 4) scPriorityXhr.abort()
		scPriorityXhr.open("POST", "http://127.0.0.1:8080/v1/enginex/rekordbox/priority")
		scPriorityXhr.setRequestHeader("Content-Type", "application/json")
		scPriorityXhr.send(JSON.stringify({ path: hasPath ? path : "", net: hasNet ? net : "", source: source, deck: deck || 0 }))
	}
	// A streamed row with a stemmed local copy (the services' own Stems lists)
	// is swapped for that copy as it loads, so the deck has its Stems. Engine's
	// own import finds the track it already imported; a playing deck is left alone.
	function scSwapStemmed(deck, uri) {
		// Every URI change (a load, an unload, the same track again) is a new load of the deck: an answer to an older one is dropped (#305).
		const load = root.scLoadSeq[deck] = (root.scLoadSeq[deck] || 0) + 1
		const m = /^streaming:\\/\\/TIDAL\\/Track\\/(\\d+)$/.exec(uri)
		const slot = root.scScope || "tidal" // what the slot's backend is as this track loads
		// Real TIDAL's tracks: a gateway track of the same number is not this one. The scope must really be tidal: with no scope selected
		// (TIDAL disabled in Sources keeps the pairing) the gateway can still be what plays, and "tidal" above is only the mark's default.
		const real = root.scScope === "tidal" && root.scTidalLoggedIn
		root.scNoteService(deck, m ? slot : "") // the last track's service must not outlive it
		if (m && typeof root !== "undefined" && root && root.scStemRows && root.scStemRows[m[1]] === "fail") { if (root.scStemMark) root.scStemMark([m[1]], ""); if (root.scStemFailSweep) root.scStemFailSweep() }
		if (!m) {
			if (uri && root.scFourDeckRole === "") {
				const np = Planck.getProperty("/Engine/Deck%1/Track/TrackNetworkPath".arg(deck))
				root.scPrioritizeTrack(uri, "deck", deck, np && np.translator ? np.translator.string : "")
			}
			return
		}
		const x = new XMLHttpRequest()
		x.open("GET", "http://127.0.0.1:8080/v1/enginex/stems/local?id=" + m[1])
		x.onreadystatechange = function() {
			if (x.readyState !== 4 || root.scLoadSeq[deck] !== load) return
			const cur = Planck.getProperty("/Engine/Deck%1/Track/TrackUri".arg(deck)) // the deck may have no listener (four-deck roles) while its track changes
			if (!cur || !cur.translator || cur.translator.string !== uri) return
			if (!real) root.scNoteService(deck, root.scServiceOf(x) || slot) // 404 (no stemmed copy) names the service too
			if (x.status !== 200 || real || Planck.getProperty("/Engine/Deck%1/PlayState".arg(deck)).translator.state) return
			const info = JSON.parse(x.responseText)
			if (info.ready === false) return
			Planck.getProperty("/Client/Librarian/AddToDatabaseAndLoadToDeck%1".arg(deck)).translator.url = "file://" + encodeURI(info.path).replace(/#/g, "%23").replace(/\\?/g, "%3F")
		}
		x.send()
	}
	Instantiator {
		id: scProviders
		model: Planck.librarianController.streamingInterfaceController.providerModel
		delegate: QtObject {
			readonly property var tidalProvider: String(provider.name).toUpperCase() === "TIDAL" ? provider : null
			function ensure() { if (["TIDAL", "Tidal"].indexOf(provider.name) >= 0 && !provider.integrated) provider.integrated = true }
			readonly property Connections watcher: Connections {
				target: provider
				ignoreUnknownSignals: true
				function onIntegratedChanged() { ensure() }
				function onLoggedInChanged() {
					if (!tidalProvider) return
					console.warn("EngineX load step=carrier scope=" + root.scScope + " loggedIn=" + !!provider.loggedIn)
					if (!provider.loggedIn && root.scTidalLogoutPending) {
						root.scTidalLogoutPending = false
						if (root.scScope !== "tidal") root.scGatewayLogin(tidalProvider)
					}
				}
			}
			Component.onCompleted: ensure()
		}
	}
"""

USB_PREPARING_BANNER = """
		// Like stock RetryingHint.qml: passive feedback. Modal prompts.post would
		// steal live playback controls and focus (#142).
		Rectangle {
			objectName: "EngineX_UsbPreparingBanner"
			enabled: false
			visible: root.scUsbPreparing || root.scUsbPrepareError !== ""
			z: 900
			anchors.horizontalCenter: parent.horizontalCenter
			y: 16
			height: 46
			width: Math.min(parent.width - 32, scUsbPreparingLabel.implicitWidth + 36)
			radius: 8
			color: Style.surface03Color
			border.width: 1
			border.color: root.scUsbPrepareError !== "" ? (Style.errorColor || "#e05050") : Style.active01Color
			Text {
				id: scUsbPreparingLabel
				anchors.centerIn: parent
				width: Math.min(implicitWidth, parent.width - 24)
				elide: Text.ElideRight
				text: root.scUsbLoadingText()
				color: Style.font02Color
				font.pixelSize: 22
				font.family: root.robotoMediumFontLoader.name
			}
		}
"""

# One field of a WebDAV or NAS server typed on the deck: stock EmbeddedTextInputLayout
# inside a Popup at ZValues.Modal (parent: root, as ColorWheelDialog / SettingsOverlay use)
# so QQuickOverlay routes touch above ControlCenter (Drawer, ZValues.ControlCenter) while
# modal: false leaves the virtual Keyboard (ZValues.Keyboard) touchable and background
# AIRMouseEventBlocker + MouseArea blocks pass-through to Settings underneath.
SERVER_INPUT = """	readonly property Component scServerInput: Popup {
		id: scServerPopup
		parent: root
		anchors.centerIn: parent
		width: uiContainer.width
		height: uiContainer.height
		padding: 0
		z: ZValues.Modal
		modal: false
		dim: false
		focus: true
		closePolicy: Popup.NoAutoClose
		property bool scDone: false
		property bool scClosing: false
		readonly property alias field: scServerFieldLayout
		background: Rectangle {
			color: Style.surface01Color
			AIRMouseEventBlocker { anchors.fill: parent }
			MouseArea { anchors.fill: parent }
		}
		contentItem: ScInput.EmbeddedTextInputLayout {
			id: scServerFieldLayout
			objectName: "EmbeddedTextInputLayout"
			onDone: text => {
				if (scServerPopup.scClosing) return
				scServerPopup.scDone = true
				scServerPopup.scClosing = true
				root.scServerNext(text)
				scServerPopup.close()
				scServerPopup.destroy()
			}
			onCancelled: {
				if (scServerPopup.scClosing) return
				scServerPopup.scClosing = true
				root.scServerStop()
				scServerPopup.close()
				scServerPopup.destroy()
			}
		}
		Connections {
			target: root
			function onIsQuittingChanged() {
				if (root.isQuitting && !scServerPopup.scClosing) {
					scServerPopup.scClosing = true
					root.scServerStop()
					scServerPopup.close()
					scServerPopup.destroy()
				}
			}
		}
		Component.onCompleted: {
			if (root.isQuitting) { scClosing = true; destroy(); return }
			if (root.scServerDlgs.indexOf(this) < 0) root.scServerDlgs = root.scServerDlgs.concat([this])
			root.scServerField(field)
			open()
			field.forceActiveFocus()
		}
		Component.onDestruction: {
			root.scServerDlgs = root.scServerDlgs.filter(d => d !== this)
			if (!scDone) root.scServerStop()
		}
	}
"""

LOGIN_LAYER_530 = """			AIRMouseEventBlocker { anchors.fill: parent }"""

LOGIN_POPUP_OPEN_530 = """
		Popup {
			id: scLoginPopup
			parent: root
			anchors.centerIn: parent
			width: uiContainer.width
			height: uiContainer.height
			padding: 0
			z: ZValues.Modal
			modal: false
			dim: false
			focus: true
			closePolicy: Popup.NoAutoClose
			visible: root.scLogin !== "" && !root.scServerTyping
			background: null
			Connections {
				target: root
				function onIsQuittingChanged() {
					if (root.isQuitting) {
						root.scServerStop()
						root.scLogin = ""
						root.scLoginOpen = ""
					}
				}
			}
			contentItem:"""

LOGIN_POPUP_CLOSE_530 = "\n\t\t}"

LOGIN_DIALOG = """
		Rectangle {
@LOGIN_LAYER@
			visible: root.scLogin !== "" && !root.scServerTyping // the stock text input of Engine opens below this panel
			color: "#e0000000"
			readonly property var service: root.scServices.find(s => s.id === root.scLogin)
			readonly property bool servers: root.scLogin === "webdav" || root.scLogin === "nas"
			readonly property var serverList: root.scServersOf(root.scLogin)
			MouseArea { anchors.fill: parent }
			Rectangle {
				anchors.centerIn: parent
				width: 1040; height: 660
				radius: 24
				color: Style.surface02Color
				Rectangle {
					x: 40; y: 60
					width: 540; height: 540
					radius: 16
					color: "white"
					readonly property bool renew: root.scLoginStatus === "expired" || root.scLoginStatus === "error"
					Image {
						anchors.centerIn: parent
						width: 508; height: 508
						smooth: false
						cache: false
						opacity: parent.renew ? 0.08 : 1
						visible: root.scLoginSerial > 0
						source: root.scLogin && root.scLoginSerial > 0 ? "http://127.0.0.1:8080/v1/enginex/login/qr?provider=" + root.scLogin + "&n=" + root.scLoginSerial : ""
					}
					Text {
						anchors.centerIn: parent
						width: 460
						visible: parent.renew
						horizontalAlignment: Text.AlignHCenter
						wrapMode: Text.WordWrap
						text: root.scT("Tap for a new QR code")
						color: "black"
						font: Style.fontH0
					}
					MouseArea {
						anchors.fill: parent
						enabled: parent.renew
						onClicked: root.scLoginBegin(root.scLogin)
					}
				}
				Image {
					x: 620; y: 70
					width: 88; height: 88
					mipmap: true
					cache: false // #316: not the texture Engine's own icons share (their mipmap setting differs)
					source: root.scLogin ? root.scIcon(root.scLogin) : ""
				}
				Text {
					x: 620; y: 180
					width: 380
					text: parent.parent.service ? parent.parent.service.name : ""
					color: Style.font02Color
					font: Style.fontH0
				}
				Text {
					x: 620; y: 240
					width: 380
					visible: !parent.parent.servers || parent.parent.serverList.length === 0
					wrapMode: Text.WordWrap
					color: Style.font02Color
					font: Style.fontH1
					text: {
						if (parent.parent.servers && root.scServerError) return root.scServerError
						if (root.scLoginStatus === "error") return root.scT("Couldn't load the login code. Tap the code to retry.")
						if (root.scLoginStatus === "expired") return root.scT("The QR code expired.")
						if (root.scLoginStatus === "scanned") return root.scT("Confirm on your phone")
						if (root.scLogin === "netease") return root.scT("Scan in the NetEase Cloud Music app, not with the camera or WeChat") + "\n\n" + root.scT("Only one phone? Take a photo of this code, then in the app tap Scan and pick the photo from Album.")
						return root.scT(root.scLoginLocal ? "Scan with your phone camera. Phone and deck must be on the same network." : "Scan with your phone camera.")
					}
				}
				Rectangle {
					x: 620; y: 520
					width: 380; height: 80
					radius: 16
					visible: !parent.parent.servers
					color: closeArea.pressed ? Style.focus02Color : Style.surface03Color
					Text {
						anchors.centerIn: parent
						text: root.scT("Not now")
						color: Style.font02Color
						font: Style.fontH1
					}
					MouseArea {
						id: closeArea
						anchors.fill: parent
						onClicked: { root.scLogin = ""; root.scLoginOpen = ""; root.scLoginReqGen = (root.scLoginReqGen || 0) + 1 }
					}
				}
				// WebDAV or NAS: the servers (tap one to edit it on the deck), typing one in, done.
				Text {
					x: 620; y: 240
					width: 380
					visible: parent.parent.servers && parent.parent.serverList.length > 0
					wrapMode: Text.WordWrap
					maximumLineCount: 2
					elide: Text.ElideRight
					color: Style.font02Color
					font: Style.fontH2
					text: root.scServerError || root.scT("Scan with your phone camera.")
				}
				ListView {
					x: 620; y: 310
					width: 380; height: 196
					visible: parent.parent.servers
					clip: true
					spacing: 8
					model: parent.parent.serverList
					delegate: Rectangle {
						id: scServer
						width: 380; height: 60
						radius: 12
						property bool armed: false
						color: editArea.pressed ? Style.focus02Color : Style.surface03Color
						Text {
							x: 16
							width: 380 - 16 - 150
							anchors.verticalCenter: parent.verticalCenter
							elide: Text.ElideRight
							text: modelData.name
							color: Style.font02Color
							font: Style.fontH2
						}
						MouseArea {
							id: editArea
							anchors { left: parent.left; top: parent.top; bottom: parent.bottom; right: removeArea.left }
							onClicked: root.scServerEdit(root.scLogin, modelData)
						}
						MouseArea {
							id: removeArea
							anchors { right: parent.right; top: parent.top; bottom: parent.bottom }
							width: 150
							onClicked: {
								if (scServer.armed) root.scServerSave(root.scLogin, {action: "remove", id: modelData.id})
								else scServer.armed = true
							}
							Text {
								anchors.centerIn: parent
								width: 140
								horizontalAlignment: Text.AlignHCenter
								wrapMode: Text.WordWrap
								text: root.scT(scServer.armed ? "Tap again to remove" : "Remove")
								color: Style.font02Color
								font: Style.fontH3
							}
						}
					}
				}
				Rectangle {
					x: 620; y: 520
					width: 182; height: 80
					radius: 16
					visible: parent.parent.servers && !!root.scServerInput
					color: addArea.pressed ? Style.focus02Color : Style.surface03Color
					Text {
						anchors.centerIn: parent
						width: 170
						horizontalAlignment: Text.AlignHCenter
						wrapMode: Text.WordWrap
						text: root.scT("Enter manually")
						color: Style.font02Color
						font: Style.fontH2
					}
					MouseArea {
						id: addArea
						anchors.fill: parent
						onClicked: root.scServerEdit(root.scLogin, null)
					}
				}
				Rectangle {
					x: 818; y: 520
					width: 182; height: 80
					radius: 16
					visible: parent.parent.servers
					color: doneArea.pressed ? Style.focus02Color : Style.surface03Color
					Text {
						anchors.centerIn: parent
						text: root.scT("Done")
						color: Style.font02Color
						font: Style.fontH1
					}
					MouseArea {
						id: doneArea
						anchors.fill: parent
						onClicked: { root.scServerError = ""; root.scLoginDone() }
					}
				}
			}
		}
"""

SOURCE_ENTER = """
    function scSourceEnter() {
        const nav = controller.navigation()
        const sources = Planck.librarianController.browserSourceControllerPtr()
        const available = nav.availableSourceIndex >= 0
        const model = available ? sources.availableSourceModel() : sources.connectedSourceModel()
        const row = available ? nav.availableSourceIndex : nav.connectedSourceIndex
        const name = row >= 0 ? String(model.data(model.index(row, 0), root.scSourceNameRole)).trim() : ""
        const streaming = root.scSourceTypeText(model, row) === "Streaming"
        if (streaming && ["TIDAL", "Tidal", "SoundCloud", "Beatport LINK"].indexOf(name) >= 0) {
            if (root.scScope && root.scSources.indexOf(root.scScope) >= 0) root.scOpen(root.scScope)
            return
        }
        nav.enter()
    }
"""

SOURCE_FOOTER = """
	property var scTidalRow: null
	property string scFocusKind: ""
	property int scFocusRow: -1
	property string scFocusService: ""
	readonly property var pScSourceIndex: Planck.getProperty("/Qml/ControlFocus/ScSourceIndex")
	readonly property var pScSourceSelect: Planck.getProperty("/Qml/ControlFocus/ScSourceSelect")
	function scHiddenSourceName(name, typeText) {
		return typeText === "Streaming" && ["TIDAL", "Tidal", "SoundCloud", "Beatport", "Beatport LINK"].indexOf(String(name || "")) >= 0
	}
	// EngineX's internal save drive (engine-ui-guard registers it with -extraDriveDir):
	// Engine keeps streamed tracks' cues, loops and grids there and has nothing on it
	// to browse, so it is never listed. Known by its path, a user's drive can have any
	// name; Engine Link offers the other deck's as net://<that deck>/stream-save.
	function scHiddenSource(id, name, typeText) {
		const path = String(id || "")
		return path === "/data/enginex/stream-save" || (path.startsWith("net://") && path.endsWith("/stream-save")) || scHiddenSourceName(name, typeText)
	}
	function scFindAvailableSource() {
		let p = connectedSource.parent
		while (p && p.objectName !== "SourceScreenContentColumn" && p.parent) p = p.parent
		if (!p) return null
		function walk(n) {
			if (!n) return null
			if (n.objectName === "AvailableSource") return n
			const ch = n.children || []
			for (let i = 0; i < ch.length; i++) {
				const hit = walk(ch[i])
				if (hit) return hit
			}
			return null
		}
		return walk(p)
	}
	function scEnsureVisible(item) {
		if (!item) return
		let p = connectedSource.parent
		while (p && typeof p.ensureItemVisible !== "function") p = p.parent
		if (p) p.ensureItemVisible(item)
	}
	function scEntries() {
		const list = []
		const sources = Planck.librarianController.browserSourceControllerPtr()
		const cm = sources.connectedSourceModel()
		for (let i = 0; cm && i < cm.rowCount(); i++) {
			const nm = cm.data(cm.index(i, 0), root.scSourceNameRole)
			if (!scHiddenSource(nm, nm, root.scSourceTypeText(cm, i))) list.push({ kind: "conn", row: i, id: "" })
		}
		const svcs = root.scServices.filter(s => root.scSources.indexOf(s.id) >= 0)
		for (let i = 0; i < svcs.length; i++) {
			list.push({ kind: "footer", row: i, id: svcs[i].id })
		}
		if (connectedSource.expanded) {
			const am = sources.availableSourceModel()
			for (let i = 0; am && i < am.rowCount(); i++) {
				const nm = am.data(am.index(i, 0), root.scSourceNameRole)
				if (!scHiddenSource(nm, nm, root.scSourceTypeText(am, i))) list.push({ kind: "avail", row: i, id: "" })
			}
		}
		return list
	}
	function scSyncAvailFocus() {
		const avail = scFindAvailableSource()
		if (avail) avail.scFocusRow = scFocusKind === "avail" ? scFocusRow : -1
	}
	function scStep(dir) {
		const list = scEntries()
		if (!list.length) return
		let cur = -1
		for (let i = 0; i < list.length; i++) {
			if (list[i].kind === scFocusKind && (scFocusKind === "footer" ? list[i].id === scFocusService : list[i].row === scFocusRow)) {
				cur = i
				break
			}
		}
		const next = cur < 0 ? (dir < 0 ? list.length - 1 : 0) : Math.max(0, Math.min(list.length - 1, cur + (dir < 0 ? -1 : 1)))
		const e = list[next]
		scFocusKind = e.kind
		scFocusRow = e.row
		scFocusService = e.id
		scSyncAvailFocus()
		if (e.kind === "conn") scEnsureVisible(connectedSource.itemAtIndex ? connectedSource.itemAtIndex(e.row) : null)
		else if (e.kind === "footer") scEnsureVisible(connectedSource.footerItem ? connectedSource.footerItem.scRepeater.itemAt(e.row) : null)
	}
	function scActivate() {
		if (!scFocusKind) { scStep(1); return }
		const sources = Planck.librarianController.browserSourceControllerPtr()
		if (scFocusKind === "footer" && scFocusService) {
			root.scOpen(scFocusService)
			return
		}
		if (scFocusKind === "conn" && scFocusRow >= 0) {
			const cm = sources.connectedSourceModel()
			if (cm && scFocusRow < cm.rowCount()) sources.select(cm.index(scFocusRow, 0))
			return
		}
		if (scFocusKind === "avail" && scFocusRow >= 0) {
			const am = sources.availableSourceModel()
			if (am && scFocusRow < am.rowCount()) sources.select(am.index(scFocusRow, 0))
			return
		}
	}
	Connections {
		target: PlanckGUI.views.sourceScreenView
		function onVisibleChanged() {
			if (!PlanckGUI.views.sourceScreenView.visible) {
				connectedSource.scFocusKind = ""
				connectedSource.scFocusRow = -1
				connectedSource.scFocusService = ""
				connectedSource.scSyncAvailFocus()
			} else if (connectedSource.scTidalRow && connectedSource.scTidalRow.isCurrent && root.scScope && root.scSources.indexOf(root.scScope) >= 0) {
				connectedSource.scFocusKind = "footer"
				connectedSource.scFocusService = root.scScope
				connectedSource.scFocusRow = -1
				connectedSource.scSyncAvailFocus()
			}
		}
	}
	Keys.onUpPressed: scStep(-1)
	Keys.onDownPressed: scStep(1)
	Keys.onReturnPressed: scActivate()
	Keys.onEnterPressed: scActivate()
	Connections {
		target: connectedSource.pScSourceIndex ? connectedSource.pScSourceIndex.translator : null
		function onStateChanged() {
			if (!PlanckGUI.views.sourceScreenView.visible || root.messageBoxOpen) return
			const v = connectedSource.pScSourceIndex.translator.value
			if (v !== 0) connectedSource.scStep(v < 0 ? -1 : 1)
		}
	}
	Connections {
		property int prevCount: 0
		Component.onCompleted: {
			const tr = connectedSource.pScSourceSelect && connectedSource.pScSourceSelect.translator
			if (tr) prevCount = tr.stateTrueCount
		}
		target: connectedSource.pScSourceSelect ? connectedSource.pScSourceSelect.translator : null
		function onStateChanged() {
			const tr = connectedSource.pScSourceSelect.translator
			if (!tr || !tr.state) return
			const c = tr.stateTrueCount
			if (prevCount !== c) {
				prevCount = c
				tr.state = false
				if (PlanckGUI.views.sourceScreenView.visible && !root.messageBoxOpen) connectedSource.scActivate()
			}
		}
	}
	footer: Column {
		// The repeater lives in the footer component: ListView-level code reaches it through this alias.
		property alias scRepeater: scFooterRepeater
		width: connectedSource.width
		Rectangle {
			objectName: "EngineX_UsbPreparingRow"
			visible: root.scUsbPreparing
			width: connectedSource.width
			height: root.scUsbPreparing ? 108 : 0
			enabled: false
			radius: 16
			color: Style.surface02Color
			Text {
				x: connectedSource.delegateLeftPadding + 80
				width: parent.width - (connectedSource.delegateLeftPadding + 96)
				anchors.verticalCenter: parent.verticalCenter
				elide: Text.ElideRight
				text: root.scUsbLoadingText()
				color: Style.font02Color
				font: Style.fontH1
			}
		}
		Repeater {
			id: scFooterRepeater
			model: root.scSourceEntries // the services switched on and one entry per server
			MouseArea {
				width: connectedSource.width
				height: 108
				onClicked: root.scOpen(modelData.id)
				Rectangle {
					anchors.fill: parent
					radius: 16
					color: (connectedSource.scFocusKind === "footer" && connectedSource.scFocusService === modelData.id) || parent.pressed ? Style.focus02Color : Style.surface02Color
					border.color: Style.icon02Color
					border.width: connectedSource.scTidalRow && connectedSource.scTidalRow.isCurrent && root.scScope === modelData.id ? 2 : 0
				}
				Image {
					x: connectedSource.delegateLeftPadding + 8
					anchors.verticalCenter: parent.verticalCenter
					width: 48; height: 48
					mipmap: true
					cache: false // #316: not the texture Engine's own icons share (their mipmap setting differs)
					source: root.scIcon(modelData.id)
				}
				Text {
					x: connectedSource.delegateLeftPadding + 80
					anchors.verticalCenter: parent.verticalCenter
					text: modelData.name
					color: Style.font02Color
					font: Style.fontH1
				}
				MouseArea {
					anchors { right: parent.right; top: parent.top; bottom: parent.bottom }
					width: 140
					visible: modelData.id !== "tidal" && modelData.id !== "rekordbox" && modelData.id !== "nas" && modelData.kind !== "nas" && modelData.kind !== "webdav"
					onClicked: { root.scLoginOpen = ""; root.scLoginBegin(modelData.id) }
					Text {
						anchors.centerIn: parent
						text: root.scT(root.scLoggedIn.indexOf(modelData.id) >= 0 ? "Switch account" : "Scan to log in")
						color: Style.font02Color
						font: Style.fontH3
					}
				}
			}
		}
	}
"""

# Connect New Sources, minus stock TIDAL (kept integrated for the custom services; Engine
# names it "Tidal"), SoundCloud and Beatport LINK, which stream-sync replaces. A GridView keeps a blank cell for a hidden delegate; Grid skips it.
# The GridView properties SourceScreen.qml sets stay declared.
AVAILABLE_SOURCE = """import QtQuick
import Planck

Grid {
	id: availableSource
	objectName: "AvailableSource"

	property int columnCount: 5
	property int cellPadding: 16
	readonly property real cellWidth: width / columnCount
	readonly property real cellHeight: cellWidth
	readonly property real contentHeight: implicitHeight
	property bool interactive: false
	property int currentIndex: -1
	property int scFocusRow: -1
	readonly property int scEffectiveRow: scFocusRow >= 0 ? scFocusRow : currentIndex
	readonly property Item currentItem: scEffectiveRow >= 0 && scEffectiveRow < scRepeater.count ? scRepeater.itemAt(scEffectiveRow) : null

	columns: columnCount
	Repeater {
		id: scRepeater
		model: Planck.librarianController.browserSourceControllerPtr().availableSourceModel()
		delegate: AvailableSourceDelegate {
			visible: model.typeText !== "Streaming" || ["TIDAL", "Tidal", "SoundCloud", "Beatport LINK"].indexOf(model.name) < 0
			width: availableSource.cellWidth
			height: availableSource.cellHeight
			cellContentWidth: availableSource.cellWidth - availableSource.cellPadding * 2
			cellCcontentHeight: availableSource.cellHeight - availableSource.cellPadding * 2
		}
	}
}
"""

# Bluetooth panel: "Output Source" under "Assign Input to", for the speaker the panel's own Available Devices
# list pairs and connects. Only models that offer more than one output (Layer A/B, Main/Booth/Headphones/Zone).
BLUETOOTH_OUT_ENTRY = """            PrefsConditionalEntry {
                active: Config.audio.hasBluetoothOutput && root.scBtLayers.length > 1
                sourceComponent: ListEntry {
                    implicitHeight: 72
                    text: "Output Source"
                    objectName: "Bluetooth_OutputSource"
                    textColor: Style.font02Color
                    values: root.scBtLabels(root.scBtLayers)
                    currentValue: root.scBtLabel(root.scBtLayer)
                    onSelected: index => {
                        root.scBtSet(root.scBtLayers[index])
                    }
                    entryWidth: narrow
                        ? PrefsComponentSizes.ListEntryButton.Smaller
                        : PrefsComponentSizes.ListEntryButton.Default
                }
            }
"""
BLUETOOTH_SELECT = [
    ("    navigation: controller.navigation\n",
     "    navigation: controller.navigation\n"
     "    Connections {\n"
     "        target: dialog.controller\n"
     "        function onVisibleChanged() { if (dialog.controller.visible) root.scBtLoad() }\n"
     "    }\n"
     "    Component.onCompleted: root.scBtLoad()\n"),
    ('            PrefsSliderEntry {\n                text: "Bluetooth Device Volume"\n',
     BLUETOOTH_OUT_ENTRY + '            PrefsSliderEntry {\n                text: "Bluetooth Device Volume"\n'),
]


STREAM_SWITCHES = """
	Repeater {
		model: root.scServices.filter(s => s.id !== "rekordbox").filter(s => s.id !== "nas").filter(s => s.id !== "webdav") // libraries, not services to switch
		SwitchEntry {
			text: modelData.name
			visible: !root.scOff("gateway")
			icon.source: root.scIcon(modelData.id)
			icon.useOriginal: true
			checkedExternally: root.scSources.indexOf(modelData.id) >= 0
			onClicked: root.scSetSource(modelData.id, !(root.scSources.indexOf(modelData.id) >= 0))
		}
	}
"""

# Settings > Services > Cloud (maintainer, 2026-11-27: under Cloud, with Dropbox, not with the
# streaming services): NAS and WebDAV, each turned on and off for all its servers, and the
# button that opens the panel where its servers are added, edited and removed.
CLOUD_ENTRIES = """
	labelVisible: true
	SwitchEntry {
		text: "NAS"
		objectName: "EngineX_NASSwitch"
		visible: !root.scOff("gateway")
		icon.source: root.scIcon("nas")
		icon.useOriginal: true
		checkedExternally: root.scNasOn
		onClicked: root.scSwitchServers("nas", !root.scNasOn)
	}
	PrefsButtonEntry {
		text: "NAS Servers"
		objectName: "EngineX_NASServers"
		buttonText: "Edit"
		visible: !root.scOff("gateway") && root.scNasOn
		onClicked: { root.scLoginOpen = ""; root.scLoginBegin("nas") }
	}
	SwitchEntry {
		text: "WebDAV"
		objectName: "EngineX_WebDAVSwitch"
		visible: !root.scOff("gateway")
		icon.source: root.scIcon("webdav")
		icon.useOriginal: true
		checkedExternally: root.scWebdavOn
		onClicked: root.scSwitchServers("webdav", !root.scWebdavOn)
	}
	PrefsButtonEntry {
		text: "WebDAV Servers"
		objectName: "EngineX_WebDAVServers"
		buttonText: "Edit"
		visible: !root.scOff("gateway") && root.scWebdavOn
		onClicked: { root.scLoginOpen = ""; root.scLoginBegin("webdav") }
	}
"""

WAVEFORM_ENTRY = """import QtQuick 2.12
import StateMap 1.0
import Planck 1.0
import "Base"
ListEntry {
	text: "Waveform Style"
	readonly property var ids: ["denon", "rgb", "3band"]
	values: ["Denon", "RGB", "3-Band"]
	currentValue: values[Math.max(0, ids.indexOf(root.scWave))]
	onSelected: function(index) { root.scSetWave(ids[index]) }
}
"""

QUALITY_ENTRY = """
		EntryBase.ListEntry {
			text: "Streaming Quality"
			visible: !root.scOff("gateway")
			readonly property var ids: ["flac", "320k"]
			values: ["Lossless", "320kbps"]
			currentValue: values[Math.max(0, ids.indexOf(root.scQuality))]
			onSelected: function(index) { root.scCall("quality=" + ids[index]) }
		},
		EntryBase.ListEntry {
			text: "NetEase Download"
			visible: !root.scOff("gateway")
			readonly property var ids: ["official", "deemix"]
			values: ["Official", "Deemix First"]
			currentValue: values[Math.max(0, ids.indexOf(root.scNeteaseMode))]
			onSelected: function(index) { root.scCall("neteaseMode=" + ids[index]) }
		},
		EntryBase.ListEntry {
			text: "Spotify Audio Source"
			visible: !root.scOff("gateway")
			readonly property var ids: ["auto", "deezer", "netease", "beatport", "applemusic", "soundcloud"]
			values: ["Auto", "Deezer", "NetEase", "Beatport", "Apple Music", "SoundCloud"]
			currentValue: values[Math.max(0, ids.indexOf(root.scSpotifySource))]
			onSelected: function(index) { root.scCall("spotifySource=" + ids[index]) }
		},
		EntryBase.ListEntry {
			text: "Stems Processing"
			visible: !root.scIsAZ04
			readonly property var ids: ["auto", "lan", "server", "local"]
			values: ["Auto", "LAN Computer", "Server", "On Deck"]
			currentValue: values[Math.max(0, ids.indexOf(root.scStemsTarget))]
			onSelected: function(index) { root.scCall("stemsTarget=" + ids[index]) }
		},
"""

def switch_entry(text, flag, key, extra=""):
    """An On/Off setting as Engine's own switch row (Entries/Base/SwitchEntry.qml), the
    control stock uses for its two-state preferences. A tap sends the opposite of the
    state stream-sync last reported. Both bases expose checkedExternally."""
    return (f'\n\t\tEntryBase.SwitchEntry {{\n\t\t\ttext: "{text}"\n{extra}'
            f'\t\t\tcheckedExternally: !!root.{flag}\n'
            f'\t\t\tonClicked: root.scCall("{key}=" + (root.{flag} ? 0 : 1))\n\t\t}},\n')


# Settings -> Services: streaming, live stream and Pro DJ Link. The gate probe looks
# for objectName ControlCenter_LiveStream (it was a Control Center tile up to #50).
SERVICES_ENTRIES = (QUALITY_ENTRY
    + switch_entry("Live Stream", "scBroadcastOn", "broadcast", '\t\t\tobjectName: "ControlCenter_LiveStream"\n\t\t\tvisible: !root.scOff("dsp-guards")\n')
    + switch_entry("Pro DJ Link", "scProlinkShare", "prolinkShare", '\t\t\tvisible: !root.scOff("rb-bridge")\n')
    + switch_entry("Remote Load (LAN API)", "scRemoteLoad", "remoteLoad"))

# User Profile -> Display: deck BPM decimal places (#229).
DISPLAY_ENTRIES = """
		EntryBase.ListEntry {
			text: "BPM Decimals"
			values: ["1", "2"]
			currentValue: String(root.scBpmDecimals === 1 ? 1 : 2)
			onSelected: function(index) { root.scCall("bpmDecimals=" + values[index]) }
		},
"""

# User Profile -> Playback: audio DSP and playback.
PLAYBACK_ENTRIES = (switch_entry("Restore BPM on Sync Off", "scRestoreBpmOnUnsync", "restoreBpmOnUnsync")
    + switch_entry("Master Soft Clipper", "scMasterLimiter", "masterLimiter", '\t\t\tvisible: !root.scOff("dsp-guards")\n')
    + switch_entry("Auto-Gain", "scAutoGain", "autoGain", '\t\t\tvisible: !root.scOff("dsp-guards")\n') + """
		EntryBase.ListEntry {
			text: "Layer A Output"
			visible: root.scIsPlayerBoard && !root.scOff("dsp-guards") && !root.scOff("phono-out")
			readonly property var ids: ["line", "2mv", "5mv", "10mv", "20mv"]
			values: ["Line", "Phono 2 mV", "Phono 5 mV", "Phono 10 mV", "Phono 20 mV"]
			currentValue: values[Math.max(0, ids.indexOf(root.scPhonoA))]
			onSelected: function(index) { root.scConfirmPhono("A", ids[index]) }
		},
		EntryBase.ListEntry {
			text: "Layer B Output"
			visible: root.scIsPlayerBoard && !root.scOff("dsp-guards") && !root.scOff("phono-out")
			readonly property var ids: ["line", "2mv", "5mv", "10mv", "20mv"]
			values: ["Line", "Phono 2 mV", "Phono 5 mV", "Phono 10 mV", "Phono 20 mV"]
			currentValue: values[Math.max(0, ids.indexOf(root.scPhonoB))]
			onSelected: function(index) { root.scConfirmPhono("B", ids[index]) }
		},
		Text {
			visible: root.scIsPlayerBoard && !root.scOff("dsp-guards") && !root.scOff("phono-out")
			Layout.fillWidth: true
			leftPadding: 24; rightPadding: 24
			wrapMode: Text.WordWrap
			color: (root.scPhonoA !== "line" || root.scPhonoB !== "line") ? "#f0a030" : "#9a9a9a"
			font.pixelSize: 16
			text: "Connect RCA to mixer PHONO input with amplifier muted first; Safe Mode or stock firmware restores full 2 Vrms Line level!"
		},
"""
    + switch_entry("Fader Echo", "scUpfaderEcho", "upfaderEcho", '\t\t\tvisible: root.scHasMixer && !root.scHasStockTransitionTile && !root.scHasHardwareFaderFxButtons && !root.scOff("dsp-guards")\n')
    + switch_entry("Stems EQ Mode", "scStemsEqMode", "stemsEqMode", '\t\t\tvisible: root.scHasStemsEq && !root.scOff("stems-eq")\n') + """
		EntryBase.ListEntry {
			text: "Color FX Style"
			// Played by each channel's filter knob; shown only where the hook installed that (its ready marker).
			visible: root.scColorFxAvailable && !root.scOff("dsp-guards")
			readonly property var ids: ["off", "spiral", "pitch_echo", "slip_roll", "dub_echo", "space", "filter"]
			values: ["Off", "Spiral", "Pitch Echo", "Slip Roll", "Dub Echo", "Space", "Filter"]
			currentValue: values[Math.max(0, ids.indexOf(root.scPioneerFx))]
			onSelected: function(index) { root.scCall("pioneerFx=" + ids[index]) }
		},
		EntryBase.ListEntry {
			text: "Color FX Button"
			visible: root.scColorFxAvailable && root.scPioneerFx !== "off" && !root.scOff("dsp-guards")
			readonly property var ids: ["echo", "wash", "noise", "filter", "all"]
			values: ["Echo", "Wash", "Noise", "Filter", "All"]
			currentValue: values[Math.max(0, ids.indexOf(root.scColorFxSlot))]
			onSelected: function(index) { root.scCall("colorFxSlot=" + ids[index]) }
		},
		EntryBase.ListEntry {
			text: "PX Delay Time Mode"
			visible: root.scHasPxDelay && !root.scOff("dsp-guards")
			entryWidth: 232 // two long labels in every language ("Predeterminado (desactivado)"): the 136 px default made them run into each other
			values: ["Default (Off)", "Milliseconds (ms)"]
			currentValue: values[root.scFxTimeMode === "ms" ? 1 : 0]
			onSelected: function(index) { root.scCall("fxTimeMode=" + (index === 1 ? "ms" : "beats")) }
		},
		Text {
			visible: root.scHasPxDelay && !root.scOff("dsp-guards")
			Layout.fillWidth: true
			leftPadding: 24; rightPadding: 24
			wrapMode: Text.WordWrap
			color: "#9a9a9a"
			font.pixelSize: 16
			text: "Spiral / Pitch Echo / Dub Echo only; stock Beat FX stay in beats"
		},
		EntryBase.ListEntry {
			text: "PX Delay Time (ms)"
			visible: root.scHasPxDelay && root.scFxTimeMode === "ms" && !root.scOff("dsp-guards")
			readonly property var times: [10, 18, 33, 60, 110, 200, 364, 500, 663, 1207, 2197, 4000]
			values: times.map(n => String(n))
			currentValue: String(root.scFxTimeMs)
			onSelected: function(index) { root.scCall("fxTimeMs=" + times[index]) }
		},
		EntryBase.ListEntry {
			text: "FX Select Popup"
			visible: root.scFxSelectorAvailable && !root.scOff("dsp-guards")
			readonly property var ids: [0, 1500, 3000, 5000, 8000]
			values: ["Manual", "1.5 s", "3 s", "5 s", "8 s"]
			currentValue: values[Math.max(0, ids.indexOf(root.scFxSelectTimeoutMs))]
			onSelected: function(index) { root.scCall("fxSelectTimeoutMs=" + ids[index]) }
		},
		EntryBase.ListEntry {
			text: "FX Knob Sensitivity"
			visible: root.scFxSelectorAvailable && !root.scOff("dsp-guards")
			readonly property var ids: [6, 4, 3, 2, 1]
			values: ["Slowest", "Slow", "Normal", "Fast", "Fastest"]
			currentValue: values[Math.max(0, ids.indexOf(root.scFxKnobStep))]
			onSelected: function(index) { root.scCall("fxKnobStep=" + ids[index]) }
		},
""")

MIXSTREAM_FX_ALL = (
    "Echo", "Echo Out", "Swell Verb", "Delay", "Flanger", "Phaser", "Hold Echo",
    "Ping Pong", "Recycler", "Roll", "Stutter Out", "Riser", "Pitch Down",
    "Scale Down", "Reverb", "LFO Verb", "Reverb Drop", "Reverse Verb",
    "Reverb Rise", "Flanger (-)", "Flex Gate", "BeatBreak", "LFO Filter",
    "Backspin", "Brake", "Crush",
)

PAD_MODE_SLOT_IDS = (
    "Default", "CUES", "LOOPS", "AUTO", "ROLL", "SLICER", "FIXED", "SAMPLER", "STEMS", "BEAT_JUMP",
)

PAD_MODE_SLOT_LABELS = (
    "Default", "Hot Cue", "Saved Loop", "Auto Loop", "Roll", "Slicer", "Slicer Loop", "Sampler", "Stems", "Beat Jump",
)


def mixstream_fx_entries():
    defaults = ("Echo", "Flanger", "Delay", "Phaser")
    vals_js = json.dumps(list(MIXSTREAM_FX_ALL))
    out = []
    for i, label in enumerate(("FX Slot 1", "FX Slot 2", "FX Slot 3", "FX Slot 4")):
        out.append(f"""\t\t\tEntryBase.ListEntry {{
\t\t\t\tvisible: root.scIsMixstream
\t\t\t\ttext: "{label}"
\t\t\t\tvalues: {vals_js}
\t\t\t\tcurrentValue: (root.scMixstreamFx && root.scMixstreamFx[{i}]) || "{defaults[i]}"
\t\t\t\tonSelected: function(index) {{ root.scCall("mixstreamFx{i + 1}=" + encodeURIComponent(values[index])) }}
\t\t\t}},""")
    return "\n".join(out) + "\n"


def pad_mode_slot_entries():
    ids_js = json.dumps(list(PAD_MODE_SLOT_IDS))
    vals_js = json.dumps(list(PAD_MODE_SLOT_LABELS))
    out = []
    for i in range(4):
        out.append(f"""\t\t\tEntryBase.ListEntry {{
\t\t\t\ttext: "Pad Mode Button {i + 1}"
\t\t\t\treadonly property var ids: {ids_js}
\t\t\t\tvalues: {vals_js}
\t\t\t\tcurrentValue: values[Math.max(0, ids.indexOf((root.scPadModeSlots && root.scPadModeSlots[{i}]) || "Default"))]
\t\t\t\tonSelected: function(index) {{ root.scCall("padModeSlot{i + 1}=" + ids[index]) }}
\t\t\t}},""")
    return "\n".join(out) + "\n"


# Beat Jump Pad Bank: Mixstream's on-screen bank; on every other board Shift + LOOP's hardware pad mode. Off by default
# on every board; the row stays visible on every device model so a DJ can turn it on.
# One note line under it says what it does on each kind of board (the jump length is the deck's own Beat Jump size).
BEAT_JUMP_ENTRIES = (switch_entry("Beat Jump Pad Bank", "scBeatJumpPads", "beatJumpPads")
    + """
		@HEADLINE@ {
			visible: !root.scIsMixstream
			leftPadding: 24; rightPadding: 24
			wrapMode: Text.WordWrap
			Layout.preferredHeight: implicitHeight
			color: "#9a9a9a"
			text: "Shift + LOOP: Pad 1 jumps back, Pad 2 jumps forward"
		},
		@HEADLINE@ {
			visible: root.scIsMixstream
			leftPadding: 24; rightPadding: 24
			wrapMode: Text.WordWrap
			Layout.preferredHeight: implicitHeight
			color: "#9a9a9a"
			text: "On-screen pads: Jump −, Jump +, ½ and ×2"
		},
"""
    + switch_entry("Pitch Bend → Beat Jump", "scPitchBendBeatJump", "pitchBendBeatJump", "\t\t\tvisible: root.scIsMixstream\n")
    + """
			EntryBase.ListEntry {
				visible: root.scIsMixstream
				text: "Deck Bar Quick Action"
				readonly property var ids: ["slip", "beatjump", "off"]
				values: ["Slip", "Beat Jump ×1/2 ×2", "Off"]
				currentValue: values[Math.max(0, ids.indexOf(root.scDeckBarAction))]
				onSelected: function(index) { root.scCall("deckBarAction=" + ids[index]) }
			},
"""
    + mixstream_fx_entries()
    + switch_entry("Hide Roll Triplets (1/4T, 1/2T)", "scRollHideTriplets", "rollHideTriplets")
    + """
		@HEADLINE@ {
			leftPadding: 24; rightPadding: 24
			wrapMode: Text.WordWrap
			Layout.preferredHeight: implicitHeight
			color: "#9a9a9a"
			text: "Roll pads show straight 1/32 to 4 beats after restart"
		},
"""
    + pad_mode_slot_entries()
    + switch_entry("Swap Loop / Beat Jump", "scSwapLoopOrder", "swapLoopOrder", "\t\t\tvisible: root.scHasAutoLoopKnob\n"))

DRIVE_PROTECT_ENTRY = switch_entry("Drive Removal Protection", "scDriveProtect", "driveProtect", '\t\t\tvisible: !root.scOff("drive-protect")\n')

SAFETY_ENTRIES = """
		EntryBase.ListEntry {
			text: "Sync Guard Tolerance"
			readonly property var ids: [0, 10, 15, 20]
			values: ["Off", "10%", "15%", "20%"]
			currentValue: values[Math.max(0, ids.indexOf(root.scSyncGuardPct))]
			onSelected: function(index) { root.scCall("syncGuardPct=" + ids[index]) }
		},
"""

# What the switch adds to a track list (the SortRole.qml patch); BPM and Key show in stock already.
DUAL_COLUMN_ENTRY = switch_entry("Dual-Column Browser", "scDualColumn", "browserDualColumn") + """
		@HEADLINE@ {
			leftPadding: 24; rightPadding: 24
			wrapMode: Text.WordWrap
			Layout.preferredHeight: implicitHeight
			color: "#9a9a9a"
			text: "Track lists show Genre for every sort, or Year, Date Added or Comment when sorted by it"
		},
"""

TRACKLIST_WAVEFORM_ENTRY = switch_entry("Tracklist Waveform", "scTracklistWaveform", "tracklistWaveform")

RB_LIBRARY_VIEW_ENTRY = """
			EntryBase.ListEntry {
				id: scRbLibraryViewEntry
				readonly property var ids: ["folders", "merged", "device", "onelibrary"]
				readonly property int at: Math.max(0, ids.indexOf(root.scRbLibraryView))
				text: "rekordbox Library View"
				entryWidth: 176
				values: ["Three Folders", "Merged", "Device Library", "OneLibrary"]
				currentValue: values[at]
				onSelected: function(index) { if (index !== at) root.scCall("rbLibraryView=" + ids[index]) }
			},
			Text {
				Layout.fillWidth: true
				Layout.preferredHeight: implicitHeight
				leftPadding: 24; rightPadding: 24
				wrapMode: Text.WordWrap
				color: "#9a9a9a"
				font.pixelSize: 16
				text: "Applies at next insert"
			},
"""

LIBRARY_ENTRIES = switch_entry("OmniSource (Drives in Streaming)", "scOmniSource", "omniSource") + TRACKLIST_WAVEFORM_ENTRY + RB_LIBRARY_VIEW_ENTRY

CUE_COUNTDOWN_ENTRY = switch_entry("Cue Countdown", "scCueCountdown", "cueCountdown")

UI_SCALE_ENTRY = """
		EntryBase.ListEntry {
			text: "UI Scale"
			entryWidth: narrow ? 104 : 88
			readonly property var ids: ["110", "105", "100", "95", "90", "85", "80", "75"]
			values: ["110%", "105%", "100%", "95%", "90%", "85%", "80%", "75%"]
			currentValue: values[Math.max(0, ids.indexOf(String(root.scUIScale)))]
			onSelected: function(index) { if (ids[index] !== String(root.scUIScale)) root.scCall("uiScale=" + ids[index]) }
		},
"""

SD_HIGH_SPEED_ENTRIES = switch_entry(
    "High-speed SD card",
    "scSdHighSpeed",
    "sdHighSpeed",
    '\t\t\tobjectName: "EngineX_SdHighSpeed"\n\t\t\tvisible: !root.scIsAZ04\n',
) + """\t\tText {
\t\t\tobjectName: "EngineX_SdHighSpeedHint"
\t\t\tvisible: !root.scIsAZ04
\t\t\tLayout.fillWidth: true
\t\t\tLayout.preferredHeight: implicitHeight
\t\t\tleftPadding: 24; rightPadding: 24
\t\t\twrapMode: Text.WordWrap
\t\t\tcolor: "#9a9a9a"
\t\t\tfont.pixelSize: 16
\t\t\ttext: "Experimental: faster SD card reading (about 2x). Turn off if the SD card is not recognised."
\t\t},
\t\tText {
\t\t\tobjectName: "EngineX_SdHighSpeedPending"
\t\t\tvisible: !root.scIsAZ04 && root.scSdHighSpeedPending
\t\t\tLayout.fillWidth: true
\t\t\tLayout.preferredHeight: implicitHeight
\t\t\tleftPadding: 24; rightPadding: 24
\t\t\twrapMode: Text.WordWrap
\t\t\tcolor: "#ffb74d"
\t\t\tfont.pixelSize: 16
\t\t\ttext: "Applies at next start or SD insert"
\t\t},
"""

DEVICE_REMOTE_ACCESS_ENTRIES = """
\t\tEntryBase.SwitchEntry {
\t\t\tid: scRemoteAccessRow
\t\t\tobjectName: "EngineX_RemoteAccess"
\t\t\ttext: "Remote access"
\t\t\tcheckedExternally: !!root.scRemoteAccess
\t\t\tonClicked: root.scTunnelToggle(!root.scRemoteAccess)
\t\t},
\t\tText {
\t\t\tobjectName: "EngineX_RemoteAccessStatus"
\t\t\tLayout.fillWidth: true
\t\t\tLayout.preferredHeight: implicitHeight
\t\t\tleftPadding: 24; rightPadding: 24
\t\t\twrapMode: Text.WordWrap
\t\t\tcolor: root.scRemoteAccessStatus === "error" ? "#ff6b6b" : "#9a9a9a"
\t\t\tfont.pixelSize: 16
\t\t\ttext: root.scRemoteAccessLine()
\t\t\ttextFormat: Text.PlainText
\t\t},
\t\tText {
\t\t\tobjectName: "EngineX_RemoteAccessHint"
\t\t\tLayout.fillWidth: true
\t\t\tLayout.preferredHeight: implicitHeight
\t\t\tleftPadding: 24; rightPadding: 24
\t\t\twrapMode: Text.WordWrap
\t\t\tcolor: "#9a9a9a"
\t\t\tfont.pixelSize: 16
\t\t\ttext: "Scan the QR code at the bottom of About / Update to open the console"
\t\t},
"""

ABOUT_CONSOLE_QR = """
\t\tColumnLayout {
\t\t\tid: scAboutConsoleQr
\t\t\tobjectName: "EngineX_AboutConsoleQR"
\t\t\tLayout.fillWidth: true
\t\t\tLayout.topMargin: 8
\t\t\tLayout.bottomMargin: 8
\t\t\tspacing: 8
\t\t\tvisible: !!root.scConsoleUrl
\t\t\tText {
\t\t\t\tLayout.alignment: Qt.AlignHCenter
\t\t\t\tcolor: "#ffffff"
\t\t\t\tfont.pixelSize: 18
\t\t\t\tfont.bold: true
\t\t\t\ttext: "Scan to open the console"
\t\t\t}
\t\t\tRectangle {
\t\t\t\tLayout.alignment: Qt.AlignHCenter
\t\t\t\twidth: 196
\t\t\t\theight: 196
\t\t\t\tradius: 10
\t\t\t\tcolor: "#ffffff"
\t\t\t\tImage {
\t\t\t\t\tid: scAboutQrImage
\t\t\t\t\tobjectName: "EngineX_AboutConsoleQRImage"
\t\t\t\t\tanchors.centerIn: parent
\t\t\t\t\twidth: 180
\t\t\t\t\theight: 180
\t\t\t\t\tsmooth: false
\t\t\t\t\tcache: false
\t\t\t\t\tfillMode: Image.PreserveAspectFit
\t\t\t\t\tsource: scAboutConsoleQr.visible ? ("http://127.0.0.1:8080/v1/enginex/console-qr?url=" + encodeURIComponent(root.scConsoleUrl)) : ""
\t\t\t\t}
\t\t\t}
\t\t\tText {
\t\t\t\tobjectName: "EngineX_AboutConsoleQRUrl"
\t\t\t\tLayout.alignment: Qt.AlignHCenter
\t\t\t\tLayout.fillWidth: true
\t\t\t\tleftPadding: 24; rightPadding: 24
\t\t\t\thorizontalAlignment: Text.AlignHCenter
\t\t\t\twrapMode: Text.WrapAnywhere
\t\t\t\tcolor: "#9a9a9a"
\t\t\t\tfont.pixelSize: 15
\t\t\t\ttext: root.scConsoleUrl
\t\t\t\ttextFormat: Text.PlainText
\t\t\t}
\t\t},
"""

SETTINGS_COPY_ENTRIES = """
        EntryBase.ListEntry {
            text: "Copy settings from another deck"
            objectName: "EngineX_CopySettings"
            values: ["Select a deck"].concat(root.scCopyState.peers || [])
            currentValue: values[0]
            onSelected: function(index) { if (index > 0) root.scCopyBegin(values[index]) }
        },
        EntryBase.PrefsButtonEntry {
            text: "Undo last copy"
            objectName: "EngineX_UndoSettings"
            buttonText: "Undo"
            enabled: !!root.scCopyState.undo || !!root.scCopyState.rollback
            onClicked: root.scCopyUndo()
        },
        EntryBase.ListEntry {
            text: "Copy logins from another deck"
            objectName: "EngineX_DeckShare"
            values: ["Select a deck"].concat(root.scShareState.peers || [])
            currentValue: values[0]
            onSelected: function(index) { if (index > 0) root.scShareBegin(values[index]) }
        },
        EntryBase.PrefsButtonEntry {
            text: "Undo copied logins"
            objectName: "EngineX_UndoDeckShare"
            buttonText: "Undo"
            enabled: !!root.scShareState.undo
            onClicked: root.scShareUndo()
        },
"""

LED_ENTRY = """
		EntryBase.ListEntry {
			text: "Pad LED Brightness"
			readonly property var ids: [100, 80, 60, 40, 20]
			values: ["100%", "80%", "60%", "40%", "20%"]
			currentValue: values[Math.max(0, ids.indexOf(root.scLedBrightness))]
			onSelected: function(index) { root.scCall("ledBrightness=" + ids[index]) }
		},
"""

FOUR_DECK_ENTRIES = """
		EntryBase.SwitchEntry { // #201 Show Linked Player: Off = stock player layouts (restart), On = linked 4-deck layout (Waveforms switches Paired <-> 4 Decks live)
			id: scLinkedViewEntry
			objectName: "EngineX_ShowLinkedPlayer"
			text: "Show Linked Player"
			visible: root.scIsPlayerBoard
			checkedExternally: !!root.scFourDeckOn
			onClicked: root.scRestartCall("fourDeckWaveform=" + (root.scFourDeckOn ? 0 : 1))
		},
		@HEADLINE@ { // Stock on a player: its single / dual layer views are stock's own switches
			visible: root.scIsPlayerBoard && !root.scFourDeckOn
			leftPadding: 24; rightPadding: 24
			wrapMode: Text.WordWrap
			Layout.preferredHeight: implicitHeight
			color: "#9a9a9a"
			text: "Single / Dual layer: Shift + Layer, or Layout > PERFORMANCE LAYOUT > Deck Layout"
		},
		@HEADLINE@ { // #201: one short line on the active layout + this player's deck(s), plus Deck Role note when a role cannot pair
			id: scLinkedViewNote
			objectName: "EngineX_ShowLinkedPlayerNote"
			visible: root.scIsPlayerBoard && root.scFourDeckOn
			leftPadding: 24; rightPadding: 24
			wrapMode: Text.WordWrap
			Layout.preferredHeight: implicitHeight
			color: "#9a9a9a"
			// translate() leaves lines with comparisons alone: pick by index.
			text: ["4 waveforms: all four decks", "2 decks: your deck and the other player's deck", "4 decks, 2 waveforms", "2 decks: needs Deck Role Auto, 1 or 2"][root.scLinkedViewNoteIndex] + (root.scOwnDeckLabel ? " · " + "This player: Deck %1".arg(root.scOwnDeckLabel) : "")
		},
		EntryBase.ListEntry {
			id: scFourDeckRoleEntry
			objectName: "EngineX_FourDeckRole"
			text: "Deck Role"
			entryWidth: 104
			visible: root.scIsPlayerBoard && root.scFourDeckOn
			readonly property var ids: root.scDecksTwo ? ["auto", "1", "2"] : ["auto", "13", "24", "12", "34", "1", "2"]
			readonly property string roleChoice: root.scDecksTwo ? (root.scFourDeckRoleSetting === "13" ? "1" : root.scFourDeckRoleSetting === "24" ? "2" : root.scFourDeckRoleSetting) : root.scFourDeckRoleSetting
			readonly property int roleIdx: ids.indexOf(roleChoice)
			values: root.scDecksTwo ? ["Auto", "1", "2"] : ["Auto", "1+3", "2+4", "1+2", "3+4", "1", "2"]
			currentValue: roleIdx >= 0 ? values[roleIdx] : ""
			onSelected: function(index) { if (ids[index] !== roleChoice) root.scRestartCall("fourDeckRole=" + ids[index]) }
		},
		@HEADLINE@ { // #201: warn plainly on both units when two linked players control the same deck
			id: scFourDeckRoleNote
			objectName: "EngineX_FourDeckRoleConflictNote"
			visible: root.scIsPlayerBoard && root.scFourDeckOn && root.scRoleConflict !== 0
			leftPadding: 24; rightPadding: 24
			wrapMode: Text.WordWrap
			Layout.preferredHeight: implicitHeight
			color: "#ffb74d"
			text: "Both players are on Deck %1 — change Deck Role on one player".arg(root.scRoleConflictLabel)
		},
		EntryBase.ListEntry {
			id: scShadowModeEntry
			readonly property var ids: ["auto", "engine", "cdj"]
			readonly property int at: Math.max(0, ids.indexOf(root.scShadowMode))
			text: "Shadow Deck Mode"
			visible: root.scIsPlayerBoard && root.scFourDeckOn
			entryWidth: 176 // "All Engine Mode" does not fit the stock 136
			values: ["Auto", "All Engine Mode", "All CDJ Mode"]
			currentValue: values[at]
			// Live (#201): stream-sync reads the mode per request and the QML follows each slot's path.
			onSelected: function(index) { if (index !== at) root.scCall("shadowMode=" + ids[index]) }
		},
		@HEADLINE@ { // one sentence on the selected mode; too long for the row itself
			visible: root.scIsPlayerBoard && root.scFourDeckOn
			leftPadding: 24; rightPadding: 24
			wrapMode: Text.WordWrap
			Layout.preferredHeight: implicitHeight
			color: "#9a9a9a"
			text: ["Auto: copyable tracks load locally like a local deck; uncopyable CDJ tracks show CDJ waveforms", "All Engine Mode: Engine loads every source and shows it exactly like a local deck", "All CDJ Mode: no track is loaded for any source (CDJ / Pro DJ Link view)"][scShadowModeEntry.at]
		},
"""

# #99 Layout Manager: what a View 1..5 keeps besides the stock layout (scViewSnapshot).
# Console linking, stage 1: on the four consoles one row, Stock / Line In, live (no Engine restart: the QML
# follows the setting at once). The 4-deck rows above stay player-only, so this row is placed after them.
CONSOLE_LINE_ENTRIES = """
		EntryBase.ListEntry { // a linked player on a channel while its input is Line / AUX (console_line_view)
			id: scConsoleLineEntry
			text: "Linked View"
			entryWidth: 176
			visible: root.scConsoleLineBoard
			readonly property int at: root.scConsoleLine ? 1 : 0
			values: ["Stock", "Line In"]
			currentValue: values[at]
			onSelected: function(index) { if (index !== at) root.scCall("consoleLineView=" + index) }
		},
		@HEADLINE@ {
			visible: root.scConsoleLineBoard
			leftPadding: 24; rightPadding: 24
			wrapMode: Text.WordWrap
			Layout.preferredHeight: implicitHeight
			color: "#9a9a9a"
			text: "Line In: a linked player is shown on a channel while its input is Line or AUX; nothing is loaded and no deck is taken"
		},
"""

# Console linking, stage 2: on a standalone player in the 4-deck layout, the decks of a linked console appear in
# the lanes this player has free (console_decks). Off by default; the console sends only to a player that asks.
CONSOLE_DECKS_ENTRIES = switch_entry("Show Console", "scShowConsole", "consoleDecks", '\t\t\tvisible: root.scIsPlayerBoard && root.scFourDeckOn\n') + """
		@HEADLINE@ {
			visible: root.scIsPlayerBoard && root.scFourDeckOn
			leftPadding: 24; rightPadding: 24
			wrapMode: Text.WordWrap
			Layout.preferredHeight: implicitHeight
			color: "#9a9a9a"
			text: "Show Console: the loaded decks of a linked console appear in this player's free lanes; display only"
		},
"""

# Share Decks (#329): on a standalone player in the Stock layout, a linked console with Line In shows this player's
# deck on a Line / AUX channel, as it shows a player in the 4-deck layout (share_decks). Off by default; the player
# samples and sends only while such a console asks; its screen, layout and controls stay stock.
SHARE_DECKS_ENTRIES = switch_entry("Share Decks", "scShareDecks", "shareDecks", '\t\t\tvisible: root.scIsPlayerBoard && !root.scFourDeckOn\n') + """
		@HEADLINE@ {
			visible: root.scIsPlayerBoard && !root.scFourDeckOn
			leftPadding: 24; rightPadding: 24
			wrapMode: Text.WordWrap
			Layout.preferredHeight: implicitHeight
			color: "#9a9a9a"
			text: "Share Decks: a linked console set to Line In shows this player's deck on a channel whose input is Line or AUX; display only, sent only while it asks"
		},
"""

VIEW_ENTRIES = """
		@HEADLINE@ {
			text: "ENGINEX VIEW PRESET"
		},
""" + CUE_COUNTDOWN_ENTRY + UI_SCALE_ENTRY + DUAL_COLUMN_ENTRY + BEAT_JUMP_ENTRIES + FOUR_DECK_ENTRIES + CONSOLE_LINE_ENTRIES + CONSOLE_DECKS_ENTRIES + SHARE_DECKS_ENTRIES

# #78: a deck in a booth can be switched off without reaching for the recessed rear
# button. Engine's own quit path: the "Turn Off" confirmation, recording and library
# migration guards, then the power-off.
POWER_ENTRY = """
		EntryBase.PrefsButtonEntry {
			text: "Power"
			buttonText: "Turn Off"
			onClicked: Planck.quit(QuitReasons.Poweroff, false)
		},
"""

LANGUAGE_ENTRY = """
		EntryBase.ListEntry {
			text: "Language"
			readonly property var ids: ["en", "zh-Hans", "zh-Hant", "es"]
			values: ["English", "简体中文", "繁體中文", "Español"]
			currentValue: values[Math.max(0, ids.indexOf(root.scLang))]
			onSelected: function(index) {
				if (ids[index] !== root.scLang) root.scCall("lang=" + ids[index])
			}
		},
"""

# #213: per-deck jog wheel direction inversion using stock HighSpeedJogWheelAssignment.invert.
# Players (1 jog wheel) show one toggle mapped to jogInvertLeft; non-motorized consoles show
# separate Left and Right toggles; motorized platter units (SC5000M/SC6000M/SYSTEM ONE) hide both.
JOG_INVERT_ENTRIES = """
		EntryBase.ListEntry {
			objectName: "EngineX_JogInvertLeft"
			text: root.scIsPlayerBoard ? "Reverse Jog Wheel" : "Reverse Left Jog Wheel"
			visible: root.scHasJogWheel
			values: ["Off", "On"]
			currentValue: values[root.scReverseJogLeft ? 1 : 0]
			onSelected: function(index) { root.scCall("jogInvertLeft=" + index) }
		},
		EntryBase.ListEntry {
			objectName: "EngineX_JogInvertRight"
			text: "Reverse Right Jog Wheel"
			visible: root.scHasJogWheel && !root.scIsPlayerBoard
			values: ["Off", "On"]
			currentValue: values[root.scReverseJogRight ? 1 : 0]
			onSelected: function(index) { root.scCall("jogInvertRight=" + index) }
		},
"""

# Control Center: the CDJ-3000 "WAVEFORM COLOR" control, in a stock-size tile
# (#45): a title over three joined segments, each with a colour swatch and a
# name; the selected one is filled cyan. A tap switches at once, no RGB prompt.
WAVE_TILE = """
		Rectangle {
			id: scWaveTile
			objectName: "ControlCenter_WaveformStyle"
			readonly property var ids: ["denon", "rgb", "3band"]
			readonly property string current: ids.indexOf(root.scWave) >= 0 ? root.scWave : "denon"
			width: 256
			height: 104
			radius: 16
			color: Style.surface03Color
			Text {
				x: 14
				y: 8
				text: "Waveform Style"
				font: Style.fontH4
				color: Style.font01Color
			}
			Row {
				x: 12
				y: 36
				Repeater {
					model: ["DENON", "RGB", "3BAND"]
					Rectangle {
						id: seg
						readonly property string waveId: scWaveTile.ids[index]
						readonly property bool selected: scWaveTile.current === waveId
						objectName: "ControlCenter_WaveformStyle_" + waveId
						width: (scWaveTile.width - 24) / 3
						height: 56
						color: selected ? "#00c3e3" : segTap.pressed ? "#6a6a6a" : "#4a4a4a"
						border {
							width: 1
							color: "#a8a8a8"
						}
						Rectangle {
							id: swatch
							anchors.horizontalCenter: parent.horizontalCenter
							y: 10
							width: 50
							height: 12
							color: "#00c853"
							border {
								width: 1
								color: "#202020"
							}
							gradient: seg.waveId === "rgb" ? rainbow : null
							Gradient {
								id: rainbow
								orientation: Gradient.Horizontal
								GradientStop { position: 0.0; color: "#ff2020" }
								GradientStop { position: 0.2; color: "#ffd000" }
								GradientStop { position: 0.4; color: "#20e040" }
								GradientStop { position: 0.6; color: "#00d8ff" }
								GradientStop { position: 0.8; color: "#3050ff" }
								GradientStop { position: 1.0; color: "#e040ff" }
							}
							Row {
								visible: seg.waveId === "3band"
								x: 1
								y: 1
								Rectangle { width: 14; height: 10; color: "@HIGH@" }
								Rectangle { width: 14; height: 10; color: "@MID@" }
								Rectangle { width: 20; height: 10; color: "@LOW@" }
							}
						}
						Text {
							anchors.horizontalCenter: parent.horizontalCenter
							y: 28
							text: modelData
							font: Style.fontH5
							color: "#ffffff"
						}
						MouseArea {
							id: segTap
							anchors.fill: parent
							onClicked: if (!seg.selected) { root.scWave = seg.waveId; root.scCall("waveform=" + seg.waveId) }
						}
					}
				}
			}
		}
"""

UPFADER_ECHO_TILE = """
			Rectangle {
				id: scUpfaderEchoTile
				objectName: "ControlCenter_UpfaderEcho"
				visible: root.scHasMixer && !root.scHasStockTransitionTile && !root.scHasHardwareFaderFxButtons
				width: 256
				height: 104
				radius: 16
				color: Style.surface03Color
				Text {
					x: 14
					y: 8
					text: "Fader Echo"
					font: Style.fontH4
					color: Style.font01Color
				}
				Row {
					x: 12
					y: 36
					Repeater {
						model: ["Off", "All", "Upfader"]
						Rectangle {
							readonly property var vfx: PlanckGUI.views.transitionFx
							readonly property bool selected: vfx ? (index === 0 ? !vfx.enabled : (vfx.enabled && (index === 2 ? vfx.triggerSource === 1 : vfx.triggerSource !== 1))) : (index === 0 ? !root.scUpfaderEcho : (index === 2 && root.scUpfaderEcho))
							width: (scUpfaderEchoTile.width - 24) / 3
							height: 56
							color: selected ? "#00c3e3" : upfaderEchoTap.pressed ? "#6a6a6a" : "#4a4a4a"
							border {
								width: 1
								color: "#a8a8a8"
							}
							Text {
								anchors.centerIn: parent
								text: root.scT(modelData).toUpperCase()
								font: Style.fontH5
								color: "#ffffff"
							}
							MouseArea {
								id: upfaderEchoTap
								anchors.fill: parent
								onClicked: {
									const vfx = PlanckGUI.views.transitionFx
									const on = index !== 0
									root.scUpfaderEcho = on
									root.scSetTransitionFx(vfx, on, index === 2)
									root.scCall("upfaderEcho=" + (on ? "1" : "0"))
								}
							}
						}
					}
				}
			}
"""

# Smart Sync: half/double-time (0.5x, 2x, 0.25x, 4x) harmonic tempo matching.
# Automatically widens Pitch Range to the smallest step needed for the best harmonic match.
# When Sync is turned off the deck goes back to the range the DJ set by hand while Sync was on
# (#316 BH-GF4-12); only when the DJ did not touch it, to the range it had before Smart Sync widened it.
SMART_SYNC_MAIN = """
	function scHarmonicSyncNeed(masterBpm, origBpm) {
		if (origBpm <= 0 || masterBpm <= 0) return 0
		const multiples = [1.0, 0.5, 2.0, 0.25, 4.0]
		let minNeed = 1e9
		for (let i = 0; i < multiples.length; i++) {
			const harmonic = origBpm * multiples[i]
			const need = Math.abs(masterBpm - harmonic) / harmonic * 100
			if (need < minNeed) minNeed = need
		}
		return minNeed
	}
	// #289 (opt-in, default off): Sync turned off while the tempo fader is still at
	// 0 % returns the deck to the track's original BPM; stock keeps the synced rate
	// after UnSync until the fader moves. Engine rewrites the effective Speed when Sync
	// engages, so the physical fader is the Speed translator's softValue (what the
	// control surface reports, stock ValueOutput's soft-takeover path). Only the centre
	// codes count. Not for the MASTER deck (decks synced to it would follow
	// the change), not for a slot this unit does not own (four-deck player mode), not
	// with no track loaded. One write, nothing delayed.
	// Runs in the GUI engine from the SyncMode change: no controller latch.
	// The fader counts as centred within 1 % of half its travel (about 82 of 16384 codes): the exact
	// centre codes alone rarely matched a real fader (#289, real decks). The controller's centre LED
	// (SpeedSlider.qml, scBpmRestoreZone there) uses the same zone.
	readonly property real scBpmRestoreZone: 0.005
	function scUnsyncRestoreBpm(d) {
		if (!scRestoreBpmOnUnsync || (scFourDeckRole !== "" && scFourDeckRole.indexOf(String(d)) < 0)) return
		const pLoaded = root.scTr("/Engine/Deck" + d + "/Track/SongLoaded"), pSync = root.scTr("/Engine/Deck" + d + "/SyncMode")
		const pMaster = root.scTr("/Engine/Deck" + d + "/DeckIsMaster"), pSpeed = root.scTr("/Engine/Deck" + d + "/Speed")
		if (!pLoaded || !pSync || !pMaster || !pSpeed || !pLoaded.state || pSync.string !== "Off" || pMaster.state) return
		// Speed is the effective rate, so at exactly 0.5 the deck already plays its own BPM.
		if (Math.abs(pSpeed.softValue - 0.5) <= scBpmRestoreZone && pSpeed.value !== 0.5) pSpeed.value = 0.5
	}
	Instantiator {
		model: root.scDeckList()
		delegate: QtObject {
			readonly property int deckIdx: parseInt(modelData)
			readonly property QObjProperty pSync: Planck.getProperty("/Engine/Deck%1/SyncMode".arg(deckIdx))
			readonly property QObjProperty pLoaded: Planck.getProperty("/Engine/Deck%1/Track/SongLoaded".arg(deckIdx))
			readonly property QObjProperty pOrigBpm: Planck.getProperty("/Engine/Deck%1/OriginalBPM".arg(deckIdx))
			readonly property QObjProperty pMasterBpm: Planck.getProperty("/Engine/Master/MasterTempo")
			readonly property QObjProperty pRange: Planck.getProperty("/Engine/Deck%1/SpeedRange".arg(deckIdx))
			property int savedRangeIndex: -1 // the range when Sync engaged
			property int handRangeIndex: -1 // the range the DJ set by hand while Sync was on; -1 = not touched
			readonly property int rangeIndex: {
				const r = pRange && pRange.translator
				return r ? r.index : -1
			}
			readonly property bool syncActive: {
				const s = pSync && pSync.translator, l = pLoaded && pLoaded.translator
				return !!(s && l && s.string !== "Off" && l.state)
			}
			readonly property real syncNeed: {
				const s = pSync && pSync.translator, l = pLoaded && pLoaded.translator, o = pOrigBpm && pOrigBpm.translator, m = pMasterBpm && pMasterBpm.translator
				if (!s || !l || !o || !m || s.string === "Off" || !l.state || !(o.unnormalized > 0) || !(m.unnormalized > 0)) return 0
				return root.scHarmonicSyncNeed(m.unnormalized, o.unnormalized)
			}
			// Smart Sync names the index it is about to write (scSmartExpect) and its own change is the one that arrives with that value;
			// any other change while Sync is on is the DJ's. Event only: nothing runs per frame.
			onRangeIndexChanged: {
				if (root.scSmartExpect[deckIdx] === rangeIndex) {
					delete root.scSmartExpect[deckIdx]
					return
				}
				if (syncActive && savedRangeIndex >= 0) handRangeIndex = rangeIndex
			}
			onSyncActiveChanged: {
				const r = pRange && pRange.translator
				delete root.scSmartExpect[deckIdx]
				if (syncActive) {
					handRangeIndex = -1
					if (savedRangeIndex < 0 && r) savedRangeIndex = r.index
					if (syncNeed > 0) root.scWidenRange(deckIdx, syncNeed)
				} else {
					if (savedRangeIndex >= 0 && r) {
						const back = handRangeIndex >= 0 ? handRangeIndex : savedRangeIndex
						if (r.index !== back) r.index = back
						savedRangeIndex = -1
						handRangeIndex = -1
					}
					root.scUnsyncRestoreBpm(deckIdx)
				}
			}
			onSyncNeedChanged: {
				if (syncActive) {
					const r = pRange && pRange.translator
					if (savedRangeIndex < 0 && r) savedRangeIndex = r.index
					if (syncNeed > 0) root.scWidenRange(deckIdx, syncNeed)
				}
			}
		}
	}
	property var scSmartExpect: ({}) // deck -> the range index Smart Sync is writing, until its own change arrives (not the DJ's)
	function scWidenRange(deck, need) {
		const t = Planck.getProperty("/Engine/Deck%1/SpeedRange".arg(deck)).translator
		if (!t || need <= parseFloat(t.string)) return
		const i = t.entries.findIndex(e => parseFloat(e) >= need)
		const target = i < 0 ? t.entries.length - 1 : i
		scSmartExpect[deck] = target
		t.index = target
	}
	// The Smart Sync tile calls this so a tap takes effect without waiting for a tempo change.
	function scWidenAll() {
		const m = Planck.getProperty("/Engine/Master/MasterTempo").translator
		for (const d of root.scDeckList()) {
			const o = Planck.getProperty("/Engine/Deck%1/OriginalBPM".arg(d)).translator
			const s = Planck.getProperty("/Engine/Deck%1/SyncMode".arg(d)).translator
			const l = Planck.getProperty("/Engine/Deck%1/Track/SongLoaded".arg(d)).translator
			if (m && o && s && l && l.state && s.string !== "Off" && o.unnormalized > 0 && m.unnormalized > 0) scWidenRange(d, scHarmonicSyncNeed(m.unnormalized, o.unnormalized))
		}
	}
"""

# Control Center: Engine's own Sync Mode preference (Bar / Beat /
# Tempo) as a Control Center tile, next to SMART_SYNC_MAIN.
SYNC_TILE = """
		Rectangle {
			id: scSyncTile
			objectName: "ControlCenter_SmartSync"
			readonly property var translator: Planck.getProperty("/Client/Preferences/Profile/Application/SyncMode").translator
			width: 256
			height: 104
			radius: 16
			color: Style.surface03Color
			Text {
				x: 14
				y: 8
				text: root.scT("Smart Sync")
				font: Style.fontH4
				color: Style.font01Color
			}
			Row {
				x: 12
				y: 36
				Repeater {
					model: scSyncTile.translator.entries
					Rectangle {
						objectName: "ControlCenter_SmartSync_" + modelData
						width: (scSyncTile.width - 24) / 3
						height: 56
						color: scSyncTile.translator.index === index ? "#00c3e3" : syncTap.pressed ? "#6a6a6a" : "#4a4a4a"
						border {
							width: 1
							color: "#a8a8a8"
						}
						Text {
							anchors.centerIn: parent
							text: modelData.toUpperCase()
							font: Style.fontH5
							color: "#ffffff"
						}
						MouseArea {
							id: syncTap
							anchors.fill: parent
							onClicked: {
								scSyncTile.translator.index = index
								root.scWidenAll() // show the effect at once
							}
						}
					}
				}
			}
		}
"""

# Settings -> Playback (Mixstream Pro / Pro+ / Pro Go): the channel strip's EQ / Stems switch (#286; it was the
# "EQ / STEMS" button on each deck's Pad bar, then a Control Center tile and strip, which the tab has no room for). One stock
# ListEntry row: each DECK segment is lit while that channel's EQ knobs control the Stems, and a tap flips only that channel.
# The mode is Engine's own live property, like the buttons it replaces: nothing is stored, so the web console has no row.
STEMS_EQ_DECKS_ENTRY = """
		EntryBase.PrefsConditionalEntry {
			active: root.scIsMixstream && root.scHasStemsEq
			sourceComponent: EntryBase.ListEntry {
				objectName: "EngineX_StemsEqDecks"
				text: "Stems EQ"
				values: ["Deck 1", "Deck 2"]
				readonly property var modes: [1, 2].map(ch => Planck.getProperty("/Engine/Mixer/Channel" + ch + "/ChannelStrip/Mode").translator)
				currentValue: values.filter((name, i) => modes[i].index === 1)
				onSelected: function(index) { modes[index].index = modes[index].index === 1 ? 0 : 1 }
			}
		},
"""

# Control Center: the tab does not scroll, and the Source / Wi-Fi / Bluetooth row is anchored at its bottom. The grid is
# 256 x 104 px tiles from y = 64 down, so a model that shows more than three rows of tiles (stock's own plus ours) ran under that
# row and its last tiles could not be reached. When the grid would reach the row, shrink it, tiles and spacing together (the
# Flow's scale, so touch follows), by the least that makes it end one gap above the row; more columns fit as it shrinks.
# Where the grid already ends above the row the first step (1.0) wins and nothing differs from stock.
CC_FIT_EDITS = [
    ("\tUberEntries {\n", "\tUberEntries {\n\t\tid: scUber\n"),
    ("        readonly property int numColumns: parent.width / (tileWidth + spacing)\n", """        readonly property real scFit: {
            const room = scUber.y - y - spacing
            for (let f = 1; f > 0.5; f -= 0.01) {
                const rows = Math.ceil(visibleChildren.length / Math.floor(parent.width / f / (tileWidth + spacing)))
                if ((rows * 104 + (rows - 1) * spacing) * f <= room) return f
            }
            return 0.5
        }
        readonly property int numColumns: parent.width / scFit / (tileWidth + spacing)
        scale: scFit
        transformOrigin: Item.Top
"""),
]

# rekordbox / CDJ-3000 3-Band palette, taken from a rekordbox 6 screenshot: blue
# lows, orange mids, white highs, and brown mids where the lows cover them. Engine
# fades each band from its main colour to its fade colour as that band gets quieter,
# so a brown mid fade draws the same picture. Past: the played part of the overview.
BAND_COLORS = {"Low": "#0055e2", "Mid": "#ffa500", "High": "#ffffff"}
BAND_FADE = {"Low": "#0055e2", "Mid": "#b46a06", "High": "#f0f4ff"}
BAND_PAST = {"Low": "#00307f", "Mid": "#996300", "High": "#999999"}
# rekordbox's saturated RGB primaries, in place of Engine's muted ones.
RGB_COLORS = {"Low": "#ff1428", "Mid": "#00e632", "High": "#0078ff"}
RGB_PAST = {"Low": "#7f0a14", "Mid": "#007319", "High": "#003c80"}


# Vertical stretch of the Half overview strip a shadow deck draws from stream-sync's
# tile. RGB draws each column at full amplitude; Denon and 3-Band stack the bands as
# separate, lower layers and need more.
OVERVIEW_Y_SCALE_RGB = 1.3
OVERVIEW_Y_SCALE_BANDS = 2.2


def three_band(style_name, band, colors=BAND_COLORS):
    return f'(root.scWave === "3band" ? "{colors[band]}" : Style.{style_name})'


# Read by the display-only shadow lane; the Browse encoder zooms the stock way.
ZOOM_PROP = """
	readonly property QObjProperty scZoomProp: Planck.getProperty("/Engine/Master/WaveformZoom")
"""


GUARD = '(typeof root !== "undefined" && root && root.scDeckArtUrl)'

# Keep the stock stacking context: native modal views must cover every shadow item.
# Full-track textures and marker delegates are static; a single content x offset moves.
SHADOW_LAYER = r"""
    Rectangle {
        id: scDisplay
        objectName: "EngineX_Shadow_@KIND@"
        readonly property Item owner: @OWNER@
        parent: layoutParent()
        function layoutParent() {
            let p = owner.parent
            while (p && (p instanceof RowLayout || p instanceof ColumnLayout || p instanceof GridLayout || p instanceof StackLayout || p instanceof Row || p instanceof Column || p instanceof Grid || p instanceof Flow)) p = p.parent
            return p
        }
        property bool scReady: false
        readonly property int deck: scReady && typeof root !== "undefined" && root && root.scShadowDeckFor ? root.scShadowDeckFor(owner) : 0
        readonly property bool active: typeof root !== "undefined" && root && root.scShadowVisible && root.scShadowVisible(deck)
        readonly property bool wave: "@KIND@" === "waveform"
        readonly property bool overview: "@KIND@" === "overview"
        readonly property bool performance: "@KIND@" === "performance"
        readonly property bool graphical: wave || overview
        // Only a displayed layer follows the shadow state. Stock views keep hidden
        // instances of every lane (16-18 waveforms per player); each one used to
        // re-run its whole binding tree on every poll reply (16-20 ms GUI time).
        readonly property bool live: active && inheritedVisible
        readonly property var sample: live ? root.scShadowData(deck) : null
        // var properties notify on every write, even with the same object: copy
        // meta/cues/loops/grid/cueInfo only when the object itself changes.
        property var meta: null
        property var cues: root.scShadowEmptyArray
        property var loops: root.scShadowEmptyArray
        property real position: 0
        property bool stale: false
        property var cueInfo: null
        property var grid: root.scShadowEmptyArray
        property int gridSlots: 0 // grows in powers of two while shown; hidden layers keep none
        property int tileLo: 0
        property int tileHi: 31
        onLiveChanged: if (!live) gridSlots = 0
        property real gridAnchor: -Infinity
        function refreshSample() {
            const s = sample, m = s && s.meta || null
            if (m !== meta) meta = m
            const c = graphical && s ? root.scShadowCuesFor(deck, s) : root.scShadowEmptyArray
            if (c !== cues) cues = c
            refreshPosition()
            refreshDetails() // track/performance: cueInfo follows a jump or a cue edit at once
        }
        // The waveform scrolls on the render thread: an XAnimator, no per-frame property
        // writes or bindings on the GUI thread. The overview moves < 4 px/s and follows
        // the 200 ms clock without animation.
        // An Animator's clock counts frames at the display mode's whole refresh rate: 59
        // for the players' 59.34 Hz panel, so it runs 0.57 % fast (5.7 ms a second, 3.4 s
        // in ten minutes) and loses every dropped frame. The 200 ms clock steers it:
        // stop() writes the frame on screen back to x, the next run goes on from there
        // and closes what it is off the line within 0.4 s. Only a jump jumps.
        property real scrollSpeed: 0 // of the running scroll, track ms per animation ms
        property string scrollKey: ""
        property int scrollJumps: 0
        function contentX(ms) { return -(ms - span * playhead) / span * width }
        // Read from meta itself in the refresh functions: inside onMetaChanged the
        // bindings below (duration, totalPixels, ...) still hold the previous meta,
        // so a pending -> detail switch while paused drew the tile window of the
        // overview-only reply (no tile under the playhead: blank waveform).
        function metaDuration(m) { return m && m.durationMs > 0 ? m.durationMs : 1 }
        function metaWaveDuration(m) { return m && m.waveformDurationMs > 0 ? m.waveformDurationMs : metaDuration(m) }
        function metaTotalPixels(m) { return m && m.waveformWidth > 0 && m.waveformWidth <= 65536 ? m.waveformWidth : 0 }
        function metaTilePixels(m) { return m && m.tileWidth > 0 ? Math.min(2048, m.tileWidth) : 2048 }
        function refreshPosition(tick) {
            const now = Date.now(), s = sample
            const pos = s ? root.scShadowPosition(s, now) : 0
            if (pos !== position) position = pos
            const st = !!s && (s.stale || now - Math.max(s.at, root.scShadowLive.seen) >= root.scShadowExpiryMs)
            if (st !== stale) stale = st
            if (!wave) return
            const end = metaDuration(meta)
            const speed = live && visible && s && s.playing && !s.scratch && !st && pos < end ? root.scShadowRate(s) : 0
            if (speed > 0) {
                let from = pos, v = speed
                if (scroll.running && scrollSpeed > 0 && s.key === scrollKey && s.jumps === scrollJumps) {
                    if (!tick) return // a new sample on the same line: the clock steers there
                    scroll.stop()
                    const shown = (playhead - scMoving.x / width) * span
                    // Same track, no jump (seek, hot cue, loop) and within 300 ms: on from
                    // what is shown, at the speed that is on the line 0.4 s later.
                    if (Math.abs(pos - shown) <= 300) {
                        from = shown
                        v = Math.max(speed / 4, speed + (pos - shown) / 400)
                    }
                } else scroll.stop()
                from += v * 17 // a run shows its first value one frame after the last one's
                scrollSpeed = v; scrollKey = s.key; scrollJumps = s.jumps
                scroll.from = contentX(from)
                scroll.to = contentX(end)
                scroll.duration = Math.max(1, Math.round((end - from) / v))
                scroll.start()
            } else {
                const x = contentX(pos)
                if (s && s.scratch) {
                    if (scroll.running) scroll.stop()
                    if (scMoving.x !== x) scMoving.x = x
                } else if (scrollSpeed > 0 || scroll.running) {
                    // A stopped Animator has written its own value back: settle with a
                    // 1 ms run to x, so the scene ends at x too (CUE released on its spot).
                    scroll.stop()
                    scroll.from = x; scroll.to = x; scroll.duration = 1
                    scroll.start()
                } else if (scMoving.x !== x) scMoving.x = x
                scrollSpeed = 0
            }
        }
        // Forget the running line (zoom, size, visibility); refreshPosition restarts or settles.
        function restartScroll() { scrollSpeed = 0; refreshPosition() }
        function refreshDetails() {
            if (!graphical) {
                const ci = live ? root.scNextCueInfo(deck, 0) : null
                if (ci !== cueInfo) cueInfo = ci
            }
            if (!wave || !meta) {
                if (grid.length) grid = root.scShadowEmptyArray
                gridAnchor = -Infinity
                return
            }
            const padding = Math.min(span / 2, 10000), from = position - span * playhead, m = meta
            // Re-anchor at half the padding: the view (scrolled on the render thread)
            // runs up to one 200 ms clock ahead of start.
            if (Math.abs(from - gridAnchor) > padding / 2) {
                gridAnchor = from
                // Only the tiles under this window are drawn: every Image is its own
                // texture batch, and clipped ones still cost the render thread.
                const total = metaTotalPixels(m), tileMs = total > 0 ? metaTilePixels(m) / total * metaWaveDuration(m) : 0
                const lo = tileMs > 0 ? Math.floor((from - padding) / tileMs) : 0, hi = tileMs > 0 ? Math.floor((from + span + padding) / tileMs) : 31
                if (lo !== tileLo) tileLo = lo
                if (hi !== tileHi) tileHi = hi
                const rows = root.scShadowGrid(deck, m, from - padding, from + span + padding)
                if (rows.length > gridSlots) gridSlots = Math.max(32, 1 << Math.ceil(Math.log2(rows.length)))
                if (rows !== grid) grid = rows
            }
        }
        onSampleChanged: refreshSample()
        onVisibleChanged: { restartScroll(); if (visible) refreshDetails() }
        onWidthChanged: restartScroll()
        onMetaChanged: {
            const l = graphical && meta && meta.loops || root.scShadowEmptyArray
            if (l !== loops) loops = l
            gridAnchor = -Infinity; restartScroll(); refreshDetails()
        }
        onSpanChanged: { gridAnchor = -Infinity; restartScroll(); refreshDetails() }
        // The stale cut-off and the grid window still need a clock between replies.
        // A resting or stale sample does not move: its refreshes come with the sample.
        Timer { interval: 200; repeat: true; running: scDisplay.live && scDisplay.visible && scDisplay.sample !== null && scDisplay.sample.playing && !scDisplay.sample.stale; onTriggered: { scDisplay.refreshPosition(true); scDisplay.refreshDetails() } }
        readonly property real duration: metaDuration(meta)
        readonly property real waveformDuration: metaWaveDuration(meta)
        readonly property real pitchRate: wave && sample ? Math.max(0.05, 1 + (Number(sample.pitch) || 0) / 100) : 1
        readonly property real span: overview ? duration : Math.max(1000, (root.scZoomProp && root.scZoomProp.translator ? root.scZoomProp.translator.unnormalized : 8) * 1000) * pitchRate
        // The lane keeps the stock playhead setting (WaveFormItem.zeroPosition, fed
        // from /Client/Preferences/PlayheadPosition): same line as the local lanes.
        readonly property real playhead: "@KIND@" === "overview" ? position / duration : wave && owner.zeroPosition > 0 && owner.zeroPosition < 1 ? owner.zeroPosition : 0.5
        onPlayheadChanged: if (wave) { gridAnchor = -Infinity; restartScroll(); refreshDetails() }
        // Stock overview style: Praline (default) grows from the bottom edge, Butterfly (1) is mirrored.
        readonly property bool half: "@KIND@" === "overview" && (root.scTr("/Client/Preferences/Profile/Application/TrackOverviewStyle") || {}).index !== 1
        readonly property real start: overview ? 0 : position - span * playhead
        readonly property var tiles: meta && meta.detail && Array.isArray(meta.waveformTiles) ? meta.waveformTiles : []
        readonly property int totalPixels: metaTotalPixels(meta)
        readonly property int tilePixels: metaTilePixels(meta)
        readonly property bool tiled: wave && totalPixels > 0 && tiles.length > 0 && tiles.length <= 32
        readonly property bool detailed: !!meta && !!meta.detail && (!!meta.waveformUrl || tiled)
        readonly property int busyState: live && wave ? root.scShadowBusy(sample, meta, detailed) : 0
        // While the detail is still coming, the scrolling lane shows only grid + playhead; a stretched overview there looks like the whole song (user report 11-10).
        readonly property string imageUrl: !meta ? "" : (overview ? meta.overviewUrl || meta.waveformUrl : detailed ? meta.waveformUrl || meta.overviewUrl : meta.detailPending ? "" : meta.overviewUrl || meta.waveformUrl) || ""
        readonly property bool rgb: graphical && (wave && typeof owner.waveformStyleProperty !== "undefined" && owner.waveformStyleProperty.translator ? owner.waveformStyleProperty.translator.index === 1 : root.scWave === "rgb")
        @PALETTE@
        property string paletteQuery: ""
        property string pastPaletteQuery: ""
        function refreshPalette() {
            const suffix = "&saturation=" + saturation + "&brightAmp=" + brightAmp + "&brightGain=" + brightGain + "&brightFloor=" + brightFloor + (half ? "&half=1" : "")
            paletteQuery = "rgb=" + (rgb ? "1" : "0") + "&low=" + String(lowColor).slice(1) + "&mid=" + String(midColor).slice(1) + "&high=" + String(highColor).slice(1) + suffix
            pastPaletteQuery = rgb ? paletteQuery + "&dim=0.6" : "rgb=0&low=" + String(pastLowColor).slice(1) + "&mid=" + String(pastMidColor).slice(1) + "&high=" + String(pastHighColor).slice(1) + suffix
        }
        onRgbChanged: paletteUpdate.restart()
        onHalfChanged: paletteUpdate.restart()
        onLowColorChanged: paletteUpdate.restart()
        onMidColorChanged: paletteUpdate.restart()
        onHighColorChanged: paletteUpdate.restart()
        onPastLowColorChanged: paletteUpdate.restart()
        onPastMidColorChanged: paletteUpdate.restart()
        onPastHighColorChanged: paletteUpdate.restart()
        onSaturationChanged: paletteUpdate.restart()
        onBrightAmpChanged: paletteUpdate.restart()
        onBrightGainChanged: paletteUpdate.restart()
        onBrightFloorChanged: paletteUpdate.restart()
        // Coalesce the stock properties: never request intermediate mixed palettes.
        Timer { id: paletteUpdate; interval: 16; onTriggered: scDisplay.refreshPalette() }
        function waveAsset(url, past) { const query = past ? pastPaletteQuery : paletteQuery; return url && query ? root.scShadowAsset(url) + (url.indexOf("?") < 0 ? "?" : "&") + query : "" }
        function screenX(ms) { return ms / span * width }
        width: owner.width
        height: owner.height
        // Follow geometry signals, not the animation tick. Reparented layers must
        // also respect the visibility of every original ancestor.
        property bool inheritedVisible: false
        property var geometryWatches: []
        property var basis: Qt.matrix4x4(1,0,0,0, 0,1,0,0, 0,0,1,0, 0,0,0,1)
        property real ax: NaN
        property real ay: NaN
        property real bx: NaN
        property real by: NaN
        property real cx: NaN
        property real cy: NaN
        function refreshGeometry() {
            let shown = active
            for (let p = owner; p && p !== parent; p = p.parent) if (!p.visible) { shown = false; break }
            inheritedVisible = shown
            if (!shown || !(owner.width > 0 && owner.height > 0)) return
            const a = owner.mapToItem(parent,0,0), b = owner.mapToItem(parent,1,0), c = owner.mapToItem(parent,0,1)
            if (ax === a.x && ay === a.y && bx === b.x && by === b.y && cx === c.x && cy === c.y) return
            ax=a.x; ay=a.y; bx=b.x; by=b.y; cx=c.x; cy=c.y
            basis = Qt.matrix4x4(b.x-a.x,c.x-a.x,0,a.x, b.y-a.y,c.y-a.y,0,a.y, 0,0,1,0, 0,0,0,1)
        }
        function unwatchGeometry() {
            for (let i=0;i<geometryWatches.length;i++) {
                const w=geometryWatches[i]
                try { w.signal.disconnect(w.callback) } catch(err) {}
            }
            geometryWatches=[]
        }
        function watchGeometry() {
            unwatchGeometry()
            for (let p=owner;p && p!==parent;p=p.parent) {
                for (const name of ["xChanged","yChanged","widthChanged","heightChanged","rotationChanged","scaleChanged","visibleChanged","parentChanged"]) {
                    const signal=p[name], callback=name === "parentChanged" ? watchGeometry : refreshGeometry
                    if (signal && signal.connect) {
                        signal.connect(callback)
                        geometryWatches.push({signal:signal,callback:callback})
                    }
                }
            }
            refreshGeometry()
        }
        onActiveChanged: refreshGeometry()
        onParentChanged: if (geometryWatches) watchGeometry()
        Component.onCompleted: { scReady = true; watchGeometry(); paletteUpdate.restart() }
        Component.onDestruction: unwatchGeometry()
        transform: Matrix4x4 { matrix: scDisplay.basis }
        z: {
            let p = owner
            while (p.parent && p.parent !== parent) p = p.parent
            return p.z + 0.01
        }
        clip: true
        visible: active && inheritedVisible && owner.width > 0 && owner.height > 0
        color: wave ? "black" : "#101114" // the stock lanes are black: on grey the stock fade over the left edge shows as a band
        Binding { target: scDisplay; property: "color"; value: scDisplay.overview ? Style.surface01Color : "transparent"; when: !scDisplay.wave; restoreMode: Binding.RestoreBindingOrValue }
        // Stock roots can hide an empty Engine slot. Restore their original bindings on exit;
        // never a value: read while the view was off screen, visible is false, and writing
        // that back hid the stock lane for good (Engine mode showed no waveform).
        Binding { target: scDisplay.owner; property: "visible"; value: true; when: scDisplay.active; restoreMode: Binding.RestoreBinding }
        Binding { target: scDisplay.owner; property: "enabled"; value: false; when: scDisplay.active; restoreMode: Binding.RestoreBindingOrValue }
        // The stock view under this one is fully covered: opacity 0 keeps its layout
        // but drops it from the scene graph (-2 % render thread at rest).
        Binding { target: scDisplay.owner; property: "opacity"; value: 0; when: scDisplay.visible; restoreMode: Binding.RestoreBindingOrValue }
        // Text lanes (track, performance) and the overview change a few times a
        // second at most: render them once into a texture (-3 % render thread at rest).
        layer.enabled: live && !wave
        Item {
            id: scMoving
            objectName: "EngineX_Shadow_Content"
            width: scDisplay.width; height: scDisplay.height
            // x: written by refreshPosition / XAnimator only (track coordinates inside).
            XAnimator { id: scroll; target: scMoving; easing.type: Easing.Linear }
            // Hidden stock lanes (most instances) build none of this: fewer objects and
            // bindings for every V4 collection to mark.
            Loader {
                active: scDisplay.live && scDisplay.graphical
                width: scDisplay.width; height: scDisplay.height
                sourceComponent: Component { Item {
        Image {
            visible: scDisplay.wave && source !== ""
            source: scDisplay.wave && !scDisplay.tiled && !(scDisplay.sample && scDisplay.sample.engine) ? scDisplay.waveAsset(scDisplay.imageUrl) : "" // a covered Engine slot has the overview only: not stretched over the scrolling lane
            sourceSize.width: scDisplay.overview || !scDisplay.detailed ? 1024 : 2048
            sourceSize.height: scDisplay.overview || !scDisplay.detailed ? 64 : 128
            asynchronous: true
            cache: false
            smooth: true
            fillMode: Image.Stretch
            x: scDisplay.screenX(0)
            y: 0
            width: (scDisplay.overview || !scDisplay.detailed ? scDisplay.duration : scDisplay.waveformDuration) / scDisplay.span * scDisplay.width
            height: scDisplay.height
            opacity: scDisplay.stale ? 0.55 : 1
            // Palette comes from the local stock waveform/theme, never the peer.
        }
        Repeater {
            model: scDisplay.tiled ? Math.min(32, scDisplay.tiles.length) : 0
            delegate: Image {
                required property int index
                readonly property int pixels: Math.max(0, Math.min(scDisplay.tilePixels, scDisplay.totalPixels - index * scDisplay.tilePixels))
                readonly property real startMs: index * scDisplay.tilePixels / scDisplay.totalPixels * scDisplay.waveformDuration
                readonly property real endMs: (index * scDisplay.tilePixels + pixels) / scDisplay.totalPixels * scDisplay.waveformDuration
                source: scDisplay.waveAsset(scDisplay.tiles[index])
                visible: index >= scDisplay.tileLo && index <= scDisplay.tileHi
                sourceSize.width: Math.min(2048, pixels)
                sourceSize.height: 128
                asynchronous: true; cache: false; smooth: true
                fillMode: Image.Stretch
                x: scDisplay.screenX(startMs)
                y: 0
                width: (endMs - startMs) / scDisplay.span * scDisplay.width
                height: scDisplay.height
                opacity: scDisplay.stale ? 0.55 : 1
            }
        }
        // Native overview: elapsed RGB is 60%; band mode uses the stock Past colors.
        // Clipped into non-overlapping left (past) and right (remaining) strips over the
        // 30 px height above timeBar, with the stock 2.2x / 1.3x bottom-anchored scale (6c0e5ac).
        Item {
            id: scOverviewStrip
            visible: scDisplay.overview
            clip: true
            width: scDisplay.width
            height: Math.max(2, scDisplay.height - 2)
            readonly property real splitX: Math.max(0, Math.min(scDisplay.width, scDisplay.playhead * scDisplay.width))
            readonly property real yStretch: scDisplay.half ? (scDisplay.rgb ? @RGB_SCALE@ : @BANDS_SCALE@) : 1
            Item {
                width: scOverviewStrip.splitX
                height: scOverviewStrip.height
                clip: true
                Image {
                    source: scDisplay.overview ? scDisplay.waveAsset(scDisplay.imageUrl, true) : ""
                    sourceSize.width: 1024; sourceSize.height: 64
                    width: scDisplay.width; height: scOverviewStrip.height
                    asynchronous: true; cache: false; smooth: true
                    fillMode: Image.Stretch
                    opacity: scDisplay.stale ? 0.55 : 1
                    transform: Scale { origin.y: scOverviewStrip.height; yScale: scOverviewStrip.yStretch }
                }
            }
            Item {
                anchors.right: parent.right
                width: Math.max(0, scDisplay.width - scOverviewStrip.splitX)
                height: scOverviewStrip.height
                clip: true
                Image {
                    anchors.right: parent.right
                    source: scDisplay.overview ? scDisplay.waveAsset(scDisplay.imageUrl, false) : ""
                    sourceSize.width: 1024; sourceSize.height: 64
                    width: scDisplay.width; height: scOverviewStrip.height
                    asynchronous: true; cache: false; smooth: true
                    fillMode: Image.Stretch
                    opacity: scDisplay.stale ? 0.55 : 1
                    transform: Scale { origin.y: scOverviewStrip.height; yScale: scOverviewStrip.yStretch }
                }
            }
        }
        // A fixed pool of grid lines: a new grid window (every half span of play)
        // re-reads grid[index] instead of destroying and creating every delegate,
        // which was the main JS garbage of a playing shadow deck.
        Repeater {
            model: scDisplay.gridSlots
            // The stock grid: a short grey tick at both edges on every beat (underneath
            // the waveform, z: -1); a bar has red ticks, a line between them and its
            // outlined number at the bottom left (on top of the waveform, z: 1).
            delegate: Item {
                id: scBeat
                required property int index
                readonly property var beat: index < scDisplay.grid.length ? scDisplay.grid[index] : null
                readonly property bool bar: beat !== null && beat.number % 4 === 0
                visible: beat !== null
                z: bar ? 1 : -1
                x: beat ? scDisplay.screenX(beat.ms) - 2 : 0
                width: 4; height: scDisplay.height
                Rectangle { width: 4; height: 8; color: scBeat.bar ? Style.error01Color : Style.gridlinesColor }
                Rectangle { y: scBeat.height - 8; width: 4; height: 8; color: scBeat.bar ? Style.error01Color : Style.gridlinesColor }
                Rectangle { visible: scBeat.bar; x: 1; y: 8; width: 2; height: scBeat.height - 16; color: Style.icon01Color }
                Text { textFormat: Text.PlainText; visible: scBeat.bar; anchors.right: scBeat.left; anchors.rightMargin: 5; anchors.bottom: scBeat.bottom; anchors.bottomMargin: 3; text: scBeat.bar ? scBeat.beat.number / 4 + 1 : ""; color: Style.font02Color; style: Text.Outline; styleColor: Style.surface01Color; font.pixelSize: 15; font.weight: Font.Medium }
            }
        }
        Repeater {
            model: scDisplay.loops
            delegate: Rectangle {
                required property var modelData
                readonly property real clipLeft: scDisplay.screenX(modelData.startMs)
                readonly property real clipRight: scDisplay.screenX(modelData.endMs)
                visible: clipRight > clipLeft
                x: clipLeft; width: Math.max(0, clipRight - clipLeft); height: scDisplay.height
                color: modelData.c || "#26a6ff"
                opacity: 0.18
                Text { textFormat: Text.PlainText; text: modelData.n || ""; color: "white"; font.pixelSize: 10; elide: Text.ElideRight; width: parent.width }
            }
        }
        Repeater {
            model: scDisplay.cues
            delegate: Item {
                id: scCueItem
                required property var modelData
                readonly property bool isMainCue: modelData.i === 0
                readonly property color cueColor: isMainCue ? Style.icon02Color : (modelData.c || "#26a6ff")
                readonly property string cueLabel: isMainCue ? "" : (modelData.n || "")
                x: scDisplay.screenX(modelData.ms)
                width: 0
                height: scDisplay.overview ? Math.max(2, scDisplay.height - 2) : scDisplay.height
                z: 4
                EngineXEmbedded.ColoredImage {
                    id: scCueUpper
                    objectName: "HotCueTriangle"
                    visible: scDisplay.wave
                    anchors.top: parent.top
                    anchors.horizontalCenter: parent.left
                    source: scDisplay.wave ? Qt.resolvedUrl("./img/cue.png") : ""
                    color: scCueItem.cueColor
                }
                Text {
                    objectName: "HotCueLabel"
                    visible: scDisplay.wave && text.length > 0
                    anchors.right: scCueUpper.left
                    anchors.top: parent.top
                    textFormat: Text.PlainText
                    text: scCueItem.cueLabel
                    color: Style.font02Color
                    font.pixelSize: 17
                    Rectangle {
                        z: -1
                        anchors.fill: parent
                        color: Style.surface01Color
                    }
                }
                EngineXEmbedded.ColoredImage {
                    objectName: "HotCueTriangle"
                    visible: scDisplay.wave
                    rotation: 180
                    anchors.bottom: parent.bottom
                    anchors.horizontalCenter: parent.left
                    source: scDisplay.wave ? Qt.resolvedUrl("./img/cue.png") : ""
                    color: scCueItem.cueColor
                }
                Rectangle {
                    visible: scDisplay.overview
                    anchors.horizontalCenter: parent.left
                    anchors.horizontalCenterOffset: 0.5
                    width: 3
                    height: Math.max(0, parent.height - 2)
                    color: scCueItem.cueColor
                    antialiasing: true
                }
                EngineXEmbedded.ColoredImage {
                    visible: scDisplay.overview
                    anchors.bottom: parent.bottom
                    anchors.horizontalCenter: parent.left
                    source: scDisplay.overview ? Qt.resolvedUrl("./img/icon_cue.png") : ""
                    color: scCueItem.cueColor
                    scale: scDisplay.owner && scDisplay.owner.markerScale ? scDisplay.owner.markerScale : 0.75
                    transformOrigin: Item.Bottom
                }
            }
        }
                } }
            }
        } // scMoving: only this item moves each animation frame
        Loader {
            active: scDisplay.live && scDisplay.graphical
            anchors.fill: parent
            sourceComponent: Component { Item {
        // The stock overview's minute marks (every 10 minutes above 50).
        Repeater {
            id: scMinutes
            readonly property int step: scDisplay.duration > 3000000 ? 10 : 1
            readonly property int count: "@KIND@" === "overview" && scDisplay.meta ? Math.ceil(scDisplay.duration / (60000 * step)) : 0
            model: count > scDisplay.width / 4 ? 0 : count
            delegate: Rectangle {
                required property int index
                x: Math.max(0, Math.min(index * 60000 * scMinutes.step / scDisplay.duration * scDisplay.width - width, scDisplay.width - width))
                y: scDisplay.height - height - 3
                width: 2; height: 6
                color: scMinutes.step > 1 ? Style.active01Color : Style.icon02Color
            }
        }
        Rectangle {
            objectName: "Deck_WaveformOverview_TimeBar"
            visible: scDisplay.overview && !!scDisplay.sample && !scDisplay.sample.engine
            readonly property var tv: typeof PlanckGUI !== "undefined" && PlanckGUI && PlanckGUI.views && PlanckGUI.views.timeInfoViewController && scDisplay.deck > 0 ? PlanckGUI.views.timeInfoViewController.timeInfoViews[scDisplay.deck - 1] : null
            readonly property bool showElapsed: !!(tv && tv.flipped)
            readonly property real nowX: Math.max(0, Math.min(scDisplay.playhead * scDisplay.width - 2, scDisplay.width - 4))
            x: showElapsed ? 0 : Math.min(scDisplay.width, nowX + 5)
            y: scDisplay.height - 2
            width: Math.max(0, showElapsed ? nowX - 1 : scDisplay.width - x)
            height: 2
            color: Style.icon02Color
        }
        // Stock TrackEndFlashWarning: red flash on the overview when remaining time <= TrackEndWarningTime.
        Rectangle {
            objectName: "EngineX_TrackEndWarning"
            visible: scDisplay.overview
            anchors.fill: parent
            readonly property var warnTr: scDisplay.overview ? root.scTr("/Client/Preferences/Profile/Application/TrackEndWarningTime") : null
            readonly property real warnSec: warnTr ? (parseInt(warnTr.string) || warnTr.unnormalized || 0) : 0
            readonly property real totalMs: (scDisplay.sample && scDisplay.sample.durationMs) || scDisplay.duration
            readonly property bool endWarning: scDisplay.overview && !!scDisplay.sample && scDisplay.sample.playing && !scDisplay.stale && totalMs > 0 && warnSec > 0 && totalMs - scDisplay.position > 0 && totalMs - scDisplay.position <= warnSec * 1000
            readonly property var flashTr: endWarning ? root.scTr("/Engine/Master/GlobalButtonFlashState") : null
            color: Style.systemRed01Color
            opacity: endWarning && flashTr && flashTr.state ? 0.7 : 0.0
            Behavior on opacity { OpacityAnimator { duration: 280 } }
        }
        Rectangle {
            visible: scDisplay.graphical && !!scDisplay.sample && !scDisplay.sample.engine // a track on its way has no position yet
            x: Math.max(0, Math.min(scDisplay.width - width, Math.round(scDisplay.playhead * scDisplay.width - width / 2)))
            width: scDisplay.wave ? 6 : 4; height: scDisplay.height; color: scDisplay.wave ? Style.surface01Color : Style.icon02Color
            Rectangle {
                visible: scDisplay.wave
                x: 1; width: 4; height: parent.height
                color: Style.icon02Color
            }
        }
        Text { textFormat: Text.PlainText;
            visible: !!scDisplay.sample
            anchors.right: parent.right; anchors.bottom: parent.bottom; anchors.margins: 2
            color: "#dddddd"; font.pixelSize: 10
            text: !scDisplay.sample ? "" : (scDisplay.stale ? "OFFLINE · " : "") + (scDisplay.sample.metadataOnly ? "REMOTE" : scDisplay.sample.engine || scDisplay.busyState > 0 ? "" : !scDisplay.meta ? "Waiting for source analysis" : !scDisplay.detailed && !(scDisplay.meta.detailPending && !scDisplay.overview) ? "OVERVIEW" : "")
        }
            } }
        }
        Loader {
            id: scHeaderLoader
            active: scDisplay.live && !scDisplay.graphical
            anchors.fill: parent
            sourceComponent: Component { Item {
                id: scHeader
                anchors.fill: parent
                readonly property var dv: scDisplay.owner && scDisplay.owner.deckView ? scDisplay.owner.deckView : null
                readonly property string hostState: scDisplay.owner && scDisplay.owner.parent && scDisplay.owner.parent.parent && scDisplay.owner.parent.parent.state || ""
                readonly property bool splitMain: hostState === "Split_Main" || (!!dv && dv.deckGroupMode === 1 && dv.deckSizeMode === 0)
                readonly property bool splitMini: hostState === "Split_Mini" || (!!dv && dv.deckGroupMode === 1 && dv.deckSizeMode === 1)
                readonly property bool groupedMain: !splitMain && !splitMini && (hostState === "Grouped_Main" || (!!dv && dv.deckGroupMode === 0 && dv.deckSizeMode === 0))
                readonly property bool perfSplitMain: scDisplay.performance && ((scDisplay.owner && scDisplay.owner.state === "Split_Main") || splitMain)
                readonly property bool hasBottomRow: !scDisplay.performance && !groupedMain && !splitMain && !splitMini
                readonly property bool loaded: !!scDisplay.sample
                readonly property bool isSync: !!(scDisplay.sample && scDisplay.sample.sync)
                readonly property bool isLead: !!(scDisplay.sample && (scDisplay.sample.lead !== undefined && scDisplay.sample.lead !== null ? scDisplay.sample.lead : scDisplay.sample.master))
                function tryFlipTime(x, y) {
                    if (!loaded || scDisplay.performance || !timeView || !scTimeSlot.visible || !(scTimeSlot.width > 0)) return false
                    const p = scDisplay.mapToItem(scTimeSlot, x, y)
                    if (p.x >= 0 && p.x <= scTimeSlot.width && p.y >= -12 && p.y <= scTimeSlot.height + 12) {
                        timeView.flip()
                        return true
                    }
                    return false
                }
                readonly property bool keyLock: !!(scDisplay.sample && scDisplay.sample.keylock)
                readonly property real pitchVal: scDisplay.sample ? Math.round((Number(scDisplay.sample.pitch) || 0) * 100) / 100 : 0
                readonly property string rangeStr: scDisplay.sample && scDisplay.sample.range > 0 ? String(scDisplay.sample.range) : "8"
                readonly property string deckLabel: "Deck " + scDisplay.deck
                readonly property string rawTitle: scDisplay.sample ? scDisplay.sample.title || (scDisplay.meta && scDisplay.meta.title) || scDisplay.sample.name || (scDisplay.sample.loading ? (Math.scI18n ? Math.scI18n.t("Loading…") : "Loading…") : "") : ""
                readonly property string fileName: scDisplay.sample ? scDisplay.sample.name || rawTitle : ""
                readonly property string artistName: scDisplay.sample ? scDisplay.sample.artist || (scDisplay.meta && scDisplay.meta.artist) || "" : ""
                readonly property string artUrl: (scDisplay.meta && scDisplay.meta.artworkUrl ? root.scShadowAsset(scDisplay.meta.artworkUrl) : "") || (dv && dv.artistSongView ? dv.artistSongView.albumArtPath : "")
                readonly property var timeView: typeof PlanckGUI !== "undefined" && PlanckGUI && PlanckGUI.views && PlanckGUI.views.timeInfoViewController && scDisplay.deck > 0
                    ? PlanckGUI.views.timeInfoViewController.timeInfoViews[scDisplay.deck - 1] : null
                readonly property bool timeElapsed: !!(timeView && timeView.flipped)
                readonly property var timeModeTr: root.scTr("/Client/Preferences/Profile/Application/TimeDisplayMode")
                readonly property bool timeDynamic: !!(timeModeTr && timeModeTr.index === 0)
                readonly property real totalMs: (scDisplay.sample && scDisplay.sample.durationMs) || (scDisplay.meta && scDisplay.meta.durationMs) || 0
                readonly property string timeText: {
                    if (!loaded || !(totalMs > 0)) return ""
                    const pos = Math.max(0, Math.min(totalMs, scDisplay.position))
                    const raw = timeElapsed ? pos : Math.max(0, totalMs - pos)
                    const rate = timeDynamic ? Math.max(0.01, 1 + pitchVal / 100) : 1
                    const sec = Math.floor(raw / (rate * 1000))
                    const h = Math.floor(sec / 3600), m = Math.floor((sec % 3600) / 60), s = sec % 60
                    const pfx = timeElapsed ? "" : "-"
                    return pfx + (h > 0 ? h + ":" + (m < 10 ? "0" : "") + m + ":" + (s < 10 ? "0" : "") + s : m + ":" + (s < 10 ? "0" : "") + s)
                }
                readonly property var keyModeTr: root.scTr("/Client/Preferences/Profile/Application/KeyDisplayMode")
                readonly property int keyModeIdx: keyModeTr && keyModeTr.index !== undefined ? keyModeTr.index : 3
                readonly property var colorizeKeyTr: root.scTr("/Client/Preferences/Profile/Application/ColorizeKey")
                readonly property bool colorizeKey: !colorizeKeyTr || colorizeKeyTr.state
                readonly property string rawKey: {
                    const sk = scDisplay.sample && scDisplay.sample.keyName || ""
                    if (sk === "-") return ""
                    return sk || (scDisplay.meta && scDisplay.meta.keyName) || ""
                }
                readonly property string keyText: {
                    if (!rawKey) return "-"
                    const idx = typeof Planck !== "undefined" && Planck && Planck.getKeyIndex ? Planck.getKeyIndex(rawKey) : -1
                    if (idx < 0 || idx >= 24) return rawKey
                    const tables = [
                        ["C","Am","G","Em","D","Bm","A","F#m","E","C#m","B","G#m","F#","D#m","C#","A#m","G#","Fm","D#","Cm","A#","Gm","F","Dm"],
                        ["C","Am","G","Em","D","Bm","A","Gbm","E","Dbm","B","Abm","Gb","Ebm","Db","Bbm","Ab","Fm","Eb","Cm","Bb","Gm","F","Dm"],
                        ["1d","1m","2d","2m","3d","3m","4d","4m","5d","5m","6d","6m","7d","7m","8d","8m","9d","9m","10d","10m","11d","11m","12d","12m"],
                        ["8B","8A","9B","9A","10B","10A","11B","11A","12B","12A","1B","1A","2B","2A","3B","3A","4B","4A","5B","5A","6B","6A","7B","7A"]
                    ]
                    const tbl = tables[keyModeIdx] || tables[3]
                    return tbl[idx] || rawKey
                }
                readonly property color keyColor: keyText !== "-" && colorizeKey && root && root.getColorForKey
                    ? root.getColorForKey(keyText, Style.font01Color)
                    : (keyLock ? Style.active01Color : Style.font01Color)
                RowLayout {
                    visible: !scDisplay.performance
                    anchors.fill: parent
                    spacing: scHeader.splitMain || scHeader.splitMini ? 16 : 8
                    Item {
                        Layout.fillHeight: true
                        Layout.minimumWidth: height
                        Layout.maximumWidth: height
                        Image {
                            id: scCover
                            anchors.fill: parent
                            antialiasing: true
                            fillMode: Image.PreserveAspectCrop
                            asynchronous: true
                            cache: false
                            source: scHeader.artUrl
                        }
                    }
                    ColumnLayout {
                        Layout.fillHeight: true
                        Layout.fillWidth: true
                        spacing: 0
                        RowLayout {
                            Layout.fillHeight: true
                            Layout.fillWidth: true
                            spacing: 8
                            Layout.bottomMargin: scHeader.hasBottomRow ? 4 : 0
                            ColumnLayout {
                                Layout.fillWidth: true
                                Layout.fillHeight: true
                                Layout.rightMargin: 8
                                spacing: 0
                                EngineXEmbedded.TrackDisplayText {
                                    id: scTitleDisplay
                                    respectHideTitleArtist: true
                                    filename: scHeader.fileName
                                    title: scHeader.rawTitle
                                    providerName: ""
                                }
                                Text {
                                    objectName: "Deck_Title"
                                    Layout.fillWidth: true
                                    Layout.alignment: Qt.AlignVCenter
                                    elide: Text.ElideRight
                                    font: scHeader.splitMain ? Style.fontDisplay : scHeader.groupedMain ? Style.fontH1 : Style.fontH0
                                    color: Style.font02Color
                                    text: scHeader.loaded ? (scTitleDisplay.hideTitleArtist ? "" : (scTitleDisplay.display || scHeader.rawTitle)) : scHeader.deckLabel
                                    textFormat: Text.PlainText
                                    verticalAlignment: Text.AlignVCenter
                                }
                                Text {
                                    objectName: "Deck_Artist"
                                    Layout.fillWidth: true
                                    Layout.alignment: Qt.AlignVCenter
                                    visible: !scHeader.loaded || (!scHeader.hasBottomRow && !scTitleDisplay.hideTitleArtist && !scTitleDisplay.shouldShowFilename && scHeader.artistName.length > 0)
                                    elide: Text.ElideRight
                                    font: scHeader.splitMain ? Style.fontH1 : Style.fontH3
                                    color: Style.font01Color
                                    text: scHeader.loaded ? (scTitleDisplay.hideTitleArtist || scTitleDisplay.shouldShowFilename ? "" : scHeader.artistName) : "No Track Loaded"
                                    textFormat: Text.PlainText
                                    verticalAlignment: Text.AlignVCenter
                                }
                            }
                            RowLayout {
                                Layout.preferredHeight: 26
                                spacing: 0
                                visible: scHeader.loaded
                                Layout.bottomMargin: 3
                                Layout.topMargin: 3
                                RowLayout {
                                    visible: scHeader.splitMini
                                    Layout.fillHeight: true
                                    Layout.rightMargin: 16
                                    spacing: 0
                                    AutoLoop {
                                        Layout.fillWidth: false
                                        Layout.preferredWidth: 52
                                        Layout.rightMargin: 4
                                        deckIndex: scDisplay.deck
                                        view: scHeader.dv ? scHeader.dv.autoLoopView : null
                                        spacing: 4
                                        iconWidth: 16
                                        iconHeight: 10
                                        textFont: Style.fontH3
                                    }
                                    BeatJump {
                                        Layout.fillWidth: false
                                        Layout.preferredWidth: 64
                                        view: scHeader.dv ? scHeader.dv.beatJumpView : null
                                        deckIndex: scDisplay.deck
                                        spacing: 4
                                        iconWidth: 16
                                        iconHeight: 10
                                        textFont: Style.fontH3
                                        visible: Config.audio.deck.hasBeatJump
                                    }
                                    EngineXEmbedded.JP07SyncIndicator {
                                        Layout.fillWidth: false
                                        Layout.preferredHeight: 24
                                        Layout.minimumWidth: 160
                                        Layout.preferredWidth: 160
                                        Layout.maximumWidth: 160
                                        Layout.leftMargin: 4
                                        Layout.rightMargin: 4
                                        deckIndex: scDisplay.deck
                                        isMaster: scHeader.isLead
                                    }
                                    Item {
                                        Layout.alignment: Qt.AlignVCenter
                                        Layout.preferredHeight: 22
                                        Layout.minimumWidth: 112
                                        Layout.preferredWidth: 112
                                        Layout.maximumWidth: 112
                                        Layout.leftMargin: 2
                                        Layout.rightMargin: 2
                                        clip: true
                                        Row {
                                            anchors.fill: parent
                                            readonly property var info: scDisplay.cueInfo
                                            visible: info !== null && root.scCueCountdown
                                            spacing: 4
                                            Rectangle { width: 3; height: 14; radius: 1; anchors.verticalCenter: parent.verticalCenter; color: parent.info ? parent.info.color : "transparent" }
                                            Text { width: Math.max(0, Math.min(Math.ceil(implicitWidth) + 2, parent.width - Math.ceil(scCueCountTextSplit.implicitWidth) - 12)); anchors.verticalCenter: parent.verticalCenter; elide: Text.ElideRight; font: Style.fontH3; color: Style.font01Color; visible: text !== "" && parent.width - Math.ceil(scCueCountTextSplit.implicitWidth) >= 28; text: parent.info ? parent.info.label : "" }
                                            Text { id: scCueCountTextSplit; anchors.verticalCenter: parent.verticalCenter; font: Style.fontH3; color: parent.info && parent.info.urgent ? "#ff9f1c" : Style.font02Color; text: parent.info ? parent.info.text : "" }
                                        }
                                    }
                                    SpeedInfo {
                                        Layout.leftMargin: 4
                                        speedState: scHeader.pitchVal
                                        speedRange: scHeader.rangeStr
                                        speedRangeTextWidth: 0
                                        speedRangeTextHorizontalAlignment: Text.AlignRight
                                        speedStateTextWidth: 0
                                        speedStateTextHorizontalAlignment: Text.AlignRight
                                        columnSpacing: 8
                                        flat: true
                                    }
                                }
                                Item {
                                    id: scTimeSlot
                                    objectName: "Deck_TimeInfo"
                                    Layout.fillHeight: true
                                    Layout.rightMargin: scHeader.splitMain ? 40 : 16
                                    implicitWidth: scTimeText.implicitWidth
                                    Text {
                                        id: scTimeText
                                        objectName: "Deck_TimeInfo_TextItem"
                                        anchors.centerIn: parent
                                        horizontalAlignment: Text.AlignHCenter
                                        verticalAlignment: Text.AlignBottom
                                        textFormat: Text.PlainText
                                        font: scHeader.splitMain ? Style.fontDisplay : scHeader.splitMini ? Style.fontTitle : Style.fontH0
                                        color: scHeader.timeText !== "" ? Style.font02Color : Style.font01Color
                                        text: scHeader.timeText
                                    }
                                }
                                Rectangle { width: 1; height: scHeader.splitMain || scHeader.splitMini ? 56 : scHeader.groupedMain ? 32 : 20; Layout.alignment: Qt.AlignVCenter; color: Style.surface03Color }
                                Item {
                                    id: scKeyItem
                                    objectName: "KeyInfo"
                                    Layout.fillHeight: true
                                    readonly property int horizontalSpacing: scHeader.splitMain ? 36 : 18
                                    readonly property int internalSpacing: 5
                                    Layout.preferredWidth: horizontalSpacing * 2 + scKeyText.width + scKeyIcon.width + 4
                                    RowLayout {
                                        anchors.horizontalCenter: parent.horizontalCenter
                                        anchors.verticalCenter: parent.verticalCenter
                                        spacing: 0
                                        Item { Layout.fillWidth: true; Layout.preferredHeight: 1 }
                                        Text {
                                            id: scKeyText
                                            text: scHeader.keyText
                                            font: scHeader.splitMain ? Style.fontDisplay : scHeader.splitMini ? Style.fontTitle : Style.fontH0
                                            Layout.alignment: Qt.AlignBaseline
                                            Layout.topMargin: scKeyMetrics.height % 2 ? 0 : 1
                                            color: scHeader.keyColor
                                            readonly property int pixelHeight: font.pixelSize
                                            TextMetrics {
                                                id: scKeyMetrics
                                                font: scKeyText.font
                                                text: scHeader.keyText
                                            }
                                        }
                                        Item { Layout.preferredWidth: scKeyItem.internalSpacing; Layout.preferredHeight: 1 }
                                        EngineXEmbedded.ColoredImage {
                                            id: scKeyIcon
                                            source: scHeader.splitMain ? "qrc:/@ICONS@/KeyLock.png" : "qrc:/@ICONS@/KeyLock2.png"
                                            color: scHeader.keyLock ? scKeyText.color : Style.disabled01Color
                                            property real scale: (scKeyText.pixelHeight * 0.75) / src.implicitHeight
                                            implicitHeight: src.implicitHeight * scale
                                            implicitWidth: src.implicitWidth * scale
                                            Layout.bottomMargin: scKeyIcon.implicitHeight % 2 ? 2 : 3
                                        }
                                        Item { Layout.fillWidth: true; Layout.preferredHeight: 1 }
                                    }
                                }
                                Rectangle { width: 1; height: scHeader.splitMain || scHeader.splitMini ? 56 : scHeader.groupedMain ? 32 : 20; Layout.alignment: Qt.AlignVCenter; color: Style.surface03Color }
                                Item {
                                    objectName: "PerformanceView_Deck_BpmInfo"
                                    Layout.leftMargin: 16
                                    Layout.preferredWidth: scHeader.splitMain ? 184 : scHeader.splitMini ? 148 : scHeader.groupedMain ? 104 : 88
                                    Layout.minimumWidth: scShadowBpm.displayWidth
                                    Layout.fillHeight: true
                                    Item {
                                        id: scShadowBpmSlot
                                        width: scShadowBpm.displayWidth
                                        height: scShadowBpm.implicitHeight
                                        anchors.centerIn: parent
                                        EngineXEmbedded.Bpm {
                                            id: scShadowBpm
                                            deckIndex: scDisplay.deck
                                            deckLoaded: scHeader.loaded
                                            songAnalyzed: bpmValue > 0
                                            externalBpm: true
                                            decimalPlaces: typeof root !== "undefined" && root && root.scBpmDecimals === 1 ? 1 : 2
                                            bpmValue: {
                                                const s = scDisplay.sample, m = scDisplay.meta
                                                return s ? s.currentBpm || (s.bpm || (m && m.bpm) || 0) * (1 + (s.pitch || 0) / 100) : 0
                                            }
                                            fractionSeparator: "."
                                            emptyIntegral: "-"
                                            animateWhenUnanalysed: false
                                            font: Style.makeFont(Style.fontDisplay.family, scHeader.splitMain ? 72 : scHeader.splitMini ? 48 : 36, Font.Normal)
                                            fractionFont: font
                                            color: scHeader.isSync ? Style.active01Color : Style.font02Color
                                            fractionColor: color
                                            fractionalBottomMargin: 0
                                        }
                                    }
                                }
                            }
                        }
                        RowLayout {
                            Layout.fillWidth: true
                            spacing: 2
                            visible: scHeader.loaded && scHeader.hasBottomRow
                            AutoLoop {
                                Layout.fillWidth: false
                                Layout.alignment: Qt.AlignLeft
                                Layout.preferredWidth: 52
                                deckIndex: scDisplay.deck
                                view: scHeader.dv ? scHeader.dv.autoLoopView : null
                                spacing: 4
                                iconWidth: 16
                                iconHeight: 10
                                textFont: Style.fontH3
                            }
                            BeatJump {
                                Layout.fillWidth: false
                                view: scHeader.dv ? scHeader.dv.beatJumpView : null
                                deckIndex: scDisplay.deck
                                spacing: 4
                                iconWidth: 16
                                iconHeight: 10
                                textFont: Style.fontH3
                                Layout.preferredWidth: 64
                                Layout.alignment: Qt.AlignLeft
                                visible: Config.audio.deck.hasBeatJump
                            }
                            Rectangle { width: 1; height: 18; Layout.alignment: Qt.AlignVCenter; color: Style.surface03Color }
                            EngineXEmbedded.JP07SyncIndicator {
                                Layout.preferredHeight: 24
                                Layout.fillWidth: false
                                Layout.minimumWidth: 135
                                Layout.preferredWidth: 135
                                Layout.maximumWidth: 135
                                Layout.alignment: Qt.AlignCenter
                                deckIndex: scDisplay.deck
                                isMaster: scHeader.isLead
                            }
                            Rectangle { width: 1; height: 18; Layout.alignment: Qt.AlignVCenter; color: Style.surface03Color }
                            Item {
                                Layout.alignment: Qt.AlignVCenter
                                Layout.preferredHeight: 22
                                Layout.fillWidth: true
                                Layout.minimumWidth: 50
                                Layout.preferredWidth: 100
                                Layout.leftMargin: 3
                                Layout.rightMargin: 2
                                clip: true
                                Row {
                                    objectName: "EngineX_ShadowCueCountdown"
                                    anchors.fill: parent
                                    readonly property var info: scDisplay.cueInfo
                                    visible: info !== null && root.scCueCountdown
                                    spacing: 4
                                    Rectangle { width: 3; height: 14; radius: 1; anchors.verticalCenter: parent.verticalCenter; color: parent.info ? parent.info.color : "transparent" }
                                    Text { width: Math.max(0, Math.min(Math.ceil(implicitWidth) + 1, parent.width - Math.ceil(scCueCountText1.implicitWidth) - 11)); anchors.verticalCenter: parent.verticalCenter; elide: Text.ElideRight; font: Style.fontH3; color: Style.font01Color; visible: text !== "" && parent.width - Math.ceil(scCueCountText1.implicitWidth) >= 24; text: parent.info ? parent.info.label : "" }
                                    Text { id: scCueCountText1; anchors.verticalCenter: parent.verticalCenter; font: Style.fontH3; color: parent.info && parent.info.urgent ? "#ff9f1c" : Style.font02Color; text: parent.info ? parent.info.text : "" }
                                }
                            }
                            SoftTakeoverIndicators {
                                iconWidth: 14
                                iconHeight: 10
                                flow: Flow.LeftToRight
                                spacing: -4
                                speedOffsetIsUp: false
                                speedOffsetIsDown: false
                            }
                            SpeedInfo {
                                Layout.fillHeight: true
                                speedState: scHeader.pitchVal
                                speedRange: scHeader.rangeStr
                                speedRangeTextFont: Style.fontH1
                                speedRangeTextWidth: 0
                                speedRangeTextHorizontalAlignment: Text.AlignRight
                                speedStateTextFont: Style.fontH1
                                speedStateTextWidth: 0
                                speedStateTextHorizontalAlignment: Text.AlignRight
                                textLayoutAlignment: Qt.AlignRight | Qt.AlignVCenter
                                columnSpacing: 8
                                flat: true
                            }
                        }
                    }
                }
                RowLayout {
                    visible: scDisplay.performance && scHeader.loaded
                    anchors.fill: parent
                    spacing: 0
                    AutoLoop {
                        Layout.fillWidth: false
                        Layout.fillHeight: true
                        Layout.preferredWidth: 52
                        Layout.rightMargin: 4
                        view: scHeader.dv ? scHeader.dv.autoLoopView : null
                        spacing: 4
                        iconWidth: 16
                        iconHeight: 10
                        textFont: Style.fontH3
                    }
                    BeatJump {
                        Layout.fillWidth: false
                        Layout.fillHeight: true
                        Layout.preferredWidth: 64
                        view: scHeader.dv ? scHeader.dv.beatJumpView : null
                        deckIndex: scDisplay.deck
                        spacing: 4
                        iconWidth: 16
                        iconHeight: 10
                        textFont: Style.fontH3
                        visible: Config.audio.deck.hasBeatJump
                    }
                    Rectangle { Layout.fillHeight: true; Layout.topMargin: 2; Layout.bottomMargin: 2; width: 1; color: Style.surface03Color; visible: !scHeader.perfSplitMain }
                    Item { Layout.fillWidth: true; visible: scHeader.perfSplitMain }
                    EngineXEmbedded.JP07SyncIndicator {
                        Layout.fillWidth: false
                        Layout.preferredHeight: 24
                        Layout.minimumWidth: 164
                        Layout.preferredWidth: 164
                        Layout.maximumWidth: 164
                        Layout.leftMargin: 6
                        Layout.rightMargin: 6
                        Layout.alignment: Qt.AlignCenter
                        leadTextFont: scHeader.perfSplitMain ? Style.fontTitle : Style.fontH3
                        deckIndex: scDisplay.deck
                        isMaster: scHeader.isLead
                    }
                    Rectangle { Layout.fillHeight: true; Layout.topMargin: 2; Layout.bottomMargin: 2; width: 1; color: Style.surface03Color; visible: !scHeader.perfSplitMain }
                    Item {
                        Layout.alignment: Qt.AlignVCenter
                        Layout.preferredHeight: 22
                        Layout.minimumWidth: 112
                        Layout.preferredWidth: 112
                        Layout.maximumWidth: 112
                        Layout.leftMargin: 2
                        Layout.rightMargin: 2
                        clip: true
                        Row {
                            objectName: "EngineX_ShadowCueCountdown"
                            anchors.fill: parent
                            readonly property var info: scDisplay.cueInfo
                            visible: info !== null && root.scCueCountdown
                            spacing: 4
                            Rectangle { width: 3; height: 14; radius: 1; anchors.verticalCenter: parent.verticalCenter; color: parent.info ? parent.info.color : "transparent" }
                            Text { width: Math.max(0, Math.min(Math.ceil(implicitWidth) + 2, parent.width - Math.ceil(scCueCountText2.implicitWidth) - 12)); anchors.verticalCenter: parent.verticalCenter; elide: Text.ElideRight; font: Style.fontH3; color: Style.font01Color; visible: text !== "" && parent.width - Math.ceil(scCueCountText2.implicitWidth) >= 24; text: parent.info ? parent.info.label : "" }
                            Text { id: scCueCountText2; anchors.verticalCenter: parent.verticalCenter; font: Style.fontH3; color: parent.info && parent.info.urgent ? "#ff9f1c" : Style.font02Color; text: parent.info ? parent.info.text : "" }
                        }
                    }
                    Item { Layout.fillWidth: true }
                    SoftTakeoverIndicators {
                        Layout.alignment: Qt.AlignCenter
                        Layout.leftMargin: 4
                        Layout.rightMargin: scHeader.perfSplitMain ? 6 : 4
                        iconWidth: scHeader.perfSplitMain ? 24 : 16
                        iconHeight: scHeader.perfSplitMain ? 16 : 12
                        flow: Flow.LeftToRight
                        spacing: -4
                        speedOffsetIsUp: false
                        speedOffsetIsDown: false
                    }
                    SpeedInfo {
                        Layout.fillHeight: true
                        speedState: scHeader.pitchVal
                        speedRange: scHeader.rangeStr
                        speedRangeTextFont: scHeader.perfSplitMain ? Style.fontTitle : Style.fontH1
                        speedRangeTextWidth: 0
                        speedRangeTextColor: scHeader.perfSplitMain ? Style.font02Color : Style.font01Color
                        speedRangeTextHorizontalAlignment: Text.AlignRight
                        speedStateTextFont: scHeader.perfSplitMain ? Style.fontTitle : Style.fontH1
                        speedStateTextWidth: 0
                        speedStateTextColor: Style.font02Color
                        speedStateTextHorizontalAlignment: Text.AlignRight
                        textLayoutAlignment: Qt.AlignCenter
                        separatorHeight: scHeader.perfSplitMain ? 32 : 0
                        columnSpacing: scHeader.perfSplitMain ? 12 : 8
                        flat: true
                    }
                }
            } }
        }
@BUSY@        // Covers remote Stems, needle-drop, grid editing and transport touch targets;
        // only presses inside the shadow header's time display flip Elapsed/Remaining.
        MouseArea { objectName: "EngineX_ShadowBlocker"; anchors.fill: parent; acceptedButtons: Qt.AllButtons; preventStealing: true; function handlePress(x, y) { return !scDisplay.graphical && typeof scHeaderLoader !== "undefined" && scHeaderLoader.item ? scHeaderLoader.item.tryFlipTime(x, y) : false } onPressed: function(mouse) { handlePress(mouse.x, mouse.y) }; onWheel: function(wheel) { wheel.accepted = true } }
    }
"""

# Waveform lanes only. The stock download indicator (Deck/DownloadProgress.qml):
# its ring, its colours and font, one line beside the ring instead of below (a
# lane is 60-100 px high). The text is one text: line without comparisons, so the
# language packs translate it.
SHADOW_BUSY = r"""
        Loader {
            id: scBusy
            // Auto mode, a CDJ this renderer draws because Engine cannot have its file
            // (sample.fallback, cdjFallback in stream-sync): the same line says why, for
            // 8 s per track, and for as long as the lane has no waveform to draw. A console's
            // Line In lane with a CDJ and this unit's Pro DJ Link switch off says "prolink-off".
            readonly property string why: scDisplay.busyState === 0 && scDisplay.live && scDisplay.sample && !scDisplay.sample.stale && scDisplay.sample.fallback || ""
            readonly property string whyKey: why === "" ? "" : why + scDisplay.sample.key
            property string told: ""
            Timer { interval: 8000; running: scDisplay.visible && scBusy.whyKey !== "" && scBusy.whyKey !== scBusy.told; readonly property string key: scBusy.whyKey; onKeyChanged: if (running) restart(); onTriggered: scBusy.told = scBusy.whyKey }
            active: scDisplay.busyState > 0 || why !== "" && (told !== whyKey || scDisplay.sample.metadataOnly)
            // Beside the stock playhead line (drawn over the lane), on its wider side.
            readonly property real line: scDisplay.playhead * scDisplay.width
            readonly property real room: Math.max(line, scDisplay.width - line) - 24
            x: line > scDisplay.width / 2 ? 12 : line + 12
            anchors.verticalCenter: parent.verticalCenter
            sourceComponent: Component { Row {
                objectName: "EngineX_Shadow_Busy"
                spacing: 8
                transformOrigin: Item.Left
                scale: Math.min(1, scDisplay.height / 40, scBusy.room / width)
@RING@                Text { textFormat: Text.PlainText
                    anchors.verticalCenter: parent.verticalCenter
                    color: Style.font02Color; font: Style.fontH1
                    readonly property int retried: scDisplay.busyState > 3 && scDisplay.busyState < 7 || ["network", "timeout"].indexOf(scBusy.why) >= 0 ? 1 : 0
                    text: (["Downloading", "Loading", "Waiting for source analysis", "File unavailable.", "Failed to open file within appropriate time.", "Could not load via network.", "No source analysis yet; stopped waiting."][scDisplay.busyState - 1] || {streaming: "Streaming: no file to copy from CDJ.", link: "rekordbox Link: no file to copy from CDJ.", media: "CD or 2nd USB: no file to copy from CDJ.", network: "Could not load via network.", timeout: "Failed to open file within appropriate time.", "prolink-off": "Pro DJ Link is off: no CDJ waveform"}[scBusy.why] || " ") + [" ", " " + "Retrying…"][retried]
                }
            } }
        }
        // Console linking, stage 1: which unit a Line In lane shows (its player number, and its model when known).
        Text {
            objectName: "EngineX_Shadow_Unit"
            textFormat: Text.PlainText
            x: 8; y: 2
            visible: scDisplay.live && !!scDisplay.sample && !!scDisplay.sample.lineIn && scDisplay.sample.player > 0
            color: Style.font02Color; font: Style.fontH5
            text: "Linked player" + " " + (scDisplay.sample ? scDisplay.sample.player : 0) + (scDisplay.sample && scDisplay.sample.model ? " · " + scDisplay.sample.model : "")
        }
        // Console linking, stage 2: a lane that shows a deck of the linked console (a player with the row Show Console).
        Text {
            objectName: "EngineX_Shadow_Console"
            textFormat: Text.PlainText
            x: 8; y: 2
            visible: scDisplay.live && !!scDisplay.sample && scDisplay.sample.console > 0
            color: Style.font02Color; font: Style.fontH5
            text: "Console deck" + " " + (scDisplay.sample ? scDisplay.sample.console : 0) + (scDisplay.sample && scDisplay.sample.model ? " · " + ({PRIME4: "PRIME 4", PRIME4PLUS: "PRIME 4+", SCLIVE4: "SC LIVE 4", PRIME4G2: "PRIME 4 G2"}[scDisplay.sample.model] || scDisplay.sample.model) : "")
        }
"""

# A known share fills the ring; without one (no Content-Length, Engine loading) a
# quarter turns. A failed copy shows the text alone.
SHADOW_RING = r"""
                Item {
                    width: 32; height: 32
                    visible: scDisplay.busyState > 0 && scDisplay.busyState < 4
                    readonly property real share: scDisplay.sample ? scDisplay.sample.progress : 0
                    ScStock.ProgressRing {
                        anchors.fill: parent; visible: parent.share > 0
                        progress: parent.share
                        backgroundColor: Style.surface03Color; ringColor: Style.font02Color; strokeWidth: 2
                    }
                    ScStock.ProgressRing {
                        id: scTurning
                        anchors.fill: parent; visible: !(parent.share > 0)
                        progress: 0.25
                        backgroundColor: Style.surface03Color; ringColor: Style.font02Color; strokeWidth: 2
                        RotationAnimator on rotation { running: scTurning.visible; from: 0; to: 360; duration: 1000; loops: Animation.Infinite }
                    }
                }
"""


# #201: lane 2 of the Paired Player view while no other player is there. The stock
# lane stays (an empty deck); this only says why. Not reparented: the stock lane is a
# plain item, and the label goes when the lane does.
PAIRED_EMPTY_LABEL = """
    Rectangle {
        objectName: "EngineX_PairedEmpty"
        visible: typeof root !== "undefined" && !!root && root.scPairedEmpty > 0 && root.scPairedEmpty === scDisplay.deck
        anchors.centerIn: parent
        z: 10
        width: scPairedEmptyText.implicitWidth + 24
        height: scPairedEmptyText.implicitHeight + 12
        radius: 4
        color: "#d0000000"
        Text {
            id: scPairedEmptyText
            anchors.centerIn: parent
            textFormat: Text.PlainText
            color: "#dddddd"
            font.pixelSize: 18
            text: "No paired player"
        }
    }
"""


def shadow_layer(text: str, kind: str, ring: bool = False) -> str:
    """Keep visual items inside the stock stacking context, outside Row/ColumnLayouts.

    ring: this QRC ships the stock ProgressRing (the 5.4.0 base does)."""
    # Stock roots request QtQuick 2.0/2.1; Matrix4x4 and Binding.restoreMode
    # need the newer revisions available in both supported Engine Qt builds.
    ring = ring and kind == "waveform"
    text = re.sub(r"(?m)^import QtQuick(?: \d+\.\d+)?\s*$", "import QtQuick 2.15\nimport Embedded as EngineXEmbedded" + ("\nimport EngineOS.UI.Controls 1.0 as ScStock" if ring else ""), text)
    text = re.sub(r"(?m)^import QtQuick.Layouts(?: \d+\.\d+)?[ \t]*$", "import QtQuick.Layouts 1.15", text)
    if not re.search(r"(?m)^import QtQuick.Layouts(?: \d+\.\d+)?[ \t]*$", text):
        text = "import QtQuick.Layouts 1.15\n" + text
    root_object = re.search(r"(?m)^[A-Za-z_]\w*(?:\.\w+)*\s*\{", text)
    if root_object is None:
        raise ValueError("shadow display target has no QML root object")
    owner = re.search(r"(?m)^(?:    |\t)id:\s*([A-Za-z_]\w*)\s*$", text)
    if owner:
        owner_id = owner.group(1)
    else:
        owner_id = "scStockShadowHost"
        pos = root_object.end()
        text = text[:pos] + "\n    id: " + owner_id + "\n" + text[pos:]
    end = text.rfind("}")
    if end < 0:
        raise ValueError("shadow display target has no QML root")
    palette = []
    for band, prop in (("Low", "lowColor"), ("Mid", "midColor"), ("High", "highColor")):
        stock = f"waveform{band}{'Fade' if kind == 'waveform' else ''}Color"
        colors = BAND_FADE if kind == "waveform" else BAND_COLORS
        fallback = f'(rgb ? "{RGB_COLORS[band]}" : {three_band(stock, band, colors)})'
        # 3-band lanes take the stock main colours. height*Color is the Fade set there
        # (45-60 % alpha): drawn alone, the whole lane looked greyed out and translucent.
        value = f'(!rgb && typeof owner.color{band}Color !== "undefined" ? owner.color{band}Color : typeof owner.height{band}Color !== "undefined" ? owner.height{band}Color : {fallback})' if kind == "waveform" else fallback
        if kind not in ("waveform", "overview"):
            value = '"#000000"'
        palette.append(f"readonly property color {prop}: {value}")
        past = three_band(f"waveform{band}PastColor", band, BAND_PAST) if kind in ("waveform", "overview") else '"#000000"'
        palette.append(f"readonly property color past{band}Color: {past}")
    # The stock overview RGB QSB hardcodes these same WaveFormItem defaults.
    for prop, native, default in (("saturation", "saturationRgbWave", 1.612), ("brightAmp", "brightAmpFactorRgbWave", 0.473), ("brightGain", "brightGainRgbWave", 2.405), ("brightFloor", "brightFloorRgbWave", 0.197)):
        value = f'(typeof owner.{native} !== "undefined" ? owner.{native} : {default})' if kind == "waveform" else str(default)
        palette.append(f"readonly property real {prop}: {value}")
    busy = SHADOW_BUSY.lstrip("\n").replace("@RING@", SHADOW_RING.lstrip("\n") if ring else "") if kind == "waveform" else ""
    icons = "Skins/UIKit/Icons"
    raw_layer = SHADOW_LAYER
    if kind in ("waveform", "overview"):
        h_start = raw_layer.index("        Loader {\n            id: scHeaderLoader\n            active: scDisplay.live && !scDisplay.graphical\n")
        h_end = raw_layer.index("@BUSY@")
        raw_layer = raw_layer[:h_start] + raw_layer[h_end:]
    layer = raw_layer.replace("@BUSY@", busy).replace("@KIND@", kind).replace("@OWNER@", owner_id).replace("@PALETTE@", "\n        ".join(palette)).replace("@ICONS@", icons).replace("@RGB_SCALE@", str(OVERVIEW_Y_SCALE_RGB)).replace("@BANDS_SCALE@", str(OVERVIEW_Y_SCALE_BANDS))
    if kind == "waveform":
        layer += PAIRED_EMPTY_LABEL
    return text[:end] + layer + text[end:]


def shadow_targets(qrc: Path):
    """Stock visual roots; only patch files actually shipped by this QRC."""
    v = ROOT + "Views/"
    composite = "Skins/EngineOS/UI/CompositeControls/"
    targets = {
        v + "Common/Waveform/Waveform.qml": "waveform",
        v + "Common/WaveformOverview/WaveformOverview.qml": "overview",
        composite + "DeckTrackData/GroupedMiniDeckTrackDataContent.qml": "track",
        composite + "DeckTrackData/GroupedMainDeckTrackDataContent.qml": "track",
        composite + "DeckTrackData/SplitMiniDeckTrackDataContent.qml": "track",
        composite + "DeckTrackData/SplitMainDeckTrackDataContent.qml": "track",
        composite + "DeckTrackData/DeckTrackDataContent.qml": "track",
        composite + "DeckPerformanceData/DeckPerformanceDataContent.qml": "performance",
        composite + "DeckPerformanceData/PortraitDeckPerformanceDataContent.qml": "performance",
    }
    return {rel: kind for rel, kind in targets.items() if (qrc / rel).is_file()}


def cue_capsule(ind: str, deck_expr: str, h: int, px: int, compact: bool = False, lead_sep: bool = True, fill_width: bool = False) -> str:
    """Bound the countdown after LEAD; only its cue name may elide."""
    sizing = ("    Layout.fillWidth: true\n    Layout.minimumWidth: 50\n    Layout.preferredWidth: 100"
              if fill_width else
              "    Layout.minimumWidth: 112\n    Layout.preferredWidth: 112\n    Layout.maximumWidth: 112")
    q = f"""Item {{
    // Reserve the Cue slot even without a cue: LEAD never changes width.
    Layout.alignment: Qt.AlignVCenter
    Layout.preferredHeight: 22
{sizing}
    Layout.leftMargin: 3
    Layout.rightMargin: 2
    clip: true
    Row {{
        id: cueCap
        objectName: "EngineX_CueCountdown"
        anchors.fill: parent
        // A capsule that is not on screen is not bound to the count. parent.visible is the effective visibility, and stock 5.3.0 takes
        // these rows off screen by visible (the deck, the performance view under the browser, the deck states) or does not create
        // them (a Loader per layout); its one fade, the row under the download cover, hides the row's Loader (DeckPerformanceData.qml).
        readonly property var info: parent.visible && typeof root !== "undefined" && root && root.scCueCountdown && root.scNextCueInfo ? root.scNextCueInfo({deck_expr}, root.scCueTickFor({deck_expr})) : null
        visible: info !== null && root.scCueCountdown
        spacing: 4
{'        Rectangle { width: 1; height: 18; anchors.verticalCenter: parent.verticalCenter; color: Style.surface03Color }' if lead_sep else ''}
        Rectangle {{ width: 3; height: 14; radius: 1; anchors.verticalCenter: parent.verticalCenter; color: cueCap.info ? cueCap.info.color : "transparent" }}
        Text {{ width: Math.max(0, Math.min(Math.ceil(implicitWidth) + 1, parent.width - Math.ceil(cueCountText.implicitWidth) - 11)); anchors.verticalCenter: parent.verticalCenter; elide: Text.ElideRight; font: Style.fontH3; color: Style.font01Color; visible: text !== "" && parent.width - Math.ceil(cueCountText.implicitWidth) >= 24; text: cueCap.info ? cueCap.info.label : "" }}
        Text {{ id: cueCountText; anchors.verticalCenter: parent.verticalCenter; font: Style.fontH3; color: cueCap.info && cueCap.info.urgent ? "#ff9f1c" : Style.font02Color; text: cueCap.info ? cueCap.info.text : "" }}
    }}
}}
"""
    return "".join(ind + l + "\n" if l else "\n" for l in q.splitlines())


def art_retry(ind, deck, path, image):
    """Keep retry state and its Timer on the Image, outside PropertyChanges."""
    lines = [
        "property int scArtTick: 0",
        "Timer {",
        "    interval: 500; repeat: true",
        f"    running: {image}.visible && {GUARD} && root.scDeckArtPending({deck}, {path}, {image}.source)",
        f"    onTriggered: {image}.scArtTick = ({image}.scArtTick + 1) & 0xffff",
        "}",
    ]
    return "".join(ind + line + "\n" for line in lines)


# Multi-service Offline Library overlay injected into BrowseView.qml.
# Activates ONLY when currentCollectionCategory === CollectionCategoryOfflineLibrary
# (and not switched to stock TIDAL Offline Library), works 100% offline with zero
# background polling, and loads cached tracks directly from /data/enginex/Stream/
# via AddToDatabaseAndLoadToDeck%1.
OFFLINE_LIBRARY_OVERLAY = r"""
    readonly property bool scOfflineAvailable: typeof CollectionCategoryOfflineLibrary !== "undefined"
    property bool scOfflineStockTidal: false
    readonly property bool scOfflineInCategory: scOfflineAvailable &&
        browseView.currentCollectionCategory === CollectionCategoryOfflineLibrary
    readonly property bool scOfflineActive: scOfflineInCategory &&
        !scOfflineStockTidal &&
        !(typeof root !== "undefined" && root && root.scOff && root.scOff("gateway"))

    property var scOfflineServices: []
    property var scOfflineTracks: []
    property string scOfflineSelectedService: ""
    property string scOfflineSelectedPlaylist: ""
    property string scOfflineSelectedPlaylistName: ""
    property int scOfflineTotalTracks: 0
    property real scOfflineTotalBytes: 0
    property bool scOfflineLoading: false
    property string scOfflineError: ""
    property string scOfflineToast: ""
    property string scOfflineConfirmRemoveKey: ""
    property bool scOfflineConfirmClearAll: false
    property var scOfflineOverviewXhr: null
    property var scOfflineTracksXhr: null
    property var scOfflinePrepareXhr: null

    function scOfflineAbortAll() {
        const ox = scOfflineOverviewXhr
        scOfflineOverviewXhr = null
        if (ox && ox.readyState > 0 && ox.readyState < 4) {
            try { ox.abort() } catch (e) {}
        }
        const tx = scOfflineTracksXhr
        scOfflineTracksXhr = null
        if (tx && tx.readyState > 0 && tx.readyState < 4) {
            try { tx.abort() } catch (e) {}
        }
        const px = scOfflinePrepareXhr
        scOfflinePrepareXhr = null
        if (px && px.readyState > 0 && px.readyState < 4) {
            try { px.abort() } catch (e) {}
        }
        scOfflineLoading = false
    }

    function scOfflineFormatBytes(bytes) {
        const b = Number(bytes || 0)
        if (b >= 1073741824) return (b / 1073741824).toFixed(1) + " GB"
        if (b >= 1048576) return Math.round(b / 1048576) + " MB"
        if (b >= 1024) return Math.round(b / 1024) + " KB"
        return b + " B"
    }

    function scOfflineFormatDuration(sec) {
        const s = Math.max(0, Math.floor(Number(sec || 0)))
        if (s <= 0) return ""
        const m = Math.floor(s / 60)
        const r = s % 60
        return m + ":" + (r < 10 ? "0" + r : "" + r)
    }

    function scOfflineDeckLabel(deck, compact) {
        if (compact) return "D" + deck
        if (typeof root === "undefined" || !root || !root.scT) return "Deck " + deck
        if (deck === 1) return root.scT("Deck 1")
        if (deck === 2) return root.scT("Deck 2")
        if (deck === 3) return root.scT("Deck 3")
        if (deck === 4) return root.scT("Deck 4")
        return "Deck " + deck
    }

    function scOfflineServiceDisplayName(svc) {
        if (!svc) return ""
        if (svc.id === "netease" && typeof root !== "undefined" && root && root.scT) {
            return root.scT("NetEase Cloud Music")
        }
        return svc.name || svc.id || ""
    }

    function scOfflineCurrentServiceObj() {
        for (let i = 0; i < scOfflineServices.length; i++) {
            if (scOfflineServices[i].id === scOfflineSelectedService) return scOfflineServices[i]
        }
        return null
    }

    function scOfflineShowToast(msg) {
        scOfflineToast = msg
        scOfflineToastTimer.restart()
    }

    function scOfflineDispatchDeckLoad(deck, trackPath) {
        if (!trackPath || !deck) return
        const prop = Planck.getProperty("/Client/Librarian/AddToDatabaseAndLoadToDeck%1".arg(deck))
        if (!prop || !prop.translator) return
        prop.translator.url = "file://" + String(trackPath).split("/").map(encodeURIComponent).join("/")
        const msg = (typeof root !== "undefined" && root && root.scT)
            ? root.scT("Loaded to Deck %1").arg(deck)
            : ("Loaded to Deck " + deck)
        scOfflineShowToast(msg)
    }

    function scOfflineLoadToDeck(deck, track) {
        const trackPath = (track && typeof track === "object") ? (track.path || "") : String(track || "")
        if (!trackPath || !deck || !scOfflineActive) return
        const serviceId = (track && typeof track === "object")
            ? (track.service || scOfflineSelectedService || "")
            : (scOfflineSelectedService || "")
        const trackId = (track && typeof track === "object") ? (track.id || "") : ""
        const prev = scOfflinePrepareXhr
        scOfflinePrepareXhr = null
        if (prev && prev.readyState > 0 && prev.readyState < 4) {
            try { prev.abort() } catch (e) {}
        }
        const x = new XMLHttpRequest()
        scOfflinePrepareXhr = x
        x.open("POST", "http://127.0.0.1:8080/v1/enginex/offline/prepare")
        x.setRequestHeader("Content-Type", "application/json")
        x.onreadystatechange = function() {
            if (x.readyState !== 4 || !scOfflineActive || scOfflinePrepareXhr !== x) return
            scOfflinePrepareXhr = null
            let loadPath = trackPath
            if (x.status === 200) {
                try {
                    const data = JSON.parse(x.responseText)
                    if (data && data.path) loadPath = String(data.path)
                } catch (e) {}
            }
            scOfflineDispatchDeckLoad(deck, loadPath)
        }
        try {
            x.send(JSON.stringify({ service: serviceId, id: trackId, path: trackPath }))
        } catch (e) {
            if (scOfflinePrepareXhr === x) scOfflinePrepareXhr = null
            scOfflineDispatchDeckLoad(deck, trackPath)
        }
    }

    function scOfflineFetchTracks(serviceId, playlistId) {
        if (!scOfflineActive) return
        if (!serviceId) {
            scOfflineTracks = []
            scOfflineLoading = false
            return
        }
        const prev = scOfflineTracksXhr
        scOfflineTracksXhr = null
        if (prev && prev.readyState > 0 && prev.readyState < 4) {
            try { prev.abort() } catch (e) {}
        }
        scOfflineLoading = true
        scOfflineError = ""
        let url = "http://127.0.0.1:8080/v1/enginex/offline/tracks?service=" + encodeURIComponent(serviceId)
        if (playlistId) url += "&playlist=" + encodeURIComponent(playlistId)
        const x = new XMLHttpRequest()
        scOfflineTracksXhr = x
        x.open("GET", url)
        x.onreadystatechange = function() {
            if (x.readyState !== 4 || !scOfflineActive || scOfflineTracksXhr !== x) return
            scOfflineTracksXhr = null
            scOfflineLoading = false
            if (x.status !== 200) {
                scOfflineTracks = []
                scOfflineError = (typeof root !== "undefined" && root && root.scT)
                    ? root.scT("Offline cache unavailable")
                    : "Offline cache unavailable"
                return
            }
            try {
                const data = JSON.parse(x.responseText)
                scOfflineTracks = data.tracks || []
            } catch (e) {
                scOfflineTracks = []
            }
        }
        x.send()
    }

    function scOfflineRefresh() {
        if (!scOfflineActive) return
        scOfflineAbortAll()
        scOfflineLoading = true
        scOfflineError = ""
        scOfflineConfirmRemoveKey = ""
        scOfflineConfirmClearAll = false
        const x = new XMLHttpRequest()
        scOfflineOverviewXhr = x
        x.open("GET", "http://127.0.0.1:8080/v1/enginex/offline")
        x.onreadystatechange = function() {
            if (x.readyState !== 4 || !scOfflineActive || scOfflineOverviewXhr !== x) return
            scOfflineOverviewXhr = null
            if (x.status !== 200) {
                scOfflineLoading = false
                scOfflineServices = []
                scOfflineTracks = []
                scOfflineError = (typeof root !== "undefined" && root && root.scT)
                    ? root.scT("Offline cache unavailable")
                    : "Offline cache unavailable"
                return
            }
            try {
                const data = JSON.parse(x.responseText)
                const svcs = data.services || []
                scOfflineServices = svcs
                scOfflineTotalTracks = Number(data.totalTracks || 0)
                scOfflineTotalBytes = Number(data.totalBytes || 0)
                let chosen = scOfflineSelectedService
                let exists = false
                for (let i = 0; i < svcs.length; i++) {
                    if (svcs[i].id === chosen) { exists = true; break }
                }
                if (!exists) {
                    chosen = ""
                    for (let i = 0; i < svcs.length; i++) {
                        if ((svcs[i].trackCount || 0) > 0) { chosen = svcs[i].id; break }
                    }
                    if (!chosen && svcs.length > 0) chosen = svcs[0].id
                    scOfflineSelectedService = chosen
                    scOfflineSelectedPlaylist = ""
                    scOfflineSelectedPlaylistName = ""
                }
                scOfflineFetchTracks(scOfflineSelectedService, scOfflineSelectedPlaylist)
            } catch (e) {
                scOfflineLoading = false
                scOfflineError = (typeof root !== "undefined" && root && root.scT)
                    ? root.scT("Offline cache unavailable")
                    : "Offline cache unavailable"
            }
        }
        x.send()
    }

    function scOfflineRemoveTrack(serviceId, trackId, trackPath) {
        const key = serviceId + ":" + trackId
        if (scOfflineConfirmRemoveKey !== key) {
            scOfflineConfirmRemoveKey = key
            scOfflineConfirmClearAll = false
            scOfflineConfirmTimer.restart()
            return
        }
        scOfflineConfirmRemoveKey = ""
        const x = new XMLHttpRequest()
        x.open("POST", "http://127.0.0.1:8080/v1/enginex/offline/remove")
        x.setRequestHeader("Content-Type", "application/json")
        x.onreadystatechange = function() {
            if (x.readyState === 4 && scOfflineActive) scOfflineRefresh()
        }
        x.send(JSON.stringify({ service: serviceId, id: trackId, path: trackPath }))
    }

    function scOfflineClearService(serviceId) {
        if (!serviceId) return
        if (!scOfflineConfirmClearAll) {
            scOfflineConfirmClearAll = true
            scOfflineConfirmRemoveKey = ""
            scOfflineConfirmTimer.restart()
            return
        }
        scOfflineConfirmClearAll = false
        const x = new XMLHttpRequest()
        x.open("POST", "http://127.0.0.1:8080/v1/enginex/offline/remove")
        x.setRequestHeader("Content-Type", "application/json")
        x.onreadystatechange = function() {
            if (x.readyState === 4 && scOfflineActive) {
                scOfflineSelectedPlaylist = ""
                scOfflineSelectedPlaylistName = ""
                scOfflineRefresh()
            }
        }
        x.send(JSON.stringify({ service: serviceId, all: true }))
    }

    onScOfflineInCategoryChanged: {
        if (!scOfflineInCategory) {
            scOfflineStockTidal = false
            scOfflineAbortAll()
            scOfflineConfirmRemoveKey = ""
            scOfflineConfirmClearAll = false
        }
    }

    onScOfflineActiveChanged: {
        if (scOfflineActive) {
            scOfflineRefresh()
        } else {
            scOfflineAbortAll()
        }
    }

    Component.onCompleted: {
        if (scOfflineActive) scOfflineRefresh()
    }

    Timer {
        id: scOfflineToastTimer
        interval: 2200
        repeat: false
        onTriggered: browseView.scOfflineToast = ""
    }

    Timer {
        id: scOfflineConfirmTimer
        interval: 4000
        repeat: false
        onTriggered: {
            browseView.scOfflineConfirmRemoveKey = ""
            browseView.scOfflineConfirmClearAll = false
        }
    }

    // Floating return button when browsing stock Engine TIDAL Offline Library.
    Rectangle {
        id: scOfflineReturnButton
        objectName: "EngineX_OfflineReturnButton"
        visible: browseView.scOfflineInCategory && browseView.scOfflineStockTidal &&
            !(typeof root !== "undefined" && root && root.scOff && root.scOff("gateway"))
        enabled: visible
        z: 25
        anchors {
            top: parent.top
            right: parent.right
            topMargin: 10
            rightMargin: 14
        }
        height: 40
        width: scOfflineReturnLabel.implicitWidth + 28
        radius: 10
        color: scOfflineReturnArea.pressed ? Style.focus02Color : Style.surface02Color
        border.color: Style.focus02Color
        border.width: 1

        Text {
            id: scOfflineReturnLabel
            anchors.centerIn: parent
            text: (typeof root !== "undefined" && root && root.scT)
                ? root.scT("Back to EngineX Offline")
                : "Back to EngineX Offline"
            color: Style.font02Color
            font: Style.fontH3
        }

        MouseArea {
            id: scOfflineReturnArea
            anchors.fill: parent
            onClicked: browseView.scOfflineStockTidal = false
        }
    }

    // EngineX Multi-Service Offline Library Browser overlay.
    Rectangle {
        id: scOfflineOverlay
        objectName: "EngineX_OfflineLibraryOverlay"
        anchors.fill: parent
        z: 20
        color: Style.surface01Color
        visible: browseView.scOfflineActive
        enabled: visible

        MouseArea {
            anchors.fill: parent
        }

        Row {
            anchors.fill: parent
            spacing: 2

            // Left column: EngineX Streaming Services & Offline Playlists.
            Rectangle {
                id: scOfflineLeftPane
                objectName: "EngineX_OfflineServicesPane"
                width: Math.max(240, Math.min(340, Math.round(parent.width * 0.30)))
                height: parent.height
                color: Style.surface02Color

                Column {
                    anchors.fill: parent

                    // Left header bar
                    Rectangle {
                        width: parent.width
                        height: 56
                        color: Style.surface01Color

                        Row {
                            anchors {
                                fill: parent
                                leftMargin: 14
                                rightMargin: 10
                            }
                            spacing: 8

                            Column {
                                width: parent.width - scOfflineRefreshBtn.width - 8
                                anchors.verticalCenter: parent.verticalCenter

                                Text {
                                    width: parent.width
                                    text: (typeof root !== "undefined" && root && root.scT)
                                        ? root.scT("Offline Library")
                                        : "Offline Library"
                                    color: Style.font02Color
                                    font: Style.fontH2
                                    elide: Text.ElideRight
                                }
                                Text {
                                    width: parent.width
                                    text: browseView.scOfflineTotalTracks + " · " + browseView.scOfflineFormatBytes(browseView.scOfflineTotalBytes)
                                    color: Style.font01Color
                                    font: Style.fontH4
                                    elide: Text.ElideRight
                                }
                            }

                            Rectangle {
                                id: scOfflineRefreshBtn
                                objectName: "EngineX_OfflineRefreshButton"
                                anchors.verticalCenter: parent.verticalCenter
                                width: scOfflineRefreshTxt.implicitWidth + 20
                                height: 34
                                radius: 8
                                color: scOfflineRefreshArea.pressed ? Style.focus02Color : Style.surface03Color

                                Text {
                                    id: scOfflineRefreshTxt
                                    anchors.centerIn: parent
                                    text: (typeof root !== "undefined" && root && root.scT)
                                        ? root.scT("Refresh")
                                        : "Refresh"
                                    color: Style.font02Color
                                    font: Style.fontH4
                                }

                                MouseArea {
                                    id: scOfflineRefreshArea
                                    anchors.fill: parent
                                    onClicked: browseView.scOfflineRefresh()
                                }
                            }
                        }
                    }

                    // Service & playlist list
                    ListView {
                        id: scOfflineServiceList
                        objectName: "EngineX_OfflineServiceList"
                        width: parent.width
                        height: parent.height - 56 - (scOfflineStockTidalRow.visible ? scOfflineStockTidalRow.height + 2 : 0)
                        clip: true
                        spacing: 2
                        model: browseView.scOfflineServices

                        delegate: Column {
                            id: scSvcCol
                            width: scOfflineServiceList.width
                            spacing: 2
                            readonly property var svcItem: modelData
                            readonly property bool isSel: browseView.scOfflineSelectedService === svcItem.id
                            readonly property var svcPlaylists: svcItem.playlists || []

                            Rectangle {
                                width: parent.width
                                height: 56
                                color: isSel && browseView.scOfflineSelectedPlaylist === ""
                                    ? Style.focus02Color
                                    : (svcArea.pressed ? Style.focus01Color : Style.surface01Color)

                                Row {
                                    anchors {
                                        fill: parent
                                        leftMargin: 12
                                        rightMargin: 12
                                    }
                                    spacing: 10

                                    Image {
                                        anchors.verticalCenter: parent.verticalCenter
                                        width: 30
                                        height: 30
                                        smooth: true
                                        fillMode: Image.PreserveAspectFit
                                        source: (typeof root !== "undefined" && root && root.scIcon) ? root.scIcon(modelData.id) : ""
                                    }

                                    Text {
                                        anchors.verticalCenter: parent.verticalCenter
                                        width: parent.width - 30 - scCountBadge.width - 20
                                        text: browseView.scOfflineServiceDisplayName(modelData)
                                        color: Style.font02Color
                                        font: Style.fontH2
                                        elide: Text.ElideRight
                                    }

                                    Rectangle {
                                        id: scCountBadge
                                        anchors.verticalCenter: parent.verticalCenter
                                        width: Math.max(30, scCountTxt.implicitWidth + 14)
                                        height: 24
                                        radius: 12
                                        color: isSel ? Style.surface01Color : Style.surface03Color

                                        Text {
                                            id: scCountTxt
                                            anchors.centerIn: parent
                                            text: String(modelData.trackCount || 0)
                                            color: (modelData.trackCount || 0) > 0 ? Style.font02Color : Style.font01Color
                                            font: Style.fontH4
                                        }
                                    }
                                }

                                MouseArea {
                                    id: svcArea
                                    anchors.fill: parent
                                    onClicked: {
                                        browseView.scOfflineSelectedService = modelData.id
                                        browseView.scOfflineSelectedPlaylist = ""
                                        browseView.scOfflineSelectedPlaylistName = ""
                                        browseView.scOfflineConfirmRemoveKey = ""
                                        browseView.scOfflineConfirmClearAll = false
                                        browseView.scOfflineFetchTracks(modelData.id, "")
                                    }
                                }
                            }

                            // Offline playlist sub-items when selected service has offline playlists.
                            Column {
                                width: parent.width
                                visible: isSel && svcPlaylists.length > 0
                                spacing: 1

                                Rectangle {
                                    width: parent.width
                                    height: 40
                                    color: browseView.scOfflineSelectedPlaylist === "" ? Style.focus01Color : Style.surface02Color

                                    Text {
                                        anchors {
                                            verticalCenter: parent.verticalCenter
                                            left: parent.left
                                            right: parent.right
                                            leftMargin: 36
                                            rightMargin: 12
                                        }
                                        text: (typeof root !== "undefined" && root && root.scT)
                                            ? root.scT("All Cached Tracks")
                                            : "All Cached Tracks"
                                        color: Style.font02Color
                                        font: Style.fontH4
                                        elide: Text.ElideRight
                                    }

                                    MouseArea {
                                        anchors.fill: parent
                                        onClicked: {
                                            browseView.scOfflineSelectedPlaylist = ""
                                            browseView.scOfflineSelectedPlaylistName = ""
                                            browseView.scOfflineFetchTracks(modelData.id, "")
                                        }
                                    }
                                }

                                Repeater {
                                    model: svcPlaylists

                                    Rectangle {
                                        width: scOfflineServiceList.width
                                        height: 40
                                        color: browseView.scOfflineSelectedPlaylist === modelData.id ? Style.focus01Color : Style.surface02Color

                                        Row {
                                            anchors {
                                                fill: parent
                                                leftMargin: 36
                                                rightMargin: 12
                                            }
                                            spacing: 6

                                            Text {
                                                anchors.verticalCenter: parent.verticalCenter
                                                width: parent.width - scPlCountTxt.implicitWidth - 8
                                                text: modelData.name || modelData.id
                                                color: Style.font02Color
                                                font: Style.fontH4
                                                elide: Text.ElideRight
                                            }

                                            Text {
                                                id: scPlCountTxt
                                                anchors.verticalCenter: parent.verticalCenter
                                                text: modelData.downloading
                                                    ? ((typeof root !== "undefined" && root && root.scT) ? root.scT("Downloading…") : "Downloading…")
                                                    : ((modelData.cachedCount || 0) + "/" + (modelData.trackCount || 0))
                                                color: Style.font01Color
                                                font: Style.fontH5
                                            }
                                        }

                                        MouseArea {
                                            anchors.fill: parent
                                            onClicked: {
                                                browseView.scOfflineSelectedService = scSvcCol.svcItem.id
                                                browseView.scOfflineSelectedPlaylist = modelData.id
                                                browseView.scOfflineSelectedPlaylistName = modelData.name || modelData.id
                                                browseView.scOfflineFetchTracks(scSvcCol.svcItem.id, modelData.id)
                                            }
                                        }
                                    }
                                }
                            }
                        }
                    }

                    // Stock Engine TIDAL Offline Library switcher when real TIDAL is signed in.
                    Rectangle {
                        id: scOfflineStockTidalRow
                        objectName: "EngineX_OfflineStockTidalButton"
                        width: parent.width
                        height: 54
                        visible: typeof root !== "undefined" && root && !!root.scTidalLoggedIn
                        color: scOfflineTidalArea.pressed ? Style.focus02Color : Style.surface01Color

                        Row {
                            anchors {
                                fill: parent
                                leftMargin: 12
                                rightMargin: 12
                            }
                            spacing: 10

                            Image {
                                anchors.verticalCenter: parent.verticalCenter
                                width: 28
                                height: 28
                                smooth: true
                                fillMode: Image.PreserveAspectFit
                                source: (typeof root !== "undefined" && root && root.scIcon) ? root.scIcon("tidal") : ""
                            }

                            Text {
                                anchors.verticalCenter: parent.verticalCenter
                                width: parent.width - 42
                                text: (typeof root !== "undefined" && root && root.scT)
                                    ? root.scT("TIDAL (Engine)")
                                    : "TIDAL (Engine)"
                                color: Style.font02Color
                                font: Style.fontH3
                                elide: Text.ElideRight
                            }
                        }

                        MouseArea {
                            id: scOfflineTidalArea
                            anchors.fill: parent
                            onClicked: browseView.scOfflineStockTidal = true
                        }
                    }
                }
            }

            // Right column: Cached Offline Tracks for selected service / playlist.
            Rectangle {
                id: scOfflineRightPane
                objectName: "EngineX_OfflineTracksPane"
                width: parent.width - scOfflineLeftPane.width - 2
                height: parent.height
                color: Style.surface01Color

                Column {
                    anchors.fill: parent

                    // Right header bar
                    Rectangle {
                        width: parent.width
                        height: 56
                        color: Style.surface02Color

                        Row {
                            anchors {
                                fill: parent
                                leftMargin: 14
                                rightMargin: 12
                            }
                            spacing: 10

                            Image {
                                anchors.verticalCenter: parent.verticalCenter
                                width: 28
                                height: 28
                                smooth: true
                                fillMode: Image.PreserveAspectFit
                                visible: browseView.scOfflineSelectedService !== ""
                                source: browseView.scOfflineSelectedService !== "" && typeof root !== "undefined" && root && root.scIcon
                                    ? root.scIcon(browseView.scOfflineSelectedService)
                                    : ""
                            }

                            Column {
                                anchors.verticalCenter: parent.verticalCenter
                                width: parent.width - 38 - (scOfflineClearBtn.visible ? scOfflineClearBtn.width + 10 : 0) - (scOfflineToastPill.visible ? scOfflineToastPill.width + 10 : 0)

                                Text {
                                    width: parent.width
                                    text: {
                                        const svc = browseView.scOfflineCurrentServiceObj()
                                        const name = browseView.scOfflineServiceDisplayName(svc)
                                        return browseView.scOfflineSelectedPlaylistName
                                            ? (name + " — " + browseView.scOfflineSelectedPlaylistName)
                                            : name
                                    }
                                    color: Style.font02Color
                                    font: Style.fontH2
                                    elide: Text.ElideRight
                                }

                                Text {
                                    width: parent.width
                                    text: {
                                        const svc = browseView.scOfflineCurrentServiceObj()
                                        return browseView.scOfflineTracks.length + (svc ? (" · " + browseView.scOfflineFormatBytes(svc.totalBytes)) : "")
                                    }
                                    color: Style.font01Color
                                    font: Style.fontH4
                                    elide: Text.ElideRight
                                }
                            }

                            Rectangle {
                                id: scOfflineToastPill
                                anchors.verticalCenter: parent.verticalCenter
                                visible: browseView.scOfflineToast !== ""
                                height: 32
                                width: scOfflineToastTxt.implicitWidth + 20
                                radius: 8
                                color: Style.focus02Color

                                Text {
                                    id: scOfflineToastTxt
                                    anchors.centerIn: parent
                                    text: browseView.scOfflineToast
                                    color: Style.font02Color
                                    font: Style.fontH4
                                }
                            }

                            Rectangle {
                                id: scOfflineClearBtn
                                objectName: "EngineX_OfflineClearButton"
                                anchors.verticalCenter: parent.verticalCenter
                                visible: browseView.scOfflineTracks.length > 0 && browseView.scOfflineSelectedPlaylist === ""
                                height: 34
                                width: scOfflineClearTxt.implicitWidth + 20
                                radius: 8
                                color: browseView.scOfflineConfirmClearAll
                                    ? "#b91c1c"
                                    : (scOfflineClearArea.pressed ? Style.focus02Color : Style.surface03Color)

                                Text {
                                    id: scOfflineClearTxt
                                    anchors.centerIn: parent
                                    text: browseView.scOfflineConfirmClearAll
                                        ? ((typeof root !== "undefined" && root && root.scT) ? root.scT("Tap again to remove") : "Tap again to remove")
                                        : ((typeof root !== "undefined" && root && root.scT) ? root.scT("Clear Cache") : "Clear Cache")
                                    color: Style.font02Color
                                    font: Style.fontH4
                                }

                                MouseArea {
                                    id: scOfflineClearArea
                                    anchors.fill: parent
                                    onClicked: browseView.scOfflineClearService(browseView.scOfflineSelectedService)
                                }
                            }
                        }
                    }

                    // Track list & empty/loading states
                    Item {
                        width: parent.width
                        height: parent.height - 56

                        ListView {
                            id: scOfflineTrackList
                            objectName: "EngineX_OfflineTrackList"
                            anchors.fill: parent
                            anchors.margins: 8
                            clip: true
                            spacing: 4
                            visible: !browseView.scOfflineLoading && browseView.scOfflineTracks.length > 0
                            model: browseView.scOfflineTracks

                            delegate: Rectangle {
                                id: scTrackRow
                                width: scOfflineTrackList.width
                                height: 64
                                radius: 8
                                color: scTrackRowArea.pressed ? Style.focus01Color : Style.surface02Color

                                readonly property var trackItem: modelData
                                readonly property var deckIds: (typeof root !== "undefined" && root && root.scDeckList) ? root.scDeckList() : [1, 2]
                                readonly property bool compactDecks: deckIds.length > 2 || width < 560
                                readonly property bool removeArmed: browseView.scOfflineConfirmRemoveKey === (trackItem.service + ":" + trackItem.id)

                                // Row tap loads to first available deck.
                                MouseArea {
                                    id: scTrackRowArea
                                    anchors.fill: parent
                                    onClicked: {
                                        const firstDeck = scTrackRow.deckIds.length > 0 ? scTrackRow.deckIds[0] : 1
                                        browseView.scOfflineLoadToDeck(firstDeck, scTrackRow.trackItem)
                                    }
                                }

                                Row {
                                    anchors {
                                        fill: parent
                                        leftMargin: 10
                                        rightMargin: 8
                                    }
                                    spacing: 10

                                    // Format badge
                                    Rectangle {
                                        anchors.verticalCenter: parent.verticalCenter
                                        width: 48
                                        height: 26
                                        radius: 6
                                        color: Style.surface03Color

                                        Text {
                                            anchors.centerIn: parent
                                            text: modelData.format || "AUDIO"
                                            color: Style.font02Color
                                            font: Style.fontH5
                                        }
                                    }

                                    // Title + metadata line
                                    Column {
                                        anchors.verticalCenter: parent.verticalCenter
                                        width: Math.max(120, parent.width - 48 - scActionRow.width - 20)
                                        spacing: 2

                                        Text {
                                            width: parent.width
                                            text: modelData.title || modelData.id
                                            color: Style.font02Color
                                            font: Style.fontH2
                                            elide: Text.ElideRight
                                        }

                                        Text {
                                            width: parent.width
                                            text: {
                                                const parts = []
                                                if (modelData.artist) parts.push(modelData.artist)
                                                if (modelData.bpm > 0) parts.push(Math.round(modelData.bpm * 10) / 10 + " BPM")
                                                if (modelData.key) parts.push(modelData.key)
                                                const dur = browseView.scOfflineFormatDuration(modelData.duration)
                                                if (dur) parts.push(dur)
                                                return parts.join(" · ")
                                            }
                                            color: Style.font01Color
                                            font: Style.fontH4
                                            elide: Text.ElideRight
                                        }
                                    }

                                    // Dynamic deck load buttons + remove button
                                    Row {
                                        id: scActionRow
                                        anchors.verticalCenter: parent.verticalCenter
                                        spacing: 6

                                        Repeater {
                                            model: deckIds

                                            Rectangle {
                                                height: 38
                                                width: compactDecks ? 42 : 74
                                                radius: 8
                                                color: scDeckBtnArea.pressed ? Style.focus02Color : Style.focus01Color

                                                Text {
                                                    anchors.centerIn: parent
                                                    text: browseView.scOfflineDeckLabel(modelData, compactDecks)
                                                    color: Style.font02Color
                                                    font: Style.fontH4
                                                }

                                                MouseArea {
                                                    id: scDeckBtnArea
                                                    anchors.fill: parent
                                                    onClicked: browseView.scOfflineLoadToDeck(modelData, scTrackRow.trackItem)
                                                }
                                            }
                                        }

                                        Rectangle {
                                            height: 38
                                            width: removeArmed ? Math.max(72, scRemoveTxt.implicitWidth + 16) : 38
                                            radius: 8
                                            color: removeArmed
                                                ? "#b91c1c"
                                                : (scRemoveBtnArea.pressed ? Style.focus02Color : Style.surface03Color)

                                            Text {
                                                id: scRemoveTxt
                                                anchors.centerIn: parent
                                                text: removeArmed
                                                    ? ((typeof root !== "undefined" && root && root.scT) ? root.scT("Confirm") : "Confirm")
                                                    : "×"
                                                color: Style.font02Color
                                                font: removeArmed ? Style.fontH4 : Style.fontH2
                                            }

                                            MouseArea {
                                                id: scRemoveBtnArea
                                                anchors.fill: parent
                                                onClicked: browseView.scOfflineRemoveTrack(scTrackRow.trackItem.service, scTrackRow.trackItem.id, scTrackRow.trackItem.path)
                                            }
                                        }
                                    }
                                }
                            }
                        }

                        // Loading / Error / Empty state message
                        Text {
                            objectName: "EngineX_OfflineEmptyHint"
                            anchors {
                                centerIn: parent
                                leftMargin: 32
                                rightMargin: 32
                            }
                            width: Math.min(parent.width - 64, 520)
                            horizontalAlignment: Text.AlignHCenter
                            wrapMode: Text.WordWrap
                            visible: browseView.scOfflineLoading || browseView.scOfflineTracks.length === 0
                            color: Style.font01Color
                            font: Style.fontH2
                            text: {
                                if (browseView.scOfflineLoading) {
                                    return (typeof root !== "undefined" && root && root.scT) ? root.scT("Loading…") : "Loading…"
                                }
                                if (browseView.scOfflineError !== "") {
                                    return browseView.scOfflineError
                                }
                                return (typeof root !== "undefined" && root && root.scT)
                                    ? root.scT("No cached tracks yet — play or download tracks from this service to listen offline")
                                    : "No cached tracks yet — play or download tracks from this service to listen offline"
                            }
                        }
                    }
                }
            }
        }
    }
"""


MAESTRO_CONTROL_CENTER = r'''    // The Maestro build has its own Mod id; decks that still run it under the shared
    // dmx-studio id keep their tab. The panel loads from whichever one is enabled.
    readonly property var scMaestroModIds: ["maestro-dmx-studio", "dmx-studio"]

    function scUpdateMaestroTab() {
        const request = new XMLHttpRequest()
        request.onreadystatechange = function() {
            if (request.readyState !== XMLHttpRequest.DONE) return
            let modId = ""
            if (request.status === 200) {
                try {
                    const state = JSON.parse(request.responseText)
                    if (!state.safeModeQuarantined) {
                        modId = scMaestroModIds.find(id => state.mods.some(
                            mod => mod.id === id && mod.enabled && mod.valid)) || ""
                    }
                } catch (error) {
                    console.warn("MaestroDMX: invalid mod status", error)
                }
            }
            let index = controlCenter.tabIndex("MaestroDMX")
            if (index >= 0 && controlCenter.views.get(index).modId !== modId) {
                controlCenter.selectTab(ControlCenterTabNameControlCenter)
                const page = controlCenter.views.get(index)
                controlCenter.views.remove(index)
                controlCenter.tabs.remove(index)
                page.destroy()
                index = -1
            }
            if (modId && index < 0) {
                const page = scMaestroPage.createObject(controlCenter.views.contentItem, { modId: modId })
                if (!page) return
                controlCenter.tabs.append({ display: "MaestroDMX" })
                controlCenter.views.append(page)
            }
        }
        request.open("GET", "http://127.0.0.1:8080/v1/enginex/mods")
        request.send()
    }

    Component {
        id: scMaestroPage
        Item {
            property string modId: ""
            Loader {
                id: scMaestroPanel
                anchors.fill: parent
                active: parent.visible && drawer.opened && parent.modId !== ""
                asynchronous: true
                source: parent.modId ? "file:///data/enginex/ui/mods-overlay/EngineXMods/" + parent.modId + "/Panel.qml" : ""
            }
            Label {
                anchors.centerIn: parent
                visible: scMaestroPanel.status === Loader.Error
                text: "MaestroDMX panel could not be loaded."
            }
        }
    }

'''


class PatchDict(dict):
    def __setitem__(self, k, v):
        if k in self:
            old = self[k]
            if not (isinstance(old, list) and isinstance(v, list) and v[:len(old)] == old):
                raise ValueError(f"duplicate patch key: {k}")
        super().__setitem__(k, v)


def edits(dev: bool):
    v = ROOT + "Views/"
    prefs = v + "ControlCenter/Tabs/Preferences/"
    wave = [(f"rgbMode ? Style.waveformRGB{b}Color : Style.waveform{b}FadeColor", f'rgbMode ? "{RGB_COLORS[b]}" : ' + three_band(f"waveform{b}FadeColor", b, BAND_FADE)) for b in BAND_COLORS]
    wave += [(f"color{b}Color: Style.waveform{b}Color", f"color{b}Color: {three_band(f'waveform{b}Color', b)}") for b in BAND_COLORS]
    overview = [(f"rgbMode ? Style.waveformRGB{b}Color : Style.waveform{b}Color", f'rgbMode ? "{RGB_COLORS[b]}" : ' + three_band(f"waveform{b}Color", b)) for b in BAND_COLORS]
    overview += [(f"elapsed{b}Color: Style.waveform{b}PastColor", f'elapsed{b}Color: rgbMode ? "{RGB_PAST[b]}" : ' + three_band(f"waveform{b}PastColor", b, BAND_PAST)) for b in BAND_COLORS]
    deck_overview = list(overview) + [
        # A shadow deck draws its source's slip line: the source's slip timeline in samples, 0 while slip is not active.
        ("    readonly property bool isSlipModeActive: !isRemoteDeck && pSlipActive && pSlipActive.translator\n        ? pSlipActive.translator.value\n        : false\n",
         '    readonly property int scSlip: typeof root !== "undefined" && root && root.scShadowHeadOf ? root.scShadowHeadOf(deckIndex).slip || 0 : 0\n'
         "    readonly property bool isSlipModeActive: scSlip > 0 || (!isRemoteDeck && pSlipActive && pSlipActive.translator\n        ? pSlipActive.translator.value\n        : false)\n"),
        ("    readonly property int slipModePosition: isSlipModeActive && pSlipModePosition",
         "    readonly property int slipModePosition: scSlip > 0 ? scSlip : isSlipModeActive && pSlipModePosition"),
    ]
    main = DEV_HARNESS if dev else ""
    services_main = (SERVICES_MAIN
                     .replace("@TIDAL_OPEN@", TIDAL_OPEN_530)
                     .replace("@STOCK_FADER_REVERSE@", "true")
                     .replace("@TIDAL_SELECT@", TIDAL_SELECT_530)
                     .replace("@TIDAL_PAIRING@", TIDAL_PAIRING_530)
                     .replace("@TIDAL_LOGIN_PENDING@", "\tproperty bool scTidalLoginPending: false")
                     .replace("@SERVER_INPUT@", SERVER_INPUT))
    services = (services_main + FX_CONTROLLER + SETTINGS_COPY_MAIN).replace("@ICONS@", "Skins/UIKit/Icons") \
        .replace("@ART_PLACEHOLDER@", ART_PLACEHOLDER_53) + SMART_SYNC_MAIN
    out = PatchDict({
        # The file name shadows the native SoundSwitch context object.
        prefs + "Entries/SoundSwitch.qml": [(
            "onClicked: pSoundSwitchEnabled.translator.state = !pSoundSwitchEnabled.translator.state",
            '''property bool scLightingChoice: false
        function scSaveLighting(retry) {
            const next = scLightingChoice
            const req = new XMLHttpRequest()
            req.onreadystatechange = function() {
                if (req.readyState !== 4 || next !== scLightingChoice) return
                if (req.status !== 200 && !retry) scLightingRetry.restart()
            }
            req.open("POST", "http://127.0.0.1:8080/v1/enginex/ui?engineLighting=" + (next ? "1" : "0"))
            req.send()
        }
        Timer { id: scLightingRetry; interval: 1500; onTriggered: scSaveLighting(true) }
        onClicked: {
            const next = !pSoundSwitchEnabled.translator.state
            pSoundSwitchEnabled.translator.state = next
            const SoundSwitch = root.scLightingBackend
            if (!next && typeof SoundSwitch !== "undefined" && SoundSwitch && typeof SoundSwitch.stopBackend === "function")
                SoundSwitch.stopBackend()
            scLightingRetry.stop()
            scLightingChoice = next
            scSaveLighting(false)
        }''')],
        # The flag is still cleared, which is what pressing "Ok" would do.
        ROOT + "Items/MessageBoxes/ImproperDeviceEjectMessageBox.qml": [(
            "      let messageObject = {", "      Planck.librarianController.deviceEjectedImproperly = false\n      return\n      let messageObject = {")],
        # The hook already admits every filesystem type (0x1897dcc / 0x1a28e04), yet an
        # exFAT card still got "reformat the drive to exFAT or FAT32" (#48), likely for
        # a partition with no filesystem (EFI, hidden) next to the one that mounted.
        # Nothing here can repair a drive; one that does not mount stays off the list.
        ROOT + "Items/MessageBoxes/UnsupportedStorageDeviceDetectedMessageBox.qml": [(
            "function onUnsupportedStorageDeviceDetected(name) {\n", "function onUnsupportedStorageDeviceDetected(name) {\n			return\n")],
        ROOT + "EmbeddedMain.qml": [
            # Stock EmbeddedTextInputLayout inside a Popup for WebDAV and NAS servers typed on the
            # deck; qualified, so no stock name changes meaning.
            *([('import "Items/Base"\n', 'import "Items/Base"\nimport "Items/EmbeddedTextInput" as ScInput\n'),
               ('    readonly property bool messageBoxOpen: root.foreground.children.some(child => child instanceof DialogBase)\n',
                '    readonly property bool messageBoxOpen: root.foreground.children.some(child => child instanceof DialogBase) || root.scLogin !== "" || root.scServerTyping || root.scServerDlgs.length > 0\n'),
               ('    function destroyForegroundChildren() {\n',
                '    function destroyForegroundChildren() {\n        const dlgs = root.scServerDlgs.slice()\n        for (let j = 0; j < dlgs.length; ++j) { const d = dlgs[j]; if (d) { if (d.close) d.close(); if (d.destroy) d.destroy() } }\n        root.scServerStop()\n        root.scLogin = ""\n        root.scLoginOpen = ""\n'),
               ('    readonly property bool foregroundHasChildren: foreground.children.length > 0\n',
                '    readonly property bool foregroundHasChildren: foreground.children.length > 0 || root.scLogin !== "" || root.scServerTyping || root.scServerDlgs.length > 0\n')]),
            # The actual main view has finished loading and the stock splash has
            # disappeared. Do not equate resource registration with UI readiness.
            ('objectName: "SplashScreenLoader"', 'objectName: "SplashScreenLoader"' + BOOT_READY),
            (f"	Connections {{\n		target: planckQuickView\n", services + main + ZOOM_PROP + "\n	Rectangle { anchors.fill: parent; z: -1000; color: \"#000000\" } // UI Scale: no window colour round the edges\n" + f"\n	Connections {{\n		target: planckQuickView\n"),
            # The overlay (Control Center, popups) fills uiContainer's unscaled box: scale it
            # the same way about the same centre, or its top bar sits above the screen.
            ("		Overlay.overlay.anchors.fill = uiContainer\n",
             "		Overlay.overlay.anchors.fill = uiContainer\n		Overlay.overlay.scale = Qt.binding(function() { return uiContainer.scale })\n"),
            ("		id: uiContainer\n", "		id: uiContainer\n" + (LOGIN_POPUP_OPEN_530 + LOGIN_DIALOG.replace("@LOGIN_LAYER@", LOGIN_LAYER_530) + LOGIN_POPUP_CLOSE_530) + USB_PREPARING_BANNER),
            # UI Scale: QT_SCALE_FACTOR leaves a black band under EGLFS (nativeScreenSize and
            # defaultScreenSize drift apart), so scale uiContainer itself: it is centred in its
            # parent and scales about its centre, so width*scale stays the screen size and
            # everything under it (main view, Source, Control Center, Settings) scales together.
            (f"		width: planckQuickView.defaultScreenSize.width\n		height: planckQuickView.defaultScreenSize.height\n		anchors.centerIn: parent\n",
             f"		width: planckQuickView.defaultScreenSize.width * 100 / (root.scUIScale || 100)\n"
             f"		height: planckQuickView.defaultScreenSize.height * 100 / (root.scUIScale || 100)\n"
             "		scale: (root.scUIScale || 100) / 100\n"
             "		anchors.centerIn: parent\n"),
            # #175: the shutdown overlay must cover the enlarged logical canvas too.
            (f"\t\t\tparent: Overlay.overlay ? Overlay.overlay : uiContainer\n"
             f"\t\t\twidth: planckQuickView.defaultScreenSize.width\n"
             f"\t\t\theight: planckQuickView.defaultScreenSize.height\n",
             "\t\t\tparent: Overlay.overlay ? Overlay.overlay : uiContainer\n"
             "\t\t\tanchors.fill: parent\n"),
        ],
        # #175: natural PNG dimensions shrink with UI Scale; fill the logical canvas.
        # Keep the stock geometryTag and multi-screen image selection for every panel.
        ROOT + "Items/SplashScreen.qml": [
            ("\t\tImage {\n\t\t\tsource:",
             "\t\tImage {\n\t\t\tanchors.fill: parent\n\t\t\tsource:"),
            ("\t\t\tid: overlay\n", "\t\t\tid: overlay\n\t\t\tanchors.fill: parent\n"),
        ],
        v + "Common/Waveform/Waveform.qml": wave,
        # EngineX: Denon firmware would replace the whole mod, so its prompt never
        # shows; the Update page checks the GitHub repository instead.
        ROOT + "Items/MessageBoxes/FirmwareUpdateAvailableMessageBox.qml": [
            ("	onUpdateAvailableChanged: {\n", "	onUpdateAvailableChanged: {\n		return\n")],
        prefs + "Entries/Version.qml": [(
            "	text: `Engine OS ${versionString} <font color=\\\"${grey}\\\">(${gitHashString})</font>`",
            "	wrapMode: Text.WordWrap\n"
            "	Layout.preferredHeight: implicitHeight\n"
            "	text: `EngineX OS ${root.scVersion || versionString}${root.scAboutBuildTag() ? ` · ${root.scAboutBuildTag()}` : \"\"} <font color=\\\"${grey}\\\">(github.com/${root.scUpdateRepo})</font>${root.scAccessCode ? `<br><small>${root.scT(\"Web Console\")} ${root.scConsoleUrl}<br>${root.scT(\"Access Code\")} ${root.scAccessCode}${!root.scIsAZ04 && root.scLanStems ? `<br>${String(root.scLanStems).replace(/&/g, \"&amp;\").replace(/</g, \"&lt;\").replace(/>/g, \"&gt;\")}` : \"\"}</small>` : \"\"}`")],
        prefs + "Entries/Analytics.qml": [(
            "\t\tchecked = pAnalyticsEnabled.translator.state\n\t\tPlanck.quit(QuitReasons.AnalyticsChange, false)",
            "\t\tpAnalyticsEnabled.translator.state = !pAnalyticsEnabled.translator.state")],
        prefs + "Entries/Update.qml": [
            ("    model: PlanckGUI.views.updaterController.releaseVersionsModel\n", "    model: root.scUpdateModel\n"),
            ("        text: `Engine OS ${model.displayVersion} is available`\n",
             "        text: root.scT(\"New release available:\") + \" EngineX OS \" + model.displayVersion\n"),
            ("        onClicked: PlanckGUI.views.updaterController.updateOnlineForUrl(model.displayVersion, model.imageUrl)\n",
             "        onClicked: root.scConfirmUpdate(model.displayVersion)\n"),
            ('        text: "You\'re running the latest version"\n        visible: control.count < 1\n',
             "        text: root.scUpdateText\n        visible: true\n"),
            # Keep Denon's call: it also rescans USB/SD for <PREFIX>-*-Update.img, otherwise
            # only a replug finds a stick that was in before boot (Firmware Update Mode dialog).
            ("            PlanckGUI.views.updaterController.checkForUpdates()\n",
             "            PlanckGUI.views.updaterController.checkForUpdates()\n            root.scCheckUpdate()\n"),
        ],
        prefs + "Entries/OtherUpdates.qml": [
            ("model: PlanckGUI.views.updaterController.preReleaseVersionsModel\n",
             "visible: false\n\tmodel: []\n"),
            ("PlanckGUI.views.updaterController.checkForUpdates()\n", "return\n"),
        ],
        # RA002: stepping the clock while a deck plays disturbs the audio output.
        prefs + "Entries/Time.qml": [(
            '		text: "Sync Time"\n',
            '		text: "Sync Time"\n		enabled: !root.scDeckList().some(d => { const p = Planck.getProperty("/Engine/Deck" + d + "/PlayState"); return !!(p && p.translator && p.translator.state) })\n')],
        # The other player's drive over Link (a network drive) offers no Stems, as in stock:
        # Engine has nowhere to write them and answers "not enough space" for a card with room.
        v + "BrowseView/Components/Craylist.qml": [
            ("Config.device.hasStemsProEmbeddedRendering && !isCurrentDeviceNetworkDrive",
             '(typeof root !== "undefined" && root && root.scIsAZ04 ? (' + "Config.device.hasStemsProEmbeddedRendering && !isCurrentDeviceNetworkDrive" + ') : ' + "!isCurrentDeviceNetworkDrive" + ')'),
            (
                "				var trackInfo = info.payload[key]\n				tracks.push(trackInfo.uniqueID)\n			}\n			Planck.librarianController.stemsQueueManager.startRenderTracks(",
                "				var trackInfo = info.payload[key]\n				if (!root.scStemStream(trackInfo.uniqueID)) tracks.push(trackInfo.uniqueID)\n			}\n			if (tracks.length) Planck.librarianController.stemsQueueManager.startRenderTracks(")],
        v + "Common/WaveformOverview/WaveformOverview.qml": deck_overview,
        v + "Common/WaveformOverview/WaveformOverviewLibrary.qml": overview,
        # Bindings, not aliases. WaveformOverviewRotatable aliases these two
        # properties and must stay untouched: "property alias x: 0" is not a valid
        # alias, and that one error makes the whole JP07 main view unavailable.
        v + "Common/WaveformOverview/WaveformOverviewWithNeedleLock.qml": [
            ("invisibleActiveAreaWidthAtBeginning: isInGridEditor ? 0 : isRightDeck ? 15 : 25", "invisibleActiveAreaWidthAtBeginning: 0"),
            ("invisibleActiveAreaWidthAtEnd: isInGridEditor ? 0 : isRightDeck ? 25 : 15", "invisibleActiveAreaWidthAtEnd: 0"),
        ],
        prefs + "Entries/WaveformStyle.qml": WAVEFORM_ENTRY,
        prefs + "Entries/LinkBeatJumpLoopSize.qml": [("active: Config.audio.deck.beatJump.canLinkToAutoLoop", "active: true")],
        # Same gate as above: show the Stems List switch and the per-track stems icon on armhf; keep AZ04 stock.
        prefs + "Entries/StemsList.qml": [("active: Planck.hasStemsPreRenderedPlayback()", 'active: Planck.hasStemsPreRenderedPlayback() || !(typeof root !== "undefined" && root && root.scIsAZ04)')],
        v + "BrowseView/Components/Components/StemsIcon.qml": [(
            "visible: (Planck.hasStemsPreRenderedPlayback() || (!!row.modelData.isDemoTrack && Config.device.hasDemoContentPreRenderedStems) ) && row.modelData.stems !== 0",
            'visible: (typeof root !== "undefined" && root && root.scIsAZ04 ? (Planck.hasStemsPreRenderedPlayback() || (!!row.modelData.isDemoTrack && Config.device.hasDemoContentPreRenderedStems)) : true) && row.modelData.stems !== 0')],
        prefs + "Entries/Base/SwitchEntry.qml": [
            ("        onToggled: parent.clicked()\n",
             "        Component.onCompleted: if (checked !== checkedExternally) checked = checkedExternally\n"
             "        onCheckedExternallyChanged: if (checked !== checkedExternally) checked = checkedExternally\n"
             "        onToggled: {\n"
             "            parent.clicked()\n"
             "            if (checked !== checkedExternally) checked = checkedExternally\n"
             "        }\n"),
        ],
        prefs + "Entries/Base/ListEntry.qml": [
            ("function isSelected(text) {", "function isSelected(value) {"),
            ("return entry.currentValue === text\n", "return entry.currentValue === value\n"),
            ("entry.currentValue.includes(text)", "entry.currentValue.includes(value)"),
            ("					text: modelData\n", "					text: root.scT(modelData)\n"),
            ("down: pressed || isSelected(text)", "down: pressed || isSelected(modelData)"),
            ("if(isSelected(text) && entry.defaultIndex", "if(isSelected(modelData) && entry.defaultIndex"),
            ("					text: control.textFromValue(control.value, control.locale)\n", "					text: root.scT(control.textFromValue(control.value, control.locale))\n"),
        ],
        # The Device page: its own imports for the EngineX rows.
        prefs + "DeviceTabContent.qml": [
            ('import "Entries"\n', 'import QtQuick.Layouts 1.12\nimport "Entries"\nimport "Entries/Base" as EntryBase\nimport Planck 1.0\n'),
            ("		PlayerNumber { },\n", LANGUAGE_ENTRY + LED_ENTRY + (POWER_ENTRY + SETTINGS_COPY_ENTRIES) + SD_HIGH_SPEED_ENTRIES + DEVICE_REMOTE_ACCESS_ENTRIES + "		PlayerNumber { },\n"),
            *([("        PlatterCalibration {},\n", "        PlatterCalibration {},\n" + JOG_INVERT_ENTRIES)]),
        ],
        prefs + "AboutTabContent.qml": [
            ("        FactoryReset {}\n", "        FactoryReset {},\n" + ABOUT_CONSOLE_QR.rstrip().rstrip(",") + "\n"),
        ],
        **{prefs + f"{name}TabContent.qml": [
            ('import "Entries"\n', 'import QtQuick.Layouts 1.12\nimport "Entries"\nimport "Entries/Base" as EntryBase\nimport Planck 1.0\n'),
            *([("LockPlayingDeck {},", "LockPlayingDeck {}," + DRIVE_PROTECT_ENTRY)] if name == "Safety" else []),
            (f"{last} {{}}", f"{last} {{}}," + entries.rstrip().rstrip(",")),
        ] for name, last, entries in ([
            ("Display", "TrackOverviewStyle", DISPLAY_ENTRIES),
        ]) + [
            ("Services", "SpotifyEnable", SERVICES_ENTRIES),
            ("Playback", "KeySyncMode", PLAYBACK_ENTRIES.replace('\n\t\tEntryBase.ListEntry {\n\t\t\ttext: "Color FX Style"', STEMS_EQ_DECKS_ENTRY + '\n\t\tEntryBase.ListEntry {\n\t\t\ttext: "Color FX Style"', 1)),
            ("Safety", "KeyAdjust", SAFETY_ENTRIES),
            ("Library", "CollectionBrowseBehavior", LIBRARY_ENTRIES),
        ]},
        v + "ControlCenter/Tabs/LayoutManagerTab.qml": [
            ('import "Preferences/Entries/Base"\n', 'import "Preferences/Entries/Base"\nimport "Preferences/Entries/Base" as EntryBase\n'),
            ("DeckSwap {\n id: deckSwap\n }", "DeckSwap { id: deckSwap }," + VIEW_ENTRIES.replace("@HEADLINE@", "PrefsHeadline").rstrip().rstrip(",")),
        ],
        prefs + "MixerTabContent.qml": [
            ('import "Entries"\n',
             'import "Entries"\nimport "Entries/Base" as EntryBase\nimport Planck 1.0\n'),
            *([("XFaderCutInLeft {},", """EntryBase.SwitchEntry {
            text: "Crossfader Reverse"
            readonly property var reverse: root.scCrossfaderReverse
            readonly property var position: root.scCrossfaderPosition
            visible: !!reverse && typeof reverse.state === "boolean"
                && !!position && typeof position.unnormalized === "number"
            enabled: root.scUiLoaded
            checkedExternally: visible && reverse.state
            onClicked: if (enabled && visible) {
                const on = !reverse.state
                if (root.scSetCrossfaderReverse(on))
                    root.scCall("crossfaderReverse=" + (on ? "1" : "0"))
            }
        },
        XFaderCutInLeft {},""")]),
            ("CrossfaderCalibration {}",
             """EntryBase.ListEntry {
\t\t\t\ttext: "Fader Echo"
\t\t\t\tvisible: root.scHasMixer
\t\t\t\treadonly property var vfx: PlanckGUI.views.transitionFx
\t\t\t\tvalues: ["Off", "All Faders", "Upfader Only"]
\t\t\t\tcurrentValue: vfx ? (!vfx.enabled ? "Off" : (vfx.triggerSource === 1 ? "Upfader Only" : "All Faders")) : (root.scUpfaderEcho ? "Upfader Only" : "Off")
\t\t\t\tonSelected: function(index) {
\t\t\t\t\tconst on = index !== 0
\t\t\t\t\troot.scUpfaderEcho = on
\t\t\t\t\troot.scSetTransitionFx(vfx, on, index === 2)
\t\t\t\t\troot.scCall("upfaderEcho=" + (on ? "1" : "0"))
\t\t\t\t}
\t\t\t},
\t\t\t""" + "CrossfaderCalibration {}"),
        ],
        **({v + "Bluetooth/BluetoothSelect.qml": BLUETOOTH_SELECT}),
        prefs + "Entries/CloudServices.qml": [
            ('	label: "Cloud"\n', '	label: "Cloud"\n' + CLOUD_ENTRIES),
        ],
        prefs + "Entries/StreamingServices.qml": [
            ("		visible: !isCloudService && !isEaasService\n", '		visible: !isCloudService && !isEaasService && ["TIDAL", "Tidal", "SoundCloud", "Beatport LINK"].indexOf(provider.name) < 0\n'),
            ('import "Base"\n', 'import QtQuick.Layouts 1.12\nimport "Base"\n'),
            ('	label: "Streaming"\n', '	label: "Streaming"\n' + STREAM_SWITCHES),
        ],
        v + "BrowserSource/ConnectedSource.qml": [
            ("	currentIndex: -1\n", "	currentIndex: -1\n" + SOURCE_FOOTER),
            ("		height: 108\n		leftPadding", '		height: connectedSource.scHiddenSource(connectedSource.model.data(modelIndex, root.scSourceNameRole), model.name, model.typeText) ? 0 : 108\n		visible: !connectedSource.scHiddenSource(connectedSource.model.data(modelIndex, root.scSourceNameRole), model.name, model.typeText)\n		Component.onCompleted: if (model.typeText === "Streaming" && (model.name === "TIDAL" || model.name === "Tidal")) connectedSource.scTidalRow = this\n		Component.onDestruction: if (connectedSource.scTidalRow === this) connectedSource.scTidalRow = null\n		leftPadding'),
            # Hidden stock streaming rows (e.g. "Tidal" at index 0, height 0) leave a
            # zero-height first section above "Demo" / "Cloud" sources; ListView then
            # oscillates currentSection <-> section.delegate.height inside updatePolish()
            # and spins SceneGraph forever when Demo Tracks or Sampler Content is tapped.
            ('	section.property: "typeText"\n', '	section.property: ""\n'),
        ],
        v + "ControlCenter/Tabs/ControlCenterTab.qml": [
            ("import QtQuick.Layouts 1.12\n", "import QtQuick.Layouts 1.12\nimport EngineOS.UI.Style 1.0\n"),
            ("		DayModeEnable { }\n", "		DayModeEnable { }\n" + WAVE_TILE.replace("@LOW@", BAND_COLORS["Low"]).replace("@MID@", BAND_COLORS["Mid"]).replace("@HIGH@", BAND_COLORS["High"]) + UPFADER_ECHO_TILE + SYNC_TILE),
        ] + CC_FIT_EDITS,
        v + "ControlCenter/ControlCenterTabView.qml": [("text: tabView.hideTabButtonLabel ? \"\" : modelData", "text: tabView.hideTabButtonLabel ? \"\" : root.scT(modelData)")],
        prefs + "PreferencesTabView.qml": [("					text: modelData\n", "					text: root.scT(modelData)\n")],
        v + "BrowseView/Components/BreadcrumbView/BreadcrumbViewHeader.qml": [
            ("text: breadcrumbViewHeader.title\n", 'text: ["My Playlists", "My Collection"].indexOf(breadcrumbViewHeader.title) >= 0 ? root.scT(breadcrumbViewHeader.title) : breadcrumbViewHeader.title\n'),
        ],
        v + "BrowserSource/ConnectedSourceDelegate.qml": [(
            "	readonly property bool isSelected: ListView.isCurrentItem || pressed\n",
            '	readonly property bool isSelected: (ListView.view.scFocusKind ? (ListView.view.scFocusKind === "conn" && ListView.view.scFocusRow === model.index) : ListView.isCurrentItem) || pressed\n',
        )],
        # Services switched off in Settings > Streaming stay hidden here, as stock ones do.
        v + "BrowserSource/AvailableSource.qml": AVAILABLE_SOURCE,
        v + "BrowserSource/AvailableSourceDelegate.qml": [
            ("GridView.view.model.index(model.index, 0)", "Planck.librarianController.browserSourceControllerPtr().availableSourceModel().index(model.index, 0)"),
            ("GridView.isCurrentItem || cellContent.pressed", "(availableSource.scFocusRow >= 0 ? availableSource.scFocusRow === model.index : availableSource.currentIndex === model.index) || cellContent.pressed"),
        ],
        # #142: Suppress non-interactive background Wi-Fi and network modal pop-ups
        # ("Wi-Fi Login Error: Failed to connect / Lost connection") that disrupt live gigs
        # and reset browse session / focus state.
        v + "WifiSelect/WifiLoginFailed.qml": [(
            "		function onLoginFailed(reason) {\n",
            "		function onLoginFailed(reason) {\n"
            "			const pShow = Planck.getProperty(\"/GUI/ShowWifiView\")\n"
            "			const wifiVisible = !!((pShow && pShow.translator && pShow.translator.state) ||\n"
            "			                       (target && (target.wifiSelectionVisible || target.passwordDialogVisible)) ||\n"
            "			                       (typeof onBoardingWizardVisible !== \"undefined\" && onBoardingWizardVisible))\n"
            "			const isPlaying = [1, 2, 3, 4].some(d => {\n"
            "				const p = Planck.getProperty(\"/Engine/Deck\" + d + \"/PlayState\")\n"
            "				return !!(p && p.translator && p.translator.state)\n"
            "			})\n"
            "			if (!wifiVisible || isPlaying || reason === \"lost-connection\") return\n",
        )],
        v + "Streaming/StreamingDialog.qml": [
            # This limit is for TIDAL's own qualities; DJ sets here run for hours.
            ("		function onShowTrackTooLong() {\n", "		function onShowTrackTooLong() {\n			return\n"),
            # #142: Suppress background network alerts that disrupt live playback and reset GUI focus
            ("		function onShowNoNetwork() {\n", "		function onShowNoNetwork() {\n			return\n"),
            ("		function onShowLostConnection() {\n", "		function onShowLostConnection() {\n			return\n"),
            ("		function onShowLoginFailed(provider, message) {\n",
             "		function onShowLoginFailed(provider, message) {\n"
             "			const pShowLogin = Planck.getProperty(\"/Client/Librarian/Streaming/ShowLoginPanel\")\n"
             "			const isLoginVisible = !!(pShowLogin && pShowLogin.translator && pShowLogin.translator.state)\n"
             "			const isPlaying = [1, 2, 3, 4].some(d => {\n"
             "				const p = Planck.getProperty(\"/Engine/Deck\" + d + \"/PlayState\")\n"
             "				return !!(p && p.translator && p.translator.state)\n"
             "			})\n"
             "			if (!isLoginVisible || isPlaying) {\n"
             "				Planck.librarianController.streamingInterfaceController.cancelLogoutSpinner()\n"
             "				return\n"
             "			}\n"),
            # 5.4.0 asks "Login Method" (Profile / Legacy Pairing) before the login box: same TIDAL-slot guard as onShowLoginDialog (#48, #305).
            ("		function onShowLoginMethodDialog(provider) {\n", "		function onShowLoginMethodDialog(provider) {\n			if (root.scCarries(provider) && (root.scQuiet() || root.scUnasked(provider))) return\n"),
            ("		function onShowGenericError(errorMessage, title) {\n", "		function onShowGenericError(errorMessage, title) {\n			title = root.scBrand(title)\n			errorMessage = root.scBrand(errorMessage)\n"),
            ("		function onShowGenericMessage(message, title) {\n", "		function onShowGenericMessage(message, title) {\n			title = root.scBrand(title)\n			message = root.scBrand(message)\n"),
            ("`${provider.displayName}: ${message}`", "root.scBrand(`${provider.displayName}: ${message}`)"),
            ("`This may be another PRIME player downloading or another ${Planck.librarianController.streamingInterfaceController.selectedProviderName} client playing a track.`", "root.scBrand(`This may be another PRIME player downloading or another ${Planck.librarianController.streamingInterfaceController.selectedProviderName} client playing a track.`)"),
            ("`This will remove all saved waveform data, cues and loops for ${provider.displayName} tracks from the selected source drive. Continue?`", "root.scBrand(`This will remove all saved waveform data, cues and loops for ${provider.displayName} tracks from the selected source drive. Continue?`)"),
            ("`${provider.displayName} session is no longer valid. This may be due to a recent password change. In order to continue, please pair with ${provider.displayName} again.`", "root.scBrand(`${provider.displayName} session is no longer valid. This may be due to a recent password change. In order to continue, please pair with ${provider.displayName} again.`)"),
            ("`Are you sure you want to log out from ${provider.displayName}?`", "root.scBrand(`Are you sure you want to log out from ${provider.displayName}?`)"),
            ("`Please log out of your Engine DJ profile to log out of ${provider.displayName}.`", "root.scBrand(`Please log out of your Engine DJ profile to log out of ${provider.displayName}.`)"),
            ("`Logging out will remove all ${provider.displayName} tracks from deck. Are you sure you want to log out?`", "root.scBrand(`Logging out will remove all ${provider.displayName} tracks from deck. Are you sure you want to log out?`)"),
            ("`${provider.displayName} - ${brief}`", "root.scBrand(`${provider.displayName} - ${brief}`)"),
        ],
        v + "Streaming/StreamingAcceptDenyDialog.qml": [
            (
                '						width: 400\n						height: src.width > 0 ? (src.height / src.width) * width : 0\n						color: Style.icon01Color\n						source: service.provider ? `qrc:/streaming/${service.provider.providerType}/Logo.png` : ""\n',
                '						width: root.scBranded(service.provider) ? 120 : 400\n						height: root.scBranded(service.provider) ? 120 : (src.width > 0 ? (src.height / src.width) * width : 0)\n						useOriginal: !!(root.scBranded(service.provider))\n						color: Style.icon01Color\n						source: service.provider ? (root.scBranded(service.provider) ? root.scIcon(root.scScope) : `qrc:/streaming/${service.provider.providerType}/Logo.png`) : ""\n',
            ),
            (
                '						text: service.provider ? `Connecting to ${service.provider.displayName}` : ""\n',
                '						text: service.provider ? root.scT("Connecting to") + " " + root.scBrand(service.provider.displayName) : ""\n',
            ),
            ("function onShowAcceptDenyDialog(provider) {\n", "function onShowAcceptDenyDialog(provider) {\n				if (root.scCarries(provider) && (root.scQuiet() || root.scUnasked(provider))) return\n"),
        ],
        v + "Streaming/StreamingUtilityDialog.qml": [(
            '            color: Style.icon01Color\n'
            '            source: dialog.provider ? "qrc:/streaming/%1/Logo_Horizontal.png".arg(dialog.provider.providerType) : ""\n',
            '            Layout.preferredWidth: root.scBranded(dialog.provider) ? 96 : -1\n'
            '            Layout.preferredHeight: root.scBranded(dialog.provider) ? 96 : -1\n'
            '            useOriginal: !!(root.scBranded(dialog.provider))\n'
            '            color: Style.icon01Color\n'
            '            source: dialog.provider ? (root.scBranded(dialog.provider) ? root.scIcon(root.scScope) : "qrc:/streaming/%1/Logo_Horizontal.png".arg(dialog.provider.providerType)) : ""\n',
        )],
        v + "Streaming/StreamingLoginDialog.qml": [
            (
                '					text: `Log in to ${loginDialog.provider ? loginDialog.provider.displayName: ""} to access your tracks and playlists`\n',
                '					text: root.scBrand(`Log in to ${loginDialog.provider ? loginDialog.provider.displayName: ""} to access your tracks and playlists`)\n',
            ),
            ("function onShowLoginDialog(provider) {\n", "function onShowLoginDialog(provider) {\n			if (root.scCarries(provider) && (root.scQuiet() || root.scUnasked(provider))) return\n"),
        ],
        v + "BrowseView/Components/BreadcrumbView/BreadcrumbViewContentContainer.qml": [
            (
                "		providerName: Planck.librarianController.streamingInterfaceController.selectedProviderDisplayName\n",
                "		providerName: root.scBrand(Planck.librarianController.streamingInterfaceController.selectedProviderDisplayName)\n",
            ),
        ],
        # Engine asks TIDAL's image server for a row's artwork; the other services' come
        # from the gateway. The row's provider label marks a streaming row. Like the deck
        # (scDeckArtUrl), a row Engine has art for keeps it: Remote Library rows carry a
        # provider label too (#223). A row the gateway has no cover for is asked for once, not at
        # every refresh of its list (scRowArt, 2026-11-30).
        v + "BrowseView/Components/Components/AlbumArt.qml": [(
            'source: row.modelData.albumArt ? row.modelData.albumArt : ""',
            'source: (!row.modelData.albumArt || row.modelData.albumArt === "image://streaming/") && row.streamingProviderName && root.scScope !== "tidal" && row.modelData.song'
            ' ? root.scRowArt(root.scPlainTitle(row.modelData.song), row.modelData.artist || "", root.scArtMissGen)'
            ' : (row.modelData.albumArt ? row.modelData.albumArt : "")\n'
            '    onStatusChanged: root.scRowArtSeen(source, status === Image.Error)\n'
            '    Component.onCompleted: root.scRowArtCheck()',
        ), (
            "asynchronous: true\n",
            "asynchronous: true\n"
            "    Image {\n"
            '        objectName: "albumArt_placeholder"\n'
            "        anchors.fill: parent\n"
            '        source: "qrc:/' + ART_PLACEHOLDER_53 + '"\n'
            "        fillMode: Image.PreserveAspectCrop\n"
            "        smooth: true\n"
            '        visible: !!parent && parent.status !== Image.Ready && String(parent.source) !== ""\n'
            "    }\n",
        )],
        v + "BrowseView/Components/Components/BrowseViewBpm.qml": [('text: row.modelData.bpm || ""', 'text: row.modelData.bpm || root.scPreview(row.modelData.providerName)[1]')],
        v + "BrowseView/Components/Components/Key.qml": [('text: row.modelData.key || ""', 'text: row.modelData.key || root.scPreview(row.modelData.providerName)[2] || ""')],
        v + "BrowseView/Components/Components/Song.qml": [('title: row.modelData.song || ""', 'title: root.scPlainTitle(row.modelData.song)')],
        # #305: a streamed row's provider mark is its own service's (scRowIcon), not the slot's TIDAL; a service's own colours, stock's size.
        v + "BrowseView/Components/Components/ProviderIcon.qml": [(
            'source: row.modelData.providerIconUri ?? ""\n',
            'readonly property string scMark: root.scRowIcon(row.modelData.providerIconUri ?? "", row.modelData.providerName || "")\n'
            "        useOriginal: scMark !== \"\"\n"
            '        source: scMark !== "" ? scMark : (row.modelData.providerIconUri ?? "")\n',
        )],
        # Stock ListsModel.TidalOfflinePlaylist (BreadcrumbViewListEntryDelegate.qml TidalIcon)
        # belongs exclusively to Engine's own TIDAL offline rows and must keep SourceTIDAL.png
        # (never substitute scSlotIcon, which bled Spotify/Deezer/NetEase icons onto "Tidal").
        v + "BrowseView/BrowseView.qml": [(
            '                missingContentHint: "No Tracks Found"\n'
            '                hasSearch: true\n'
            '            }\n'
            '        }\n'
            '    ]\n'
            '}\n',
            '                missingContentHint: "No Tracks Found"\n'
            '                hasSearch: true\n'
            '            }\n'
            '        }\n'
            '    ]\n'
            + OFFLINE_LIBRARY_OVERLAY +
            '}\n',
        )],
        # rb-bridge converts rekordbox media at mount. Engine's own slow import of a
        # large library corrupted m.db, so always take the prompt's "Ignore" branch.
        ROOT + "Items/MessageBoxes/RekordBoxImportDialog.qml": [(
            "		function onRequestChanged(devicePath) {\n",
            "		function onRequestChanged(devicePath) {\n"
            "			Planck.librarianController.allowDeviceForNfs(devicePath)\n"
            "			Planck.librarianController.devicesController.triggerDeviceAutoSelection()\n"
            "			return\n",
        )],
        v + "BrowseView/Components/RetryingHint.qml": [
            (
                '		text: "WAITING FOR " + providerName.toUpperCase()\n',
                '		text: root.scT("WAITING FOR") + " " + root.scBrand(providerName).toUpperCase()\n',
            ),
        ],
        # Engine keeps the old sidebar as LegacySidebar for the legacy browse view.
        v + "Common/Sidebar/LegacySidebar.qml": [
            ("source: browserSource.sourceIconUrl\n", 'source: browserSource.sourceIconUrl.indexOf("TIDAL") >= 0 && root.scScope ? root.scIcon(root.scScope) : browserSource.sourceIconUrl\n'),
            ("useOriginal: browserSource.useOriginalIcon\n", 'useOriginal: browserSource.useOriginalIcon || browserSource.sourceIconUrl.indexOf("TIDAL") >= 0\n'),
            # "History" is also compared in Historylist.qml, so translate() leaves it alone everywhere.
            ('						"History"\n', '						root.scT("History")\n'),
        ],
        v + "BrowseView/Components/BreadcrumbView/BreadcrumbView.qml": [(
            "		numberOfEntries: breadcrumbView.rowCount\n",
            "		numberOfEntries: contentContainer.stackView.currentItem && contentContainer.stackView.currentItem.scVisibleRows !== undefined ? contentContainer.stackView.currentItem.scVisibleRows : breadcrumbView.rowCount\n",
        )],
        v + "BrowseView/Components/BreadcrumbView/BreadcrumbStackView.qml": [
            ("			property string name\n			property string path\n",
             "			property string name\n"
             "			property string path\n"
             "			property int scModelRev: 0\n"
             "			Connections {\n"
             "				target: contentView.model\n"
             "				ignoreUnknownSignals: true\n"
             "				function onDataChanged() { contentView.scModelRev++ }\n"
             "				function onRowsInserted() { contentView.scModelRev++ }\n"
             "				function onRowsRemoved() { contentView.scModelRev++ }\n"
             "				function onModelReset() { contentView.scModelRev++ }\n"
             "			}\n"
             "			readonly property int scVisibleRows: {\n"
             "				void contentView.scModelRev\n"
             "				if (!breadcrumbView.isStreamingContent || root.scScope === \"tidal\" || contentView.StackView.index !== 0 || !contentView.model) return contentView.rowCount\n"
             "				const hidden = root.scScope === \"netease\" ? [\"Featured\", \"Genres\", \"Moods\", \"TIDAL Rising\", \"Tidal Rising\"] : [\"My Collection\", \"Featured\", \"Genres\", \"Moods\", \"TIDAL Rising\", \"Tidal Rising\"]\n"
             "				const roles = contentView.model.roles ? contentView.model.roles() : null\n"
             "				const dispRole = roles && roles.display !== undefined ? roles.display : 0\n"
             "				let n = contentView.rowCount\n"
             "				while (n > 0) {\n"
             "					const entryLabel = String(contentView.model.data(contentView.model.index(n - 1, 0), dispRole) || \"\")\n"
             "					if (hidden.indexOf(entryLabel) < 0) break\n"
             "					n--\n"
             "				}\n"
             "				return n\n"
             "			}\n"
             "			onScVisibleRowsChanged: if (scVisibleRows > 0 && currentRowIndex >= scVisibleRows) currentRowIndex = scVisibleRows - 1\n"),
            ("					breadcrumbView.keyPressedForSelection()\n					currentRowIndex = rowCount\n",
             "					breadcrumbView.keyPressedForSelection()\n					currentRowIndex = Math.max(0, scVisibleRows - 1)\n"),
            ("					breadcrumbView.keyPressedForSelection()\n					currentRowIndex++\n",
             "					breadcrumbView.keyPressedForSelection()\n					if (currentRowIndex + 1 < scVisibleRows) currentRowIndex++\n"),
            ('				objectName: "Browser_Collection_StackView_ViewDelegate"\n',
             '				objectName: "Browser_Collection_StackView_ViewDelegate"\n'
             '				readonly property bool scHidden: breadcrumbView.isStreamingContent && root.scScope !== "tidal" && contentView.StackView.index === 0 && !!modelData && (root.scScope === "netease" ? ["Featured", "Genres", "Moods", "TIDAL Rising", "Tidal Rising"] : ["My Collection", "Featured", "Genres", "Moods", "TIDAL Rising", "Tidal Rising"]).indexOf(modelData.display) >= 0\n'
             # The view assigns visible itself and would undo a binding. These rows
             # end the list, so what stays is blank space below My Playlists.
             '				opacity: scHidden ? 0 : 1\n'),
            ("				enabled: !stackView.busy\n				isDragged:", "				enabled: !stackView.busy && !scHidden\n				isDragged:"),
            ("						return modelData.display\n					}\n					return \"\"", "						return breadcrumbView.isStreamingContent && contentView.StackView.index === 0 ? root.scT(modelData.display) : modelData.display\n					}\n					return \"\""),
        ],
        v + "BrowseView/Components/SortMenu/SortMenu.qml": [
            (
                (
                    "    visible: Planck.getProperty(\"/Client/Librarian/CollectionCategories\").translator.string ===\n"
                    "            CollectionCategoryPlanck ||\n"
                    "        Planck.getProperty(\"/Client/Librarian/CollectionCategories\").translator.string ===\n"
                    "            CollectionCategoryOfflineLibrary ||\n"
                    "        Planck.librarianController.streamingInterfaceController.hasSortMenu\n",
                    "    visible: Planck.getProperty(\"/Client/Librarian/CollectionCategories\").translator.string ===\n"
                    "            CollectionCategoryPlanck ||\n"
                    "        Planck.getProperty(\"/Client/Librarian/CollectionCategories\").translator.string ===\n"
                    "            CollectionCategoryOfflineLibrary ||\n"
                    "        isStreamingProviderWithSort ||\n"
                    "        Planck.librarianController.streamingInterfaceController.hasSortMenu\n",
                )
            ),
            (
                "    readonly property bool isStreamingProviderWithSort: collectionController.isCurrentCollectionStreaming &&\n"
                "        Planck.librarianController.streamingInterfaceController.hasSortMenu\n",
                "    readonly property bool isStreamingProviderWithSort: Boolean(collectionController && collectionController.isCurrentCollectionStreaming)\n",
            ),
            (
                (
                    "    property var menuRoles: {\n"
                    "        if (showButton) {\n"
                    "            var result = [\n",
                    "    property var menuRoles: {\n"
                    "        if (showButton) {\n"
                    "            const scCtrl = Planck.librarianController && Planck.librarianController.streamingInterfaceController\n"
                    '            const scProv = String((scCtrl && scCtrl.selectedProviderDisplayName) || "")\n'
                    '            if (isStreamingProviderWithSort && (scProv === "Engine Remote Library" || scProv === "EngineRemoteLibrary")) return showPlayOrderRole ? ["song", "bpm", "artist", "key", "rating", "length", "dateImported", "playOrder"] : ["song", "bpm", "artist", "key", "rating", "length", "dateImported"]\n'
                    '            if (isStreamingProviderWithSort) return showPlayOrderRole ? ["song", "bpm", "artist", "key", "rating", "length", "playOrder"] : ["song", "bpm", "artist", "key", "rating", "length"]\n'
                    "            var result = [\n",
                )
            ),
            (
                "    onSortRoleChanged: {\n"
                "        if (dialog) {\n"
                "            dialog.sortRole = sortRole\n"
                "        }\n"
                "        responsiveBrowseView.sortRole = sortRole\n"
                "    }\n",
                "    property bool scSortReady: false\n"
                "    Component.onCompleted: scSortReady = true\n"
                "    onSortRoleChanged: {\n"
                "        if (dialog) {\n"
                "            dialog.sortRole = sortRole\n"
                "        }\n"
                "        responsiveBrowseView.sortRole = sortRole\n"
                "        scPostSortSettings()\n"
                "    }\n"
                "    onSortOrderChanged: {\n"
                "        scPostSortSettings()\n"
                "    }\n"
                "    function scPostSortSettings() {\n"
                "        if (!scSortReady || !isStreamingProviderWithSort) return\n"
                "        try {\n"
                "            var scReq = new XMLHttpRequest()\n"
                '            scReq.open("POST", "http://127.0.0.1:8080/v1/enginex/ui", true)\n'
                '            scReq.setRequestHeader("Content-Type", "application/json")\n'
                "            scReq.send(JSON.stringify({\n"
                '                "streamSortRole": sortRole === "playOrder" ? "default" : sortRole,\n'
                '                "streamSortOrder": sortOrder === Qt.DescendingOrder ? "desc" : "asc"\n'
                "            }))\n"
                "        } catch (e) {}\n"
                "    }\n",
            ),
            (
                "        dialog.collectionController = sortRow.collectionController\n",
                "        dialog.collectionController = sortRow.collectionController\n"
                "        dialog.sortRow = sortRow\n",
            ),
        ],
        v + "BrowseView/Components/SortMenu/SortMenuDialog.qml": [
            (
                "    property AbstractCollectionController collectionController\n"
                "    property SortControllerInterface sortController: PlanckGUI.views.sortController\n",
                "    property AbstractCollectionController collectionController\n"
                "    property var sortRow: null\n"
                "    property SortControllerInterface sortController: PlanckGUI.views.sortController\n",
            ),
            (
                "                        collectionController.sortColumn(cell.role, sortOrder, false)\n"
                "                        onScreen = false\n",
                "                        if (sortRow && sortRow.isStreamingProviderWithSort) {\n"
                "                            sortRow.sortRole = cell.role\n"
                "                        }\n"
                "                        collectionController.sortColumn(cell.role, sortOrder, false)\n"
                "                        onScreen = false\n",
            ),
        ],
        # Dual-Column Browser (#80). Stock shows this column only for a list sorted by year, dateImported, genre or
        # comment (rolesToShow), in Rating's place. With the switch on it shows for every sort: the sort field for
        # those four (stock), else Genre, on a row that has one (a row without keeps its Rating). BPM and Key always
        # show in stock, so they stay as they are; Prepare, file lists and downloading or rendering rows stay stock.
        v + "BrowseView/Components/Components/SortRole.qml": [(
            '            default:\n                ""\n                break\n',
            '            default:\n                root.scDualColumn && !trackList.isFileSystemList ? row.modelData.genre || "" : ""\n'
            '                break\n',
        ), (
            "rolesToShow.indexOf(role) !== -1",
            '(rolesToShow.indexOf(role) !== -1 || root.scDualColumn && !trackList.isFileSystemList && (row.modelData.genre || "") !== "")',
        )],
    })
    out[prefs + "LibraryTabContent.qml"].append((
        "StemsList {},",
        "StemsList {}," + """
\t\tText {
\t\t\tvisible: !(typeof root !== "undefined" && root && root.scIsAZ04)
\t\t\tLayout.fillWidth: true
\t\t\tleftPadding: 24; rightPadding: 24
\t\t\twrapMode: Text.WordWrap
\t\t\tcolor: "#9a9a9a"
\t\t\tfont.pixelSize: 16
\t\t\ttext: root.scLanStemsLine(root.scLanStemsInfo, root.scLang)
\t\t},""",
    ))
    out[v + "Streaming/StreamingNoSourceAvailableDialog.qml"] = [
        ("Item {\n", "Item {\n" + STREAMING_INTERNAL_SAVE),
        # Engine may already browse the internal drive when this item is created.
        ("    Component.onCompleted: Planck.librarianController.streamingInterfaceController.checkSourceDriveAvailability()\n",
         "    Component.onCompleted: {\n"
         "        Planck.librarianController.streamingInterfaceController.checkSourceDriveAvailability()\n"
         "        Qt.callLater(scLeaveInternal)\n"
         "        Qt.callLater(scStartOnlyDrive)\n"
         "    }\n"),
        ("        function onShowNoSourceAvailableDialog() {\n",
         "        function onHasSourceDriveChanged(available) {\n"
         "            scSourceDrive = available\n"
         "            if (!scInternalPending) return\n"
         "            scInternalReady = available\n"
         "            Qt.callLater(scFinishInternal)\n"
         "        }\n"
         "        function onShowNoSourceAvailableDialog() {\n"
         "            if (scTryInternalSave()) return\n"),
    ]
    # The stock "Stems Support" row downloads Denon's stems-child-process; EngineX OS ships
    # and mounts its own, and an Install there could replace that mount.
    out[prefs + "Entries/StemsDownload.qml"] = [("active: manager && manager.canModifyInstall", "active: false")]
    out[v + "RecordingView/RecMainView.qml"] = [(
        "    readonly property bool isBlockedByStreaming: pBlockedByStreaming && pBlockedByStreaming.translator\n"
        "        ? pBlockedByStreaming.translator.state\n"
        "        : false\n",
        "    readonly property bool isBlockedByStreaming: false\n"
        "    Connections {\n"
        "        target: pBlockedByStreaming ? pBlockedByStreaming.translator : null\n"
        "        function onStateChanged() {\n"
        "            if (pBlockedByStreaming.translator.state) pBlockedByStreaming.translator.state = false\n"
        "        }\n"
        "    }\n",
    )]
    out["Skins/UIKit/Elements/StatusBar/SortMenuDialog.qml"] = [(
        "                    onClicked: {\n"
        "                        if (sortMenuDialog.sortViewModel) {\n"
        "                            sortMenuDialog.sortViewModel.selectField(modelData.field)\n"
        "                        }\n"
        "                        onScreen = false\n"
        "                    }\n",
        "                    onClicked: {\n"
        "                        const cc = Planck.librarianController.currentCollectionController\n"
        "                        if (cc && cc.isCurrentCollectionStreaming) {\n"
        "                            try {\n"
        "                                var scReq = new XMLHttpRequest()\n"
        '                                scReq.open("POST", "http://127.0.0.1:8080/v1/enginex/ui", true)\n'
        '                                scReq.setRequestHeader("Content-Type", "application/json")\n'
        "                                scReq.send(JSON.stringify({\n"
        '                                    "streamSortRole": modelData.field === "playOrder" ? "default" : modelData.field\n'
        "                                }))\n"
        "                            } catch (e) {}\n"
        "                        }\n"
        "                        if (sortMenuDialog.sortViewModel) {\n"
        "                            sortMenuDialog.sortViewModel.selectField(modelData.field)\n"
        "                        }\n"
        "                        onScreen = false\n"
        "                    }\n",
    )]
    out["Skins/UIKit/Elements/StatusBar/SortOrderButton.qml"] = [(
        "    onClicked: {\n"
        "        if (sortViewModel) sortViewModel.toggleOrder()\n"
        "    }\n",
        "    onClicked: {\n"
        "        if (sortViewModel) {\n"
        "            const cc = Planck.librarianController.currentCollectionController\n"
        "            if (cc && cc.isCurrentCollectionStreaming) {\n"
        "                var willBeAsc = !sortViewModel.isAscending\n"
        "                try {\n"
        "                    var scReq = new XMLHttpRequest()\n"
        '                    scReq.open("POST", "http://127.0.0.1:8080/v1/enginex/ui", true)\n'
        '                    scReq.setRequestHeader("Content-Type", "application/json")\n'
        "                    scReq.send(JSON.stringify({\n"
        '                        "streamSortOrder": willBeAsc ? "asc" : "desc"\n'
        "                    }))\n"
        "                } catch (e) {}\n"
        "            }\n"
        "            sortViewModel.toggleOrder()\n"
        "        }\n"
        "    }\n",
    )]
    # #99: five views kept by stream-sync (scView* in EmbeddedMain) and Save View.
    # The GUI takes one latched press at a time (scViewCycleProperty); presses
    # made before it ran wait in the module, so each press is one step.
    cycle_queue = (
        "\n"
        "    // EngineX (#99): Shift+View presses for the GUI's five-view cycle. The GUI\n"
        "    // takes one latched press at a time and resets the state; presses made\n"
        "    // before that wait here, so every press is one step however late it runs.\n"
        "    // A press the GUI has not taken within 1.5 s is withdrawn with the ones\n"
        "    // waiting, so no step comes long after the press.\n"
        "    property int scCyclePending: 0\n"
        "    property bool scCycleLatched: false\n"
        "    property real scCycleSince: 0\n"
        "    Timer {\n"
        "        interval: 20\n"
        "        repeat: true\n"
        "        triggeredOnStart: true\n"
        "        running: module.scCyclePending > 0 || module.scCycleLatched\n"
        "        onTriggered: {\n"
        '            const p = Planck.getProperty("/GUI/Scripted/EngineXCycleView")\n'
        "            if (!p || !p.translator) {\n"
        "                module.scCyclePending = 0\n"
        "                module.scCycleLatched = false\n"
        "            } else if (p.translator.state) {\n"
        "                if (Date.now() - module.scCycleSince < 1500) return\n"
        "                p.translator.state = false\n"
        "                module.scCyclePending = 0\n"
        "                module.scCycleLatched = false\n"
        "            } else if (module.scCyclePending > 0) {\n"
        "                module.scCyclePending--\n"
        "                module.scCycleSince = Date.now()\n"
        "                module.scCycleLatched = true\n"
        "                p.translator.state = true\n"
        "            } else {\n"
        "                module.scCycleLatched = false\n"
        "            }\n"
        "        }\n"
        "    }\n"
    )
    out["ControlSurfaceModules/ControlSurfaceModules/View.qml"] = [
        ("    property int ledType: LedType.None\n", "    property int ledType: LedType.None\n" + cycle_queue),
        ('doubleEnabled: true', 'doubleEnabled: !globalConfig.shift'),
        ('Planck.getProperty("/Engine/ShiftViewBehaviour/Shift/SinglePress").translator.trigger()',
         'module.scCyclePending++'),
    ]
    # SYSTEM ONE assigns Shift+Menu to Navigation's CycleView action.
    out["ControlSurfaceModules/ControlSurfaceModules/Navigation.qml"] = [
        ("    property bool ledAlwaysLit: false\n", "    property bool ledAlwaysLit: false\n" + cycle_queue),
        ('Planck.getProperty(module.basePath + navigationButton.secondaryPath).translator.trigger()',
         'if (navigationButton.secondaryPath === "CycleViewPress") module.scCyclePending++\n'
         '                            else Planck.getProperty(module.basePath + navigationButton.secondaryPath).translator.trigger()'),
    ]
    out[ROOT + "EmbeddedMain.qml"].append((
        'onTriggered: Planck.getProperty("/Engine/ShiftViewBehaviour/Shift/SinglePress").translator.trigger()',
        'onTriggered: root.scViewCycleProperty.translator.trigger()',
    ))
    out[ROOT + "Views/ControlCenter/Tabs/Preferences/Entries/LayoutViewTab.qml"] = [
        ("        model: [\n            ViewStateControllerInterface.View.View1,\n            ViewStateControllerInterface.View.View2,\n            ViewStateControllerInterface.View.View3,\n        ]\n", "        model: 5\n"),
        ("            Layout.preferredWidth: 120\n", "            Layout.preferredWidth: 100\n"),
        ("            property bool isSelected: modelData === control.currentView\n", "            property bool isSelected: index + 1 === root.scViewActive\n"),
        ("            onClicked: control.currentView = modelData\n", "            onClicked: root.scViewSelect(index + 1)\n"),
        ("        onClicked: control.resetToDefault(control.currentView)\n", "        onClicked: root.scViewReset()\n"),
        ('    FlatButton {\n        objectName: "ResetCurrentViewButton"\n', '    FlatButton {\n        objectName: "SaveCurrentViewButton"\n        Layout.preferredHeight: 50\n        Layout.alignment: Qt.AlignVCenter | Qt.AlignRight\n        text: "Save View"\n        onClicked: root.scViewSave()\n        background: Rectangle {\n            color: Style.surface03Color\n        }\n    }\n\n    FlatButton {\n        objectName: "ResetCurrentViewButton"\n'),
    ]
    # #49: Engine's own load filter (all load paths: menu, direct, browse knob) also
    # refuses decks that belong to the other player in the 4-deck layout.
    out[ROOT + "PropertyFilter/LoadToDeckFilter.qml"] = [
        ("        active: songLoading || lockLine\n", "        active: songLoading || lockLine || root.scDeckLocked(deckIndex)\n")]
    # #49: a networked player's MASTER LED shows the unit's network master, so in
    # the 4-deck layout it stayed lit while a shadow deck (a CDJ) held master.
    # There (SC5000/SC6000 boards with isPlayer off, i.e. 4-deck; Config.device.name
    # is the board, "JP07", and isJP is undefined) it shows the deck's own
    # master; every other device keeps stock.
    out["ControlSurfaceModules/ControlSurfaceModules/Sync.qml"] = [(
        "            readonly property string isMasterPath: Config.network.hasSyncing\n",
        "            readonly property string isMasterPath: Config.network.hasSyncing &&\n"
        "                    !(!Config.device.isPlayer && [\"JP07\", \"JP08\", \"JP13\", \"JP14\"].indexOf(Config.device.name) >= 0)\n",
    )]
    # #263: the motorized players (JP08, JP14) turn the platter and mark its layer for decks 1
    # and 2 only, the two layers of a stock player. In the 4-deck layout a player holds 1+3,
    # 2+4, ...: on 2+4 the motor never ran and the platter's touch reached deck 1, on 1+3 deck 3
    # had neither. engine-ui-guard names the unit's decks in its assignment file
    # (deckConfig.scDecks, layer A first, so the two motor slots stay 0 and 1); without it, stock.
    # #329: in the 4-deck layout Engine keeps the ramp-down time per deck group (RampDownTime/DeckLeft and
    # /DeckRight, no global RampDownTime), and the Stop Time knob writes its group's (stock StopTime.qml: the suffix
    # of deckConfig.name, which engine-ui-guard sets). Stock Motorized.qml reads only the global property, so on the
    # SC5000M / SC6000M the platter motor never got the knob's stop time: playback stopped at once whatever the
    # knob said. The motor reads the property the knob writes; with stock's unnamed deckConfig that is the global one.
    out["ControlSurfaceModules/ControlSurfaceModules/Motorized.qml"] = [(
        "        model: [1, 2]\n",
        "        model: deckConfig.scDecks || [1, 2]\n",
    ), (
        '    readonly property real rampDownTime: Planck.getProperty("/Client/Preferences/RampDownTime").translator.value\n',
        '    readonly property QObjProperty scRampDownTime: Planck.getProperty("/Client/Preferences/RampDownTime"'
        ' + (deckConfig.name ? "/Deck" + deckConfig.name : ""))\n'
        "    readonly property real rampDownTime: scRampDownTime && scRampDownTime.translator ? scRampDownTime.translator.value : 0\n",
    )]
    # Instant Double as on two stock players (#336 forum list, r2 deck tests). Engine doubles at
    # once when exactly one deck can be doubled and lists the decks otherwise, and it counts the
    # 4-deck layout's silent copies: with a copy as the only one it loaded the copy, paused, onto
    # the deck. A copy is known by its slot (the unit's role), never by its file: a copy of a track
    # on this unit's own stick is that very file (id-1130). Each unit blocks its copy slots for the
    # other unit's Instant Double (stock /Engine/Deck<n>/Track/InstantDoubleBlocked, set in
    # scShadowHolds: Engine clears it at every load), so the other unit's Engine counts none of
    # them and never doubles a deck from its own copy. Engine's own press and list stay. On the
    # four player boards, in both layouts (2 Decks too since round 5, the maintainer: no drive picked
    # first there either), the controller hands the press to the GUI (/GUI/Scripted/EngineXInstantDouble<n>,
    # as EngineXCycleView), which presses Engine's Instant Double (the same /Engine/Deck<n>/InstantDouble/Sync
    # as stock's) unless every deck Engine would count is a copy: then it shows the list without them, as
    # stock shows when there is no deck to double. In the 4-deck layout the list lists all four of the
    # unit's decks (stock lists VisibleDeckCount, 2 there, while Engine counts four), never shows a copy
    # and takes a single remaining row at once. The press comes from the SYNC hold, LOAD's double press
    # and the browse knob's double press (BrowseEncoder hands deckAction.instantDouble to
    # ActionWithGridCueEdit, the only double action any module gives it); DeckAction and
    # BrowseEncoder stay stock (#147, #157). Everywhere else scInstantDoubleAction returns stock's.
    def id_action(how):
        return (f"globalConfig.scInstantDoubleAction ? globalConfig.scInstantDoubleAction(deckConfig, deckAction.instantDouble, {how})"
                " : deckAction.instantDouble")
    out["ControlSurfaceModules/ControlSurfaceModules/GlobalAssignmentConfig.qml"] = [(
        "    readonly property bool canLoadOrInstantDouble: trackSelectedInBrowseView || waveformIsForeground\n",
        "    readonly property bool canLoadOrInstantDouble: trackSelectedInBrowseView || waveformIsForeground\n"
        "    property var scInstantDoubleAt: ({})\n"
        "    // how: 1 SYNC hold, 2 LOAD double press, 3 browse knob double press (for the debug log)\n"
        "    function scInstantDoubleAction(deck, stock, how) {\n"
        "        if ([\"JP07\", \"JP08\", \"JP13\", \"JP14\"].indexOf(Config.device.name) < 0) return stock\n"
        "        return function () {\n"
        "            const n = parseInt(deck.activeDeckIndex), now = Date.now()\n"
        "            const p = Planck.getProperty(\"/GUI/Scripted/EngineXInstantDouble\" + n)\n"
        "            if (!p || !p.translator) return stock() // no GUI side: stock\n"
        "            if (now - (scGlobalConfig.scInstantDoubleAt[n] || 0) < 1000) return // stock's guard\n"
        "            scGlobalConfig.scInstantDoubleAt[n] = now\n"
        "            const h = Planck.getProperty(\"/GUI/Scripted/EngineXInstantDoubleHow\")\n"
        "            if (h && h.translator) h.translator.value = how / 4\n"
        "            p.translator.state = false\n"
        "            p.translator.state = true\n"
        "        }\n"
        "    }\n",
    )]
    out["ControlSurfaceModules/ControlSurfaceModules/Sync.qml"].append((
        "                    case Action.InstantDouble:\n                        return deckAction.instantDouble\n",
        f"                    case Action.InstantDouble:\n                        return {id_action(1)}\n",
    ))
    out["ControlSurfaceModules/ControlSurfaceModules/Load.qml"] = [(
        "            doubleAction: deckAction.instantDouble\n", f"            doubleAction: {id_action(2)}\n")]
    out["ControlSurfaceModules/ControlSurfaceModules/private/ActionWithGridCueEdit.qml"] = [(
        "import InputAssignment 0.1\n", "import InputAssignment 0.1\nimport QtQml 2.12\n"), (
        "    singleEnabled: true\n    holdEnabled: true\n",
        "    singleEnabled: true\n    holdEnabled: true\n"
        "    Component.onCompleted: if (doubleAction && globalConfig.scInstantDoubleAction)\n"
        "        doubleAction = globalConfig.scInstantDoubleAction(deckConfig, doubleAction, 3)\n",
    )]
    picker = ROOT + "Views/RemoteDeckPicker/"
    # scRole: the unit's own decks in the 4-deck layout ("" otherwise, and every rule below is off).
    out[picker + "LocalData.qml"] = [(
        "    property bool isValid: isAnalyzed &&\n",
        "    property bool scNoCopies: false\n"
        "    property string scRole: \"\"\n"
        "    readonly property bool scCopy: scRole !== \"\" && scRole.indexOf(String(deckIndex)) < 0\n"
        "    property bool isValid: !(scNoCopies && scCopy) && isAnalyzed &&\n",
    )]
    # The other unit's copies: blocked by it (its Engine and ours read the stock flag), and its copy
    # of a deck of ours sits in that deck's slot holding that deck's file, before the block too.
    out[picker + "RemoteData.qml"] = [
        ("    property bool isValid: {\n",
         "    property bool scNoCopies: false\n"
         "    property string scRole: \"\"\n"
         "    property bool scBlocked: scBlockedRetriever.result ? scBlockedRetriever.result : false\n"
         "    JsonRetriever {\n"
         "        id: scBlockedRetriever\n"
         "        path: \"/Engine/Deck%1/Track/InstantDoubleBlocked\".arg(deckIndex)\n"
         "        type: \"state\"\n"
         "        remoteUuid: remoteData.remoteUuid\n"
         "    }\n"
         "    readonly property bool scOurSlot: scRole !== \"\" && scRole.indexOf(String(deckIndex)) >= 0\n"
         "    readonly property QObjProperty pScOurLoaded: scOurSlot ? Planck.getProperty(\"/Engine/Deck%1/Track/SongLoaded\".arg(deckIndex)) : null\n"
         "    readonly property QObjProperty pScOurPath: scOurSlot ? Planck.getProperty(\"/Engine/Deck%1/Track/TrackNetworkPath\".arg(deckIndex)) : null\n"
         "    function scFile(p) {\n"
         "        let f = String(p || \"\")\n"
         "        f = f.slice(f.lastIndexOf(\"/\") + 1)\n"
         "        try { f = decodeURIComponent(f) } catch (e) {}\n"
         "        return f.normalize ? f.normalize(\"NFC\") : f\n"
         "    }\n"
         "    readonly property bool scMirror: !!(pScOurLoaded && pScOurLoaded.translator && pScOurLoaded.translator.state\n"
         "        && pScOurPath && pScOurPath.translator) && scFile(trackNetworkPath) !== \"\" && scFile(trackNetworkPath) === scFile(pScOurPath.translator.string)\n"
         "    readonly property bool scCopy: scRole !== \"\" && (scBlocked || scMirror)\n"
         "    // The state the rule reads, not arrived yet (JsonRetriever.scRefill asks for it again).\n"
         "    readonly property bool scUnfilled: [isAnalyzedRetriever, trackNetworkPathRetriever, trackNameRetriever, scBlockedRetriever]\n"
         "        .some(r => !!r.pRemoteProperty && r.value === \"\")\n"
         "    function scRefill() {\n"
         "        for (const r of [isAnalyzedRetriever, trackNetworkPathRetriever, trackNameRetriever, scBlockedRetriever]) r.scRefill()\n"
         "    }\n"
         "    property bool isValid: {\n"),
        ("        isAnalyzed && (trackDevice === localSourceDevice || streamingOK)\n",
         "        !(scNoCopies && scCopy) && isAnalyzed && (trackDevice === localSourceDevice || streamingOK)\n"),
    ]
    no_copies = ("scNoCopies: selectionDialog.scRole !== \"\" && selectionDialog.context === RemoteDeckPickerContext.InstantDouble\n"
                 "                    scRole: selectionDialog.scRole\n")
    # The other unit's state for one path: stock registers each path once, and one registered while
    # that unit was still starting (after a restart) never fills. Then its decks counted for neither the
    # list nor Engine's own Instant Double, which reads the same state (id-1130 round 3). Register it
    # again until it fills: Unregister, then Register, each cleared first (a repeated value is no change).
    out[picker + "JsonRetriever.qml"] = [(
        '        onTriggered: if (typeof getNecessaryProperty === "function") getNecessaryProperty()\n    }\n',
        '        onTriggered: if (typeof getNecessaryProperty === "function") getNecessaryProperty()\n    }\n'
        "\n"
        "    property int scRefills: 0\n"
        "    function scRefill() {\n"
        "        const u = remoteUuid ? Planck.getProperty(\"/RemoteState/%1/Unregister\".arg(remoteUuid)) : null\n"
        "        if (!pRemoteProperty || value !== \"\" || !path || !u || !u.translator\n"
        "            || !pRemoteStateAdapterRegister || !pRemoteStateAdapterRegister.translator) return\n"
        "        u.translator.string = \"\"\n"
        "        u.translator.string = path\n"
        "        pRemoteStateAdapterRegister.translator.string = \"\"\n"
        "        pRemoteStateAdapterRegister.translator.string = path\n"
        "        scRefills = scRefills + 1\n"
        "    }\n"
        "    Timer {\n"
        "        interval: Math.min(30000, 1000 << Math.min(scRefills, 5))\n"
        "        running: !!pRemoteProperty && value === \"\"\n"
        "        repeat: true\n"
        "        onTriggered: scRefill()\n"
        "        onRunningChanged: if (!running) scRefills = 0\n"
        "    }\n",
    )]
    out[picker + "RemoteDeckPickerDeck.qml"] = [(
        "        pDeckInformation.translator.string = jsonMessage\n",
        "        if (typeof selectionDialog !== \"undefined\" && selectionDialog && selectionDialog.scIdPicked) selectionDialog.scIdPicked(entry.itemData)\n"
        "        pDeckInformation.translator.string = jsonMessage\n")]
    out[picker + "RemoteDeckPicker.qml"] = [
        ("import Embedded\n", "import Embedded\nimport Common\n"),
        ('    decorator: "PLAYER %1: %2".arg(playerName).arg(sourceString)\n',
         '    decorator: "PLAYER %1: %2".arg(playerName).arg(sourceString)\n' + ID_PICKER),
        ("        id: selection\n", "        id: selection\n        Component.onCompleted: selectionDialog.scSelection = selection\n"),
        ("                    visualPositioningDelayer.restart()\n                }\n",
         "                    visualPositioningDelayer.restart()\n                    scOnlyRow.restart()\n                }\n"),
        ("        Timer {\n            id: globalIndexUpdateDelayer\n",
         "        Timer {\n"
         "            id: scOnlyRow\n"
         "            interval: 150\n"
         "            onTriggered: {\n"
         "                if (!selectionDialog.shown || selectionDialog.context !== RemoteDeckPickerContext.InstantDouble) return\n"
         "                var rows = []\n"
         "                var players = getPlayers()\n"
         "                for (var i = 0; i < players.length; ++i) {\n"
         "                    if (typeof players[i].getDeck !== \"function\") continue\n"
         "                    var count = players[i].deckCount !== undefined ? players[i].deckCount : 4\n"
         "                    for (var d = 0; d < count; ++d) {\n"
         "                        var deck = players[i].getDeck(d)\n"
         "                        if (deck && deck.itemData && deck.itemData.isValid) rows.push(deck)\n"
         "                    }\n"
         "                }\n"
         "                selectionDialog.scIdLog(\"list\", {deck: selectionDialog.targetDeck, rows: rows.length, take: rows.length === 1}, selectionDialog.scIdDecks(selectionDialog.targetDeck))\n"
         "                if (rows.length === 1) rows[0].triggerSelection()\n"
         "            }\n"
         "        }\n\n"
         "        Timer {\n            id: globalIndexUpdateDelayer\n"),
        ("                    targetDeck: selectionDialog.targetDeck\n",
         "                    targetDeck: selectionDialog.targetDeck\n                    " + no_copies),
        ('                    remoteUuid: uuid ? uuid : ""\n',
         '                    remoteUuid: uuid ? uuid : ""\n                    ' + no_copies),
        # This unit's own Layer B is Deck 3 or 4 there, and Engine counts all four decks.
        ("                deckCount: visibleDeckCount\n",
         "                deckCount: selectionDialog.scRole !== \"\" ? 4 : visibleDeckCount\n"),
    ]
    # #49: a swipe loads the role's own decks (1+3: left 1, right 3), not the stock
    # left/right layer deck. Only "Deck N" actions; Prepare List etc. stay stock.
    for side, right in (("left", "false"), ("right", "true")):
        a = side + "Actions"
        # #224: share the left-action template with Deck 2, including Stems-list exclusion.
        swipe_edits = [
            (f"    readonly property list<string> actionLabels: {a}.map(action => action.display.label)\n",
             '    property bool scStemBusy: false\n'
             '    readonly property bool scStem: !(typeof trackList !== "undefined" && trackList && trackList.isStemsList) && !Planck.librarianController.devicesController.isCurrentDeviceNetworkDrive && ((row.isStreamingTrack || row.streamingProviderName || /^streaming:\\/\\//i.test(String(row.modelData && row.modelData.uri || ""))) ? !(typeof root !== "undefined" && root && root.scScope === "tidal" && root.scTidalLoggedIn) && (row.modelData && row.modelData.uri ? /^streaming:\\/\\/TIDAL\\/Track\\/\\d+$/.test(String(row.modelData.uri)) : !!(row.modelData && row.modelData.trackId > 0 && Planck.librarianController && Planck.librarianController.collectionController && Planck.librarianController.collectionController.getTrackUrisFromUniversalIds && /(?:^|[?&\\r\\n])uri=streaming:\\/\\/TIDAL\\/Track\\/(\\d+)(?:#streaming%3A%2F%2FTIDAL%2FTrack%2F\\1)?(?:$|[\\r\\n])/.test(String(Planck.librarianController.collectionController.getTrackUrisFromUniversalIds([row.modelData.trackId]) || "")))) : !(typeof root !== "undefined" && root && root.scIsAZ04) && !!(row.modelData && row.modelData.trackId > 0)) && !leftActions.some(action => /stem/i.test(String(action.display && action.display.label || "")))\n'
             f"    readonly property int scDeck: root.scSwipeDeck({right})\n"
             "    function scLabel(s) { return scDeck > 0 ? String(s).replace(/\\d+/, scDeck) : s }\n"
             f"    readonly property list<string> actionLabels: {a}.map(action => /^stems?$/i.test(String(action.display && action.display.label || \"\")) ? root.scT(\"Stems\") : scLabel(action.display.label)).concat(scStem ? [root.scT(\"Stems\")] : [])\n"),
            (f"    readonly property list<string> actionCommitMessages: {a}.map(action => action.display.commitMessage)\n",
             f"    readonly property list<string> actionCommitMessages: {a}.map(action => /^stems?$/i.test(String(action.display && action.display.label || \"\")) ? root.scT(scStemBusy ? \"Please wait...\" : \"Stems\") : scLabel(action.display.commitMessage)).concat(scStem ? [root.scT(scStemBusy ? \"Please wait...\" : \"Stems\")] : [])\n"),
            (f"    readonly property list<color> actionColors: {a}.map(action => action.display.color)\n",
             f"    readonly property list<color> actionColors: {a}.map(action => action.display.color).concat(scStem ? [Style.systemBlue01Color] : [])\n"),
            (f"        {a}[actionIndex].trigger(row.index)\n",
             "        if (actionIndex >= leftActions.length || /stem/i.test(String(leftActions[actionIndex].display && leftActions[actionIndex].display.label || \"\"))) {\n"
             "            // streamed rows go through the gateway; local USB/SD tracks are rendered by Engine itself (also via the stock Stem entry)\n"
             "            scStemBusy = false\n"
             "            const scStemmed = root.scStemStream(row.modelData.trackId)\n"
             "            scStemBusy = scStemmed === \"busy\"\n"
             # Stock read the message before the trigger, when the answer was not known yet.
             "            textCommitValid = actionCommitMessages[actionIndex]\n"
             '            if (!scStemmed && !(row.isStreamingTrack || row.streamingProviderName || /^streaming:\\/\\//i.test(String(row.modelData && row.modelData.uri || "")) || /uri=streaming:\\/\\//i.test(String(Planck.librarianController && Planck.librarianController.collectionController && Planck.librarianController.collectionController.getTrackUrisFromUniversalIds ? Planck.librarianController.collectionController.getTrackUrisFromUniversalIds([row.modelData.trackId]) : "")))) Planck.librarianController.stemsQueueManager.startRenderTracks(String(row.modelData.trackId))\n'
             f"        }} else if (scDeck > 0 && /\\d/.test({a}[actionIndex].display.label)) {{\n"
             "            trackList.pCurrentIndex.translator.unnormalized = row.index\n"
             "            Planck.getProperty(\"/Client/Librarian/LoadToDeck%1\".arg(scDeck)).translator.state = true\n"
             f"        }} else {a}[actionIndex].trigger(row.index)\n"),
            ("    textSwipeInvalid: ((readyToCommit", "    textSwipeInvalid: scDeck > 0 ? \"\" : ((readyToCommit"),
        ]
        out[ROOT + f"Views/BrowseView/Components/Components/Swipe{side.title()}Item.qml"] = [
            (old.replace("leftActions", a), new.replace("leftActions", a))
            for old, new in swipe_edits
        ]
    # #171 uses the stock Mixer Menu -> Channels -> Input selectors. Its
    # C++ labels need the same live dictionary as the QML literals.
    out[ROOT + "Views/MixerMenu/Pages/ChannelsPageItems/InputSelect.qml"] = [
        ("property MixerMenuChannelSection controller",
         '''property MixerMenuChannelSection controller
    // SC LIVE 4 Bluetooth/Computer routes are unverified. Keep native indices
    // when filtering the visible options, including the original icon mapping.
    readonly property var scInputIndexes: {
        const result = []
        if (controller) for (let i = 0; i < controller.inputs.length; i++) {
            const name = controller.inputs[i]
            if (Config.device.name !== "JP21" || name === "Engine" || name === "Line In") result.push(i)
        }
        return result
    }
    readonly property string scAuxChannel: Config.device.name === "JP21" && Config.audio.hasSoftwareLineIn && inputSelect.controller
        ? (String(inputSelect.controller.title).match(/[34]/) || [""])[0] : ""
    readonly property var scAuxLine: scAuxChannel ? Planck.getProperty("/Engine/Mixer/Channel" + scAuxChannel + "/Line") : null
    readonly property bool scAuxLineActive: !!scAuxLine && !!scAuxLine.translator && scAuxLine.translator.state'''),
        ('text: "Input"', 'text: root.scT("Input")'),
        ("inputSelect.controller.selectInput(index)",
         '''const nativeIndex = inputSelect.scInputIndexes[index]
            inputSelect.controller.selectInput(nativeIndex)
            // An empty channel's native currentInput can remain Engine while
            // Line is true. Clear that native switch explicitly on Engine.
            if (scAuxLine && scAuxLine.translator && inputSelect.controller.inputs[nativeIndex] === "Engine")
                scAuxLine.translator.state = false'''),
        ("labelText: inputSelect.controller.currentInput",
         'labelText: root.scT(inputSelect.scAuxLineActive ? "Line In" : inputSelect.controller.currentInput)'),
        ("i < inputSelect.controller.inputs.length", "i < inputSelect.scInputIndexes.length"),
        ("optionName: inputSelect.controller.inputs[i],",
         'optionName: root.scT(inputSelect.controller.inputs[inputSelect.scInputIndexes[i]]),'),
        ("optionIcon: inputSelect.controller.inputIcons[i],",
         "optionIcon: inputSelect.controller.inputIcons[inputSelect.scInputIndexes[i]],"),
    ]
    out[ROOT + "Views/MixerMenu/MixerMenu.qml"] = [
        ("text: modelData.title", 'text: root.scT(modelData.title)'),
    ]
    # Stock settings a board flag hides although Engine registers the property on every
    # board measured (JP07, JP11, JP13, JC11, NH08 in the #77 sandbox dump). Each gate
    # keeps its flag and adds the property check, so a board without it stays stock.
    silent = '!!(Planck.getProperty("/Engine/Deck1/SilentCue") && Planck.getProperty("/Engine/Deck1/SilentCue").translator)'
    for rel, fixes in {
        # Silent Cue: the Censor button mutes the deck instead of reversing it.
        prefs + "Entries/CensorBehavior.qml": [
            ("active: Config.device.hasSilentCue\n", f"active: Config.device.hasSilentCue || {silent}\n")],
        "ControlSurfaceModules/ControlSurfaceModules/DeckAssignmentConfig.qml": [(
            "readonly property bool censorIsSilentCue: Config.device.hasSilentCue &&\n",
            'readonly property QObjProperty pSilentCueProbe: Planck.getProperty(activeDeckPath + "SilentCue")\n'
            "    readonly property bool censorIsSilentCue: (Config.device.hasSilentCue ||\n"
            "        !!(pSilentCueProbe && pSilentCueProbe.translator)) &&\n")],
        # PRIME GO and Mixstream Pro have Engine's limiter (Config.audio.hasLimiter,
        # Off / 0-18 dB) but not its setting.
        prefs + "Entries/MasterLimiter.qml": [
            ("active: Config.ui.preferences.hasMasterLimiter\n",
             "active: Config.ui.preferences.hasMasterLimiter || Config.audio.hasLimiter\n")],
        # Stock TransitionFxEnable stays untouched in Control Center (active when
        # hasTransitionFx && !hasHardwareFaderFxButtons); UPFADER_ECHO_TILE hides itself there,
        # while Settings -> Mixer keeps Off / All Faders / Upfader Only synced with it.
        v + "StatusBar/Buttons/TransitionFxButton.qml": [
            ("    visible: Config.audio.fx.hasTransitionFx && transitionFx && !Config.ui.hasTransitionFxSelectionPopup\n",
             '    visible: Config.audio.fx.hasTransitionFx && transitionFx && !Config.ui.hasTransitionFxSelectionPopup && (typeof root === "undefined" || !root || root.scHasMixer)\n'),
        ],
        prefs + "Entries/TransitionFxSection.qml": [
            ('        TransitionFxSelectEffect {\n            view: transitionFx.view\n        }',
             '        TransitionFxSelectEffect {\n            view: transitionFx.view\n        }\n        ListEntry {\n            text: "Trigger Source"\n            visible: typeof root !== "undefined" && root && root.scHasMixer\n            readonly property var vfx: transitionFx.view\n            values: ["Off", "All Faders", "Upfader Only"]\n            currentValue: vfx ? (!vfx.enabled ? "Off" : (vfx.triggerSource === 1 ? "Upfader Only" : "All Faders")) : (root.scUpfaderEcho ? "Upfader Only" : "Off")\n            onSelected: function(index) {\n                const on = index !== 0\n                root.scUpfaderEcho = on\n                root.scSetTransitionFx(vfx, on, index === 2)\n                root.scCall("upfaderEcho=" + (on ? "1" : "0"))\n            }\n        }'),
        ],
        prefs + "Entries/Base/PrefsSliderEntry.qml": [
            ("            text: entry.sliderValueText\n", "            text: root.scT(entry.sliderValueText)\n"),
        ],
        prefs + "Entries/OutputEQ.qml": [
            ('        buttonText: "Open"\n', '        buttonText: root.scT("Open")\n'),
        ],
        v + "MixerMenu/Pages/OutputPage/Items/MixerMenuOutputEQEntry.qml": [
            ('        buttonText: "Open"\n', '        buttonText: root.scT("Open")\n'),
        ],
        v + "ControlCenter/Tabs/ControlCenter/Entries/Range/StringListTranslatorRangeSelector.qml": [
            ("    text: `Deck ${deckIndex}`\n", '    text: root.scT("Deck " + deckIndex)\n'),
        ],
        prefs + "Entries/TransitionFxRate.qml": [
            ("        text: `${effectName} ${rateParamName}`\n", "        text: root.scT(`${effectName} ${rateParamName}`)\n"),
        ],
        prefs + "Entries/TransitionFxSecondaryParam.qml": [
            ("        text: `${effectName} ${secondaryParamName}`\n", "        text: root.scT(`${effectName} ${secondaryParamName}`)\n"),
        ],
        prefs + "Entries/MicAttenuationIndividual.qml": [
            ("                text: `Mic ${index + 1} Attenuation`\n", "                text: root.scT(`Mic ${index + 1} Attenuation`)\n"),
        ],
        prefs + "Entries/MicAttenuationSoftware.qml": [
            ("                text: `Mic${micNumber} Attenuation`\n", "                text: root.scT(`Mic${micNumber} Attenuation`)\n"),
        ],
        prefs + "Entries/MicThreshold.qml": [
            ("    text: `${name}${type} Threshold`\n", "    text: root.scT(`${name}${type} Threshold`)\n"),
        ],
        prefs + "Entries/MicFxSecondaryParam.qml": [
            ("        text: `${effectName} ${secondaryParamName}`\n", "        text: root.scT(`${effectName} ${secondaryParamName}`)\n"),
        ],
        prefs + "Entries/MicFxSpeed.qml": [
            ("        text: `${effectName} Speed`\n", "        text: root.scT(`${effectName} Speed`)\n"),
        ],
        v + "MixerMenu/Pages/ChannelsPageItems/ChannelSectionHeader.qml": [
            ("        text: header.controller.title\n", "        text: root.scT(header.controller.title)\n"),
        ],
        v + "MixerMenu/Pages/MicrophonePage/Items/MixerMenuMicFxSecondaryParam.qml": [
            ("        label: `${entry.effectName} ${entry.secondaryParamName}`\n", "        label: root.scT(`${entry.effectName} ${entry.secondaryParamName}`)\n"),
        ],
        v + "MixerMenu/Pages/MicrophonePage/Items/MixerMenuMicFxSpeed.qml": [
            ("        label: `${entry.effectName} Speed`\n", "        label: root.scT(`${entry.effectName} Speed`)\n"),
        ],
        "Skins/UIKit/Elements/Settings/Entries/SwitchEntry.qml": [
            ("        onToggled: parent.clicked()\n",
             "        Component.onCompleted: if (checked !== checkedExternally) checked = checkedExternally\n"
             "        onCheckedExternallyChanged: if (checked !== checkedExternally) checked = checkedExternally\n"
             "        onToggled: {\n"
             "            parent.clicked()\n"
             "            if (checked !== checkedExternally) checked = checkedExternally\n"
             "        }\n"),
        ],
        "Skins/UIKit/Elements/Settings/Entries/ListEntry.qml": [
            ("function isSelected(text) {", "function isSelected(value) {"),
            ("return entry.currentValues === text\n", "return entry.currentValues === value\n"),
            ("entry.currentValues.includes(text)", "entry.currentValues.includes(value)"),
            ("                        text: modelData\n", "                        text: Math.scI18n ? Math.scI18n.t(modelData) : modelData\n"),
            ("down: pressed || isSelected(text)", "down: pressed || isSelected(modelData)"),
            ("if (isSelected(text) && entry.defaultIndex", "if (isSelected(modelData) && entry.defaultIndex"),
            ("                text: control.textFromValue(control.value, control.locale)\n", "                text: Math.scI18n ? Math.scI18n.t(control.textFromValue(control.value, control.locale)) : control.textFromValue(control.value, control.locale)\n"),
        ],
        "Skins/UIKit/Elements/RadioSlider.qml": [
            ("                    text: modelData\n", "                    text: Math.scI18n ? Math.scI18n.t(modelData) : modelData\n"),
            ("                    color: control.currentValue === text ? control.activeTextColor : Style.font01Color\n", "                    color: control.currentValue === modelData ? control.activeTextColor : Style.font01Color\n"),
        ],
    }.items():
        assert not isinstance(out.get(rel), str), rel
        out.setdefault(rel, []).extend(fixes)
    # UI Scale < 100 %: uiContainer and the Overlay holding Control Center and popups are
    # defaultScreenSize * 100 / scale; views sized to defaultScreenSize covered only its
    # top-left part and the Drawer's modal dim showed as a bare band right and below.
    # These files run in main.qml's context (productLayoutComponent: EmbeddedView {}),
    # which sees `root` but not EmbeddedMain's ids: use its stock alias for uiContainer.
    W, H = f"planckQuickView.defaultScreenSize.width", f"planckQuickView.defaultScreenSize.height"
    ui = 'typeof root !== "undefined" && root && root.transformed'
    UW, UH = f"({ui} ? root.transformed.width : {W})", f"({ui} ? root.transformed.height : {H})"
    size = [(f"width: {W}\n", f"width: {UW}\n"), (f"height: {H}\n", f"height: {UH}\n")]
    scaled = PatchDict({
        v + "ControlCenter/ControlCenter.qml": size + [(f"height: {H} +", f"height: {UH} +")],
        v + "ControlCenter/ControlCenterTabView.qml": [(f"{H} - height", f"{UH} - height")],
        v + "StatusBar/AbstractStatusBar.qml": [(f"dragPosition * {H}", f"dragPosition * {UH}")],
        v + "EmbeddedBase.qml": [(f"implicitWidth: {W}\n", f"implicitWidth: {UW}\n"), (f"implicitHeight: {H}\n", f"implicitHeight: {UH}\n")],
        v + "StorageMode/StorageModeOverlay.qml": size,
        ROOT + "Items/Pads/PadModeSelectDialogue.qml": size,
        prefs + "Entries/private/ColorWheelDialog.qml": size,
        # Settings -> Device -> Pad LED Brightness also dims the on-screen pads.
        ROOT + "Items/Pads/Pads.qml": [("id: pads\n", "id: pads\n    opacity: typeof root !== \"undefined\" && root && root.scLedBrightness ? Math.max(0.2, Math.min(1, root.scLedBrightness / 100)) : 1\n")],
    })
    scaled[v + "ControlCenter/ControlCenter.qml"].extend([
        ("    // Only to reset the GUI state", MAESTRO_CONTROL_CENTER + "    // Only to reset the GUI state"),
        ("    onOpenedChanged: {\n", "    onOpenedChanged: {\n        if (opened) scUpdateMaestroTab()\n"),
    ])
    scaled[v + "ControlCenter/ControlCenterTabView.qml"].append((
        'icon.source: Qt.resolvedUrl(`Base/img/${modelData.toLowerCase()}.png`)',
        'icon.source: Qt.resolvedUrl(`Base/img/${modelData === "MaestroDMX" ? "settings" : modelData.toLowerCase()}.png`)',
    ))
    scaled[v + "MainView/Fx/DJFxSelectCarousel.qml"] = size
    # Keep the stock carousel, entries, controls and native popup selection.
    # A touch tap latches it open; the hardware Selecting property is a
    # momentary hold on consoles with a physical Sweep FX button.
    scaled[v + "MainView/Fx/SweepFxSelectCarousel.qml"] = [
        ('Loader {\n', '''Loader {
    id: scSweepCarousel
    readonly property bool scTouchOpen: Config.audio.fx.hasNHFx && typeof root !== "undefined" && root.scMixstreamSweepOpen
'''),
        ('visible: view.popup.visible\n', 'visible: view.popup.visible || scSweepCarousel.scTouchOpen\n'),
        ('hasCloseButton: view.popup.hasCloseButton\n', 'hasCloseButton: view.popup.hasCloseButton || scSweepCarousel.scTouchOpen\n'),
        ('onAccepted: result => view.popup.select(result)\n', '''onAccepted: result => {
            if (scSweepCarousel.scTouchOpen) {
                // Native model order differs from SweepEffect's wire values.
                // The hold-button adapter has no active selection on a touch
                // tap; write the same native Type property as SweepFxSelect.
                const types = {"Filter": 1, "Wash": 2, "Dub Echo": 3, "Noise": 5, "Filter Roll": 4}
                const type = types[view.popup.entries[result]]
                if (type !== undefined) for (let ch = 1; ch <= 2; ch++) {
                    const p = Planck.getProperty("/Engine/Mixer/Channel" + ch + "/SweepFx/Type")
                    if (p && p.translator) p.translator.unnormalized = type
                }
                root.scMixstreamSweepOpen = false
            } else view.popup.select(result)
        }
'''),
        ('onRejected: view.popup.abort()\n', '''onRejected: {
            if (scSweepCarousel.scTouchOpen) root.scMixstreamSweepOpen = false
            view.popup.abort()
        }
'''),
    ]
    # #166 / #261 / #286: compact Numark decks (NH08/NH08S/NH10) have four pads.
    # When Beat Jump bank is enabled, show performance pads (row 1) and Beat Jump (row 2)
    # simultaneously without sacrificing either. Sweep FX is a single "△" button that opens
    # stock's Sweep FX popup when tapped; the Stems EQ switch is a Settings -> Playback row
    # (STEMS_EQ_DECKS_ENTRY), so the Pad bar keeps only what the pads need.
    old_pads_layout = '''        GridLayout {
            id: padsLayout
            objectName: "Deck_Pads_Layout"

            columns: isWideLayout ? 8 : 4
            columnSpacing: 4
            rowSpacing: 4
            Layout.leftMargin: padViewDeckModeSelect.showModeSelectUI && !isPadLayoutMirrored ? 0 : 16
            Layout.rightMargin: padViewDeckModeSelect.showModeSelectUI && isPadLayoutMirrored ? 0 : 16
            Layout.topMargin: 16
            Layout.bottomMargin: 16
            Layout.fillWidth: true

            readonly property string padViewMode: padViewDeckModeSelect.padViewMode

            Repeater {
                model: pads.padViewDeckModeSelect.padViews.length

                Pad {
                    objectName: "Deck_Pad"
                    Layout.fillWidth: true
                    implicitHeight: 32

                    required property int index
                    readonly property PadViewInterface view: pads.padViewDeckModeSelect.padViews[index]
                    model: view.model
                    padStyle: view.padStyle
                }
            }
        }
    }
}'''
    new_pads_layout = '''        // Mixstream-only controls are created only there: stock rebuilds Pads at every layer switch (#222).
        Loader {
            visible: pads.scMixstream
            active: pads.scMixstream
            Layout.preferredWidth: 44
            Layout.fillHeight: true
            Layout.leftMargin: isPadLayoutMirrored ? 0 : 16
            Layout.rightMargin: isPadLayoutMirrored ? 16 : 0
            Layout.topMargin: pads.scMixstream ? 4 : 16
            Layout.bottomMargin: pads.scMixstream ? 4 : 16
            sourceComponent: Button {
                objectName: "MixstreamSweepFx" + pads.deckIndex
                padding: 0
                font.pixelSize: 18
                text: "△"
                enabled: Config.ui.hasSweepFxSelectionPopup
                background: Rectangle {
                    color: parent.down ? Style.surface03Color : Style.surface02Color
                    radius: 4
                    border.width: 1
                    border.color: Style.surface03Color
                }
                onClicked: root.scMixstreamSweepOpen = true
            }
        }

        ColumnLayout {
            Layout.fillWidth: true
            Layout.fillHeight: true
            Layout.leftMargin: padViewDeckModeSelect.showModeSelectUI && !isPadLayoutMirrored ? 0 : 16
            Layout.rightMargin: padViewDeckModeSelect.showModeSelectUI && isPadLayoutMirrored ? 0 : 16
            Layout.topMargin: pads.scMixstream ? 4 : 16
            Layout.bottomMargin: pads.scMixstream ? 4 : 16
            spacing: pads.scBeatJumpBank ? 3 : 0

            GridLayout {
                id: padsLayout
                objectName: "Deck_Pads_Layout"

                columns: isWideLayout ? 8 : 4
                columnSpacing: 4
                rowSpacing: 4
                Layout.fillWidth: true

                readonly property string padViewMode: padViewDeckModeSelect.padViewMode

                Repeater {
                    model: pads.padViewDeckModeSelect.padViews.length

                    Pad {
                        objectName: "Deck_Pad"
                        Layout.fillWidth: true
                        implicitHeight: 32

                        required property int index
                        readonly property PadViewInterface view: pads.padViewDeckModeSelect.padViews[index]
                        model: view.model
                        padStyle: view.padStyle
                        scDeckIndex: pads.deckIndex
                        scPadMode: padsLayout.padViewMode
                        scSlotIndex: index
                    }
                }
            }

            RowLayout {
                objectName: "MixstreamBeatJumpBank" + pads.deckIndex
                visible: pads.scBeatJumpBank
                Layout.fillWidth: true
                Layout.fillHeight: true
                spacing: 4
                Repeater {
                    model: pads.scBeatJumpBank ? [
                        {label: "Jump −", action: "JumpBack"},
                        {label: "Jump +", action: "JumpForward"},
                        {label: "½", action: "BeatJumpHalve"},
                        {label: "×2", action: "BeatJumpDouble"}
                    ] : []
                    delegate: Button {
                        required property var modelData
                        objectName: "Mixstream" + modelData.action + pads.deckIndex
                        Layout.fillWidth: true
                        Layout.fillHeight: true
                        leftPadding: 4; rightPadding: 4; topPadding: 0; bottomPadding: 0
                        font.pixelSize: 13
                        font.bold: true
                        background: Rectangle {
                            color: parent.down ? Style.surface03Color : Style.surface02Color
                            radius: 4
                            border.width: 1
                            border.color: Style.surface03Color
                        }
                        text: typeof root !== "undefined" && root.scT ? root.scT(modelData.label) : modelData.label
                        onClicked: pads.scJump(modelData.action)
                    }
                }
            }
        }
    }
}'''
    scaled[ROOT + "Items/Pads/Pads.qml"].extend([
        ('    required property int deckIndex\n', '''    required property int deckIndex
    readonly property bool scMixstream: Config.audio.fx.hasNHFx
    readonly property bool scBeatJumpBank: scMixstream && Config.audio.deck.hasBeatJump && typeof root !== "undefined" && !!root.scBeatJumpPads
    function scJump(action) {
        const p = Planck.getProperty("/Engine/Deck" + deckIndex + "/Track/BeatJump/" + action)
        if (p && p.translator) p.translator.state = true
    }
'''),
        (old_pads_layout, new_pads_layout),
    ])
    # Pad LED Brightness on the hardware pads. The controller QML runs in its own engine
    # (no `root`), so its one GlobalAssignmentConfig reads ledBrightness from stream-sync
    # and the pad LEDs scale what ColorOutputAssignment sends.
    scaled["ControlSurfaceModules/ControlSurfaceModules/GlobalAssignmentConfig.qml"] = [(
        '    objectName: "Global Assignment Config"\n',
        '    id: scGlobalConfig\n'
        '    objectName: "Global Assignment Config"\n'
        '    property real scPadBrightness: 1\n'
        '    property bool scPadBrightnessLive: false\n'
        '    property var scPollXhr: null\n'
        '    property string scPollDigest: ""\n'
        '    property var pPadBrightness: Planck.getProperty("/GUI/Scripted/EngineXPadBrightness")\n'
        '    readonly property real scPadBrightnessSignal: pPadBrightness && pPadBrightness.translator ? pPadBrightness.translator.value : 0\n'
        '    onScPadBrightnessSignalChanged: scSyncPadBrightnessFromState()\n'
        '    property bool scSwapLoopOrder: false\n'
        '    property bool scPitchBendBeatJump: false\n'
        '    // Beat Jump pad mode on every non-Mixstream board (Shift + LOOP): bit n is set while /Engine/Deck<n>/ is in it.\n'
        '    // Controller engine only: an Engine restart clears it; per deck: a Layer or 4-deck switch keeps it.\n'
        '    // The setting comes from /GUI/Scripted/EngineXBeatJumpPads (0 not published yet, 0.5 Off, 1 On; the 500 ms\n'
        '    // timer reads it) or else the 10 s HTTP poll; it is Off by default on every board.\n'
        '    readonly property bool scBeatJumpHardware: ["NH08", "NH08S", "NH10"].indexOf(String(Config.device.name)) < 0\n'
        '    property var pBeatJumpPads: scBeatJumpHardware ? Planck.getProperty("/GUI/Scripted/EngineXBeatJumpPads") : null\n'
        '    property real scBeatJumpPadsState: 0\n'
        '    property bool scBeatJumpPadsPolled: false\n'
        '    readonly property bool scBeatJumpPads: scBeatJumpHardware && (scBeatJumpPadsState > 0 ? scBeatJumpPadsState > 0.75 : scBeatJumpPadsPolled)\n'
        '    property int scBeatJumpDecks: 0\n'
        '    onScBeatJumpPadsChanged: if (!scBeatJumpPads) scBeatJumpDecks = 0\n'
        '    function scBeatJumpBit(deckPath) {\n'
        '        const m = /^\\/Engine\\/Deck([1-4])\\//.exec(String(deckPath || ""))\n'
        '        return m ? 1 << parseInt(m[1]) : 0\n'
        '    }\n'
        '    function scSetBeatJump(deckPath, on) {\n'
        '        const bit = scBeatJumpBit(deckPath)\n'
        '        const next = on && scBeatJumpPads ? (scBeatJumpDecks | bit) : (scBeatJumpDecks & ~bit)\n'
        '        if (next !== scBeatJumpDecks) scBeatJumpDecks = next\n'
        '    }\n'
        '    function scSyncBeatJumpPadsFromState() {\n'
        '        if (!scGlobalConfig.scBeatJumpHardware) return // Mixstream uses its on-screen Beat Jump bank only\n'
        '        if (!scGlobalConfig.pBeatJumpPads || !scGlobalConfig.pBeatJumpPads.translator)\n'
        '            scGlobalConfig.pBeatJumpPads = Planck.getProperty("/GUI/Scripted/EngineXBeatJumpPads")\n'
        '        const t = scGlobalConfig.pBeatJumpPads && scGlobalConfig.pBeatJumpPads.translator\n'
        '        const v = t ? t.value : 0\n'
        '        if (v !== scGlobalConfig.scBeatJumpPadsState) scGlobalConfig.scBeatJumpPadsState = v\n'
        '    }\n'
        '    property var pRestoreBpm: Planck.getProperty("/GUI/Scripted/EngineXRestoreBpm")\n'
        '    readonly property bool scRestoreBpmOnUnsync: !!(pRestoreBpm && pRestoreBpm.translator && pRestoreBpm.translator.state)\n'
        '    property int scBpmDecimals: 2\n'
        '    property var scMixstreamFx: ["Echo", "Flanger", "Delay", "Phaser"]\n'
        '    readonly property var scMixstreamFxAll: ["Echo", "Echo Out", "Swell Verb", "Delay", "Flanger", "Phaser", "Hold Echo", "Ping Pong", "Recycler", "Roll", "Stutter Out", "Riser", "Pitch Down", "Scale Down", "Reverb", "LFO Verb", "Reverb Drop", "Reverse Verb", "Reverb Rise", "Flanger (-)", "Flex Gate", "BeatBreak", "LFO Filter", "Backspin", "Brake", "Crush"]\n'
        '    property var pMixstreamFxSlots: !scBeatJumpHardware ? [0, 1, 2, 3].map(i => Planck.getProperty("/GUI/Scripted/EngineXMixstreamFxSlot" + i)) : []\n'
        '    function scSyncMixstreamFxFromState() {\n'
        '        if (scGlobalConfig.scBeatJumpHardware) return\n'
        '        if (!scGlobalConfig.pMixstreamFxSlots || scGlobalConfig.pMixstreamFxSlots.length < 4)\n'
        '            scGlobalConfig.pMixstreamFxSlots = [0, 1, 2, 3].map(i => Planck.getProperty("/GUI/Scripted/EngineXMixstreamFxSlot" + i))\n'
        '        const next = []\n'
        '        for (let i = 0; i < 4; i++) {\n'
        '            if (!scGlobalConfig.pMixstreamFxSlots[i] || !scGlobalConfig.pMixstreamFxSlots[i].translator)\n'
        '                scGlobalConfig.pMixstreamFxSlots[i] = Planck.getProperty("/GUI/Scripted/EngineXMixstreamFxSlot" + i)\n'
        '            const t = scGlobalConfig.pMixstreamFxSlots[i] && scGlobalConfig.pMixstreamFxSlots[i].translator\n'
        '            const v = t ? t.value : 0\n'
        '            const idx = Math.round(v * 32.0) - 1\n'
        '            if (v <= 0 || idx < 0 || idx >= scGlobalConfig.scMixstreamFxAll.length) return\n'
        '            next.push(scGlobalConfig.scMixstreamFxAll[idx])\n'
        '        }\n'
        '        let diff = !scGlobalConfig.scMixstreamFx || scGlobalConfig.scMixstreamFx.length !== 4\n'
        '        if (!diff) for (let i = 0; i < 4; i++) if (scGlobalConfig.scMixstreamFx[i] !== next[i]) { diff = true; break }\n'
        '        if (diff) scGlobalConfig.scMixstreamFx = next\n'
        '    }\n'
        '    readonly property var scPadModeSlotAll: ["Default", "CUES", "LOOPS", "AUTO", "ROLL", "SLICER", "FIXED", "SAMPLER", "STEMS", "BEAT_JUMP"]\n'
        '    property var scPadModeSlots: ["Default", "Default", "Default", "Default"]\n'
        '    property var pPadModeSlots: [0, 1, 2, 3].map(i => Planck.getProperty("/GUI/Scripted/EngineXPadModeSlot" + i))\n'
        '    property int scCustomBeatJumpDecks: 0\n'
        '    readonly property bool scHasCustomPadModes: {\n'
        '        if (!scPadModeSlots || scPadModeSlots.length < 4) return false\n'
        '        for (let i = 0; i < 4; i++) if (scPadModeSlots[i] && scPadModeSlots[i] !== "Default") return true\n'
        '        return false\n'
        '    }\n'
        '    function scPadModeSlot(idx) {\n'
        '        if (idx < 0 || idx >= 4 || !scPadModeSlots || idx >= scPadModeSlots.length) return "Default"\n'
        '        const m = scPadModeSlots[idx]\n'
        '        return (m && scPadModeSlotAll.indexOf(m) >= 0) ? m : "Default"\n'
        '    }\n'
        '    function scIsCustomBeatJump(deckPath) {\n'
        '        const bit = scBeatJumpBit(deckPath)\n'
        '        return bit !== 0 && (scCustomBeatJumpDecks & bit) !== 0\n'
        '    }\n'
        '    function scSetCustomBeatJump(deckPath, on) {\n'
        '        const bit = scBeatJumpBit(deckPath)\n'
        '        const next = on ? (scCustomBeatJumpDecks | bit) : (scCustomBeatJumpDecks & ~bit)\n'
        '        if (next !== scCustomBeatJumpDecks) scCustomBeatJumpDecks = next\n'
        '    }\n'
        '    function scSyncPadModeSlotsFromState() {\n'
        '        if (!scGlobalConfig.pPadModeSlots || scGlobalConfig.pPadModeSlots.length < 4)\n'
        '            scGlobalConfig.pPadModeSlots = [0, 1, 2, 3].map(i => Planck.getProperty("/GUI/Scripted/EngineXPadModeSlot" + i))\n'
        '        const next = []\n'
        '        for (let i = 0; i < 4; i++) {\n'
        '            if (!scGlobalConfig.pPadModeSlots[i] || !scGlobalConfig.pPadModeSlots[i].translator)\n'
        '                scGlobalConfig.pPadModeSlots[i] = Planck.getProperty("/GUI/Scripted/EngineXPadModeSlot" + i)\n'
        '            const t = scGlobalConfig.pPadModeSlots[i] && scGlobalConfig.pPadModeSlots[i].translator\n'
        '            const v = t ? t.value : 0\n'
        '            const idx = Math.round(v * 16.0) - 1\n'
        '            if (v <= 0 || idx < 0 || idx >= scGlobalConfig.scPadModeSlotAll.length) return\n'
        '            next.push(scGlobalConfig.scPadModeSlotAll[idx])\n'
        '        }\n'
        '        let diff = !scGlobalConfig.scPadModeSlots || scGlobalConfig.scPadModeSlots.length !== 4\n'
        '        if (!diff) for (let i = 0; i < 4; i++) if (scGlobalConfig.scPadModeSlots[i] !== next[i]) { diff = true; break }\n'
        '        if (diff) {\n'
        '            scGlobalConfig.scPadModeSlots = next\n'
        '            if (next.indexOf("BEAT_JUMP") < 0 && scGlobalConfig.scCustomBeatJumpDecks !== 0)\n'
        '                scGlobalConfig.scCustomBeatJumpDecks = 0\n'
        '        }\n'
        '    }\n'
        '    property bool scReverseJogLeft: false\n'
        '    property bool scReverseJogRight: false\n'
        '    property var pReverseJogLeft: Planck.getProperty("/GUI/Scripted/EngineXJogInvertLeft")\n'
        '    property var pReverseJogRight: Planck.getProperty("/GUI/Scripted/EngineXJogInvertRight")\n'
        '    property var pReverseJogReady: Planck.getProperty("/GUI/Scripted/EngineXJogInvertReady")\n'
        '    property var pPerfLibVisible: Planck.getProperty("/GUI/Scripted/EngineXPerfLibVisible")\n'
        '    property var pBpmDecimals: Planck.getProperty("/GUI/Scripted/EngineXBpmDecimals")\n'
        '    readonly property bool scPerformanceLibraryVisible: !!(pPerfLibVisible && pPerfLibVisible.translator && pPerfLibVisible.translator.state)\n'
        '    property bool scReverseJogLeftEffective: false\n'
        '    property bool scReverseJogRightEffective: false\n'
        '    function scIsReverseJog(deckName) {\n'
        '        return deckName === "Right" ? scReverseJogRightEffective : scReverseJogLeftEffective\n'
        '    }\n'
        '    function scGetBpmDecimals() {\n'
        '        if (!scGlobalConfig.pBpmDecimals || !scGlobalConfig.pBpmDecimals.translator)\n'
        '            scGlobalConfig.pBpmDecimals = Planck.getProperty("/GUI/Scripted/EngineXBpmDecimals")\n'
        '        const t = scGlobalConfig.pBpmDecimals && scGlobalConfig.pBpmDecimals.translator\n'
        '        return (t && t.value > 0) ? (t.value >= 0.75 ? 2 : 1) : scGlobalConfig.scBpmDecimals\n'
        '    }\n'
        '    function scSyncPadBrightnessFromState() {\n'
        '        if (!scGlobalConfig.pPadBrightness || !scGlobalConfig.pPadBrightness.translator)\n'
        '            scGlobalConfig.pPadBrightness = Planck.getProperty("/GUI/Scripted/EngineXPadBrightness")\n'
        '        const t = scGlobalConfig.pPadBrightness && scGlobalConfig.pPadBrightness.translator\n'
        '        const n = t ? Math.round(t.value * 100) : 0\n'
        '        if (n < 20 || n > 100) return\n'
        '        scGlobalConfig.scPadBrightnessLive = true\n'
        '        scGlobalConfig.scPadBrightness = n / 100\n'
        '    }\n'
        '    function scSyncReverseJogFromState() {\n'
        '        if (!scGlobalConfig.pReverseJogLeft || !scGlobalConfig.pReverseJogLeft.translator)\n'
        '            scGlobalConfig.pReverseJogLeft = Planck.getProperty("/GUI/Scripted/EngineXJogInvertLeft")\n'
        '        if (!scGlobalConfig.pReverseJogRight || !scGlobalConfig.pReverseJogRight.translator)\n'
        '            scGlobalConfig.pReverseJogRight = Planck.getProperty("/GUI/Scripted/EngineXJogInvertRight")\n'
        '        if (!scGlobalConfig.pReverseJogReady || !scGlobalConfig.pReverseJogReady.translator)\n'
        '            scGlobalConfig.pReverseJogReady = Planck.getProperty("/GUI/Scripted/EngineXJogInvertReady")\n'
        '        if (!scGlobalConfig.pPerfLibVisible || !scGlobalConfig.pPerfLibVisible.translator)\n'
        '            scGlobalConfig.pPerfLibVisible = Planck.getProperty("/GUI/Scripted/EngineXPerfLibVisible")\n'
        '        if (!scGlobalConfig.pRestoreBpm || !scGlobalConfig.pRestoreBpm.translator)\n'
        '            scGlobalConfig.pRestoreBpm = Planck.getProperty("/GUI/Scripted/EngineXRestoreBpm")\n'
        '        const ready = !!(scGlobalConfig.pReverseJogReady && scGlobalConfig.pReverseJogReady.translator && scGlobalConfig.pReverseJogReady.translator.state)\n'
        '        const nextL = (ready && scGlobalConfig.pReverseJogLeft && scGlobalConfig.pReverseJogLeft.translator) ? !!scGlobalConfig.pReverseJogLeft.translator.state : scGlobalConfig.scReverseJogLeft\n'
        '        const nextR = (ready && scGlobalConfig.pReverseJogRight && scGlobalConfig.pReverseJogRight.translator) ? !!scGlobalConfig.pReverseJogRight.translator.state : scGlobalConfig.scReverseJogRight\n'
        '        if (scGlobalConfig.scReverseJogLeftEffective !== nextL) scGlobalConfig.scReverseJogLeftEffective = nextL\n'
        '        if (scGlobalConfig.scReverseJogRightEffective !== nextR) scGlobalConfig.scReverseJogRightEffective = nextR\n'
        '    }\n'
        '    Timer {\n'
        '        interval: 500; running: true; repeat: true; triggeredOnStart: true\n'
        '        onTriggered: {\n'
        '            scGlobalConfig.scSyncReverseJogFromState()\n'
        '            scGlobalConfig.scSyncPadBrightnessFromState()\n'
        '            scGlobalConfig.scSyncBeatJumpPadsFromState()\n'
        '            scGlobalConfig.scSyncMixstreamFxFromState()\n'
        '            scGlobalConfig.scSyncPadModeSlotsFromState()\n'
        '        }\n'
        '    }\n'
        '    Timer {\n'
        '        interval: 10000; running: true; repeat: true; triggeredOnStart: true\n'
        '        onTriggered: {\n'
        '            if (!scGlobalConfig.scPollXhr) {\n'
        '                const x = new XMLHttpRequest()\n'
        '                x.onreadystatechange = function() {\n'
        '                    if (x.readyState !== XMLHttpRequest.DONE || x.status !== 200) return\n'
        '                    const dg = String(x.getResponseHeader("X-UI-Digest") || "")\n'
        '                    if (dg && dg === scGlobalConfig.scPollDigest) return\n'
        '                    try {\n'
        '                        const j = JSON.parse(x.responseText)\n'
        '                        if (dg) scGlobalConfig.scPollDigest = dg\n'
        '                        const n = parseInt(j.ledBrightness)\n'
        '                        if (!scGlobalConfig.scPadBrightnessLive && n >= 20 && n <= 100) scGlobalConfig.scPadBrightness = n / 100\n'
        '                        scGlobalConfig.scSwapLoopOrder = !!j.swapLoopOrder\n'
        '                        scGlobalConfig.scReverseJogLeft = !!j.jogInvertLeft\n'
        '                        scGlobalConfig.scReverseJogRight = !!j.jogInvertRight\n'
        '                        scGlobalConfig.scPitchBendBeatJump = !!j.pitchBendBeatJump\n'
        '                        if (j.beatJumpPads !== undefined) scGlobalConfig.scBeatJumpPadsPolled = !!j.beatJumpPads\n'
        '                        if (j.bpmDecimals !== undefined)\n'
        '                            scGlobalConfig.scBpmDecimals = parseInt(j.bpmDecimals) === 1 ? 1 : 2\n'
        '                        if (Array.isArray(j.mixstreamFx) && j.mixstreamFx.length === 4)\n'
        '                            scGlobalConfig.scMixstreamFx = j.mixstreamFx\n'
        '                        if (Array.isArray(j.padModeSlots) && j.padModeSlots.length === 4) {\n'
        '                            scGlobalConfig.scPadModeSlots = j.padModeSlots\n'
        '                            if (j.padModeSlots.indexOf("BEAT_JUMP") < 0 && scGlobalConfig.scCustomBeatJumpDecks !== 0)\n'
        '                                scGlobalConfig.scCustomBeatJumpDecks = 0\n'
        '                        }\n'
        '                        scGlobalConfig.scSyncReverseJogFromState()\n'
        '                    } catch (e) {}\n'
        '                }\n'
        '                scGlobalConfig.scPollXhr = x\n'
        '            }\n'
        '            const x = scGlobalConfig.scPollXhr\n'
        '            if (x.readyState > 0 && x.readyState < 4) return\n'
        '            x.open("GET", "http://127.0.0.1:8080/v1/enginex/ui")\n'
        '            x.send()\n'
        '        }\n'
        '    }\n'),
        ('    readonly property bool compactBrowserVisible: waveformIsForeground && waveformsAreVertical\n',
         '    readonly property bool compactBrowserVisible: waveformIsForeground && (waveformsAreVertical || scPerformanceLibraryVisible)\n'),
    ]
    # #213: per-deck jog wheel inversion using stock HighSpeedJogWheelAssignment.invert
    # (and swapped Shift+Jog track-search targets on models with hasTrackSearch).
    scaled["ControlSurfaceModules/ControlSurfaceModules/JogWheel.qml"] = [
        ('    readonly property string scratchWheelPath: deckConfig.activeDeckPath + "ExternalScratchWheel"\n',
         '    readonly property string scratchWheelPath: deckConfig.activeDeckPath + "ExternalScratchWheel"\n'
         '    readonly property bool scReverseJogActive: typeof globalConfig !== "undefined" && globalConfig && globalConfig.scIsReverseJog ? !!globalConfig.scIsReverseJog(deckConfig.name) : false\n'),
        ('        master: device\n',
         '        master: device\n        invert: module.scReverseJogActive\n'),
        ('                targetLeft: PropertyTarget {\n                    path: deckConfig.activeDeckTrackPath + "SeekBackward"\n                }\n                targetRight: PropertyTarget {\n                    path: deckConfig.activeDeckTrackPath + "SeekForward"\n                }\n',
         '                targetLeft: PropertyTarget {\n                    path: deckConfig.activeDeckTrackPath + (module.scReverseJogActive ? "SeekForward" : "SeekBackward")\n                }\n                targetRight: PropertyTarget {\n                    path: deckConfig.activeDeckTrackPath + (module.scReverseJogActive ? "SeekBackward" : "SeekForward")\n                }\n'),
    ]
    pad_brt = '    scBrightness: typeof globalConfig !== "undefined" && globalConfig && globalConfig.scPadBrightness ? globalConfig.scPadBrightness : 1\n'
    # #135: Swap Loop / Beat Jump: the Auto Loop knob beat-jumps unshifted and resizes the loop with Shift.
    scaled["ControlSurfaceModules/ControlSurfaceModules/private/AutoLoopKnob.qml"] = [(
        "        output: globalConfig.shift ? shiftTurnOutput : normalTurnOutput\n",
        '        output: (globalConfig.shift !== (typeof globalConfig !== "undefined" && globalConfig && !!globalConfig.scSwapLoopOrder)) ? shiftTurnOutput : normalTurnOutput\n'),
        # JP07's AutoLoop has no loopInactiveShiftTurnAction (default None), so the swapped turn did nothing.
        ("        readonly property bool beatJumpEnabled: module.loopInactiveShiftTurnAction === Action.BeatJump &&",
         '        readonly property bool beatJumpEnabled: (module.loopInactiveShiftTurnAction === Action.BeatJump || (typeof globalConfig !== "undefined" && globalConfig && !!globalConfig.scSwapLoopOrder)) &&')]
    # #286: allow Mixstream pitch-bend - / + buttons to trigger Beat Jump back/forward (Shift keeps Speed Range).
    scaled["ControlSurfaceModules/ControlSurfaceModules/PitchBend.qml"] = [
        ('    readonly property bool isShiftAction: globalConfig.pitchBendActionIsNormal === globalConfig.shift\n',
         '    readonly property bool isShiftAction: globalConfig.pitchBendActionIsNormal === globalConfig.shift\n'
         '    readonly property bool scBeatJumpActive: typeof globalConfig !== "undefined" && globalConfig && !!globalConfig.scPitchBendBeatJump\n'),
        ('                    direction: "Backward",\n',
         '                    direction: "Backward",\n                    jumpAction: "JumpBack",\n'),
        ('                    direction: "Forward",\n',
         '                    direction: "Forward",\n                    jumpAction: "JumpForward",\n'),
        ('                        path: deckConfig.activeDeckTrackPath + "Nudge%1".arg(model.direction)\n',
         '                        path: deckConfig.activeDeckTrackPath + (module.scBeatJumpActive ? ("BeatJump/" + model.jumpAction) : ("Nudge%1".arg(model.direction)))\n'),
        ('                        deckConfig.activeDeckTrackPath + "Nudge%1".arg(model.direction)\n',
         '                        deckConfig.activeDeckTrackPath + (module.scBeatJumpActive ? ("BeatJump/" + model.jumpAction) : ("Nudge%1".arg(model.direction)))\n'),
    ]
    # BPM Decimals = 2 snaps near whole tempos; outside the window keep the stock value.
    scaled["ControlSurfaceModules/ControlSurfaceModules/SpeedSlider.qml"] = [
        ('    property bool invert: false\n',
         '''    property bool invert: false

    function scTransformSpeed(inVal, invert, loaded, origProp, metaProp, rangeProp, synced) {
        let u = invert ? 1.0 - inVal : inVal
        if (u < 0.0) u = 0.0
        else if (u > 1.0) u = 1.0
        const dec = typeof globalConfig !== "undefined" && globalConfig && globalConfig.scGetBpmDecimals ? globalConfig.scGetBpmDecimals() : 2
        if (dec !== 2 || !loaded || synced) return u
        let B = origProp && origProp.translator ? origProp.translator.unnormalized : 0
        if (!(B > 0) && metaProp && metaProp.translator && metaProp.translator.string) {
            const parsed = parseFloat(String(metaProp.translator.string).trim().replace(",", "."))
            if (parsed > 0) B = parsed
        }
        const rPct = rangeProp && rangeProp.translator ? parseFloat(rangeProp.translator.string) : 0
        const r = rPct > 0 ? rPct / 100.0 : 0
        if (!(B > 0) || !(r > 0)) return u

        if (u === 0.0 || u === 0.5 || u === 1.0) return u
        const delta = B * r
        const raw = B + (2.0 * u - 1.0) * delta
        const k = Math.round(raw)
        const snapHalfTravelFraction = 0.05 / (124 * 0.08) // Calibrate at 124 BPM and +/-8%.
        const maxSnapBpm = 0.15 // Keep wide ranges precise even as each fader step grows.
        const threshold = Math.min(maxSnapBpm, snapHalfTravelFraction * delta)
        if (raw < k - threshold || raw > k + threshold) return u
        // A snap past the center or an endpoint would reverse at that fixed point.
        if (u < 0.5 ? (k < B - delta || k > B) : (k < B || k > B + delta)) return u
        return Math.max(0.0, Math.min(1.0, 0.5 + (k - B) / (2.0 * delta)))
    }

    // #289: with Restore BPM on Sync Off (globalConfig, from /GUI/Scripted/EngineXRestoreBpm), a synced
    // deck's centre LED also lights while the fader (the Speed soft value, i.e. where it physically is)
    // is in the zone that restores on Sync off. Read-only: no action, no write. Off, unsynced or outside
    // the zone: stock SpeedNeutral.
    readonly property real scBpmRestoreZone: 0.005 // same zone as the GUI restore (SMART_SYNC_MAIN)
    readonly property var scPSync: Planck.getProperty(deckConfig.activeDeckPath + "SyncMode")
    readonly property var scPSpeed: Planck.getProperty(deckConfig.activeDeckPath + "Speed")
    readonly property var scPLoaded: Planck.getProperty(deckConfig.activeDeckTrackPath + "SongLoaded")
    function scCentreLit(on, syncMode, loaded, soft) {
        return !!on && !!loaded && syncMode !== undefined && syncMode !== "Off" && Math.abs(soft - 0.5) <= scBpmRestoreZone
    }
    readonly property bool scCentreZoneLit: scCentreLit(typeof globalConfig !== "undefined" && globalConfig && globalConfig.scRestoreBpmOnUnsync,
        scPSync && scPSync.translator ? scPSync.translator.string : undefined,
        scPLoaded && scPLoaded.translator && scPLoaded.translator.state,
        scPSpeed && scPSpeed.translator ? scPSpeed.translator.softValue : -1)
'''),
        ('        ValueCCAssignment {\n            readonly property bool songLoaded: Planck.getProperty("/Engine/Deck%1/Track/SongLoaded".arg(modelData))\n                .translator.state\n',
         '        ValueCCAssignment {\n            id: scSpeedAssign\n            readonly property bool songLoaded: Planck.getProperty("/Engine/Deck%1/Track/SongLoaded".arg(modelData))\n                .translator.state\n'
         '            readonly property var pOrigBpm: Planck.getProperty("/Engine/Deck%1/OriginalBPM".arg(modelData))\n'
         '            readonly property var pMetaBpm: Planck.getProperty("/Engine/Deck%1/Track/MetaDataBPM".arg(modelData))\n'
         '            readonly property var pSyncMode: Planck.getProperty("/Engine/Deck%1/SyncMode".arg(modelData))\n'
         '            readonly property bool syncOff: !!(pSyncMode && pSyncMode.translator && pSyncMode.translator.string === "Off")\n'
         '            readonly property var pSpeedRange: Planck.getProperty("/Engine/Deck%1/SpeedRange".arg(modelData))\n'),
        ('            valueTransform: ValueTransform {\n                invert: module.invert\n            }\n',
         '            valueTransform: QtObject {\n'
         '                property bool invert: module.invert\n'
         '                function transformValue(in_val) {\n'
         '                    return module.scTransformSpeed(\n'
         '                        in_val, invert, scSpeedAssign.songLoaded,\n'
         '                        scSpeedAssign.pOrigBpm, scSpeedAssign.pMetaBpm, scSpeedAssign.pSpeedRange, !scSpeedAssign.syncOff\n'
         '                    )\n'
         '                }\n'
         '            }\n'),
        # #289: the stock centre-LED output stays the only writer; inside the zone its `minimum`
        # becomes `maximum`, so the value it sends is 127 whatever SpeedNeutral says, and the LED
        # follows any change of setting, Sync, track or fader zone. Off: minimum 0, stock.
        ('            midiIndex: module.centreLedNote\n            path: deckConfig.activeDeckPath + "SpeedNeutral"\n',
         '            midiIndex: module.centreLedNote\n            path: deckConfig.activeDeckPath + "SpeedNeutral"\n'
         '            minimum: module.scCentreZoneLit ? maximum : 0\n'),
    ]
    # #286: allow Mixstream hardware FX buttons (slots 1-4) to select any stock Mixstream effect.
    scaled["ControlSurfaceModules/ControlSurfaceModules/private/DJFxSelectButtons.qml"] = [
        ('        Item {\n',
         '        Item {\n'
         '            readonly property string scSlotFx: (typeof globalConfig !== "undefined" && globalConfig && globalConfig.scMixstreamFx && index >= 0 && index < globalConfig.scMixstreamFx.length) ? globalConfig.scMixstreamFx[index] : model.fxName\n'
         '            readonly property string scSlotFxEngine: scSlotFx === "Flanger (-)" ? "Flanger (\\u2013)" : scSlotFx\n'),
        ('                        for (const name of fxConfig.channelNames) {\n'
         '                            fxConfig.channel[name].pFxType.translator.string = model.fxName\n'
         '                        }\n',
         '                        for (const name of fxConfig.channelNames) {\n'
         '                            fxConfig.channel[name].pFxType.translator.string = scSlotFxEngine\n'
         '                        }\n'
         '                        if (typeof Planck !== "undefined" && Planck && Planck.getProperty) {\n'
         '                            const pSlot = Planck.getProperty("/GUI/Scripted/EngineXMixstreamFxActiveSlot")\n'
         '                            if (pSlot && pSlot.translator) pSlot.translator.value = (index + 1) / 8.0\n'
         '                        }\n'),
        ('                readonly property bool assigned: fxConfig.channel[fxConfig.channelNames[0]].fxType === model.fxName\n',
         '                readonly property bool assigned: fxConfig.channel[fxConfig.channelNames[0]].fxType === scSlotFxEngine\n'),
    ]
    # #152: unlock Shift + Cue (PFL) channel-strip mode toggle (EQ <-> Stems Level) on all
    # mixer boards, apply a C1-continuous logarithmic audio-taper curve on the cut half of
    # Stems EQ knobs (stock StemsLevel maps [0, 0.5] linearly to [-40, 0] dB, making 11:00
    # drop -8 dB and 9:30 drop -20 dB), and prevent rapid double-tapping Hot Cue from bouncing
    # STEMS back to CUES.
    stem_xform = (
        "            valueTransform: QtObject {\n"
        "                function transformValue(in_val) {\n"
        "                    return module.scTransformStemKnob(in_val)\n"
        "                }\n"
        "            }\n"
    )
    scaled["ControlSurfaceModules/ControlSurfaceModules/MixerChannelCore.qml"] = [
        ("    readonly property bool canToggleMode: module.pflShiftAction == Action.ToggleChannelStripMode\n",
         "    readonly property bool canToggleMode: Config.audio.hasStemsLevel || module.pflShiftAction == Action.ToggleChannelStripMode\n"
         "    function scTransformStemKnob(inVal) {\n"
         "        if (!mixerChannelConfig.inStemsLevelMode) return inVal\n"
         "        if (Math.round(inVal * 127) === 64 || inVal === 0.5) return 0.5\n"
         "        if (inVal <= 0.0) return 0.0\n"
         "        if (inVal >= 1.0) return 1.0\n"
         "        if (inVal < 0.5) {\n"
         "            const amp = 0.01 + 0.99 * Math.pow(inVal * 2.0, 1.163)\n"
         "            const db = 20.0 * Math.log(amp) / Math.LN10\n"
         "            const v = 0.5 * (1.0 + db / 40.0)\n"
         "            return v < 0.0 ? 0.0 : (v > 0.499 ? 0.499 : v)\n"
         "        }\n"
         "        return inVal\n"
         "    }\n"),
        ("            cc: module.trebleCC\n            output: ValueOutput {\n",
         "            cc: module.trebleCC\n" + stem_xform + "            output: ValueOutput {\n"),
        ("            cc: module.midCC\n            output: ValueOutput {\n",
         "            cc: module.midCC\n" + stem_xform + "            output: ValueOutput {\n"),
        ("            cc: module.bassCC\n            output: ValueOutput {\n",
         "            cc: module.bassCC\n" + stem_xform + "            output: ValueOutput {\n"),
    ]
    scaled["ControlSurfaceModules/ControlSurfaceModules/PadModeSelect.qml"] = [(
        "    property int ledType: LedType.None\n",
        "    property int ledType: LedType.None\n"
        "    // Beat Jump pad mode (SC5000 / SC5000M / SC6000 / SC6000M, globalConfig.scBeatJumpPads): LOOP lit, the others\n"
        "    // unlit in the colour Engine gives an unselected mode button (LOOP's own while LOOP is unselected).\n"
        "    readonly property bool scBeatJumpOn: typeof globalConfig !== \"undefined\" && !!globalConfig && !!globalConfig.scBeatJumpPads && (globalConfig.scBeatJumpDecks & globalConfig.scBeatJumpBit(deckConfig.activeDeckPath)) !== 0\n"
        "    readonly property bool scCustomBeatJumpOn: typeof globalConfig !== \"undefined\" && !!globalConfig && typeof globalConfig.scIsCustomBeatJump === \"function\" && globalConfig.scIsCustomBeatJump(deckConfig.activeDeckPath)\n"
        "    readonly property bool scHasCustomPadModes: typeof globalConfig !== \"undefined\" && !!globalConfig && !!globalConfig.scHasCustomPadModes\n"
        "    readonly property int scCustomOwnerIndex: {\n"
        "        if (!scHasCustomPadModes && !scCustomBeatJumpOn) return -1\n"
        "        const target = scCustomBeatJumpOn ? \"BEAT_JUMP\" : deckConfig.padsMode\n"
        "        for (let i = 0; i < 4; i++) {\n"
        "            if (globalConfig.scPadModeSlot(i) === target) return i\n"
        "        }\n"
        "        return -1\n"
        "    }\n"
        "    readonly property var scLoopColorProp: Planck.getProperty(deckConfig.activeDeckPath + \"PadModeButton1Color\")\n"
        "    readonly property color scDimModeColor: {\n"
        "        for (let i = 0; i < 4; i++) {\n"
        "            const pl = Planck.getProperty(deckConfig.activeDeckPath + \"PadModeButton\" + i + \"Lit\")\n"
        "            const pc = Planck.getProperty(deckConfig.activeDeckPath + \"PadModeButton\" + i + \"Color\")\n"
        "            if (pl && pl.translator && !pl.translator.state && pc && pc.translator) return pc.translator.color\n"
        "        }\n"
        "        return \"#6f6f6f\"\n"
        "    }\n"
        "    // 4-pad models: STEMS only uses pads 1-4; keep IndexOffset at 0 on every 4-pad board (including JP20 / SC LIVE 2),\n"
        "    // while scFourPad gates the BankedPadModeSelect double-tap/CUE-exit override to models without a software Bank button.\n"
        "    readonly property bool scFourPad: typeof Config !== \"undefined\" && Config && Config.device && Config.device.hardwarePadsCount > 0 && Config.device.hardwarePadsCount <= 4 && !Config.device.hasSWBankButton\n"
        "    readonly property var scPStemmed: typeof deckConfig !== \"undefined\" && deckConfig ? Planck.getProperty((deckConfig.activeDeckTrackPath || (deckConfig.activeDeckPath + \"Track/\")) + \"Stemmed\") : null\n"
        "    readonly property bool scStemsAvailable: !!(scPStemmed && scPStemmed.translator && scPStemmed.translator.state)\n"
        "    function scResetStemsPage() {\n"
        "        if (typeof Config !== \"undefined\" && Config && Config.device && Config.device.hardwarePadsCount > 0 && Config.device.hardwarePadsCount <= 4 && typeof deckConfig !== \"undefined\" && deckConfig && deckConfig.padsModeIsStems && deckConfig.pPadIndexOffset && deckConfig.pPadIndexOffset.translator && deckConfig.padIndexOffset !== 0) {\n"
        "            deckConfig.pPadIndexOffset.translator.unnormalized = 0\n"
        "        }\n"
        "    }\n"
        "    Component.onCompleted: module.scResetStemsPage()\n"
        "    Connections {\n"
        "        target: typeof deckConfig !== \"undefined\" ? deckConfig : null\n"
        "        ignoreUnknownSignals: true\n"
        "        function onPadsModeChanged() {\n"
        "            if (typeof globalConfig !== \"undefined\" && globalConfig && typeof globalConfig.scSetCustomBeatJump === \"function\")\n"
        "                globalConfig.scSetCustomBeatJump(deckConfig.activeDeckPath, false)\n"
        "            module.scResetStemsPage()\n"
        "        }\n"
        "        function onPadIndexOffsetChanged() { module.scResetStemsPage() }\n"
        "    }\n",
    ), (
        "            readonly property bool lit: pLit.translator && pLit.translator.state\n"
        "            readonly property bool flash: pFlash.translator && pFlash.translator.state\n"
        "            readonly property color color: pColor.translator && pColor.translator.color\n",
        "            readonly property string scCustomMode: typeof globalConfig !== \"undefined\" && !!globalConfig && typeof globalConfig.scPadModeSlot === \"function\"\n"
        "                ? globalConfig.scPadModeSlot(model.index) : \"Default\"\n"
        "            readonly property bool lit: module.scBeatJumpOn ? model.index === 1\n"
        "                : (module.scCustomBeatJumpOn || module.scHasCustomPadModes)\n"
        "                    ? (module.scCustomOwnerIndex >= 0 ? model.index === module.scCustomOwnerIndex\n"
        "                        : (button.scCustomMode === \"Default\" && !!(pLit.translator && pLit.translator.state)))\n"
        "                : pLit.translator && pLit.translator.state\n"
        "            readonly property bool flash: module.scBeatJumpOn ? false\n"
        "                : (module.scCustomBeatJumpOn || module.scHasCustomPadModes)\n"
        "                    ? (module.scCustomOwnerIndex >= 0\n"
        "                        ? (model.index === module.scCustomOwnerIndex && !module.scCustomBeatJumpOn && module.scFourPad && deckConfig.padIndexOffset > 0 && button.scCustomMode !== \"STEMS\")\n"
        "                        : (button.scCustomMode === \"Default\" && !!(pFlash.translator && pFlash.translator.state)))\n"
        "                : pFlash.translator && pFlash.translator.state\n"
        "            readonly property color color: module.scBeatJumpOn\n"
        "                ? (model.index === 1 ? globalConfig.padsModeSelectedAltColor\n"
        "                    : pLit.translator && pLit.translator.state && module.scLoopColorProp && module.scLoopColorProp.translator\n"
        "                        ? module.scLoopColorProp.translator.color : pColor.translator && pColor.translator.color)\n"
        "                : (module.scCustomBeatJumpOn || module.scHasCustomPadModes)\n"
        "                    ? (module.scCustomOwnerIndex >= 0\n"
        "                        ? (model.index === module.scCustomOwnerIndex ? globalConfig.padsModeSelectedAltColor\n"
        "                            : (pLit.translator && pLit.translator.state ? module.scDimModeColor : (pColor.translator && pColor.translator.color)))\n"
        "                        : (button.scCustomMode !== \"Default\"\n"
        "                            ? (pLit.translator && pLit.translator.state ? module.scDimModeColor : (pColor.translator && pColor.translator.color))\n"
        "                            : (pColor.translator && pColor.translator.color)))\n"
        "                : pColor.translator && pColor.translator.color\n",
    ), (
        "            ValueNoteAssignment {\n"
        "                id: padModeSelect\n",
        "            property double scStemsLatchedAt: 0\n"
        "            property double scExitedStemsAt: 0\n\n"
        "            ValueNoteAssignment {\n"
        "                id: padModeSelect\n",
    ), (
        "                        if (globalConfig.shift) {\n"
        "                            Planck.getProperty(\n",
        "                        if (globalConfig.shift) {\n"
        "                            if (model.index === 1 && globalConfig.scBeatJumpPads) {\n"
        "                                if (typeof globalConfig.scSetCustomBeatJump === \"function\") globalConfig.scSetCustomBeatJump(deckConfig.activeDeckPath, false)\n"
        "                                globalConfig.scSetBeatJump(deckConfig.activeDeckPath, true)\n"
        "                                return\n"
        "                            }\n"
        "                            if (module.scCustomBeatJumpOn && typeof globalConfig.scSetCustomBeatJump === \"function\") globalConfig.scSetCustomBeatJump(deckConfig.activeDeckPath, false)\n"
        "                            Planck.getProperty(\n",
    ), (
        "                        } else {\n"
        "                            Planck.getProperty(\n"
        "                                `${deckConfig.activeDeckPath}PadModeButton${model.index}Pressed`\n"
        "                            ).translator.trigger()\n"
        "                        }\n",
        "                        } else {\n"
        "                            if (module.scBeatJumpOn) globalConfig.scSetBeatJump(deckConfig.activeDeckPath, false)\n"
        "                            const customMode = (typeof globalConfig !== \"undefined\" && globalConfig && typeof globalConfig.scPadModeSlot === \"function\")\n"
        "                                ? globalConfig.scPadModeSlot(model.index) : \"Default\"\n"
        "                            if (customMode !== \"Default\") {\n"
        "                                if (customMode === \"BEAT_JUMP\") {\n"
        "                                    if (typeof globalConfig.scSetCustomBeatJump === \"function\")\n"
        "                                        globalConfig.scSetCustomBeatJump(deckConfig.activeDeckPath, true)\n"
        "                                    return\n"
        "                                }\n"
        "                                if (typeof globalConfig.scSetCustomBeatJump === \"function\")\n"
        "                                    globalConfig.scSetCustomBeatJump(deckConfig.activeDeckPath, false)\n"
        "                                if (deckConfig.padsMode === customMode && module.scFourPad && customMode !== \"STEMS\") {\n"
        "                                    if (deckConfig.pPadIndexOffset && deckConfig.pPadIndexOffset.translator) {\n"
        "                                        deckConfig.pPadIndexOffset.translator.unnormalized = deckConfig.padIndexOffset > 0 ? 0 : 4\n"
        "                                    }\n"
        "                                } else {\n"
        "                                    if (deckConfig.pPadsView && deckConfig.pPadsView.translator) {\n"
        "                                        deckConfig.pPadsView.translator.string = customMode\n"
        "                                    }\n"
        "                                    if (deckConfig.pPadIndexOffset && deckConfig.pPadIndexOffset.translator) {\n"
        "                                        const autoOff = (typeof Config !== \"undefined\" && Config.audio && Config.audio.deck && Config.audio.deck.defaultAutoLoopBankPadOffset !== undefined)\n"
        "                                            ? Config.audio.deck.defaultAutoLoopBankPadOffset : (deckConfig.defaultBankPadOffset || 0)\n"
        "                                        deckConfig.pPadIndexOffset.translator.unnormalized = customMode === \"AUTO\" ? autoOff : 0\n"
        "                                    }\n"
        "                                }\n"
        "                                return\n"
        "                            }\n"
        "                            if (module.scCustomBeatJumpOn && typeof globalConfig.scSetCustomBeatJump === \"function\")\n"
        "                                globalConfig.scSetCustomBeatJump(deckConfig.activeDeckPath, false)\n"
        "                            const now = Date.now()\n"
        "                            if (model.index === 0 && module.scFourPad && !deckConfig.padsModeIsStems && now - button.scExitedStemsAt < 350) {\n"
        "                                button.scExitedStemsAt = 0\n"
        "                                return\n"
        "                            }\n"
        "                            if (model.index === 0 && now - button.scStemsLatchedAt < 350) {\n"
        "                                button.scStemsLatchedAt = 0\n"
        "                                button.scExitedStemsAt = 0\n"
        "                                if (module.scFourPad) {\n"
        "                                    if (module.scStemsAvailable) {\n"
        "                                        if (!deckConfig.padsModeIsStems && deckConfig.pPadsView && deckConfig.pPadsView.translator) {\n"
        "                                            deckConfig.pPadsView.translator.string = \"STEMS\"\n"
        "                                        }\n"
        "                                        module.scResetStemsPage()\n"
        "                                        return\n"
        "                                    }\n"
        "                                } else if (deckConfig.padsModeIsStems) {\n"
        "                                    module.scResetStemsPage()\n"
        "                                    return\n"
        "                                }\n"
        "                            }\n"
        "                            const wasStems = deckConfig.padsModeIsStems\n"
        "                            if (model.index === 0 && wasStems && module.scFourPad) {\n"
        "                                button.scStemsLatchedAt = 0\n"
        "                                button.scExitedStemsAt = now\n"
        "                                if (deckConfig.pPadsView && deckConfig.pPadsView.translator) {\n"
        "                                    deckConfig.pPadsView.translator.string = \"CUES\"\n"
        "                                }\n"
        "                                if (deckConfig.pPadIndexOffset && deckConfig.pPadIndexOffset.translator) {\n"
        "                                    deckConfig.pPadIndexOffset.translator.unnormalized = 0\n"
        "                                }\n"
        "                                return\n"
        "                            }\n"
        "                            Planck.getProperty(\n"
        "                                `${deckConfig.activeDeckPath}PadModeButton${model.index}Pressed`\n"
        "                            ).translator.trigger()\n"
        "                            if (model.index === 0 && !wasStems) {\n"
        "                                button.scStemsLatchedAt = now\n"
        "                            }\n"
        "                        }\n",
    )]
    # SC LIVE 2 (JP20, the only board using SWBank.qml): STEMS only has 4 pads, so BANK
    # must stay a no-op in STEMS instead of flipping to blank page 2 and blinking the BANK LED.
    scaled["ControlSurfaceModules/ControlSurfaceModules/private/SWBank.qml"] = [(
        "                if (value > 0.5) {\n",
        "                if (value > 0.5 && !deckConfig.padsModeIsStems) {\n",
    )]
    scaled["ControlSurfaceModules/ControlSurfaceModules/ActionPads.qml"] = [(
        "    property int displayOffset: deckConfig.name === \"Right\" ? 8 : 0\n",
        "    property int displayOffset: deckConfig.name === \"Right\" ? 8 : 0\n"
        "    // Beat Jump pad mode (players, Shift + LOOP): pad 1 is the stock JumpBack and pad 2 the stock JumpForward, on the\n"
        "    // deck's own beat jump length (the stock Beat Jump buttons' properties); pads 3-8 and Shift + pad do nothing.\n"
        "    readonly property bool scBeatJumpOn: typeof globalConfig !== \"undefined\" && !!globalConfig && !!globalConfig.scBeatJumpPads && (globalConfig.scBeatJumpDecks & globalConfig.scBeatJumpBit(deckConfig.activeDeckPath)) !== 0\n"
        "    readonly property bool scCustomBeatJumpOn: typeof globalConfig !== \"undefined\" && !!globalConfig && typeof globalConfig.scIsCustomBeatJump === \"function\" && globalConfig.scIsCustomBeatJump(deckConfig.activeDeckPath)\n"
        "    function scBeatJumpPress(padIndex) {\n"
        "        const action = [\"JumpBack\", \"JumpForward\"][padIndex - 1]\n"
        "        const p = action ? Planck.getProperty(deckConfig.activeDeckTrackPath + \"BeatJump/\" + action) : null\n"
        "        const t = p && p.translator\n"
        "        if (t && t.editable !== false) t.state = true\n"
        "    }\n"
        "    function scCustomBeatJumpPress(padIndex) {\n"
        "        const action = [\"JumpBack\", \"JumpForward\", \"BeatJumpHalve\", \"BeatJumpDouble\"][padIndex - 1]\n"
        "        const p = action ? Planck.getProperty(deckConfig.activeDeckTrackPath + \"BeatJump/\" + action) : null\n"
        "        const t = p && p.translator\n"
        "        if (t && t.editable !== false) t.state = true\n"
        "    }\n"
        "    function scIsHotCueLoop(slot) {\n"
        "        if (deckConfig.padsMode !== \"CUES\" || slot < 1 || slot > 8) return false\n"
        "        const base = deckConfig.activeDeckTrackPath\n"
        "        const pEx = Planck.getProperty(base + \"QuickCue\" + slot + \"Exists\")\n"
        "        const pFl = Planck.getProperty(base + \"LoopRegionFilled\" + slot)\n"
        "        if (!(pEx && pEx.translator && pEx.translator.state) || !(pFl && pFl.translator && pFl.translator.state)) return false\n"
        "        const pQp = Planck.getProperty(base + \"QuickCue\" + slot + \"Position\")\n"
        "        const pLp = Planck.getProperty(base + \"LoopRegionInPosition\" + slot)\n"
        "        if (!(pQp && pQp.translator) || !(pLp && pLp.translator)) return false\n"
        "        return Math.abs(pQp.translator.value - pLp.translator.value) <= 512\n"
        "    }\n",
    ), (
        "                output: ActionOutput {\n"
        "                    target: PropertyTarget {\n"
        "                        path: globalConfig.leftParameter\n"
        "                            ? actionPad.pathActiveOnLoad\n"
        "                            : actionPad.path + (globalConfig.shift ? \"ShiftAction\" : \"Action\")\n"
        "                    }\n"
        "                }\n",
        "                output: QtObject {\n"
        "                    // Outside the Beat Jump mode every message goes to the stock ActionOutput, untouched. A pad held\n"
        "                    // when the mode starts is released through it.\n"
        "                    property QtObject scStock: ActionOutput {\n"
        "                        target: PropertyTarget {\n"
        "                            path: globalConfig.leftParameter\n"
        "                                ? actionPad.pathActiveOnLoad\n"
        "                                : actionPad.path + (globalConfig.shift ? \"ShiftAction\" : \"Action\")\n"
        "                        }\n"
        "                    }\n"
        "                    property bool scStockHeld: false\n"
        "                    property bool scLoopHeld: false\n"
        "                    function setValue(channel, value, assignmentEnabled, timestamp) {\n"
        "                        if (value > 0) scLoopHeld = false\n"
        "                        const anyBj = module.scBeatJumpOn || !!module.scCustomBeatJumpOn\n"
        "                        if (anyBj && !(scStockHeld && !(value > 0))) {\n"
        "                            if (assignmentEnabled && value > 0 && !globalConfig.shift) {\n"
        "                                if (module.scBeatJumpOn) module.scBeatJumpPress(actionPad.padIndex)\n"
        "                                else if (typeof module.scCustomBeatJumpPress === \"function\") module.scCustomBeatJumpPress(actionPad.padIndex)\n"
        "                            }\n"
        "                            return\n"
        "                        }\n"
        "                        if (typeof scLoopHeld !== \"undefined\" && scLoopHeld && !(value > 0)) {\n"
        "                            scLoopHeld = false\n"
        "                            return\n"
        "                        }\n"
        "                        if (assignmentEnabled && value > 0 && !globalConfig.leftParameter && typeof module.scIsHotCueLoop === \"function\") {\n"
        "                            const slot = actionPad.padIndex + (deckConfig.padIndexOffset || 0)\n"
        "                            if (module.scIsHotCueLoop(slot)) {\n"
        "                                if (!globalConfig.shift) {\n"
        "                                    const pAct = Planck.getProperty(deckConfig.activeDeckTrackPath + \"LoopRegionActivate\" + slot)\n"
        "                                    if (pAct && pAct.translator) pAct.translator.trigger()\n"
        "                                    scLoopHeld = true\n"
        "                                    return\n"
        "                                } else {\n"
        "                                    const pDel = Planck.getProperty(deckConfig.activeDeckTrackPath + \"LoopRegionDelete\" + slot)\n"
        "                                    if (pDel && pDel.translator) pDel.translator.trigger()\n"
        "                                }\n"
        "                            }\n"
        "                        }\n"
        "                        scStockHeld = value > 0\n"
        "                        scStock.setValue(channel, value, assignmentEnabled, timestamp)\n"
        "                    }\n"
        "                }\n",
    ), (
        "                    readonly property string label: pLabel && pLabel.translator ? pLabel.translator.string : \"\"\n",
        "                    readonly property string label: module.scBeatJumpOn\n"
        "                        ? (model.index === 0 ? \"JUMP -\" : model.index === 1 ? \"JUMP +\" : \"\")\n"
        "                        : module.scCustomBeatJumpOn\n"
        "                        ? (model.index === 0 ? \"JUMP -\" : model.index === 1 ? \"JUMP +\" : model.index === 2 ? \"\\u00d71/2\" : model.index === 3 ? \"\\u00d72\" : \"\")\n"
        "                        : (pLabel && pLabel.translator ? pLabel.translator.string : \"\")\n",
    ), (
        "                    invertDisplay: (pFlash && pFlash.translator && pFlash.translator.state) ||\n"
        "                        (pBackgroundActive && pBackgroundActive.translator && pBackgroundActive.translator.state)\n",
        "                    invertDisplay: !module.scBeatJumpOn && !module.scCustomBeatJumpOn && ((pFlash && pFlash.translator && pFlash.translator.state) ||\n"
        "                        (pBackgroundActive && pBackgroundActive.translator && pBackgroundActive.translator.state))\n",
    )]
    # Beat Jump pad mode on QuadPads (PRIME 4 G2 / JP24 MPCe pads): XY and Quadrant modes.
    scaled["ControlSurfaceModules/ControlSurfaceModules/private/QuadPadsXYMode.qml"] = [(
        "    readonly property string path: deckConfig.activeDeckPath + \"Pads/Pad%1/\".arg(padIndex)\n",
        "    readonly property string path: deckConfig.activeDeckPath + \"Pads/Pad%1/\".arg(padIndex)\n"
        "    readonly property bool scBeatJumpOn: typeof globalConfig !== \"undefined\" && !!globalConfig && !!globalConfig.scBeatJumpPads && (globalConfig.scBeatJumpDecks & globalConfig.scBeatJumpBit(deckConfig.activeDeckPath)) !== 0\n"
        "    readonly property bool scCustomBeatJumpOn: typeof globalConfig !== \"undefined\" && !!globalConfig && typeof globalConfig.scIsCustomBeatJump === \"function\" && globalConfig.scIsCustomBeatJump(deckConfig.activeDeckPath)\n"
        "    function scBeatJumpPress(padIdx) {\n"
        "        const action = [\"JumpBack\", \"JumpForward\"][padIdx - 1]\n"
        "        const p = action ? Planck.getProperty(deckConfig.activeDeckTrackPath + \"BeatJump/\" + action) : null\n"
        "        const t = p && p.translator\n"
        "        if (t && t.editable !== false) t.state = true\n"
        "    }\n"
        "    function scCustomBeatJumpPress(padIdx) {\n"
        "        const action = [\"JumpBack\", \"JumpForward\", \"BeatJumpHalve\", \"BeatJumpDouble\"][padIdx - 1]\n"
        "        const p = action ? Planck.getProperty(deckConfig.activeDeckTrackPath + \"BeatJump/\" + action) : null\n"
        "        const t = p && p.translator\n"
        "        if (t && t.editable !== false) t.state = true\n"
        "    }\n"
        "    function scIsHotCueLoop(slot) {\n"
        "        if (deckConfig.padsMode !== \"CUES\" || slot < 1 || slot > 8) return false\n"
        "        const base = deckConfig.activeDeckTrackPath\n"
        "        const pEx = Planck.getProperty(base + \"QuickCue\" + slot + \"Exists\")\n"
        "        const pFl = Planck.getProperty(base + \"LoopRegionFilled\" + slot)\n"
        "        if (!(pEx && pEx.translator && pEx.translator.state) || !(pFl && pFl.translator && pFl.translator.state)) return false\n"
        "        const pQp = Planck.getProperty(base + \"QuickCue\" + slot + \"Position\")\n"
        "        const pLp = Planck.getProperty(base + \"LoopRegionInPosition\" + slot)\n"
        "        if (!(pQp && pQp.translator) || !(pLp && pLp.translator)) return false\n"
        "        return Math.abs(pQp.translator.value - pLp.translator.value) <= 512\n"
        "    }\n",
    ), (
        "        output: ActionOutput {\n"
        "            target: PropertyTarget {\n"
        "                path: globalConfig.leftParameter\n"
        "                    ? quadPad.pathActiveOnLoad\n"
        "                    : quadPad.path + (globalConfig.shift ? \"ShiftAction\" : \"Action\")\n"
        "            }\n"
        "        }\n",
        "        output: QtObject {\n"
        "            property QtObject scStock: ActionOutput {\n"
        "                target: PropertyTarget {\n"
        "                    path: globalConfig.leftParameter\n"
        "                        ? quadPad.pathActiveOnLoad\n"
        "                        : quadPad.path + (globalConfig.shift ? \"ShiftAction\" : \"Action\")\n"
        "                }\n"
        "            }\n"
        "            property bool scStockHeld: false\n"
        "            property bool scLoopHeld: false\n"
        "            function setValue(channel, value, assignmentEnabled, timestamp) {\n"
        "                if (value > 0) scLoopHeld = false\n"
        "                const anyBj = quadPad.scBeatJumpOn || !!quadPad.scCustomBeatJumpOn\n"
        "                if (anyBj && !(scStockHeld && !(value > 0))) {\n"
        "                    if (assignmentEnabled && value > 0 && !globalConfig.shift) {\n"
        "                        if (quadPad.scBeatJumpOn) quadPad.scBeatJumpPress(quadPad.padIndex)\n"
        "                        else if (typeof quadPad.scCustomBeatJumpPress === \"function\") quadPad.scCustomBeatJumpPress(quadPad.padIndex)\n"
        "                    }\n"
        "                    return\n"
        "                }\n"
        "                if (typeof scLoopHeld !== \"undefined\" && scLoopHeld && !(value > 0)) {\n"
        "                    scLoopHeld = false\n"
        "                    return\n"
        "                }\n"
        "                if (assignmentEnabled && value > 0 && !globalConfig.leftParameter && typeof quadPad.scIsHotCueLoop === \"function\") {\n"
        "                    const slot = quadPad.padIndex + (deckConfig.padIndexOffset || 0)\n"
        "                    if (quadPad.scIsHotCueLoop(slot)) {\n"
        "                        if (!globalConfig.shift) {\n"
        "                            const pAct = Planck.getProperty(deckConfig.activeDeckTrackPath + \"LoopRegionActivate\" + slot)\n"
        "                            if (pAct && pAct.translator) pAct.translator.trigger()\n"
        "                            scLoopHeld = true\n"
        "                            return\n"
        "                        } else {\n"
        "                            const pDel = Planck.getProperty(deckConfig.activeDeckTrackPath + \"LoopRegionDelete\" + slot)\n"
        "                            if (pDel && pDel.translator) pDel.translator.trigger()\n"
        "                        }\n"
        "                    }\n"
        "                }\n"
        "                scStockHeld = value > 0\n"
        "                scStock.setValue(channel, value, assignmentEnabled, timestamp)\n"
        "            }\n"
        "        }\n",
    ), (
        "                cc: quadPadXY.cc\n"
        "                enabled: deckConfig.padsEnabled\n",
        "                cc: quadPadXY.cc\n"
        "                enabled: deckConfig.padsEnabled && !quadPad.scBeatJumpOn && !quadPad.scCustomBeatJumpOn\n",
    )]
    scaled["ControlSurfaceModules/ControlSurfaceModules/private/QuadPadsQuadrantMode.qml"] = [(
        "    readonly property int padIndex: index + 1\n",
        "    readonly property int padIndex: index + 1\n"
        "    readonly property bool scBeatJumpOn: typeof globalConfig !== \"undefined\" && !!globalConfig && !!globalConfig.scBeatJumpPads && (globalConfig.scBeatJumpDecks & globalConfig.scBeatJumpBit(deckConfig.activeDeckPath)) !== 0\n"
        "    readonly property bool scCustomBeatJumpOn: typeof globalConfig !== \"undefined\" && !!globalConfig && typeof globalConfig.scIsCustomBeatJump === \"function\" && globalConfig.scIsCustomBeatJump(deckConfig.activeDeckPath)\n"
        "    function scBeatJumpPress(padIdx) {\n"
        "        const action = [\"JumpBack\", \"JumpForward\"][padIdx - 1]\n"
        "        const p = action ? Planck.getProperty(deckConfig.activeDeckTrackPath + \"BeatJump/\" + action) : null\n"
        "        const t = p && p.translator\n"
        "        if (t && t.editable !== false) t.state = true\n"
        "    }\n"
        "    function scCustomBeatJumpPress(padIdx) {\n"
        "        const action = [\"JumpBack\", \"JumpForward\", \"BeatJumpHalve\", \"BeatJumpDouble\"][padIdx - 1]\n"
        "        const p = action ? Planck.getProperty(deckConfig.activeDeckTrackPath + \"BeatJump/\" + action) : null\n"
        "        const t = p && p.translator\n"
        "        if (t && t.editable !== false) t.state = true\n"
        "    }\n"
        "    function scIsHotCueLoop(slot) {\n"
        "        if (deckConfig.padsMode !== \"CUES\" || slot < 1 || slot > 8) return false\n"
        "        const base = deckConfig.activeDeckTrackPath\n"
        "        const pEx = Planck.getProperty(base + \"QuickCue\" + slot + \"Exists\")\n"
        "        const pFl = Planck.getProperty(base + \"LoopRegionFilled\" + slot)\n"
        "        if (!(pEx && pEx.translator && pEx.translator.state) || !(pFl && pFl.translator && pFl.translator.state)) return false\n"
        "        const pQp = Planck.getProperty(base + \"QuickCue\" + slot + \"Position\")\n"
        "        const pLp = Planck.getProperty(base + \"LoopRegionInPosition\" + slot)\n"
        "        if (!(pQp && pQp.translator) || !(pLp && pLp.translator)) return false\n"
        "        return Math.abs(pQp.translator.value - pLp.translator.value) <= 512\n"
        "    }\n",
    ), (
        "                output: ActionOutput {\n"
        "                    target: PropertyTarget {\n"
        "                        path: globalConfig.leftParameter\n"
        "                            ? quadPadControl.pathActiveOnLoad\n"
        "                            : quadPadControl.path.arg(globalConfig.shift ? \"ShiftAction\" : \"Action\")\n"
        "                    }\n"
        "                }\n",
        "                output: QtObject {\n"
        "                    property QtObject scStock: ActionOutput {\n"
        "                        target: PropertyTarget {\n"
        "                            path: globalConfig.leftParameter\n"
        "                                ? quadPadControl.pathActiveOnLoad\n"
        "                                : quadPadControl.path.arg(globalConfig.shift ? \"ShiftAction\" : \"Action\")\n"
        "                        }\n"
        "                    }\n"
        "                    property bool scStockHeld: false\n"
        "                    property bool scLoopHeld: false\n"
        "                    function setValue(channel, value, assignmentEnabled, timestamp) {\n"
        "                        if (value > 0) scLoopHeld = false\n"
        "                        const anyBj = quadPad.scBeatJumpOn || !!quadPad.scCustomBeatJumpOn\n"
        "                        if (anyBj && !(scStockHeld && !(value > 0))) {\n"
        "                            if (assignmentEnabled && value > 0 && !globalConfig.shift) {\n"
        "                                if (quadPad.scBeatJumpOn) quadPad.scBeatJumpPress(quadPad.padIndex)\n"
        "                                else if (typeof quadPad.scCustomBeatJumpPress === \"function\") quadPad.scCustomBeatJumpPress(quadPad.padIndex)\n"
        "                            }\n"
        "                            return\n"
        "                        }\n"
        "                        if (typeof scLoopHeld !== \"undefined\" && scLoopHeld && !(value > 0)) {\n"
        "                            scLoopHeld = false\n"
        "                            return\n"
        "                        }\n"
        "                        if (assignmentEnabled && value > 0 && !globalConfig.leftParameter && typeof quadPad.scIsHotCueLoop === \"function\") {\n"
        "                            const slot = quadPad.padIndex + (deckConfig.padIndexOffset || 0)\n"
        "                            if (quadPad.scIsHotCueLoop(slot)) {\n"
        "                                if (!globalConfig.shift) {\n"
        "                                    const pAct = Planck.getProperty(deckConfig.activeDeckTrackPath + \"LoopRegionActivate\" + slot)\n"
        "                                    if (pAct && pAct.translator) pAct.translator.trigger()\n"
        "                                    scLoopHeld = true\n"
        "                                    return\n"
        "                                } else {\n"
        "                                    const pDel = Planck.getProperty(deckConfig.activeDeckTrackPath + \"LoopRegionDelete\" + slot)\n"
        "                                    if (pDel && pDel.translator) pDel.translator.trigger()\n"
        "                                }\n"
        "                            }\n"
        "                        }\n"
        "                        scStockHeld = value > 0\n"
        "                        scStock.setValue(channel, value, assignmentEnabled, timestamp)\n"
        "                    }\n"
        "                }\n",
    )]
    # Keep the stock two-item BeatJump layout. The forward target lives
    # inside the size field, so it cannot widen AutoLoop / BeatJump / LEAD.
    bj = "Skins/EngineOS/UI/CompositeControls/"
    def bj_tap(action, call="p.translator.state = true", right_margin=0):
        return ('        MouseArea {\n            anchors.fill: parent\n'
                f'            anchors.rightMargin: {right_margin}\n            anchors.topMargin: -6\n            anchors.bottomMargin: -6\n'
                f'            onClicked: {{ const p = Planck.getProperty("/Engine/Deck" + beatJump.deckIndex + "/Track/BeatJump/{action}"); if (p && p.translator) {call} }}\n'
                '        }\n')
    scaled[bj + "Deck/DeckItem/BeatJump.qml"] = [
        ("import QtQuick.Layouts\n",
         "import QtQuick.Layouts\nimport QtQuick.Controls.Basic\n"),
        ("    required property BeatJumpViewInterface view\n",
         "    required property BeatJumpViewInterface view\n"
         "    property int deckIndex: 1\n"
         "    function scOpenBjPopup() {\n"
         "        if (typeof root === \"undefined\" || !root) {\n"
         "            const p = Planck.getProperty(\"/Engine/Deck\" + beatJump.deckIndex + \"/Track/BeatJump/BeatJumpIndex\")\n"
         "            if (p && p.translator) p.translator.incValue(0, 1, 0, true)\n"
         "            return\n"
         "        }\n"
         "        if (scBjPopup.opened) { scBjPopup.close(); return }\n"
         "        const pt = beatJumpText.mapToItem(root, beatJumpText.width / 2, beatJumpText.height)\n"
         "        const pw = scBjPopup.implicitWidth > 0 ? scBjPopup.implicitWidth : 138\n"
         "        const ph = scBjPopup.implicitHeight > 0 ? scBjPopup.implicitHeight : 60\n"
         "        const rw = root.width > 0 ? root.width : 1280\n"
         "        const rh = root.height > 0 ? root.height : 800\n"
         "        const px = Math.max(8, Math.min(rw - pw - 8, Math.round(pt.x - pw / 2)))\n"
         "        const py = Math.max(8, Math.min(rh - ph - 8, Math.round(pt.y + 4)))\n"
         "        scBjPopup.x = px\n"
         "        scBjPopup.y = py\n"
         "        scBjPopup.scCaretX = Math.max(14, Math.min(pw - 14, Math.round(pt.x - px)))\n"
         "        scBjPopup.open()\n"
         "        scBjPopupTimer.restart()\n"
         "    }\n"
         "    Timer {\n"
         "        id: scBjPopupTimer\n"
         "        interval: 5000\n"
         "        repeat: false\n"
         "        onTriggered: scBjPopup.close()\n"
         "    }\n"
         "    Connections {\n"
         "        target: Planck.getProperty(\"/GUI/ShowBrowseView\") ? Planck.getProperty(\"/GUI/ShowBrowseView\").translator : null\n"
         "        enabled: scBjPopup.opened\n"
         "        function onStateChanged() { scBjPopup.close() }\n"
         "    }\n"
         "    Connections {\n"
         "        target: Planck.getProperty(\"/GUI/CloseDialogs\") ? Planck.getProperty(\"/GUI/CloseDialogs\").translator : null\n"
         "        enabled: scBjPopup.opened\n"
         "        function onStateChanged() { scBjPopup.close() }\n"
         "    }\n"
         "    Connections {\n"
         "        target: typeof root !== \"undefined\" ? root : null\n"
         "        enabled: scBjPopup.opened\n"
         "        ignoreUnknownSignals: true\n"
         "        function onCurrentOverlayChanged() { scBjPopup.close() }\n"
         "    }\n"
         "    Popup {\n"
         "        id: scBjPopup\n"
         "        objectName: \"EngineX_BeatJumpPopup_\" + beatJump.deckIndex\n"
         "        property real scCaretX: 69\n"
         "        parent: typeof root !== \"undefined\" && root ? root : beatJump\n"
         "        modal: false\n"
         "        dim: false\n"
         "        padding: 0\n"
         "        closePolicy: Popup.CloseOnPressOutside | Popup.CloseOnEscape\n"
         "        onClosed: scBjPopupTimer.stop()\n"
         "        background: Item {}\n"
         "        contentItem: Item {\n"
         "            implicitWidth: scBjBox.implicitWidth\n"
         "            implicitHeight: scBjBox.implicitHeight + 6\n"
         "            Rectangle {\n"
         "                x: scBjPopup.scCaretX - 5\n"
         "                y: 1\n"
         "                width: 10\n"
         "                height: 10\n"
         "                rotation: 45\n"
         "                color: \"#22252a\"\n"
         "                border.width: 1\n"
         "                border.color: \"#e0e0e0\"\n"
         "            }\n"
         "            Rectangle {\n"
         "                id: scBjBox\n"
         "                y: 6\n"
         "                implicitWidth: scBjRow.implicitWidth + 12\n"
         "                implicitHeight: scBjRow.implicitHeight + 12\n"
         "                radius: 6\n"
         "                color: \"#22252a\"\n"
         "                border.width: 1\n"
         "                border.color: \"#e0e0e0\"\n"
         "                Rectangle {\n"
         "                    x: scBjPopup.scCaretX - 6\n"
         "                    y: -1\n"
         "                    width: 12\n"
         "                    height: 3\n"
         "                    color: \"#22252a\"\n"
         "                }\n"
         "                Row {\n"
         "                    id: scBjRow\n"
         "                    anchors.centerIn: parent\n"
         "                    spacing: 8\n"
         "                    Rectangle {\n"
         "                        objectName: \"EngineX_BeatJumpHalvePopup_\" + beatJump.deckIndex\n"
         "                        width: 58\n"
         "                        height: 40\n"
         "                        radius: 6\n"
         "                        color: scBjHalveMa.pressed ? \"#3d434e\" : \"#2c3038\"\n"
         "                        border.width: 2\n"
         "                        border.color: \"#f0f0f0\"\n"
         "                        Text {\n"
         "                            anchors.centerIn: parent\n"
         "                            text: \"\\u00d71/2\"\n"
         "                            color: \"#ffffff\"\n"
         "                            font.pixelSize: 15\n"
         "                            font.bold: true\n"
         "                        }\n"
         "                        MouseArea {\n"
         "                            id: scBjHalveMa\n"
         "                            anchors.fill: parent\n"
         "                            onClicked: {\n"
         "                                const p = Planck.getProperty(\"/Engine/Deck\" + beatJump.deckIndex + \"/Track/BeatJump/BeatJumpHalve\")\n"
         "                                if (p && p.translator) p.translator.state = true\n"
         "                                scBjPopupTimer.restart()\n"
         "                            }\n"
         "                        }\n"
         "                    }\n"
         "                    Rectangle {\n"
         "                        objectName: \"EngineX_BeatJumpDoublePopup_\" + beatJump.deckIndex\n"
         "                        width: 58\n"
         "                        height: 40\n"
         "                        radius: 6\n"
         "                        color: scBjDoubleMa.pressed ? \"#3d434e\" : \"#2c3038\"\n"
         "                        border.width: 2\n"
         "                        border.color: \"#f0f0f0\"\n"
         "                        Text {\n"
         "                            anchors.centerIn: parent\n"
         "                            text: \"\\u00d72\"\n"
         "                            color: \"#ffffff\"\n"
         "                            font.pixelSize: 15\n"
         "                            font.bold: true\n"
         "                        }\n"
         "                        MouseArea {\n"
         "                            id: scBjDoubleMa\n"
         "                            anchors.fill: parent\n"
         "                            onClicked: {\n"
         "                                const p = Planck.getProperty(\"/Engine/Deck\" + beatJump.deckIndex + \"/Track/BeatJump/BeatJumpDouble\")\n"
         "                                if (p && p.translator) p.translator.state = true\n"
         "                                scBjPopupTimer.restart()\n"
         "                            }\n"
         "                        }\n"
         "                    }\n"
         "                }\n"
         "            }\n"
         "        }\n"
         "    }\n"),
        ("        SequentialAnimation {\n            id: beatJumpImageAnimation\n",
         bj_tap("JumpBack") + "\n        SequentialAnimation {\n            id: beatJumpImageAnimation\n"),
        ("        SequentialAnimation {\n            id: beatJumpTextAnimation\n",
         '        MouseArea {\n            anchors.fill: parent\n'
         '            anchors.rightMargin: 14\n            anchors.topMargin: -6\n            anchors.bottomMargin: -6\n'
         '            onClicked: beatJump.scOpenBjPopup()\n        }\n' +
         '        Text {\n            objectName: "Deck_BeatJump_Forward"\n'
         '            anchors.right: parent.right\n            height: parent.height\n            width: 14\n'
         '            verticalAlignment: Text.AlignVCenter\n            horizontalAlignment: Text.AlignRight\n'
         '            font: beatJumpText.font\n            color: Style.font01Color\n            text: "\\u00bb"\n'
         + bj_tap("JumpForward") + "        }\n\n        SequentialAnimation {\n            id: beatJumpTextAnimation\n"),
    ]
    for rel, owner, indent in (
        ("Deck/DeckSharedItems/DeckSharedItems.qml", "deckSharedItems", "            "),
        ("DeckPerformanceData/DeckPerformanceDataContent.qml", "deckPerformanceDataContent", "        "),
        ("DeckPerformanceData/PortraitDeckPerformanceDataContent.qml", "deckPerformanceDataContent", "                "),
        ("DeckOverview/DeckOverview.qml", "control", "                    "),
        ("DeckTrackData/GroupedMiniDeckTrackDataContent.qml", "deckTrackDataContent", "                    "),
    ):
        line = indent + "view: " + owner + ".deckView.beatJumpView\n"
        scaled[bj + rel] = [(line, line + indent + "deckIndex: " + owner + ".deckView.deckData.deckIndex\n")]
        line = indent + "view: " + owner + ".deckView.autoLoopView\n"  # AutoLoop: the deck whose source's loop it shows
        scaled[bj + rel].append((line, indent + "deckIndex: " + owner + ".deckView.deckData.deckIndex\n" + line))
    # Same compact order in both deck counts: Loop / BeatJump / LEAD /
    # Cue / soft takeover / speed. Never spend the time display's width.
    scaled[bj + "DeckPerformanceData/DeckPerformanceData.qml"] = [
        ("        visible: control.deckView.deckData.songLoaded\n",
         # Stock fades this row under the download cover (opacity 0, still visible): its Loader hides then, so the cue capsule is unbound.
         '        visible: control.opacity !== 0 && (control.deckView.deckData.songLoaded || (typeof root !== "undefined" && root && root.scShadowVisible && root.scShadowVisible(control.deckView.deckData.deckIndex)))\n'),
    ]
    performance = bj + "DeckPerformanceData/DeckPerformanceDataContent.qml"
    scaled[performance] += [
        ("    Separator {\n        visible: !spacer2.visible && softTakeoverIndicators.visible\n    }\n    Item {\n        id: spacer2\n        Layout.fillWidth: true\n        visible: false\n",
         "    Separator {\n        visible: !spacer1.visible && softTakeoverIndicators.visible\n    }\n" +
         cue_capsule("    ", "deckPerformanceDataContent.deckData.deckIndex", 22, 16, compact=True, lead_sep=False, fill_width=False) +
         "\n    Item {\n        id: spacer2\n        Layout.fillWidth: true\n        visible: true\n"),
        ("        id: autoLoop\n", "        id: autoLoop\n        Layout.fillWidth: false\n        Layout.rightMargin: 4\n"),
        ("        id: beatJump\n", "        id: beatJump\n        Layout.fillWidth: false\n"),
        ("    SoftTakeoverIndicators {\n",
         "    Loader {\n"
         "        objectName: \"EngineX_DeckBarActionLoader_\" + deckPerformanceDataContent.deckData.deckIndex\n"
         "        Layout.fillWidth: false\n"
         "        Layout.alignment: Qt.AlignVCenter\n"
         "        Layout.leftMargin: 4\n"
         "        Layout.rightMargin: 4\n"
         "        active: Config.audio.fx.hasNHFx && !deckPerformanceDataContent.isRemoteDeck && typeof root !== \"undefined\" && !!root && root.scDeckBarAction !== \"off\"\n"
         "        visible: active\n"
         "        sourceComponent: Item {\n"
         "            readonly property int deckIdx: deckPerformanceDataContent.deckData.deckIndex\n"
         "            readonly property var pSlip: Planck.getProperty(\"/Engine/Deck\" + deckIdx + \"/Track/SlipMode\")\n"
         "            readonly property bool slipOn: !!(pSlip && pSlip.translator && pSlip.translator.state)\n"
         "            implicitWidth: root.scDeckBarAction === \"beatjump\" ? 80 : 56\n"
         "            implicitHeight: 24\n"
         "            Rectangle {\n"
         "                objectName: \"EngineX_DeckBarSlip_\" + deckIdx\n"
         "                anchors.fill: parent\n"
         "                visible: root.scDeckBarAction === \"slip\"\n"
         "                radius: 5\n"
         "                color: slipOn ? Style.active01Color : (scSlipMa.pressed ? \"#2c3038\" : \"#14161a\")\n"
         "                border.width: 1.5\n"
         "                border.color: slipOn ? Style.active01Color : \"#f0f0f0\"\n"
         "                Text {\n"
         "                    anchors.centerIn: parent\n"
         "                    text: \"SLIP\"\n"
         "                    font.pixelSize: 12\n"
         "                    font.bold: true\n"
         "                    color: slipOn ? Style.surface01Color : \"#ffffff\"\n"
         "                }\n"
         "                MouseArea {\n"
         "                    id: scSlipMa\n"
         "                    anchors.fill: parent\n"
         "                    onClicked: {\n"
         "                        if (pSlip && pSlip.translator && pSlip.translator.editable !== false)\n"
         "                            pSlip.translator.state = !pSlip.translator.state\n"
         "                    }\n"
         "                }\n"
         "            }\n"
         "            Row {\n"
         "                anchors.fill: parent\n"
         "                visible: root.scDeckBarAction === \"beatjump\"\n"
         "                spacing: 4\n"
         "                Rectangle {\n"
         "                    objectName: \"EngineX_DeckBarBjHalve_\" + deckIdx\n"
         "                    width: 38\n"
         "                    height: 24\n"
         "                    radius: 5\n"
         "                    color: scBarBjHalveMa.pressed ? \"#2c3038\" : \"#14161a\"\n"
         "                    border.width: 1.5\n"
         "                    border.color: \"#f0f0f0\"\n"
         "                    Text {\n"
         "                        anchors.centerIn: parent\n"
         "                        text: \"\\u00d71/2\"\n"
         "                        font.pixelSize: 11\n"
         "                        font.bold: true\n"
         "                        color: \"#ffffff\"\n"
         "                    }\n"
         "                    MouseArea {\n"
         "                        id: scBarBjHalveMa\n"
         "                        anchors.fill: parent\n"
         "                        onClicked: {\n"
         "                            const p = Planck.getProperty(\"/Engine/Deck\" + deckIdx + \"/Track/BeatJump/BeatJumpHalve\")\n"
         "                            if (p && p.translator) p.translator.state = true\n"
         "                        }\n"
         "                    }\n"
         "                }\n"
         "                Rectangle {\n"
         "                    objectName: \"EngineX_DeckBarBjDouble_\" + deckIdx\n"
         "                    width: 38\n"
         "                    height: 24\n"
         "                    radius: 5\n"
         "                    color: scBarBjDoubleMa.pressed ? \"#2c3038\" : \"#14161a\"\n"
         "                    border.width: 1.5\n"
         "                    border.color: \"#f0f0f0\"\n"
         "                    Text {\n"
         "                        anchors.centerIn: parent\n"
         "                        text: \"\\u00d72\"\n"
         "                        font.pixelSize: 11\n"
         "                        font.bold: true\n"
         "                        color: \"#ffffff\"\n"
         "                    }\n"
         "                    MouseArea {\n"
         "                        id: scBarBjDoubleMa\n"
         "                        anchors.fill: parent\n"
         "                        onClicked: {\n"
         "                            const p = Planck.getProperty(\"/Engine/Deck\" + deckIdx + \"/Track/BeatJump/BeatJumpDouble\")\n"
         "                            if (p && p.translator) p.translator.state = true\n"
         "                        }\n"
         "                    }\n"
         "                }\n"
         "            }\n"
         "        }\n"
         "    }\n\n"
         "    SoftTakeoverIndicators {\n"),
    ]
    # Both controls have spacing:6; patch() deliberately requires a unique
    # anchor, so apply it together with the control-specific view line.
    for control, width in (("autoLoop", 52), ("beatJump", 64)):
        view = "autoLoopView" if control == "autoLoop" else "beatJumpView"
        anchor = ("        view: deckPerformanceDataContent.deckView." + view + "\n" +
                  ("        deckIndex: deckPerformanceDataContent.deckView.deckData.deckIndex\n" if control == "beatJump" else ""))
        scaled[performance].append((anchor + "        spacing: 6\n", anchor + "        spacing: 4\n"))
    # Size the right speed group (▲▼, range, pitch %) from the worst-case strings
    # ("±100" and "-100.00%") measured with TextMetrics in the active font when
    # speed*TextWidth is 0, while keeping stock >0 widths 100% unchanged.
    scaled[bj + "Deck/DeckItem/SpeedInfo.qml"] = [
        ("    Text {\n        id: speedRangeText\n",
         '    TextMetrics { id: scRangeWorstMetrics; font: speedRangeText.font; text: "\\u00b1100" }\n'
         '    TextMetrics { id: scStateWorstMetrics; font: speedStateText.font; text: "-100.00%" }\n\n'
         "    Text {\n        id: speedRangeText\n"),
        ("        Layout.minimumWidth: speedRangeTextWidth\n",
         "        Layout.minimumWidth: speedRangeTextWidth > 0 ? speedRangeTextWidth : Math.max(speedRangeTextWidth, Math.ceil(scRangeWorstMetrics.width))\n"
         "        Layout.maximumWidth: speedRangeTextWidth > 0 ? Number.POSITIVE_INFINITY : Math.max(speedRangeTextWidth, Math.ceil(scRangeWorstMetrics.width))\n"),
        ("        Layout.minimumWidth: speedStateTextWidth\n        Layout.maximumWidth: speedStateTextWidth\n",
         "        Layout.minimumWidth: speedStateTextWidth > 0 ? speedStateTextWidth : Math.max(speedStateTextWidth, Math.ceil(scStateWorstMetrics.width))\n"
         "        Layout.maximumWidth: speedStateTextWidth > 0 ? speedStateTextWidth : Math.max(speedStateTextWidth, Math.ceil(scStateWorstMetrics.width))\n"),
    ]
    scaled[performance] += [
        ("        Layout.fillWidth: true\n        Layout.preferredHeight: 24\n        Layout.maximumWidth: 200\n        Layout.leftMargin: 24\n        Layout.rightMargin: 24\n",
         "        Layout.fillWidth: false\n        Layout.preferredHeight: 24\n        Layout.minimumWidth: 164\n        Layout.preferredWidth: 164\n        Layout.maximumWidth: 164\n        Layout.leftMargin: 6\n        Layout.rightMargin: 6\n"),
        ("                Layout.leftMargin: 24\n                Layout.rightMargin: 12\n",
         "                Layout.leftMargin: 4\n                Layout.rightMargin: 4\n"),
        ("                target: softTakeoverIndicators\n                Layout.rightMargin: 32\n",
         "                target: softTakeoverIndicators\n                Layout.rightMargin: 6\n"),
        ("        speedRangeTextFont: Style.fontH1\n        speedRangeTextWidth: 80\n        speedRangeTextHorizontalAlignment: Text.AlignHCenter\n\n        speedStateTextFont: Style.fontH1\n        speedStateTextWidth: 80\n        speedStateTextHorizontalAlignment: Text.AlignRight\n\n        textLayoutAlignment: Qt.AlignCenter\n        columnSpacing: 0\n",
         "        speedRangeTextFont: Style.fontH1\n        speedRangeTextWidth: 0\n        speedRangeTextHorizontalAlignment: Text.AlignRight\n\n        speedStateTextFont: Style.fontH1\n        speedStateTextWidth: 0\n        speedStateTextHorizontalAlignment: Text.AlignRight\n\n        textLayoutAlignment: Qt.AlignCenter\n        columnSpacing: 8\n"),
        ("                speedRangeTextFont: Style.fontTitle\n                speedRangeTextWidth: 144\n                speedRangeTextColor: Style.font02Color\n\n                speedStateTextFont: Style.fontTitle\n                speedStateTextWidth: 144\n",
         "                speedRangeTextFont: Style.fontTitle\n                speedRangeTextWidth: 0\n                speedRangeTextHorizontalAlignment: Text.AlignRight\n                speedRangeTextColor: Style.font02Color\n\n                speedStateTextFont: Style.fontTitle\n                speedStateTextWidth: 0\n                columnSpacing: 12\n"),
    ]
    for control, width in (("autoLoop", 52), ("beatJump", 64)):
        scaled[performance] += [
            (f"                target: {control}\n                Layout.preferredWidth: 88\n                iconWidth: 20\n                iconHeight: 12\n                textFont: Style.fontH1\n",
             f"                target: {control}\n                Layout.preferredWidth: {width}\n                iconWidth: 16\n                iconHeight: 10\n                textFont: Style.fontH3\n"),
            (f"                target: {control}\n                Layout.preferredWidth: 116\n                textFont: Style.fontTitle\n                iconWidth: 26\n                iconHeight: 16\n",
             f"                target: {control}\n                Layout.preferredWidth: {width}\n                textFont: Style.fontH3\n                iconWidth: 16\n                iconHeight: 10\n"),
        ]
    mini = bj + "DeckTrackData/GroupedMiniDeckTrackDataContent.qml"
    scaled[mini] += [
        # #288: stock hides the artist once a track loads; keep ArtistSong's stock two-line default (as SplitMini).
        ("                    artistVisible: !deckTrackDataContent.songLoaded\n", ""),
        ("                SoftTakeoverIndicators {\n", cue_capsule("                ", "deckTrackDataContent.deckIndex", 22, 16, compact=True, lead_sep=False, fill_width=True) + "\n                SoftTakeoverIndicators {\n                    iconWidth: 14\n                    iconHeight: 10\n                    flow: Flow.LeftToRight\n                    spacing: -4\n"),
        ("                spacing: 16\n                visible: deckTrackDataContent.songLoaded\n", "                spacing: 2\n                visible: deckTrackDataContent.songLoaded\n"),
        ("                    Layout.alignment: Qt.AlignLeft\n                    Layout.preferredWidth: 72\n", "                    Layout.fillWidth: false\n                    Layout.alignment: Qt.AlignLeft\n                    Layout.preferredWidth: 52\n"),
        ("                    textFont: Style.fontH1\n                    Layout.preferredWidth: 72\n", "                    Layout.fillWidth: false\n                    textFont: Style.fontH3\n                    Layout.preferredWidth: 64\n"),
        ("                    Layout.preferredHeight: 24\n                    Layout.fillWidth: true\n                    Layout.maximumWidth: 200\n",
         "                    Layout.preferredHeight: 24\n                    Layout.fillWidth: false\n                    Layout.minimumWidth: 135\n                    Layout.preferredWidth: 135\n                    Layout.maximumWidth: 135\n"),
        ("                    speedRangeTextFont: Style.fontH1\n                    speedStateTextFont: Style.fontH1\n                    speedRangeTextHorizontalAlignment: Text.AlignRight\n                    speedStateTextHorizontalAlignment: Text.AlignRight\n                    textLayoutAlignment: Qt.AlignRight | Qt.AlignVCenter\n                    flat: true\n",
         "                    speedRangeTextFont: Style.fontH1\n                    speedRangeTextWidth: 0\n                    speedRangeTextHorizontalAlignment: Text.AlignRight\n                    speedStateTextFont: Style.fontH1\n                    speedStateTextWidth: 0\n                    speedStateTextHorizontalAlignment: Text.AlignRight\n                    textLayoutAlignment: Qt.AlignRight | Qt.AlignVCenter\n                    columnSpacing: 8\n                    flat: true\n"),
    ]
    # Use control-specific beginnings to keep all anchors unique.
    scaled[mini] += [
        ("                    view: deckTrackDataContent.deckView.autoLoopView\n                    spacing: 6\n                    iconWidth: 20\n                    iconHeight: 12\n                    textFont: Style.fontH1\n",
         "                    view: deckTrackDataContent.deckView.autoLoopView\n                    spacing: 4\n                    iconWidth: 16\n                    iconHeight: 10\n                    textFont: Style.fontH3\n"),
        ("                    deckIndex: deckTrackDataContent.deckView.deckData.deckIndex\n                    spacing: 6\n                    iconWidth: 20\n                    iconHeight: 12\n",
         "                    deckIndex: deckTrackDataContent.deckView.deckData.deckIndex\n                    spacing: 4\n                    iconWidth: 16\n                    iconHeight: 10\n"),
    ]
    split_controls = """        AutoLoop {
            Layout.fillWidth: false
            Layout.preferredWidth: 52
            Layout.rightMargin: 4
            deckIndex: deckTrackDataContent.deckIndex
            view: deckTrackDataContent.deckView.autoLoopView
            spacing: 4
            iconWidth: 16
            iconHeight: 10
            textFont: Style.fontH3
        }
        BeatJump {
            Layout.fillWidth: false
            Layout.preferredWidth: 64
            view: deckTrackDataContent.deckView.beatJumpView
            deckIndex: deckTrackDataContent.deckIndex
            spacing: 4
            iconWidth: 16
            iconHeight: 10
            textFont: Style.fontH3
            visible: Config.audio.deck.hasBeatJump
        }
"""
    split_speed = """        SpeedInfo {
            Layout.leftMargin: 4
            speedState: deckTrackDataContent.deckData.speedState
            speedRange: deckTrackDataContent.deckData.speedRange
            speedRangeTextWidth: 0
            speedRangeTextHorizontalAlignment: Text.AlignRight
            speedStateTextWidth: 0
            speedStateTextHorizontalAlignment: Text.AlignRight
            columnSpacing: 8
            flat: true
        }
"""
    scaled[bj + "DeckTrackData/SplitMiniDeckTrackDataContent.qml"] = [
        ("        JP07SyncIndicator {\n", split_controls + "\n        JP07SyncIndicator {\n"),
        ("            Layout.fillWidth: true\n            Layout.preferredHeight: 24\n            Layout.maximumWidth: 160\n            Layout.leftMargin: 24\n            Layout.rightMargin: 40\n",
         "            Layout.fillWidth: false\n            Layout.preferredHeight: 24\n            Layout.minimumWidth: 160\n            Layout.preferredWidth: 160\n            Layout.maximumWidth: 160\n            Layout.leftMargin: 4\n            Layout.rightMargin: 4\n"),
        ("        DeckInfoTimeInfo {\n", cue_capsule("        ", "deckTrackDataContent.deckIndex", 22, 16, compact=True, lead_sep=False, fill_width=False) + "\n" + split_speed + "\n        DeckInfoTimeInfo {\n"),
        ("            horizontalSpacing: 36\n", "            horizontalSpacing: 18\n"),
    ]
    for item, text_id in (("AutoLoop", "autoLoopText"), ("BeatJump", "beatJumpText")):
        scaled.setdefault(bj + "Deck/DeckItem/" + item + ".qml", []).append((
            f"        id: {text_id}\n", f"        id: {text_id}\n        Layout.fillWidth: parent.Layout.preferredWidth > 0 && parent.Layout.preferredWidth <= 64\n        Layout.minimumWidth: parent.Layout.preferredWidth > 0 && parent.Layout.preferredWidth <= 64 ? 0 : -1\n        fontSizeMode: Text.HorizontalFit\n        minimumPixelSize: 14\n" +
            ("        rightPadding: 14\n" if item == "BeatJump" else "")))
    # The shadow header feeds the stock formatter its own tempo; stock users keep stock defaults.
    scaled[ROOT + "Items/Bpm.qml"] = [
        ("    property alias fractionColor: fractionText.color\n",
         "    property alias fractionColor: fractionText.color\n    readonly property real displayWidth: implicitWidth + fractionText.implicitWidth\n"
         "    property bool externalBpm: false\n"
         '    readonly property var scDeckView: deckIndex > 0 && typeof PlanckGUI !== "undefined" && PlanckGUI.views && PlanckGUI.views.performanceViewController && PlanckGUI.views.performanceViewController.deckController ? PlanckGUI.views.performanceViewController.deckController.deckViews[deckIndex - 1] : null\n'
         "    readonly property var scDeckData: scDeckView ? scDeckView.deckData : null\n"
         '    readonly property var scOrigBpm: deckIndex > 0 ? Planck.getProperty("/Engine/Deck%1/OriginalBPM".arg(deckIndex)) : null\n'
         '    readonly property var scSpeed: deckIndex > 0 ? Planck.getProperty("/Engine/Deck%1/SpeedState".arg(deckIndex)) : null\n'
         "    readonly property real scPitch: {\n"
         '        if (bpmPropertyName !== "CurrentBPM") return 0\n'
         '        if (scDeckData && typeof scDeckData.speedState === "number") return scDeckData.speedState\n'
         "        if (scSpeed && scSpeed.translator) {\n"
         '            if (typeof scSpeed.translator.unnormalized === "number") return scSpeed.translator.unnormalized\n'
         "            return parseFloat(scSpeed.translator.string) || 0\n"
         "        }\n"
         "        return 0\n"
         "    }\n"),
        ("    readonly property bool currentBPMSplitValid:",
         "    property real bpmValue: pCurrentBPM && pCurrentBPM.translator ? pCurrentBPM.translator.unnormalized : 0\n\n    readonly property bool currentBPMSplitValid:"),
        ("if (songAnalyzed && pCurrentBPM && pCurrentBPM.translator)", "if (songAnalyzed)"),
        ("pCurrentBPM.translator.unnormalized.toFixed(bpm.decimalPlaces)", "return bpmValue.toFixed(bpm.decimalPlaces)"),
        ('        } else if (hasMetaDataBpm) {\n            metaDataBpm.split(".")\n        } else {\n            ;("")\n',
         "        } else {\n"
         "            if (externalBpm) return []\n"
         "            const orig = scOrigBpm && scOrigBpm.translator ? scOrigBpm.translator.unnormalized : 0\n"
         '            const metaRaw = hasMetaDataBpm ? metaDataBpm.trim() : ""\n'
         '            const meta = metaRaw ? (parseFloat(metaRaw.replace(",", ".")) || 0) : 0\n'
         "            if (orig > 0) {\n"
         "                const live = bpmValue > 0 && Math.abs(bpmValue - orig) >= 0.001 ? bpmValue : orig * (1 + scPitch / 100)\n"
         '                return Math.max(0, live).toFixed(bpm.decimalPlaces).split(".")\n'
         "            }\n"
         "            const metaTol = !/[.,]/.test(metaRaw) ? 0.5001 : (/^[+-]?\\d+[.,]\\d$/.test(metaRaw) ? 0.0501 : 0.001)\n"
         "            if (bpmValue > 0 && meta > 0) {\n"
         "                const live = Math.abs(bpmValue - meta) <= metaTol ? bpmValue * (1 + scPitch / 100) : bpmValue\n"
         '                return Math.max(0, live).toFixed(bpm.decimalPlaces).split(".")\n'
         "            }\n"
         "            const base = (bpmValue > 0 ? bpmValue : 0) || (meta > 0 ? meta : 0)\n"
         "            if (base > 0)\n"
         '                return Math.max(0, base * (1 + scPitch / 100)).toFixed(bpm.decimalPlaces).split(".")\n'
         "            return []\n"),
    ]
    # Two decimals, and nothing else: the stock Row, colours and tap stay, and whatever stock
    # shows without an analysed tempo ("-", an unanalysed track) is stock's own text.
    # The shadow header mirrors the source deck's Sync (green BPM) and LEAD; the copy itself is in neither.
    def head(deck, field, fallback="false"):
        return f'(typeof root !== "undefined" && root && root.scShadowHeadOf && typeof root.scShadowHeadOf({deck}).{field} === "boolean" ? root.scShadowHeadOf({deck}).{field} : ({fallback}))'
    # Title, artist and key are the source's (its library's), not what Engine here reads from the copy.
    heads = 'readonly property var scHead: typeof root !== "undefined" && root && root.scShadowHeadOf ? root.scShadowHeadOf(deckIndex) : null\n'
    scaled[bj + "Deck/DeckItem/ArtistSong.qml"] = ([
        ("    readonly property string songName: view.songName\n"
         "    readonly property string artistName: view.artistName\n",
         "    " + heads +
         '    readonly property QObjProperty pScHideTitleArtist: Planck.getProperty("/Client/Preferences/HideTitleArtist")\n'
         "    readonly property bool scHideTitleArtist: !!(pScHideTitleArtist && pScHideTitleArtist.translator && pScHideTitleArtist.translator.state)\n"
         '    readonly property string songName: scHideTitleArtist ? "" : ((scHead && scHead.title) || view.songName)\n'
         '    readonly property string artistName: scHideTitleArtist ? "" : (scHead && scHead.title ? scHead.artist : view.artistName)\n'),
        ("    readonly property bool onlyFileName: view.onlyFileName\n",
         "    readonly property bool onlyFileName: view.onlyFileName && !(scHead && scHead.title)\n"),
        ("    readonly property bool isStemmed: view.stemmed\n",
         "    readonly property bool isStemmed: scHead && scHead.title ? scHead.stems : view.stemmed\n"),
        # #305: the deck header's provider mark is the track's own service's, not TIDAL's.
        ("                        source: visible ? `qrc:/streaming/${artistSong.trackSource}/Icon.png` : \"\"\n",
         "                        readonly property string scMark: typeof root !== \"undefined\" && root && root.scSlotIcon ? root.scSlotIcon(artistSong.trackSource, artistSong.deckIndex) : \"\"\n"
         "                        useOriginal: scMark !== \"\"\n"
         "                        source: visible ? (scMark !== \"\" ? scMark : `qrc:/streaming/${artistSong.trackSource}/Icon.png`) : \"\"\n"),
        ("                        visible: artistSong.isStreamingTrack\n",
         "                        visible: artistSong.isStreamingTrack || scMark !== \"\"\n"),
        ("    TapHandler {\n        id: tapHandler\n        enabled: false\n        onTapped: {\n",
         "    readonly property bool scNoSkipKeys: [\"JP11\", \"JP11S\", \"NH08\", \"NH08S\", \"NH10\"].indexOf(Config.device.name) >= 0\n"
         "    readonly property QObjProperty pScPlay: deckIndex > 0 ? Planck.getProperty(`/Engine/Deck${deckIndex}/PlayState`) : null\n"
         "    readonly property bool scPlaying: !!(pScPlay && pScPlay.translator && pScPlay.translator.state)\n"
         "    Row {\n"
         "        id: scSkipKeys\n"
         "        visible: artistSong.scNoSkipKeys && artistSong.deckIndex > 0 && !(artistSong.scHead && artistSong.scHead.title)\n"
         "        Layout.fillHeight: true\n"
         "        Layout.alignment: Qt.AlignVCenter\n"
         "        opacity: artistSong.scPlaying ? 0.3 : 1\n"
         "        Repeater {\n"
         "            model: [{g: \"\\u2039\", n: \"PreviousTrack\"}, {g: \"\\u203a\", n: \"NextTrack\"}]\n"
         "            Item {\n"
         "                width: 40; height: Math.max(32, scSkipKeys.height)\n"
         "                Text { anchors.centerIn: parent; text: modelData.g; color: artistSong.songTextColor; font.pixelSize: 36 }\n"
         "                MouseArea {\n"
         "                    anchors.fill: parent\n"
         "                    onClicked: {\n"
         "                        if (artistSong.scPlaying || artistSong.deckIndex <= 0) return\n"
         "                        const t = Planck.getProperty(`/Engine/Deck${artistSong.deckIndex}/Track/${modelData.n}`)\n"
         "                        if (t && t.translator) t.translator.state = true\n"
         "                    }\n"
         "                }\n"
         "            }\n"
         "        }\n"
         "    }\n"
         "    TapHandler {\n        id: tapHandler\n        enabled: false\n        onTapped: eventPoint => {\n"
         "            if (scSkipKeys.visible && eventPoint.position.x >= scSkipKeys.x) {\n"
         "                return\n"
         "            }\n"),
    ])
    scaled[bj + "KeyEditor/KeyInfo.qml"] = [
        ('    readonly property string currentKey: keyEditorController ? keyEditorController.getViewModel().currentKey : ""\n',
         "    " + heads +
         '    readonly property string currentKey: scHead && scHead.keyName ? (scHead.keyName === "-" ? "" : scHead.keyName)\n'
         '        : keyEditorController ? keyEditorController.getViewModel().currentKey : ""\n'),
        ("    readonly property int offset: keyEditorController ? keyEditorController.getViewModel().keyOffset : 0\n",
         "    readonly property int offset: scHead && scHead.title ? scHead.keyOffset : keyEditorController ? keyEditorController.getViewModel().keyOffset : 0\n")]
    # The source's loop lights the shadow header's loop icon and size; the copy itself does not loop.
    scaled.setdefault(bj + "Deck/DeckItem/AutoLoop.qml", []).extend([
        ("    readonly property bool loopEnabled: !!view?.loopEnableState\n",
         "    property int deckIndex: 0\n    " + heads +
         "    readonly property bool scLoop: " + head("deckIndex", "loop", "!!view?.loopEnableState") + "\n"
         "    readonly property bool loopEnabled: scLoop\n"),
        ('        text: parent.showText && autoLoop.view ? autoLoop.view.autoLoopLabel : "--"\n',
         '        text: parent.showText && autoLoop.view ? (parent.scHead && parent.scHead.loopLabel ? parent.scHead.loopLabel : autoLoop.view.autoLoopLabel) : "--"\n'),
    ])
    # Shadow deck waveforms draw the source's active/inactive loop region natively in Engine's Loop / overview items;
    # the copy's own loop transport remains off so copy playback never fights the source's position.
    scaled[v + "Common/Waveform/Waveform.qml"] = [
        (
            "    property real currentLoopInPosition: waveformView.deckData\n"
            "        ? waveformView.deckData.loopRegions.currentLoopInPosition\n"
            "        : -1\n"
            "    property real currentLoopOutPosition: waveformView.deckData\n"
            "        ? waveformView.deckData.loopRegions.currentLoopOutPosition\n"
            "        : -1\n"
            "    property int loopStatus: waveformView.deckData ? waveformView.deckData.loopRegions.currentLoopStatus : 0\n",
            '    readonly property var scHead: typeof root !== "undefined" && root && root.scShadowHeadOf ? root.scShadowHeadOf(deckIndex) : null\n'
            '    readonly property bool scHasShadowLoop: !!scHead && typeof scHead.loopStatus === "number"\n'
            '    readonly property QObjProperty pScSampleRate: Planck.getProperty("/Engine/Deck%1/Track/SampleRate".arg(deckIndex))\n'
            "    readonly property real scSampleRate: pScSampleRate && pScSampleRate.translator ? pScSampleRate.translator.value : 0\n"
            "    property real currentLoopInPosition: scHasShadowLoop\n"
            "        ? (scSampleRate > 0 && (scHead.loopStatus & 0x01) ? Math.round(scHead.loopIn * scSampleRate / 1000) : -1)\n"
            "        : waveformView.deckData\n"
            "        ? waveformView.deckData.loopRegions.currentLoopInPosition\n"
            "        : -1\n"
            "    property real currentLoopOutPosition: scHasShadowLoop\n"
            "        ? (scSampleRate > 0 && (scHead.loopStatus & 0x02) ? Math.round(scHead.loopOut * scSampleRate / 1000) : -1)\n"
            "        : waveformView.deckData\n"
            "        ? waveformView.deckData.loopRegions.currentLoopOutPosition\n"
            "        : -1\n"
            "    property int loopStatus: scHasShadowLoop\n"
            "        ? (scSampleRate > 0 ? scHead.loopStatus : 0)\n"
            "        : waveformView.deckData ? waveformView.deckData.loopRegions.currentLoopStatus : 0\n",
        ),
        (
            "    Loop {\n"
            "        id: activeLoop\n"
            '        objectName: "Deck_Waveform_ActiveLoop"\n'
            "\n"
            "        active: waveformView.deckData ? waveformView.deckData.loopRegions.loopEnableState : false\n",
            "    Loop {\n"
            "        id: activeLoop\n"
            '        objectName: "Deck_Waveform_ActiveLoop"\n'
            "\n"
            "        active: waveformView.scHasShadowLoop\n"
            "            ? !!waveformView.scHead.loop\n"
            "            : waveformView.deckData ? waveformView.deckData.loopRegions.loopEnableState : false\n",
        ),
    ]
    scaled[v + "Common/WaveformOverview/WaveformOverview.qml"] = [
        (
            "    readonly property int trackLength: overview.trackData ? overview.trackData.lengthInSamples : 0\n",
            "    readonly property int trackLength: overview.trackData ? overview.trackData.lengthInSamples : 0\n"
            '    readonly property var scHead: typeof root !== "undefined" && root && root.scShadowHeadOf ? root.scShadowHeadOf(waveformOverview.deckIndex) : null\n'
            '    readonly property bool scHasShadowLoop: !!scHead && typeof scHead.loopStatus === "number"\n'
            '    readonly property QObjProperty pScSampleRate: Planck.getProperty("/Engine/Deck%1/Track/SampleRate".arg(waveformOverview.deckIndex))\n'
            "    readonly property real scSampleRate: pScSampleRate && pScSampleRate.translator ? pScSampleRate.translator.value : 0\n",
        ),
        (
            "        TrackEndFlashWarning {\n"
            "            deckIndex: waveformOverview.deckIndex\n"
            "        }\n"
            "\n"
            "        Rectangle {\n"
            "            x: clippedLoopX\n",
            "        TrackEndFlashWarning {\n"
            "            deckIndex: waveformOverview.deckIndex\n"
            "        }\n"
            "\n"
            "        Rectangle {\n"
            '            objectName: "Deck_WaveformOverview_ActiveLoop"\n'
            "            x: clippedLoopX\n",
        ),
        (
            "            property real currentLoopInPosition: waveformOverview.deckData\n"
            "                ? waveformOverview.deckData.loopRegions.currentLoopInPosition\n"
            "                : -1\n"
            "            property real currentLoopOutPosition: waveformOverview.deckData\n"
            "                ? waveformOverview.deckData.loopRegions.currentLoopOutPosition\n"
            "                : -1\n"
            "            property bool loopEnableState: waveformOverview.deckData\n"
            "                ? waveformOverview.deckData.loopRegions.loopEnableState\n"
            "                : false\n"
            "            property int currentLoopStatus: waveformOverview.deckData\n"
            "                ? waveformOverview.deckData.loopRegions.currentLoopStatus\n"
            "                : 0\n",
            "            property real currentLoopInPosition: waveformOverview.scHasShadowLoop\n"
            "                ? (waveformOverview.scSampleRate > 0 && (waveformOverview.scHead.loopStatus & 0x01) ? Math.round(waveformOverview.scHead.loopIn * waveformOverview.scSampleRate / 1000) : -1)\n"
            "                : waveformOverview.deckData\n"
            "                ? waveformOverview.deckData.loopRegions.currentLoopInPosition\n"
            "                : -1\n"
            "            property real currentLoopOutPosition: waveformOverview.scHasShadowLoop\n"
            "                ? (waveformOverview.scSampleRate > 0 && (waveformOverview.scHead.loopStatus & 0x02) ? Math.round(waveformOverview.scHead.loopOut * waveformOverview.scSampleRate / 1000) : -1)\n"
            "                : waveformOverview.deckData\n"
            "                ? waveformOverview.deckData.loopRegions.currentLoopOutPosition\n"
            "                : -1\n"
            "            property bool loopEnableState: waveformOverview.scHasShadowLoop\n"
            "                ? !!waveformOverview.scHead.loop\n"
            "                : waveformOverview.deckData\n"
            "                ? waveformOverview.deckData.loopRegions.loopEnableState\n"
            "                : false\n"
            "            property int currentLoopStatus: waveformOverview.scHasShadowLoop\n"
            "                ? (waveformOverview.scSampleRate > 0 ? waveformOverview.scHead.loopStatus : 0)\n"
            "                : waveformOverview.deckData\n"
            "                ? waveformOverview.deckData.loopRegions.currentLoopStatus\n"
            "                : 0\n",
        ),
        (
            "            WaveformOverviewQuickCueMarker {\n"
            "                objectName: \"Deck_WaveformOverview_QuickCueMarker\"\n"
            "                x: trackLength > 0 ? (quickCuePosition / trackLength) * parent.width - width / 2.0 : -width / 2.0\n"
            "                height: availableHeight\n"
            "\n"
            "                property int cueIndex: index + 1\n"
            "                property var quickCue: waveformOverview.deckData && waveformOverview.deckData.getQuickCue(cueIndex)\n"
            "                visible: quickCue ? quickCue.exists : false\n"
            "                property real quickCuePosition: quickCue ? quickCue.position : 0\n"
            "                markerColor: quickCue ? quickCue.color : \"red\"\n"
            "\n"
            "                triangleScale: waveformOverview.markerScale\n"
            "            }\n",
            "            WaveformOverviewQuickCueMarker {\n"
            "                objectName: \"Deck_WaveformOverview_QuickCueMarker\"\n"
            "                x: trackLength > 0 ? (quickCuePosition / trackLength) * parent.width - width / 2.0 : -width / 2.0\n"
            "                height: availableHeight\n"
            "\n"
            "                property int cueIndex: index + 1\n"
            "                property var quickCue: waveformOverview.deckData && waveformOverview.deckData.getQuickCue(cueIndex)\n"
            "                visible: quickCue ? quickCue.exists : false\n"
            "                property real quickCuePosition: quickCue ? quickCue.position : 0\n"
            "                markerColor: quickCue ? quickCue.color : \"red\"\n"
            "\n"
            "                triangleScale: waveformOverview.markerScale\n"
            "\n"
            "                Rectangle {\n"
            "                    objectName: \"Deck_WaveformOverview_QuickCueBadge_\" + cueIndex\n"
            "                    visible: parent.visible && waveformOverview.height >= 36\n"
            "                    width: 11\n"
            "                    height: 11\n"
            "                    radius: 2\n"
            "                    x: Math.max(-parent.x, Math.min(waveformOverviewContainer.width - parent.x - width, (parent.width - width) / 2.0))\n"
            "                    y: Math.min(waveformOverviewContainer.height - height, parent.height - height + 1)\n"
            "                    color: \"#000000\"\n"
            "                    border.width: 1\n"
            "                    border.color: parent.markerColor\n"
            "\n"
            "                    Text {\n"
            "                        anchors.centerIn: parent\n"
            "                        text: String(cueIndex)\n"
            "                        color: parent.border.color\n"
            "                        font.pixelSize: 9\n"
            "                        font.bold: true\n"
            "                        horizontalAlignment: Text.AlignHCenter\n"
            "                        verticalAlignment: Text.AlignVCenter\n"
            "                    }\n"
            "                }\n"
            "            }\n",
        ),
    ]
    scaled[ROOT + "Views/MainView/Components/JP07SyncIndicator.qml"] = [
        ("    readonly property bool displayPhaseMeter: controller.enabled\n",
         "    readonly property bool displayPhaseMeter: " + head("deckIndex", "phaseMeter", "!!controller && controller.enabled") + "\n"),
        ("    property bool isMaster: pDeckIsMaster.translator && pDeckIsMaster.translator.state\n",
         "    property bool isMaster: " + head("deckIndex", "master", "pDeckIsMaster.translator && pDeckIsMaster.translator.state") + "\n")]
    # A shadow deck's phase meter shows the source's: its copy is out of Sync, so Engine never aligns it here.
    scaled[ROOT + "Views/MainView/PhaseMeter.qml"] = [
        ("    readonly property bool isAligned: controller.isAligned\n",
         "    readonly property bool isAligned: " + head("deckIndex", "aligned", "controller.isAligned") + "\n"),
        ("    readonly property bool isActive: controller.active\n",
         "    readonly property bool isActive: " + head("deckIndex", "phaseActive", "controller.active") + "\n"),
        # The source's phase: the copy's own offset jumps as the copy follows (lines jumped on green, needle wild off it).
        ("        value: controller.phaseOffset\n",
         '        value: typeof root !== "undefined" && root && root.scShadowHeadOf && typeof root.scShadowHeadOf(deckIndex).phase === "number" ? root.scShadowHeadOf(deckIndex).phase : controller.phaseOffset\n'),
        # Shadow deck phase updates arrive on deck posts (~500 ms heartbeat + immediate edges), while local decks
        # get per-frame C++ phaseOffset from TrackDeck. Keep local decks on stock direct Binding, and extrapolate
        # shadow decks forward at the tempo difference (leadBpm - srcBpm) / 60 via native C++ QML animations
        # (with edge wrap across +/-0.5), zero per-frame JS and zero extra steady-state posts.
        ('    property double phase: 0\n'
         '    Binding {\n'
         '        target: phaseMeter\n'
         '        when: visible\n'
         '        property: "phase"\n',
         '    readonly property bool scShadowPhase: typeof root !== "undefined" && root && root.scShadowHeadOf && typeof root.scShadowHeadOf(deckIndex).phase === "number"\n'
         '    readonly property var scMasterTempo: scShadowPhase && typeof Planck !== "undefined" && Planck && Planck.getProperty ? Planck.getProperty("/Engine/Master/MasterTempo") : null\n'
         '    readonly property double scMasterBpm: scMasterTempo && scMasterTempo.translator ? (Number(scMasterTempo.translator.unnormalized) || 0) : 0\n'
         '    readonly property double scSrcBpm: scShadowPhase && typeof root !== "undefined" && root && root.scShadowHeadOf ? (Number(root.scShadowHeadOf(deckIndex).phaseBpm) || 0) : 0\n'
         '    readonly property bool scSrcRun: scShadowPhase && typeof root !== "undefined" && root && root.scShadowHeadOf ? (root.scShadowHeadOf(deckIndex).phaseRun !== false) : false\n'
         '    readonly property double scPhaseRate: scShadowPhase && isActive && scSrcRun && scMasterBpm > 0 && scSrcBpm > 0 && Math.abs((scMasterBpm - scSrcBpm) / 60) <= 4 ? (scMasterBpm - scSrcBpm) / 60 : 0\n'
         '    property double scPhaseTarget: 0\n'
         '    property double scDriftRate: 0\n'
         '    property double scDriftEndAt: 0\n'
         '    property bool scPhasePrimed: false\n'
         '    property double phase: 0\n'
         '    function scWrapPhase(v) {\n'
         '        let x = v - Math.round(v)\n'
         '        if (x <= -0.5) x += 1\n'
         '        return x\n'
         '    }\n'
         '    function scShadowPhaseVal() {\n'
         '        return typeof root !== "undefined" && root && root.scShadowHeadOf && typeof root.scShadowHeadOf(deckIndex).phase === "number" ? root.scShadowHeadOf(deckIndex).phase : 0\n'
         '    }\n'
         '    function scComputePhaseRate() {\n'
         '        if (!scShadowPhase || !isActive) return 0\n'
         '        const h = typeof root !== "undefined" && root && root.scShadowHeadOf ? root.scShadowHeadOf(deckIndex) : null\n'
         '        if (!h || h.phaseRun === false) return 0\n'
         '        const sb = Number(h.phaseBpm) || 0\n'
         '        const mb = scMasterTempo && scMasterTempo.translator ? (Number(scMasterTempo.translator.unnormalized) || 0) : 0\n'
         '        if (!(sb > 0) || !(mb > 0)) return 0\n'
         '        const r = (mb - sb) / 60\n'
         '        return Math.abs(r) <= 4 ? r : 0\n'
         '    }\n'
         '    function scStopPhaseAnims() {\n'
         '        scPhaseAnim.stop()\n'
         '        scPhaseWrapAnim.stop()\n'
         '        scPhaseDriftAnim.stop()\n'
         '        scDriftRate = 0\n'
         '        scDriftEndAt = 0\n'
         '    }\n'
         '    function scStartDrift(cur, join, blendMs, rate) {\n'
         '        const now = Date.now()\n'
         '        scStopPhaseAnims()\n'
         '        const absR = Math.abs(rate)\n'
         '        const dir = rate > 0 ? 1 : -1\n'
         '        const edge = dir > 0 ? 0.5 : -0.5\n'
         '        if (blendMs > 0) {\n'
         '            const dBlend = scWrapPhase(join - cur)\n'
         '            if (Math.abs(join - cur) > 0.5 && Math.abs(dBlend) > 1e-6) {\n'
         '                const bEdge = dBlend > 0 ? 0.5 : -0.5\n'
         '                const d1 = Math.max(0, Math.min(blendMs, Math.round(blendMs * Math.abs(bEdge - cur) / Math.abs(dBlend))))\n'
         '                scDriftBlend1.from = cur\n'
         '                scDriftBlend1.to = bEdge\n'
         '                scDriftBlend1.duration = d1\n'
         '                scDriftBlendJump.value = -bEdge\n'
         '                scDriftBlend2.from = -bEdge\n'
         '                scDriftBlend2.to = join\n'
         '                scDriftBlend2.duration = Math.max(0, blendMs - d1)\n'
         '            } else {\n'
         '                scDriftBlend1.from = cur\n'
         '                scDriftBlend1.to = join\n'
         '                scDriftBlend1.duration = blendMs\n'
         '                scDriftBlendJump.value = join\n'
         '                scDriftBlend2.from = join\n'
         '                scDriftBlend2.to = join\n'
         '                scDriftBlend2.duration = 0\n'
         '            }\n'
         '        } else {\n'
         '            scDriftBlend1.from = join\n'
         '            scDriftBlend1.to = join\n'
         '            scDriftBlend1.duration = 0\n'
         '            scDriftBlendJump.value = join\n'
         '            scDriftBlend2.from = join\n'
         '            scDriftBlend2.to = join\n'
         '            scDriftBlend2.duration = 0\n'
         '        }\n'
         '        const leg1 = dir > 0 ? Math.max(0, 0.5 - join) : Math.max(0, join + 0.5)\n'
         '        const leg1Ms = Math.max(0, Math.round(leg1 / absR * 1000))\n'
         '        const periodMs = Math.max(250, Math.round(1000 / absR))\n'
         '        const loops = Math.max(1, Math.min(8, Math.ceil(2500 / periodMs)))\n'
         '        scDriftLeg1.from = join\n'
         '        scDriftLeg1.to = edge\n'
         '        scDriftLeg1.duration = leg1Ms\n'
         '        scDriftWrapJump.value = -edge\n'
         '        scDriftCycle.from = -edge\n'
         '        scDriftCycle.to = edge\n'
         '        scDriftCycle.duration = periodMs\n'
         '        scDriftCycleJump.value = -edge\n'
         '        scDriftLoop.loops = loops\n'
         '        scDriftRate = rate\n'
         '        scDriftEndAt = now + blendMs + leg1Ms + periodMs * loops\n'
         '        scPhaseDriftAnim.start()\n'
         '    }\n'
         '    function scSyncPhase(mode) {\n'
         '        if (!visible || !scShadowPhase || !isActive) {\n'
         '            scStopPhaseAnims()\n'
         '            if (visible && scShadowPhase) phase = scShadowPhaseVal()\n'
         '            scPhasePrimed = false\n'
         '            return\n'
         '        }\n'
         '        const snap = mode === "snap" || mode === true\n'
         '        const dst = snap ? scShadowPhaseVal() : scPhaseTarget\n'
         '        const rate = scComputePhaseRate()\n'
         '        const absR = Math.abs(rate)\n'
         '        if (isAligned && dst === 0 && absR < 0.005) {\n'
         '            scStopPhaseAnims()\n'
         '            phase = 0\n'
         '            scPhasePrimed = true\n'
         '            return\n'
         '        }\n'
         '        const ageMs = typeof root !== "undefined" && root && root.scShadowPhaseAgeOf ? (Number(root.scShadowPhaseAgeOf(deckIndex)) || 0) : 0\n'
         '        if (snap || !scPhasePrimed) {\n'
         '            scStopPhaseAnims()\n'
         '            const p0 = absR >= 1e-4 ? scWrapPhase(dst + rate * (ageMs / 1000)) : dst\n'
         '            phase = p0\n'
         '            scPhasePrimed = true\n'
         '            if (absR >= 1e-4) scStartDrift(p0, p0, 0, rate)\n'
         '            return\n'
         '        }\n'
         '        const cur = phase\n'
         '        if (mode === "rate") {\n'
         '            if (absR < 1e-4) {\n'
         '                if (scPhaseDriftAnim.running) scStopPhaseAnims()\n'
         '                return\n'
         '            }\n'
         '            if (scPhaseDriftAnim.running && Math.abs(rate - scDriftRate) < 0.0005 && (scDriftEndAt - Date.now()) > 1000) return\n'
         '            scStartDrift(cur, cur, 0, rate)\n'
         '            return\n'
         '        }\n'
         '        if (absR >= 1e-4) {\n'
         '            const dstNow = scWrapPhase(dst + rate * (ageMs / 1000))\n'
         '            const err = scWrapPhase(dstNow - cur)\n'
         '            const deadband = Math.min(0.02, 0.011 + absR * 0.04)\n'
         '            if (scPhaseDriftAnim.running && Math.abs(rate - scDriftRate) < 0.0005 && (scDriftEndAt - Date.now()) > 1000 && Math.abs(err) <= deadband) return\n'
         '            const blendMs = Math.abs(err) >= 0.025 ? 80 : 120\n'
         '            const join = scWrapPhase(dstNow + rate * (blendMs / 1000))\n'
         '            scStartDrift(cur, join, blendMs, rate)\n'
         '            return\n'
         '        }\n'
         '        const d = scWrapPhase(dst - cur)\n'
         '        if (Math.abs(d) < 1e-6) {\n'
         '            scStopPhaseAnims()\n'
         '            phase = dst\n'
         '            return\n'
         '        }\n'
         '        const dur = 100\n'
         '        scStopPhaseAnims()\n'
         '        if (Math.abs(dst - cur) > 0.5) {\n'
         '            const edge = d > 0 ? 0.5 : -0.5\n'
         '            const d1 = Math.max(0, Math.min(dur, Math.round(dur * Math.abs(edge - cur) / Math.abs(d))))\n'
         '            scWrap1.from = cur\n'
         '            scWrap1.to = edge\n'
         '            scWrap1.duration = d1\n'
         '            scWrapJump.value = -edge\n'
         '            scWrap2.from = -edge\n'
         '            scWrap2.to = dst\n'
         '            scWrap2.duration = Math.max(0, dur - d1)\n'
         '            scPhaseWrapAnim.start()\n'
         '        } else {\n'
         '            scPhaseAnim.from = cur\n'
         '            scPhaseAnim.to = dst\n'
         '            scPhaseAnim.duration = dur\n'
         '            scPhaseAnim.start()\n'
         '        }\n'
         '    }\n'
         '    NumberAnimation {\n'
         '        id: scPhaseAnim\n'
         '        target: phaseMeter\n'
         '        property: "phase"\n'
         '        easing.type: Easing.Linear\n'
         '    }\n'
         '    SequentialAnimation {\n'
         '        id: scPhaseWrapAnim\n'
         '        NumberAnimation {\n'
         '            id: scWrap1\n'
         '            target: phaseMeter\n'
         '            property: "phase"\n'
         '            easing.type: Easing.Linear\n'
         '        }\n'
         '        PropertyAction {\n'
         '            id: scWrapJump\n'
         '            target: phaseMeter\n'
         '            property: "phase"\n'
         '        }\n'
         '        NumberAnimation {\n'
         '            id: scWrap2\n'
         '            target: phaseMeter\n'
         '            property: "phase"\n'
         '            easing.type: Easing.Linear\n'
         '        }\n'
         '    }\n'
         '    SequentialAnimation {\n'
         '        id: scPhaseDriftAnim\n'
         '        NumberAnimation {\n'
         '            id: scDriftBlend1\n'
         '            target: phaseMeter\n'
         '            property: "phase"\n'
         '            easing.type: Easing.Linear\n'
         '        }\n'
         '        PropertyAction {\n'
         '            id: scDriftBlendJump\n'
         '            target: phaseMeter\n'
         '            property: "phase"\n'
         '        }\n'
         '        NumberAnimation {\n'
         '            id: scDriftBlend2\n'
         '            target: phaseMeter\n'
         '            property: "phase"\n'
         '            easing.type: Easing.Linear\n'
         '        }\n'
         '        NumberAnimation {\n'
         '            id: scDriftLeg1\n'
         '            target: phaseMeter\n'
         '            property: "phase"\n'
         '            easing.type: Easing.Linear\n'
         '        }\n'
         '        PropertyAction {\n'
         '            id: scDriftWrapJump\n'
         '            target: phaseMeter\n'
         '            property: "phase"\n'
         '        }\n'
         '        SequentialAnimation {\n'
         '            id: scDriftLoop\n'
         '            loops: 1\n'
         '            NumberAnimation {\n'
         '                id: scDriftCycle\n'
         '                target: phaseMeter\n'
         '                property: "phase"\n'
         '                easing.type: Easing.Linear\n'
         '            }\n'
         '            PropertyAction {\n'
         '                id: scDriftCycleJump\n'
         '                target: phaseMeter\n'
         '                property: "phase"\n'
         '            }\n'
         '        }\n'
         '    }\n'
         '    onScPhaseTargetChanged: scSyncPhase("target")\n'
         '    onScPhaseRateChanged: scSyncPhase("rate")\n'
         '    onScShadowPhaseChanged: scSyncPhase("snap")\n'
         '    onIsActiveChanged: scSyncPhase("snap")\n'
         '    onIsAlignedChanged: if (isAligned && Math.abs(scComputePhaseRate()) < 0.005) scSyncPhase("snap")\n'
         '    onVisibleChanged: scSyncPhase("snap")\n'
         '    onDeckIndexChanged: scSyncPhase("snap")\n'
         '    Component.onCompleted: scSyncPhase("snap")\n'
         '    Binding {\n'
         '        target: phaseMeter\n'
         '        when: visible && !scShadowPhase\n'
         '        property: "phase"\n'
         '        value: controller ? controller.phaseOffset : 0\n'
         '        restoreMode: Binding.RestoreNone\n'
         '    }\n'
         '    Binding {\n'
         '        target: phaseMeter\n'
         '        when: visible && scShadowPhase\n'
         '        property: "scPhaseTarget"\n')]
    scaled[bj + "Deck/DeckItem/BpmInfo.qml"] = [
        ("    readonly property bool syncEnabled: deckController && deckController.syncInfoViewController.syncEnabled\n",
         "    readonly property bool syncEnabled: " + head("deckIndex", "sync", "deckController && deckController.syncInfoViewController.syncEnabled") + "\n"),
        ("    property bool tappable: true\n",
         "    Layout.minimumWidth: implicitWidth\n    property bool tappable: true\n"
         '    readonly property var scDeckView: deckIndex > 0 && typeof PlanckGUI !== "undefined" && PlanckGUI.views && PlanckGUI.views.performanceViewController && PlanckGUI.views.performanceViewController.deckController ? PlanckGUI.views.performanceViewController.deckController.deckViews[deckIndex - 1] : null\n'
         "    readonly property var scDeckData: scDeckView ? scDeckView.deckData : null\n"
         '    readonly property var scLoaded: deckIndex > 0 ? Planck.getProperty("/Engine/Deck%1/Track/SongLoaded".arg(deckIndex)) : null\n'
         '    readonly property var scOrigBpm: deckIndex > 0 ? Planck.getProperty("/Engine/Deck%1/OriginalBPM".arg(deckIndex)) : null\n'
         '    readonly property var scBpm: deckIndex > 0 ? Planck.getProperty("/Engine/Deck%1/CurrentBPM".arg(deckIndex)) : null\n'
         '    readonly property var scAnalyzed: deckIndex > 0 ? Planck.getProperty("/Engine/Deck%1/Track/SongAnalyzed".arg(deckIndex)) : null\n'
         '    readonly property var scSpeed: deckIndex > 0 ? Planck.getProperty("/Engine/Deck%1/SpeedState".arg(deckIndex)) : null\n'
         '    readonly property var scMetaBpm: deckIndex > 0 ? Planck.getProperty("/Engine/Deck%1/Track/MetaDataBPM".arg(deckIndex)) : null\n'
         "    readonly property var scBpm2: {\n"
         '        const dec = typeof root !== "undefined" && root && root.scBpmDecimals === 1 ? 1 : 2\n'
         '        const loaded = scDeckData && typeof scDeckData.songLoaded === "boolean"\n'
         "            ? scDeckData.songLoaded\n"
         '            : (scLoaded && scLoaded.translator && typeof scLoaded.translator.state === "boolean"\n'
         "                ? scLoaded.translator.state\n"
         '                : !!(bpmInfoView && bpmInfoView.bpmText && bpmInfoView.bpmText !== "-"))\n'
         "        if (!bpmInfoView || !loaded) return null\n"
         "        if (scAnalyzed && scAnalyzed.translator && scAnalyzed.translator.state\n"
         "            && scBpm && scBpm.translator && scBpm.translator.unnormalized > 0)\n"
         '            return dec === 1 ? null : scBpm.translator.unnormalized.toFixed(2).split(".")\n'
         "        const orig = scOrigBpm && scOrigBpm.translator ? scOrigBpm.translator.unnormalized : 0\n"
         "        const cur = scBpm && scBpm.translator ? scBpm.translator.unnormalized : 0\n"
         '        const pitch = scDeckData && typeof scDeckData.speedState === "number"\n'
         "            ? scDeckData.speedState\n"
         "            : (scSpeed && scSpeed.translator\n"
         '                ? (typeof scSpeed.translator.unnormalized === "number"\n'
         "                    ? scSpeed.translator.unnormalized\n"
         "                    : (parseFloat(scSpeed.translator.string) || 0))\n"
         "                : 0)\n"
         '        const metaRaw = scMetaBpm && scMetaBpm.translator && scMetaBpm.translator.string ? scMetaBpm.translator.string.trim() : ""\n'
         '        const meta = metaRaw ? (parseFloat(metaRaw.replace(",", ".")) || 0) : 0\n'
         '        const textRaw = bpmInfoView.bpmText && bpmInfoView.bpmText !== "-" ? (bpmInfoView.bpmText + (bpmInfoView.bpmFractionalText || "")).trim() : ""\n'
         '        const textVal = textRaw ? (parseFloat(textRaw.replace(",", ".")) || 0) : 0\n'
         "        const metaTol = !/[.,]/.test(metaRaw) ? 0.5001 : (/^[+-]?\\d+[.,]\\d$/.test(metaRaw) ? 0.0501 : 0.001)\n"
         "        const synced = orig > 0\n"
         "            ? (cur > 0 && Math.abs(cur - orig) >= 0.001)\n"
         "            : (cur > 0 && meta > 0 && Math.abs(cur - meta) > metaTol)\n"
         "        if (dec === 1 && pitch === 0 && !synced) return null\n"
         "        if (orig > 0) {\n"
         "            const live = synced ? cur : orig * (1 + pitch / 100)\n"
         '            return Math.max(0, live).toFixed(dec).split(".")\n'
         "        }\n"
         "        if (cur > 0 && meta > 0) {\n"
         "            const live = synced ? cur : cur * (1 + pitch / 100)\n"
         '            return Math.max(0, live).toFixed(dec).split(".")\n'
         "        }\n"
         "        const base = (cur > 0 ? cur : 0) || (meta > 0 ? meta : 0) || (textVal > 0 ? textVal : 0)\n"
         "        if (base <= 0) return null\n"
         '        return Math.max(0, base * (1 + pitch / 100)).toFixed(dec).split(".")\n'
         "    }\n"),
        ("                text: bpmInfoView && bpmInfoView.bpmText\n",
         "                text: bpmInfo.scBpm2 ? bpmInfo.scBpm2[0] : bpmInfoView && bpmInfoView.bpmText\n"),
        ("                text: bpmInfoView && bpmInfoView.bpmFractionalText\n",
         '                text: bpmInfo.scBpm2 ? "." + bpmInfo.scBpm2[1] : bpmInfoView && bpmInfoView.bpmFractionalText\n'),
    ]
    scaled["ControlSurfaceModules/ControlSurfaceModules/private/ActionPadRGBLed.qml"] = [
        ("    enabled: deckConfig.inDJMode\n", "    enabled: deckConfig.inDJMode\n" + pad_brt),
        # Beat Jump pad mode (players + custom pad mode button): stock palette colours through the same brightness path.
        ("    readonly property int padIndex: index + 1\n",
         "    readonly property int padIndex: index + 1\n"
         "    readonly property bool scBeatJumpOn: typeof globalConfig !== \"undefined\" && !!globalConfig && ((!!globalConfig.scBeatJumpPads && (globalConfig.scBeatJumpDecks & globalConfig.scBeatJumpBit(deckConfig.activeDeckPath)) !== 0) || (typeof globalConfig.scIsCustomBeatJump === \"function\" && globalConfig.scIsCustomBeatJump(deckConfig.activeDeckPath)))\n"
         "    readonly property color scBeatJumpColor: !deckConfig.padsEnabled || index > ((typeof globalConfig !== \"undefined\" && !!globalConfig && typeof globalConfig.scIsCustomBeatJump === \"function\" && globalConfig.scIsCustomBeatJump(deckConfig.activeDeckPath)) ? 3 : 1) ? globalConfig.padDisabledColor\n"
         "        : index === 0 ? globalConfig.systemBlueLedColor : index === 1 ? globalConfig.padsModeSelectedAltColor : index === 2 ? globalConfig.ledYellowColor : globalConfig.systemWhiteLedColor\n"),
        ("    listenToEditable: true\n", "    listenToEditable: !scBeatJumpOn\n"),
        ("    listenToFlash: deckConfig.inDJMode\n", "    listenToFlash: deckConfig.inDJMode && !scBeatJumpOn\n"),
        ("    pState: Planck.getProperty(padPath + \"State\")\n", "    pState: scBeatJumpOn ? null : Planck.getProperty(padPath + \"State\")\n"),
        ("    pColor: deckConfig.padsEnabled && !colorOverride && !deckConfig.padsModeIsSlicer\n",
         "    pColor: !scBeatJumpOn && deckConfig.padsEnabled && !colorOverride && !deckConfig.padsModeIsSlicer\n"),
        ("    onColor: {\n        if (deckConfig.padsEnabled) {\n",
         "    onColor: {\n        if (scBeatJumpOn) {\n            scBeatJumpColor\n        } else if (deckConfig.padsEnabled) {\n"),
        ("        if ((deckConfig.padsModeIsLoop && colorOverride) || (deckConfig.padsModeIsAutoLoop && padState)) {\n"
         "            deckConfig.pTempoSyncedFlashState\n",
         "        if ((deckConfig.padsModeIsLoop && colorOverride) || (deckConfig.padsModeIsAutoLoop && padState)) {\n"
         "            deckConfig.pTempoSyncedFlashState\n"
         "        } else if (deckConfig.padsMode === \"CUES\" && (function() {\n"
         "            const slot = (deckConfig.padIndexOffset || 0) + padIndex\n"
         "            if (slot < 1 || slot > 8) return false\n"
         "            const base = deckConfig.activeDeckTrackPath\n"
         "            const pBg = Planck.getProperty(base + \"LoopRegion\" + slot + \"BackgroundActive\")\n"
         "            if (!(pBg && pBg.translator && pBg.translator.state)) return false\n"
         "            const pEx = Planck.getProperty(base + \"QuickCue\" + slot + \"Exists\")\n"
         "            const pFl = Planck.getProperty(base + \"LoopRegionFilled\" + slot)\n"
         "            if (!(pEx && pEx.translator && pEx.translator.state) || !(pFl && pFl.translator && pFl.translator.state)) return false\n"
         "            const pQp = Planck.getProperty(base + \"QuickCue\" + slot + \"Position\")\n"
         "            const pLp = Planck.getProperty(base + \"LoopRegionInPosition\" + slot)\n"
         "            return !!(pQp && pQp.translator && pLp && pLp.translator && Math.abs(pQp.translator.value - pLp.translator.value) <= 512)\n"
         "        })()) {\n"
         "            deckConfig.pTempoSyncedFlashState\n"),
    ]
    scaled["ControlSurfaceModules/ControlSurfaceModules/private/ActionPadSimpleLed.qml"] = [
        ("    readonly property int padIndex: index + 1\n",
         "    readonly property int padIndex: index + 1\n"
         "    readonly property bool scBeatJumpOn: typeof globalConfig !== \"undefined\" && !!globalConfig && !!globalConfig.scBeatJumpPads && (globalConfig.scBeatJumpDecks & globalConfig.scBeatJumpBit(deckConfig.activeDeckPath)) !== 0\n"
         "    readonly property bool scCustomBeatJumpOn: typeof globalConfig !== \"undefined\" && !!globalConfig && typeof globalConfig.scIsCustomBeatJump === \"function\" && globalConfig.scIsCustomBeatJump(deckConfig.activeDeckPath)\n"
         "    readonly property int scHotCueSlot: (deckConfig.padIndexOffset || 0) + padIndex\n"
         "    readonly property bool scHotCueLoopActive: {\n"
         "        if (deckConfig.padsMode !== \"CUES\" || scHotCueSlot < 1 || scHotCueSlot > 8) return false\n"
         "        const base = deckConfig.activeDeckTrackPath\n"
         "        const pBg = Planck.getProperty(base + \"LoopRegion\" + scHotCueSlot + \"BackgroundActive\")\n"
         "        if (!(pBg && pBg.translator && pBg.translator.state)) return false\n"
         "        const pEx = Planck.getProperty(base + \"QuickCue\" + scHotCueSlot + \"Exists\")\n"
         "        const pFl = Planck.getProperty(base + \"LoopRegionFilled\" + scHotCueSlot)\n"
         "        if (!(pEx && pEx.translator && pEx.translator.state) || !(pFl && pFl.translator && pFl.translator.state)) return false\n"
         "        const pQp = Planck.getProperty(base + \"QuickCue\" + scHotCueSlot + \"Position\")\n"
         "        const pLp = Planck.getProperty(base + \"LoopRegionInPosition\" + scHotCueSlot)\n"
         "        return !!(pQp && pQp.translator && pLp && pLp.translator && Math.abs(pQp.translator.value - pLp.translator.value) <= 512)\n"
         "    }\n"),
        ("    readonly property int ledValue: {\n        if (deckConfig.padsEnabled) {\n",
         "    readonly property int ledValue: {\n        if (scBeatJumpOn) {\n            deckConfig.padsEnabled && index <= 1 ? 127 : 0\n        } else if (scCustomBeatJumpOn) {\n            deckConfig.padsEnabled && index <= 3 ? 127 : 0\n        } else if (deckConfig.padsEnabled) {\n"),
        ("                case \"CUES\":\n"
         "                    if (padState) {\n"
         "                        isPressed ? 1 : 127\n"
         "                    } else {\n",
         "                case \"CUES\":\n"
         "                    if (padState) {\n"
         "                        if (scHotCueLoopActive) {\n"
         "                            deckConfig.tempoSyncedFlashState ? 127 : 0\n"
         "                        } else {\n"
         "                            isPressed ? 1 : 127\n"
         "                        }\n"
         "                    } else {\n"),
    ]
    scaled["ControlSurfaceModules/ControlSurfaceModules/private/QuadPadRGBLed.qml"] = [
        ("    idx: note\n",
         "    idx: note\n" + pad_brt
         + "    readonly property bool scBeatJumpOn: typeof globalConfig !== \"undefined\" && !!globalConfig && !!globalConfig.scBeatJumpPads && (globalConfig.scBeatJumpDecks & globalConfig.scBeatJumpBit(deckConfig.activeDeckPath)) !== 0\n"
         + "    readonly property bool scCustomBeatJumpOn: typeof globalConfig !== \"undefined\" && !!globalConfig && typeof globalConfig.scIsCustomBeatJump === \"function\" && globalConfig.scIsCustomBeatJump(deckConfig.activeDeckPath)\n"
         + "    readonly property color scBeatJumpColor: !deckConfig.padsEnabled || padIndex > 2 ? globalConfig.padDisabledColor\n"
         + "        : padIndex === 1 ? globalConfig.systemBlueLedColor : globalConfig.padsModeSelectedAltColor\n"
         + "    readonly property color scCustomBeatJumpColor: !deckConfig.padsEnabled || padIndex > 4 ? globalConfig.padDisabledColor\n"
         + "        : padIndex === 1 ? globalConfig.systemBlueLedColor : padIndex === 2 ? globalConfig.padsModeSelectedAltColor : padIndex === 3 ? globalConfig.ledYellowColor : globalConfig.systemWhiteLedColor\n"),
        ("    listenToEditable: !perQuadrantColors\n", "    listenToEditable: !scBeatJumpOn && !scCustomBeatJumpOn && !perQuadrantColors\n"),
        ("    listenToFlash: !perQuadrantColors\n", "    listenToFlash: !scBeatJumpOn && !scCustomBeatJumpOn && !perQuadrantColors\n"),
        ("    pState: perQuadrantColors ? null : Planck.getProperty(padPath + \"State\")\n",
         "    pState: scBeatJumpOn || scCustomBeatJumpOn || perQuadrantColors ? null : Planck.getProperty(padPath + \"State\")\n"),
        ("    pColor: {\n        if (deckConfig.padsEnabled && perQuadrantColors) {\n",
         "    pColor: {\n        if (scBeatJumpOn || scCustomBeatJumpOn) {\n            null\n        } else if (deckConfig.padsEnabled && perQuadrantColors) {\n"),
        ("    onColor: {\n        if (deckConfig.padsEnabled) {\n",
         "    onColor: {\n        if (scBeatJumpOn) {\n            scBeatJumpColor\n        } else if (scCustomBeatJumpOn) {\n            scCustomBeatJumpColor\n        } else if (deckConfig.padsEnabled) {\n"),
        ("        } else if ((deckConfig.padsModeIsLoop && colorOverride) || (deckConfig.padsModeIsAutoLoop && padState)) {\n"
         "            deckConfig.pTempoSyncedFlashState\n",
         "        } else if ((deckConfig.padsModeIsLoop && colorOverride) || (deckConfig.padsModeIsAutoLoop && padState)) {\n"
         "            deckConfig.pTempoSyncedFlashState\n"
         "        } else if (deckConfig.padsMode === \"CUES\" && (function() {\n"
         "            const slot = (deckConfig.padIndexOffset || 0) + padIndex\n"
         "            if (slot < 1 || slot > 8) return false\n"
         "            const base = deckConfig.activeDeckTrackPath\n"
         "            const pBg = Planck.getProperty(base + \"LoopRegion\" + slot + \"BackgroundActive\")\n"
         "            if (!(pBg && pBg.translator && pBg.translator.state)) return false\n"
         "            const pEx = Planck.getProperty(base + \"QuickCue\" + slot + \"Exists\")\n"
         "            const pFl = Planck.getProperty(base + \"LoopRegionFilled\" + slot)\n"
         "            if (!(pEx && pEx.translator && pEx.translator.state) || !(pFl && pFl.translator && pFl.translator.state)) return false\n"
         "            const pQp = Planck.getProperty(base + \"QuickCue\" + slot + \"Position\")\n"
         "            const pLp = Planck.getProperty(base + \"LoopRegionInPosition\" + slot)\n"
         "            return !!(pQp && pQp.translator && pLp && pLp.translator && Math.abs(pQp.translator.value - pLp.translator.value) <= 512)\n"
         "        })()) {\n"
         "            deckConfig.pTempoSyncedFlashState\n"),
    ]
    scaled["airAssignments/OutputAssignment/ColorOutputAssignment.qml"] = ([
        ("    property bool debug: false\n",
         "    property bool debug: false\n"
         "    // EngineX: dimming now happens after gamma in the C hook (snd_seq_event_output_direct); QML sends the stock colour.\n"
         "    property real scBrightness: typeof globalConfig !== \"undefined\" && globalConfig && globalConfig.scPadBrightness ? globalConfig.scPadBrightness : 1\n"
         "    onScBrightnessChanged: if (enabled) device.sendColor(channel, idx, privatePart.scScaled())\n"),
        ("                device.sendColor(channel, idx, outputColor)\n", "                device.sendColor(channel, idx, scScaled())\n"),
        ("        id: privatePart\n",
         "        id: privatePart\n"
         "        function scScaled() { return outputColor }\n"),
    ])
    # Stock defects that surface mid-set when the deck booted offline (path is
    # /Engine/DeckN/PlayState, as PausePlayingDeckHint.qml reads it).
    playing = '(() => { for (let i = 1; i <= 4; i++) { const p = Planck.getProperty("/Engine/Deck" + i + "/PlayState"); if (p && p.translator && p.translator.state) return true } return false })()'
    scaled[v + "WifiSelect/WifiLoginFailed.qml"] = [
        # wpa_supplicant's background retries fail 30-60 s after boot; only report while the Wi-Fi screen is open.
        ("        function onLoginFailed(reason) {\n", "        function onLoginFailed(reason) {\n            if (!target.wifiSelectionVisible) return\n"),
    ]
    scaled[v + "EmbeddedView.qml"] = [
        # A background cloud/profile source timing out cleared currentDevice and threw the DJ out of the browser.
        ("                if (!failToLoginEaasSource) {\n                    pShowBrowseView.translator.state = false\n",
         "                if (numberOfConnectedDevices > 0) Planck.librarianController.devicesController.autoSelectDevice()\n"
         "                if (currentDevice.length > 0) { pShowBrowseView.translator.state = true; return }\n"
         f"                if (!failToLoginEaasSource && !{playing}) {{\n                    pShowBrowseView.translator.state = false\n"),
    ]
    scaled[ROOT + "Items/MessageBoxes/TimeSyncDialog.qml"] = [
        ("        function onNetworkNotConnected() {\n", "        function onNetworkNotConnected() {\n            if (" + playing + ") return\n"),
    ]
    # 4-deck (#49): the library deck bar lists Deck 1-4 left to right (stock groups
    # by side: 1, 3, 2, 4), lights only this player's decks, and names the deck of a
    # loaded track. Elsewhere `root` is not EmbeddedMain or scFourDeckRole is "": stock.
    role = 'typeof root !== "undefined" && root && root.scFourDeckRole'
    tabs = "Skins/EngineOS/UI/CompositeControls/Decks/DeckTabs.qml"
    scaled[tabs] = [
        ("                beatGridEditor ? beatGridEditor.deckLabels() : []\n",
         "                const labels = beatGridEditor ? beatGridEditor.deckLabels() : []\n"
         "                const deck = l => { const m = viewController.getDeckTabViewModel(l); return m ? m.deckNumber : 0 }\n"
         f"                return {role} ? labels.slice().sort((a, b) => deck(a) - deck(b)) : labels\n"),
        ("                    greyOut: !microDeckLoader.viewModel.activeDeck && !deckTabs.isTouchable\n",
         f"                    greyOut: {role} ? root.scDeckLocked(microDeckLoader.viewModel.deckNumber) : !microDeckLoader.viewModel.activeDeck && !deckTabs.isTouchable\n"),
    ]
    # 4-deck: the Load Track overlay shows only this player's two decks (the other
    # two refuse loads anyway, LoadToDeckFilter), centred by the stock spacers.
    scaled["Skins/EngineOS/UI/CompositeControls/LoadOverlay/LoadOverlayDecks.qml"] = [
        ("        visible: repeater.count === 2\n    }\n\n    Repeater {\n",
         f"        visible: repeater.count === 2 || !!({role})\n    }}\n\n    Repeater {{\n"),
        ("        visible: repeater.count === 2\n", f"        visible: repeater.count === 2 || !!({role})\n"),
        ("            visible: modelData.visible\n",
         f"            visible: modelData.visible && !({role} && root.scDeckLocked(modelData.deckIndex))\n"),
    ]
    scaled["Skins/EngineOS/UI/CompositeControls/Deck/MicroDeck.qml"] = [(
        "                text: microDeck.loadedDeckSongName\n",
        f"                text: ({role} ? microDeck.deckIndex + \" · \" : \"\") + ({role} && root.scShadowHeadOf(microDeck.deckIndex).title || microDeck.loadedDeckSongName)\n"),
        ("                id: albumArt\n",
         "                id: albumArt\n" + art_retry("                ", "microDeck.deckIndex", "microDeck.loadedDeckAlbumArtPath", "albumArt")),
        ("                source: microDeck.loadedDeckAlbumArtPath\n",
         f"                source: {GUARD} ? root.scDeckArtUrl(microDeck.deckIndex, microDeck.loadedDeckAlbumArtPath, albumArt.scArtTick, microDeck.loadedDeckSongName) : microDeck.loadedDeckAlbumArtPath\n")]
    scaled["Skins/EngineOS/UI/CompositeControls/Waveform/Waveform.qml"] = [(
        "                visible: lockedDeckHint.active\n",
        '                visible: lockedDeckHint.active && !(typeof root !== "undefined" && root && root.scShadowVisible && root.scShadowVisible(waveform.deckIndex))\n')]
    scaled[ROOT + "Views/Common/Waveform/WaveformLineInHint.qml"] = [(
        "    visible: deckIndex >= 1 && pLine.translator && pLine.translator.state\n",
        '    visible: deckIndex >= 1 && pLine.translator && pLine.translator.state && !(typeof root !== "undefined" && root && root.scShadowVisible && root.scShadowVisible(deckIndex) && root.scShadowData(deckIndex).lineIn)\n'),
        # Forced Engine mode on a console: say why the CDJ on this Line In has no waveform.
        ("    AIRMouseEventBlocker {}\n",
         "    AIRMouseEventBlocker {}\n"
         "    Text {\n"
         "        anchors.centerIn: parent\n"
         "        width: parent.width - 24\n"
         "        horizontalAlignment: Text.AlignHCenter\n"
         "        wrapMode: Text.WordWrap\n"
         '        visible: typeof root !== "undefined" && !!root && ((root.scShadowLineMask >> deckIndex) & 1) === 1\n'
         '        color: "#9a9a9a"\n'
         "        font.pixelSize: 16\n"
         '        text: "All Engine Mode: no CDJ waveform on Line In"\n'
         "    }\n")]
    # Layer-switch fast path: keep bottom DeckPads persistent across switches while keeping stock decksSwapped
    # on MainViewResponsiveWaveforms so both units show Deck 1 top/left and Deck 2 bottom/right in 2 Waveforms.
    scaled["Skins/EngineOS/UI/CompositeControls/PerformanceView/MainViewResponsiveWaveforms.qml"] = [
        (
            "            active: responsiveWaveform.padViewController &&\n"
            "                (!bottomDecks.visible ||\n"
            "                    Config.device.hasSideScreens ||\n"
            "                    responsiveWaveform.deckControl.useLayoutProxyDeck)\n",
            "            active: responsiveWaveform.padViewController && responsiveWaveform.padViewController.visible &&\n"
            "                (!bottomDecks.visible ||\n"
            "                    Config.device.hasSideScreens ||\n"
            "                    responsiveWaveform.deckControl.useLayoutProxyDeck)\n",
        ),
        ("                id: bottomPads\n",
         "                id: bottomPads\n                persistent: true\n"),
    ]
    # Layer-switch fast path: keep both layers' bottom DeckPads, Split DeckPads,
    # DeckTrackData Main/Mini headers, Split DeckOverview controls, and TimeInfo
    # milliseconds alive across switches, and gate all hidden work and overlays.
    scaled["Skins/EngineOS/UI/CompositeControls/DeckPads/DeckPads.qml"] = [
        ("import Embedded\n", "import Embedded\nimport Planck 1.0\n"),
        ("    required property bool decksSwapped\n",
         "    required property bool decksSwapped\n"
         "    property bool persistent: false\n\n"
         "    readonly property var scPersistentDecks: {\n"
         '        const p = Planck.getProperty("/GUI/Decks/Decks")\n'
         "        const e = p && p.translator ? p.translator.entries : null\n"
         "        const out = []\n"
         "        if (e && e.length) {\n"
         "            for (let i = 0; i < e.length; i++) {\n"
         "                const n = Number(e[i])\n"
         "                if (n > 0) out.push(n)\n"
         "            }\n"
         "        }\n"
         "        if (out.length) return out\n"
         "        return Config.audio && Config.audio.numberOfDecks === 4 ? [1, 2, 3, 4] : [1, 2]\n"
         "    }\n\n"
         "    readonly property var scActiveSlots: {\n"
         "        const m = {}\n"
         "        const src = deckPads.padsModel || []\n"
         "        for (let i = 0; i < src.length; i++) m[Number(src[i])] = i\n"
         "        return m\n"
         "    }\n"),
        ("            model: deckPads.padsModel\n\n"
         "            Pads {\n"
         "                required property string modelData\n\n"
         "                Layout.fillWidth: true\n"
         "                Layout.preferredWidth: 400\n"
         "                deckIndex: modelData\n",
         "            model: deckPads.persistent ? deckPads.scPersistentDecks : deckPads.padsModel\n\n"
         "            Pads {\n"
         "                required property int index\n"
         "                required property var modelData\n"
         "                readonly property int scDeckNum: Number(modelData)\n"
         "                readonly property int scSlot: deckPads.persistent\n"
         "                    ? (deckPads.scActiveSlots[scDeckNum] !== undefined ? deckPads.scActiveSlots[scDeckNum] : -1)\n"
         "                    : -2\n\n"
         "                visible: !deckPads.persistent || scSlot >= 0\n"
         "                Layout.fillWidth: true\n"
         "                Layout.preferredWidth: 400\n"
         "                Layout.row: 0\n"
         "                Layout.column: deckPads.persistent ? (scSlot >= 0 ? scSlot : 0) : index\n"
         "                deckIndex: scDeckNum\n"),
    ]
    scaled["Skins/EngineOS/UI/CompositeControls/Decks/Decks.qml"] = [(
        "                    active: control.padsVisible &&\n"
        "                        deckLayout.deckView.deckGroupMode === PerformanceViewDeckControllerInterface.Split &&\n"
        "                        deckLayout.deckView.deckSizeMode === PerformanceViewDeckInterface.Mini &&\n"
        "                        !Config.device.hasSideScreens &&\n"
        "                        !control.useLayoutProxyDeck &&\n"
        "                        PlanckGUI.views.performanceViewController.layoutController.layoutType !==\n"
        "                            PerformanceViewLayoutControllerInterface.SingleDeck\n"
        "                    visible: active\n",
        "                    active: control.padsVisible &&\n"
        "                        deckLayout.deckView.deckGroupMode === PerformanceViewDeckControllerInterface.Split &&\n"
        "                        !Config.device.hasSideScreens &&\n"
        "                        !control.useLayoutProxyDeck &&\n"
        "                        PlanckGUI.views.performanceViewController.layoutController.layoutType !==\n"
        "                            PerformanceViewLayoutControllerInterface.SingleDeck\n"
        "                    visible: active &&\n"
        "                        deckLayout.deckView.deckSizeMode === PerformanceViewDeckInterface.Mini\n",
    )]
    scaled[ROOT + "Items/Pads/Pads.qml"].extend([
        ("    readonly property bool isPadLayoutMirrored: !Config.ui.hasFixedPadLayout && deckIndex % 2 == 1\n",
         "    readonly property bool isPadLayoutMirrored: !Config.ui.hasFixedPadLayout && deckIndex % 2 == 1\n"
         "    onVisibleChanged: if (!visible && padViewDeckModeSelect && padViewDeckModeSelect.visible) padViewDeckModeSelect.hide()\n"),
        ("        enabled: pads.padViewDeckModeSelect.showModeSelectUI\n",
         "        enabled: pads.visible && pads.padViewDeckModeSelect.showModeSelectUI\n"),
    ])
    scaled["Skins/EngineOS/UI/Controls/Pad.qml"] = [
        ("    id: pad\n",
         "    id: pad\n"
         "    property int scDeckIndex: 0\n"
         "    property string scPadMode: \"\"\n"
         "    property int scSlotIndex: -1\n"
         "    readonly property var pScPadOffset: scDeckIndex > 0 ? Planck.getProperty(\"/Engine/Deck\" + scDeckIndex + \"/Pads/IndexOffset\") : null\n"
         "    readonly property int scRealSlot: scSlotIndex >= 0 ? (scSlotIndex + 1 + (pScPadOffset && pScPadOffset.translator ? Math.round(pScPadOffset.translator.unnormalized) : 0)) : 0\n"
         "    readonly property var pScQcExists: pad.visible && scPadMode === \"CUES\" && scDeckIndex > 0 && scRealSlot >= 1 && scRealSlot <= 8\n"
         "        ? Planck.getProperty(\"/Engine/Deck\" + scDeckIndex + \"/Track/QuickCue\" + scRealSlot + \"Exists\") : null\n"
         "    readonly property var pScLrFilled: pad.visible && scPadMode === \"CUES\" && scDeckIndex > 0 && scRealSlot >= 1 && scRealSlot <= 8\n"
         "        ? Planck.getProperty(\"/Engine/Deck\" + scDeckIndex + \"/Track/LoopRegionFilled\" + scRealSlot) : null\n"
         "    readonly property var pScQcPos: pScQcExists && pScQcExists.translator && pScQcExists.translator.state && pScLrFilled && pScLrFilled.translator && pScLrFilled.translator.state\n"
         "        ? Planck.getProperty(\"/Engine/Deck\" + scDeckIndex + \"/Track/QuickCue\" + scRealSlot + \"Position\") : null\n"
         "    readonly property var pScLrIn: pScQcPos\n"
         "        ? Planck.getProperty(\"/Engine/Deck\" + scDeckIndex + \"/Track/LoopRegionInPosition\" + scRealSlot) : null\n"
         "    readonly property bool scIsHotCueLoop: !!(pScQcPos && pScQcPos.translator && pScLrIn && pScLrIn.translator &&\n"
         "        Math.abs(pScQcPos.translator.value - pScLrIn.translator.value) <= 512)\n"),
        ("                property bool shouldFlash: model.flash &&\n",
         "                readonly property bool scPadVisible: pad.visible\n"
         "                onScPadVisibleChanged: if (!scPadVisible && flashAnimation.running) { flashAnimation.stop(); opacity = Qt.binding(function() { return model.empty ? 1 : 0.3 }) }\n"
         "                property bool shouldFlash: pad.visible && model.flash &&\n"),
        ("                    from: 1\n                    to: 0.3\n                }\n\n                Behavior on color {\n",
         "                    from: 1\n                    to: 0.3\n                }\n\n                Behavior on color {\n                    enabled: pad.visible\n"),
        ("                visible: model.activeSymbol\n",
         "                visible: pad.visible && model.activeSymbol\n"),
        ("            Text {\n"
         "                objectName: \"Deck_Pad_Label\"\n"
         "                anchors.fill: parent\n"
         "                horizontalAlignment: Text.AlignHCenter\n"
         "                verticalAlignment: Text.AlignVCenter\n"
         "                visible: pad.padStyle === PadViewInterface.Verbal\n"
         "                elide: Text.ElideMiddle\n"
         "                text: model.label\n"
         "                color: model.backgroundActive ? Style.font02Color : Style.font01Color\n"
         "                Behavior on color {\n"
         "                    ColorAnimation {\n"
         "                        duration: Style.colorAnimationDuration\n"
         "                    }\n"
         "                }\n"
         "                font: Style.mainFont(pad.height > 50 ? 20 : 16, Font.Normal, model.capitalization)\n"
         "            }\n",
         "            Text {\n"
         "                id: scPadLabel\n"
         "                objectName: \"Deck_Pad_Label\"\n"
         "                anchors.verticalCenter: parent.verticalCenter\n"
         "                anchors.horizontalCenter: parent.horizontalCenter\n"
         "                anchors.horizontalCenterOffset: scLoopIcon.visible ? -(scLoopIcon.width + 3) / 2 : 0\n"
         "                width: Math.min(Math.max(0, parent.width - 8 - (scLoopIcon.visible ? scLoopIcon.width + 3 : 0)), Math.ceil(implicitWidth) + 2)\n"
         "                height: parent.height\n"
         "                horizontalAlignment: Text.AlignHCenter\n"
         "                verticalAlignment: Text.AlignVCenter\n"
         "                visible: pad.padStyle === PadViewInterface.Verbal\n"
         "                elide: Text.ElideMiddle\n"
         "                readonly property string scRawLabel: model.label ? String(model.label) : \"\"\n"
         "                text: scRawLabel.trim() !== \"\" ? scRawLabel\n"
         "                    : (!model.empty && index === 0 && pad.scRealSlot >= 1 && pad.scPadMode === \"CUES\" ? (\"Cue \" + pad.scRealSlot)\n"
         "                    : (!model.empty && index === 0 && pad.scRealSlot >= 1 && pad.scPadMode === \"LOOPS\" ? (\"Loop \" + pad.scRealSlot) : scRawLabel))\n"
         "                color: model.backgroundActive ? Style.font02Color : Style.font01Color\n"
         "                Behavior on color {\n"
         "                    enabled: pad.visible\n"
         "                    ColorAnimation {\n"
         "                        duration: Style.colorAnimationDuration\n"
         "                    }\n"
         "                }\n"
         "                font: Style.mainFont(pad.height > 50 ? 20 : 16, Font.Normal, model.capitalization)\n"
         "            }\n"
         "\n"
         "            LoopDefault {\n"
         "                id: scLoopIcon\n"
         "                objectName: \"Deck_Pad_HotCueLoop_Icon\"\n"
         "                anchors.verticalCenter: parent.verticalCenter\n"
         "                anchors.left: scPadLabel.right\n"
         "                anchors.leftMargin: 3\n"
         "                width: 14\n"
         "                height: 10\n"
         "                visible: pad.padStyle === PadViewInterface.Verbal && !model.empty && index === 0 && pad.scIsHotCueLoop\n"
         "                color: model.backgroundActive ? Style.font02Color : Style.icon01Color\n"
         "            }\n"),
    ]
    scaled["Skins/EngineOS/UI/CompositeControls/DeckTrackData/DeckTrackData.qml"] = [
        ("    contentItem: Loader {\n        id: contentLoader\n    }\n",
         "    readonly property int scGroupMode: deckView.deckGroupMode\n"
         "    readonly property int scSizeMode: deckView.deckSizeMode\n"
         "    readonly property bool scGrouped: !isPortrait && scGroupMode === PerformanceViewDeckControllerInterface.Grouped\n"
         "    readonly property bool scSplit: !isPortrait && scGroupMode === PerformanceViewDeckControllerInterface.Split\n"
         "    readonly property bool scCanMini: scSplit || (scGrouped && (scSizeMode === PerformanceViewDeckInterface.Mini ||\n"
         "        (PlanckGUI.views.performanceViewController.deckController && PlanckGUI.views.performanceViewController.deckController.deckViews &&\n"
         "            PlanckGUI.views.performanceViewController.deckController.deckViews.length > 2)))\n\n"
         "    contentItem: Item {\n"
         "        id: contentHost\n\n"
         "        Loader {\n"
         "            id: mainLoader\n"
         "            anchors.fill: parent\n"
         "            active: control.scGrouped || control.scSplit\n"
         "            visible: active && control.visible && control.scSizeMode === PerformanceViewDeckInterface.Main\n"
         "            sourceComponent: control.scSplit ? splitMainDeckComp : groupedMainDeckComp\n"
         "        }\n\n"
         "        Loader {\n"
         "            id: miniLoader\n"
         "            anchors.fill: parent\n"
         "            active: control.scCanMini\n"
         "            visible: active && control.visible && control.scSizeMode === PerformanceViewDeckInterface.Mini\n"
         "            sourceComponent: control.scSplit ? splitMiniDeckComp : groupedMiniDeckComp\n"
         "        }\n\n"
         "        Loader {\n"
         "            id: portraitLoader\n"
         "            anchors.fill: parent\n"
         "            active: control.isPortrait\n"
         "            visible: active && control.visible\n"
         "            sourceComponent: portraitDeckComp\n"
         "        }\n"
         "    }\n"),
        ("            PropertyChanges {\n                target: contentLoader\n                sourceComponent: portraitDeckComp\n            }\n", ""),
        ("            PropertyChanges {\n                target: contentLoader\n                sourceComponent: groupedMainDeckComp\n            }\n", ""),
        ("            PropertyChanges {\n                target: contentLoader\n                sourceComponent: groupedMiniDeckComp\n            }\n", ""),
        ("            PropertyChanges {\n                target: contentLoader\n                sourceComponent: splitMainDeckComp\n            }\n", ""),
        ("            PropertyChanges {\n                target: contentLoader\n                sourceComponent: splitMiniDeckComp\n            }\n", ""),
    ]
    scaled[bj + "DeckOverview/DeckOverview.qml"].extend([
        ("            active: false\n            visible: active && control.deckData.songLoaded\n",
         "            active: control.deckView.deckGroupMode === PerformanceViewDeckControllerInterface.Split\n"
         "            visible: active && control.deckView.deckSizeMode === PerformanceViewDeckInterface.Mini && control.deckData.songLoaded\n"),
        ("            PropertyChanges {\n                target: rightComponentLoader\n                active: true\n            }\n", ""),
    ])
    scaled[ROOT + "Items/TimeInfo.qml"] = [(
        "                    active: control.showMilliseconds && control.visible && showing\n"
        "                    sourceComponent: Text {\n"
        '                        objectName: "Deck_TimeInfo_FloatTextItem"\n'
        '                        text: ".%1".arg(control.timeInfo.milliseconds)\n'
        "                        textFormat: Text.PlainText\n"
        "                        color: control.floatColor\n"
        "                        font: control.floatFont\n"
        "                    }\n",
        "                    active: control.showMilliseconds && showing\n"
        "                    visible: active && control.visible\n"
        "                    sourceComponent: Text {\n"
        "                        id: floatTextItem\n"
        '                        objectName: "Deck_TimeInfo_FloatTextItem"\n'
        "                        textFormat: Text.PlainText\n"
        "                        color: control.floatColor\n"
        "                        font: control.floatFont\n\n"
        "                        Binding {\n"
        "                            target: floatTextItem\n"
        '                            property: "text"\n'
        '                            value: control.timeInfo ? ".%1".arg(control.timeInfo.milliseconds) : ""\n'
        "                            when: control.visible && showing\n"
        "                            restoreMode: Binding.RestoreNone\n"
        "                        }\n"
        "                    }\n",
    )]
    scaled["Skins/EngineOS/UI/CompositeControls/Deck/DeckItem/AlbumArt.qml"] = [(
        "        id: image\n"
        "        anchors.fill: parent\n"
        "        antialiasing: true\n"
        "        fillMode: Image.PreserveAspectCrop\n"
        "        source: albumArt.albumArtPath\n"
        "        visible: false\n",
        "        id: image\n"
        "        anchors.fill: parent\n"
        "        antialiasing: true\n"
        "        fillMode: Image.PreserveAspectCrop\n"
        "        property int scArtTick: 0\n"
        "        Timer {\n"
        "            interval: 500; repeat: true\n"
        f"            running: albumArt.visible && albumArt.useOpacityMask && {GUARD} && root.scDeckArtPending(albumArt.deckIndex, albumArt.albumArtPath, image.source)\n"
        "            onTriggered: image.scArtTick = (image.scArtTick + 1) & 0xffff\n"
        "        }\n"
        f"        source: {GUARD} ? root.scDeckArtUrl(albumArt.deckIndex, albumArt.albumArtPath, image.scArtTick, albumArt.deckView && albumArt.deckView.artistSongView ? albumArt.deckView.artistSongView.songName : \"\") : albumArt.albumArtPath\n"
        "        visible: false\n",
    )]
    # In the 4-deck layout the deck colour came out white (measured on a 1+3 deck with
    # blue PlayerColor1/2), which has no gradient and draws a black strip, and an unset
    # PlayerColor3/4 is black: use the deck's PlayerColor preference, then the player's
    # Layer A/B preference (PlayerColor1A/2A/1B/2B), then that of the deck on the same
    # side (1 or 2). White and black count as unset.
    scaled[v + "MainView/DeckInfo/DeckColor/DeckColor.qml"] = [(
        '    property color playerColor: deckView ? deckView.deckData.deckColor : "transparent"\n',
        '    readonly property color scOwnColor: deckView ? deckView.deckData.deckColor : "transparent"\n'
        '    readonly property bool scPlayerFourDeck: typeof root !== "undefined" && !!root && !!root.scFourDeckRole && (!!root.scIsPlayerBoard || ["JP07", "JP08", "JP13", "JP14"].indexOf(Config.device.name) >= 0)\n'
        '    function scPref(n) { const p = Planck.getProperty("/Client/Preferences/Profile/Application/PlayerColor" + n); return p && p.translator ? p.translator.color : "transparent" }\n'
        '    function scLayerPref(n) {\n'
        '        const pp = Planck.getProperty("/Client/Preferences/Player")\n'
        '        const pn = (pp && pp.translator && parseInt(pp.translator.string)) || 1\n'
        '        const role = typeof root !== "undefined" && root && root.scFourDeckRole ? root.scFourDeckRole : (pn === 2 ? "24" : "13")\n'
        '        const tags = {1: "1A", 2: "2A", 3: "1B", 4: "2B"}\n'
        '        const dA = parseInt(role[0]), dB = role.length > 1 ? parseInt(role[1]) : 0\n'
        '        if (dA >= 1 && dA <= 4) tags[dA] = pn + "A"\n'
        '        if (dB >= 1 && dB <= 4) tags[dB] = pn + "B"\n'
        '        return scPref(tags[n] || n)\n'
        '    }\n'
        '    function scBlank(c) { return c.a === 0 || (c.r === c.g && c.g === c.b && (c.r === 0 || c.r === 1)) }\n'
        + '    property color playerColor: !deckView || !scBlank(scOwnColor) ? scOwnColor\n'
        + '        : scPlayerFourDeck && !scBlank(scLayerPref(deckIndex)) ? scLayerPref(deckIndex)\n'
        '        : !scBlank(scPref(deckIndex)) ? scPref(deckIndex)\n'
        '        : deckIndex > 2 && !scBlank(scPref(deckIndex - 2)) ? scPref(deckIndex - 2) : scOwnColor\n')]
    # #49: 4-deck mode clears Config.device.isPlayer in C++ so Engine builds the 4-deck
    # layout, but player boards (JP07/JP08/JP13/JP14) must keep stock player UI behaviour:
    # direct browse-encoder load to this unit's active layer deck, PlayerColorSelect,
    # Player #, Layer B switch, RemoteDeckPicker, EngineConnect, and TouchFX Mute.
    is_player = '(Config.device.isPlayer || (typeof root !== "undefined" && root && root.scIsPlayerBoard) || ["JP07", "JP08", "JP13", "JP14"].indexOf(Config.device.name) >= 0)'
    scaled[ROOT + "main.qml"] = [
        (
            "    readonly property int activeDeck: parseInt(root.activeDecks[0])\n",
            '    readonly property int activeDeck: root.scFourDeckRole !== ""\n'
            '        ? parseInt(root.scFourDeckRole[activeDeckLayer === "B" ? root.scFourDeckRole.length - 1 : 0])\n'
            "        : parseInt(root.activeDecks[0])\n",
        ),
        (
            "    readonly property int passiveDeck: root.passiveDecks.length > 0 ? parseInt(root.passiveDecks[0]) : -1\n",
            '    readonly property int passiveDeck: root.scFourDeckRole !== ""\n'
            '        ? (root.scFourDeckRole.length > 1 ? parseInt(root.scFourDeckRole[activeDeckLayer === "B" ? 0 : root.scFourDeckRole.length - 1]) : -1)\n'
            "        : (root.passiveDecks.length > 0 ? parseInt(root.passiveDecks[0]) : -1)\n",
        ),
        (
            '    readonly property QObjProperty pActiveDeckLayer: Planck.getProperty("/GUI/Decks/Deck/Layer")\n'
            "    readonly property string activeDeckLayer: pActiveDeckLayer && pActiveDeckLayer.translator\n"
            "        ? pActiveDeckLayer.translator.string\n"
            '        : "A"\n'
            '    readonly property int activeLayerIndex: activeDeckLayer === "A" ? 1 : 2\n'
            '    readonly property QObjProperty pDeckColor: Planck.getProperty("/Engine/Deck%1/Color".arg(activeLayerIndex))\n',
            '    readonly property QObjProperty pActiveDeckLayer: Planck.getProperty(\n'
            '        root.scFourDeckRole === "24" || root.scFourDeckRole === "2"\n'
            '            ? "/GUI/Decks/DeckRight/Layer"\n'
            '            : root.scFourDeckRole !== ""\n'
            '              ? "/GUI/Decks/DeckLeft/Layer"\n'
            '              : "/GUI/Decks/Deck/Layer"\n'
            '    )\n'
            "    readonly property string activeDeckLayer: pActiveDeckLayer && pActiveDeckLayer.translator\n"
            '        ? (pActiveDeckLayer.translator.index === 1 ? "B" : "A")\n'
            '        : "A"\n'
            '    readonly property int activeLayerIndex: activeDeckLayer === "A" ? 1 : 2\n'
            '    readonly property QObjProperty pDeckColor: Planck.getProperty("/Engine/Deck%1/Color".arg(root.scFourDeckRole !== "" ? activeDeck : activeLayerIndex))\n',
        ),
    ]
    scaled[prefs + "Entries/DeckColorSelect.qml"] = [(
        '    readonly property string colorSelectEntry: Config.device.isPlayer ? "PlayerColorSelect" : "ConsoleColorSelect"\n',
        f'    readonly property string colorSelectEntry: {is_player} ? "PlayerColorSelect" : "ConsoleColorSelect"\n',
    )]
    scaled[prefs + "Entries/private/DualLayerColorSelect.qml"] = [(
        '        visible: Planck.getProperty("/GUI/Decks/Deck/Layer").translator.numEntries === 2\n',
        '        readonly property var scLayerTr: {\n'
        '            const p = Planck.getProperty("/GUI/Decks/Deck/Layer")\n'
        '            if (p && p.translator) return p.translator\n'
        '            const role = typeof root !== "undefined" && root && root.scFourDeckRole ? root.scFourDeckRole : ""\n'
        '            if (!role) return null\n'
        '            const fb = Planck.getProperty(role === "24" || role === "2" ? "/GUI/Decks/DeckRight/Layer" : "/GUI/Decks/DeckLeft/Layer")\n'
        '            return fb && fb.translator ? fb.translator : null\n'
        '        }\n'
        '        visible: !!scLayerTr && scLayerTr.numEntries === 2\n',
    )]
    scaled[ROOT + "StateNodes/States/PerformanceViewState.qml"] = [
        (
            "    readonly property bool isPlayer: Config.device.isPlayer\n",
            f"    readonly property bool isPlayer: {is_player}\n",
        ),
        (
            '                ? "/Client/Librarian/LoadToDeck%1".arg(root.activeDecks[0])\n',
            '                ? "/Client/Librarian/LoadToDeck%1".arg(root.activeDeck)\n',
        ),
    ]
    scaled[ROOT + "StateNodes/States/PerformanceViewStreamingState.qml"] = [
        (
            "    readonly property bool isPlayer: Config.device.isPlayer\n",
            f"    readonly property bool isPlayer: {is_player}\n",
        ),
        (
            '              ? "/Client/Librarian/LoadToDeck%1".arg(root.activeDecks[0])\n',
            '              ? "/Client/Librarian/LoadToDeck%1".arg(root.activeDeck)\n',
        ),
    ]
    scaled[ROOT + "StateNodes/ControlFocusNode.qml"] = [(
        "    property bool loadToDeckDirectly: Config.device.isPlayer\n",
        f"    property bool loadToDeckDirectly: {is_player}\n",
    )]
    scaled[prefs + "Entries/PlayerNumber.qml"] = [(
        "    active: Config.device.isPlayer\n",
        f"    active: {is_player}\n",
    )]
    scaled[prefs + "Entries/ShowLayerB.qml"] = [
        (
            "    active: Config.device.isPlayer && Config.audio.deck.hasLayers\n",
            f"    readonly property bool scIsPlayer: {is_player}\n"
            "    active: scIsPlayer && Config.audio.deck.hasLayers\n",
        ),
        (
            '        text: Config.device.isPlayer ? "Layer B" : "Deck 3/4"\n',
            '        text: scIsPlayer ? "Layer B" : "Deck 3/4"\n',
        ),
    ]
    scaled[v + "EmbeddedView.qml"].extend([
        (
            "        active: Config.device.isPlayer\n        sourceComponent: RemoteDeckPicker {}\n",
            f"        active: {is_player}\n        sourceComponent: RemoteDeckPicker {{}}\n",
        ),
        (
            "        active: Config.device.isPlayer\n        sourceComponent: EngineConnect {}\n",
            f"        active: {is_player}\n        sourceComponent: EngineConnect {{}}\n",
        ),
        (
            "            warningMessage: Config.device.isPlayer\n",
            f"            warningMessage: {is_player}\n",
        ),
    ])
    scaled[v + "EngineConnect/EngineConnect.qml"] = [
        (
            "                readonly property int numberOfAvailableDecks: Config.audio.numberOfDecks\n",
            f"                readonly property int numberOfAvailableDecks: {is_player} ? 2 : Config.audio.numberOfDecks\n",
        ),
        (
            '                        deckLayer: enabled &&\n'
            '                        Planck.getProperty("/GUI/Decks/Deck/Layer").translator.numEntries - 1 >= index\n'
            '                            ? Planck.getProperty("/GUI/Decks/Deck/Layer").translator.entries[deckLayerIndex]\n'
            '                            : "-"\n',
            '                        readonly property var scLayerTr: {\n'
            '                            const p = Planck.getProperty("/GUI/Decks/Deck/Layer")\n'
            '                            if (p && p.translator) return p.translator\n'
            '                            const role = typeof root !== "undefined" && root && root.scFourDeckRole ? root.scFourDeckRole : ""\n'
            '                            if (!role) return null\n'
            '                            const fb = Planck.getProperty(role === "24" || role === "2" ? "/GUI/Decks/DeckRight/Layer" : "/GUI/Decks/DeckLeft/Layer")\n'
            '                            return fb && fb.translator ? fb.translator : null\n'
            '                        }\n'
            "                        deckLayer: enabled && scLayerTr && scLayerTr.numEntries - 1 >= index\n"
            '                            ? (typeof root !== "undefined" && root && root.scFourDeckRole ? (deckLayerIndex === 0 ? "A" : "B") : scLayerTr.entries[deckLayerIndex])\n'
            '                            : "-"\n',
        ),
        (
            '                        readonly property QObjProperty pDeckColor: Planck.getProperty(\n'
            '                            "/Engine/Deck%1/Color".arg(deckLayer === "A" ? 1 : 2)\n'
            '                        )\n',
            '                        readonly property int scColorDeck: typeof root !== "undefined" && root && root.scFourDeckRole\n'
            '                            ? parseInt(root.scFourDeckRole[deckLayer === "A" ? 0 : root.scFourDeckRole.length - 1])\n'
            '                            : (deckLayer === "A" ? 1 : 2)\n'
            '                        readonly property QObjProperty pDeckColor: Planck.getProperty(\n'
            '                            "/Engine/Deck%1/Color".arg(scColorDeck)\n'
            '                        )\n',
        ),
    ]
    scaled[v + "TouchFx/TouchFxViewLowerBar.qml"] = [(
        "            visible: Config.device.isPlayer && PlanckGUI.views.touchFxView.hasMute\n",
        f"            visible: {is_player} && PlanckGUI.views.touchFxView.hasMute\n",
    )]
    scaled[ROOT + "Items/Base/DialogHeader.qml"] = [(
        "        if (Config.device.isPlayer) {\n",
        f"        if ({is_player}) {{\n",
    )]
    scaled[v + "DriveSelect/CloudStorageSelect.qml"] = [(
        "                showPlayerNumber: Config.device.isPlayer\n",
        f"                showPlayerNumber: {is_player}\n",
    )]
    for rel, fixes in scaled.items():
        assert not isinstance(out.get(rel), str), rel
        out.setdefault(rel, []).extend(fixes)
    for rel, fixes in legacy_qml_fixes().items():
        assert not isinstance(out.get(rel), str), rel  # a whole-file replacement already owns it
        out.setdefault(rel, []).extend(fixes)
    # Stock draws a Stems render on the track's own row: a queued icon, a
    # spinner, a progress bar across the row and the percentage. A streamed
    # row's Stems are rendered from its imported copy, so the streamed row had
    # none of that. The same row elements now also follow root.scStemRows (the
    # row that was tapped and its "Stems not ready" row; see scStemStream).
    row_parts = v + "BrowseView/Components/Components/"
    out.setdefault(v + "BrowseView/Components/TrackList.qml", []).extend([(
        "\t\t\t\treadonly property int stemState: modelData.stems || 0\n"
        "\t\t\t\treadonly property real stemsRenderProgress: modelData.stemsRenderProgress || 0.0\n",
        '\t\t\t\treadonly property string scStem: typeof root !== "undefined" && root && root.scStemState ? root.scStemState(modelData.trackId) : ""\n'
        '\t\t\t\treadonly property int stemState: scStem === "render" ? 2 : scStem === "wait" ? 1 : (modelData.stems || 0)\n'
        '\t\t\t\treadonly property real stemsRenderProgress: scStem === "render" ? Math.max(root.scStemOwn, 0.001) : (modelData.stemsRenderProgress || 0.0)\n',
    )])
    out.setdefault(row_parts + "PreviewProgress.qml", []).extend([
        ("row.modelData.stems === 2 ? Qt.darker(Style.systemBlue01Color, 1.2)", "row.stemState === 2 ? Qt.darker(Style.systemBlue01Color, 1.2)"),
        ("row.isDownloading || row.modelData.stems === 2", "row.isDownloading || row.stemState === 2"),
    ])
    out.setdefault(row_parts + "StemsIcon.qml", []).extend([
        ("readonly property bool isStemmed: row.modelData.stems === 3\n",
         "readonly property int scStems: row.stemState !== undefined ? row.stemState : (row.modelData.stems || 0)\n"
         "\treadonly property bool isStemmed: scStems === 3\n"),
        ("readonly property bool renderingInProgress: row.modelData.stems === 2", "readonly property bool renderingInProgress: scStems === 2"),
        ("readonly property bool inStemsQueue: row.modelData.stems === 1", "readonly property bool inStemsQueue: scStems === 1"),
        ("&& row.modelData.stems !== 0", "&& scStems !== 0"),
    ])
    out.setdefault(row_parts + "Length.qml", []).extend([(
        "else if (row.isRenderingStems) {",
        "else if (row.scStem) {\n"
        "\t\t\troot.scStemText(row.scStem, row.stemsRenderProgress, root.scStemLeft)\n"
        "\t\t} else if (row.isRenderingStems) {",
    )])
    # #336 S7: long-session UI longevity.
    # 1) BreadcrumbView proxy-model lifecycle: StackViewHandler parents each
    # root proxy model to breadcrumbView without destroying it on replace(),
    # and BreadcrumbStackView overwrites/splices/clears childModels[] or pushes
    # deepSelect models without releasing replaced instances. Track ownership
    # with scOwnsModel, publish childModels mutations via observable
    # scChildModelsRev (without reading it inside the childModel binding) so
    # currentItemChildModel refreshes before old proxies are destroyed, and
    # release unreferenced models via scReleaseChildModel() (O(depth) per
    # released model; O(k * depth) for k models on bulk splice/clear).
    svh_rel = v + "BrowseView/Components/BreadcrumbView/Handlers/StackViewHandler.qml"
    bsv_rel = v + "BrowseView/Components/BreadcrumbView/BreadcrumbStackView.qml"
    bv_rel = v + "BrowseView/Components/BreadcrumbView/BreadcrumbView.qml"
    ind = "    "
    out.setdefault(svh_rel, []).extend([(
        "                        model: breadcrumbView.createModelComponent(\n"
        "                            breadcrumbView,\n"
        "                            breadcrumbView.model,\n"
        "                            breadcrumbView.rootModelIndex\n"
        "                        ),\n",
        "                        model: breadcrumbView.createModelComponent(\n"
        "                            breadcrumbView,\n"
        "                            breadcrumbView.model,\n"
        "                            breadcrumbView.rootModelIndex\n"
        "                        ),\n"
        "                        scOwnsModel: true,\n",
    )])

    def _breadcrumb_lifecycle_edits(i):
        clear_body = (
            f"{i*5}const prevModels = contentView.childModels\n"
            f"{i*5}contentView.childModels = []\n"
            f"{i*5}stackView.scNotifyChildModels(contentView)\n"
            f"{i*5}for (let i = 0; i < prevModels.length; i++) stackView.scReleaseChildModel(prevModels[i])\n"
        )
        rows_inserted = (f"{i*5}contentView.childModels = []\n", clear_body)
        return [
            (f"{i}function deepSelectRememberedLocation(",
             f"{i}property var scChildModelsSeq: ({{ n: 0 }})\n\n"
             f"{i}function scNotifyChildModels(cv) {{\n"
             f"{i*2}if (!cv) return\n"
             f"{i*2}scChildModelsSeq.n = (scChildModelsSeq.n + 1) % 1000000000\n"
             f"{i*2}cv.scChildModelsRev = scChildModelsSeq.n\n"
             f"{i}}}\n\n"
             f"{i}function scReleaseChildModel(m) {{\n"
             f"{i*2}if (!m || typeof m.destroy !== \"function\") return\n"
             f"{i*2}for (let i = 0; i < stackView.depth; i++) {{\n"
             f"{i*3}const it = stackView.get(i, StackView.DontLoad)\n"
             f"{i*3}if (it && it.model === m) {{\n"
             f"{i*4}it.scOwnsModel = true\n"
             f"{i*4}return\n"
             f"{i*3}}}\n"
             f"{i*2}}}\n"
             f"{i*2}m.destroy()\n"
             f"{i}}}\n\n"
             f"{i}function deepSelectRememberedLocation("),
            (f"{i*6}model: childModel,\n{i*6}name: itemId,\n",
             f"{i*6}model: childModel,\n{i*6}scOwnsModel: true,\n{i*6}name: itemId,\n"),
            (f"{i*7}model: childModel,\n{i*7}name: currentItem.model.data(index),\n",
             f"{i*7}model: childModel,\n{i*7}scOwnsModel: true,\n{i*7}name: currentItem.model.data(index),\n"),
            (f"{i*3}property var childModels: []\n",
             f"{i*3}property var childModels: []\n{i*3}property bool scOwnsModel: false\n{i*3}property int scChildModelsRev: 0\n"),
            (f"{i*4}breadcrumbView.stackviewContentDestroyed()\n{i*3}}}\n",
             f"{i*4}breadcrumbView.stackviewContentDestroyed()\n"
             f"{i*4}if (scOwnsModel && model && typeof model.destroy === \"function\") {{\n"
             f"{i*5}model.destroy()\n"
             f"{i*4}}}\n"
             f"{i*3}}}\n"),
            (f"{i*5}contentView.childModels.splice(first, last - first + 1)\n",
             f"{i*5}const removed = contentView.childModels.splice(first, last - first + 1)\n"
             f"{i*5}stackView.scNotifyChildModels(contentView)\n"
             f"{i*5}for (let i = 0; i < removed.length; i++) stackView.scReleaseChildModel(removed[i])\n"),
            rows_inserted,
            (f"{i*6}contentView.childModels[rowIndex] = newChildModel\n",
             f"{i*6}const prevChild = contentView.childModels[rowIndex]\n"
             f"{i*6}contentView.childModels[rowIndex] = newChildModel\n"
             f"{i*6}stackView.scNotifyChildModels(contentView)\n"
             f"{i*6}if (prevChild && prevChild !== newChildModel) {{\n"
             f"{i*7}stackView.scReleaseChildModel(prevChild)\n"
             f"{i*6}}}\n"),
        ]

    out.setdefault(bsv_rel, []).extend(_breadcrumb_lifecycle_edits(ind))
    out.setdefault(bv_rel, []).extend([(
        f"{ind*3}contentContainer.stackView.currentItem.childModels[currentIndex]\n",
        f"{ind*3}contentContainer.stackView.currentItem && contentContainer.stackView.currentItem.scChildModelsRev !== -1\n"
        f"{ind*4}? contentContainer.stackView.currentItem.childModels[currentIndex] : null\n",
    )])
    # 2) Bounded async album art on non-BrowseView slots: set explicit
    # sourceSize + asynchronous: true to request smaller decoded textures off
    # the main UI thread instead of unscaled full-resolution textures.
    # BrowseView AlbumArt.qml stays untouched (Row 69 / Row 185).
    out.setdefault(ROOT + "Items/TrackInfo.qml", []).extend([
        (f"{ind*5}fillMode: Image.PreserveAspectCrop\n{ind*5}source: trackData.albumArt\n",
         f"{ind*5}fillMode: Image.PreserveAspectCrop\n{ind*5}sourceSize: Qt.size(144, 144)\n"
         f"{ind*5}asynchronous: true\n{ind*5}source: trackData.albumArt\n"),
        (f"{ind*6}height: 144\n{ind*6}source: trackData.albumArt\n",
         f"{ind*6}height: 144\n{ind*6}sourceSize: Qt.size(144, 144)\n"
         f"{ind*6}asynchronous: true\n{ind*6}source: trackData.albumArt\n"),
    ])
    out.setdefault("Skins/EngineOS/UI/CompositeControls/Deck/DeckItem/AlbumArt.qml", []).extend([(
        "        fillMode: Image.PreserveAspectCrop\n",
        "        fillMode: Image.PreserveAspectCrop\n        sourceSize: Qt.size(256, 256)\n        asynchronous: true\n",
    )])
    out.setdefault("Skins/EngineOS/UI/CompositeControls/Deck/MicroDeck.qml", []).extend([(
        "                objectName: \"MicroDeck_AlbumArt\"\n",
        "                objectName: \"MicroDeck_AlbumArt\"\n                sourceSize: Qt.size(160, 160)\n                asynchronous: true\n",
    )])
    out.setdefault("Skins/EngineOS/UI/CompositeControls/LoadOverlay/LoadOverlayTrackInfo.qml", []).extend([(
        "            objectName: \"LoadOverlayTrackInfo_AlbumArt\"\n",
        "            objectName: \"LoadOverlayTrackInfo_AlbumArt\"\n            sourceSize: Qt.size(160, 160)\n            asynchronous: true\n",
    )])
    # #305: Track Info's Source line names the service, not TIDAL (scBrand swaps the word; a deck's own track says which).
    out.setdefault(ROOT + "Items/TrackInfo.qml", []).extend([
        ('import "img"\n', 'import "img"\nimport "MessageBoxes"\n'),
        ('    readonly property TrackInfoViewControllerInterface trackData: PlanckGUI.views.trackInfoViewController\n',
         '''    readonly property TrackInfoViewControllerInterface trackData: PlanckGUI.views.trackInfoViewController
    property string scGenre: String(trackData.genre || "")
    property string scComment: String(trackData.comment || "")
    property string scLabel: String(trackData.label || "")
    property string scEditField: ""
    property string scMetadataStatus: ""
    readonly property QObjProperty scDeckTrackUri: trackData.infoFromDeck && trackData.deckIndex > 0
        ? Planck.getProperty("/Engine/Deck%1/Track/TrackUri".arg(trackData.deckIndex)) : null
    readonly property QObjProperty scDeckTrackNetworkPath: trackData.infoFromDeck && trackData.deckIndex > 0
        ? Planck.getProperty("/Engine/Deck%1/Track/TrackNetworkPath".arg(trackData.deckIndex)) : null
    readonly property QObjProperty scDeckTrackId: trackData.infoFromDeck && trackData.deckIndex > 0
        ? Planck.getProperty("/Engine/Deck%1/Track/TrackId".arg(trackData.deckIndex)) : null
    readonly property bool scMetadataEditable: trackData.infoFromDeck && trackData.deckIndex > 0

    function scTranslatorString(prop) {
        return prop && prop.translator ? String(prop.translator.string || "") : ""
    }

    function scTranslatorNumber(prop) {
        if (!prop || !prop.translator) return 0
        return Number(prop.translator.value || prop.translator.unnormalized || 0) || 0
    }

    function scOpenMetadata(field, value) {
        if (!scMetadataEditable) return
        scEditField = field
        scMetadataDialog.field.title = root.scT("Edit %1").arg(field)
        scMetadataDialog.field.label = root.scT(field)
        scMetadataDialog.field.text = value
        scMetadataDialog.field.placeholder = value
        root.openDialogComponent(scMetadataDialog)
    }

    function scWriteStockMetadata(field, value) {
        if (!scMetadataEditable) return false
        try {
            const prop = Planck.getProperty(`/Engine/Deck${trackData.deckIndex}/Track/${field}`)
            if (!prop || !prop.translator) return false
            prop.translator.string = String(value)
            return true
        } catch (e) {
            return false
        }
    }

    function scMetadataDrive() {
        let value = scTranslatorString(scDeckTrackNetworkPath) || scTranslatorString(scDeckTrackUri)
        try { value = decodeURIComponent(value) } catch (e) {}
        const match = /(?:^|\\/)media\\/([^/]+)/.exec(value)
        return match ? match[1] : ""
    }

    function scCommitMetadata(field, value) {
        const next = {genre: scGenre, comment: scComment, label: scLabel}
        next[field.toLowerCase()] = String(value)
        const previous = {genre: scGenre, comment: scComment, label: scLabel}
        const stockWrite = scWriteStockMetadata(field, value)
        scGenre = next.genre
        scComment = next.comment
        scLabel = next.label
        const req = new XMLHttpRequest()
        req.onreadystatechange = function() {
            if (req.readyState !== 4) return
            if (req.status !== 200) {
                if (!stockWrite) {
                    scGenre = previous.genre
                    scComment = previous.comment
                    scLabel = previous.label
                }
                scMetadataStatus = stockWrite ? root.scT("Queued until the drive is inserted") : root.scT("Metadata edit was not saved")
                return
            }
            const reply = JSON.parse(req.responseText)
            scGenre = String(reply.genre || "")
            scComment = String(reply.comment || "")
            scLabel = String(reply.label || "")
            scMetadataStatus = reply.pending ? root.scT("Queued until the drive is inserted") : ""
        }
        req.open("POST", "http://127.0.0.1:8080/v1/enginex/track-metadata")
        req.setRequestHeader("Content-Type", "application/json")
        req.send(JSON.stringify({
            drive: scMetadataDrive(),
            trackId: scTranslatorNumber(scDeckTrackId),
            trackUri: scTranslatorString(scDeckTrackUri),
            trackNetworkPath: scTranslatorString(scDeckTrackNetworkPath),
            stockEdit: stockWrite,
            genre: next.genre,
            comment: next.comment,
            label: next.label
        }))
    }

    readonly property Component scMetadataDialog: TextInputDialog {
        id: scMetadataDialog
        field.doneButtonTitle: root.scT("Done")
        field.cancelButtonTitle: root.scT("Cancel")
        onDone: text => trackInfo.scCommitMetadata(trackInfo.scEditField, text)
    }
'''),
        ('        if (showTrackInfoFromDeck) {\n            trackData.currentRating = trackData.rawRating\n',
         '        if (showTrackInfoFromDeck) {\n'
         '            scGenre = String(trackData.genre || "")\n'
         '            scComment = String(trackData.comment || "")\n'
         '            scLabel = String(trackData.label || "")\n'
         '            scMetadataStatus = ""\n'
         '            trackData.currentRating = trackData.rawRating\n'),
        ('            Qt.callLater(() => {\n                trackData.updateRating()\n            })\n',
         '            Qt.callLater(() => {\n'
         '                scGenre = String(trackData.genre || "")\n'
         '                scComment = String(trackData.comment || "")\n'
         '                scLabel = String(trackData.label || "")\n'
         '                scMetadataStatus = ""\n'
         '                trackData.updateRating()\n'
         '            })\n'),
        ('text: trackData.streamingSource || "Local Drive"\n',
        'text: (typeof root !== "undefined" && root && root.scBrand ? root.scBrand(trackData.streamingSource, trackData.infoFromDeck ? trackData.deckIndex : 0) : trackData.streamingSource) || "Local Drive"\n',
        ),
        ('                        text: trackData.genre || " -"\n',
         '                        text: trackInfo.scGenre || " -"\n'
         '                        MouseArea { objectName: "TrackInfo_EditGenre"; anchors.fill: parent; enabled: trackInfo.scMetadataEditable; onClicked: trackInfo.scOpenMetadata("Genre", trackInfo.scGenre) }\n',
        ),
        ('                        text: trackData.label || " -"\n',
         '                        text: trackInfo.scLabel || " -"\n'
         '                        MouseArea { objectName: "TrackInfo_EditLabel"; anchors.fill: parent; enabled: trackInfo.scMetadataEditable; onClicked: trackInfo.scOpenMetadata("Label", trackInfo.scLabel) }\n',
        ),
        ('                        text: "Comment"\n',
         '                        text: trackInfo.scMetadataStatus || "Comment"\n',
        ),
        ('                        text: trackData.comment || " -"\n',
         '                        text: trackInfo.scComment || " -"\n'
         '                        MouseArea { objectName: "TrackInfo_EditComment"; anchors.fill: parent; enabled: trackInfo.scMetadataEditable; onClicked: trackInfo.scOpenMetadata("Comment", trackInfo.scComment) }\n',
        )])
    # Stock's pulsing Stems icon in the browse status bar says a render is
    # running whatever list is open. Stock shows it on units with side
    # screens only, and that stays so for a local track's render: it is
    # added only while a streamed row's Stems are in Engine's queue (the
    # row may be in a list that is not open).
    out.setdefault(v + "EmbeddedView.qml", []).extend([(
        "showBrowerViewStemsRenderIndicator: Config.device.hasSideScreens\n",
        'showBrowerViewStemsRenderIndicator: Config.device.hasSideScreens || (typeof root !== "undefined" && !!root && !!root.scStemStreamed)\n',
    ), (
        "import QtQuick 2.0\n",
        "import QtQuick 2.0\nimport QtQuick.Window 2.15\n",
    ), (
        "    Loader {\n"
        "        id: beatGridEditView\n"
        "        z: ZValues.Overlay\n"
        "        anchors.fill: parent\n"
        "        sourceComponent: BeatGridEditView {}\n"
        "    }\n",
        "    Loader {\n"
        "        id: beatGridEditView\n"
        "        z: ZValues.Overlay\n"
        "        anchors.fill: parent\n"
        "        sourceComponent: BeatGridEditView {}\n"
        "    }\n"
        "\n"
        "    // Step 2 perf telemetry only: uninstantiated unless debug_telemetry=1 or /tmp/enginex-debug.\n"
        "    Loader {\n"
        "        id: scPerfTelemetry\n"
        '        active: typeof root !== "undefined" && !!root && !!root.scShadowDebug\n'
        "        sourceComponent: scPerfTelemetryComp\n"
        "    }\n"
        "    Component {\n"
        "        id: scPerfTelemetryComp\n"
        "        Item {\n"
        "            id: pt\n"
        "            visible: false\n"
        "            property real lastSwap: 0\n"
        "            property var lswPending: null\n"
        "            property var prevIdx: ({D: -1, L: -1, R: -1})\n"
        "            property real gSecStart: 0\n"
        "            property real gPrevSwap: 0\n"
        "            property real gMaxDt: 0\n"
        "            property int gOver33: 0\n"
        "            property int gFrames: 0\n"
        "            property int gJogTicks: 0\n"
        "            property int gMutBase: 0\n"
        "            property bool gSawShift: false\n"
        "            property int gLastDeck: 0\n"
        "            function tr(p) { const o = Planck.getProperty(p); return o && o.translator ? o.translator : null }\n"
        '            readonly property var pDeckL: tr("/GUI/Decks/Deck/Layer")\n'
        '            readonly property var pLeftL: tr("/GUI/Decks/DeckLeft/Layer")\n'
        '            readonly property var pRightL: tr("/GUI/Decks/DeckRight/Layer")\n'
        '            readonly property var pJog1: tr("/Engine/Deck1/ExternalScratchWheelPhaseMove")\n'
        '            readonly property var pJog2: tr("/Engine/Deck2/ExternalScratchWheelPhaseMove")\n'
        '            readonly property var pJog3: tr("/Engine/Deck3/ExternalScratchWheelPhaseMove")\n'
        '            readonly property var pJog4: tr("/Engine/Deck4/ExternalScratchWheelPhaseMove")\n'
        '            readonly property var pOff1F: tr("/Engine/Deck1/Track/OffsetPhaseForward")\n'
        '            readonly property var pOff1B: tr("/Engine/Deck1/Track/OffsetPhaseBackward")\n'
        '            readonly property var pOff2F: tr("/Engine/Deck2/Track/OffsetPhaseForward")\n'
        '            readonly property var pOff2B: tr("/Engine/Deck2/Track/OffsetPhaseBackward")\n'
        '            readonly property var pOff3F: tr("/Engine/Deck3/Track/OffsetPhaseForward")\n'
        '            readonly property var pOff3B: tr("/Engine/Deck3/Track/OffsetPhaseBackward")\n'
        '            readonly property var pOff4F: tr("/Engine/Deck4/Track/OffsetPhaseForward")\n'
        '            readonly property var pOff4B: tr("/Engine/Deck4/Track/OffsetPhaseBackward")\n'
        "            Component.onCompleted: {\n"
        '                if (typeof root !== "undefined" && root && root.scSyncPerfDebug) root.scSyncPerfDebug()\n'
        "                if (pDeckL) prevIdx.D = pDeckL.index\n"
        "                if (pLeftL) prevIdx.L = pLeftL.index\n"
        "                if (pRightL) prevIdx.R = pRightL.index\n"
        "            }\n"
        "            onPDeckLChanged: if (pDeckL && prevIdx.D < 0) prevIdx.D = pDeckL.index\n"
        "            onPLeftLChanged: if (pLeftL && prevIdx.L < 0) prevIdx.L = pLeftL.index\n"
        "            onPRightLChanged: if (pRightL && prevIdx.R < 0) prevIdx.R = pRightL.index\n"
        "            function activeGridDeck() {\n"
        "                const ed = PlanckGUI.views.beatGridEditor(planckQuickView.screenLocation)\n"
        "                if (ed && ed.isOpen) {\n"
        "                    const st = ed.currentDeckState\n"
        "                    if (st && st.deckNumber > 0) return st.deckNumber\n"
        "                    return 1\n"
        "                }\n"
        "                for (let d = 1; d <= 4; d++) {\n"
        '                    const bp = tr("/GUI/TrackDeckEditBPM" + d)\n'
        "                    if (bp && bp.state) return d\n"
        "                }\n"
        "                return 0\n"
        "            }\n"
        "            function onLayer(side, t) {\n"
        "                if (!t || !root.scShadowDebug) return\n"
        "                const to = t.index, from = prevIdx[side]\n"
        "                prevIdx[side] = to\n"
        "                if (from < 0 || from === to) return\n"
        "                const now = Date.now()\n"
        '                const pr = tr("/GUI/Scripted/EngineXLayerPress")\n'
        "                const age = pr ? root.scPerfPressAge(now, pr.value) : -1\n"
        "                let t0, setMs, src\n"
        "                if (age >= 0) {\n"
        "                    pr.value = 0\n"
        '                    t0 = now - age; setMs = age; src = "btn"\n'
        "                } else {\n"
        "                    t0 = (lastSwap > 0 && now - lastSwap < 5000) ? lastSwap : now\n"
        '                    setMs = Math.max(0, Math.round(now - t0)); src = "ui"\n'
        "                }\n"
        "                lswPending = {side: side, from: from, to: to, t0: t0, set: setMs, src: src}\n"
        "            }\n"
        "            function noteJog(d) { if (activeGridDeck() === d) gJogTicks++ }\n"
        "            function noteOff(d, t) { if (t && t.state && activeGridDeck() === d) gSawShift = true }\n"
        '            Connections { target: pt.pDeckL; ignoreUnknownSignals: true; function onIndexChanged() { pt.onLayer("D", pt.pDeckL) } }\n'
        '            Connections { target: pt.pLeftL; ignoreUnknownSignals: true; function onIndexChanged() { pt.onLayer("L", pt.pLeftL) } }\n'
        '            Connections { target: pt.pRightL; ignoreUnknownSignals: true; function onIndexChanged() { pt.onLayer("R", pt.pRightL) } }\n'
        "            Connections { target: pt.pJog1; ignoreUnknownSignals: true; function onValueChanged() { pt.noteJog(1) } }\n"
        "            Connections { target: pt.pJog2; ignoreUnknownSignals: true; function onValueChanged() { pt.noteJog(2) } }\n"
        "            Connections { target: pt.pJog3; ignoreUnknownSignals: true; function onValueChanged() { pt.noteJog(3) } }\n"
        "            Connections { target: pt.pJog4; ignoreUnknownSignals: true; function onValueChanged() { pt.noteJog(4) } }\n"
        "            Connections { target: pt.pOff1F; ignoreUnknownSignals: true; function onStateChanged() { pt.noteOff(1, pt.pOff1F) } }\n"
        "            Connections { target: pt.pOff1B; ignoreUnknownSignals: true; function onStateChanged() { pt.noteOff(1, pt.pOff1B) } }\n"
        "            Connections { target: pt.pOff2F; ignoreUnknownSignals: true; function onStateChanged() { pt.noteOff(2, pt.pOff2F) } }\n"
        "            Connections { target: pt.pOff2B; ignoreUnknownSignals: true; function onStateChanged() { pt.noteOff(2, pt.pOff2B) } }\n"
        "            Connections { target: pt.pOff3F; ignoreUnknownSignals: true; function onStateChanged() { pt.noteOff(3, pt.pOff3F) } }\n"
        "            Connections { target: pt.pOff3B; ignoreUnknownSignals: true; function onStateChanged() { pt.noteOff(3, pt.pOff3B) } }\n"
        "            Connections { target: pt.pOff4F; ignoreUnknownSignals: true; function onStateChanged() { pt.noteOff(4, pt.pOff4F) } }\n"
        "            Connections { target: pt.pOff4B; ignoreUnknownSignals: true; function onStateChanged() { pt.noteOff(4, pt.pOff4B) } }\n"
        "            Connections {\n"
        "                target: pt.Window.window\n"
        "                ignoreUnknownSignals: true\n"
        "                function onFrameSwapped() {\n"
        "                    const now = Date.now()\n"
        "                    const d4 = !Config.device.isPlayer\n"
        "                    if (pt.lswPending) {\n"
        "                        const p = pt.lswPending; pt.lswPending = null\n"
        "                        const pvc = PlanckGUI.views.performanceViewController\n"
        "                        const ev = {\n"
        "                            side: p.side, from: p.from, to: p.to,\n"
        "                            ms: Math.max(0, Math.round(now - p.t0)), set: p.set, src: p.src,\n"
        "                            d4: d4, copy: root.scPerfCopyCount(),\n"
        "                            pads: !!(pvc && pvc.padViewController && pvc.padViewController.visible),\n"
        "                            prx: !!(pvc && pvc.deckController && pvc.deckController.useLayoutProxyDeck)\n"
        "                        }\n"
        '                        root.scPerfEmit(root.scPerfLayerLine(ev), Object.assign({act: "perf-layer"}, ev))\n'
        "                    }\n"
        "                    const gd = pt.activeGridDeck()\n"
        "                    if (gd > 0) {\n"
        "                        if (root.scPerfGridShift) pt.gSawShift = true\n"
        "                        if (pt.gSecStart <= 0 || gd !== pt.gLastDeck) {\n"
        "                            pt.gSecStart = now; pt.gPrevSwap = now; pt.gMaxDt = 0; pt.gOver33 = 0\n"
        "                            pt.gFrames = 0; pt.gJogTicks = 0; pt.gSawShift = !!root.scPerfGridShift\n"
        "                            pt.gMutBase = root.scPerfGridMut; pt.gLastDeck = gd\n"
        "                        } else {\n"
        "                            const dt = now - pt.gPrevSwap\n"
        "                            if (dt > pt.gMaxDt) pt.gMaxDt = dt\n"
        "                            if (dt > 33) pt.gOver33++\n"
        "                            pt.gFrames++\n"
        "                            pt.gPrevSwap = now\n"
        "                            if (now - pt.gSecStart >= 1000) {\n"
        "                                const mut = root.scPerfGridMut - pt.gMutBase\n"
        '                                const act = pt.gJogTicks > 0 ? "jog" : (pt.gSawShift ? "shift" : (mut > 0 ? "edit" : "idle"))\n'
        "                                const ev = {\n"
        "                                    d: gd, act: act, max: Math.round(pt.gMaxDt), o33: pt.gOver33, fps: pt.gFrames,\n"
        '                                    bg: typeof mainViewLayoutResponsiveWaveforms !== "undefined" && !!mainViewLayoutResponsiveWaveforms && !!mainViewLayoutResponsiveWaveforms.visible,\n'
        "                                    d4: d4, copy: root.scPerfCopyCount(), j: pt.gJogTicks\n"
        "                                }\n"
        '                                root.scPerfEmit(root.scPerfGridLine(ev), Object.assign({}, ev, {mode: ev.act, act: "perf-grid"}))\n'
        "                                pt.gSecStart = now; pt.gMaxDt = 0; pt.gOver33 = 0; pt.gFrames = 0\n"
        "                                pt.gJogTicks = 0; pt.gSawShift = !!root.scPerfGridShift; pt.gMutBase = root.scPerfGridMut\n"
        "                            }\n"
        "                        }\n"
        "                    } else if (pt.gSecStart > 0) {\n"
        "                        pt.gSecStart = 0; pt.gPrevSwap = 0; pt.gLastDeck = 0\n"
        "                    }\n"
        "                    pt.lastSwap = now\n"
        "                }\n"
        "            }\n"
        "        }\n"
        "    }\n",
    )])
    grid_ed = v + "Common/BeatGridEditView/Items/Buttons/Editor/"
    out[grid_ed + "ShiftGridLeft.qml"] = [(
        "    onPressedChanged: viewController.setShiftingGridLeft(pressed)\n",
        '    onPressedChanged: { if (typeof root !== "undefined" && root && root.scShadowDebug) root.scPerfGridShift = pressed; viewController.setShiftingGridLeft(pressed) }\n',
    )]
    out[grid_ed + "ShiftGridRight.qml"] = [(
        "    onPressedChanged: viewController.setShiftingGridRight(pressed)\n",
        '    onPressedChanged: { if (typeof root !== "undefined" && root && root.scShadowDebug) root.scPerfGridShift = pressed; viewController.setShiftingGridRight(pressed) }\n',
    )]
    out[grid_ed + "ShiftDownbeatLeft.qml"] = [(
        "    onClicked: viewController.shiftDownbeatBackwards()\n",
        '    onClicked: { if (typeof root !== "undefined" && root && root.scShadowDebug) root.scPerfGridMut++; viewController.shiftDownbeatBackwards() }\n',
    )]
    out[grid_ed + "ShiftDownbeatRight.qml"] = [(
        "    onClicked: viewController.shiftDownbeatForwards()\n",
        '    onClicked: { if (typeof root !== "undefined" && root && root.scShadowDebug) root.scPerfGridMut++; viewController.shiftDownbeatForwards() }\n',
    )]
    out[grid_ed + "IncreaseBpm.qml"] = [(
        "    onPressedChanged: viewController.setIncreasingBpm(pressed)\n",
        '    onPressedChanged: { if (pressed && typeof root !== "undefined" && root && root.scShadowDebug) root.scPerfGridMut++; viewController.setIncreasingBpm(pressed) }\n',
    )]
    out[grid_ed + "DecreaseBpm.qml"] = [(
        "    onPressedChanged: viewController.setDecreasingBpm(pressed)\n",
        '    onPressedChanged: { if (pressed && typeof root !== "undefined" && root && root.scShadowDebug) root.scPerfGridMut++; viewController.setDecreasingBpm(pressed) }\n',
    )]
    out["airAssignments/InputAssignment/IncDecValueOutput.qml"] = [
        ("import airAssignments 1.0\n", "import airAssignments 1.0\nimport Planck 1.0\n"),
        ("        if (!t || (t.editable !== undefined && !t.editable)) return\n\n        if (increaseValue)",
         '        if (!t || (t.editable !== undefined && !t.editable)) return\n\n        var path = target && target.path\n        if (path && path.indexOf("/GUI/Decks/") === 0 && path.indexOf("/Layer") === path.length - 6) {\n            var dbg = Planck.getProperty("/GUI/Scripted/EngineXPerfDebug")\n            if (dbg && dbg.translator && dbg.translator.state) {\n                var ts = Planck.getProperty("/GUI/Scripted/EngineXLayerPress")\n                if (ts && ts.translator) ts.translator.value = ((Date.now() % 60000) || 1) / 60000\n            }\n        }\n        if (increaseValue)'),
    ]
    out.setdefault(v + "Profiles/ProfilesLogin.qml", []).extend([
        ('    shown: controller.showDialog\n', """    readonly property bool scSuppressTidalPairing:
        controller.selectedView === ProfilesLoginController.StreamingProviderPairing &&
        String(controller.streamingProvider && controller.streamingProvider.name || "").toUpperCase() === "TIDAL" &&
        (root.scQuiet() || root.scScope !== "tidal")
    shown: controller.showDialog && !scSuppressTidalPairing
    function scDismissTidalPairing() {
        if (scSuppressTidalPairing && controller.showDialog) Qt.callLater(function() {
            // Do not cancel pairing or restore the previous source: this TIDAL
            // browser is the carrier for the selected EngineX service (#224).
            if (profilesLoginDialog.scSuppressTidalPairing) controller.showDialog = false
        })
    }
    onScSuppressTidalPairingChanged: scDismissTidalPairing()
    Connections {
        target: profilesLoginDialog.controller
        function onShowDialogChanged() { profilesLoginDialog.scDismissTidalPairing() }
    }
"""),
    ])
    out.setdefault(v + "Profiles/ProfilesStreamingProviderPairingContent.qml", []).extend([
        ('visible: profilesLoginContent.provider && profilesLoginContent.provider.supportLegacyPairing',
         'visible: profilesLoginContent.provider && (profilesLoginContent.provider.supportLegacyPairing || (String(provider.name).toUpperCase() === "TIDAL" && !root.scQuiet() && root.scScope === "tidal"))'),
    ])
    out.setdefault(ROOT + "Views/MainView/Fx/DJFxParameter.qml", []).extend([
        ('    LabelWithLED {\n        id: header',
         '    function triggerValueAnimation() {\n        animation.restart()\n    }\n\n    LabelWithLED {\n        id: header'),
    ])
    out.setdefault(ROOT + "Views/MainView/Fx/DJFxProgressParameter.qml", []).extend([
        ('        onMoved: parameter.value = value',
         '''        onMoved: parameter.value = value

        function resetToCenter() {
            if (!isTouchable || !bipolar || !parameter) return
            const center = slider.from + (slider.to - slider.from) * 0.5
            slider.value = center
            parameter.value = center
            if (typeof parent.triggerValueAnimation === "function") {
                parent.triggerValueAnimation()
            }
        }

        TapHandler {
            objectName: "DJFx_Parameter_DoubleTap"
            enabled: isTouchable && bipolar
            onDoubleTapped: slider.resetToCenter()
        }'''),
    ])
    out.setdefault(ROOT + "Views/MainView/Fx/DJFxSpinner.qml", []).extend([
        ('                objectName: "DJFx_Beats_Decrease_Button"', '                objectName: "DJFx_Beats_Decrease_Button"\n                text: spinner.scMsActive ? "−" : ""'),
        ('                objectName: "DJFx_Beats_Increase_Button"', '                objectName: "DJFx_Beats_Increase_Button"\n                text: spinner.scMsActive ? "+" : ""'),
        ('                    source: Qt.resolvedUrl("img/minus.png")', '                    source: spinner.scMsActive ? "" : Qt.resolvedUrl("img/minus.png")'),
        ('                    source: Qt.resolvedUrl("img/plus.png")', '                    source: spinner.scMsActive ? "" : Qt.resolvedUrl("img/plus.png")'),
        ('    property bool active: false', '    readonly property bool scMsActive: typeof root !== "undefined" && root.scFxMsController && !!root.scFxMsController(parameter)\n    Binding { target: spinner; property: "isTouchable"; when: spinner.scMsActive; value: true; restoreMode: Binding.RestoreBindingOrValue }\n    Binding { target: header; property: "text"; when: spinner.scMsActive; value: spinner.scMsActive && root.scT ? root.scT("Time (ms)") : "Time (ms)"; restoreMode: Binding.RestoreBindingOrValue }\n    property bool active: false'),
        ('                text: parameter ? parameter.valueText : ""', '                text: spinner.scMsActive ? (root.scFxTimeMs + " ms") : (parameter ? parameter.valueText : "")'),
        ('                onClicked: parameter.decValue()', '                onClicked: { if (!spinner.scMsActive || !root.scFxMsStep(parameter, -1)) parameter.decValue() }'),
        ('                onClicked: parameter.incValue()', '                onClicked: { if (!spinner.scMsActive || !root.scFxMsStep(parameter, 1)) parameter.incValue() }'),
    ])
    out[ROOT + "Views/MainView/Fx/DJFx.qml"] = [
        ("import Planck 1.0", "import Planck 1.0\nimport Common"),
        ("    property string indicator\n", "    property string indicator\n" + FX_SELECTOR),
        ("    Button {\n        Layout.minimumWidth: 160\n", FX_ASSIGN_BADGE + "    Button {\n        Layout.minimumWidth: 160\n"),
        ("        enabled: djFxView && djFxView.selectParameter && djFxView.selectParameter.isTouchable\n",
         "        enabled: (djFxView && djFxView.selectParameter && djFxView.selectParameter.isTouchable) || Config.audio.fx.hasNHFx\n"),
        ("model: djFxView ? djFxView.effectsNames : {}",
         "title: djFx.scMixFxOpen ? (typeof root !== \"undefined\" && root.scT ? root.scT(\"Beat FX\") : \"Beat FX\") : \"\"\n"
         "                bottomContentItem: djFx.scMixFxOpen ? scMixFxSlotBarComp : null\n"
         "                model: djFx.scFxNames"),
        ("index: djFxView ? djFxView.selectionIndex : 0",
         "index: djFx.scMixFxOpen ? djFx.scMixFxCurrentIndex() : (djFx.scFxIndex >= 0 ? djFx.scFxIndex : (djFxView ? djFxView.selectionIndex : 0))\n"
         "                onIndexChanged: if (djFx.scMixFxOpen && visible) current = index"),
        ("onAccepted: result => djFxView.selectEffect(result)", "onAccepted: result => djFx.scFxAccept(result)"),
        ("onRejected: djFxView.abortSelecting()", "onRejected: djFx.scFxAbort()"),
        ("                visible: (Config.device.hasSideScreens || playerViewVisible) &&\n"
         "                    djFxView &&\n"
         "                    djFxView.selectionPopoutVisible &&\n"
         "                    !djFx.suppressPopups\n",
         "                visible: (Config.device.hasSideScreens || playerViewVisible) &&\n"
         "                    ((djFxView && djFxView.selectionPopoutVisible) || djFx.scMixFxOpen) &&\n"
         "                    !djFx.suppressPopups\n"),
        ("                    djFxView.isSelecting = visible\n",
         "                    if (djFxView && !djFx.scMixFxOpen) djFxView.isSelecting = visible\n"),
        ("        onClicked: djFxView && djFxView.selecting()\n",
         "        onClicked: { if (Config.audio.fx.hasNHFx) djFx.scMixFxOpenPopup(); else if (djFxView) djFxView.selecting() }\n"),
        ("parameter: djFxView ? djFxView.selectParameter : null", "parameter: djFxView ? djFxView.selectParameter : null\n            text: djFx.scFxSelected >= 0 ? djFx.scFxNames[djFx.scFxSelected].replace(\" (PX)\", \"\") : (parameter ? parameter.valueText : \"\")"),
    ]
    out["ControlSurfaceModules/ControlSurfaceModules/DJFxSelect.qml"] = [
        ("import QtQuick 2.12", "import QtQuick 2.12\nimport Planck 1.0"),
        ("                readonly property string fxType: fxConfig.channel[modelData].fxType", """                readonly property int scUnit: fxConfig.hasSendStyleEffects ? Number(modelData) : 3 + Math.max(0, Number(String(modelData).replace("Channel", "")) - 1)
                readonly property var scPxProp: Planck.getProperty("/GUI/Scripted/EngineXFx" + scUnit + "Index")
                readonly property int scPxIndex: scPxProp && scPxProp.translator && scPxProp.translator.value > 0 ? Math.round(scPxProp.translator.value * 32.0) - 1 : -1
                readonly property var scAllNames: [
                    "ECHO", "ECHO OUT", "SWELL VERB", "DELAY", "FLANGER", "PHASER", "HOLD ECHO",
                    "PING PONG", "RECYCLER", "ROLL", "STUTTER OUT", "RISER", "PITCH DOWN",
                    "SCALE DOWN", "REVERB", "LFO VERB", "REVERB DROP", "REVERSE VERB",
                    "REVERB RISE", "FLANGER (-)", "FLEX GATE", "BEATBREAK", "LFO FILTER",
                    "BACKSPIN", "BRAKE", "CRUSH",
                    "SPIRAL", "PITCH ECHO", "SLIP ROLL", "DUB ECHO", "SPACE", "JET FLANGER"
                ]
                readonly property string scCustomName: scPxIndex >= 0 && scPxIndex < scAllNames.length ? scAllNames[scPxIndex] : ""
                readonly property string fxType: scCustomName !== "" ? scCustomName : fxConfig.channel[modelData].fxType"""),
    ]
    out["ControlSurfaceModules/ControlSurfaceModules/private/DJFxSelectKnob.qml"] = [
        ("        Item {\n", "        Item {\n" + FX_KNOB),
        ("                            fxConfig.channel[modelData].pSelectPressed.translator.state = value > 0", """                            if (value > 0) scFxPushOwned = !!scFxCanUse()
                            if (scFxPushOwned) {
                                if (value > 0) scFxAction("Accept")
                                else scFxPushOwned = false
                            } else fxConfig.channel[modelData].pSelectPressed.translator.state = value > 0"""),
        ("                    if (fxConfig.channel[modelData].selecting) {", """                    if (scFxCanUse()) { scFxAction(value > 0.5 ? "Minus" : "Plus"); return }
                    if (fxConfig.channel[modelData].selecting) {"""),
        ("""                target: PropertyTarget {
                    prop: fxConfig.channel[modelData].pEffectIndex
                }""", FX_JOG_TARGET.strip("\n")),
    ]
    dialog = prefs + "Entries/LoadPreferencesDialog.qml"
    out[dialog] = [
        ("import QtQuick 2.15\n", "import QtQuick 2.15\nimport QtQuick.Controls 2.12\n"),
        ("    signal loadPreferences()\n", "    signal loadPreferences()\n    property bool scCopyIncludeAvailable: false\n    property bool scCopyInclude: true\n"),
        ("        Row {\n", "        Column {\n            spacing: 12\n            Row {\n"),
        ("            spacing: 20\n            anchors.verticalCenter: parent.verticalCenter\n", "            spacing: 20\n"),
        ("        if (show && !pQuitting) {\n", "        if (show && !pQuitting) {\n            if (typeof root !== \"undefined\" && root && root.scCopyUSBPrompt) {\n                root.scCopyUSBPrompt(loadPreferenceDialog, pShow, pFinshedLoadingProfile, function() { loadPreferences() }, subItem)\n                return\n            }\n"),
    ]
    # Close the nested stock Row before adding the optional companion switch.
    out[dialog].append(("        }\n    }\n\n    readonly property bool show:",
        "            }\n            CheckBox {\n                visible: loadPreferenceDialog.scCopyIncludeAvailable\n                text: root.scT(\"Include EngineX settings\")\n                checked: loadPreferenceDialog.scCopyInclude\n                onToggled: loadPreferenceDialog.scCopyInclude = checked\n            }\n        }\n    }\n\n    readonly property bool show:"))
    save = prefs + "Entries/PrefsSavePreferences.qml"
    out[save] = [
        ("    onClicked: pSavePreferences.translator.state = true\n", "    onClicked: { root.scCopySaveDrive = root.scCopyCurrentDrive(); pSavePreferences.translator.state = true }\n"),
        ("                savedFlash.restart()\n", "                savedFlash.restart()\n                root.scCopyExportDrive()\n"),
    ]
    out[v + "DriveSelect/EjectDialog.qml"] = list(EJECT_DIALOG)
    return out


# Engine has one prompt for every Eject (EjectionInProgress, NameOfDeviceBeingEjected). When two
# overlap, the first one's end drops the prompt while the second still runs, and the second's
# failure (EjectionFailed) had no prompt to appear in: the DJ saw nothing (right deck, 2026-11-30).
# A failure with no prompt up now gets the stock prompt, with the stock text and the stock Ok
# (CancelEjection). Display only (handbook rule 0, level 5); Engine's own states drive it.
EJECT_DIALOG = [
    ("""    onIsEjectionInProgressChanged: {
        if (PlanckGUI.views.outOfBoxUpdateScreenShowing) {
            return
        }
        if (isEjectionInProgress) {
""", """    property bool scEjectPromptUp: false
    onEjectionFailedChanged: scEjectFailedChanged()
    onIsEjectionInProgressChanged: scEjectProgressChanged()
    function scEjectFailedChanged() {
        if (ejectionFailed && !scEjectPromptUp && !PlanckGUI.views.outOfBoxUpdateScreenShowing) {
            scPostEjectPrompt()
        } else if (!ejectionFailed && !isEjectionInProgress && scEjectPromptUp) {
            PlanckGUI.views.prompts.drop("EjectDialog")
            scEjectPromptUp = false
        }
    }
    function scEjectProgressChanged() {
        if (PlanckGUI.views.outOfBoxUpdateScreenShowing) {
            return
        }
        if (isEjectionInProgress) {
            scPostEjectPrompt()
        } else {
            PlanckGUI.views.prompts.drop("EjectDialog")
            scEjectPromptUp = false
        }
    }
    function scPostEjectPrompt() {
        {
"""),
    ("""            prompt.finished.connect(role => {
""", """            prompt.finished.connect(role => {
                scEjectPromptUp = false
"""),
    ("""            Planck.raise()
        } else if (!isEjectionInProgress) {
            PlanckGUI.views.prompts.drop("EjectDialog")
        }
    }
}
""", """            Planck.raise()
            scEjectPromptUp = true
        }
    }
}
"""),
]


def legacy_qml_fixes():
    """Fixes for stock Engine QML defects (first seen on 5.0.4, still in 5.4.0), applied before translation (so
    the LOG IN / LOG OUT labels below are translated too). Every anchor must
    match exactly once; patch() stops the build otherwise."""
    v = ROOT + "Views/"
    # Focus comes back on the next event-loop turn, and never while a dialog or
    # a text field (on-screen keyboard) holds it.
    restore_guard = (
        "if(!visible || !isCurrentFocusArea || activeFocus || root.dialogOpen || root.messageBoxOpen) return\n"
        f"				const item = planckQuickView.activeFocusItem\n"
        "				if(item && item.inputMethodHints !== undefined) return\n"
    )
    return PatchDict({
        # CF008: Back/Forward on the Source screen fired an action nothing handles
        # there; /GUI/CloseDialogs is what SourceScreen.qml listens to. Arrow keys
        # and Enter/Escape drive it like the encoder.
        ROOT + "StateNodes/EmbeddedControlFocusNode.qml": [(
            "BasicControlFocusNode {\n",
            "BasicControlFocusNode {\n"
            "	StateProperty {\n"
            '		name: "ScSourceIndex"\n'
            "		translatorType: 7\n"
            "	}\n"
            "	StateProperty {\n"
            '		name: "ScSourceSelect"\n'
            "		translatorType: 3\n"
            "		Component.onCompleted: translator.state = false\n"
            "	}\n",
        )],
        ROOT + "StateNodes/States/SourceScreenState.qml": [(
            '		index: "/GUI/Views/BrowserSource/Index"\n		action: "/GUI/Views/BrowserSource/Select"\n		back: "/Qml/CloseCurrentDialog"\n		forward: "/Qml/CloseCurrentDialog"\n',
            '		index: "/Qml/ControlFocus/ScSourceIndex"\n		action: "/Qml/ControlFocus/ScSourceSelect"\n		back: "/GUI/CloseDialogs"\n		forward: "/GUI/CloseDialogs"\n',
        )],
        v + "BrowserSource/SourceScreen.qml": [(
            "	readonly property alias expandTransitionRunning: expandTransition.running\n",
            "	readonly property alias expandTransitionRunning: expandTransition.running\n"
            "	Keys.enabled: sourceScreen.visible && !root.messageBoxOpen\n"
            "	Keys.onUpPressed: controller.navigation().decrementIndex()\n"
            "	Keys.onDownPressed: controller.navigation().incrementIndex()\n"
            "	Keys.onReturnPressed: scSourceEnter()\n"
            "	Keys.onEnterPressed: scSourceEnter()\n"
            "	Keys.onEscapePressed: controller.close()\n" + SOURCE_ENTER,
        )],
        # CF009 / CF010 / H143: after a view switch or Instant Double the track list
        # and breadcrumb stack grabbed focus mid-transition and the encoder lost it.
        v + "BrowseView/Components/TrackList.qml": [
            (
                "    readonly property bool showOverView: showBrowseView && PlanckGUI.views.browseViewController.showTrackOverview\n",
                "    readonly property bool showOverView: showBrowseView && PlanckGUI.views.browseViewController.showTrackOverview && (typeof root === \"undefined\" || root.scTracklistWaveform === undefined || root.scTracklistWaveform)\n",
            ),
            (
                "	readonly property string selectedProviderDisplayName: Planck.librarianController.streamingInterfaceController.selectedProviderDisplayName\n",
                "	readonly property string selectedProviderDisplayName: root.scBrand(Planck.librarianController.streamingInterfaceController.selectedProviderDisplayName)\n",
            ),
            ("			onIsCurrentFocusAreaChanged: {\n				if(visible && !activeFocus && isCurrentFocusArea) {\n					forceActiveFocus()\n				}\n",
             "			function scRestoreFocusNow() {\n				" + restore_guard + "				forceActiveFocus()\n			}\n\n"
             "			onIsCurrentFocusAreaChanged: {\n				if(visible && !activeFocus && isCurrentFocusArea) {\n					Qt.callLater(scRestoreFocusNow)\n				}\n"),
            ("					if(visible && isCurrentFocusArea && !activeFocus) {\n						forceActiveFocus()\n					}\n",
             "					if(visible && isCurrentFocusArea && !activeFocus) {\n						Qt.callLater(scRestoreFocusNow)\n					}\n"),
            (
                "!(streamingFlags & StreamingTrackFlags.BlocksRecording)",
                "true",
            ),
            (
                "id: disableRecordOfStreaming\n            visible: trackList.recording && trackList.isStreamingCollection\n",
                "id: disableRecordOfStreaming\n            visible: false\n",
            ),
            (
                "                    Preview {\n                        id: previewItem\n                    }\n",
                "                    Preview {\n"
                "                        id: previewItem\n"
                "                        property real scPendingSeek: -1\n"
                "                        onIsListeningChanged: {\n"
                "                            if (isListening && typeof root !== \"undefined\" && root.scPrioritizeTrack && row.absolutePath) {\n"
                "                                root.scPrioritizeTrack(row.absolutePath, \"preview\")\n"
                "                            }\n"
                "                            if (isListening && scPendingSeek >= 0) {\n"
                "                                const pos = scPendingSeek\n"
                "                                scPendingSeek = -1\n"
                "                                Planck.getProperty(\"/Client/Librarian/Preview/Position\").translator.value = pos\n"
                "                            }\n"
                "                        }\n"
                "                        onVisibleChanged: if (!visible) scPendingSeek = -1\n"
                "                    }\n",
            ),
            (
                "                onIsCurrentRowChanged: {\n"
                "                    if (!isCurrentRow) {\n"
                "                        clickedOnce = false\n"
                "                        return\n"
                "                    } else if (!pressed) {\n"
                "                        clickedOnce = true\n"
                "                    }\n\n"
                "                    PlanckGUI.views.trackLoadOverlayView.setSelectedTrackStreamingFlags(streamingFlags)\n"
                "                    Planck.librarianController.trackLoadArbitrator.selectedTrackChanged(\n"
                "                        isStreamingTrack,\n"
                "                        streamingProviderName\n"
                "                    )\n"
                "                }\n",
                "                onIsCurrentRowChanged: {\n"
                "                    if (!isCurrentRow) {\n"
                "                        clickedOnce = false\n"
                "                        return\n"
                "                    } else if (!pressed) {\n"
                "                        clickedOnce = true\n"
                "                    }\n\n"
                "                    PlanckGUI.views.trackLoadOverlayView.setSelectedTrackStreamingFlags(streamingFlags)\n"
                "                    Planck.librarianController.trackLoadArbitrator.selectedTrackChanged(\n"
                "                        isStreamingTrack,\n"
                "                        streamingProviderName\n"
                "                    )\n"
                "                    if (typeof root !== \"undefined\" && root.scPrioritizeTrack && row.absolutePath) {\n"
                "                        root.scPrioritizeTrack(row.absolutePath, \"focus\")\n"
                "                    }\n"
                "                }\n",
            ),
            (
                "                        if (point && inAlbumArt) {\n"
                "                            previewItem.pressed()\n"
                "                        }\n\n"
                "                        if (previewItem.isListening && !inAlbumArt) {\n"
                "                            const barLength = mainInfo.width - albumArtImageItem.width\n"
                "                            const mousePos = mouse.x - albumArtImageItem.width\n"
                "                            const positionToSet = mousePos / barLength\n"
                "                            Planck.getProperty(\"/Client/Librarian/Preview/Position\").translator.value = positionToSet\n"
                "                        }\n",
                "                        if (point && inAlbumArt) {\n"
                "                            previewItem.scPendingSeek = -1\n"
                "                            previewItem.pressed()\n"
                "                        }\n\n"
                "                        if (!inAlbumArt) {\n"
                "                            const barLength = mainInfo.width - albumArtImageItem.width\n"
                "                            if (barLength > 0) {\n"
                "                                if (previewItem.isListening) {\n"
                "                                    const positionToSet = Math.max(0, Math.min(1, (mouse.x - albumArtImageItem.width) / barLength))\n"
                "                                    previewItem.scPendingSeek = -1\n"
                "                                    Planck.getProperty(\"/Client/Librarian/Preview/Position\").translator.value = positionToSet\n"
                "                                } else {\n"
                "                                    const waveformPoint = overviewItem.mapFromItem(row, mouse.x, mouse.y)\n"
                "                                    const inPreviewWaveform = overviewItem.visible &&\n"
                "                                        overviewItem.contains(Qt.point(waveformPoint.x, waveformPoint.y))\n"
                "                                    if (inPreviewWaveform && overviewItem.width > 0) {\n"
                "                                        const positionToSet = Math.max(0, Math.min(1, waveformPoint.x / overviewItem.width))\n"
                "                                        previewItem.scPendingSeek = positionToSet\n"
                "                                        previewItem.pressed()\n"
                "                                    }\n"
                "                                }\n"
                "                            }\n"
                "                        }\n",
            ),
        ],
        v + "BrowseView/Components/BreadcrumbView/BreadcrumbStackView.qml": [(
            "						contentView.currentRowIndex = index\n					}\n					breadcrumbView.push()\n				}\n",
            "						contentView.currentRowIndex = index\n					}\n					breadcrumbView.push()\n"
            "					Qt.callLater(function() {\n"
            "						if(!breadcrumbView.visible || !breadcrumbView.isCurrentFocusArea || root.dialogOpen || root.messageBoxOpen) return\n"
            f"						const item = planckQuickView.activeFocusItem\n"
            "						if(item && item.inputMethodHints !== undefined) return\n"
            "						breadcrumbView.forceActiveFocus()\n"
            "					})\n"
            "				}\n",
        )],
        # S23 (#336): stock embedded Engine resets SearchMenuDialog field checkboxes to Title+Artist
        # on every boot. Sync from Engine without saving on mount, persist user edits via
        # root.scSaveSearchFields, and re-sync whenever EmbeddedMain restores saved fields or ResetAll runs.
        v + "BrowseView/Components/Search.qml": [
            (
                "    ActionTranslatorStateChangeNotifier {\n"
                "        prop: Planck.getProperty(\"/Client/Preferences/ResetAll\")\n"
                "        enabled: prop && prop.translator.state\n"
                "        onChanged: {\n"
                "            Planck.librarianController.resetSearchConstraintsToDefaults()\n"
                "        }\n"
                "    }\n",
                "    property bool scSyncingSearchFields: false\n"
                "    function scSyncFromEngine() {\n"
                "        scSyncingSearchFields = true\n"
                "        try {\n"
                "            var currentSearchConstraints = Planck.librarianController.searchConstraintRolesList()\n"
                "            var currentSearchConstraintsObj = ({})\n"
                "            for (var roleIndex = 0; roleIndex < currentSearchConstraints.length; ++roleIndex) {\n"
                "                currentSearchConstraintsObj[currentSearchConstraints[roleIndex]] = true\n"
                "            }\n"
                "            searchConstraints = currentSearchConstraintsObj\n"
                "            if (dialog) {\n"
                "                dialog.searchConstraint = searchConstraints\n"
                "            }\n"
                "        } finally {\n"
                "            scSyncingSearchFields = false\n"
                "        }\n"
                "    }\n\n"
                "    Connections {\n"
                "        target: typeof root !== \"undefined\" ? root : null\n"
                "        ignoreUnknownSignals: true\n"
                "        function onScSearchFieldsVersionChanged() {\n"
                "            search.scSyncFromEngine()\n"
                "        }\n"
                "    }\n\n"
                "    ActionTranslatorStateChangeNotifier {\n"
                "        prop: Planck.getProperty(\"/Client/Preferences/ResetAll\")\n"
                "        enabled: prop && prop.translator.state\n"
                "        onChanged: {\n"
                "            Planck.librarianController.resetSearchConstraintsToDefaults()\n"
                "            search.scSyncFromEngine()\n"
                "            if (typeof root !== \"undefined\" && root && root.scSaveSearchFields && (typeof root.scSameItems !== \"function\" || !root.scSameItems(root.scSearchFields, [\"song\", \"artist\"]))) {\n"
                "                root.scSaveSearchFields([\"song\", \"artist\"])\n"
                "            }\n"
                "        }\n"
                "    }\n",
            ),
            (
                "            dialog.searchConstraintChanged.connect(function () {\n"
                "                searchConstraints = dialog.searchConstraint\n"
                "            })\n",
                "            dialog.searchConstraintChanged.connect(function () {\n"
                "                if (search.scSyncingSearchFields) return\n"
                "                searchConstraints = dialog.searchConstraint\n"
                "                if (typeof root !== \"undefined\" && root && root.scSaveSearchFields) {\n"
                "                    const constraints = Object.keys(searchConstraints)\n"
                "                    if (constraints.length > 0) {\n"
                "                        root.scSaveSearchFields(constraints)\n"
                "                    }\n"
                "                }\n"
                "            })\n",
            ),
            (
                "    Component.onCompleted: {\n"
                "        var currentSearchConstraints = Planck.librarianController.searchConstraintRolesList()\n"
                "        var currentSearchConstraintsObj = {}\n"
                "        for (var roleIndex = 0; roleIndex < currentSearchConstraints.length; ++roleIndex) {\n"
                "            currentSearchConstraintsObj[currentSearchConstraints[roleIndex]] = true\n"
                "        }\n"
                "        searchConstraints = currentSearchConstraintsObj\n"
                "    }\n",
                "    Component.onCompleted: {\n"
                "        search.scSyncFromEngine()\n"
                "    }\n",
            ),
        ],
        # CF013: after logging out of a cloud drive the Account button still said
        # LOG OUT and could not log back in. Only an explicit loggedIn === false
        # switches it: if the provider type has no such property the stock
        # logout keeps working.
        v + "Streaming/CloudUtilityDialog.qml": [(
            '            label: "Account"\n'
            '            buttons: ["Log Out"]\n'
            "            onClicked: label => {\n"
            '                Planck.getProperty("/Client/Librarian/Streaming/LogoutSpinner").translator.state = true\n'
            "                Planck.librarianController.streamingInterfaceController.displayLogout(dialog.provider)\n"
            "            }\n"
            "            attachment: Elements.BusyIndicator {\n"
            '                running: Planck.getProperty("/Client/Librarian/Streaming/LogoutSpinner").translator.state\n',
            "            id: scAccount\n"
            "            readonly property bool scLoggedOut: !!dialog.provider && dialog.provider.loggedIn === false\n"
            '            label: "Account"\n'
            '            buttons: [scLoggedOut ? "Log In" : "Log Out"]\n'
            "            onClicked: label => {\n"
            "                const service = dialog.provider\n"
            "                if (!service) return\n"
            "                const controller = Planck.librarianController.streamingInterfaceController\n"
            "                if (scLoggedOut) {\n"
            "                    dialog.close()\n"
            "                    controller.showAddAccountDialog(service)\n"
            "                } else {\n"
            '                    Planck.getProperty("/Client/Librarian/Streaming/LogoutSpinner").translator.state = true\n'
            "                    controller.displayLogout(service)\n"
            "                }\n"
            "            }\n"
            "            attachment: Elements.BusyIndicator {\n"
            '                running: !scAccount.scLoggedOut && Planck.getProperty("/Client/Librarian/Streaming/LogoutSpinner").translator.state\n',
        )],
        # H166: closing a login left the provider half-paired; only cancel the
        # pairing that belongs to the provider still selected.
        v + "Streaming/StreamingLoginDialog.qml": [(
            "	onCrossClicked: {\n		controller.restorePreviouslySelectedSource()\n	}\n",
            "	onCrossClicked: {\n"
            "		if(provider && !provider.loggedIn && controller.selectedProvider === provider) {\n"
            "			controller.cancelPairing()\n"
            "		}\n"
            "		controller.restorePreviouslySelectedSource()\n"
            "	}\n",
        )],
        v + "Streaming/StreamingPairingDialog.qml": [(
            "		if(!visible && service.provider && !service.provider.loggedIn) {\n",
            "		if(!visible && service.provider && !service.provider.loggedIn && controller.selectedProvider === service.provider) {\n",
        ), ("function onShowPairingDialog(provider) {\n", "function onShowPairingDialog(provider) {\n				if (root.scCarries(provider) && root.scQuiet()) return\n")],
        v + "Streaming/StreamingConnectedAccountsDialog.qml": [(
            "function onShowConnectedAccountsDialog(provider, qrCode, displayUrl) {\n",
            "function onShowConnectedAccountsDialog(provider, qrCode, displayUrl) {\n"
            "				if (root.scCarries(provider) && (root.scQuiet() || root.scUnasked(provider))) return\n",
        )],
        # RA001: leaving the Load Playlist menu left the deck picker open.
        v + "SelectPlaylistDeckMenu/SelectPlaylistDeckMenuLayoutBase.qml": [(
            '	pShow: Planck.getProperty("/GUI/ShowSelectPlaylistDeckMenu")\n',
            '	pShow: Planck.getProperty("/GUI/ShowSelectPlaylistDeckMenu")\n'
            "	onShownChanged: {\n"
            "		const selection = PlanckGUI.views.playlistDeck ? PlanckGUI.views.playlistDeck.selectDeck : null\n"
            "		if(!shown && selection && selection.isOpen) selection.close()\n"
            "	}\n",
        )],
        # RA008: Hide Title/Artist also holds on the main view's title and artist.
        ROOT + "Items/Utils/TrackDisplayText.qml": [
            ("	property bool forceFilename: false\n",
             "	property bool forceFilename: false\n"
             "	property bool respectHideTitleArtist: false\n"
             '	readonly property QObjProperty pHideTitleArtist: Planck.getProperty("/Client/Preferences/HideTitleArtist")\n'
             "	readonly property bool hideTitleArtist: !!(respectHideTitleArtist && pHideTitleArtist && pHideTitleArtist.translator && pHideTitleArtist.translator.state)\n"),
            ("	readonly property string display: shouldShowFilename && canShowFilename ? filename : title\n",
             '	readonly property string display: hideTitleArtist ? "" : (shouldShowFilename && canShowFilename ? filename : title)\n'),
        ],
        v + "MainView/ArtistSong.qml": [
            ("				providerName: artistSong.trackSource\n",
             "				providerName: artistSong.trackSource\n				respectHideTitleArtist: true\n"),
            # #305: the deck header's provider mark is the track's own service's, not TIDAL's (the icon keeps stock's 48 px footprint).
            *([("		source: visible ? `qrc:/Skins/UIKit/Icons/Source${artistSong.trackSource}.png` : \"\"\n"
                "		visible: artistSong.isStreamingTrack\n"
                "		width: src.width\n",
                "		readonly property string scMark: typeof root !== \"undefined\" && root && root.scSlotIcon ? root.scSlotIcon(artistSong.trackSource, artistSong.deckIndex) : \"\"\n"
                "		useOriginal: scMark !== \"\"\n"
                "		source: visible ? (scMark !== \"\" ? scMark : `qrc:/Skins/UIKit/Icons/Source${artistSong.trackSource}.png`) : \"\"\n"
                "		visible: artistSong.isStreamingTrack || scMark !== \"\"\n"
                "		width: scMark !== \"\" ? 48 : src.width\n")]),
            ("			visible: !artistSong.onlyFileName && text.length > 0\n",
             "			visible: !artistSong.onlyFileName && !displayText.hideTitleArtist && text.length > 0\n"),
            # #146: PRIME GO / Mixstream have no physical Previous/Next Track keys (every other
            # model does), so the title bar gets on-screen ‹ ›. Never while the deck plays.
            ("	Column {\n		id: layout\n",
             "	readonly property bool scNoSkipKeys: [\"JP11\", \"JP11S\", \"NH08\", \"NH08S\", \"NH10\"].indexOf(Config.device.name) >= 0\n"
             "	readonly property QObjProperty pScPlay: Planck.getProperty(`/Engine/Deck${deckIndex}/PlayState`)\n"
             "	readonly property bool scPlaying: !!(pScPlay && pScPlay.translator && pScPlay.translator.state)\n"
             "	Row {\n"
             "		id: scSkipKeys\n"
             "		visible: artistSong.scNoSkipKeys\n"
             "		anchors { right: parent.right; top: parent.top; bottom: parent.bottom }\n"
             "		opacity: artistSong.scPlaying ? 0.3 : 1\n"
             "		Repeater {\n"
             "			model: [{g: \"\\u2039\", n: \"PreviousTrack\"}, {g: \"\\u203a\", n: \"NextTrack\"}]\n"
             "			Item {\n"
             "				width: 48; height: scSkipKeys.height\n"
             "				Text { anchors.centerIn: parent; text: modelData.g; color: Style.font02Color; font.pixelSize: 40 }\n"
             "				MouseArea {\n"
             "					anchors.fill: parent\n"
             "					onClicked: {\n"
             "						if (artistSong.scPlaying) return\n"
             "						const t = Planck.getProperty(`/Engine/Deck${artistSong.deckIndex}/Track/${modelData.n}`)\n"
             "						if (t && t.translator) t.translator.state = true\n"
             "					}\n"
             "				}\n"
             "			}\n"
             "		}\n"
             "	}\n"
             "	Column {\n		id: layout\n"),
            ("			right: parent.right\n			margins: parent.margins\n		}\n\n		spacing: -15\n",
             "			right: scSkipKeys.visible ? scSkipKeys.left : parent.right\n			margins: parent.margins\n		}\n\n		spacing: -15\n"),
        ],
    })


# Only these properties hold display text. Ids such as StateMap names never match.
TEXT_LINE = re.compile(r'^(\s*(?:[\w.]*\.)?(?:text|label|labelText|title|message|messageText|headline|info|display|description|missingContentHint|noContentHint|hint|buttonText|value)\s*:)(.*)$')
# A string alone on its line: stock writes a prompt's long message as `message:\n  "text",` and the
# value of a branch as `;("text")`. Neither has a property name in front, so TEXT_LINE never sees it.
# A `\n` escape may be in it (the folder view's two-line hint).
BARE_LITERAL = re.compile(r'^(\s*(?:;\()?)"((?:[^"\\]|\\n)+)"((?:\))?\s*,?\s*)$')
# Template literals match whole, ${...} included (`Version: ${version}`).
LITERAL = re.compile(r'"([^"\\\n]*)"|`([^`\\\n]*)`')


def load_dict():
    rows = {}
    for line in (HERE / "i18n.tsv").read_text(encoding="utf-8").splitlines():
        if line and not line.startswith("#"):
            en, hans, hant, es = line.split("\t")
            rows[en] = {"zh-Hans": hans, "zh-Hant": hant, "es": es}
    return rows


def encoded_dicts(rows):
    """Inactive languages stay scalar strings, not thousands of traced JS properties."""
    result = {}
    for lang in LANGUAGES:
        d = {}
        for en, t in rows.items():
            to = en if lang == "en" else t[lang]
            for spelling in (en, t["zh-Hans"], t["zh-Hant"], t["es"]):
                d[spelling] = to
        result[lang] = json.dumps(d, ensure_ascii=False, separators=(",", ":"))
    return result


def detect_build_tag(explicit=None, release=False):
    if release or os.environ.get("ENGINEX_RELEASE") == "1":
        return ""
    if explicit is not None:
        return explicit.strip()
    if os.environ.get("ENGINEX_BUILD_TAG"):
        return os.environ["ENGINEX_BUILD_TAG"].strip()
    try:
        sha = subprocess.check_output(
            ["git", "-C", str(HERE), "rev-parse", "--short=7", "HEAD"],
            stderr=subprocess.DEVNULL, text=True,
        ).strip()
    except Exception:
        return ""
    if not sha:
        return ""
    track = os.environ.get("ENGINEX_BUILD_TRACK", "").strip()
    if not track:
        try:
            branch = subprocess.check_output(
                ["git", "-C", str(HERE), "rev-parse", "--abbrev-ref", "HEAD"],
                stderr=subprocess.DEVNULL, text=True,
            ).strip()
        except Exception:
            branch = ""
        if "sandbox" in branch:
            track = "sbx"
        elif "shadow" in branch:
            track = "dev"
        else:
            try:
                log = subprocess.check_output(
                    ["git", "-C", str(HERE), "log", "-n", "30", "--format=%s%n%D", "HEAD"],
                    stderr=subprocess.DEVNULL, text=True,
                )
            except Exception:
                log = ""
            sbx_at = log.find("sandbox-main")
            dev_at = log.find("shadow-grid")
            if sbx_at >= 0 and (dev_at < 0 or sbx_at < dev_at):
                track = "sbx"
            else:
                track = "dev"
    return f"{track} {sha}"


def render_language(text, lang, dicts, build_tag=""):
    return (text.replace("@DICTS@", json.dumps(dicts, ensure_ascii=False))
            .replace("@LANG@", lang)
            .replace("@BUILD_TAG@", json.dumps(build_tag)))


def translated_qml(qrc: Path):
    for f in sorted(qrc.rglob("*.qml")):
        rel = f.relative_to(qrc).as_posix()
        if (rel.startswith(TRANSLATED) or rel in TRANSLATED_FILES) and "/Demo/" not in rel:
            yield f, rel


def compared_strings(qrc: Path):
    """Literals used in comparisons drive logic, so they must stay in English."""
    found = set()
    for f, _ in translated_qml(qrc):
        found |= set(re.findall(r'[=!]==?\s*"([^"\n]+)"', f.read_text(encoding="utf-8", errors="replace")))
    return found


def live_literal(t):
    """A literal that follows scLang at run time. EmbeddedMain's ids are not visible from
    every file, but the engine's Math object is (Qt refuses new properties): EmbeddedMain hangs scI18n on it (see SERVICES_MAIN). Before
    that, or if it never happens, the baked text shows."""
    t = json.dumps(t, ensure_ascii=False)
    return f'(Math.scI18n ? Math.scI18n.t({t}) : {t})'


def translate(text, table, skip, live=False):
    # ListElement values must be constants, so lines inside such a block keep static text.
    in_element = 0
    static = False

    def literal(m):
        s, q = (m.group(1), '"') if m.group(1) is not None else (m.group(2), "`")
        if s not in table or s in skip:
            return m.group(0)
        if live and not static and "${" not in s:
            return live_literal(table[s])
        return f"{q}{table[s]}{q}"
    out = []
    for line in text.split("\n"):
        static = in_element > 0 or "ListElement" in line
        if static:
            in_element = max(0, in_element + line.count("{") - line.count("}"))
        m = TEXT_LINE.match(line)
        if m and "==" not in m.group(2) and "!=" not in m.group(2) and not m.group(2).lstrip().startswith("//"):
            line = m.group(1) + LITERAL.sub(literal, m.group(2))
        else:
            b = BARE_LITERAL.match(line)
            if b and b.group(2) in table and b.group(2) not in skip:
                line = f'{b.group(1)}"{table[b.group(2)]}"{b.group(3)}'
        out.append(line)
    return "\n".join(out)


def copy_icons(out: Path):
    shutil.copytree(HERE / "icons", out)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--qrc", type=Path)
    ap.add_argument("--out", type=Path)
    ap.add_argument("--dev", action="store_true", help="add the eval harness (never ship this)")
    ap.add_argument("--build-tag", default=None, help="override build tag (e.g. 'sbx 085a437')")
    ap.add_argument("--release", action="store_true", help="omit dev/sandbox commit tag from UI")
    ap.add_argument("--print-build-tag", action="store_true", help="print computed build tag and exit")
    ap.add_argument("--splash", type=Path, help="1280x800 start-up screen PNG rendered for this version (release builds)")
    a = ap.parse_args()
    build_tag = detect_build_tag(a.build_tag, a.release)
    if a.print_build_tag:
        print(build_tag)
        return
    if not a.qrc or not a.out:
        ap.error("--qrc and --out are required")
    # Only the official 5.4.0 base: its skin root, and a view 5.3.0 did not have.
    if not (a.qrc / ROOT / "EmbeddedMain.qml").is_file():
        raise SystemExit(f"{a.qrc}: no {ROOT}EmbeddedMain.qml (not an Engine 5.4.0 qrc)")
    if not (a.qrc / "Skins/EngineOS/UI/CompositeControls/Deck/DeckItem/LeadIndicator.qml").is_file():
        raise SystemExit(f"{a.qrc}: no Deck/DeckItem/LeadIndicator.qml (an Engine 5.3.0 or older qrc; EngineX now targets 5.4.0)")
    shutil.rmtree(a.out, ignore_errors=True)
    base = {}
    for rel, change in edits(a.dev).items():
        if isinstance(change, str):
            base[rel] = change
            continue
        text = (a.qrc / rel).read_text(encoding="utf-8")
        if rel == ROOT + "EmbeddedMain.qml":
            verify_boot_ready_loader(text)
        for old, new in change:
            text = patch(text, old, new, rel)
        base[rel] = text
    for rel, kind in shadow_targets(a.qrc).items():
        text = base.get(rel)
        if text is None:
            text = (a.qrc / rel).read_text(encoding="utf-8")
        base[rel] = shadow_layer(text, kind, (a.qrc / "Skins/EngineOS/UI/Controls/ProgressRing.qml").is_file())
    # A qrc path this base does not ship renders as a blank icon.
    for rel, text in base.items():
        for ref in re.findall(r'"qrc:/([^"$%{}+]+\.(?:png|svg|jpg|qml))"', text.replace("%20", " ")):
            if not (a.qrc / ref).is_file():
                raise SystemExit(f"{rel}: qrc:/{ref} is not in {a.qrc}")
    rows = load_dict()
    skip = compared_strings(a.qrc)
    dicts = encoded_dicts(rows)
    for lang in LANGUAGES:
        table = {en: (en if lang == "en" else t[lang]) for en, t in rows.items()}
        files = dict(base)
        for f, rel in translated_qml(a.qrc):
            source = files.get(rel) or f.read_text(encoding="utf-8", errors="strict")
            changed = translate(source, table, skip, live=rel.startswith(ROOT) or rel in TRANSLATED_FILES)
            if changed != source:
                files[rel] = changed
        for rel, text in files.items():
            text = render_language(text, lang, dicts, build_tag)
            target = a.out / lang / rel
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(text, encoding="utf-8")
        # Engine's start-up screen. Only the 1280x800 one: _16x9 is 1366x768 and would stretch.
        splash = a.splash or HERE.parent.parent / "docs/assets/boot-splash-enginex.png"
        if splash.is_file():
            (a.out / lang / ROOT / "img").mkdir(parents=True, exist_ok=True)
            shutil.copyfile(splash, a.out / lang / ROOT / "img/SplashScreen.png")
        print(lang, len(files), "files")
    copy_icons(a.out / "icons")
    with tarfile.open(a.out.with_suffix(".tar.gz"), "w:gz") as t:
        for lang in LANGUAGES:
            t.add(a.out / lang, arcname=f"packs/{lang}")
        t.add(a.out / "icons", arcname="icons")


if __name__ == "__main__":
    main()
