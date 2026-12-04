package cli

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/bridge"
)

const defaultUSBPreparingPath = "/run/enginex-usb-preparing"

type usbLoadingStatus struct {
	State string `json:"state"`
	Kind  string `json:"kind,omitempty"`
	Done  int    `json:"done,omitempty"`
	Total int    `json:"total,omitempty"`
	Error string `json:"error,omitempty"`
	Owner string `json:"owner,omitempty"` // the job that wrote it (newUSBLoadingReporter)
	// The process that wrote it: a status whose writer is gone is no conversion in progress
	// (bridge.ConversionInProgress removes it), so a killed job leaves none behind.
	PID   int    `json:"pid,omitempty"`
	Start uint64 `json:"start,omitempty"`
}

// self is this process as a status names it.
var self = sync.OnceValues(func() (int, uint64) { pid := os.Getpid(); return pid, bridge.ProcessStart(pid) })

func usbLoadingStatusPath() string {
	if p := os.Getenv("ENGINEX_USB_PREPARING_PATH"); p != "" {
		return p
	}
	return defaultUSBPreparingPath
}

// detectMediaKind returns "sd" when mount is backed by /dev/mmcblk* (SD card),
// otherwise "usb".
func detectMediaKind(mount, procMountsPath string) string {
	if procMountsPath == "" {
		if env := os.Getenv("ENGINEX_PROC_MOUNTS"); env != "" {
			procMountsPath = env
		} else {
			procMountsPath = "/proc/mounts"
		}
	}
	data, err := os.ReadFile(procMountsPath)
	if err != nil {
		return "usb"
	}
	cleanMount := filepath.Clean(mount)
	bestLen := 0
	bestDev := ""
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		mp := strings.ReplaceAll(fields[1], `\040`, " ")
		mp = filepath.Clean(mp)
		if cleanMount == mp || strings.HasPrefix(cleanMount, mp+"/") {
			if len(mp) > bestLen {
				bestLen = len(mp)
				bestDev = fields[0]
			}
		}
	}
	if strings.HasPrefix(bestDev, "/dev/mmcblk") {
		return "sd"
	}
	return "usb"
}

type usbLoadingReporter struct {
	mu       sync.Mutex
	path     string
	kind     string
	state    string // "loading" when empty; "importing" for a first import after the mount (#301)
	lastAt   time.Time
	lastDone int
	last     usbLoadingStatus
	owner    string
}

// One status file serves every drive, and each drive's mount, import job and remount write it
// from processes of their own (#301). Start takes the file for a new operation; every later
// write, refresh or clear of a job touches it only while it is still that job's (its owner is
// in the file) or nobody's, and never over another job's error. The file's own lock makes the
// read-then-write of another process wait.
func newUSBLoadingReporter(path, kind string) *usbLoadingReporter {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return &usbLoadingReporter{path: path, kind: kind, owner: hex.EncodeToString(b[:])}
}

// newDriveReporter reports for the drive at mount: its mount, import job and remount, each in a
// process of its own, are one owner, and another drive's are not.
func newDriveReporter(mount string) *usbLoadingReporter {
	r := newUSBLoadingReporter(usbLoadingStatusPath(), detectMediaKind(mount, ""))
	h := fnv.New64a()
	h.Write([]byte(filepath.Clean(mount)))
	r.owner = fmt.Sprintf("drive-%016x", h.Sum64())
	return r
}

// locked runs f under the status files' lock (beside them, shared by every process).
func (r *usbLoadingReporter) locked(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l, err := os.OpenFile(r.path+".lock", os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		defer l.Close()
		_ = syscall.Flock(int(l.Fd()), syscall.LOCK_EX)
	}
	f()
}

// owns reports whether the status at p was written by this reporter.
func (r *usbLoadingReporter) owns(p string) bool {
	b, err := os.ReadFile(p)
	var st usbLoadingStatus
	return err == nil && json.Unmarshal(b, &st) == nil && st.Owner == r.owner
}

// mayWrite: the status is this job's, or nobody's and no other job's error stands.
func (r *usbLoadingReporter) mayWrite() bool {
	if r.owns(r.path) {
		return true
	}
	if _, err := os.Lstat(r.path); err == nil {
		return false
	}
	_, err := os.Lstat(r.path + ".err")
	return err != nil || r.owns(r.path+".err")
}

// Start takes the status for a new operation, over whatever another job left.
func (r *usbLoadingReporter) Start() {
	if r == nil || r.path == "" {
		return
	}
	r.locked(func() {
		_ = os.Remove(r.path + ".err")
		r.lastAt, r.lastDone = time.Time{}, 0
		r.write(usbLoadingStatus{State: r.stateName(), Kind: r.kind})
	})
}

func (r *usbLoadingReporter) stateName() string {
	if r.state == "" {
		return "loading"
	}
	return r.state
}

func (r *usbLoadingReporter) Report(done, total int, force bool) {
	if r == nil || r.path == "" {
		return
	}
	r.locked(func() { r.report(done, total, force) })
}

func (r *usbLoadingReporter) report(done, total int, force bool) {
	now := time.Now()
	st := usbLoadingStatus{State: r.stateName(), Kind: r.kind, Done: done, Total: total}
	if !force && done > 0 && done < total && done-r.lastDone < 100 && now.Sub(r.lastAt) < 200*time.Millisecond {
		if r.last.State != "" {
			r.last = st // the next Refresh writes the latest count (#328)
		}
		return
	}
	if !r.mayWrite() {
		return
	}
	r.lastAt = now
	r.lastDone = done
	r.write(st)
}

// Waiting keeps the converted library visible while decks or network reads delay publication.
func (r *usbLoadingReporter) Waiting() { r.set("waiting") }

// Publishing says the library is converted and a remount is opening it (#301).
func (r *usbLoadingReporter) Publishing() { r.set("publishing") }

func (r *usbLoadingReporter) set(state string) {
	if r == nil || r.path == "" {
		return
	}
	r.locked(func() {
		if r.mayWrite() {
			r.write(usbLoadingStatus{State: state, Kind: r.kind})
		}
	})
}

// Refresh writes the last state again, so the browser keeps showing it: also when the mount's
// hook has removed the file at its end (clear_preparing, #328), but not over the status another
// stick's import or mount wrote since, nor over its error (one status file for every drive).
func (r *usbLoadingReporter) Refresh() {
	if r == nil || r.path == "" {
		return
	}
	r.locked(func() {
		if r.last.State != "" && r.mayWrite() {
			r.write(r.last)
		}
	})
}

func (r *usbLoadingReporter) write(st usbLoadingStatus) {
	st.Owner = r.owner
	st.PID, st.Start = self()
	r.last = st
	writeStatusJSON(r.path, st)
}

func (r *usbLoadingReporter) Done() {
	if r == nil || r.path == "" {
		return
	}
	r.locked(func() {
		r.last = usbLoadingStatus{}
		for _, p := range []string{r.path, r.path + ".err"} {
			if r.owns(p) {
				_ = os.Remove(p)
			}
		}
	})
}

func (r *usbLoadingReporter) Fail(err error) {
	if r == nil || r.path == "" {
		return
	}
	r.locked(func() { r.fail(err) })
}

// FailPublication is a late transition: it cannot replace a newer drive's status/error.
func (r *usbLoadingReporter) FailPublication(err error) {
	if r == nil || r.path == "" {
		return
	}
	r.locked(func() {
		if r.mayWrite() {
			r.fail(err)
		}
	})
}

func (r *usbLoadingReporter) fail(err error) {
	r.last = usbLoadingStatus{}
	_ = os.Remove(r.path) // the error is the latest word, whoever wrote the status
	msg := ""
	if err != nil {
		msg = strings.Join(strings.Fields(err.Error()), " ")
		if len(msg) > 160 {
			msg = msg[:157] + "..."
		}
	}
	writeStatusJSON(r.path+".err", usbLoadingStatus{
		State: "error",
		Kind:  r.kind,
		Error: msg,
		Owner: r.owner,
	})
}

func writeStatusJSON(path string, st usbLoadingStatus) {
	dir := filepath.Dir(path)
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return
	}
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".enginex-usb-prep-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	if err := os.Rename(tmpName, path); err != nil {
		return
	}
	cleanup = false
}
