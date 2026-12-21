package delegation

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const timeoutTestUnit = 300 * time.Millisecond

func noteLinesContaining(events []Event, want string) []string {
	var out []string
	for _, ev := range events {
		if ev.Type == TypeNote && strings.Contains(ev.Line, want) {
			out = append(out, ev.Line)
		}
	}
	return out
}

func TestDeadlineNoticeIsSentOnceFiveMinutesBeforeTheLimit(t *testing.T) {
	r := newRig(t)
	r.setLimit(timeoutTestUnit)
	r.setTimeout(10)
	r.plan(RoleImplementer, script("收尾", "sleep 2100", "text 收尾完了"))

	res := r.wait(r.submit(RoleImplementer, "做收尾"))

	assertStatus(t, res, StatusCompleted)
	got := noteLinesContaining(r.events(res.Run), "还剩 5 分钟到时限，请尽快收尾；已改动的文件会保留")
	if len(got) != 1 {
		t.Fatalf("deadline notices = %d, want exactly one:\n%s", len(got), strings.Join(r.lines(res.Run), "\n"))
	}
}

func TestDeadlineNoticeIsNotSentForAFiveMinuteRound(t *testing.T) {
	r := newRig(t)
	r.setLimit(timeoutTestUnit)
	r.setTimeout(5)
	r.plan(RoleImplementer, script("无提示", "sleep 60000"))

	res := r.wait(r.submit(RoleImplementer, "做无提示"))

	assertStatus(t, res, StatusTimedOut)
	if got := noteLinesContaining(r.events(res.Run), "还剩 5 分钟到时限"); len(got) != 0 {
		t.Fatalf("deadline notices = %d, want none:\n%s", len(got), strings.Join(got, "\n"))
	}
}

func activeTimeoutScript(marker string, finish bool) string {
	lines := []string{marker, "text 开始"}
	gap := fmt.Sprintf("sleep %d", (timeoutTestUnit / 6).Milliseconds())
	iterations := 160
	if finish {
		iterations = 70
	}
	for i := 0; i < iterations; i++ {
		lines = append(lines, gap, fmt.Sprintf("text 进展 %d", i))
	}
	if finish {
		lines = append(lines, gap, "text 做完了")
	} else {
		lines = append(lines, "sleep 60000")
	}
	return script(lines...)
}

func TestTimeoutGraceLetsAnActiveImplementerRoundFinish(t *testing.T) {
	r := newRig(t)
	r.setLimit(timeoutTestUnit)
	r.setTimeout(10)
	r.plan(RoleImplementer, activeTimeoutScript("宽限完成", true))

	res := r.wait(r.submit(RoleImplementer, "做宽限完成"))

	assertStatus(t, res, StatusCompleted)
	if got := noteLinesContaining(r.events(res.Run), "宽限 10 分钟（第 1 次/共 2 次）"); len(got) != 1 {
		t.Fatalf("grace notices = %d, want one:\n%s", len(got), strings.Join(r.lines(res.Run), "\n"))
	}
	run := r.run(res.Run)
	if run.GraceCount != 1 || run.GraceMs != (10*timeoutTestUnit).Milliseconds() || run.LimitMs != (10*timeoutTestUnit).Milliseconds() {
		t.Errorf("record grace = %d/%d ms, limit %d ms; want 1/3000 ms with the original limit", run.GraceCount, run.GraceMs, run.LimitMs)
	}
}

func TestTimeoutGraceStopsAfterTwoExtensions(t *testing.T) {
	r := newRig(t)
	r.setLimit(timeoutTestUnit)
	r.setTimeout(5)
	r.plan(RoleImplementer, activeTimeoutScript("两次宽限", false))

	res := r.wait(r.submit(RoleImplementer, "做两次宽限"))

	assertStatus(t, res, StatusTimedOut)
	if !strings.Contains(res.Reason, "已宽限 2 次") {
		t.Errorf("reason = %q, want the two graces named", res.Reason)
	}
	if got := noteLinesContaining(r.events(res.Run), "宽限 10 分钟"); len(got) != 2 {
		t.Errorf("grace notices = %d, want two:\n%s", len(got), strings.Join(r.lines(res.Run), "\n"))
	}
	run := r.run(res.Run)
	if run.GraceCount != 2 || run.GraceMs != (20*timeoutTestUnit).Milliseconds() || run.LimitMs != (5*timeoutTestUnit).Milliseconds() {
		t.Errorf("record grace = %d/%d ms, limit %d ms; want 2/6000 ms with the original limit", run.GraceCount, run.GraceMs, run.LimitMs)
	}
}

func TestTimeoutWithoutRecentOutputGetsNoGrace(t *testing.T) {
	r := newRig(t)
	r.setLimit(timeoutTestUnit)
	r.setTimeout(15)
	r.plan(RoleImplementer, script("沉默", "text 做了一半", "sleep 60000"))

	res := r.wait(r.submit(RoleImplementer, "做沉默"))

	assertStatus(t, res, StatusTimedOut)
	if strings.Contains(res.Reason, "已宽限") {
		t.Errorf("reason = %q, want no grace", res.Reason)
	}
	if got := noteLinesContaining(r.events(res.Run), "宽限 10 分钟"); len(got) != 0 {
		t.Errorf("grace notices = %d, want none", len(got))
	}
	if run := r.run(res.Run); run.GraceCount != 0 || run.GraceMs != 0 {
		t.Errorf("record grace = %d/%d ms, want none", run.GraceCount, run.GraceMs)
	}
}

func TestTimeoutWithoutAnyImplementerOutputGetsNoGrace(t *testing.T) {
	r := newRig(t)
	r.setLimit(timeoutTestUnit)
	r.setTimeout(5)
	r.plan(RoleImplementer, script("从未输出", "sleep 60000"))

	res := r.wait(r.submit(RoleImplementer, "做从未输出"))

	assertStatus(t, res, StatusTimedOut)
	if strings.Contains(res.Reason, "已宽限") {
		t.Errorf("reason = %q, want no grace", res.Reason)
	}
	if got := noteLinesContaining(r.events(res.Run), "宽限 10 分钟"); len(got) != 0 {
		t.Errorf("grace notices = %d, want none", len(got))
	}
	if run := r.run(res.Run); run.GraceCount != 0 || run.GraceMs != 0 {
		t.Errorf("record grace = %d/%d ms, want none", run.GraceCount, run.GraceMs)
	}
}

func TestReviewerTimeoutGetsNoGrace(t *testing.T) {
	r := newRig(t)
	r.setLimit(timeoutTestUnit)
	r.setTimeout(5)
	r.plan(RoleReviewer, activeTimeoutScript("评审宽限", false))

	res := r.wait(r.submit(RoleReviewer, "看评审宽限"))

	assertStatus(t, res, StatusTimedOut)
	if strings.Contains(res.Reason, "已宽限") {
		t.Errorf("reason = %q, want no grace for a reviewer", res.Reason)
	}
	if run := r.run(res.Run); run.GraceCount != 0 || run.GraceMs != 0 {
		t.Errorf("record grace = %d/%d ms, want none", run.GraceCount, run.GraceMs)
	}
}

func TestTimedOutImplementerRunsVerifyAndReportsPass(t *testing.T) {
	r := newRig(t)
	r.setLimit(timeoutTestUnit)
	r.setTimeout(10)
	withVerify(t, r, "test -f here/x.txt && echo verified")
	r.plan(RoleImplementer, script("超时验证通过", "edit here/x.txt done", "text 做了一半", "sleep 60000"))

	res := r.wait(r.submit(RoleImplementer, "做超时验证通过"))

	assertStatus(t, res, StatusTimedOut)
	if res.Verify == nil || res.Verify.ExitCode != 0 || res.Verify.Outcome != VerifyPassed {
		t.Fatalf("Verify = %+v, want a passing run", res.Verify)
	}
	if !strings.Contains(res.Reason, "已改 1 个文件、验证通过") {
		t.Errorf("reason = %q, want the file count and passing verify", res.Reason)
	}
	if run := r.run(res.Run); run.Verify == nil || run.Verify.ExitCode != 0 || !strings.Contains(run.Reason, "已改 1 个文件、验证通过") {
		t.Errorf("record verify = %+v, reason %q", run.Verify, run.Reason)
	}
}

func TestTimedOutImplementerRunsVerifyAndReportsFailure(t *testing.T) {
	r := newRig(t)
	r.setLimit(timeoutTestUnit)
	r.setTimeout(10)
	withVerify(t, r, "test -f no-such-file")
	r.plan(RoleImplementer, script("超时验证失败", "edit here/x.txt done", "text 做了一半", "sleep 60000"))

	res := r.wait(r.submit(RoleImplementer, "做超时验证失败"))

	assertStatus(t, res, StatusTimedOut)
	if res.Verify == nil || res.Verify.ExitCode != 1 || res.Verify.Outcome != VerifyFailed {
		t.Fatalf("Verify = %+v, want a failing run", res.Verify)
	}
	if !strings.Contains(res.Reason, "已改 1 个文件、验证失败") {
		t.Errorf("reason = %q, want the file count and failing verify", res.Reason)
	}
}

func TestTimeoutVerifyReasonTellsUnfinishedRefusedAndEnvironmentApart(t *testing.T) {
	r := newRig(t)
	changed := filepath.Join(r.tree.Path, "here", "x.txt")
	if err := os.MkdirAll(filepath.Dir(changed), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(changed, []byte("done"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := r.store.Load(r.id)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		outcome string
		want    string
	}{
		{VerifyUnfinished, "已改 1 个文件、验证没有跑完"},
		{VerifyRefused, "已改 1 个文件、验证命令被命令规则拦下，没有运行"},
		{VerifyEnvironment, "已改 1 个文件、验证遇到环境失败，未能判定"},
	} {
		round := &runner{d: d, req: Request{Role: RoleImplementer}, verify: &VerifyResult{Outcome: tc.outcome}}
		got := round.timeoutVerifyReason("超时")
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s reason = %q, want %q", tc.outcome, got, tc.want)
		}
		if strings.Contains(got, "验证通过") || strings.Contains(got, "验证失败") {
			t.Errorf("%s reason = %q, want neither a pass nor a code failure", tc.outcome, got)
		}
	}
}

func TestRunRecordWithoutGraceReadsAndWritesWithoutGraceFields(t *testing.T) {
	s := newTestStore(t)
	d := testDelegation("dl-a1b2c3")
	if err := s.Create(d); err != nil {
		t.Fatal(err)
	}
	run := testRun(d.ID, 1, RoleImplementer, StatusCompleted)
	if err := s.SaveRun(run); err != nil {
		t.Fatal(err)
	}
	blob, err := os.ReadFile(s.RunPath(d.ID, 1, RoleImplementer))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(blob), "graceCount") || strings.Contains(string(blob), "graceMs") {
		t.Errorf("a round without grace wrote the grace fields: %s", blob)
	}
	loaded, err := s.LoadRun(d.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.GraceCount != 0 || loaded.GraceMs != 0 {
		t.Errorf("an old-shaped record reads with grace %d/%d ms, want zero", loaded.GraceCount, loaded.GraceMs)
	}
}

func TestVerifyDoesNotRunForReviewerTimeoutOrImplementerFailureAndCancel(t *testing.T) {
	t.Run("reviewer timeout", func(t *testing.T) {
		r := newRig(t)
		r.setLimit(timeoutTestUnit)
		r.setTimeout(5)
		withVerify(t, r, "echo verified")
		r.plan(RoleReviewer, script("评审超时验证", "text 看了一半", "sleep 60000"))

		res := r.wait(r.submit(RoleReviewer, "看评审超时验证"))

		assertStatus(t, res, StatusTimedOut)
		if res.Verify != nil {
			t.Errorf("Verify = %+v, want none for a reviewer", *res.Verify)
		}
	})

	t.Run("implementer failure", func(t *testing.T) {
		r := newRig(t)
		withVerify(t, r, "echo verified")
		r.plan(RoleImplementer, script("失败验证", "edit here/x.txt done", "exit 1"))

		res := r.wait(r.submit(RoleImplementer, "做失败验证"))

		assertStatus(t, res, StatusFailed)
		if res.Verify != nil {
			t.Errorf("Verify = %+v, want none for a failed round", *res.Verify)
		}
	})

	t.Run("implementer cancel", func(t *testing.T) {
		r := newRig(t)
		withVerify(t, r, "echo verified")
		r.plan(RoleImplementer, script("取消验证", "edit here/x.txt done", "sleep 60000"))
		tk := r.submit(RoleImplementer, "做取消验证")
		r.waitPrompt(RoleImplementer, 1)

		tk.Release(false, LeaveCause{})
		res := r.wait(tk)

		assertStatus(t, res, StatusCancelled)
		if res.Verify != nil {
			t.Errorf("Verify = %+v, want none for a cancelled round", *res.Verify)
		}
	})
}
