// Package engine is the contract between the delegation core and one AI
// coding engine. The core — pulling config, reconciling identities, queueing,
// rounds, local records, local policy, the event stream, the local entry and
// the command line — knows no engine detail. Everything that depends on the
// engine lives behind this interface; v1 has one implementation (Claude Code).
package engine

import (
	"context"
	"net/http"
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

	// CommanderHost is the interface host a main session inherited from its
	// environment ("" when it inherited none).
	CommanderHost(env []string) string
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

// ModelReport is optional: an engine implements it when what a session
// reports for the model it runs on is not always a model name.
type ModelReport interface {
	// ModelIn returns the model in what a session reported for itself, or ""
	// when the report is not a model name — it names something else of the
	// engine's and says nothing about the model.
	ModelIn(reported string) string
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
