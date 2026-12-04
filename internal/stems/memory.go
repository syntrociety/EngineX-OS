package stems

import (
	"bufio"
	"bytes"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// availableMemory is how much memory the computer can give a new render without swapping: Linux's MemAvailable,
// macOS's free, inactive, speculative and purgeable pages. ok is false where it cannot tell (then nothing is refused).
// systemMemory is per OS (memory_linux.go, memory_darwin.go, memory_other.go), so the macOS vm_stat call sits only in
// a file built for macOS: the release gate's scan of the tools the deck's suite runs (SUITE_CMDS in release-gate.sh)
// skips files built only for another OS. Tests stub availableMemory.
var availableMemory = systemMemory

func memAvailable(f *os.File) (uint64, bool) {
	s := bufio.NewScanner(f)
	for s.Scan() {
		if v, ok := strings.CutPrefix(s.Text(), "MemAvailable:"); ok {
			kb, err := strconv.ParseUint(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "kB")), 10, 64)
			return kb << 10, err == nil
		}
	}
	return 0, false
}

var vmStatPage = regexp.MustCompile(`page size of (\d+) bytes`)

// vmStatAvailable reads macOS vm_stat: the pages a new process can have without paging anything out.
func vmStatAvailable(out []byte) (uint64, bool) {
	m := vmStatPage.FindSubmatch(out)
	if m == nil {
		return 0, false
	}
	page, _ := strconv.ParseUint(string(m[1]), 10, 64)
	var pages uint64
	found := 0
	for _, line := range bytes.Split(out, []byte("\n")) {
		name, value, ok := strings.Cut(string(line), ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(name) {
		case "Pages free", "Pages inactive", "Pages speculative", "Pages purgeable":
			n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(value), "."), 10, 64)
			if err != nil {
				return 0, false
			}
			pages += n
			found++
		}
	}
	return pages * page, found == 4 && page > 0
}
