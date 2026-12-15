// Package engine is the contract between the delegation core and one AI
// coding engine. The core — pulling config, reconciling identities, queueing,
// rounds, local records, local policy, the event stream, the local entry and
// the command line — knows no engine detail. Everything that depends on the
// engine lives behind this interface; v1 has one implementation (Claude Code).
package engine

import (
	"context"
	"net/http"
	"time"
)

// Profile is one identity profile as the cloud holds it.
type Profile struct {
	ID   string
	Name string
	// Vars are the profile's variables in plaintext. They exist in memory
	// only: nothing may log them or write them to a record.
	Vars map[string]string
}

// IsZero reports whether no profile was selected at all.
func (p Profile) IsZero() bool { return p.ID == "" && len(p.Vars) == 0 }

// LaunchInput is what a launch environment is built from.
type LaunchInput struct {
	// Profile is the identity to launch with. A zero Profile means the
	// engine's own default (the login of this machine).
	Profile Profile
	// Model is the configured model; empty means no model pin.
	Model string
	// ConfigDir, when set, is the private config directory of the session.
	// Empty leaves the engine's default.
	ConfigDir string
	// LogDir, when set, is where the engine writes its own host log.
	LogDir string
	// Source, when set, is the local config source the role reads its
	// platform, credential and model from ("project" or "global", ADR 0005)
	// instead of Profile. The engine then leaves its settings files in charge
	// of those, and pins the model only when Model is set.
	Source string
}

// Problem names one reason a profile or an environment cannot carry a
// delegated identity. Key is a variable or setting name — never a value.
type Problem struct {
	Code string
	Key  string
}

// None reports whether there is no problem.
func (p Problem) None() bool { return p.Code == "" }

// Reason codes of Problem.
const (
	// NoCredential: the profile carries none of the engine's credentials.
	NoCredential = "NO_CREDENTIAL"
	// OtherPlatform: the profile selects a platform the engine routes elsewhere.
	OtherPlatform = "OTHER_PLATFORM"
)

// Engine is what one engine contributes to delegation.
type Engine interface {
	// CredentialNames returns the variables that can authenticate a profile.
	CredentialNames() []string
	// ManagedSettingsPaths returns the administrator settings files the
	// engine reads.
	ManagedSettingsPaths() []string

	// ID is the value stored on the card for this engine.
	ID() string
	// CLIType is the session type the session manager starts.
	CLIType() string

	// PresetMode maps a permission preset ("standard" or "readonly") to the
	// engine permission mode a session is started in.
	PresetMode(preset string) (permissionMode string, ok bool)
	// EngineModeID is the mode a session reports and is pinned to while it
	// runs ("" when the engine has no mode for it).
	EngineModeID(permissionMode string) string

	// LaunchEnv builds the environment overrides of a session: the profile's
	// variables, then what the engine needs to honour the profile and the
	// configured model whatever its config files say. Keys set here win over
	// profile variables of the same name.
	LaunchEnv(in LaunchInput) map[string]string
	// ConfigDirFor is the private config directory of a role inside a
	// delegation's record directory.
	ConfigDirFor(delegationDir, role string) string

	// ProfileProblem reports why a profile cannot carry an identity.
	ProfileProblem(p Profile) Problem
	// TaintedProcessEnv returns the names of the variables in env that must
	// not be in the bridge process environment when delegated sessions
	// inherit it. Names only.
	TaintedProcessEnv(env []string) []string
	// TaintedManagedSettings reads the engine's managed settings and returns
	// the names of the keys that would override what the bridge gives a
	// session. The second value is false when the settings cannot be read.
	TaintedManagedSettings() (keys []string, ok bool)

	// ModelMatches tells whether a model the session reported agrees with
	// the configured one.
	ModelMatches(configured, reported string) bool
	// An empty family disables substitutions. Higher ranks win within a family.
	ModelFamily(id string) (family string, rank int, medium, priority bool)
	ProbesHostModels() bool

	// CommanderHost is the interface host a main session inherited from its
	// environment ("" when it inherited none).
	CommanderHost(env []string) string
	// CommanderModel is the model a main session inherited from its
	// environment ("" when it inherited none).
	CommanderModel(env []string) string
	// SessionID is the id of the engine's session a process belongs to (the
	// variable the engine sets for the processes it starts, "" outside one):
	// the session a delegation command or an MCP tool call runs in.
	SessionID(env []string) string
	// ExecutorHost is the interface host of an executor profile ("" when the
	// profile names none).
	ExecutorHost(p Profile) string
	// IsOfficialHost tells whether a host belongs to the engine's own maker.
	IsOfficialHost(host string) bool

	// ListModels asks the platform of a profile for its model list. An error
	// means the list could not be obtained — never a reason to refuse.
	ListModels(ctx context.Context, p Profile, transport http.RoundTripper) ([]string, error)

	// SkillDir is where the delegation skill is installed inside a workspace.
	SkillDir(workspace string) string
	// MainSessionCommand is how a main session of this engine is started,
	// with the configured model when it has one.
	MainSessionCommand(model string) (program string, args []string)
	// SanitizeMainSessionEnv removes from an inherited environment the
	// variables that would give a main session an identity of its own; the
	// launch environment applied afterwards decides.
	SanitizeMainSessionEnv(env []string) []string
}

// CommanderModelNamer is optional: an engine implements it when it can name
// the variables CommanderModel reads, so a refusal can name them without the
// delegation core knowing them. Names only.
type CommanderModelNamer interface {
	CommanderModelNames() []string
	// UnresolvedCommanderAlias reports the model alias whose real model
	// CommanderModel cannot read because the variable that would resolve it
	// is missing or blank. Both results are empty when the environment has
	// no such alias; the second result is the variable's real name.
	UnresolvedCommanderAlias(env []string) (alias, resolvingName string)
}

// ModelReport is optional: an engine implements it when what a session
// reports for the model it runs on is not always a model name.
type ModelReport interface {
	// ModelIn returns the model in what a session reported for itself, or ""
	// when the report is not a model name — it names something else of the
	// engine's and says nothing about the model.
	ModelIn(reported string) string
}

// Local config sources of a delegated role (ADR 0005).
const (
	SourceProject = "project"
	SourceGlobal  = "global"
)

// LocalSources is optional: an engine implements it when a delegated role may
// take its platform, credential and model from this machine's own config
// files — the project's or the machine's global one — instead of a cloud
// profile. Nothing of those files is ever sent anywhere.
type LocalSources interface {
	// GlobalSnapshot reads this machine's global config and keeps only what
	// names a platform, a credential or a model. nil when there is nothing.
	GlobalSnapshot() ([]byte, error)
	// LocalSourceProblem tells why a source cannot carry a role, "" when its
	// config names a platform address or a credential. workspace is the
	// directory the session works in; snapshot is what GlobalSnapshot gave.
	LocalSourceProblem(source, workspace string, snapshot []byte) string
	// PrepareLocalConfig writes into a role's private config directory what
	// its session is to read: for the global source the snapshot, and for
	// either source the model pins when a model is set.
	PrepareLocalConfig(source, configDir string, snapshot []byte, model string) error
	// CopyLocalSettings copies the source repository's local, uncommitted
	// settings file into the workspace without the keys that decide a
	// permission (permissions, hooks). It never changes or uploads the
	// source. A file already in the workspace is kept unless overwrite.
	// It says what it did: "copied", "kept" or "none" (nothing to copy), and
	// the file's path relative to the workspace, for the caller to keep out
	// of git.
	CopyLocalSettings(sourceRepo, workspace string, overwrite bool) (status, rel string, err error)
}

// HostLogin is optional: an engine implements it when a role of the global
// source may run on this machine's own login when the global settings name
// no platform or credential (ADR 0004).
type HostLogin interface {
	// HostLoginVars returns the launch variables that carry the login for at
	// least need more time. nil and "" when the global settings name a
	// platform or credential themselves (snapshot is GlobalSnapshot's); nil
	// and a reason when the login is wanted and cannot be used.
	HostLoginVars(snapshot []byte, need time.Duration) (map[string]string, string)
}

// SessionOverlay is optional: an engine implements it when a model set on a
// role must beat a model the project's own config file pins. The returned
// document is handed to the engine at session start as a settings layer that
// outranks the files it reads; it never carries a credential.
type SessionOverlay interface {
	// SessionSettings returns the overlay for a model, nil when model is empty.
	SessionSettings(model string) map[string]any
}

// ToolHooks is optional: an engine implements it when it can run a command
// before each tool call and let that command refuse the call with a reason
// the model reads. The returned document goes into the same startup settings
// layer as SessionOverlay's; it never carries a credential.
type ToolHooks interface {
	// ToolHookSettings returns the settings that run command before every
	// tool call that edits a file or runs a command.
	ToolHookSettings(command string) map[string]any
}

// SettingsGuard is optional: an engine implements it when files the engine
// reads on its own can decide a permission in the place of the local policy.
type SettingsGuard interface {
	// SessionSettingsProblem tells why no session of a role may be started:
	// a file the engine reads at startup would let it edit or run a command
	// without asking the local policy. "" when nothing stands in the way.
	// workspace is the directory the session works in; configDir is the
	// private config directory the session reads its own settings from. The
	// reason names files and keys, never values.
	SessionSettingsProblem(workspace, configDir string) string
}
