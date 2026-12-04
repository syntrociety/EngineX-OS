package bridge

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
)

// A shared snapshot lookup whose last waiter gave up must leave the flight map at once. Before the fix the
// cancelled lookup stayed registered until its goroutine unwound, so the next caller for the same mount joined it
// and received context.Canceled: a track load right after another deck gave up on a poll failed with 503.

type sharedMetaProbe struct {
	mu      sync.Mutex
	flights map[pinnedMountKey]*metaCall[int]
	key     pinnedMountKey
}

func newSharedMetaProbe() *sharedMetaProbe {
	return &sharedMetaProbe{
		flights: map[pinnedMountKey]*metaCall[int]{},
		key:     pinnedMountKey{mount: "/media/probe", dev: 1, mntID: 2, ino: 3},
	}
}

func (p *sharedMetaProbe) run(ctx context.Context, fn func(context.Context) (int, error)) (int, error) {
	return runSharedMeta(ctx, &p.mu, p.flights, p.key, fn)
}

func (p *sharedMetaProbe) flightCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.flights)
}

func (p *sharedMetaProbe) waiters() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c := p.flights[p.key]; c != nil {
		return c.waiters
	}
	return 0
}

func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// slowUnwind returns a lookup that notices its cancellation at once but needs `release` before it returns, which
// is the window in which the next caller used to join the dead lookup.
func slowUnwind(entered chan<- struct{}, release <-chan struct{}) func(context.Context) (int, error) {
	return func(ctx context.Context) (int, error) {
		entered <- struct{}{}
		<-ctx.Done()
		<-release
		return 0, ctx.Err()
	}
}

func TestRunSharedMetaLastWaiterCancelLeavesFlightMap(t *testing.T) {
	p := newSharedMetaProbe()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := p.run(ctx, slowUnwind(entered, release))
		errCh <- err
	}()
	recv(t, entered, "lookup to start")
	cancel()
	if err := recv(t, errCh, "caller to return"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller err=%v, want context.Canceled", err)
	}
	// The lookup is still unwinding (release is open), but nobody waits for it any more.
	if n := p.flightCount(); n != 0 {
		t.Fatalf("flights after the last waiter left = %d, want 0 (cancelled lookup still registered)", n)
	}

	// The next caller must run its own lookup and get a real result, not the dead lookup's context.Canceled.
	type result struct {
		v   int
		err error
	}
	next := make(chan result, 1)
	go func() {
		v, err := p.run(context.Background(), func(context.Context) (int, error) { return 42, nil })
		next <- result{v, err}
	}()
	var r result
	select {
	case r = <-next:
	case <-time.After(2 * time.Second):
		close(release) // unblock the old lookup so a regression fails with its error instead of hanging
		r = <-next
		t.Fatalf("next caller joined the cancelled lookup: v=%d err=%v", r.v, r.err)
	}
	close(release)
	if r.err != nil || r.v != 42 {
		t.Fatalf("next caller after a cancelled lookup: v=%d err=%v, want 42 <nil>", r.v, r.err)
	}
	waitFor(t, "flight map to empty", func() bool { return p.flightCount() == 0 })
}

// The same holds when the last waiter is one that joined an existing lookup (the first select branch).
func TestRunSharedMetaLastJoinedWaiterCancelLeavesFlightMap(t *testing.T) {
	p := newSharedMetaProbe()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	errs := make(chan error, 2)
	go func() {
		_, err := p.run(ctx1, slowUnwind(entered, release))
		errs <- err
	}()
	recv(t, entered, "lookup to start")
	go func() {
		_, err := p.run(ctx2, func(context.Context) (int, error) { t.Error("joiner must not start a lookup"); return 0, nil })
		errs <- err
	}()
	waitFor(t, "second caller to join", func() bool { return p.waiters() == 2 })
	cancel1()
	if err := recv(t, errs, "caller to return"); !errors.Is(err, context.Canceled) {
		t.Fatalf("first cancelled caller err=%v", err)
	}
	if n := p.flightCount(); n != 1 {
		t.Fatalf("flights while one waiter remains = %d, want 1", n)
	}
	cancel2()
	if err := recv(t, errs, "caller to return"); !errors.Is(err, context.Canceled) {
		t.Fatalf("joined caller err=%v, want context.Canceled", err)
	}
	if n := p.flightCount(); n != 0 {
		t.Fatalf("flights after the last joined waiter left = %d, want 0", n)
	}
	v, err := p.run(context.Background(), func(context.Context) (int, error) { return 7, nil })
	close(release)
	if err != nil || v != 7 {
		t.Fatalf("next caller: v=%d err=%v, want 7 <nil>", v, err)
	}
	waitFor(t, "flight map to empty", func() bool { return p.flightCount() == 0 })
}

// Neighbour: the old lookup finishing late must not remove the flight that replaced it.
func TestRunSharedMetaLateFinishDoesNotEvictReplacement(t *testing.T) {
	p := newSharedMetaProbe()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := p.run(ctx, slowUnwind(entered, release))
		errCh <- err
	}()
	recv(t, entered, "lookup to start")
	cancel()
	recv(t, errCh, "caller to return")

	var lookups atomic.Int32
	replEntered := make(chan struct{})
	replRelease := make(chan struct{})
	repl := func(context.Context) (int, error) {
		lookups.Add(1)
		close(replEntered)
		<-replRelease
		return 11, nil
	}
	type result struct {
		v   int
		err error
	}
	res := make(chan result, 2)
	go func() {
		v, err := p.run(context.Background(), repl)
		res <- result{v, err}
	}()
	recv(t, replEntered, "replacement lookup to start")
	// The old lookup unwinds now; the replacement is still running and must stay registered.
	close(release)
	time.Sleep(20 * time.Millisecond)
	if n := p.flightCount(); n != 1 {
		t.Fatalf("flights after the old lookup ended = %d, want 1 (replacement evicted)", n)
	}
	go func() {
		v, err := p.run(context.Background(), func(context.Context) (int, error) { t.Error("third caller must join the replacement"); return 0, nil })
		res <- result{v, err}
	}()
	waitFor(t, "third caller to join the replacement", func() bool { return p.waiters() == 2 })
	close(replRelease)
	for i := 0; i < 2; i++ {
		if r := recv(t, res, "caller result"); r.err != nil || r.v != 11 {
			t.Fatalf("caller %d: v=%d err=%v, want 11 <nil>", i, r.v, r.err)
		}
	}
	if lookups.Load() != 1 {
		t.Fatalf("replacement lookups = %d, want 1", lookups.Load())
	}
}

// Neighbour: concurrent callers still share one lookup, and one caller leaving does not cancel the others.
func TestRunSharedMetaSharesOneLookupAndSurvivesOneCancel(t *testing.T) {
	p := newSharedMetaProbe()
	const callers = 6
	var lookups atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var sawCancel atomic.Bool
	fn := func(ctx context.Context) (int, error) {
		lookups.Add(1)
		entered <- struct{}{}
		select {
		case <-release:
			return 5, nil
		case <-ctx.Done():
			sawCancel.Store(true)
			return 0, ctx.Err()
		}
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	type result struct {
		v   int
		err error
	}
	res := make(chan result, callers)
	cancelled := make(chan error, 1)
	go func() {
		_, err := p.run(cancelCtx, fn)
		cancelled <- err
	}()
	recv(t, entered, "lookup to start")
	for i := 0; i < callers-1; i++ {
		go func() {
			v, err := p.run(context.Background(), func(context.Context) (int, error) { t.Error("joiner must not start a lookup"); return 0, nil })
			res <- result{v, err}
		}()
	}
	waitFor(t, "all callers to join", func() bool { return p.waiters() == callers })
	cancel()
	if err := recv(t, cancelled, "caller to return"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller err=%v", err)
	}
	if p.waiters() != callers-1 {
		t.Fatalf("waiters after one cancel = %d, want %d", p.waiters(), callers-1)
	}
	close(release)
	for i := 0; i < callers-1; i++ {
		if r := recv(t, res, "caller result"); r.err != nil || r.v != 5 {
			t.Fatalf("remaining caller: v=%d err=%v, want 5 <nil>", r.v, r.err)
		}
	}
	if lookups.Load() != 1 {
		t.Fatalf("lookups = %d, want 1", lookups.Load())
	}
	if sawCancel.Load() {
		t.Fatal("one caller leaving cancelled the shared lookup")
	}
	waitFor(t, "flight map to empty", func() bool { return p.flightCount() == 0 })
}

// Neighbour: cancelling every waiter, repeatedly, leaves no goroutine and no flight behind.
func TestRunSharedMetaCancelLeavesNoGoroutine(t *testing.T) {
	p := newSharedMetaProbe()
	base := runtime.NumGoroutine()
	for i := 0; i < 50; i++ {
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = p.run(ctx, slowUnwind(entered, release))
		}()
		recv(t, entered, "lookup to start")
		cancel()
		recv(t, done, "caller to return")
		close(release)
	}
	waitFor(t, "lookup goroutines to finish", func() bool { return runtime.NumGoroutine() <= base })
	if n := p.flightCount(); n != 0 {
		t.Fatalf("flights left behind = %d, want 0", n)
	}
}

// End to end through Build: the other deck's poll gives up in the snapshot lookup, and a load of another track on
// the same mount right after it must still succeed.
func TestOnDemandBuildAfterCancelledSnapshotLookupSucceeds(t *testing.T) {
	ctx := context.Background()
	stick := t.TempDir()
	testfixture.LargeExport(t, stick, 2)
	if _, err := ConvertAtMount(ctx, stick, MountOptions{OnDemand: true}); err != nil {
		t.Fatal(err)
	}
	snap, err := rbstate.Load(filepath.Join(stick, "Engine Library", "Database2"))
	if err != nil {
		t.Fatal(err)
	}
	var tr, tr2 *rbstate.Track
	for _, c := range snap.Tracks {
		switch c.EngineID {
		case 1:
			tr = c
		case 2:
			tr2 = c
		}
	}
	if tr == nil || tr2 == nil {
		t.Fatal("missing tracks 1 and 2")
	}

	var snapLookups atomic.Int32
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	oldHook := onDemandBuildHook
	onDemandBuildHook = func(hctx context.Context, stage, _ string) error {
		if stage != "snapshot" || snapLookups.Add(1) != 1 {
			return nil
		}
		entered <- struct{}{}
		<-hctx.Done()
		<-release // the cancelled lookup takes its time to unwind
		return hctx.Err()
	}
	t.Cleanup(func() { onDemandBuildHook = oldHook })

	b := NewOnDemandBuilder()
	// The poll asks for track 1; the load right after asks for track 2 on the same mount, so the two share the
	// snapshot lookup but not the per-track flight in Build.
	req := OnDemandRequest{Mount: stick, UUID: snap.LibraryUUID, EnginePath: "../" + tr.Rel, EngineID: tr.EngineID}
	loadReq := OnDemandRequest{Mount: stick, UUID: snap.LibraryUUID, EnginePath: "../" + tr2.Rel, EngineID: tr2.EngineID}
	pollCtx, pollCancel := context.WithCancel(ctx)
	pollDone := make(chan error, 1)
	go func() {
		_, err := b.Build(pollCtx, req)
		pollDone <- err
	}()
	recv(t, entered, "lookup to start")
	pollCancel()
	if err := recv(t, pollDone, "poll to return"); !errors.Is(err, context.Canceled) {
		t.Fatalf("poll err=%v, want context.Canceled", err)
	}

	// The poll's cancellation reaches the snapshot lookup through Build's own goroutine, so wait until no caller
	// is left on it. Only then is the lookup dead, and the load below must not be handed to it.
	waitFor(t, "the snapshot lookup to lose its last waiter", func() bool {
		b.metaMu.Lock()
		defer b.metaMu.Unlock()
		for _, c := range b.snapFlight {
			if c.waiters != 0 {
				return false
			}
		}
		return true
	})

	type result struct {
		res *OnDemandResult
		err error
	}
	load := make(chan result, 1)
	go func() {
		r, err := b.Build(ctx, loadReq)
		load <- result{r, err}
	}()
	var r result
	select {
	case r = <-load:
	case <-time.After(5 * time.Second):
		close(release)
		r = <-load
		t.Fatalf("load joined the cancelled snapshot lookup: err=%v", r.err)
	}
	close(release)
	if r.err != nil || r.res == nil || len(r.res.RBXA1) == 0 {
		t.Fatalf("load right after a cancelled poll: res=%v err=%v", r.res, r.err)
	}
}

// Build keeps a second flight, per track. Its last waiter used to leave the cancelled build registered in
// b.inflight until the build goroutine ended, so a load of the same track right after a cancelled poll joined it
// and received context.Canceled. The ANLZ hook stands in for a build that is slow to unwind.
func TestOnDemandBuildPerTrackFlightLastWaiterCancel(t *testing.T) {
	ctx := context.Background()
	stick := t.TempDir()
	testfixture.LargeExport(t, stick, 1)
	if _, err := ConvertAtMount(ctx, stick, MountOptions{OnDemand: true}); err != nil {
		t.Fatal(err)
	}
	snap, err := rbstate.Load(filepath.Join(stick, "Engine Library", "Database2"))
	if err != nil {
		t.Fatal(err)
	}
	var tr *rbstate.Track
	for _, c := range snap.Tracks {
		if c.EngineID == 1 {
			tr = c
		}
	}
	if tr == nil {
		t.Fatal("missing track 1")
	}
	req := OnDemandRequest{Mount: stick, UUID: snap.LibraryUUID, EnginePath: "../" + tr.Rel, EngineID: tr.EngineID}

	// The first ANLZ stage blocks until its build is cancelled and then needs `release` to unwind; later ones pass.
	// Each subtest installs its own hook with its own channels, so a build left over from the previous one cannot
	// touch them.
	var anlzCalls atomic.Int32
	oldHook := onDemandBuildHook
	t.Cleanup(func() { onDemandBuildHook = oldHook })
	installHook := func() (entered chan struct{}, release chan struct{}) {
		anlzCalls.Store(0)
		entered, release = make(chan struct{}, 4), make(chan struct{})
		onDemandBuildHook = func(hctx context.Context, stage, _ string) error {
			if stage != "anlz" || anlzCalls.Add(1) != 1 {
				return nil
			}
			entered <- struct{}{}
			<-hctx.Done()
			<-release
			return hctx.Err()
		}
		return entered, release
	}

	inflight := func(b *OnDemandBuilder) (calls, waiters int) {
		b.flightMu.Lock()
		defer b.flightMu.Unlock()
		for _, c := range b.inflight {
			calls++
			waiters += c.waiters
		}
		return calls, waiters
	}
	loadMustSucceed := func(t *testing.T, b *OnDemandBuilder, release chan struct{}) {
		t.Helper()
		type result struct {
			res *OnDemandResult
			err error
		}
		load := make(chan result, 1)
		go func() {
			r, err := b.Build(ctx, req)
			load <- result{r, err}
		}()
		var r result
		select {
		case r = <-load:
		case <-time.After(5 * time.Second):
			close(release) // let the old build unwind so a regression fails with its error instead of hanging
			r = <-load
			t.Fatalf("load of the same track joined the cancelled build: err=%v", r.err)
		}
		close(release)
		if r.err != nil || r.res == nil || len(r.res.RBXA1) == 0 {
			t.Fatalf("load right after a cancelled poll: res=%v err=%v", r.res, r.err)
		}
	}

	t.Run("starter", func(t *testing.T) {
		entered, release := installHook()
		b := NewOnDemandBuilder()
		pollCtx, pollCancel := context.WithCancel(ctx)
		pollDone := make(chan error, 1)
		go func() {
			_, err := b.Build(pollCtx, req)
			pollDone <- err
		}()
		recv(t, entered, "build to reach the ANLZ stage")
		pollCancel()
		if err := recv(t, pollDone, "poll to return"); !errors.Is(err, context.Canceled) {
			t.Fatalf("poll err=%v, want context.Canceled", err)
		}
		if calls, _ := inflight(b); calls != 0 {
			t.Errorf("inflight builds after the last waiter left = %d, want 0 (cancelled build still registered)", calls)
		}
		loadMustSucceed(t, b, release)
		if n := anlzCalls.Load(); n != 2 {
			t.Fatalf("builds that reached the ANLZ stage = %d, want 2 (the cancelled one and the load)", n)
		}
	})

	t.Run("joiner", func(t *testing.T) {
		entered, release := installHook()
		b := NewOnDemandBuilder()
		ctxA, cancelA := context.WithCancel(ctx)
		ctxB, cancelB := context.WithCancel(ctx)
		errs := make(chan error, 2)
		go func() {
			_, err := b.Build(ctxA, req)
			errs <- err
		}()
		recv(t, entered, "build to reach the ANLZ stage")
		go func() {
			_, err := b.Build(ctxB, req)
			errs <- err
		}()
		waitFor(t, "second caller to join the build", func() bool { _, w := inflight(b); return w == 2 })
		cancelA()
		if err := recv(t, errs, "first caller to return"); !errors.Is(err, context.Canceled) {
			t.Fatalf("first caller err=%v, want context.Canceled", err)
		}
		if calls, waiters := inflight(b); calls != 1 || waiters != 1 {
			t.Fatalf("after one of two waiters left: inflight=%d waiters=%d, want 1 and 1", calls, waiters)
		}
		cancelB()
		if err := recv(t, errs, "joined caller to return"); !errors.Is(err, context.Canceled) {
			t.Fatalf("joined caller err=%v, want context.Canceled", err)
		}
		if calls, _ := inflight(b); calls != 0 {
			t.Errorf("inflight builds after the last joined waiter left = %d, want 0 (cancelled build still registered)", calls)
		}
		loadMustSucceed(t, b, release)
		if n := anlzCalls.Load(); n != 2 {
			t.Fatalf("builds that reached the ANLZ stage = %d, want 2 (one shared by both callers, one for the load)", n)
		}
	})
}
