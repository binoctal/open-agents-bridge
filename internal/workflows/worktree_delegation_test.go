package workflows

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

// Task 7.4 of add-local-delegation. The startup sweep reclaims task worktrees
// that hold nothing. A delegation workspace sits in the same directory, and
// a fresh one looks exactly like a disposable task worktree — a clean tree
// with no commit of its own — so it must be left alone by its name.
func TestCleanupStaleWorktreesKeepsDelegationWorktrees(t *testing.T) {
	// Not this machine's git configuration: none at all.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	// Nor one that an exported variable feeds in or points somewhere else.
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_CONFIG", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS"} {
		value, set := os.LookupEnv(name)
		t.Cleanup(func() {
			if set {
				os.Setenv(name, value)
			} else {
				os.Unsetenv(name)
			}
		})
		os.Unsetenv(name)
	}

	repo := t.TempDir()
	gitIn(t, repo, "init", "-q", "-b", "main")
	gitIn(t, repo, "config", "user.email", "t@t")
	gitIn(t, repo, "config", "user.name", "t")
	gitIn(t, repo, "commit", "-q", "--allow-empty", "-m", "init")

	w := NewWorktreeManager(repo)
	// An ordinary task worktree that the sweep reclaims.
	if _, err := w.CreateWorktree("job", "stale"); err != nil {
		t.Fatal(err)
	}
	tree, err := workspace.CreateWorktree(config.ConfigDir(), repo, "demo")
	if err != nil {
		t.Fatal(err)
	}
	// Both kinds of worktree live in one directory, under one key.
	if got, want := filepath.Dir(tree.Path), w.worktreeRoot(); got != want {
		t.Fatalf("the delegation workspace is in %s, the task worktrees in %s", got, want)
	}
	if tree.RepoKey != w.repoKey() {
		t.Fatalf("the delegation workspace has key %s, the task worktrees %s", tree.RepoKey, w.repoKey())
	}

	cleaned, err := w.CleanupStaleWorktrees(nil)
	if err != nil {
		t.Fatalf("CleanupStaleWorktrees: %v", err)
	}
	if strings.Join(cleaned, ",") != "task-job-stale" {
		t.Fatalf("cleaned = %v, want exactly task-job-stale", cleaned)
	}

	// The delegation workspace is as it was: its directory, its registration
	// with git, its branch and its commit.
	if info, err := os.Stat(tree.Path); err != nil || !info.IsDir() {
		t.Fatalf("the delegation workspace %s is gone (err=%v)", tree.Path, err)
	}
	if listing := gitIn(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(listing, "worktree "+tree.Path+"\n") {
		t.Errorf("git no longer lists the delegation workspace:\n%s", listing)
	}
	if !branchExists(t, repo, tree.Branch) {
		t.Errorf("the delegation branch %s was deleted", tree.Branch)
	}
	if got := strings.TrimSpace(gitIn(t, tree.Path, "rev-parse", "HEAD")); got != tree.BaseCommit {
		t.Errorf("the delegation workspace is at %s, want %s", got, tree.BaseCommit)
	}
}
