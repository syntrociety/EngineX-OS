package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/dbhealer"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
)

// healLog is what one mount heal did. engine-guardian logs it as exactly one line on
// stderr, also when the heal found nothing to do or failed. On a deck the mount hook runs
// the heal as a child of edisksd, so the line is in edisksd.service's journal:
//
//	journalctl -u edisksd -g "engine-guardian: heal"
//
// Before this line a heal left only its JSON report there, with no step and no time, and
// a scattering of notes that appeared only when something changed (#336).
type healLog struct {
	mount    string
	dataOnly bool
	budget   time.Duration // --timeout; 0: none
	took     time.Duration

	queuedRan  bool
	queued     int
	queuedErr  error
	queuedTook time.Duration

	report dbhealer.Report
	err    error // the heal's own result, or why it did not start

	mp3     *enginedb.MP3GridReport
	mp3Err  error
	mp3Took time.Duration
	mp3Why  string // why the MP3 grid fix did not run
}

// healLogSteps is the order the heal's own steps are printed in.
var healLogSteps = []string{
	dbhealer.HealStepPaths, dbhealer.HealStepLibrary, dbhealer.HealStepArtwork,
	dbhealer.HealStepOverviews, dbhealer.HealStepHistory,
}

func logDuration(d time.Duration) string {
	if d < time.Millisecond {
		return d.Round(time.Microsecond).String()
	}
	return d.Round(time.Millisecond).String()
}

// oneLine keeps an error or a warning from breaking the line in two.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// line is the one summary line, without the newline.
func (h healLog) line() string {
	var b strings.Builder
	result := "ok"
	if h.err != nil {
		result = "failed (" + oneLine(h.err.Error()) + ")"
	}
	mode := "full"
	if h.dataOnly {
		mode = "data-only"
	}
	budget := ""
	if h.budget > 0 {
		budget = " of " + logDuration(h.budget)
	}
	fmt.Fprintf(&b, "engine-guardian: heal %q: %s in %s%s (%s)", h.mount, result, logDuration(h.took), budget, mode)

	changed := len(h.report.ReserveFixed)
	type put struct{ why, names string }
	var deferred []put
	putOff := func(name, why string) {
		for i := range deferred {
			if deferred[i].why == why {
				deferred[i].names += "+" + name
				return
			}
		}
		deferred = append(deferred, put{why, name})
	}

	// Queued Web Console edits come first.
	switch {
	case !h.queuedRan:
		b.WriteString("; queued-edits: not run")
	case h.queuedErr != nil:
		fmt.Fprintf(&b, "; queued-edits: failed (%s) (%s)", oneLine(h.queuedErr.Error()), logDuration(h.queuedTook))
	default:
		fmt.Fprintf(&b, "; queued-edits: applied=%d (%s)", h.queued, logDuration(h.queuedTook))
		changed += h.queued
	}
	fmt.Fprintf(&b, "; reserve: fixed=%d", len(h.report.ReserveFixed))

	// The heal's own steps. A step the heal never reached has no record: it did not run,
	// for the reason the last recorded step gives, or because the heal ended first.
	recorded := map[string]dbhealer.HealStep{}
	for _, step := range h.report.Steps {
		recorded[step.Name] = step
	}
	notReached := "not reached"
	if h.err != nil {
		notReached = "the heal ended first"
	} else if h.report.ReadOnly {
		notReached = "read-only volume"
	}
	for _, name := range healLogSteps {
		step, ok := recorded[name]
		switch {
		case !ok:
			fmt.Fprintf(&b, "; %s: not run (%s)", name, notReached)
			if h.err == nil && !h.report.ReadOnly {
				putOff(name, notReached)
			}
			continue
		case !step.Ran:
			fmt.Fprintf(&b, "; %s: not run (%s)", name, oneLine(step.Note))
		default:
			b.WriteString("; " + name + ":")
			if step.Detail != "" {
				b.WriteString(" " + step.Detail)
			}
			if step.Took > 0 { // a step that ran inside another one has no time of its own
				fmt.Fprintf(&b, " (%s)", logDuration(step.Took))
			}
			if step.Note != "" {
				b.WriteString(" " + oneLine(step.Note))
			}
			changed += step.Changed
		}
		if step.Status == dbhealer.HealDeferred {
			putOff(name, oneLine(step.Note))
		}
		if step.Status == dbhealer.HealDeferred || step.Status == dbhealer.HealFailed {
			// What comes after a step that did not finish was not reached because of it.
			notReached = "after " + name + ": " + oneLine(step.Note)
		}
	}

	// The once-per-library MP3 grid fix comes last.
	switch {
	case h.mp3Err != nil:
		fmt.Fprintf(&b, "; mp3-grids: failed (%s) (%s)", oneLine(h.mp3Err.Error()), logDuration(h.mp3Took))
	case h.mp3 == nil:
		fmt.Fprintf(&b, "; mp3-grids: not run (%s)", h.mp3Why)
		if h.err == nil {
			putOff("mp3-grids", h.mp3Why)
		}
	default:
		fmt.Fprintf(&b, "; mp3-grids: corrected=%d unchanged=%d skipped=%d (%s)", h.mp3.Corrected, h.mp3.Unchanged, h.mp3.Skipped, logDuration(h.mp3Took))
		changed += h.mp3.Corrected
		if h.mp3.Interrupted {
			b.WriteString(" interrupted")
			putOff("mp3-grids", "interrupted at its budget")
		}
	}

	b.WriteString("; deferred: ")
	if len(deferred) == 0 {
		b.WriteString("none")
	}
	for i, d := range deferred {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s (%s)", d.names, d.why)
	}
	fmt.Fprintf(&b, "; changed=%d; warnings=%d", changed, len(h.report.Warnings))
	for i, w := range h.report.Warnings {
		if i == 3 {
			fmt.Fprintf(&b, " | and %d more", len(h.report.Warnings)-i)
			break
		}
		sep := ": "
		if i > 0 {
			sep = " | "
		}
		b.WriteString(sep + oneLine(w))
	}
	return b.String()
}
