package cli

import (
	"os"
	"runtime/debug"
)

const defaultMemLimitBytes = 48 << 20 // 48 MiB

// applyDefaultMemLimit configures Go's soft memory limit unless GOMEMLIMIT is set externally,
// returning a restore callback for callers/tests that need isolation.
func applyDefaultMemLimit(limitBytes int64) func() {
	if limitBytes <= 0 || os.Getenv("GOMEMLIMIT") != "" {
		return func() {}
	}
	prev := debug.SetMemoryLimit(limitBytes)
	return func() { debug.SetMemoryLimit(prev) }
}
