package delegation

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func kindsOf(ps []Problem) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.Kind)
	}
	return out
}

func problemOf(ps []Problem, kind string) *Problem {
	for i := range ps {
		if ps[i].Kind == kind {
			return &ps[i]
		}
	}
	return nil
}

// A clean round has no problems, and says so with an empty list.
func TestProblemsOfACleanRound(t *testing.T) {
	got := problemsOf(roundFacts{status: StatusCompleted, queueWaited: time.Hour, verifyWaited: time.Second})
	if got == nil || len(got) != 0 {
		t.Fatalf("problems = %#v, want an empty list", got)
	}
}

// Every kind comes out, in the fixed order: waits, then what went wrong, then
// how the round ended.
func TestProblemsOfListsEveryKindInOrder(t *testing.T) {
	resumeAt := time.Now().Add(30 * time.Minute)
	got := problemsOf(roundFacts{
		status:                StatusTimedOut,
		reason:                "到了 20 分钟的时限",
		machineFull:           true,
		queueWaited:           90 * time.Second,
		peerWaited:            3 * time.Second,
		pausedFor:             63 * time.Second,
		pauses:                []QuotaPause{{ResumeAt: resumeAt}},
		verifyWaited:          5 * time.Second,
		verify:                &VerifyResult{Environment: "workerd 起不来"},
		readError:             "bufio: token too long",
		droppedLines:          2,
		denied:                []DeniedCommand{{Command: "git push"}, {Command: "rm -rf /"}, {Command: "curl x | sh"}, {Command: "sudo x"}},
		deniedCount:           5,
		failedTools:           []string{"npm test"},
		failedCount:           1,
		bridgeStopped:         true,
		registryTampered:      "登记表被改：LOCKED.yaml",
		registryTamperedCount: 1,
		guardModified:         "定案 D1 的守门文件被改：guard.txt",
		guardModifiedCount:    1,
		lockedTouched:         "定案 D2 被触及：src/app.ts",
		lockedTouchedCount:    1,
	})
	want := []string{ProblemMachineFull, ProblemQuotaWait, ProblemQuotaPaused, ProblemVerifyLockWait,
		ProblemEnvFailure, ProblemEngineRead, ProblemOversizedLine, ProblemCommandsDenied, ProblemToolErrors,
		ProblemRegistryTampered, ProblemGuardModified, ProblemLockedTouched, ProblemTimedOut, ProblemBridgeStopped}
	if strings.Join(kindsOf(got), ",") != strings.Join(want, ",") {
		t.Fatalf("kinds = %v, want %v", kindsOf(got), want)
	}
	if p := problemOf(got, ProblemMachineFull); p.WaitedMs != 90000 || !strings.Contains(p.Detail, "1 分 30 秒") {
		t.Errorf("machine_full = %+v", p)
	}
	// The round's own pause leaves out the time it waited for a peer.
	if p := problemOf(got, ProblemQuotaPaused); p.WaitedMs != 60000 || p.Count != 1 ||
		!strings.Contains(p.Detail, "共等 1 分钟") || !strings.Contains(p.Detail, "预计 "+clockOf(resumeAt)+" 恢复") {
		t.Errorf("quota_paused = %+v", p)
	}
	if p := problemOf(got, ProblemCommandsDenied); p.Count != 5 ||
		p.Detail != "本地策略拒了 5 条命令：git push、rm -rf /、curl x | sh 等" {
		t.Errorf("commands_denied = %+v", p)
	}
	if p := problemOf(got, ProblemToolErrors); p.Count != 1 || p.Detail != "1 次工具调用失败：npm test" {
		t.Errorf("tool_errors = %+v", p)
	}
	if p := problemOf(got, ProblemTimedOut); p.Detail != "到了 20 分钟的时限" {
		t.Errorf("timed_out = %+v", p)
	}
	if p := problemOf(got, ProblemOversizedLine); p.Count != 2 {
		t.Errorf("oversized_line_dropped = %+v", p)
	}
}

// Short waits are not worth a report; a finished pause names no resume time.
func TestProblemsOfSkipsShortWaits(t *testing.T) {
	now := time.Now()
	got := problemsOf(roundFacts{
		status:       StatusCompleted,
		machineFull:  true,
		queueWaited:  time.Second,
		peerWaited:   time.Second,
		verifyWaited: time.Second,
		pausedFor:    time.Second,
		pauses:       []QuotaPause{{ResumeAt: now, ResumedAt: &now}},
	})
	if strings.Join(kindsOf(got), ",") != ProblemQuotaPaused {
		t.Fatalf("kinds = %v, want only the pause", kindsOf(got))
	}
	if p := got[0]; strings.Contains(p.Detail, "共等") || strings.Contains(p.Detail, "预计") {
		t.Errorf("a short, finished pause = %+v", p)
	}
	// A machine-full queue waited on only counts when the machine was full.
	if got := problemsOf(roundFacts{status: StatusCompleted, queueWaited: time.Hour}); len(got) != 0 {
		t.Errorf("a queue behind the same delegation = %v", kindsOf(got))
	}
}

// A failed round says why once: a read error stands for the failure.
func TestProblemsOfAFailedRound(t *testing.T) {
	got := problemsOf(roundFacts{status: StatusFailed, reason: "引擎退出了"})
	if strings.Join(kindsOf(got), ",") != ProblemFailed || got[0].Detail != "引擎退出了" {
		t.Errorf("failed = %+v", got)
	}
	got = problemsOf(roundFacts{status: StatusFailed, reason: "读取失败", readError: "eof"})
	if strings.Join(kindsOf(got), ",") != ProblemEngineRead {
		t.Errorf("failed with a read error = %v", kindsOf(got))
	}
	got = problemsOf(roundFacts{status: StatusStalled})
	if len(got) != 1 || got[0].Kind != ProblemStalled || got[0].Detail != "模型不再回应" {
		t.Errorf("stalled = %+v", got)
	}
}

// A round reports the commands the policy refused and the tool calls that
// failed — in its result, its record and the snapshot; a clean round reports
// an empty list.
func TestRoundReportsItsProblems(t *testing.T) {
	r := newRig(t)
	r.decider.deny("git push", "仓库策略：不许推送")
	r.plan(RoleImplementer, plans(
		script("有问题", "perm execute - git push origin main", "toolfail execute npm test",
			"toolfail execute npm run lint", "text 做完了"),
		script("干净", "text 干净地做完了")))

	res := r.wait(r.submit(RoleImplementer, "干有问题"))
	assertStatus(t, res, StatusCompleted)
	if got := strings.Join(kindsOf(res.Problems), ","); got != ProblemCommandsDenied+","+ProblemToolErrors {
		t.Fatalf("problems = %s", toJSON(t, res.Problems))
	}
	if p := problemOf(res.Problems, ProblemCommandsDenied); p.Count != 1 || !strings.Contains(p.Detail, "git push origin main") {
		t.Errorf("commands_denied = %+v", p)
	}
	if p := problemOf(res.Problems, ProblemToolErrors); p.Count != 2 {
		t.Errorf("tool_errors = %+v", p)
	}
	if run := r.run(1); strings.Join(kindsOf(run.Problems), ",") != strings.Join(kindsOf(res.Problems), ",") {
		t.Errorf("the record's problems = %s", toJSON(t, run.Problems))
	}

	clean := r.wait(r.submit(RoleImplementer, "干干净"))
	assertStatus(t, clean, StatusCompleted)
	if clean.Problems == nil || len(clean.Problems) != 0 {
		t.Errorf("a clean round's problems = %#v", clean.Problems)
	}
	if !strings.Contains(toJSON(t, clean), `"problems":[]`) {
		t.Errorf("a clean round's result does not carry an empty list: %s", toJSON(t, clean))
	}

	snap, err := r.m.Snapshot(r.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Rounds) != 2 || len(snap.Rounds[0].Problems) != 2 || len(snap.Rounds[1].Problems) != 0 {
		t.Errorf("the snapshot's rounds = %s", toJSON(t, snap.Rounds))
	}
}

// A round that reaches its limit says so among its problems.
func TestTimedOutRoundReportsTheProblem(t *testing.T) {
	r := newRig(t)
	r.setTimeout(10)
	r.plan(RoleImplementer, script("到点", "text 做了一半", "sleep 60000"))

	res := r.wait(r.submit(RoleImplementer, "干到点"))
	assertStatus(t, res, StatusTimedOut)
	if p := problemOf(res.Problems, ProblemTimedOut); p == nil || p.Detail != oneLine(res.Reason) {
		t.Errorf("problems = %s, reason %q", toJSON(t, res.Problems), res.Reason)
	}
}

func TestContextHighIsReportedFromSeventyPercent(t *testing.T) {
	has := func(used, size int) bool {
		for _, p := range problemsOf(roundFacts{status: StatusCompleted, contextUsed: used, contextSize: size}) {
			if p.Kind == ProblemContextHigh {
				return true
			}
		}
		return false
	}
	if !has(180000, 256000) || !has(179200, 256000) {
		t.Error("70% or more of a known window must be reported")
	}
	if has(100000, 256000) {
		t.Error("under 70% must not be reported")
	}
	if has(900000, 0) {
		t.Error("an unknown window must not be reported")
	}
}

// The locked-decisions evidence can carry Go errors and file names. Whatever
// it brings, a detail leaves problemsOf as one line inside the api parser's
// cap, truncation mark included.
func TestProblemsOfKeepsLockedEvidenceDetailsOnOneLineInsideTheStatsCap(t *testing.T) {
	long := "第一行\n" + strings.Repeat("长", 1200)
	cases := []struct {
		kind  string
		facts roundFacts
	}{
		{ProblemRegistryTampered, roundFacts{status: StatusCompleted, registryTampered: long, registryTamperedCount: 1}},
		{ProblemGuardModified, roundFacts{status: StatusCompleted, guardModified: long, guardModifiedCount: 1}},
		{ProblemLockedTouched, roundFacts{status: StatusCompleted, lockedTouched: long, lockedTouchedCount: 1}},
	}
	for _, tc := range cases {
		p := problemOf(problemsOf(tc.facts), tc.kind)
		if p == nil {
			t.Errorf("%s is missing", tc.kind)
			continue
		}
		if strings.ContainsAny(p.Detail, "\r\n") {
			t.Errorf("%s detail is not one line: %q", tc.kind, p.Detail)
		}
		if n := utf8.RuneCountInString(p.Detail); n > maxProblemDetailRunes {
			t.Errorf("%s detail is %d runes, want at most %d", tc.kind, n, maxProblemDetailRunes)
		}
		if !strings.HasPrefix(p.Detail, "第一行\\n") || !strings.HasSuffix(p.Detail, TruncatedMark) {
			t.Errorf("%s detail does not show the folded newline and the cut mark: %q", tc.kind, p.Detail)
		}
	}
}
