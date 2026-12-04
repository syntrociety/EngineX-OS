package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	"github.com/Cd1s/EngineX-OS/pkg/bridge"
)

func rbOnDemandTestEnabled() bool {
	return rbOnDemandEnabled()
}

func TestRBBridgeMountSkipsDjayScanOnRekordboxSticks(t *testing.T) {
	calls := 0
	prev := syncDjayFunc
	syncDjayFunc = func(mount string) error {
		calls++
		return prev(mount)
	}
	defer func() { syncDjayFunc = prev }()

	rbStick := t.TempDir()
	testfixture.Export(t, rbStick)

	runMount := func(dir string) bridge.MountResult {
		t.Helper()
		var out bytes.Buffer
		if err := RBBridge([]string{"--mount-path", dir}, &out); err != nil {
			t.Fatalf("RBBridge(%s): %v", dir, err)
		}
		var res bridge.MountResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatalf("decode MountResult %q: %v", out.String(), err)
		}
		return res
	}

	// First rekordbox insert builds the library: must not touch djay discovery.
	if res := runMount(rbStick); res.Bypassed || res.Added == 0 {
		t.Fatalf("first insert = %+v, want non-bypassed with Added > 0", res)
	}
	if calls != 0 {
		t.Fatalf("syncDjayFunc called %d times on first rekordbox insert, want 0", calls)
	}

	// Settle the library (apply staged rows on non-OnDemand platforms if needed), then re-insert:
	// Bypassed=true with snapshot present must still skip djay.
	if _, err := bridge.FillInBackground(context.Background(), rbStick, bridge.FillOptions{OnDemand: rbOnDemandTestEnabled()}); err != nil {
		t.Fatalf("FillInBackground: %v", err)
	}
	res := runMount(rbStick)
	if !res.Bypassed {
		res = runMount(rbStick)
	}
	if !res.Bypassed {
		t.Fatalf("settled re-insert = %+v, want Bypassed=true", res)
	}
	if calls != 0 {
		t.Fatalf("syncDjayFunc called %d times on settled rekordbox re-insert, want 0", calls)
	}

	// Plain non-rekordbox mount runs djay discovery after Bypassed.
	other := t.TempDir()
	if res := runMount(other); !res.Bypassed {
		t.Fatalf("non-rekordbox mount = %+v, want Bypassed=true", res)
	}
	if calls != 1 {
		t.Fatalf("syncDjayFunc called %d times on non-rekordbox mount, want 1", calls)
	}
}
