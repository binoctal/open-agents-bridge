// Package claudecode is the Claude Code engine of delegation: the one place
// that knows which variables give a Claude Code session its identity and
// model, how its model list is requested, where its project skill lives and
// how a main session is started. The delegation core talks to it through the
// engine interface only.
package claudecode

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// Variable names. Only names live here; values exist in memory at run time.
const (
	envAPIKey      = "ANTHROPIC_API_KEY"
	envAuthToken   = "ANTHROPIC_AUTH_TOKEN"
	envOAuthToken  = "CLAUDE_CODE_OAUTH_TOKEN"
	envBaseURL     = "ANTHROPIC_BASE_URL"
	envConfigDir   = "CLAUDE_CONFIG_DIR"
	envAgentLogs   = "CLAUDE_AGENT_LOGS"
	envManaged     = "CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST"
	envTelemetry   = "DISABLE_TELEMETRY"
	envErrorReport = "DISABLE_ERROR_REPORTING"
	// envNonEssential turns off the requests the engine makes that are not
	// the model's own. Measured with the real engine (2026-11-28): without
	// it a session whose platform is elsewhere still tries to reach the
	// engine maker's own API host; with it, it does not.
	envNonEssential = "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"
	// envAutoMemory turns off the engine's own memory: a delegated session
	// would otherwise try to write notes into its private config directory,
	// which the local policy refuses, and spend minutes retrying after its
	// work was already verified (2026-12-05). The delegation's records are the
	// only memory a round needs.
	envAutoMemory = "CLAUDE_CODE_DISABLE_AUTO_MEMORY"
	// envSessionID is the session id Claude Code gives every process it
	// starts — its Bash commands and its MCP servers alike — with the same
	// value its PreToolUse hooks read (ADR 0011: the gate and the spans
	// report speak of the commander session).
	envSessionID = "CLAUDE_CODE_SESSION_ID"
)

// credentials are the three ways a profile authenticates. They are equals:
// an official key, a gateway token and a subscription token are all just a
// credential, and nothing here ranks them.
var credentials = []string{envAPIKey, envAuthToken, envOAuthToken}

// platformSelection routes the session to a platform other than the one the
// interface address names.
var platformSelection = []string{"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"}

// modelPins are the variables that decide which model a session asks for.
// The first (ANTHROPIC_MODEL) is applied after the profile's variables, so
// the model configured on the card wins; the tier slots after it only fill
// what the profile left unset (see LaunchEnv).
var modelPins = []string{
	"ANTHROPIC_MODEL",
	"ANTHROPIC_DEFAULT_OPUS_MODEL",
	"ANTHROPIC_DEFAULT_SONNET_MODEL",
	"ANTHROPIC_DEFAULT_HAIKU_MODEL",
	"ANTHROPIC_SMALL_FAST_MODEL",
}

// modelAliases are the names Claude Code resolves to a model itself, as its
// /model command does. Such a name goes into ANTHROPIC_MODEL alone: the
// ANTHROPIC_DEFAULT_*_MODEL slots are what an alias resolves through, and an
// alias written into them resolves to itself, which the engine refuses as an
// unrecognized model (measured 2026-12-04, CLI 2.1.332).
var modelAliases = []string{"opus", "sonnet", "haiku", "fable", "opusplan", "default"}

// pinsFor is the model pins of a model: every pin for a full model name, the
// main one alone for an alias.
func pinsFor(model string) []string {
	if model == "" {
		return nil
	}
	name := strings.ToLower(normalizeModel(model))
	for _, alias := range modelAliases {
		if name == alias {
			return modelPins[:1]
		}
	}
	return modelPins
}

// tainted is what must not be in the bridge process environment: delegated
// sessions inherit it, so a variable a profile does not set would leak into
// "this role uses that profile".
var tainted = append([]string{
	envBaseURL, envAuthToken, envAPIKey, envOAuthToken,
	"CLAUDE_CODE_SUBAGENT_MODEL", envManaged,
}, append(append([]string{}, platformSelection...), modelPins...)...)

const (
	// engineID is the value stored on the card.
	engineID = "claude-code"
	// cliType is the session type the session manager starts.
	cliType = "claude"
	// familyPrefix is how a model of one of the engine's families is named:
	// a family name configured on the card agrees with a model of that family
	// in a platform's list.
	familyPrefix = "claude-"
)

// modelSlots are the names the engine reports for its model setting: which
// of its slots a session is on, whatever model the slot was pinned to.
var modelSlots = []string{"default", "opus", "sonnet", "haiku", "fable"}

// managedSettingsPaths are where an administrator's settings live.
var managedSettingsPaths = []string{
	"/etc/claude-code/managed-settings.json",
	"/Library/Application Support/ClaudeCode/managed-settings.json",
}

var contextSuffix = regexp.MustCompile(`\s*\[[^\]]*\]\s*$`)

// Engine is the Claude Code implementation of the delegation engine contract.
type Engine struct {
	// cliTypeOverride lets tests start another session type as the engine.
	cliTypeOverride string
	// managedSettings overrides the administrator settings path in tests.
	managedSettings string
	// adapterManifest is the package manifest of the installed adapter: the
	// file that says which Node.js a session needs.
	adapterManifest string
	// globalConfigDir overrides this machine's global config directory in
	// tests; empty means CLAUDE_CONFIG_DIR or ~/.claude.
	globalConfigDir string
}

// Option configures an engine at construction.
type Option func(*Engine)

// WithCLIType makes the engine start another session type than its own. Only
// tests of other packages use it, with a stand-in for the engine's process.
func WithCLIType(cliType string) Option {
	return func(e *Engine) { e.cliTypeOverride = cliType }
}

// WithManagedSettings makes the engine read the administrator settings from
// one file instead of the system locations.
func WithManagedSettings(path string) Option {
	return func(e *Engine) { e.managedSettings = path }
}

// WithAdapterManifest names the package manifest of the installed adapter of
// this engine (see agents.ClaudeAgentManifest). The readiness check reads
// from it the Node.js a session needs; without it a fixed floor is used.
func WithAdapterManifest(path string) Option {
	return func(e *Engine) { e.adapterManifest = path }
}

// WithGlobalConfigDir names the directory the global config source reads
// (ADR 0005) instead of CLAUDE_CONFIG_DIR or ~/.claude.
func WithGlobalConfigDir(dir string) Option {
	return func(e *Engine) { e.globalConfigDir = dir }
}

// New returns the Claude Code engine.
func New(opts ...Option) *Engine {
	e := &Engine{}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// HostEnv is the credential environment a host-login session runs with: the
// bridge process's own interface address and credential variables. The model
// probe hands it to ListModels so the host-login dropdown offers what the
// host login can actually use.
func HostEnv() map[string]string {
	vars := make(map[string]string)
	for _, key := range []string{envBaseURL, envAPIKey, envAuthToken, envOAuthToken} {
		if v := os.Getenv(key); v != "" {
			vars[key] = v
		}
	}
	return vars
}

// HostProbeEnv is what the model list of a host-login or global role is
// asked with, in the order a plain `claude` here settles its platform: the
// process's own variables, else the env of the global settings, else this
// machine's login (of which only the access token is taken).
func HostProbeEnv() map[string]string {
	vars := HostEnv()
	if hasCredential(vars) {
		return vars
	}
	e := &Engine{}
	if snapshot, err := e.GlobalSnapshot(); err == nil && namesPlatform(snapshot) {
		var doc struct {
			Env map[string]any `json:"env"`
		}
		_ = json.Unmarshal(snapshot, &doc)
		for _, key := range platformKeys {
			if v, _ := doc.Env[key].(string); v != "" && vars[key] == "" {
				vars[key] = v
			}
		}
		return vars
	}
	if token, _, err := e.hostLogin(); err == nil {
		vars[envOAuthToken] = token
	}
	return vars
}

// hasCredential tells whether vars hold a credential.
func hasCredential(vars map[string]string) bool {
	for _, key := range credentials {
		if vars[key] != "" {
			return true
		}
	}
	return false
}

// ID is the value stored on the card.
func (e *Engine) ID() string { return engineID }

// CLIType is the session type the session manager starts.
func (e *Engine) CLIType() string {
	if e.cliTypeOverride != "" {
		return e.cliTypeOverride
	}
	return cliType
}

// CredentialNames returns the variables that can authenticate a profile.
func (e *Engine) CredentialNames() []string {
	return append([]string(nil), credentials...)
}

// ManagedSettingsPaths returns the administrator settings files.
func (e *Engine) ManagedSettingsPaths() []string {
	if e.managedSettings != "" {
		return []string{e.managedSettings}
	}
	return append([]string(nil), managedSettingsPaths...)
}

// PresetMode maps a permission preset to the engine permission mode. Every
// delegated role runs in "default", the mode in which the engine asks the
// client before it edits or runs a command that is not read-only; whether a
// role may then edit is the local policy's decision. The engine's own plan
// mode is not used: measured with the real engine (2026-11-28), in plan mode
// a command that is not read-only never reaches the client — the engine's
// classifier decides it — and neither does a read outside the workspace or
// of a credential file. Every other mode lets the engine act without asking.
func (e *Engine) PresetMode(preset string) (string, bool) {
	switch preset {
	case "standard", "readonly":
		return "default", true
	}
	return "", false
}

// EngineModeID is the mode a session reports over the protocol and is pinned
// to while it runs.
func (e *Engine) EngineModeID(permissionMode string) string {
	switch permissionMode {
	case "default", "plan":
		return permissionMode
	}
	return ""
}

// ConfigDirFor is the private config directory of a role inside a
// delegation's record directory.
func (e *Engine) ConfigDirFor(delegationDir, role string) string {
	return filepath.Join(delegationDir, "claude-config", role)
}

// LaunchEnv builds the environment overrides of a session, in a fixed order:
// the profile's variables, then the managed-provider switch and the switches
// that keep the engine from talking to anyone else, then the private config
// directory, then the model pins. Whatever comes later wins over a profile
// variable of the same name.
//
// With the managed-provider switch set, a session honours the interface
// address, credential, platform and model variables of its process and
// ignores the same names in settings files — so a user's own configuration
// cannot move a delegated session to another platform or model. Measured
// with the real engine (2026-11-28): the decoy address, credential and model
// written into a committed project file or the private settings lose, and
// every request goes to the configured platform with the profile's
// credential; without the switch the decoy wins.
func (e *Engine) LaunchEnv(in engine.LaunchInput) map[string]string {
	out := make(map[string]string, len(in.Profile.Vars)+8)
	for k, v := range in.Profile.Vars {
		out[k] = v
	}
	// A local config source leaves the platform, credential and model to the
	// settings files (ADR 0005): with the switch set, the engine would ignore
	// them. The session still runs with a private config directory the bridge
	// prepared (PrepareLocalConfig) and with the model pins, when set.
	if in.Source == "" {
		out[envManaged] = "1"
	}
	out[envTelemetry] = "1"
	out[envErrorReport] = "1"
	out[envNonEssential] = "1"
	out[envAutoMemory] = "1"
	if in.ConfigDir != "" {
		out[envConfigDir] = in.ConfigDir
	}
	if in.LogDir != "" {
		out[envAgentLogs] = in.LogDir
	}
	// The card's model is the one the session asks for: ANTHROPIC_MODEL always
	// carries it. The per-tier slots (opus/sonnet/haiku/small-fast) are what the
	// engine's subagents and background work resolve through; a slot the
	// profile names itself keeps the profile's model (e.g. a cheaper haiku
	// tier), and only an unnamed slot is filled with the card's model so
	// nothing falls back to a model the platform does not serve.
	for _, k := range pinsFor(in.Model) {
		if k != modelPins[0] && in.Profile.Vars[k] != "" {
			continue
		}
		out[k] = in.Model
	}
	return out
}

// ProfileProblem reports why a profile cannot carry an identity.
func (e *Engine) ProfileProblem(p engine.Profile) engine.Problem {
	for _, k := range platformSelection {
		if p.Vars[k] != "" {
			return engine.Problem{Code: engine.OtherPlatform, Key: k}
		}
	}
	for _, k := range credentials {
		if p.Vars[k] != "" {
			return engine.Problem{}
		}
	}
	return engine.Problem{Code: engine.NoCredential}
}

// TaintedProcessEnv returns the names of the variables that must not be in
// the bridge process environment. Names only, in the order they appear.
func (e *Engine) TaintedProcessEnv(env []string) []string {
	return namesIn(env, tainted)
}

// SanitizeMainSessionEnv removes from an inherited environment every
// variable that would give a main session an identity of its own. The launch
// environment applied afterwards decides.
func (e *Engine) SanitizeMainSessionEnv(env []string) []string {
	bad := indexNames(namesIn(env, tainted))
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !bad[envName(kv)] {
			out = append(out, kv)
		}
	}
	return out
}

// TaintedManagedSettings reads the administrator settings and returns the
// names of the keys that would override what the bridge gives a session, and
// of the settings that would let a session edit or run a command without
// asking the local policy — permission settings, and a hook that runs before a
// tool. ok is false when the file exists but cannot be read or parsed.
func (e *Engine) TaintedManagedSettings() ([]string, bool) {
	path := e.managedSettings
	if path == "" {
		for _, p := range managedSettingsPaths {
			if _, err := os.Stat(p); err == nil {
				path = p
				break
			}
		}
	}
	if path == "" {
		return nil, true
	}
	// A file that is not there overrides nothing (the override path of a
	// test may point at a file the test has not written yet).
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil, true
		}
		return nil, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var doc struct {
		Env map[string]string `json:"env"`
		settingsDoc
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, false
	}
	keys := looseningKeys(doc.settingsDoc)
	for k, v := range doc.Env {
		if v == "" {
			continue
		}
		for _, t := range tainted {
			if t == k {
				keys = append(keys, k)
				break
			}
		}
	}
	sort.Strings(keys)
	return keys, true
}

// ModelMatches tells whether a model name agrees with the configured one.
// Both are trimmed and stripped of a trailing context suffix such as "[1m]";
// then they must be equal, or the configured name is a family name (opus,
// sonnet, haiku, fable) and the other name is a model of that family. It is
// the rule of a platform's model list; what a session reports for itself is
// judged by ModelIn too.
func (e *Engine) ModelMatches(configured, reported string) bool {
	want := normalizeModel(configured)
	got := normalizeModel(reported)
	if want == "" || got == "" {
		return false
	}
	if want == got {
		return true
	}
	switch want {
	case "opus", "sonnet", "haiku", "fable":
		return strings.HasPrefix(got, familyPrefix+want)
	}
	return false
}

func (*Engine) ProbesHostModels() bool { return false }

func (*Engine) ModelFamily(string) (string, int, bool, bool) {
	return "", 0, false, false
}

// ModelIn keeps the model in what a session reported for itself. The engine
// reports one of its own slots — default, opus, sonnet, haiku, fable — and
// not the model it runs on: measured with the real engine (2026-11-28), three
// configured names, one of them of another platform, were each reported as
// "opus" while every request carried the configured name. A slot says
// nothing about the model, so "" is returned for it.
func (e *Engine) ModelIn(reported string) string {
	name := normalizeModel(reported)
	for _, slot := range modelSlots {
		if strings.EqualFold(name, slot) {
			return ""
		}
	}
	return name
}

// CommanderHost is the interface host a main session inherited from its
// environment ("" when it inherited none).
func (e *Engine) CommanderHost(env []string) string {
	return hostOf(baseURLOf(env))
}

// CommanderModel is the model a main session inherited from its environment:
// the explicit model first, then the opus and sonnet slots ("" when none of
// them carries one). An explicit opus, sonnet or haiku alias resolves through
// its slot when the environment carries one; without one the real model
// cannot be read and "" is returned. An alias that has no slot also means the
// real model cannot be read, so "" is returned for it too.
func (e *Engine) CommanderModel(env []string) string {
	for _, name := range modelPins[:3] {
		model := envValue(env, name)
		if model == "" {
			continue
		}
		if name == modelPins[0] && commanderAlias(model) {
			if slot := commanderAliasSlot(model); slot != "" {
				return envValue(env, slot)
			}
			return ""
		}
		return model
	}
	return ""
}

// UnresolvedCommanderAlias is CommanderModelNamer's alias report: the alias
// the explicit model names and the real name of its missing or blank slot.
// An alias that has no slot reports "" as the variable.
func (e *Engine) UnresolvedCommanderAlias(env []string) (string, string) {
	model := envValue(env, modelPins[0])
	if model == "" || !commanderAlias(model) {
		return "", ""
	}
	alias := strings.ToLower(normalizeModel(model))
	slot := commanderAliasSlot(model)
	if slot == "" {
		return alias, ""
	}
	if envValue(env, slot) != "" {
		return "", ""
	}
	return alias, slot
}

// commanderAlias tells whether a model is one of the names Claude Code
// resolves itself.
func commanderAlias(model string) bool {
	name := strings.ToLower(normalizeModel(model))
	for _, alias := range modelAliases {
		if name == alias {
			return true
		}
	}
	return false
}

// commanderAliasSlot is the variable an opus, sonnet or haiku alias resolves
// through; fable, opusplan, default and non-alias names have none.
func commanderAliasSlot(model string) string {
	switch strings.ToLower(normalizeModel(model)) {
	case "opus":
		return modelPins[1]
	case "sonnet":
		return modelPins[2]
	case "haiku":
		return modelPins[3]
	}
	return ""
}

// envValue is the trimmed value of the first occurrence of a variable.
func envValue(env []string, name string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// CommanderModelNames returns the variables CommanderModel reads, in order.
func (e *Engine) CommanderModelNames() []string {
	return append([]string(nil), modelPins[:3]...)
}

// SessionID is the id of the Claude Code session a process belongs to (its
// envSessionID): the session a delegation command or an MCP tool call runs
// in, "" outside one.
func (e *Engine) SessionID(env []string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, envSessionID+"="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// ExecutorHost is the interface host of an executor profile ("" when the
// profile names none).
func (e *Engine) ExecutorHost(p engine.Profile) string {
	return hostOf(p.Vars[envBaseURL])
}

// IsOfficialHost tells whether a host is Anthropic's own.
func (e *Engine) IsOfficialHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == "anthropic.com" || strings.HasSuffix(host, ".anthropic.com")
}

// SkillDir is the project-level skill directory of a workspace.
func (e *Engine) SkillDir(workspace string) string {
	return filepath.Join(workspace, ".claude", "skills", "delegate-task")
}

// MainSessionCommand is how a Claude Code main session is started. The model
// is passed on the command line when one is configured: a best effort, the
// main session reads its own configuration.
func (e *Engine) MainSessionCommand(model string) (string, []string) {
	if model == "" {
		return "claude", nil
	}
	return "claude", []string{"--model", model}
}

// hostOf returns the host of an interface address, lower-cased, without a
// port. An address that does not parse yields "".
func hostOf(baseURL string) string {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return ""
	}
	if !strings.Contains(baseURL, "://") {
		baseURL = "//" + baseURL
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// normalizeModel trims a model name and removes a trailing context suffix.
func normalizeModel(model string) string {
	return strings.TrimSpace(contextSuffix.ReplaceAllString(strings.TrimSpace(model), ""))
}

// baseURLOf returns the interface address named in an environment.
func baseURLOf(env []string) string {
	for _, kv := range env {
		if strings.HasPrefix(kv, envBaseURL+"=") {
			return strings.TrimPrefix(kv, envBaseURL+"=")
		}
	}
	return ""
}

// envName is the variable name of a "NAME=value" entry.
func envName(kv string) string {
	if i := strings.IndexByte(kv, '='); i >= 0 {
		return kv[:i]
	}
	return kv
}

// namesIn returns which of the wanted names the environment carries, each
// once, in the order of the environment.
func namesIn(env []string, wanted []string) []string {
	set := indexNames(wanted)
	seen := make(map[string]bool, len(set))
	var out []string
	for _, kv := range env {
		name := envName(kv)
		if set[name] && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

func indexNames(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return set
}
