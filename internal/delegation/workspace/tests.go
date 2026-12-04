package workspace

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// TestChange is one test file a delegation touched since its base commit
// (docs/delegation-loop-hardening-proposal.md, proposal 3): the evidence the
// acceptor and the commander read to tell a fix from a weakened test. Removed
// are the tests whose definitions went away; Skips is how many skip markers
// (t.Skip, it.skip, xit, .only, pytest skip) were added on balance.
type TestChange struct {
	Path    string   `json:"path"`
	Change  string   `json:"change"`
	Removed []string `json:"removed,omitempty"`
	Skips   int      `json:"skips,omitempty"`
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
)

var (
	testFile = regexp.MustCompile(`(_test\.go|\.(test|spec)\.[cm]?[jt]sx?|_test\.py)$|(^|/)__tests__/|(^|/)test_[^/]*\.py$`)
	testDefs = []*regexp.Regexp{
		regexp.MustCompile(`^\s*func\s+(Test\w*|Benchmark\w*|Fuzz\w*)\s*\(`),
		regexp.MustCompile("^\\s*(?:it|test)(?:\\.\\w+)?\\s*\\(\\s*['\"`]([^'\"`]+)"),
		regexp.MustCompile(`^\s*(?:async\s+)?def\s+(test\w*)\s*\(`),
	}
	testSkip = regexp.MustCompile(`\bt\.Skip(?:f|Now)?\(|\b(?:it|test|describe)\.(?:skip|only|todo)\b|\bx(?:it|test|describe)\s*\(|@pytest\.mark\.(?:skip|skipif|xfail)\b|@unittest\.skip|\bpytest\.skip\(`)
)

// IsTestFile tells whether a path (with slashes) names a test file.
func IsTestFile(path string) bool { return testFile.MatchString(path) }

// TestChanges lists the test files of a worktree that differ from base —
// committed or not, tracked or new — with the tests removed from each and
// the skip markers added. Paths are relative to the worktree.
func TestChanges(dir, base string) ([]TestChange, error) {
	if base == "" {
		return nil, nil
	}
	diff, err := gitRun(dir, "diff", "--no-ext-diff", "--no-color", "--no-renames", "--ignore-submodules", "-U0", base, "--")
	if err != nil {
		return nil, err
	}
	out := parseTestDiff(diff)
	untracked, err := gitRun(dir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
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
	return out, nil
}

// parseTestDiff reads `git diff -U0` and keeps the test files.
func parseTestDiff(diff string) []TestChange {
	var out []TestChange
	var cur *TestChange
	var minus, plus []string
	flush := func() {
		if cur == nil {
			return
		}
		cur.Removed, cur.Skips = weakening(minus, plus)
		out = append(out, *cur)
		cur, minus, plus = nil, nil, nil
	}
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			flush()
			path := diffPath(line)
			if IsTestFile(path) {
				cur = &TestChange{Path: path, Change: TestModified}
			}
		case cur == nil:
		case strings.HasPrefix(line, "new file mode"):
			cur.Change = TestAdded
		case strings.HasPrefix(line, "deleted file mode"):
			cur.Change = TestDeleted
		case strings.HasPrefix(line, "---"), strings.HasPrefix(line, "+++"):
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

// ProjectTestChanges is TestChanges over the main worktree and the others,
// each against its own base commit, with paths relative to the main worktree.
func ProjectTestChanges(main, base string, repos []RepoTree) ([]TestChange, error) {
	out, err := TestChanges(main, base)
	if err != nil {
		return nil, err
	}
	for _, r := range repos {
		got, err := TestChanges(r.Path, r.BaseCommit)
		if err != nil {
			return nil, err
		}
		for _, c := range got {
			c.Path = joinRel(r.Rel, c.Path)
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	if len(out) > MaxTestChanges {
		out = out[:MaxTestChanges]
	}
	return out, nil
}

// gitRun runs git in dir without trimming its output.
func gitRun(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"--no-optional-locks", "-C", dir}, args...)...)
	cmd.Env = append(gitEnv(), "GIT_OPTIONAL_LOCKS=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s 失败：%s：%w", strings.Join(args, " "), strings.TrimSpace(stderr.String()), err)
	}
	return stdout.String(), nil
}
