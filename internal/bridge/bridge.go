package bridge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/agents"
	"github.com/binoctal/open-agents-bridge/internal/alert"
	"github.com/binoctal/open-agents-bridge/internal/api"
	"github.com/binoctal/open-agents-bridge/internal/command"
	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/crypto"
	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
	"github.com/binoctal/open-agents-bridge/internal/logger"
	"github.com/binoctal/open-agents-bridge/internal/loopdetect"
	"github.com/binoctal/open-agents-bridge/internal/machinekey"
	"github.com/binoctal/open-agents-bridge/internal/markdown"
	mcpPkg "github.com/binoctal/open-agents-bridge/internal/mcp"
	"github.com/binoctal/open-agents-bridge/internal/metrics"
	"github.com/binoctal/open-agents-bridge/internal/permission"
	"github.com/binoctal/open-agents-bridge/internal/protocol"
	"github.com/binoctal/open-agents-bridge/internal/quota"
	"github.com/binoctal/open-agents-bridge/internal/reconnect"
	"github.com/binoctal/open-agents-bridge/internal/replay"
	"github.com/binoctal/open-agents-bridge/internal/rules"
	"github.com/binoctal/open-agents-bridge/internal/scanner"
	"github.com/binoctal/open-agents-bridge/internal/serverproof"
	"github.com/binoctal/open-agents-bridge/internal/session"
	"github.com/binoctal/open-agents-bridge/internal/storage"
	"github.com/binoctal/open-agents-bridge/internal/updater"
	"github.com/binoctal/open-agents-bridge/internal/workflows"
	"github.com/gorilla/websocket"
)

// logDebug logs debug messages
func (b *Bridge) logDebug(format string, args ...interface{}) {
	logger.Debug(format, args...)
}

// logInfo logs info messages
func (b *Bridge) logInfo(format string, args ...interface{}) {
	logger.Info(format, args...)
}

// logWarn logs warnings
func (b *Bridge) logWarn(format string, args ...interface{}) {
	logger.Warn(format, args...)
}

// logError logs errors
func (b *Bridge) logError(format string, args ...interface{}) {
	logger.Error(format, args...)
}

// Message batching constants
const (
	batchFlushInterval = 500 * time.Millisecond
	maxBatchSize       = 4096 // max bytes per merged message
	offlineMaxMessages = 1000 // max offline buffered messages

	// slowRetryInterval paces keep-alive reconnect attempts after the
	// reconnect time budget is exhausted (known issue #22). Same ceiling
	// philosophy as the stuck-mission alarm backoff (#21): a slow cadence
	// self-recovers when the server returns instead of giving up.
	slowRetryInterval = 5 * time.Minute
)

// enterSlowRetry atomically transitions the bridge into slow-retry mode.
// It returns true only on the transition (the first exhausted-budget
// observation), so the budget-exhausted error log, StateFailed transition,
// and EventMaxRetry notification fire exactly once — not on every
// 5-minute keep-alive attempt.
func (b *Bridge) enterSlowRetry() bool { return !b.slowRetry.Swap(true) }

// exitSlowRetry clears slow-retry mode after a successful reconnect, so a
// later budget exhaustion announces itself again.
func (b *Bridge) exitSlowRetry() { b.slowRetry.Store(false) }

// contentBatch accumulates small content chunks for a session
type contentBatch struct {
	chunks       []string
	sessionID    string
	protocolName string
	msgType      protocol.MessageType
	forceFlush   bool // skip format-aware splitting on next flush
}

type Bridge struct {
	profiles     *profileStore // engine-profile env (memory only)
	profilesOnce sync.Once
	config       *config.Config
	conn         *websocket.Conn
	sessions     *session.Manager
	permServer   *permission.Server
	permHandler  *permission.Handler
	store        *storage.Store
	s3Uploader   *storage.S3Uploader
	rulesEngine  *rules.Engine
	apiClient    *api.Client
	keyPair      *crypto.KeyPair
	webPubKey    *[crypto.KeySize]byte
	done         chan struct{}
	connMu       sync.Mutex // protects conn read/write and conn lifecycle only
	mu           sync.Mutex // protects other shared state (keyPair, webPubKey, etc.)
	mcpManager   *mcpPkg.Manager
	scanner      *scanner.Scanner
	// Custom scanner rules come from two independent places and must be kept
	// apart: the scanner's "custom" plugin is replaced wholesale on every
	// update, so holding only the merged set would make either source able to
	// wipe the other. See scanner_rules.go.
	scannerRulesMu   sync.Mutex
	orgScannerRules  []scanner.CustomRuleDef
	userScannerRules []scanner.CustomRuleDef
	// Command alert rules, compiled once at sync time. See command_alerts.go.
	commandAlertsMu   sync.Mutex
	commandAlertRules []compiledCommandRule
	loopDetectors     map[string]*loopdetect.Detector
	// G18 per-session status trackers (AgentStatus derivation). Cleaned via
	// the session manager's removed-callback — see status_tracker.go.
	statusTrackers        map[string]*statusTracker
	statusTrackersMu      sync.Mutex
	sessionTitleReports   map[string]struct{}
	sessionTitleReportsMu sync.Mutex
	worktreeManager       *workflows.WorktreeManager
	// worktreeManagers caches one manager per repository root; jobManagers
	// remembers which one a job's task was cut from so merge/cleanup/delivery
	// land in the same repository. worktreeManager stays as the legacy "."
	// fallback for dispatches from an API that sends no projectPath.
	worktreeManagers   map[string]*workflows.WorktreeManager
	jobManagers        map[string]*workflows.WorktreeManager
	isolatedSessions   map[string]string // sessionID -> project dir of its isolated worktree
	worktreeManagersMu sync.Mutex
	reconnectStrategy  *reconnect.Strategy
	stateManager       *StateManager
	reconnectCallback  *reconnect.CallbackManager
	reconnectMetrics   *reconnect.Metrics
	ioLogger           *logger.IOLogger // I/O logger for debugging and auditing
	// Golden uplink recording (G17, second face of a recorded session):
	// merges WS messages and HTTP callbacks into one time-ordered sequence.
	// Nil unless EnableReplayRecording was called.
	goldenMu sync.Mutex
	golden   *replay.GoldenRecorder

	// Permission ID -> Session ID mapping for precise routing, plus the
	// request's option ids so an approved-only answer (no optionId) can be
	// synthesized into a real option below.
	permSessionMap map[string]string
	permOptionsMap map[string][]string
	// permPending keeps the full permission:request of every unanswered
	// approval. The request is never buffered offline (noBufferTypes), so a
	// request written into a socket that was already dead — or sent just
	// before a drop — vanished and the engine waited out the idle watchdog.
	// Re-emitted after a reconnect and on session resume; dropped once
	// answered or once its session is gone.
	permPending   map[string]Message
	specs         *specTracker
	specsOnce     sync.Once
	permSessionMu sync.RWMutex

	// Pending questions for human-in-the-loop (taskId -> answer channel)
	pendingQuestions   map[string]chan string
	pendingQuestionsMu sync.RWMutex
	// lineBoundary tracks per session whether the last content chunk ended at
	// a newline — question-marker detection must not treat a mid-line chunk
	// start as a line start (see extractQuestion).
	lineBoundary   map[string]bool
	lineBoundaryMu sync.Mutex

	// Per-session ordered dispatch of protocol messages. The adapter emits a
	// [QUESTION] content chunk BEFORE the end_turn result, but a bare
	// `go forwardSessionOutput` per message gave the two goroutines no
	// ordering guarantee — the turn-end branch could decide "task finished"
	// before the question registered (found by the parity rule 5 e2e). One
	// worker goroutine per session restores wire order.
	sessionDisp   map[string]chan protocol.Message
	sessionDispMu sync.Mutex

	// Hosting channels (deploy source packs, local compose previews, session
	// previews): per-id in-flight guards. A pack or a compose up can outlive
	// the 1-minute poll tick, and a second claim of the same item would race
	// the first for the same presigned objects / containers.
	hostingInFlightMu sync.Mutex
	hostingInFlight   map[string]bool

	// Message queue for ordered processing without blocking readLoop
	messageQueue chan Message

	// Per-session FIFO lanes for prompts (see enqueuePrompt).
	promptLanes   map[string]*promptLane
	promptLanesMu sync.Mutex
	// promptBusy and queueEmit replace the engine check and the
	// session:queue_state send in tests.
	promptBusy func(sessionID string) bool
	queueEmit  func(sessionID string, items []queueItem, sent *promptJob)
	promptPoll time.Duration
	// Turn progress (turn_progress.go); the func fields are test hooks.
	turnWatch        turnWatch
	turnProgressPoll time.Duration
	turnTokens       func(string) (int64, bool)
	progressEmit     func(string, time.Time, int64)

	// ADR 0008 §5: ordinary sessions' "continue after the quota resets".
	quotaResume *quotaResumer

	// HTTP client for API requests (reused to avoid connection reset issues)
	httpClient *http.Client

	// Heartbeat failure tracking for dead-connection detection. The heartbeat
	// loop runs updateLastSeen in a goroutine per tick and two of them can
	// overlap on a slow request, so the counter is atomic.
	heartbeatFailures atomic.Int64

	// Slow-retry mode after the reconnect time budget is exhausted
	// (known issue #22): the bridge never gives up — it keeps trying once
	// per slowRetryInterval so it self-recovers when the server returns.
	slowRetry atomic.Bool

	// Single-instance arbitration (execution-model-redesign D13): a random
	// per-process id sent on connect and in keep_alive frames; standby is set
	// after repeated 4009 rejections and silences every outbound loop.
	instanceID    string
	conflictCount int // readLoop goroutine only
	standby       atomic.Bool

	// Message batching (Scheme 1: merge small content chunks)
	batchMu sync.Mutex
	// batchBuf keys on sessionID+msgType: a single batch carries ONE message
	// type. Keying on sessionID alone merged interleaved thought and message
	// chunks into one flush labelled with the first type, so an agent reply
	// streamed right after a thought arrived as chat:thought with no
	// chat:response at all — the chat bubble stayed empty (staging 2026-09-23).
	batchBuf   map[string]*contentBatch // sessionID\x00msgType → pending chunks
	batchTimer *time.Timer
	batchWait  sync.WaitGroup // wait for flush on shutdown

	// Offline message buffer (Scheme 3: buffer when disconnected)
	offlineMu  sync.Mutex
	offlineBuf []Message

	// Ring buffer for message replay after reconnection
	msgBuffer *MessageBuffer

	// Session IDs cleaned up during reconnect; notified after reconnection succeeds
	staleSessionIDs []string

	// Keep-alive data frame for preventing proxy idle timeout
	keepAliveDone chan struct{}
	lastSendTime  int64 // unix milliseconds of last business message send

	// add-local-delegation: the manager that runs delegated rounds on this
	// machine, and the local entry the delegation commands reach it through.
	// Both are nil until wireDelegation ran; the entry is also nil when it
	// could not be made or is not listening. See delegation.go.
	delegation      *delegation.Manager
	delegationEntry *delegation.Entry
	// delegationStore and delegationPullConfig are the two machine-local
	// dependencies of the server-WS local-config channel (ADR 0019): the
	// records a project label is resolved from, and the cloud-card pull an
	// effective view is answered from.
	delegationStore      *delegation.Store
	delegationPullConfig func(context.Context, string, ...string) (*delegation.Config, error)
	// localConfigWriteLocks serializes writes per repository root: two cloud
	// commands may race, but they can never interleave one atomic replace.
	localConfigWriteLocksMu sync.Mutex
	localConfigWriteLocks   map[string]*sync.Mutex
	// delegationStats works out the numbers of the rounds this machine ran
	// (ADR 0003) when a delegation:query asks (ADR 0016); nothing uploads.
	delegationStats *delegation.StatsReporter
	// delegationSpans works out the commander spans and the gate events
	// (ADR 0011) when a delegation:query asks (ADR 0016); nothing uploads.
	delegationSpans *delegation.SpansReporter
	// entrySkillAtStart keeps the delegate-entry skill in place once per
	// start (syncEntrySkillAtStart); nil when the entry was not wired.
	entrySkillAtStart func()
}

func New(cfg *config.Config) (*Bridge, error) {
	handler := permission.NewHandler()

	// Initialize storage
	storeDir := filepath.Join(config.ConfigDir(), "sessions")
	store, err := storage.NewStore(storeDir)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize session store: %w", err)
	}

	// Initialize session manager
	sessionMgr := session.NewManager()

	// Initialize I/O logger if configured
	var ioLogger *logger.IOLogger
	if cfg.IOLogging != nil && cfg.IOLogging.Enabled {
		ioLoggerCfg := &logger.IOLoggerConfig{
			Enabled:    cfg.IOLogging.Enabled,
			Types:      cfg.IOLogging.Types,
			MaxSizeMB:  cfg.IOLogging.MaxSizeMB,
			MaxBackups: cfg.IOLogging.MaxBackups,
		}
		var err error
		ioLogger, err = logger.NewIOLogger(ioLoggerCfg)
		if err != nil {
			logger.Warn("Failed to initialize I/O logger: %v", err)
		} else {
			sessionMgr.SetIOLogger(ioLogger)
			logger.Info("I/O logging enabled with types: %v", cfg.IOLogging.Types)
		}
	}

	b := &Bridge{
		config:              cfg,
		sessions:            sessionMgr,
		profiles:            newProfileStore(),
		permHandler:         handler,
		permServer:          permission.NewServer(handler),
		store:               store,
		rulesEngine:         rules.NewEngine(cfg.Rules),
		apiClient:           api.NewClient(cfg),
		done:                make(chan struct{}),
		scanner:             scanner.New(),
		loopDetectors:       make(map[string]*loopdetect.Detector),
		statusTrackers:      make(map[string]*statusTracker),
		sessionTitleReports: make(map[string]struct{}),
		permSessionMap:      make(map[string]string),
		permOptionsMap:      make(map[string][]string),
		permPending:         make(map[string]Message),
		specs:               newSpecTracker(),
		pendingQuestions:    make(map[string]chan string),
		lineBoundary:        make(map[string]bool),
		sessionDisp:         make(map[string]chan protocol.Message),
		// Watchdog window from TASK_IDLE_TIMEOUT (default 5m — below the
		// platform's 10m stuck threshold so the bridge fires first and the
		// re-dispatch lands on a healthy generation). armTaskWatchdog is a
		// no-op at zero, which tests can set for determinism.
		reconnectStrategy: reconnect.NewStrategy(),
		stateManager:      NewStateManager(),
		reconnectCallback: reconnect.NewCallbackManager(),
		reconnectMetrics:  reconnect.NewMetrics(),
		messageQueue:      make(chan Message, 100), // Buffered queue for ordered processing
		ioLogger:          ioLogger,
		worktreeManager:   workflows.NewWorktreeManager("."),
		worktreeManagers:  map[string]*workflows.WorktreeManager{},
		jobManagers:       map[string]*workflows.WorktreeManager{},
		batchBuf:          make(map[string]*contentBatch),
		offlineBuf:        nil,
		msgBuffer:         NewMessageBuffer(DefaultBufferCapacity),
		keepAliveDone:     make(chan struct{}),
		instanceID:        newInstanceID(),
	}

	// Apply scanner config
	if cfg.ScannerEnabled != nil {
		b.scanner.SetEnabled(*cfg.ScannerEnabled)
	}

	// Initialize effective whitelist from config
	command.SetEffectiveWhitelist(command.BuildEffectiveWhitelist(cfg.CommandWhitelist))
	b.loadUserScannerRules()

	// Initialize S3 uploader if configured
	if cfg.S3Config != nil {
		b.s3Uploader = storage.NewS3Uploader(cfg.S3Config)
	}

	// Initialize MCP manager
	b.mcpManager = mcpPkg.NewManager(config.ConfigDir())

	// Load E2EE keys if available
	if cfg.PrivateKey != "" {
		privBytes, err := base64.StdEncoding.DecodeString(cfg.PrivateKey)
		if err == nil && len(privBytes) == crypto.KeySize {
			pubBytes, _ := base64.StdEncoding.DecodeString(cfg.PublicKey)
			b.keyPair = &crypto.KeyPair{}
			copy(b.keyPair.PrivateKey[:], privBytes)
			copy(b.keyPair.PublicKey[:], pubBytes)
			logger.Info("E2EE: Keys loaded")
		}
	}

	if cfg.WebPubKey != "" {
		b.webPubKey, _ = crypto.PublicKeyFromBase64(cfg.WebPubKey)
	}

	// Initialize HTTP client with connection pooling
	b.httpClient = &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 10,
			IdleConnTimeout:     90 * time.Second,
			DisableKeepAlives:   false, // Enable keep-alive
		},
	}

	// Initialize metrics
	metrics.Init(cfg.MachineID, "1.0.0")

	// Initialize alert system
	alert.Init(alert.Config{
		Enabled:   true,
		Cooldown:  5 * time.Minute,
		MaxAlerts: 100,
	})

	// Register health checks
	metrics.RegisterHealthCheck("memory", metrics.MemoryHealthChecker(1024)) // 1GB max
	metrics.RegisterHealthCheck("goroutines", metrics.GoroutineHealthChecker(1000))
	metrics.RegisterHealthCheck("websocket", metrics.WebSocketHealthChecker(func() bool {
		b.connMu.Lock()
		connected := b.conn != nil
		b.connMu.Unlock()
		return connected
	}))

	// ✅ Start session cleanup worker
	// Clean up inactive sessions every 5 minutes, remove sessions idle for >30 minutes
	b.sessions.StartCleanupWorker(5*time.Minute, 30*time.Minute)
	logger.Info("Session cleanup worker started (interval: 5m, max idle: 30m)")

	// Auto-detect installed CLI tools
	cfg.CLIDetected = config.DetectInstalledCLIs()

	// Sanitize: remove any cliEnabled entries for CLIs that are not installed
	for cli := range cfg.CLIEnabled {
		if !cfg.CLIDetected[cli] {
			delete(cfg.CLIEnabled, cli)
		}
	}
	// If cliEnabled is empty after sanitization, auto-enable all detected CLIs
	if len(cfg.CLIEnabled) == 0 {
		cfg.CLIEnabled = make(map[string]bool, len(cfg.CLIDetected))
		for cli, installed := range cfg.CLIDetected {
			if installed {
				cfg.CLIEnabled[cli] = true
			}
		}
	}

	// add-local-delegation: the delegation manager and its local entry. Only
	// built here; Start() starts them and Stop() stops them.
	b.wireDelegation()
	b.wireQuotaResume()

	return b, nil
}

func (b *Bridge) Start() error {
	// add-local-delegation: the local side first. The session output callback
	// goes up now, before anything else, so a round that the local entry
	// takes while the bridge is still waiting for the control plane reaches
	// the delegation manager (no cloud session exists before connect()).
	// See dispatchSessionOutput: a local-only session is handed to the
	// manager there and never forwarded.
	b.sessions.SetOutputCallback(b.dispatchSessionOutput)
	b.startDelegation()
	b.quotaResume.Start()

	// 5e.1: no token leaves this process until the control plane proves its
	// identity. Official builds retry with backoff instead of crash-looping.
	if err := b.waitServerProof(); err != nil {
		b.stopDelegation()
		return err
	}

	// Start permission server
	if err := b.permServer.Start(); err != nil {
		b.logWarn("[%s] Could not start permission server: %v", logger.ModPermission, err)
	}

	// Sync rules from API on startup
	go b.syncRulesFromAPI()
	go b.syncOrgScannerRulesFromAPI()
	go b.syncCommandAlertRulesFromAPI()

	// Set up permission request forwarding with rules engine
	b.permHandler.OnRequest(b.handlePermissionRequest)

	// Set up session output forwarding
	// NOTE: outputCallback is called from ACP's readMessages goroutine.
	// All sendMessage calls are dispatched asynchronously to avoid deadlock
	// between logger mutex and bridge mutex across goroutines — and through
	// dispatchSessionOutput, strictly in per-session wire order (see the
	// sessionDisp field comment). The callback itself was already set at the
	// top of Start(), before the delegation side started.
	// Session removal (all six delete paths) drops the G18 status tracker.
	b.sessions.SetRemovedCallback(func(id string) {
		b.removeStatusTracker(id)
		b.specTracker().forget(id)
		b.forgetSessionTitleReport(id)
	})
	b.sessions.SetEnvResolver(func(id string) map[string]string { return b.profileStore().resolve(id) })
	// engine-explicit-auth: creation-time claude credential verdict →
	// auth_required pre-warning.
	b.sessions.SetCredentialHealthCallback(b.handleCredentialHealth)
	// A flaky first dial (or its ws-challenge fetch) must not kill the
	// daemon: a bridge that exits on a transient outage at startup stays
	// down until a human restarts it. readLoop's conn==nil branch owns
	// reconnection with the full backoff/budget/slow-retry machinery, and
	// every goroutine started below is nil-conn safe; the capability
	// report is re-sent by the reconnect path once the socket comes up.
	if err := b.connect(); err != nil {
		b.logWarn("[%s] Initial connection failed: %v (reconnect loop takes over)", logger.ModBridge, err)
	}

	// Registration handshake: report what this bridge holds right after
	// the first connection; the reconnect path in readLoop re-sends it.
	go b.sendCapabilityReport()

	// Clean up stale worktrees from previous sessions
	if b.worktreeManager != nil {
		cleaned, err := b.worktreeManager.CleanupStaleWorktrees(nil)
		if err != nil {
			b.logWarn("[%s] Failed to clean stale worktrees: %v", logger.ModWorkflow, err)
		} else if len(cleaned) > 0 {
			b.logInfo("[%s] Cleaned %d stale worktrees: %v", logger.ModWorkflow, len(cleaned), cleaned)
		}
	}

	// Note: machine:online message is sent by the server (room.ts) when bridge connects
	// No need to send it here to avoid duplicate notifications

	// Provision ACP agent wrappers in the background (best-effort): once
	// installed, session spawns use the local entry with zero network/npx.
	// Failures log WARN and sessions fall back to the pinned-npx path.
	go agents.ProvisionAll()

	b.logInfo("[%s] Starting goroutines...", logger.ModBridge)

	// Start message worker for ordered processing
	b.logInfo("[%s] Launching messageWorker goroutine...", logger.ModBridge)
	go b.messageWorker()

	// Start message handler
	b.logInfo("[%s] Launching readLoop goroutine...", logger.ModBridge)
	go b.readLoop()

	// Start heartbeat
	b.logInfo("[%s] Launching heartbeat goroutine...", logger.ModBridge)
	go b.heartbeat()

	// Start keep-alive data frame loop
	b.logInfo("[%s] Launching keepAliveLoop goroutine...", logger.ModBridge)
	go b.keepAliveLoop()

	// Hosting channels: one empty GET per tick unless the user clicked
	// deploy or preview on a session page. Nothing here runs on any other
	// trigger, so no source leaves the machine unasked.
	b.logInfo("[%s] Launching hostingPollLoop goroutine...", logger.ModBridge)
	go b.hostingPollLoop()

	b.logInfo("[%s] All goroutines started, entering main loop", logger.ModBridge)

	// Wait for shutdown
	<-b.done
	b.logInfo("[%s] Shutdown signal received, stopping...", logger.ModBridge)
	return nil
}

func (b *Bridge) Stop() {
	// add-local-delegation: the local side goes first. The manager ends the
	// round it is running and waits for its record (up to StopWait), so a
	// delegation command that is waiting gets the result of that round; the
	// entry stops once no command can be waiting.
	b.stopDelegation()

	// Stop keep-alive loop
	b.stopKeepAlive()

	// Flush remaining batched messages before shutdown
	b.batchMu.Lock()
	if b.batchTimer != nil {
		// If Stop() returns true the callback will never fire, so the
		// flushBatches goroutine that owns the pending batchWait.Done() is
		// gone — release it here or Wait() below blocks forever. Exposed by
		// a test that shuts down within batchFlushInterval of the last
		// batched chunk (question sessions wait for an answer, so no
		// terminal report ever drains the batch).
		if b.batchTimer.Stop() {
			b.batchWait.Done()
		}
		b.doFlushLocked()
		b.batchTimer = nil
	}
	b.batchMu.Unlock()
	b.batchWait.Wait()

	close(b.done)
	b.sessions.StopAll()
	b.permServer.Stop()
	b.connMu.Lock()
	if b.conn != nil {
		b.conn.Close()
	}
	b.connMu.Unlock()

	// Close I/O logger to flush remaining entries
	if b.ioLogger != nil {
		b.ioLogger.Close()
	}

	// Finalize the golden uplink sequence, if recording was on.
	b.closeGolden()
}

// EnableReplayRecording mirrors every ACP session's raw wire frames to
// <dir>/<sessionID>.jsonl for the replay test suite (G17), and every uplink
// message (WS + HTTP callbacks) to <dir>/uplink.golden.jsonl. Creating the
// directory up front makes a bad path fail immediately at startup instead
// of at the first recorded session.
func (b *Bridge) EnableReplayRecording(dir string) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("replay recording dir: %w", err)
	}
	b.sessions.SetReplayDir(dir)

	golden, err := replay.NewGoldenRecorder(
		filepath.Join(dir, "uplink.golden.jsonl"),
		replay.Header{
			CLIType:        "bridge",
			AdapterVersion: updater.Version,
			Recipe:         os.Getenv("OA_REPLAY_RECIPE"),
		},
	)
	if err != nil {
		return err
	}
	b.goldenMu.Lock()
	b.golden = golden
	b.goldenMu.Unlock()
	return nil
}

// recordGolden mirrors one uplink message to the golden sequence. Records
// the PLAINTEXT message — the golden contract is what the bridge decided to
// say, not the E2EE envelope shape. Nil recorder: no-op.
func (b *Bridge) recordGolden(typ string, payload any) {
	b.goldenMu.Lock()
	g := b.golden
	b.goldenMu.Unlock()
	if g == nil {
		return
	}
	if err := g.Event(replay.ChannelWS, typ, payload); err != nil {
		logger.Warn("replay golden recording stopped: %v", err)
		b.goldenMu.Lock()
		b.golden = nil
		b.goldenMu.Unlock()
	}
}

// closeGolden finalizes the golden sequence file.
func (b *Bridge) closeGolden() {
	b.goldenMu.Lock()
	g := b.golden
	b.golden = nil
	b.goldenMu.Unlock()
	if g != nil {
		if err := g.Close(); err != nil {
			logger.Warn("replay golden close: %v", err)
		}
	}
}

// serverProofBackoff is the retry schedule while an official build cannot
// verify its server; the last value repeats.
var serverProofBackoff = []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second, time.Minute, 5 * time.Minute}

// waitServerProof blocks until the server identity check passes (or is
// tolerated by policy), or the bridge is stopped.
func (b *Bridge) waitServerProof() error {
	for attempt := 0; ; attempt++ {
		err := serverproof.Ensure(b.config.ServerURL, func(f string, a ...interface{}) {
			b.logWarn("[%s] "+f, append([]interface{}{logger.ModBridge}, a...)...)
		})
		if err == nil {
			return nil
		}
		d := serverProofBackoff[min(attempt, len(serverProofBackoff)-1)]
		b.logWarn("[%s] Refusing to send credentials: %v (retrying in %s)", logger.ModBridge, err, d)
		select {
		case <-b.done:
			return nil
		case <-time.After(d):
		}
	}
}

const responseBodyLogLimit = 200

func truncateResponseBody(body []byte) string {
	if len(body) <= responseBodyLogLimit {
		return string(body)
	}
	return string(body[:responseBodyLogLimit]) + "..."
}

func readResponseBodySnippet(body io.Reader) string {
	if body == nil {
		return ""
	}
	data, _ := io.ReadAll(io.LimitReader(body, responseBodyLogLimit+1))
	return truncateResponseBody(data)
}

func dialFailureDetail(resp *http.Response, err error) string {
	if resp == nil {
		return err.Error()
	}
	body := ""
	if resp.Body != nil {
		body = readResponseBodySnippet(resp.Body)
		_ = resp.Body.Close()
	}
	return fmt.Sprintf("%v (status=%d, body=%q)", err, resp.StatusCode, body)
}

type dialFailureError struct {
	detail string
	err    error
}

func (e *dialFailureError) Error() string { return e.detail }
func (e *dialFailureError) Unwrap() error { return e.err }

func (b *Bridge) connect() error {
	// 5e.1: cached after the first success; on a reconnect to an unverified
	// server this refuses before the token goes into the upgrade URL.
	if err := serverproof.Ensure(b.config.ServerURL, nil); err != nil {
		return err
	}
	// A new socket means the API re-pushes profiles; forget stale plaintext.
	b.profileStore().dropCache()
	u, err := url.Parse(b.config.ServerURL)
	if err != nil {
		return err
	}

	// Add connection parameters
	q := u.Query()
	q.Set("type", "bridge")
	q.Set("machineId", b.config.MachineID)
	q.Set("token", b.config.MachineToken)
	q.Set("instanceId", b.instanceID)
	// Telemetry only (5b.5): version + own binary digest; never gates anything.
	addTelemetryParams(q, updater.Version, selfSHA256())
	// Report CLI capabilities so the server knows which agents are available
	if len(b.config.CLIEnabled) > 0 {
		cliNames := make([]string, 0, len(b.config.CLIEnabled))
		for cli, enabled := range b.config.CLIEnabled {
			if enabled {
				cliNames = append(cliNames, cli)
			}
		}
		if len(cliNames) > 0 {
			q.Set("cliEnabled", strings.Join(cliNames, ","))
		}
	}
	// Report auto-detected installed CLIs
	if len(b.config.CLIDetected) > 0 {
		detected := make([]string, 0, len(b.config.CLIDetected))
		for cli, installed := range b.config.CLIDetected {
			if installed {
				detected = append(detected, cli)
			}
		}
		if len(detected) > 0 {
			q.Set("cliDetected", strings.Join(detected, ","))
		}
	}
	u.RawQuery = q.Encode()
	u.Path = fmt.Sprintf("/ws/%s", b.config.UserID)

	// Device-key challenge (4b.2): machines with a bound public key must sign
	// a server-issued one-time nonce on every upgrade. No stored private key
	// or a null nonce = pre-4b posture, connect unsigned (the server's gray
	// path); a signature failure is fatal to this attempt by construction.
	dialHeader := http.Header{}
	if b.config.MachinePrivateKey != "" {
		priv, keyErr := machinekey.ParsePrivate(b.config.MachinePrivateKey)
		if keyErr != nil {
			return fmt.Errorf("machine key: %v", keyErr)
		}
		nonce, chErr := b.apiClient.GetWSChallenge()
		if chErr != nil {
			return fmt.Errorf("ws challenge: %v", chErr)
		}
		if nonce != "" {
			dialHeader.Set("X-Machine-Nonce", nonce)
			dialHeader.Set("X-Machine-Signature", machinekey.Sign(priv, nonce, b.config.MachineID, b.instanceID))
		}
	}

	b.logInfo("[%s] Connecting to %s", logger.ModBridge, u.String())

	conn, resp, err := websocket.DefaultDialer.Dial(u.String(), dialHeader)
	if err != nil {
		detail := dialFailureDetail(resp, err)
		b.logDebug("[%s] Could not connect to server: %s", logger.ModBridge, detail)
		if resp != nil {
			return &dialFailureError{detail: detail, err: err}
		}
		return err
	}

	// A path that goes silently dead (NAT/edge drop, no FIN) never errors on
	// our 30s pings — writes just queue — so ReadMessage blocked until TCP
	// gave up, and anything sent meanwhile was lost. Any inbound frame (the
	// edge answers our ping with a pong) pushes the deadline out.
	armReadDeadline(conn, wsReadTimeout)

	b.connMu.Lock()
	b.conn = conn
	b.connMu.Unlock()

	// Reset heartbeat failure counter on new connection
	b.heartbeatFailures.Store(0)

	b.logInfo("[%s] Connected to server successfully", logger.ModBridge)
	return nil
}

// armReadDeadline makes silence on conn fatal: ReadMessage fails once d passes
// with no inbound frame, and a pong (the edge's answer to our ping) counts.
func armReadDeadline(conn *websocket.Conn, d time.Duration) {
	conn.SetReadDeadline(time.Now().Add(d))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(d))
		return nil
	})
}

// wsReadTimeout bounds silence on the WebSocket: four missed 30s pings.
const wsReadTimeout = 120 * time.Second

func (b *Bridge) readLoop() {
	for {
		select {
		case <-b.done:
			return
		default:
		}

		// If not connected, try to connect with exponential backoff
		if b.conn == nil {
			if b.reconnectStrategy.HasExhaustedBudget() {
				// Known issue #22: returning here made the process a zombie —
				// Start() still blocks on <-b.done, so the bridge stayed alive
				// with no WS, no heartbeats, and no exit, holding sessions,
				// worktrees, and the machine slot. Instead, fall back to a slow
				// keep-alive cadence (NextDelay returns 0 once the budget is
				// spent, so the sleep below is the only pacing).
				if b.enterSlowRetry() {
					b.logError("[%s] Reconnect time budget exhausted (%v), entering slow retry (one attempt every %v)",
						logger.ModBridge, b.reconnectStrategy.TimeBudget(), slowRetryInterval)
					b.stateManager.SetState(StateFailed, "time_budget_exhausted")
					b.reconnectCallback.Notify(reconnect.Event{
						Type:      reconnect.EventMaxRetry,
						Attempts:  b.reconnectStrategy.Attempts(),
						Timestamp: time.Now(),
						Layer:     "websocket",
					})
				}
				select {
				case <-b.done:
					return
				case <-time.After(slowRetryInterval):
				}
			}

			delay := b.reconnectStrategy.NextDelay()
			if delay > 0 {
				b.logInfo("[%s] Waiting %v before reconnection attempt %d",
					logger.ModBridge, delay, b.reconnectStrategy.Attempts())
				time.Sleep(delay)
			}

			b.stateManager.SetState(StateConnecting, "reconnect_attempt")
			b.reconnectCallback.Notify(reconnect.Event{
				Type:      reconnect.EventStarted,
				Attempts:  b.reconnectStrategy.Attempts(),
				Timestamp: time.Now(),
				Layer:     "websocket",
			})

			startTime := time.Now()
			if err := b.connect(); err != nil {
				elapsed := time.Since(startTime)
				b.logWarn("[%s] Connection failed (attempt %d): %v",
					logger.ModBridge, b.reconnectStrategy.Attempts(), err)
				b.reconnectMetrics.RecordAttempt(false, elapsed)
				b.reconnectCallback.Notify(reconnect.Event{
					Type:      reconnect.EventFailed,
					Attempts:  b.reconnectStrategy.Attempts(),
					Error:     err,
					Timestamp: time.Now(),
					Layer:     "websocket",
				})
				continue
			}

			// Connection successful
			elapsed := time.Since(startTime)
			b.reconnectMetrics.RecordAttempt(true, elapsed)
			b.reconnectStrategy.Reset()
			b.exitSlowRetry() // a later exhaustion must re-announce (fresh budget)
			b.stateManager.SetState(StateConnected, "connection_established")
			b.flushOffline() // Send buffered messages from offline period
			b.notifyStaleSessionsStopped()
			go b.resendPendingPermissions("")
			go b.sendSessionRestore() // Push historical sessions to frontend
			// Re-send the capability report: the probe conclusion may have
			// changed while disconnected (e.g. API moved, token rotated).
			go b.sendCapabilityReport()
			go b.sendAllSessionStatus()
			b.reconnectCallback.Notify(reconnect.Event{
				Type:      reconnect.EventSuccess,
				Attempts:  b.reconnectStrategy.Attempts(),
				Timestamp: time.Now(),
				Layer:     "websocket",
			})

			// Note: machine:online message is sent by the server (room.ts) when bridge reconnects
			b.logInfo("[%s] Connected successfully", logger.ModBridge)
		}

		b.logDebug("[%s] Waiting for message on WebSocket...", logger.ModBridge)
		_, data, err := b.conn.ReadMessage()
		if err == nil {
			b.conflictCount = 0
			// b.conn may have been nil'd by a failed write since ReadMessage returned.
			b.connMu.Lock()
			if b.conn != nil {
				b.conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
			}
			b.connMu.Unlock()
		}
		if err != nil {
			closeCode := b.extractCloseCode(err)
			if closeCode == closeCodeAnotherInstance {
				if b.onInstanceConflict() {
					return
				}
				continue
			}
			if b.isPermanentCloseCode(closeCode) {
				b.logInfo("[%s] WebSocket closed with permanent code %d: %v", logger.ModBridge, closeCode, err)
				b.stateManager.SetState(StateFailed, fmt.Sprintf("permanent_close_%d", closeCode))
				b.reconnectCallback.Notify(reconnect.Event{
					Type:      reconnect.EventAborted,
					Attempts:  b.reconnectStrategy.Attempts(),
					Error:     err,
					Timestamp: time.Now(),
					Layer:     "websocket",
					Extra:     map[string]interface{}{"closeCode": closeCode},
				})
				return
			}
			if closeCode > 0 && !isTemporaryCloseCode(closeCode) {
				b.logInfo("[%s] WebSocket closed with unknown code %d, attempts=%d: %v",
					logger.ModBridge, closeCode, b.reconnectStrategy.Attempts(), err)
			} else {
				lastSend := atomic.LoadInt64(&b.lastSendTime)
				lastActivity := "never"
				if lastSend > 0 {
					lastActivity = fmt.Sprintf("%v ago", time.Since(time.UnixMilli(lastSend)).Round(time.Second))
				}
				b.logInfo("[%s] WebSocket read error (closeCode=%d, lastActivity=%s, attempts=%d): %v",
					logger.ModBridge, closeCode, lastActivity, b.reconnectStrategy.Attempts(), err)
			}
			// reconnect() owns the disconnected-state transition (resetting the
			// budget and announcing StateReconnecting) — a pre-set disconnected
			// state here used to flash the wrong status to observers.
			b.reconnect()
			continue
		}

		var msg Message
		if err := json.Unmarshal(data, &msg); err != nil {
			if bytes.Contains(data, []byte("\"delegation:local_config\"")) {
				b.logDebug("[%s] Received raw data: length=%d, data=[local config redacted]", logger.ModBridge, len(data))
			} else {
				b.logDebug("[%s] Received raw data: length=%d, data=%s", logger.ModBridge, len(data), logger.Truncate(string(data), logger.MaxPayload))
			}
			b.logDebug("[%s] Failed to parse message: %v", logger.ModBridge, err)
			continue
		}

		if msg.Type == "delegation:local_config" {
			b.logDebug("[%s] Received raw data: length=%d, data=[local config redacted]", logger.ModBridge, len(data))
		} else {
			b.logDebug("[%s] Received raw data: length=%d, data=%s", logger.ModBridge, len(data), logger.Truncate(string(data), logger.MaxPayload))
		}
		b.logDebug("[%s] Parsed message: type=%s", logger.ModBridge, msg.Type)

		// Queue message for ordered processing without blocking readLoop.
		// Non-blocking send: if queue is full, drain oldest and enqueue new.
		select {
		case b.messageQueue <- msg:
			b.logDebug("[%s] Message queued successfully: type=%s", logger.ModBridge, msg.Type)
		case <-b.done:
			return
		default:
			// Queue full — drain one stale message then enqueue the new one (non-blocking)
			select {
			case stale := <-b.messageQueue:
				b.logWarn("[%s] Message queue full, dropping stale message: type=%s", logger.ModBridge, stale.Type)
			default:
			}
			select {
			case b.messageQueue <- msg:
				b.logDebug("[%s] Message queued after drain: type=%s", logger.ModBridge, msg.Type)
			case <-b.done:
				return
			default:
				b.logWarn("[%s] Message dropped (queue full): type=%s", logger.ModBridge, msg.Type)
			}
		}
	}
}

// messageWorker processes messages from the queue sequentially
// This ensures ordered processing while not blocking the readLoop
func (b *Bridge) messageWorker() {
	defer func() {
		if r := recover(); r != nil {
			b.logError("[%s] messageWorker panic: %v, restarting...", logger.ModBridge, r)
			// Restart worker after panic
			time.Sleep(time.Second)
			go b.messageWorker()
		}
	}()

	b.logInfo("[%s] messageWorker started and ready to process messages", logger.ModBridge)

	for {
		select {
		case <-b.done:
			b.logInfo("[%s] messageWorker stopped due to shutdown", logger.ModBridge)
			return
		case msg := <-b.messageQueue:
			queueLen := len(b.messageQueue)
			b.logDebug("[%s] messageWorker dequeued: type=%s (queue remaining: %d)", logger.ModBridge, msg.Type, queueLen)
			b.handleMessage(msg)
		}
	}
}

// dispatchSessionOutput hands a protocol message to the session's ordered
// worker. The adapter's read loop calls this synchronously, so it must never
// block on bridge mutexes (deadlock class the old `go forward` existed to
// avoid): enqueue is non-blocking, and an overflowing queue falls back to a
// bare goroutine — order is only best-effort for a session producing 256+
// unprocessed messages, which is already pathological.
func (b *Bridge) dispatchSessionOutput(sessionID string, msg protocol.Message) {
	// add-local-delegation 5.5: the outlet of a local-only session is the
	// delegation manager alone. This is the first stop of every session
	// message, so nothing behind it — the task watchdog, the dispatcher
	// workers, the status tracker, the content scanner, the uplink — ever
	// sees what a delegated session reports.
	if b.handToDelegation(sessionID, msg) {
		return
	}

	b.sessionDispMu.Lock()
	ch, ok := b.sessionDisp[sessionID]
	if !ok {
		ch = make(chan protocol.Message, 256)
		b.sessionDisp[sessionID] = ch
		go b.sessionOutputWorker(sessionID, ch)
	}
	b.sessionDispMu.Unlock()

	select {
	case ch <- msg:
	default:
		go b.forwardSessionOutput(sessionID, msg)
	}
}

// sessionOutputWorker processes one session's protocol messages in wire
// order and retires once the session itself is gone.
func (b *Bridge) sessionOutputWorker(sessionID string, ch chan protocol.Message) {
	for {
		for {
			select {
			case msg := <-ch:
				b.forwardSessionOutput(sessionID, msg)
				continue
			default:
			}
			break
		}
		if b.sessions.Get(sessionID) == nil {
			// Session gone: claim the queue, drain stragglers, retire.
			b.sessionDispMu.Lock()
			delete(b.sessionDisp, sessionID)
			b.sessionDispMu.Unlock()
			for {
				select {
				case msg := <-ch:
					b.forwardSessionOutput(sessionID, msg)
					continue
				default:
				}
				return
			}
		}
		select {
		case msg := <-ch:
			b.forwardSessionOutput(sessionID, msg)
		case <-b.done:
			return
		case <-time.After(5 * time.Second):
			// idle tick: loop to re-check the session's existence
		}
	}
}

// forwardSessionOutput forwards protocol messages from CLI to WebSocket
func (b *Bridge) forwardSessionOutput(sessionID string, msg protocol.Message) {
	// Record metrics
	metrics.RecordMessage(sessionID)

	b.logDebug("[%s] Forwarding: session=%s, type=%s", logger.ModBridge, sessionID, msg.Type)

	// Get session to check protocol — early return if session no longer exists
	sess := b.sessions.Get(sessionID)
	if sess == nil {
		b.logWarn("[%s] Session %s not found in forwardSessionOutput, dropping message type=%s", logger.ModSession, sessionID, msg.Type)
		return
	}
	protocolName := sess.GetProtocolName()

	// add-local-delegation 5.5: the same outlet for a message that reaches
	// this function without going through dispatchSessionOutput. The session
	// is in hand here, so its own mark decides — before the status tracker
	// and the content scanner.
	if sess.IsLocalOnly() {
		if b.delegation != nil {
			b.delegation.HandleSessionMessage(sessionID, msg)
		}
		return
	}

	// G18: derive agent status from the message stream before any forwarding
	// — both protocols funnel through here, so one tracker covers PTY and ACP.
	b.observeSessionStatus(sessionID, protocolName, msg)

	// Security scan output content
	if contentStr, ok := msg.Content.(string); ok {
		if alerts := b.scanner.Scan(contentStr); len(alerts) > 0 {
			for _, a := range alerts {
				b.sendMessage(Message{
					Type: "security:alert",
					Payload: map[string]interface{}{
						"sessionId":   sessionID,
						"machineId":   b.config.MachineID,
						"category":    a.Category,
						"level":       a.Level,
						"ruleId":      a.RuleID,
						"title":       a.Title,
						"description": a.Description,
						"match":       a.Match,
					},
					Timestamp: time.Now().UnixMilli(),
				})
			}
			b.logInfo("[%s] %d alert(s) in session %s", logger.ModScanner, len(alerts), sessionID)
		}
	}

	switch msg.Type {
	case protocol.MessageTypeContent:
		// ACP user_message_chunk echo: the agent replaying back what the user
		// just typed. The web client already renders the input locally and
		// cross-client sync goes through the DO's session:send broadcast, so
		// forwarding this as chat:response only duplicates the user's message
		// as an assistant bubble — and gets persisted as an assistant history
		// row. Skip the chat path; the workflow task-output forwarding below
		// is unaffected.
		if !isUserEcho(msg) {
			if contentStr, ok := msg.Content.(string); ok {
				b.batchContent(sessionID, protocolName, contentStr, protocol.MessageTypeContent)
			}
		}

	case protocol.MessageTypeThought:
		if contentStr, ok := msg.Content.(string); ok {
			b.batchContent(sessionID, protocolName, contentStr, protocol.MessageTypeThought)
		}

	case protocol.MessageTypeToolCall:
		metrics.RecordToolCall(sessionID, fmt.Sprintf("%v", msg.Content))

		if toolName, inputKey, ok := loopCallKey(msg.Content); ok {
			if _, exists := b.loopDetectors[sessionID]; !exists {
				b.loopDetectors[sessionID] = loopdetect.New(30, 5, 10)
			}
			if result := b.loopDetectors[sessionID].Record(toolName, inputKey); result.Level > loopdetect.None {
				b.logWarn("[%s] Loop detection [%s]: %s", logger.ModSession, sessionID, result.Message)
				b.sendMessage(Message{
					Type: "session:output",
					Payload: map[string]interface{}{
						"sessionId":  sessionID,
						"outputType": "stderr",
						"content":    fmt.Sprintf("⚠ %s", result.Message),
					},
					Timestamp: time.Now().UnixMilli(),
				})
			}
		}

		b.sendMessage(Message{
			Type: "tool:call",
			Payload: map[string]interface{}{
				"sessionId": sessionID,
				"machineId": b.config.MachineID,
				"toolCall":  msg.Content,
				"protocol":  protocolName,
			},
			Timestamp: time.Now().UnixMilli(),
		})

	case protocol.MessageTypePermission:
		permReq := msg.Content.(protocol.PermissionRequest)

		permIDStr := fmt.Sprintf("%v", permReq.ID)
		b.permSessionMu.Lock()
		b.permSessionMap[permIDStr] = sessionID
		b.permOptionsMap[permIDStr] = permReq.Options
		reqMsg := Message{
			Type: "permission:request",
			Payload: map[string]interface{}{
				"sessionId":   sessionID,
				"machineId":   b.config.MachineID,
				"id":          permReq.ID,
				"toolName":    permReq.ToolName,
				"toolInput":   permReq.ToolInput,
				"description": permReq.Description,
				"risk":        permReq.Risk,
				"options":     permReq.Options,
				"protocol":    protocolName,
			},
			Timestamp: time.Now().UnixMilli(),
		}
		if len(permReq.Diffs) > 0 {
			reqMsg.Payload.(map[string]interface{})["diffs"] = permReq.Diffs
		}
		if b.permPending == nil {
			b.permPending = make(map[string]Message)
		}
		b.permPending[pendingPermKey(sessionID, permIDStr)] = reqMsg
		b.permSessionMu.Unlock()

		b.logInfo("[%s] Permission request %s sent for session %s", logger.ModPermission, permIDStr, sessionID)
		b.sendMessage(reqMsg)

	case protocol.MessageTypeStatus:
		// Real AgentStatus transitions (typed content) already went through
		// the tracker at the top of forwardSessionOutput. What is left here
		// is the label class ("commands_update"/"mode_update"/...): a plain
		// string that must never occupy the status field — old builds of the
		// web mapped unknown strings to idle and reset the UI mid-turn.
		if label, isLabel := statusLabel(msg); isLabel {
			b.sendStatusLabel(sessionID, protocolName, label)
			if label == "mode_update" || label == "config_update" {
				b.reportEngineMode(sessionID, msg)
			}
		}

		// A CLI that finishes by itself only reports status=idle with an
		// exit_code meta (protocol/pty.go wait goroutine). Without stopping
		// the session here, the manager's exit callback never fires, so a
		// workflow task's result is never reported and the orchestrator
		// waits until stuck recovery. Stopping is a no-op if the session is
		// already gone.
		if rawCode, hasCode := msg.Meta["exit_code"]; hasCode {
			code, valid := rawCode.(int)
			if !valid {
				if f, isFloat := rawCode.(float64); isFloat {
					code, valid = int(f), true
				}
			}
			if valid {
				sid := sessionID
				exitCode := code
				go func() {
					if err := b.sessions.StopWithExitCode(sid, exitCode); err != nil {
						b.logWarn("[%s] Failed to stop exited session %s: %v", logger.ModSession, sid, err)
					}
				}()
			}
		}

	case protocol.MessageTypeUsage:
		usage, ok := msg.Content.(protocol.UsageStats)
		if !ok {
			b.logError("[%s] Invalid usage stats type", logger.ModSession)
			return
		}

		metrics.RecordTokenUsage(sessionID, int64(usage.InputTokens), int64(usage.OutputTokens), int64(usage.CacheCreation), int64(usage.CacheRead))

		b.sendMessage(Message{
			Type: "session:usage",
			Payload: map[string]interface{}{
				"sessionId": sessionID,
				"machineId": b.config.MachineID,
				"usage": map[string]interface{}{
					"inputTokens":   usage.InputTokens,
					"outputTokens":  usage.OutputTokens,
					"cacheCreation": usage.CacheCreation,
					"cacheRead":     usage.CacheRead,
					"contextSize":   usage.ContextSize,
					"contextUsed":   usage.ContextUsed,
					"contextWindow": usage.ContextWindow,
				},
				"protocol": protocolName,
			},
			Timestamp: time.Now().UnixMilli(),
		})

	case protocol.MessageTypePlan:
		b.sendMessage(Message{
			Type: "agent:plan",
			Payload: map[string]interface{}{
				"sessionId": sessionID,
				"machineId": b.config.MachineID,
				"entries":   msg.Content,
				"protocol":  protocolName,
			},
			Timestamp: time.Now().UnixMilli(),
		})

	case protocol.MessageTypeError:
		metrics.RecordError(sessionID, "protocol")

		// The idle watchdog gave up on the turn: the engine no longer waits on
		// any approval, so re-emitting them after a reconnect would only show
		// zombie approvals.
		if code, _ := msg.Meta["code"].(string); code == "TURN_IDLE_TIMEOUT" {
			b.forgetSessionPermissions(sessionID)
		}

		// Only trigger fallback if the session's protocol is actually disconnected.
		// Non-fatal errors (e.g. ENOSPC inotify warnings in stderr) should NOT
		// trigger a fallback because the CLI is still running and usable.
		protocolAlive := sess.Protocol != nil && sess.Protocol.IsConnected()
		effectiveFallbacks := b.config.GetEffectiveFallbacks()

		if !protocolAlive && len(effectiveFallbacks) > 0 {
			// Count fallback depth by counting "-fb" suffixes in session ID
			fallbackDepth := strings.Count(sessionID, "-fb")
			const maxFallbackDepth = 2

			fallback := b.sessions.GetFallbackCLI(sess.CLIType, toFallbackConfigs(effectiveFallbacks))
			if fallback != "" && fallbackDepth < maxFallbackDepth {
				b.logInfo("[%s] Session %s disconnected, attempting fallback from %s to %s (depth: %d/%d)", logger.ModSession, sessionID, sess.CLIType, fallback, fallbackDepth, maxFallbackDepth)
				b.sendMessage(Message{
					Type: "session:output",
					Payload: map[string]interface{}{
						"sessionId":  sessionID,
						"machineId":  b.config.MachineID,
						"outputType": "stderr",
						"content":    fmt.Sprintf("[fallback] %s failed, switching to %s", sess.CLIType, fallback),
					},
					Timestamp: time.Now().UnixMilli(),
				})
				_ = b.sessions.Stop(sessionID)
				_, _ = b.sessions.CreateWithIDAndSize(fallback, sess.WorkDir, sessionID+"-fb", 120, 30, sess.PermissionMode)
				return
			} else if fallbackDepth >= maxFallbackDepth {
				b.logWarn("[%s] Max fallback depth (%d) reached for session %s, stopping fallback chain", logger.ModSession, maxFallbackDepth, sessionID)
			}
		} else if protocolAlive {
			b.logInfo("[%s] Non-fatal error on session %s, skipping fallback (protocol still connected)", logger.ModSession, sessionID)
		}

		errorPayload := map[string]interface{}{
			"sessionId": sessionID,
			"machineId": b.config.MachineID,
			"error":     msg.Content,
			"protocol":  protocolName,
		}
		// Adapter-tagged kind (e.g. "diagnostic" on watchdog/refusal
		// messages) rides along so the web client can tier it without
		// sniffing the error text.
		if kind, ok := msg.Meta["kind"].(string); ok {
			errorPayload["kind"] = kind
		}
		// engine-explicit-auth (D2): an OAuth-failure hit stamps a structured
		// code the web renders fix guidance from; a miss forwards the error
		// verbatim with no code — never worse than the status quo.
		if code := authErrorCodeOf(msg); code != "" {
			errorPayload["code"] = code
		} else if hit, ok := quota.Classify(fmt.Sprint(msg.Content), time.Now(), time.Local); ok {
			// ADR 0008 §5: the web shows when the quota resets and offers to
			// continue then.
			errorPayload["code"] = quota.Code
			errorPayload["resetAt"] = hit.ResetAt.UnixMilli()
			b.quotaResume.Hit(sessionID, hit.ResetAt)
		}
		b.sendMessage(Message{
			Type:      "session:error",
			Payload:   errorPayload,
			Timestamp: time.Now().UnixMilli(),
		})

	default:
		if protocolName == "pty" {
			b.sendMessage(Message{
				Type: "session:output",
				Payload: map[string]interface{}{
					"sessionId":  sessionID,
					"machineId":  b.config.MachineID,
					"outputType": "stdout",
					"content":    msg.Content,
					"protocol":   protocolName,
				},
				Timestamp: time.Now().UnixMilli(),
			})
		}
	}
}
func (b *Bridge) handleMessage(msg Message) {
	if msg.Type == "delegation:local_config" {
		// The write payload is a whole configuration file. Even though its
		// contract excludes credentials, its values belong on disk and in the
		// answer — never in a debug log line.
		b.logDebug("[%s] Received message type: %s, payload: [local config redacted]", logger.ModBridge, msg.Type)
	} else {
		b.logDebug("[%s] Received message type: %s, payload: %+v", logger.ModBridge, msg.Type, msg.Payload)
	}
	switch msg.Type {
	case "session:start":
		b.handleSessionStart(msg)
	case "session:resume":
		b.handleSessionResume(msg)
	case "session:send":
		b.quotaResume.UserSent(sessionIDOf(msg))
		if p, _ := msg.Payload.(map[string]interface{}); p != nil && p["interrupt"] == true {
			b.interruptWithPrompt(msg, b.handleSessionSend)
		} else {
			b.enqueuePrompt(msg, b.handleSessionSend)
		}
	case "session:queue_edit":
		b.handleQueueEdit(msg)
	case "session:quota_resume":
		b.handleQuotaResume(msg)
	case "session:stop":
		b.handleSessionStop(msg)
	case "session:spec_update":
		b.handleSessionSpecUpdate(msg)
	case "session:cancel":
		b.pausePromptLane(sessionIDOf(msg))
		b.handleSessionCancel(msg)
	case "session:resize":
		b.handleSessionResize(msg)
	case "session:changeDir":
		b.handleSessionChangeDir(msg)
	case "session:resume-with-context":
		b.handleResumeWithContext(msg)
	case "chat:send":
		b.enqueuePrompt(msg, b.handleChatSend)
	case "permission:response":
		b.handlePermissionResponse(msg)
	case "control:takeover":
		b.handleControlTakeover(msg)
	case "config:sync":
		b.handleConfigSync(msg)
	case "profile:sync":
		b.handleProfileSync(msg)
	case "rules:sync":
		b.handleRulesSync(msg)
	case "storage:sync":
		b.handleStorageSync(msg)
	case "machine:restart":
		b.handleMachineRestart(msg)
	case "handshake:mismatch":
		b.handleHandshakeMismatch(msg)
	case "prompts:sync":
		b.handlePromptsSync(msg)
	case "mcp:sync":
		b.handleMCPSync(msg)
	case "mcp:list":
		b.handleMCPList(msg)
	case "acp:query_status":
		b.handleACPQueryStatus(msg)
	case "scanner:toggle":
		b.handleScannerToggle(msg)
	case "scanner:rules:sync":
		b.handleScannerRulesSync(msg)
	case "machine:listDir":
		// Read-only filesystem probe with no ordering needs: never queue it
		// behind a slow handler, the web side gives up after 30s.
		go b.handleListDir(msg)
	case "delegation:command":
		// add-delegation-online-steering: an online-steering command relayed
		// by the server. Its own goroutine for the same reason as listDir —
		// init installs dependencies for minutes, and the read loop must
		// keep serving everything else meanwhile. The reply carries the
		// correlationId, so ordering with other traffic does not matter.
		go b.handleDelegationCommand(msg)
	case "delegation:probe_models":
		// add-delegation-engine-choice-and-machine-probe: the web's
		// delegation card asks this machine to run the model-list probe
		// where the platform lives (an intranet gateway the cloud cannot
		// reach). Own goroutine for the same reason as delegation:command.
		go b.handleDelegationProbeModels(msg)
	case "delegation:query":
		// ADR 0016: the web asks for the round stats, the commander spans
		// or the attention list, and this machine answers over the WS —
		// nothing is pushed on a timer anymore. Own goroutine for the same
		// reason as delegation:command: the spans read every commander
		// session record, and the read loop keeps serving everything else.
		go b.handleDelegationQuery(msg)
	case "delegation:local_config":
		// ADR 0019: the web reads or replaces the repository-local delegation
		// file through this online bridge. Own goroutine beside delegation:query:
		// the effective view can wait on the cloud card, and the reply carries a
		// correlationId, so ordering with other traffic does not matter.
		go b.handleDelegationLocalConfig(msg)
	default:
		b.logDebug("[%s] Unknown message type: %s", logger.ModBridge, msg.Type)
	}
}

// handleMachineRestart handles restart command from web
func (b *Bridge) handleMachineRestart(msg Message) {
	b.logInfo("[%s] Received restart command", logger.ModBridge)
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		b.logError("[%s] Invalid restart payload", logger.ModBridge)
		return
	}

	machineId, _ := payload["machineId"].(string)
	if machineId != b.config.MachineID {
		b.logDebug("[%s] Restart command not for this machine (got %s, expected %s)", logger.ModBridge, machineId, b.config.MachineID)
		return
	}

	b.logInfo("[%s] Restarting bridge...", logger.ModBridge)
	b.Stop()
	// Exit the process - the service manager or user will restart it
	os.Exit(0)
}

const maxListDirResults = 200

type dirEntry struct {
	Name       string `json:"name"`
	Accessible bool   `json:"accessible"`
}

func (b *Bridge) handleListDir(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		b.logError("[%s] handleListDir: invalid payload type", logger.ModBridge)
		return
	}

	requestID, _ := payload["requestId"].(string)
	path, _ := payload["path"].(string)

	// Resolve ~ to home directory
	if path == "" || path == "~" {
		home, err := os.UserHomeDir()
		if err != nil {
			b.sendListDirResult(requestID, "", nil, "", true)
			return
		}
		path = home
	}

	// Normalize path
	absPath, err := filepath.Abs(path)
	if err != nil {
		b.sendListDirResult(requestID, path, nil, "Invalid path", false)
		return
	}

	dirs, truncated, listErr := listDirectories(absPath)
	if listErr != nil {
		b.sendListDirResult(requestID, absPath, nil, listErr.Error(), false)
		return
	}

	b.sendListDirResult(requestID, absPath, dirs, "", truncated)
}

func listDirectories(path string) ([]dirEntry, bool, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		if os.IsPermission(err) {
			return nil, false, fmt.Errorf("Permission denied")
		}
		if os.IsNotExist(err) {
			return nil, false, fmt.Errorf("Directory not found")
		}
		return nil, false, err
	}

	// Collect candidate directories first
	type candidate struct {
		name string
	}
	var candidates []candidate
	for _, entry := range entries {
		// Exclude hidden directories before probing access and truncating.
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}

		// Skip symlinks
		info, err := os.Lstat(filepath.Join(path, entry.Name()))
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}

		candidates = append(candidates, candidate{name: entry.Name()})
	}

	// Check accessibility concurrently
	dirs := make([]dirEntry, len(candidates))
	var wg sync.WaitGroup
	for i, c := range candidates {
		wg.Add(1)
		go func(idx int, name string) {
			defer wg.Done()
			accessible := true
			f, err := os.Open(filepath.Join(path, name))
			if err != nil {
				accessible = false
			} else {
				f.Close()
			}
			dirs[idx] = dirEntry{Name: name, Accessible: accessible}
		}(i, c.name)
	}
	wg.Wait()

	// Sort by name
	sort.Slice(dirs, func(i, j int) bool {
		return dirs[i].Name < dirs[j].Name
	})

	truncated := false
	if len(dirs) > maxListDirResults {
		dirs = dirs[:maxListDirResults]
		truncated = true
	}

	return dirs, truncated, nil
}

func (b *Bridge) sendListDirResult(requestID, path string, dirs []dirEntry, errMsg string, truncated bool) {
	result := map[string]interface{}{
		"requestId": requestID,
		"path":      path,
		"dirs":      dirs,
	}
	if errMsg != "" {
		result["error"] = errMsg
	}
	if truncated {
		result["truncated"] = true
	}

	b.sendMessage(Message{
		Type:    "machine:listDirResult",
		Payload: result,
	})
}

// rejectMissingProject answers a session entry point that carried no project
// path. Falling back to "." (the bridge's launch directory) would put the
// agent in a directory the user never chose.
func (b *Bridge) rejectMissingProject(sessionID, source string) {
	b.logWarn("[%s] %s without a project path: rejecting", logger.ModSession, source)
	b.sendMessage(Message{
		Type: "session:error",
		Payload: map[string]interface{}{
			"sessionId": sessionID,
			"machineId": b.config.MachineID,
			"error":     "PROJECT_REQUIRED: a project path (workDir) is required",
			"code":      "PROJECT_REQUIRED",
		},
		Timestamp: time.Now().UnixMilli(),
	})
}

func (b *Bridge) handleSessionStart(msg Message) {
	b.logDebug("[%s] handleSessionStart called", logger.ModSession)
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		b.logError("[%s] handleSessionStart: invalid payload type", logger.ModSession)
		return
	}

	sessionID, _ := payload["sessionId"].(string)
	cliType, _ := payload["cliType"].(string)
	workDir, _ := payload["workDir"].(string)
	initialCommand, _ := payload["command"].(string)
	permissionMode, _ := payload["permissionMode"].(string)
	b.bindSessionProfile(sessionID, payload)

	// Get terminal size from payload
	cols := 120 // default
	rows := 30  // default
	if c, ok := payload["cols"].(float64); ok && c > 0 {
		cols = int(c)
	}
	if r, ok := payload["rows"].(float64); ok && r > 0 {
		rows = int(r)
	}

	b.logDebug("[%s] sessionID=%s, cliType=%s, workDir=%s, cols=%d, rows=%d, permissionMode=%s", logger.ModSession, sessionID, cliType, workDir, cols, rows, permissionMode)

	if cliType == "" {
		cliType = "claude" // default
	}
	if workDir == "" {
		b.rejectMissingProject(sessionID, "session:start")
		return
	}
	// Expand at the entry so the expanded path flows into session:started,
	// ReportSessionToAPI and the session store consistently (the manager's
	// CreateWithIDAndSize applies the same expansion as a choke point).
	workDir, err := session.ExpandTilde(workDir)
	if err != nil {
		b.logError("[%s] Cannot expand workDir %q: %v", logger.ModSession, workDir, err)
		return
	}

	// Isolated copy: run in a linked worktree on oa/session-<id> instead of
	// the user's own checkout (workspace-checkout D5).
	isolated, _ := payload["isolated"].(bool)
	if isolated {
		wtPath, ierr := b.prepareIsolatedWorkDir(sessionID, workDir)
		if ierr != nil {
			b.logError("[%s] Isolated copy failed: %v", logger.ModSession, ierr)
			b.sendSessionStartFailed(sessionID, ierr.Error())
			return
		}
		workDir = wtPath
	}

	sess, err := b.sessions.CreateWithIDAndSize(cliType, workDir, sessionID, cols, rows, permissionMode)
	if err != nil {
		b.logError("[%s] Failed to create session: %v", logger.ModSession, err)
		metrics.RecordError(sessionID, "session_create")
		b.sendMessage(Message{
			Type: "session:error",
			Payload: map[string]interface{}{
				// sessionId + code let the web map this to a translated
				// message (the raw error alone is unactionable for users).
				"sessionId": sessionID,
				"machineId": b.config.MachineID,
				"error":     err.Error(),
				"code":      "SESSION_START_FAILED",
			},
			Timestamp: time.Now().UnixMilli(),
		})
		return
	}

	// A start for an id the registry already holds is a reuse (page reload,
	// second tab): approvals the engine is still waiting on must reach the new
	// view just as they do on session:resume, or the turn hangs unanswered.
	go b.resendPendingPermissions(sess.ID)

	// Send session started notification
	b.sendMessage(Message{
		Type: "session:started",
		Payload: map[string]interface{}{
			"sessionId": sess.ID,
			"machineId": b.config.MachineID,
			"cliType":   cliType,
			"workDir":   workDir,
			"isolated":  isolated,
		},
		Timestamp: time.Now().UnixMilli(),
	})

	b.sendSessionStatus(sess, applyStateApplied, "")

	metrics.StartSession(sess.ID)

	protocolName := sess.Protocol.GetProtocolName()
	title := ""
	reportInitialTitle := false

	// Send initial command if provided
	if initialCommand != "" && sess.Send(initialCommand) == nil {
		title, reportInitialTitle = b.prepareSessionTitleReport(sess.ID, initialCommand)
	}

	// Report session to API with actual protocol
	go func() {
		b.ReportSessionToAPI(sess.ID, cliType, workDir, "active", protocolName)
		if reportInitialTitle {
			b.sendSessionTitleReport(sess.ID, cliType, workDir, protocolName, title)
		}
	}()
}

// handleSessionResume handles session resume after WebSocket reconnection
func (b *Bridge) handleSessionResume(msg Message) {
	b.logDebug("[%s] handleSessionResume called", logger.ModSession)
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		b.logError("[%s] handleSessionResume: invalid payload type", logger.ModSession)
		return
	}

	sessionID, _ := payload["sessionId"].(string)
	machineID, _ := payload["machineId"].(string)
	b.bindSessionProfile(sessionID, payload)

	b.logDebug("[%s] Resume request: sessionID=%s, machineID=%s", logger.ModSession, sessionID, machineID)

	// Verify machine ID matches
	if machineID != "" && machineID != b.config.MachineID {
		b.logDebug("[%s] Resume not for this machine (got %s, expected %s)", logger.ModSession, machineID, b.config.MachineID)
		return
	}

	// Get existing session
	sess := b.sessions.Get(sessionID)
	if sess == nil {
		b.logWarn("[%s] Session %s not found for resume", logger.ModSession, sessionID)
		// Controlled recreate (fix-bridge-session-integrity defect B): the
		// DO completes the resume payload with the session:start params, so a
		// bridge that lost its registry can bring the session back in its
		// original workDir instead of failing. Without params (DO restarted
		// too) fail explicitly — never recreate blind into the bridge cwd.
		cliType, _ := payload["cliType"].(string)
		workDir, _ := payload["workDir"].(string)
		permissionMode, _ := payload["permissionMode"].(string)
		if workDir != "" {
			if cliType == "" {
				cliType = "claude"
			}
			recreated, err := b.sessions.CreateWithIDAndSize(cliType, workDir, sessionID, 120, 30, permissionMode)
			if err != nil {
				b.logError("[%s] Controlled recreate for resume %s failed: %v", logger.ModSession, sessionID, err)
				b.sendMessage(Message{
					Type: "session:resume:failed",
					Payload: map[string]interface{}{
						"sessionId": sessionID,
						"reason":    "recreate_failed",
						"message":   fmt.Sprintf("Failed to recreate session: %v", err),
					},
					Timestamp: time.Now().UnixMilli(),
				})
				return
			}
			b.logInfo("[%s] Session %s recreated for resume (workDir=%s)", logger.ModSession, sessionID, workDir)
			b.sendMessage(Message{
				Type: "session:resumed",
				Payload: map[string]interface{}{
					"sessionId":      recreated.ID,
					"machineId":      b.config.MachineID,
					"cliType":        recreated.CLIType,
					"workDir":        recreated.WorkDir,
					"permissionMode": recreated.PermissionMode,
					"agentStatus":    "idle",
					"recreated":      true,
				},
				Timestamp: time.Now().UnixMilli(),
			})
			b.sendSessionStatus(recreated, applyStateApplied, "")
			return
		}
		b.sendMessage(Message{
			Type: "session:resume:failed",
			Payload: map[string]interface{}{
				"sessionId": sessionID,
				"reason":    "not_found",
				"message":   "Session not found",
			},
			Timestamp: time.Now().UnixMilli(),
		})
		return
	}

	// Check if session is active
	if sess.Status != "active" {
		b.logWarn("[%s] Session %s is not active (status: %s)", logger.ModSession, sessionID, sess.Status)
		b.sendMessage(Message{
			Type: "session:resume:failed",
			Payload: map[string]interface{}{
				"sessionId": sessionID,
				"reason":    "not_active",
				"message":   "Session is not active",
				"status":    sess.Status,
			},
			Timestamp: time.Now().UnixMilli(),
		})
		return
	}

	// Update last active time
	sess.LastActiveAt = time.Now()

	b.logInfo("[%s] Session %s resumed successfully", logger.ModSession, sessionID)
	go b.resendPendingPermissions(sessionID)

	// Send resume success notification
	b.sendMessage(Message{
		Type: "session:resumed",
		Payload: map[string]interface{}{
			"sessionId":      sess.ID,
			"machineId":      b.config.MachineID,
			"cliType":        sess.CLIType,
			"workDir":        sess.WorkDir,
			"permissionMode": sess.PermissionMode,
			"agentStatus":    "idle", // Reset to idle on resume
		},
		Timestamp: time.Now().UnixMilli(),
	})
	b.sendSessionStatus(sess, applyStateApplied, "")
}

// handleResumeWithContext creates a new session and injects historical context
// from a previous session as a prompt prefix, enabling seamless conversation continuity.
func (b *Bridge) handleResumeWithContext(msg Message) {
	b.logDebug("[%s] handleResumeWithContext called", logger.ModSession)
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		b.logError("[%s] handleResumeWithContext: invalid payload type", logger.ModSession)
		return
	}

	originalSessionID, _ := payload["originalSessionId"].(string)
	cliType, _ := payload["cliType"].(string)
	workDir, _ := payload["workDir"].(string)
	machineID, _ := payload["machineId"].(string)

	if machineID != "" && machineID != b.config.MachineID {
		return
	}

	if cliType == "" {
		cliType = "claude"
	}
	if workDir == "" {
		b.rejectMissingProject(originalSessionID, "session:resume-with-context")
		return
	}
	workDir, _ = session.ExpandTilde(workDir)

	// Fetch historical messages
	var messageCount int
	var contextPrefix string
	messages, err := b.apiClient.GetSessionMessages(originalSessionID, 20)
	if err != nil {
		b.logWarn("[%s] Failed to fetch history for resume: %v", logger.ModSession, err)
		// Continue without context
	} else if len(messages) > 0 {
		messageCount = len(messages)
		contextPrefix = formatResumeContext(originalSessionID, messages)
	}

	// Create new session
	sess, err := b.sessions.CreateWithIDAndSize(cliType, workDir, "", 120, 30, "")
	if err != nil {
		b.logError("[%s] Failed to create session for resume: %v", logger.ModSession, err)
		b.sendMessage(Message{
			Type: "session:resume-with-context:failed",
			Payload: map[string]interface{}{
				"reason":            "session_create_failed",
				"message":           err.Error(),
				"originalSessionId": originalSessionID,
			},
			Timestamp: time.Now().UnixMilli(),
		})
		return
	}

	// Inject context prefix if available
	if contextPrefix != "" {
		sess.ResumeContext = contextPrefix
	}

	b.sendMessage(Message{
		Type: "session:resumed-with-context",
		Payload: map[string]interface{}{
			"sessionId":         sess.ID,
			"originalSessionId": originalSessionID,
			"messageCount":      messageCount,
			"machineId":         b.config.MachineID,
			"cliType":           cliType,
			"workDir":           workDir,
		},
		Timestamp: time.Now().UnixMilli(),
	})

	metrics.StartSession(sess.ID)
	go b.ReportSessionToAPI(sess.ID, cliType, workDir, "active", sess.Protocol.GetProtocolName())

	b.logInfo("[%s] Session %s created with context from %s (%d messages)",
		logger.ModSession, sess.ID, originalSessionID, messageCount)
}

const (
	maxSingleMessageLen = 2000
	maxTotalContextLen  = 8000
)

// formatResumeContext formats historical messages into a prompt prefix.
func formatResumeContext(originalSessionID string, messages []api.MessageInfo) string {
	var buf strings.Builder
	buf.WriteString(fmt.Sprintf("[Resumed from previous session (%s)]\n", originalSessionID))
	buf.WriteString("Recent conversation:\n\n")

	totalLen := buf.Len()
	startIdx := 0

	// Find the earliest starting point that fits within the limit
	for i := 0; i < len(messages); i++ {
		role := messages[i].Role
		content := messages[i].Content
		if len(content) > maxSingleMessageLen {
			content = content[:maxSingleMessageLen] + "..."
		}
		entry := fmt.Sprintf("[%s]: %s\n", role, content)
		if totalLen+len(entry) > maxTotalContextLen {
			startIdx = i
			break
		}
		totalLen += len(entry)
	}

	for i := startIdx; i < len(messages); i++ {
		role := messages[i].Role
		content := messages[i].Content
		if len(content) > maxSingleMessageLen {
			content = content[:maxSingleMessageLen] + "..."
		}
		buf.WriteString(fmt.Sprintf("[%s]: %s\n", role, content))
	}

	buf.WriteString("\nPlease continue the conversation based on the above context.\n---\n")
	return buf.String()
}

func (b *Bridge) handleSessionSend(msg Message) {
	b.logDebug("[%s] handleSessionSend called", logger.ModSession)

	// Step 1: Validate payload type
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		b.logError("[%s] handleSessionSend: invalid payload type, got %T", logger.ModSession, msg.Payload)
		return
	}
	b.logDebug("[%s] Payload validation passed", logger.ModSession)

	// Step 2: Extract parameters
	sessionID, ok := payload["sessionId"].(string)
	if !ok {
		b.logError("[%s] sessionId missing or invalid type", logger.ModSession)
		return
	}
	content, ok := payload["content"].(string)
	if !ok {
		b.logError("[%s] content missing or invalid type", logger.ModSession)
		return
	}
	userContent := content
	b.bindSessionProfile(sessionID, payload)
	b.logDebug("[%s] Parameters extracted: sessionID=%s, contentLength=%d, content=%s",
		logger.ModSession, sessionID, len(content), logger.Truncate(content, logger.MaxPayload))

	// Step 3: Security scanning
	if alerts := b.scanner.ScanWithDirection(content, scanner.DirInput); len(alerts) > 0 {
		for _, a := range alerts {
			b.sendMessage(Message{
				Type: "security:alert",
				Payload: map[string]interface{}{
					"sessionId":   sessionID,
					"machineId":   b.config.MachineID,
					"category":    a.Category,
					"level":       a.Level,
					"ruleId":      a.RuleID,
					"title":       a.Title,
					"description": a.Description,
					"match":       a.Match,
					"direction":   "input",
				},
				Timestamp: time.Now().UnixMilli(),
			})
		}
		b.logWarn("[%s] %d input alert(s) in session %s", logger.ModScanner, len(alerts), sessionID)
	}

	// Step 4: Get session (auto-create if lost after bridge restart)
	b.logDebug("[%s] Looking up session: %s", logger.ModSession, sessionID)
	sess := b.sessions.Get(sessionID)
	if sess == nil {
		b.logWarn("[%s] Session %s not found, auto-creating...", logger.ModSession, sessionID)
		cliType, _ := payload["cliType"].(string)
		if cliType == "" {
			cliType = "claude"
		}
		workDir, _ := payload["workDir"].(string)
		// Falling back to "." here used to land the agent in the bridge
		// process cwd when the DO-side session:param completion missed too
		// (bridge + DO restarted together). Refuse instead: a session recreated
		// in the wrong directory is a silent data-integrity hazard, an error
		// back to the web is recoverable.
		if workDir == "" {
			b.logError("[%s] Cannot auto-create session %s: no workDir in payload (PARAM_MISSING)", logger.ModSession, sessionID)
			b.sendMessage(Message{
				Type: "session:error",
				Payload: map[string]interface{}{
					"sessionId": sessionID,
					"machineId": b.config.MachineID,
					"error":     "session lost after bridge restart and no workDir provided for auto-recreate; please restart the session",
					"code":      "PARAM_MISSING",
				},
				Timestamp: time.Now().UnixMilli(),
			})
			return
		}
		workDir, _ = session.ExpandTilde(workDir)
		var err error
		sess, err = b.sessions.CreateWithIDAndSize(cliType, workDir, sessionID, 120, 30, "")
		if err != nil {
			b.logError("[%s] Failed to auto-create session %s: %v", logger.ModSession, sessionID, err)
			return
		}
		b.sendMessage(Message{
			Type: "session:started",
			Payload: map[string]interface{}{
				"sessionId": sess.ID,
				"machineId": b.config.MachineID,
				"cliType":   cliType,
				"workDir":   workDir,
			},
			Timestamp: time.Now().UnixMilli(),
		})
		b.logInfo("[%s] Auto-created session: %s", logger.ModSession, sessionID)
	}
	b.logDebug("[%s] Session found: ID=%s, CLI=%s, Protocol=%s, Status=%s",
		logger.ModSession, sess.ID, sess.CLIType, sess.GetProtocolName(), sess.Status)

	// Step 5: Check if session protocol is ready
	if sess.Protocol == nil {
		b.logError("[%s] Session protocol is nil for session %s", logger.ModSession, sessionID)
		return
	}
	b.logDebug("[%s] Session protocol ready: %s", logger.ModSession, sess.GetProtocolName())

	// Step 6: Inject resume context on first message if present
	if sess.ResumeContext != "" {
		content = sess.ResumeContext + content
		sess.ResumeContext = "" // Only inject once
		b.logInfo("[%s] Injected resume context for session %s", logger.ModSession, sessionID)
	}

	// Step 7: Send message to CLI
	b.logDebug("[%s] Calling sess.Send() with content length: %d", logger.ModSession, len(content))
	if err := sess.Send(content); err != nil {
		b.logError("[%s] Send error: %v", logger.ModSession, err)
		// Send error notification back to web
		b.sendMessage(Message{
			Type: "session:error",
			Payload: map[string]interface{}{
				"sessionId": sessionID,
				"machineId": b.config.MachineID,
				"error":     fmt.Sprintf("Failed to send message: %v", err),
			},
			Timestamp: time.Now().UnixMilli(),
		})
	} else {
		b.logDebug("[%s] Message sent successfully to CLI", logger.ModSession)
		// G18: server-side "thinking" fact — the web no longer fakes it.
		b.notePromptSent(sessionID, sess.GetProtocolName())
		b.reportSessionTitle(sessionID, sess.CLIType, sess.WorkDir, sess.GetProtocolName(), userContent)
	}
}

func (b *Bridge) handleSessionStop(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		return
	}

	sessionID, _ := payload["sessionId"].(string)
	if err := b.sessions.Stop(sessionID); err != nil {
		b.logDebug("[%s] Failed to stop session: %v", logger.ModSession, err)
		b.sendMessage(Message{
			Type: "session:error",
			Payload: map[string]interface{}{
				"sessionId": sessionID,
				"machineId": b.config.MachineID,
				"error":     fmt.Sprintf("Failed to stop session: %v", err),
			},
			Timestamp: time.Now().UnixMilli(),
		})
		return
	}

	// End session metrics
	metrics.EndSession(sessionID)

	b.forgetSessionPermissions(sessionID)
	b.reclaimIsolatedSession(sessionID)
	b.quotaResume.Forget(sessionID)
	b.clearPromptLane(sessionID)
	b.forgetSessionTitleReport(sessionID)

	// Send session stopped notification
	b.sendMessage(Message{
		Type: "session:stopped",
		Payload: map[string]interface{}{
			"sessionId": sessionID,
			"machineId": b.config.MachineID,
		},
		Timestamp: time.Now().UnixMilli(),
	})
}

func (b *Bridge) handleSessionCancel(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		return
	}

	sessionID, _ := payload["sessionId"].(string)
	b.logInfo("[%s] Cancelling session: %s", logger.ModSession, sessionID)

	// Send cancel to the session (ACP protocol)
	sess := b.sessions.Get(sessionID)
	if sess == nil {
		// Nothing is running (e.g. the bridge restarted and lost the session):
		// still ack, otherwise the web stays on "cancelling…" forever.
		b.logDebug("[%s] Session not found: %s, acking cancel anyway", logger.ModSession, sessionID)
		b.sendMessage(Message{
			Type: "session:cancelled",
			Payload: map[string]interface{}{
				"sessionId": sessionID,
				"machineId": b.config.MachineID,
			},
			Timestamp: time.Now().UnixMilli(),
		})
		return
	}

	b.forgetSessionPermissions(sessionID)

	// Send session/cancel via protocol
	if sess.Protocol != nil {
		sess.Protocol.SendMessage(protocol.Message{
			Type:    protocol.MessageTypeCancel,
			Content: "user_cancelled",
		})
	}

	// Send cancelled notification
	b.sendMessage(Message{
		Type: "session:cancelled",
		Payload: map[string]interface{}{
			"sessionId": sessionID,
			"machineId": b.config.MachineID,
		},
		Timestamp: time.Now().UnixMilli(),
	})
}

func (b *Bridge) handleSessionResize(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		return
	}

	sessionID, _ := payload["sessionId"].(string)
	cols := 80
	rows := 24

	if c, ok := payload["cols"].(float64); ok {
		cols = int(c)
	}
	if r, ok := payload["rows"].(float64); ok {
		rows = int(r)
	}

	b.logDebug("[%s] Resizing session %s to %dx%d", logger.ModSession, sessionID, cols, rows)
	if err := b.sessions.Resize(sessionID, cols, rows); err != nil {
		b.logWarn("[%s] Failed to resize session: %v", logger.ModSession, err)
	}
}

func (b *Bridge) handleSessionChangeDir(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		b.logError("[%s] handleSessionChangeDir: invalid payload type", logger.ModSession)
		return
	}

	sessionID, _ := payload["sessionId"].(string)
	path, _ := payload["path"].(string)

	if sessionID == "" || path == "" {
		b.sendMessage(Message{
			Type: "session:error",
			Payload: map[string]interface{}{
				"error": "sessionId and path are required",
			},
			Timestamp: time.Now().UnixMilli(),
		})
		return
	}

	sess := b.sessions.Get(sessionID)
	if sess == nil || sess.Status != "active" {
		b.sendMessage(Message{
			Type: "session:error",
			Payload: map[string]interface{}{
				"sessionId": sessionID,
				"error":     "Session not found or inactive",
			},
			Timestamp: time.Now().UnixMilli(),
		})
		return
	}

	protocolName := sess.Protocol.GetProtocolName()
	if protocolName == "acp" {
		b.sendMessage(Message{
			Type: "session:error",
			Payload: map[string]interface{}{
				"sessionId": sessionID,
				"error":     "ACP sessions do not support runtime directory changes",
			},
			Timestamp: time.Now().UnixMilli(),
		})
		return
	}

	// PTY: send cd command to the process
	sess.Send("cd " + path)
	if err := b.sessions.UpdateWorkDir(sessionID, path); err != nil {
		b.logError("[%s] Failed to update workDir for session %s: %v", logger.ModSession, sessionID, err)
		return
	}

	b.logInfo("[%s] Changed directory for session %s to %s", logger.ModSession, sessionID, path)
	b.sendMessage(Message{
		Type: "session:dirChanged",
		Payload: map[string]interface{}{
			"sessionId": sessionID,
			"workDir":   path,
		},
		Timestamp: time.Now().UnixMilli(),
	})
}

// synthesizeOptionID maps a plain approved/denied answer onto a real option
// id from the pending request. An ACP agent validates the optionId against
// the options it offered, so prefer the request's own allow/reject option
// and fall back to the generic wire tokens only when it carried none.
func (b *Bridge) synthesizeOptionID(permID string, approved bool) string {
	b.permSessionMu.RLock()
	options := b.permOptionsMap[permID]
	b.permSessionMu.RUnlock()
	for _, o := range options {
		if approved && strings.Contains(o, "allow") {
			return o
		}
		if !approved && (strings.Contains(o, "reject") || strings.Contains(o, "deny")) {
			return o
		}
	}
	if approved {
		return "allow"
	}
	return "reject"
}

// pendingPermKey scopes a request id to its session: ACP ids are counters per
// session, so two sessions can both be waiting on id "0".
func pendingPermKey(sessionID, id string) string { return sessionID + "\x00" + id }

// forgetPendingPermission drops an answered approval from the re-emit set. The
// response carries no sessionId, so it is matched the way the answer itself is
// routed: to the session recorded for that id, else every pending request
// with that id.
func (b *Bridge) forgetPendingPermission(id string) {
	if id == "" {
		return
	}
	b.permSessionMu.Lock()
	defer b.permSessionMu.Unlock()
	if sid := b.permSessionMap[id]; sid != "" {
		delete(b.permPending, pendingPermKey(sid, id))
		return
	}
	for k, msg := range b.permPending {
		if payload, _ := msg.Payload.(map[string]interface{}); fmt.Sprint(payload["id"]) == id {
			delete(b.permPending, k)
		}
	}
}

// forgetSessionPermissions drops every unanswered approval of a session whose
// turn was cancelled or that was stopped: the engine no longer waits on them,
// so re-emitting them after a reconnect would show a zombie approval.
func (b *Bridge) forgetSessionPermissions(sessionID string) {
	b.permSessionMu.Lock()
	defer b.permSessionMu.Unlock()
	for k, msg := range b.permPending {
		payload, _ := msg.Payload.(map[string]interface{})
		if sid, _ := payload["sessionId"].(string); sid == sessionID {
			delete(b.permPending, k)
			id := fmt.Sprint(payload["id"])
			if b.permSessionMap[id] == sessionID {
				delete(b.permSessionMap, id)
				delete(b.permOptionsMap, id)
			}
		}
	}
}

// resendPendingPermissions re-emits unanswered permission:request frames.
// sessionID "" means every session (after a reconnect); otherwise only that
// session's (on resume). Entries whose session no longer exists are dropped.
// The web side keys approvals by sessionId::id, so a request it already
// holds is not duplicated.
func (b *Bridge) resendPendingPermissions(sessionID string) {
	b.permSessionMu.Lock()
	var resend []Message
	for id, msg := range b.permPending {
		payload, _ := msg.Payload.(map[string]interface{})
		sid, _ := payload["sessionId"].(string)
		if b.sessions.Get(sid) == nil {
			delete(b.permPending, id)
			if pid := fmt.Sprint(payload["id"]); b.permSessionMap[pid] == sid {
				delete(b.permSessionMap, pid)
				delete(b.permOptionsMap, pid)
			}
			continue
		}
		if sessionID != "" && sid != sessionID {
			continue
		}
		msg.Timestamp = time.Now().UnixMilli()
		resend = append(resend, msg)
	}
	b.permSessionMu.Unlock()
	for _, msg := range resend {
		b.logInfo("[%s] Re-sending unanswered permission request after reconnect/resume", logger.ModPermission)
		b.sendMessage(msg)
	}
}

func (b *Bridge) handlePermissionResponse(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		b.logDebug("[%s] Invalid permission response payload", logger.ModPermission)
		return
	}

	// ID can be string or number in JSON-RPC 2.0
	var id interface{}
	if idVal, ok := payload["id"]; ok {
		id = idVal
	}
	approved, hasApproved := payload["approved"].(bool)
	optionID, _ := payload["optionId"].(string)

	// Convert ID to string for internal permission handler
	var idStr string
	switch v := id.(type) {
	case string:
		idStr = v
	case float64:
		idStr = fmt.Sprintf("%d", int(v))
	}

	// Synthesize an optionId from `approved` when the caller sent a plain
	// boolean (web auto-approve path, probe clients): an ACP agent's
	// session/request_permission is only answered by a JSON-RPC result
	// carrying an optionId, so an approved-only answer used to be silently
	// dropped and the agent wedged in permission_pending until the idle
	// watchdog killed the turn (live staging e2e 2026-10-07).
	if optionID == "" && hasApproved && idStr != "" {
		optionID = b.synthesizeOptionID(idStr, approved)
	}

	// Info level: when an approval goes missing (2026-10-16), whether the
	// answer ever reached the bridge is the first question.
	b.logInfo("[%s] Permission response: id=%v, approved=%v, optionId=%s", logger.ModPermission, id, approved, optionID)

	// First resolve internal permission handler
	b.permHandler.Resolve(permission.Response{
		ID:       idStr,
		Approved: approved,
	})

	// Record permission metric
	metrics.RecordPermission("", approved)

	// Answered: stop re-emitting it after reconnects.
	b.forgetPendingPermission(idStr)

	// Also send to ACP protocol if optionId is provided
	if optionID != "" {
		// Look up the exact session for this permission ID
		b.permSessionMu.RLock()
		targetSessionID := b.permSessionMap[idStr]
		b.permSessionMu.RUnlock()

		if targetSessionID != "" {
			// Route to the specific session
			sess := b.sessions.Get(targetSessionID)
			if sess != nil && sess.Protocol != nil && sess.Protocol.GetProtocolName() == "acp" {
				b.logDebug("[%s] Sending permission response to ACP session: %s", logger.ModPermission, sess.ID)
				sess.Protocol.SendMessage(protocol.Message{
					Type: protocol.MessageTypePermission,
					Content: protocol.PermissionResponse{
						ID:       id,
						OptionID: optionID,
					},
				})
			} else {
				b.logWarn("[%s] Permission %s answered but session %s is gone or not ACP; answer dropped", logger.ModPermission, idStr, targetSessionID)
			}

			// Clean up mapping
			b.permSessionMu.Lock()
			delete(b.permSessionMap, idStr)
			delete(b.permOptionsMap, idStr)
			b.permSessionMu.Unlock()
		} else {
			// Fallback: send to all ACP sessions (backward compatibility)
			b.logDebug("[%s] No session mapping for permission %s, broadcasting to all ACP sessions", logger.ModPermission, idStr)
			// add-local-delegation 5.6: a delegated session takes no answer
			// from the cloud, so the fallback skips the local-only ones.
			for _, sess := range b.sessions.ListWithCloudOutlet() {
				if sess.Protocol != nil && sess.Protocol.GetProtocolName() == "acp" {
					b.logDebug("[%s] Sending permission response to ACP session: %s", logger.ModPermission, sess.ID)
					sess.Protocol.SendMessage(protocol.Message{
						Type: protocol.MessageTypePermission,
						Content: protocol.PermissionResponse{
							ID:       id,
							OptionID: optionID,
						},
					})
				}
			}
		}
	}
}

func (b *Bridge) handleControlTakeover(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		return
	}

	sessionID, _ := payload["sessionId"].(string)
	b.logDebug("[%s] Control takeover for session: %s", logger.ModSession, sessionID)
}

func (b *Bridge) handleConfigSync(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		return
	}

	// Sync environment variables
	if envVars, ok := payload["envVars"].(map[string]interface{}); ok {
		b.config.EnvVars = make(map[string]string)
		for k, v := range envVars {
			if s, ok := v.(string); ok {
				b.config.EnvVars[k] = s
			}
		}
		// Deliberately not applied with os.Setenv: a process-wide env made
		// one identity leak into every session (engine-profiles). Identity
		// now rides per session via profile:sync + AdapterConfig.CustomEnv.
		b.logDebug("[%s] Synced %d environment variables", logger.ModBridge, len(b.config.EnvVars))
	}

	// Sync CLI enabled status (ignore enable for uninstalled CLIs)
	if cliEnabled, ok := payload["cliEnabled"].(map[string]interface{}); ok {
		detected := b.config.CLIDetected
		b.config.CLIEnabled = make(map[string]bool)
		for k, v := range cliEnabled {
			if bv, ok := v.(bool); ok {
				// Only allow enabling CLIs that are actually installed
				if bv && !detected[k] {
					b.logDebug("[%s] Ignored enable for uninstalled CLI: %s", logger.ModBridge, k)
					continue
				}
				b.config.CLIEnabled[k] = bv
			}
		}
		b.logDebug("[%s] Synced CLI enabled: %v", logger.ModBridge, b.config.CLIEnabled)
	}

	// Sync permissions
	if perms, ok := payload["permissions"].(map[string]interface{}); ok {
		b.config.Permissions = make(map[string]bool)
		for k, v := range perms {
			if bv, ok := v.(bool); ok {
				b.config.Permissions[k] = bv
			}
		}
		b.logDebug("[%s] Synced permissions: %v", logger.ModBridge, b.config.Permissions)
	}

	// Sync command whitelist (user-configured extras)
	if wlRaw, ok := payload["commandWhitelist"].([]interface{}); ok {
		var wl []string
		for _, v := range wlRaw {
			if s, ok := v.(string); ok && s != "" {
				wl = append(wl, s)
			}
		}
		b.config.CommandWhitelist = wl
		command.SetEffectiveWhitelist(command.BuildEffectiveWhitelist(wl))
		b.logInfo("[%s] Synced command whitelist: %d custom commands", logger.ModBridge, len(wl))
	}

	// Save config
	if err := config.Save(b.config); err != nil {
		b.logDebug("[%s] Failed to save config: %v", logger.ModBridge, err)
	}

	// Send ack
	b.sendMessage(Message{
		Type:      "config:synced",
		Payload:   map[string]string{"machineId": b.config.MachineID},
		Timestamp: time.Now().UnixMilli(),
	})
}

func (b *Bridge) handleRulesSync(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		return
	}

	rulesData, ok := payload["rules"].([]interface{})
	if !ok {
		return
	}

	var newRules []config.AutoApprovalRule
	for _, r := range rulesData {
		if ruleMap, ok := r.(map[string]interface{}); ok {
			rule := config.AutoApprovalRule{
				ID:      getString(ruleMap, "id"),
				Pattern: getString(ruleMap, "pattern"),
				Tool:    getString(ruleMap, "tool"),
				Action:  getString(ruleMap, "action"),
			}
			newRules = append(newRules, rule)
		}
	}

	b.config.Rules = newRules
	b.rulesEngine.UpdateRules(newRules)
	if err := config.Save(b.config); err != nil {
		b.logDebug("[%s] Failed to save config after rules sync: %v", logger.ModBridge, err)
	}

	b.logDebug("[%s] Synced %d auto-approval rules", logger.ModBridge, len(newRules))

	b.sendMessage(Message{
		Type:      "rules:synced",
		Payload:   map[string]interface{}{"machineId": b.config.MachineID, "count": len(newRules)},
		Timestamp: time.Now().UnixMilli(),
	})
}

func (b *Bridge) handleStorageSync(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		return
	}

	storageType, _ := payload["storageType"].(string)
	b.config.StorageType = storageType

	if storageType == "s3" {
		if s3Data, ok := payload["s3Config"].(map[string]interface{}); ok {
			b.config.S3Config = &config.S3Config{
				Bucket:    getString(s3Data, "bucket"),
				Region:    getString(s3Data, "region"),
				AccessKey: getString(s3Data, "accessKey"),
				SecretKey: getString(s3Data, "secretKey"),
				Endpoint:  getString(s3Data, "endpoint"),
			}
			b.s3Uploader = storage.NewS3Uploader(b.config.S3Config)
		}
	}

	if err := config.Save(b.config); err != nil {
		b.logDebug("[%s] Failed to save config after storage sync: %v", logger.ModBridge, err)
	}
	b.logInfo("[%s] Storage type set to: %s", logger.ModBridge, storageType)

	b.sendMessage(Message{
		Type:      "storage:synced",
		Payload:   map[string]string{"machineId": b.config.MachineID, "storageType": storageType},
		Timestamp: time.Now().UnixMilli(),
	})
}

func getString(m map[string]interface{}, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// getInt reads an integer payload field. WS payloads arrive JSON-decoded, so
// numbers are float64; a fractional or non-numeric value reads as 0 (same
// absent-means-zero contract the G19 attempt field uses).
func getInt(m map[string]interface{}, key string) int {
	if v, ok := m[key].(float64); ok {
		return int(v)
	}
	return 0
}

func (b *Bridge) handleChatSend(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		return
	}

	sessionID, _ := payload["sessionId"].(string)
	content, _ := payload["content"].(string)

	b.logDebug("[%s] Chat message for session %s: %s", logger.ModSession, sessionID, logger.Truncate(content, logger.MaxPayload))

	// Scan input direction
	if alerts := b.scanner.ScanWithDirection(content, scanner.DirInput); len(alerts) > 0 {
		for _, a := range alerts {
			b.sendMessage(Message{
				Type: "security:alert",
				Payload: map[string]interface{}{
					"sessionId":   sessionID,
					"machineId":   b.config.MachineID,
					"category":    a.Category,
					"level":       a.Level,
					"ruleId":      a.RuleID,
					"title":       a.Title,
					"description": a.Description,
					"match":       a.Match,
					"direction":   "input",
				},
				Timestamp: time.Now().UnixMilli(),
			})
		}
	}

	sess := b.sessions.Get(sessionID)
	if sess == nil {
		// Auto-create only into an explicit project; the launch directory has
		// no meaning for a bridge running as a service.
		chatWorkDir, _ := payload["workDir"].(string)
		if chatWorkDir == "" {
			b.rejectMissingProject(sessionID, "chat:send")
			return
		}
		var err error
		sess, err = b.sessions.Create("claude", chatWorkDir)
		if err != nil {
			b.logError("[%s] Failed to create session: %v", logger.ModSession, err)
			return
		}
	}

	if err := sess.Send(content); err != nil {
		// "Debug only" here made a wedged turn invisible: prompts queued
		// behind it time out in the protocol layer (60s wait for the agent
		// to go idle) and the user sees pure silence. Surface it like
		// handleSessionSend does.
		b.logWarn("[%s] Failed to send to CLI: %v", logger.ModSession, err)
		b.sendMessage(Message{
			Type: "session:error",
			Payload: map[string]interface{}{
				"sessionId": sessionID,
				"machineId": b.config.MachineID,
				"error":     fmt.Sprintf("Failed to send message: %v", err),
			},
			Timestamp: time.Now().UnixMilli(),
		})
	}
}

func (b *Bridge) sendMessage(msg Message) error {
	// A session that reports an error holds what is queued for it.
	if msg.Type == "session:error" {
		if p, ok := msg.Payload.(map[string]interface{}); ok {
			if id, _ := p["sessionId"].(string); id != "" {
				b.pausePromptLane(id)
			}
		}
	}

	// Phase 1: Prepare data without any lock
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}

	// Golden recording sees the plaintext frame (pre-E2EE): the replay
	// contract is the message the bridge decided to send, not the envelope.
	b.recordGolden(msg.Type, msg)

	if msg.Type == "delegation:local_config_result" {
		b.logDebug("[%s] Sending: type=%s, size=%d, payload=[local config redacted]", logger.ModBridge, msg.Type, len(data))
	} else {
		b.logDebug("[%s] Sending: type=%s, size=%d, payload=%s", logger.ModBridge, msg.Type, len(data), logger.Truncate(string(data), logger.MaxPayload))
	}

	// Read encryption keys under mu (brief)
	b.mu.Lock()
	kp := b.keyPair
	wpk := b.webPubKey
	b.mu.Unlock()

	// Encrypt if E2EE is enabled
	if kp != nil && wpk != nil {
		encrypted, err := kp.Encrypt(data, wpk)
		if err == nil {
			envelope := Message{
				Type: "encrypted",
				Payload: map[string]string{
					"data":   base64.StdEncoding.EncodeToString(encrypted),
					"pubKey": kp.PublicKeyBase64(),
				},
				Timestamp: time.Now().UnixMilli(),
			}
			data, _ = json.Marshal(envelope)
		}
		// On encrypt error, fall through and send unencrypted
	}

	// Phase 2: Write under connMu only
	b.connMu.Lock()
	if b.conn == nil {
		b.connMu.Unlock()
		b.bufferOffline(msg)
		return nil
	}
	b.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	err = b.conn.WriteMessage(websocket.TextMessage, data)
	if err != nil {
		b.conn.Close()
		b.conn = nil
	} else {
		// Store in ring buffer for potential replay after reconnection
		b.msgBuffer.Push(data, time.Now().UnixMilli())
		// Update last send time for keep-alive timer reset
		atomic.StoreInt64(&b.lastSendTime, time.Now().UnixMilli())
	}
	b.connMu.Unlock()

	if err != nil {
		b.logError("[%s] WebSocket write failed: %v", logger.ModBridge, err)
	}
	return err
}

func (b *Bridge) heartbeat() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	var lastTickTime time.Time

	for {
		select {
		case <-b.done:
			return
		case <-ticker.C:
			if b.standby.Load() {
				continue
			}
			// Process suspend detection via wall-clock gap
			now := time.Now()
			if !lastTickTime.IsZero() {
				gap := now.Sub(lastTickTime)
				if gap > 60*time.Second {
					b.logInfo("[%s] System suspend detected (gap: %v), triggering reconnect", logger.ModBridge, gap)
					// Reset reconnect time budget on suspend recovery
					b.reconnectStrategy.ResetBudget()
					b.reconnect()
					lastTickTime = now
					continue
				}
			}
			lastTickTime = now

			b.connMu.Lock()
			connActive := b.conn != nil
			if connActive {
				b.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				b.conn.WriteMessage(websocket.PingMessage, nil)
			}
			b.connMu.Unlock()
			// Update last_seen via API heartbeat — only while the WS is up.
			// Refreshing it during an outage kept the machine reading "online"
			// while the slow-retry window silently dropped messages
			// (2026-09-21 e2e).
			if connActive {
				go b.updateLastSeen()
			}
		}
	}
}

// keepAliveLoop sends a liveness frame every keepAliveInterval unless a
// business message already went out in that window. The server uses any
// inbound frame (carrying our instanceId) to judge the connection alive.
func (b *Bridge) keepAliveLoop() {
	ticker := time.NewTicker(keepAliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-b.done:
			return
		case <-b.keepAliveDone:
			return
		case <-ticker.C:
			if b.standby.Load() {
				continue
			}
			if lastSend := atomic.LoadInt64(&b.lastSendTime); lastSend > 0 &&
				time.Since(time.UnixMilli(lastSend)) < keepAliveInterval {
				continue // business traffic already proves liveness
			}
			b.sendKeepAlive()
		}
	}
}

// sendKeepAlive writes one keep_alive frame carrying the instance id.
func (b *Bridge) sendKeepAlive() {
	b.connMu.Lock()
	defer b.connMu.Unlock()
	if b.conn == nil {
		return
	}
	data, err := json.Marshal(map[string]interface{}{
		"type":       "keep_alive",
		"instanceId": b.instanceID,
		"timestamp":  time.Now().UnixMilli(),
	})
	if err != nil {
		return
	}
	b.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if writeErr := b.conn.WriteMessage(websocket.TextMessage, data); writeErr != nil {
		b.logDebug("[%s] Keep-alive send failed: %v", logger.ModBridge, writeErr)
	}
}

// startKeepAlive starts the keep-alive loop.
func (b *Bridge) startKeepAlive() {
	select {
	case <-b.keepAliveDone:
		// Channel was closed, create new one
		b.keepAliveDone = make(chan struct{})
	default:
		// Channel is open, keep-alive may already be running
	}
	go b.keepAliveLoop()
}

// stopKeepAlive stops the keep-alive loop.
func (b *Bridge) stopKeepAlive() {
	select {
	case <-b.keepAliveDone:
		// Already stopped
	default:
		close(b.keepAliveDone)
	}
}

// updateLastSeen sends a heartbeat to the API to update the machine's last_seen timestamp
func (b *Bridge) updateLastSeen() {
	// Derive API URL from WebSocket URL
	apiURL := b.config.ServerURL
	if len(apiURL) > 3 && apiURL[:3] == "wss" {
		apiURL = "https" + apiURL[3:]
	} else if len(apiURL) > 2 && apiURL[:2] == "ws" {
		apiURL = "http" + apiURL[2:]
	}

	url := fmt.Sprintf("%s/api/machines/%s/heartbeat", apiURL, b.config.MachineID)

	req, err := http.NewRequest("POST", url, nil)
	if err != nil {
		b.logDebug("[%s] Failed to create heartbeat request: %v", logger.ModHeartbeat, err)
		return
	}

	req.Header.Set("Authorization", "Bearer "+b.config.MachineToken)
	req.Header.Set("Content-Type", "application/json")

	// Use the reused HTTP client instead of creating a new one
	resp, err := b.httpClient.Do(req)
	if err != nil {
		failures := b.heartbeatFailures.Add(1)
		b.logWarn("[%s] Heartbeat failed (%d/5): %v", logger.ModHeartbeat, failures, err)
		if failures >= 5 {
			b.logWarn("[%s] 5 consecutive heartbeat failures, reconnecting...", logger.ModHeartbeat)
			b.reconnect()
		}
		return
	}
	defer resp.Body.Close()

	// Read the entire response body to prevent connection reset
	// This ensures the connection is properly closed after the server finishes writing
	body, _ := io.ReadAll(resp.Body)

	// A non-2xx status is a heartbeat failure even though the transport
	// succeeded: the counter used to reset here unconditionally, so a
	// persistent 401 (stale machine token) only ever DEBUG-logged and the
	// reconnect that re-establishes the WebSocket never fired.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		failures := b.heartbeatFailures.Add(1)
		b.logWarn("[%s] Heartbeat returned status %d (%d/5): body=%q", logger.ModHeartbeat, resp.StatusCode, failures, truncateResponseBody(body))
		if failures >= 5 {
			b.logWarn("[%s] 5 consecutive heartbeat failures, reconnecting...", logger.ModHeartbeat)
			b.reconnect()
		}
		return
	}

	// Reset failure counter on success
	b.heartbeatFailures.Store(0)
}

func (b *Bridge) reconnect() {
	// Close existing connection
	b.connMu.Lock()
	if b.conn != nil {
		b.conn.Close()
		b.conn = nil
	}
	b.connMu.Unlock()

	// Clean up only sessions that cannot survive the reconnect — those whose
	// local process/protocol already died. Live sessions stay registered: a
	// lost WebSocket breaks the forwarding channel, not the local CLI
	// processes, so running task sessions keep working and their output
	// resumes once the connection returns. The previous unconditional
	// StopAll killed running task sessions here, zombied the platform tasks
	// until stuck recovery re-dispatched, and the re-dispatch could idle
	// forever (2026-09-22 prod probe, mission2).
	activeSessions := b.sessions.Count()
	stopped := b.sessions.StopDead()
	// add-local-delegation 5.6: a delegated session is never reported to the
	// cloud, not even as stopped. (StopDead already removed it, so its mark
	// in the session manager is gone; the delegation manager still owns the
	// id for the rest of this bridge run.)
	deadIDs := b.withoutDelegated(stopped)
	if len(deadIDs) > 0 {
		b.logInfo("[%s] Cleaning up %d dead session(s) before reconnect (%d live session(s) kept)", logger.ModBridge, len(stopped), activeSessions-len(stopped))
		b.staleSessionIDs = deadIDs
	} else {
		b.staleSessionIDs = nil
	}

	// The reconnect time budget must run from the disconnect moment, not from
	// process start: a connection that stayed healthy for hours used to exhaust
	// the 10-minute budget on its first read error and drop straight into the
	// 5-minute slow-retry window (2026-09-21 e2e). Resetting here (the single
	// entry point for every disconnect) gives every outage a fresh window.
	b.reconnectStrategy.ResetBudget()

	b.stateManager.SetState(StateReconnecting, "initiating_reconnect")

	// One alert per disconnect cycle. Successful restore afterwards must not
	// look like an outage, so this lives at the disconnect, not in the restore
	// path where it used to fire spuriously after every reconnect.
	alert.WebSocketDisconnected("connection lost")

	b.logInfo("[%s] Reconnecting (attempt %d), active sessions before cleanup: %d",
		logger.ModBridge, b.reconnectStrategy.Attempts()+1, activeSessions)

	// The actual reconnection happens in readLoop with exponential backoff
}

// sendSessionRestore fetches recent sessions from the API and pushes them
// to the frontend so it can display historical sessions after bridge restart.
func (b *Bridge) sendSessionRestore() {
	sessions, err := b.apiClient.ListSessions(20)
	if err != nil {
		b.logWarn("[%s] Failed to fetch session list for restore: %v", logger.ModSession, err)
		return
	}

	if len(sessions) == 0 {
		return
	}

	b.logInfo("[%s] Restoring %d sessions from API", logger.ModSession, len(sessions))
	b.sendMessage(Message{
		Type: "sessions:restore",
		Payload: map[string]interface{}{
			"sessions":  sessions,
			"machineId": b.config.MachineID,
		},
		Timestamp: time.Now().UnixMilli(),
	})
}

// notifyStaleSessionsStopped sends session:stopped for sessions that were
// cleaned up during reconnect. Must be called only after the new WebSocket
// connection is established.
func (b *Bridge) notifyStaleSessionsStopped() {
	// add-local-delegation 5.6: the list is filtered where it is made; this
	// guards the outlet itself — a delegated session is never reported.
	kept := b.withoutDelegated(b.staleSessionIDs)
	b.staleSessionIDs = kept
	if len(kept) == 0 {
		return
	}

	for _, sessionID := range kept {
		b.logInfo("[%s] Notifying stale session stopped: %s", logger.ModSession, sessionID)
		b.sendMessage(Message{
			Type: "session:stopped",
			Payload: map[string]interface{}{
				"sessionId": sessionID,
				"machineId": b.config.MachineID,
			},
			Timestamp: time.Now().UnixMilli(),
		})
	}
	b.staleSessionIDs = nil
}

// batchContent accumulates small content chunks for a session, flushing them
// as merged messages on a timer or when the batch exceeds maxBatchSize.
func (b *Bridge) batchContent(sessionID, protocolName, content string, msgType protocol.MessageType) {
	b.batchMu.Lock()
	defer b.batchMu.Unlock()

	// Key includes the message type: thought and content chunks of the same
	// turn must never share a batch (see the batchBuf field comment).
	key := sessionID + "\x00" + string(msgType)
	batch, ok := b.batchBuf[key]
	if !ok {
		batch = &contentBatch{sessionID: sessionID, protocolName: protocolName, msgType: msgType}
		b.batchBuf[key] = batch
		// Start flush timer on first entry
		if b.batchTimer == nil {
			b.batchWait.Add(1)
			b.batchTimer = time.AfterFunc(batchFlushInterval, b.flushBatches)
		}
	}

	batch.chunks = append(batch.chunks, content)

	// Immediate flush if accumulated content exceeds threshold
	totalSize := batchTotalSize(batch)
	if totalSize >= maxBatchSize {
		batch.forceFlush = true
		b.doFlushLocked()
	}
}

// flushBatches is called by the timer to flush all pending batches.
func (b *Bridge) flushBatches() {
	b.batchMu.Lock()
	defer b.batchMu.Unlock()
	b.doFlushLocked()
	// Re-arm while any batch still holds a remainder. The old code nilled the
	// timer unconditionally, so a remainder left by markdown-splitting sat in
	// batchBuf forever — until an unrelated session created a fresh batch and
	// restarted the timer, at which point the stale content surfaced as a
	// chat frame mid-conversation of that OTHER session (staging 2026-09-23:
	// a finished session's reply tail appeared six minutes later under the
	// new session's activity).
	if len(b.batchBuf) > 0 {
		b.batchWait.Add(1)
		b.batchTimer = time.AfterFunc(batchFlushInterval, b.flushBatches)
	} else {
		b.batchTimer = nil
	}
	b.batchWait.Done()
}

// doFlushLocked merges and sends all pending batches. Must be called with batchMu held.
func (b *Bridge) doFlushLocked() {
	for key, batch := range b.batchBuf {
		if len(batch.chunks) == 0 {
			continue
		}
		merged := strings.Join(batch.chunks, "")

		var toSend, remainder string
		if batch.forceFlush {
			// Oversized remainder — skip format-aware splitting
			toSend = merged
			remainder = ""
			batch.forceFlush = false
		} else {
			toSend, remainder = b.splitAtSafeBoundary(merged)
		}

		msgType := "chat:response"
		if batch.msgType == protocol.MessageTypeThought {
			msgType = "chat:thought"
		}
		b.sendMessage(Message{
			Type: msgType,
			Payload: map[string]interface{}{
				"sessionId": batch.sessionID,
				"machineId": b.config.MachineID,
				"content":   toSend,
				"protocol":  batch.protocolName,
			},
			Timestamp: time.Now().UnixMilli(),
		})
		b.logDebug("[%s] Flushed batch: session=%s, chunks=%d, sent=%d bytes, remainder=%d bytes",
			logger.ModBridge, batch.sessionID, len(batch.chunks), len(toSend), len(remainder))

		if len(remainder) > 0 {
			// Put remainder back for next flush cycle
			batch.chunks = []string{remainder}
			// If remainder alone exceeds maxBatchSize, force full flush
			// on next cycle to prevent unbounded accumulation
			if len(remainder) >= maxBatchSize {
				batch.forceFlush = true
			}
		} else {
			delete(b.batchBuf, key)
		}
	}
}

// splitAtSafeBoundary splits merged content at the last safe markdown boundary.
// Returns (safePart, remainder). If no safe cut point exists, returns (merged, "").
func (b *Bridge) splitAtSafeBoundary(merged string) (string, string) {
	if len(merged) == 0 {
		return merged, ""
	}

	cut := markdown.FindSafeCut(merged)
	if cut == 0 || cut >= len(merged) {
		// No safe cut point or entire content is safe
		return merged, ""
	}

	return merged[:cut], merged[cut:]
}

// batchTotalSize returns the total byte size of all chunks in a batch.
func batchTotalSize(batch *contentBatch) int {
	total := 0
	for _, c := range batch.chunks {
		total += len(c)
	}
	return total
}

// Message types that should NOT be buffered for offline replay.
// These are transient state that becomes stale when the connection is restored.
var noBufferTypes = map[string]bool{
	"permission:request":    true, // Session may be dead, approval has nowhere to go
	"agent:status":          true, // Stale status (thinking/streaming) misleads UI
	"session:stopped":       true, // notifyStaleSessionsStopped handles this after flush
	"tool:call":             true, // Stale tool call updates are meaningless
	"session:turn_progress": true, // A live count; the next one supersedes it
}

// bufferOffline stores a message for later delivery when the WebSocket is disconnected.
func (b *Bridge) bufferOffline(msg Message) {
	// Skip transient message types that should not be replayed
	if noBufferTypes[msg.Type] {
		return
	}

	// Skip messages older than 60 seconds — they will be stale on reconnect
	if msg.Timestamp > 0 && time.Since(time.UnixMilli(msg.Timestamp)) > 60*time.Second {
		return
	}

	b.offlineMu.Lock()
	defer b.offlineMu.Unlock()

	if len(b.offlineBuf) >= offlineMaxMessages {
		// Evict oldest half to avoid frequent trimming
		b.offlineBuf = b.offlineBuf[offlineMaxMessages/2:]
	}
	b.offlineBuf = append(b.offlineBuf, msg)

	b.logDebug("[%s] Buffered offline: %s (buf: %d)", logger.ModBridge, msg.Type, len(b.offlineBuf))
}

// flushOffline sends all buffered messages after reconnection.
func (b *Bridge) flushOffline() {
	b.offlineMu.Lock()
	msgs := b.offlineBuf
	b.offlineBuf = nil
	b.offlineMu.Unlock()

	if len(msgs) == 0 {
		return
	}
	b.logInfo("[%s] Flushing %d buffered messages", logger.ModBridge, len(msgs))
	for _, msg := range msgs {
		if err := b.sendMessage(msg); err != nil {
			b.logWarn("[%s] Failed to flush message: %s, %v", logger.ModBridge, msg.Type, err)
			// Put remaining messages back into buffer
			b.offlineMu.Lock()
			b.offlineBuf = append(b.offlineBuf, msg)
			b.offlineMu.Unlock()
			return
		}
	}
}

// WebSocket close code classification
var permanentCloseCodes = map[int]bool{
	1002: true, // Protocol Error
	1008: true, // Policy Violation
	4001: true, // Session Expired
	4003: true, // Unauthorized
}

var temporaryCloseCodes = map[int]bool{
	1001: true, // Going Away
	1005: true, // No Status Received
	1006: true, // Abnormal Closure
}

// extractCloseCode extracts the WebSocket close code from a ReadMessage error.
func (b *Bridge) extractCloseCode(err error) int {
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		return closeErr.Code
	}
	return 1006 // Default: abnormal closure
}

// isPermanentCloseCode returns true for close codes that should not trigger reconnection.
func (b *Bridge) isPermanentCloseCode(code int) bool {
	return permanentCloseCodes[code]
}

// isTemporaryCloseCode returns true for known temporary close codes.
func isTemporaryCloseCode(code int) bool {
	return temporaryCloseCodes[code]
}

func getMachineName() string {
	hostname, err := os.Hostname()
	if err != nil {
		return "Unknown Machine"
	}
	return hostname
}

// syncRulesFromAPI fetches permission rules from API and updates local config
func (b *Bridge) syncRulesFromAPI() {
	rules, err := b.apiClient.GetPermissionRules("")
	if err != nil {
		b.logWarn("[%s] Failed to sync rules from API: %v", logger.ModBridge, err)
		return
	}

	var configRules []config.AutoApprovalRule
	for _, r := range rules {
		configRules = append(configRules, config.AutoApprovalRule{
			ID:      r.ID,
			Pattern: r.Pattern,
			Tool:    r.Tool,
			Action:  r.Action,
		})
	}

	b.config.Rules = configRules
	b.rulesEngine.UpdateRules(configRules)
	if err := config.Save(b.config); err != nil {
		b.logDebug("[%s] Failed to save config after API rules sync: %v", logger.ModBridge, err)
	}
	b.logInfo("[%s] Synced %d rules from API", logger.ModBridge, len(configRules))
}

type sessionReportMetadata struct {
	project      string
	title        string
	delegationID string
}

func (b *Bridge) sessionReportMetadata(workDir string) sessionReportMetadata {
	metadata := sessionReportMetadata{project: workspace.ProjectNameForWorkDir(workDir)}
	if b.delegation == nil {
		return metadata
	}
	store := delegation.NewStore(config.ConfigDir())
	records, err := store.List()
	if err != nil {
		return metadata
	}
	for _, record := range records {
		if !delegationRecordContains(record, workDir) {
			continue
		}
		metadata.delegationID = record.ID
		if record.Project != "" {
			metadata.project = record.Project
		}
		metadata.title = record.Title
		if metadata.title == "" {
			metadata.title = record.Name
		}
		break
	}
	return metadata
}

func delegationRecordContains(record delegation.Delegation, workDir string) bool {
	if sessionPathWithin(workDir, record.Workspace) || sessionPathWithin(workDir, record.Root) {
		return true
	}
	for _, repo := range record.Repos {
		if sessionPathWithin(workDir, repo.Path) {
			return true
		}
	}
	return false
}

func sessionPathWithin(dir, root string) bool {
	if dir == "" || root == "" {
		return false
	}
	dir = sessionReportPath(dir)
	root = sessionReportPath(root)
	rel, err := filepath.Rel(root, dir)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func sessionReportPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return filepath.Clean(path)
}

func sessionTitleFromMessage(content string) string {
	title := strings.Join(strings.Fields(content), " ")
	runes := []rune(title)
	if len(runes) > 30 {
		return string(runes[:30])
	}
	return title
}

func (b *Bridge) claimSessionTitleReport(sessionID string) bool {
	b.sessionTitleReportsMu.Lock()
	defer b.sessionTitleReportsMu.Unlock()
	if b.sessionTitleReports == nil {
		b.sessionTitleReports = make(map[string]struct{})
	}
	if _, claimed := b.sessionTitleReports[sessionID]; claimed {
		return false
	}
	b.sessionTitleReports[sessionID] = struct{}{}
	return true
}

func (b *Bridge) forgetSessionTitleReport(sessionID string) {
	b.sessionTitleReportsMu.Lock()
	defer b.sessionTitleReportsMu.Unlock()
	delete(b.sessionTitleReports, sessionID)
}

func (b *Bridge) reportableCloudSession(sessionID string) bool {
	if b.sessions == nil {
		return false
	}
	sess := b.sessions.Get(sessionID)
	return sess != nil && !sess.IsLocalOnly()
}

func (b *Bridge) prepareSessionTitleReport(sessionID, content string) (string, bool) {
	title := sessionTitleFromMessage(content)
	if title == "" || b.apiClient == nil || !b.reportableCloudSession(sessionID) || !b.claimSessionTitleReport(sessionID) {
		return "", false
	}
	return title, true
}

func (b *Bridge) reportSessionTitle(sessionID, cliType, workDir, protocol, content string) {
	title, ok := b.prepareSessionTitleReport(sessionID, content)
	if !ok {
		return
	}
	go b.sendSessionTitleReport(sessionID, cliType, workDir, protocol, title)
}

func (b *Bridge) sendSessionTitleReport(sessionID, cliType, workDir, protocol, title string) {
	if !b.reportableCloudSession(sessionID) {
		return
	}
	metadata := b.sessionReportMetadata(workDir)
	if metadata.delegationID != "" {
		return
	}
	if !b.reportableCloudSession(sessionID) {
		return
	}
	err := b.apiClient.ReportSession(api.SessionReport{
		SessionID: sessionID,
		CLIType:   cliType,
		WorkDir:   workDir,
		Status:    "active",
		Protocol:  protocol,
		Project:   metadata.project,
		Title:     title,
	})
	if err != nil {
		b.logDebug("[%s] Failed to report session title to API: %v", logger.ModSession, err)
	}
}

// ReportSessionToAPI reports session status to API
func (b *Bridge) ReportSessionToAPI(sessionID, cliType, workDir, status, protocol string) {
	if b.apiClient == nil {
		return
	}
	metadata := b.sessionReportMetadata(workDir)
	err := b.apiClient.ReportSession(api.SessionReport{
		SessionID:    sessionID,
		CLIType:      cliType,
		WorkDir:      workDir,
		Status:       status,
		Protocol:     protocol,
		Project:      metadata.project,
		Title:        metadata.title,
		DelegationID: metadata.delegationID,
	})
	if err != nil {
		b.logDebug("[%s] Failed to report session to API: %v", logger.ModSession, err)
	}
}

// Message represents a WebSocket message
type Message struct {
	Type      string      `json:"type"`
	Payload   interface{} `json:"payload"`
	Timestamp int64       `json:"timestamp"`
}

// handlePromptsSync handles prompt sync from web
func (b *Bridge) handlePromptsSync(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		b.logDebug("[%s] Invalid prompts:sync payload", logger.ModBridge)
		return
	}

	machineId := getString(payload, "machineId")

	// Store prompts locally in config
	if prompts, ok := payload["prompts"]; ok {
		b.config.Prompts = prompts
		if err := config.Save(b.config); err != nil {
			b.logDebug("[%s] Failed to save config after prompts sync: %v", logger.ModBridge, err)
		}
		b.logDebug("[%s] Synced prompts to local config", logger.ModBridge)
	}

	// Send ack back
	b.sendMessage(Message{
		Type: "prompts:synced",
		Payload: map[string]interface{}{
			"machineId": machineId,
			"success":   true,
		},
		Timestamp: time.Now().UnixMilli(),
	})
}

// handleScannerToggle handles enabling/disabling the security scanner from web
func (b *Bridge) handleScannerToggle(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		return
	}
	enabled, _ := payload["enabled"].(bool)
	b.scanner.SetEnabled(enabled)
	boolVal := enabled
	b.config.ScannerEnabled = &boolVal
	if err := config.Save(b.config); err != nil {
		b.logDebug("[%s] Failed to save config after scanner toggle: %v", logger.ModBridge, err)
	}
	b.logInfo("[%s] Toggled to %v", logger.ModScanner, enabled)

	b.sendMessage(Message{
		Type: "scanner:status",
		Payload: map[string]interface{}{
			"machineId": b.config.MachineID,
			"enabled":   enabled,
		},
		Timestamp: time.Now().UnixMilli(),
	})
}

// handleScannerRulesSync handles custom scanner rules pushed from web
func (b *Bridge) handleScannerRulesSync(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		return
	}
	rulesData, ok := payload["rules"].([]interface{})
	if !ok {
		return
	}

	var defs []scanner.CustomRuleDef
	for _, r := range rulesData {
		if m, ok := r.(map[string]interface{}); ok {
			defs = append(defs, scanner.CustomRuleDef{
				ID:       getString(m, "id"),
				Pattern:  getString(m, "pattern"),
				Category: getString(m, "category"),
				Level:    getString(m, "level"),
				Title:    getString(m, "title"),
				Desc:     getString(m, "desc"),
			})
		}
	}

	// Only the user's half is replaced. The organization rules pushed by the
	// admin panel are not the user's to clear, and the settings page has no
	// idea they exist — it sends the user's list and nothing else.
	b.setUserScannerRules(defs)

	// Persist to local file — the user's rules only, for the same reason.
	if err := config.SaveScannerRules(defs); err != nil {
		b.logDebug("[%s] Failed to save scanner rules: %v", logger.ModScanner, err)
	}
	b.logInfo("[%s] Synced %d custom rules from web", logger.ModScanner, len(defs))

	b.sendMessage(Message{
		Type: "scanner:rules:synced",
		Payload: map[string]interface{}{
			"machineId": b.config.MachineID,
			"count":     len(defs),
		},
		Timestamp: time.Now().UnixMilli(),
	})
}

// getWorktreeManager returns the manager for the repository containing
// projectPath, cached by repository root so two paths inside one repo share a
// manager. An empty path yields the legacy launch-directory manager.
func (b *Bridge) getWorktreeManager(projectPath string) *workflows.WorktreeManager {
	if projectPath == "" {
		return b.worktreeManager
	}
	projectPath, _ = session.ExpandTilde(projectPath)
	m := workflows.NewWorktreeManager(projectPath)
	b.worktreeManagersMu.Lock()
	defer b.worktreeManagersMu.Unlock()
	if b.worktreeManagers == nil {
		b.worktreeManagers = map[string]*workflows.WorktreeManager{}
	}
	if cached, ok := b.worktreeManagers[m.ProjectDir()]; ok {
		return cached
	}
	b.worktreeManagers[m.ProjectDir()] = m
	return m
}

// isUserEcho reports whether a content message is the ACP user_message_chunk
// echo — the agent replaying back the user's own prompt (tagged
// meta.role == "user" in protocol/acp.go). See forwardSessionOutput for why
// such messages must not re-enter the chat:response path.
func isUserEcho(msg protocol.Message) bool {
	role, ok := msg.Meta["role"].(string)
	return ok && role == "user"
}

// handleACPQueryStatus responds with current protocol status for all sessions
func (b *Bridge) handleACPQueryStatus(msg Message) {
	b.logDebug("[%s] Received ACP status query", logger.ModSession)

	// add-local-delegation 5.6: the cloud may not hear of a delegated session,
	// so the list leaves the local-only ones out.
	sessions := b.sessions.ListWithCloudOutlet()
	sessionInfos := make([]map[string]interface{}, 0, len(sessions))
	hasACP := false

	for _, sess := range sessions {
		proto := sess.GetProtocolName()
		if proto == "acp" {
			hasACP = true
		}

		var capabilities []string
		if sess.Protocol != nil {
			adapter := sess.Protocol.GetAdapter()
			if adapter != nil {
				capabilities = adapter.Capabilities()
			}
		}

		sessionInfos = append(sessionInfos, map[string]interface{}{
			"id":           sess.ID,
			"cliType":      sess.CLIType,
			"protocol":     proto,
			"status":       sess.Status,
			"capabilities": capabilities,
			"createdAt":    sess.CreatedAt.Format(time.RFC3339),
		})
	}

	b.sendMessage(Message{
		Type: "acp:status",
		Payload: map[string]interface{}{
			"machineId":   b.config.MachineID,
			"supportsAcp": hasACP,
			"sessions":    sessionInfos,
		},
		Timestamp: time.Now().UnixMilli(),
	})
}

// handleMCPSync syncs MCP server configurations from Web dashboard
func (b *Bridge) handleMCPSync(msg Message) {
	payload, ok := msg.Payload.(map[string]interface{})
	if !ok {
		return
	}

	if b.mcpManager == nil {
		b.logDebug("[%s] MCP manager not initialized, skipping sync", logger.ModBridge)
		return
	}

	serversRaw, ok := payload["servers"]
	if !ok {
		return
	}

	// Convert to JSON and back to typed struct
	data, err := json.Marshal(serversRaw)
	if err != nil {
		b.logError("[%s] Failed to marshal MCP servers: %v", logger.ModBridge, err)
		return
	}

	var servers map[string]struct {
		Command string            `json:"command"`
		Args    []string          `json:"args,omitempty"`
		Env     map[string]string `json:"env,omitempty"`
		Enabled bool              `json:"enabled"`
	}
	if err := json.Unmarshal(data, &servers); err != nil {
		b.logError("[%s] Failed to unmarshal MCP servers: %v", logger.ModBridge, err)
		return
	}

	// Import into MCP manager
	for name, s := range servers {
		b.mcpManager.AddServer(name, mcpPkg.ServerConfig{
			Command: s.Command,
			Args:    s.Args,
			Env:     s.Env,
			Enabled: s.Enabled,
		})
	}

	b.logInfo("[%s] MCP config synced: %d servers", logger.ModBridge, len(servers))

	b.sendMessage(Message{
		Type: "mcp:synced",
		Payload: map[string]interface{}{
			"machineId": b.config.MachineID,
			"count":     len(servers),
		},
		Timestamp: time.Now().UnixMilli(),
	})
}

// handleMCPList responds with current MCP server configurations
func (b *Bridge) handleMCPList(msg Message) {
	if b.mcpManager == nil {
		b.sendMessage(Message{
			Type: "mcp:list_response",
			Payload: map[string]interface{}{
				"machineId": b.config.MachineID,
				"servers":   map[string]interface{}{},
			},
			Timestamp: time.Now().UnixMilli(),
		})
		return
	}

	servers := b.mcpManager.ListServers()
	b.sendMessage(Message{
		Type: "mcp:list_response",
		Payload: map[string]interface{}{
			"machineId": b.config.MachineID,
			"servers":   servers,
		},
		Timestamp: time.Now().UnixMilli(),
	})
}

func toFallbackConfigs(mf []config.ModelFallback) []session.FallbackConfig {
	out := make([]session.FallbackConfig, len(mf))
	for i, f := range mf {
		out[i] = session.FallbackConfig{CLIType: f.CLIType, Fallback: f.Fallback, OnError: f.OnError}
	}
	return out
}

// loopCallKey extracts the (tool name, input fingerprint) pair loop detection
// counts. Progress updates for an already-announced call carry only an id
// (empty name and input) and must not count as another invocation; counting
// them reported phantom loops on prod 2026-10-16.
func loopCallKey(content interface{}) (name, inputKey string, ok bool) {
	var tc protocol.ToolCall
	switch v := content.(type) {
	case protocol.ToolCall:
		tc = v
	case *protocol.ToolCall:
		if v == nil {
			return "", "", false
		}
		tc = *v
	default:
		return "", "", false
	}
	if tc.Name == "" || (tc.Status != "" && tc.Status != "pending") {
		return "", "", false
	}
	raw, _ := json.Marshal(tc.Input)
	// An engine that announces a call before its arguments are known (Claude's
	// ACP sends an empty rawInput, filled in by later updates) gives every call
	// of a tool the same fingerprint; counting those would flag any run of
	// five distinct commands as a loop.
	if k := string(raw); k == "null" || k == "{}" || k == "[]" || k == `""` {
		return "", "", false
	}
	return tc.Name, string(raw), true
}
