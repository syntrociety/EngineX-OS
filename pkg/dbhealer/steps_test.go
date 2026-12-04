package dbhealer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
)

// The step recorder behind engine-guardian's one line per mount heal.

func TestHealStepsRecordHowEachStepEnded(t *testing.T) {
	st := &healSteps{}
	st.begin(HealStepPaths)
	st.end(HealDone, 3, "", "normalized=%d remaining=%d", 3, 0)
	st.begin(HealStepLibrary)
	st.stop(HealDeferred, stepBudgetEnded)
	st.skip(HealDeferred, stepBudgetEnded, HealStepArtwork, HealStepOverviews)
	st.skip(HealSkipped, "no hm.db on this volume", HealStepHistory)
	steps := st.finish(nil)

	want := []HealStep{
		{Name: HealStepPaths, Status: HealDone, Ran: true, Changed: 3, Detail: "normalized=3 remaining=0"},
		{Name: HealStepLibrary, Status: HealDeferred, Ran: true, Note: stepBudgetEnded},
		{Name: HealStepArtwork, Status: HealDeferred, Note: stepBudgetEnded},
		{Name: HealStepOverviews, Status: HealDeferred, Note: stepBudgetEnded},
		{Name: HealStepHistory, Status: HealSkipped, Note: "no hm.db on this volume"},
	}
	if len(steps) != len(want) {
		t.Fatalf("%d steps, want %d: %+v", len(steps), len(want), steps)
	}
	for i, w := range want {
		got := steps[i]
		if !got.Ran && got.Took != 0 {
			t.Errorf("step %s did not run and has a duration", got.Name)
		}
		got.Took = 0
		if got != w {
			t.Errorf("step %d: %+v, want %+v", i, got, w)
		}
	}
}

func TestHealStepsCloseAStepTheHealLeftOpen(t *testing.T) {
	st := &healSteps{}
	st.begin(HealStepLibrary)
	steps := st.finish(errors.New("disk I/O error"))
	if len(steps) != 1 || steps[0].Status != HealFailed || steps[0].Note != "stopped: disk I/O error" || !steps[0].Ran {
		t.Fatalf("a step the heal failed in: %+v", steps)
	}

	st = &healSteps{}
	st.begin(HealStepPaths)
	st.begin(HealStepLibrary) // the step before was never closed
	steps = st.finish(nil)
	if len(steps) != 2 || steps[0].Status != HealDeferred || steps[1].Status != HealDeferred || steps[1].Note != "stopped before its end" {
		t.Fatalf("steps left open: %+v", steps)
	}

	var none *healSteps // a caller that does not report steps
	none.begin(HealStepPaths)
	none.end(HealDone, 1, "", "x=%d", 1)
	none.stop(HealDeferred, "x")
	none.skip(HealSkipped, "x", HealStepHistory)
	if got := none.finish(nil); got != nil {
		t.Fatalf("a nil recorder returned %+v", got)
	}
}

// A mount heal says which of its steps ran. The steps are for the log line only: the JSON
// report is unchanged.
func TestMountHealRecordsItsSteps(t *testing.T) {
	_, mount, db := testlibrary.Create(t)
	if _, err := db.Exec(`INSERT INTO Track(id,path,filename,fileBytes,isAnalyzed) VALUES(1,'../Music/a.mp3','a.mp3',1,0)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, dataOnly := range []bool{true, false} {
		r, err := HealMountWithOptions(context.Background(), mount, MountOptions{DataOnly: dataOnly})
		if err != nil || !r.Healthy {
			t.Fatalf("data-only=%v: healthy=%v err=%v", dataOnly, r.Healthy, err)
		}
		// The full heal runs the path pass inside the library step's transaction and
		// records it after that step.
		names := []string{HealStepPaths, HealStepLibrary, HealStepArtwork, HealStepOverviews, HealStepHistory}
		if !dataOnly {
			names = []string{HealStepLibrary, HealStepPaths, HealStepArtwork, HealStepOverviews, HealStepHistory}
		}
		if len(r.Steps) != len(names) {
			t.Fatalf("data-only=%v: steps %+v, want %v", dataOnly, r.Steps, names)
		}
		for i, step := range r.Steps {
			if step.Name != names[i] {
				t.Fatalf("data-only=%v: step %d is %q, want %q (%+v)", dataOnly, i, step.Name, names[i], r.Steps)
			}
			if step.Name == HealStepHistory {
				if step.Ran || step.Status != HealSkipped || step.Note != "no hm.db on this volume" {
					t.Errorf("data-only=%v: history without hm.db: %+v", dataOnly, step)
				}
				continue
			}
			if !step.Ran || step.Status != HealDone || step.Detail == "" {
				t.Errorf("data-only=%v: step %+v did not run to its end with its counts", dataOnly, step)
			}
		}
		raw, err := json.Marshal(r)
		var keys map[string]json.RawMessage
		if err == nil {
			err = json.Unmarshal(raw, &keys)
		}
		for key := range keys {
			if strings.EqualFold(key, "steps") {
				t.Fatalf("the steps reached the JSON report: %s", raw)
			}
		}
		if err != nil {
			t.Fatalf("JSON report: %s (%v)", raw, err)
		}
	}
}
