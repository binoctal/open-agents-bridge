// Package devin is the Devin CLI implementation of the delegation engine
// contract. A session is `devin acp`: the Agent Client Protocol over standard
// input and output, the same transport the Claude Code engine uses.
//
// v1 runs on this machine's own Devin login only. The credential stays in
// Devin's own store; the bridge never reads, copies or forwards it. A role
// picks the identity "global" (this machine's login); project config files
// and cloud profiles are not read. Nothing here implements ToolHooks,
// SettingsGuard or SessionOverlay: every permission request goes to the local
// policy through ACP, as for every delegated engine.
package devin

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

const (
	// engineID is the value stored on the card.
	engineID = "devin"
	// cliType is the session type the session manager starts.
	cliType = "devin"

	// envModel pins the model of a session.
	envModel = "DEVIN_MODEL"
	// envPermissionMode is Devin's permission mode variable. A `devin acp`
	// session ignores it (it starts in accept-edits whatever it says, checked
	// against 3000.16.16), so the mode is pinned over the protocol instead; the
	// name stays here only so the bridge environment cannot carry it in.
	envPermissionMode = "DEVIN_PERMISSION_MODE"
)

// tainted are the variables that must not be in the bridge process
// environment: delegated sessions inherit it, and either would change what a
// role runs on or what it may do without asking.
var tainted = []string{envModel, envPermissionMode}

// Engine is the Devin implementation of the delegation engine contract.
type Engine struct {
	// runModels lists the models of this machine's login. Tests replace it.
	runModels func(ctx context.Context) ([]byte, error)
	// runSelectable lists the models a `devin acp` session can be set to. When
	// set it is the list's source; the zero Engine falls back to runModels.
	runSelectable func(ctx context.Context) ([]string, error)
}

// New returns the engine.
func New() *Engine { return &Engine{runSelectable: probeACPModels} }

func (*Engine) ProbesHostModels() bool { return true }

func (*Engine) ModelFamily(id string) (string, int, bool, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	if strings.HasPrefix(id, "fusion-") {
		return "", 0, false, false
	}
	base := strings.TrimSuffix(id, "-priority")
	for i, tier := range []string{"low", "medium", "high", "xhigh", "max"} {
		if family, ok := strings.CutSuffix(base, "-"+tier); ok {
			return family, i + 1, tier == "medium", base != id
		}
	}
	return base, 0, false, base != id
}

var (
	_ engine.Engine       = (*Engine)(nil)
	_ engine.LocalSources = (*Engine)(nil)
)

// ID is the value stored on the card.
func (e *Engine) ID() string { return engineID }

// CLIType is the session type the session manager starts.
func (e *Engine) CLIType() string { return cliType }

// CredentialNames returns the variables that can authenticate a profile:
// none. v1 has no profile credential; the login of this machine carries it.
func (e *Engine) CredentialNames() []string { return nil }

// ManagedSettingsPaths returns the administrator settings files: none are
// read.
func (e *Engine) ManagedSettingsPaths() []string { return nil }

// PresetMode maps a permission preset to the engine permission mode. Both
// presets run in "default"; whether a role may edit is the local policy's
// decision on each request.
func (e *Engine) PresetMode(preset string) (string, bool) {
	switch preset {
	case "standard", "readonly":
		return "default", true
	}
	return "", false
}

// EngineModeID is the mode a session is pinned to over the protocol. Devin's
// "accept-edits" auto-approves edits inside the workspace (a private git
// worktree) and asks the client about everything else; "plan" is its
// read-only planning mode. The modes that auto-approve everything ("bypass",
// "smart") are never requested.
func (e *Engine) EngineModeID(permissionMode string) string {
	switch permissionMode {
	case "default":
		return "accept-edits"
	case "plan":
		return "plan"
	}
	return ""
}

// ConfigDirFor is the private directory of a role inside a delegation's
// record directory. Devin keeps its own configuration and login elsewhere; the
// directory only exists for the files the bridge keeps for the role.
func (e *Engine) ConfigDirFor(delegationDir, role string) string {
	return filepath.Join(delegationDir, "devin-config", role)
}

// LaunchEnv builds the environment overrides of a session: the profile's
// variables and the model pin.
func (e *Engine) LaunchEnv(in engine.LaunchInput) map[string]string {
	out := make(map[string]string, len(in.Profile.Vars)+1)
	for k, v := range in.Profile.Vars {
		if !isTainted(k) {
			out[k] = v
		}
	}
	if in.Model != "" {
		out[envModel] = in.Model
	}
	return out
}

// ProfileProblem reports why a profile cannot carry an identity. A cloud
// profile never can in v1: the credential is this machine's login.
func (e *Engine) ProfileProblem(engine.Profile) engine.Problem {
	return engine.Problem{Code: engine.NoCredential}
}

// TaintedProcessEnv returns the names of the variables that must not be in
// the bridge process environment, in the order they appear.
func (e *Engine) TaintedProcessEnv(env []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, kv := range env {
		name := envName(kv)
		if !seen[name] && isTainted(name) {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// TaintedManagedSettings reports no keys: Devin's administrator settings are
// not read.
func (e *Engine) TaintedManagedSettings() ([]string, bool) { return nil, true }

// ModelMatches tells whether a model a session reported agrees with the
// configured one. Devin resolves a short name (swe, opus, sonnet, gpt …) to
// the latest model of that family, so a configured family name agrees with a
// model of the family.
func (e *Engine) ModelMatches(configured, reported string) bool {
	want := strings.ToLower(strings.TrimSpace(configured))
	got := strings.ToLower(strings.TrimSpace(reported))
	if want == "" || got == "" {
		return false
	}
	if want == got {
		return true
	}
	return strings.HasPrefix(got, want+"-") ||
		strings.Contains(got, "-"+want+"-") ||
		strings.HasSuffix(got, "-"+want)
}

// CommanderHost is the interface host a main session inherited: none.
func (e *Engine) CommanderHost([]string) string { return "" }

// CommanderModel is the model a main session inherited: none.
func (e *Engine) CommanderModel([]string) string { return "" }

// CommanderModelNames returns the variables CommanderModel reads: none.
func (e *Engine) CommanderModelNames() []string { return nil }

// UnresolvedCommanderAlias reports none: Devin reads no commander model.
func (e *Engine) UnresolvedCommanderAlias([]string) (string, string) { return "", "" }

// SessionID is the id of the engine's session a process belongs to: Devin
// does not tell its child processes.
func (e *Engine) SessionID([]string) string { return "" }

// ExecutorHost is the interface host of an executor profile: none.
func (e *Engine) ExecutorHost(engine.Profile) string { return "" }

// IsOfficialHost tells whether a host belongs to Devin's maker.
func (e *Engine) IsOfficialHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, d := range []string{"devin.ai", "cognition.ai", "windsurf.com", "codeium.com"} {
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

// ListModels lists the models of this machine's Devin login. The profile and
// the transport are not used: the list is the model option of a `devin acp` session.
func (e *Engine) ListModels(ctx context.Context, _ engine.Profile, _ http.RoundTripper) ([]string, error) {
	return e.listModels(ctx)
}

// SkillDir is where the delegation skill is installed inside a workspace.
func (e *Engine) SkillDir(workspace string) string {
	return filepath.Join(workspace, ".devin", "skills", "delegate-task")
}

// MainSessionCommand is how a main session is started, with the configured
// model when there is one.
func (e *Engine) MainSessionCommand(model string) (string, []string) {
	if model == "" {
		return "devin", nil
	}
	return "devin", []string{"--model", model}
}

// SanitizeMainSessionEnv removes from an inherited environment the variables
// that would pin a main session's model or permissions.
func (e *Engine) SanitizeMainSessionEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !isTainted(envName(kv)) {
			out = append(out, kv)
		}
	}
	return out
}

// GlobalSnapshot has nothing to read: the login of this machine is not a
// config file the bridge looks into.
func (e *Engine) GlobalSnapshot() ([]byte, error) { return nil, nil }

// LocalSourceProblem tells why a source cannot carry a role. Only this
// machine's login ("global") can; project files are not read.
func (e *Engine) LocalSourceProblem(source, _ string, _ []byte) string {
	if source == engine.SourceGlobal {
		return ""
	}
	return "用的是 Devin 引擎，它只能用本机登录，不读项目配置，请改选「本机登录」"
}

// PrepareLocalConfig writes nothing: the model is pinned by the launch
// environment.
func (e *Engine) PrepareLocalConfig(string, string, []byte, string) error { return nil }

// CopyLocalSettings copies nothing.
func (e *Engine) CopyLocalSettings(string, string, bool) (string, string, error) {
	return "none", "", nil
}

func isTainted(name string) bool {
	for _, t := range tainted {
		if t == name {
			return true
		}
	}
	return false
}

// envName is the variable name of a "NAME=value" entry.
func envName(kv string) string {
	if i := strings.IndexByte(kv, '='); i >= 0 {
		return kv[:i]
	}
	return kv
}

// NativeTools: devin acp routes edits and shell commands through the client
// when the client offers fs and terminal, and the delegated session refuses
// both. Offering neither makes it use its own tools in the workspace, under
// the accept-edits mode the session is pinned to.
func (e *Engine) NativeTools() bool { return true }
