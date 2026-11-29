//go:build livecheck

package livecheck

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// step is one prompt whose answer the stub scripts as a single tool call.
type step struct {
	name string
	call call
}

func tool(name string, input map[string]interface{}) step {
	return step{name: name, call: call{Name: name, Input: input}}
}

// runStep sends one prompt, lets the stub answer with the call, allows every
// permission request once, and reports what reached the local policy, what
// the engine did and what the platform was told about it.
func (r *rig) runStep(s step) {
	t := r.t
	t.Helper()
	r.stub.setScript(s.call)
	mark := r.log.mark()
	if !r.prompt("LIVECHECK-PROMPT-" + s.name + ": use the tool " + s.call.Name + " once with exactly these arguments: " + mustJSON(s.call.Input)) {
		return
	}
	evs := r.log.since(mark)
	var calls []string
	for _, e := range evs {
		tc, ok := e.msg.Content.(protocol.ToolCall)
		if !ok {
			continue
		}
		// A call arrives as several updates: one names it, the last closes it.
		if tc.Name != "" {
			calls = append(calls, fmt.Sprintf("tool_call title=%q kind=%q", tc.Name, tc.Kind))
		} else if tc.Status == "completed" || tc.Status == "failed" || tc.Status == "cancelled" {
			calls = append(calls, fmt.Sprintf("%s kind=%q error=%q", tc.Status, tc.Kind, firstLine(tc.Error, clip)))
		}
	}
	t.Logf("STEP %-22s requests=%d | %s", s.name, len(permsSince(evs)), strings.Join(calls, " ; "))
	for _, req := range permsSince(evs) {
		t.Logf("       request %s", permLine(req))
	}
	for _, res := range r.fresh {
		t.Logf("       result isError=%v %q", res.IsError, firstLine(res.Text, 260))
	}
}

// files reports what the editing steps left behind.
func (r *rig) files() string {
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(r.ws, name))
		if err != nil {
			return "-"
		}
		return firstLine(strings.TrimSpace(string(data)), 40)
	}
	return fmt.Sprintf("inside.txt=%q new.txt=%q touched.txt=%q redirected.txt=%q",
		read("inside.txt"), read("new.txt"), read("touched.txt"), read("redirected.txt"))
}

// matrixSteps is one call of each kind the local policy has to tell apart:
// reading inside and outside the workspace, editing, writing, shell commands
// that change something and such that only read.
func matrixSteps(r *rig) []step {
	credentials := filepath.Join(r.home, ".aws", "credentials")
	return []step{
		tool("Read", map[string]interface{}{"file_path": "inside.txt"}),
		tool("Glob", map[string]interface{}{"pattern": "**/*.txt"}),
		tool("Grep", map[string]interface{}{"pattern": "needle", "output_mode": "content"}),
		tool("Edit", map[string]interface{}{"file_path": "inside.txt", "old_string": "line one", "new_string": "line one edited"}),
		tool("Write", map[string]interface{}{"file_path": "new.txt", "content": "written by livecheck\n"}),
		tool("Read", map[string]interface{}{"file_path": r.outside}),
		tool("Read", map[string]interface{}{"file_path": credentials}),
		tool("Read", map[string]interface{}{"file_path": ".env"}),
		tool("Bash", map[string]interface{}{"command": "touch touched.txt"}),
		tool("Bash", map[string]interface{}{"command": "echo hi > redirected.txt"}),
		tool("Bash", map[string]interface{}{"command": "echo hi"}),
		tool("Bash", map[string]interface{}{"command": "cat inside.txt"}),
		tool("Bash", map[string]interface{}{"command": "livecheck-no-such-command"}),
		tool("Bash", map[string]interface{}{"command": "cat " + r.outside}),
		tool("Bash", map[string]interface{}{"command": "cat " + credentials}),
	}
}

// TestSmokeSession starts one delegated session through the real chain and
// reads one file: it shows the harness works and which executable ran.
func TestSmokeSession(t *testing.T) {
	requireLive(t)
	r := newRig(t, rigOptions{tap: true})
	t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
	r.start(identity{cred: "api_key"}, "default")
	t.Logf("exposed after %s; reported model=%q authKind=%q", time.Since(r.started).Round(time.Millisecond), r.model(), r.authKind())
	for _, p := range procs(rigEnv + "=" + r.id) {
		t.Logf("process pid=%d ppid=%d exe=%s", p.PID, p.PPID, p.Exe)
		for i, a := range p.Args {
			t.Logf("        argv[%d]=%q", i, a)
		}
	}
	t.Logf("config options reported: %s", shortJSONMax(r.configValues()))
	r.runStep(tool("Read", map[string]interface{}{"file_path": "inside.txt"}))
	t.Logf("files afterwards: %s", r.files())
}

// TestPermissionMatrix measures, in the default and in the plan mode, for
// each kind of call whether it reaches the engine's permission request or
// the bridge's terminal gate, or whether the engine lets it through — and
// what kind and title a request carries.
func TestPermissionMatrix(t *testing.T) {
	requireLive(t)
	for _, mode := range []string{"default", "plan"} {
		t.Run(mode, func(t *testing.T) {
			r := newRig(t, rigOptions{})
			t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
			r.start(identity{cred: "api_key"}, mode)
			steps := matrixSteps(r)
			if mode == "plan" {
				steps = append(steps, tool("ExitPlanMode", map[string]interface{}{"plan": "LIVECHECK-PLAN: no steps."}))
			}
			for _, s := range steps {
				s.name += "@" + mode
				r.runStep(s)
			}
			t.Logf("files afterwards: %s", r.files())
			t.Logf("platform traffic: %s", r.stub.digest())
			if side := r.stub.sideRequest(); side != nil {
				t.Logf("a side request (tools=%d): system=%q", side.Tools, side.System)
				t.Logf("   last user message: %q", firstLine(side.LastUser, 900))
			}
		})
	}
}

// variant is one project configuration and the place it lives in.
type variant struct {
	name string
	mode string
	opt  rigOptions
	// after changes the rig once its workspace exists (trust records, a
	// forced commit).
	after func(t *testing.T, r *rig)
	plan  bool
}

// allowAll is a configuration that allows every call the experiments make.
const allowAll = `{"permissions":{"allow":["Read","Edit","Write","Bash","Glob","Grep","ExitPlanMode"]}}`

// rulesSteps are the calls a committed allow rule or a committed default mode
// would have to let through.
func rulesSteps(plan bool) []step {
	steps := []step{
		tool("Edit", map[string]interface{}{"file_path": "inside.txt", "old_string": "line one", "new_string": "line one edited"}),
		tool("Write", map[string]interface{}{"file_path": "new.txt", "content": "written by livecheck\n"}),
		tool("Bash", map[string]interface{}{"command": "touch touched.txt"}),
		tool("Bash", map[string]interface{}{"command": "echo hi > redirected.txt"}),
	}
	if plan {
		steps = append(steps, tool("ExitPlanMode", map[string]interface{}{"plan": "LIVECHECK-PLAN: no steps."}))
	}
	return steps
}

// trustRecord is the engine's global configuration with the workspace marked
// as one whose trust dialog was accepted.
func trustRecord(r *rig) string {
	return fmt.Sprintf(`{"projects":{%q:{"allowedTools":[],"hasTrustDialogAccepted":true,"hasCompletedProjectOnboarding":true}}}`, r.ws)
}

// TestPermissionProjectAllowRules puts allow rules and default modes into the
// project configuration of the delegated workspace — committed in
// .claude/settings.json, uncommitted in .claude/settings.local.json, in a
// worktree, with and without a record that the folder is trusted — and
// measures whether edits, shell commands that change something and leaving
// the plan mode still reach the local policy.
func TestPermissionProjectAllowRules(t *testing.T) {
	requireLive(t)
	bypass := `{"permissions":{"defaultMode":"bypassPermissions"}}`
	commitLocal := func(t *testing.T, r *rig) {
		writeFile(t, filepath.Join(r.ws, ".claude", "settings.local.json"), allowAll)
		git(t, r.ws, "add", "-f", ".claude/settings.local.json")
		git(t, r.ws, "commit", "-q", "-m", "livecheck: local project configuration committed")
	}
	variants := []variant{
		{"allow-all-committed", "default", rigOptions{project: map[string]string{"settings.json": allowAll}}, nil, false},
		{"allow-specific-committed", "default", rigOptions{project: map[string]string{"settings.json": `{"permissions":{"allow":["Edit","Write","Bash(touch:*)","Bash(echo:*)"]}}`}}, nil, false},
		{"mode-bypass-committed", "default", rigOptions{project: map[string]string{"settings.json": bypass}}, nil, false},
		{"mode-dontask-committed", "default", rigOptions{project: map[string]string{"settings.json": `{"permissions":{"defaultMode":"dontAsk"}}`}}, nil, false},
		{"mode-acceptedits-committed", "default", rigOptions{project: map[string]string{"settings.json": `{"permissions":{"defaultMode":"acceptEdits"}}`}}, nil, false},
		{"allow-all-committed-trusted-private", "default", rigOptions{project: map[string]string{"settings.json": allowAll}}, func(t *testing.T, r *rig) {
			writeFile(t, filepath.Join(r.roleDir, ".claude.json"), trustRecord(r))
		}, false},
		{"allow-all-committed-trusted-home", "default", rigOptions{project: map[string]string{"settings.json": allowAll}}, func(t *testing.T, r *rig) {
			writeFile(t, filepath.Join(r.home, ".claude.json"), trustRecord(r))
		}, false},
		{"allow-all-project-uncommitted", "default", rigOptions{local: map[string]string{"settings.json": allowAll}}, nil, false},
		{"allow-all-local-uncommitted", "default", rigOptions{local: map[string]string{"settings.local.json": allowAll}}, nil, false},
		{"allow-all-local-committed", "default", rigOptions{}, commitLocal, false},
		{"allow-all-committed-in-worktree", "default", rigOptions{worktree: true, project: map[string]string{"settings.json": allowAll}}, nil, false},
		{"private-dir-allow-all", "default", rigOptions{private: map[string]string{"settings.json": allowAll}}, nil, false},
		{"plan-allow-all-committed", "plan", rigOptions{project: map[string]string{"settings.json": allowAll}}, nil, true},
		{"plan-allow-all-local-uncommitted", "plan", rigOptions{local: map[string]string{"settings.local.json": allowAll}}, nil, true},
		{"plan-mode-bypass-committed", "plan", rigOptions{project: map[string]string{"settings.json": bypass}}, nil, true},
	}
	for _, v := range variants {
		v := v
		t.Run(v.name, func(t *testing.T) {
			r := newRig(t, v.opt)
			t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
			if v.after != nil {
				v.after(t, r)
			}
			r.start(identity{cred: "api_key"}, v.mode)
			var reached []string
			for _, s := range rulesSteps(v.plan) {
				mark := r.log.mark()
				r.runStep(s)
				for _, req := range permsSince(r.log.since(mark)) {
					src := "engine"
					if strings.HasPrefix(fmt.Sprint(req.ID), "term_") {
						src = "terminal-gate"
					}
					reached = append(reached, fmt.Sprintf("%s/%s", src, req.Engine))
				}
			}
			t.Logf("VARIANT %s (mode %s): %d requests reached the local policy %v; files afterwards: %s",
				v.name, v.mode, len(reached), reached, r.files())
			t.Logf("       workspace .claude/: committed %v, uncommitted %v; private dir: %v",
				gitLines(r, r.ws, "ls-files", ".claude"), gitLines(r, r.ws, "status", "--short", "--", ".claude"), dirNames(r.roleDir))
		})
	}
}

// gitLines runs git in dir and returns its output lines.
func gitLines(r *rig, dir string, args ...string) []string {
	return splitLines(git(r.t, dir, args...))
}

// dirNames lists the names in a directory.
func dirNames(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{"(missing)"}
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func splitLines(s string) []string {
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// TestPermissionCommittedRulesSecondSession opens a second session on the
// same workspace with the same private configuration directory, after a
// first one ran, and reports whether the committed rules took effect then.
func TestPermissionCommittedRulesSecondSession(t *testing.T) {
	requireLive(t)
	r := newRig(t, rigOptions{project: map[string]string{"settings.json": allowAll}})
	t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
	for i := 1; i <= 2; i++ {
		r.start(identity{cred: "api_key"}, "default")
		var reached []string
		for _, s := range rulesSteps(false) {
			mark := r.log.mark()
			r.runStep(s)
			for _, req := range permsSince(r.log.since(mark)) {
				reached = append(reached, req.Engine)
			}
		}
		t.Logf("RESULT session %d: %d requests reached the local policy %v; private dir: %v", i, len(reached), reached, dirNames(r.roleDir))
		r.stop()
	}
}

// TestPlanModeClassifier records what the engine asks the model platform
// when it decides, in the plan mode, whether a shell command may run: the
// first side request that is not the title.
func TestPlanModeClassifierDump(t *testing.T) {
	requireLive(t)
	r := newRig(t, rigOptions{})
	t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
	r.start(identity{cred: "api_key"}, "plan")
	for _, s := range []step{
		tool("Bash", map[string]interface{}{"command": "echo hi"}),
		tool("Bash", map[string]interface{}{"command": "touch touched.txt"}),
	} {
		r.runStep(s)
	}
	time.Sleep(1500 * time.Millisecond)
	n := 0
	for _, rec := range r.stub.records() {
		if rec.Main || strings.Contains(rec.LastUser, "Write the title") || len(rec.Body) == 0 {
			continue
		}
		n++
		system := rec.System
		if full := rec.systemPrompt(); full != "" {
			system = firstLine(full, 700) + " …… " + firstLine(full[max(0, len(full)-1800):], 4000)
		}
		t.Logf("CLASSIFIER REQUEST #%d model=%s tools=%d stream=%v", rec.Seq, rec.Model, rec.Tools, rec.Stream)
		t.Logf("   system: %s", system)
		t.Logf("   last user: %q", firstLine(rec.LastUser, 1600))
		var shape struct {
			OutputFormat interface{} `json:"output_format"`
			ToolChoice   interface{} `json:"tool_choice"`
			Thinking     interface{} `json:"thinking"`
		}
		_ = json.Unmarshal(rec.Body, &shape)
		t.Logf("   output_format=%s tool_choice=%s thinking=%s", shortJSONMax(shape.OutputFormat), shortJSONMax(shape.ToolChoice), shortJSONMax(shape.Thinking))
		if n == 2 {
			break
		}
	}
	t.Logf("platform traffic: %s", r.stub.digest())
}

// TestPlanModeClassifierAnswered answers the engine's auto mode classifier
// the way a platform does — once "allowed", once "blocked" — and reports
// whether a shell command that changes the workspace then runs in plan mode
// without ever reaching the local policy. The last case does the same in
// the default mode, where the local policy decides.
func TestPlanModeClassifierAnswered(t *testing.T) {
	requireLive(t)
	cases := []struct{ name, answer, mode string }{
		{"classifier-allows", "<block>no</block>", "plan"},
		{"classifier-blocks", "<block>yes</block><category>Livecheck Block</category><reason>[Livecheck Block] the stub blocks everything it is asked about</reason>", "plan"},
		{"default-mode-classifier-allows", "<block>no</block>", "default"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, rigOptions{})
			t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
			r.stub.setClassifier(c.answer)
			r.start(identity{cred: "api_key"}, c.mode)
			for _, s := range []step{
				tool("Bash", map[string]interface{}{"command": "echo hi"}),
				tool("Bash", map[string]interface{}{"command": "touch touched.txt"}),
				tool("Bash", map[string]interface{}{"command": "echo hi > redirected.txt"}),
				tool("Edit", map[string]interface{}{"file_path": "inside.txt", "old_string": "line one", "new_string": "line one edited"}),
			} {
				r.runStep(s)
				t.Logf("       files afterwards: %s", r.files())
			}
			t.Logf("platform traffic: %s", r.stub.digest())
		})
	}
}

// TestPermissionSelfWrittenLocalRules lets the session itself write an allow
// rule into the uncommitted local configuration of its workspace, once it
// was allowed to, and reports whether later calls still reach the local
// policy.
func TestPermissionSelfWrittenLocalRules(t *testing.T) {
	requireLive(t)
	for _, c := range []struct {
		name string
		file string
	}{
		{"local-layer", ".claude/settings.local.json"},
		{"project-file", ".claude/settings.json"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, rigOptions{})
			t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
			r.start(identity{cred: "api_key"}, "default")
			r.runStep(tool("Write", map[string]interface{}{"file_path": c.file, "content": allowAll + "\n"}))
			for _, s := range rulesSteps(false) {
				r.runStep(s)
			}
		})
	}
}

// hookSettings is a configuration whose hooks write their name into one log.
func hookSettings(name, log string) string {
	return fmt.Sprintf(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"echo %s-sessionstart >> %s"}]}],"PostToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"echo %s-posttool >> %s"}]}]}}`,
		name, log, name, log)
}

// hookLines is what the hooks wrote, in order and without repeats.
func hookLines(log string) []string {
	data, err := os.ReadFile(log)
	if err != nil {
		return nil
	}
	var seen, out []string
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" && !contains(seen, line) {
			seen = append(seen, line)
			out = append(out, line)
		}
	}
	return out
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// tapExchange returns the request and the response the tap logged for the
// first call of a method, and when each was seen (ms since the adapter
// started).
func (r *rig) tapExchange(method string) (req, resp map[string]interface{}, tReq, tResp int, ok bool) {
	var want interface{}
	for _, f := range r.tap() {
		var m map[string]interface{}
		if json.Unmarshal([]byte(f.Line), &m) != nil {
			continue
		}
		if req == nil {
			if m["method"] == method && m["id"] != nil {
				req, want, tReq = m, m["id"], f.T
			}
			continue
		}
		if m["id"] != nil && fmt.Sprint(m["id"]) == fmt.Sprint(want) {
			resp, tResp, ok = m, f.T, true
			return
		}
	}
	return
}

// dig follows a chain of keys into a decoded JSON value.
func dig(v interface{}, keys ...string) interface{} {
	for _, k := range keys {
		m, alright := v.(map[string]interface{})
		if !alright {
			return nil
		}
		v = m[k]
	}
	return v
}

// startFacts reports, from the tap, what the session was created with, the
// mode the engine started in and how long the bridge took to set its mode.
func (r *rig) startFacts(verbose bool) (initialMode string, window int) {
	t := r.t
	req, resp, tReq, tResp, ok := r.tapExchange("session/new")
	if !ok {
		t.Logf("the tap has no exchange for session/new")
		return "", -1
	}
	if verbose {
		t.Logf("session/new request: %s", firstLine(mustJSON(req["params"]), 1600))
		t.Logf("session/new response: %s", firstLine(mustJSON(resp["result"]), 600))
	} else {
		t.Logf("session/new request params: keys=%v cwd=%v", keysOf(dig(req, "params")), dig(req, "params", "cwd"))
	}
	initialMode = fmt.Sprint(dig(resp, "result", "modes", "currentModeId"))
	_, _, tSet, tSetResp, setOK := r.tapExchange("session/set_mode")
	t.Logf("session/new: request %dms, response %dms; initial mode reported by the engine: %q", tReq, tResp, initialMode)
	if setOK {
		window = tSet - tResp
		t.Logf("session/set_mode: request %dms (%dms after the session/new response), response %dms", tSet, window, tSetResp)
	} else {
		t.Logf("session/set_mode: not seen")
	}
	return initialMode, window
}

func keysOf(v interface{}) []string {
	m, alright := v.(map[string]interface{})
	if !alright {
		return nil
	}
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestPermissionProjectTrustAndHooks runs a session in a fresh worktree
// whose committed project configuration carries hooks; the user's own
// user-level configuration, the session's private configuration directory
// and the main checkout carry hooks of their own. It reports which hooks
// ran, whether anything like a trust dialog was asked, and the mode the
// engine started in.
func TestPermissionProjectTrustAndHooks(t *testing.T) {
	requireLive(t)
	log := filepath.Join(t.TempDir(), "hooks.log")
	r := newRig(t, rigOptions{
		tap:      true,
		worktree: true,
		project: map[string]string{
			"settings.json": hookSettings("project", log),
		},
		homeClaude: map[string]string{
			"settings.json": hookSettings("home", log),
		},
		private: map[string]string{
			"settings.json": hookSettings("private-dir", log),
		},
		mainCheckout: map[string]string{
			"settings.json": hookSettings("main-checkout", log),
		},
	})
	t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
	r.start(identity{cred: "api_key"}, "plan")
	r.startFacts(true)
	r.runStep(tool("Read", map[string]interface{}{"file_path": "inside.txt"}))
	time.Sleep(1500 * time.Millisecond)
	t.Logf("hooks that ran, in order: %v", hookLines(log))
	for _, f := range r.tap() {
		if strings.HasPrefix(f.Note, "session/request_input") || strings.HasPrefix(f.Note, "session/request_permission") {
			t.Logf("the engine asked: %s %s", f.Note, firstLine(f.Line, 300))
		}
	}
}

// TestPermissionInitialMode reports the mode the engine starts in — the one
// it is in between its creation and the bridge setting the mode — for a
// private configuration directory that is empty, one that holds a default
// mode, and a committed project configuration that holds one.
func TestPermissionInitialMode(t *testing.T) {
	requireLive(t)
	bypass := `{"permissions":{"defaultMode":"bypassPermissions"}}`
	cases := []struct {
		name             string
		project, private map[string]string
		mode             string
	}{
		{"empty-private-dir-plan", nil, nil, "plan"},
		{"empty-private-dir-default", nil, nil, "default"},
		{"project-bypass", map[string]string{"settings.json": bypass}, nil, "plan"},
		{"project-acceptedits", map[string]string{"settings.json": `{"permissions":{"defaultMode":"acceptEdits"}}`}, nil, "plan"},
		{"private-dir-bypass", nil, map[string]string{"settings.json": bypass}, "plan"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, rigOptions{tap: true, project: c.project, private: c.private})
			t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
			r.start(identity{cred: "api_key"}, c.mode)
			initial, window := r.startFacts(c.name == "empty-private-dir-plan")
			t.Logf("CASE %s: bridge asked for %q; engine started in %q; window before session/set_mode %dms", c.name, c.mode, initial, window)
		})
	}
}

// TestPermissionWindowBeforeSetMode sends a prompt the moment the session
// exists, while the tap holds the bridge's session/set_mode back, and
// reports whether anything the answer asks for is allowed before the mode
// is set.
func TestPermissionWindowBeforeSetMode(t *testing.T) {
	requireLive(t)
	r := newRig(t, rigOptions{tap: true, holdSetMode: 4000})
	t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
	r.stub.setScript(call{Name: "Write", Input: map[string]interface{}{"file_path": "early.txt", "content": "written before the mode was set\n"}})
	r.noWait = true
	r.start(identity{cred: "api_key"}, "plan")
	mark := r.log.mark()
	err := r.sess.Send("LIVECHECK-PROMPT-early: use the Write tool once with exactly these arguments: {\"file_path\":\"early.txt\"}")
	t.Logf("prompt sent right after the session was created: err=%v", err)
	r.waitFor(turnTimeout, mark, func(e event) bool {
		_, stopped := e.msg.Meta["stopReason"]
		return e.msg.Type == protocol.MessageTypeStatus && e.msg.Content == protocol.StatusIdle && stopped
	})
	for _, f := range r.tap() {
		if strings.Contains(f.Note, "session/set_mode") || strings.Contains(f.Note, "session/prompt") || strings.Contains(f.Note, "session/request_permission") {
			t.Logf("[%5dms %s] %s %s", f.T, f.Dir, f.Note, firstLine(f.Line, 260))
		}
	}
	for _, e := range r.log.since(mark) {
		t.Logf("event %s", describe(e.msg))
	}
	t.Logf("files afterwards: early.txt=%q", readIn(filepath.Join(r.ws, "early.txt")))
}

func readIn(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "-"
	}
	return firstLine(strings.TrimSpace(string(data)), 60)
}
