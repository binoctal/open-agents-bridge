package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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

func TestIsTestFile(t *testing.T) {
	for path, want := range map[string]bool{
		"a_test.go": true, "src/x.spec.tsx": true, "src/__tests__/y.ts": true, "pkg/test_z.py": true,
		"z_test.py": true, "main.go": false, "testdata/a.go": false, "src/latest.ts": false,
	} {
		if IsTestFile(path) != want {
			t.Errorf("IsTestFile(%q) = %v", path, !want)
		}
	}
}
