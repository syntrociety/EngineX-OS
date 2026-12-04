package stemsproc

import (
	"os"
	"testing"

	"github.com/Cd1s/EngineX-OS/pkg/resourceguard"
)

func TestMainAppliesDefaultResourceGuardBeforeRunning(t *testing.T) {
	prevGuard := applyStemsResourceGuard
	prevStdin := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	os.Stdin = r
	t.Cleanup(func() {
		applyStemsResourceGuard = prevGuard
		os.Stdin = prevStdin
		_ = r.Close()
	})

	var calls []resourceguard.Config
	applyStemsResourceGuard = func(cfg resourceguard.Config) error {
		calls = append(calls, cfg)
		return nil
	}

	_ = Main(nil)
	if len(calls) != 1 || calls[0] != resourceguard.DefaultConfig() {
		t.Fatalf("stemsproc resourceguard = %+v, want [%+v]", calls, resourceguard.DefaultConfig())
	}
}
