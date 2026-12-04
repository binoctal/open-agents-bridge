package delegation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

// The tool gate (proposal 4): a hooked call is judged by the round that owns
// the session, with the same local policy; a refusal is recorded once and its
// reason goes back to the hook; anything that cannot be judged is refused.

func TestPreToolJudgesHookedCallsInTheRunningRound(t *testing.T) {
	r := newRig(t)
	reason := "命令里有 $ 展开，bridge 不放行；去掉 $ 再试"
	r.decider.deny("npm test", reason)
	r.plan(RoleImplementer, script("gated", "sleep 1500", "text done"))
	tk := r.submit(RoleImplementer, "gated")
	r.waitProcesses(RoleImplementer, 1)

	ctx := context.Background()
	start := time.Now()
	denied := r.m.PreTool(ctx, r.id, RoleImplementer, "Bash", map[string]any{"command": "npm test; echo $?"})
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Errorf("judging took %s, want under 200ms", elapsed)
	}
	if denied.Allow || denied.Reason != reason {
		t.Errorf("refused call = %+v, want the policy's reason", denied)
	}
	if allowed := r.m.PreTool(ctx, r.id, RoleImplementer, "Bash", map[string]any{"command": "ls"}); !allowed.Allow {
		t.Errorf("allowed call = %+v, want an allowance", allowed)
	}
	if other := r.m.PreTool(ctx, r.id, RoleReviewer, "Bash", map[string]any{"command": "ls"}); other.Allow || other.Reason != reasonGateNoRound {
		t.Errorf("a hook of another role = %+v, want refused for no round", other)
	}

	res := r.wait(tk)
	assertStatus(t, res, StatusCompleted)
	want := DeniedCommand{Command: "npm test; echo $?", Reason: reason}
	if !sameDenied(res.CommandsDenied, want) || res.CommandsDeniedCount != 1 {
		t.Errorf("CommandsDenied = %+v (%d), want exactly %+v", res.CommandsDenied, res.CommandsDeniedCount, want)
	}
	if got := counted(r.events(res.Run), EventDeny); len(got) != 1 {
		t.Errorf("%d refusal lines, want 1", len(got))
	}
	asks := r.decider.asks()
	if len(asks) != 2 || asks[0].req.Kind != "execute" || asks[0].preset != PresetStandard {
		t.Errorf("the policy was asked %+v, want two execute calls under the role's preset", asks)
	}

	// The round is over: nothing judges any more.
	if late := r.m.PreTool(ctx, r.id, RoleImplementer, "Bash", map[string]any{"command": "ls"}); late.Allow || late.Reason != reasonGateNoRound {
		t.Errorf("a hook after the round = %+v, want refused for no round", late)
	}
}

func TestPreToolWithoutRoundRefuses(t *testing.T) {
	r := newRig(t)
	got := r.m.PreTool(context.Background(), "dl-nothere", RoleImplementer, "Bash", map[string]any{"command": "ls"})
	if got.Allow || got.Reason != reasonGateNoRound {
		t.Errorf("PreTool = %+v, want refused for no round", got)
	}
}

func TestHookRequestKinds(t *testing.T) {
	for tool, kind := range map[string]string{"Bash": "execute", "Edit": "edit", "Write": "edit", "MultiEdit": "edit", "NotebookEdit": "edit", "WebFetch": "other"} {
		req := HookRequest(tool, nil)
		if req.Kind != kind || req.ToolInput == nil || req.AllowOnceOption() != hookAllowOption {
			t.Errorf("HookRequest(%s) = kind %q, input %v, allow-once %q", tool, req.Kind, req.ToolInput, req.AllowOnceOption())
		}
	}
}

// fakeGate answers a hook's request on the other end of a pipe.
func fakeGate(t *testing.T, answer func(EntryRequest) string) func() (net.Conn, error) {
	return func() (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			line, err := readLine(server)
			if err != nil {
				return
			}
			var req EntryRequest
			if json.Unmarshal(line, &req) != nil {
				t.Errorf("request line %q is not JSON", line)
				return
			}
			_, _ = server.Write([]byte(answer(req) + "\n"))
		}()
		return client, nil
	}
}

func readLine(c net.Conn) ([]byte, error) {
	var buf []byte
	one := make([]byte, 1)
	for {
		if _, err := c.Read(one); err != nil {
			return nil, err
		}
		if one[0] == '\n' {
			return buf, nil
		}
		buf = append(buf, one[0])
	}
}

func hookStdin(tool, command string) *strings.Reader {
	blob, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": tool, "tool_input": map[string]any{"command": command}})
	return strings.NewReader(string(blob))
}

func TestPreToolHookRelays(t *testing.T) {
	var seen EntryRequest
	result := func(a PreToolAnswer) func(EntryRequest) string {
		return func(req EntryRequest) string {
			seen = req
			blob, _ := json.Marshal(a)
			return `{"type":"` + ReplyResult + `","requestId":"` + req.RequestID + `","result":` + string(blob) + `}`
		}
	}

	var out bytes.Buffer
	PreToolHook(hookStdin("Bash", "ls"), &out, fakeGate(t, result(PreToolAnswer{Allow: true})), "dl-x", RoleImplementer)
	if out.Len() != 0 {
		t.Errorf("an allowance printed %q, want nothing", out.String())
	}
	if seen.Command != CmdPreTool || seen.DelegationID != "dl-x" || seen.Role != RoleImplementer || seen.Tool != "Bash" || seen.ToolInput["command"] != "ls" {
		t.Errorf("the hook sent %+v", seen)
	}

	out.Reset()
	PreToolHook(hookStdin("Bash", "rm -rf /"), &out, fakeGate(t, result(PreToolAnswer{Reason: "不行"})), "dl-x", RoleImplementer)
	assertHookDeny(t, out.String(), "不行")

	out.Reset()
	PreToolHook(hookStdin("Bash", "ls"), &out, func() (net.Conn, error) { return nil, errors.New("no socket") }, "dl-x", RoleImplementer)
	assertHookDeny(t, out.String(), ReasonGateUnreachable)

	out.Reset()
	PreToolHook(hookStdin("Bash", "ls"), &out, fakeGate(t, func(EntryRequest) string {
		return `{"type":"` + ReplyError + `","error":"bad","message":"坏了"}`
	}), "dl-x", RoleImplementer)
	assertHookDeny(t, out.String(), "坏了")

	out.Reset()
	PreToolHook(strings.NewReader("not json"), &out, fakeGate(t, result(PreToolAnswer{Allow: true})), "dl-x", RoleImplementer)
	assertHookDeny(t, out.String(), "读不懂")
}

func assertHookDeny(t *testing.T, out, reasonPart string) {
	t.Helper()
	var d hookDeny
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatalf("hook output %q is not a deny: %v", out, err)
	}
	h := d.HookSpecificOutput
	if h.HookEventName != "PreToolUse" || h.PermissionDecision != "deny" || !strings.Contains(h.PermissionDecisionReason, reasonPart) {
		t.Errorf("hook output = %+v, want a deny containing %q", h, reasonPart)
	}
}

// The hook sees the commands Claude Code runs without asking — the read-only
// ones it never sends over ACP. The real policy must let them through, or the
// gate refuses what used to run (proposal 4, acceptance C4).
func TestPreToolLetsEngineReadOnlyCommandsThrough(t *testing.T) {
	r := newRig(t)
	r.decider.handToPolicy()
	r.plan(RoleImplementer, script("readonly", "sleep 3000", "text done"))
	tk := r.submit(RoleImplementer, "readonly")
	r.waitProcesses(RoleImplementer, 1)
	for _, command := range engineReadOnlySamples {
		if a := r.m.PreTool(context.Background(), r.id, RoleImplementer, "Bash", map[string]any{"command": command}); !a.Allow {
			t.Errorf("%q was refused: %s", command, a.Reason)
		}
	}
	r.wait(tk)
}

// engineReadOnlySamples are commands Claude Code runs without a permission
// request.
var engineReadOnlySamples = []string{
	"ls",
	"ls -la src",
	"pwd",
	"cat README.md",
	"head -n 20 README.md",
	"tail -n 20 README.md",
	"wc -l README.md",
	"grep -rn TODO .",
	"find . -name '*.go'",
	"git status",
	"git diff",
	"git diff --stat",
	"git log --oneline -5",
	"git show HEAD --stat",
	"git branch",
	"echo done",
}
