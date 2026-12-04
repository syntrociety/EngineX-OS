package stems

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVMStatAvailable(t *testing.T) {
	out := []byte(`Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                                3000.
Pages active:                            200000.
Pages inactive:                          100000.
Pages speculative:                         1000.
Pages throttled:                              0.
Pages wired down:                         90000.
Pages purgeable:                            500.
`)
	got, ok := vmStatAvailable(out)
	if want := uint64(3000+100000+1000+500) * 16384; !ok || got != want {
		t.Fatalf("got %d %v, want %d", got, ok, want)
	}
	if _, ok := vmStatAvailable([]byte("Pages free: 3.\n")); ok {
		t.Fatal("no page size: unknown")
	}
}

func TestMemAvailable(t *testing.T) {
	p := filepath.Join(t.TempDir(), "meminfo")
	os.WriteFile(p, []byte("MemTotal:        8062436 kB\nMemFree:          300000 kB\nMemAvailable:    2097152 kB\n"), 0o644)
	f, _ := os.Open(p)
	defer f.Close()
	if got, ok := memAvailable(f); !ok || got != 2<<30 {
		t.Fatalf("got %d %v", got, ok)
	}
}

// #197 round 3: a render starts only when the computer has the memory for it; short of it the deck hears "busy"
// before any stems (ErrUnavailable: it renders elsewhere, complete), and the renderer's log says why.
func TestBackendStartsARenderOnlyWithTheMemoryForIt(t *testing.T) {
	old := availableMemory
	defer func() { availableMemory = old }()
	for _, tc := range []struct {
		free    uint64
		start   bool
		wantLog string
	}{
		{1 << 30, false, "renderer busy: 1.00 GB of memory free, a render needs 2.00 GB"},
		{uint64(198) * (1 << 30) / 100, false, "renderer busy: 1.98 GB of memory free, a render needs 2.00 GB"},
		{3 << 30, true, ""},
	} {
		availableMemory = func() (uint64, bool) { return tc.free, true }
		log := &syncLog{}
		b := &Backend{Secret: secret, Worker: []string{"/bin/sh", "-c", "printf 'session=1\\n\\n'; exec sleep 5"},
			Slot: make(chan struct{}, 1), Log: log, MinFree: 2 << 30}
		s := httptest.NewServer(b)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		in, send := io.Pipe()
		out, receive := io.Pipe()
		done := make(chan error, 1)
		go func() { e := Proxy(ctx, s.URL, secret, in, receive); receive.CloseWithError(e); done <- e }()
		greeting := make([]byte, 11)
		_, e := io.ReadFull(out, greeting)
		if tc.start {
			if e != nil || string(greeting) != "session=1\n\n" {
				t.Fatalf("enough memory: the render did not start: %v %q", e, greeting)
			}
		} else {
			if e := <-done; !errors.Is(e, ErrUnavailable) {
				t.Fatalf("short of memory: the deck should hear busy, got %v", e)
			}
			if !strings.Contains(log.String(), tc.wantLog) {
				t.Fatalf("log: %q, want substring %q", log.String(), tc.wantLog)
			}
		}
		cancel()
		send.Close()
		out.Close()
		s.Close()
	}
}

func TestBackendSkipsMemoryCheckWhenMinFreeZero(t *testing.T) {
	old := availableMemory
	defer func() { availableMemory = old }()
	availableMemory = func() (uint64, bool) {
		t.Error("availableMemory was called when MinFree == 0")
		return 0, true
	}
	b := &Backend{Secret: secret, Worker: []string{"/bin/sh", "-c", "printf 'session=1\\n\\n'; exec sleep 5"},
		Slot: make(chan struct{}, 1), Log: &syncLog{}, MinFree: 0}
	s := httptest.NewServer(b)
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	in, send := io.Pipe()
	defer send.Close()
	out, receive := io.Pipe()
	defer out.Close()
	go func() { receive.CloseWithError(Proxy(ctx, s.URL, secret, in, receive)) }()
	greeting := make([]byte, 11)
	if _, e := io.ReadFull(out, greeting); e != nil || string(greeting) != "session=1\n\n" {
		t.Fatalf("MinFree=0 render did not start: %v %q", e, greeting)
	}
}
