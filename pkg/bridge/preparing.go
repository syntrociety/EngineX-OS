package bridge

import (
	"bytes"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The mount's status file (/run/enginex-usb-preparing) says "a conversion is in progress" for as
// long as it is there: the deck shows its banner, cue write-back waits. Its writers (the mount
// window, the job, the remount helper: internal/cli) put their process in it. A job that was
// killed cannot remove the file; whoever asks then finds that the writer is gone, and removes it.
// Before this a killed job left the stick without cue write-back until the eject (2026-11-29).

var procRoot = "/proc" // a variable for tests

// statusGrace is how old a status must be before a writer that is gone makes it stale. One status
// file serves a drive's mount window, job and remount helper, each a process of its own: the
// window's last progress line is in the file when the window ends, and the job, which runs on,
// writes its own again within its 2 s refresh. Only a status nobody refreshes is a killed job's.
const statusGrace = 5 * time.Second

// ProcessStart is the start time of process pid in clock ticks since boot (field 22 of its stat
// file), 0 when there is no such process. With the PID it names one process for good: a PID that
// was given out again has another start.
func ProcessStart(pid int) uint64 {
	if pid <= 0 {
		return 0
	}
	b, err := os.ReadFile(procRoot + "/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	// The name (field 2) may hold spaces and brackets: the fields are counted after its last ")".
	at := bytes.LastIndexByte(b, ')')
	if at < 0 {
		return 0
	}
	f := strings.Fields(string(b[at+1:]))
	if len(f) < 20 {
		return 0
	}
	start, err := strconv.ParseUint(f[19], 10, 64) // field 22: the 20th after the name
	if err != nil {
		return 0
	}
	return max(start, 1)
}

// statusWriter is what a status file says of the process that wrote it.
type statusWriter struct {
	PID   int    `json:"pid"`
	Start uint64 `json:"start"`
}

// writerGone reports a status whose writer is known and no longer runs. A status that names no
// process (an earlier build's) is taken as live, as before.
func writerGone(status []byte) bool {
	var w statusWriter
	if json.Unmarshal(bytes.TrimSpace(status), &w) != nil || w.PID <= 0 {
		return false
	}
	now := ProcessStart(w.PID)
	return now == 0 || (w.Start != 0 && now != w.Start)
}

// ConversionInProgress reports the status file at path with a writer that lives, or one written
// within statusGrace. A status whose writer is gone and that nobody has written since is removed,
// under the lock its writers take (path + ".lock"), so a status a new mount writes at the same
// moment stays.
func ConversionInProgress(path string) bool {
	st, err := os.Lstat(path)
	if err != nil {
		return false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return true // there, and unreadable: in progress, as before
	}
	if !writerGone(b) || time.Since(st.ModTime()) < statusGrace {
		return true
	}
	if l, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		defer l.Close()
		_ = syscall.Flock(int(l.Fd()), syscall.LOCK_EX)
	}
	again, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	if st, err = os.Lstat(path); err != nil || !writerGone(again) || time.Since(st.ModTime()) < statusGrace {
		return err == nil // another mount took the status meanwhile
	}
	_ = os.Remove(path)
	return false
}

// ConversionStatusPath is the status file's path on a deck.
func ConversionStatusPath() string { return getUSBPreparingFlagPath() }
