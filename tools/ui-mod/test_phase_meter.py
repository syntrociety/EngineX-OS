#!/usr/bin/env python3
"""Regression tests for smooth, low-lag shadow deck PhaseMeter animation.

Round 1 failed on 48c8c6cd (direct binding to scShadowHeadOf(deckIndex).phase,
stepping at ~1.7 Hz). Round 2 also fails on ac019966 (retrospective interpolation
between 500 ms posts with ~830 ms lag and no tempo-rate drift, no phaseAgeMs
compensation, and no sender phase alignment / off-trend nudge edges) and passes
when shadow decks extrapolate smoothly at the tempo difference via native Qt Quick
animations with pipeline age compensation while local decks stay untouched.
"""

from __future__ import annotations

import importlib.util
import json
import re
import shutil
import subprocess
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
BUILD_PACKS = ROOT / "tools/ui-mod/build_packs.py"

SPEC = importlib.util.spec_from_file_location("ui_mod_build_packs", BUILD_PACKS)
bp = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(bp)

STOCK_PHASE_METER_QML = """import QtQuick 2.0
import QtQml 2.15

import EngineOS.UI.Style 1.0
import Planck 1.0

Item {
    id: phaseMeter
    objectName: "PhaseMeter"
    property int deckIndex
    property int numberOfMarkers: 4

    readonly property PhaseMeterViewControllerInterface controller: PlanckGUI.views.getPhaseMeter(deckIndex - 1)

    property double phase: 0
    Binding {
        target: phaseMeter
        when: visible
        property: "phase"
        value: controller.phaseOffset
        restoreMode: Binding.RestoreNone
    }

    readonly property bool isAligned: controller.isAligned
    readonly property bool isActive: controller.active

    readonly property double negativePhase: phase > 0 ? Math.abs(phase) : 0
    readonly property double positivePhase: phase < 0 ? Math.abs(phase) : 0
}
"""


def patched_phase_meter_qml() -> str:
    bp.ROOT = "Skins/Embedded/"
    text = STOCK_PHASE_METER_QML
    for old, new in bp.edits(False)["Skins/Embedded/Views/MainView/PhaseMeter.qml"]:
        count = text.count(old)
        assert count == 1, f"expected 1 match for {old!r}, got {count}"
        text = text.replace(old, new, 1)
    return text


def extract_qml_function(qml: str, name: str) -> str:
    m = re.search(rf"function\s+{re.escape(name)}\s*\([^)]*\)\s*\{{", qml)
    assert m, f"missing function {name} in patched PhaseMeter.qml"
    start = m.start()
    depth = 0
    for i in range(m.end() - 1, len(qml)):
        ch = qml[i]
        if ch == "{":
            depth += 1
        elif ch == "}":
            depth -= 1
            if depth == 0:
                return qml[start : i + 1]
    raise AssertionError(f"unterminated function {name}")


def extract_service_fn(name: str) -> str:
    m = re.search(rf"(?m)^\tfunction {re.escape(name)}\([^\n]*\) \{{", bp.SERVICES_MAIN)
    assert m, f"missing function {name} in SERVICES_MAIN"
    line_end = bp.SERVICES_MAIN.index("\n", m.start())
    if bp.SERVICES_MAIN[m.start():line_end].rstrip().endswith("}"):
        return bp.SERVICES_MAIN[m.start():line_end]
    end = bp.SERVICES_MAIN.index("\n\t}", m.end()) + 3
    return bp.SERVICES_MAIN[m.start():end]


class ShadowPhaseMeterSmoothTest(unittest.TestCase):
    def test_patch_applies_cleanly_with_stock_local_binding_and_tempo_drift_animation(self):
        qml = patched_phase_meter_qml()
        # Local decks keep direct stock binding without animation, MasterTempo lookup, or per-frame JS.
        self.assertIn("when: visible && !scShadowPhase", qml)
        self.assertIn('property: "phase"', qml)
        self.assertIn("value: controller ? controller.phaseOffset : 0", qml)
        self.assertIn('scShadowPhase && typeof Planck !== "undefined"', qml)
        self.assertIn('Planck.getProperty("/Engine/Master/MasterTempo")', qml)
        # Shadow decks extrapolate smoothly at the tempo difference via native Qt Quick animations.
        self.assertIn("when: visible && scShadowPhase", qml)
        self.assertIn('property: "scPhaseTarget"', qml)
        self.assertIn("id: scPhaseDriftAnim", qml)
        self.assertIn("scComputePhaseRate()", qml)
        self.assertIn("scShadowPhaseAgeOf(deckIndex)", qml)
        self.assertIn("NumberAnimation {", qml)
        self.assertIn("SequentialAnimation {", qml)
        self.assertIn("PropertyAction {", qml)
        self.assertIn("easing.type: Easing.Linear", qml)
        # No per-frame JS timer or FrameAnimation added.
        self.assertNotIn("Timer {", qml)
        self.assertNotIn("FrameAnimation", qml)
        self.assertNotIn("beforeSynchronizing", qml)
        # Clean hooks on target, tempo-rate, and view/mode/deck transitions.
        for hook in (
            'onScPhaseTargetChanged: scSyncPhase("target")',
            'onScPhaseRateChanged: scSyncPhase("rate")',
            'onScShadowPhaseChanged: scSyncPhase("snap")',
            'onIsActiveChanged: scSyncPhase("snap")',
            'onIsAlignedChanged: if (isAligned && Math.abs(scComputePhaseRate()) < 0.005) scSyncPhase("snap")',
            'onVisibleChanged: scSyncPhase("snap")',
            'onDeckIndexChanged: scSyncPhase("snap")',
            'Component.onCompleted: scSyncPhase("snap")',
        ):
            self.assertIn(hook, qml)
        # Steady heartbeat stays at 500 ms (no extra steady-state HTTP requests).
        self.assertIn("now - scShadowPostAt >= 500", bp.SERVICES_MAIN)
        self.assertIn("scShadowPhaseAgeOf", bp.SERVICES_MAIN)

    @unittest.skipUnless(shutil.which("node"), "node required for behavioral QML JS test")
    def test_tempo_difference_drift_extrapolation_and_phase_age_removes_heartbeat_lag(self):
        qml = patched_phase_meter_qml()
        fns = "\n".join(
            extract_qml_function(qml, fn)
            for fn in (
                "scWrapPhase",
                "scShadowPhaseVal",
                "scComputePhaseRate",
                "scStopPhaseAnims",
                "scStartDrift",
                "scSyncPhase",
            )
        )

        harness = r"""
const assert = require("assert");
let now = 10000;
Date.now = () => now;

let visible = true;
let isActive = true;
let isAligned = false;
let deckIndex = 2;
let phase = 0;
let scPhaseTarget = 0;
let scDriftRate = 0;
let scDriftEndAt = 0;
let scPhasePrimed = false;
let masterBpm = 128;
let phaseAges = { 2: 0, 4: 0 };
let heads = { 2: { phase: 0.16, phaseBpm: 132, phaseRun: true } };
const scMasterTempo = { translator: { get unnormalized() { return masterBpm; } } };
const root = {
    scShadowHeadOf: d => heads[d] || {},
    scShadowPhaseAgeOf: d => phaseAges[d] || 0,
};
Object.defineProperty(globalThis, "scShadowPhase", {
    get() { return typeof root.scShadowHeadOf(deckIndex).phase === "number"; },
});

// Faithful linear simulator of the native C++ Qt Quick animations (zero JS per frame in QML).
const scPhaseAnim = {
    running: false, from: 0, to: 0, duration: 0, startAt: 0, starts: 0,
    start() { this.running = true; this.startAt = now; this.starts++; },
    stop() { this.running = false; },
    sample(t) {
        if (!this.running) return;
        const e = Math.max(0, t - this.startAt);
        if (this.duration <= 0 || e >= this.duration) { phase = this.to; this.running = false; return; }
        phase = this.from + (this.to - this.from) * (e / this.duration);
    },
};
const scWrap1 = { from: 0, to: 0, duration: 0 };
const scWrapJump = { value: 0 };
const scWrap2 = { from: 0, to: 0, duration: 0 };
const scPhaseWrapAnim = {
    running: false, startAt: 0, starts: 0,
    start() { this.running = true; this.startAt = now; this.starts++; },
    stop() { this.running = false; },
    sample(t) {
        if (!this.running) return;
        const e = Math.max(0, t - this.startAt);
        if (e < scWrap1.duration) { phase = scWrap1.from + (scWrap1.to - scWrap1.from) * (e / scWrap1.duration); return; }
        const e2 = e - scWrap1.duration;
        if (scWrap2.duration <= 0 || e2 >= scWrap2.duration) { phase = scWrap2.to; this.running = false; return; }
        phase = scWrap2.from + (scWrap2.to - scWrap2.from) * (e2 / scWrap2.duration);
    },
};
const scDriftBlend1 = { from: 0, to: 0, duration: 0 };
const scDriftBlendJump = { value: 0 };
const scDriftBlend2 = { from: 0, to: 0, duration: 0 };
const scDriftLeg1 = { from: 0, to: 0, duration: 0 };
const scDriftWrapJump = { value: 0 };
const scDriftCycle = { from: 0, to: 0, duration: 0 };
const scDriftCycleJump = { value: 0 };
const scDriftLoop = { loops: 1 };
const scPhaseDriftAnim = {
    running: false, startAt: 0, starts: 0,
    start() { this.running = true; this.startAt = now; this.starts++; },
    stop() { this.running = false; },
    sample(t) {
        if (!this.running) return;
        let e = Math.max(0, t - this.startAt);
        const segs = [
            { kind: "num", a: scDriftBlend1 },
            { kind: "act", v: scDriftBlendJump.value },
            { kind: "num", a: scDriftBlend2 },
            { kind: "num", a: scDriftLeg1 },
            { kind: "act", v: scDriftWrapJump.value },
        ];
        for (let k = 0; k < scDriftLoop.loops; k++) {
            segs.push({ kind: "num", a: scDriftCycle });
            segs.push({ kind: "act", v: scDriftCycleJump.value });
        }
        for (const s of segs) {
            if (s.kind === "act") { phase = s.v; continue; }
            const d = s.a.duration;
            if (d <= 0) { phase = s.a.to; continue; }
            if (e < d) { phase = s.a.from + (s.a.to - s.a.from) * (e / d); return; }
            phase = s.a.to;
            e -= d;
        }
        this.running = false;
    },
};
function advance(ms) {
    now += ms;
    scPhaseAnim.sample(now);
    scPhaseWrapAnim.sample(now);
    scPhaseDriftAnim.sample(now);
}

__FNS__

// 1. Steady 128 LEAD vs 132 shadow over 18 s with 560 ms heartbeats, 1/50 wire quantization,
//    and 200 ms pipeline age: crosses both 0 (transient isAligned=true) and -0.5 -> +0.5 wrap.
const trueRate = (128 - 132) / 60; // -0.06667 beats/s
let truePhase = 0.20;
const startT = now;
function srcPhaseAt(t) { return scWrapPhase(truePhase + trueRate * ((t - startT) / 1000)); }
const pipeAgeMs = 200;
heads[2] = { phase: Math.round(srcPhaseAt(now - pipeAgeMs) * 50) / 50, phaseBpm: 132, phaseRun: true };
phaseAges[2] = pipeAgeMs;
scPhaseTarget = heads[2].phase;
scSyncPhase("snap");
assert.strictEqual(scPhaseDriftAnim.running, true, "snap immediately starts tempo-difference drift");
assert(Math.abs(scWrapPhase(phase - srcPhaseAt(now))) <= 0.011, "initial age compensation removes 200 ms pipeline lag");

let nextPost = now + 560;
let wraps = 0, badCenterCrossings = 0, prevP = phase;
const absLagsMs = [];
for (let step = 0; step < 360; step++) { // 18 s at 50 ms steps
    advance(50);
    const pSrc = srcPhaseAt(now);
    const rawDp = phase - prevP;
    if (Math.abs(rawDp) > 0.5) wraps++;
    else if (Math.abs(rawDp) > 0.25 && prevP * phase < 0) badCenterCrossings++;
    prevP = phase;
    const err = scWrapPhase(pSrc - phase);
    absLagsMs.push(Math.abs(err / trueRate) * 1000);
    if (now >= nextPost) {
        nextPost += 560;
        const sampled = srcPhaseAt(now - pipeAgeMs);
        const transientAligned = Math.abs(sampled) < 0.007;
        isAligned = transientAligned;
        const wire = transientAligned ? 0 : Math.round(sampled * 50) / 50;
        heads[2] = { phase: wire, phaseBpm: 132, phaseRun: true };
        phaseAges[2] = pipeAgeMs;
        if (wire !== scPhaseTarget) {
            scPhaseTarget = wire;
            scSyncPhase("target");
        }
    }
}
absLagsMs.sort((a, b) => a - b);
const medLagMs = absLagsMs[Math.floor(absLagsMs.length / 2)];
const p95LagMs = absLagsMs[Math.floor(absLagsMs.length * 0.95)];
assert(wraps >= 1, "crossed +/-0.5 wrap cleanly during 18 s drift");
assert.strictEqual(badCenterCrossings, 0, "never crossed centre 0 backwards on wrap");
assert(medLagMs < 150, `median lag ${medLagMs.toFixed(1)} ms must be < 150 ms`);
assert(p95LagMs < 200, `p95 lag ${p95LagMs.toFixed(1)} ms must stay bounded across zero crossing`);
assert(scPhaseDriftAnim.starts <= 6, `onTrack deadband should avoid restarting every heartbeat (got ${scPhaseDriftAnim.starts} starts)`);

// 2. Local LEAD tempo change immediately updates drift velocity from current live phase without jumping back.
isAligned = false;
const liveBefore = phase;
masterBpm = 136; // now LEAD (136) > shadow (132): positive rate +4/60
scSyncPhase("rate");
assert.strictEqual(phase, liveBefore, "rate update never jumps back to stale target");
assert(scDriftRate > 0.06 && scDriftRate < 0.07, "drift velocity flipped to +(136-132)/60");
advance(300);
assert(scWrapPhase(phase - liveBefore) > 0.015, "needle immediately reversed drift direction");

// 3. +4% pitch change on shadow deck (128 LEAD vs 137.28 shadow -> -0.15467 beats/s).
masterBpm = 128;
heads[2] = { phase: -0.44, phaseBpm: 137.28, phaseRun: true };
phaseAges[2] = 40;
scPhaseTarget = -0.44;
scSyncPhase("target");
assert(Math.abs(scDriftRate - (128 - 137.28) / 60) < 1e-6);
advance(500); // crosses -0.5 -> +0.5 cleanly
assert(phase > 0.40 && phase <= 0.50, `expected wrap to +0.40..+0.50, got ${phase}`);

// 4. Sync ON at matched tempo (128 vs 128) stops drift and snaps to 0.
isAligned = true;
heads[2] = { phase: 0, phaseBpm: 128, phaseRun: true };
phaseAges[2] = 0;
scPhaseTarget = 0;
scSyncPhase("snap");
assert.strictEqual(phase, 0);
assert.strictEqual(scPhaseDriftAnim.running, false);
assert.strictEqual(scPhaseAnim.running, false);

// 5. Nudge at matched tempo (128 vs 128, Sync OFF) moves crisply over 100 ms to ahead (negative) side.
isAligned = false;
heads[2] = { phase: -0.08, phaseBpm: 128, phaseRun: true };
scPhaseTarget = -0.08;
scSyncPhase("target");
assert.strictEqual(scPhaseDriftAnim.running, false);
assert.strictEqual(scPhaseAnim.running, true);
assert.strictEqual(scPhaseAnim.duration, 100);
assert.strictEqual(scPhaseAnim.to, -0.08);
advance(100);
assert.strictEqual(phase, -0.08);

// 6. Paused/scratching source (phaseRun: false) yields zero drift rate.
heads[2] = { phase: -0.08, phaseBpm: 132, phaseRun: false };
assert.strictEqual(scComputePhaseRate(), 0);

// 7. Local deck isolation: leaving shadow mode stops animations and preserves local phase.
phase = 0.27;
heads[2] = {};
scSyncPhase("snap");
assert.strictEqual(scPhaseDriftAnim.running, false);
assert.strictEqual(scPhaseAnim.running, false);
assert.strictEqual(scPhaseWrapAnim.running, false);
assert.strictEqual(phase, 0.27);

console.log(JSON.stringify({ ok: true, medLagMs: Math.round(medLagMs * 10) / 10, p95LagMs: Math.round(p95LagMs * 10) / 10, starts: scPhaseDriftAnim.starts }));
"""
        script = harness.replace("__FNS__", fns)
        res = subprocess.run(["node", "-e", script], capture_output=True, text=True)
        self.assertEqual(res.returncode, 0, f"node failed:\n{res.stderr}\n{res.stdout}")
        data = json.loads(res.stdout)
        self.assertTrue(data["ok"])

    @unittest.skipUnless(shutil.which("node"), "node required for sender tick JS test")
    def test_sender_phase_edges_post_nudges_and_alignment_without_extra_steady_posts(self):
        fns = "\n".join(
            extract_service_fn(name)
            for name in (
                "scPhaseMeterOf",
                "scWaveformPositionOf",
                "scShadowProperties",
                "scShadowTick",
                "scShadowPost",
                "scLayerPath",
            )
        )
        harness = r"""
const assert = require("assert");
let now = 10000;
Date.now = () => now;
const root = globalThis;
const props = {};
const mk = (overrides = {}) => Object.assign({ state: false, value: 0, unnormalized: 0, string: "", index: 0 }, overrides);
function scTr(path) { return props[path] || (props[path] = mk()); }
const Planck = { getProperty: path => ({ translator: scTr(path) }) };
const pm = { enabled: true, active: true, isAligned: false, phaseOffset: 0.20 };
const PlanckGUI = { views: { getPhaseMeter: d => (d === 1 ? pm : null) } };

var scFourDeckRole = "24", scConsoleLine = false, scConsoleAsked = false, scShareLive = false, scShareAsked = false;
var scShadowDisplayOnly = false, scPlayer = true, scShadowDebug = false, scShadowLead = 0, scShadowActiveDeck = 0;
var scShadowMineRole = "", scShadowMine = [], scShadowOwn = [], scShadowSent = [], scShadowPrev = {}, scShadowSampleSpare = {};
var scShadowDeckProperties = {}, scShadowCueCache = {}, scShadowTextAt = {}, scShadowAt = {}, scShadowPhaseMeters = {};
var scShadowPostRequest = null, scShadowPostAt = 0, scShadowFullAt = 0, scShadowPollAt = now, scShadowLinkAt = now, scShadowLinkId = "L1";
var scShadowPostPending = false, scShadowPostFull = true, scShadowBusyAt = 0, scShadowRoleDirty = true, scShadowEmptyObject = {};
var scShadowTickTimer = { interval: 40 };
var scShadowWake = () => {};
var scShadowPoll = () => {};
var scShadowLine = () => {};
var scShadowLandingTick = () => {};
var scShadowDbgFlush = () => {};
var scShadowMasterBack = () => {};
var scMasterPresses = () => 0;
var scOwnPlayer = 2, scOwnService = () => "", scShareSession = 0;

let fullPosts = 0, alivePosts = 0;
const postTimes = [];
class XMLHttpRequest {
    constructor() { this.readyState = 0; this.status = 200; }
    open(method, url) { this.url = url; this.readyState = 1; }
    send(body) {
        if (this.url.includes("/decks/alive")) alivePosts++;
        else { fullPosts++; postTimes.push({ t: now, body: JSON.parse(body) }); }
        this.readyState = 4;
    }
    abort() { this.readyState = 0; }
}

__FNS__

// Deck 2 playing at 132 BPM while MasterTempo is 128 BPM (rate = -4/60 = -0.06667 beats/s).
scTr("/Engine/Master/MasterTempo").unnormalized = 128;
scTr("/Engine/Deck2/Track/SongLoaded").state = true;
scTr("/Engine/Deck2/Track/SampleRate").value = 48000;
scTr("/Engine/Deck2/OriginalBPM").unnormalized = 132;
scTr("/Engine/Deck2/CurrentBPM").unnormalized = 132;
scTr("/Engine/Deck2/SpeedState").string = "+0.00%";
scTr("/Engine/Deck2/SpeedRange").string = "8";
scTr("/Engine/Deck2/PlayState").state = true;
scTr("/Engine/Deck2/Track/TrackNetworkPath").string = "net://peer/track-b.wav";
scTr("/Engine/Deck2/SyncMode").string = "Off";
let posSamples = 48000 * 10;
scTr("/Engine/Deck2/Track/TrackPosition").unnormalized = posSamples;

// Prime initial post and let busy window settle to steady 80 ms interval.
scShadowTick();
const rate = (128 - 132) / 60;
for (let i = 0; i < 65; i++) {
    const dt = scShadowTickTimer.interval;
    now += dt;
    posSamples += dt * 48;
    scTr("/Engine/Deck2/Track/TrackPosition").unnormalized = posSamples;
    pm.phaseOffset = (pm.phaseOffset + rate * dt / 1000);
    if (pm.phaseOffset < -0.5) pm.phaseOffset += 1;
    scShadowTick();
}
assert.strictEqual(scShadowTickTimer.interval, 80, "steady playback stays at 80 ms tick interval");

// 1. Over 3.2 s of steady tempo drift, sender must post ONLY on ~500 ms heartbeats (<= 7 posts, no extra requests).
const steadyStartFull = fullPosts, steadyStartAlive = alivePosts;
for (let i = 0; i < 40; i++) {
    const dt = scShadowTickTimer.interval;
    now += dt;
    posSamples += dt * 48;
    scTr("/Engine/Deck2/Track/TrackPosition").unnormalized = posSamples;
    pm.phaseOffset += rate * dt / 1000;
    if (pm.phaseOffset < -0.5) pm.phaseOffset += 1;
    scShadowTick();
}
const steadyPosts = (fullPosts - steadyStartFull) + (alivePosts - steadyStartAlive);
assert(steadyPosts <= 7, `steady drift must stay on ~500 ms heartbeat (got ${steadyPosts} posts in 3.2 s)`);
assert.strictEqual(scShadowTickTimer.interval, 80, "steady drift must not wake 40 ms busy loop");

// 2. Small off-trend jog nudge (-0.04 beats, < 15 ms lineMs threshold) posts within <= 160 ms, not 500 ms.
// Advance right after a heartbeat so a 500 ms-only sender would wait ~420 ms more.
while (now - scShadowPostAt >= 160) {
    now += 80; posSamples += 80 * 48;
    scTr("/Engine/Deck2/Track/TrackPosition").unnormalized = posSamples;
    pm.phaseOffset += rate * 80 / 1000;
    scShadowTick();
}
const beforeNudgePosts = fullPosts;
const nudgeStart = now;
now += 80; posSamples += 80 * 48;
scTr("/Engine/Deck2/Track/TrackPosition").unnormalized = posSamples;
pm.phaseOffset -= 0.04; // off-trend nudge without >15 ms lineMs jump
scShadowTick();
if (fullPosts === beforeNudgePosts) {
    now += 80; posSamples += 80 * 48;
    scTr("/Engine/Deck2/Track/TrackPosition").unnormalized = posSamples;
    scShadowTick();
}
assert.strictEqual(fullPosts, beforeNudgePosts + 1, "off-trend jog nudge must post immediately");
assert(now - nudgeStart <= 160, `nudge posted in ${now - nudgeStart} ms (must be <= 160 ms)`);

// 3. Alignment flip (isAligned false -> true) posts on the very next tick without waiting 500 ms.
const beforeAlignPosts = fullPosts;
const alignStart = now;
now += scShadowTickTimer.interval; posSamples += scShadowTickTimer.interval * 48;
scTr("/Engine/Deck2/Track/TrackPosition").unnormalized = posSamples;
pm.isAligned = true;
pm.phaseOffset = 0;
scShadowTick();
assert.strictEqual(fullPosts, beforeAlignPosts + 1, "alignment flip must post immediately");
assert(now - alignStart <= 80, `alignment flip posted in ${now - alignStart} ms`);

console.log(JSON.stringify({ ok: true, steadyPosts }));
"""
        script = harness.replace("__FNS__", fns)
        res = subprocess.run(["node", "-e", script], capture_output=True, text=True)
        self.assertEqual(res.returncode, 0, f"node failed:\n{res.stderr}\n{res.stdout}")
        self.assertTrue(json.loads(res.stdout)["ok"])


if __name__ == "__main__":
    unittest.main()
