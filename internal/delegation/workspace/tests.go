package workspace

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// TestChange is one test file a delegation touched since its base commit
// (docs/delegation-loop-hardening-proposal.md, proposal 3): the evidence the
// acceptor and the commander read to tell a fix from a weakened test. Removed
// are the tests whose definitions went away; Skips is how many skip markers
// (t.Skip, it.skip, xit, .only, pytest skip) were added on balance.
// AssertionsChanged is informational only: the assertion lines the diff took
// away (changed assertions have their old side there), never a judgment.
type TestChange struct {
	Path              string   `json:"path"`
	Change            string   `json:"change"`
	Removed           []string `json:"removed,omitempty"`
	Skips             int      `json:"skips,omitempty"`
	AssertionsChanged []string `json:"assertionsChanged,omitempty"`
}

// Kinds of TestChange.Change.
const (
	TestAdded    = "added"
	TestModified = "modified"
	TestDeleted  = "deleted"
)

// Bounds of the list.
const (
	MaxTestChanges     = 50
	MaxRemovedTestName = 20
	// MaxAssertionFiles and MaxAssertionsPerFile bound the informational
	// excerpts; MaxAssertionExcerptBytes keeps one long line inside the
	// result's byte budget.
	MaxAssertionFiles        = 10
	MaxAssertionsPerFile     = 5
	MaxAssertionExcerptBytes = 160
	// MaxTestDiffBytes keeps --text from expanding a huge binary into the
	// round result's memory. The diff is evidence, not worth an unbounded read.
	MaxTestDiffBytes = 8 << 20
)

// testDiffByteLimit is a variable only so tests can exercise truncation
// without writing eight mebibytes of fixture.
var testDiffByteLimit = MaxTestDiffBytes

var (
	testFile = regexp.MustCompile(`(_test\.go|\.(test|spec)\.[cm]?[jt]sx?|_test\.py)$|(^|/)__tests__/|(^|/)test_[^/]*\.py$|\.snap$|(^|/)(?:testdata|__snapshots__)/`)
	testDefs = []*regexp.Regexp{
		regexp.MustCompile(`^\s*func\s+(Test\w*|Benchmark\w*|Fuzz\w*)\s*\(`),
		regexp.MustCompile("^\\s*(?:it|test)(?:\\.\\w+)?\\s*\\(\\s*['\"`]([^'\"`]+)"),
		regexp.MustCompile(`^\s*(?:async\s+)?def\s+(test\w*)\s*\(`),
	}
	testSkip = regexp.MustCompile(`\bt\.Skip(?:f|Now)?\(|\b(?:it|test|describe)\.(?:skip|only|todo)\b|\bx(?:it|test|describe)\s*\(|@pytest\.mark\.(?:skip|skipif|xfail)\b|@unittest\.skip|\bpytest\.skip\(`)
	// assertionMarkers is the extensible table of assertion spellings this
	// evidence knows. It is deliberately a list of small patterns rather
	// than a parser: a miss only means one informational excerpt is absent.
	assertionMarkers = []*regexp.Regexp{
		regexp.MustCompile(`\b(?:assert|require)\.[A-Za-z_]`),
		regexp.MustCompile(`\b(?:Errorf|Fatalf)\s*\(`),
		regexp.MustCompile(`\bexpect\s*\(`),
		regexp.MustCompile(`\.to(?:Be|Equal|StrictEqual|Contain|Throw|Snapshot|MatchSnapshot|MatchInlineSnapshot|BeTruthy|BeFalsy|BeNil|BeNull)\s*\(`),
		regexp.MustCompile(`\bassert(?:\s|\()`),
	}
)

// IsTestFile tells whether a path (with slashes) names a test file.
func IsTestFile(path string) bool { return testFile.MatchString(path) }

// TestChanges lists the test files of a worktree that differ from base —
// committed or not, tracked or new — with the tests removed from each and
// the skip markers added. Paths are relative to the worktree.
func TestChanges(dir, base string) ([]TestChange, error) {
	out, _, err := testChanges(dir, base)
	return out, err
}

// testChanges is TestChanges with the evidence note. The note says when the
// diff itself was cut at its byte cap.
func testChanges(dir, base string) ([]TestChange, string, error) {
	if base == "" {
		return nil, "", nil
	}
	diff, truncated, err := gitRunCapped(dir, testDiffByteLimit, "diff", "--no-ext-diff", "--no-color", "--no-renames", "--ignore-submodules", "--text", "-U0", base, "--")
	if err != nil {
		return nil, "", err
	}
	out := parseTestDiff(diff)
	untracked, err := gitRun(dir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, "", err
	}
	for _, path := range strings.Split(untracked, "\x00") {
		path = filepath.ToSlash(path)
		if path == "" || !IsTestFile(path) {
			continue
		}
		c := TestChange{Path: path, Change: TestAdded}
		if body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path))); err == nil {
			c.Skips = len(testSkip.FindAllIndex(body, -1))
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	capAssertionFiles(out)
	note := ""
	if truncated {
		note = fmt.Sprintf("测试文件证据 diff 超过 %d 字节上限，已截断，testsTouched 可能不完整", testDiffByteLimit)
	}
	return out, note, nil
}

// parseTestDiff reads `git diff -U0` and keeps the test files.
func parseTestDiff(diff string) []TestChange {
	var out []TestChange
	var cur *TestChange
	var minus, plus []string
	inHunk := false
	flush := func() {
		if cur == nil {
			return
		}
		cur.Removed, cur.Skips = weakening(minus, plus)
		cur.AssertionsChanged = assertionExcerpts(minus)
		out = append(out, *cur)
		cur, minus, plus = nil, nil, nil
	}
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			flush()
			inHunk = false
			path := diffPath(line)
			if IsTestFile(path) {
				cur = &TestChange{Path: path, Change: TestModified}
			}
		case cur == nil:
		case strings.HasPrefix(line, "new file mode"):
			cur.Change = TestAdded
		case strings.HasPrefix(line, "deleted file mode"):
			cur.Change = TestDeleted
		case strings.HasPrefix(line, "@@ "):
			inHunk = true
		case !inHunk:
		case strings.HasPrefix(line, "-"):
			minus = append(minus, line[1:])
		case strings.HasPrefix(line, "+"):
			plus = append(plus, line[1:])
		}
	}
	flush()
	return out
}

// diffPath reads the new path of a "diff --git a/X b/X" header.
func diffPath(header string) string {
	rest := strings.TrimPrefix(header, "diff --git ")
	if i := strings.LastIndex(rest, " b/"); i >= 0 {
		return strings.Trim(rest[i+3:], `"`)
	}
	return rest
}

// weakening compares the removed and added lines of one file: the tests
// defined only among the removed lines, and the skip markers the added lines
// bring beyond those they took away.
func weakening(minus, plus []string) ([]string, int) {
	added := map[string]bool{}
	for _, l := range plus {
		if name := testName(l); name != "" {
			added[name] = true
		}
	}
	var removed []string
	seen := map[string]bool{}
	for _, l := range minus {
		name := testName(l)
		if name == "" || added[name] || seen[name] {
			continue
		}
		seen[name] = true
		if len(removed) < MaxRemovedTestName {
			removed = append(removed, name)
		}
	}
	skips := 0
	for _, l := range plus {
		skips += len(testSkip.FindAllStringIndex(l, -1))
	}
	for _, l := range minus {
		skips -= len(testSkip.FindAllStringIndex(l, -1))
	}
	if skips < 0 {
		skips = 0
	}
	return removed, skips
}

func testName(line string) string {
	for _, re := range testDefs {
		if m := re.FindStringSubmatch(line); m != nil {
			return strings.TrimSpace(m[1])
		}
	}
	return ""
}

// assertionExcerpts keeps the old side of assertion lines, exactly as it was
// after the diff's '-' prefix apart from the byte cap. The caps keep this
// informational evidence small; they do not change the test-change judgment.
func assertionExcerpts(minus []string) []string {
	var out []string
	for _, line := range minus {
		if !isAssertionLine(line) {
			continue
		}
		if len(out) >= MaxAssertionsPerFile {
			break
		}
		out = append(out, cutBytes(line, MaxAssertionExcerptBytes))
	}
	return out
}

func isAssertionLine(line string) bool {
	for _, marker := range assertionMarkers {
		if marker.MatchString(line) {
			return true
		}
	}
	return false
}

// capAssertionFiles leaves excerpts in at most MaxAssertionFiles entries of
// a path-sorted list.
func capAssertionFiles(out []TestChange) {
	files := 0
	for i := range out {
		if len(out[i].AssertionsChanged) == 0 {
			continue
		}
		files++
		if files > MaxAssertionFiles {
			out[i].AssertionsChanged = nil
		}
	}
}

// cutBytes cuts s to at most max bytes on a rune boundary, adding an
// ellipsis when anything went away.
func cutBytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	ellipsis := "…"
	if max <= len(ellipsis) {
		return ellipsis[:max]
	}
	limit := max - len(ellipsis)
	end := 0
	for i, r := range s {
		size := utf8.RuneLen(r)
		if size < 0 {
			size = 1
		}
		if i+size > limit {
			break
		}
		end = i + size
	}
	return s[:end] + ellipsis
}

// ProjectTestChanges is TestChanges over the main worktree and the others,
// each against its own base commit, with paths relative to the main worktree.
func ProjectTestChanges(main, base string, repos []RepoTree) ([]TestChange, error) {
	out, _, err := ProjectTestChangesWithNote(main, base, repos)
	return out, err
}

// ProjectTestChangesWithNote is ProjectTestChanges with the evidence note
// that says when a repository's diff was cut at its byte cap.
func ProjectTestChangesWithNote(main, base string, repos []RepoTree) ([]TestChange, string, error) {
	out, note, err := testChanges(main, base)
	if err != nil {
		return nil, "", err
	}
	notes := []string{}
	if note != "" {
		notes = append(notes, note)
	}
	for _, r := range repos {
		got, repoNote, err := testChanges(r.Path, r.BaseCommit)
		if err != nil {
			return nil, "", err
		}
		if repoNote != "" {
			notes = append(notes, fmt.Sprintf("仓库 %s：%s", r.Rel, repoNote))
		}
		for _, c := range got {
			c.Path = joinRel(r.Rel, c.Path)
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	capAssertionFiles(out)
	if len(out) > MaxTestChanges {
		out = out[:MaxTestChanges]
	}
	return out, strings.Join(notes, "；"), nil
}

// cappedOutput is a stdout sink that never keeps more than max bytes. Its
// callback lets the caller stop the producer as soon as the cap is crossed.
type cappedOutput struct {
	buf       bytes.Buffer
	max       int
	truncated bool
	onTrunc   func()
}

func (w *cappedOutput) Write(p []byte) (int, error) {
	room := w.max - w.buf.Len()
	if room > 0 {
		keep := p
		if len(keep) > room {
			keep = keep[:room]
		}
		w.buf.Write(keep)
	}
	if len(p) > room && !w.truncated {
		w.truncated = true
		if w.onTrunc != nil {
			w.onTrunc()
		}
	}
	return len(p), nil
}

// gitRunCapped runs git like gitRun while bounding the stdout bytes kept in
// memory. Once stdout crosses the cap the process is cancelled: the evidence
// is already marked incomplete, and a huge --text expansion cannot keep the
// round ending busy. A max of zero or less means unbounded.
func gitRunCapped(dir string, max int, args ...string) (string, bool, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", dir}, args...)...)
	cmd.Env = append(gitEnv(), "GIT_OPTIONAL_LOCKS=0")
	var stderr bytes.Buffer
	stdout := &cappedOutput{max: max, onTrunc: cancel}
	if max <= 0 {
		stdout.max = int(^uint(0) >> 1)
		stdout.onTrunc = nil
	}
	cmd.Stdout = stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if stdout.truncated && ctx.Err() == context.Canceled {
			return stdout.buf.String(), true, nil
		}
		return "", false, fmt.Errorf("git %s 失败：%s：%w", strings.Join(args, " "), strings.TrimSpace(stderr.String()), err)
	}
	return stdout.buf.String(), stdout.truncated, nil
}

// gitRun runs git in dir without trimming its output.
func gitRun(dir string, args ...string) (string, error) {
	out, _, err := gitRunCapped(dir, 0, args...)
	return out, err
}
