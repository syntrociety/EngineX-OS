package rbstate

import (
	"strings"
	"testing"
)

// #318: sticks imported by 5.3.0.5-r1 (rules 5) and r2 (rules 6) are refreshed once by a build
// of these rules: their stamps differ, and every track's record is of other rules.
func TestRulesRefreshSticksOfRules5And6(t *testing.T) {
	if Rules != 7 {
		t.Fatalf("Rules = %d: raising it again needs the C hook's SC_RBS_RULES and this test with it", Rules)
	}
	if s := Stamp(LayoutMerged, []FileSig{{Rel: "PIONEER/rekordbox/export.pdb", Size: 1, MTimeNS: 1}}, ""); !strings.HasPrefix(s, "v7 ") {
		t.Fatalf("stamp %q does not name rules 7", s)
	}
}
