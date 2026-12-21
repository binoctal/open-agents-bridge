package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/agents"
	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/delegation/claudecode"
	"github.com/binoctal/open-agents-bridge/internal/delegation/devin"
	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
	"github.com/binoctal/open-agents-bridge/internal/delegation/policy"
	"github.com/binoctal/open-agents-bridge/internal/delegation/skill"
	"github.com/binoctal/open-agents-bridge/internal/logger"
	"github.com/binoctal/open-agents-bridge/internal/protocol"
	"github.com/binoctal/open-agents-bridge/internal/resgroup"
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
	cc := claudecode.New(claudecode.WithAdapterManifest(agents.ClaudeAgentManifest()))
	dv := devin.New()
	return map[string]engine.Engine{cc.ID(): cc, dv.ID(): dv}
}

// delegationEngineIDs is the capability-report form of delegationEngines:
// the ids alone, sorted, so the web's engine dropdown has a real source.
func delegationEngineIDs() []string {
	engines := delegationEngines()
	ids := make([]string, 0, len(engines))
	for id := range engines {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// delegationPolicy is the local policy of a delegated session as the manager
// calls it: it decides every permission request, and it defends git against
// hooks a model may write into a workspace.
type delegationPolicy struct{}

// Decide answers one permission request of a delegated session.
func (delegationPolicy) Decide(req protocol.PermissionRequest, scope policy.Scope, preset string) delegation.Decision {
	return delegation.Decision(policy.DecideIn(req, scope, preset))
}

// Env is the environment that points git of a workspace at the hooks the
// policy installed.
func (delegationPolicy) Env(hooksDir string) []string { return policy.HookEnv(hooksDir) }

// Install writes the hooks of the policy into a hooks directory.
func (delegationPolicy) Install(hooksDir string, gitDirs []string) error {
	return policy.InstallHooks(hooksDir, gitDirs...)
}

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
	// The resource group of delegated processes (ADR 0013): what the machine's
	// own config says — enabled by default, caps derived from the machine.
	resgroup.Configure(b.config.ResourceCaps())

	pullConfig := func(ctx context.Context, project string, profileNames ...string) (*delegation.Config, error) {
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
		// The gate cache is written by the callers that overlay the local
		// delegation file: the cloud card alone is not the effective setting.
		return delegation.PullConfig(ctx, b.apiClient, project, profileNames...)
	}

	store := delegation.NewStore(configDir)
	b.delegationStore = store
	b.delegationPullConfig = pullConfig
	mgr, err := delegation.NewManager(delegation.Options{
		Store:      store,
		Sessions:   b.sessions,
		Engines:    engines,
		PullConfig: pullConfig,
		ProcessEnv: processEnv,
		Decide:     delegationPolicy{},
		Hooks:      delegationPolicy{},
		ToolHook:   toolHookCommand(configDir, b.config.MachineID),

		MaxConcurrentRounds: b.config.MaxConcurrentRounds(),
	})
	if err != nil {
		b.logError("[%s] Delegation is off for this bridge run: %v", modDelegation, err)
		return
	}
	b.delegation = mgr
	// The numbers a delegation:query asks for are worked out on demand and
	// answered over the WS (ADR 0016); nothing here uploads on its own.
	b.delegationStats = &delegation.StatsReporter{Store: store}
	// The commander spans (ADR 0011) read the Claude Code session records;
	// without a place to read them from, spans say missing.
	claudeDir, _ := skill.ClaudeConfigDir()
	b.delegationSpans = &delegation.SpansReporter{
		Store:           store,
		ConfigDir:       configDir,
		ClaudeConfigDir: claudeDir,
	}

	entry, err := delegation.NewEntry(delegation.EntryOptions{
		ConfigDir:  configDir,
		MachineID:  b.config.MachineID,
		Rounds:     mgr.Rounds(),
		Records:    store,
		PullConfig: pullConfig,
		ReportProject: func(project string) {
			if serverproof.Ensure(b.config.ServerURL, nil) == nil {
				// Fire-and-forget: the hourly throttle self-heals, so failures only need a trace to debug "why is the project missing on the web".
				if _, _, err := b.apiClient.PostWithStatusTimeout("/api/bridge/delegation-project-seen", map[string]string{"project": project}, 5*time.Second); err != nil {
					logger.Debug("[%s] The project-seen report for %s failed: %v", modDelegation, project, err)
				}
			}
		},
		Engines:    engines,
		ProcessEnv: processEnv,
		PathEnv:    os.Getenv("PATH"),
		EntrySkill: func(configured bool) string { return syncEntrySkill(configDir, configured) },
		// Why the resource group is not in effect, when it is not (ADR 0013).
		ResourceCapNotice: resgroup.StatusNotice,
		Logf: func(format string, args ...any) {
			logger.Info("[%s] "+format, append([]any{modDelegation}, args...)...)
		},
	})
	if err != nil {
		b.logError("[%s] The local delegation entry is off for this bridge run: %v", modDelegation, err)
		return
	}
	b.delegationEntry = entry
	b.entrySkillAtStart = func() { syncEntrySkillAtStart(configDir, pullConfig) }
}

// syncEntrySkill keeps the delegate-entry skill in the person's Claude Code
// skills in line (skill.SyncEntry: installed once a delegation config is
// saved, an old copy brought up to date) and says its state. Each write is
// logged with where it went and how to undo it.
func syncEntrySkill(bridgeDir string, configured bool) string {
	claudeDir, err := skill.ClaudeConfigDir()
	if err != nil {
		return skill.EntryStateMissing
	}
	state, path, outcome, err := skill.SyncEntry(claudeDir, bridgeDir, configured)
	switch {
	case err != nil:
		logger.Warn("[%s] Could not write the delegate-entry skill %s: %v", modDelegation, path, err)
	case outcome == skill.EntryInstalled:
		logger.Info("[%s] Installed the delegate-entry skill: %s (Claude Code in any repository can now delegate; to turn this off: open-agents-bridge delegate setup --off)", modDelegation, path)
	case outcome == skill.EntryUpdated:
		logger.Info("[%s] Updated the delegate-entry skill: %s", modDelegation, path)
	}
	return state
}

// entrySkillTries and entrySkillWait bound how long a start keeps asking a
// cloud it cannot reach yet whether a delegation config is saved: the pull
// waits for the control plane to prove itself, which the connection does.
var (
	entrySkillTries = 20
	entrySkillWait  = 15 * time.Second
)

// syncEntrySkillAtStart runs syncEntrySkill once per bridge start with the
// account's answer. A cloud never reached leaves only the update of an old
// copy, which needs no answer.
func syncEntrySkillAtStart(bridgeDir string, pull func(context.Context, string, ...string) (*delegation.Config, error)) {
	for i := 0; i < entrySkillTries; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), delegation.PullTimeout)
		_, err := pull(ctx, "")
		cancel()
		if delegation.ConfigPullSettled(err) {
			syncEntrySkill(bridgeDir, delegation.HasSavedConfig(err))
			return
		}
		time.Sleep(entrySkillWait)
	}
	syncEntrySkill(bridgeDir, false)
}

// startDelegation starts the local side: the manager first, then the entry.
// Neither may keep the bridge from its cloud side, so a failure is logged
// and the start goes on. Nothing here reports to the cloud (ADR 0016): the
// stats, the spans and the attention list stay on this machine until a
// delegation:query asks for them.
func (b *Bridge) startDelegation() {
	if b.delegation == nil {
		return
	}
	if err := b.delegation.Start(); err != nil {
		b.logWarn("[%s] Could not mark what an earlier bridge left behind: %v", modDelegation, err)
	}
	if b.entrySkillAtStart != nil {
		go b.entrySkillAtStart()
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

// The kinds a delegation:query may ask for (ADR 0016): the round stats
// (ADR 0003), the commander spans and the gate counts (ADR 0011), and the
// attention list (ADR 0009) — all worked out here, on demand.
const (
	delegationQueryStats     = "stats"
	delegationQuerySpans     = "spans"
	delegationQueryAttention = "attention"
)

// delegationQueryResult is the answer to one delegation:query: the
// correlationId and the kind of the ask, whether it could be answered, an
// error code when it could not, and the data — the same body the old POST
// carried, so the API can relay it unchanged (ADR 0016).
type delegationQueryResult struct {
	CorrelationID string `json:"correlationId"`
	Kind          string `json:"kind"`
	OK            bool   `json:"ok"`
	Error         string `json:"error,omitempty"`
	Data          any    `json:"data,omitempty"`
}

// handleDelegationQuery serves one delegation:query the server relayed for
// the web (ADR 0016): the bridge no longer uploads run stats, commander
// spans or the attention list — it works them out here and answers over the
// WS, with the numbers and labels the old uploads carried and nothing else.
// Own goroutine (see the dispatch case): the spans read every commander
// session record on the machine, which can take a while, and the read loop
// keeps serving everything else meanwhile.
func (b *Bridge) handleDelegationQuery(msg Message) {
	payload, _ := msg.Payload.(map[string]interface{})
	if payload == nil {
		b.logWarn("[%s] A delegation:query arrived without a payload", modDelegation)
		return
	}
	correlationID, _ := payload["correlationId"].(string)
	kind, _ := payload["kind"].(string)

	result := delegationQueryResult{CorrelationID: correlationID, Kind: kind}
	switch {
	case correlationID == "":
		// Wire-level trouble only: the API always sends a correlation id.
		result.Error = "INTERNAL: a query needs a correlationId"
	case b.delegation == nil:
		// The delegation side is off for this run: no numbers from this
		// machine, said as an answer instead of a silence.
		result.Error = "no_delegation"
	default:
		data, err := b.delegationQueryData(kind)
		switch {
		case errors.Is(err, errUnknownQueryKind):
			result.Error = "unknown_kind"
		case err != nil:
			logger.Debug("[%s] A delegation:query of %s could not be worked out: %v", modDelegation, kind, err)
			result.Error = "internal"
		default:
			result.OK, result.Data = true, data
		}
	}
	if err := b.sendMessage(Message{
		Type:      "delegation:query_result",
		Payload:   result,
		Timestamp: time.Now().UnixMilli(),
	}); err != nil {
		b.logWarn("[%s] The answer to delegation:query %s could not be sent: %v",
			modDelegation, correlationID, err)
	}
}

// errUnknownQueryKind is the answer to a kind this bridge does not know:
// version skew between the web and this machine, said as ok:false instead
// of a dropped frame.
var errUnknownQueryKind = errors.New("unknown query kind")

// delegationQueryData works out the data of one kind: the exact body the
// old POST to the cloud carried (numbers and labels only — ADR 0003/0011).
func (b *Bridge) delegationQueryData(kind string) (any, error) {
	switch kind {
	case delegationQueryStats:
		if b.delegationStats == nil {
			return nil, errNoReporter
		}
		// The snapshot carries the {runs: [...]} body the old POST had,
		// capped at MaxRunStatsPerPost rows with truncated set past it.
		return b.delegationStats.RunStats()
	case delegationQuerySpans:
		if b.delegationSpans == nil {
			return nil, errNoReporter
		}
		return b.delegationSpans.Snapshot()
	case delegationQueryAttention:
		// The snapshot carries the {items: [...]} body the old POST had,
		// capped at MaxAttentionItems with truncated set past it.
		return b.delegation.Attention()
	default:
		return nil, errUnknownQueryKind
	}
}

// errNoReporter stands in when the wiring could not build the piece a kind
// is answered from.
var errNoReporter = errors.New("the reporter is not wired")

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

// probeModelsTimeout bounds one model-list probe the server relayed: the
// profile fetch and the platform ask together. The DO on the other end gives
// up earlier (its ten-second contract, shortened by the route), so this is
// the inner budget only — a probe that runs long still answers here, and the
// late answer is dropped there.
const probeModelsTimeout = 8 * time.Second

// profileFetchTimeout bounds one read of a profile's plaintext variables.
const profileFetchTimeout = 3 * time.Second

// probeModelsEngineDefault is the engine id of a probe that names none: the
// one engine of v1. The sender (the API) reads the id out of this bridge's
// own capability report, so a probe naming an unknown id is version skew.
const probeModelsEngineDefault = "claude-code"

// handleDelegationProbeModels serves one delegation:probe_models the server
// relayed for the web's delegation card
// (add-delegation-engine-choice-and-machine-probe). The card asks before
// anything is saved, so the profile's plaintext is fetched here with this
// bridge's own machine token, used for one ListModels ask, and dropped —
// never logged, never written anywhere. Own goroutine (see the dispatch
// case): the read loop keeps serving everything else while the platform is
// being asked.
func (b *Bridge) handleDelegationProbeModels(msg Message) {
	payload, _ := msg.Payload.(map[string]interface{})
	if payload == nil {
		b.logWarn("[%s] A delegation:probe_models arrived without a payload", modDelegation)
		return
	}
	correlationID, _ := payload["correlationId"].(string)
	profileID, _ := payload["profileId"].(string)
	hostLogin, _ := payload["hostLogin"].(bool)
	engineID, _ := payload["engine"].(string)
	if engineID == "" {
		engineID = probeModelsEngineDefault
	}

	var reply delegation.RemoteReply
	if correlationID == "" || (profileID == "" && !hostLogin) {
		// Wire-level trouble only: the API always sends a correlation id and
		// either a profile or the host-login mark. Same shape as the command
		// path's malformed case, so the sender can tell a broken probe from
		// a plain "no list".
		reply = delegation.RemoteReply{
			CorrelationID: correlationID, OK: false,
			Refusal: "INTERNAL: a probe needs a correlationId and a profileId or the host login",
		}
	} else {
		var models []string
		var note string
		if hostLogin {
			models, note = b.probeHostLoginModels(engineID)
		} else {
			models, note = b.probeProfileModels(profileID, engineID)
		}
		data, err := json.Marshal(map[string]interface{}{"models": models, "note": note})
		if err != nil {
			data = []byte(`{"models":[],"note":"internal"}`)
		}
		reply = delegation.RemoteReply{CorrelationID: correlationID, OK: true, Data: data}
	}
	if err := b.sendMessage(Message{
		Type:      "delegation:probe_models_result",
		Payload:   reply,
		Timestamp: time.Now().UnixMilli(),
	}); err != nil {
		b.logWarn("[%s] The answer to delegation:probe_models %s could not be sent: %v",
			modDelegation, correlationID, err)
	}
}

// probeProfileModels fetches one profile's variables with the machine token
// and asks the engine's platform for its model list. Every failure is an
// empty list with a note — the card's manual fallback — never an error,
// mirroring the cloud-side probe's contract. The variables exist in memory
// only for the duration of the ask.
func (b *Bridge) probeProfileModels(profileID, engineID string) ([]string, string) {
	if b.delegationEntry == nil {
		// The delegation side is off for this run: no list from this machine.
		return nil, "no_entry"
	}
	eng, ok := delegationEngines()[engineID]
	if !ok {
		return nil, "unknown_engine"
	}
	// Same posture as pullConfig: the machine token goes to the configured
	// server over TLS, and only once the server's identity holds.
	if err := serverproof.Ensure(b.config.ServerURL, nil); err != nil {
		return nil, "unreachable"
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeModelsTimeout)
	defer cancel()
	body, status, err := b.apiClient.GetWithStatusTimeout(
		"/api/bridge/engine-profile/"+url.PathEscape(profileID), profileFetchTimeout)
	if err != nil || status != 200 {
		// Status and error class only; the fetch carries no variable values.
		return nil, "profile_unavailable"
	}
	var fetched struct {
		Profile struct {
			ID   string            `json:"id"`
			Name string            `json:"name"`
			Env  map[string]string `json:"env"`
		} `json:"profile"`
	}
	if err := json.Unmarshal(body, &fetched); err != nil || fetched.Profile.ID == "" {
		return nil, "profile_unavailable"
	}
	models, err := eng.ListModels(ctx, engine.Profile{
		ID: fetched.Profile.ID, Name: fetched.Profile.Name, Vars: fetched.Profile.Env,
	}, nil)
	if err != nil || len(models) == 0 {
		return nil, "no_list"
	}
	sort.Strings(models)
	return models, ""
}

// probeHostLoginModels asks the platform of the bridge process's own
// environment — the one a host-login session inherits — for its model list.
// No profile is fetched and no machine token is spent: the variables are
// already in this process. Same contract as probeProfileModels: every
// failure is an empty list with a note.
func (b *Bridge) probeHostLoginModels(engineID string) ([]string, string) {
	if b.delegationEntry == nil {
		// The delegation side is off for this run: no list from this machine.
		return nil, "no_entry"
	}
	eng, ok := delegationEngines()[engineID]
	if !ok {
		return nil, "unknown_engine"
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeModelsTimeout)
	defer cancel()
	models, err := eng.ListModels(ctx, engine.Profile{
		ID: "host-login", Name: "host login", Vars: claudecode.HostProbeEnv(),
	}, nil)
	if err != nil || len(models) == 0 {
		return nil, "no_list"
	}
	sort.Strings(models)
	// Full model names only: the card never stores an alias such as opus,
	// which names a different model on every platform and release.
	return models, ""
}

// toolHookCommand makes the command a delegated session runs before each tool
// call: this very program, asking the local entry of this machine identity.
// Nil — no hook — when the program cannot name its own path.
func toolHookCommand(configDir, machineID string) func(delegationID, role string) string {
	exe, err := os.Executable()
	if err != nil || exe == "" || machineID == "" {
		return nil
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	socket := delegation.SocketPath(configDir, machineID)
	return func(delegationID, role string) string {
		if !delegation.ValidID(delegationID) || !delegation.IsDelegatedRole(role) {
			return ""
		}
		return shellQuote(exe) + " delegate hook pretool --socket " + shellQuote(socket) +
			" --id " + delegationID + " --role " + role
	}
}

// shellQuote quotes a word for sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
