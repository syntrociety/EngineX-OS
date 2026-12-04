package cli

import (
	"context"
	"errors"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/deemixd"
	"github.com/Cd1s/EngineX-OS/pkg/webui"
)

const (
	deemixdAddr = "127.0.0.1:6595"
	deemixdURL  = "http://" + deemixdAddr
)

// Waits between checks and restarts; tests shorten them.
var (
	deemixdPause        = 3 * time.Second
	deemixdHealthyPause = 15 * time.Second
	deemixdMaxBackoff   = time.Minute
	deemixdMissing      = 30 * time.Second
	// minimal-club-mode writes this to pause the downloader; a var so tests can point it elsewhere.
	deemixdPausedFlag = "/data/enginex/mods-state/minimal-club-mode/paused.json"
)

// deemixdOff: the console switched the deemixd service off (hook-disable.conf).
var deemixdOff = func() bool { return webui.HookFeatureOff("deemixd") }

func deemixdPaused() bool {
	_, err := os.Stat(deemixdPausedFlag)
	return err == nil
}

// supervisesDeemixd reports whether stream-sync manages an external downloader when embedded mode is off.
func supervisesDeemixd(bin, socket, base string) bool {
	return bin != "" && socket == "" && sameDeemixd(base) && !deemixdOff()
}

// sameDeemixd reports whether base names the address enginex-deemixd binds.
func sameDeemixd(base string) bool {
	u, err := url.Parse(base)
	return err == nil && u.Scheme == "http" && (u.Host == deemixdAddr || u.Host == "localhost:6595")
}

func listening(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err == nil {
		c.Close()
	}
	return err == nil
}

// Bounded backoff schedule for embedded services retrying after EADDRINUSE; overridable in tests.
var embedRetryBackoffs = []time.Duration{1 * time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second}

// embeddedDeemixd owns the in-process deemixd HTTP server inside stream-sync.
// It is lazy (0 queues/workers/HTTP client until POST /api/queue), pauses/frees
// memory immediately when paused.json exists or hook-disable.conf disables
// deemixd, and backs off cleanly until an external owner releases addr.
type embeddedDeemixd struct {
	mu          sync.Mutex
	enabled     bool
	addr        string
	stateDir    string
	downloadDir string
	srv         *deemixd.EmbeddedServer
	onRetry     func()
	retryTimer  *time.Timer
	retryGen    uint64
	retryStep   int
	busyLogged  bool
	stopped     bool
}

func newEmbeddedDeemixd(enabled bool, addr, stateDir, downloadDir string) *embeddedDeemixd {
	if addr == "" {
		addr = deemixdAddr
	}
	return &embeddedDeemixd{
		enabled:     enabled,
		addr:        addr,
		stateDir:    stateDir,
		downloadDir: downloadDir,
	}
}

func (m *embeddedDeemixd) wantActive() bool {
	return m.enabled && !deemixdOff() && !deemixdPaused()
}

func (m *embeddedDeemixd) cancelRetryLocked() {
	m.retryGen++
	m.retryStep = 0
	if m.retryTimer != nil {
		m.retryTimer.Stop()
		m.retryTimer = nil
	}
}

func (m *embeddedDeemixd) scheduleRetryLocked() {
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

func (m *embeddedDeemixd) Reconcile() {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	if !m.wantActive() {
		m.cancelRetryLocked()
		m.busyLogged = false
		srv := m.srv
		m.srv = nil
		m.mu.Unlock()
		if srv != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = srv.Shutdown(ctx)
			cancel()
			log.Printf("stream-sync: embedded deemixd stopped and memory released")
		}
		return
	}
	if m.srv != nil {
		m.cancelRetryLocked()
		m.mu.Unlock()
		return
	}
	srv, err := deemixd.StartEmbedded(m.addr, m.stateDir, m.downloadDir)
	defer m.mu.Unlock()
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			if !m.busyLogged {
				m.busyLogged = true
				log.Printf("stream-sync: embedded deemixd deferred (%s already served externally)", m.addr)
			}
			m.scheduleRetryLocked()
			return
		}
		log.Printf("stream-sync: embedded deemixd start failed: %v", err)
		return
	}
	m.busyLogged = false
	m.cancelRetryLocked()
	m.srv = srv
	log.Printf("stream-sync: embedded deemixd listening on %s (lazy queue); downloads: %s", srv.Addr(), m.downloadDir)
}

func (m *embeddedDeemixd) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.srv != nil
}

func (m *embeddedDeemixd) Server() *deemixd.EmbeddedServer {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.srv
}

func (m *embeddedDeemixd) Stop() {
	m.mu.Lock()
	m.stopped = true
	m.cancelRetryLocked()
	srv := m.srv
	m.srv = nil
	m.mu.Unlock()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}
}

// superviseDeemixd keeps an external downloader answering on addr until ctx ends
// when embedded mode is explicitly disabled (--embed-deemixd=false).
func superviseDeemixd(ctx context.Context, addr, bin string, args ...string) {
	backoff := deemixdPause
	reported := false
	for {
		wait := deemixdHealthyPause
		if deemixdPaused() {
			wait = deemixdPause
		} else if !listening(addr) {
			if _, err := os.Stat(bin); err != nil {
				if !reported {
					log.Printf("stream-sync: no downloader: %v", err)
					reported = true
				}
				wait = deemixdMissing
			} else {
				reported = false
				started := time.Now()
				err := runDeemixd(ctx, bin, args)
				if ctx.Err() != nil {
					return
				}
				if listening(addr) {
					backoff = deemixdPause
					wait = deemixdHealthyPause
				} else {
					if time.Since(started) > 30*time.Second {
						backoff = deemixdPause
					} else if backoff *= 2; backoff > deemixdMaxBackoff {
						backoff = deemixdMaxBackoff
					}
					wait = backoff
					log.Printf("stream-sync: enginex-deemixd exited (%v); checking again in %s", err, wait)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func runDeemixd(ctx context.Context, bin string, args []string) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	// SIGTERM lets it remove its partial downloads before exiting.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 12 * time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	log.Printf("stream-sync: started enginex-deemixd (pid %d)", cmd.Process.Pid)
	return cmd.Wait()
}
