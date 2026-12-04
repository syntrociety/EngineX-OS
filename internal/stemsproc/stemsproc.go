// Package stemsproc is stems-processor. It stands in for Engine 5.0.4's native Stems child
// process on SC5000. It forwards the child's stdin/stdout byte stream to a
// remote renderer, by default through the cloud relay the deck already uses
// for logins (see internal/stems.ResolveClient for the override variables).
// With no relay set up, or one it cannot reach, it looks for legacy-stemsd
// on a computer in the same LAN (stems.FindLAN); failing that, or when the
// renderer it found has no neural model, the deck separates the stems itself
// (stems.LocalRender). enginex-suite runs Main.
package stemsproc

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/stems"
	"github.com/Cd1s/EngineX-OS/pkg/resourceguard"
)

// applyStemsResourceGuard is how the deck's own separator is moved to the background
// core at the lowest priority (#236). A variable so tests can see when it runs.
var applyStemsResourceGuard = func(cfg resourceguard.Config) error {
	_, err := resourceguard.New(cfg).ApplyToProcess(0)
	return err
}

// lanFinder looks for a home renderer; a variable so a test can stand one in.
var lanFinder = defaultFindLAN

const (
	defaultUISettingsPath = "/data/enginex/ui/settings.conf"
	stemsTargetAuto       = "auto"
	stemsTargetLAN        = "lan"
	stemsTargetServer     = "server"
	stemsTargetLocal      = "local"
)

func normalizeStemsTarget(val string) string {
	switch strings.TrimSpace(val) {
	case stemsTargetAuto, stemsTargetLAN, stemsTargetServer, stemsTargetLocal:
		return strings.TrimSpace(val)
	default:
		return stemsTargetAuto
	}
}

func readStemsTarget(getenv func(string) string) string {
	path := defaultUISettingsPath
	if getenv != nil {
		path = cmp.Or(strings.TrimSpace(getenv("ENGINEX_UI_SETTINGS")), defaultUISettingsPath)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return stemsTargetAuto
	}
	target := stemsTargetAuto
	for _, line := range strings.Split(string(b), "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.TrimSpace(key) != "stems_target" {
			continue
		}
		target = normalizeStemsTarget(val)
	}
	return target
}

// Main is stems-processor. Engine passes -s -hv 1.0.0 -pv <version>; none is
// needed, and no secret is ever taken from argv.
func Main(args []string) int {
	_ = args
	target := readStemsTarget(os.Getenv)
	var client stems.Client
	if target == stemsTargetAuto || target == stemsTargetServer {
		var err error
		client, err = stems.ResolveClient(os.Getenv)
		if err != nil {
			fmt.Fprintln(os.Stderr, "stems backend:", err)
			return 1
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	local := func(in io.Reader, out io.Writer) error {
		// Only the deck's own separator is CPU-heavy: split it off on the deck, never at the audio's expense.
		// The relay and LAN paths run unguarded on purpose, as in v5.3.0.5-r1. They only forward Engine's
		// bytes (decode and resampling stay in Engine), and Engine's audio threads are real-time (SCHED_RR
		// or FIFO), which always preempt a normal-priority task, so the proxy cannot delay them. Pinned to
		// CPU 3 at SCHED_IDLE it only gets the time another task on CPU 3 leaves: with one normal-priority
		// loop there, a LAN render ran at 0.24x real time against 44x unguarded (build-host replica).
		if err := applyStemsResourceGuard(resourceguard.DefaultConfig()); err != nil {
			fmt.Fprintln(os.Stderr, "local stems: resource guard:", err)
		}
		return stems.LocalRender(in, out)
	}
	if err := runTarget(ctx, target, client, lanFinder, local, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// proxyStems forwards the session to a renderer on one runtime thread. The proxy moves a few
// kilobytes per 23 ms block between a handful of goroutines; with several threads every hand-off wakes
// another one (a futex and, on the deck, a wake-up on another core), which was about 40 % of the
// helper's CPU (#197). Nothing here is CPU-bound enough to want a second thread, and the deck's own
// separator, which may follow if the renderer fails, gets its threads back.
//
// #197 round 4: should the renderer fail or stall once Engine's stream is committed to it, the deck's own
// separator finishes the same render (a Stems job must never vanish). It then runs as a render that never left
// the deck: on the background core at the lowest priority, on this one thread (the separator uses one).
func proxyStems(ctx context.Context, endpoint, secret string, aac2 bool, in io.Reader, out io.Writer) error {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	stems.Fallback = func() {
		if err := applyStemsResourceGuard(resourceguard.DefaultConfig()); err != nil {
			fmt.Fprintln(os.Stderr, "local stems: resource guard:", err)
		}
	}
	if aac2 {
		return stems.ProxyAAC2(ctx, endpoint, secret, in, out)
	}
	return stems.Proxy(ctx, endpoint, secret, in, out)
}

// lanDiscoveryTimeout accommodates 802.11 Wi-Fi DTIM multicast buffering and
// TCP/HTTP handshake jitter on Wi-Fi-only decks such as PRIME GO and Mixstream Pro Go.
const lanDiscoveryTimeout = 1200 * time.Millisecond

func defaultFindLAN(ctx context.Context) (stems.LANState, bool) {
	return findLANAt(ctx, stems.DefaultLANState)
}

func findLANAt(ctx context.Context, statePath string) (stems.LANState, bool) {
	return stems.FindLANRenderer(ctx, statePath, lanDiscoveryTimeout)
}

// run tries the configured renderer, then a LAN renderer, then local. A
// renderer is used only when it offers the neural model: the deck's own
// separator measured better than a renderer's hpss (#238). It moves
// on only while the next renderer can still be given the whole stream: the
// renderer could not be dialled, or answered 502/503/504 having read no more than
// the replayable prefix (the greeting header, #41). So the stream is never split
// between two renderers.
func run(ctx context.Context, client stems.Client, findLAN func(context.Context) (stems.LANState, bool), local func(io.Reader, io.Writer) error, in io.Reader, out io.Writer) error {
	return runTarget(ctx, stemsTargetAuto, client, findLAN, local, in, out)
}

// runTarget runs stems separation using the selected target policy:
// auto (Server -> LAN -> On Deck), lan (LAN -> On Deck), server (Server -> On Deck),
// or local (On Deck directly without probing Server or LAN).
func runTarget(ctx context.Context, target string, client stems.Client, findLAN func(context.Context) (stems.LANState, bool), local func(io.Reader, io.Writer) error, in io.Reader, out io.Writer) error {
	target = normalizeStemsTarget(target)
	if target == stemsTargetLocal {
		if err := local(in, out); err != nil {
			return fmt.Errorf("local stems: %w", err)
		}
		return nil
	}
	src := newStdinMux(in)
	next := func(err error, v *view) bool {
		v.abandon()
		if errors.Is(err, stems.ErrUnreachable) {
			return true
		}
		if err == nil || !v.replayable() {
			return false
		}
		return errors.Is(err, stems.ErrUnavailable) || strings.HasPrefix(err.Error(), "backend status ") || err.Error() == "backend protocol mismatch"
	}
	basic := func(backend string) error {
		if backend == stems.Neural {
			return nil
		}
		return fmt.Errorf("it only offers %s, the deck's own separator is better", cmp.Or(backend, "hpss"))
	}
	tryServer := target == stemsTargetAuto || target == stemsTargetServer
	tryLAN := target == stemsTargetAuto || target == stemsTargetLAN
	if tryServer && client.Endpoint != "" {
		offer, err := client.Probe(ctx)
		if err == nil {
			err = basic(offer.Backend)
		} else if ctx.Err() != nil {
			return fmt.Errorf("remote stems (%s): %w", client.Source, err)
		}
		if err == nil {
			v := src.view()
			if err = proxyStems(ctx, client.Endpoint, client.Secret, offer.AAC2, v, out); !next(err, v) {
				if err != nil {
					return fmt.Errorf("remote stems (%s): %w", client.Source, err)
				}
				return nil
			}
		}
		nextStep := "rendering locally"
		if tryLAN {
			nextStep = "trying the LAN"
		}
		fmt.Fprintf(os.Stderr, "remote stems (%s): %v; %s\n", client.Source, err, nextStep)
	}
	if tryLAN && findLAN != nil {
		if st, ok := findLAN(ctx); ok {
			err := basic(st.Backend)
			if err == nil {
				v := src.view()
				if err = proxyStems(ctx, st.Endpoint, "", st.AAC2, v, out); !next(err, v) {
					if err != nil {
						return fmt.Errorf("LAN stems (%s): %w", st.Endpoint, err)
					}
					return nil
				}
			}
			fmt.Fprintf(os.Stderr, "LAN stems (%s): %v; rendering locally\n", st.Endpoint, err)
		}
	}
	if err := local(src.view(), out); err != nil {
		return fmt.Errorf("local stems: %w", err)
	}
	return nil
}

// stdinMux hands Engine's stdin to one renderer at a time. A renderer that is
// given up may still have a read in flight (its HTTP upload); whatever that
// read brings in is kept for the next renderer instead of being lost. The first
// replayLimit bytes are retained and replayed to every new view; once a view
// reads past them the stream is committed and consumed bytes are dropped.
type stdinMux struct {
	mu        sync.Mutex
	cond      *sync.Cond
	src       io.Reader
	rb        []byte // fill's read buffer, allocated once: only one fill runs at a time
	buf       []byte
	store     []byte // buf's backing array from its start, so a drained buf is refilled in place
	base      int64  // stream offset of buf[0]
	committed bool
	err       error
	reading   bool
}

func newStdinMux(src io.Reader) *stdinMux {
	m := &stdinMux{src: src}
	m.cond = sync.NewCond(&m.mu)
	return m
}

func (m *stdinMux) fill() {
	if m.rb == nil {
		m.rb = make([]byte, 64<<10)
	}
	b := m.rb
	n, err := m.src.Read(b)
	m.mu.Lock()
	was := cap(m.buf)
	m.buf = append(m.buf, b[:n]...)
	if cap(m.buf) != was { // a new backing array
		m.store = m.buf[:0:cap(m.buf)]
	}
	if err != nil {
		m.err = err
	}
	m.reading = false
	m.cond.Broadcast()
	m.mu.Unlock()
}

// replayLimit covers Engine's greeting header with room for the first block.
const replayLimit = 1 << 20

func (m *stdinMux) view() *view { return &view{m: m} }

var errAbandoned = errors.New("stems: renderer given up")

type view struct {
	m    *stdinMux
	dead bool  // guarded by m.mu
	pos  int64 // stream offset of the next byte for this renderer, guarded by m.mu
}

func (v *view) Read(p []byte) (int, error) {
	m := v.m
	m.mu.Lock()
	defer m.mu.Unlock()
	for v.pos >= m.base+int64(len(m.buf)) && m.err == nil && !v.dead {
		if !m.reading {
			m.reading = true
			go m.fill()
		}
		m.cond.Wait()
	}
	if v.dead {
		return 0, errAbandoned
	}
	if v.pos < m.base {
		return 0, errAbandoned
	}
	if v.pos < m.base+int64(len(m.buf)) {
		n := copy(p, m.buf[v.pos-m.base:])
		v.pos += int64(n)
		if v.pos > replayLimit {
			m.committed = true
		}
		if m.committed { // nobody can restart the stream now
			m.buf = m.buf[v.pos-m.base:]
			m.base = v.pos
			if len(m.buf) == 0 {
				m.buf = m.store[:0]
			}
		}
		return n, nil
	}
	return 0, m.err
}

func (v *view) abandon() {
	v.m.mu.Lock()
	v.dead = true
	v.m.cond.Broadcast()
	v.m.mu.Unlock()
}

// replayable reports whether a fresh view would still see the stream from byte 0.
func (v *view) replayable() bool {
	v.m.mu.Lock()
	defer v.m.mu.Unlock()
	return !v.m.committed
}
