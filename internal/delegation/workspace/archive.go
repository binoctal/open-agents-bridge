package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// RepoState is what archiving needs to know of one repository of a
// delegation (ADR 0006): whether its worktree still holds work that was not
// committed, and whether its delegation branch is anywhere besides itself.
type RepoState struct {
	Kind string `json:"kind"`
	Rel  string `json:"rel"`
	// Present is false when the worktree directory is gone already.
	Present bool `json:"present"`
	// SourceGone tells that the source repository is not on disk any more
	// (one under /tmp, after a reboot). Its branch went with it; a worktree
	// directory left behind holds the only copy of its files.
	SourceGone bool `json:"sourceGone,omitempty"`
	// Dirty lists what is not committed in the worktree.
	Dirty []string `json:"dirty,omitempty"`
	// Changed tells whether the branch moved past its base commit.
	Changed bool `json:"changed"`
	// Merged tells whether another branch of the source repository, local
	// or remote-tracking, contains the branch's last commit. It is true when
	// the branch never moved.
	Merged bool `json:"merged"`
	// Tip is the branch's last commit when the branch still exists.
	Tip string `json:"tip,omitempty"`
}

// Safe tells whether the worktree can go without losing work.
func (s RepoState) Safe() bool {
	return len(s.Dirty) == 0 && s.Merged && !(s.SourceGone && s.Present)
}

// StateOf reads the state of one repository of a delegation.
func StateOf(ctx context.Context, r RepoTree) (RepoState, error) {
	st := RepoState{Kind: r.Kind, Rel: r.Rel}
	if sourceGone(r) {
		// Nothing is left to merge or to compare with: only the directory.
		st.SourceGone, st.Merged = true, true
		_, err := os.Stat(r.Path)
		st.Present = err == nil
		return st, nil
	}
	if info, err := os.Stat(r.Path); err == nil && info.IsDir() {
		st.Present = true
		dirty, err := ChangedFiles(r.Path)
		if err != nil {
			return st, err
		}
		st.Dirty = dirty
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return st, fmt.Errorf("看不了工作区「%s」：%w", r.Path, err)
	}
	tip, err := gitOutputCtx(ctx, r.SourceRepo, "rev-parse", "--verify", "--quiet", "refs/heads/"+r.Branch+"^{commit}")
	if err != nil || tip == "" {
		// No branch: nothing was ever committed on it that could be lost.
		st.Merged = true
		return st, nil
	}
	st.Tip = tip
	if tip == r.BaseCommit {
		st.Merged = true
		return st, nil
	}
	st.Changed = true
	merged, err := TipContainedElsewhere(ctx, r.SourceRepo, tip, r.Branch)
	if err != nil {
		return st, err
	}
	st.Merged = merged
	return st, nil
}

// TipContainedElsewhere tells whether a commit is contained by a local or
// remote-tracking ref other than the delegation branch itself. This is the
// only merge shape StateOf can prove: a squash or rebase merge makes a new
// commit and therefore does not contain the delegation branch tip.
func TipContainedElsewhere(ctx context.Context, sourceRepo, tip, branch string) (bool, error) {
	holders, err := gitOutputCtx(ctx, sourceRepo, "for-each-ref", "--contains", tip, "--format=%(refname)", "refs/heads", "refs/remotes")
	if err != nil {
		return false, err
	}
	for _, ref := range strings.Split(holders, "\n") {
		ref = strings.TrimSpace(ref)
		if ref != "" && ref != "refs/heads/"+branch {
			return true, nil
		}
	}
	return false, nil
}

// RemoveWorktree takes a worktree away from its source repository and from
// the disk. The branch stays. It is called only after StateOf found nothing
// to lose, or after the person said to go ahead anyway, so it forces: a
// worktree that holds the worktrees of submodules is otherwise refused. A
// worktree whose directory is gone already is only unregistered.
func RemoveWorktree(ctx context.Context, r RepoTree) error {
	if sourceGone(r) {
		return removeOrphan(r)
	}
	if _, err := os.Stat(r.Path); errors.Is(err, fs.ErrNotExist) {
		_, err := gitOutputCtx(ctx, r.SourceRepo, "worktree", "prune")
		return err
	}
	registered, err := isRegistered(r.SourceRepo, r.Path)
	if err != nil {
		return err
	}
	if !registered {
		return fmt.Errorf("「%s」不是「%s」的工作树，没有删它", r.Path, r.SourceRepo)
	}
	_, err = gitOutputCtx(ctx, r.SourceRepo, "worktree", "remove", "--force", r.Path)
	return err
}

// sourceGone tells whether the source repository of r is not on disk.
func sourceGone(r RepoTree) bool {
	_, err := os.Stat(r.SourceRepo)
	return errors.Is(err, fs.ErrNotExist)
}

// removeOrphan removes a worktree directory whose source repository is gone,
// which git can no longer do. Only a directory whose .git file points into
// that very repository goes: anything else is not one of its worktrees.
func removeOrphan(r RepoTree) error {
	if _, err := os.Stat(r.Path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(r.Path, ".git"))
	if err != nil {
		return fmt.Errorf("「%s」看不出是哪个仓库的工作树，没有删它：%w", r.Path, err)
	}
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	source := filepath.Clean(r.SourceRepo) + string(filepath.Separator)
	if !ok || !strings.HasPrefix(filepath.Clean(gitdir), source) {
		return fmt.Errorf("「%s」不是「%s」的工作树，没有删它", r.Path, r.SourceRepo)
	}
	return os.RemoveAll(r.Path)
}
