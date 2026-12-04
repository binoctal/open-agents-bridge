package delegation

import (
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// What the engine contributes to a session that starts and runs: the model
// in the environment it is launched with, what it reports for the model, and
// the settings files it reads on its own.

// dropModelEngine is an engine whose launch environment carries no model.
type dropModelEngine struct{ engine.Engine }

func (dropModelEngine) LaunchEnv(in engine.LaunchInput) map[string]string {
	env := map[string]string{}
	for k, v := range in.Profile.Vars {
		env[k] = v
	}
	return env
}

// Spec「回读的模型与配置不符」for an engine that reports a slot of its own
// for the model — the Claude Code engine does: the slot is not a model, so
// nothing is refused for it, and the result names the model the bridge
// launched the session with. The session is kept and continued as usual.
func TestRoundRunsWhenTheEngineReportsASlot(t *testing.T) {
	r := newRig(t, func(r *rig, opt *Options) { opt.Engines = registryOf(slotEngine{r.eng}) })
	r.proc(RoleImplementer, "model=opus")
	r.plan(RoleImplementer, plans(
		script("probe", "text OK"),
		script("one", "text 一"),
		script("two", "text 二"),
		script("three", "model sonnet", "text 三")))

	one := r.wait(r.submit(RoleImplementer, "one"))
	assertStatus(t, one, StatusCompleted)
	two := r.wait(r.submit(RoleImplementer, "two"))
	assertStatus(t, two, StatusCompleted)
	for n, res := range map[int]Result{1: one, 2: two} {
		if res.Model == nil || *res.Model != "glm-x" {
			t.Errorf("round %d: Model = %v, want the model the session was launched with", n, res.Model)
		}
		if run := r.run(n); run.Model != "glm-x" || run.ConfiguredModel != "glm-x" {
			t.Errorf("round %d: record says model %q for the configured %q", n, run.Model, run.ConfiguredModel)
		}
	}
	if two.Session != "continued" || one.Session != "fresh" {
		t.Errorf("sessions = %q, %q; want fresh, continued", one.Session, two.Session)
	}
	// A slot reported again as the round goes on is not a change of model.
	three := r.wait(r.submit(RoleImplementer, "three"))
	assertStatus(t, three, StatusCompleted)
	if three.Model == nil || *three.Model != "glm-x" || three.Session != "continued" {
		t.Errorf("round 3: Model = %v, Session = %q", three.Model, three.Session)
	}
	// The check, then one session for every round of the task.
	if got := r.count(RoleImplementer); got != 2 {
		r.dump("process count")
		t.Errorf("the implementer started %d processes, want the check's and the task's", got)
	}
}

// The model a session runs on is the one its launch environment carries: an
// engine that would start a session without it starts none.
func TestRoundRefusesWhenTheLaunchEnvironmentLacksTheModel(t *testing.T) {
	r := newRig(t, func(r *rig, opt *Options) { opt.Engines = registryOf(dropModelEngine{r.eng}) })
	r.plan(RoleImplementer, script("probe", "text OK"))
	res := r.wait(r.submit(RoleImplementer, "把接口改一下"))
	assertStatus(t, res, StatusRefused)
	if want := "引擎的启动环境里没有带上配置的模型「glm-x」，这一轮不开始"; res.Reason != want {
		t.Errorf("reason = %q, want %q", res.Reason, want)
	}
	if got := r.count(RoleImplementer); got != 0 {
		t.Fatalf("the refusal started %d processes", got)
	}
	if got := r.prompts(RoleImplementer); len(got) != 0 {
		t.Errorf("the refusal sent a prompt: %q", got)
	}
	if run := r.run(1); run.Status != StatusRefused || !run.Finished {
		t.Errorf("record = %s %v", run.Status, run.Finished)
	}
}

// Spec「本机登录与用户级配置改不了委托会话的平台、凭据与模型」: while a
// file the engine reads on its own would decide a permission in the place of
// the local policy, no session starts — and the session kept from the round
// before, which runs under the same files, is closed.
func TestRoundRefusesWhileTheEngineSettingsDecidePermissions(t *testing.T) {
	var guard *guardEngine
	r := newRig(t, func(r *rig, opt *Options) {
		guard = &guardEngine{Engine: r.eng}
		opt.Engines = registryOf(guard)
	})
	r.plan(RoleImplementer, plans(
		script("probe", "text OK"),
		script("one", "text 一"),
		script("two", "text 不该跑"),
		script("three", "text 三")))

	one := r.wait(r.submit(RoleImplementer, "one"))
	assertStatus(t, one, StatusCompleted)
	r.waitIdle()
	if got := localSessions(r); len(got) != 1 {
		t.Fatalf("sessions after the first round = %q, want the one kept for the round after", got)
	}

	problem := "「/cfg/settings.json」里有 permissions.allow"
	guard.set(problem)
	two := r.wait(r.submit(RoleImplementer, "two"))
	assertStatus(t, two, StatusRefused)
	if want := "这一轮不开始，引擎自己的设置能让它绕过本机策略：" + problem; two.Reason != want {
		t.Errorf("reason = %q, want %q", two.Reason, want)
	}
	if two.Session != "" || two.Model != nil {
		t.Errorf("a round without a session reports session %q and model %v", two.Session, two.Model)
	}
	if got := r.count(RoleImplementer); got != 2 {
		t.Errorf("the refusal started %d processes, want the two of the first round alone", got)
	}
	if got := localSessions(r); len(got) != 0 {
		t.Errorf("the session kept from the round before is still open: %q", got)
	}

	// With the file in order again, the next round runs — on a new session.
	guard.set("")
	three := r.wait(r.submit(RoleImplementer, "three"))
	assertStatus(t, three, StatusCompleted)
	if three.Session != "fresh" {
		t.Errorf("Session = %q, want fresh", three.Session)
	}
	// The check was done in the first round and is not repeated.
	if got := r.count(RoleImplementer); got != 3 {
		t.Errorf("the implementer started %d processes, want 3", got)
	}
}

// The engine takes in a settings file written while a session runs a few
// seconds later. A change that would let it act without asking the policy
// ends the round at once: the session is closed and nothing more is asked of
// it.
func TestRoundStopsWhenTheEngineSettingsChangeWhileItRuns(t *testing.T) {
	var guard *guardEngine
	r := newRig(t, func(r *rig, opt *Options) {
		swap(r, &SettingsWatchInterval, 20*time.Millisecond)
		guard = &guardEngine{Engine: r.eng}
		opt.Engines = registryOf(guard)
	})
	r.plan(RoleImplementer, plans(
		script("probe", "text OK"),
		script("task", "text 先想想", "stall", "text 不该到这里")))

	tk := r.submit(RoleImplementer, "task")
	r.waitPrompt(RoleImplementer, 1)
	problem := "工作区的「/ws/.claude/settings.local.json」里有 permissions.allow"
	guard.set(problem)
	res := r.wait(tk)
	assertStatus(t, res, StatusFailed)
	if want := "会话运行期间引擎自己的设置变了，能让它绕过本机策略，bridge 把这一轮停下了：" + problem; res.Reason != want {
		t.Errorf("reason = %q, want %q", res.Reason, want)
	}
	// The session was closed while it stalled: what came after never came.
	task := r.processes(RoleImplementer, 2)[0]
	if find(task.events, "close") == nil {
		t.Error("the task session was left open")
	}
	if got := localSessions(r); len(got) != 0 {
		t.Errorf("sessions left open: %q", got)
	}
	if run := r.run(1); run.Status != StatusFailed || !run.Finished {
		t.Errorf("record = %s %v", run.Status, run.Finished)
	}
	// The round after it is refused before anything starts, and says what to do.
	again := r.wait(r.submit(RoleImplementer, "task"))
	assertStatus(t, again, StatusRefused)
	if want := "这一轮不开始，引擎自己的设置能让它绕过本机策略：" + problem; again.Reason != want {
		t.Errorf("reason = %q, want %q", again.Reason, want)
	}
	if got := r.count(RoleImplementer); got != 2 {
		t.Errorf("the implementer started %d processes, want 2", got)
	}
}

// The same while the first-use check runs: the task is never sent.
func TestRoundStopsWhenTheEngineSettingsChangeDuringTheCheck(t *testing.T) {
	var guard *guardEngine
	r := newRig(t, func(r *rig, opt *Options) {
		swap(r, &SettingsWatchInterval, 20*time.Millisecond)
		guard = &guardEngine{Engine: r.eng}
		opt.Engines = registryOf(guard)
	})
	r.plan(RoleImplementer, script("probe", "text OK", "stall"))

	tk := r.submit(RoleImplementer, "task")
	r.waitProcesses(RoleImplementer, 1)
	guard.set("「/cfg/settings.json」里有 hooks.PreToolUse")
	res := r.wait(tk)
	// The watcher stops the check while it runs; on a busy machine the check
	// can end before the watcher looks, and then the look made as the task
	// session starts refuses the round. Either way the task is never sent.
	problem := "「/cfg/settings.json」里有 hooks.PreToolUse"
	switch res.Status {
	case StatusFailed:
		if want := "会话运行期间引擎自己的设置变了，能让它绕过本机策略，bridge 把这一轮停下了：" + problem; res.Reason != want {
			t.Errorf("reason = %q, want %q", res.Reason, want)
		}
	case StatusRefused:
		if want := "这一轮不开始，引擎自己的设置能让它绕过本机策略：" + problem; res.Reason != want {
			t.Errorf("reason = %q, want %q", res.Reason, want)
		}
	default:
		t.Errorf("status = %q (%s), want failed or refused", res.Status, res.Reason)
	}
	if got := r.prompts(RoleImplementer); len(got) != 0 {
		t.Errorf("the task was sent: %q", got)
	}
	if got := localSessions(r); len(got) != 0 {
		t.Errorf("sessions left open: %q", got)
	}
}

// A stop asked for before the change is seen keeps its status.
func TestRoundCancelledKeepsItsStatusWhenTheEngineSettingsChange(t *testing.T) {
	var guard *guardEngine
	r := newRig(t, func(r *rig, opt *Options) {
		swap(r, &SettingsWatchInterval, 20*time.Millisecond)
		guard = &guardEngine{Engine: r.eng}
		opt.Engines = registryOf(guard)
	})
	r.plan(RoleImplementer, plans(script("probe", "text OK"), script("task", "text 先想想", "stall")))

	tk := r.submit(RoleImplementer, "task")
	r.waitPrompt(RoleImplementer, 1)
	if got := r.m.Cancel(r.id); len(got) != 1 {
		t.Fatalf("Cancel returned %v, want the one round", got)
	}
	guard.set("「/cfg/settings.json」里有 permissions.allow")
	assertStatus(t, r.wait(tk), StatusCancelled)
}
