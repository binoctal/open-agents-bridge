package delegation

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func gateRun(n int, role, status string, at time.Time, change func(*Run)) Run {
	end := at
	run := Run{Number: n, Role: role, Status: status, Finished: true, EndedAt: &end}
	if change != nil {
		change(&run)
	}
	return run
}

func verifyExit(code int) func(*Run) {
	return func(r *Run) { r.Verify = &VerifyResult{Command: "go test ./...", ExitCode: code, Output: "ok\nFAIL x"} }
}

func verdict(v string, criteria ...Criterion) func(*Run) {
	return func(r *Run) { r.Verdict = &v; r.Criteria = criteria }
}

func TestGateCountsFailedChecksInARow(t *testing.T) {
	t0 := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	at := func(i int) time.Time { return t0.Add(time.Duration(i) * time.Minute) }
	runs := []Run{
		gateRun(1, RoleImplementer, StatusCompleted, at(1), verifyExit(1)),
		gateRun(2, RoleAcceptor, StatusCompleted, at(2), verdict(VerdictFail, Criterion{ID: "C2", Status: CriterionNotMet})),
	}
	g := gateOf(Delegation{}, runs, 2)
	if g.FailStreak != 2 || g.Blocked {
		t.Fatalf("gate = %+v, want streak 2 not blocked", g)
	}
	if !strings.Contains(g.Failures[1].Summary, "C2") || !strings.Contains(g.Failures[0].Summary, "退出码 1") {
		t.Errorf("failures = %+v", g.Failures)
	}

	// Neither an explore round, a reviewer, a stalled round, an escalating
	// round nor a run without a verify command counts.
	runs = append(runs,
		gateRun(3, RoleImplementer, StatusCompleted, at(3), func(r *Run) { r.Explore = true; verifyExit(1)(r) }),
		gateRun(3, RoleImplementer, StatusCompleted, at(3), func(r *Run) { r.Readback = true; verifyExit(1)(r) }),
		gateRun(4, RoleReviewer, StatusCompleted, at(4), nil),
		gateRun(5, RoleImplementer, StatusStalled, at(5), verifyExit(1)),
		gateRun(6, RoleImplementer, StatusCompleted, at(6), func(r *Run) {
			verifyExit(1)(r)
			r.Escalations = []Escalation{{ID: "Q1", Question: "which?"}}
		}),
		gateRun(7, RoleImplementer, StatusCompleted, at(7), nil),
		gateRun(8, RoleImplementer, StatusCompleted, at(8), func(r *Run) { r.Verify = &VerifyResult{ExitCode: -1, Problem: "timed out"} }),
	)
	if g := gateOf(Delegation{}, runs, 2); g.FailStreak != 2 {
		t.Fatalf("streak = %d, want 2 (nothing else counts)", g.FailStreak)
	}

	runs = append(runs, gateRun(9, RoleImplementer, StatusCompleted, at(9), verifyExit(2)))
	g = gateOf(Delegation{}, runs, 2)
	if g.FailStreak != 3 || !g.Blocked || len(g.Failures) != 2 || g.Failures[1].Run != 9 {
		t.Fatalf("gate = %+v, want blocked at 3 with the last two failures", g)
	}

	// An unlock forgets what came before it.
	d := Delegation{Unlocks: []Unlock{{At: at(9).Add(time.Second), Origin: UnlockOriginUser}}}
	if g := gateOf(d, runs, 2); g.FailStreak != 0 || g.Blocked || g.UnlockedAt == nil {
		t.Fatalf("after unlock gate = %+v", g)
	}

	// A PASS ends the streak.
	runs = append(runs, gateRun(10, RoleAcceptor, StatusCompleted, at(10), verdict(VerdictPass)))
	if g := gateOf(Delegation{}, runs, 2); g.FailStreak != 0 || len(g.Failures) != 0 {
		t.Fatalf("after PASS gate = %+v", g)
	}
}

// Proposal 1: three failed verify runs in a row hold the next implementer
// round until a person unlocks on the web; explore rounds and the other roles
// go on.
func TestReworkGateHoldsTheImplementerUntilUnlocked(t *testing.T) {
	r := newRig(t)
	withVerify(t, r, "test -f no-such-file")
	for i := 0; i < 3; i++ {
		r.plan(RoleImplementer, script("work", "text 做完了"))
		res := r.wait(r.submit(RoleImplementer, "work"))
		if res.Verify == nil || res.Verify.ExitCode == 0 {
			t.Fatalf("round %d verify = %+v, want a failure", i+1, res.Verify)
		}
	}
	_, err := r.m.Submit(Request{DelegationID: r.id, Role: RoleImplementer, Message: asked(RoleImplementer, "again"), RequestID: "held-1"})
	var held *GateError
	if !errors.As(err, &held) || !held.Gate.Blocked || held.Gate.FailStreak != 3 {
		t.Fatalf("Submit = %v, want the rework gate", err)
	}
	res := refusedResult(r.id, RoleImplementer, err)
	if res.Status != StatusNeedsHuman || res.Gate == nil || !strings.Contains(res.Reason, "网页") {
		t.Errorf("refused result = %+v", res)
	}
	snap, err := r.m.Snapshot(r.id)
	if err != nil || snap.Gate == nil || !snap.Gate.Blocked {
		t.Fatalf("snapshot gate = %+v (%v)", snap.Gate, err)
	}

	r.plan(RoleImplementer, script("look", "text 看过了"))
	if res := r.wait(r.submit(RoleImplementer, "look", explore)); res.Status != StatusCompleted {
		t.Errorf("explore round status = %s, want it to run", res.Status)
	}

	if _, err := r.m.Unlock(r.id, "", "session"); !errors.Is(err, ErrUnlockOrigin) {
		t.Fatalf("Unlock by a session = %v, want refused", err)
	}
	g, err := r.m.Unlock(r.id, "换个思路：先修 x", UnlockOriginUser)
	if err != nil || g.Blocked || g.FailStreak != 0 {
		t.Fatalf("Unlock = %+v, %v", g, err)
	}
	if d, _ := r.store.Load(r.id); len(d.Unlocks) != 1 || d.Unlocks[0].Note != "换个思路：先修 x" {
		t.Errorf("unlocks = %+v", d.Unlocks)
	}
	if _, err := r.m.Unlock(r.id, "", UnlockOriginUser); !errors.Is(err, ErrNotBlocked) {
		t.Errorf("second Unlock = %v, want ErrNotBlocked", err)
	}
	r.plan(RoleImplementer, script("work", "text 做完了"))
	if res := r.wait(r.submit(RoleImplementer, "work")); res.Status != StatusCompleted {
		t.Errorf("after unlock status = %s", res.Status)
	}
}

func TestRemoteUnlockOnlyFromAPersonOnTheWeb(t *testing.T) {
	base := RemoteCommand{CorrelationID: "c1", Command: CmdUnlock, DelegationID: "dl-abc123"}
	cases := []struct {
		name string
		src  RemoteSource
		ok   bool
	}{
		{"user", RemoteSource{Origin: UnlockOriginUser}, true},
		{"no origin", RemoteSource{}, false},
		{"steering session", RemoteSource{SessionID: "s", GrantID: "g", Origin: UnlockOriginUser}, false},
	}
	for _, c := range cases {
		cmd := base
		cmd.Source = c.src
		code, _ := cmd.problem()
		if (code == "") != c.ok {
			t.Errorf("%s: problem code %q, want ok=%v", c.name, code, c.ok)
		}
	}
	// The local entry knows no unlock.
	req := EntryRequest{V: EntryVersion, RequestID: "r", Command: CmdUnlock, DelegationID: "dl-abc123"}
	if code, _ := req.problem(); code == "" {
		t.Error("local entry accepted unlock")
	}
	for _, c := range EntryCommands {
		if c == CmdUnlock {
			t.Error("unlock listed among the local commands")
		}
	}
}

func TestEscalationsOf(t *testing.T) {
	answer := "做了一半。\n\n```json\n" + `{"escalations":[{"id":"q1","question":"要不要改公共接口？","options":["A 改","B 不改"," "]},{"question":"  "},{"id":"Q1","question":"第二个"}]}` + "\n```\n"
	got := EscalationsOf(answer)
	want := []Escalation{{ID: "Q1", Question: "要不要改公共接口？", Options: []string{"A 改", "B 不改"}}, {ID: "Q2", Question: "第二个"}}
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if string(a) != string(b) {
		t.Errorf("EscalationsOf = %s, want %s", a, b)
	}
	if got := EscalationsOf("```json\n{\"criteria\":[]}\n```"); got != nil {
		t.Errorf("no escalations = %+v", got)
	}
}

// A completed implementer round carries the test files the delegation touched
// and the questions it escalated.
func TestImplementerResultCarriesTestsTouchedAndEscalations(t *testing.T) {
	r := newRig(t)
	answer := `text 需要你定：\n` + "```json" + `\n{"escalations":[{"id":"Q1","question":"改不改接口？"}]}\n` + "```"
	r.plan(RoleImplementer, script("work", `edit here/a_test.go package a\nfunc TestNew(t *testing.T) { t.Skip() }\n`, answer))
	res := r.wait(r.submit(RoleImplementer, "work"))
	assertStatus(t, res, StatusCompleted)
	if len(res.TestsTouched) != 1 || res.TestsTouched[0].Path != "here/a_test.go" || res.TestsTouched[0].Change != "added" || res.TestsTouched[0].Skips != 1 {
		t.Errorf("TestsTouched = %+v", res.TestsTouched)
	}
	if len(res.Escalations) != 1 || res.Escalations[0].Question != "改不改接口？" {
		t.Errorf("Escalations = %+v", res.Escalations)
	}
	if run := r.run(res.Run); len(run.TestsTouched) != 1 || len(run.Escalations) != 1 {
		t.Errorf("run record = %+v / %+v", run.TestsTouched, run.Escalations)
	}
}
