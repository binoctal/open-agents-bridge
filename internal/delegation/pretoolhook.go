package delegation

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// The hook side of the tool gate: the process Claude Code starts before a
// tool call of a delegated session. It is a thin relay — it reads the call,
// asks the bridge through the local entry and prints a refusal when there is
// one. Whatever goes wrong, the call is refused: a gate that cannot ask lets
// nothing through.

// hookInput is what Claude Code writes to a PreToolUse hook's standard input;
// only the call itself is read.
type hookInput struct {
	ToolName  string         `json:"tool_name"`
	ToolInput map[string]any `json:"tool_input"`
}

// hookDeny is the refusal a PreToolUse hook prints.
type hookDeny struct {
	HookSpecificOutput struct {
		HookEventName            string `json:"hookEventName"`
		PermissionDecision       string `json:"permissionDecision"`
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

// preToolHookDeadline bounds the whole exchange with the bridge: the wait of
// the entry and some room for the line to travel.
const preToolHookDeadline = PreToolWait + 2*time.Second

// PreToolHook relays one hooked tool call. An allowance prints nothing, so
// the engine's own flow goes on; a refusal prints the deny with its reason.
// It never fails: the caller exits 0 in either case.
func PreToolHook(stdin io.Reader, stdout io.Writer, dial func() (net.Conn, error), delegationID, role string) {
	answer := askPreTool(stdin, dial, delegationID, role)
	if answer.Allow {
		return
	}
	var out hookDeny
	out.HookSpecificOutput.HookEventName = "PreToolUse"
	out.HookSpecificOutput.PermissionDecision = "deny"
	out.HookSpecificOutput.PermissionDecisionReason = answer.Reason
	blob, _ := json.Marshal(out)
	_, _ = stdout.Write(append(blob, '\n'))
}

func askPreTool(stdin io.Reader, dial func() (net.Conn, error), delegationID, role string) PreToolAnswer {
	raw, err := io.ReadAll(io.LimitReader(stdin, MaxRequestBytes/2+1))
	if err != nil || len(raw) > MaxRequestBytes/2 {
		return PreToolAnswer{Reason: "工具调用的内容读不全，按拒绝处理"}
	}
	var in hookInput
	if err := json.Unmarshal(raw, &in); err != nil || strings.TrimSpace(in.ToolName) == "" {
		return PreToolAnswer{Reason: "工具调用的内容读不懂，按拒绝处理"}
	}
	conn, err := dial()
	if err != nil {
		return PreToolAnswer{Reason: ReasonGateUnreachable}
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(preToolHookDeadline))
	line, err := encodeLine(EntryRequest{
		V:            EntryVersion,
		RequestID:    "hook-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		Command:      CmdPreTool,
		DelegationID: delegationID,
		Role:         role,
		Tool:         in.ToolName,
		ToolInput:    in.ToolInput,
	})
	if err != nil {
		return PreToolAnswer{Reason: "工具调用的内容转不成请求，按拒绝处理"}
	}
	if _, err := conn.Write(append(line, '\n')); err != nil {
		return PreToolAnswer{Reason: ReasonGateUnreachable}
	}
	answer, err := readPreToolReply(bufio.NewReader(conn))
	if err != nil {
		return PreToolAnswer{Reason: "bridge 没有答复这次工具调用（" + err.Error() + "），按拒绝处理"}
	}
	if !answer.Allow && strings.TrimSpace(answer.Reason) == "" {
		answer.Reason = "本地策略拒绝了这次工具调用"
	}
	return answer
}

// readPreToolReply reads the reply lines until the result or an error.
func readPreToolReply(r *bufio.Reader) (PreToolAnswer, error) {
	for {
		line, err := r.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			var reply EntryReply
			if json.Unmarshal(line, &reply) != nil {
				return PreToolAnswer{}, errors.New("答复读不懂")
			}
			switch reply.Type {
			case ReplyResult:
				var a PreToolAnswer
				if json.Unmarshal(reply.Result, &a) != nil {
					return PreToolAnswer{}, errors.New("结果读不懂")
				}
				return a, nil
			case ReplyError:
				return PreToolAnswer{}, errors.New(orEmpty(reply.Message, reply.Error))
			}
		}
		if err != nil {
			return PreToolAnswer{}, errors.New("连接断了")
		}
	}
}
