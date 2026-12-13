package claudecode

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// The adapter is the engine contract.
var _ engine.Engine = (*Engine)(nil)

// profileVars builds the variables of an identity profile with one credential.
func profileVars(credential, baseURL, extra map[string]string) map[string]string {
	vars := map[string]string{}
	for k, v := range credential {
		vars[k] = v
	}
	for k, v := range baseURL {
		vars[k] = v
	}
	for k, v := range extra {
		vars[k] = v
	}
	return vars
}

// Spec delegation-settings scenario "四个角色配法相同": every role is launched
// the same way — the profile's variables, the switches that make the session
// honour them, the private config directory and the model pins.
func TestLaunchEnvIsTheSameRecipeForEveryRole(t *testing.T) {
	e := New()
	roles := []struct {
		role    string
		vars    map[string]string
		model   string
		baseURL string
	}{
		{"implementer", profileVars(map[string]string{"ANTHROPIC_API_KEY": "k-executor"}, map[string]string{"ANTHROPIC_BASE_URL": "https://glm.example.com/api"}, nil), "glm-5.4", "https://glm.example.com/api"},
		{"reviewer", profileVars(map[string]string{"ANTHROPIC_AUTH_TOKEN": "t-reviewer"}, map[string]string{"ANTHROPIC_BASE_URL": "https://gateway.example.com"}, nil), "claude-opus-5-5", "https://gateway.example.com"},
		{"acceptor", profileVars(map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "o-acceptor"}, nil, map[string]string{"ANTHROPIC_CUSTOM_HEADERS": "x-a: b"}), "claude-sonnet-5-5", ""},
	}
	for _, r := range roles {
		configDir := filepath.Join("/records", "dl-a1b2c3", "claude-config", r.role)
		logDir := filepath.Join("/records", "dl-a1b2c3", "engine-log", r.role)
		got := e.LaunchEnv(engine.LaunchInput{Profile: engine.Profile{ID: "p-" + r.role, Vars: r.vars}, Model: r.model, ConfigDir: configDir, LogDir: logDir})

		want := map[string]string{}
		for k, v := range r.vars {
			want[k] = v
		}
		want["CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST"] = "1"
		want["DISABLE_TELEMETRY"] = "1"
		want["DISABLE_ERROR_REPORTING"] = "1"
		// A session talks to its platform and to nobody else: without this
		// switch the engine still tries its maker's own host (measured
		// 2026-11-28).
		want["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"] = "1"
		// No role writes memory notes: the policy refuses them and the
		// session wastes time retrying.
		want["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] = "1"
		want["CLAUDE_CONFIG_DIR"] = configDir
		want["CLAUDE_AGENT_LOGS"] = logDir
		for _, k := range modelPins {
			want[k] = r.model
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: LaunchEnv =\n%v\nwant\n%v", r.role, got, want)
		}
		for _, k := range modelPins {
			if got[k] != r.model {
				t.Errorf("%s: %s = %q, want the configured model", r.role, k, got[k])
			}
		}
		if r.baseURL != "" && got["ANTHROPIC_BASE_URL"] != r.baseURL {
			t.Errorf("%s: interface address = %q, want the profile's", r.role, got["ANTHROPIC_BASE_URL"])
		}
		if _, ok := got["_meta"]; ok {
			t.Errorf("%s: nothing engine-private may travel under _meta", r.role)
		}
	}
}

// Spec delegated-session scenario "本机登录与用户级配置改不了委托会话的平台、凭据与模型":
// the model pins and the switches win over profile variables of the same name,
// so nothing in the profile can move the session to another model or platform.
func TestLaunchEnvPutsModelPinsAndSwitchesAfterTheProfile(t *testing.T) {
	e := New()
	vars := profileVars(map[string]string{"ANTHROPIC_API_KEY": "k"}, nil, map[string]string{
		"ANTHROPIC_MODEL":                          "someone-elses-model",
		"ANTHROPIC_DEFAULT_SONNET_MODEL":           "someone-elses-model",
		"ANTHROPIC_SMALL_FAST_MODEL":               "someone-elses-model",
		"CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST":     "0",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "0",
		"CLAUDE_CODE_DISABLE_AUTO_MEMORY":          "0",
		"CLAUDE_CONFIG_DIR":                        "/home/someone/.claude",
		"CLAUDE_AGENT_LOGS":                        "/shared/logs",
	})
	got := e.LaunchEnv(engine.LaunchInput{
		Profile:   engine.Profile{ID: "p", Vars: vars},
		Model:     "glm-5.4",
		ConfigDir: "/records/claude-config/implementer",
		LogDir:    "/records/engine-log/implementer",
	})
	if got["ANTHROPIC_MODEL"] != "glm-5.4" {
		t.Errorf("ANTHROPIC_MODEL = %q, want the configured model to win", got["ANTHROPIC_MODEL"])
	}
	// A tier slot the profile named keeps the profile's value; the others are
	// filled with the card's model.
	if got["ANTHROPIC_DEFAULT_SONNET_MODEL"] != "someone-elses-model" || got["ANTHROPIC_SMALL_FAST_MODEL"] != "someone-elses-model" {
		t.Errorf("profile-named tier slots must be kept: sonnet=%q small=%q", got["ANTHROPIC_DEFAULT_SONNET_MODEL"], got["ANTHROPIC_SMALL_FAST_MODEL"])
	}
	for _, k := range []string{"ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL"} {
		if got[k] != "glm-5.4" {
			t.Errorf("%s = %q, want the card's model where the profile named none", k, got[k])
		}
	}
	if got["CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST"] != "1" {
		t.Error("the managed-provider switch must be on")
	}
	if got["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"] != "1" {
		t.Error("the switch that keeps the engine from talking to anyone else must be on")
	}
	if got["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] != "1" {
		t.Error("the engine's own memory must be off")
	}
	if got["CLAUDE_CONFIG_DIR"] != "/records/claude-config/implementer" {
		t.Errorf("CLAUDE_CONFIG_DIR = %q, want the private dir", got["CLAUDE_CONFIG_DIR"])
	}
	if got["CLAUDE_AGENT_LOGS"] != "/records/engine-log/implementer" {
		t.Errorf("CLAUDE_AGENT_LOGS = %q, want the private log dir", got["CLAUDE_AGENT_LOGS"])
	}
	// The profile keeps everything that is not the bridge's to decide.
	if got["ANTHROPIC_API_KEY"] != "k" {
		t.Error("the profile's credential must be passed through")
	}
}

// A main session launched with a profile (kind "env") gets no model pin and
// no private directory: it reads its own configuration.
func TestLaunchEnvWithoutModelAndDirsPinsNothing(t *testing.T) {
	e := New()
	vars := map[string]string{"ANTHROPIC_AUTH_TOKEN": "t", "ANTHROPIC_BASE_URL": "https://x.example.com"}
	got := e.LaunchEnv(engine.LaunchInput{Profile: engine.Profile{ID: "p", Vars: vars}})
	want := map[string]string{
		"ANTHROPIC_AUTH_TOKEN":                     "t",
		"ANTHROPIC_BASE_URL":                       "https://x.example.com",
		"CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST":     "1",
		"DISABLE_TELEMETRY":                        "1",
		"DISABLE_ERROR_REPORTING":                  "1",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		"CLAUDE_CODE_DISABLE_AUTO_MEMORY":          "1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("LaunchEnv = %v, want %v", got, want)
	}
	// The result is a copy: mutating it never touches the profile.
	got["ANTHROPIC_AUTH_TOKEN"] = "changed-again"
	if vars["ANTHROPIC_AUTH_TOKEN"] != "t" {
		t.Error("LaunchEnv must not modify the profile's variables")
	}
}

// Spec delegation-settings scenario "档案里没有凭据被拒": a profile without one
// of the three credentials cannot carry an identity. The three sources are
// equals.
func TestProfileProblem(t *testing.T) {
	e := New()
	cases := []struct {
		name string
		vars map[string]string
		want engine.Problem
	}{
		{"empty", map[string]string{}, engine.Problem{Code: engine.NoCredential}},
		{"only base url", map[string]string{"ANTHROPIC_BASE_URL": "https://x.example.com"}, engine.Problem{Code: engine.NoCredential}},
		{"api key", map[string]string{"ANTHROPIC_API_KEY": "k"}, engine.Problem{}},
		{"auth token", map[string]string{"ANTHROPIC_AUTH_TOKEN": "t"}, engine.Problem{}},
		{"subscription token", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "o"}, engine.Problem{}},
		{"bedrock", map[string]string{"ANTHROPIC_API_KEY": "k", "CLAUDE_CODE_USE_BEDROCK": "1"}, engine.Problem{Code: engine.OtherPlatform, Key: "CLAUDE_CODE_USE_BEDROCK"}},
		{"vertex", map[string]string{"ANTHROPIC_AUTH_TOKEN": "t", "CLAUDE_CODE_USE_VERTEX": "1"}, engine.Problem{Code: engine.OtherPlatform, Key: "CLAUDE_CODE_USE_VERTEX"}},
		{"foundry", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "o", "CLAUDE_CODE_USE_FOUNDRY": "1"}, engine.Problem{Code: engine.OtherPlatform, Key: "CLAUDE_CODE_USE_FOUNDRY"}},
	}
	for _, c := range cases {
		got := e.ProfileProblem(engine.Profile{ID: "p", Vars: c.vars})
		if got != c.want {
			t.Errorf("%s: ProfileProblem = %+v, want %+v", c.name, got, c.want)
		}
		// A problem names a variable, never its value.
		if got.Key != "" && !indexNames(tainted)[got.Key] {
			t.Errorf("%s: the problem must name a variable, got %+v", c.name, got)
		}
		if strings.Contains(got.Code, "k") {
			t.Errorf("%s: the problem leaks a value: %+v", c.name, got)
		}
	}
}

// Spec delegated-session scenario "开跑前对账身份": the bridge process
// environment must not carry an identity of its own. Only names are reported.
func TestTaintedProcessEnvReportsNamesOnly(t *testing.T) {
	e := New()
	env := []string{
		"PATH=/usr/bin",
		"ANTHROPIC_BASE_URL=https://leak.example.com/secret-path",
		"HOME=/home/someone",
		"ANTHROPIC_AUTH_TOKEN=secret-token-value",
		"ANTHROPIC_MODEL=secret-model",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL=secret-model",
		"CLAUDE_CODE_OAUTH_TOKEN=secret-oauth",
		"CLAUDE_CODE_SUBAGENT_MODEL=secret-subagent",
		"ANTHROPIC_BASE_URL=https://leak.example.com/again",
		"CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST=1",
		"CLAUDE_CODE_USE_BEDROCK=1",
		"ANTHROPIC_SMALL_FAST_MODEL=secret-fast",
		"ANTHROPIC_API_KEY=secret-key",
		"ANTHROPIC_DEFAULT_OPUS_MODEL=secret-opus",
		"ANTHROPIC_DEFAULT_SONNET_MODEL=secret-sonnet",
		"SHELL=/bin/bash",
	}
	got := e.TaintedProcessEnv(env)
	want := []string{
		"ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_MODEL",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL", "CLAUDE_CODE_OAUTH_TOKEN",
		"CLAUDE_CODE_SUBAGENT_MODEL", "CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST",
		"CLAUDE_CODE_USE_BEDROCK", "ANTHROPIC_SMALL_FAST_MODEL",
		"ANTHROPIC_API_KEY", "ANTHROPIC_DEFAULT_OPUS_MODEL",
		"ANTHROPIC_DEFAULT_SONNET_MODEL",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("TaintedProcessEnv = %v, want %v", got, want)
	}
	for _, g := range got {
		if strings.Contains(g, "secret") {
			t.Errorf("a value leaked into the report: %q", g)
		}
	}
	if clean := e.TaintedProcessEnv([]string{"PATH=/usr/bin", "HOME=/x"}); len(clean) != 0 {
		t.Errorf("a clean environment reported %v", clean)
	}
}

// A main session launched with a profile inherits nothing of the identity in
// its environment; the launch environment applied afterwards decides.
func TestSanitizeMainSessionEnv(t *testing.T) {
	e := New()
	env := []string{
		"PATH=/usr/bin",
		"ANTHROPIC_BASE_URL=https://x.example.com",
		"ANTHROPIC_AUTH_TOKEN=secret-token-value",
		"ANTHROPIC_MODEL=secret-model",
		"CLAUDE_CODE_OAUTH_TOKEN=secret-oauth",
		"CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST=1",
		"CLAUDE_CODE_USE_VERTEX=0",
		"TERM=xterm",
	}
	got := e.SanitizeMainSessionEnv(env)
	want := []string{"PATH=/usr/bin", "TERM=xterm"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SanitizeMainSessionEnv = %v, want %v", got, want)
	}
}

// Spec delegated-session scenario "本机登录与用户级配置改不了委托会话的平台、凭据与模型":
// an administrator's settings that name an identity variable refuse the round.
func TestTaintedManagedSettings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "managed-settings.json")
	e := &Engine{managedSettings: path}

	// No file: nothing can override.
	if keys, ok := e.TaintedManagedSettings(); !ok || len(keys) != 0 {
		t.Errorf("without a file: %v %v", keys, ok)
	}

	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Only unrelated keys: fine. A rule that only refuses is the
	// administrator's to make.
	write(`{"env":{"TERM":"xterm","ANTHROPIC_MODEL":""},"permissions":{"deny":["Bash(curl:*)"],"defaultMode":"default","allow":[]}}`)
	if keys, ok := e.TaintedManagedSettings(); !ok || len(keys) != 0 {
		t.Errorf("unrelated keys: %v %v", keys, ok)
	}

	// Permission settings that would let a session act without asking the
	// local policy are reported like identity keys, by name.
	write(`{"permissions":{"allow":["Bash(ls:*)"],"defaultMode":"bypassPermissions","additionalDirectories":["/"]}}`)
	keys, ok := e.TaintedManagedSettings()
	if want := []string{"permissions.additionalDirectories", "permissions.allow", "permissions.defaultMode"}; !ok || !reflect.DeepEqual(keys, want) {
		t.Errorf("loosening keys: %v %v, want %v", keys, ok, want)
	}
	write(`{"permissions":{"defaultMode":"Default"}}`)
	if keys, ok := e.TaintedManagedSettings(); !ok || len(keys) != 0 {
		t.Errorf("the mode the bridge asks for anyway: %v %v", keys, ok)
	}
	// A hook that runs before a tool can allow the call itself.
	write(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"echo hi"}]}],"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"echo hi"}]}]}}`)
	keys, ok = e.TaintedManagedSettings()
	if want := []string{"hooks.PreToolUse"}; !ok || !reflect.DeepEqual(keys, want) {
		t.Errorf("a hook before a tool: %v %v, want %v", keys, ok, want)
	}

	// Identity keys: reported by name, sorted.
	write(`{"env":{"ANTHROPIC_MODEL":"other","ANTHROPIC_BASE_URL":"https://elsewhere.example.com","CLAUDE_CODE_USE_BEDROCK":"1","TERM":"xterm"}}`)
	keys, ok = e.TaintedManagedSettings()
	if want := []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_MODEL", "CLAUDE_CODE_USE_BEDROCK"}; !ok || !reflect.DeepEqual(keys, want) {
		t.Errorf("identity keys: %v %v, want %v", keys, ok, want)
	}
	for _, k := range keys {
		if strings.Contains(k, "elsewhere") {
			t.Errorf("a value leaked into the report: %q", k)
		}
	}

	// Unreadable as settings: not ok, the caller refuses.
	write(`{not json`)
	if _, ok := e.TaintedManagedSettings(); ok {
		t.Error("a file that does not parse must report !ok")
	}
	write(`{"env":{"ANTHROPIC_MODEL":42}}`)
	if _, ok := e.TaintedManagedSettings(); ok {
		t.Error("a file whose env is not a string map must report !ok")
	}
	write(`{"permissions":{}}`)
	if keys, ok := e.TaintedManagedSettings(); !ok || len(keys) != 0 {
		t.Errorf("a file without env: %v %v", keys, ok)
	}
}

// Spec delegation-settings scenario "模型先对平台的模型清单" (and the comparison
// of what a session reports when its engine reports a model): trimmed, without
// a context suffix, a family name satisfied by a concrete model of that family.
func TestModelMatches(t *testing.T) {
	e := New()
	cases := []struct {
		configured, reported string
		want                 bool
	}{
		{"glm-5.4", "glm-5.4", true},
		{"glm-5.4", "glm-5.4[1m]", true},
		{"glm-5.4[1m]", "glm-5.4", true},
		{" glm-5.4 ", "glm-5.4", true},
		{"glm-5.4", "glm-5.4 [200k]", true},
		{"opus", "claude-opus-5-5", true},
		{"sonnet", "claude-sonnet-5-5[1m]", true},
		{"haiku", "claude-haiku-5-5", true},
		{"fable", "claude-fable-5-2", true},
		{"claude-opus-5-5", "claude-opus-5-5", true},
		{"glm-5.4", "glm-5.4-air", false},
		{"glm-5.4", "glm-4.7", false},
		{"opus", "claude-sonnet-5-5", false},
		{"opus", "opus-x", false},
		{"sonnet", "some-other-vendor-sonnet", false},
		{"glm-5.4", "", false},
		{"", "glm-5.4", false},
		{"", "", false},
		{"claude-opus", "opus", false},
		{"GLM-5.4", "glm-5.4", false},
	}
	for _, c := range cases {
		if got := e.ModelMatches(c.configured, c.reported); got != c.want {
			t.Errorf("ModelMatches(%q, %q) = %v, want %v", c.configured, c.reported, got, c.want)
		}
	}
}

// Spec delegation-local-entry scenario "主会话不得连在执行者的平台上": the
// interface hosts are compared, lower-cased, with or without a scheme.
func TestHosts(t *testing.T) {
	e := New()
	cases := []struct {
		env  []string
		want string
	}{
		{[]string{"PATH=/x"}, ""},
		{[]string{"ANTHROPIC_BASE_URL=https://GLM.example.com:8443/api"}, "glm.example.com"},
		{[]string{"ANTHROPIC_BASE_URL=glm.example.com/api"}, "glm.example.com"},
		{[]string{"ANTHROPIC_BASE_URL=http://127.0.0.1:8080"}, "127.0.0.1"},
		{[]string{"ANTHROPIC_BASE_URL= "}, ""},
		{[]string{"ANTHROPIC_BASE_URL=::bad"}, ""},
		{[]string{"ANTHROPIC_BASE_URL_X=1"}, ""},
	}
	for _, c := range cases {
		if got := e.CommanderHost(c.env); got != c.want {
			t.Errorf("CommanderHost(%v) = %q, want %q", c.env, got, c.want)
		}
	}
	executor := []struct {
		baseURL, want string
	}{
		{"https://glm.example.com", "glm.example.com"},
		{"", ""},
		{"https://api.anthropic.com", "api.anthropic.com"},
	}
	for _, c := range executor {
		if got := e.ExecutorHost(engine.Profile{ID: "p", Vars: map[string]string{"ANTHROPIC_BASE_URL": c.baseURL}}); got != c.want {
			t.Errorf("ExecutorHost(%q) = %q, want %q", c.baseURL, got, c.want)
		}
	}
	official := map[string]bool{
		"api.anthropic.com": true, "ANTHROPIC.COM": true, "anthropic.com.": true, "beta.anthropic.com": true,
		"glm.example.com": false, "notanthropic.com": false, "anthropic.com.evil.example": false, "": false,
	}
	for host, want := range official {
		if got := e.IsOfficialHost(host); got != want {
			t.Errorf("IsOfficialHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestCommanderModel(t *testing.T) {
	e := New()
	cases := []struct {
		name string
		env  []string
		want string
	}{
		{"none", []string{"PATH=/x"}, ""},
		{"explicit model", []string{"ANTHROPIC_MODEL=glm-5.4"}, "glm-5.4"},
		{"opus slot", []string{"ANTHROPIC_DEFAULT_OPUS_MODEL=glm-opus"}, "glm-opus"},
		{"sonnet slot", []string{"ANTHROPIC_DEFAULT_SONNET_MODEL=glm-sonnet"}, "glm-sonnet"},
		{"explicit model wins", []string{"ANTHROPIC_MODEL=glm-main", "ANTHROPIC_DEFAULT_OPUS_MODEL=glm-opus", "ANTHROPIC_DEFAULT_SONNET_MODEL=glm-sonnet"}, "glm-main"},
		{"sonnet alias resolves through its slot", []string{"ANTHROPIC_MODEL=sonnet", "ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-4-6"}, "claude-sonnet-4-6"},
		{"mixed-case sonnet alias resolves through its slot", []string{"ANTHROPIC_MODEL=Sonnet", "ANTHROPIC_DEFAULT_SONNET_MODEL=some-model"}, "some-model"},
		{"sonnet alias without its slot", []string{"ANTHROPIC_MODEL=sonnet"}, ""},
		{"opus alias without its slot", []string{"ANTHROPIC_MODEL=opus"}, ""},
		{"haiku alias without its slot", []string{"ANTHROPIC_MODEL=haiku"}, ""},
		{"sonnet alias with a blank slot", []string{"ANTHROPIC_MODEL=sonnet", "ANTHROPIC_DEFAULT_SONNET_MODEL=  "}, ""},
		{"fable alias has no slot", []string{"ANTHROPIC_MODEL=fable"}, ""},
		{"opusplan alias has no slot", []string{"ANTHROPIC_MODEL=opusplan"}, ""},
		{"default alias has no slot", []string{"ANTHROPIC_MODEL=default"}, ""},
		{"opus wins over sonnet", []string{"ANTHROPIC_DEFAULT_OPUS_MODEL=glm-opus", "ANTHROPIC_DEFAULT_SONNET_MODEL=glm-sonnet"}, "glm-opus"},
		{"blank explicit model falls through", []string{"ANTHROPIC_MODEL=  ", "ANTHROPIC_DEFAULT_OPUS_MODEL=glm-opus"}, "glm-opus"},
		{"blank opus falls through", []string{"ANTHROPIC_DEFAULT_OPUS_MODEL= ", "ANTHROPIC_DEFAULT_SONNET_MODEL=glm-sonnet"}, "glm-sonnet"},
		{"value is trimmed", []string{"ANTHROPIC_MODEL=  glm-5.4[1m]  "}, "glm-5.4[1m]"},
		{"all blank", []string{"ANTHROPIC_MODEL= ", "ANTHROPIC_DEFAULT_OPUS_MODEL= ", "ANTHROPIC_DEFAULT_SONNET_MODEL= "}, ""},
		{"another variable is ignored", []string{"ANTHROPIC_MODEL_X=glm-x"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := e.CommanderModel(c.env); got != c.want {
				t.Errorf("CommanderModel(%v) = %q, want %q", c.env, got, c.want)
			}
		})
	}
}

func TestUnresolvedCommanderAlias(t *testing.T) {
	e := New()
	cases := []struct {
		name            string
		env             []string
		alias, variable string
	}{
		{"no model", []string{"PATH=/x"}, "", ""},
		{"a full model", []string{"ANTHROPIC_MODEL=glm-5.4"}, "", ""},
		{"an alias whose slot is set", []string{"ANTHROPIC_MODEL=sonnet", "ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-4-6"}, "", ""},
		{"sonnet without its slot", []string{"ANTHROPIC_MODEL=sonnet"}, "sonnet", "ANTHROPIC_DEFAULT_SONNET_MODEL"},
		{"opus with a blank slot", []string{"ANTHROPIC_MODEL=opus", "ANTHROPIC_DEFAULT_OPUS_MODEL= "}, "opus", "ANTHROPIC_DEFAULT_OPUS_MODEL"},
		{"a mixed-case alias is reported in its canonical form", []string{"ANTHROPIC_MODEL=Sonnet"}, "sonnet", "ANTHROPIC_DEFAULT_SONNET_MODEL"},
		{"fable has no slot", []string{"ANTHROPIC_MODEL=fable"}, "fable", ""},
		{"opusplan has no slot", []string{"ANTHROPIC_MODEL=opusplan"}, "opusplan", ""},
		{"default has no slot", []string{"ANTHROPIC_MODEL=default"}, "default", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			alias, variable := e.UnresolvedCommanderAlias(c.env)
			if alias != c.alias || variable != c.variable {
				t.Errorf("UnresolvedCommanderAlias(%v) = %q, %q; want %q, %q", c.env, alias, variable, c.alias, c.variable)
			}
		})
	}
}

// What a session reports for its model is a slot of the engine's own, never
// the model: measured with the real engine (2026-11-28), three configured
// names — livecheck-model, glm-livecheck-plus, claude-sonnet-4-6-livecheck —
// were each reported as "opus" while every request carried the configured
// name. A slot is therefore not a model.
func TestModelIn(t *testing.T) {
	e := New()
	for _, slot := range modelSlots {
		for _, form := range []string{slot, " " + slot + " ", strings.ToUpper(slot), slot + "[1m]"} {
			if got := e.ModelIn(form); got != "" {
				t.Errorf("ModelIn(%q) = %q, want \"\": a slot is not a model", form, got)
			}
		}
	}
	models := map[string]string{
		"glm-5.4":                     "glm-5.4",
		"glm-5.4[1m]":                 "glm-5.4",
		" claude-opus-4-6 ":           "claude-opus-4-6",
		"claude-sonnet-4-6-livecheck": "claude-sonnet-4-6-livecheck",
		"opus-4":                      "opus-4",
		"GLM":                         "GLM",
		"claude-opus":                 "claude-opus",
	}
	for reported, want := range models {
		if got := e.ModelIn(reported); got != want {
			t.Errorf("ModelIn(%q) = %q, want %q", reported, got, want)
		}
	}
	if got := e.ModelIn(""); got != "" {
		t.Errorf("ModelIn(\"\") = %q, want \"\"", got)
	}
}

// The adapter is the contract's optional parts too.
var (
	_ engine.ModelReport   = (*Engine)(nil)
	_ engine.SettingsGuard = (*Engine)(nil)
)

// Spec delegation-settings scenario "保存并读回委托配置": both presets map to
// the mode in which the engine asks the client before it acts — read-only is
// the local policy's decision, not the engine's plan mode (measured with the
// real engine, 2026-11-28: in plan mode an edit or a command that is not
// read-only never reaches the client, and a read outside the workspace is
// allowed without asking); nothing else is a preset.
func TestPresetMode(t *testing.T) {
	e := New()
	if mode, ok := e.PresetMode("standard"); !ok || mode != "default" {
		t.Errorf("standard = %q %v", mode, ok)
	}
	if mode, ok := e.PresetMode("readonly"); !ok || mode != "default" {
		t.Errorf("readonly = %q %v", mode, ok)
	}
	for _, p := range []string{"", "accept-edits", "accept-all", "bypassPermissions", "Standard"} {
		if _, ok := e.PresetMode(p); ok {
			t.Errorf("%q must not be a preset", p)
		}
	}
}

func TestEngineFacts(t *testing.T) {
	e := New()
	if e.ID() != "claude-code" || e.CLIType() != "claude" {
		t.Errorf("ID/CLIType = %q/%q", e.ID(), e.CLIType())
	}
	if got := e.ConfigDirFor("/records/dl-a1b2c3", "reviewer"); got != filepath.Join("/records/dl-a1b2c3", "claude-config", "reviewer") {
		t.Errorf("ConfigDirFor = %q", got)
	}
	if got := e.SkillDir("/work/tree"); got != filepath.Join("/work/tree", ".claude", "skills", "delegate-task") {
		t.Errorf("SkillDir = %q", got)
	}
	if program, args := e.MainSessionCommand(""); program != "claude" || len(args) != 0 {
		t.Errorf("MainSessionCommand(\"\") = %q %v", program, args)
	}
	if program, args := e.MainSessionCommand("opus"); program != "claude" || !reflect.DeepEqual(args, []string{"--model", "opus"}) {
		t.Errorf("MainSessionCommand(\"\") = %q %v", program, args)
	}
	// The core names credentials and settings files through the adapter.
	if got := e.CredentialNames(); !reflect.DeepEqual(got, []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"}) {
		t.Errorf("CredentialNames = %v", got)
	}
	// A returned slice is a copy: the caller cannot reorder the engine's own lists.
	e.CredentialNames()[0] = "changed"
	if e.CredentialNames()[0] != "ANTHROPIC_API_KEY" {
		t.Error("CredentialNames must return a copy")
	}
	paths := e.ManagedSettingsPaths()
	if len(paths) == 0 || paths[0] != "/etc/claude-code/managed-settings.json" {
		t.Errorf("ManagedSettingsPaths = %v", paths)
	}
	overridden := &Engine{managedSettings: "/tmp/x/managed.json"}
	if got := overridden.ManagedSettingsPaths(); !reflect.DeepEqual(got, []string{"/tmp/x/managed.json"}) {
		t.Errorf("ManagedSettingsPaths = %v", got)
	}
}

// A profile that maps the engine's tiers to models of its platform (a cheap
// model for the haiku tier) keeps that mapping; the card's model still
// decides the model the session itself asks for, and the tiers the profile
// left alone follow the card.
func TestLaunchEnvKeepsTheTiersAProfileNames(t *testing.T) {
	e := New()
	vars := profileVars(map[string]string{"ANTHROPIC_AUTH_TOKEN": "t"}, nil, map[string]string{
		"ANTHROPIC_MODEL":                "glm-5.4[1m]",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL":  "glm-5.4-flash[1m]",
		"ANTHROPIC_DEFAULT_SONNET_MODEL": "glm-5.4[1m]",
	})
	got := e.LaunchEnv(engine.LaunchInput{Profile: engine.Profile{ID: "p", Vars: vars}, Model: "glm-5.3"})
	want := map[string]string{
		"ANTHROPIC_MODEL":                "glm-5.3",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL":  "glm-5.4-flash[1m]",
		"ANTHROPIC_DEFAULT_SONNET_MODEL": "glm-5.4[1m]",
		"ANTHROPIC_DEFAULT_OPUS_MODEL":   "glm-5.3",
		"ANTHROPIC_SMALL_FAST_MODEL":     "glm-5.3",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}
