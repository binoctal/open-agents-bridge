package workspace

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func gitTestIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func writeTestFile(t *testing.T, dir, name, text string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Proposal 3: the list of test files a delegation touched, with the tests it
// removed and the skips it added — committed or not, tracked or new.
func TestTestChanges(t *testing.T) {
	dir := t.TempDir()
	gitTestIn(t, dir, "init", "-q")
	writeTestFile(t, dir, "a_test.go", "package a\n\nfunc TestOne(t *testing.T) {}\n\nfunc TestTwo(t *testing.T) {}\n")
	writeTestFile(t, dir, "web/x.test.ts", "it('keeps', () => {})\nit('drops', () => {})\n")
	writeTestFile(t, dir, "test_gone.py", "def test_a():\n    pass\n")
	writeTestFile(t, dir, "main.go", "package a\n")
	gitTestIn(t, dir, "add", "-A")
	gitTestIn(t, dir, "commit", "-qm", "base")
	base := gitTestIn(t, dir, "rev-parse", "HEAD")
	base = base[:len(base)-1]

	// Committed: TestTwo removed, a skip added.
	writeTestFile(t, dir, "a_test.go", "package a\n\nfunc TestOne(t *testing.T) {\n\tt.Skip(\"later\")\n}\n")
	gitTestIn(t, dir, "commit", "-qam", "weaken")
	// Uncommitted: a test renamed into .skip, a file deleted, a new test, a
	// non-test change.
	writeTestFile(t, dir, "web/x.test.ts", "it('keeps', () => {})\nit.skip('drops', () => {})\n")
	if err := os.Remove(filepath.Join(dir, "test_gone.py")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, dir, "new_test.go", "package a\n\nfunc TestNew(t *testing.T) { t.Skip() }\n")
	writeTestFile(t, dir, "main.go", "package a\n\nvar x = 1\n")

	got, err := TestChanges(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	want := []TestChange{
		{Path: "a_test.go", Change: TestModified, Removed: []string{"TestTwo"}, Skips: 1},
		{Path: "new_test.go", Change: TestAdded, Skips: 1},
		{Path: "test_gone.py", Change: TestDeleted, Removed: []string{"test_a"}},
		{Path: "web/x.test.ts", Change: TestModified, Skips: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("TestChanges =\n%+v\nwant\n%+v", got, want)
	}
}

// ADR 0018 third batch: the deletion side of a test diff carries assertion
// excerpts, capped inside one file. The excerpt keeps the original line,
// including its indentation; only the diff's '-' prefix is gone.
func TestAssertionExcerptsAndPerFileCap(t *testing.T) {
	dir := t.TempDir()
	gitTestIn(t, dir, "init", "-q")
	writeTestFile(t, dir, "a_test.go", `package a

import "testing"

func TestA(t *testing.T) {
	assert.Equal(t, 1, got)
	require.NoError(t, err)
	t.Errorf("bad %d", 1)
	t.Fatalf("fatal %d", 1)
	assert.True(t, ok)
	require.Equal(t, 2, got)
}
`)
	writeTestFile(t, dir, "web/x.test.ts", "expect(value).toBe(1)\nexpect(other).toEqual({a: 1})\n")
	gitTestIn(t, dir, "add", "-A")
	gitTestIn(t, dir, "commit", "-qm", "base")
	base := gitTestIn(t, dir, "rev-parse", "HEAD")
	base = base[:len(base)-1]

	writeTestFile(t, dir, "a_test.go", `package a

import "testing"

func TestA(t *testing.T) {
	assert.Equal(t, 10, got)
	require.NoError(t, nil)
	t.Errorf("bad %d", 2)
	t.Fatalf("fatal %d", 2)
	assert.True(t, !ok)
	require.Equal(t, 20, got)
}
`)
	writeTestFile(t, dir, "web/x.test.ts", "expect(value).toBe(2)\nexpect(other).toEqual({a: 2})\n")

	got, err := TestChanges(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]TestChange{}
	for _, change := range got {
		byPath[change.Path] = change
	}
	goAssertions := byPath["a_test.go"].AssertionsChanged
	wantGo := []string{
		"\tassert.Equal(t, 1, got)",
		"\trequire.NoError(t, err)",
		"\tt.Errorf(\"bad %d\", 1)",
		"\tt.Fatalf(\"fatal %d\", 1)",
		"\tassert.True(t, ok)",
	}
	if !reflect.DeepEqual(goAssertions, wantGo) {
		t.Fatalf("Go assertions = %#v, want %#v", goAssertions, wantGo)
	}
	wantTS := []string{"expect(value).toBe(1)", "expect(other).toEqual({a: 1})"}
	if !reflect.DeepEqual(byPath["web/x.test.ts"].AssertionsChanged, wantTS) {
		t.Fatalf("TS assertions = %#v, want %#v", byPath["web/x.test.ts"].AssertionsChanged, wantTS)
	}
}

// The file cap is ten path-sorted test files; the eleventh still appears in
// testsTouched, only its informational excerpts are absent.
func TestAssertionExcerptsFileCap(t *testing.T) {
	dir := t.TempDir()
	gitTestIn(t, dir, "init", "-q")
	for i := 1; i <= 11; i++ {
		writeTestFile(t, dir, fmt.Sprintf("f%02d.test.ts", i), "expect(value).toBe(1)\n")
	}
	gitTestIn(t, dir, "add", "-A")
	gitTestIn(t, dir, "commit", "-qm", "base")
	base := gitTestIn(t, dir, "rev-parse", "HEAD")
	base = base[:len(base)-1]
	for i := 1; i <= 11; i++ {
		writeTestFile(t, dir, fmt.Sprintf("f%02d.test.ts", i), "expect(value).toBe(2)\n")
	}

	got, err := TestChanges(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	withAssertions := 0
	for _, change := range got {
		if len(change.AssertionsChanged) > 0 {
			withAssertions++
		}
		if change.Path == "f11.test.ts" && len(change.AssertionsChanged) != 0 {
			t.Fatalf("the eleventh file kept excerpts: %+v", change)
		}
	}
	if len(got) != 11 || withAssertions != MaxAssertionFiles {
		t.Fatalf("changes = %d, files with assertions = %d; want 11 and %d", len(got), withAssertions, MaxAssertionFiles)
	}
}

// Snapshot and testdata families count as test files. --text must override a
// binary attribute, or this snapshot's line-level assertion excerpt never appears.
func TestSnapshotAndTestDataDiffUsesText(t *testing.T) {
	dir := t.TempDir()
	gitTestIn(t, dir, "init", "-q")
	writeTestFile(t, dir, ".gitattributes", "* binary\n")
	writeTestFile(t, dir, "web/__snapshots__/x.snap", "exports[`x`] = `expect(old).toBe(1)`;\n")
	writeTestFile(t, dir, "testdata/golden.txt", "old\n")
	gitTestIn(t, dir, "add", "-A")
	gitTestIn(t, dir, "commit", "-qm", "base")
	base := gitTestIn(t, dir, "rev-parse", "HEAD")
	base = base[:len(base)-1]
	writeTestFile(t, dir, "web/__snapshots__/x.snap", "exports[`x`] = `expect(new).toBe(1)`;\n")
	writeTestFile(t, dir, "testdata/golden.txt", "new\n")

	got, err := TestChanges(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]TestChange{}
	for _, change := range got {
		byPath[change.Path] = change
	}
	snap, ok := byPath["web/__snapshots__/x.snap"]
	if !ok || snap.Change != TestModified {
		t.Fatalf("snapshot change missing: %+v", got)
	}
	want := []string{"exports[`x`] = `expect(old).toBe(1)`;"}
	if !reflect.DeepEqual(snap.AssertionsChanged, want) {
		t.Fatalf("snapshot assertions = %#v, want %#v", snap.AssertionsChanged, want)
	}
	if byPath["testdata/golden.txt"].Change != TestModified {
		t.Fatalf("testdata change missing: %+v", got)
	}
}

// The diff reader keeps at most its byte cap in memory. Once --text expands
// past that cap, the evidence is cut and the round-visible note says so.
func TestTestChangesDiffByteCapAddsNote(t *testing.T) {
	dir := t.TempDir()
	gitTestIn(t, dir, "init", "-q")
	longOld := "expect(value).toBe(1) // " + strings.Repeat("old", 100) + "\n"
	writeTestFile(t, dir, "web/x.test.ts", longOld)
	gitTestIn(t, dir, "add", "-A")
	gitTestIn(t, dir, "commit", "-qm", "base")
	base := gitTestIn(t, dir, "rev-parse", "HEAD")
	base = base[:len(base)-1]
	writeTestFile(t, dir, "web/x.test.ts", "expect(value).toBe(2)\n")

	const limit = 96
	diff, truncated, err := gitRunCapped(dir, limit, "diff", "--no-ext-diff", "--no-color", "--no-renames", "--ignore-submodules", "--text", "-U0", base, "--")
	if err != nil {
		t.Fatal(err)
	}
	if !truncated || len(diff) > limit {
		t.Fatalf("capped diff truncated=%v len=%d, want truncation at %d bytes", truncated, len(diff), limit)
	}

	oldLimit := testDiffByteLimit
	testDiffByteLimit = limit
	t.Cleanup(func() { testDiffByteLimit = oldLimit })
	_, note, err := testChanges(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("测试文件证据 diff 超过 %d 字节上限，已截断，testsTouched 可能不完整", limit)
	if note != want {
		t.Fatalf("note = %q, want %q", note, want)
	}
}

// A removed assertion whose own text starts with "--" appears in the diff as
// "--- ..."; it is hunk content, not the file header, and must stay in the
// informational excerpts.
func TestAssertionExcerptKeepsDoubleDashContentLine(t *testing.T) {
	dir := t.TempDir()
	gitTestIn(t, dir, "init", "-q")
	writeTestFile(t, dir, "web/x.test.ts", "-- expect(old).toBe(1)\n")
	gitTestIn(t, dir, "add", "-A")
	gitTestIn(t, dir, "commit", "-qm", "base")
	base := gitTestIn(t, dir, "rev-parse", "HEAD")
	base = base[:len(base)-1]
	writeTestFile(t, dir, "web/x.test.ts", "-- expect(new).toBe(1)\n")

	got, err := TestChanges(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !reflect.DeepEqual(got[0].AssertionsChanged, []string{"-- expect(old).toBe(1)"}) {
		t.Fatalf("TestChanges = %+v, want the double-dash assertion excerpt", got)
	}
}

func TestIsTestFile(t *testing.T) {
	for path, want := range map[string]bool{
		"a_test.go": true, "src/x.spec.tsx": true, "src/__tests__/y.ts": true, "pkg/test_z.py": true,
		"z_test.py": true, "testdata/a.go": true, "src/__snapshots__/x.js": true, "web/x.snap": true,
		"main.go": false, "src/latest.ts": false,
	} {
		if IsTestFile(path) != want {
			t.Errorf("IsTestFile(%q) = %v", path, !want)
		}
	}
}
