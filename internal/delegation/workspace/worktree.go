// Package workspace creates and checks delegation workspaces: a linked git
// worktree on its own branch, with the project's dependencies and the
// delegation skill installed. Nothing here writes to the main checkout.
package workspace

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Tree is a delegation workspace: a linked git worktree on its own branch.
type Tree struct {
	Path       string `json:"workspace"`         // absolute path of the worktree
	Branch     string `json:"branch"`            // delegate/<name>-<timestamp>
	BaseCommit string `json:"baseCommit"`        // the commit the branch starts from
	RepoKey    string `json:"repoKey"`           // the key existing mission worktrees use for this repository
	SourceRepo string `json:"sourceRepo"`        // absolute path of the repository the worktree was made from
	Project    string `json:"project,omitempty"` // ProjectName of the source repository
}

const (
	// dirPrefix and branchPrefix mark a delegation workspace, so a sweep can
	// tell it from a mission's task worktree.
	dirPrefix    = "delegate-"
	branchPrefix = "delegate/"
	// timestampLayout sorts as text and reads as a date and a time.
	timestampLayout = "20060102-150405"
	// maxNameLength keeps a short name short inside a long path.
	maxNameLength = 40
	// fallbackName replaces a short name that has nothing usable in it.
	fallbackName = "task"
	// maxNameAttempts bounds the search for a name that is not taken yet.
	maxNameAttempts = 60
)

// now is replaced by tests that need a fixed timestamp.
var now = time.Now

// CreateWorktree makes <configDir>/worktrees/<repoKey>/delegate-<name>-<timestamp>
// on a new branch at the HEAD commit of repo (the repository containing repo
// when repo is a subdirectory; the current directory when repo is empty).
// The source checkout is only read.
func CreateWorktree(configDir, repo, name string) (*Tree, error) {
	if configDir == "" {
		return nil, errors.New("没有给出配置目录，放不下委托工作区")
	}
	if repo == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("找不到当前目录：%w", err)
		}
		repo = wd
	}
	if info, err := os.Stat(repo); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("「%s」不是目录", repo)
	}
	repoRoot, err := gitOutput(repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("「%s」不在 git 仓库里（在仓库里运行，或者用 --repo 指定一个仓库）：%w", repo, err)
	}
	base, err := gitOutput(repoRoot, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, fmt.Errorf("「%s」还没有提交，委托工作区无从建起：%w", repoRoot, err)
	}
	if configDir, err = filepath.Abs(configDir); err != nil {
		return nil, fmt.Errorf("定不了配置目录的位置：%w", err)
	}

	key := repoKey(repo)
	worktreesDir := filepath.Join(configDir, "worktrees", key)
	path, branch, err := freeName(repo, worktreesDir, sanitizeName(name))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(worktreesDir, 0o755); err != nil {
		return nil, fmt.Errorf("建不了「%s」：%w", worktreesDir, err)
	}

	cmd := exec.Command("git", "worktree", "add", path, "-b", branch, base)
	cmd.Dir = repoRoot
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil && !worktreeReady(repoRoot, path, base) {
		return nil, fmt.Errorf("git worktree add 失败：%s：%w", strings.TrimSpace(string(out)), err)
	}
	return &Tree{
		Path:       path,
		Branch:     branch,
		BaseCommit: base,
		RepoKey:    key,
		SourceRepo: repoRoot,
		Project:    ProjectName(repoRoot),
	}, nil
}

// sanitizeName reduces a short name to [A-Za-z0-9._-], so it is one path
// component and a valid part of a branch name: anything else becomes a dash,
// dashes and dots do not repeat or sit at the ends (".." and a leading dot
// are not allowed in a branch name), and the result is at most 40 characters.
// What is left is nothing: the name is "task".
func sanitizeName(name string) string {
	var b strings.Builder
	last := byte(0)
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.':
			if c == last && (c == '-' || c == '.') {
				continue
			}
		default:
			if last == '-' {
				continue
			}
			c = '-'
		}
		b.WriteByte(c)
		last = c
	}
	out := strings.Trim(b.String(), "-._")
	if len(out) > maxNameLength {
		out = strings.Trim(out[:maxNameLength], "-._")
	}
	if out == "" {
		return fallbackName
	}
	return out
}

// freeName returns the directory and the branch for a new worktree, both
// made of the short name and a timestamp. The timestamp moves one second
// forward while either is taken. A branch can be taken with no worktree
// left: removing a worktree does not delete its branch.
func freeName(repo, dir, name string) (path, branch string, err error) {
	start := now()
	for attempt := 0; attempt < maxNameAttempts; attempt++ {
		stamp := start.Add(time.Duration(attempt) * time.Second).Format(timestampLayout)
		path = filepath.Join(dir, dirPrefix+name+"-"+stamp)
		branch = branchPrefix + name + "-" + stamp
		if _, err := os.Lstat(path); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", "", fmt.Errorf("查不了「%s」是否空着：%w", path, err)
		}
		if !refExists(repo, "refs/heads/"+branch) {
			return path, branch, nil
		}
	}
	return "", "", fmt.Errorf("叫「%s」的委托工作区找不到空名字：试了 %d 次后放弃", name, maxNameAttempts)
}

// worktreeReady reports whether git registered the worktree and checked out
// the base commit in it.
func worktreeReady(repo, path, base string) bool {
	ok, err := isRegistered(repo, path)
	if err != nil || !ok {
		return false
	}
	head, err := gitOutput(path, "rev-parse", "--verify", "HEAD^{commit}")
	return err == nil && head == base
}

// adviceNewWorkspace says how a delegation whose workspace is gone gets a new
// one. It is part of the error, so every caller of Check passes it on.
const adviceNewWorkspace = "运行 open-agents-bridge delegate init --repo <仓库路径> --verify-cmd \"<验证命令>\" 另建一个"

// Check reports whether a recorded workspace is still a registered worktree
// of its repository whose path exists. A directory that merely sits at the
// recorded path does not count. The errors are shown to the user as they are.
func Check(tree *Tree) error {
	if tree == nil || tree.Path == "" {
		return errors.New("这条委托没有记下工作区。" + adviceNewWorkspace)
	}
	if info, err := os.Stat(tree.Path); err != nil || !info.IsDir() {
		return fmt.Errorf("委托工作区「%s」不存在了。%s", tree.Path, adviceNewWorkspace)
	}
	repo := tree.SourceRepo
	if repo == "" {
		repo = tree.Path
	}
	registered, err := isRegistered(repo, tree.Path)
	if err != nil {
		return fmt.Errorf("查不了委托工作区「%s」是否还是「%s」的工作树：%w", tree.Path, repo, err)
	}
	if !registered {
		return fmt.Errorf("委托工作区「%s」已经不是「%s」的工作树了。%s", tree.Path, repo, adviceNewWorkspace)
	}
	return nil
}

// isRegistered reports whether git lists worktreePath among repo's worktrees.
func isRegistered(repo, worktreePath string) (bool, error) {
	listing, err := gitOutput(repo, "worktree", "list", "--porcelain")
	if err != nil {
		return false, err
	}
	want := samePath(worktreePath)
	for _, line := range strings.Split(listing, "\n") {
		if listed, ok := strings.CutPrefix(line, "worktree "); ok && samePath(listed) == want {
			return true, nil
		}
	}
	return false, nil
}

// samePath makes two spellings of one directory compare equal: git prints
// the real path with symbolic links resolved, a recorded path may keep them.
func samePath(p string) string {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return filepath.Clean(p)
}

// GitCommonDir is the absolute git directory a worktree shares with its
// repository and every other worktree of it.
func GitCommonDir(worktree string) (string, error) {
	return gitOutput(worktree, "rev-parse", "--path-format=absolute", "--git-common-dir")
}

// repoKey identifies a repository the way mission worktrees do — sha256 of
// the absolute git common dir, first 12 hex chars — so both kinds of
// worktree are placed under the same worktrees/<key> directory.
func repoKey(repo string) string {
	common, err := gitOutput(repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || common == "" {
		// The same fallback the mission worktrees use.
		repo, _ = filepath.Abs(repo)
		common = filepath.Join(repo, ".git")
	}
	sum := sha256.Sum256([]byte(common))
	return hex.EncodeToString(sum[:])[:12]
}

// refExists reports whether the repository has a ref, a branch usually.
func refExists(repo, ref string) bool {
	cmd := exec.Command("git", "rev-parse", "--verify", "--quiet", ref)
	cmd.Dir = repo
	cmd.Env = gitEnv()
	return cmd.Run() == nil
}

// gitOutput runs git in dir and returns its standard output without the
// trailing newline. A failure names the command and what git said.
func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s 失败：%s：%w", strings.Join(args, " "), strings.TrimSpace(stderr.String()), err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// gitRedirectVars make git act on a repository other than the one named on
// the command line. An exported GIT_DIR must not decide where a delegation
// workspace goes.
var gitRedirectVars = []string{
	"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
	"GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_GRAFT_FILE", "GIT_SHALLOW_FILE",
	"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_PREFIX", "GIT_IMPLICIT_WORK_TREE",
}

// gitEnv is the process environment without the redirecting variables.
// Everything else — PATH, the user's git configuration, trace settings —
// is passed on.
func gitEnv() []string {
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(gitRedirectVars, name) {
			env = append(env, kv)
		}
	}
	return env
}
