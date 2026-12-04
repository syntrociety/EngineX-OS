//go:build !linux && !darwin

package stems

// systemMemory cannot tell on other systems; then no render is refused for memory.
func systemMemory() (uint64, bool) { return 0, false }
