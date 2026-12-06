package workflows

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/config"
)

// Mission branch delivery (mission-branch-delivery): a mission never writes
// the user's main checkout. Task branches merge into an integration branch
// (oa/mission-<m>) checked out in a dedicated worktree outside the repo;
// the user later delivers it explicitly (push that one branch, or fast-forward
// their own branch).

// ErrBaseUnreachable means the mission baseline commit exists neither locally
// nor after `git fetch origin`. The task must fail instead of silently
// starting from HEAD (which would diverge from its siblings).
var ErrBaseUnreachable = errors.New("base_unreachable")

// Delivery failure reasons reported in workflow:delivery_result.
const (
	ReasonNoBaseBranch   = "no_base_branch"
	ReasonWrongBranch    = "wrong_branch"
	ReasonDirtyWorktree  = "dirty_worktree"
	ReasonNotFastForward = "not_fast_forward"
	ReasonPushFailed     = "push_failed"
	ReasonFFFailed       = "ff_failed"
	ReasonInvalidBranch  = "invalid_branch"
)

// IntegrationBranch is the per-mission integration branch name.
func IntegrationBranch(missionID string) string { return "oa/mission-" + missionID }

// TaskWorktree describes a created/reused task worktree and its baseline.
type TaskWorktree struct {
	Path string
	// BaseBranch is the main checkout's branch at creation ("" when detached).
	BaseBranch string
	// BaseCommit is the commit the task branch was cut from.
	BaseCommit string
}

// repoKey identifies the repository (shared by all its linked worktrees):
// sha256 of the absolute git common dir, first 12 hex chars.
func (w *WorktreeManager) repoKey() string {
	out, err := w.git(w.projectDir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	common := strings.TrimSpace(out)
	if err != nil || common == "" {
		common = filepath.Join(w.projectDir, ".git")
	}
	sum := sha256.Sum256([]byte(common))
	return hex.EncodeToString(sum[:])[:12]
}

// worktreeRoot is where new worktrees are created — outside the user's repo.
func (w *WorktreeManager) worktreeRoot() string {
	return filepath.Join(config.ConfigDir(), "worktrees", w.repoKey())
}

func (w *WorktreeManager) worktreePath(name string) string {
	return filepath.Join(w.worktreeRoot(), name)
}

// worktreeDirs lists every directory worktrees may live in (new, then legacy).
func (w *WorktreeManager) worktreeDirs() []string {
	return []string{w.worktreeRoot(), filepath.Join(w.projectDir, WorktreesDir)}
}

// findWorktree returns the path of an existing linked worktree called name
// (legacy location first, so an in-flight task keeps its checkout), or "".
func (w *WorktreeManager) findWorktree(name string) string {
	for _, p := range []string{
		filepath.Join(w.projectDir, WorktreesDir, name),
		w.worktreePath(name),
	} {
		if _, err := os.Stat(filepath.Join(p, ".git")); err == nil {
			return p
		}
	}
	return ""
}

func (w *WorktreeManager) git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// gitOut is like git but returns stdout only (stderr noise excluded).
func (w *WorktreeManager) gitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func (w *WorktreeManager) commitExists(commit string) bool {
	_, err := w.git(w.projectDir, "cat-file", "-e", commit+"^{commit}")
	return err == nil
}

// resolveBase returns the commit a new branch must be cut from. A requested
// baseCommit that is not local triggers `fetch origin`; still missing →
// ErrBaseUnreachable. Without a request the main checkout's HEAD is used.
func (w *WorktreeManager) resolveBase(baseCommit string) (string, error) {
	if baseCommit == "" {
		head, err := w.gitOut(w.projectDir, "rev-parse", "HEAD")
		if err != nil {
			return "", fmt.Errorf("resolve HEAD: %w", err)
		}
		return head, nil
	}
	if !w.commitExists(baseCommit) {
		_, _ = w.git(w.projectDir, "fetch", "origin")
		if !w.commitExists(baseCommit) {
			return "", fmt.Errorf("%w: %s", ErrBaseUnreachable, baseCommit)
		}
	}
	full, err := w.gitOut(w.projectDir, "rev-parse", baseCommit+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("%w: %s", ErrBaseUnreachable, baseCommit)
	}
	return full, nil
}

// MergeEvent is one per-branch outcome of IntegrateBranches. Status is one of
// merged | conflict | error | fetch_failed.
type MergeEvent struct {
	TaskID        string
	Status        string
	ConflictFiles []string
}

// IntegrationOutcome is the end state of an integration run.
type IntegrationOutcome struct {
	Branch     string
	Path       string
	HeadCommit string
	// LegacyBase is true when no baseCommit was supplied and the branch was
	// cut from the current HEAD (pre-baseline API).
	LegacyBase bool
	// Integrated is true only when every branch is in the integration branch.
	Integrated bool
}

// DeliverResult is the outcome of Deliver.
type DeliverResult struct {
	OK         bool
	Reason     string
	HeadCommit string
	Detail     string
}
