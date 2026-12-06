package session

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// fakeAgentScript is a minimal ACP agent: it answers the handshake, creates
// one session, accepts any mode and writes its environment to the file named
// by FAKE_ENV_DUMP (when set). It never speaks unless asked.
const fakeAgentScript = `#!/bin/sh
if [ -n "$FAKE_ENV_DUMP" ]; then env > "$FAKE_ENV_DUMP"; fi
while IFS= read -r line; do
	if [ -n "$FAKE_AGENT_FRAMES" ]; then printf '%s\n' "$line" >> "$FAKE_AGENT_FRAMES"; fi
	id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
	case "$line" in
	*'"method":"initialize"'*) result='{"protocolVersion":1,"agentCapabilities":{},"agentInfo":{"name":"fake-agent","version":"0"}}' ;;
	*'"method":"session/new"'*) result='{"sessionId":"fake-1","modes":{"currentModeId":"default"}}' ;;
	*'"method":"session/set_mode"'*) result='{}' ;;
	*) continue ;;
	esac
	printf '{"jsonrpc":"2.0","id":"%s","result":%s}\n' "$id" "$result"
done
`

// installFakeAgent points the "replay" session type at the fake agent.
func installFakeAgent(t *testing.T) *Manager {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "fake-agent.sh")
	if err := os.WriteFile(path, []byte(fakeAgentScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OA_REPLAY_SHIM", path)
	t.Setenv("OA_REPLAY_SHIM_ARGS", "")
	t.Setenv("OA_REPLAY_SCRIPT", "")
	m := NewManager()
	// A fake that does not answer must fail quickly, not after a minute.
	m.testProtocolMgrHook = func(pm *protocol.Manager) {
		pm.SetACPHandshakeTimeout(10 * time.Second)
	}
	return m
}

// readEnvFile parses the "NAME=value" lines the fake agent wrote.
func readEnvFile(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open env dump: %v", err)
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if i := strings.IndexByte(sc.Text(), '='); i > 0 {
			out[sc.Text()[:i]] = sc.Text()[i+1:]
		}
	}
	return out
}

// A delegated session is local-only from the moment it exists, keeps its
// mark, and stays out of the enumeration the cloud hears about — while still
// counting as a session of the machine.
func TestDelegatedSessionIsLocalOnlyAndOutOfTheCloudEnumeration(t *testing.T) {
	m := installFakeAgent(t)
	// The bridge's output callback: the one place a delegated session's
	// messages arrive. Every frame is kept with its session id.
	type frame struct {
		id  string
		msg protocol.Message
	}
	frames := make(chan frame, 256)
	m.SetOutputCallback(func(id string, msg protocol.Message) {
		select {
		case frames <- frame{id: id, msg: msg}:
		default:
		}
	})

	sess, err := m.StartDelegatedSession(DelegatedSessionSpec{
		DelegationID: "dl-a1b2c3", Role: "implementer", WorkDir: t.TempDir(),
		CLIType: "replay", PermissionMode: "default", EngineModeID: "default",
	})
	if err != nil {
		t.Fatalf("StartDelegatedSession: %v", err)
	}
	defer m.Stop(sess.ID)

	// The session is exposed (idle, carrying the engine's session id) before
	// any prompt exists. The frame may have arrived while Connect was still
	// running, so the buffer is scanned as well as waited on.
	sawIdle := false
	deadline := time.Now().Add(10 * time.Second)
	for !sawIdle && time.Now().Before(deadline) {
		select {
		case f := <-frames:
			if f.id != sess.ID || f.msg.Type != protocol.MessageTypeStatus || f.msg.Content != protocol.StatusIdle {
				continue
			}
			if sid, _ := f.msg.Meta["sessionId"].(string); sid != "" {
				sawIdle = true
			}
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !sawIdle {
		t.Fatal("the delegated session was not exposed as idle")
	}

	if !sess.IsLocalOnly() {
		t.Fatal("a delegated session must be local-only")
	}
	id, role, ok := sess.LocalOnlyRef()
	if !ok || id != "dl-a1b2c3" || role != "implementer" {
		t.Fatalf("LocalOnlyRef = %q %q %v", id, role, ok)
	}
	if sess.TaskID != "" || sess.JobID != "" || sess.IsTaskSession() {
		t.Error("a delegated session is never registered as a task session")
	}
	if sess.ioLogger != nil {
		t.Error("a delegated session keeps no I/O log")
	}
	if !m.IsLocalOnly(sess.ID) {
		t.Error("IsLocalOnly must know the session")
	}
	if m.IsLocalOnly("no-such-session") {
		t.Error("an unknown session is not local-only")
	}
	if got := len(m.List()); got != 1 {
		t.Errorf("List = %d sessions, want 1 (delegated sessions are sessions)", got)
	}
	if got := len(m.ListWithCloudOutlet()); got != 0 {
		t.Errorf("ListWithCloudOutlet = %d sessions, want 0", got)
	}
	if got := m.Count(); got != 1 {
		t.Errorf("Count = %d, want 1: delegated sessions count toward active sessions", got)
	}
	if got := m.ActiveTaskCount(); got != 0 {
		t.Errorf("ActiveTaskCount = %d, want 0: a delegated session takes no task-pool slot", got)
	}
}

// The mark of a local-only session survives every read: it is written once
// at creation and nothing clears it.
func TestLocalOnlyMarkIsNotClearedByOrdinarySessionCalls(t *testing.T) {
	m := installFakeAgent(t)
	sess, err := m.StartDelegatedSession(DelegatedSessionSpec{
		DelegationID: "dl-a1b2c3", Role: "reviewer", WorkDir: t.TempDir(),
		CLIType: "replay", PermissionMode: "plan", EngineModeID: "plan",
	})
	if err != nil {
		t.Fatalf("StartDelegatedSession: %v", err)
	}
	for i := 0; i < 3; i++ {
		_ = m.Get(sess.ID)
		_ = m.List()
		_ = m.ActiveCount()
		_ = sess.GetProtocolName()
		if !sess.IsLocalOnly() || !m.IsLocalOnly(sess.ID) {
			t.Fatalf("mark lost after ordinary calls (round %d)", i)
		}
	}
	m.Stop(sess.ID)
	// Stopping removes the session from the manager; the mark on the object
	// itself is never cleared — nothing can turn it into a cloud session.
	if m.Get(sess.ID) != nil || m.Count() != 0 {
		t.Error("a stopped session is gone from the manager")
	}
	if !sess.IsLocalOnly() {
		t.Error("stopping must clear the session from the manager, not the mark")
	}
}

// The child's environment is what the launch function produced on top of the
// bridge process environment: nothing of the shared config dir, nothing of
// the host login, no replay recording.
func TestDelegatedSessionEnvironmentIsTheLaunchEnvironment(t *testing.T) {
	// The terminal guard must not reach the engine — but a process
	// environment that already carries it (the verify environment does)
	// would have the inheritance assertion below hand it to the child, and
	// the two assertions contradict each other. Drop it for this test;
	// t.Setenv restores what was there when the test ends.
	for _, name := range []string{"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0"} {
		if orig, ok := os.LookupEnv(name); ok {
			t.Setenv(name, orig)
			os.Unsetenv(name)
		}
	}
	m := installFakeAgent(t)
	replayDir := t.TempDir()
	m.SetReplayDir(replayDir)
	// A resolver and a credential callback exist — a delegated session must
	// not touch either.
	resolved := 0
	m.SetEnvResolver(func(string) map[string]string {
		resolved++
		return map[string]string{"FROM_PROFILE_RESOLVER": "1"}
	})
	healthCalls := 0
	m.SetCredentialHealthCallback(func(string, CredentialHealth) { healthCalls++ })

	dump := filepath.Join(t.TempDir(), "env.txt")
	launch := map[string]string{
		"X_PROFILE_VAR":           "from-profile",
		"X_MODEL_PIN":             "glm-5.4",
		"CLAUDE_CONFIG_DIR":       filepath.Join(t.TempDir(), "private-config"),
		"CLAUDE_AGENT_LOGS":       filepath.Join(t.TempDir(), "private-log"),
		"FAKE_ENV_DUMP":           dump,
		"CLAUDE_CODE_USE_BEDROCK": "",
	}
	terminalEnv := []string{"PATH=/usr/bin", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0=/hooks/delegate"}
	sess, err := m.StartDelegatedSession(DelegatedSessionSpec{
		DelegationID: "dl-a1b2c3", Role: "implementer", WorkDir: t.TempDir(),
		CLIType: "replay", PermissionMode: "default", EngineModeID: "default",
		Env: launch, TerminalEnv: terminalEnv,
	})
	if err != nil {
		t.Fatalf("StartDelegatedSession: %v", err)
	}
	defer m.Stop(sess.ID)

	got := readEnvFile(t, dump)
	if got["X_PROFILE_VAR"] != "from-profile" || got["X_MODEL_PIN"] != "glm-5.4" {
		t.Errorf("profile variables did not reach the child: %v", got)
	}
	if want := launch["CLAUDE_CONFIG_DIR"]; got["CLAUDE_CONFIG_DIR"] != want {
		t.Errorf("CLAUDE_CONFIG_DIR = %q, want the private dir %q", got["CLAUDE_CONFIG_DIR"], want)
	}
	if strings.Contains(got["CLAUDE_CONFIG_DIR"], "claude-acp-config") {
		t.Error("a delegated session must not use the shared config dir")
	}
	if _, ok := got["FROM_PROFILE_RESOLVER"]; ok {
		t.Error("the profile resolver belongs to cloud sessions")
	}
	if resolved != 0 {
		t.Errorf("resolver called %d times", resolved)
	}
	if healthCalls != 0 {
		t.Errorf("credential health callback called %d times", healthCalls)
	}
	if _, ok := got["CLAUDE_CODE_USE_BEDROCK"]; ok {
		t.Error("an empty value unsets the variable")
	}
	for _, k := range []string{"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s guards terminal commands only and must not be in the engine's environment", k)
		}
	}
	// The bridge process environment is inherited underneath.
	for _, kv := range os.Environ() {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if _, ok := launch[name]; ok {
			continue
		}
		if _, ok := got[name]; !ok {
			t.Errorf("bridge process variable %s missing from the child", name)
		}
	}

	cfg := sess.Config
	if !cfg.Delegated {
		t.Error("AdapterConfig.Delegated must be set")
	}
	if cfg.ACPModeID != "default" {
		t.Errorf("ACPModeID = %q, want the engine mode pin", cfg.ACPModeID)
	}
	if strings.Join(cfg.TerminalEnv, "\n") != strings.Join(terminalEnv, "\n") {
		t.Errorf("TerminalEnv = %v", cfg.TerminalEnv)
	}
	entries, _ := os.ReadDir(replayDir)
	if len(entries) != 0 {
		t.Errorf("a delegated session must not be recorded for replay, found %v", entries)
	}
}

// Only the two approval-keeping modes exist for delegated sessions.
func TestDelegatedSessionRefusesModesThatAutoApprove(t *testing.T) {
	m := NewManager()
	for _, mode := range []string{"accept-edits", "accept-all", "bypassPermissions", "", "Default"} {
		_, err := m.StartDelegatedSession(DelegatedSessionSpec{
			DelegationID: "dl-a1b2c3", Role: "implementer", WorkDir: t.TempDir(),
			CLIType: "replay", PermissionMode: mode,
		})
		if err == nil {
			t.Errorf("mode %q must be refused", mode)
		}
	}
	for _, spec := range []DelegatedSessionSpec{
		{WorkDir: t.TempDir(), CLIType: "replay", PermissionMode: "default"},
		{DelegationID: "dl-a1b2c3", WorkDir: t.TempDir(), CLIType: "replay", PermissionMode: "default"},
	} {
		if _, err := m.StartDelegatedSession(spec); err == nil {
			t.Errorf("%+v must be refused: delegation id and role are required", spec)
		}
	}
	if m.Count() != 0 {
		t.Errorf("refused creations must leave no session behind, got %d", m.Count())
	}
}

// A delegated session never takes over another session, cloud or delegated.
func TestDelegatedSessionNeverTakesOverAnotherSession(t *testing.T) {
	m := installFakeAgent(t)
	first, err := m.StartDelegatedSession(DelegatedSessionSpec{
		DelegationID: "dl-a1b2c3", Role: "implementer", WorkDir: t.TempDir(),
		CLIType: "replay", PermissionMode: "default", EngineModeID: "default",
	})
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	defer m.Stop(first.ID)
	_, err = m.StartDelegatedSession(DelegatedSessionSpec{
		DelegationID: "dl-zzz999", Role: "reviewer", WorkDir: t.TempDir(),
		CLIType: "replay", PermissionMode: "plan", SessionID: first.ID,
	})
	if err == nil {
		t.Fatal("creating a delegated session under an existing id must fail")
	}
	if again := m.Get(first.ID); again != first || !again.IsLocalOnly() {
		t.Error("the existing session must be untouched")
	}
	if id, _, _ := first.LocalOnlyRef(); id != "dl-a1b2c3" {
		t.Errorf("existing session's mark changed to %q", id)
	}
	if len(m.ListWithCloudOutlet()) != 0 {
		t.Error("a failed creation must not leave a session the cloud sees")
	}
}

// A cloud session created after a delegated one is not local-only.
func TestCloudSessionNextToDelegatedOneIsNotLocalOnly(t *testing.T) {
	m := installFakeAgent(t)
	local, err := m.StartDelegatedSession(DelegatedSessionSpec{
		DelegationID: "dl-a1b2c3", Role: "acceptor", WorkDir: t.TempDir(),
		CLIType: "replay", PermissionMode: "plan", EngineModeID: "plan",
	})
	if err != nil {
		t.Fatalf("delegated: %v", err)
	}
	defer m.Stop(local.ID)
	cloud, err := m.CreateWithIDAndSize("replay", t.TempDir(), "cloud-1", 120, 30, "default")
	if err != nil {
		t.Fatalf("cloud: %v", err)
	}
	defer m.Stop(cloud.ID)
	if cloud.IsLocalOnly() || m.IsLocalOnly(cloud.ID) {
		t.Error("a cloud session must not be local-only")
	}
	outlet := m.ListWithCloudOutlet()
	if len(outlet) != 1 || outlet[0].ID != "cloud-1" {
		t.Errorf("ListWithCloudOutlet = %v", outlet)
	}
}

// A delegated session is created with nothing but its working directory: no
// `_meta` travels to the engine, so neither an identity nor a model can ride
// along in engine-private settings. The process environment carries both.
func TestDelegatedSessionIsCreatedWithoutMetaSettings(t *testing.T) {
	m := installFakeAgent(t)
	frames := filepath.Join(t.TempDir(), "frames.jsonl")
	t.Setenv("FAKE_AGENT_FRAMES", frames)
	workDir := t.TempDir()
	sess, err := m.StartDelegatedSession(DelegatedSessionSpec{
		DelegationID: "dl-a1b2c3", Role: "implementer", WorkDir: workDir,
		CLIType: "replay", PermissionMode: "default", EngineModeID: "default",
		Env: map[string]string{"X_IDENTITY": "profile"},
	})
	if err != nil {
		t.Fatalf("StartDelegatedSession: %v", err)
	}
	defer m.Stop(sess.ID)

	// Every request the adapter sent, in order.
	data, err := os.ReadFile(frames)
	if err != nil {
		t.Fatalf("read frames: %v", err)
	}
	var created bool
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var req struct {
			Method string                 `json:"method"`
			Params map[string]interface{} `json:"params"`
			Meta   json.RawMessage        `json:"_meta"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			t.Fatalf("frame is not JSON: %q", line)
		}
		if len(req.Meta) != 0 && string(req.Meta) != "null" {
			t.Errorf("%s request carries _meta: %s", req.Method, req.Meta)
		}
		if req.Method != "session/new" {
			continue
		}
		created = true
		if got := req.Params["cwd"]; got != workDir {
			t.Errorf("session/new cwd = %v, want the workspace", got)
		}
		if servers, ok := req.Params["mcpServers"].([]interface{}); !ok || len(servers) != 0 {
			t.Errorf("session/new mcpServers = %v, want an empty list", req.Params["mcpServers"])
		}
		if len(req.Params) != 2 {
			t.Errorf("session/new params = %v, want cwd and mcpServers only", req.Params)
		}
		if strings.Contains(line, "X_IDENTITY") || strings.Contains(line, "profile") {
			t.Errorf("an identity value travelled in the request: %s", line)
		}
	}
	if !created {
		t.Fatal("session/new was not sent")
	}
}

// Task 2.7. The three kinds of delegated session and a cloud session are all
// created with the same bare request — a working directory and an empty list
// of MCP servers — and no request of any of them carries `_meta`.
func TestEverySessionIsCreatedWithTheBareRequest(t *testing.T) {
	m := installFakeAgent(t)
	frames := filepath.Join(t.TempDir(), "frames.jsonl")
	t.Setenv("FAKE_AGENT_FRAMES", frames)

	pending := map[string]bool{}
	for _, role := range []string{"implementer", "reviewer", "acceptor"} {
		dir := t.TempDir()
		sess, err := m.StartDelegatedSession(DelegatedSessionSpec{
			DelegationID: "dl-a1b2c3", Role: role, WorkDir: dir,
			CLIType: "replay", PermissionMode: "default", EngineModeID: "default",
			Env: map[string]string{"X_IDENTITY": role},
		})
		if err != nil {
			t.Fatalf("%s: %v", role, err)
		}
		defer m.Stop(sess.ID)
		pending[dir] = true
	}
	cloudDir := t.TempDir()
	cloud, err := m.CreateWithIDAndSize("replay", cloudDir, "cloud-1", 120, 30, "default")
	if err != nil {
		t.Fatalf("cloud session: %v", err)
	}
	defer m.Stop(cloud.ID)
	pending[cloudDir] = true

	data, err := os.ReadFile(frames)
	if err != nil {
		t.Fatalf("read frames: %v", err)
	}
	// Four sessions: the three delegated ones and the cloud one.
	const sessions = 4
	created := 0
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			t.Fatal("no request reached the engines")
		}
		var req struct {
			Method string                 `json:"method"`
			Params map[string]interface{} `json:"params"`
			Meta   json.RawMessage        `json:"_meta"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			t.Fatalf("frame is not JSON: %q", line)
		}
		if len(req.Meta) != 0 && string(req.Meta) != "null" {
			t.Errorf("%s request carries _meta: %s", req.Method, req.Meta)
		}
		if strings.Contains(line, "X_IDENTITY") {
			t.Errorf("an identity travelled in a request: %s", line)
		}
		if req.Method != "session/new" {
			continue
		}
		created++
		if servers, ok := req.Params["mcpServers"].([]interface{}); !ok || len(servers) != 0 {
			t.Errorf("session/new mcpServers = %v, want an empty list", req.Params["mcpServers"])
		}
		if len(req.Params) != 2 {
			t.Errorf("session/new params = %v, want cwd and mcpServers only", req.Params)
		}
		cwd, _ := req.Params["cwd"].(string)
		if !pending[cwd] {
			t.Errorf("session/new names the directory %q, which no session was given", cwd)
			continue
		}
		delete(pending, cwd)
	}
	if created != sessions || len(pending) != 0 {
		t.Errorf("%d of %d sessions were created; directories without a request: %v", created, sessions, pending)
	}
}
