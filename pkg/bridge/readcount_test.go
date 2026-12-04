package bridge

import (
	"sync/atomic"
	"testing"
)

// libraryReadsForTest counts the export library reads of every write-back pass from now until
// the test ends. PhasesMS["decrypt"] cannot stand in for it: a pass that reads an export of a few
// kilobytes spends well under a millisecond on a fast host and shows 0, and a few on a busy one,
// so "decrypt == 0" passed or failed with the load of the machine rather than with what the pass
// did. The count does not depend on the clock. Tests that use it must not run in parallel, as the
// hook is shared.
func libraryReadsForTest(t testing.TB) func() int64 {
	t.Helper()
	var n atomic.Int64
	prev := writeBackReadLibsHook
	writeBackReadLibsHook = func() {
		if prev != nil {
			prev()
		}
		n.Add(1)
	}
	t.Cleanup(func() { writeBackReadLibsHook = prev })
	return n.Load
}
