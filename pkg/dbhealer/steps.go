package dbhealer

import (
	"fmt"
	"time"
)

// HealStep is one step of a mount heal: how it ended, what it changed and how long it
// took. engine-guardian prints the steps in the one line it logs for a heal; on a deck
// nothing else says whether the history cleanup, the artwork repair or the playlist repairs
// ran (#336). The steps are not part of the JSON report.
type HealStep struct {
	Name    string        // HealStepPaths and the other names below
	Status  string        // HealDone, HealDeferred, HealSkipped or HealFailed
	Ran     bool          // the step started; false for a step that was skipped or put off whole
	Took    time.Duration // zero for a step that did not run, or ran inside another step
	Changed int           // rows or files the step changed
	Detail  string        // its counts, as "name=value name=value"
	Note    string        // why it did not run, or how it ended before its end
}

// The steps of a mount heal, in the order they run.
const (
	HealStepPaths     = "paths"     // track paths: NFD spellings and offline Dropbox tracks
	HealStepLibrary   = "library"   // m.db: playlists, waveforms, loops, artwork sizes
	HealStepArtwork   = "artwork"   // m.db: missing and orphaned artwork
	HealStepOverviews = "overviews" // OverviewData: RGB overview files
	HealStepHistory   = "history"   // hm.db: dead rows, the same repairs, compaction
)

// How a step ended.
const (
	HealDone     = "done"     // ran to its end
	HealDeferred = "deferred" // put off, or stopped at the mount budget: a later mount goes on
	HealSkipped  = "skipped"  // nothing for it to do on this volume
	HealFailed   = "failed"   // ended with an error
)

// healSteps records the steps of one mount heal. Its methods accept a nil receiver, so a
// caller that does not report steps passes nil.
type healSteps struct {
	list  []HealStep
	open  bool
	began time.Time
}

// begin opens a step. A step still open is closed first as deferred.
func (s *healSteps) begin(name string) {
	if s == nil {
		return
	}
	s.stop(HealDeferred, "stopped before its end")
	s.list = append(s.list, HealStep{Name: name, Ran: true})
	s.open, s.began = true, time.Now()
}

// end closes the open step with what it changed. note is empty for a step that simply ran
// to its end.
func (s *healSteps) end(status string, changed int, note, detail string, args ...any) {
	if s == nil || !s.open {
		return
	}
	step := &s.list[len(s.list)-1]
	step.Status, step.Took, step.Changed, step.Note = status, time.Since(s.began), changed, note
	step.Detail = fmt.Sprintf(detail, args...)
	s.open = false
}

// record adds a step that ran inside another one, so it has no time of its own.
func (s *healSteps) record(name, status string, changed int, note, detail string, args ...any) {
	if s == nil {
		return
	}
	s.stop(HealDeferred, "stopped before its end")
	s.list = append(s.list, HealStep{Name: name, Status: status, Ran: true, Changed: changed, Note: note, Detail: fmt.Sprintf(detail, args...)})
}

// stop closes the open step before its end.
func (s *healSteps) stop(status, why string) {
	if s == nil || !s.open {
		return
	}
	step := &s.list[len(s.list)-1]
	step.Status, step.Took, step.Note = status, time.Since(s.began), why
	s.open = false
}

// skip records steps that did not start, and why.
func (s *healSteps) skip(status, why string, names ...string) {
	if s == nil {
		return
	}
	s.stop(HealDeferred, "stopped before its end")
	for _, name := range names {
		s.list = append(s.list, HealStep{Name: name, Status: status, Note: why})
	}
}

// finish closes a step the heal returned in the middle of and hands the steps over.
func (s *healSteps) finish(err error) []HealStep {
	if s == nil {
		return nil
	}
	if err != nil {
		s.stop(HealFailed, "stopped: "+err.Error())
	} else {
		s.stop(HealDeferred, "stopped before its end")
	}
	return s.list
}
