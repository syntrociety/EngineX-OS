package deemixd

import (
	"context"
	"net"
	"testing"

	"github.com/Cd1s/EngineX-OS/pkg/resourceguard"
)

func TestMainIsolatesProcessOffAudioCoresAfterListen(t *testing.T) {
	prevGuard := applyDeemixResourceGuard
	prevAddr := deemixListenAddr
	prevNotify := deemixNotifyContext
	t.Cleanup(func() {
		applyDeemixResourceGuard = prevGuard
		deemixListenAddr = prevAddr
		deemixNotifyContext = prevNotify
	})

	var calls []resourceguard.Config
	applyDeemixResourceGuard = func(cfg resourceguard.Config) error {
		calls = append(calls, cfg)
		return nil
	}
	deemixListenAddr = "127.0.0.1:0"
	deemixNotifyContext = func() (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx, cancel
	}

	if err := Main([]string{"-state-dir", t.TempDir(), "-download-dir", t.TempDir()}); err != nil {
		t.Fatalf("Main: %v", err)
	}
	if len(calls) != 1 || calls[0] != resourceguard.DefaultConfig() {
		t.Fatalf("deemixd resourceguard = %+v, want [%+v]", calls, resourceguard.DefaultConfig())
	}
}

func TestMainSkipsResourceGuardWhenPortTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	prevGuard := applyDeemixResourceGuard
	prevAddr := deemixListenAddr
	prevNotify := deemixNotifyContext
	t.Cleanup(func() {
		applyDeemixResourceGuard = prevGuard
		deemixListenAddr = prevAddr
		deemixNotifyContext = prevNotify
	})

	called := false
	applyDeemixResourceGuard = func(resourceguard.Config) error {
		called = true
		return nil
	}
	deemixListenAddr = ln.Addr().String()
	deemixNotifyContext = func() (context.Context, context.CancelFunc) {
		return context.WithCancel(context.Background())
	}

	if err := Main([]string{"-state-dir", t.TempDir(), "-download-dir", t.TempDir()}); err != nil {
		t.Fatalf("Main on busy port: %v", err)
	}
	if called {
		t.Fatal("applyDeemixResourceGuard must not run when socket bind fails with EADDRINUSE")
	}
}
