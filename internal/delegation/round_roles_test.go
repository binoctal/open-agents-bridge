package delegation

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// What a round binds: the engine profile, the model, the permission mode, the
// session it continues or opens, the first-use check, the read-back of the
// model, and the identity the session reports for itself.

// Spec「三类角色各按委托配置绑定」: the reviewer and the acceptor each use a
// profile of their own, run their own model, and sit in the permission mode of
// their role.
func TestRoundRolesRunAsTheirOwnProfileAndModel(t *testing.T) {
	r := newRig(t)
	want := map[string]struct{ model, mode, preset string }{
		RoleImplementer: {"glm-x", "default", PresetStandard},
		RoleReviewer:    {"opus", "default", PresetReadonly},
		RoleAcceptor:    {"sonnet", "default", PresetReadonly},
	}
	for _, role := range DelegatedRoles {
		r.plan(role, plans(
			script("probe", "text OK"),
			script("ask", "perm read - src/a.ts", "text 好的")))
	}
	for _, role := range DelegatedRoles {
		res := r.wait(r.submit(role, "ask"))
		assertStatus(t, res, StatusCompleted)
		w := want[role]
		if res.Model == nil || *res.Model != w.model {
			t.Errorf("%s: Model = %v, want %s", role, res.Model, w.model)
		}
		procs := r.logs(role)
		if len(procs) != 2 {
			r.dump(role)
			t.Fatalf("%s started %d processes, want the check's and the task's", role, len(procs))
		}
		configDir := r.eng.ConfigDirFor(r.store.Dir(r.id), role)
		for _, p := range procs {
			if p.env[fakeConfigDir] != configDir {
				t.Errorf("%s: process %d ran with %s=%q, want %q", role, p.n, fakeConfigDir, p.env[fakeConfigDir], configDir)
			}
			if p.env[fakeModel] != w.model {
				t.Errorf("%s: process %d ran with the model %q, want %q", role, p.n, p.env[fakeModel], w.model)
			}
			// The reviewer's profile carries a token and no key; the other two
			// carry a key and no token.
			_, key := p.env[fakeAPIKey]
			_, token := p.env[fakeAuthToken]
			if key != (role != RoleReviewer) || token != (role == RoleReviewer) {
				t.Errorf("%s: process %d ran with key=%v token=%v", role, p.n, key, token)
			}
			if ev := find(p.events, "set_mode"); ev == nil || ev.Mode != w.mode {
				t.Errorf("%s: process %d was put in mode %v, want %q", role, p.n, ev, w.mode)
			}
		}
		// The directory of the role holds what the role says: it is the
		// role's alone.
		if info, err := os.Stat(configDir); err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s: mode of %s = %v, %v", role, configDir, info, err)
		}
		if !anyLineHas(r.lines(res.Run), ProbeLine(role, w.model, true)) {
			t.Errorf("%s: no line %q in %q", role, ProbeLine(role, w.model, true), r.lines(res.Run))
		}
	}

	// Every permission request went to the local policy under the preset of
	// the role and with the workspace of the delegation.
	asked := r.decider.asks()
	if len(asked) != len(DelegatedRoles) {
		t.Fatalf("the policy saw %d requests, want %d", len(asked), len(DelegatedRoles))
	}
	for i, role := range DelegatedRoles {
		if asked[i].preset != want[role].preset || asked[i].req.Kind != "read" {
			t.Errorf("%s: the policy was asked %+v under %q", role, asked[i].req.ToolInput, asked[i].preset)
		}
	}
	if ws, _ := r.decider.lastContext(); ws != r.tree.Path {
		t.Errorf("the policy was asked about %q, want the workspace %q", ws, r.tree.Path)
	}
}

// Spec「评审者每一轮都是新会话」: a reviewer and an acceptor never continue a
// session, whatever the caller asks.
func TestRoundReviewerAndAcceptorStartAFreshSessionEveryRound(t *testing.T) {
	r := newRig(t)
	for _, role := range []string{RoleReviewer, RoleAcceptor} {
		r.plan(role, plans(script("probe", "text OK"), script("one", "text 一"), script("two", "text 二")))
		for _, text := range []string{"one", "two"} {
			res := r.wait(r.submit(role, text))
			assertStatus(t, res, StatusCompleted)
			if res.Session != "fresh" {
				t.Errorf("%s: Session = %q, want fresh", role, res.Session)
			}
		}
		procs := r.logs(role)
		if len(procs) != 3 {
			t.Fatalf("%s started %d processes, want the check's and one per round", role, len(procs))
		}
		for _, p := range procs {
			if find(p.events, "close") == nil {
				t.Errorf("%s: process %d was left open", role, p.n)
			}
		}
		turns := r.turns(role, false)
		if len(turns) != 2 || turns[0].process == turns[1].process {
			t.Errorf("%s: turns = %+v, want two on two processes", role, turns)
		}
	}
	if got := localSessions(r); len(got) != 0 {
		t.Errorf("sessions left open: %q", got)
	}
}

// Spec「返工续用上一次的执行者会话」.
func TestRoundImplementerContinuesTheSessionOfTheLastRound(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, plans(
		script("one", "usage 120 900", "text 一"),
		script("two", "usage 200 1500", "text 二")))
	one := r.wait(r.submit(RoleImplementer, "one"))
	two := r.wait(r.submit(RoleImplementer, "two"))
	assertStatus(t, one, StatusCompleted)
	assertStatus(t, two, StatusCompleted)
	if one.Session != "fresh" || two.Session != "continued" {
		t.Errorf("sessions = %q then %q, want fresh then continued", one.Session, two.Session)
	}
	// Two processes: the check's and the one the two rounds share.
	if got := r.count(RoleImplementer); got != 2 {
		t.Fatalf("the implementer started %d processes, want 2", got)
	}
	turns := r.turns(RoleImplementer, false)
	if len(turns) != 2 || turns[0].process != turns[1].process {
		t.Errorf("turns = %+v, want two on one process", turns)
	}
	if run := r.run(2); run.Session != "continued" {
		t.Errorf("the record of round 2 says %q", run.Session)
	}
	// The counters count over the life of a session: the second round reports
	// what it added (two equal prompts: equal input, not the doubled total),
	// and the occupancy and size of the context as they stand.
	if one.Usage == nil || two.Usage == nil || one.Usage.ContextUsed != 120 ||
		two.Usage.ContextUsed != 200 || two.Usage.ContextSize != 1500 ||
		one.Usage.InputTokens == 0 || two.Usage.InputTokens != one.Usage.InputTokens {
		t.Errorf("usage = %+v then %+v", one.Usage, two.Usage)
	}
}

// Spec「要求新开执行者会话」: --fresh closes the session of the last round
// before the new one starts.
func TestRoundFreshImplementerGetsANewSessionAndTheOldOneCloses(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, plans(script("one", "text 一"), script("two", "text 二")))
	r.wait(r.submit(RoleImplementer, "one"))
	two := r.wait(r.submit(RoleImplementer, "two", fresh))
	assertStatus(t, two, StatusCompleted)
	if two.Session != "fresh" {
		t.Errorf("Session = %q, want fresh", two.Session)
	}
	if got := r.count(RoleImplementer); got != 3 {
		t.Fatalf("the implementer started %d processes, want the check's and one per round", got)
	}
	turns := r.turns(RoleImplementer, false)
	if len(turns) != 2 || turns[0].process == turns[1].process {
		r.dump(RoleImplementer)
		t.Fatalf("turns = %+v, want two on two processes", turns)
	}
	procs := r.processes(RoleImplementer, turns[0].process, turns[1].process)
	old, next := procs[0], procs[1]
	closed, started := find(old.events, "close"), find(next.events, "start")
	if closed == nil || started == nil || closed.At > started.At {
		t.Errorf("the session of round 1 was closed at %v; the session of round 2 started at %v", closed, started)
	}
	// The session of round 2 stays open for the next round; every other
	// session is closed.
	for _, p := range r.logs(RoleImplementer) {
		open := find(p.events, "close") == nil
		if open != (p.n == turns[1].process) {
			t.Errorf("process %d open = %v", p.n, open)
		}
	}
	if got := localSessions(r); len(got) != 1 {
		t.Errorf("sessions open: %q, want the one round 2 keeps", got)
	}
}

// Spec「执行者会话已不在时重新开一个」.
func TestRoundImplementerOpensANewSessionWhenTheOldOneIsGone(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, plans(script("one", "text 一"), script("two", "text 二")))
	r.wait(r.submit(RoleImplementer, "one"))
	// The session of the first round goes away on its own.
	ids := localSessions(r)
	if len(ids) != 1 {
		t.Fatalf("%d sessions open (%q), want the one of round 1", len(ids), ids)
	}
	r.sessions.Stop(ids[0])
	two := r.wait(r.submit(RoleImplementer, "two"))
	assertStatus(t, two, StatusCompleted)
	if two.Session != "fresh" {
		t.Errorf("Session = %q, want fresh: the session of round 1 is gone", two.Session)
	}
	if got := r.count(RoleImplementer); got != 3 {
		t.Errorf("the implementer started %d processes, want 3", got)
	}
}

// Spec: a machine keeps as many implementer sessions as it runs rounds at
// once (ADR 0012). With room for one, a round of another delegation takes its
// place, and the delegation that lost it opens a new one.
func TestRoundOfAnotherDelegationClosesTheRetainedSession(t *testing.T) {
	r := newRig(t, func(_ *rig, o *Options) { o.MaxConcurrentRounds = 1 })
	r.plan(RoleImplementer, plans(
		script("one", "edit here/one.txt x", "text 一"),
		script("two", "edit here/two.txt x", "text 二")))
	one := r.wait(r.submit(RoleImplementer, "one"))
	other := r.delegation("other")
	otherTree, err := r.store.Load(other)
	if err != nil {
		t.Fatal(err)
	}
	two := r.wait(r.submit(RoleImplementer, "two", to(other)))
	// The first delegation asks again: it gave its session up, so it takes a
	// new one.
	three := r.wait(r.submit(RoleImplementer, "one"))
	for _, res := range []Result{one, two, three} {
		assertStatus(t, res, StatusCompleted)
		if res.Session != "fresh" {
			t.Errorf("round %d: Session = %q, want fresh", res.Run, res.Session)
		}
	}
	if two.DelegationID != other || two.Run != 1 || two.Record != r.store.RunPath(other, 1, RoleImplementer) {
		t.Errorf("the other delegation's round ran as %+v", two)
	}
	if three.Run != 2 || three.DelegationID != r.id {
		t.Errorf("the third round ran as %+v", three)
	}

	// Each round worked in the workspace of its own delegation.
	mine, theirs := filepath.Join(r.tree.Path, "here"), filepath.Join(otherTree.Workspace, "here")
	if !fileExists(filepath.Join(mine, "one.txt")) || !fileExists(filepath.Join(theirs, "two.txt")) {
		t.Error("a round did not leave its change in the workspace of its delegation")
	}
	if fileExists(filepath.Join(mine, "two.txt")) || fileExists(filepath.Join(theirs, "one.txt")) {
		t.Error("a round worked in the workspace of another delegation")
	}
	if !sameList(one.FilesChanged, "here/one.txt") || !sameList(two.FilesChanged, "here/two.txt") {
		t.Errorf("changed files = %q and %q", one.FilesChanged, two.FilesChanged)
	}

	// Four processes — round 1's, the check's, the other delegation's, the
	// third round's — and the role was proved once: its configuration did not
	// change.
	turns := r.turns(RoleImplementer, true)
	if len(turns) != 4 || turns[0].prompt != probePrompt {
		r.dump(RoleImplementer)
		t.Fatalf("turns = %+v, want the check's and three tasks'", turns)
	}
	if got := r.count(RoleImplementer); got != 4 {
		t.Fatalf("the implementer started %d processes, want 4", got)
	}
	// The session of round 1 and that of the other delegation were each
	// closed once another delegation kept its own.
	procs := r.processes(RoleImplementer, turns[1].process, turns[2].process, turns[3].process)
	for _, p := range procs[:2] {
		if find(p.events, "close") == nil {
			t.Errorf("process %d was never closed", p.n)
		}
	}
	if got := localSessions(r); len(got) != 1 {
		t.Errorf("sessions open: %q, want the one the third round keeps", got)
	}
}

// Spec「每类角色首次使用时探活并回读模型」: one check per role and
// configuration, before the first task and never between two rounds.
func TestRoundFirstUseIsProvedOncePerRoleAndConfiguration(t *testing.T) {
	r := newRig(t)
	r.plan(RoleReviewer, plans(script("probe", "text OK"), script("one", "text 一"), script("two", "text 二")))
	r.wait(r.submit(RoleReviewer, "one"))
	r.wait(r.submit(RoleReviewer, "two"))
	if got := r.count(RoleReviewer); got != 3 {
		t.Fatalf("the reviewer started %d processes, want the check's and one per round", got)
	}
	var checks int
	for _, s := range r.turns(RoleReviewer, true) {
		if s.prompt == probePrompt {
			checks++
		}
	}
	if checks != 1 {
		t.Errorf("the role was proved %d times, want once", checks)
	}
	// The record of the first round names the check; the second does not.
	if !anyLineHas(r.lines(1), ProbeLine(RoleReviewer, "opus", true)) {
		t.Errorf("no line of the check in %q", r.lines(1))
	}
	for _, line := range r.lines(2) {
		if strings.Contains(line, EventProbe) {
			t.Errorf("round 2 recorded a check: %q", line)
		}
	}
	// The check got its text and nothing of the tasks.
	if got := r.prompts(RoleReviewer); !sameList(got, "评审："+asked(RoleReviewer, "one"), "评审："+asked(RoleReviewer, "two")) {
		t.Errorf("task prompts = %q", got)
	}
}

// The check's session is closed as soon as the check is over: the task then
// has the machine's one running round to itself.
func TestRoundClosesTheCheckSessionBeforeTheTaskBegins(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, plans(script("probe", "text OK"), script("task", "sleep 500", "text 做完了")))
	tk := r.submit(RoleImplementer, "task")
	r.waitPrompt(RoleImplementer, 1)
	if got := localSessions(r); len(got) != 1 {
		t.Errorf("sessions open while the task runs: %q, want the task's alone", got)
	}
	procs := r.processes(RoleImplementer, 1, 2)
	closed, asked := find(procs[1].events, "close"), find(procs[0].events, "prompt")
	if closed == nil || asked == nil || closed.At > asked.At {
		t.Errorf("the check's session was closed at %v; the task was sent at %v", closed, asked)
	}
	assertStatus(t, r.wait(tk), StatusCompleted)
}

// Spec「改了配置会重新探活」 and「改完即生效」 on this machine: a card saved
// in the cloud is the one the next round runs on.
func TestRoundChangedConfigProvesTheRoleAgain(t *testing.T) {
	r := newRig(t)
	r.plan(RoleReviewer, plans(script("probe", "text OK"), script("one", "text 一"), script("two", "text 二")))
	r.wait(r.submit(RoleReviewer, "one"))

	// The model of the role changes in the cloud; the engine of the role
	// reports the new one.
	r.setRoleModel(RoleReviewer, "sonnet-2")
	r.proc(RoleReviewer, "model=sonnet-2")
	two := r.wait(r.submit(RoleReviewer, "two"))
	assertStatus(t, two, StatusCompleted)
	if two.Model == nil || *two.Model != "sonnet-2" {
		t.Errorf("Model = %v, want sonnet-2", two.Model)
	}
	// A reviewer opens a session for every round: the check's and the
	// round's, twice.
	if got := r.count(RoleReviewer); got != 4 {
		t.Fatalf("the reviewer started %d processes, want two checks' and two rounds'", got)
	}
	var checks int
	for _, s := range r.turns(RoleReviewer, true) {
		if s.prompt == probePrompt {
			checks++
		}
	}
	if checks != 2 {
		t.Errorf("the role was proved %d times, want twice", checks)
	}
	if !anyLineHas(r.lines(2), ProbeLine(RoleReviewer, "sonnet-2", true)) {
		t.Errorf("no line of the second check in %q", r.lines(2))
	}
	// Each round ran on the model the card held when the round began. The
	// card is read at the start of every round and kept nowhere, so the
	// change reaches the next round and nothing before it.
	want := map[int]string{1: "opus", 2: "opus", 3: "sonnet-2", 4: "sonnet-2"}
	for _, p := range r.logs(RoleReviewer) {
		if p.env[fakeModel] != want[p.n] {
			t.Errorf("process %d ran with the model %q, want %q", p.n, p.env[fakeModel], want[p.n])
		}
	}
}

// Spec「探活失败时拒绝」: the role, the model and what went wrong are in the
// refusal; the task is never sent.
func TestRoundRefusesWhenTheFirstUseCheckFails(t *testing.T) {
	cases := []struct {
		name, check, want string
		prepare           func(r *rig)
	}{
		{"the model refuses", script("probe", "refuse"), "拒绝", nil},
		{"the platform answers with an error", script("probe", "error -32000 upstream is down"), "upstream is down", nil},
		{"the model never answers", script("probe", "sleep 60000"), "内没有结束", func(r *rig) {
			swap(r, &ProbeTimeout, 1200*time.Millisecond)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			if c.prepare != nil {
				c.prepare(r)
			}
			r.plan(RoleReviewer, plans(c.check, script("ask", "text 好的")))
			res := r.wait(r.submit(RoleReviewer, "ask"))
			assertStatus(t, res, StatusRefused)
			for _, want := range []string{RoleName(RoleReviewer), "opus", c.want} {
				if !strings.Contains(res.Reason, want) {
					t.Errorf("refusal %q does not name %q", res.Reason, want)
				}
			}
			// The task was never sent: no prompt, no prompt file, no session
			// left. The session that would have run it read back as configured
			// before the check began, so the result names the model it was on.
			if got := r.prompts(RoleReviewer); len(got) != 0 {
				t.Errorf("task prompts = %q", got)
			}
			if fileExists(r.runFile(1, RoleReviewer, ".prompt.md")) {
				t.Error("the prompt of the task was written down")
			}
			if res.Model == nil || *res.Model != "opus" {
				t.Errorf("Model = %v, want opus: the session of the task read back before the check", res.Model)
			}
			if got := localSessions(r); len(got) != 0 {
				t.Errorf("sessions left open: %q", got)
			}
			if run := r.run(1); run.Status != StatusRefused || !run.Finished {
				t.Errorf("record = %s %v", run.Status, run.Finished)
			}
		})
	}
}

// Spec「回读的模型与配置不符」: a session that reports another model is
// closed at once and receives nothing — the task, and not even the check,
// which opens a session of its own only once the task's reads back right.
func TestRoundRefusesWhenTheSessionReportsAnotherModel(t *testing.T) {
	// Every process of the role reports another model, or only the first —
	// the one that would have run the task.
	for _, c := range []struct{ name, proc string }{
		{"every session reports another model", "model=glm-y"},
		{"only the task's session reports another model", "1:model=glm-y"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			r.proc(RoleImplementer, c.proc)
			r.plan(RoleImplementer, plans(script("probe", "text OK"), script("task", "text 做完了")))
			res := r.wait(r.submit(RoleImplementer, "task"))
			assertStatus(t, res, StatusRefused)
			if want := CheckReadBackModel(r.eng, "glm-x", "glm-y"); !strings.Contains(res.Reason, want) {
				t.Errorf("refusal = %q, want it to hold %q", res.Reason, want)
			}
			// One process — the task's session, closed — and it was asked
			// nothing: no check, no task, no prompt file, no session left.
			procs := r.logs(RoleImplementer)
			if len(procs) != 1 {
				r.dump(RoleImplementer)
				t.Fatalf("the implementer started %d processes, want the task's alone", len(procs))
			}
			if ev := find(procs[0].events, "prompt"); ev != nil {
				t.Errorf("the session was asked %q", ev.Text)
			}
			if find(procs[0].events, "close") == nil {
				t.Error("the session was left open")
			}
			if fileExists(r.runFile(1, RoleImplementer, ".prompt.md")) {
				t.Error("the prompt of the task was written down")
			}
			if res.Model != nil {
				t.Errorf("Model = %q for a round that did not run", *res.Model)
			}
			if got := localSessions(r); len(got) != 0 {
				t.Errorf("sessions left open: %q", got)
			}
		})
	}
}

// Spec「回读在中途变了」: a model that changes once the round runs is written
// down as it is, next to the configured one; the round is not refused.
func TestRoundWritesDownAModelThatChangesMidRound(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, script("task", "text 先想想", "model glm-y", "text 做完了"))
	res := r.wait(r.submit(RoleImplementer, "task"))
	assertStatus(t, res, StatusCompleted)
	if res.Model == nil || *res.Model != "glm-y" {
		t.Errorf("Model = %v, want the model the session reports now", res.Model)
	}
	run := r.run(1)
	if run.Model != "glm-y" || run.ConfiguredModel != "glm-x" {
		t.Errorf("record says model %q for the configured %q", run.Model, run.ConfiguredModel)
	}
}

// Spec「回读的模型与配置不符」for a session kept from the round before: it is
// closed and replaced, and the round runs on a session that reads back right.
func TestRoundReplacesARetainedSessionThatReportsAnotherModel(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, plans(script("one", "model glm-y", "text 一"), script("two", "text 二")))
	r.wait(r.submit(RoleImplementer, "one"))
	two := r.wait(r.submit(RoleImplementer, "two"))
	assertStatus(t, two, StatusCompleted)
	if two.Session != "fresh" || two.Model == nil || *two.Model != "glm-x" {
		t.Errorf("round 2 ran %q on %v, want a fresh session on glm-x", two.Session, two.Model)
	}
	if got := r.count(RoleImplementer); got != 3 {
		t.Errorf("the implementer started %d processes, want 3", got)
	}
}

// Spec「会话报出的身份只记进本机记录」: the kind the session reports for
// itself is a receipt in the record — never a reason to refuse — and the
// account and the organization it names are written down nowhere.
func TestRoundRecordsTheIdentityKindAndNothingElseOfTheIdentity(t *testing.T) {
	r := newRig(t)
	r.proc(RoleImplementer, "auth=api_key")
	// A subscription login reports itself as an account: that is not refused.
	r.proc(RoleReviewer, "auth=account")
	for _, role := range DelegatedRoles {
		r.plan(role, plans(script("probe", "text OK"), script("ask", "text 好的")))
	}
	want := map[string]*string{RoleImplementer: strPtr("api_key"), RoleReviewer: strPtr("account"), RoleAcceptor: nil}
	results := map[string]string{}
	for _, role := range DelegatedRoles {
		res := r.wait(r.submit(role, "ask"))
		assertStatus(t, res, StatusCompleted)
		run := r.run(res.Run)
		results[role] = toJSON(t, res)
		if !same(res.AuthKind, want[role]) || !same(run.AuthKind, want[role]) {
			t.Errorf("%s: AuthKind = %v in the result, %v in the record; want %v", role, res.AuthKind, run.AuthKind, want[role])
		}
	}
	snap, err := r.m.Snapshot(r.id)
	if err != nil {
		t.Fatal(err)
	}
	written := map[string]string{"the records": r.recordFiles(r.id), "the state": toJSON(t, snap)}
	for role, blob := range results {
		written["the result of the "+role] = blob
	}
	for _, private := range []string{"nobody@example.invalid", "no-organization"} {
		for name, text := range written {
			if strings.Contains(text, private) {
				t.Errorf("%s hold %q", name, private)
			}
		}
	}
}

// same compares two optional strings.
func same(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Spec (ADR 0012): with room for more than one, each delegation keeps its own
// implementer session, so a round of another delegation in between does not
// cost the first one its session.
func TestRoundOfAnotherDelegationKeepsTheRetainedSession(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, plans(
		script("one", "edit here/one.txt x", "text 一"),
		script("two", "edit here/two.txt x", "text 二")))
	one := r.wait(r.submit(RoleImplementer, "one"))
	other := r.delegation("other")
	two := r.wait(r.submit(RoleImplementer, "two", to(other)))
	three := r.wait(r.submit(RoleImplementer, "one"))
	for _, res := range []Result{one, two, three} {
		assertStatus(t, res, StatusCompleted)
	}
	if one.Session != "fresh" || two.Session != "fresh" || three.Session != "continued" {
		t.Errorf("sessions = %q, %q, %q; want fresh, fresh, continued", one.Session, two.Session, three.Session)
	}
	// Round 1's, the check's and the other delegation's: the third round
	// started none.
	if got := r.count(RoleImplementer); got != 3 {
		t.Fatalf("the implementer started %d processes, want 3", got)
	}
	if got := localSessions(r); len(got) != 2 {
		t.Errorf("sessions open: %q, want one kept per delegation", got)
	}
}
