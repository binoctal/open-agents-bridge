package delegation

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// glmQuota is the engine's report of the 12-04 experiment (ADR 0008), with
// the reset time of the test.
func glmQuota(reset time.Time) string {
	return "error -32603 Internal error: API Error: Request rejected (429) · [1308][已达到 5 小时的使用上限。您的限额将在 " +
		reset.Format("2006-01-02 15:04:05") + " 重置。][请稍后再试]"
}

// soon is a reset time a second or less away, as the report names it: to
// the second.
// soon is a reset time a little ahead. The engine message carries it to the
// second, so one second ahead could already be past once cut (a start at
// .9s plus the probe): two seconds keeps it ahead.
func soon() time.Time { return time.Now().Add(2 * time.Second) }

// shortQuota makes the waits of a pause those of a test.
func shortQuota(r *rig) {
	swap(r, &QuotaResumeMargin, 300*time.Millisecond)
	swap(r, &quotaUnknownWait, 500*time.Millisecond)
}

// waitPaused ends the test unless the round pauses in time.
func (r *rig) waitPaused(tk *Ticket) Result {
	r.t.Helper()
	select {
	case <-tk.Paused():
		return tk.PausedResult()
	case <-tk.Done():
		r.t.Fatalf("round %d ended as %s instead of pausing: %s", tk.Number(), tk.Result().Status, tk.Result().Reason)
	case <-time.After(testTimeout):
		r.dump("round did not pause")
		r.t.Fatalf("round %d did not pause in %s", tk.Number(), testTimeout)
	}
	return Result{}
}

// A round whose engine runs out of its budget pauses, and goes on in the
// same session with one line once the budget is back: the same round, the
// change made before kept, the pause on its record.
func TestQuotaPauseGoesOnInTheSameSession(t *testing.T) {
	r := newRig(t)
	shortQuota(r)
	r.plan(RoleImplementer, plans(
		script("probe", "text OK"),
		script("额度已恢复", "text 续跑做完了"),
		script("ask", "edit here/one.txt x", glmQuota(soon()))))

	tk := r.submit(RoleImplementer, "ask")
	paused := r.waitPaused(tk)
	assertStatus(t, paused, StatusQuotaPaused)
	if paused.ResetAt == nil || paused.ResumeAt == nil || !paused.ResumeAt.After(*paused.ResetAt) {
		t.Errorf("paused result: reset %v, resume %v; want both, resume after reset", paused.ResetAt, paused.ResumeAt)
	}
	if run := r.run(1); run.Status != StatusQuotaPaused || run.Finished || run.ResumeAt == nil || run.EndedAt != nil {
		t.Errorf("record while paused = %s finished %v resume %v ended %v; want an open paused record",
			run.Status, run.Finished, run.ResumeAt, run.EndedAt)
	}
	// A caller that leaves does not end a paused round.
	tk.Release(false, LeaveCause{})

	res := r.wait(tk)
	assertStatus(t, res, StatusCompleted)
	if res.Run != 1 || res.FinalMessage != "续跑做完了" || res.QuotaPauses != 1 {
		t.Errorf("result = run %d, answer %q, pauses %d; want run 1 finished by the resumed turn after one pause",
			res.Run, res.FinalMessage, res.QuotaPauses)
	}
	if !sameList(res.FilesChanged, "here/one.txt") {
		t.Errorf("filesChanged = %q, want the change made before the pause", res.FilesChanged)
	}
	run := r.run(1)
	if len(run.QuotaPauses) != 1 || run.QuotaPauses[0].ResumedAt == nil || !run.QuotaPauses[0].Known || run.PausedMs <= 0 {
		t.Errorf("record pauses = %+v, pausedMs %d; want one known pause that resumed", run.QuotaPauses, run.PausedMs)
	}
	if run.ResumeAt != nil {
		t.Errorf("a finished round keeps resumeAt %v", run.ResumeAt)
	}

	turns := r.turns(RoleImplementer, false)
	if len(turns) != 2 || turns[1].prompt != QuotaResumeMessage || turns[0].process != turns[1].process {
		t.Fatalf("turns = %+v; want the task, then the resume line in the same process", turns)
	}
	if !hasLine(r.lines(1), "额度恢复，续跑") {
		t.Errorf("the record's lines do not tell of the resume: %q", r.lines(1))
	}
}

// While a round waits for the budget, the delegation takes no other round:
// it would run into the same budget. The refusal names when it goes on.
func TestQuotaPauseRefusesAnotherRound(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, plans(
		script("probe", "text OK"),
		script("ask", glmQuota(time.Now().Add(time.Hour)))))

	tk := r.submit(RoleImplementer, "ask")
	r.waitPaused(tk)

	_, err := r.m.Submit(Request{DelegationID: r.id, Role: RoleImplementer, RequestID: "req-other",
		Message: asked(RoleImplementer, "other")})
	var paused *QuotaPausedError
	if !errors.As(err, &paused) || paused.Run != 1 || !strings.Contains(err.Error(), "cancel --id") {
		t.Fatalf("Submit while paused = %v; want a QuotaPausedError for round 1", err)
	}
	// The same request again is the paused round, not a refusal.
	again, err := r.m.Submit(Request{DelegationID: r.id, Role: RoleImplementer, RequestID: "req-1",
		Message: asked(RoleImplementer, "ask")})
	if err != nil || again.Number() != 1 {
		t.Fatalf("a retry of the paused round = %v, %v; want round 1", again, err)
	}

	if got := r.m.Cancel(r.id); len(got) != 1 || got[0] != 1 {
		t.Errorf("Cancel = %v, want round 1", got)
	}
	res := r.wait(tk)
	assertStatus(t, res, StatusCancelled)
	if run := r.run(1); run.Status != StatusCancelled || !run.Finished || run.ResumeAt != nil {
		t.Errorf("record after the cancel = %s finished %v resume %v", run.Status, run.Finished, run.ResumeAt)
	}
	if got := localSessions(r); len(got) != 0 {
		t.Errorf("sessions left open: %q", got)
	}
}

// Three hits in a row with nothing done in between end the round: the
// commander decides what comes next.
func TestQuotaPauseFailsOnTheThirdHitInARow(t *testing.T) {
	r := newRig(t)
	shortQuota(r)
	r.plan(RoleImplementer, plans(
		script("probe", "text OK"),
		// No reset time named: the round waits quotaUnknownWait.
		script("额度已恢复", "error -32603 Internal error: API Error: Request rejected (429) · usage limit"),
		script("ask", "error -32603 Internal error: API Error: Request rejected (429) · usage limit")))

	res := r.wait(r.submit(RoleImplementer, "ask"))
	assertStatus(t, res, StatusFailed)
	if !strings.Contains(res.Reason, "连续 3 次") || res.QuotaPauses != 2 {
		t.Errorf("result = %q with %d pauses; want the repeated hits named after two pauses", res.Reason, res.QuotaPauses)
	}
	if run := r.run(1); !run.Finished || len(run.QuotaPauses) != 2 || run.QuotaPauses[0].Known {
		t.Errorf("record = finished %v pauses %+v; want two unknown pauses", run.Finished, run.QuotaPauses)
	}
}

// What the model does between hits starts the count again.
func TestQuotaPauseCountsOnlyHitsWithNothingDone(t *testing.T) {
	r := newRig(t)
	shortQuota(r)
	hit := "error -32603 Internal error: API Error: Request rejected (429) · usage limit"
	r.plan(RoleImplementer, plans(
		script("probe", "text OK"),
		script("额度已恢复", "text 又做了一点", hit),
		script("ask", hit)))

	// Each resume says something before the next hit: the round never
	// fails on the count, and ends on its time limit instead of the third
	// hit. A small limit keeps the test short.
	r.setLimit(100 * time.Millisecond)
	tk := r.submit(RoleImplementer, "ask")
	r.waitFor("a fourth pause", func() bool { return len(r.run(1).QuotaPauses) >= 4 })
	r.m.Cancel(r.id)
	res := r.wait(tk)
	if res.Status == StatusFailed && strings.Contains(res.Reason, "连续 3 次") {
		t.Fatalf("the round failed on the count although the model did something between hits: %q", res.Reason)
	}
}

// A bridge that stops while a round waits leaves it paused; the next bridge
// queues it again and goes on, on a new session, with the task again.
func TestQuotaPauseOutlivesARestart(t *testing.T) {
	r := newRig(t)
	shortQuota(r)
	r.plan(RoleImplementer, plans(
		script("probe", "text OK"),
		script("上一个会话因", "text 重启后做完了"),
		script("ask", "edit here/one.txt x", glmQuota(time.Now().Add(time.Hour)))))

	tk := r.submit(RoleImplementer, "ask")
	r.waitPaused(tk)
	r.m.Stop()
	run := r.run(1)
	if run.Status != StatusQuotaPaused || run.Finished {
		t.Fatalf("record after the stop = %s finished %v; want it still paused", run.Status, run.Finished)
	}
	// The budget is back sooner than the engine said.
	soon := time.Now().Add(300 * time.Millisecond)
	run.ResumeAt = &soon
	if err := r.store.SaveRun(run); err != nil {
		t.Fatal(err)
	}

	m, err := NewManager(Options{
		Store: r.store, Sessions: r.sessions, Engines: registryOf(r.eng), PullConfig: r.pull,
		ProcessEnv: r.processEnv(), Decide: r.decider, Hooks: r.hooks,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.m = m
	r.sessions.SetOutputCallback(m.HandleSessionMessage)
	if err := m.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cur := m.Current(r.id)
	if cur == nil || cur.Number() != 1 {
		t.Fatalf("Current after the restart = %v, want round 1", cur)
	}
	res := r.wait(cur)
	assertStatus(t, res, StatusCompleted)
	if res.Run != 1 || res.FinalMessage != "重启后做完了" {
		t.Errorf("result = run %d %q; want round 1 finished on the new session", res.Run, res.FinalMessage)
	}
	prompts := r.prompts(RoleImplementer)
	last := prompts[len(prompts)-1]
	if !strings.HasPrefix(last, QuotaRestartNote) || !strings.Contains(last, "ask") {
		t.Errorf("the prompt after the restart = %q; want the note and the task", last)
	}
	if run := r.run(1); !run.Finished || len(run.QuotaPauses) != 1 || run.QuotaPauses[0].ResumedAt == nil {
		t.Errorf("record = finished %v pauses %+v; want the pause resumed", run.Finished, run.QuotaPauses)
	}
}

// `start` answers at the pause with the paused result, and `wait` follows
// the round to its end.
func TestEntryAnswersAPauseAndWaitFollowsIt(t *testing.T) {
	er := newEntryRig(t)
	shortQuota(er.rig)
	reset := time.Now().Add(2 * time.Second)
	er.plan(RoleImplementer, plans(
		script("probe", "text OK"),
		script("额度已恢复", "sleep 300", "final 续跑做完了"),
		script("ask", glmQuota(reset))))

	got := begin(t, er.entry, startRequest("req-ask", er.id, "ask")).waitAnswer(t, "the start")
	var head struct {
		Status   string     `json:"status"`
		Run      int        `json:"run"`
		ResetAt  *time.Time `json:"resetAt"`
		ResumeAt *time.Time `json:"resumeAt"`
	}
	decode(t, got.blob, &head)
	if head.Status != StatusQuotaPaused || head.Run != 1 || head.ResetAt == nil || head.ResumeAt == nil {
		t.Fatalf("start answered %s", got.blob)
	}

	waited := begin(t, er.entry, request(CmdWait, "req-wait", er.id)).waitAnswer(t, "the wait")
	var end struct {
		Status       string `json:"status"`
		Run          int    `json:"run"`
		FinalMessage string `json:"finalMessage"`
		QuotaPauses  int    `json:"quotaPauses"`
	}
	decode(t, waited.blob, &end)
	if end.Status != StatusCompleted || end.Run != 1 || end.FinalMessage != "续跑做完了" || end.QuotaPauses != 1 {
		t.Fatalf("wait answered %s", waited.blob)
	}

	// With no round under way, wait answers the last one at once.
	again := begin(t, er.entry, request(CmdWait, "req-wait-2", er.id)).waitAnswer(t, "the second wait")
	decode(t, again.blob, &end)
	if end.Status != StatusCompleted || end.Run != 1 {
		t.Fatalf("a wait with nothing running answered %s", again.blob)
	}
}

func TestClientEndsWithFourOnAPause(t *testing.T) {
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	blob, _ := json.Marshal(map[string]any{"status": StatusQuotaPaused, "resumeAt": at})
	cc := &clientOf{}
	cc.Client = &Client{Out: &cc.out, Err: &cc.errs}
	err := cc.finish(Call{Command: CmdStart}, blob, &cc.out, io.Discard, func(code int, format string, args ...any) error {
		return &ExitError{Code: code, Message: format}
	})
	e := exitOf(t, err)
	if e.Code != ExitQuotaPaused || !strings.Contains(e.Message, clockOf(at)) || !strings.Contains(e.Message, "wait --id") {
		t.Fatalf("the command ended with %d %q", e.Code, e.Message)
	}
}
