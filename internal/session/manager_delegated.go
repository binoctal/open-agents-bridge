package session

import (
	"fmt"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// DelegatedSessionSpec describes a local-only (delegated) session. Its
// identity arrives computed — Env is what the delegation subsystem's launch
// function produced — so this package never decides which platform,
// credential or model a session uses.
type DelegatedSessionSpec struct {
	// DelegationID and Role are written on the session's local-only mark.
	DelegationID string
	Role         string
	WorkDir      string
	// CLIType is the engine's session type (empty means "claude").
	CLIType string
	// SessionID is generated when empty. It must not be the id of an existing
	// session: a delegated session never takes over another session.
	SessionID      string
	Cols, Rows     int
	PermissionMode string // "default" or "plan"
	// EngineModeID is the engine permission mode the session is pinned to.
	EngineModeID string
	// Env overrides the bridge process environment. Keys this package sets
	// itself win, as with profile env.
	Env map[string]string
	// TerminalEnv is the base environment of commands the engine runs through
	// the terminal. Nil means the bridge process environment.
	TerminalEnv []string
	// StartupSettings is a settings layer given to the engine at session
	// start (ACP session/new _meta), outranking its settings files. Nil
	// sends nothing.
	StartupSettings map[string]any
	// NativeTools: the engine uses its own file and shell tools (see
	// AdapterConfig.NativeTools).
	NativeTools bool
}

// delegatedSpec is the internal form carried through createSession.
type delegatedSpec struct {
	delegationID string
	role         string
	engineModeID string
	env          map[string]string
	terminalEnv  []string
	startup      map[string]any
	nativeTools  bool
}

// StartDelegatedSession creates a local-only session, parallel to
// StartTaskSession. It shares the creation skeleton with cloud sessions —
// early registration, the message callback, Connect outside the lock and the
// rollback on failure — and differs in what it leaves out: no profile
// resolver, no shared config dir, no credential verdict, no fallback to the
// host login, no I/O log, no replay recording, no task registration. The
// session's messages reach the bridge's output callback with the session
// already marked local-only.
func (m *Manager) StartDelegatedSession(spec DelegatedSessionSpec) (*Session, error) {
	if spec.DelegationID == "" || spec.Role == "" {
		return nil, fmt.Errorf("a delegated session needs a delegation id and a role")
	}
	// Only the two modes that keep the engine asking for approval exist here:
	// a mode that auto-approves cannot be requested, by mistake or otherwise.
	if spec.PermissionMode != "default" && spec.PermissionMode != "plan" {
		return nil, fmt.Errorf("delegated sessions run in mode default or plan, not %q", spec.PermissionMode)
	}
	cliType := spec.CLIType
	if cliType == "" {
		cliType = "claude"
	}
	cols, rows := spec.Cols, spec.Rows
	if cols <= 0 {
		cols = 120
	}
	if rows <= 0 {
		rows = 30
	}
	return m.createSession(cliType, spec.WorkDir, spec.SessionID, cols, rows, spec.PermissionMode, nil, &delegatedSpec{
		delegationID: spec.DelegationID,
		role:         spec.Role,
		engineModeID: spec.EngineModeID,
		env:          spec.Env,
		terminalEnv:  spec.TerminalEnv,
		startup:      spec.StartupSettings,
		nativeTools:  spec.NativeTools,
	})
}

// applyDelegated configures a local-only session: the engine mode it is
// pinned to, the base environment of its terminal commands, the identity the
// delegation subsystem computed, and the adapter restrictions that follow
// from the mark (AdapterConfig.Delegated).
func applyDelegated(config *protocol.AdapterConfig, local *delegatedSpec) {
	config.ACPModeID = local.engineModeID
	config.TerminalEnv = local.terminalEnv
	config.Delegated = true
	config.NativeTools = local.nativeTools
	config.StartupSettings = local.startup
	if config.CustomEnv == nil {
		config.CustomEnv = map[string]string{}
	}
	mergeProfileEnv(config, local.env, "delegated")
}
