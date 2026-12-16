package delegation

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

// MergeResult is the answer of `delegate merge`: what was committed in each
// repository of the delegation, in the order it was committed.
type MergeResult struct {
	Command      string                `json:"command"`
	Status       string                `json:"status"`
	DelegationID string                `json:"delegationId"`
	Repos        []workspace.Committed `json:"repos"`
	Next         string                `json:"next,omitempty"`
	Reason       string                `json:"reason,omitempty"`
}

// merge commits what the rounds changed, in every repository of the
// delegation, on its own delegation branch (ADR 0005): submodules deepest
// first, then siblings, then the main repository, whose commit records the
// submodules' new commits. It never writes into the source checkouts; the
// answer says how to bring each branch in. It is local only: it commits in
// the user's repositories.
func (e *Entry) merge(ctx context.Context, req EntryRequest, out replyWriter) {
	res := MergeResult{Command: CmdMerge, DelegationID: req.DelegationID, Status: StatusFailed, Repos: []workspace.Committed{}}
	d, err := e.opt.Records.Load(req.DelegationID)
	if err != nil {
		res.Reason = err.Error()
		_ = out.result(res)
		return
	}
	if running := e.opt.Rounds.Running(d.ID); running > 0 {
		res.Reason = fmt.Sprintf("这个委托还有 %d 轮在跑或在排队；等它们结束（或 delegate cancel）后再合回", running)
		_ = out.result(res)
		return
	}
	precheck := checkLockedMerge(d)
	if reason := precheck.refusalReason(); reason != "" {
		res.Reason = reason
		_ = out.result(res)
		return
	}
	done, err := workspace.CommitRepos(ctx, d.MergeOrder(), precheck.commitMessage(req.CommitMessage, d.ID))
	if done != nil {
		res.Repos = done
	}
	if err != nil {
		res.Reason = "合回停在半路：" + err.Error()
		if len(done) > 0 {
			res.Reason += "；前面的仓库已经提交，处理后再运行一次，已提交的不会重复提交"
		}
		_ = out.result(res)
		return
	}
	res.Status = "ok"
	res.Next = mergeInstructions(done)
	// Recorded for the attention list only (ADR 0009); a record that cannot
	// be written leaves the merge as it is.
	if d, err := e.opt.Records.Load(req.DelegationID); err == nil {
		now := time.Now()
		d.MergedAt = &now
		d.MergedLocked = precheck.snapshot()
		// The session that merged joins the delegation's sessions (ADR 0011).
		if req.SessionID != "" && !slices.Contains(d.CommanderSessions, req.SessionID) {
			d.CommanderSessions = append(d.CommanderSessions, req.SessionID)
		}
		_ = e.opt.Records.Save(d)
	}
	_ = out.result(res)
}

// mergeInstructions says how to bring each committed branch into its source
// checkout, submodules first, so the main repository's pointer finds its
// commits.
func mergeInstructions(done []workspace.Committed) string {
	var steps []string
	for _, c := range done {
		steps = append(steps, "git -C "+c.SourceRepo+" merge --ff-only "+c.Branch)
	}
	return "每个仓库都已提交在各自的委托分支上；按这个顺序合进原仓库（先子模块、再兄弟仓库、最后主仓库），不能快进时改用普通 merge 或 rebase：" +
		strings.Join(steps, "；")
}
