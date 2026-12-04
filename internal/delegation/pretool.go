package delegation

import (
	"context"
	"strings"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// The tool gate (docs/delegation-loop-hardening-proposal.md, proposal 4).
//
// A refusal sent back over ACP reaches the model as "User refused permission
// to run tool" with no reason, and a command the engine considers read-only
// never reaches the bridge at all. An engine that runs a hook before every
// tool call closes both gaps: the hook asks the bridge through the local
// entry, the round that owns the session judges the call with the same
// local policy, records a refusal the way an ACP refusal is recorded, and
// the hook hands the reason to the model. The ACP permission request stays
// in place behind it.

// CmdPreTool is the local entry command a tool hook sends. It is not one of
// EntryCommands: no person types it.
const CmdPreTool = "pretool"

// PreToolWait bounds how long the entry waits for the round to judge a call.
// The round's goroutine answers while it waits on the session, which is
// exactly when a hook runs; anything slower means the round is not there.
const PreToolWait = 5 * time.Second

// Reasons the hook hands the model when the round cannot judge the call. The
// call is refused: a gate that cannot ask lets nothing through.
const (
	reasonGateNoRound = "bridge 上没有这个委托这个角色正在跑的一轮，工具调用一律拒绝；本轮结束后再试也没有用，请直接结束答复"
	reasonGateTimeout = "bridge 没有及时判定这次工具调用，按拒绝处理；稍后重试一次，仍不行就结束答复并说明"
	// ReasonGateUnreachable is what the hook says when the bridge is not
	// there at all.
	ReasonGateUnreachable = "bridge 不在（委托入口连不上），工具调用一律拒绝；请结束答复并说明卡在这里"
)

// PreToolAnswer is the result line of a pretool command.
type PreToolAnswer struct {
	Allow  bool   `json:"allow"`
	Reason string `json:"reason,omitempty"`
}

// ToolGate is what a round source offers when its rounds judge tool hooks;
// the bridge's Manager does.
type ToolGate interface {
	PreTool(ctx context.Context, delegationID, role, tool string, input map[string]any) PreToolAnswer
}

func (s managerRounds) PreTool(ctx context.Context, delegationID, role, tool string, input map[string]any) PreToolAnswer {
	return s.m.PreTool(ctx, delegationID, role, tool, input)
}

// toolAsk is one hooked tool call waiting for the round's goroutine.
type toolAsk struct {
	tool  string
	input map[string]any
	reply chan PreToolAnswer
}

// PreTool judges one tool call a hook reports. The round running for the
// delegation must be of the role the hook names; it judges on its own
// goroutine, so the record of a refusal is written in the same order as
// everything else the session reports.
func (m *Manager) PreTool(ctx context.Context, delegationID, role, tool string, input map[string]any) PreToolAnswer {
	m.mu.Lock()
	j := m.runningOf(delegationID)
	m.mu.Unlock()
	if j == nil || j.req.Role != role {
		return PreToolAnswer{Reason: reasonGateNoRound}
	}
	ask := &toolAsk{tool: tool, input: input, reply: make(chan PreToolAnswer, 1)}
	if !j.ask(ask) {
		return PreToolAnswer{Reason: reasonGateNoRound}
	}
	timer := time.NewTimer(PreToolWait)
	defer timer.Stop()
	select {
	case a := <-ask.reply:
		return a
	case <-j.done:
		return PreToolAnswer{Reason: reasonGateNoRound}
	case <-timer.C:
		return PreToolAnswer{Reason: reasonGateTimeout}
	case <-ctx.Done():
		return PreToolAnswer{Reason: reasonGateTimeout}
	}
}

// ask queues a hooked call for the round and wakes it. False when the round
// is already over.
func (j *job) ask(a *toolAsk) bool {
	j.mu.Lock()
	if j.finished {
		j.mu.Unlock()
		return false
	}
	j.asks = append(j.asks, a)
	j.mu.Unlock()
	select {
	case j.wake <- struct{}{}:
	default:
	}
	return true
}

// takeAsks removes and returns the hooked calls waiting.
func (j *job) takeAsks() []*toolAsk {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := j.asks
	j.asks = nil
	return out
}

// answerAsks judges the hooked calls waiting. Called on the round's
// goroutine only.
func (r *runner) answerAsks() {
	for _, a := range r.j.takeAsks() {
		a.reply <- r.judgeTool(a.tool, a.input)
	}
}

// judgeTool applies the local policy to a hooked call. A refusal is recorded
// as an ACP refusal is; the engine does not ask over ACP after its hook
// refused, so nothing is recorded twice. An allowance is not recorded: the
// engine's own flow goes on, and an ACP request that follows is judged and
// recorded as before.
func (r *runner) judgeTool(tool string, input map[string]any) PreToolAnswer {
	if r.d.ID == "" {
		return PreToolAnswer{Reason: reasonGateNoRound}
	}
	req := HookRequest(tool, input)
	d := r.m.opt.Decide.Decide(req, r.d.Scope(), r.preset)
	if d.Allow {
		return PreToolAnswer{Allow: true}
	}
	r.stream.Denied(req, d.Reason)
	return PreToolAnswer{Reason: d.Reason}
}

// Option ids of the request a hooked call becomes. They only have to be told
// apart: the answer goes back to the hook, not to the engine.
const (
	hookAllowOption  = "hook-allow-once"
	hookRejectOption = "hook-reject-once"
)

// HookRequest is a hooked tool call in the form the local policy judges: the
// kind the engine would have reported over ACP, and the engine's own name.
func HookRequest(tool string, input map[string]any) protocol.PermissionRequest {
	if input == nil {
		input = map[string]any{}
	}
	return protocol.PermissionRequest{
		ID:        "hook",
		ToolName:  tool,
		Engine:    tool,
		Kind:      hookToolKind(tool),
		ToolInput: input,
		Options:   []string{hookAllowOption, hookRejectOption},
		OptionDetails: []protocol.PermissionOption{
			{ID: hookAllowOption, Name: "Allow", Kind: "allow_once"},
			{ID: hookRejectOption, Name: "Reject", Kind: "reject_once"},
		},
	}
}

// hookToolKind is the ACP kind of an engine tool the hook covers. Anything
// else is "other", which the policy refuses.
func hookToolKind(tool string) string {
	switch strings.TrimSpace(tool) {
	case "Bash":
		return "execute"
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		return "edit"
	}
	return "other"
}

// HookedTools are the engine tools the hook runs before.
var HookedTools = []string{"Bash", "Edit", "Write", "MultiEdit", "NotebookEdit"}
