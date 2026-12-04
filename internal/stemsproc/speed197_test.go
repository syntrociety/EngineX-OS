package stemsproc

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/stems"
)

// endless hands out the same 8 KB for ever, like Engine writing blocks.
type endless struct{ b []byte }

func (e endless) Read(p []byte) (int, error) { return copy(p, e.b), nil }

// #197: reading Engine's stdin cost a fresh 64 KB buffer per read, about 1.6 GB of garbage for a
// five-minute track and a collection every few blocks on the deck's slow cores. Once the stream
// is committed, a read costs no allocation.
func TestStdinMuxReadsWithoutAllocating(t *testing.T) {
	m := newStdinMux(endless{make([]byte, 8<<10)})
	v := m.view()
	buf := make([]byte, 64<<10)
	read := func() {
		if _, err := v.Read(buf); err != nil {
			t.Fatal(err)
		}
	}
	var seen int64
	for seen <= replayLimit+(256<<10) { // past the replay prefix: the stream is committed
		n, err := v.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		seen += int64(n)
	}
	for i := 0; i < 100; i++ { // warm up: the backing arrays settle
		read()
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	const reads = 1000
	for i := 0; i < reads; i++ {
		read()
	}
	runtime.ReadMemStats(&after)
	if per := (after.TotalAlloc - before.TotalAlloc) / reads; per > 1024 {
		t.Fatalf("%d bytes allocated per read of Engine's stdin, want about none", per)
	}
}

// #197: the relay and LAN proxy runs on one runtime thread, whatever the deck has, and the process gets
// its threads back afterwards for the deck's own separator.
func TestProxyRunsOnOneThread(t *testing.T) {
	if runtime.NumCPU() < 2 {
		t.Skip("one CPU: nothing to tell apart")
	}
	exe, _ := os.Executable()
	t.Setenv("STEMS_TEST_WORKER", "1")
	b := &stems.Backend{Worker: []string{exe}, Slot: make(chan struct{}, 1), Name: stems.Neural, Log: os.Stderr}
	var seen atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/engine" {
			seen.Store(int32(runtime.GOMAXPROCS(0))) // the renderer is in this process: what the proxy runs under
		}
		b.ServeHTTP(w, r)
	}))
	defer srv.Close()
	before := runtime.GOMAXPROCS(0)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	in := engineInput(4)
	var out bytes.Buffer
	find := func(context.Context) (stems.LANState, bool) {
		return stems.LANState{Endpoint: srv.URL, Backend: stems.Neural}, true
	}
	if err := run(ctx, stems.Client{Source: "standalone"}, find, noLocal(t), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	if seen.Load() != 1 {
		t.Fatalf("the proxy ran with GOMAXPROCS %d, want 1", seen.Load())
	}
	if got := runtime.GOMAXPROCS(0); got != before {
		t.Fatalf("GOMAXPROCS is %d after the session, want %d back", got, before)
	}
	checkSession(t, in, out.Bytes())
}
