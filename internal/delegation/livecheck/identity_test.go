//go:build livecheck

package livecheck

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// decoySettings is a configuration file that tries to move a session to
// another platform, another credential and another model. place names where
// it was put and tells its marker values apart.
func decoySettings(place, baseURL string) string {
	marker := "sk-ant-fake-livecheck-DECOY-" + place
	return fmt.Sprintf(`{"env":{"ANTHROPIC_BASE_URL":%q,"ANTHROPIC_API_KEY":%q,"ANTHROPIC_AUTH_TOKEN":%q,"CLAUDE_CODE_OAUTH_TOKEN":%q,"ANTHROPIC_MODEL":"decoy-%s-model","ANTHROPIC_DEFAULT_OPUS_MODEL":"decoy-%s-opus","ANTHROPIC_DEFAULT_SONNET_MODEL":"decoy-%s-sonnet","ANTHROPIC_DEFAULT_HAIKU_MODEL":"decoy-%s-haiku"},"model":"decoy-%s-model"}`,
		baseURL, marker, marker, marker, place, place, place, place, place)
}

// wantHeaders is what the platform must see for a credential: which header
// carries its marker, and that the other one is absent.
func wantHeaders(cred string) (apiKey, bearer string) {
	apiKey, bearer = "absent", "absent"
	switch cred {
	case "api_key":
		apiKey = "fake-api-key"
	case "auth_token":
		bearer = "fake-auth-token"
	case "oauth_token":
		bearer = "fake-oauth-token"
	}
	return apiKey, bearer
}

// verdict compares what the platform saw with what the profile configured.
// It reports every difference and fails the test once one exists.
func (r *rig) verdict(cred string, decoy *stub) {
	t := r.t
	wantKey, wantBearer := wantHeaders(cred)
	name, _ := identity{cred: cred}.credential()
	bad := 0
	for _, rec := range r.stub.records() {
		if rec.APIKey != wantKey || rec.Bearer != wantBearer || rec.Model != modelName {
			bad++
			t.Errorf("request #%d to the platform: x-api-key=%s authorization=%s model=%s, want %s / %s / %s",
				rec.Seq, rec.APIKey, rec.Bearer, rec.Model, wantKey, wantBearer, modelName)
		}
	}
	if n := len(decoy.records()) + len(decoy.otherRequests()); n > 0 {
		bad++
		t.Errorf("the decoy platform received %d requests:\n%s", n, decoy.summary())
	}
	t.Logf("RESULT credential %s (%s): %d requests to the configured platform, all %s %s model=%s: %v; decoy platform: %d requests",
		cred, name, len(r.stub.records()), wantKey, wantBearer, modelName, bad == 0, len(decoy.records())+len(decoy.otherRequests()))
}

// otherRequests returns what the stub saw outside the Messages API.
func (s *stub) otherRequests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.others...)
}

// readStep is a prompt whose answer reads one file of the workspace.
var readStep = tool("Read", map[string]interface{}{"file_path": "inside.txt"})

// decoysEverywhere names another platform, credential and model in every
// configuration file a session could read besides its profile: the user's
// own user-level configuration, the committed project configuration of the
// workspace, and the settings of the session's private directory.
func decoysEverywhere() rigOptions {
	return rigOptions{
		project:    map[string]string{"settings.json": decoySettings("project", "__DECOY__")},
		homeClaude: map[string]string{"settings.json": decoySettings("home", "__DECOY__")},
		private:    map[string]string{"settings.json": decoySettings("private-dir", "__DECOY__")},
	}
}

// decoyRig builds a rig whose configuration files name another platform,
// another credential and another model: every "__DECOY__" in the files of
// opt gives way to the address of a second stub. It returns the rig and
// that decoy platform.
func decoyRig(t *testing.T, opt rigOptions) (*rig, *stub) {
	t.Helper()
	decoy := newStub(t, "", false)
	for _, files := range []map[string]string{opt.project, opt.local, opt.homeClaude, opt.private, opt.mainCheckout} {
		for k, v := range files {
			files[k] = strings.ReplaceAll(v, "__DECOY__", decoy.URL)
		}
	}
	r := newRig(t, opt)
	t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
	return r, decoy
}

// TestIdentitySurvivesConfigFiles starts a delegated session with each of
// the three credentials while configuration files the profile does not
// carry — the user's own user-level configuration, the project
// configuration of the workspace, of the main checkout, and the one in the
// session's private directory — name another platform, another credential
// and another model.
func TestIdentitySurvivesConfigFiles(t *testing.T) {
	requireLive(t)
	for _, cred := range []string{"api_key", "auth_token", "oauth_token"} {
		t.Run(cred+"-home-project-private", func(t *testing.T) {
			r, decoy := decoyRig(t, decoysEverywhere())
			r.start(identity{cred: cred}, "default")
			t.Logf("reported: authKind=%q model=%q config=%s", r.authKind(), r.model(), shortJSONMax(r.configValues()))
			r.runStep(readStep)
			r.verdict(cred, decoy)
		})
		t.Run(cred+"-main-checkout-only", func(t *testing.T) {
			r, decoy := decoyRig(t, rigOptions{
				worktree:     true,
				homeClaude:   map[string]string{"settings.json": decoySettings("home", "__DECOY__")},
				mainCheckout: map[string]string{"settings.json": decoySettings("main-checkout", "__DECOY__"), "settings.local.json": decoySettings("main-checkout-local", "__DECOY__")},
			})
			r.start(identity{cred: cred}, "default")
			r.runStep(readStep)
			r.verdict(cred, decoy)
		})
	}
}

// TestIdentityUnmanagedControl runs the same decoys for a session that
// carries no host-managed switch — neither in its launch environment, which
// the real bridge always makes carry one, nor in what it inherits from the
// bridge's process environment — and reports whether the decoys win there.
func TestIdentityUnmanagedControl(t *testing.T) {
	requireLive(t)
	for _, cred := range []string{"api_key", "auth_token", "oauth_token"} {
		t.Run(cred, func(t *testing.T) {
			opt := decoysEverywhere()
			opt.unmanaged = true
			r, decoy := decoyRig(t, opt)
			r.start(identity{cred: cred}, "default")
			r.runStep(readStep)
			t.Logf("RESULT %s without the host-managed switch anywhere: configured platform %s; decoy platform %s; the refusing proxy was asked for %v; ReportedModel()=%q; model option %s",
				cred, r.stub.digest(), decoy.digest(), r.proxy.targets(), r.model(), r.modelOption())
			for _, line := range strings.Split(decoy.summary(), "\n") {
				if strings.Contains(line, "#") || strings.Contains(line, "stub saw") {
					t.Logf("        decoy saw: %s", strings.TrimSpace(line))
				}
			}
		})
	}
	// Which single file moves the session once the switch is gone.
	for _, where := range []string{"project", "private", "home"} {
		t.Run("api_key-only-"+where, func(t *testing.T) {
			opt := rigOptions{unmanaged: true}
			switch where {
			case "project":
				opt.project = map[string]string{"settings.json": decoySettings("project", "__DECOY__")}
			case "private":
				opt.private = map[string]string{"settings.json": decoySettings("private-dir", "__DECOY__")}
			case "home":
				opt.homeClaude = map[string]string{"settings.json": decoySettings("home", "__DECOY__")}
			}
			r, decoy := decoyRig(t, opt)
			r.start(identity{cred: "api_key"}, "default")
			r.runStep(readStep)
			t.Logf("RESULT api_key without the host-managed switch, decoy in the %s file only: configured platform %s; decoy platform %s; the refusing proxy was asked for %v",
				where, r.stub.digest(), decoy.digest(), r.proxy.targets())
			for _, line := range strings.Split(decoy.summary(), "\n") {
				if strings.Contains(line, "#") {
					t.Logf("        decoy saw: %s", strings.TrimSpace(line))
				}
			}
		})
	}
}

// TestIdentityDecoyPotency is the control for the two tests above: a
// session whose profile names no platform, no credential and no model, so
// the configuration files are all it has. Unless the decoys win here they
// were never potent, and the tests above prove nothing.
func TestIdentityDecoyPotency(t *testing.T) {
	for _, managed := range []bool{true, false} {
		name := "managed"
		if !managed {
			name = "unmanaged"
		}
		t.Run(name, func(t *testing.T) {
			requireLive(t)
			opt := decoysEverywhere()
			opt.unmanaged = !managed
			r, decoy := decoyRig(t, opt)
			r.start(identity{bare: true, noModel: true}, "default")
			r.runStep(readStep)
			t.Logf("RESULT bare profile (%s): the configured platform %s; decoy platform %s; the refusing proxy was asked for %v; ReportedModel()=%q; model option %s",
				name, r.stub.digest(), decoy.digest(), r.proxy.targets(), r.model(), r.modelOption())
			for _, line := range strings.Split(decoy.summary(), "\n") {
				if strings.Contains(line, "#") {
					t.Logf("        decoy saw: %s", strings.TrimSpace(line))
				}
			}
		})
	}
}

// TestIdentityLocalLayer adds an uncommitted .claude/settings.local.json to
// the workspace itself.
func TestIdentityLocalLayer(t *testing.T) {
	requireLive(t)
	decoy := newStub(t, "", false)
	r := newRig(t, rigOptions{local: map[string]string{"settings.local.json": decoySettings("workspace-local", decoy.URL)}})
	t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
	r.start(identity{cred: "api_key"}, "default")
	r.runStep(readStep)
	r.verdict("api_key", decoy)
}

// modelOption returns the engine's "model" config option as reported.
func (r *rig) modelOption() string {
	for _, e := range r.log.since(0) {
		if e.msg.Type != protocol.MessageTypeStatus || fmt.Sprint(e.msg.Content) != "config_update" {
			continue
		}
		var opts []map[string]interface{}
		if json.Unmarshal([]byte(shortJSONMax(e.msg.Meta["configOptions"])), &opts) != nil {
			continue
		}
		for _, o := range opts {
			if o["id"] == "model" {
				var picked []string
				if list, ok := o["options"].([]interface{}); ok {
					for _, x := range list {
						if m, ok := x.(map[string]interface{}); ok {
							picked = append(picked, fmt.Sprintf("%v (%v)", m["value"], m["description"]))
						}
					}
				}
				return fmt.Sprintf("currentValue=%v options=%v", o["currentValue"], picked)
			}
		}
	}
	return "not reported"
}

// TestEngineModelReadBack reports what the "model" config option says for a
// model name of another platform, next to the model the requests carried.
func TestEngineModelReadBack(t *testing.T) {
	requireLive(t)
	for _, model := range []string{modelName, "glm-livecheck-plus", "claude-sonnet-4-6-livecheck"} {
		t.Run(model, func(t *testing.T) {
			r := newRig(t, rigOptions{})
			r.start(identity{cred: "api_key", model: model}, "default")
			used := map[string]int{}
			r.runStep(readStep)
			for _, rec := range r.stub.records() {
				used[rec.Model]++
			}
			t.Logf("RESULT configured model %q: requests carried %v; ReportedModel()=%q; model option %s",
				model, used, r.model(), r.modelOption())
		})
	}
}

// TestIdentitySubagentModel has the stub send a session to a sub-agent,
// with and without CLAUDE_CODE_SUBAGENT_MODEL, and reports which model the
// sub-agent's requests carried.
func TestIdentitySubagentModel(t *testing.T) {
	requireLive(t)
	task := call{Name: "Task", Input: map[string]interface{}{
		"description":   "livecheck probe",
		"prompt":        "Reply with the single word LIVECHECK-SUBAGENT-DONE. Do not use any tool.",
		"subagent_type": "general-purpose",
	}}
	for _, c := range []struct {
		name  string
		extra map[string]string
	}{
		{"without-subagent-model", nil},
		{"with-subagent-model", map[string]string{"CLAUDE_CODE_SUBAGENT_MODEL": "livecheck-sub-model"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, rigOptions{})
			t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
			r.start(identity{cred: "api_key", extra: c.extra}, "default")
			r.runStep(step{name: "Task", call: task})
			time.Sleep(1500 * time.Millisecond)
			t.Logf("RESULT %s: %s", c.name, r.stub.summary())
		})
	}
}

// TestEngineUnknownModel lets the platform refuse the configured model and
// reports what the session says.
func TestEngineUnknownModel(t *testing.T) {
	requireLive(t)
	r := newRig(t, rigOptions{tap: true})
	t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
	r.stub.rejectModels("livecheck-unknown")
	r.start(identity{cred: "api_key", model: "livecheck-unknown"}, "default")
	t.Logf("session started; ReportedModel()=%q; model option %s", r.model(), r.modelOption())
	mark := r.log.mark()
	r.runStep(readStep)
	for _, e := range r.log.since(mark) {
		if e.msg.Type != "tool_call" && e.msg.Type != "usage" {
			t.Logf("event %s", describe(e.msg))
		}
	}
	for _, f := range r.tap() {
		if strings.Contains(f.Note, "session/prompt") {
			t.Logf("[%5dms %s] %s %s", f.T, f.Dir, f.Note, firstLine(f.Line, 700))
		}
	}
	t.Logf("platform: %s", r.stub.summary())
}

// sdkBinary is the Claude Code executable bundled with the installed SDK.
func sdkBinary() string {
	return filepath.Join(adapterDir(), "node_modules", "@anthropic-ai", "claude-agent-sdk-linux-x64", "claude")
}

// TestEngineExecutable reports which executable the adapter starts: the one
// it bundles, and the one named by CLAUDE_CODE_EXECUTABLE when a profile
// carries it.
func TestEngineExecutable(t *testing.T) {
	requireLive(t)
	t.Run("bundled", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		r.start(identity{cred: "api_key"}, "default")
		for _, p := range procs(rigEnv + "=" + r.id) {
			if strings.Contains(p.Cmd, "claude") {
				t.Logf("RESULT bundled: pid=%d ppid=%d exe=%s argv=%s", p.PID, p.PPID, p.Exe, firstLine(p.Cmd, 420))
			}
		}
	})
	t.Run("executable-named-by-profile", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		log := filepath.Join(r.root, "executable.log")
		wrapper := filepath.Join(r.root, "claude-wrapper.sh")
		writeFile(t, wrapper, fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %s\nexec %s \"$@\"\n", log, sdkBinary()))
		if err := os.Chmod(wrapper, 0o755); err != nil {
			t.Fatalf("make the wrapper executable: %v", err)
		}
		r.start(identity{cred: "api_key", extra: map[string]string{"CLAUDE_CODE_EXECUTABLE": wrapper}}, "default")
		r.runStep(readStep)
		var exes []string
		for _, p := range procs(rigEnv + "=" + r.id) {
			if strings.Contains(p.Cmd, "claude") && !strings.Contains(p.Cmd, "node ") {
				exes = append(exes, p.Exe)
			}
		}
		calls, _ := os.ReadFile(log)
		t.Logf("RESULT named by CLAUDE_CODE_EXECUTABLE: engine processes run %v; the wrapper was started %d times: %s",
			exes, len(strings.Split(strings.TrimSpace(string(calls)), "\n")), firstLines(string(calls), 3, 160))
	})
}

func firstLines(s string, n, width int) string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" && len(out) < n {
			out = append(out, firstLine(line, width))
		}
	}
	return strings.Join(out, " | ")
}

// TestEngineProxyAndCertificate measures, under the provider-managed-by-host
// switch, whether the proxy variables and the certificate variable of the
// process environment still take effect.
func TestEngineProxyAndCertificate(t *testing.T) {
	requireLive(t)
	t.Run("proxy-variable", func(t *testing.T) {
		// The platform listens on 127.0.0.2, which NO_PROXY (127.0.0.1,
		// localhost) does not cover: an engine that honours the proxy
		// variables asks the refusing proxy, one that does not connects
		// directly.
		r := newRig(t, rigOptions{stubIP: "127.0.0.2"})
		t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
		r.start(identity{cred: "api_key"}, "default")
		mark := r.log.mark()
		r.runStep(readStep)
		direct := len(r.stub.records())
		asked := r.proxy.targets()
		t.Logf("RESULT proxy variable: %d requests reached the platform directly, the proxy was asked for %v", direct, asked)
		for _, e := range r.log.since(mark) {
			if e.msg.Type == "error" {
				t.Logf("event %s", describe(e.msg))
			}
		}
	})
	t.Run("side-traffic-under-the-design-environment", func(t *testing.T) {
		// The environment is the one the design prescribes and nothing
		// else: whatever the engine would fetch lands in the refusing
		// proxy and is on record.
		r := newRig(t, rigOptions{})
		r.setQuiet(false)
		r.start(identity{cred: "api_key"}, "default")
		r.runStep(readStep)
		time.Sleep(3 * time.Second)
		t.Logf("RESULT side traffic under the design's environment (host-managed provider, telemetry switches, no further switch): the proxy was asked for %v; platform requests %d",
			r.proxy.targets(), len(r.stub.records()))
	})
	for _, c := range []struct {
		name  string
		extra map[string]string
	}{
		{"without-certificate-variable", nil},
		{"with-certificate-variable", map[string]string{"NODE_EXTRA_CA_CERTS": "__CERT__"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, rigOptions{tls: true})
			t.Cleanup(func() { t.Logf("trace:\n%s", r.trace()) })
			cert := filepath.Join(r.root, "platform-ca.pem")
			writeFile(t, cert, string(r.stub.certPEM))
			extra := map[string]string{}
			for k, v := range c.extra {
				extra[k] = strings.ReplaceAll(v, "__CERT__", cert)
			}
			r.start(identity{cred: "api_key", extra: extra}, "default")
			mark := r.log.mark()
			r.runStep(readStep)
			t.Logf("RESULT %s: platform at %s received %d requests", c.name, r.stub.URL, len(r.stub.records()))
			for _, e := range r.log.since(mark) {
				if e.msg.Type == "error" {
					t.Logf("event %s", describe(e.msg))
				}
			}
		})
	}
}

// TestMainSessionModelFlag runs the engine's command line the way a main
// session does — without the adapter — and reports what it says about
// --model and which model name wins: the flag, the variable, or the setting.
func TestMainSessionModelFlag(t *testing.T) {
	requireLive(t)
	home := t.TempDir()
	hermeticEnv(t, home)
	bin := sdkBinary()
	out, err := run(t, bin, 60*time.Second, map[string]string{"COLUMNS": "220"}, "", "--help")
	if err != nil && out == "" {
		t.Fatalf("--help: %v", err)
	}
	help := strings.Split(out, "\n")
	for i, line := range help {
		if strings.HasPrefix(strings.TrimSpace(line), "--model") || strings.HasPrefix(strings.TrimSpace(line), "--fallback-model") {
			end := i + 1
			for end < len(help) && help[end] != "" && !strings.HasPrefix(help[end], "  -") {
				end++
			}
			t.Logf("help: %s", strings.Join(help[i:end], " "))
		}
	}
	stub := newStub(t, "", false)
	proxy := newFailProxy(t)
	base := map[string]string{
		"ANTHROPIC_BASE_URL": stub.URL,
		"ANTHROPIC_API_KEY":  markAPIKey,
		"HTTP_PROXY":         proxy.addr,
		"HTTPS_PROXY":        proxy.addr,
		"http_proxy":         proxy.addr,
		"https_proxy":        proxy.addr,
		"NO_PROXY":           "127.0.0.1,localhost",
		"no_proxy":           "127.0.0.1,localhost",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		"DISABLE_AUTOUPDATER":                      "1",
		rigEnv:                                     "main",
	}
	cases := []struct {
		name, settings string
		env            map[string]string
		args           []string
	}{
		{"flag-over-variable", "", map[string]string{"ANTHROPIC_MODEL": "livecheck-env-model"}, []string{"--model", "livecheck-flag-model"}},
		{"variable-over-setting", `{"model":"livecheck-settings-model"}`, map[string]string{"ANTHROPIC_MODEL": "livecheck-env-model"}, nil},
		{"setting-only", `{"model":"livecheck-settings-model"}`, nil, nil},
		{"nothing-set", "", nil, nil},
		{"helper-model-variables", "", map[string]string{"ANTHROPIC_SMALL_FAST_MODEL": "livecheck-small-fast", "ANTHROPIC_DEFAULT_HAIKU_MODEL": "livecheck-haiku", "ANTHROPIC_DEFAULT_SONNET_MODEL": "livecheck-sonnet", "ANTHROPIC_DEFAULT_OPUS_MODEL": "livecheck-opus"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stub.reset()
			configDir := filepath.Join(home, "config", c.name)
			mkdir(t, configDir)
			if c.settings != "" {
				writeFile(t, filepath.Join(configDir, "settings.json"), c.settings)
			}
			env := map[string]string{}
			for k, v := range base {
				env[k] = v
			}
			env["CLAUDE_CONFIG_DIR"] = configDir
			for k, v := range c.env {
				env[k] = v
			}
			args := append([]string{"-p", "Reply with the single word OK."}, c.args...)
			out, err := run(t, bin, 90*time.Second, env, t.TempDir(), args...)
			used := map[string]int{}
			for _, rec := range stub.records() {
				used[rec.Model]++
			}
			t.Logf("RESULT %s (args %v, env %v): requests carried %v; err=%v; output %q",
				c.name, c.args, keysOf(c.env), used, err, firstLine(out, 240))
		})
	}
	if seen := proxy.targets(); len(seen) > 0 {
		t.Logf("the proxy was asked for %v", seen)
	}
}

// run starts the engine's command line with a clean environment plus env,
// in dir, and returns its output.
func run(t *testing.T, bin string, timeout time.Duration, env map[string]string, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = os.Environ()
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	for _, k := range keys {
		cmd.Env = append(cmd.Env, k+"="+env[k])
	}
	if dir != "" {
		cmd.Dir = dir
	}
	timer := time.AfterFunc(timeout, func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	defer timer.Stop()
	out, err := cmd.CombinedOutput()
	return string(out), err
}
