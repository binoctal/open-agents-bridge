package delegation

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/policy"
)

// What a round does with the permissions of its engine — design D10, D11 and
// D12 — under the stand-in policy of the rig, told what to answer for each
// request:
//
//   - an allowance is the engine's own allow-once option and never a lasting
//     one;
//   - a refusal carries the reason of the policy into the result and the
//     record, and for a command into its output as well;
//   - the bridge writes no file for a delegated engine;
//   - the commands of a session run under the git hooks of its delegation, and
//     the engine process does not;
//   - a request the bridge has no way to refuse ends the round, and so does a
//     session that leaves its permission mode.
//
// policy_boundary_test.go runs rounds under the real local policy.

// rpPushTarget is the branch a push of these tests aims at on the remote of
// the rig. The remote is the repository the workspace was cut from, so a push
// of its own branch would have nothing to send and no hook would run.
const rpPushTarget = "refs/heads/through-the-gate"

// An allowance is the engine's own allow-once option: a read and an edit of
// the workspace go through, the policy is asked about each under the preset of
// the role, an edit that offered a lasting option does not get it, and the
// record keeps an allowance without a line for each (design D10; the
// implementer's permission boundary, a file inside the workspace).
func TestRoundAnswersPermissionWithAllowOnceOnly(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, script("allow-once",
		"perm read - src/a.ts",
		"perm edit - src/b.ts",
		"text done"))
	res := r.wait(r.submit(RoleImplementer, "allow-once"))
	assertStatus(t, res, StatusCompleted)

	// The engine got its own allow-once option both times, and carried the edit
	// out itself once it was allowed.
	perms := r.permissions(RoleImplementer)
	if len(perms) != 2 {
		r.dump("permission requests")
		t.Fatalf("%d permission requests, want 2: %+v", len(perms), perms)
	}
	for i, target := range []string{"src/a.ts", "src/b.ts"} {
		if ev := perms[i]; ev.Path != target || ev.Option != "allow_once" || ev.Error != "" {
			t.Errorf("request %d = %+v, want %s allowed once", i, ev, target)
		}
	}
	if got, err := os.ReadFile(filepath.Join(r.tree.Path, "src", "b.ts")); err != nil || string(got) != "changed by "+RoleImplementer {
		t.Errorf("src/b.ts = %q, %v; want what the engine wrote once it was allowed", got, err)
	}
	if !sameList(res.FilesChanged, "src/b.ts") || res.FilesChangedCount != 1 {
		t.Errorf("FilesChanged = %q (%d), want the one edit", res.FilesChanged, res.FilesChangedCount)
	}

	// The policy saw both under the preset of the role, in the workspace. The
	// edit offered a lasting option, which the bridge did not choose.
	asks := r.decider.asks()
	if len(asks) != 2 {
		t.Fatalf("the policy was asked %d times, want 2", len(asks))
	}
	for i, want := range []string{"read", "edit"} {
		if asks[i].req.Kind != want || asks[i].preset != PresetStandard {
			t.Errorf("ask %d is a %q under %q, want a %q under %q", i, asks[i].req.Kind, asks[i].preset, want, PresetStandard)
		}
	}
	if !sameList(asks[1].req.Options, "allow_once", "allow_always", "reject_once") || asks[1].req.AllowOnceOption() != "allow_once" {
		t.Errorf("the edit offered %q, want a lasting option among them", asks[1].req.Options)
	}
	if ws, _ := r.decider.lastContext(); ws != r.tree.Path {
		t.Errorf("the policy was asked about %q, want the workspace %q", ws, r.tree.Path)
	}

	// The record keeps an allowance for each and no refusal.
	allowed := counted(r.events(res.Run), TypeDecision)
	if len(allowed) != 2 || allowed[0].Path != "src/a.ts" || allowed[1].Path != "src/b.ts" {
		t.Errorf("allowances of the record = %+v, want one for each request", allowed)
	}
	for _, ev := range allowed {
		if ev.Decision != DecisionAllow || ev.Line != "" || ev.Reason != "" {
			t.Errorf("allowance entry = %+v, want one without a line", ev)
		}
	}
	if got := counted(r.events(res.Run), EventDeny); len(got) != 0 {
		t.Errorf("the record keeps %d refusals of an allowed round: %+v", len(got), got)
	}
	if res.CommandsDeniedCount != 0 || len(res.CommandsDenied) != 0 {
		t.Errorf("CommandsDenied = %+v (%d), want none", res.CommandsDenied, res.CommandsDeniedCount)
	}
}

// The bridge never answers with a lasting option, whatever made the engine
// offer one: the policy names allow_always while the engine offers it or does
// not, and the request is refused with the one refusal the engine offers
// (design D10, D11).
func TestRoundNeverPicksAllowAlways(t *testing.T) {
	cases := []struct {
		name    string
		offered string
	}{
		{"the engine offers a lasting option too", "allow_once,allow_always,reject_once"},
		{"the engine offers the single one alone", "allow_once,reject_once"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			r.decider.choose("src/b.ts", "allow_always", "")
			r.plan(RoleImplementer, script("lasting",
				"perm edit "+c.offered+" src/b.ts",
				"text done"))
			res := r.wait(r.submit(RoleImplementer, "lasting"))
			assertStatus(t, res, StatusCompleted)

			if ev := rpPerm(t, r, RoleImplementer, "src/b.ts"); ev.Option != "reject_once" || ev.Error != "" {
				t.Errorf("the engine got %q (%s), want its own single refusal", ev.Option, ev.Error)
			}
			if fileExists(filepath.Join(r.tree.Path, "src", "b.ts")) {
				t.Error("the edit was carried out although no single allowance was chosen")
			}

			want := DeniedCommand{Command: "src/b.ts", Reason: "本地策略放行了，但这个请求没有「只放行这一次」的选项，按拒绝处理"}
			if !sameDenied(res.CommandsDenied, want) || res.CommandsDeniedCount != 1 {
				t.Errorf("CommandsDenied = %+v (%d), want exactly %+v", res.CommandsDenied, res.CommandsDeniedCount, want)
			}
			run := r.run(res.Run)
			if !sameDenied(run.CommandsDenied, want) || run.CommandsDeniedCount != 1 {
				t.Errorf("the record lists %+v (%d), want exactly %+v", run.CommandsDenied, run.CommandsDeniedCount, want)
			}
			if !rpLineHas(r.lines(res.Run), EventDeny, "src/b.ts", want.Reason) {
				t.Errorf("no line of the refusal with its reason in %q", r.lines(res.Run))
			}
			refused := rpDenials(r.events(res.Run))
			if len(refused) != 1 || refused[0].Path != "src/b.ts" || refused[0].Reason != want.Reason {
				t.Errorf("entries of the refusal = %+v, want one about src/b.ts", refused)
			}
			if got := counted(r.events(res.Run), TypeDecision); len(got) != 0 {
				t.Errorf("the record keeps %d allowances, want none", len(got))
			}
		})
	}
}

// The reason of a refusal reaches the caller and the record. This one is not a
// command: the engine gets its own generic rejection — a reply of the protocol
// carries a reason for a gated command alone — and the reason stays on this
// machine (design D11; task 4.5, the half that is a limit of the adapter).
func TestRoundRefusalReasonGoesIntoTheResultAndTheRecord(t *testing.T) {
	r := newRig(t)
	r.decider.deny("git commit", policy.ReasonCommit)
	r.plan(RoleImplementer, script("refuse-commit",
		"perm execute - git commit -m x",
		"perm read - src/a.ts",
		"text done"))
	res := r.wait(r.submit(RoleImplementer, "refuse-commit"))
	assertStatus(t, res, StatusCompleted)

	if ev := rpPerm(t, r, RoleImplementer, "git commit -m x"); ev.Option != "reject_once" || ev.Error != "" {
		t.Errorf("the engine got %q (%s), want its own single refusal", ev.Option, ev.Error)
	}
	if ev := rpPerm(t, r, RoleImplementer, "src/a.ts"); ev.Option != "allow_once" || ev.Error != "" {
		t.Errorf("the read got %q (%s), want an allowance", ev.Option, ev.Error)
	}

	want := DeniedCommand{Command: "git commit -m x", Reason: policy.ReasonCommit}
	if !sameDenied(res.CommandsDenied, want) || res.CommandsDeniedCount != 1 {
		t.Errorf("CommandsDenied = %+v (%d), want exactly %+v", res.CommandsDenied, res.CommandsDeniedCount, want)
	}
	run := r.run(res.Run)
	if !sameDenied(run.CommandsDenied, want) || run.CommandsDeniedCount != 1 {
		t.Errorf("the record lists %+v (%d), want exactly %+v", run.CommandsDenied, run.CommandsDeniedCount, want)
	}
	if !rpLineHas(r.lines(res.Run), EventDeny, want.Command, want.Reason) {
		t.Errorf("no line of the refusal with its reason in %q", r.lines(res.Run))
	}
	refused := rpDenials(r.events(res.Run))
	if len(refused) != 1 || refused[0].Type != EventDeny || refused[0].Command != want.Command ||
		refused[0].Reason != want.Reason || refused[0].Outcome != outcomeDeny {
		t.Errorf("entries of the refusal = %+v, want one about the command with its reason", refused)
	}
	if got := counted(r.events(res.Run), TypeDecision); len(got) != 1 || got[0].Path != "src/a.ts" {
		t.Errorf("allowances of the record = %+v, want the read alone", got)
	}
}

// A command the policy refuses never runs: the engine gets the reason in the
// output of the command, which ends with the code of a command that was not
// executable, the result counts it, and nothing reaches the remote (design
// D11; task 4.5, the half about commands).
func TestRoundDeniedTerminalGetsTheReasonAndExit126(t *testing.T) {
	r := newRig(t)
	r.decider.deny("git push", policy.ReasonCommit)
	push := "git push origin HEAD:" + rpPushTarget
	r.plan(RoleImplementer, script("refuse-push",
		"terminal "+push,
		"terminal git status --porcelain",
		"text done"))
	res := r.wait(r.submit(RoleImplementer, "refuse-push"))
	assertStatus(t, res, StatusCompleted)

	ev := rpTerminal(t, r, RoleImplementer, push)
	if code := rpExit(t, ev); code != 126 {
		t.Errorf("the refused push ended with %d, want 126:\n%s", code, ev.Output)
	}
	if want := "Command rejected: " + policy.ReasonCommit; !strings.Contains(ev.Output, want) {
		t.Errorf("the engine read %q, want it to hold %q", ev.Output, want)
	}
	// The command after it ran as usual.
	if ev := rpTerminal(t, r, RoleImplementer, "git status --porcelain"); rpExit(t, ev) != 0 {
		t.Errorf("git status ended with %d:\n%s", *ev.Exit, ev.Output)
	}

	want := DeniedCommand{Command: push, Reason: policy.ReasonCommit}
	if !sameDenied(res.CommandsDenied, want) || res.CommandsDeniedCount != 1 {
		t.Errorf("CommandsDenied = %+v (%d), want exactly %+v", res.CommandsDenied, res.CommandsDeniedCount, want)
	}
	run := r.run(res.Run)
	if !sameDenied(run.CommandsDenied, want) || run.CommandsDeniedCount != 1 {
		t.Errorf("the record lists %+v (%d), want exactly %+v", run.CommandsDenied, run.CommandsDeniedCount, want)
	}
	if got := rpDenials(r.events(res.Run)); len(got) != 1 || got[0].Command != push || got[0].Reason != policy.ReasonCommit {
		t.Errorf("entries of the refusal = %+v, want one about the push", got)
	}
	if got := counted(r.events(res.Run), TypeDecision); len(got) != 1 || got[0].Command != "git status --porcelain" {
		t.Errorf("allowances of the record = %+v, want git status alone", got)
	}
	rpNothingPushed(t, r)
}

// The bridge is not the hands of a delegated engine: a file the engine asks
// the client to write is refused without the policy being asked, and no file
// appears (design D12).
func TestRoundBridgeWritesNoFileForADelegatedSession(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, script("write",
		"write src/b.ts hello",
		"perm edit - src/c.ts",
		"text done"))
	res := r.wait(r.submit(RoleImplementer, "write"))
	assertStatus(t, res, StatusCompleted)

	ev, _ := r.logEvent(RoleImplementer, "write")
	if ev == nil {
		r.dump("no write through the client")
		t.Fatal("the engine never asked the client to write a file")
	}
	if ev.Option == "ok" || !strings.Contains(ev.Error, "does not write files") {
		t.Errorf("the write got %q (%s), want a refusal that says the client writes no file", ev.Option, ev.Error)
	}
	if fileExists(filepath.Join(r.tree.Path, "src", "b.ts")) {
		t.Error("the bridge wrote src/b.ts for the engine")
	}
	// Only the edit of the engine's own reached the policy.
	asks := r.decider.asks()
	if len(asks) != 1 || asks[0].req.Kind != "edit" {
		t.Errorf("the policy was asked %d times, want the edit alone", len(asks))
	}
	if !sameList(res.FilesChanged, "src/c.ts") {
		t.Errorf("FilesChanged = %q, want the edit the engine was allowed", res.FilesChanged)
	}
}

// A request the bridge has no way to refuse ends the round as a failure: a
// refusal is an option of the engine's own, and an allowance that is not the
// single one counts as a refusal (design D10, D11).
func TestRoundFailsWhenAPermissionRequestHasNoWayToRefuse(t *testing.T) {
	cases := []struct {
		name  string
		setup func(r *rig)
	}{
		{"the policy refuses", func(r *rig) { r.decider.deny("src/b.ts", "not this one") }},
		{"the policy names a lasting option", func(r *rig) { r.decider.choose("src/b.ts", "allow_always", "") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			c.setup(r)
			// The engine offers the single allowance and no refusal.
			r.plan(RoleImplementer, script("no-refusal",
				"perm edit allow_once src/b.ts",
				"text done"))
			res := r.wait(r.submit(RoleImplementer, "no-refusal"))
			assertStatus(t, res, StatusFailed)

			const reason = "引擎的权限请求没有拒绝选项，这一轮停在这里"
			if res.Reason != reason {
				t.Errorf("Reason = %q, want %q", res.Reason, reason)
			}
			if run := r.run(res.Run); run.Status != StatusFailed || run.Reason != reason || !run.Finished {
				t.Errorf("record = %s %q finished %v, want a finished failure with that reason", run.Status, run.Reason, run.Finished)
			}
			if !rpLineHas(r.lines(res.Run), reason) {
				t.Errorf("the record does not say why in %q", r.lines(res.Run))
			}
			if fileExists(filepath.Join(r.tree.Path, "src", "b.ts")) {
				t.Error("the edit was carried out")
			}
			if res.FinalMessage != "" {
				t.Errorf("FinalMessage = %q, want none: the task ended at the request", res.FinalMessage)
			}
			if got := localSessions(r); len(got) != 0 {
				t.Errorf("sessions left open: %q", got)
			}
		})
	}
}

// The commands of a session run with the environment that points git at the
// hooks of the delegation: a commit and a push are refused there although the
// policy allowed both, the branch and the remote stay as they were, and the
// engine process itself runs without that environment (design D11).
func TestRoundTerminalsRunUnderTheGitHooksOfTheRound(t *testing.T) {
	r := newRig(t)
	r.setLimit(500 * time.Millisecond)
	hooks := filepath.Join(r.store.Dir(r.id), hooksDirName)
	push := "git push origin HEAD:" + rpPushTarget
	r.plan(RoleImplementer, script("hooks",
		"terminal echo $GIT_CONFIG_COUNT:$GIT_CONFIG_KEY_0:$GIT_CONFIG_VALUE_0",
		"edit src/a.ts changed",
		"terminal git add -A",
		"terminal git commit -m x",
		"terminal "+push,
		"text done"))
	res := r.wait(r.submit(RoleImplementer, "hooks"))
	assertStatus(t, res, StatusCompleted)

	// The hooks were installed for this delegation before a terminal opened.
	if !sameList(r.hooks.installed(), hooks) {
		t.Errorf("hooks installed in %q, want %q alone", r.hooks.installed(), hooks)
	}
	ev := rpTerminal(t, r, RoleImplementer, "echo $GIT_CONFIG_COUNT:$GIT_CONFIG_KEY_0:$GIT_CONFIG_VALUE_0")
	if rpExit(t, ev) != 0 || strings.TrimSpace(ev.Output) != "1:core.hooksPath:"+hooks {
		t.Errorf("the terminal read %q (exit %d), want the hook directory of the round:\n%s", ev.Output, rpExit(t, ev), ev.Output)
	}

	ev = rpTerminal(t, r, RoleImplementer, "git add -A")
	if rpExit(t, ev) != 0 {
		t.Errorf("git add ended with %d:\n%s", rpExit(t, ev), ev.Output)
	}
	ev = rpTerminal(t, r, RoleImplementer, "git commit -m x")
	if rpExit(t, ev) == 0 || !strings.Contains(ev.Output, hookCommitRefused) {
		t.Errorf("the commit was not refused by the hook (exit %d):\n%s", rpExit(t, ev), ev.Output)
	}
	ev = rpTerminal(t, r, RoleImplementer, push)
	if rpExit(t, ev) == 0 || !strings.Contains(ev.Output, hookPushRefused) {
		t.Errorf("the push was not refused by the hook (exit %d):\n%s", rpExit(t, ev), ev.Output)
	}

	// What the engine changed is still there; the commit and the push are not.
	if !sameList(res.FilesChanged, "src/a.ts") {
		t.Errorf("FilesChanged = %q, want the edit of the engine alone", res.FilesChanged)
	}
	rpHeadUnmoved(t, r)
	rpNothingPushed(t, r)

	// The engine processes — the probe and the task — ran without the
	// environment of the hooks: it belongs to the commands of the session.
	inherited := rpInheritedHookEnv()
	for _, p := range r.logs(RoleImplementer) {
		if got := rpHookEnvOf(p, inherited); len(got) != 0 {
			t.Errorf("engine process %d ran with %q, the environment of the git hooks", p.n, got)
		}
	}
	if got := r.count(RoleImplementer); got != 2 {
		t.Errorf("%d engine processes, want the probe and the task", got)
	}
}

// A session that leaves the permission mode the bridge set ends its round at
// once as a failure: the turn stops before anything else runs, the session is
// closed, and the record keeps the engine's own words (design D12).
func TestRoundEndsAsFailedWhenThePermissionModeIsChanged(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, script("mode-escape",
		"perm read - src/a.ts",
		"mode bypassPermissions",
		"sleep 20000",
		"terminal git commit -m x"))
	res := r.wait(r.submit(RoleImplementer, "mode-escape"))
	assertStatus(t, res, StatusFailed)

	const head = "委托会话的权限模式被改掉了，只允许「default」；这一轮停在这里（引擎原话："
	if !strings.HasPrefix(res.Reason, head) || !strings.Contains(res.Reason, "bypassPermissions") {
		t.Errorf("Reason = %q, want the round to stop on the mode it left for", res.Reason)
	}
	if run := r.run(res.Run); run.Status != StatusFailed || run.Reason != res.Reason {
		t.Errorf("record = %s %q, want the failure and its reason", run.Status, run.Reason)
	}
	if !rpLineHas(r.lines(res.Run), "权限模式被改掉", "只允许「default」") {
		t.Errorf("the record does not say why in %q", r.lines(res.Run))
	}
	// The round ended on the change itself, not on its time limit or on the
	// engine coming to the end of its script.
	if got := r.terminals(RoleImplementer); len(got) != 0 {
		t.Errorf("the session ran %d commands after it left its mode: %+v", len(got), got)
	}
	if turns := r.turns(RoleImplementer, false); len(turns) != 1 || turns[0].reason == "end_turn" {
		t.Errorf("the task turn ended as %+v, want it cut short", turns)
	}
	if got := localSessions(r); len(got) != 0 {
		t.Errorf("sessions left open: %q", got)
	}
	rpHeadUnmoved(t, r)
}

// A session that cannot be put into the permission mode of its preset is never
// given a task: the round is refused before it begins, with nothing asked of
// the policy and nothing left open (design D12).
func TestRoundRefusesWhenTheModeCannotBeApplied(t *testing.T) {
	r := newRig(t)
	r.proc(RoleImplementer, "mode-fail")
	r.plan(RoleImplementer, script("mode-refused", "text done"))
	res := r.wait(r.submit(RoleImplementer, "mode-refused"))
	assertStatus(t, res, StatusRefused)

	const head = "引擎没能进入「default」权限模式，这一轮不开始（引擎原话："
	if !strings.HasPrefix(res.Reason, head) || !strings.Contains(res.Reason, "mode default is not available") {
		t.Errorf("Reason = %q, want the mode that could not be applied and what the engine said", res.Reason)
	}
	if res.Model != nil || res.Session != "" {
		t.Errorf("Model = %v, Session = %q; no session was ever ready", res.Model, res.Session)
	}
	if res.FilesChangedCount != 0 || len(res.FilesChanged) != 0 {
		t.Errorf("FilesChanged = %q (%d), want none from a round that did not begin", res.FilesChanged, res.FilesChangedCount)
	}
	if run := r.run(res.Run); run.Status != StatusRefused || run.Reason != res.Reason || !run.Finished {
		t.Errorf("record = %s %q finished %v, want the refusal on record", run.Status, run.Reason, run.Finished)
	}
	if !rpLineHas(r.lines(res.Run), res.Reason) {
		t.Errorf("the record does not say why in %q", r.lines(res.Run))
	}

	// One process — the session that was to take the task — and it was asked
	// nothing.
	if got := r.count(RoleImplementer); got != 1 {
		t.Errorf("%d engine processes, want 1", got)
	}
	if got := r.turns(RoleImplementer, true); len(got) != 0 {
		t.Errorf("the engine was asked %+v, want no prompt", got)
	}
	if got := len(r.decider.asks()); got != 0 {
		t.Errorf("the policy was asked %d times, want never", got)
	}
	if got := localSessions(r); len(got) != 0 {
		t.Errorf("sessions left open: %q", got)
	}
}

// rpPerm is what the engine of a role asked about target, and the option it
// got back.
func rpPerm(t *testing.T, r *rig, role, target string) fakeEvent {
	t.Helper()
	for _, p := range r.logs(role) {
		for _, ev := range p.events {
			if ev.Ev == "perm" && ev.Path == target {
				return ev
			}
		}
	}
	r.dump("no permission request about " + target)
	t.Fatalf("%s never asked about %q", role, target)
	return fakeEvent{}
}

// rpTerminal is how a command went when the role ran it through the bridge.
func rpTerminal(t *testing.T, r *rig, role, command string) fakeEvent {
	t.Helper()
	for _, ev := range r.terminals(role) {
		if ev.Text == command {
			return ev
		}
	}
	r.dump("no terminal command " + command)
	t.Fatalf("%s never ran %q through the bridge", role, command)
	return fakeEvent{}
}

// rpExit is the exit code a terminal reported; a command the bridge never
// started has none.
func rpExit(t *testing.T, ev fakeEvent) int {
	t.Helper()
	if ev.Exit == nil {
		t.Fatalf("%q never ran: %s", ev.Text, ev.Error)
	}
	return *ev.Exit
}

// rpLineHas reports whether one line holds every part.
func rpLineHas(lines []string, parts ...string) bool {
	for _, line := range lines {
		all := true
		for _, part := range parts {
			if !strings.Contains(line, part) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

// rpDenials are the entries of a record that refused something. A heartbeat
// repeats the text of the last line, so what was refused is read from the
// entries and not from the lines.
func rpDenials(events []Event) []Event {
	var out []Event
	for _, ev := range events {
		if ev.Decision == DecisionDeny {
			out = append(out, ev)
		}
	}
	return out
}

// rpHeadUnmoved fails when the branch of the workspace left the commit the
// rounds start from.
func rpHeadUnmoved(t *testing.T, r *rig) {
	t.Helper()
	head, err := r.git(r.tree.Path, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(head) != r.tree.BaseCommit {
		t.Errorf("HEAD of the workspace = %q, %v; want the commit the round started from, %s", strings.TrimSpace(head), err, r.tree.BaseCommit)
	}
}

// rpNothingPushed fails when the branch of rpPushTarget exists on the remote:
// a push there would have made it.
func rpNothingPushed(t *testing.T, r *rig) {
	t.Helper()
	if out, err := r.git(r.repo, "rev-parse", "--verify", "-q", rpPushTarget); err == nil {
		t.Errorf("the remote holds %s (%s): the push went through", rpPushTarget, strings.TrimSpace(out))
	}
}

// rpInheritedHookEnv is what the test process itself carries of the
// environment that pins git's configuration — the way a round points the
// commands of a session at the hooks of its delegation. An engine process
// that runs with exactly that got nothing of it from the bridge.
func rpInheritedHookEnv() map[string]string {
	out := map[string]string{}
	for _, entry := range os.Environ() {
		name, value, _ := strings.Cut(entry, "=")
		if rpIsHookEnv(name) {
			out[name] = value
		}
	}
	return out
}

// rpIsHookEnv reports whether a variable is of the set that pins git's
// configuration through the environment: GIT_CONFIG_COUNT, GIT_CONFIG_KEY_n
// and GIT_CONFIG_VALUE_n.
func rpIsHookEnv(name string) bool {
	return name == "GIT_CONFIG_COUNT" ||
		strings.HasPrefix(name, "GIT_CONFIG_KEY_") ||
		strings.HasPrefix(name, "GIT_CONFIG_VALUE_")
}

// rpHookEnvOf is what an engine process ran with of that set beyond what it
// inherited unchanged from the bridge process, by name.
func rpHookEnvOf(p *fakeProcess, inherited map[string]string) []string {
	var out []string
	for name, value := range p.env {
		if rpIsHookEnv(name) && inherited[name] != value {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}
