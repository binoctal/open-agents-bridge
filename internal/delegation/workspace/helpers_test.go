package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/skill"
)

// isolateGit keeps a test away from this machine's real git configuration.
// HOME is a temporary directory, there is no global or system config, and no
// inherited variable can redirect git to another repository or feed it
// configuration of its own.
func isolateGit(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, name := range append([]string{"GIT_CONFIG", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS", "GIT_TEMPLATE_DIR"}, gitRedirectVars...) {
		unsetenv(t, name)
	}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "GIT_CONFIG_KEY_") || strings.HasPrefix(name, "GIT_CONFIG_VALUE_") {
			unsetenv(t, name)
		}
	}
}

// unsetenv removes an environment variable for the rest of the test. It is
// t.Setenv for a variable that has to be absent rather than empty.
func unsetenv(t *testing.T, name string) {
	t.Helper()
	if value, ok := os.LookupEnv(name); ok {
		t.Setenv(name, value) // puts the variable back when the test ends
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("unset %s: %v", name, err)
		}
	}
}

// gitIn runs git in dir and returns what it printed. Any failure ends the test.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return string(out)
}

// gitLine is gitIn for a command that prints one line.
func gitLine(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return strings.TrimSpace(gitIn(t, dir, args...))
}

// newRepo makes a repository with one commit holding files, and returns its root.
func newRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q", "-b", "main")
	gitIn(t, repo, "config", "user.email", "test@example.com")
	gitIn(t, repo, "config", "user.name", "Test")
	for name, content := range files {
		writeFile(t, filepath.Join(repo, filepath.FromSlash(name)), content)
	}
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "init")
	return repo
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(content)
}

// newWorkspace makes a repository with one commit and a delegation
// workspace from it, under a temporary configuration directory of its own.
func newWorkspace(t *testing.T) (tree *Tree, repo string) {
	t.Helper()
	isolateGit(t)
	repo = newRepo(t, map[string]string{
		"README.md":                 "committed\n",
		".gitignore":                "node_modules/\n",
		"package.json":              "{}\n",
		"packages/web/.gitignore":   "dist/\n",
		"packages/web/package.json": "{}\n",
	})
	tree, err := CreateWorktree(t.TempDir(), repo, "demo")
	if err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	return tree, repo
}

// freezeTime makes every worktree created during the test carry the same
// timestamp.
func freezeTime(t *testing.T, at time.Time) {
	t.Helper()
	old := now
	now = func() time.Time { return at }
	t.Cleanup(func() { now = old })
}

// shortenInstallTimeout makes the timeout path quick to reach.
func shortenInstallTimeout(t *testing.T, limit time.Duration) {
	t.Helper()
	old := installTimeout
	installTimeout = limit
	t.Cleanup(func() { installTimeout = old })
}

// chdir changes the working directory for the rest of the test.
func chdir(t *testing.T, dir string) {
	t.Helper()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
}

// stubScript writes a shell script and returns its path.
func stubScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stub.sh")
	writeFile(t, path, "#!/bin/sh\n"+body)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// checkoutState is everything about a checkout that this package must leave
// alone: the commit, the branch, the index, and what git reports as changed.
type checkoutState struct{ head, branch, index, status string }

func readCheckout(t *testing.T, dir string) checkoutState {
	t.Helper()
	return checkoutState{
		head:   gitLine(t, dir, "rev-parse", "HEAD"),
		branch: gitLine(t, dir, "symbolic-ref", "--short", "HEAD"),
		index:  gitIn(t, dir, "ls-files", "--stage"),
		status: gitIn(t, dir, "status", "--porcelain"),
	}
}

// gitListsWorktree reports whether git lists path among repo's worktrees.
func gitListsWorktree(t *testing.T, repo, path string) bool {
	t.Helper()
	for _, line := range strings.Split(gitIn(t, repo, "worktree", "list", "--porcelain"), "\n") {
		if strings.TrimSpace(line) == "worktree "+path {
			return true
		}
	}
	return false
}

// excludeFile is the path of the shared info/exclude of a worktree.
func excludeFile(t *testing.T, worktree string) string {
	t.Helper()
	return filepath.Join(gitLine(t, worktree, "rev-parse", "--path-format=absolute", "--git-common-dir"), "info", "exclude")
}

// excludeRule is the line InstallSkill adds to that file.
const excludeRule = "/.claude/skills/" + skill.DirName + "/"

// countLines counts the lines of text that equal want.
func countLines(text, want string) int {
	n := 0
	for _, line := range strings.Split(text, "\n") {
		if line == want {
			n++
		}
	}
	return n
}
