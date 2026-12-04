package webui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// The source's phase meter rides the peer picture: a shadow header turns green
// with its source (the copy is out of Sync, so Engine never aligns it there).
func TestShadowPhaseMeterRidesThePeerPicture(t *testing.T) {
	var d deckState
	if err := json.Unmarshal([]byte(`{"deck":2,"playing":false,"positionMs":1000,"aligned":true,"phaseActive":true,"phaseMeter":true,"phase":0.24}`), &d); err != nil {
		t.Fatal(err)
	}
	if d.Aligned == nil || !*d.Aligned || d.PhaseActive == nil || !*d.PhaseActive || d.PhaseMeter == nil || !*d.PhaseMeter {
		t.Fatalf("phase meter state lost on the way in: %+v", d)
	}
	out, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{`"aligned":true`, `"phaseActive":true`, `"phaseMeter":true`, `"phase":0.24`} {
		if !strings.Contains(string(out), k) {
			t.Fatalf("%s missing on the way out: %s", k, out)
		}
	}
	now := time.Now()
	old := peerDeck{deckState: d, anchorPos: d.PositionMS, anchorAt: now}
	if !samePeerPicture(old, d, now) {
		t.Fatal("an unchanged deck must keep its picture")
	}
	f := false
	for name, change := range map[string]func(*deckState){
		"aligned":     func(n *deckState) { n.Aligned = &f },
		"phaseActive": func(n *deckState) { n.PhaseActive = &f },
		"phaseMeter":  func(n *deckState) { n.PhaseMeter = &f },
		"phase":       func(n *deckState) { p := -0.1; n.Phase = &p },
	} {
		n := d
		change(&n)
		if samePeerPicture(old, n, now) {
			t.Fatalf("a change of %s alone must reach the peer's shadow header", name)
		}
	}
	var legacy deckState
	if err := json.Unmarshal([]byte(`{"deck":2,"playing":false}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Aligned != nil || legacy.PhaseActive != nil || legacy.PhaseMeter != nil {
		t.Fatal("an older sender leaves them unset: the receiver's shadow deck keeps its own meter")
	}
	if b, _ := json.Marshal(legacy); strings.Contains(string(b), "aligned") || strings.Contains(string(b), "phase") {
		t.Fatalf("unset fields must stay off the wire: %s", b)
	}
}

func TestShadowPhaseZeroIsSentOnTheWire(t *testing.T) {
	var d deckState
	if err := json.Unmarshal([]byte(`{"deck":2,"playing":false,"positionMs":1000,"aligned":true,"phaseActive":true,"phaseMeter":true,"phase":0}`), &d); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"phase":0`) {
		t.Fatalf(`aligned sender with phase 0 must put "phase":0 on the wire, got: %s`, out)
	}
}

func TestShadowPhaseAgeMSCarriedThroughPeerPipeline(t *testing.T) {
	sh := newShadowState()
	now := time.Now()
	p := -0.14
	al, ac, pm := false, true, true
	sh.ownAt = now
	sh.own = []deckState{
		{
			Deck: 2, Playing: true, BPM: 132, CurrentBPM: 132,
			At:      now.Add(-180 * time.Millisecond).UnixMilli(),
			Aligned: &al, PhaseActive: &ac, PhaseMeter: &pm, Phase: &p,
		},
		{Deck: 4, Playing: false, At: now.Add(-180 * time.Millisecond).UnixMilli()},
	}
	wire := sh.ownForPeer(now)
	if len(wire) != 2 {
		t.Fatalf("ownForPeer len = %d, want 2", len(wire))
	}
	if wire[0].PhaseAgeMS < 170 || wire[0].PhaseAgeMS > 190 {
		t.Fatalf("ownForPeer PhaseAgeMS = %d, want ~180 ms", wire[0].PhaseAgeMS)
	}
	if wire[1].PhaseAgeMS != 0 {
		t.Fatalf("legacy/no-phase deck must not set PhaseAgeMS, got %d", wire[1].PhaseAgeMS)
	}

	// Receiver records monotonic phaseAt including sender sampleAge + network late/RTT,
	// without triggering spurious peer-picture bumps when only PhaseAgeMS advances.
	rx := newShadowState()
	tRecv := now.Add(20 * time.Millisecond)
	wire[0].Sent = tRecv.UnixMilli()
	wire[0].Seq = 100
	rx.takePeer("192.168.100.2", wire[:1], tRecv)
	ver1 := rx.ver
	pd := rx.peerDecks[2]
	if pd.phaseAt.IsZero() {
		t.Fatal("takePeer must record phaseAt when Phase is present")
	}
	ageAtRecv := tRecv.Sub(pd.phaseAt).Milliseconds()
	if ageAtRecv < 170 || ageAtRecv > 200 {
		t.Fatalf("recorded phaseAt age at receipt = %d ms, want ~180 ms", ageAtRecv)
	}

	// Alive ping with identical phase and carried position but higher PhaseAgeMS must keep samePeerPicture (no ver bump).
	ping := wire[0]
	ping.Seq = 200
	ping.PositionMS += 500
	ping.PhaseAgeMS = 680
	ping.Sent = tRecv.Add(500 * time.Millisecond).UnixMilli()
	rx.takePeer("192.168.100.2", []deckState{ping}, tRecv.Add(500*time.Millisecond))
	if rx.ver != ver1 {
		t.Fatalf("PhaseAgeMS advance alone must not bump shadow ver (%d -> %d)", ver1, rx.ver)
	}

	// Composing for QML 120 ms after receipt reports total age (~300 ms).
	srv := &Server{shadow: rx}
	out, _, _, _ := srv.shadowLegacy("13", tRecv.Add(120*time.Millisecond), false)
	if len(out) != 1 {
		t.Fatalf("shadowLegacy len = %d, want 1", len(out))
	}
	if out[0].PhaseAgeMS < 290 || out[0].PhaseAgeMS > 320 {
		t.Fatalf("shadowLegacy PhaseAgeMS = %d, want ~300 ms", out[0].PhaseAgeMS)
	}
}
