package bridge

import (
	"testing"
	"testing/synctest"
	"time"
)

// inBubble runs f on a synctest bubble's clock, which moves only while every goroutine waits.
// The windows a mount keeps are measured with time.Now, so a test that asks "does a window of
// 2.25 s still build this library?" or "is the work entered 850 ms after the start?" must not be
// answered by how fast the host happens to run the build: under the race detector on a loaded
// host the same build takes 2 s or 5 s. On the bubble's clock the build costs no time, a sleep
// costs none either, and a window decides on what the code asks of it, not on the machine.
//
// The clock starts in the year 2000 and the stick's files are dated now, so it is first moved to
// the host's date (a sleep in a bubble takes no real time).
func inBubble(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	host := time.Now()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(host.Sub(time.Now()))
		f(t)
	})
}
