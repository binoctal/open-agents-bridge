package delegation

import (
	"strings"
	"testing"
	"time"
)

// One implementer's round from end to end: the first-use check on a session
// of its own that gets nothing but "只回复 OK", then the task on a session of
// its own, with a result for the caller and a record on this machine.
func TestRoundImplementerRunsProbeThenTask(t *testing.T) {
	r := newRig(t)
	r.proc(RoleImplementer, "auth=api_key")
	r.plan(RoleImplementer, script("task-one",
		"tool read src/a.ts",
		"text 做完了：登录加上了",
		"usage 120 900"))
	res := r.wait(r.submit(RoleImplementer, "task-one"))

	assertStatus(t, res, StatusCompleted)
	if res.Run != 1 || res.Role != RoleImplementer || res.DelegationID != r.id {
		t.Fatalf("result names the wrong round: %+v", res)
	}
	if res.Session != "fresh" {
		t.Errorf("Session = %q, want fresh", res.Session)
	}
	if res.Model == nil || *res.Model != "glm-x" {
		t.Errorf("Model = %v, want the configured glm-x", res.Model)
	}
	if res.AuthKind == nil || *res.AuthKind != "api_key" {
		t.Errorf("AuthKind = %v, want the kind the session reported", res.AuthKind)
	}
	if res.FinalMessage != "做完了：登录加上了" || res.FinalMessageTruncated {
		t.Errorf("FinalMessage = %q", res.FinalMessage)
	}
	// usage_update.used is context occupancy, never output tokens.
	if res.Usage == nil || res.Usage.ContextUsed != 120 || res.Usage.ContextSize != 900 || res.Usage.OutputTokens == 120 {
		t.Errorf("Usage = %+v", res.Usage)
	}
	if res.Verdict != nil {
		t.Errorf("an implementer's round has no verdict, got %v", *res.Verdict)
	}
	if res.Record != r.store.RunPath(r.id, 1, RoleImplementer) {
		t.Errorf("Record = %q", res.Record)
	}
	if res.ElapsedMs <= 0 {
		t.Errorf("ElapsedMs = %d", res.ElapsedMs)
	}

	// Two processes: the probe and the task. The probe got the check text
	// and nothing of the task; the task session never saw the check.
	if got := r.count(RoleImplementer); got != 2 {
		r.dump("process count")
		t.Fatalf("the implementer started %d processes, want 2 (probe and task)", got)
	}
	if got := r.prompts(RoleImplementer); len(got) != 1 || got[0] != "任务："+asked(RoleImplementer, "task-one") {
		t.Errorf("task prompts = %q", got)
	}
	// The two turns — the check and the task — ran on two processes.
	all := r.turns(RoleImplementer, true)
	if len(all) != 2 || all[0].process == all[1].process {
		t.Fatalf("turns = %+v", all)
	}
	var taskProcess int
	for _, s := range all {
		if s.prompt != probePrompt {
			taskProcess = s.process
		}
	}
	if taskProcess == 0 {
		t.Fatalf("no task turn among %+v", all)
	}

	// The prompt file holds the template with the message in it.
	if got := r.promptFile(1, RoleImplementer); got != "任务："+asked(RoleImplementer, "task-one") {
		t.Errorf("prompt file = %q", got)
	}

	run := r.run(1)
	if !run.Finished || run.Status != StatusCompleted || run.Session != "fresh" || run.Model != "glm-x" ||
		run.ConfiguredModel != "glm-x" || run.RequestID != "req-1" || run.LimitMs != 30*200 {
		t.Errorf("record = %+v", run)
	}
	if run.StartedAt == nil || run.EndedAt == nil || run.EndedAt.Before(*run.StartedAt) {
		t.Errorf("record times = %v … %v", run.StartedAt, run.EndedAt)
	}
	if len(run.FilesChanged) != 0 || run.FilesChanged == nil || len(run.CommandsDenied) != 0 || run.CommandsDenied == nil {
		t.Errorf("record lists = %v %v", run.FilesChanged, run.CommandsDenied)
	}
	if answer, err := r.store.ReadFinal(r.id, 1); err != nil || answer != "做完了：登录加上了" {
		t.Errorf("final file = %q, %v", answer, err)
	}

	// The lines the record keeps run from the head to the foot, and name the
	// probe and the tool call.
	lines := r.lines(1)
	for _, want := range []string{"委托 " + r.id, "探活", "读", "src/a.ts", "第 1 轮结束：完成"} {
		if !anyLineHas(lines, want) {
			t.Errorf("no line with %q in %q", want, lines)
		}
	}

	// The task session stays for the next round; the probe's is closed.
	procs := r.logs(RoleImplementer)
	if len(procs) != 2 {
		t.Fatalf("%d processes, want 2", len(procs))
	}
	for _, p := range procs {
		closed := find(p.events, "close") != nil
		if p.n == taskProcess && closed {
			t.Error("the task session was closed, want it kept for the next round")
		}
		if p.n != taskProcess && !closed {
			t.Error("the probe session was left open")
		}
	}
	if got := localSessions(r); len(got) != 1 {
		t.Errorf("%d sessions are still open (%q), want the task session alone", len(got), got)
	}
}

func anyLineHas(lines []string, part string) bool {
	for _, line := range lines {
		if strings.Contains(line, part) {
			return true
		}
	}
	return false
}

// localSessions lists the sessions of the machine that are still open.
func localSessions(r *rig) []string {
	var out []string
	for _, s := range r.sessions.List() {
		out = append(out, s.ID)
	}
	return out
}

// A role with a time limit of its own runs by it rather than by the settings'
// single one.
func TestRoundUsesRoleTimeout(t *testing.T) {
	r := newRig(t)
	cfg := r.copyConfig()
	roles := make(map[string]RoleConfig, len(cfg.Settings.Roles))
	for role, row := range cfg.Settings.Roles {
		roles[role] = row
	}
	row := roles[RoleReviewer]
	row.TimeoutMinutes = 20
	roles[RoleReviewer] = row
	cfg.Settings.Roles = roles
	cfg.Settings.TimeoutMinutes = 30
	r.setConfig(cfg)
	r.plan(RoleReviewer, script("评审", "text 看完了"))

	res := r.wait(r.submit(RoleReviewer, "评审"))
	assertStatus(t, res, StatusCompleted)
	limit := 20 * 200 * time.Millisecond
	if run := r.run(1); run.LimitMs != limit.Milliseconds() {
		t.Fatalf("record LimitMs = %d, want the role's %d", run.LimitMs, limit.Milliseconds())
	}
	if bodies := rrBodies(r.lines(1)); len(bodies) == 0 || bodies[0] != HeadLine(r.id, 1, RoleReviewer, "opus", limit) {
		t.Fatalf("the round does not open with the role's limit:\n%s", strings.Join(bodies, "\n"))
	}
}
