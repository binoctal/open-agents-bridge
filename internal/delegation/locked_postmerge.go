package delegation

import (
	"context"
	"sort"
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

// lockedMergedWarningPrefix is the one marker every output surface shares.
// The ids of the decisions still unresolved at the current read follow it.
const lockedMergedWarningPrefix = "已合并且推翻了未批准的定案："

// lockedMergedDegradedNote is not the red mark: it says the evidence needed
// for that mark can no longer be recomputed at all.
const lockedMergedDegradedNote = "已合并但触及无法重算（分支已删）"

// postmergeLockedMark is what list, status and round acceptance show for a
// merged delegation: the red mark when unresolved touches are known, and the
// degraded note when a no-snapshot record can no longer be recomputed.
type postmergeLockedMark struct {
	Warning      string
	Note         string
	resolvedTips map[string]string
}

type postmergeLockedInspection struct {
	touches      []LockedTouch
	resolvedTips map[string]string
	degraded     bool
}

// postmergeLockedMarkOf reads the post-merge evidence of ADR 0018 §2.4. Every
// registry, git or worktree error only means that repository contributes no
// evidence, never that list, status or log fails. When recomputation resolves
// a branch tip of a record that has no snapshot, the tip is written back on a
// best-effort basis so deleting the branch later does not erase the evidence.
func postmergeLockedMarkOf(d Delegation, store *Store) postmergeLockedMark {
	inspection := inspectPostmergeLocked(d)
	rememberMergedTips(store, d.ID, inspection.resolvedTips)
	mark := postmergeLockedMark{Warning: postmergeWarningOfTouches(d, inspection.touches), resolvedTips: inspection.resolvedTips}
	if inspection.degraded {
		mark.Note = lockedMergedDegradedNote
	}
	return mark
}

func postmergeWarningOfTouches(d Delegation, touches []LockedTouch) string {
	ids := postmergeUnresolvedLockedIDs(d, touches)
	if len(ids) == 0 {
		return ""
	}
	return lockedMergedWarningPrefix + strings.Join(ids, ",")
}

func postmergeUnresolvedLockedIDs(d Delegation, touches []LockedTouch) []string {
	if len(touches) == 0 {
		return nil
	}
	released := lockReleaseIDs(d.LockReleases)
	active, retired := currentLockedEntryStates(d)
	ids := map[string]bool{}
	for _, touch := range touches {
		if touch.Unlocked || released[touch.ID] || (retired[touch.ID] && !active[touch.ID]) {
			continue
		}
		id := touch.ID
		if id == "" {
			id = "（无编号）"
		}
		ids[id] = true
	}
	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// inspectPostmergeLocked chooses the merge-time snapshot when the record has
// one. A nil snapshot is different: it belongs to a manual git merge or an
// old record, so the touches are recomputed from the base commit and the
// delegation branch tip with the registry as it reads now.
func inspectPostmergeLocked(d Delegation) postmergeLockedInspection {
	if d.MergedLocked != nil {
		if d.MergedAt == nil {
			return postmergeLockedInspection{}
		}
		return postmergeLockedInspection{touches: append([]LockedTouch(nil), d.MergedLocked.Touches...)}
	}
	touches, tips, degraded := recomputeMergedLockedTouches(d)
	return postmergeLockedInspection{touches: touches, resolvedTips: tips, degraded: degraded}
}

// currentLockedEntryStates reads every registry that can be read. Retired
// only filters an id when no readable registry still carries it active: ids
// are not repo-qualified in the record, so an active collision is the safer
// reading.
func currentLockedEntryStates(d Delegation) (active, retired map[string]bool) {
	active, retired = map[string]bool{}, map[string]bool{}
	for _, repo := range lockedReposOf(d) {
		readLockedRepo(&repo)
		if repo.readErr != nil || repo.loadErr != nil || repo.reg == nil {
			continue
		}
		for _, decision := range repo.reg.Decisions {
			if decision.ID == "" {
				continue
			}
			if decision.Retired {
				retired[decision.ID] = true
			} else {
				active[decision.ID] = true
			}
		}
	}
	return active, retired
}

func mergedTipKey(repo lockedRepoState) string {
	if repo.repoKey != "" {
		return repo.repoKey
	}
	if repo.rel == "" {
		return "."
	}
	return repo.rel
}

func mergedRepoTreeTipKey(repo workspace.RepoTree) string {
	if repo.RepoKey != "" {
		return repo.RepoKey
	}
	if repo.Rel == "" {
		return "."
	}
	return repo.Rel
}

func storedMergedTip(d Delegation, repo lockedRepoState) string {
	if len(d.MergedTips) == 0 {
		return ""
	}
	return d.MergedTips[mergedTipKey(repo)]
}

// rememberMergedTips writes branch tips learned during recomputation back to
// the record. It deliberately reloads the record first, so the write only adds
// the tips instead of overwriting newer round or metadata fields from a stale
// copy. Failure is absence: the read surfaces must not fail for this cache.
func rememberMergedTips(store *Store, delegationID string, tips map[string]string) {
	if store == nil || len(tips) == 0 {
		return
	}
	d, err := store.Load(delegationID)
	if err != nil || d.MergedLocked != nil {
		return
	}
	if addMergedTips(&d, tips) {
		_ = store.Save(d)
	}
}

func addMergedTips(d *Delegation, tips map[string]string) bool {
	if len(tips) == 0 || d.MergedLocked != nil {
		return false
	}
	changed := false
	if d.MergedTips == nil {
		d.MergedTips = map[string]string{}
	}
	for key, tip := range tips {
		if tip == "" || d.MergedTips[key] == tip {
			continue
		}
		d.MergedTips[key] = tip
		changed = true
	}
	return changed
}

// recomputeMergedLockedTouches is the no-snapshot path. A delegation written
// by `delegate merge` is recomputed from its branch even before that branch
// is merged anywhere else; a manually merged delegation (no MergedAt) only
// counts once another ref contains the branch tip, the same fact archiving
// uses. The comparison is commit-to-commit, so archiving the worktree does
// not end the evidence.
//
// Two limits are inherent here. A manual merge should leave the delegation
// branch in place: once the branch is deleted, only a tip already recorded in
// MergedTips can still be compared. And a squash or rebase merge is not
// recognised as a manual merge, because StateOf and TipContainedElsewhere can
// only prove that another ref contains the original branch tip.
func recomputeMergedLockedTouches(d Delegation) (touches []LockedTouch, resolvedTips map[string]string, degraded bool) {
	released := lockReleaseIDs(d.LockReleases)
	resolvedTips = map[string]string{}
	for _, repo := range lockedReposOf(d) {
		if strings.TrimSpace(repo.base) == "" || strings.TrimSpace(repo.branch) == "" || repo.source == "" {
			continue
		}
		readLockedRepo(&repo)
		if repo.readErr != nil || repo.loadErr != nil || repo.reg == nil || !lockedHasCandidates(repo.reg) {
			continue
		}
		ctx := context.Background()
		state, err := workspace.StateOf(ctx, workspace.RepoTree{
			Rel: repo.rel, Path: repo.worktree, Branch: repo.branch, BaseCommit: repo.base,
			RepoKey: repo.repoKey, SourceRepo: repo.source,
		})
		if err != nil {
			continue
		}
		tip := state.Tip
		key := mergedTipKey(repo)
		if tip != "" {
			resolvedTips[key] = tip
		} else {
			tip = storedMergedTip(d, repo)
		}
		if tip == "" {
			// StateOf leaves Tip empty when refs/heads/<branch> cannot be
			// resolved. For a no-snapshot record there is then nothing left
			// to compare with; say so instead of silently skipping it.
			degraded = true
			continue
		}

		merged := state.Merged
		if state.Tip == "" && d.MergedAt == nil {
			var err error
			merged, err = workspace.TipContainedElsewhere(ctx, repo.source, tip, repo.branch)
			if err != nil {
				continue
			}
		}
		if d.MergedAt == nil && !merged {
			continue
		}
		repo.released = released
		installLockedCommitReaders(&repo, tip)
		changes, err := workspace.CompareLockedRefs(repo.source, repo.base, tip, lockedCandidateInclude(repo.reg))
		if err != nil {
			continue
		}
		for _, item := range assessLockedChanges(repo, repo.reg, changes) {
			touches = append(touches, item.touch)
		}
	}
	return touches, resolvedTips, degraded
}

// installLockedCommitReaders makes the indirect-guard and pin checks answer
// from the branch-tip commit rather than from a worktree that may already be
// archived. Read failure is absence: pins fail closed as missing, exactly as
// an unreadable worktree file does.
func installLockedCommitReaders(repo *lockedRepoState, tip string) {
	source := repo.source
	repo.readFile = func(rel string) ([]byte, bool) {
		body, present, err := workspace.LockedFileContentAt(source, tip, rel)
		return body, present && err == nil
	}
	repo.fileExists = func(rel string) bool {
		state, err := workspace.LockedFileAt(source, tip, rel)
		return err == nil && state.Present && state.Mode != "160000" && !strings.HasPrefix(state.Mode, "04")
	}
}
