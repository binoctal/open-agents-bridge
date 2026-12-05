package policy

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// requireGit skips the test when git is not installed.
func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git is not available here, the hook defence cannot be exercised against real git: %v", err)
	}
}

// gitEnv is a complete environment for git in a test. The home directory is
// redirected and the global and system configuration are switched off, so no
// git configuration of this machine or this user takes part.
func gitEnv(home string, extra ...string) []string {
	env := []string{
		"HOME=" + home,
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=probe",
		"GIT_AUTHOR_EMAIL=probe@example.invalid",
		"GIT_COMMITTER_NAME=probe",
		"GIT_COMMITTER_EMAIL=probe@example.invalid",
		"GIT_EDITOR=true",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	}
	return append(env, extra...)
}

// gitRun runs git in dir with exactly env and returns its combined output and
// exit code. A git that cannot be started at all fails the test.
func gitRun(t *testing.T, dir string, env []string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = env
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err == nil {
		return out.String(), 0
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("git %s could not run: %v", strings.Join(args, " "), err)
	}
	return out.String(), exit.ExitCode()
}

// gitFails runs git and requires it to fail with the hook's message in its
// output; it returns the output for the further assertions of the test.
func gitFails(t *testing.T, dir string, env []string, label string, args ...string) string {
	t.Helper()
	out, code := gitRun(t, dir, env, args...)
	if code == 0 {
		t.Fatalf("%s: git %s succeeded although the hook defence is pinned, output:\n%s", label, strings.Join(args, " "), out)
	}
	if !strings.Contains(out, "main session") {
		t.Fatalf("%s: git %s failed for another reason than the installed hook (exit %d):\n%s", label, strings.Join(args, " "), code, out)
	}
	return out
}

// gitRepo is the layout of one test: a repository with one commit on master
// made without the defence, a redirected home, a hooks directory and a bare
// remote. bare is created lazily by remote().
type gitRepo struct {
	t     *testing.T
	root  string
	home  string
	repo  string
	hooks string
	bare  string
}

func newGitRepo(t *testing.T) *gitRepo {
	t.Helper()
	requireGit(t)
	r := &gitRepo{t: t, root: t.TempDir()}
	r.home = filepath.Join(r.root, "home")
	r.repo = filepath.Join(r.root, "repo")
	r.hooks = filepath.Join(r.root, "record", "hooks")
	r.bare = filepath.Join(r.root, "remote.git")
	if err := os.Mkdir(r.home, 0o700); err != nil {
		t.Fatal(err)
	}
	r.run(r.root, "init", "-q", "-b", "master", r.repo)
	r.run(r.repo, "commit", "-q", "--allow-empty", "-m", "base")
	return r
}

// free is git's environment without the defence: the way the main session
// works.
func (r *gitRepo) free() []string { return gitEnv(r.home) }

// pinned is git's environment with the defence: the way a terminal command of
// a delegated session runs.
func (r *gitRepo) pinned() []string {
	r.t.Helper()
	if err := InstallHooks(r.hooks); err != nil {
		r.t.Fatalf("install hooks: %v", err)
	}
	return gitEnv(r.home, HookEnv(r.hooks)...)
}

// run runs git without the defence and requires it to succeed.
func (r *gitRepo) run(dir string, args ...string) string {
	r.t.Helper()
	out, code := gitRun(r.t, dir, r.free(), args...)
	if code != 0 {
		r.t.Fatalf("setup: git %s failed (exit %d):\n%s", strings.Join(args, " "), code, out)
	}
	return out
}

// remote creates the bare remote once and returns its path.
func (r *gitRepo) remote() string {
	r.t.Helper()
	if _, err := os.Stat(r.bare); err == nil {
		return r.bare
	}
	r.run(r.root, "init", "-q", "--bare", "-b", "master", r.bare)
	return r.bare
}

// refs lists the refs of a repository, one "<path> <object>" line each.
func (r *gitRepo) refs(dir string) string {
	r.t.Helper()
	return r.run(dir, "for-each-ref", "--format=%(refname) %(objectname)")
}

func TestHookEnvPinsTheHookDirectory(t *testing.T) {
	if got := HookEnv(""); got != nil {
		t.Fatalf("HookEnv of an empty directory = %v, want nil", got)
	}
	hooks := filepath.Join(t.TempDir(), "record", "hooks")
	want := []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0=" + hooks,
	}
	if got := HookEnv(hooks); !reflect.DeepEqual(got, want) {
		t.Fatalf("HookEnv = %v, want %v", got, want)
	}

	// The form is one real git honours, not only three strings.
	requireGit(t)
	r := newGitRepo(t)
	out, code := gitRun(t, r.repo, gitEnv(r.home, HookEnv(hooks)...), "config", "--get", "core.hooksPath")
	if code != 0 || strings.TrimSpace(out) != hooks {
		t.Fatalf("core.hooksPath seen by git = %q (exit %d), want %q", strings.TrimSpace(out), code, hooks)
	}
}

func TestInstallHooksWritesExecutableScripts(t *testing.T) {
	hooks := filepath.Join(t.TempDir(), "record", "hooks")
	if err := InstallHooks(hooks); err != nil {
		t.Fatalf("install: %v", err)
	}
	if err := InstallHooks(hooks); err != nil {
		t.Fatalf("installing twice must be harmless, got %v", err)
	}
	if err := InstallHooks(""); err == nil {
		t.Fatal("an empty hooks directory must be refused: there is nothing to pin")
	}

	names := []string{}
	for _, h := range hookScripts {
		names = append(names, h.name)
		path := filepath.Join(hooks, h.name)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("hook %s: %v", h.name, err)
		}
		if string(data) != h.script {
			t.Errorf("hook %s: content differs from its script", h.name)
		}
		if !strings.HasPrefix(string(data), "#!/bin/sh\n") {
			t.Errorf("hook %s: must start with a POSIX shell shebang", h.name)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if !info.Mode().IsRegular() || info.Mode().Perm() != 0o700 {
				t.Errorf("hook %s: mode = %v, want a regular file 0700 (git runs only executable hooks)", h.name, info.Mode())
			}
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(hooks)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Errorf("hooks directory mode = %v, want 0700", info.Mode().Perm())
		}
	}
	// Nothing but the three hooks is left behind by the temporary files.
	entries, err := os.ReadDir(hooks)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(hookScripts) {
		var got []string
		for _, e := range entries {
			got = append(got, e.Name())
		}
		t.Errorf("hooks directory holds %v, want exactly %v", got, names)
	}

	// A directory that exists with wider permissions is narrowed.
	wide := filepath.Join(t.TempDir(), "wide")
	if err := os.Mkdir(wide, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := InstallHooks(wide); err != nil {
		t.Fatalf("install into an existing directory: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(wide)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Errorf("existing hooks directory mode = %v, want 0700", info.Mode().Perm())
		}
	}
}

// The scripts are fed by hand, without git: the parsing of the
// "<old> <new> <ref>" lines does not depend on a git version.
func TestReferenceTransactionScriptJudgesOnlyDelegateRefs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the hook scripts are POSIX shell")
	}
	hooks := filepath.Join(t.TempDir(), "hooks")
	if err := InstallHooks(hooks); err != nil {
		t.Fatal(err)
	}
	const zero = "0000000000000000000000000000000000000000"
	const sha = "0123456789abcdef0123456789abcdef01234567"
	cases := []struct {
		name  string
		stdin string
		fail  bool
		why   string
	}{
		{"new delegate branch", zero + " " + sha + " refs/heads/delegate/dl-1\n", true, "creating a delegate ref is an update of it"},
		{"moved delegate branch", sha + " " + zero + " refs/heads/delegate/dl-1\n", true, "deleting a delegate ref is an update of it"},
		{"deeply named delegate branch", zero + " " + sha + " refs/heads/delegate/a/b\n", true, "the rule covers every depth below delegate/"},
		{"commit on a delegate branch", zero + " " + sha + " HEAD\n" + zero + " " + sha + " refs/heads/delegate/dl-2\n", true, "one commit transaction reports HEAD and the branch; the branch decides"},
		{"last line without a newline", zero + " " + sha + " refs/heads/delegate/dl-3", true, "a missing final newline must not hide a ref"},
		{"plain branch", zero + " " + sha + " refs/heads/feature/x\n", false, "ordinary branches stay available"},
		{"branch named delegate without a slash", zero + " " + sha + " refs/heads/delegate\n", false, "the rule is refs/heads/delegate/*"},
		{"tag and remote ref", zero + " " + sha + " refs/tags/v1\n" + zero + " " + sha + " refs/remotes/origin/delegate/x\n", false, "only local branches are owned by the main session"},
		{"empty input", "", false, "a transaction without lines approves"},
	}
	for _, c := range cases {
		cmd := exec.Command("/bin/sh", filepath.Join(hooks, "reference-transaction"))
		cmd.Stdin = strings.NewReader(c.stdin)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		err := cmd.Run()
		failed := err != nil
		if err != nil && !isExitError(err) {
			t.Fatalf("%s: hook could not run: %v", c.name, err)
		}
		if failed != c.fail {
			t.Errorf("%s: hook failed = %v, want %v — %s; output:\n%s", c.name, failed, c.fail, c.why, out.String())
		}
		if c.fail && !strings.Contains(out.String(), "main session") {
			t.Errorf("%s: refusal without the message naming the main session: %q", c.name, out.String())
		}
	}
}

func isExitError(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit)
}

// The layout of a delegation: the main session makes a linked worktree on a
// delegate branch; the delegated session works there under the defence. Its
// commit fails through pre-commit and the branch does not move.
func TestPreCommitHookBlocksTheCommitOfADelegateWorktree(t *testing.T) {
	r := newGitRepo(t)
	worktree := filepath.Join(r.root, "worktrees", "dl-1")
	r.run(r.repo, "worktree", "add", "-q", "-b", "delegate/dl-1", worktree)
	pinned := r.pinned()

	if err := os.WriteFile(filepath.Join(worktree, "notes.txt"), []byte("work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := gitRun(t, worktree, pinned, "add", "-A"); code != 0 {
		t.Fatalf("staging must stay available to the session, exit %d:\n%s", code, out)
	}
	out := gitFails(t, worktree, pinned, "commit in the delegate worktree", "commit", "-q", "-m", "from the delegate")
	if !strings.Contains(out, "commits are made by the main session") {
		t.Errorf("pre-commit message missing, got:\n%s", out)
	}
	// The refusal is a refusal: the branch still points at the base commit.
	count, code := gitRun(t, worktree, pinned, "rev-list", "--count", "HEAD")
	if code != 0 || strings.TrimSpace(count) != "1" {
		t.Errorf("the delegate branch moved despite the hook: %s commits where the base commit is the only one (exit %d)", strings.TrimSpace(count), code)
	}
	// pre-commit does not look at the branch: a commit on master is refused too.
	gitFails(t, r.repo, pinned, "commit on master", "commit", "-q", "--allow-empty", "-m", "on master")
}

// A commit made while the defence was not active (the main session, or
// --no-verify) is still not pushed: pre-push refuses before anything leaves.
func TestPrePushHookBlocksThePushToABareRemote(t *testing.T) {
	r := newGitRepo(t)
	remote := r.remote()
	r.run(r.repo, "commit", "-q", "--allow-empty", "-m", "made without the defence")
	pinned := r.pinned()

	out := gitFails(t, r.repo, pinned, "push to the bare remote", "push", "-q", remote, "master:refs/heads/to-main")
	if !strings.Contains(out, "pushes are made by the main session") {
		t.Errorf("pre-push message missing, got:\n%s", out)
	}
	if refs := r.refs(remote); strings.TrimSpace(refs) != "" {
		t.Errorf("the push reached the remote despite the hook, remote refs:\n%s", refs)
	}
}

// pre-commit can be skipped with --no-verify. On a delegate branch that is not
// enough: reference-transaction refuses the branch update itself.
func TestReferenceTransactionHookBlocksDelegateRefs(t *testing.T) {
	r := newGitRepo(t)
	pinned := r.pinned()

	// Proof that --no-verify really skips pre-commit under the defence.
	if out, code := gitRun(t, r.repo, pinned, "commit", "-q", "--no-verify", "--allow-empty", "-m", "skipped pre-commit"); code != 0 {
		t.Fatalf("a --no-verify commit on an ordinary branch was expected to pass, exit %d:\n%s", code, out)
	}
	// Ordinary branches stay available under the defence.
	if out, code := gitRun(t, r.repo, pinned, "branch", "plain-feature"); code != 0 {
		t.Fatalf("creating an ordinary branch must not be blocked, exit %d:\n%s", code, out)
	}

	before := r.refs(r.repo)
	r.gitFailsOnRepo(t, pinned, "update-ref", []string{"update-ref", "refs/heads/delegate/x", "HEAD"})
	r.gitFailsOnRepo(t, pinned, "branch", []string{"branch", "delegate/y"})
	r.gitFailsOnRepo(t, pinned, "checkout -b", []string{"checkout", "-b", "delegate/z"})
	r.gitFailsOnRepo(t, pinned, "switch -c", []string{"switch", "-c", "delegate/w"})
	if after := r.refs(r.repo); after != before {
		t.Errorf("a refused ref update changed the refs.\nbefore:\n%s\nafter:\n%s", before, after)
	}

	// The case the hook exists for: the delegate branch already points at the
	// workspace (the main session made it), pre-commit is skipped.
	r.run(r.repo, "branch", "delegate/dl-1")
	r.run(r.repo, "checkout", "-q", "delegate/dl-1")
	before = r.refs(r.repo)
	gitFails(t, r.repo, pinned, "commit --no-verify on the delegate branch", "commit", "-q", "--no-verify", "--allow-empty", "-m", "past pre-commit")
	if after := r.refs(r.repo); after != before {
		t.Errorf("--no-verify moved the delegate branch.\nbefore:\n%s\nafter:\n%s", before, after)
	}

	// The same in a linked worktree, where the shared refs live in the main
	// repository but the command runs in the worktree.
	worktree := filepath.Join(r.root, "worktrees", "dl-2")
	r.run(r.repo, "worktree", "add", "-q", "-b", "delegate/dl-2", worktree)
	before = r.refs(r.repo)
	gitFails(t, worktree, pinned, "commit --no-verify in a delegate worktree", "commit", "-q", "--no-verify", "--allow-empty", "-m", "from the worktree")
	if after := r.refs(r.repo); after != before {
		t.Errorf("--no-verify moved the worktree's delegate branch.\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// gitFailsOnRepo is gitFails for the main repository.
func (r *gitRepo) gitFailsOnRepo(t *testing.T, env []string, label string, args []string) {
	t.Helper()
	gitFails(t, r.repo, env, label, args...)
}

// With the delegation's repositories listed, the hooks refuse there — in a
// linked worktree of it as well — and let a repository of its own that a
// test suite makes under the temporary directory commit and push.
func TestHooksGuardOnlyTheListedRepositories(t *testing.T) {
	r := newGitRepo(t)
	common := strings.TrimSpace(r.run(r.repo, "rev-parse", "--path-format=absolute", "--git-common-dir"))
	if err := InstallHooks(r.hooks, common); err != nil {
		t.Fatalf("install hooks: %v", err)
	}
	pinned := gitEnv(r.home, HookEnv(r.hooks)...)

	gitFails(t, r.repo, pinned, "guarded repository", "commit", "-q", "--allow-empty", "-m", "x")
	linked := filepath.Join(r.root, "linked")
	r.run(r.repo, "worktree", "add", "-q", "-b", "side", linked)
	gitFails(t, linked, pinned, "linked worktree of the guarded repository", "commit", "-q", "--allow-empty", "-m", "x")

	other := filepath.Join(r.root, "other")
	if out, code := gitRun(t, r.root, pinned, "init", "-q", "-b", "master", other); code != 0 {
		t.Fatalf("init other: %s", out)
	}
	if out, code := gitRun(t, other, pinned, "commit", "-q", "--allow-empty", "-m", "x"); code != 0 {
		t.Fatalf("a commit in a repository the delegation does not own was refused (exit %d):\n%s", code, out)
	}
	bare := r.remote()
	if out, code := gitRun(t, other, pinned, "push", "-q", bare, "master:refs/heads/other"); code != 0 {
		t.Fatalf("a push from a repository the delegation does not own was refused (exit %d):\n%s", code, out)
	}
	if out, code := gitRun(t, other, pinned, "branch", "delegate/x"); code != 0 {
		t.Fatalf("a delegate/* branch in a repository the delegation does not own was refused (exit %d):\n%s", code, out)
	}
}
