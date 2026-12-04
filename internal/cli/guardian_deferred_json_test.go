package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// #336 S4, the batch-8 PE re-check's third finding: a data-only mount that ran out of its
// budget exited 0 with "healthy":true and nothing in the JSON said that it was deferred.
// The caller must be able to tell a deferred mount from a ready one.
func TestGuardianJSONSaysWhenAMountIsDeferred(t *testing.T) {
	mount := mountWithNFDTracks(t, 130)
	var out, errOut bytes.Buffer
	if code := Guardian([]string{"--heal-mount", mount, "--data-only", "--timeout", "10ms"}, &out, &errOut); code != 0 {
		t.Fatalf("soft data-only deadline code=%d out=%s err=%s", code, &out, &errOut)
	}
	var results []guardianResult
	if err := json.Unmarshal(out.Bytes(), &results); err != nil || len(results) != 1 || !results[0].Healthy {
		t.Fatalf("result=%s err=%v", &out, err)
	}
	if results[0].PathsNormalized >= 130 {
		t.Skip("this host finished the whole mount inside 10 ms, so nothing was deferred")
	}
	if !results[0].BaseHealDeferred || !strings.Contains(out.String(), `"deferred":true`) {
		t.Fatalf("a mount that stopped at its budget does not say so in its JSON: %s", &out)
	}
	if results[0].LibraryCheck == "" || !strings.Contains(out.String(), `"library_check":"`) {
		t.Fatalf("the deferred mount does not say whether the library was compared: %s", &out)
	}

	out.Reset()
	if code := Guardian([]string{"--heal-mount", mount, "--data-only", "--timeout", "30s"}, &out, &errOut); code != 0 {
		t.Fatalf("second pass code=%d out=%s err=%s", code, &out, &errOut)
	}
	var second []guardianResult // a fresh value: absent keys must not keep the first pass's fields
	if err := json.Unmarshal(out.Bytes(), &second); err != nil || len(second) != 1 || !second[0].Healthy {
		t.Fatalf("second pass result=%s err=%v", &out, err)
	}
	if second[0].BaseHealDeferred || strings.Contains(out.String(), `"deferred"`) || strings.Contains(out.String(), `"library_check"`) {
		t.Fatalf("a finished mount is reported deferred: %s", &out)
	}
}
