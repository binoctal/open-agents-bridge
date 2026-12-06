package bridge

import (
	"os"
	"os/exec"
	"testing"
)

// workspace-checkout: worktree managers are resolved per project, never from
// the bridge's launch directory when a project is supplied.

func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	return dir
}

func TestGetWorktreeManagerCachesPerRepoRoot(t *testing.T) {
	repo := initRepo(t)
	sub := repo + "/pkg"
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	b := newSendBridge(t)

	a := b.getWorktreeManager(repo)
	if got := b.getWorktreeManager(sub); got != a {
		t.Error("a sub-directory of the same repo must share the manager")
	}
	other := b.getWorktreeManager(initRepo(t))
	if other == a {
		t.Error("different repositories must not share a manager")
	}
}
