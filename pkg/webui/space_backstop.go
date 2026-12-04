package webui

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

const backstopBlockLimit = 4096

var (
	evictableStreamRE = regexp.MustCompile(`^((netease-|soundcloud-|beatport-)?\d+\.(flac|mp3|mp4)|spotify-[A-Za-z0-9]+\.(ogg|flac|mp3|mp4)|applemusic-(i\.)?[A-Za-z0-9]+\.flac|nas-[0-9a-f]{64}\.[^/]*|subsonic-[A-Za-z0-9_-]*\.[^/]*)$`)
	activeWorkMu      sync.Mutex
	activeWorkDirs    = map[string]int{}
)

// registerActiveWorkDir marks an in-flight OTA/install scratch directory so
// concurrent ENOSPC space reclamation never deletes an active update.
func registerActiveWorkDir(dir string) func() {
	clean := filepath.Clean(dir)
	resolved := clean
	if r, err := filepath.EvalSymlinks(clean); err == nil {
		resolved = r
	}
	activeWorkMu.Lock()
	activeWorkDirs[clean]++
	if resolved != clean {
		activeWorkDirs[resolved]++
	}
	activeWorkMu.Unlock()
	return func() {
		activeWorkMu.Lock()
		for _, k := range []string{clean, resolved} {
			if n := activeWorkDirs[k]; n <= 1 {
				delete(activeWorkDirs, k)
			} else {
				activeWorkDirs[k] = n - 1
			}
		}
		activeWorkMu.Unlock()
	}
}

func pathMatchesOrInside(base, target string) bool {
	base = filepath.Clean(base)
	target = filepath.Clean(target)
	return target == base || strings.HasPrefix(target, base+string(filepath.Separator))
}

func leaveLockHeld(customDir string) bool {
	dataRoot := filepath.Dir(filepath.Clean(customDir))
	candidates := []string{
		filepath.Join(dataRoot, ".enginex-leave.lock"),
		filepath.Join(filepath.Dir(dataRoot), "run", "enginex-leave.lock"),
		"/run/enginex-leave.lock",
	}
	seen := map[string]bool{}
	for _, lp := range candidates {
		if seen[lp] {
			continue
		}
		seen[lp] = true
		f, err := os.OpenFile(lp, os.O_RDONLY, 0)
		if err != nil {
			continue
		}
		err = unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
		if err == nil {
			_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		}
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return true
		}
	}
	return false
}

func isWorkDirInUse(customDir, dir string) bool {
	clean := filepath.Clean(dir)
	resolved := clean
	if r, err := filepath.EvalSymlinks(clean); err == nil {
		resolved = r
	}

	activeWorkMu.Lock()
	for active := range activeWorkDirs {
		if pathMatchesOrInside(clean, active) || pathMatchesOrInside(resolved, active) {
			activeWorkMu.Unlock()
			return true
		}
	}
	activeWorkMu.Unlock()

	if pidBytes, err := os.ReadFile(filepath.Join(clean, ".pid")); err == nil {
		if pid, perr := strconv.Atoi(strings.TrimSpace(string(pidBytes))); perr == nil && pid > 0 {
			if kerr := unix.Kill(pid, 0); kerr == nil || errors.Is(kerr, unix.EPERM) {
				return true
			}
		}
	}

	if leaveLockHeld(customDir) {
		return true
	}

	cwds, _ := filepath.Glob("/proc/[0-9]*/cwd")
	for _, cwdLink := range cwds {
		procDir := filepath.Dir(cwdLink)
		if filepath.Base(procDir) == strconv.Itoa(os.Getpid()) {
			continue
		}
		if target, err := os.Readlink(cwdLink); err == nil {
			if pathMatchesOrInside(clean, target) || pathMatchesOrInside(resolved, target) {
				return true
			}
		}
		if raw, err := os.ReadFile(filepath.Join(procDir, "cmdline")); err == nil {
			for _, arg := range bytes.Split(raw, []byte{0}) {
				s := string(arg)
				if s == "" {
					continue
				}
				if pathMatchesOrInside(clean, s) || pathMatchesOrInside(resolved, s) {
					return true
				}
			}
		}
	}
	return false
}

// writeSettingsErrForTest lets tests inject ENOSPC during temporary settings allocation.
var writeSettingsErrForTest func(dir string) error

func isNoSpace(err error) bool {
	return errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT)
}

func lowSpace(dir string) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil || st.Bsize <= 0 {
		return false
	}
	avail := uint64(st.Bavail) * uint64(st.Bsize)
	total := uint64(st.Blocks) * uint64(st.Bsize)
	return total < 512<<20 || avail < 64<<20
}

func customDirFromUIDir(uiDir string) string {
	clean := filepath.Clean(uiDir)
	if filepath.Base(clean) == "ui" {
		return filepath.Dir(clean)
	}
	return ""
}

func customDirFromStatePath(path string) string {
	stateDir := filepath.Dir(filepath.Clean(path))
	if filepath.Base(stateDir) == "state" {
		return filepath.Dir(stateDir)
	}
	return ""
}

func mountedPathsMap() map[string]bool {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	mounts := make(map[string]bool)
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		sep := -1
		for i := 6; i < len(fields); i++ {
			if fields[i] == "-" {
				sep = i
				break
			}
		}
		if sep < 0 {
			continue
		}
		mounts[filepath.Clean(fields[4])] = true
	}
	return mounts
}

func hasMountUnder(mounts map[string]bool, p string) bool {
	clean := filepath.Clean(p)
	if mounts[clean] {
		return true
	}
	prefix := clean + string(filepath.Separator)
	for m := range mounts {
		if strings.HasPrefix(m, prefix) {
			return true
		}
	}
	return false
}

func sameDeviceTreeRemove(rootDev uint64, mounts map[string]bool, p string, fileOnly bool) {
	info, err := os.Lstat(p)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || uint64(st.Dev) != rootDev {
		return
	}
	if hasMountUnder(mounts, p) {
		return
	}
	if fileOnly || !info.IsDir() {
		if info.Mode().IsRegular() || !info.IsDir() {
			_ = os.Remove(p)
		}
		return
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return
	}
	for _, ent := range entries {
		sameDeviceTreeRemove(rootDev, mounts, filepath.Join(p, ent.Name()), false)
	}
	if !hasMountUnder(mounts, p) {
		_ = os.Remove(p)
	}
}

// reapRebuildable deletes only regenerable EngineX caches, partial downloads, and stale
// atomic temp files/workdirs under customDir, preserving active install/OTA workdirs,
// user files, settings, and databases untouched.
func reapRebuildable(customDir string) {
	if customDir == "" {
		return
	}
	rootInfo, err := os.Lstat(customDir)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return
	}
	rootSt, ok := rootInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	rootDev := uint64(rootSt.Dev)
	mounts := mountedPathsMap()

	workdirPatterns := []string{
		".prepare.*", ".bundle.*", ".img-install.*", ".ota-*",
		filepath.Join("ui", ".install.*"),
	}
	for _, pat := range workdirPatterns {
		matches, _ := filepath.Glob(filepath.Join(customDir, pat))
		for _, m := range matches {
			if isWorkDirInUse(customDir, m) {
				continue
			}
			sameDeviceTreeRemove(rootDev, mounts, m, false)
		}
	}

	patterns := []string{
		filepath.Join("ui", ".settings-*"),
		filepath.Join("ui", ".ui-scale-*"),
		filepath.Join("ui", "qml-cache"),
		filepath.Join("bin", "enginex-suite.*.tmp"),
		filepath.Join("cache", "browse-v1"),
		filepath.Join("Stream", ".part-*"),
		filepath.Join("Stream", ".deemix-*.part"),
		filepath.Join("settings-copy", ".settings-copy-*"),
		filepath.Join("shadow-v3", ".fetch-*"),
		filepath.Join("shadow-v3", "*", ".fetch-*"),
		filepath.Join("shadow-v3", "*", "*", ".fetch-*"),
	}
	for _, pat := range patterns {
		matches, _ := filepath.Glob(filepath.Join(customDir, pat))
		for _, m := range matches {
			sameDeviceTreeRemove(rootDev, mounts, m, false)
		}
	}

	// Evict all cached streaming files (oldest mtime first) when disk is full,
	// leaving non-evictable owner audio untouched.
	streamDir := filepath.Join(customDir, "Stream")
	if info, err := os.Lstat(streamDir); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 && !mounts[filepath.Clean(streamDir)] {
		if entries, err := os.ReadDir(streamDir); err == nil {
			type item struct {
				path    string
				modUnix int64
			}
			var items []item
			for _, ent := range entries {
				if !evictableStreamRE.MatchString(ent.Name()) {
					continue
				}
				fi, err := ent.Info()
				if err != nil || !fi.Mode().IsRegular() {
					continue
				}
				items = append(items, item{filepath.Join(streamDir, ent.Name()), fi.ModTime().UnixNano()})
			}
			sort.Slice(items, func(i, j int) bool { return items[i].modUnix < items[j].modUnix })
			for _, it := range items {
				sameDeviceTreeRemove(rootDev, mounts, it.path, true)
			}
		}
	}

	logsDir := filepath.Join(customDir, "logs")
	if info, err := os.Lstat(logsDir); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 && !mounts[filepath.Clean(logsDir)] {
		latestBytes, _ := os.ReadFile(filepath.Join(customDir, "ui", "boot-report-latest"))
		latest := filepath.Base(strings.TrimSpace(string(latestBytes)))
		pruneBootReports(logsDir, latest, 2)
	}
}

func pruneBootReports(logsDir, keepLatest string, keepCount int) {
	if keepCount < 1 {
		return
	}
	entries, err := os.ReadDir(logsDir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		if e.Type()&os.ModeSymlink != 0 || !e.Type().IsRegular() {
			continue
		}
		if bootReportName.MatchString(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) <= keepCount {
		return
	}
	for _, name := range names[:len(names)-keepCount] {
		if name == keepLatest {
			continue
		}
		_ = os.Remove(filepath.Join(logsDir, name))
	}
}

func retryAfterReap(customDir string, fn func() error) error {
	err := fn()
	if err != nil && isNoSpace(err) && customDir != "" {
		reapRebuildable(customDir)
		err = fn()
	}
	return err
}

func writeAtomicTemp(dir, prefix, target string, data []byte, perm os.FileMode) error {
	if writeSettingsErrForTest != nil {
		if err := writeSettingsErrForTest(dir); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, prefix)
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), perm)
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), target)
}

// overwriteExistingBlock updates a small regular file within its already-allocated first
// 4 KiB filesystem block when ENOSPC leaves zero free blocks for a temp copy.
func overwriteExistingBlock(path string, data []byte) error {
	if len(data) > backstopBlockLimit {
		return unix.ENOSPC
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return unix.ENOSPC
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if n, err := f.WriteAt(data, 0); err != nil {
		return err
	} else if n != len(data) {
		return unix.ENOSPC
	}
	if err := f.Truncate(int64(len(data))); err != nil {
		return err
	}
	return f.Sync()
}

func writeSettingsWithBackstop(uiDir, path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	writeOnce := func() error {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		return writeAtomicTemp(dir, ".settings-*", path, data, perm)
	}
	err := retryAfterReap(customDirFromUIDir(uiDir), writeOnce)
	runDir := bootRunDir(uiDir)
	if err == nil {
		if runDir != "" {
			_ = os.Remove(filepath.Join(runDir, filepath.Base(path)))
		}
		return nil
	}
	if isNoSpace(err) {
		if oerr := overwriteExistingBlock(path, data); oerr == nil {
			if runDir != "" {
				_ = os.Remove(filepath.Join(runDir, filepath.Base(path)))
			}
			return nil
		}
		if runDir != "" && os.MkdirAll(runDir, 0o755) == nil {
			fallback := filepath.Join(runDir, filepath.Base(path))
			if rerr := writeAtomicTemp(runDir, ".settings-*", fallback, data, perm); rerr == nil {
				return nil
			}
		}
	}
	return err
}

func readSettingsBytes(uiDir string) ([]byte, error) {
	primaryPath := filepath.Join(uiDir, "settings.conf")
	primary, err := os.ReadFile(primaryPath)
	runDir := bootRunDir(uiDir)
	if runDir == "" {
		return primary, err
	}
	fallbackPath := filepath.Join(runDir, "settings.conf")
	fallback, ferr := os.ReadFile(fallbackPath)
	if ferr != nil {
		return primary, err
	}
	if err != nil {
		return fallback, nil
	}
	pInfo, pErr := os.Stat(primaryPath)
	rInfo, rErr := os.Stat(fallbackPath)
	if pErr == nil && rErr == nil && rInfo.ModTime().After(pInfo.ModTime()) {
		return fallback, nil
	}
	return primary, err
}
