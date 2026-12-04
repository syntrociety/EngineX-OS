package cli

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"testing"

	"github.com/Cd1s/EngineX-OS/pkg/resourceguard"
)

func recordGuardianGuard(t *testing.T) *[]resourceguard.Config {
	t.Helper()
	prev := applyGuardianResourceGuard
	var got []resourceguard.Config
	applyGuardianResourceGuard = func(cfg resourceguard.Config) error {
		got = append(got, cfg)
		return nil
	}
	t.Cleanup(func() { applyGuardianResourceGuard = prev })
	return &got
}

func recordRBBridgeGuard(t *testing.T) *[]resourceguard.Config {
	t.Helper()
	prev := applyRBBridgeResourceGuard
	var got []resourceguard.Config
	applyRBBridgeResourceGuard = func(cfg resourceguard.Config) error {
		got = append(got, cfg)
		return nil
	}
	t.Cleanup(func() { applyRBBridgeResourceGuard = prev })
	return &got
}

func TestGuardianAppliesMountResourceGuard(t *testing.T) {
	got := recordGuardianGuard(t)
	var out, errOut bytes.Buffer
	_ = Guardian([]string{"--heal-mount", filepath.Join(t.TempDir(), "missing")}, &out, &errOut)
	if len(*got) != 1 || (*got)[0] != resourceguard.MountConfig() {
		t.Fatalf("guardian resourceguard = %+v, want [%+v]", *got, resourceguard.MountConfig())
	}
}

func TestRBBridgeAppliesStageAppropriateResourceGuard(t *testing.T) {
	t.Run("prune-rgb-overviews", func(t *testing.T) {
		got := recordRBBridgeGuard(t)
		_ = RBBridge([]string{"--prune-rgb-overviews", t.TempDir()}, io.Discard)
		if len(*got) != 1 || (*got)[0] != resourceguard.MountConfig() {
			t.Fatalf("prune resourceguard = %+v, want [%+v]", *got, resourceguard.MountConfig())
		}
	})

	t.Run("writeback-cues", func(t *testing.T) {
		got := recordRBBridgeGuard(t)
		_ = RBBridge([]string{"--mount-path", t.TempDir(), "--writeback-cues"}, io.Discard)
		if len(*got) != 1 || (*got)[0] != resourceguard.MountConfig() {
			t.Fatalf("writeback resourceguard = %+v, want [%+v]", *got, resourceguard.MountConfig())
		}
	})

	t.Run("mount-path", func(t *testing.T) {
		got := recordRBBridgeGuard(t)
		_ = RBBridge([]string{"--mount-path", t.TempDir()}, io.Discard)
		if len(*got) != 1 || (*got)[0] != resourceguard.MountConfig() {
			t.Fatalf("mount resourceguard = %+v, want [%+v]", *got, resourceguard.MountConfig())
		}
	})

	t.Run("import-path", func(t *testing.T) {
		got := recordRBBridgeGuard(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_ = runImportJob(ctx, filepath.Join(t.TempDir(), "usb"))
		if len(*got) != 1 || (*got)[0] != resourceguard.DefaultConfig() {
			t.Fatalf("import resourceguard = %+v, want [%+v]", *got, resourceguard.DefaultConfig())
		}
	})

	t.Run("remount", func(t *testing.T) {
		got := recordRBBridgeGuard(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_ = runRemount(ctx, filepath.Join(t.TempDir(), "usb"))
		if len(*got) != 1 || (*got)[0] != resourceguard.DefaultConfig() {
			t.Fatalf("remount resourceguard = %+v, want [%+v]", *got, resourceguard.DefaultConfig())
		}
	})
}
