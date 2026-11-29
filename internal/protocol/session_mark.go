package protocol

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/logger"
)

// SessionMarkEnv is the name of the variable a delegated session's engine is
// started with. Its value belongs to that one session, and every process the
// session starts inherits it — a shell the engine runs, a command detached
// with nohup or setsid, what those start in turn. That is what tells the
// session's processes apart when it ends: measured with the real Claude Code
// engine (2026-11-29), its shell tool runs commands in the engine's own
// process tree, outside any process group the bridge controls, and one
// started with `nohup … &` outlived the session.
const SessionMarkEnv = "OPEN_AGENTS_SESSION_MARK"

// newSessionMark makes a value no other session, bridge run or user has.
func newSessionMark() (string, error) {
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// launchEnv is the environment the engine's process is started with: the
// bridge's own, what the configuration adds on top, and for a delegated
// session a mark nothing else has. A mark the bridge's own environment
// carries is never passed on. logDir is where the adapter writes its host
// log (config.AdapterLogDir); it is created when it does not exist.
func (a *ACPAdapter) launchEnv(config AdapterConfig, logDir string) []string {
	env := withoutEnv(os.Environ(), SessionMarkEnv)

	// Add custom env vars
	for k, v := range config.Env {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}

	// Route the claude-agent-acp adapter's host log to a file (see
	// config.AdapterLogDir). Kept BEFORE the CustomEnv pass so an explicit
	// CustomEnv entry can still override or unset it.
	if os.MkdirAll(logDir, 0o755) == nil {
		env = append(env, "CLAUDE_AGENT_LOGS="+logDir)
	}
	// Handle CustomEnv - empty value means unset the variable
	for k, v := range config.CustomEnv {
		if v == "" {
			env = withoutEnv(env, k)
		} else {
			env = append(env, fmt.Sprintf("%s=%s", k, v))
		}
	}

	// Set polling mode for file watchers to avoid ENOSPC (inotify watch limit)
	// This prevents CLI tools using chokidar from crashing when the system
	// has too many inotify watches (common on Linux with limited fs.inotify.max_user_watches)
	env = append(env,
		"CHOKIDAR_USEPOLLING=true",
		"CHOKIDAR_INTERVAL=1000",
	)

	// Last, so that nothing the bridge inherited or a profile set under the
	// same name can stand in for it.
	if a.sessionMark != "" {
		env = append(env, SessionMarkEnv+"="+a.sessionMark)
	}
	return env
}

// withoutEnv returns env without the variable name.
func withoutEnv(env []string, name string) []string {
	prefix := name + "="
	kept := make([]string, 0, len(env))
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			kept = append(kept, entry)
		}
	}
	return kept
}

// endDescendants ends the processes the session left outside the engine's
// process tree — a command the engine detached with nohup, setsid or the
// like — once that tree is gone. Only a delegated session has a mark to find
// them by. Where another process's environment cannot be read (sweepMarked)
// this finds nothing, and a process that drops the mark from its own
// environment is no longer found either: it is no sandbox.
func (a *ACPAdapter) endDescendants() {
	mark := a.sessionMark
	if mark == "" {
		return
	}
	a.sessionMark = ""
	if ended := sweepMarked(SessionMarkEnv + "=" + mark); ended > 0 {
		logger.Info("[%s] Ended %d process(es) the session left behind", logger.ModACP, ended)
	}
}
