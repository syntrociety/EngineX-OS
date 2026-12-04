package stems

import "os"

// systemMemory reads Linux's MemAvailable (the deck, and a Linux renderer).
func systemMemory() (uint64, bool) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, false
	}
	defer f.Close()
	return memAvailable(f)
}
