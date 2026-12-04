package cli

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/bridge"
)

// A status names the process that wrote it, so a job that was killed leaves no "conversion in
// progress" behind (2026-11-29: after a SIGQUIT the stick had no cue write-back until the eject).
// Whoever asks removes the status of a writer that is gone; a new mount takes the file as before.
func TestStatusNamesItsWriterAndAKilledJobsStatusGoes(t *testing.T) {
	if bridge.ProcessStart(os.Getpid()) == 0 {
		t.Skip("no /proc")
	}
	path := filepath.Join(t.TempDir(), "enginex-usb-preparing")
	read := func() (st usbLoadingStatus) {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(b, &st) != nil {
			t.Fatalf("status: %q %v", b, err)
		}
		return st
	}
	job := newUSBLoadingReporter(path, "usb")
	job.state = "importing"
	job.Start()
	st := read()
	if st.PID != os.Getpid() || st.Start == 0 || st.Start != bridge.ProcessStart(os.Getpid()) {
		t.Fatalf("the status does not name its writer: %+v", st)
	}
	if !bridge.ConversionInProgress(path) {
		t.Fatal("a running job's status is no conversion in progress")
	}
	job.Report(3, 24, true)
	if st = read(); st.PID != os.Getpid() || st.Done != 3 {
		t.Fatalf("progress: %+v", st)
	}

	// The job is killed: its status stays, of a process that has ended.
	child := exec.Command(os.Args[0], "-test.run=^$")
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
	st.PID = child.Process.Pid
	writeStatusJSON(path, st)
	// Written just now, it may be a window's last line while the drive's job runs on.
	if !bridge.ConversionInProgress(path) {
		t.Fatal("a status written a moment ago is taken as a killed job's")
	}
	stale := func() {
		t.Helper()
		old := time.Now().Add(-10 * time.Second)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	stale() // nobody has refreshed it: the job is gone
	if bridge.ConversionInProgress(path) {
		t.Fatal("the status of a killed job still says a conversion is in progress")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the killed job's status was not removed: %v", err)
	}

	// Its PID given out again: another process, with another start.
	st.PID, st.Start = os.Getpid(), st.Start+1
	writeStatusJSON(path, st)
	stale()
	if bridge.ConversionInProgress(path) {
		t.Fatal("a later process with the killed job's PID keeps its status alive")
	}

	// The next mount takes the status, and clears its own.
	next := newUSBLoadingReporter(path, "usb")
	next.Start()
	if !bridge.ConversionInProgress(path) {
		t.Fatal("the next mount's status is no conversion in progress")
	}
	next.Done()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the next mount left its status: %v", err)
	}
}
