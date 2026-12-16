package workspace

import (
	"strings"
	"testing"
	"time"
)

// newOverturnRepo builds a base commit in which two adjacent lines were last
// changed recently while another line is much older. The working tree is
// still clean; tests then overturn all three lines.
func newOverturnRepo(t *testing.T) (dir, base string, recent time.Time) {
	t.Helper()
	dir = t.TempDir()
	gitTestIn(t, dir, "init", "-q")
	old := time.Now().Add(-40 * 24 * time.Hour).UTC()
	recent = time.Now().Add(-5 * 24 * time.Hour).UTC()
	writeTestFile(t, dir, "code.go", "package main\nvar old = \"old\"\nvar recentOne = \"before\"\nvar recentTwo = \"before\"\nvar tail = \"tail\"\n")
	gitTestIn(t, dir, "add", "-A")
	gitTestIn(t, dir, "commit", "-q", "--date="+old.Format(time.RFC3339), "-m", "old")
	writeTestFile(t, dir, "code.go", "package main\nvar old = \"old\"\nvar recentOne = \"recent\"\nvar recentTwo = \"recent\"\nvar tail = \"tail\"\n")
	gitTestIn(t, dir, "commit", "-q", "-a", "--date="+recent.Format(time.RFC3339), "-m", "recent")
	base = strings.TrimSpace(gitTestIn(t, dir, "rev-parse", "HEAD"))
	return dir, base, recent
}

// ADR 0018 third batch: only the line whose source commit at the base is
// inside thirty days becomes an overturn hint. Adjacent lines of the same
// commit merge into one range with that commit and its author date.
func TestProjectOverturnsKeepsOnlyRecentLinesAndMergesRanges(t *testing.T) {
	dir, base, recent := newOverturnRepo(t)
	writeTestFile(t, dir, "code.go", "package main\nvar old = \"now\"\nvar recentOne = \"now\"\nvar recentTwo = \"now\"\nvar tail = \"tail\"\n")

	got := ProjectOverturns(dir, base, nil, DefaultOverturnTimeout)
	if got.Note != "" {
		t.Fatalf("note = %q", got.Note)
	}
	if len(got.Files) != 1 {
		t.Fatalf("files = %+v, want one", got.Files)
	}
	file := got.Files[0]
	if file.Path != "code.go" || file.RepoRel != "." || file.RepoPath != "code.go" {
		t.Fatalf("file identity = %+v", file)
	}
	if len(file.Ranges) != 1 {
		t.Fatalf("ranges = %+v, want one merged range", file.Ranges)
	}
	r := file.Ranges[0]
	if r.Start != 3 || r.End != 4 {
		t.Fatalf("range = %+v, want lines 3-4", r)
	}
	if r.Commit != short(base) || r.Date != recent.Format("2006-01-02") {
		t.Fatalf("range source = %+v, want commit %s date %s", r, short(base), recent.Format("2006-01-02"))
	}
}

// Generated files, lock files and whitespace-only edits are reverse cases:
// even when their lines are recent and were taken away, they produce no
// overturn hint.
func TestProjectOverturnsExclusions(t *testing.T) {
	dir := t.TempDir()
	gitTestIn(t, dir, "init", "-q")
	recent := time.Now().Add(-5 * 24 * time.Hour).UTC()
	writeTestFile(t, dir, "dist/bundle.js", "var generated = \"then\"\n")
	writeTestFile(t, dir, "package-lock.json", "{\"version\":\"1\"}\n")
	writeTestFile(t, dir, "format.go", "package main\n\tvar x = 1\n")
	gitTestIn(t, dir, "add", "-A")
	gitTestIn(t, dir, "commit", "-q", "--date="+recent.Format(time.RFC3339), "-m", "recent")
	base := strings.TrimSpace(gitTestIn(t, dir, "rev-parse", "HEAD"))

	writeTestFile(t, dir, "dist/bundle.js", "var generated = \"now\"\n")
	writeTestFile(t, dir, "package-lock.json", "{\"version\":\"2\"}\n")
	writeTestFile(t, dir, "format.go", "package main\n    var x = 1\n")
	got := ProjectOverturns(dir, base, nil, DefaultOverturnTimeout)
	if len(got.Files) != 0 || got.Note != "" {
		t.Fatalf("evidence = %+v, want no files and no note", got)
	}
}

// A deleted line whose own text starts with "--" still belongs to the hunk:
// the diff adds one more '-', making "--- x". It must not be mistaken for a
// file header, or every following line number in the hunk shifts by one.
func TestProjectOverturnsDoubleDashDeletedLineKeepsHunkLineNumbers(t *testing.T) {
	dir := t.TempDir()
	gitTestIn(t, dir, "init", "-q")
	firstRecent := time.Now().Add(-6 * 24 * time.Hour).UTC()
	secondRecent := time.Now().Add(-5 * 24 * time.Hour).UTC()
	writeTestFile(t, dir, "comments.sql", "-- x\nvalue = \"before\"\ntail\n")
	gitTestIn(t, dir, "add", "-A")
	gitTestIn(t, dir, "commit", "-q", "--date="+firstRecent.Format(time.RFC3339), "-m", "comment line")
	firstCommit := strings.TrimSpace(gitTestIn(t, dir, "rev-parse", "HEAD"))
	writeTestFile(t, dir, "comments.sql", "-- x\nvalue = \"recent\"\ntail\n")
	gitTestIn(t, dir, "commit", "-q", "-a", "--date="+secondRecent.Format(time.RFC3339), "-m", "recent value")
	base := strings.TrimSpace(gitTestIn(t, dir, "rev-parse", "HEAD"))

	writeTestFile(t, dir, "comments.sql", "-- y\nvalue = \"now\"\ntail\n")
	got := ProjectOverturns(dir, base, nil, DefaultOverturnTimeout)
	if got.Note != "" {
		t.Fatalf("note = %q", got.Note)
	}
	if len(got.Files) != 1 || got.Files[0].Path != "comments.sql" {
		t.Fatalf("files = %+v, want comments.sql", got.Files)
	}
	ranges := got.Files[0].Ranges
	if len(ranges) != 2 {
		t.Fatalf("ranges = %+v, want both deleted lines", ranges)
	}
	if ranges[0].Start != 1 || ranges[0].End != 1 || ranges[0].Commit != short(firstCommit) {
		t.Fatalf("first range = %+v, want line 1 from %s", ranges[0], short(firstCommit))
	}
	if ranges[1].Start != 2 || ranges[1].End != 2 || ranges[1].Commit != short(base) {
		t.Fatalf("second range = %+v, want line 2 from %s", ranges[1], short(base))
	}
}

// Generated-directory matching is anchored at the repository root. A file
// merely named "build" and a normal package below internal/build are not
// generated output; their recent deletion still produces evidence.
func TestOverturnExcludedDirectoryBoundary(t *testing.T) {
	for path, want := range map[string]bool{
		"dist/bundle.js":          true,
		"dist/assets/bundle.js":   true,
		"build/output.js":         true,
		"out/result.txt":          true,
		"coverage/lcov.info":      true,
		"build":                   false,
		"out":                     false,
		"internal/build/build.go": false,
		"src/dist/bundle.js":      false,
		"pkg/generated.pb.go":     true,
		"pkg/package-lock.json":   true,
		"pkg/generated.min.js":    true,
		"pkg/normal.go":           false,
	} {
		if got := overturnExcluded(path); got != want {
			t.Errorf("overturnExcluded(%q) = %v, want %v", path, got, want)
		}
	}
}

// A collection failure is evidence metadata, not an error of the round.
func TestProjectOverturnsFailureBecomesNote(t *testing.T) {
	dir := t.TempDir()
	gitTestIn(t, dir, "init", "-q")
	got := ProjectOverturns(dir, "no-such-base", nil, DefaultOverturnTimeout)
	if len(got.Files) != 0 || !strings.Contains(got.Note, "overturns 证据收集失败") {
		t.Fatalf("evidence = %+v, want a failure note", got)
	}
}

// The timeout is a total deadline. In particular it does not turn into a Go
// error or panic; the evidence says the result may be incomplete.
func TestProjectOverturnsTimeoutBecomesNote(t *testing.T) {
	dir, base, _ := newOverturnRepo(t)
	writeTestFile(t, dir, "code.go", "package main\nvar old = \"now\"\nvar recentOne = \"now\"\nvar recentTwo = \"now\"\nvar tail = \"tail\"\n")
	got := ProjectOverturns(dir, base, nil, time.Nanosecond)
	if !strings.Contains(got.Note, "总超时") {
		t.Fatalf("note = %q, want the total-timeout explanation", got.Note)
	}
}
