package webui

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/bridge"
)

// The on-demand flight in buildOnDemandEntry used to stay registered after its last waiter cancelled it, until the
// build goroutine ended. A load of the same track right after another deck's cancelled poll joined the dead flight and
// failed with context.Canceled (503, then the stock path for that load).
func TestOnDemandFlightLastWaiterCancelLetsNextLoadBuild(t *testing.T) {
	shadowBeaconOn = false
	defer func() { shadowBeaconOn = true }()
	mediaRoot := t.TempDir()
	oldMedia := shadowMediaRoot
	shadowMediaRoot = mediaRoot
	defer func() { shadowMediaRoot = oldMedia }()

	stick, relPath, libUUID, tr := makeOnDemandStickFixture(t, mediaRoot, "ONDE_CANCEL")
	s := New(Config{
		UIDir:                 t.TempDir(),
		StateDir:              t.TempDir(),
		MediaRoot:             mediaRoot,
		RekordboxOnDemandSock: "-",
	}, nil)
	defer s.Close()

	req := bridge.OnDemandRequest{Mount: stick, UUID: libUUID, EnginePath: "../" + relPath, EngineID: tr.EngineID, EngineBPM: 120}
	b := s.rbOnDemandBuilder()
	id, _, _, err := s.resolveOnDemandIdentityWithImportKey(context.Background(), b, req, false, 0)
	if err != nil {
		t.Fatalf("resolve identity: %v", err)
	}

	// A flight for this track that is slow to unwind: it ends only when `release` is closed, as a build stuck in
	// file I/O would. This mirrors the goroutine in buildOnDemandEntry.
	buildCtx, cancelBuild := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelBuild()
	dead := &rbOnDemandFlight{
		done:     make(chan struct{}),
		cancel:   cancelBuild,
		waiters:  1,
		trackKey: onDemandCacheKey(id.mount, "../"+id.trackRel),
	}
	s.rbOnDemandCacheMu.Lock()
	if s.rbOnDemandFlights == nil {
		s.rbOnDemandFlights = map[onDemandVerifiedID]*rbOnDemandFlight{}
	}
	s.rbOnDemandFlights[id] = dead
	s.rbOnDemandCacheMu.Unlock()
	release := make(chan struct{})
	go func() {
		<-buildCtx.Done()
		<-release
		s.rbOnDemandCacheMu.Lock()
		dead.err = buildCtx.Err()
		if s.rbOnDemandFlights[id] == dead {
			delete(s.rbOnDemandFlights, id)
		}
		s.rbOnDemandCacheMu.Unlock()
		close(dead.done)
	}()

	// The only waiter (the other deck's poll) gives up.
	pollCtx, pollCancel := context.WithCancel(context.Background())
	pollCancel()
	if _, err := s.waitOnDemandFlight(pollCtx, dead); !errors.Is(err, context.Canceled) {
		close(release)
		t.Fatalf("poll err=%v, want context.Canceled", err)
	}
	if buildCtx.Err() == nil {
		t.Error("the last waiter leaving did not cancel the build")
	}
	s.rbOnDemandCacheMu.Lock()
	registered := len(s.rbOnDemandFlights)
	s.rbOnDemandCacheMu.Unlock()
	if registered != 0 {
		t.Errorf("flights after the last waiter left = %d, want 0 (cancelled build still registered)", registered)
	}

	// The load for the same track right after it must build for itself and succeed.
	type result struct {
		e   *rbOnDemandCacheEntry
		err error
	}
	next := make(chan result, 1)
	go func() {
		e, err := s.buildOnDemandEntry(context.Background(), req, false)
		next <- result{e, err}
	}()
	var r result
	select {
	case r = <-next:
	case <-time.After(3 * time.Second):
		close(release) // unblock the dead flight so a regression fails with its error instead of hanging
		r = <-next
		t.Fatalf("load joined the cancelled flight: err=%v", r.err)
	}
	close(release)
	if r.err != nil || r.e == nil || r.e.res == nil || len(r.e.res.RBXA1) == 0 {
		t.Fatalf("load right after a cancelled poll: entry=%v err=%v", r.e, r.err)
	}
	if got := s.rbOnDemandBuildCount.Load(); got != 1 {
		t.Fatalf("builds = %d, want 1 (the load's own)", got)
	}
}

// Neighbour: one waiter leaving a flight that others still wait on keeps it registered and running.
func TestOnDemandFlightOneWaiterLeavingKeepsItRunning(t *testing.T) {
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir(), MediaRoot: t.TempDir(), RekordboxOnDemandSock: "-"}, nil)
	defer s.Close()
	id := onDemandVerifiedID{mount: "/media/x", trackRel: "a.mp3"}
	buildCtx, cancelBuild := context.WithCancel(context.Background())
	defer cancelBuild()
	f := &rbOnDemandFlight{done: make(chan struct{}), cancel: cancelBuild, waiters: 2}
	s.rbOnDemandCacheMu.Lock()
	s.rbOnDemandFlights = map[onDemandVerifiedID]*rbOnDemandFlight{id: f}
	s.rbOnDemandCacheMu.Unlock()

	leaver, leave := context.WithCancel(context.Background())
	leave()
	if _, err := s.waitOnDemandFlight(leaver, f); !errors.Is(err, context.Canceled) {
		t.Fatalf("leaving waiter err=%v, want context.Canceled", err)
	}
	s.rbOnDemandCacheMu.Lock()
	still, waiters := s.rbOnDemandFlights[id] == f, f.waiters
	s.rbOnDemandCacheMu.Unlock()
	if !still || waiters != 1 || buildCtx.Err() != nil {
		t.Fatalf("after one of two waiters left: registered=%v waiters=%d cancelled=%v, want true 1 false", still, waiters, buildCtx.Err() != nil)
	}

	want := &bridge.OnDemandResult{RBXA1: []byte{1}}
	got := make(chan *bridge.OnDemandResult, 1)
	go func() {
		res, err := s.waitOnDemandFlight(context.Background(), f)
		if err != nil {
			t.Errorf("remaining waiter err=%v", err)
		}
		got <- res
	}()
	time.Sleep(20 * time.Millisecond)
	f.res = want
	close(f.done)
	select {
	case res := <-got:
		if res != want {
			t.Fatalf("remaining waiter got %v, want the flight's result", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("remaining waiter did not get the flight's result")
	}
}
