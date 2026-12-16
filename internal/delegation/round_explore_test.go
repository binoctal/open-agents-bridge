package delegation

import (
	"errors"
	"strings"
	"testing"
)

func explore(req *Request) { req.Explore = true }

// ADR 0005「调研轮」: the implementer runs read-only, the prompt says it is an
// explore round, and the result and the record are marked as one.
func TestExploreRoundRunsReadOnlyAndIsMarked(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, script("look", "perm read - src/a.ts", "text 看过了"))
	res := r.wait(r.submit(RoleImplementer, "look", explore))
	assertStatus(t, res, StatusCompleted)
	if !res.Explore {
		t.Error("Result.Explore = false, want the explore round marked")
	}
	if run := r.run(res.Run); !run.Explore {
		t.Error("Run.Explore = false, want the record marked")
	}
	asks := r.decider.asks()
	if len(asks) == 0 {
		t.Fatal("the policy was never asked")
	}
	for _, a := range asks {
		if a.preset != PresetReadonly {
			t.Errorf("asked under %q, want %q", a.preset, PresetReadonly)
		}
	}
	prompts := r.prompts(RoleImplementer)
	last := prompts[len(prompts)-1]
	if !strings.Contains(last, ExploreNote) || !strings.Contains(last, "look") {
		t.Errorf("prompt = %q, want the explore note before the message", last)
	}
}

// An explore round that changed the workspace failed, whatever it said.
func TestExploreRoundThatChangesTheWorkspaceFails(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, script("look", "edit here/x.txt changed", "text 看过了"))
	res := r.wait(r.submit(RoleImplementer, "look", explore))
	assertStatus(t, res, StatusFailed)
	if !strings.Contains(res.Reason, "调研轮改动了工作区") {
		t.Errorf("Reason = %q, want it to say the workspace changed", res.Reason)
	}
}

// Work left uncommitted by an earlier round is not held against the explore
// round: only what changed during it counts.
func TestExploreRoundToleratesEarlierUncommittedWork(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, plans(
		script("work", "edit here/x.txt done", "text 做完了"),
		script("look", "text 看过了")))
	r.wait(r.submit(RoleImplementer, "work"))
	res := r.wait(r.submit(RoleImplementer, "look", explore))
	assertStatus(t, res, StatusCompleted)
}

// The explore round runs on a session of its own: the implementer's kept
// session survives it and is continued by the round after.
func TestExploreRoundLeavesTheKeptImplementerSession(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, plans(
		script("one", "text 一"),
		script("look", "text 看过了"),
		script("two", "text 二")))
	r.wait(r.submit(RoleImplementer, "one"))
	kept := localSessions(r)
	if len(kept) != 1 {
		t.Fatalf("sessions open after round 1: %q, want one", kept)
	}
	look := r.wait(r.submit(RoleImplementer, "look", explore))
	assertStatus(t, look, StatusCompleted)
	if look.Session != "fresh" {
		t.Errorf("explore Session = %q, want fresh", look.Session)
	}
	if got := localSessions(r); len(got) != 1 || got[0] != kept[0] {
		t.Errorf("sessions open after the explore round: %q, want only %q", got, kept[0])
	}
	two := r.wait(r.submit(RoleImplementer, "two"))
	assertStatus(t, two, StatusCompleted)
	if two.Session != "continued" {
		t.Errorf("round after explore Session = %q, want continued", two.Session)
	}
}

// An explore round keeps at most two questions for the commander and says
// how many were dropped.
func TestExploreRoundKeepsAtMostTwoEscalations(t *testing.T) {
	r := newRig(t)
	answer := `text 报告\n` + "```json" + `\n{"escalations":[{"question":"第一问"},{"question":"第二问"},{"question":"第三问"},{"question":"第四问"}]}\n` + "```"
	r.plan(RoleImplementer, script("look", answer))
	res := r.wait(r.submit(RoleImplementer, "look", explore))
	assertStatus(t, res, StatusCompleted)
	if len(res.Escalations) != 2 || res.Escalations[0].Question != "第一问" || res.Escalations[1].Question != "第二问" {
		t.Errorf("Escalations = %+v, want only the first two", res.Escalations)
	}
	if !strings.Contains(res.EscalationNote, "丢弃了 2 条") {
		t.Errorf("EscalationNote = %q, want it to say two were dropped", res.EscalationNote)
	}
	if run := r.run(res.Run); run.EscalationNote != res.EscalationNote || len(run.Escalations) != len(res.Escalations) {
		t.Errorf("record = %+v / %q, want the result's escalations and note", run.Escalations, run.EscalationNote)
	}
}

func TestExploreIsForTheImplementerOnly(t *testing.T) {
	for _, role := range []string{RoleReviewer, RoleAcceptor} {
		req := Request{DelegationID: "dl-abc123", Role: role, Message: "m", RequestID: "x", Explore: true}
		if err := req.problem(); !errors.Is(err, ErrExploreRole) {
			t.Errorf("%s: problem() = %v, want ErrExploreRole", role, err)
		}
		er := EntryRequest{V: EntryVersion, RequestID: "x", Command: CmdSend, DelegationID: "dl-abc123", Role: role, Message: "m", Explore: true}
		if code, _ := er.problem(); code != ErrCodeBadRequest {
			t.Errorf("%s: entry problem code = %q, want %q", role, code, ErrCodeBadRequest)
		}
	}
}
