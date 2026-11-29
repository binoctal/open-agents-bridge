package workflows

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// WorktreesDir is the LEGACY in-repo worktree directory. New worktrees live
// outside the user's repository (see worktreeRoot); this location is still
// honoured so existing worktrees are reused and swept.
const WorktreesDir = ".open-agents-bridge-worktrees"

// WorktreeManager manages git worktrees for parallel task execution
type WorktreeManager struct {
	projectDir string // Base project directory
}

// NewWorktreeManager creates a new worktree manager for the given project directory.
// The base is absolutized here: every path the manager derives (worktree paths
// handed to ACP session/new as cwd) must be absolute, and callers pass a
// literal relative base (".") — known-issue #10.
//
// The base is then resolved upward to the repository root: bridges routinely
// start from a monorepo subdirectory (e.g. apps/api) where `.git` lives at
// the repo root, and an unresolved subdirectory silently disabled worktree
// isolation entirely (workDir-blindspot incident 2026-09-04) — IsGitRepo
// found no .git, the task ran in the live repo, and the orchestrator's
// contract gate saw no file evidence.
func NewWorktreeManager(projectDir string) *WorktreeManager {
	if abs, err := filepath.Abs(projectDir); err == nil {
		projectDir = abs
	}
	if root, ok := findRepoRoot(projectDir); ok {
		projectDir = root
	}
	return &WorktreeManager{projectDir: projectDir}
}

// findRepoRoot walks up from dir looking for a `.git` entry (a directory for
// a normal repository, or a file for a linked worktree). ok is false when no
// ancestor carries one — the caller then keeps the original directory and
// the existing non-git fallbacks apply.
func findRepoRoot(dir string) (string, bool) {
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// ProjectDir returns the base project directory (the main worktree, not any
// task worktree) — where a merge lands and thus where a post-merge preview
// build must run.
func (w *WorktreeManager) ProjectDir() string {
	return w.projectDir
}

// IsGitRepo checks if the project directory is a git repository
func (w *WorktreeManager) IsGitRepo() bool {
	gitDir := filepath.Join(w.projectDir, ".git")
	info, err := os.Stat(gitDir)
	if err != nil {
		return false
	}
	// .git can be a directory or a file (git worktree reference)
	return info.IsDir() || !info.IsDir()
}

// CreateWorktree creates (or reuses) the git worktree for a task branch cut
// from the current HEAD. Returns the worktree path.
func (w *WorktreeManager) CreateWorktree(jobID, taskID string) (string, error) {
	tw, err := w.CreateTaskWorktree(jobID, taskID, "")
	if err != nil {
		return "", err
	}
	return tw.Path, nil
}

// CommitAll commits all changes in the worktree
// Returns the commit hash or an error
func (w *WorktreeManager) CommitAll(worktreePath, taskID, taskTitle string) (string, error) {
	// Check if there are changes to commit
	cmd := exec.Command("git", "status", "--porcelain")
	cmd.Dir = worktreePath
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git status failed: %w", err)
	}

	if len(strings.TrimSpace(string(output))) == 0 {
		// No changes to commit
		return "", nil
	}

	// Stage all changes
	cmd = exec.Command("git", "add", "-A")
	cmd.Dir = worktreePath
	if output, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git add failed: %s: %w", string(output), err)
	}

	// Commit
	commitMsg := fmt.Sprintf("task(%s): %s", taskID, taskTitle)
	cmd = exec.Command("git", "commit", "-m", commitMsg)
	cmd.Dir = worktreePath
	if output, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git commit failed: %s: %w", string(output), err)
	}

	// Get commit hash
	cmd = exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = worktreePath
	hashOutput, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse failed: %w", err)
	}

	return strings.TrimSpace(string(hashOutput)), nil
}

// ListChangedFiles reports the paths git sees as changed (staged, unstaged,
// or untracked) under dir — filesystem truth for the orchestrator's contract
// gate, independent of whatever the CLI's prose output mentions. Rename
// entries report the destination path; quoted paths are unquoted.
func (w *WorktreeManager) ListChangedFiles(dir string) []string {
	// -uall: porcelain collapses an untracked directory to "dir/" — the
	// contract gate needs the individual file paths inside it.
	cmd := exec.Command("git", "status", "--porcelain", "-uall")
	cmd.Dir = dir
	output, err := cmd.Output()
	if err != nil {
		return nil
	}

	var files []string
	for _, line := range strings.Split(string(output), "\n") {
		// Porcelain format: "XY <path>", path starts at column 4
		if len(line) < 4 {
			continue
		}
		path := strings.TrimSpace(line[3:])
		// Rename entries: "R  old -> new" — the destination is the truth
		if idx := strings.LastIndex(path, " -> "); idx >= 0 {
			path = path[idx+4:]
		}
		if len(path) >= 2 && path[0] == '"' && path[len(path)-1] == '"' {
			path = path[1 : len(path)-1]
		}
		if path != "" {
			files = append(files, path)
		}
	}
	return files
}

// RemoveWorktree removes a worktree and its branch
func (w *WorktreeManager) RemoveWorktree(jobID, taskID string) error {
	branchName := fmt.Sprintf("task-%s-%s", jobID, taskID)
	worktreePath := w.findWorktree(branchName)
	if worktreePath == "" {
		worktreePath = w.worktreePath(branchName)
	}

	// Remove the worktree
	cmd := exec.Command("git", "worktree", "remove", worktreePath, "--force")
	cmd.Dir = w.projectDir
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git worktree remove failed: %s: %w", string(output), err)
	}

	// Delete the branch
	cmd = exec.Command("git", "branch", "-D", branchName)
	cmd.Dir = w.projectDir
	if output, err := cmd.CombinedOutput(); err != nil {
		// Branch deletion failure is non-critical, log but don't error
		_ = output
	}

	return nil
}

// CleanupStaleWorktrees scans and removes worktrees not belonging to active
// tasks — but only those that carry nothing of value. The startup sweep runs
// with no active-task list, and it used to `worktree remove --force` +
// `branch -D` every task worktree: a bridge restart destroyed completed but
// not-yet-merged task branches (permanently when the branch push had failed)
// and the uncommitted work of a task interrupted mid-run, which the
// re-dispatch path (known-issue #20) would otherwise resume in place. A
// worktree is now reclaimed only when its tree is clean AND its branch has no
// commits outside the main checkout's HEAD (merged, or the task produced
// nothing). Anything else — including any git failure while deciding — is
// kept.
func (w *WorktreeManager) CleanupStaleWorktrees(activeTaskIDs map[string]bool) ([]string, error) {
	var cleaned []string
	for _, dir := range w.worktreeDirs() {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return cleaned, fmt.Errorf("failed to read worktrees directory: %w", err)
		}

		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}

			dirName := entry.Name()
			// Delegation worktrees (delegate-{name}-{timestamp}) are never
			// swept: they hold a delegation's work until the user removes
			// them. Said here so a change to the task- rule below cannot
			// start reclaiming them.
			if strings.HasPrefix(dirName, "delegate-") {
				continue
			}
			// Directory name format: task-{jobId}-{taskId}. Integration
			// worktrees (mission-{m}) are never swept here: they hold the
			// mission's merged result until it is delivered.
			parts := strings.SplitN(dirName, "-", 3)
			if len(parts) < 3 || parts[0] != "task" {
				continue
			}

			taskID := strings.Join(parts[2:], "-")

			// If this task is still active, skip
			if activeTaskIDs[taskID] {
				continue
			}

			worktreePath := filepath.Join(dir, dirName)
			if !w.worktreeIsDisposable(worktreePath, dirName) {
				continue
			}

			// Without --force: a tree that turned dirty since the check makes
			// git refuse, and the worktree is kept.
			cmd := exec.Command("git", "worktree", "remove", worktreePath)
			cmd.Dir = w.projectDir
			if err := cmd.Run(); err != nil {
				continue
			}

			// Disposable was just verified (no commits outside HEAD or the
			// mission integration branch), so -D cannot lose work; -d would
			// refuse a branch merged only into the integration branch.
			cmd = exec.Command("git", "branch", "-D", dirName)
			cmd.Dir = w.projectDir
			cmd.Run()

			cleaned = append(cleaned, dirName)
		}
	}

	return cleaned, nil
}

// worktreeIsDisposable reports whether a task worktree holds no work worth
// keeping: a clean tree and a branch with no commits outside the main
// checkout's HEAD — or outside the mission's integration branch, once it
// exists (a task merged into oa/mission-<m> is not in HEAD until delivery).
// Any git failure answers false.
func (w *WorktreeManager) worktreeIsDisposable(worktreePath, branchName string) bool {
	cmd := exec.Command("git", "status", "--porcelain")
	cmd.Dir = worktreePath
	out, err := cmd.Output()
	if err != nil || len(strings.TrimSpace(string(out))) > 0 {
		return false
	}

	if w.branchHasNoUniqueCommits("HEAD", branchName) {
		return true
	}
	// task-<mission>-<task>: the mission id is the second dash-separated part.
	if parts := strings.SplitN(branchName, "-", 3); len(parts) == 3 && parts[0] == "task" {
		integ := IntegrationBranch(parts[1])
		if w.refExists("refs/heads/"+integ) && w.branchHasNoUniqueCommits(integ, branchName) {
			return true
		}
	}
	return false
}

// branchHasNoUniqueCommits reports whether `base..branch` is empty. Failure → false.
func (w *WorktreeManager) branchHasNoUniqueCommits(base, branch string) bool {
	cmd := exec.Command("git", "rev-list", "--count", base+".."+branch)
	cmd.Dir = w.projectDir
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "0"
}

func (w *WorktreeManager) refExists(ref string) bool {
	cmd := exec.Command("git", "rev-parse", "--verify", "--quiet", ref)
	cmd.Dir = w.projectDir
	return cmd.Run() == nil
}

// GetBranchName returns the branch name for a given job and task
func GetBranchName(jobID, taskID string) string {
	return fmt.Sprintf("task-%s-%s", jobID, taskID)
}

// BranchSpec defines a branch to merge in multi-machine workflows
type BranchSpec struct {
	TaskID     string
	BranchName string
	// Title labels the merge commit; optional.
	Title string
}

// PushBranch pushes a branch from a worktree to the remote origin
func (w *WorktreeManager) PushBranch(worktreePath, branchName string) error {
	cmd := exec.Command("git", "push", "origin", branchName)
	cmd.Dir = worktreePath
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git push failed: %s: %w", string(output), err)
	}
	return nil
}

// FetchBranch fetches a specific branch from origin
func (w *WorktreeManager) FetchBranch(branchName string) error {
	cmd := exec.Command("git", "fetch", "origin", branchName)
	cmd.Dir = w.projectDir
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git fetch failed: %s: %w", string(output), err)
	}
	return nil
}
