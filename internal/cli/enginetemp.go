package cli

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Engine copies each track it loads from a stream (and some local files and
// .stems) into this directory and never removes the copies: 1.3 GB of repeats
// had piled up by 2026-11-04. A new Engine run copies again rather than reuse them.
const (
	engineTempDir           = "/data/inMusicTempFiles"
	engineTempBudget        = 1 << 30 // copies kept from Engine's current run
	engineTempMinFree       = 1 << 30
	engineTempGrace         = 15 * time.Minute // keep newly finished closed copies until Reader/Streamer opens them
	engineTempEmergencyFree = 128 << 20        // only evict protected copies if free space hits an emergency floor
)

// cleanEngineTemp removes copies no process has open: all of those from earlier
// Engine runs, and the oldest evictable copies of the current run while the
// directory exceeds budget or its volume has less than minFree left. Newly
// finished copies of the current run (within engineTempGrace) and copies whose
// source basename matches an open non-DB media fd in Engine stay protected so a
// paused/cued deck's first airCachedFile::read() never finds its copy unlinked.
func cleanEngineTemp(dir, proc string, budget, minFree int64) (removed int, freed int64) {
	return cleanEngineTempAt(dir, proc, budget, minFree, time.Now())
}

func cleanEngineTempAt(dir, proc string, budget, minFree int64, now time.Time) (removed int, freed int64) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0
	}
	running, start, open, openSourceBase := engineState(dir, proc)
	type file struct {
		path string
		size int64
		mod  time.Time
	}
	var evictable, protected []file
	var total int64
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		total += info.Size()
		if open[path] {
			continue
		}
		// When no Engine runs (!running), every closed copy is a leftover; when Engine runs with a
		// known start time, copies older than start belong to an earlier run. If Engine runs with
		// an unknown start time (start.IsZero()), skip this branch so grace and open-fd guards hold.
		if !running || (!start.IsZero() && info.ModTime().Before(start)) {
			if os.Remove(path) == nil {
				removed++
				freed += info.Size()
				total -= info.Size()
			}
			continue
		}
		_, base, hasPrefix := strings.Cut(e.Name(), "_")
		isProtected := (hasPrefix && openSourceBase[base]) || now.Sub(info.ModTime()) < engineTempGrace
		if isProtected {
			protected = append(protected, file{path, info.Size(), info.ModTime()})
		} else {
			evictable = append(evictable, file{path, info.Size(), info.ModTime()})
		}
	}
	short := func(floor int64) bool {
		var st syscall.Statfs_t
		return floor > 0 && syscall.Statfs(dir, &st) == nil && int64(st.Bavail)*int64(st.Bsize) < floor
	}
	evictFrom := func(list []file, stop func() bool) {
		sort.Slice(list, func(i, j int) bool { return list[i].mod.Before(list[j].mod) })
		for _, f := range list {
			if stop() {
				break
			}
			if os.Remove(f.path) == nil {
				removed++
				freed += f.size
				total -= f.size
			}
		}
	}
	evictFrom(evictable, func() bool { return total <= budget && !short(minFree) })
	if minFree > 0 {
		emergencyFloor := min(minFree, engineTempEmergencyFree)
		if short(emergencyFloor) {
			evictFrom(protected, func() bool { return !short(emergencyFloor) })
		}
	}
	return removed, freed
}

func isEngineSourceFD(dir, link string) bool {
	if !strings.HasPrefix(link, "/") || filepath.Dir(link) == dir {
		return false
	}
	for _, p := range []string{"/dev/", "/proc/", "/sys/", "/run/"} {
		if strings.HasPrefix(link, p) {
			return false
		}
	}
	low := strings.ToLower(link)
	for _, suf := range []string{".db", ".db-wal", ".db-shm", ".db-journal", ".log", ".conf"} {
		if strings.HasSuffix(low, suf) {
			return false
		}
	}
	return filepath.Base(link) != ""
}

// engineState returns whether Engine is running, when the running Engine started (zero if none
// runs or its start time could not be read), which files in dir any process holds open, and
// basenames of source files Engine currently keeps open outside dir.
func engineState(dir, proc string) (bool, time.Time, map[string]bool, map[string]bool) {
	open := map[string]bool{}
	openSourceBase := map[string]bool{}
	running := false
	unknownStart := false
	var start time.Time
	pids, _ := os.ReadDir(proc)
	for _, p := range pids {
		if _, err := strconv.Atoi(p.Name()); err != nil {
			continue
		}
		base := filepath.Join(proc, p.Name())
		// Engine's thread is named EMain; its command line is the stable mark.
		cmd, _ := os.ReadFile(filepath.Join(base, "cmdline"))
		exe, _, _ := bytes.Cut(cmd, []byte{0})
		isEngine := string(exe) == "/usr/Engine/Engine"
		if isEngine {
			running = true
			if t := startTime(proc, base); t.IsZero() {
				unknownStart = true
			} else if t.After(start) {
				start = t
			}
		}
		fds, _ := os.ReadDir(filepath.Join(base, "fd"))
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join(base, "fd", fd.Name()))
			if err != nil {
				continue
			}
			if filepath.Dir(link) == dir {
				open[link] = true
			} else if isEngine && isEngineSourceFD(dir, link) {
				openSourceBase[filepath.Base(link)] = true
			}
		}
	}
	if unknownStart {
		start = time.Time{}
	}
	return running, start, open, openSourceBase
}

// startTime reads field 22 of <base>/stat (clock ticks after boot, USER_HZ 100).
// An unreadable time returns zero (unknown), so callers fall back to grace and open-fd checks.
func startTime(proc, base string) time.Time {
	stat, _ := os.ReadFile(filepath.Join(base, "stat"))
	sys, _ := os.ReadFile(filepath.Join(proc, "stat"))
	var ticks, btime int64
	if i := bytes.LastIndexByte(stat, ')'); i >= 0 {
		if f := strings.Fields(string(stat[i+1:])); len(f) > 19 {
			ticks, _ = strconv.ParseInt(f[19], 10, 64)
		}
	}
	for _, line := range strings.Split(string(sys), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			btime, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		}
	}
	if ticks <= 0 || btime <= 0 {
		return time.Time{}
	}
	return time.Unix(btime, 0).Add(time.Duration(ticks) * time.Second / 100)
}

func watchEngineTemp(ctx context.Context) {
	for {
		if n, freed := cleanEngineTemp(engineTempDir, "/proc", engineTempBudget, engineTempMinFree); n > 0 {
			log.Printf("stream-sync: removed %d unused Engine temp copies (%d MiB)", n, freed>>20)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Minute):
		}
	}
}
