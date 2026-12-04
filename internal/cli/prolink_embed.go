package cli

import (
	"bufio"
	"context"
	"errors"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/prolink"
	"github.com/Cd1s/EngineX-OS/pkg/webui"
)

var rbBridgeOff = func() bool { return webui.HookFeatureOff("rb-bridge") }

func prolinkPortBoundOnHost() bool {
	return udpPortBoundInProcNet("/proc/net", 50000)
}

func udpPortBoundInProcNet(dir string, port int) bool {
	if dir == "" || port <= 0 {
		return false
	}
	for _, name := range []string{"udp", "udp6"} {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 4 || !strings.Contains(fields[1], ":") {
				continue
			}
			idx := strings.LastIndex(fields[1], ":")
			parsed, err := strconv.ParseUint(fields[1][idx+1:], 16, 16)
			if err == nil && int(parsed) == port {
				f.Close()
				return true
			}
		}
		f.Close()
	}
	return false
}

// embeddedProlink manages in-process Pro DJ Link discovery and state publishing
// inside stream-sync. It allocates ZERO UDP sockets, ZERO discovery caches, and
// ZERO background goroutines while prolink_share=0 or rb-bridge is disabled in
// hook-disable.conf, backs off cleanly on EADDRINUSE until an external owner
// releases UDP 50000–50002, and unconditionally cleans stale snapshots on disable.
type embeddedProlink struct {
	mu           sync.Mutex
	enabled      bool
	bindIP       net.IP
	stateFile    string
	anlzRoot     string
	mediaCache   string
	uiSettings   string
	wantEnabled  func() bool
	onDevice     func(prolink.Device)
	onStopClear  func()
	externalBusy func() bool
	runLoop      func(context.Context, prolinkRunOpts) error
	onRetry      func()
	cancel       context.CancelFunc
	done         chan struct{}
	retryTimer   *time.Timer
	retryGen     uint64
	retryStep    int
	runGen       uint64
	deferred     bool
	stateWritten atomic.Bool
	busyLogged   bool
	stopped      bool
}

func newEmbeddedProlink(enabled bool, bindIP net.IP, stateFile, anlzRoot, mediaCache, uiSettings string, ui *webui.Server) *embeddedProlink {
	m := &embeddedProlink{
		enabled:      enabled,
		bindIP:       bindIP,
		stateFile:    stateFile,
		anlzRoot:     anlzRoot,
		mediaCache:   mediaCache,
		uiSettings:   uiSettings,
		externalBusy: prolinkPortBoundOnHost,
		runLoop:      runProlinkLoop,
	}
	if ui != nil {
		if enabled {
			ui.SetEmbeddedProlinkManaged(true)
		}
		m.wantEnabled = ui.ProlinkShareEnabled
		m.onDevice = ui.ObserveProlinkDevice
		m.onStopClear = ui.ClearEmbeddedProlink
	}
	return m
}

func (m *embeddedProlink) wantActive() bool {
	if !m.enabled || rbBridgeOff() {
		return false
	}
	if m.wantEnabled != nil {
		return m.wantEnabled()
	}
	return prolinkSettingOn(m.uiSettings)
}

func (m *embeddedProlink) isExternalBusy() bool {
	if m.externalBusy == nil {
		return false
	}
	return m.externalBusy()
}

func (m *embeddedProlink) stopRetryTimerLocked() {
	m.retryGen++
	if m.retryTimer != nil {
		m.retryTimer.Stop()
		m.retryTimer = nil
	}
}

func (m *embeddedProlink) cancelRetryLocked() {
	m.retryStep = 0
	m.stopRetryTimerLocked()
}

func (m *embeddedProlink) scheduleRetryLocked() {
	if m.stopped || m.retryTimer != nil || len(embedRetryBackoffs) == 0 {
		return
	}
	step := m.retryStep
	if step >= len(embedRetryBackoffs) {
		step = len(embedRetryBackoffs) - 1
	} else {
		m.retryStep++
	}
	delay := embedRetryBackoffs[step]
	m.retryGen++
	gen := m.retryGen
	m.retryTimer = time.AfterFunc(delay, func() {
		m.mu.Lock()
		if m.stopped || m.retryGen != gen {
			m.mu.Unlock()
			return
		}
		m.retryTimer = nil
		cb := m.onRetry
		m.mu.Unlock()
		if cb != nil {
			cb()
			return
		}
		m.Reconcile()
	})
}

func (m *embeddedProlink) Reconcile() {
	want := m.wantActive()

	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	if !want {
		m.runGen++
		m.cancelRetryLocked()
		cancel := m.cancel
		done := m.done
		wasRunning := cancel != nil
		m.cancel = nil
		m.done = nil
		m.busyLogged = false
		m.deferred = false
		m.stateWritten.Store(false)
		m.mu.Unlock()

		if cancel != nil {
			cancel()
		}
		if done != nil {
			<-done
		}
		if m.stateFile != "" && (wasRunning || !m.isExternalBusy()) {
			_ = os.Remove(m.stateFile)
		}
		if m.onStopClear != nil {
			m.onStopClear()
		}
		if wasRunning {
			debug.FreeOSMemory()
			log.Printf("stream-sync: embedded prolink stopped and memory released")
		}
		return
	}

	if m.done != nil {
		select {
		case <-m.done:
			m.cancel = nil
			m.done = nil
		default:
			m.mu.Unlock()
			return
		}
	}

	m.stopRetryTimerLocked()
	m.runGen++
	myGen := m.runGen
	m.deferred = false
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.cancel = cancel
	m.done = done
	m.stateWritten.Store(false)
	opts := prolinkRunOpts{
		BindIP:        m.bindIP,
		StateFile:     m.stateFile,
		AnlzRoot:      m.anlzRoot,
		MediaCacheDir: m.mediaCache,
		UISettings:    m.uiSettings,
		EnabledCheck:  m.wantEnabled,
		OnDevice:      m.onDevice,
		DeferOnBusy:   true,
		StateWritten:  &m.stateWritten,
	}
	runner := m.runLoop
	if runner == nil {
		runner = runProlinkLoop
	}
	m.mu.Unlock()

	log.Printf("stream-sync: embedded prolink starting (bind=%s)", opts.BindIP)
	go func() {
		defer close(done)
		err := runner(ctx, opts)
		m.mu.Lock()
		if !m.stopped && m.runGen == myGen {
			m.cancel = nil
			m.done = nil
			if err != nil && ctx.Err() == nil {
				if errors.Is(err, syscall.EADDRINUSE) {
					m.deferred = true
					if !m.busyLogged {
						m.busyLogged = true
						log.Printf("stream-sync: embedded prolink deferred (Pro DJ Link UDP port already bound externally)")
					}
					m.scheduleRetryLocked()
				} else {
					m.retryStep = 0
					log.Printf("stream-sync: embedded prolink exited: %v", err)
				}
			} else {
				m.retryStep = 0
			}
		}
		m.mu.Unlock()
	}()
}

func (m *embeddedProlink) Running() bool {
	m.mu.Lock()
	done := m.done
	m.mu.Unlock()
	if done == nil {
		return false
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

func (m *embeddedProlink) Deferred() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deferred
}

func (m *embeddedProlink) Stop() {
	m.mu.Lock()
	m.stopped = true
	m.runGen++
	m.cancelRetryLocked()
	cancel := m.cancel
	done := m.done
	wasRunning := cancel != nil
	m.cancel = nil
	m.done = nil
	m.deferred = false
	m.stateWritten.Store(false)
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	if m.stateFile != "" && (wasRunning || !m.isExternalBusy()) {
		_ = os.Remove(m.stateFile)
	}
	if m.onStopClear != nil {
		m.onStopClear()
	}
}
