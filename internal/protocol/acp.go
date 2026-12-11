package protocol

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/command"
	bridgeconfig "github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/filesystem"
	"github.com/binoctal/open-agents-bridge/internal/logger"
	"github.com/binoctal/open-agents-bridge/internal/replay"
	"github.com/binoctal/open-agents-bridge/internal/resgroup"
)

// terminalState stores the state of a terminal command
type terminalState struct {
	output    string
	exitCode  int
	signal    string
	truncated bool
	done      bool
	doneChan  chan struct{}
}

// Line caps for the engine's stdio (2026-12-05, GLM webReader): a single
// JSON-RPC frame can carry a whole web page. Each adapter copies the stdout
// cap into its own field, so a test shortens one adapter's cap without a
// write racing the readers of adapters started by other tests.
const (
	// maxStdoutLine is the most one stdout line may hold. A longer one is
	// dropped with a local log line and reading goes on: the connection, and
	// the round, survive a frame the adapter cannot use anyway.
	maxStdoutLine = 64 << 20 // 64MB
	// maxStderrLine is the most of one stderr line that is forwarded. The
	// rest of the line is dropped, but reading must go on whatever the
	// engine prints: a reader that stops fills the pipe and wedges the
	// engine behind it.
	maxStderrLine = 64 << 10 // 64KB
)

// lineHeadBytes is how much of a dropped over-long line is kept for the log.
const lineHeadBytes = 8192

// defaultTerminalRetention is how long a command that will not run any more
// keeps its output and exit status for the engine to read.
const defaultTerminalRetention = 30 * time.Second

// forgetTerminalLater drops a command that finished or was refused once the
// engine has had time to read what it keeps. Every path that ends a command
// calls it: a refusal used to keep its state until the engine released the
// terminal or the session ended, and a delegated session is refused by policy
// many times over a long life.
func (a *ACPAdapter) forgetTerminalLater(terminalID string) {
	retention := a.terminalRetention
	if retention <= 0 {
		retention = defaultTerminalRetention
	}
	go func() {
		time.Sleep(retention)
		a.terminalMu.Lock()
		delete(a.terminals, terminalID)
		a.terminalMu.Unlock()
	}()
}

// The initialize-response timeout has a SINGLE source of truth:
// defaultACPHandshakeTimeout in manager.go (same package). The adapter is
// constructed with that value and Manager.tryACP re-injects it unconditionally.
// A second default here once produced a 30s production timeout while tests
// (which set the override explicitly) stayed green — see acp-startup-hardening.

// turnIdleTimeout is how long a turn may go without any protocol traffic
// (either direction) before the watchdog declares it stalled. Matches the
// workflow task idle watchdog budget.
const turnIdleTimeout = 5 * time.Minute

// turnIdleTimeoutWithTools is the budget while at least one tool call is still
// in flight. A long build or full test run emits no wire traffic for minutes;
// that silence is expected, not a stall.
const turnIdleTimeoutWithTools = 30 * time.Minute

// turnIdleTimeoutEnv overrides turnIdleTimeout (Go duration, e.g. "10m").
// The longer in-flight-tool budget is never shorter than the override.
const turnIdleTimeoutEnv = "OPEN_AGENTS_TURN_IDLE_TIMEOUT"

// TurnWatchdogInterval is how often the watchdog looks at a running turn. A
// variable so a test can make it look more often.
var TurnWatchdogInterval = 15 * time.Second

// turnIdleLimit returns the idle budget for the current turn state.
func turnIdleLimit(toolsInFlight bool) time.Duration {
	base := turnIdleTimeout
	if v := os.Getenv(turnIdleTimeoutEnv); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			base = d
		}
	}
	if toolsInFlight && turnIdleTimeoutWithTools > base {
		return turnIdleTimeoutWithTools
	}
	return base
}

// TurnIdleLimit is the watchdog's idle budget of a running turn. A caller
// that judges a stalled turn behind the watchdog takes the budget with tools
// in flight — the longer one, whatever the environment says — so that it
// never judges before the watchdog has had its look.
func TurnIdleLimit(toolsInFlight bool) time.Duration { return turnIdleLimit(toolsInFlight) }

// LastActivity is when the engine last sent a frame or was sent one. It is
// what the turn watchdog measures the idle time from.
func (a *ACPAdapter) LastActivity() time.Time {
	return time.Unix(0, a.lastActivity.Load())
}

// defaultPermissionPromptTimeout bounds how long a gated terminal command
// waits for the user's approval. It must stay BELOW turnIdleTimeout: the
// rejection reply itself is wire traffic that resets the idle watchdog, so a
// timed-out prompt ends the turn cleanly (the agent sees the rejection and
// reports it) instead of tripping TURN_IDLE_TIMEOUT.
const defaultPermissionPromptTimeout = 4 * time.Minute

// ACPAdapter implements the Agent Client Protocol (ACP)
type ACPAdapter struct {
	// maxLine is this adapter's stdout line cap (maxStdoutLine unless a test
	// shortens it before Connect).
	maxLine int

	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	stderr    io.ReadCloser
	connected atomic.Bool
	// droppedLines counts the stdout lines dropped over maxLine.
	droppedLines atomic.Int64
	// callback holds the subscriber (a func(Message)). It is stored
	// atomically: the read loop and the goroutines it starts emit while
	// Connect's caller is still subscribing — an agent that answers
	// session/new at once, with a mode switch to apply, emits its first
	// message before Subscribe runs.
	callback   atomic.Value // func(Message)
	requestID  atomic.Int64
	mu         sync.Mutex
	sessionID  string // guarded by sessionMu; use getSessionID/setSessionID
	sessionMu  sync.RWMutex
	workDir    string
	safeFS     *filesystem.SafeFileSystem // Security-hardened file operations
	terminals  map[string]*terminalState  // terminalId -> state
	terminalMu sync.RWMutex
	// Token usage tracking (estimated from text length; only used when the
	// agent never reports real counts).
	inputTokens  atomic.Int64
	outputTokens atomic.Int64
	// reported is the session-cumulative usage the agent itself reported:
	// PromptResponse.usage (per turn, summed here) and usage_update
	// (context occupancy + cumulative cost).
	reportedMu sync.Mutex
	reported   reportedUsage
	// Signal channels for initialization sequencing
	initDone chan struct{} // closed when initialize response received
	// initTimeout bounds the wait for the initialize response inside Connect.
	// Zero means defaultInitTimeout; the Manager lowers it so protocol
	// auto-detection against a non-ACP command doesn't block for the full
	// production budget.
	initTimeout time.Duration
	// Agent-death reporting (known-issue #17): monitorProcess records the
	// wait exit code and closes procExited; readMessages' stdout-EOF path
	// (the authoritative death signal) picks it up and emits the same
	// exit_code status message the PTY path uses, so the bridge stops the
	// session and the manager's exit callback fires instead of wedging the
	// task in running.
	procExitCode     atomic.Int64 // -1 until the wait returns
	procExited       chan struct{}
	manualDisconnect atomic.Bool // Disconnect() in progress: EOF is expected, not death
	// Agent health tracking
	consecutiveErrors atomic.Int32
	isProcessing      atomic.Bool // true while waiting for session/prompt response
	// Turn bookkeeping. lastPromptID ties prompt responses back to the request
	// that started the turn: matching by id (not by result shape) keeps
	// isProcessing from latching when an agent replies without a stopReason
	// field. lastActivity feeds the turn idle watchdog — a turn with no wire
	// traffic for turnIdleTimeout is reported and unblocked instead of
	// wedging the session silently (staging 2026-09-23: tool completed but
	// the final reply never arrived, every later prompt timed out quietly).
	lastPromptID atomic.Value // string; "" when no prompt is in flight
	lastActivity atomic.Int64 // unix nano of last frame sent or received
	// activeTools holds tool_call ids not yet completed/failed in the current
	// turn; the watchdog grants them a longer idle budget.
	activeTools   map[string]time.Time // tool_call id -> first seen
	activeToolsMu sync.Mutex
	unknownMu     sync.Mutex
	unknownSeen   map[string]struct{} // methods already warned about as unknown requests
	// permMode is the session's bridge-level permission mode, frozen at
	// Connect. Modes without explicit auto-approval gate terminal/create
	// commands on a user permission round-trip — the ACP agent delegates
	// shell execution to us (terminal/create), so the SDK's own
	// defaultMode/allow rules never see these commands and without this gate
	// a "default" session would run arbitrary shell with zero approval
	// (staging forensics 2026-09-23: `uname -a` in default mode executed via
	// Terminal tool with no permission:request ever sent).
	permMode   string
	permModeMu sync.RWMutex
	// desiredModeID is the ACP mode id to apply with session/set_mode before the
	// session is exposed (empty = engine does not use ACP modes).
	desiredModeID string
	// startupSettings is sent with session/new (see AdapterConfig).
	startupSettings map[string]any
	// rpcWaiters routes responses of bridge-initiated requests (set_mode) back
	// to their callers, keyed by request id.
	rpcWaiters map[string]chan rpcReply
	rpcMu      sync.Mutex
	// permPromptTimeout overrides defaultPermissionPromptTimeout (tests).
	permPromptTimeout time.Duration
	// terminalRetention is how long a finished or refused command keeps its
	// output and exit status for the engine to read (tests shorten it).
	terminalRetention time.Duration
	// pendingPerms holds terminal commands waiting on a permission answer,
	// keyed by terminalID (which doubles as the permission request id).
	pendingPerms map[string]*pendingTerminal
	// awaitingPerms holds the agent's own permission requests
	// (session/request_permission) still waiting on the user, keyed by
	// fmt.Sprint(id). Guarded by terminalMu. A turn with an open question is
	// waiting on a human, not wedged — see waitForTurnEnd.
	awaitingPerms map[string]struct{}
	// Replay recording (off by default): when non-nil, raw wire frames are
	// mirrored to a script file at the stdio boundary. A nil recorder makes
	// every hook a no-op, so the production path pays nothing. recorderMu
	// guards the field itself: frames are recorded from both the SendMessage
	// caller and the readMessages goroutine, and a write failure nils the
	// recorder from either side.
	recorder   *replay.Recorder
	recorderMu sync.Mutex
	// delegated marks a local-only session (AdapterConfig.Delegated): every
	// permission decision is made by local policy, whatever the mode.
	delegated bool
	// nativeTools: no client capabilities are advertised (AdapterConfig.NativeTools).
	nativeTools bool
	// terminalEnv is the base environment for terminal/create commands
	// (AdapterConfig.TerminalEnv). Nil means the bridge process environment.
	terminalEnv []string
	// commands is the process group the terminal commands of a delegated
	// session run in, started at the first of them and ended with the
	// session (terminalMu). A cloud session keeps the bridge's own group.
	// commandsEnded is set when the session ended them: a command still on
	// its way to start then does not start (terminalMu).
	commands      *commandGroup
	commandsEnded bool
	// sessionScope is the resource-group scope a delegated session's own
	// process runs in (ADR 0013), stopped when the session ends; nil for the
	// commander's session and one that never connected.
	sessionScope *resgroup.Launch
	// terminalScopes are the scopes of a delegated session's terminal
	// commands, stopped when the session ends them: a process that escaped
	// the process group with setsid is still inside its cgroup (terminalMu).
	terminalScopes []*resgroup.Launch
	// terminalSeq numbers a delegated session's terminal commands, for their
	// scope names.
	terminalSeq atomic.Int32
	// sessionMark is what tells the processes of a delegated session apart
	// from every other process (launchEnv, endDescendants); "" otherwise.
	sessionMark string
	// reportedModel is the model the engine reported for the session
	// (configOptions id "model"), "" when it reported none.
	reportedModelMu sync.RWMutex
	reportedModel   string
	// authKind is the kind of identity the engine reported for itself
	// (_auth/status_update). Only the kind is kept: the report also carries
	// account names, which never belong in a record.
	authKindMu sync.RWMutex
	authKind   string
}

// NewACPAdapter creates a new ACP adapter
func NewACPAdapter() *ACPAdapter {
	a := &ACPAdapter{
		maxLine:           maxStdoutLine,
		terminals:         make(map[string]*terminalState),
		pendingPerms:      make(map[string]*pendingTerminal),
		awaitingPerms:     make(map[string]struct{}),
		initDone:          make(chan struct{}),
		procExited:        make(chan struct{}),
		permMode:          "default",
		initTimeout:       defaultACPHandshakeTimeout,
		terminalRetention: defaultTerminalRetention,
		rpcWaiters:        make(map[string]chan rpcReply),
	}
	a.procExitCode.Store(-1)
	return a
}

// pendingTerminal is a terminal command parked until the user answers its
// permission request.
type pendingTerminal struct {
	command string
	env     []string
	limit   int
	timer   *time.Timer
}

// SetInitTimeout overrides how long Connect waits for the initialize response.
// A non-ACP command never answers, so this bounds protocol auto-detection.
func (a *ACPAdapter) SetInitTimeout(d time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.initTimeout = d
}

// SetWorkDir sets the working directory and initializes the safe filesystem.
func (a *ACPAdapter) SetWorkDir(dir string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.workDir = dir
	a.safeFS = filesystem.New(dir, filesystem.DefaultMaxFileSize)
}

// SetRecorder enables replay recording. Must be called before Connect; a
// nil recorder (the default) keeps recording off with zero overhead.
func (a *ACPAdapter) SetRecorder(r *replay.Recorder) {
	a.recorderMu.Lock()
	defer a.recorderMu.Unlock()
	a.recorder = r
}

// recordFrame mirrors one raw wire frame to the replay script. No-op when
// recording is off; on the first write error recording is disabled so a
// full disk cannot spam the hot path.
func (a *ACPAdapter) recordFrame(dir replay.Direction, frame json.RawMessage) {
	a.recorderMu.Lock()
	defer a.recorderMu.Unlock()
	if a.recorder == nil {
		return
	}
	if err := a.recorder.Frame(dir, frame); err != nil {
		logger.Warn("[%s] replay recording stopped: %v", logger.ModACP, err)
		a.recorder = nil
	}
}

// closeRecorder finalizes the replay script (if recording was on) so every
// frame written before teardown is flushed to disk. Idempotent.
func (a *ACPAdapter) closeRecorder() {
	a.recorderMu.Lock()
	defer a.recorderMu.Unlock()
	if a.recorder == nil {
		return
	}
	if err := a.recorder.Close(); err != nil {
		logger.Warn("[%s] replay recorder close: %v", logger.ModACP, err)
	}
	a.recorder = nil
}

func (a *ACPAdapter) Name() string {
	return "acp"
}

func (a *ACPAdapter) Version() string {
	return "1.0.0"
}

func (a *ACPAdapter) Connect(config AdapterConfig) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	logger.Info("[%s] Connecting to %s in %s", logger.ModACP, config.Command, config.WorkDir)

	// Store work directory for session/new
	a.workDir = config.WorkDir
	// Freeze the permission mode before any goroutine starts: terminal
	// gating (handleTerminalCreate) reads it from the read-loop goroutine.
	a.setPermMode(config.PermissionMode)
	a.desiredModeID = config.ACPModeID
	a.startupSettings = config.StartupSettings
	a.delegated = config.Delegated
	a.nativeTools = config.Delegated && config.NativeTools
	a.terminalEnv = config.TerminalEnv
	if config.Delegated && a.sessionMark == "" {
		// Every process the session starts inherits the mark (launchEnv).
		mark, err := newSessionMark()
		if err != nil {
			return fmt.Errorf("failed to make the session mark: %w", err)
		}
		a.sessionMark = mark
	}

	// Start CLI process in its own process group so we can kill
	// the entire tree (npx → sh → node) on disconnect
	a.manualDisconnect.Store(false)
	a.cmd, a.sessionScope = a.sessionLaunch(config, a.launchEnv(config, bridgeconfig.AdapterLogDir()))
	setProcessGroup(a.cmd)

	// Setup pipes
	var err error
	a.stdin, err = a.cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("failed to create stdin pipe: %w", err)
	}

	a.stdout, err = a.cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("failed to create stdout pipe: %w", err)
	}

	a.stderr, err = a.cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("failed to create stderr pipe: %w", err)
	}

	// Start process
	if err := a.cmd.Start(); err != nil {
		return fmt.Errorf("failed to start process: %w", err)
	}

	logger.Info("[%s] Process started (PID: %d)", logger.ModACP, a.cmd.Process.Pid)
	a.connected.Store(true)

	// Start reading messages
	go a.readMessages()
	go a.readErrors()

	// Monitor process exit
	go a.monitorProcess()

	// Report turns that stall with no wire traffic (exits when disconnected)
	go a.turnWatchdog()

	// Send initialize request
	if err := a.initialize(); err != nil {
		// We hold a.mu here; calling Disconnect() would re-lock and deadlock
		// (Go mutexes are not re-entrant). Use the lock-held cleanup helper.
		a.disconnectLocked()
		return fmt.Errorf("failed to initialize: %w", err)
	}

	return nil
}

// sessionLaunch is how the engine's process is started. A delegated
// session's own process joins the resource group (ADR 0013); the commander's
// session — the one the user works in — never does. The Launch is kept for
// the end of the session.
func (a *ACPAdapter) sessionLaunch(config AdapterConfig, env []string) (*exec.Cmd, *resgroup.Launch) {
	command, args, launch := config.Command, config.Args, (*resgroup.Launch)(nil)
	if config.Delegated {
		var extra []string
		command, args, extra, launch = resgroup.Wrap(
			resgroup.SessionUnit(a.sessionMark), config.Command, config.Args, env)
		env = append(append([]string(nil), env...), extra...)
	}
	cmd := exec.Command(command, args...)
	cmd.Dir = config.WorkDir
	cmd.Env = env
	return cmd, launch
}

// Disconnect tears down the ACP session. Acquires a.mu.
func (a *ACPAdapter) Disconnect() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.disconnectLocked()
	return nil
}

// disconnectLocked performs teardown assuming the caller already holds a.mu.
// It exists because Connect() runs under a.mu and must clean up on its failure
// path — calling Disconnect() there would self-deadlock (Go mutexes are not
// re-entrant).
func (a *ACPAdapter) disconnectLocked() {
	// First, whatever else follows: a delegated session's commands must not
	// outlive it, and this also runs for a session that was never connected.
	if a.delegated {
		a.endCommands()
	}
	if !a.connected.Load() {
		// A session no longer connected still leaves processes behind: an
		// engine that died on its own (the stdout-EOF path cleared the flag)
		// may have children in its process group, and one that escaped the
		// group with setsid is still inside its cgroup (ADR 0013) — that
		// moment is exactly when leftovers are most likely. Both are reached
		// here. Killing the group of an already exited process harms nothing,
		// and a session that never connected has no cmd and no scope at all.
		if a.cmd != nil && a.cmd.Process != nil {
			killProcessGroup(a.cmd)
		}
		a.endSessionScope()
		a.closeRecorder()
		return
	}

	logger.Info("[%s] Disconnecting", logger.ModACP)
	a.manualDisconnect.Store(true)

	// Send session/close before disconnecting
	if a.getSessionID() != "" && a.stdin != nil {
		closeReq := map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      a.nextRequestID(),
			"method":  "session/close",
			"params": map[string]interface{}{
				"sessionId": a.getSessionID(),
			},
		}
		if err := a.sendJSONRPC(closeReq); err != nil {
			logger.Warn("[%s] Failed to send session/close: %v", logger.ModACP, err)
		} else {
			// Brief wait for the close to be processed
			time.Sleep(100 * time.Millisecond)
		}
	}

	a.connected.Store(false)

	// Drop gated terminal commands still waiting on an answer: the agent is
	// going away, so neither approval nor rejection would ever reach a live
	// turn. Timers must stop or they fire into a dead adapter.
	a.terminalMu.Lock()
	for id, pt := range a.pendingPerms {
		pt.timer.Stop()
		delete(a.pendingPerms, id)
	}
	a.awaitingPerms = make(map[string]struct{})
	a.terminalMu.Unlock()

	if a.stdin != nil {
		a.stdin.Close()
	}
	if a.cmd != nil && a.cmd.Process != nil {
		killProcessGroup(a.cmd)
	}
	// Beyond the process group, the session's own scope is stopped: a
	// process that escaped the group is still inside its cgroup (ADR 0013).
	a.endSessionScope()
	// With the engine's own tree gone, nothing starts new processes: what the
	// session left outside that tree is found by its mark.
	a.endDescendants()

	a.closeRecorder()
}

// endSessionScope stops the scope of the session's own process, whichever way
// the session ended. Stopping is idempotent: the Launch guards itself, and the
// field is cleared so a second teardown finds nothing.
func (a *ACPAdapter) endSessionScope() {
	if a.sessionScope != nil {
		a.sessionScope.End()
		a.sessionScope = nil
	}
}

// closeRecorderLocked finalizes the replay script (if recording was on) so
// every frame written before teardown is flushed to disk. Idempotent.
func (a *ACPAdapter) closeRecorderLocked() {
	if a.recorder == nil {
		return
	}
	if err := a.recorder.Close(); err != nil {
		logger.Warn("[%s] replay recorder close: %v", logger.ModACP, err)
	}
	a.recorder = nil
}

func (a *ACPAdapter) IsConnected() bool {
	if !a.connected.Load() {
		return false
	}

	// Check if process has exited. The wait that learns this writes into the
	// Cmd, so the Cmd itself is not read here: monitorProcess closes
	// procExited once the wait returned, and a channel is safe to read from
	// any goroutine.
	select {
	case <-a.procExited:
		a.connected.Store(false)
		return false
	default:
	}

	return true
}

func (a *ACPAdapter) IsProcessing() bool {
	return a.isProcessing.Load()
}

// Package-level vars so tests can shorten them.
var (
	staleTurnWait        = 60 * time.Second
	staleTurnCancelGrace = 5 * time.Second
)

func (a *ACPAdapter) SendMessage(msg Message) error {
	if !a.connected.Load() {
		return fmt.Errorf("not connected")
	}

	// Wait for session initialization if needed
	if a.getSessionID() == "" && msg.Type == MessageTypeContent {
		timeout := time.After(30 * time.Second)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-timeout:
				return fmt.Errorf("session not initialized after 30s timeout")
			case <-ticker.C:
				if a.getSessionID() != "" {
					goto initialized
				}
			}
		}
	}

initialized:

	// Wait for agent to finish processing the previous prompt before sending a new one.
	// Sending session/prompt while the agent is still processing causes the agent to
	// silently drop the new request or get stuck.
	if msg.Type == MessageTypeContent && a.isProcessing.Load() {
		if err := a.waitForTurnEnd(); err != nil {
			return err
		}
	}

	// Convert unified message to ACP JSON-RPC format
	switch msg.Type {
	case MessageTypeContent:
		// Send user message as session/prompt request
		content, ok := msg.Content.(string)
		if !ok {
			return fmt.Errorf("invalid content type")
		}

		// Estimate input tokens (roughly 4 characters per token)
		tokens := estimateTokens(content)
		a.inputTokens.Add(tokens)

		// ACP session/prompt expects prompt as an array of content objects
		promptID := a.nextRequestID()
		a.isProcessing.Store(true)
		a.lastPromptID.Store(promptID)
		a.resetActiveTools()
		a.clearAwaitingPerms()
		req := map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      promptID,
			"method":  "session/prompt",
			"params": map[string]interface{}{
				"sessionId": a.getSessionID(),
				"prompt": []interface{}{
					map[string]interface{}{
						"type": "text",
						"text": content,
					},
				},
			},
		}

		return a.sendJSONRPC(req)

	case MessageTypePermission:
		// Handle permission response
		perm, ok := msg.Content.(PermissionResponse)
		if !ok {
			return fmt.Errorf("invalid permission response type")
		}

		a.terminalMu.Lock()
		delete(a.awaitingPerms, fmt.Sprint(perm.ID))
		a.terminalMu.Unlock()

		// A gated terminal command's approval: the id names the pending
		// terminal, not a JSON-RPC request the agent made. Resolve it and
		// skip the wire reply — the agent never asked.
		if idStr, isStr := perm.ID.(string); isStr {
			if a.resolvePendingTerminal(idStr, optionApproves(perm.OptionID), perm.Reason) {
				return nil
			}
		}

		// ACP expects the response in this format:
		// {"jsonrpc": "2.0", "id": <id>, "result": {"outcome": {"optionId": "allow", "outcome": "selected"}}}
		req := map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      perm.ID,
			"result": map[string]interface{}{
				"outcome": map[string]interface{}{
					"optionId": perm.OptionID,
					"outcome":  "selected",
				},
			},
		}

		return a.sendJSONRPC(req)

	case MessageTypeCancel:
		// Cancel/interrupt current operation. The ACP spec defines
		// session/cancel as a NOTIFICATION: it must carry no "id". Agents
		// like claude-agent-acp register it via onNotification only, so a
		// request form gets -32601 "Method not found" and the cancel is
		// silently dropped — the turn keeps running until the idle
		// watchdog reports it.
		notification := map[string]interface{}{
			"jsonrpc": "2.0",
			"method":  "session/cancel",
			"params": map[string]interface{}{
				"sessionId": a.getSessionID(),
				"reason":    msg.Content,
			},
		}

		return a.sendJSONRPC(notification)
	}

	return nil
}

func (a *ACPAdapter) ReceiveMessage() (Message, error) {
	// Not used in callback mode
	return Message{}, fmt.Errorf("not implemented")
}

func (a *ACPAdapter) Subscribe(callback func(Message)) {
	a.callback.Store(callback)
}

func (a *ACPAdapter) Capabilities() []string {
	return []string{"permissions", "file_ops", "tool_calls", "streaming"}
}

func (a *ACPAdapter) SupportsPermissions() bool {
	return true
}

func (a *ACPAdapter) SupportsFileOps() bool {
	return true
}

func (a *ACPAdapter) SupportsToolCalls() bool {
	return true
}

// initialize sends the initialize request followed by session/new
func (a *ACPAdapter) initialize() error {
	// Step 1: Send initialize request
	req := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      a.nextRequestID(),
		"method":  "initialize",
		"params": map[string]interface{}{
			"protocolVersion": 1,
			"clientInfo": map[string]interface{}{
				"name":    "open-agents-bridge",
				"title":   "Open Agents Bridge",
				"version": "1.0.0",
			},
			"clientCapabilities": a.clientCapabilities(),
		},
	}

	if err := a.sendJSONRPC(req); err != nil {
		return err
	}

	// Step 2: Wait for initialize response before sending session/new
	initTimeout := a.initTimeout
	if initTimeout <= 0 {
		// Defensive only: the constructor always sets this. Kept pointing at
		// the same single source of truth (manager.go), never a second default.
		initTimeout = defaultACPHandshakeTimeout
	}
	select {
	case <-a.initDone:
		logger.Info("[%s] Initialize response received, sending session/new", logger.ModACP)
	case <-time.After(initTimeout):
		return fmt.Errorf("timeout waiting for initialize response after %s", initTimeout)
	}

	// Step 3: Create a new session
	// Get absolute path for workDir
	absWorkDir := a.workDir
	if absWorkDir == "" || absWorkDir == "." {
		absWorkDir, _ = os.Getwd()
	}

	sessionParams := map[string]interface{}{
		"cwd":        absWorkDir,
		"mcpServers": []interface{}{},
	}
	if len(a.startupSettings) > 0 {
		sessionParams["_meta"] = map[string]interface{}{
			"claudeCode": map[string]interface{}{
				"options": map[string]interface{}{"settings": a.startupSettings},
			},
		}
	}
	sessionReq := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      a.nextRequestID(),
		"method":  "session/new",
		"params":  sessionParams,
	}

	return a.sendJSONRPC(sessionReq)
}

// monitorProcess watches for process exit. For ACP launched via wrappers like npx,
// the parent process may exit while the child (actual ACP agent) keeps running via
// inherited pipes. Therefore we do NOT set connected=false here — that decision
// belongs to readMessages() which detects stdout EOF (the real disconnect signal).
func (a *ACPAdapter) monitorProcess() {
	if a.cmd == nil || a.cmd.Process == nil {
		return
	}

	err := a.cmd.Wait()

	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
			if code < 0 {
				code = 1 // signaled without a code: treat as failure
			}
		} else {
			code = 1
		}
	}
	a.procExitCode.Store(int64(code))
	select {
	case <-a.procExited:
	default:
		close(a.procExited)
	}

	if err != nil {
		if strings.Contains(err.Error(), "signal: killed") {
			logger.Debug("[%s] Parent process killed (expected during disconnect)", logger.ModACP)
		} else {
			logger.Debug("[%s] Parent process exited: %v (child may still be running)", logger.ModACP, err)
		}
	}
}

// readMessages reads JSON-RPC messages from stdout.
// When stdout closes (EOF), the ACP connection is truly dead — this is the
// authoritative signal for setting connected=false (not monitorProcess).
//
// Lines are read with a bufio.Reader, not a Scanner: a Scanner's fixed token
// cap turns an over-long line into "token too long", which looked exactly
// like stdout EOF. 2026-12-05 prod: a GLM webReader call answered with a
// 1,485,447-byte JSON-RPC line, the loop fell out, and a healthy engine was
// reported as dead with a made-up exit code 1 while it ran on. Now one line
// may hold up to maxStdoutLine bytes; a longer one is dropped with a local
// log line and reading goes on, and a real read error is reported as itself.
func (a *ACPAdapter) readMessages() {
	reader := bufio.NewReaderSize(a.stdout, 64*1024)

	for a.connected.Load() {
		line, over, total, err := readLine(reader, a.maxLine)
		if total > 0 {
			if over {
				a.logDroppedLine(line, total)
			} else if msg, ok := parseFrame(line); ok {
				// Record the raw stdout line verbatim (only valid-JSON
				// frames enter the script — debug noise the adapter drops
				// would break replay).
				a.recordFrame(replay.DirectionOut, json.RawMessage(line))
				a.handleMessage(msg)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			a.stdoutReadFailed(err)
			return
		}
	}

	// stdout EOF — the ACP connection is truly dead
	wasConnected := a.connected.Load()
	a.connected.Store(false)

	// Known-issue #17: report the death in the PTY path's shape (status
	// message carrying exit_code) so the bridge stops the session and the
	// manager's exit callback fires — without this a dead agent wedges its
	// workflow task in `running` (no task_error, no retry, no task_failed).
	// A manual Disconnect() causes the same EOF; that teardown path already
	// handles its own lifecycle, so only unexpected death reports here.
	if wasConnected && !a.manualDisconnect.Load() {
		code := int64(1)
		select {
		case <-a.procExited:
			code = a.procExitCode.Load()
		case <-time.After(2 * time.Second):
			// Parent alive but pipe closed (child died under an npx
			// wrapper): death is real, code unknown.
		}
		a.emitMessage(Message{
			Type:    MessageTypeStatus,
			Content: StatusIdle,
			Meta: map[string]interface{}{
				"protocol":  "acp",
				"exit_code": int(code),
			},
		})
	}
}

// readLine reads one line of at most max bytes from r, however long the line
// really is. A line longer than max is dropped: line then holds only its
// first lineHeadBytes bytes (for the log that says what was lost) and over
// says it was dropped; total is the line's true length. err is io.EOF at the
// end of the stream, or a read error.
func readLine(r *bufio.Reader, max int) (line []byte, over bool, total int64, err error) {
	for {
		chunk, more, readErr := r.ReadLine()
		total += int64(len(chunk))
		if !over {
			if int64(len(line))+int64(len(chunk)) > int64(max) {
				over = true
				if len(line) > lineHeadBytes {
					line = line[:lineHeadBytes]
				}
			} else {
				line = append(line, chunk...)
			}
		}
		if readErr != nil {
			return line, over, total, readErr
		}
		if !more {
			return line, over, total, nil
		}
	}
}

// parseFrame decodes one stdout line as a JSON-RPC frame. ok is false for
// anything that is not a JSON object, which the adapter drops as debug noise.
func parseFrame(line []byte) (map[string]interface{}, bool) {
	var msg map[string]interface{}
	if err := json.Unmarshal(line, &msg); err != nil {
		logger.Debug("[%s] Failed to parse JSON: %v", logger.ModACP, err)
		return nil, false
	}
	return msg, true
}

// logDroppedLine records, locally only, a stdout line dropped for running
// past the cap: how many bytes it held and, when its head says it, the
// JSON-RPC method it was carrying.
func (a *ACPAdapter) logDroppedLine(head []byte, total int64) {
	a.droppedLines.Add(1)
	note := ""
	if method := frameMethodOf(head); method != "" {
		note = "（method " + method + "）"
	}
	logger.Warn("[%s] Dropped a %d-byte stdout line over the %d-byte cap%s; reading goes on",
		logger.ModACP, total, a.maxLine, note)
}

// frameMethodOf pulls the JSON-RPC method name out of the head of a frame
// that could not be kept whole; "" when the head does not name one.
func frameMethodOf(head []byte) string {
	var probe struct {
		Method string `json:"method"`
	}
	if err := json.Unmarshal(head, &probe); err != nil {
		return ""
	}
	return probe.Method
}

// stdoutReadFailed reports that stdout could not be read — a broken pipe, not
// the engine's death — under its real name, and tears the engine down so no
// orphan keeps running. It must never take the exit-code path: that reports a
// death that did not happen (see readMessages).
//
// connected is deliberately left set here: Disconnect's teardown — kill the
// process group, end the descendants, close stdin — runs only for a connected
// adapter, so clearing the flag first (the old bug) skipped all of it and left
// the engine running as an orphan. Disconnect clears the flag itself.
func (a *ACPAdapter) stdoutReadFailed(err error) {
	logger.Error("[%s] Reading engine stdout failed: %v", logger.ModACP, err)
	if a.connected.Load() && !a.manualDisconnect.Load() {
		a.emitMessage(Message{
			Type:    MessageTypeError,
			Content: fmt.Sprintf("读取引擎输出失败：%v", err),
			Meta: map[string]interface{}{
				"protocol": "acp",
				"source":   "stdout",
			},
		})
	}
	go a.Disconnect()
}

// isCliProgressLog reports whether a stderr line is a CLI's structured
// progress/probe log rather than an error. Known shapes (observed from the
// Kiri CLI, 2026-09-21 e2e):
//
//	[session/create] sessionId=… phase=sdk-initialize durationMs=37 totalMs=38
//	[session/query] sessionId=… resume=none apiType=native baseUrl=native
//	[authStatus] session account carries no identity signal; keeping probe
//
// These used to fall through to the MessageTypeError emit, so a healthy
// session creation showed up in the Web UI as a burst of fake session:error
// events. Pure function so the suppression contract is unit-testable.
func isCliProgressLog(line string) bool {
	if strings.HasPrefix(line, "[authStatus] ") {
		return true
	}
	for _, prefix := range []string{"[session/create] ", "[session/query] "} {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		for _, field := range []string{"phase=", "durationMs=", "totalMs=", "resume=", "apiType=", "sessionId="} {
			if strings.Contains(line, field) {
				return true
			}
		}
	}
	return false
}

// isAdapterUnreachableDump reports whether a stderr line is the
// claude-agent-acp adapter's unreachable() dump for engine events it does not
// recognize, e.g. `Unexpected case: {"type":"command_lifecycle",…,"state":"queued"}`.
// Adapter noise, not a user-facing error — forwarding it made healthy tool
// runs show up in the Web UI as "N warnings". Pure function so the
// suppression contract is unit-testable.
func isAdapterUnreachableDump(line string) bool {
	return strings.HasPrefix(line, "Unexpected case: ")
}

// isAdapterHostLog reports whether a stderr line is the claude-agent-acp
// adapter's informational host log (idle-compaction lifecycle notices,
// tool-tracking warnings) rather than an error. host.log is the adapter's
// logger, not its error channel — without CLAUDE_AGENT_LOGS configured those
// lines land on stderr, and forwarding them down the session:error path made
// the web render healthy sessions as erroring (prod forensics 2026-11-22:
// `[idle-compaction] skip: …` ×4 + `[claude-agent-acp] …` ×1 persisted as
// plain assistant rows users read as failures). Pure function so the
// suppression contract is unit-testable.
func isAdapterHostLog(line string) bool {
	return strings.HasPrefix(line, "[idle-compaction] ") ||
		strings.HasPrefix(line, "[claude-agent-acp] ")
}

// readErrors reads stderr and only forwards actionable errors.
// CLI debug output (object dumps, stack traces) is logged locally but not sent to the Web UI.
// Lines are read with a bufio.Reader and truncated at maxStderrLine: the old
// Scanner stopped at its default cap, and a reader that stops fills the pipe
// and wedges the engine behind it (2026-12-05).
func (a *ACPAdapter) readErrors() {
	reader := bufio.NewReaderSize(a.stderr, 64*1024)
	for a.connected.Load() {
		raw, over, _, err := readLine(reader, maxStderrLine)
		if over {
			logger.Debug("[%s] stderr line over %d bytes truncated: %s…", logger.ModACP, maxStderrLine, string(raw[:min(len(raw), 200)]))
		}
		if len(raw) > 0 {
			a.handleStderrLine(string(raw))
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				logger.Warn("[%s] Reading engine stderr failed: %v", logger.ModACP, err)
			}
			return
		}
	}
}

// handleStderrLine runs one stderr line through the filters and forwards what
// survives as an error message.
func (a *ACPAdapter) handleStderrLine(line string) {
	// Skip informational hook messages that are not real errors
	if strings.HasPrefix(line, "[PreToolUseHook]") || strings.HasPrefix(line, "[PostToolUseHook]") {
		return
	}

	// Skip CLI structured progress logs (see isCliProgressLog) — progress
	// is not an error, and forwarding it painted healthy sessions red.
	if isCliProgressLog(line) {
		logger.Debug("[%s] stderr progress (suppressed): %s", logger.ModACP, line)
		return
	}

	// Skip adapter unreachable() dumps (see isAdapterUnreachableDump) —
	// unrecognized engine events are adapter noise, not errors.
	if isAdapterUnreachableDump(line) {
		logger.Debug("[%s] stderr adapter dump (suppressed): %s", logger.ModACP, line)
		return
	}

	// Skip adapter host-log lines (see isAdapterHostLog) — logger output,
	// not errors; still visible in the bridge's own debug log for
	// forensics.
	if isAdapterHostLog(line) {
		logger.Debug("[%s] stderr adapter host log (suppressed): %s", logger.ModACP, line)
		return
	}

	// Skip npm non-error output (npm writes warn/info to stderr)
	if strings.HasPrefix(line, "npm warn") || strings.HasPrefix(line, "npm info") || strings.HasPrefix(line, "npm notice") {
		return
	}

	// Skip claude-code-acp debug dumps: indented object lines and multiline error headers
	// e.g. "Error handling request {", "  method: 'session/prompt',", "    sessionId: '...'", "}"
	// Also skip JS object fragments like "} {" that appear in multi-line error dumps
	trimmed := strings.TrimSpace(line)
	isStructural := true
	for _, r := range trimmed {
		if r != '{' && r != '}' && r != '[' && r != ']' && r != ',' && r != ':' {
			isStructural = false
			break
		}
	}
	if strings.HasPrefix(line, "Error handling request") ||
		strings.HasPrefix(line, "  ") ||
		(len(trimmed) <= 6 && isStructural) {
		logger.Debug("[%s] stderr (suppressed): %s", logger.ModACP, line)
		return
	}

	// Forward genuine stderr errors to Web UI
	a.emitMessage(Message{
		Type:    MessageTypeError,
		Content: line,
		Meta: map[string]interface{}{
			"protocol": "acp",
			"source":   "stderr",
		},
	})
}

// handleMessage processes incoming JSON-RPC messages
func (a *ACPAdapter) handleMessage(msg map[string]interface{}) {
	a.lastActivity.Store(time.Now().UnixNano())

	method, _ := msg["method"].(string)

	switch method {
	case "session/update":
		a.handleSessionUpdate(msg)
	case "session/request_permission":
		a.handlePermissionRequest(msg)
	case "fs/read_text_file":
		a.handleFileRead(msg)
	case "fs/write_text_file":
		a.handleFileWrite(msg)
	case "terminal/create":
		a.handleTerminalCreate(msg)
	case "terminal/wait_for_exit":
		a.handleTerminalWaitForExit(msg)
	case "terminal/output":
		// This is a request from agent to get output - respond with stored output
		a.handleTerminalOutputRequest(msg)
	case "terminal/release":
		// Release terminal resources
		a.handleTerminalRelease(msg)
	default:
		// Handle responses
		if _, ok := msg["result"]; ok {
			a.handleResponse(msg)
		} else if _, ok := msg["error"]; ok {
			a.handleError(msg)
		} else {
			// Unknown request. Auth status pings and cancel notifications are
			// routine agent chatter, not anomalies worth a warning per session.
			if method == "_auth/status_update" || method == "$/cancel_request" {
				if method == "_auth/status_update" && a.delegated {
					a.noteAuthStatus(msg)
				}
				logger.Debug("[%s] Ignoring method: %s", logger.ModACP, method)
			} else if isNotification(msg) {
				// No id means nobody waits for an answer, so not knowing the
				// method breaks nothing (vendor extensions such as Devin's
				// _cognition.ai/output arrive this way).
				logger.Debug("[%s] Ignoring notification: %s", logger.ModACP, method)
			} else if a.firstUnknownRequest(method) {
				logger.Warn("[%s] Unknown method: %s", logger.ModACP, method)
			} else {
				logger.Debug("[%s] Unknown method again: %s", logger.ModACP, method)
			}
		}
	}
}

// isNotification reports whether msg is a JSON-RPC notification: a frame with
// no id expects no reply. A frame with an id is a request somebody is waiting
// on, so not knowing it is worth a warning.
func isNotification(msg map[string]interface{}) bool {
	id, hasID := msg["id"]
	return !hasID || id == nil
}

// firstUnknownRequest reports true the first time a method is seen as an
// unknown request, so a chatty agent warns once per method, not per frame.
func (a *ACPAdapter) firstUnknownRequest(method string) bool {
	a.unknownMu.Lock()
	defer a.unknownMu.Unlock()
	if a.unknownSeen == nil {
		a.unknownSeen = make(map[string]struct{})
	}
	if _, ok := a.unknownSeen[method]; ok {
		return false
	}
	a.unknownSeen[method] = struct{}{}
	return true
}

// handleSessionUpdate processes session/update notifications
func (a *ACPAdapter) handleSessionUpdate(msg map[string]interface{}) {
	params, ok := msg["params"].(map[string]interface{})
	if !ok {
		return
	}

	// Collect all updates to process
	var updates []map[string]interface{}

	// Handle single update format (used by claude-code-acp)
	if update, ok := params["update"].(map[string]interface{}); ok {
		updates = append(updates, update)
	} else if updatesArr, ok := params["updates"].([]interface{}); ok {
		// Handle array format - process ALL updates
		for _, u := range updatesArr {
			if update, ok := u.(map[string]interface{}); ok {
				updates = append(updates, update)
			}
		}
	}

	for _, update := range updates {
		a.processSessionUpdate(update)
	}
}

// processSessionUpdate processes a single session update entry
func (a *ACPAdapter) processSessionUpdate(update map[string]interface{}) {

	// Get update type - ACP uses "sessionUpdate" field
	updateType, _ := update["sessionUpdate"].(string)

	switch updateType {
	case "agent_message_chunk":
		// Content is an object with type and text fields
		contentObj, ok := update["content"].(map[string]interface{})
		if !ok {
			return
		}
		text, _ := contentObj["text"].(string)

		// Track output tokens
		a.outputTokens.Add(estimateTokens(text))

		a.emitMessage(Message{
			Type:    MessageTypeContent,
			Content: text,
			Meta: map[string]interface{}{
				"protocol": "acp",
			},
		})

	case "agent_thought_chunk":
		contentObj, ok := update["content"].(map[string]interface{})
		if !ok {
			return
		}
		text, _ := contentObj["text"].(string)

		// Track output tokens for thinking as well
		a.outputTokens.Add(estimateTokens(text))

		a.emitMessage(Message{
			Type:    MessageTypeThought,
			Content: text,
			Meta: map[string]interface{}{
				"protocol": "acp",
			},
		})

	case "tool_call":
		// ACP uses toolCallId and title, not id and name
		toolCallID, _ := update["toolCallId"].(string)
		if toolCallID == "" {
			toolCallID, _ = update["id"].(string) // fallback
		}
		title, _ := update["title"].(string)
		if title == "" {
			title, _ = update["name"].(string) // fallback
		}
		status, _ := update["status"].(string)
		if status == "" {
			status = "pending"
		}
		a.trackTool(toolCallID, status)
		a.emitMessage(Message{
			Type: MessageTypeToolCall,
			Content: ToolCall{
				ID:     toolCallID,
				Name:   title,
				Input:  toolCallInput(update),
				Status: status,
				Error:  toolCallError(update),
				Kind:   toolCallKind(update),
				Diffs:  toolCallDiffs(update),
			},
			Meta: map[string]interface{}{
				"protocol": "acp",
			},
		})

	case "tool_call_update":
		toolCallID, _ := update["toolCallId"].(string)
		if toolCallID == "" {
			toolCallID, _ = update["id"].(string) // fallback
		}
		status, _ := update["status"].(string)
		errText := toolCallError(update)
		a.trackTool(toolCallID, status)
		a.emitMessage(Message{
			Type: MessageTypeToolCall,
			Content: ToolCall{
				ID: toolCallID,
				// claude-agent-acp emits the FIRST tool_call during streaming
				// (content_block_start), when rawInput is still empty — the
				// full arguments arrive on a follow-up tool_call_update
				// (alreadyCached branch). Re-read rawInput here so the input
				// detail fills in; a nil Input keeps whatever was stored.
				Kind:   toolCallKind(update),
				Input:  toolCallInput(update),
				Status: status,
				Result: toolCallRawOutput(update),
				Error:  errText,
				Diffs:  toolCallDiffs(update),
			},
			Meta: map[string]interface{}{
				"protocol": "acp",
			},
		})

	case "end_turn":
		// end_turn is NOT a valid session/update type in ACP spec.
		// It is a stopReason value in session/prompt response.
		logger.Debug("[%s] Received end_turn as session/update (unexpected, ignoring)", logger.ModACP)

	case "user_message_chunk":
		contentObj, ok := update["content"].(map[string]interface{})
		if !ok {
			return
		}
		text, _ := contentObj["text"].(string)
		a.emitMessage(Message{
			Type:    MessageTypeContent,
			Content: text,
			Meta: map[string]interface{}{
				"protocol": "acp",
				"role":     "user",
			},
		})

	case "plan":
		a.emitMessage(Message{
			Type:    MessageTypePlan,
			Content: planEntries(update["entries"]),
			Meta: map[string]interface{}{
				"protocol": "acp",
			},
		})

	case "usage_update":
		// `used` is how much of the context window is occupied, not tokens
		// produced; it must never be booked as output (2026-12-02: a 11.5s
		// turn showed 12956 "output" tokens that were the context size).
		used, _ := update["used"].(float64)
		size, _ := update["size"].(float64)
		meta := map[string]interface{}{
			"protocol": "acp",
		}
		cost, hasCost := update["cost"].(map[string]interface{})
		if hasCost {
			meta["cost"] = cost
		}
		a.reportedMu.Lock()
		a.reported.contextUsed = int(used)
		if size > 0 {
			a.reported.contextSize = int(size)
		}
		if hasCost {
			if amount, ok := cost["amount"].(float64); ok {
				cur, _ := cost["currency"].(string)
				if cur == "" || strings.EqualFold(cur, "USD") {
					a.reported.costUSD = amount
					a.reported.hasCost = true
				}
			}
		}
		a.reportedMu.Unlock()
		a.emitMessage(Message{
			Type:    MessageTypeUsage,
			Content: a.usageSnapshot(),
			Meta:    meta,
		})

	case "available_commands_update":
		commands, _ := update["availableCommands"].([]interface{})
		a.emitMessage(Message{
			Type:    MessageTypeStatus,
			Content: "commands_update",
			Meta: map[string]interface{}{
				"protocol": "acp",
				"commands": commands,
			},
		})

	case "current_mode_update":
		modeID, _ := update["currentModeId"].(string)
		a.noteEngineMode(modeID)
		a.emitMessage(Message{
			Type:    MessageTypeStatus,
			Content: "mode_update",
			Meta: map[string]interface{}{
				"protocol": "acp",
				"modeId":   modeID,
			},
		})

	case "config_option_update":
		options, _ := update["configOptions"].([]interface{})
		a.recordConfigOptions(options)
		a.emitMessage(Message{
			Type:    MessageTypeStatus,
			Content: "config_update",
			Meta: map[string]interface{}{
				"protocol":      "acp",
				"configOptions": options,
			},
		})

	case "session_info_update":
		title, _ := update["title"].(string)
		a.emitMessage(Message{
			Type:    MessageTypeStatus,
			Content: "session_info_update",
			Meta: map[string]interface{}{
				"protocol": "acp",
				"title":    title,
			},
		})

	default:
		logger.Debug("[%s] Unknown session update type: %s", logger.ModACP, updateType)
	}
}

// handlePermissionRequest processes permission requests
func (a *ACPAdapter) handlePermissionRequest(msg map[string]interface{}) {
	params, ok := msg["params"].(map[string]interface{})
	if !ok {
		return
	}

	// ACP permission request format
	// id is at root level for JSON-RPC request
	// Preserve the original ID type (string or number) for correct JSON-RPC response
	var id interface{}
	if idVal, ok := msg["id"]; ok {
		id = idVal // Keep original type (string, float64, etc.)
	}

	// Tool call info
	toolCall, _ := params["toolCall"].(map[string]interface{})
	toolCallID, _ := toolCall["toolCallId"].(string)
	title, _ := toolCall["title"].(string)
	rawInput, _ := toolCall["rawInput"].(map[string]interface{})

	// What the engine knows about the call: its own tool name and its
	// classification. A local policy decides on these; a display title alone
	// cannot tell an edit from a shell command.
	kind, _ := toolCall["kind"].(string)
	engine, _ := toolCall["name"].(string)
	if meta, ok := toolCall["_meta"].(map[string]interface{}); ok {
		if cc, ok := meta["claudeCode"].(map[string]interface{}); ok {
			if engine == "" {
				engine, _ = cc["toolName"].(string)
			}
		}
	}
	locations := toolCallPaths(toolCall["locations"])

	// devin acp names a shell command only in its own _meta: no kind, no
	// rawInput, no title. Without this the policy sees an unnamed call.
	if meta, ok := toolCall["_meta"].(map[string]interface{}); ok && kind == "" && len(rawInput) == 0 {
		if cmd, _ := meta["cognition.ai/editableCommand"].(string); strings.TrimSpace(cmd) != "" {
			kind = "execute"
			rawInput = map[string]interface{}{"command": cmd}
			if title == "" {
				title = cmd
			}
		}
	}

	// Options - array of objects with optionId, name and kind
	optionsRaw, _ := params["options"].([]interface{})
	optionStrs := make([]string, 0, len(optionsRaw))
	optionDetails := make([]PermissionOption, 0, len(optionsRaw))
	for _, opt := range optionsRaw {
		if optMap, ok := opt.(map[string]interface{}); ok {
			if optionID, ok := optMap["optionId"].(string); ok {
				name, _ := optMap["name"].(string)
				optKind, _ := optMap["kind"].(string)
				optionStrs = append(optionStrs, optionID)
				optionDetails = append(optionDetails, PermissionOption{ID: optionID, Name: name, Kind: optKind})
			}
		} else if optStr, ok := opt.(string); ok {
			// Fallback for string format
			optionStrs = append(optionStrs, optStr)
			optionDetails = append(optionDetails, PermissionOption{ID: optStr})
		}
	}

	// Determine risk based on tool type
	risk := "medium"
	if title != "" {
		// Commands with rm, sudo, etc. are high risk
		if containsDangerousCommand(title) {
			risk = "high"
		}
	}

	// Use toolCallId as the permission ID if no id provided
	if id == nil {
		id = toolCallID
	}

	logger.Debug("[%s] Permission request: tool=%s, options=%v", logger.ModACP, title, optionStrs)

	a.terminalMu.Lock()
	if a.awaitingPerms == nil {
		a.awaitingPerms = make(map[string]struct{})
	}
	a.awaitingPerms[fmt.Sprint(id)] = struct{}{}
	a.terminalMu.Unlock()

	a.emitMessage(Message{
		Type: MessageTypePermission,
		Content: PermissionRequest{
			ID:            id,
			ToolName:      title,
			ToolInput:     rawInput,
			Description:   title,
			Risk:          risk,
			Options:       optionStrs,
			Kind:          kind,
			Engine:        engine,
			OptionDetails: optionDetails,
			Locations:     locations,
			Diffs:         toolCallDiffs(toolCall),
		},
		Meta: map[string]interface{}{
			"protocol": "acp",
		},
	})
}

// toolCallKind returns the engine's classification attached to a tool_call or
// tool_call_update entry ("" when it reported none).
func toolCallKind(update map[string]interface{}) string {
	kind, _ := update["kind"].(string)
	return kind
}

// toolCallPaths returns the paths of an engine toolCall locations list.
func toolCallPaths(raw interface{}) []string {
	arr, ok := raw.([]interface{})
	if !ok {
		return nil
	}
	var out []string
	for _, item := range arr {
		if m, ok := item.(map[string]interface{}); ok {
			if p, ok := m["path"].(string); ok && p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// recordConfigOptions stores the model the engine reported for the session:
// the config option whose id is "model". A list without that option leaves the
// last report in place (ACP sends the whole list on every change).
func (a *ACPAdapter) recordConfigOptions(raw interface{}) {
	options, ok := raw.([]interface{})
	if !ok {
		return
	}
	for _, item := range options {
		m, ok := item.(map[string]interface{})
		if !ok || m["id"] != "model" {
			continue
		}
		if v, ok := m["currentValue"].(string); ok && v != "" {
			a.reportedModelMu.Lock()
			a.reportedModel = v
			a.reportedModelMu.Unlock()
		}
	}
}

// ReportedModel returns the model the engine last reported for the session,
// or "" when it reported none.
func (a *ACPAdapter) ReportedModel() string {
	a.reportedModelMu.RLock()
	defer a.reportedModelMu.RUnlock()
	return a.reportedModel
}

// ReportedAuthKind returns the kind of identity the engine last reported for
// its own process, or "" when it reported none.
func (a *ACPAdapter) ReportedAuthKind() string {
	a.authKindMu.RLock()
	defer a.authKindMu.RUnlock()
	return a.authKind
}

// noteAuthStatus keeps the kind of a _auth/status_update report. The payload
// also names the account; only the kind is read.
func (a *ACPAdapter) noteAuthStatus(msg map[string]interface{}) {
	params, ok := msg["params"].(map[string]interface{})
	if !ok {
		return
	}
	status, ok := params["authStatus"].(map[string]interface{})
	if !ok {
		return
	}
	kind, _ := status["kind"].(string)
	if kind == "" {
		return
	}
	a.authKindMu.Lock()
	changed := a.authKind != kind
	a.authKind = kind
	a.authKindMu.Unlock()
	if !changed {
		return
	}
	a.emitMessage(Message{
		Type:    MessageTypeStatus,
		Content: "auth_status",
		Meta: map[string]interface{}{
			"protocol": "acp",
			"authKind": kind,
		},
	})
}

// noteEngineMode enforces the mode pin of a delegated session once it is
// exposed: the engine must stay in the mode the bridge asked for. A switch to
// any other mode — above all one that bypasses approval — is reported so the
// owner of the session can end the round as failed. Before exposure the pin is
// still being applied (applyInitialMode), so early reports are not escapes.
func (a *ACPAdapter) noteEngineMode(modeID string) {
	if !a.delegated || modeID == "" || modeID == a.desiredModeID || a.getSessionID() == "" {
		return
	}
	logger.Warn("[%s] Delegated session switched to permission mode %q (only %q is allowed)", logger.ModACP, modeID, a.desiredModeID)
	a.emitMessage(Message{
		Type:    MessageTypeError,
		Content: fmt.Sprintf("delegated session switched to permission mode %q; only %q is allowed", modeID, a.desiredModeID),
		Meta: map[string]interface{}{
			"protocol": "acp",
			"code":     "DELEGATED_MODE_CHANGED",
		},
	})
}

func containsDangerousCommand(cmd string) bool {
	dangerous := []string{"rm ", "sudo ", "chmod ", "chown ", "mkfs", "dd ", "> /dev/", "shutdown", "reboot"}
	for _, d := range dangerous {
		if strings.Contains(cmd, d) {
			return true
		}
	}
	return false
}

// handleFileRead processes file read requests
func (a *ACPAdapter) handleFileRead(msg map[string]interface{}) {
	params, ok := msg["params"].(map[string]interface{})
	if !ok {
		logger.Debug("[%s] Invalid fs/read_text_file params", logger.ModACP)
		return
	}

	// Get request ID for response
	var reqID interface{}
	if idVal, ok := msg["id"]; ok {
		reqID = idVal
	}

	path, _ := params["path"].(string)

	// Delegated session: the engine may read through the client only inside
	// its work directory, symlinks followed.
	if a.delegated && !PathInsideDir(a.workDir, path) {
		logger.Warn("[%s] SECURITY: path_reject path=%q reason=%q", logger.ModACP, path, "delegated read outside the work directory")
		a.sendJSONRPC(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      reqID,
			"error": map[string]interface{}{
				"code":    -32603,
				"message": "delegated session: reads through the client are limited to the work directory",
			},
		})
		return
	}

	// Read file content via safe filesystem
	var content []byte
	var err error
	if a.safeFS != nil {
		content, err = a.safeFS.SafeReadFile(path)
		if err != nil {
			logger.Warn("[%s] SECURITY: path_reject path=%q reason=%q", logger.ModACP, path, err.Error())
		}
	} else {
		content, err = os.ReadFile(path)
	}
	if err != nil {
		// Send error response
		errResp := map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      reqID,
			"error": map[string]interface{}{
				"code":    -32603,
				"message": err.Error(),
			},
		}
		a.sendJSONRPC(errResp)
		return
	}

	// Send success response
	response := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      reqID,
		"result": map[string]interface{}{
			"content": string(content),
		},
	}
	a.sendJSONRPC(response)
}

// handleFileWrite processes file write requests
func (a *ACPAdapter) handleFileWrite(msg map[string]interface{}) {
	params, ok := msg["params"].(map[string]interface{})
	if !ok {
		logger.Debug("[%s] Invalid fs/write_text_file params", logger.ModACP)
		return
	}

	// Get request ID for response
	var reqID interface{}
	if idVal, ok := msg["id"]; ok {
		reqID = idVal
	}

	path, _ := params["path"].(string)
	content, _ := params["content"].(string)

	// Delegated session: the client never writes for the engine. Its edits go
	// through its own tools, where each one is a permission the local policy
	// sees.
	if a.delegated {
		logger.Warn("[%s] SECURITY: path_reject path=%q reason=%q", logger.ModACP, path, "delegated write through the client")
		a.sendJSONRPC(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      reqID,
			"error": map[string]interface{}{
				"code":    -32603,
				"message": "delegated session: the client does not write files for the engine",
			},
		})
		return
	}

	// Write file content via safe filesystem
	var writeErr error
	if a.safeFS != nil {
		writeErr = a.safeFS.SafeWriteFile(path, []byte(content))
		if writeErr != nil {
			logger.Warn("[%s] SECURITY: path_reject path=%q reason=%q", logger.ModACP, path, writeErr.Error())
		}
	} else {
		// Fallback: create directory and write directly
		dir := filepath.Dir(path)
		if dir != "" && dir != "." {
			os.MkdirAll(dir, 0755)
		}
		writeErr = os.WriteFile(path, []byte(content), 0644)
	}
	if writeErr != nil {
		// Send error response
		errResp := map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      reqID,
			"error": map[string]interface{}{
				"code":    -32603,
				"message": writeErr.Error(),
			},
		}
		a.sendJSONRPC(errResp)
		return
	}

	// Send success response
	response := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      reqID,
		"result":  map[string]interface{}{},
	}
	a.sendJSONRPC(response)
}

// handleTerminalCreate processes terminal creation and command execution requests
func (a *ACPAdapter) handleTerminalCreate(msg map[string]interface{}) {
	params, ok := msg["params"].(map[string]interface{})
	if !ok {
		logger.Debug("[%s] Invalid terminal/create params", logger.ModACP)
		return
	}

	// Get request ID for response
	var reqID interface{}
	if idVal, ok := msg["id"]; ok {
		reqID = idVal
	}

	// Parse parameters
	command, _ := params["command"].(string)
	_ = params["sessionId"]  // consumed by ACP protocol but not used locally
	outputByteLimit := 32000 // default
	if limit, ok := params["outputByteLimit"].(float64); ok {
		outputByteLimit = int(limit)
	}

	// Parse environment variables
	env := a.baseTerminalEnv()
	if envVars, ok := params["env"].([]interface{}); ok {
		for _, e := range envVars {
			if envMap, ok := e.(map[string]interface{}); ok {
				name, _ := envMap["name"].(string)
				value, _ := envMap["value"].(string)
				if name != "" {
					env = append(env, fmt.Sprintf("%s=%s", name, value))
				}
			}
		}
	}
	// A delegated session's git hook defence (GIT_CONFIG_*) stays last, so
	// nothing the engine adds can shadow it.
	if a.delegated {
		env = append(env, a.terminalGuardEnv()...)
	}

	// Generate terminal ID
	terminalID := fmt.Sprintf("term_%d", time.Now().UnixNano())

	// Create terminal state
	state := &terminalState{
		doneChan: make(chan struct{}),
	}
	a.terminalMu.Lock()
	a.terminals[terminalID] = state
	a.terminalMu.Unlock()

	// Send response with terminalId immediately
	response := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      reqID,
		"result": map[string]interface{}{
			"terminalId": terminalID,
		},
	}
	a.sendJSONRPC(response)

	// Gate on user approval unless the session's mode explicitly
	// auto-approves. The ACP agent delegates shell execution to us, so the
	// SDK's own permission flow never fires for these commands — without
	// this gate every mode (including "default") would execute shell
	// silently. accept-edits/accept-all opt out: workflow task sessions run
	// accept-edits and have no human to answer the prompt.
	//
	// A delegated session is always gated: the decision belongs to the local
	// policy, whatever mode the session runs in.
	if a.delegated {
		a.gateTerminalOnPermission(terminalID, command, env, outputByteLimit)
		return
	}
	if pm := a.getPermMode(); pm != "accept-edits" && pm != "accept-all" {
		a.gateTerminalOnPermission(terminalID, command, env, outputByteLimit)
		return
	}

	// Execute the command in background
	go a.executeTerminalCommand(terminalID, command, env, outputByteLimit)
}

// gateTerminalOnPermission parks a terminal command behind a permission
// request. The terminalID doubles as the permission request id: the web
// client's answer comes back through SendMessage (MessageTypePermission)
// carrying that id, and resolvePendingTerminal then executes or rejects the
// command. Until then the terminal state stays not-done, so the agent's
// terminal/wait_for_exit / output requests (already async) simply wait.
func (a *ACPAdapter) gateTerminalOnPermission(terminalID, command string, env []string, outputLimit int) {
	timeout := a.permPromptTimeout
	if timeout <= 0 {
		timeout = defaultPermissionPromptTimeout
	}

	risk := "medium"
	if containsDangerousCommand(command) {
		risk = "high"
	}

	pt := &pendingTerminal{command: command, env: env, limit: outputLimit}
	pt.timer = time.AfterFunc(timeout, func() {
		a.resolvePendingTerminal(terminalID, false, "permission request timed out")
	})

	a.terminalMu.Lock()
	a.pendingPerms[terminalID] = pt
	a.terminalMu.Unlock()

	logger.Info("[%s] Terminal command gated on permission (mode %s): %s", logger.ModACP, a.getPermMode(), command)

	a.emitMessage(Message{
		Type: MessageTypePermission,
		Content: PermissionRequest{
			ID:          terminalID,
			ToolName:    "execute_bash",
			ToolInput:   map[string]interface{}{"command": command},
			Description: "Execute command: " + command,
			Risk:        risk,
			// Option ids the web UI echoes back verbatim as optionId
			// (PermissionQueue renders one button per option).
			Options: []string{"allow_once", "reject_once"},
			Kind:    "execute",
			Engine:  "Bash",
			OptionDetails: []PermissionOption{
				{ID: "allow_once", Name: "Allow once", Kind: "allow_once"},
				{ID: "reject_once", Name: "Reject", Kind: "reject_once"},
			},
		},
		Meta: map[string]interface{}{
			"protocol": "acp",
		},
	})
}

// waitForTurnEnd blocks a new prompt until the previous turn ends. Only a
// wedged turn — no open permission question and no wire traffic for
// staleTurnWait — is cancelled so the prompt can go through. A turn waiting
// on the user's approval, or one still streaming, is left alone: cancelling
// it on a fixed 60s clock (2026-10-16) killed turns whose approval the user
// was about to give, and Claude reported the cancel as "user rejected".
func (a *ACPAdapter) waitForTurnEnd() error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	quietSince := time.Now()
	for a.isProcessing.Load() {
		<-ticker.C
		if !a.connected.Load() {
			return fmt.Errorf("not connected")
		}
		if a.awaitingPermission() {
			quietSince = time.Now()
			continue
		}
		if last := time.Unix(0, a.lastActivity.Load()); last.After(quietSince) {
			quietSince = last
		}
		if time.Since(quietSince) < staleTurnWait {
			continue
		}
		// The previous turn is wedged (e.g. a tool call that never
		// finished). Dropping the user's new message would leave them with
		// a dead conversation, so cancel the stale turn, give the agent a
		// moment to wind down, then send anyway.
		logger.Warn("[%s] Previous turn silent for %s with no open permission request, cancelling it before sending the new prompt", logger.ModProtocol, staleTurnWait)
		_ = a.SendMessage(Message{Type: MessageTypeCancel, Content: "superseded by new prompt"})
		grace := time.After(staleTurnCancelGrace)
		for a.isProcessing.Load() {
			select {
			case <-grace:
				a.isProcessing.Store(false)
			case <-ticker.C:
			}
		}
	}
	return nil
}

// awaitingPermission reports whether the current turn has a permission
// question open: the agent's own request_permission or a gated terminal.
func (a *ACPAdapter) awaitingPermission() bool {
	a.terminalMu.Lock()
	defer a.terminalMu.Unlock()
	return len(a.awaitingPerms) > 0 || len(a.pendingPerms) > 0
}

func (a *ACPAdapter) clearAwaitingPerms() {
	a.terminalMu.Lock()
	a.awaitingPerms = make(map[string]struct{})
	a.terminalMu.Unlock()
}

// optionApproves maps an ACP option id to an approval verdict. The web
// client echoes back the option it rendered (allow_once / reject_once, or
// the agent's own allow_* / reject_* vocabulary); anything that names an
// allow/approve outcome approves, everything else rejects.
func optionApproves(optionID string) bool {
	o := strings.ToLower(optionID)
	return strings.Contains(o, "allow") || strings.Contains(o, "approve")
}

// resolvePendingTerminal acts on a permission answer (or timeout) for a
// gated terminal command. Returns false when id names no pending terminal,
// so unrelated permission responses fall through to the agent JSON-RPC path.
func (a *ACPAdapter) resolvePendingTerminal(id string, approved bool, reason string) bool {
	a.terminalMu.Lock()
	pt, ok := a.pendingPerms[id]
	if ok {
		delete(a.pendingPerms, id)
		pt.timer.Stop()
	}
	// A refusal is recorded under the lock the readers of a terminal hold: the
	// engine asks for the output and the exit of a command it was just denied.
	if ok && !approved {
		// The lock stays held: the state is what finishTerminal writes.
		if state, stateOK := a.terminals[id]; stateOK {
			state.output = terminalRejectionOutput(reason)
			state.exitCode = 126 // command not executable (permission)
			state.done = true
			close(state.doneChan)
		}
	}
	a.terminalMu.Unlock()

	if !ok {
		return false
	}

	if approved {
		go a.executeTerminalCommand(id, pt.command, pt.env, pt.limit)
		return true
	}

	logger.Info("[%s] Terminal command rejected: %s", logger.ModACP, pt.command)
	a.forgetTerminalLater(id)
	return true
}

// terminalRejectionOutput is the output of a command that did not run: the
// policy refused it, or nobody answered its request in time.
func terminalRejectionOutput(reason string) string {
	if reason == "" {
		return "Command rejected by user"
	}
	return "Command rejected: " + reason
}

// executeTerminalCommand runs a command and stores the result
func (a *ACPAdapter) executeTerminalCommand(terminalID, cmdStr string, env []string, outputLimit int) {
	// Validate command through security module (relaxed mode for ACP: allows
	// pipes). A delegated command was already judged by the stricter local
	// policy before it was approved — that policy allows redirects the relaxed
	// check bans, so re-checking here would refuse an approved command.
	if !a.delegated {
		if err := command.ValidateCommandRelaxed(cmdStr); err != nil {
			logger.Warn("[%s] SECURITY: command_reject cmd=%q reason=%q", logger.ModACP, cmdStr, err.Error())
			a.finishTerminal(terminalID, fmt.Sprintf("Command rejected: %v", err), 126) // command not executable (security)
			return
		}
	}

	// Execute command. A delegated session's command is wrapped into the
	// resource group on its own: cgroup membership follows the parent
	// process, not the process group, so every command needs this layer
	// (ADR 0013). The tailed form puts a shell inside the scope that tells,
	// from inside, whether the memory cap ended the command (C4): a scope
	// is collected the moment its command exits, so nothing outside can
	// read its memory.events afterwards.
	name, args := "sh", []string{"-c", cmdStr}
	var launch *resgroup.Launch
	if a.delegated {
		if env == nil {
			env = os.Environ()
		}
		var extra []string
		name, args, extra, launch = resgroup.WrapTailed(
			resgroup.TerminalUnit(a.sessionMark, int(a.terminalSeq.Add(1))), "sh", args, env)
		env = append(append([]string(nil), env...), extra...)
	}
	cmd := exec.Command(name, args...)
	cmd.Env = env
	cmd.Dir = a.workDir
	// The scope is kept from before the command starts, not from after it
	// returned (W5): a session that ends while the command still runs clears
	// the list first and would never stop this command's scope — the one case
	// in which the command survived its process group with setsid. A command
	// that reaches this point after the session ended stops its scope at
	// once instead of joining a list nobody will read.
	if launch != nil {
		a.rememberTerminalScope(launch)
	}

	output, err := runTerminalProcess(a, cmd)
	if err != nil && a.delegated {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			// The shell did not start: say why instead of answering a bare
			// failure.
			output = append(output, "Command not started: "...)
			output = append(output, err.Error()...)
			output = append(output, '\n')
		}
	}

	// Truncate output if needed
	truncated := false
	if len(output) > outputLimit {
		output = output[:outputLimit]
		truncated = true
	}

	// Get exit status
	var exitCode int
	var signal string
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}

	// Store result in terminal state
	a.terminalMu.Lock()
	if state, ok := a.terminals[terminalID]; ok {
		state.output = string(output)
		state.exitCode = exitCode
		state.signal = signal
		state.truncated = truncated
		state.done = true
		close(state.doneChan)
	}
	a.terminalMu.Unlock()

	a.forgetTerminalLater(terminalID)
}

// errNoCommandGroup is what a command of a delegated session gets when it
// cannot run in the session's process group: it does not run outside of one.
var errNoCommandGroup = errors.New("the process group of the session could not be started")

// runTerminalProcess is the layer that runs a terminal command's process and
// waits for its output. It is a variable so a test can capture the command
// line it is handed — wrapped into the resource group or not — and answer
// without starting anything.
var runTerminalProcess = (*ACPAdapter).runCommand

// runCommand runs a terminal command and returns what it wrote and how it
// ended.
func (a *ACPAdapter) runCommand(cmd *exec.Cmd) ([]byte, error) {
	if !a.delegated {
		return cmd.CombinedOutput()
	}
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := a.startInCommandGroup(cmd); err != nil {
		return nil, err
	}
	// The output is complete only once the command was waited for.
	err := cmd.Wait()
	return output.Bytes(), err
}

// startInCommandGroup starts cmd in the process group of a delegated
// session, starting the group's holder at the session's first command. The
// start happens under the lock that ending the group takes, so a command is
// either in the group before the group ends — and ends with it — or it does
// not start.
func (a *ACPAdapter) startInCommandGroup(cmd *exec.Cmd) error {
	a.terminalMu.Lock()
	defer a.terminalMu.Unlock()
	if a.commandsEnded {
		// The session ended while this command was on its way to start.
		return errNoCommandGroup
	}
	if a.commands == nil || a.commands.over() {
		group, err := startCommandGroup()
		if err != nil {
			return err
		}
		a.commands = group
	}
	a.commands.join(cmd)
	return cmd.Start()
}

// endCommands ends every process a delegated session started through its
// terminal, the ones still running and the ones that put themselves in the
// background. Calling it again, or for a session that ran no command, does
// nothing. Beyond the process group, each command's scope is stopped: a
// process that escaped the group with setsid is still inside its cgroup
// (ADR 0013).
func (a *ACPAdapter) endCommands() {
	a.terminalMu.Lock()
	group := a.commands
	scopes := a.terminalScopes
	a.terminalScopes = nil
	a.commandsEnded = true
	a.terminalMu.Unlock()
	if group != nil {
		group.end()
	}
	for _, l := range scopes {
		l.End()
	}
}

// rememberTerminalScope keeps a command's scope for the end of the session,
// from before the command starts: what it leaves running inside the cgroup
// is stopped only then, not while the session lives. A scope that arrives
// after the session already ended — a command that was still on its way when
// the end came — is stopped at once, for the same reason (W5).
func (a *ACPAdapter) rememberTerminalScope(l *resgroup.Launch) {
	if l.Unit() == "" {
		return
	}
	a.terminalMu.Lock()
	if a.commandsEnded {
		// Nobody will ever read the list again; stopping here is the only
		// chance. The lock is let go first: stopping reaches out to systemd
		// and must not hold up every terminal of the session.
		a.terminalMu.Unlock()
		l.End()
		return
	}
	a.terminalScopes = append(a.terminalScopes, l)
	a.terminalMu.Unlock()
}

// finishTerminal records the outcome of a command that did not run.
func (a *ACPAdapter) finishTerminal(terminalID, output string, exitCode int) {
	a.terminalMu.Lock()
	_, known := a.terminals[terminalID]
	if state, ok := a.terminals[terminalID]; ok {
		state.output = output
		state.exitCode = exitCode
		state.done = true
		close(state.doneChan)
	}
	a.terminalMu.Unlock()
	if known {
		a.forgetTerminalLater(terminalID)
	}
}

// handleTerminalWaitForExit handles terminal/wait_for_exit requests
func (a *ACPAdapter) handleTerminalWaitForExit(msg map[string]interface{}) {
	params, ok := msg["params"].(map[string]interface{})
	if !ok {
		logger.Debug("[%s] Invalid terminal/wait_for_exit params", logger.ModACP)
		return
	}

	var reqID interface{}
	if idVal, ok := msg["id"]; ok {
		reqID = idVal
	}

	terminalID, _ := params["terminalId"].(string)

	// Wait for command to complete
	a.terminalMu.RLock()
	state, ok := a.terminals[terminalID]
	a.terminalMu.RUnlock()

	if !ok {
		// Terminal not found
		errResp := map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      reqID,
			"error": map[string]interface{}{
				"code":    -32602,
				"message": "terminal not found",
			},
		}
		a.sendJSONRPC(errResp)
		return
	}

	// Wait for command to complete OFF the read loop: readMessages handles
	// frames serially, so a blocking wait here starves every later frame —
	// including the session/prompt response that ends the turn (staging
	// 2026-09-23 wedge: a hung command froze the whole ACP channel while the
	// CLI sat idle). The response carries reqID, so replying asynchronously
	// is protocol-safe.
	go func() {
		<-state.doneChan

		response := map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      reqID,
			"result": map[string]interface{}{
				"exitStatus": map[string]interface{}{
					"exitCode": state.exitCode,
				},
			},
		}
		a.sendJSONRPC(response)
	}()
}

// handleTerminalOutputRequest handles terminal/output requests from agent
func (a *ACPAdapter) handleTerminalOutputRequest(msg map[string]interface{}) {
	params, ok := msg["params"].(map[string]interface{})
	if !ok {
		logger.Debug("[%s] Invalid terminal/output params", logger.ModACP)
		return
	}

	var reqID interface{}
	if idVal, ok := msg["id"]; ok {
		reqID = idVal
	}

	terminalID, _ := params["terminalId"].(string)

	// Get terminal state
	a.terminalMu.RLock()
	state, ok := a.terminals[terminalID]
	a.terminalMu.RUnlock()

	if !ok {
		// Terminal not found
		errResp := map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      reqID,
			"error": map[string]interface{}{
				"code":    -32602,
				"message": "terminal not found",
			},
		}
		a.sendJSONRPC(errResp)
		return
	}

	// Wait for command to complete if not done — off the read loop for the
	// same reason as handleTerminalWaitForExit (see comment there).
	go func() {
		a.terminalMu.RLock()
		done := state.done
		a.terminalMu.RUnlock()
		if !done {
			<-state.doneChan
		}

		response := map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      reqID,
			"result": map[string]interface{}{
				"output":    state.output,
				"truncated": state.truncated,
				"exitStatus": map[string]interface{}{
					"exitCode": state.exitCode,
				},
			},
		}
		a.sendJSONRPC(response)
	}()
}

// handleTerminalRelease handles terminal/release requests - releases terminal resources
func (a *ACPAdapter) handleTerminalRelease(msg map[string]interface{}) {
	params, ok := msg["params"].(map[string]interface{})
	if !ok {
		logger.Debug("[%s] Invalid terminal/release params", logger.ModACP)
		return
	}

	var reqID interface{}
	if idVal, ok := msg["id"]; ok {
		reqID = idVal
	}

	terminalID, _ := params["terminalId"].(string)

	// Remove terminal from map
	a.terminalMu.Lock()
	delete(a.terminals, terminalID)
	a.terminalMu.Unlock()

	// Send success response
	response := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      reqID,
		"result":  map[string]interface{}{},
	}
	a.sendJSONRPC(response)
}

// handleResponse processes JSON-RPC responses
func (a *ACPAdapter) handleResponse(msg map[string]interface{}) {
	result, _ := msg["result"].(map[string]interface{})

	if id, _ := msg["id"].(string); id != "" && a.deliverRPC(id, rpcReply{result: result}) {
		return
	}

	// A response to our in-flight session/prompt: matched by request id, not
	// by result shape. Matching on the stopReason field alone meant an agent
	// reply without it (or with an unrecognized value) left isProcessing
	// latched true — every later prompt then timed out waiting in SendMessage.
	if id, _ := msg["id"].(string); id != "" && id == a.promptIDInFlight() {
		a.lastPromptID.Store("")
		a.handlePromptResult(result)
		return
	}

	// Handle session/new response (contains sessionId)
	if sessionID, ok := result["sessionId"].(string); ok {
		logger.Info("[%s] Session created: %s", logger.ModACP, sessionID)
		a.recordConfigOptions(result["configOptions"])
		if want := a.desiredModeID; want != "" && currentModeID(result) != want {
			// The session MUST NOT be exposed (sessionID stays empty, so
			// SendMessage blocks) until the requested mode is in force:
			// project-level settings may have started it in a looser mode.
			go a.applyInitialMode(sessionID, want)
			return
		}
		a.setSessionID(sessionID)

		// Send initialized/ready status to signal successful initialization
		a.emitMessage(Message{
			Type:    MessageTypeStatus,
			Content: StatusIdle,
			Meta: map[string]interface{}{
				"protocol":  "acp",
				"sessionId": sessionID,
			},
		})
		return
	}

	// Handle initialize response (contains agentInfo, capabilities, and authMethods)
	if agentInfo, ok := result["agentInfo"].(map[string]interface{}); ok {
		name, _ := agentInfo["name"].(string)
		version, _ := agentInfo["version"].(string)
		logger.Info("[%s] Connected to agent: %s v%s", logger.ModACP, name, version)

		// Signal that initialize is done so session/new can be sent
		select {
		case <-a.initDone:
			// already closed
		default:
			close(a.initDone)
		}
		return
	}

	// Handle session/prompt response (contains stopReason) — legacy path for
	// responses whose id did not match the in-flight prompt (e.g. a replay
	// fixture that replays the recorded id on a later turn, or an agent that
	// answers with its own id). The id-matched branch above returns before
	// reaching here, so a matching reply is never processed twice.
	if stopReason, ok := result["stopReason"].(string); ok && stopReason != "" {
		a.lastPromptID.Store("")
		a.handlePromptResult(result)
	}
}

// handlePromptResult processes the response to our session/prompt request.
// stopReason is optional: a reply without it (or with a value we don't know)
// still ends the turn — the agent answered, whatever shape the answer took.
func (a *ACPAdapter) handlePromptResult(result map[string]interface{}) {
	stopReason, _ := result["stopReason"].(string)

	switch stopReason {
	case "refusal":
		a.isProcessing.Store(false)
		// A refused turn still spent tokens.
		if a.recordTurnUsage(result["usage"]) {
			a.emitMessage(Message{
				Type:    MessageTypeUsage,
				Content: a.usageSnapshot(),
				Meta:    map[string]interface{}{"protocol": "acp", "stopReason": "refusal"},
			})
		}
		a.emitMessage(Message{
			Type:    MessageTypeError,
			Content: "Agent refused to continue",
			Meta: map[string]interface{}{
				"protocol":   "acp",
				"stopReason": "refusal",
				"kind":       "diagnostic",
			},
		})

	default:
		// end_turn, max_tokens, max_turn_requests, cancelled, unknown or
		// missing — all mean the turn is over and the agent is idle.
		a.consecutiveErrors.Store(0)
		a.isProcessing.Store(false)
		if stopReason == "" {
			stopReason = "end_turn"
		}
		logger.Debug("[%s] Prompt response received, stopReason: %s", logger.ModACP, stopReason)
		a.emitMessage(Message{
			Type:    MessageTypeStatus,
			Content: StatusIdle,
			Meta: map[string]interface{}{
				"protocol":   "acp",
				"stopReason": stopReason,
			},
		})

		a.recordTurnUsage(result["usage"])
		a.emitMessage(Message{
			Type:    MessageTypeUsage,
			Content: a.usageSnapshot(),
			Meta: map[string]interface{}{
				"protocol":   "acp",
				"stopReason": stopReason,
			},
		})
	}
}

// handleError processes JSON-RPC errors
func (a *ACPAdapter) handleError(msg map[string]interface{}) {
	// An error reply to our in-flight prompt still answers the request:
	// without this the turn never ends and SendMessage times out every
	// later prompt waiting for the agent to go idle.
	if id, _ := msg["id"].(string); id != "" && id == a.promptIDInFlight() {
		a.lastPromptID.Store("")
		a.isProcessing.Store(false)
	}

	errObj, _ := msg["error"].(map[string]interface{})
	code, _ := errObj["code"].(float64)
	message, _ := errObj["message"].(string)

	if id, _ := msg["id"].(string); id != "" && a.deliverRPC(id, rpcReply{err: fmt.Errorf("%s (code %d)", message, int(code))}) {
		return
	}

	// Include error.data for richer diagnostics (e.g. 429 rate-limit details)
	detail := message
	if data, ok := errObj["data"].(string); ok && data != "" {
		detail = message + ": " + data
	}

	logger.Error("[%s] Error %d: %s", logger.ModACP, int(code), detail)

	// Track consecutive errors to detect stuck agents
	errCount := a.consecutiveErrors.Add(1)
	const maxConsecutiveErrors = 5
	if errCount >= maxConsecutiveErrors {
		logger.Warn("[%s] Agent has %d consecutive errors (threshold: %d), marking disconnected",
			logger.ModACP, errCount, maxConsecutiveErrors)
		a.connected.Store(false)
	}

	a.emitMessage(Message{
		Type:    MessageTypeError,
		Content: detail,
		Meta: map[string]interface{}{
			"protocol": "acp",
			"code":     int(code),
		},
	})
}

// emitMessage sends a message to the callback
func (a *ACPAdapter) emitMessage(msg Message) {
	if callback, ok := a.callback.Load().(func(Message)); ok && callback != nil {
		callback(msg)
	}
}

// promptIDInFlight returns the request id of the pending session/prompt, or
// "" when the agent is idle.
func (a *ACPAdapter) promptIDInFlight() string {
	if v, ok := a.lastPromptID.Load().(string); ok {
		return v
	}
	return ""
}

// toolCallError extracts structured failure text from a session/update entry.
// Agents differ in where the error surfaces: a top-level "error" string, or
// ACP content blocks of type "error" (data field) inside tool_call_update.
// Both are collected so the web Error section can say WHY a call failed.
func toolCallError(update map[string]interface{}) string {
	var parts []string
	if e, ok := update["error"].(string); ok && e != "" {
		parts = append(parts, e)
	}
	if arr, ok := update["content"].([]interface{}); ok {
		for _, c := range arr {
			cm, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			if t, _ := cm["type"].(string); t == "error" {
				if d, ok := cm["data"].(string); ok && d != "" {
					parts = append(parts, d)
				}
			}
		}
	}
	return strings.Join(parts, "\n")
}

// Bounds on what one tool call may contribute to the tool:call payload. The
// merged copy is persisted into sessions.metadata (D1) and re-read on every
// merge, so a Read that returns a whole file or a Write that ships one in
// rawInput must not ride along in full — the web detail view caps display at
// 500 chars anyway.
const (
	toolCallInputValueMax = 512
	// Tail-truncated (logger.TruncateTail): tool results end with the signal
	// (errors, exit summaries) and agents resend accumulated output, where a
	// head-truncate would surface a different head on every resend.
	toolCallResultMax = 8000
)

// toolCallInput copies the rawInput object claude-code-acp attaches to
// tool_call updates (the engine's structured arguments: file_path, command,
// …), truncating oversized string values. That object is what feeds the web's
// collapsed-row previews; without it the expanded detail shows nothing.
func toolCallInput(update map[string]interface{}) map[string]interface{} {
	raw, ok := update["rawInput"].(map[string]interface{})
	if !ok {
		return nil
	}
	out := make(map[string]interface{}, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok && len(s) > toolCallInputValueMax {
			out[k] = logger.Truncate(s, toolCallInputValueMax)
			continue
		}
		out[k] = v
	}
	return out
}

// toolCallRawOutput flattens the rawOutput field of a tool_call_update into
// text for the Result field. claude-code-acp ships the engine's tool result
// as an array of content blocks ({type:"text",text:…}), never as the
// top-level "result" key the previous code read (always empty).
func toolCallRawOutput(update map[string]interface{}) interface{} {
	switch v := update["rawOutput"].(type) {
	case string:
		return logger.TruncateTail(v, toolCallResultMax)
	case []interface{}:
		var sb strings.Builder
		for _, c := range v {
			cm, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			if t, _ := cm["type"].(string); t == "text" {
				if s, ok := cm["text"].(string); ok && s != "" {
					if sb.Len() > toolCallResultMax {
						break
					}
					if sb.Len() > 0 {
						sb.WriteByte('\n')
					}
					sb.WriteString(s)
				}
			}
		}
		if sb.Len() > 0 {
			return logger.TruncateTail(sb.String(), toolCallResultMax)
		}
	}
	return nil
}

// trackTool records a tool call as in flight until it reaches a terminal status.
// Start and end are logged with the elapsed time so a lost or late tool result
// can be reconciled against the bridge log.
func (a *ACPAdapter) trackTool(id, status string) {
	if id == "" {
		return
	}
	a.activeToolsMu.Lock()
	defer a.activeToolsMu.Unlock()
	switch status {
	case "completed", "failed", "cancelled", "canceled", "error":
		started, ok := a.activeTools[id]
		delete(a.activeTools, id)
		if ok {
			logger.Info("[%s] tool_call %s finished status=%s elapsed=%s",
				logger.ModACP, id, status, time.Since(started).Round(time.Millisecond))
		} else {
			logger.Warn("[%s] tool_call %s finished status=%s without a recorded start (late or orphan result)",
				logger.ModACP, id, status)
		}
	default:
		if a.activeTools == nil {
			a.activeTools = make(map[string]time.Time)
		}
		if _, ok := a.activeTools[id]; !ok {
			a.activeTools[id] = time.Now()
			// Debug: the finish line carries the elapsed time, so one INFO line per call.
			logger.Debug("[%s] tool_call %s started status=%s", logger.ModACP, id, status)
		}
	}
}

func (a *ACPAdapter) hasActiveTools() bool {
	a.activeToolsMu.Lock()
	defer a.activeToolsMu.Unlock()
	return len(a.activeTools) > 0
}

func (a *ACPAdapter) resetActiveTools() {
	a.activeToolsMu.Lock()
	a.activeTools = nil
	a.activeToolsMu.Unlock()
}

// turnWatchdog reports and unblocks turns that stall with zero wire traffic.
// A dead agent (or one that lost the prompt response) used to leave
// isProcessing latched forever: the session looked alive, but every later
// prompt timed out in SendMessage with nothing but a Debug log on the bridge.
// The watchdog surfaces that state as an error and clears the latch so the
// next prompt gets a real chance (and a fresh watchdog window).
func (a *ACPAdapter) turnWatchdog() {
	ticker := time.NewTicker(TurnWatchdogInterval)
	defer ticker.Stop()
	for range ticker.C {
		if !a.connected.Load() {
			return
		}
		if !a.isProcessing.Load() {
			continue
		}
		if a.awaitingPermission() {
			continue
		}
		idle := time.Since(time.Unix(0, a.lastActivity.Load()))
		if idle <= turnIdleLimit(a.hasActiveTools()) {
			continue
		}
		a.fireTurnWatchdog(idle)
	}
}

// fireTurnWatchdog reports a stalled turn, clears the local latch and tells
// the agent to drop the turn. Clearing only our side used to leave the agent
// wedged inside the abandoned turn (e.g. blocked on a permission answer that
// was lost): the next prompt queued behind it and went silent for another
// full idle window, which then fired again — the "5m after 30m" chain seen in
// the 2026-10-16 logs.
func (a *ACPAdapter) fireTurnWatchdog(idle time.Duration) {
	logger.Warn("[%s] Turn idle watchdog fired: no protocol activity in %s while prompt %q is in flight; unblocking and reporting",
		logger.ModACP, idle.Round(time.Second), a.promptIDInFlight())
	a.isProcessing.Store(false)
	a.lastPromptID.Store("")
	a.resetActiveTools()
	if sid := a.getSessionID(); sid != "" {
		if err := a.sendJSONRPC(map[string]interface{}{
			"jsonrpc": "2.0",
			"method":  "session/cancel",
			"params":  map[string]interface{}{"sessionId": sid, "reason": "turn idle watchdog"},
		}); err != nil {
			logger.Warn("[%s] watchdog could not cancel the stalled turn: %v", logger.ModACP, err)
		}
	}
	a.emitMessage(Message{
		Type: MessageTypeError,
		Content: fmt.Sprintf("agent turn stalled: no protocol activity for %s; if the session stays unresponsive, stop and restart it",
			idle.Round(time.Second)),
		Meta: map[string]interface{}{
			"protocol": "acp",
			"code":     "TURN_IDLE_TIMEOUT",
			"kind":     "diagnostic",
		},
	})
}

// sendJSONRPC sends a JSON-RPC message
func (a *ACPAdapter) sendJSONRPC(msg interface{}) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}

	if _, err := a.stdin.Write(append(data, '\n')); err != nil {
		return err
	}
	a.lastActivity.Store(time.Now().UnixNano())
	// Record after a successful write: the script must contain exactly the
	// bytes that reached the CLI's stdin (replay plays them back verbatim).
	a.recordFrame(replay.DirectionIn, json.RawMessage(data))
	return nil
}

// nextRequestID generates the next request ID as a string with "bridge_" prefix.
// Using a string prefix avoids collisions with the ACP agent's own integer request IDs,
// which caused "Got response to unknown request" errors when both sides used plain ints.
func (a *ACPAdapter) nextRequestID() string {
	return fmt.Sprintf("bridge_%d", a.requestID.Add(1))
}

// Resize is a no-op for ACP adapters (no PTY to resize)
func (a *ACPAdapter) Resize(cols, rows int) error {
	return nil
}

// estimateTokens provides a rough token count estimation
// Uses approximately 4 characters per token (common for English text)
func estimateTokens(text string) int64 {
	if len(text) == 0 {
		return 0
	}
	// Rough estimation: ~4 characters per token
	return int64((len(text) + 3) / 4)
}

// rpcReply is the outcome of a bridge-initiated JSON-RPC request.
type rpcReply struct {
	result map[string]interface{}
	err    error
}

func (a *ACPAdapter) getPermMode() string {
	a.permModeMu.RLock()
	defer a.permModeMu.RUnlock()
	return a.permMode
}

func (a *ACPAdapter) setPermMode(mode string) {
	a.permModeMu.Lock()
	a.permMode = mode
	a.permModeMu.Unlock()
}

// currentModeID extracts modes.currentModeId from a session/new result.
func currentModeID(result map[string]interface{}) string {
	modes, _ := result["modes"].(map[string]interface{})
	id, _ := modes["currentModeId"].(string)
	return id
}

// deliverRPC hands a response to the waiter registered for id.
func (a *ACPAdapter) deliverRPC(id string, reply rpcReply) bool {
	a.rpcMu.Lock()
	ch, ok := a.rpcWaiters[id]
	delete(a.rpcWaiters, id)
	a.rpcMu.Unlock()
	if ok {
		ch <- reply
	}
	return ok
}

// callRPC sends a request and waits for its reply (never call from the read loop).
func (a *ACPAdapter) callRPC(method string, params map[string]interface{}, timeout time.Duration) (map[string]interface{}, error) {
	id := a.nextRequestID()
	ch := make(chan rpcReply, 1)
	a.rpcMu.Lock()
	a.rpcWaiters[id] = ch
	a.rpcMu.Unlock()
	if err := a.sendJSONRPC(map[string]interface{}{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		a.rpcMu.Lock()
		delete(a.rpcWaiters, id)
		a.rpcMu.Unlock()
		return nil, err
	}
	select {
	case r := <-ch:
		return r.result, r.err
	case <-time.After(timeout):
		a.rpcMu.Lock()
		delete(a.rpcWaiters, id)
		a.rpcMu.Unlock()
		return nil, fmt.Errorf("%s timed out after %s", method, timeout)
	}
}

const setModeTimeout = 15 * time.Second

// applyInitialMode runs session/set_mode before the session is exposed.
func (a *ACPAdapter) applyInitialMode(sessionID, modeID string) {
	if _, err := a.callRPC("session/set_mode", map[string]interface{}{"sessionId": sessionID, "modeId": modeID}, setModeTimeout); err != nil {
		logger.Error("[%s] Initial set_mode %s failed: %v", logger.ModACP, modeID, err)
		a.emitMessage(Message{
			Type:    MessageTypeError,
			Content: fmt.Sprintf("permission mode %s could not be applied: %v", modeID, err),
			Meta:    map[string]interface{}{"protocol": "acp", "code": "SET_MODE_FAILED", "modeId": modeID},
		})
		// A delegated session is refused by its round on that report, and the
		// round reads it only once the connection is handed over — the
		// handshake ends on a status. The status names no session, so the
		// session stays unexposed.
		if a.delegated {
			a.emitMessage(Message{
				Type:    MessageTypeStatus,
				Content: "mode_failed",
				Meta:    map[string]interface{}{"protocol": "acp", "modeId": modeID},
			})
		}
		return
	}
	a.setSessionID(sessionID)
	a.emitMessage(Message{
		Type:    MessageTypeStatus,
		Content: "mode_update",
		Meta:    map[string]interface{}{"protocol": "acp", "modeId": modeID},
	})
	a.emitMessage(Message{
		Type:    MessageTypeStatus,
		Content: StatusIdle,
		Meta:    map[string]interface{}{"protocol": "acp", "sessionId": sessionID},
	})
}

// SetMode switches the running session's ACP mode and the bridge-level
// permission mode used for terminal gating. It returns only after the agent
// acknowledged, so callers can report applied/failed truthfully.
func (a *ACPAdapter) SetMode(modeID, bridgePermMode string) error {
	if !a.connected.Load() || a.getSessionID() == "" {
		return fmt.Errorf("session not ready")
	}
	if _, err := a.callRPC("session/set_mode", map[string]interface{}{"sessionId": a.getSessionID(), "modeId": modeID}, setModeTimeout); err != nil {
		return err
	}
	a.setPermMode(bridgePermMode)
	a.desiredModeID = modeID
	return nil
}

func (a *ACPAdapter) getSessionID() string {
	a.sessionMu.RLock()
	defer a.sessionMu.RUnlock()
	return a.sessionID
}

func (a *ACPAdapter) setSessionID(id string) {
	a.sessionMu.Lock()
	a.sessionID = id
	a.sessionMu.Unlock()
}

// clientCapabilities is what the bridge offers the engine at initialize: file
// access and terminals through the client, unless the delegated engine runs
// its own tools.
func (a *ACPAdapter) clientCapabilities() map[string]interface{} {
	if a.nativeTools {
		return map[string]interface{}{}
	}
	return map[string]interface{}{
		"fs": map[string]interface{}{
			"readTextFile":  true,
			"writeTextFile": true,
		},
		"terminal": true,
	}
}
