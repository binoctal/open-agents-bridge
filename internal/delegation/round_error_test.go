package delegation

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// Spec「卡死与异常结束」(task 5.2, the message of an engine): what the engine
// reports when a round goes wrong ends the round as failed, with the engine's
// words in the reason. What the round changed before is kept, no session stays
// open, and the round after gets a session of its own.
func TestRoundFailsOnWhatTheEngineReports(t *testing.T) {
	cases := []struct{ name, report, want string }{
		{"an error for the prompt", "error -32000 upstream is down", "引擎报错：upstream is down"},
		{"a refusal to go on", "refuse", "模型拒绝继续"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			r.plan(RoleImplementer, plans(
				script("probe", "text OK"),
				script("ask", "edit here/one.txt x", c.report),
				script("again", "text 第二次做完了")))

			res := r.wait(r.submit(RoleImplementer, "ask"))
			assertStatus(t, res, StatusFailed)
			if !strings.Contains(res.Reason, c.want) {
				t.Errorf("reason = %q, want it to hold %q", res.Reason, c.want)
			}
			if run := r.run(1); run.Status != StatusFailed || !run.Finished || run.Reason != res.Reason {
				t.Errorf("record = %s %v %q; want failed with the result's reason", run.Status, run.Finished, run.Reason)
			}
			if !fileExists(filepath.Join(r.tree.Path, "here/one.txt")) || !sameList(res.FilesChanged, "here/one.txt") {
				t.Errorf("the change made before is not kept: on disk %v, filesChanged %q",
					fileExists(filepath.Join(r.tree.Path, "here/one.txt")), res.FilesChanged)
			}
			if got := localSessions(r); len(got) != 0 {
				t.Errorf("sessions left open: %q", got)
			}

			again := r.wait(r.submit(RoleImplementer, "again"))
			assertStatus(t, again, StatusCompleted)
			if again.Run != 2 || again.Session != "fresh" || again.FinalMessage != "第二次做完了" {
				t.Errorf("the next round = %d, session %q, answer %q; want a round of its own on a fresh session",
					again.Run, again.Session, again.FinalMessage)
			}
		})
	}
}

// The failure that came first is the reason of the round. What the engine
// reports afterwards — its process leaving, another error — is the
// consequence, and one batch of messages can hold both: pump takes everything
// a session said before it looks at its condition. A later report must not
// turn a stall, whose session is dropped, into a plain failure, or a precise
// reason into "the process exited". The exit adds what the first report could
// not have: the last lines of stderr, once.
func TestRoundKeepsTheFirstFailure(t *testing.T) {
	exit := func(code int) protocol.Message {
		return protocol.Message{Type: protocol.MessageTypeStatus, Content: protocol.StatusIdle,
			Meta: map[string]interface{}{"exit_code": code}}
	}
	engineError := func(code interface{}, detail string) protocol.Message {
		return protocol.Message{Type: protocol.MessageTypeError, Content: detail,
			Meta: map[string]interface{}{"protocol": "acp", "code": code}}
	}
	stderr := func(text string) protocol.Message {
		return protocol.Message{Type: protocol.MessageTypeError, Content: text,
			Meta: map[string]interface{}{"source": "stderr"}}
	}
	stall := engineError("TURN_IDLE_TIMEOUT", "agent turn stalled: no protocol activity for 2m0s")
	// processLeft reports whether the engine's process leaving is among the
	// reports: that alone marks the session over.
	processLeft := func(reports []protocol.Message) bool {
		for _, msg := range reports {
			if _, ok := msg.Meta["exit_code"]; ok {
				return true
			}
		}
		return false
	}

	cases := []struct {
		name       string
		reports    []protocol.Message
		wantStatus string
		want, not  string
		once       string
	}{
		{
			name:       "a stall, then the process leaves",
			reports:    []protocol.Message{stall, stderr("ECONNRESET by peer"), exit(1)},
			wantStatus: StatusStalled, want: "卡死", not: "退出了（退出码", once: "ECONNRESET by peer",
		},
		{
			name:       "an error of the engine, then the process leaves",
			reports:    []protocol.Message{engineError(-32000, "upstream is down"), exit(137)},
			wantStatus: StatusFailed, want: "引擎报错：upstream is down", not: "退出了（退出码",
		},
		{
			name:       "a changed permission mode, then another error",
			reports:    []protocol.Message{engineError("DELEGATED_MODE_CHANGED", "set to bypassPermissions"), engineError(-32000, "gone")},
			wantStatus: StatusFailed, want: "权限模式被改掉了", not: "引擎报错：gone",
		},
		{
			name:       "nothing before the exit",
			reports:    []protocol.Message{stderr("out of memory"), exit(137)},
			wantStatus: StatusFailed, want: "模型进程退出了（退出码 137）", once: "out of memory",
		},
		{
			name:       "the exit, then an error",
			reports:    []protocol.Message{exit(1), engineError(-32000, "too late")},
			wantStatus: StatusFailed, want: "模型进程退出了（退出码 1）", not: "引擎报错：",
		},
		{
			name:       "the exit of a session the round is already stopping",
			reports:    []protocol.Message{exit(1)},
			wantStatus: "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := &runner{mode: "default"}
			if c.wantStatus == "" {
				r.aborting = true
			}
			ls := &liveSession{}
			for _, msg := range c.reports {
				r.handle(ls, msg)
			}
			if c.wantStatus == "" {
				if ls.fail != nil {
					t.Fatalf("a session that left while the round was stopping = %s %q, want no failure", ls.fail.status, ls.fail.reason)
				}
				return
			}
			if ls.fail == nil || ls.fail.status != c.wantStatus {
				t.Fatalf("failure = %+v, want %s", ls.fail, c.wantStatus)
			}
			if !strings.Contains(ls.fail.reason, c.want) || (c.not != "" && strings.Contains(ls.fail.reason, c.not)) {
				t.Errorf("reason = %q, want it to hold %q and not %q", ls.fail.reason, c.want, c.not)
			}
			if c.once != "" && strings.Count(ls.fail.reason, c.once) != 1 {
				t.Errorf("reason = %q, want %q exactly once", ls.fail.reason, c.once)
			}
			// The session is over exactly when its process left; a round that
			// failed on a report alone goes on until the round closes it.
			if ls.over != processLeft(c.reports) {
				t.Errorf("session over = %v, want %v", ls.over, processLeft(c.reports))
			}
		})
	}
}
