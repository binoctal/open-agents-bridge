package delegation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

// ArchiveResult is the answer of `delegate archive` (ADR 0006): the state of
// every repository of the delegation, and which worktrees were removed. A
// refusal (Status refused) lists why in Reason and in Repos; nothing was
// changed then.
type ArchiveResult struct {
	Command      string                `json:"command"`
	Status       string                `json:"status"`
	DelegationID string                `json:"delegationId"`
	Name         string                `json:"name,omitempty"`
	Title        string                `json:"title,omitempty"`
	Repos        []workspace.RepoState `json:"repos"`
	Removed      []string              `json:"removed"`
	ArchivedAt   *time.Time            `json:"archivedAt,omitempty"`
	Summary      *RunSummary           `json:"summary,omitempty"`
	Reason       string                `json:"reason,omitempty"`
}

// PruneCandidate is a delegation `delegate prune` looked at.
type PruneCandidate struct {
	DelegationID string    `json:"delegationId"`
	Name         string    `json:"name"`
	Title        string    `json:"title,omitempty"`
	Branch       string    `json:"branch"`
	CreatedAt    time.Time `json:"createdAt"`
	// Safe tells whether it can be archived without --force; Reason says why
	// not when it cannot.
	Safe   bool   `json:"safe"`
	Reason string `json:"reason,omitempty"`
	// Status is the outcome of archiving it when prune was confirmed:
	// ok or failed; empty on a dry run and for one that was not safe.
	Status string `json:"status,omitempty"`
}

// PruneResult is the answer of `delegate prune`. Without Confirm it is a dry
// run: Candidates lists every unarchived delegation and whether it is safe to
// archive, and nothing changes. With Confirm the safe ones are archived.
type PruneResult struct {
	Command    string           `json:"command"`
	Status     string           `json:"status"`
	Confirmed  bool             `json:"confirmed"`
	Candidates []PruneCandidate `json:"candidates"`
	Archived   int              `json:"archived"`
	Reason     string           `json:"reason,omitempty"`
}

// errUnsafe is the refusal of a delegation whose worktrees still hold work.
type errUnsafe struct{ reasons []string }

func (e *errUnsafe) Error() string { return strings.Join(e.reasons, "；") }

// unsafeReasons says, for each repository that would lose work, what it
// would lose.
func unsafeReasons(states []workspace.RepoState) []string {
	var out []string
	for _, s := range states {
		where := s.Rel
		if where == "" || where == "." {
			where = "主仓库"
		}
		if s.SourceGone && s.Present {
			out = append(out, where+" 的原仓库已经不在了，工作区里剩下的文件只此一份")
		}
		if len(s.Dirty) > 0 {
			out = append(out, fmt.Sprintf("%s 有 %d 个文件改了没提交", where, len(s.Dirty)))
		}
		if !s.Merged {
			out = append(out, where+" 的委托分支还没合进原仓库的任何分支")
		}
	}
	return out
}

// statesOf reads the state of every repository of the delegation.
func statesOf(ctx context.Context, d Delegation) ([]workspace.RepoState, error) {
	states := make([]workspace.RepoState, 0, len(d.Repos)+1)
	for _, r := range d.AllRepos() {
		s, err := workspace.StateOf(ctx, r)
		if err != nil {
			return states, err
		}
		states = append(states, s)
	}
	return states, nil
}

// archive archives one delegation. It is local or comes from a person on the
// web (remote.go).
func (e *Entry) archive(ctx context.Context, req EntryRequest, out replyWriter) {
	res := e.archiveOne(ctx, req.DelegationID, req.Force)
	// The session that archived joins the delegation's sessions (ADR 0011):
	// the spans report waits for the archive to close the interval.
	if req.SessionID != "" {
		if d, err := e.opt.Records.Load(req.DelegationID); err == nil {
			if !slices.Contains(d.CommanderSessions, req.SessionID) {
				d.CommanderSessions = append(d.CommanderSessions, req.SessionID)
				_ = e.opt.Records.Save(d)
			}
		}
	}
	_ = out.result(res)
}

func (e *Entry) archiveOne(ctx context.Context, id string, force bool) ArchiveResult {
	res := ArchiveResult{Command: CmdArchive, DelegationID: id, Status: StatusFailed, Repos: []workspace.RepoState{}, Removed: []string{}}
	archiver, ok := e.opt.Rounds.(Archiver)
	if !ok {
		res.Reason = "这个 bridge 不能归档委托"
		return res
	}
	archiveTips := map[string]string{}
	d, err := archiver.MarkArchived(id, time.Now(), func(d Delegation) error {
		summary, err := e.runSummary(id)
		if err != nil {
			return err
		}
		res.Summary = &summary
		states, err := statesOf(ctx, d)
		res.Repos = states
		if err != nil {
			return err
		}
		for i, repo := range d.AllRepos() {
			if i < len(states) && states[i].Tip != "" {
				archiveTips[mergedRepoTreeTipKey(repo)] = states[i].Tip
			}
		}
		if reasons := unsafeReasons(states); len(reasons) > 0 && !force {
			return &errUnsafe{reasons}
		}
		return nil
	})
	res.Name, res.Title = d.Name, d.Title
	var unsafe *errUnsafe
	switch {
	case errors.As(err, &unsafe):
		res.Status = StatusRefused
		res.Reason = "归档会丢掉还没合回的工作：" + unsafe.Error() + "。先 delegate merge 并合进原仓库；确定不要了就加 --force"
		return res
	case errors.Is(err, ErrArchiveBusy):
		res.Status = StatusRefused
		res.Reason = err.Error()
		return res
	case err != nil:
		res.Reason = err.Error()
		return res
	}
	res.ArchivedAt = d.ArchivedAt
	rememberMergedTips(e.opt.Records, id, archiveTips)
	if res.Summary == nil {
		if summary, err := e.runSummary(id); err == nil {
			res.Summary = &summary
		}
	}
	// Archived: no round can start now. The worktrees go, submodules first,
	// the main one last; a failure leaves the delegation archived, and
	// archiving it again finishes the job.
	for _, r := range d.MergeOrder() {
		if err := workspace.RemoveWorktree(ctx, r); err != nil {
			res.Reason = "工作区没删完：" + err.Error() + "；处理后再归档一次，已删的不会再删"
			return res
		}
		res.Removed = append(res.Removed, r.Path)
	}
	if d.Root != "" {
		// Only an empty directory goes: Remove refuses one that is not.
		_ = os.Remove(d.Root)
	}
	res.Status = "ok"
	return res
}

// prune looks for the delegations that can be archived without losing work
// and, when confirmed, archives them.
func (e *Entry) prune(ctx context.Context, req EntryRequest, out replyWriter) {
	res := PruneResult{Command: CmdPrune, Status: StatusFailed, Confirmed: req.Confirm, Candidates: []PruneCandidate{}}
	all, err := e.opt.Records.List()
	if err != nil {
		res.Reason = "有些委托记录读不出来：" + err.Error()
	}
	sort.Slice(all, func(i, j int) bool { return all[i].CreatedAt.Before(all[j].CreatedAt) })
	for _, d := range all {
		if d.ArchivedAt != nil {
			continue
		}
		c := PruneCandidate{DelegationID: d.ID, Name: d.Name, Title: d.Title, Branch: d.Branch, CreatedAt: d.CreatedAt}
		if e.opt.Rounds.Running(d.ID) > 0 {
			c.Reason = ErrArchiveBusy.Error()
		} else if states, err := statesOf(ctx, d); err != nil {
			c.Reason = err.Error()
		} else if reasons := unsafeReasons(states); len(reasons) > 0 {
			c.Reason = strings.Join(reasons, "；")
		} else {
			c.Safe = true
		}
		if c.Safe && req.Confirm {
			// Checked again under the lock: a round may have started since.
			done := e.archiveOne(ctx, d.ID, false)
			c.Status = done.Status
			if done.Status == "ok" {
				res.Archived++
			} else {
				c.Safe = done.Status != StatusRefused
				c.Reason = done.Reason
			}
		}
		res.Candidates = append(res.Candidates, c)
	}
	if res.Reason == "" {
		res.Status = "ok"
	}
	_ = out.result(res)
}
