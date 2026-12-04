package dbhealer

import (
	"context"
	"testing"
)

// #336 S4: The one place that decides: a healthy result without a concluded check is deferred,
// whatever return path produced it, and says why once.
func TestS4ReadyIsOnlyEverTheResultOfAConcludedCheck(t *testing.T) {
	for _, tc := range []struct {
		name          string
		in            Report
		concluded     bool
		open          string
		wantDeferred  bool
		wantCheck     string
		wantWarnings  int
		withErr       bool
		wantUntouched bool
	}{
		{name: "healthy, check concluded", in: Report{Healthy: true}, concluded: true},
		{name: "healthy, check not reached", in: Report{Healthy: true}, wantDeferred: true, wantCheck: "the mount ended before the comparison", wantWarnings: 1},
		{name: "healthy, check left open", in: Report{Healthy: true}, open: "its snapshot manifest cannot be read (x)", wantDeferred: true, wantCheck: "its snapshot manifest cannot be read (x)", wantWarnings: 1},
		{name: "already deferred", in: Report{Healthy: true, BaseHealDeferred: true}, open: "the mount budget ended during the comparison", wantDeferred: true, wantCheck: "the mount budget ended during the comparison"},
		{name: "read-only media", in: Report{Healthy: true, ReadOnly: true}, wantUntouched: true},
		{name: "not healthy", in: Report{}, wantUntouched: true},
		{name: "error", in: Report{Healthy: true}, withErr: true, wantUntouched: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.in
			lc := libraryCheck{concluded: tc.concluded, open: tc.open}
			var err error
			if tc.withErr {
				err = context.Canceled
			}
			for i := 0; i < 2; i++ { // settling twice changes nothing more
				settleLibraryCheck(&r, err, &lc)
			}
			if tc.wantUntouched {
				if r.BaseHealDeferred != tc.in.BaseHealDeferred || r.LibraryCheck != "" || len(r.Warnings) != 0 {
					t.Fatalf("report changed: %+v", r)
				}
				return
			}
			if r.BaseHealDeferred != tc.wantDeferred || r.LibraryCheck != tc.wantCheck || len(r.Warnings) != tc.wantWarnings {
				t.Fatalf("deferred=%v check=%q warnings=%q, want %v %q %d", r.BaseHealDeferred, r.LibraryCheck, r.Warnings, tc.wantDeferred, tc.wantCheck, tc.wantWarnings)
			}
		})
	}
}
