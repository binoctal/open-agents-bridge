package bridge

import (
	"context"
	"encoding/json"
	"os"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/agents"
	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/delegation/claudecode"
	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
	"github.com/binoctal/open-agents-bridge/internal/delegation/policy"
	"github.com/binoctal/open-agents-bridge/internal/logger"
	"github.com/binoctal/open-agents-bridge/internal/protocol"
	"github.com/binoctal/open-agents-bridge/internal/serverproof"
)

// The delegation subsystem of a bridge: a manager that runs the rounds on
// this machine, and a local entry the delegation commands reach it through.
// A delegated session has no outlet to the cloud (add-local-delegation):
// every path below that handles one is keyed on the session being
// local-only, so a bridge without the subsystem behaves exactly as before.

// modDelegation tags the log lines of the delegation side of the bridge.
const modDelegation = "delegation"

// delegationEngines makes the engines a delegation may run on, by the id the
// saved settings name. Production reads it once, when the bridge is built; a
// test puts a stand-in engine in its place.
var delegationEngines = func() map[string]engine.Engine {
	eng := claudecode.New(claudecode.WithAdapterManifest(agents.ClaudeAgentManifest()))
	return map[string]engine.Engine{eng.ID(): eng}
}

// delegationPolicy is the local policy of a delegated session as the manager
// calls it: it decides every permission request, and it defends git against
// hooks a model may write into a workspace.
type delegationPolicy struct{}

// Decide answers one permission request of a delegated session.
func (delegationPolicy) Decide(req protocol.PermissionRequest, workspaceDir, preset string) delegation.Decision {
	return delegation.Decision(policy.Decide(req, workspaceDir, preset))
}

// Env is the environment that points git of a workspace at the hooks the
// policy installed.
func (delegationPolicy) Env(hooksDir string) []string { return policy.HookEnv(hooksDir) }

// Install writes the hooks of the policy into a hooks directory.
func (delegationPolicy) Install(hooksDir string) error { return policy.InstallHooks(hooksDir) }

// wireDelegation builds the delegation manager and the local entry. Nothing
// starts here and nothing is written to disk: the manager sweeps its records
// when it starts and the entry listens when it starts.
//
// A bridge that cannot be given a delegation side logs why and keeps its
// cloud side. The two are independent: a round needs the cloud only for the
// saved config, and a cloud session never needs the delegation side.
func (b *Bridge) wireDelegation() {
	configDir := config.ConfigDir()
	engines := delegationEngines()
	processEnv := os.Environ()

	pullConfig := func(ctx context.Context) (*delegation.Config, error) {
		// 5e.1: the pull carries the machine token, and the entry listens
		// before the control plane has proved its identity. The pull refuses
		// until it has — the same check connect() makes before the token
		// goes into the upgrade URL.
		if err := serverproof.Ensure(b.config.ServerURL, nil); err != nil {
			return nil, &delegation.ConfigError{
				Kind:    delegation.ErrUnreachable,
				Message: "bridge 还没有确认云端的身份，暂时拿不到委托配置：" + err.Error(),
			}
		}
		return delegation.PullConfig(ctx, b.apiClient)
	}

	store := delegation.NewStore(configDir)
	mgr, err := delegation.NewManager(delegation.Options{
		Store:      store,
		Sessions:   b.sessions,
		Engines:    engines,
		PullConfig: pullConfig,
		ProcessEnv: processEnv,
		Decide:     delegationPolicy{},
		Hooks:      delegationPolicy{},
	})
	if err != nil {
		b.logError("[%s] Delegation is off for this bridge run: %v", modDelegation, err)
		return
	}
	b.delegation = mgr

	entry, err := delegation.NewEntry(delegation.EntryOptions{
		ConfigDir:  configDir,
		MachineID:  b.config.MachineID,
		Rounds:     mgr.Rounds(),
		Records:    store,
		PullConfig: pullConfig,
		Engines:    engines,
		ProcessEnv: processEnv,
		PathEnv:    os.Getenv("PATH"),
		Logf: func(format string, args ...any) {
			logger.Info("[%s] "+format, append([]any{modDelegation}, args...)...)
		},
	})
	if err != nil {
		b.logError("[%s] The local delegation entry is off for this bridge run: %v", modDelegation, err)
		return
	}
	b.delegationEntry = entry
}

// startDelegation starts the local side: the manager first, then the entry.
// Neither may keep the bridge from its cloud side, so a failure is logged
// and the start goes on.
func (b *Bridge) startDelegation() {
	if b.delegation == nil {
		return
	}
	if err := b.delegation.Start(); err != nil {
		b.logWarn("[%s] Could not mark what an earlier bridge left behind: %v", modDelegation, err)
	}
	if b.delegationEntry == nil {
		return
	}
	if err := b.delegationEntry.Start(); err != nil {
		b.logError("[%s] The local delegation entry is not listening; delegate commands fail until the bridge restarts: %v",
			modDelegation, err)
		b.delegationEntry = nil
	}
}

// stopDelegation stops the local side. The manager goes first, so a
// delegation command that waits for a round gets the result of that round;
// the entry stops once no command can be waiting. The manager stays wired:
// the sessions it is still closing keep their output off the cloud.
func (b *Bridge) stopDelegation() {
	if b.delegation == nil {
		return
	}
	b.delegation.Stop()
	if b.delegationEntry != nil {
		b.delegationEntry.Stop()
		b.delegationEntry = nil
	}
}

// handToDelegation is the only outlet of a local-only session. It says
// whether the message was one: then the message went to the delegation
// manager — as the delegation rig wires it — and must go nowhere else.
//
// The mark of the session decides, not the manager: a local-only session has
// no outlet to the cloud even on a bridge run that was given no manager.
func (b *Bridge) handToDelegation(sessionID string, msg protocol.Message) bool {
	if b.sessions == nil || !b.sessions.IsLocalOnly(sessionID) {
		return false
	}
	if b.delegation != nil {
		b.delegation.HandleSessionMessage(sessionID, msg)
	}
	return true
}

// withoutDelegated drops the ids the delegation manager owns. The cloud
// never hears of a delegated session, not even that it stopped.
func (b *Bridge) withoutDelegated(ids []string) []string {
	if b.delegation == nil {
		return ids
	}
	kept := ids[:0]
	for _, id := range ids {
		if !b.delegation.Owned(id) {
			kept = append(kept, id)
		}
	}
	return kept
}

// remoteCommandTimeout bounds one online-steering command on this side. The
// long leg is init, whose dependency install takes minutes; the API on the
// other end waits ten seconds for the reply and then gives up — the command
// still runs to its end here, and the session reads the outcome with status.
const remoteCommandTimeout = 10 * time.Minute

// handleDelegationCommand serves one delegation:command that the server
// relayed from an authorized cloud session (add-delegation-online-steering).
// The authorization itself was checked API-side — a bridge trusts the server
// WS the way the local entry trusts the socket's peer credentials — so this
// side only runs the command and answers with the same machinery the local
// entry serves. It runs on its own goroutine (see the dispatch case).
func (b *Bridge) handleDelegationCommand(msg Message) {
	payload, _ := msg.Payload.(map[string]interface{})
	if payload == nil {
		b.logWarn("[%s] A delegation:command arrived without a payload", modDelegation)
		return
	}
	blob, err := json.Marshal(payload)
	if err != nil {
		b.logWarn("[%s] A delegation:command could not be read back: %v", modDelegation, err)
		return
	}
	cmd, err := delegation.DecodeRemoteCommand(blob)
	if err != nil {
		b.logWarn("[%s] A delegation:command is not a command: %v", modDelegation, err)
		return
	}

	var reply delegation.RemoteReply
	if b.delegationEntry == nil {
		// The delegation side is off for this run (wiring failed, or the
		// entry is not listening): say so instead of dropping the frame.
		reply = delegation.RemoteReply{
			CorrelationID: cmd.CorrelationID, OK: false,
			Refusal: "INTERNAL: this bridge run has no delegation side",
		}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), remoteCommandTimeout)
		reply = b.delegationEntry.ServeRemote(ctx, blob)
		cancel()
	}
	if err := b.sendMessage(Message{
		Type:      "delegation:command_result",
		Payload:   reply,
		Timestamp: time.Now().UnixMilli(),
	}); err != nil {
		b.logWarn("[%s] The answer to delegation:command %s could not be sent: %v",
			modDelegation, cmd.CorrelationID, err)
	}
}
