package cli

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// On a deck the mount hook runs the heal as a child of edisksd, and what the heal writes to
// stderr is the only trace of it in the journal. It left a JSON report without steps or
// times and a few notes that appeared only when something changed, so nobody could tell
// from a deck whether the history cleanup, the artwork repair or the playlist repairs had
// run (#336). Every heal now logs exactly one line.

// seedHistoryWithTombstone gives the mount an hm.db with one soft-deleted session, which
// the mount heal's history cleanup removes.
func seedHistoryWithTombstone(t *testing.T, mount string) {
	t.Helper()
	hdb, err := sql.Open("sqlite", filepath.Join(mount, "Engine Library", "Database2", "hm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer hdb.Close()
	schema, err := os.ReadFile("../../docs/re-report/ENGINE-5.0.4-hm.db-schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hdb.Exec(strings.ReplaceAll(string(schema), "CREATE TABLE sqlite_sequence(name,seq);", "")); err != nil {
		t.Fatal(err)
	}
	if _, err := hdb.Exec(`INSERT INTO Information(id,uuid,schemaVersionMajor,schemaVersionMinor,schemaVersionPatch) VALUES(1,'cli-history',3,0,2);
		INSERT INTO Historylist(id,sessionId,title,isDeleted) VALUES(1,'gone','deleted session',1)`); err != nil {
		t.Fatal(err)
	}
}

// healLines runs the guardian and returns what it wrote to stderr, line by line, and what
// reached Go's standard logger (which is stderr too on a deck).
func healLines(t *testing.T, args ...string) (code int, out string, lines []string, logged string) {
	t.Helper()
	var stdout, stderr, logBuf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(old)
	// Its boot-progress file belongs in the test's own directory, not in /data.
	code = Guardian(append(args, "--ui-dir", t.TempDir()), &stdout, &stderr)
	for _, l := range strings.Split(stderr.String(), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return code, stdout.String(), lines, logBuf.String()
}

var (
	healLineHead = regexp.MustCompile(`^engine-guardian: heal "[^"]+": (ok|failed \(.+\)) in \d+(\.\d+)?(µs|ms|s)( of \d+(\.\d+)?(ms|s|m\d+s))? \((data-only|full)\); `)
	healLineStep = regexp.MustCompile(`; (queued-edits|reserve|paths|library|artwork|overviews|history|mp3-grids): `)
	healLineTook = regexp.MustCompile(`\(\d+(\.\d+)?(µs|ms|s)\)`)
)

// oneHealLine fails the test unless the heal logged exactly one line, of the one shape,
// and nothing else anywhere.
func oneHealLine(t *testing.T, lines []string, logged string) string {
	t.Helper()
	if len(lines) != 1 || logged != "" {
		t.Fatalf("a heal must log exactly one line; stderr has %d: %q; the standard logger got %q", len(lines), lines, logged)
	}
	line := lines[0]
	t.Logf("%s", line)
	if !healLineHead.MatchString(line) {
		t.Fatalf("the line does not start with the mount, the result, the time and the mode: %q", line)
	}
	var steps []string
	for _, m := range healLineStep.FindAllStringSubmatch(line, -1) {
		steps = append(steps, m[1])
	}
	if got, want := strings.Join(steps, " "), "queued-edits reserve paths library artwork overviews history mp3-grids"; got != want {
		t.Fatalf("the line names the steps %q, want each once and in order %q: %q", got, want, line)
	}
	if !strings.Contains(line, "; deferred: ") || !regexp.MustCompile(`; changed=\d+; warnings=\d+`).MatchString(line) {
		t.Fatalf("the line lacks what was deferred, the number of changes or the warnings: %q", line)
	}
	return line
}

func healLineChanged(t *testing.T, line string) int {
	t.Helper()
	m := regexp.MustCompile(`; changed=(\d+);`).FindStringSubmatch(line)
	if m == nil {
		t.Fatalf("no changed= in %q", line)
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

func TestGuardianHealLogsExactlyOneSummaryLine(t *testing.T) {
	mount := mountWithNFDTracks(t, 6)
	seedHistoryWithTombstone(t, mount)

	code, out, lines, logged := healLines(t, "--heal-mount", mount, "--data-only", "--timeout", "30s")
	if code != 0 {
		t.Fatalf("code=%d out=%s stderr=%q", code, out, lines)
	}
	line := oneHealLine(t, lines, logged)
	for _, want := range []string{
		`engine-guardian: heal "` + mount + `": ok in `,
		` of 30s (data-only); `,
		`; queued-edits: applied=0 (`,
		`; reserve: fixed=0; `,
		`; paths: normalized=6 remaining=0 dropbox=0 dropbox-remaining=0 (`,
		`; overviews: migrated=0 (`,
		`; history: cleaned=1 compacted=`,
		`; mp3-grids: corrected=0 unchanged=0 skipped=0 (`,
		`; deferred: none; `,
		`; warnings=0`,
	} {
		if !strings.Contains(line, want) {
			t.Errorf("the line lacks %q:\n%s", want, line)
		}
	}
	for _, want := range []string{
		`; library: playlists=\d+ entities=\d+ waveforms=\d+ loops=\d+ artwork-resized=\d+ reanalysis-pending=\d+ \(`,
		`; artwork: reconciled=\d+ resized=\d+ orphans=\d+ \(`,
		`; history: cleaned=1 compacted=(true|false) pruned=false playlists=\d+ entities=\d+ waveforms=\d+ loops=\d+ artwork-resized=\d+ artwork-reconciled=\d+ \(`,
	} {
		if !regexp.MustCompile(want).MatchString(line) {
			t.Errorf("the line lacks %s:\n%s", want, line)
		}
	}
	// Every step that ran says how long it took: seven of them here (reserve has no time).
	if n := len(healLineTook.FindAllString(line, -1)); n != 7 {
		t.Errorf("%d step times in the line, want 7:\n%s", n, line)
	}
	if n := healLineChanged(t, line); n < 7 {
		t.Errorf("changed=%d, want at least the 6 paths and the 1 history row:\n%s", n, line)
	}
	// The JSON report is what it was: no steps in it.
	var results []guardianResult
	if err := json.Unmarshal([]byte(out), &results); err != nil || len(results) != 1 || !results[0].Healthy ||
		results[0].PathsNormalized != 6 || results[0].HistoryCleaned != 1 || strings.Contains(out, `"steps"`) || strings.Contains(out, `"Steps"`) {
		t.Fatalf("JSON report: %s (%v)", out, err)
	}

	// A heal that finds nothing to do logs its one line all the same.
	code, out, lines, logged = healLines(t, "--heal-mount", mount, "--data-only", "--timeout", "30s")
	if code != 0 {
		t.Fatalf("second heal: code=%d out=%s stderr=%q", code, out, lines)
	}
	line = oneHealLine(t, lines, logged)
	for _, want := range []string{`": ok in `, `; paths: normalized=0 remaining=0 `, `; history: cleaned=0 compacted=false `, `; deferred: none; changed=0; warnings=0`} {
		if !strings.Contains(line, want) {
			t.Errorf("the line of a heal with nothing to do lacks %q:\n%s", want, line)
		}
	}

	// A full heal (no --data-only, no --timeout) logs the same one line.
	code, out, lines, logged = healLines(t, "--heal-mount", mount)
	if code != 0 {
		t.Fatalf("full heal: code=%d out=%s stderr=%q", code, out, lines)
	}
	if line = oneHealLine(t, lines, logged); !strings.Contains(line, " (full); ") || strings.Contains(line, " of ") ||
		!strings.Contains(line, "; paths: normalized=0 remaining=0 dropbox=0 dropbox-remaining=0 ran inside the library step's transaction; ") ||
		!strings.Contains(line, "; deferred: none; ") {
		t.Errorf("the line of a full heal without a budget:\n%s", line)
	}
}

// A volume without hm.db: the history step says so, and that is not a deferral.
func TestGuardianHealLineSaysWhyAStepDidNotRun(t *testing.T) {
	mount := mountFixture(t)
	code, out, lines, logged := healLines(t, "--heal-mount", mount, "--data-only", "--timeout", "30s")
	if code != 0 {
		t.Fatalf("code=%d out=%s stderr=%q", code, out, lines)
	}
	line := oneHealLine(t, lines, logged)
	if !strings.Contains(line, "; history: not run (no hm.db on this volume); ") || !strings.Contains(line, "; deferred: none; ") {
		t.Errorf("history on a volume without hm.db:\n%s", line)
	}
}

// A heal that fails still logs its one line, with the error, and the steps it did not reach.
func TestGuardianHealLineOfAFailedHeal(t *testing.T) {
	mount := t.TempDir() // no library at all
	code, out, lines, logged := healLines(t, "--heal-mount", mount, "--data-only", "--timeout", "30s")
	if code != 1 {
		t.Fatalf("code=%d out=%s stderr=%q", code, out, lines)
	}
	line := oneHealLine(t, lines, logged)
	for _, want := range []string{`": failed (`, `; paths: not run (the heal ended first); `, `; history: not run (the heal ended first); `, `; mp3-grids: not run (the heal `, `; deferred: none; `} {
		if !strings.Contains(line, want) {
			t.Errorf("the line of a failed heal lacks %q:\n%s", want, line)
		}
	}
}

// A heal cut short by its budget says which steps it put off, and the next one finishes.
func TestGuardianHealLineSaysWhatWasDeferred(t *testing.T) {
	mount := mountWithNFDTracks(t, 130)
	code, out, lines, logged := healLines(t, "--heal-mount", mount, "--data-only", "--timeout", "10ms")
	if code != 0 {
		t.Fatalf("code=%d out=%s stderr=%q", code, out, lines)
	}
	line := oneHealLine(t, lines, logged)
	var results []guardianResult
	if err := json.Unmarshal([]byte(out), &results); err != nil || len(results) != 1 {
		t.Fatalf("JSON report: %s (%v)", out, err)
	}
	if results[0].PathsNormalized >= 130 && results[0].MP3Grids != nil {
		t.Skip("this host finished the whole mount inside 10 ms, so nothing was deferred")
	}
	if strings.Contains(line, "; deferred: none; ") || !strings.Contains(line, " of 10ms (data-only); ") {
		t.Errorf("a heal that stopped at its budget does not say what it put off:\n%s", line)
	}
	if !strings.Contains(line, "; mp3-grids: not run (") {
		t.Errorf("the MP3 grid fix did not run and the line does not say so:\n%s", line)
	}

	code, out, lines, logged = healLines(t, "--heal-mount", mount, "--data-only", "--timeout", "30s")
	if code != 0 {
		t.Fatalf("second heal: code=%d out=%s stderr=%q", code, out, lines)
	}
	if line = oneHealLine(t, lines, logged); !strings.Contains(line, "; deferred: none; ") {
		t.Errorf("the heal that had its whole budget still defers:\n%s", line)
	}
}

// Modes that are not a heal keep quiet: no summary line for --status.
func TestGuardianStatusLogsNoHealLine(t *testing.T) {
	mount := mountFixture(t)
	code, out, lines, logged := healLines(t, "--status", "--heal-mount", mount)
	if code != 0 || len(lines) != 0 || logged != "" {
		t.Fatalf("--status: code=%d out=%s stderr=%q logged=%q", code, out, lines, logged)
	}
}
