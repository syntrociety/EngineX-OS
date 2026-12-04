package cli

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/dbhealer"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
)

// The shape of the line, case by case, without a library.
func TestHealLogLine(t *testing.T) {
	done := func(name string, changed int, took time.Duration, detail string) dbhealer.HealStep {
		return dbhealer.HealStep{Name: name, Status: dbhealer.HealDone, Ran: true, Took: took, Changed: changed, Detail: detail}
	}
	for _, tc := range []struct {
		name string
		h    healLog
		want string
	}{
		{
			name: "everything ran and changed something",
			h: healLog{
				mount: "/media/KDATA KF3281", dataOnly: true, budget: 17 * time.Second, took: 1840 * time.Millisecond,
				queuedRan: true, queued: 2, queuedTook: 3 * time.Millisecond,
				report: dbhealer.Report{ReserveFixed: []string{"m.db"}, Steps: []dbhealer.HealStep{
					done(dbhealer.HealStepPaths, 4, 12*time.Millisecond, "normalized=4 remaining=0 dropbox=0 dropbox-remaining=0"),
					done(dbhealer.HealStepLibrary, 5, 640*time.Millisecond, "playlists=1 entities=4 waveforms=0 loops=0 artwork-resized=0 reanalysis-pending=0"),
					done(dbhealer.HealStepArtwork, 3, 20*time.Millisecond, "reconciled=3 resized=0 orphans=0"),
					done(dbhealer.HealStepOverviews, 0, 400*time.Microsecond, "migrated=0"),
					done(dbhealer.HealStepHistory, 7, 210*time.Millisecond, "cleaned=7 compacted=false pruned=false playlists=0 entities=0 waveforms=0 loops=0 artwork-resized=0 artwork-reconciled=0"),
				}},
				mp3: &enginedb.MP3GridReport{Corrected: 1, Unchanged: 9}, mp3Took: 5 * time.Millisecond,
			},
			want: `engine-guardian: heal "/media/KDATA KF3281": ok in 1.84s of 17s (data-only)` +
				`; queued-edits: applied=2 (3ms); reserve: fixed=1` +
				`; paths: normalized=4 remaining=0 dropbox=0 dropbox-remaining=0 (12ms)` +
				`; library: playlists=1 entities=4 waveforms=0 loops=0 artwork-resized=0 reanalysis-pending=0 (640ms)` +
				`; artwork: reconciled=3 resized=0 orphans=0 (20ms)` +
				`; overviews: migrated=0 (400µs)` +
				`; history: cleaned=7 compacted=false pruned=false playlists=0 entities=0 waveforms=0 loops=0 artwork-resized=0 artwork-reconciled=0 (210ms)` +
				`; mp3-grids: corrected=1 unchanged=9 skipped=0 (5ms)` +
				`; deferred: none; changed=23; warnings=0`,
		},
		{
			name: "the path pass used the budget",
			h: healLog{
				mount: "/media/USB", dataOnly: true, budget: 500 * time.Millisecond, took: 498 * time.Millisecond,
				queuedRan: true, queuedTook: time.Millisecond,
				report: dbhealer.Report{Steps: []dbhealer.HealStep{
					{Name: dbhealer.HealStepPaths, Status: dbhealer.HealDeferred, Ran: true, Took: 480 * time.Millisecond, Changed: 2048,
						Detail: "normalized=2048 remaining=900 dropbox=0 dropbox-remaining=0", Note: "stopped at the mount budget, goes on at the next mount"},
					{Name: dbhealer.HealStepLibrary, Status: dbhealer.HealDeferred, Note: "put off to the next mount: the path pass used the mount budget"},
					{Name: dbhealer.HealStepArtwork, Status: dbhealer.HealDeferred, Note: "put off to the next mount: the path pass used the mount budget"},
					{Name: dbhealer.HealStepOverviews, Status: dbhealer.HealDeferred, Note: "put off to the next mount: the path pass used the mount budget"},
					{Name: dbhealer.HealStepHistory, Status: dbhealer.HealDeferred, Note: "put off to the next mount: the path pass used the mount budget"},
				}},
				mp3Why: "the mount budget ended",
			},
			want: `engine-guardian: heal "/media/USB": ok in 498ms of 500ms (data-only)` +
				`; queued-edits: applied=0 (1ms); reserve: fixed=0` +
				`; paths: normalized=2048 remaining=900 dropbox=0 dropbox-remaining=0 (480ms) stopped at the mount budget, goes on at the next mount` +
				`; library: not run (put off to the next mount: the path pass used the mount budget)` +
				`; artwork: not run (put off to the next mount: the path pass used the mount budget)` +
				`; overviews: not run (put off to the next mount: the path pass used the mount budget)` +
				`; history: not run (put off to the next mount: the path pass used the mount budget)` +
				`; mp3-grids: not run (the mount budget ended)` +
				`; deferred: paths (stopped at the mount budget, goes on at the next mount), library+artwork+overviews+history (put off to the next mount: the path pass used the mount budget), mp3-grids (the mount budget ended)` +
				`; changed=2048; warnings=0`,
		},
		{
			name: "the heal returned in the middle of a step, the rest was not reached",
			h: healLog{
				mount: "/media/USB", dataOnly: true, budget: 2 * time.Second, took: 2 * time.Second,
				queuedRan: true, queuedTook: time.Millisecond,
				report: dbhealer.Report{
					Warnings: []string{"history: skipped (mount budget exceeded)"},
					Steps: []dbhealer.HealStep{
						done(dbhealer.HealStepPaths, 0, 9*time.Millisecond, "normalized=0 remaining=0 dropbox=0 dropbox-remaining=0"),
						{Name: dbhealer.HealStepLibrary, Status: dbhealer.HealDeferred, Ran: true, Took: 1900 * time.Millisecond, Note: "the mount budget ended"},
					}},
				mp3Why: "the mount budget ended",
			},
			want: `engine-guardian: heal "/media/USB": ok in 2s of 2s (data-only)` +
				`; queued-edits: applied=0 (1ms); reserve: fixed=0` +
				`; paths: normalized=0 remaining=0 dropbox=0 dropbox-remaining=0 (9ms)` +
				`; library: (1.9s) the mount budget ended` +
				`; artwork: not run (after library: the mount budget ended)` +
				`; overviews: not run (after library: the mount budget ended)` +
				`; history: not run (after library: the mount budget ended)` +
				`; mp3-grids: not run (the mount budget ended)` +
				`; deferred: library+mp3-grids (the mount budget ended), artwork+overviews+history (after library: the mount budget ended)` +
				`; changed=0; warnings=1: history: skipped (mount budget exceeded)`,
		},
		{
			name: "the heal failed before its first step; errors and warnings stay on the one line",
			h: healLog{
				mount: "/media/USB", took: 2 * time.Second,
				report: dbhealer.Report{Warnings: []string{"one\ntwo", "three", "four", "five"}},
				err:    errors.New("lock volume /media/USB:\n busy"),
				mp3Why: "the heal did not run",
			},
			want: `engine-guardian: heal "/media/USB": failed (lock volume /media/USB: busy) in 2s (full)` +
				`; queued-edits: not run; reserve: fixed=0` +
				`; paths: not run (the heal ended first); library: not run (the heal ended first); artwork: not run (the heal ended first)` +
				`; overviews: not run (the heal ended first); history: not run (the heal ended first)` +
				`; mp3-grids: not run (the heal did not run)` +
				`; deferred: none; changed=0; warnings=4: one two | three | four | and 1 more`,
		},
		{
			name: "a read-only volume, a history database with nothing for the step, an MP3 fix that ran out of time",
			h: healLog{
				mount: "/media/SD", dataOnly: true, took: 40 * time.Millisecond,
				queuedRan: true, queuedErr: errors.New("queue unreadable"), queuedTook: 2 * time.Millisecond,
				report: dbhealer.Report{ReadOnly: true, Warnings: []string{"read-only media: inspected without repairs or journal writes"}},
				mp3:    &enginedb.MP3GridReport{Corrected: 3, Skipped: 1, Interrupted: true}, mp3Took: 30 * time.Millisecond,
			},
			want: `engine-guardian: heal "/media/SD": ok in 40ms (data-only)` +
				`; queued-edits: failed (queue unreadable) (2ms); reserve: fixed=0` +
				`; paths: not run (read-only volume); library: not run (read-only volume); artwork: not run (read-only volume)` +
				`; overviews: not run (read-only volume); history: not run (read-only volume)` +
				`; mp3-grids: corrected=3 unchanged=0 skipped=1 (30ms) interrupted` +
				`; deferred: mp3-grids (interrupted at its budget); changed=3; warnings=1: read-only media: inspected without repairs or journal writes`,
		},
	} {
		got := tc.h.line()
		if got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
		if strings.Contains(got, "\n") {
			t.Errorf("%s: the line has a line break in it", tc.name)
		}
	}
}
