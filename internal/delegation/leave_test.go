package delegation

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The reason of a round cancelled for a gone caller says which way it went.
func TestLeaveCauseReason(t *testing.T) {
	cases := []struct {
		cause   LeaveCause
		started bool
		want    []string
	}{
		{LeaveCause{}, true, []string{"调用方退出了（连接断开，没留原因", "这一轮被取消", "--keep-running"}},
		{LeaveCause{}, false, []string{"调用方退出了", "这一轮没有启动", "--keep-running"}},
		{LeaveCause{Signal: "SIGTERM"}, true, []string{"调用方进程收到终止信号（SIGTERM）", "这一轮被取消", "--keep-running"}},
		{LeaveCause{Signal: "SIGINT"}, false, []string{"收到终止信号（SIGINT）", "这一轮没有启动"}},
		{LeaveCause{Signal: "SIGHUP"}, true, []string{"终端或父进程关闭了（收到 SIGHUP）"}},
		{LeaveCause{OutputClosed: []string{"stdout"}}, true, []string{"输出管道先被关闭（stdout），随后调用方退出", "--keep-running"}},
	}
	for _, c := range cases {
		got := c.cause.reason(c.started)
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%+v started=%v: %q lacks %q", c.cause, c.started, got, w)
			}
		}
	}
	if (LeaveCause{}).reason(true) != reasonCallerLeft || (LeaveCause{}).reason(false) != reasonNeverStarted {
		t.Error("a caller gone without a word is not the plain reason")
	}
}

// Only the words the bridge knows are kept, and nothing long goes into a
// reason.
func TestCallerWordsKeepOnlyKnownWords(t *testing.T) {
	w := &callerWords{}
	w.listen(strings.NewReader(strings.Join([]string{
		`{"type":"note","note":"output_closed","stream":"stdout"}`,
		`{"type":"note","note":"output_closed","stream":"stdout"}`,
		`{"type":"note","note":"output_closed","stream":"/etc/passwd"}`,
		`{"type":"leave","cause":"signal","signal":"SIGTERM; rm -rf"}`,
		`not json`,
		`{"type":"leave","cause":"signal","signal":"SIGINT"}`,
	}, "\n") + "\n"))
	got := w.Cause()
	if got.Signal != "SIGINT" || len(got.OutputClosed) != 1 || got.OutputClosed[0] != "stdout" {
		t.Errorf("cause %+v", got)
	}
	// A line beyond the cap is drained, not kept.
	w = &callerWords{}
	w.listen(strings.NewReader(strings.Repeat("x", maxWordBytes*2) + "\n" + `{"type":"leave","cause":"signal","signal":"SIGTERM"}` + "\n"))
	if got := w.Cause(); got.Signal != "" {
		t.Errorf("a word after an over-long line was kept: %+v", got)
	}
}

// A command that tells the bridge it leaves for a signal gets a round
// cancelled for that signal; one that says its output closed first, that.
func TestEntryRoundCancelledForASignalSaysSo(t *testing.T) {
	for _, c := range []struct {
		name, words, want string
	}{
		{"signal", `{"type":"leave","cause":"signal","signal":"SIGTERM"}`, "调用方进程收到终止信号（SIGTERM），这一轮被取消"},
		{"output", `{"type":"note","note":"output_closed","stream":"stdout"}`, "调用方的输出管道先被关闭（stdout），随后调用方退出，这一轮被取消"},
	} {
		t.Run(c.name, func(t *testing.T) {
			er := newEntryRig(t)
			r := er.rig
			r.plan(RoleImplementer, plans(script("task-stall", "stall"), script("", "text OK")))
			round := begin(t, er.entry, startRequest("req-1", r.id, "task-stall 一直等"))
			r.waitPrompt(RoleImplementer, 1)
			round.conn.say(c.words + "\n")
			round.conn.close()
			run := r.waitRun(1, StatusCancelled)
			if !strings.HasPrefix(run.Reason, c.want) || !strings.Contains(run.Reason, "--keep-running") {
				t.Fatalf("the record says %q, want %q", run.Reason, c.want)
			}
			round.waitClosed(t, "the start command")
			r.waitIdle()
		})
	}
}

// brokenWriter is an output whose reader went away: every write fails as a
// write on a closed pipe does.
type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, syscall.EPIPE }

// A start whose standard output is closed under it follows its round to the
// end, says how to read the result on the output still open, and ends with
// the round's own code: the round is not cancelled.
func TestClientWithAClosedOutputFollowsTheRoundToItsEnd(t *testing.T) {
	er := newEntryRig(t)
	er.plan(RoleImplementer, script("slow", "sleep 300", "final 做完了"))
	cc := newClient(t, er)
	cc.Out = brokenWriter{}
	err := cc.Run(Call{Command: CmdStart, DelegationID: er.id, MessageFile: writeTask(t, "slow\n干活\n")})
	if err != nil {
		t.Fatalf("start: %v (%s)", err, cc.errs.String())
	}
	run := er.waitRun(1, StatusCompleted)
	if run.Reason != "" {
		t.Errorf("the round ended with %q", run.Reason)
	}
	if errs := cc.errs.String(); !strings.Contains(errs, "stdout 被关闭了") || !strings.Contains(errs, "delegate log --id "+er.id) || !strings.Contains(errs, "重定向到文件") {
		t.Errorf("the standard error does not say what happened:\n%s", errs)
	}
}

// Both outputs closed (`2>&1 | head`): nothing to say it on, the round still
// runs to its end.
func TestClientWithBothOutputsClosedStillDoesNotCancel(t *testing.T) {
	er := newEntryRig(t)
	er.plan(RoleImplementer, script("slow", "sleep 300", "final 做完了"))
	cc := newClient(t, er)
	cc.Out, cc.Err = brokenWriter{}, brokenWriter{}
	if err := cc.Run(Call{Command: CmdStart, DelegationID: er.id, MessageFile: writeTask(t, "slow\n干活\n")}); err != nil {
		t.Fatalf("start: %v", err)
	}
	er.waitRun(1, StatusCompleted)
}

// A signal ends the command with 128 + its number, after it told the bridge:
// the round is cancelled for the signal, or runs on with --keep-running.
func TestClientLeavesForASignal(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel", true: "keep-running"}[keep], func(t *testing.T) {
			er := newEntryRig(t)
			er.plan(RoleImplementer, plans(script("slow", "sleep 600", "final 做完了"), script("", "text OK")))
			cc := newClient(t, er)
			sigs := make(chan os.Signal, 1)
			cc.Signals = sigs
			var once sync.Once
			done := make(chan error, 1)
			go func() {
				done <- cc.Run(Call{Command: CmdStart, DelegationID: er.id, KeepRunning: keep, MessageFile: writeTask(t, "slow\n干活\n")})
			}()
			er.waitPrompt(RoleImplementer, 1)
			once.Do(func() { sigs <- syscall.SIGTERM })
			var err error
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the command did not end at the signal")
			}
			var exit *ExitError
			if !errors.As(err, &exit) || exit.Code != 128+int(syscall.SIGTERM) {
				t.Fatalf("err = %v, want exit code %d", err, 128+int(syscall.SIGTERM))
			}
			var res Result
			decode(t, json.RawMessage(lastOf(t, cc.outLines())), &res)
			if keep {
				if !strings.Contains(res.Reason, "继续跑") || !strings.Contains(res.Reason, "wait --id "+er.id) {
					t.Errorf("last line %+v", res)
				}
				run := er.waitRun(1, StatusCompleted)
				if run.Reason != "" {
					t.Errorf("a round kept running ended with %q", run.Reason)
				}
				return
			}
			if !strings.Contains(res.Reason, "取消了这一轮") || !strings.Contains(res.Reason, "--keep-running") {
				t.Errorf("last line %+v", res)
			}
			run := er.waitRun(1, StatusCancelled)
			if !strings.HasPrefix(run.Reason, "调用方进程收到终止信号（SIGTERM）") {
				t.Errorf("the record says %q", run.Reason)
			}
			er.waitIdle()
		})
	}
}
