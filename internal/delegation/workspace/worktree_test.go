package workspace

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

var (
	repoKeyPattern = regexp.MustCompile(`^[0-9a-f]{12}$`)
	// frozen is the moment every worktree in a test is created at.
	frozen = time.Date(2026, 11, 29, 14, 30, 12, 0, time.Local)
)

// stamp is the timestamp a worktree gets `seconds` after the frozen moment.
func stamp(seconds int) string {
	return frozen.Add(time.Duration(seconds) * time.Second).Format(timestampLayout)
}

// Task 7.1 and 7.6. Spec delegation-workspace scenarios "一条命令建好委托工作区"
// and "主检出不受影响": the worktree sits where it was promised, starts at the
// source HEAD without the uncommitted work, and the source checkout is
// exactly as it was.
func TestCreateWorktreeMakesALinkedWorktreeFromHead(t *testing.T) {
	isolateGit(t)
	repo := newRepo(t, map[string]string{"README.md": "committed\n", ".gitignore": "node_modules/\n"})
	// Work a delegation does not start from: a staged file, an unstaged edit
	// and an untracked file.
	writeFile(t, filepath.Join(repo, "staged.txt"), "staged\n")
	gitIn(t, repo, "add", "staged.txt")
	writeFile(t, filepath.Join(repo, "README.md"), "uncommitted edit\n")
	writeFile(t, filepath.Join(repo, "untracked.txt"), "untracked\n")
	before := readCheckout(t, repo)
	if before.status == "" {
		t.Fatal("the fixture should have a dirty source checkout")
	}
	freezeTime(t, frozen)
	configDir := t.TempDir()

	tree, err := CreateWorktree(configDir, repo, "fix login")
	if err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}

	// Path, branch and base are as specified.
	if want := filepath.Join(configDir, "worktrees", tree.RepoKey, "delegate-fix-login-"+stamp(0)); tree.Path != want {
		t.Errorf("Path = %q, want %q", tree.Path, want)
	}
	if want := "delegate/fix-login-" + stamp(0); tree.Branch != want {
		t.Errorf("Branch = %q, want %q", tree.Branch, want)
	}
	if tree.BaseCommit != before.head {
		t.Errorf("BaseCommit = %q, want the source HEAD %q", tree.BaseCommit, before.head)
	}
	if tree.SourceRepo != repo {
		t.Errorf("SourceRepo = %q, want %q", tree.SourceRepo, repo)
	}
	if !repoKeyPattern.MatchString(tree.RepoKey) {
		t.Errorf("RepoKey = %q, want 12 lower-case hex characters", tree.RepoKey)
	}

	// The branch starts at the source HEAD and git knows the worktree.
	if got := gitLine(t, tree.Path, "rev-parse", "HEAD"); got != before.head {
		t.Errorf("worktree HEAD = %q, want %q", got, before.head)
	}
	if got := gitLine(t, tree.Path, "symbolic-ref", "--short", "HEAD"); got != tree.Branch {
		t.Errorf("worktree branch = %q, want %q", got, tree.Branch)
	}
	if !gitListsWorktree(t, repo, tree.Path) || !gitListsWorktree(t, repo, repo) {
		t.Errorf("git worktree list does not know both worktrees:\n%s", gitIn(t, repo, "worktree", "list", "--porcelain"))
	}
	// It is a linked worktree, not a repository of its own.
	if info, err := os.Stat(filepath.Join(tree.Path, ".git")); err != nil || info.IsDir() {
		t.Errorf(".git in the worktree should be a file pointing at the repository, got %v, %v", info, err)
	}

	// It holds the commit and nothing of the uncommitted work.
	if got := readFile(t, filepath.Join(tree.Path, "README.md")); got != "committed\n" {
		t.Errorf("README.md in the worktree = %q, want the committed content", got)
	}
	for _, name := range []string{"staged.txt", "untracked.txt"} {
		if _, err := os.Stat(filepath.Join(tree.Path, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s from the source checkout was carried into the worktree (err=%v)", name, err)
		}
	}
	// Spec scenario "init 之后的状态": nothing to commit in the workspace.
	if got := gitIn(t, tree.Path, "status", "--porcelain", "--untracked-files=all"); got != "" {
		t.Errorf("git status of the new workspace is not clean:\n%s", got)
	}

	// 7.6: the source checkout is exactly as it was — branch, index, status.
	if after := readCheckout(t, repo); after != before {
		t.Errorf("the source checkout changed.\nbefore: %+v\nafter:  %+v", before, after)
	}
}

// --repo may be any directory inside the repository; without it the current
// directory's repository is used. Either way the worktree lands under the
// one key the repository has.
func TestCreateWorktreeFindsTheRepositoryFromAnyDirectoryInsideIt(t *testing.T) {
	isolateGit(t)
	repo := newRepo(t, map[string]string{"README.md": "root\n", "packages/app/package.json": "{}\n"})
	app := filepath.Join(repo, "packages", "app")
	configDir := t.TempDir()

	named, err := CreateWorktree(configDir, app, "named")
	if err != nil {
		t.Fatalf("CreateWorktree from a subdirectory: %v", err)
	}
	chdir(t, app)
	unnamed, err := CreateWorktree(configDir, "", "unnamed")
	if err != nil {
		t.Fatalf("CreateWorktree from the current directory: %v", err)
	}

	for _, tree := range []*Tree{named, unnamed} {
		if tree.SourceRepo != repo {
			t.Errorf("SourceRepo = %q, want the repository root %q", tree.SourceRepo, repo)
		}
		if !gitListsWorktree(t, repo, tree.Path) {
			t.Errorf("%s is not registered in %s", tree.Path, repo)
		}
		if !gitListsWorktree(t, tree.Path, tree.Path) {
			t.Errorf("git inside the worktree does not list it: %s", tree.Path)
		}
	}
	if named.RepoKey != unnamed.RepoKey {
		t.Errorf("the same repository got two keys: %s and %s", named.RepoKey, unnamed.RepoKey)
	}
	if filepath.Dir(named.Path) != filepath.Dir(unnamed.Path) {
		t.Errorf("worktrees of one repository sit in two directories: %s and %s", named.Path, unnamed.Path)
	}
	other := newRepo(t, map[string]string{"README.md": "another repository\n"})
	third, err := CreateWorktree(configDir, other, "third")
	if err != nil {
		t.Fatal(err)
	}
	if third.RepoKey == named.RepoKey {
		t.Errorf("another repository got the same key %s", third.RepoKey)
	}
}

// Two worktrees made in the same second must not share a name, and neither
// may take a branch that is already there: removing a worktree by hand
// leaves its branch behind.
func TestCreateWorktreeNeverReusesATakenName(t *testing.T) {
	isolateGit(t)
	repo := newRepo(t, map[string]string{"README.md": "x\n"})
	freezeTime(t, frozen)
	configDir := t.TempDir()

	first, err := CreateWorktree(configDir, repo, "demo")
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	second, err := CreateWorktree(configDir, repo, "demo")
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if first.Path == second.Path || first.Branch == second.Branch {
		t.Errorf("two worktrees share a name: %q / %q", first.Path, second.Path)
	}
	if want := "delegate/demo-" + stamp(1); second.Branch != want {
		t.Errorf("second Branch = %q, want %q", second.Branch, want)
	}
	if !gitListsWorktree(t, repo, second.Path) {
		t.Errorf("%s is not registered", second.Path)
	}
	// Spec scenario "同一仓库多次 init": the first one is not disturbed.
	if !gitListsWorktree(t, repo, first.Path) || gitLine(t, first.Path, "rev-parse", "HEAD") != first.BaseCommit {
		t.Errorf("the first workspace changed while the second was made")
	}

	gitIn(t, repo, "branch", "delegate/later-"+stamp(0))
	third, err := CreateWorktree(configDir, repo, "later")
	if err != nil {
		t.Fatalf("third (its first name is taken by a branch with no worktree): %v", err)
	}
	if want := "delegate/later-" + stamp(1); third.Branch != want {
		t.Errorf("third Branch = %q, want %q", third.Branch, want)
	}
}

func TestSanitizeNameKeepsOnlyPlainCharacters(t *testing.T) {
	cases := []struct{ in, want string }{
		{"fix login", "fix-login"},
		{"Fix_Login-2.0", "Fix_Login-2.0"},
		{"../../etc/passwd", "etc-passwd"},
		{`a\b/c`, "a-b-c"},
		{"a..b", "a.b"},
		{".hidden", "hidden"},
		{"--dashes--", "dashes"},
		{"修复 login", "login"},
		{"中文", "task"},
		{"..", "task"},
		{"", "task"},
		{"   ", "task"},
		{strings.Repeat("x", 60), strings.Repeat("x", 40)},
		{strings.Repeat("x", 39) + "-y", strings.Repeat("x", 39)},
		{strings.Repeat("a.b", 13) + "a", strings.Repeat("a.b", 13) + "a"},
	}
	for _, c := range cases {
		if got := sanitizeName(c.in); got != c.want {
			t.Errorf("sanitizeName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// A short name with nothing usable in it is still a valid one.
func TestCreateWorktreeAcceptsANameWithNothingUsableInIt(t *testing.T) {
	isolateGit(t)
	repo := newRepo(t, map[string]string{"README.md": "x\n"})
	freezeTime(t, frozen)
	tree, err := CreateWorktree(t.TempDir(), repo, "..")
	if err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	if want := "delegate/task-" + stamp(0); tree.Branch != want {
		t.Errorf("Branch = %q, want %q", tree.Branch, want)
	}
}

// The directory named on the command line decides which repository is used,
// not a GIT_DIR exported somewhere upstream in the bridge's environment.
func TestCreateWorktreeIgnoresGitEnvironmentThatPointsElsewhere(t *testing.T) {
	isolateGit(t)
	repo := newRepo(t, map[string]string{"README.md": "the repository that was named\n"})
	other := newRepo(t, map[string]string{"README.md": "another repository\n"})
	head := gitLine(t, repo, "rev-parse", "HEAD")

	// Set once the fixture is in place: it would lead the test's own git
	// calls to the other repository just the same.
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	tree, err := CreateWorktree(t.TempDir(), repo, "a")
	os.Unsetenv("GIT_DIR")
	os.Unsetenv("GIT_WORK_TREE")
	if err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	if tree.SourceRepo != repo {
		t.Errorf("SourceRepo = %q, want %q", tree.SourceRepo, repo)
	}
	if tree.BaseCommit != head {
		t.Errorf("BaseCommit = %q, want the HEAD of the named repository %q", tree.BaseCommit, head)
	}
	if !gitListsWorktree(t, repo, tree.Path) || gitListsWorktree(t, other, tree.Path) {
		t.Errorf("the worktree must be registered in %s and not in %s", repo, other)
	}
}

// git runs the repository's post-checkout hook after it has registered the
// worktree, and exits non-zero when the hook fails. The worktree is then in
// place all the same, and it is the worktree that was asked for.
func TestCreateWorktreeSucceedsWhenThePostCheckoutHookFails(t *testing.T) {
	isolateGit(t)
	repo := newRepo(t, map[string]string{"README.md": "x\n"})
	hooks := filepath.Join(repo, ".git", "hooks")
	writeFile(t, filepath.Join(hooks, "post-checkout"), "#!/bin/sh\necho this hook always fails >&2\nexit 1\n")
	if err := os.Chmod(filepath.Join(hooks, "post-checkout"), 0o755); err != nil {
		t.Fatal(err)
	}

	tree, err := CreateWorktree(t.TempDir(), repo, "hooked")
	if err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	if !gitListsWorktree(t, repo, tree.Path) {
		t.Errorf("%s is not registered", tree.Path)
	}
	if got := gitLine(t, tree.Path, "rev-parse", "HEAD"); got != tree.BaseCommit {
		t.Errorf("worktree HEAD = %q, want %q", got, tree.BaseCommit)
	}
}

// When git really fails, the failure is reported as it happened and no
// workspace is claimed.
func TestCreateWorktreeReportsAGitFailure(t *testing.T) {
	isolateGit(t)
	repo := newRepo(t, map[string]string{"README.md": "x\n"})
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// A git that refuses to add worktrees and passes everything else on.
	bin := t.TempDir()
	writeFile(t, filepath.Join(bin, "git"), "#!/bin/sh\nif [ \"$1\" = worktree ] && [ \"$2\" = add ]; then\n  echo 'fatal: simulated failure' >&2\n  exit 128\nfi\nexec "+real+" \"$@\"\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	configDir := t.TempDir()

	tree, err := CreateWorktree(configDir, repo, "doomed")
	if err == nil {
		t.Fatalf("CreateWorktree = %+v, want an error", tree)
	}
	if !strings.Contains(err.Error(), "simulated failure") || !strings.Contains(err.Error(), "git worktree add") {
		t.Errorf("error = %q, want it to name git worktree add and carry git's message", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(configDir, "worktrees", repoKey(repo))); len(entries) != 0 {
		t.Errorf("a failed CreateWorktree left %v behind", entries)
	}
	if n := strings.Count(gitIn(t, repo, "worktree", "list", "--porcelain"), "worktree "); n != 1 {
		t.Errorf("git lists %d worktrees, want only the source checkout", n)
	}
	if gitLine(t, repo, "branch", "--list", "delegate/doomed-*") != "" {
		t.Errorf("a failed CreateWorktree left the branch behind:\n%s", gitIn(t, repo, "branch", "--list", "delegate/*"))
	}
}

func TestCreateWorktreeRefusesWhatItCannotStartFrom(t *testing.T) {
	isolateGit(t)
	empty := t.TempDir()
	gitIn(t, empty, "init", "-q")
	configDir := t.TempDir()

	cases := []struct {
		name, configDir, repo, want string
	}{
		{"no configuration directory", "", t.TempDir(), "没有给出配置目录"},
		{"a directory outside any repository", configDir, t.TempDir(), "不在 git 仓库里"},
		{"a directory that does not exist", configDir, filepath.Join(t.TempDir(), "missing"), "不是目录"},
		{"a repository without a commit", configDir, empty, "还没有提交"},
	}
	for _, c := range cases {
		tree, err := CreateWorktree(c.configDir, c.repo, "x")
		if err == nil {
			t.Errorf("%s: CreateWorktree = %+v, want an error", c.name, tree)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error = %q, want it to say %q", c.name, err, c.want)
		}
	}
	if _, err := os.Stat(filepath.Join(configDir, "worktrees")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused CreateWorktree created something under %s (err=%v)", configDir, err)
	}
}

func TestCheckReportsWhetherTheWorkspaceIsStillARegisteredWorktree(t *testing.T) {
	tree, repo := newWorkspace(t)

	if err := Check(tree); err != nil {
		t.Errorf("Check on a fresh workspace: %v", err)
	}
	if err := Check(&Tree{Path: tree.Path}); err != nil {
		t.Errorf("Check without the source repository: %v", err)
	}
	// A path spelled through a symbolic link is the same worktree.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(tree.Path, link); err != nil {
		t.Fatal(err)
	}
	if err := Check(&Tree{Path: link, SourceRepo: repo}); err != nil {
		t.Errorf("Check through a symbolic link: %v", err)
	}

	// A workspace that is gone for good says how to get a new one, whatever
	// the caller: init, open and a round all show this error as it is.
	const advice = "运行 open-agents-bridge delegate init --repo <仓库路径> --verify-cmd \"<验证命令>\" 另建一个"
	for _, nothing := range []*Tree{nil, {}} {
		if err := Check(nothing); err == nil || !strings.Contains(err.Error(), advice) {
			t.Errorf("Check without a recorded workspace = %v, want it to say how to get a new one", err)
		}
	}

	// A directory at a path git never registered.
	stray := t.TempDir()
	err := Check(&Tree{Path: stray, SourceRepo: repo})
	if err == nil || !strings.Contains(err.Error(), "的工作树了") || !strings.Contains(err.Error(), advice) {
		t.Errorf("Check on an unregistered directory = %v, want it to say so and how to get a new workspace", err)
	}

	// The workspace removed by hand: nothing is left to start a session in.
	// It is this test's own worktree, under its own temporary directory.
	gitIn(t, repo, "worktree", "remove", tree.Path)
	err = Check(tree)
	if err == nil || !strings.Contains(err.Error(), "不存在了") || !strings.Contains(err.Error(), advice) {
		t.Errorf("Check on a removed workspace = %v, want it to say the path does not exist and how to get a new one", err)
	}
}

// The parent's records carry the tree as JSON: the field names are part of
// the contract.
func TestTreeSerialisesUnderTheAgreedNames(t *testing.T) {
	tree := &Tree{Path: "/w", Branch: "delegate/w-1", BaseCommit: "abc", RepoKey: "k", SourceRepo: "/r"}
	got, err := json.Marshal(tree)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"workspace":"/w","branch":"delegate/w-1","baseCommit":"abc","repoKey":"k","sourceRepo":"/r"}`
	if string(got) != want {
		t.Errorf("json = %s, want %s", got, want)
	}
}
