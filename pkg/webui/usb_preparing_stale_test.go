package webui

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/bridge"
)

// The deck's "importing" banner follows the status file. The status of a job that was killed is
// no conversion: the banner goes at once (not after the file's 30 s), with the file. A status of
// a process that runs is shown as before.
func TestUSBPreparingIgnoresAKilledJobsStatus(t *testing.T) {
	start := bridge.ProcessStart(os.Getpid())
	if start == 0 {
		t.Skip("no /proc")
	}
	path := filepath.Join(t.TempDir(), "preparing")
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir(), USBPreparingPath: path}, nil)
	defer s.Close()

	live := fmt.Sprintf(`{"state":"importing","kind":"usb","owner":"drive-1","pid":%d,"start":%d}`, os.Getpid(), start)
	if err := os.WriteFile(path, []byte(live), 0o644); err != nil {
		t.Fatal(err)
	}
	if on, st := s.usbPreparingState(time.Now()); !on || st == nil || st.State != "importing" {
		t.Fatalf("a running job's status is not shown: %v %+v", on, st)
	}

	child := exec.Command(os.Args[0], "-test.run=^$")
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
	dead := fmt.Sprintf(`{"state":"importing","kind":"usb","owner":"drive-1","pid":%d,"start":1}`, child.Process.Pid)
	if err := os.WriteFile(path, []byte(dead), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Second) // nobody has refreshed it: the job is gone
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if on, st := s.usbPreparingState(time.Now()); on {
		t.Fatalf("the banner of a killed job is still shown: %+v", st)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the killed job's status was not removed: %v", err)
	}
}
