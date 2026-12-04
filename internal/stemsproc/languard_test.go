package stemsproc

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/stems"
	"github.com/Cd1s/EngineX-OS/pkg/resourceguard"
)

// mainSession runs Main on a whole Engine session (input on stdin, reply read back from stdout)
// and returns the guard configurations (#236) that were applied while it ran.
func mainSession(t *testing.T, in string) (code int, out []byte, guards []resourceguard.Config) {
	t.Helper()
	prevGuard, prevStdin, prevStdout := applyStemsResourceGuard, os.Stdin, os.Stdout
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outFile, err := os.CreateTemp(t.TempDir(), "engine-out")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var calls []resourceguard.Config
	applyStemsResourceGuard = func(cfg resourceguard.Config) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, cfg)
		return nil
	}
	os.Stdin, os.Stdout = stdinR, outFile
	t.Cleanup(func() {
		applyStemsResourceGuard, os.Stdin, os.Stdout = prevGuard, prevStdin, prevStdout
		stdinR.Close()
		outFile.Close()
	})
	go func() {
		io.WriteString(stdinW, in)
		stdinW.Close()
	}()
	code = Main(nil)
	if out, err = os.ReadFile(outFile.Name()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	return code, out, calls
}

// renderer is a Stems renderer that offers the neural model; its worker is this test binary (TestMain).
func renderer(t *testing.T, secret string) *httptest.Server {
	t.Helper()
	exe, _ := os.Executable()
	t.Setenv("STEMS_TEST_WORKER", "1")
	b := &stems.Backend{Secret: secret, Worker: []string{exe}, Slot: make(chan struct{}, 1), Name: stems.Neural, Log: os.Stderr}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if neuralHealth(w, r) {
			return
		}
		b.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// stems-lan-guard: stems-processor's guard (CPU 3, SCHED_IDLE, nice 19, idle I/O) belongs to the deck's own
// separator. It must not wrap the relay or LAN proxy: that process only forwards Engine's bytes, and pinned to
// CPU 3 at SCHED_IDLE it gets almost no time while another task runs there at normal priority, which made a
// LAN render slower than before the guard moved to the top of Main.
func TestOffloadedSessionRunsWithoutTheLocalSeparatorGuard(t *testing.T) {
	t.Run("renderer from ENGINEX_STEMS_URL", func(t *testing.T) {
		const secret = "stems-lan-guard-test-secret-0123456789"
		srv := renderer(t, secret)
		t.Setenv("ENGINEX_STEMS_URL", srv.URL)
		t.Setenv("ENGINEX_STEMS_TOKEN", secret)
		in := engineInput(12)
		code, out, guards := mainSession(t, in)
		if code != 0 {
			t.Fatalf("Main exited %d", code)
		}
		checkSession(t, in, out)
		if len(guards) != 0 {
			t.Fatalf("resource guard applied %d times around a relayed session, want 0", len(guards))
		}
	})
	t.Run("home renderer found on the LAN", func(t *testing.T) {
		srv := renderer(t, "")
		prev := lanFinder
		lanFinder = func(context.Context) (stems.LANState, bool) {
			return stems.LANState{Endpoint: srv.URL, Backend: stems.Neural}, true
		}
		t.Cleanup(func() { lanFinder = prev })
		in := engineInput(12)
		code, out, guards := mainSession(t, in)
		if code != 0 {
			t.Fatalf("Main exited %d", code)
		}
		checkSession(t, in, out)
		if len(guards) != 0 {
			t.Fatalf("resource guard applied %d times around a LAN session, want 0", len(guards))
		}
	})
}

// The same guard still wraps the deck's own separator (#236): with no renderer at all the session is
// rendered on the deck and the default guard is applied once, before the separation starts.
func TestOwnSeparatorStaysUnderTheGuard(t *testing.T) {
	prev := lanFinder
	lanFinder = func(context.Context) (stems.LANState, bool) { return stems.LANState{}, false }
	t.Cleanup(func() { lanFinder = prev })
	in := engineInput(12)
	code, out, guards := mainSession(t, in)
	if code != 0 {
		t.Fatalf("Main exited %d", code)
	}
	checkSession(t, in, out)
	if len(guards) != 1 || guards[0] != resourceguard.DefaultConfig() {
		t.Fatalf("resource guard around the deck's own separator = %+v, want [%+v]", guards, resourceguard.DefaultConfig())
	}
}
