package session

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/agents"
	"github.com/binoctal/open-agents-bridge/internal/logger"
	"github.com/binoctal/open-agents-bridge/internal/protocol"
	"github.com/binoctal/open-agents-bridge/internal/replay"
	"github.com/binoctal/open-agents-bridge/internal/updater"
	"github.com/google/uuid"
)

// CreateWithIDAndSize creates a new session with a specific ID and terminal size.
// The session is registered in the manager's map under a short lock, and the
// potentially slow Connect() call runs outside the lock to avoid blocking
// other session operations (Get, Stop, etc.) for up to 60 seconds.
func (m *Manager) CreateWithIDAndSize(cliType, workDir, sessionID string, cols, rows int, permissionMode string) (*Session, error) {
	return m.createSession(cliType, workDir, sessionID, cols, rows, permissionMode, nil, nil)
}

// StartTaskSession creates a workflow task session. The task identity
// (JobID/TaskID, session ID == task ID) is written when the session is
// registered, and the task-pool admission check runs under the same lock, so
// "is there a free task slot" and "occupy it" are one atomic step: concurrent
// dispatch and queue drain cannot both claim the last slot, and a session in
// Connect() already counts as a task session. Returns ErrTaskPoolFull when
// MaxConcurrent task sessions are active; the caller queues the task.
func (m *Manager) StartTaskSession(cliType, workDir, taskID, jobID string, cols, rows int, permissionMode string) (*Session, error) {
	return m.createSession(cliType, workDir, taskID, cols, rows, permissionMode, &taskSpec{jobID: jobID}, nil)
}

// local, when non-nil, marks a local-only (delegated) session: it brings
// its own identity, keeps no I/O log or replay recording, and is never given
// an outlet to the cloud. Exactly one of task and local is non-nil, or neither.
func (m *Manager) createSession(cliType, workDir, sessionID string, cols, rows int, permissionMode string, task *taskSpec, local *delegatedSpec) (*Session, error) {
	// Use provided sessionID or generate a new one
	if sessionID == "" {
		sessionID = uuid.New().String()
	}
	if permissionMode == "" {
		permissionMode = "default"
	}
	// Capture the profile env before any replace path fires the removal
	// callback (which may drop the session->profile binding).
	m.mu.RLock()
	resolver := m.envResolver
	m.mu.RUnlock()
	var profileEnv map[string]string
	// A delegated session's identity arrives computed (local.env); the
	// profile resolver belongs to cloud sessions.
	if resolver != nil && local == nil {
		profileEnv = resolver(sessionID)
	}

	// Expand `~`/`~/...` to the machine home directory before the path reaches
	// os/exec: cmd.Dir would otherwise chdir into a literal "~" directory and
	// surface as a misleading "fork/exec <cmd>: no such file or directory".
	// This is the single choke point for every creation call site (bridge
	// session:start, auto-recreate, resume-with-context, tasks).
	if workDir == "" {
		workDir = "."
	}
	workDir, err := ExpandTilde(workDir)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve workDir %q home directory: %w", workDir, err)
	}
	if _, err := os.Stat(workDir); err != nil {
		return nil, fmt.Errorf("workDir does not exist: %s", workDir)
	}

	// --- Phase 1: map operations under lock (fast) ---
	m.mu.Lock()

	if existingSess, exists := m.sessions[sessionID]; exists {
		if local != nil {
			m.mu.Unlock()
			return nil, fmt.Errorf("session %s already exists; a delegated session never takes over another session", sessionID)
		}
		logger.Info("[%s] Session %s already exists, attempting recovery...", logger.ModSession, sessionID)
		logger.Debug("[%s] Existing: cliType=%s, workDir=%s, status=%s, created=%v",
			logger.ModSession, existingSess.CLIType, existingSess.WorkDir, existingSess.Status, existingSess.CreatedAt)
		logger.Debug("[%s] New request: cliType=%s, workDir=%s, permMode=%s",
			logger.ModSession, cliType, workDir, permissionMode)

		if m.canResumeSession(existingSess, cliType, workDir) {
			logger.Info("[%s] RESUMING existing session %s", logger.ModSession, sessionID)
			logger.Debug("[%s] Protocol: %s (still connected)", logger.ModSession, existingSess.Protocol.GetProtocolName())
			logger.Debug("[%s] Status: %s", logger.ModSession, existingSess.Status)
			logger.Debug("[%s] History preserved!", logger.ModSession)
			existingSess.LastActiveAt = time.Now()
			m.mu.Unlock()
			m.syncResumedMode(existingSess, permissionMode)
			return existingSess, nil
		}

		if existingSess.Status == "active" && existingSess.Protocol != nil && !existingSess.Protocol.IsConnected() {
			m.mu.Unlock()
			logger.Info("[%s] Attempting to reconnect session %s", logger.ModSession, sessionID)
			if err := existingSess.Protocol.Reconnect(existingSess.Config); err == nil {
				logger.Info("[%s] Successfully reconnected session %s", logger.ModSession, sessionID)
				existingSess.LastActiveAt = time.Now()
				return existingSess, nil
			}
			logger.Warn("[%s] Reconnection failed for session %s", logger.ModSession, sessionID)
			m.mu.Lock()
		}

		logger.Warn("[%s] Cannot resume session %s, replacing it", logger.ModSession, sessionID)
		logger.Warn("[%s] Reason: Protocol disconnected or incompatible parameters", logger.ModSession)
		if existingSess.Protocol != nil {
			logger.Debug("[%s] Disconnecting old protocol connection", logger.ModSession)
			existingSess.Protocol.Disconnect()
		}
		existingSess.Status = "replaced"
		delete(m.sessions, sessionID)
		m.notifyRemoved(sessionID)
		logger.Info("[%s] Old session cleaned up and removed", logger.ModSession)
	} else {
		logger.Info("[%s] Creating new session: ID=%s, cliType=%s, workDir=%s",
			logger.ModSession, sessionID, cliType, workDir)
	}

	if task != nil && m.activeTaskCountLocked(sessionID) >= m.maxConcurrent {
		m.mu.Unlock()
		return nil, ErrTaskPoolFull
	}

	protocolMgr := protocol.NewManager()
	if m.testProtocolMgrHook != nil {
		m.testProtocolMgrHook(protocolMgr)
	}
	sess := &Session{
		ID:             sessionID,
		CLIType:        cliType,
		WorkDir:        workDir,
		PermissionMode: permissionMode,
		Status:         "active",
		Protocol:       protocolMgr,
		CreatedAt:      time.Now(),
		ioLogger:       m.ioLogger,
		connecting:     true,
	}
	if task != nil {
		sess.JobID = task.jobID
		sess.TaskID = sessionID
		sess.StartedAt = time.Now()
	}
	if local != nil {
		// No I/O log: what a delegated session says stays with the delegation
		// subsystem, which keeps its own local records.
		sess.ioLogger = nil
		sess.localOnly = &localOnlyMarker{delegationID: local.delegationID, role: local.role}
	}

	logger.Debug("[%s] Setting up message callback for session %s", logger.ModSession, sessionID)
	protocolMgr.Subscribe(func(msg protocol.Message) {
		logger.Debug("[%s] Message received: type=%s", logger.ModSession, msg.Type)
		if sess.ioLogger != nil {
			switch msg.Type {
			case protocol.MessageTypeContent:
				if sess.ioLogger.ShouldLog("agent_message") {
					sess.ioLogger.Log(sess.ID, "output", "agent_message", msg.Content)
				}
			case protocol.MessageTypeThought:
				if sess.ioLogger.ShouldLog("agent_thought") {
					sess.ioLogger.Log(sess.ID, "output", "agent_thought", msg.Content)
				}
			case protocol.MessageTypeToolCall:
				if sess.ioLogger.ShouldLog("tool_call") {
					sess.ioLogger.Log(sess.ID, "output", "tool_call", msg.Content)
				}
			}
		}
		if sess.IsTaskSession() && msg.Type == protocol.MessageTypeContent {
			if content, ok := msg.Content.(string); ok {
				sess.Output = append(sess.Output, []byte(content)...)
			}
		}
		if m.outputCallback != nil {
			m.outputCallback(sess.ID, msg)
		}
	})

	// Register session to map EARLY so it's visible while Connect() is in progress
	m.sessions[sess.ID] = sess
	m.mu.Unlock()
	// --- End of locked phase ---
	if task != nil && m.testHookTaskRegistered != nil {
		m.testHookTaskRegistered()
	}

	// --- Phase 2: Connect() outside lock (may block up to 60s for ACP handshake) ---
	spec, err := m.getCLICommand(cliType)
	if err != nil {
		return nil, m.dropCreating(sess, task != nil, err)
	}
	var config protocol.AdapterConfig
	switch {
	case spec.ACP != nil:
		command, args := spec.ACP.Command, spec.ACP.Args
		// Provisioned agents win: zero network, zero npx, ~1s cold start.
		// ResolveExec returns nil for types without a provisioning spec or
		// when the install is missing/stale — then try one synchronous
		// install (flock-guarded, the startup goroutine usually already
		// finished) before falling back to the pinned-npx command.
		if exe := agents.ResolveExec(cliType); exe != nil {
			command, args = exe.Command()
		} else if err := agents.EnsureInstalled(cliType); err == nil {
			if exe := agents.ResolveExec(cliType); exe != nil {
				command, args = exe.Command()
			}
		} else {
			logger.Debug("[%s] agent provisioning unavailable for %s, using pinned npx path: %v", logger.ModSession, cliType, err)
		}
		config = protocol.AdapterConfig{
			WorkDir: workDir,
			Command: command,
			Args:    args,
			Cols:    cols,
			Rows:    rows,
			// The ACP adapter reads this to gate terminal commands on user
			// approval (modes without explicit auto-approval; see acp.go).
			PermissionMode: permissionMode,
			// PTY fallback is only legal when the type declares a PTY-
			// equivalent command. Known ACP-only wrappers must fail loud
			// instead (see CLICommandSpec).
			PTYFallbackAllowed: spec.PTY != nil,
		}
	case spec.PTY != nil:
		config = protocol.AdapterConfig{
			WorkDir:        workDir,
			Command:        spec.PTY.Command,
			Args:           spec.PTY.Args,
			Cols:           cols,
			Rows:           rows,
			PermissionMode: permissionMode,
			ForceProtocol:  "pty",
		}
	default:
		return nil, m.dropCreating(sess, task != nil, fmt.Errorf("cliType %q has no usable command declaration", cliType))
	}
	if cliType == "claude" || cliType == "claude-pty" {
		config.CustomEnv = map[string]string{"CLAUDECODE": ""}
	}
	if local != nil {
		applyDelegated(&config, local)
	} else {
		m.applyPermissionMode(permissionMode, cliType, &config)
		mergeProfileEnv(&config, profileEnv, sessionID)
	}

	// engine-explicit-auth: judge the isolated config dir's OAuth credentials
	// at creation time (a dead file is removed here). Never blocking — the
	// verdict rides out as an auth_required pre-warning while the session
	// starts normally, because the first two identity tiers (project settings
	// env, bridge-injected env) may make the stale credentials irrelevant.
	// A delegated session has none of this: no shared config dir (so no
	// credential verdict) and no fallback to the host login.
	if local == nil && cliType == "claude" {
		if dir, err := claudeACPSharedDir(); err == nil {
			if h := CheckCredentialHealth(dir, time.Now()); h != CredentialMissing {
				if m.credentialHealthCallback != nil {
					m.credentialHealthCallback(sess.ID, h)
				}
			}
			// Global fallback: no identity anywhere → use the host login live.
			applyHostIdentityFallback(&config, workDir, dir)
		} else {
			logger.Warn("[%s] credential health check skipped, mode dir unavailable: %v", logger.ModSession, err)
		}
	}

	// Replay recording (G17): when enabled, hand the protocol manager a
	// per-session recorder before Connect so the ACP adapter mirrors raw
	// wire frames to <replayDir>/<sessionID>.jsonl. Creation failure is
	// fail-loud — a requested recording that silently writes nothing is
	// exactly the defect class this feature exists to catch.
	if m.replayDir != "" && local == nil {
		rec, err := replay.NewRecorder(
			filepath.Join(m.replayDir, sessionID+".jsonl"),
			replay.Header{
				CLIType:        cliType,
				AdapterVersion: updater.Version,
				Recipe:         os.Getenv("OA_REPLAY_RECIPE"),
			},
		)
		if err != nil {
			return nil, m.dropCreating(sess, task != nil, fmt.Errorf("replay recording setup: %w", err))
		}
		protocolMgr.SetRecorder(rec)
	}

	if err := protocolMgr.Connect(config); err != nil {
		// Connect failed — remove from map
		return nil, m.dropCreating(sess, task != nil, err)
	}

	sess.Config = config
	sess.LastActiveAt = time.Now()

	// Connect finished — the session is now live for cleanup purposes
	// (StopDead skips connecting sessions). The Connect-failure paths above
	// delete the session outright, so they never leave a connecting flag
	// behind.
	m.mu.Lock()
	if task != nil && m.sessions[sess.ID] != sess {
		// The engine finished starting after the task session went away. The
		// session has been visible — and stoppable — the whole time Connect()
		// ran, and the stop could not reach the engine: Protocol.Disconnect()
		// is a no-op until the handshake assigns the adapter. Handed back
		// anyway, the launch path would start a task nobody tracks — no
		// terminal, an engine outside the pool. Disconnect it here; a newer
		// dispatch of the same task owns the id now and must not be touched.
		m.mu.Unlock()
		_ = protocolMgr.Disconnect()
		return nil, ErrStoppedWhileStarting
	}
	sess.connecting = false
	m.mu.Unlock()

	logger.Info("[%s] Session %s connected using protocol: %s", logger.ModSession, sessionID, protocolMgr.GetProtocolName())
	logger.Debug("[%s] Config stored for reconnection capability", logger.ModSession)
	logger.Info("[%s] Session created successfully", logger.ModSession)
	logger.Debug("[%s] ID: %s", logger.ModSession, sessionID)
	logger.Debug("[%s] CLI Type: %s", logger.ModSession, cliType)
	logger.Debug("[%s] Protocol: %s", logger.ModSession, protocolMgr.GetProtocolName())
	return sess, nil
}

// dropCreating removes a session whose creation is failing and returns the
// error to hand back. Plain sessions are dropped unconditionally. A task
// session is dropped only while it is still the registered one: it has been
// visible — and stoppable — since the locked phase, and a stop in between
// already removed it and fired the exit callback. Such a task session yields
// ErrStoppedWhileStarting instead of its creation error, so the caller
// reports nothing more for it — and whatever is registered under its id now,
// a newer dispatch of the same task, stays untouched.
func (m *Manager) dropCreating(sess *Session, isTask bool, cause error) error {
	m.mu.Lock()
	if current := m.sessions[sess.ID]; isTask && current != sess {
		m.mu.Unlock()
		return ErrStoppedWhileStarting
	}
	delete(m.sessions, sess.ID)
	m.mu.Unlock()
	m.notifyRemoved(sess.ID)
	return cause
}

// syncResumedMode brings a resumed session to the requested permission mode.
// The recorded mode is only changed once the engine really runs it: writing it
// without applying made a later session:spec_update look like a no-op, so the
// bridge reported a mode the engine never enforced.
func (m *Manager) syncResumedMode(sess *Session, mode string) {
	if mode == "" || mode == sess.PermissionMode {
		return
	}
	acp, isACP := sess.Protocol.GetAdapter().(*protocol.ACPAdapter)
	if sess.CLIType != "claude" || !isACP {
		logger.Debug("[%s] Resume of %s keeps mode %s (engine cannot switch to %s in place)", logger.ModSession, sess.ID, sess.PermissionMode, mode)
		return
	}
	if err := acp.SetMode(ClaudeACPModeID(mode), mode); err != nil {
		logger.Warn("[%s] Resume of %s could not apply mode %s: %v", logger.ModSession, sess.ID, mode, err)
		return
	}
	sess.PermissionMode = mode
}
