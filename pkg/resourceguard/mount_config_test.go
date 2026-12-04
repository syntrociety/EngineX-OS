//go:build linux

package resourceguard

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestMountConfigUsesBatchPolicyOffAudioCores(t *testing.T) {
	cfg := MountConfig()
	if cfg.CPU != 3 || !cfg.SchedBatch || cfg.SchedIdle || cfg.Nice != 10 || !cfg.IOBestEffortLowest || cfg.IOIdle {
		t.Fatalf("MountConfig() = %+v, want CPU=3 SchedBatch=true Nice=10 IOBestEffortLowest=true", cfg)
	}
	if cfg.ThrottleWork != 0 || cfg.ThrottleSleep != 0 {
		t.Fatalf("MountConfig() should not throttle mount path: %+v", cfg)
	}

	g := New(cfg)
	var inside []int
	var policy uint32
	if err := g.Run(context.Background(), func(*Throttle) error {
		inside = currentCPUs(0)
		attr, err := unix.SchedGetAttr(0, 0)
		if err != nil {
			return err
		}
		policy = attr.Policy
		return nil
	}); err != nil {
		t.Fatalf("Run(MountConfig): %v", err)
	}

	if runtime.NumCPU() >= 4 {
		allowed := false
		for _, c := range currentCPUs(0) {
			if c == 3 {
				allowed = true
				break
			}
		}
		if allowed && (len(inside) != 1 || inside[0] != 3) {
			t.Fatalf("worker cpus = %v, want [3]", inside)
		}
	}
	if policy != schedPolicyBatch {
		t.Fatalf("policy = %d, want SCHED_BATCH (%d)", policy, schedPolicyBatch)
	}
	rep := g.LastReport()
	if !rep.SchedBatch || rep.Nice != 10 || !rep.IOBestEffortLowest {
		t.Fatalf("report = %+v", rep)
	}
	if s := rep.String(); !strings.Contains(s, "sched_batch=true") || !strings.Contains(s, "io_be_lowest=true") {
		t.Fatalf("unexpected report string %q", s)
	}
	before := currentCPUs(0)
	if len(before) == 0 {
		t.Fatal("caller cpuset unexpectedly empty")
	}
}
