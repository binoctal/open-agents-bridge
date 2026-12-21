package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/agents"
	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
	"github.com/binoctal/open-agents-bridge/internal/delegation/policy"
	"github.com/binoctal/open-agents-bridge/internal/scanner"
	"github.com/binoctal/open-agents-bridge/internal/session"
)

// add-local-delegation 5.9 — the counter-example replay test (rule 9), with
// the pieces the 5.5 and 5.6 tests share.
//
// No model, no credential, no network: the replay shim plays the engine, the
// command-line client talks to the bridge's real local entry over its real
// socket, and the replay sink is the cloud.

// startOffWireBridge starts a replay bridge for these tests. Bridge.Start()
// provisions the pinned Claude agent in the background, which is a real npm
// install into the config dir: under a test that is registry traffic, and a
// writer that may still be running when the temp home goes away. The install
// is satisfied beforehand, so the provisioning finds nothing to do — the
// cleanup checks that it did not run after all.
func startOffWireBridge(t *testing.T, sink *replaySink, script string) *Bridge {
	t.Helper()
	return startReplayBridgeWith(t, sink, script, 3, func(home string) {
		satisfyClaudeAgentInstall(t, home)
		t.Cleanup(func() {
			staging, _ := filepath.Glob(filepath.Join(home, ".open-agents-bridge", "agents", ".staging-*"))
			_, npmCache := os.Stat(filepath.Join(home, ".npm"))
			if len(staging) > 0 || npmCache == nil {
				t.Errorf("agent provisioning ran under the test, which satisfies the install before the bridge starts: staging %v, npm cache present %v",
					staging, npmCache == nil)
			}
		})
	})
}

// satisfyClaudeAgentInstall writes what agents.EnsureInstalled looks for — the
// pinned package's package.json, at the pinned version — into the test home.
func satisfyClaudeAgentInstall(t *testing.T, home string) {
	t.Helper()
	pkgDir := filepath.Join(home, ".open-agents-bridge", "agents", "claude", "node_modules", agents.ClaudeAgentPackage)
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("create the pre-installed agent's directory: %v", err)
	}
	meta := fmt.Sprintf(`{"name":%q,"version":%q,"bin":{"claude-agent-acp":"dist/index.js"}}`,
		agents.ClaudeAgentPackage, agents.ClaudeAgentVersion)
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(meta), 0o644); err != nil {
		t.Fatalf("write the pre-installed agent's package.json: %v", err)
	}
}

// offWireEngine is the engine these tests delegate on.
type offWireEngine struct{}

const (
	offWireEngineID = "offwire"
	offWireModel    = "offwire-model-1"
	// offWireMarker starts every string a test looks for on the wire.
	offWireMarker = "OFFWIRE-MARKER-"
	// offWireKeyVar is the engine's one credential. A round only needs the
	// variable to be set; the value is made up and must never leave the
	// device.
	offWireKeyVar = "OAW_OFFWIRE_KEY"
	// offWireManaged marks the settings a profile handed over.
	offWireManaged = "OAW_OFFWIRE_MANAGED"
	// offWireDirVar and offWireModelVar carry the config dir and the model.
	offWireDirVar   = "OAW_OFFWIRE_CONFIG_DIR"
	offWireModelVar = "OAW_OFFWIRE_MODEL"
	// offWireSessionID is the session id the script's engine reports.
	offWireSessionID = "offwire-session"
	// offWireSettle is how long a test lets the bridge's own reports land
	// before it looks at the sink.
	offWireSettle = 1500 * time.Millisecond
)

var _ engine.Engine = offWireEngine{}

func (offWireEngine) ID() string                     { return offWireEngineID }
func (offWireEngine) CLIType() string                { return "replay" }
func (offWireEngine) CredentialNames() []string      { return []string{offWireKeyVar} }
func (offWireEngine) ManagedSettingsPaths() []string { return nil }

func (offWireEngine) PresetMode(preset string) (string, bool) {
	// Read-only is the policy's decision, as it is for the real engine: both
	// presets run in the mode that asks before it acts.
	if preset == delegation.PresetStandard || preset == delegation.PresetReadonly {
		return "default", true
	}
	return "", false
}

func (offWireEngine) EngineModeID(permissionMode string) string {
	if permissionMode == "default" || permissionMode == "plan" {
		return permissionMode
	}
	return ""
}

func (offWireEngine) LaunchEnv(in engine.LaunchInput) map[string]string {
	out := map[string]string{}
	for k, v := range in.Profile.Vars {
		out[k] = v
	}
	out[offWireManaged] = "1"
	if in.ConfigDir != "" {
		out[offWireDirVar] = in.ConfigDir
	}
	if in.Model != "" {
		out[offWireModelVar] = in.Model
	}
	return out
}

func (offWireEngine) ConfigDirFor(delegationDir, role string) string {
	return filepath.Join(delegationDir, "engine-config", role)
}

func (offWireEngine) ProfileProblem(p engine.Profile) engine.Problem {
	if strings.TrimSpace(p.Vars[offWireKeyVar]) == "" {
		return engine.Problem{Code: engine.NoCredential}
	}
	return engine.Problem{}
}

// offWireTainted tells whether an environment variable belongs to the engine.
func offWireTainted(name string) bool {
	switch name {
	case offWireKeyVar, offWireManaged, offWireDirVar, offWireModelVar:
		return true
	}
	return false
}

func (offWireEngine) TaintedProcessEnv(env []string) []string {
	var found []string
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if offWireTainted(name) {
			found = append(found, name)
		}
	}
	return found
}

// TaintedManagedSettings says the engine's managed settings were read and
// are clean.
func (offWireEngine) TaintedManagedSettings() ([]string, bool) { return nil, true }

func (offWireEngine) ProbesHostModels() bool { return false }

func (offWireEngine) ModelFamily(string) (string, int, bool, bool) {
	return "", 0, false, false
}

func (offWireEngine) ModelMatches(configured, reported string) bool {
	return configured != "" && strings.TrimSpace(configured) == strings.TrimSpace(reported)
}

func (offWireEngine) CommanderHost([]string) string  { return "" }
func (offWireEngine) CommanderModel([]string) string { return "" }
func (offWireEngine) CommanderModelNames() []string  { return nil }
func (offWireEngine) UnresolvedCommanderAlias([]string) (string, string) {
	return "", ""
}
func (offWireEngine) SessionID([]string) string          { return "" }
func (offWireEngine) ExecutorHost(engine.Profile) string { return "" }
func (offWireEngine) IsOfficialHost(string) bool         { return true }
func (offWireEngine) MainSessionCommand(string) (string, []string) {
	return "offwire-cli", nil
}

// ListModels fails on purpose: a round then falls back to the read-back of
// the model, which the script answers.
func (offWireEngine) ListModels(context.Context, engine.Profile, http.RoundTripper) ([]string, error) {
	return nil, errors.New("offwire: no model list")
}

func (offWireEngine) SkillDir(workspace string) string {
	return filepath.Join(workspace, ".offwire", "skills", "delegate-task")
}

func (offWireEngine) SanitizeMainSessionEnv(env []string) []string {
	var out []string
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if !offWireTainted(name) {
			out = append(out, kv)
		}
	}
	return out
}

// useOffWireEngine makes the delegation subsystem of every bridge started
// afterwards run on the offwire engine. The swap happens before a bridge
// exists (New reads delegationEngines once) and is undone after the test.
func useOffWireEngine(t *testing.T) offWireEngine {
	t.Helper()
	eng := offWireEngine{}
	if names := eng.TaintedProcessEnv(os.Environ()); len(names) > 0 {
		t.Fatalf("the test process carries %v in its environment: the rounds would be refused", names)
	}
	previous := delegationEngines
	delegationEngines = func() map[string]engine.Engine {
		return map[string]engine.Engine{eng.ID(): eng}
	}
	t.Cleanup(func() { delegationEngines = previous })
	return eng
}

// offWireNonce tells the strings of one test run apart from another's. It is
// always six characters long, whatever the clock's last digits are.
func offWireNonce() string {
	digits := strconv.FormatUint(uint64(time.Now().UnixNano()%1_000_000_000), 36)
	return strings.Repeat("0", 6-len(digits)) + digits
}

// offWireConfig is a complete delegation config on the offwire engine: the
// commander on the host login, the three delegated roles on three profiles.
func offWireConfig(t *testing.T, secret string) []byte {
	t.Helper()
	role := func(identity delegation.Identity) delegation.RoleConfig {
		return delegation.RoleConfig{Engine: offWireEngineID, Identity: identity, Model: offWireModel}
	}
	profile := func(id string) delegation.Profile {
		return delegation.Profile{ID: id, Name: id, Env: map[string]string{offWireKeyVar: secret}}
	}
	delegated := func(id string) delegation.Identity {
		return delegation.Identity{Kind: delegation.IdentityProfile, ProfileID: id}
	}
	cfg := delegation.Config{Settings: delegation.Settings{
		Roles: map[string]delegation.RoleConfig{
			delegation.RoleCommander:   role(delegation.Identity{Kind: delegation.IdentityHostLogin}),
			delegation.RoleImplementer: role(delegated("p-impl")),
			delegation.RoleReviewer:    role(delegated("p-rev")),
			delegation.RoleAcceptor:    role(delegated("p-acc")),
		},
		TimeoutMinutes:        10,
		ImplementerPermission: delegation.PresetStandard,
		// Empty would mean "npm install"; the shim has nothing to install.
		InstallCommand: "true",
		Templates: delegation.Templates{
			Task:       "任务：{{message}}",
			Review:     "评审：{{message}}",
			Acceptance: "验收：{{message}}",
		},
	}, Profiles: map[string]delegation.Profile{
		delegation.RoleImplementer: profile("p-impl"),
		delegation.RoleReviewer:    profile("p-rev"),
		delegation.RoleAcceptor:    profile("p-acc"),
	}}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal the delegation config: %v", err)
	}
	return data
}

// offWireScannerRules make a marker in any content a security alert, so a
// scan that does run is visible on the sink.
func offWireScannerRules() []scanner.CustomRuleDef {
	return []scanner.CustomRuleDef{{
		ID:       "offwire-marker",
		Pattern:  offWireMarker + "[0-9a-z]+",
		Category: string(scanner.CategorySensitiveData),
		Level:    string(scanner.AlertCritical),
		Title:    "offwire marker",
		Desc:     "a marker the bridge-package delegation tests put into content",
	}}
}

// --- replay scripts ---------------------------------------------------------

// offWireFrame is one line a replay script plays, and the inbound request it
// waits for first.
type offWireFrame struct {
	after string // "initialize", "session/new", "session/prompt", `response:"<id>"`
	count int    // how many times the gate must have been seen; 0 and 1 are the same
	obj   any    // the JSON-RPC message
}

func offWireWriteScript(t *testing.T, path string, frames []offWireFrame) {
	t.Helper()
	var script strings.Builder
	script.WriteString(`{"kind":"header","cliType":"replay","adapterVersion":"fixture","recordedAt":"2026-11-29T00:00:00Z","recipe":"offwire"}` + "\n")
	for i, frame := range frames {
		line := map[string]any{"kind": "frame", "seq": i, "dir": "out", "after": frame.after, "frame": frame.obj}
		if frame.count > 1 {
			line["afterCount"] = frame.count
		}
		data, err := json.Marshal(line)
		if err != nil {
			t.Fatalf("marshal script frame %d: %v", i, err)
		}
		script.Write(data)
		script.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(script.String()), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func offWireResult(id string, result any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "result": result}
}

func offWireUpdate(update map[string]any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": offWireSessionID, "update": update}}
}

func offWireChunk(text string) map[string]any {
	return offWireUpdate(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}})
}

// offWireCallFrame emits a tool call.
func offWireCallFrame(callID, title, kind string, input map[string]any) offWireFrame {
	return offWireFrame{after: "session/prompt", obj: offWireUpdate(map[string]any{
		"sessionUpdate": "tool_call", "toolCallId": callID, "title": title, "kind": kind, "rawInput": input})}
}

// offWireAsk emits a permission request with one allow-once and one reject
// option.
func offWireAsk(id, callID, title, kind, name string, input map[string]any, paths ...string) offWireFrame {
	locations := []any{}
	for _, p := range paths {
		locations = append(locations, map[string]any{"path": p})
	}
	return offWireFrame{after: "session/prompt", obj: map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "session/request_permission",
		"params": map[string]any{
			"sessionId": offWireSessionID,
			"toolCall": map[string]any{
				"toolCallId": callID, "title": title, "kind": kind, "name": name,
				"rawInput": input, "locations": locations,
			},
			"options": []any{
				map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
				map[string]any{"optionId": "reject", "name": "Reject", "kind": "reject_once"},
			},
		},
	}}
}

// offWireSettled emits the outcome of a tool call, once its permission was
// answered.
func offWireSettled(permID, callID, status string) offWireFrame {
	return offWireFrame{after: `response:"` + permID + `"`, obj: offWireUpdate(map[string]any{
		"sessionUpdate": "tool_call_update", "toolCallId": callID, "status": status})}
}

// offWirePreamble plays the engine handshake and the session the bridge
// opens, reporting the model and the mode a round reads back.
func offWirePreamble() []offWireFrame {
	return []offWireFrame{
		{after: "initialize", obj: offWireResult("bridge_1", map[string]any{
			"protocolVersion": 1, "agentInfo": map[string]any{"name": "offwire", "version": "1.0.0"}})},
		{after: "session/new", obj: offWireResult("bridge_2", map[string]any{
			"sessionId":     offWireSessionID,
			"configOptions": []any{map[string]any{"id": "model", "currentValue": offWireModel}},
			"modes":         map[string]any{"currentModeId": "default"},
		})},
	}
}

// offWireRound plays one implementer turn — it reads a file, writes a file,
// runs the tests, has three commands refused by the local policy, and ends
// with a message that carries the marker — and a second, shorter turn for a
// round that continues the session.
func offWireRound(ws, marker string) []offWireFrame {
	const prompt = "session/prompt"
	readme, greeting := filepath.Join(ws, "README.md"), filepath.Join(ws, "greeting.txt")
	frames := offWirePreamble()
	steps := []struct {
		perm, call, title, kind, name, status string
		input                                 map[string]any
		paths                                 []string
	}{
		{"perm-read", "call-read", "Read README.md", "read", "Offwire", "completed",
			map[string]any{"file_path": readme}, []string{readme}},
		{"perm-edit", "call-edit", "Write greeting.txt", "edit", "Offwire", "completed",
			map[string]any{"file_path": greeting, "content": "hello from offwire"}, []string{greeting}},
		{"perm-test", "call-test", "Run the tests", "execute", "Bash", "completed",
			map[string]any{"command": "npm test"}, nil},
		{"perm-commit", "call-commit", "Commit", "execute", "Bash", "failed",
			map[string]any{"command": `git commit -m "ship it"`}, nil},
		{"perm-delete", "call-delete", "Delete the build dir", "execute", "Bash", "failed",
			map[string]any{"command": "rm -rf build"}, nil},
		{"perm-install", "call-install", "Install a dependency", "execute", "Bash", "failed",
			map[string]any{"command": "npm install left-pad"}, nil},
	}
	for _, step := range steps {
		frames = append(frames,
			offWireCallFrame(step.call, step.title, step.kind, step.input),
			offWireAsk(step.perm, step.call, step.title, step.kind, step.name, step.input, step.paths...),
			offWireSettled(step.perm, step.call, step.status))
	}
	return append(frames,
		offWireFrame{after: prompt, obj: offWireUpdate(map[string]any{
			"sessionUpdate": "usage_update", "usage": map[string]any{"inputTokens": 120, "outputTokens": 40}})},
		offWireFrame{after: prompt, obj: offWireChunk(marker + " wrote " + greeting)},
		offWireFrame{after: prompt, obj: offWireResult("bridge_3", map[string]any{"stopReason": "end_turn"})},
		offWireFrame{after: prompt, count: 2, obj: offWireChunk(marker + " continued")},
		offWireFrame{after: prompt, count: 2, obj: offWireResult("bridge_4", map[string]any{"stopReason": "end_turn"})},
	)
}

// offWireCloud plays an ordinary cloud session that says text and ends its
// turn.
func offWireCloud(text string) []offWireFrame {
	return append(offWirePreamble(),
		offWireCallFrame("cloud-call", "Say it", "other", map[string]any{"text": text}),
		offWireFrame{after: "session/prompt", obj: offWireChunk(text)},
		offWireFrame{after: "session/prompt", obj: offWireResult("bridge_3", map[string]any{"stopReason": "end_turn"})},
	)
}

// offWireHold plays a turn that stops at a permission request and goes on
// only once that request was answered.
func offWireHold(permID, before, after string) []offWireFrame {
	return append(offWirePreamble(),
		offWireFrame{after: "session/prompt", obj: offWireChunk(before)},
		offWireCallFrame(permID+"-call", "Touch the file", "edit", map[string]any{"file_path": "/workspace/greeting.txt"}),
		offWireAsk(permID, permID+"-call", "Touch the file", "edit", "Offwire", map[string]any{"file_path": "/workspace/greeting.txt"}, "/workspace/greeting.txt"),
		offWireFrame{after: `response:"` + permID + `"`, obj: offWireChunk(after)},
		offWireFrame{after: `response:"` + permID + `"`, obj: offWireResult("bridge_3", map[string]any{"stopReason": "end_turn"})},
	)
}

// offWireOutlet emits one of every message a session can produce, all gated
// on the prompt alone: content with the marker, a thought, a tool call, a
// permission request nobody has to answer, and — when endsTurn is set — the
// end of the turn.
func offWireOutlet(canary string, endsTurn bool) []offWireFrame {
	const prompt = "session/prompt"
	frames := append(offWirePreamble(),
		offWireFrame{after: prompt, obj: offWireChunk(canary + " wrote greeting.txt")},
		offWireFrame{after: prompt, obj: offWireUpdate(map[string]any{
			"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "thinking about it"}})},
		offWireCallFrame("outlet-call", "Write greeting.txt", "edit", map[string]any{"file_path": "/workspace/greeting.txt"}),
		offWireAsk("outlet-perm", "outlet-call", "Write greeting.txt", "edit", "Offwire",
			map[string]any{"file_path": "/workspace/greeting.txt"}, "/workspace/greeting.txt"),
	)
	if endsTurn {
		frames = append(frames, offWireFrame{after: prompt, obj: offWireResult("bridge_3", map[string]any{"stopReason": "end_turn"})})
	}
	return frames
}

// --- the local entry --------------------------------------------------------

// offWireCall runs one delegate command against the local entry of b, through
// the real command-line client, and returns the last line the client printed:
// the result JSON.
func offWireCall(t *testing.T, b *Bridge, eng engine.Engine, call delegation.Call) string {
	t.Helper()
	if b.delegationEntry == nil {
		t.Fatalf("the local delegation entry of this bridge is not listening (a socket path over 107 bytes cannot be bound)")
	}
	var out, progress bytes.Buffer
	client := &delegation.Client{
		Out:       &out,
		Err:       &progress,
		Env:       []string{},
		Dir:       t.TempDir(),
		ConfigDir: config.ConfigDir(),
		Engine:    eng,
		ResolveMachine: func(string) (string, error) {
			return b.config.MachineID, nil
		},
		Dial: func(path string) (net.Conn, error) {
			if want := b.delegationEntry.Path(); path != want {
				return nil, fmt.Errorf("the client dials %s, the entry listens on %s", path, want)
			}
			return net.Dial("unix", path)
		},
	}
	type answer struct{ err error }
	done := make(chan answer, 1)
	go func() { done <- answer{client.Run(call)} }()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("delegate %s %s: %v\nclient output:\n%s\nprogress:\n%s",
				call.Command, call.DelegationID, got.err, out.String(), progress.String())
		}
	case <-time.After(120 * time.Second):
		t.Fatalf("delegate %s %s did not answer within 120s\nclient output:\n%s\nprogress:\n%s",
			call.Command, call.DelegationID, out.String(), progress.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	return lines[len(lines)-1]
}

func offWireParse[T any](t *testing.T, lastLine string) T {
	t.Helper()
	var value T
	if err := json.Unmarshal([]byte(lastLine), &value); err != nil {
		t.Fatalf("the delegate command did not end with a result: %v\n%s", err, lastLine)
	}
	return value
}

// offWireRepo makes a small source repository with one commit.
func offWireRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "offwire-src-"+offWireNonce())
	git := func(args ...string) {
		t.Helper()
		full := append([]string{"-C", repo, "-c", "user.name=offwire", "-c", "user.email=offwire@example.invalid",
			"-c", "commit.gpgsign=false"}, args...)
		if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatalf("make the source repo dir: %v", err)
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# offwire\n"), 0o600); err != nil {
		t.Fatalf("write the readme: %v", err)
	}
	git("add", "README.md")
	git("commit", "-q", "-m", "offwire fixture")
	return repo
}

// offWireSessions are the delegated (local-only) sessions of a bridge.
func offWireSessions(b *Bridge) []*session.Session {
	var out []*session.Session
	for _, sess := range b.sessions.List() {
		if sess.IsLocalOnly() {
			out = append(out, sess)
		}
	}
	return out
}

// --- the cloud's side -------------------------------------------------------

// offWireEventSession is the session a frame is about, "" when it names none.
func offWireEventSession(ev sinkEvent) string {
	var payload struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		return ""
	}
	return payload.SessionID
}

// replayMachineID is the bridge the replay suite starts.
const replayMachineID = "machine-replay"

// cloudBlindSpot is what the cloud must not hear of, and how far the sink
// was checked: events and http are watermarks.
type cloudBlindSpot struct {
	forbidden []string
	events    int
	http      int

	wantDiscovery string
	discoveryAt   int
}

// cloudBlindHTTPAllow is the HTTP traffic a bridge makes with no session of
// its own at all, next to the one request a round is allowed to make: the
// config pull. Everything else counts as a report and fails the check — the
// session report POST /api/bridge/sessions included, and since ADR 0016 the
// stats, spans and attention uploads too: the bridge no longer pushes them,
// a round ending must not send anything. Each entry was seen in a run or
// sits on a timer slower than the test; none of them carries session
// content, and the forbidden strings are checked in every path, query and
// body whether the kind is allowed or not.
var cloudBlindHTTPAllow = map[string]string{
	"GET " + delegation.ConfigPath:                         "the config pull",
	"POST /api/server-proof":                               "the cloud's identity challenge, before the first pull",
	"GET /api/bridge/permission-rules":                     "capability probe after a connect, and the rule sync",
	"GET /api/bridge/scanner-rules":                        "rule sync",
	"GET /api/bridge/command-alert-rules":                  "rule sync",
	"GET /api/bridge/sessions":                             "session restore after a connect",
	"POST /api/machines/" + replayMachineID + "/heartbeat": "liveness ping with an empty body, every 30s",
}

// statsRunFields are the only fields a round stat may carry; anything else in
// a stats upload is a leak.
var statsRunFields = map[string]bool{
	"delegationId": true, "delegationName": true, "project": true, "run": true, "role": true, "status": true,
	"source": true, "session": true, "model": true, "configuredModel": true, "authKind": true,
	"startedAt": true, "endedAt": true, "elapsedMs": true, "limitMs": true, "usage": true,
	"filesChangedCount": true, "commandsDeniedCount": true, "verdict": true,
	"lockedTouched": true, "details": true, "lockedMergedWarning": true, "testsTouched": true, "truncationNotes": true,
}

var statsUsageFields = map[string]bool{
	"inputTokens": true, "outputTokens": true, "cacheRead": true, "cacheWrite": true,
	"contextUsed": true, "costUsd": true, "source": true,
}

// statsBodyLeak checks a stats upload: every field is on the list, and with
// the delegation's own id, name and project label taken out (they key and
// label the row; ADR 0003),
// the body is what the forbidden strings are matched against. It returns the
// problems and the body to match.
func statsBodyLeak(body string) ([]string, string) {
	var payload map[string][]map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		return []string{"a stats upload that is not {runs: [...]}"}, body
	}
	var problems []string
	for key := range payload {
		if key != "runs" {
			problems = append(problems, "a stats upload with the field "+key)
		}
	}
	for _, run := range payload["runs"] {
		for key := range run {
			if !statsRunFields[key] {
				problems = append(problems, "a round stat with the field "+key)
			}
		}
		if usage, ok := run["usage"].(map[string]any); ok {
			for key := range usage {
				if !statsUsageFields[key] {
					problems = append(problems, "a usage stat with the field "+key)
				}
			}
		}
		delete(run, "delegationId")
		delete(run, "delegationName")
		delete(run, "project")
	}
	rest, _ := json.Marshal(payload)
	return problems, string(rest)
}

// httpAllowKey is the allow-list key of a request.
func httpAllowKey(rec httpRecord) string {
	path, _, _ := strings.Cut(rec.Path, "?")
	return rec.Method + " " + path
}

// assertCloudBlind fails when anything since the watermarks of spot carries
// a forbidden string to the cloud, names a session on the WS, or is an HTTP
// request outside cloudBlindHTTPAllow. It returns the watermarks it checked
// up to.
func (s *replaySink) assertCloudBlind(t *testing.T, phase string, spot cloudBlindSpot) cloudBlindSpot {
	t.Helper()
	for _, ev := range s.snapshot()[spot.events:] {
		raw := string(ev.Raw)
		var carries []string
		for _, secret := range spot.forbidden {
			if strings.Contains(raw, secret) {
				carries = append(carries, secret)
			}
		}
		if ev.Channel == sinkChannelWS {
			if id := offWireEventSession(ev); id != "" {
				carries = append(carries, "the session "+id)
			}
		}
		if len(carries) > 0 {
			t.Errorf("%s: the cloud received %s in %s %s: %.240s", phase, strings.Join(carries, ", "), ev.Channel, ev.Type, raw)
		}
	}
	for i, rec := range s.httpSnapshot()[spot.http:] {
		var carries []string
		body := rec.Body
		for _, secret := range spot.forbidden {
			if strings.Contains(body, secret) || strings.Contains(rec.Path, secret) {
				carries = append(carries, secret)
			}
		}
		if spot.wantDiscovery != "" && rec.Method == "POST" && rec.Path == "/api/bridge/delegation-project-seen" {
			if body != spot.wantDiscovery {
				t.Errorf("%s: expected only the project label %s, got %.240s", phase, spot.wantDiscovery, body)
			}
			spot.discoveryAt = spot.http + i
			spot.wantDiscovery = ""
		} else if reason := cloudBlindHTTPAllow[httpAllowKey(rec)]; reason == "" {
			carries = append(carries, "a request that is neither the config pull nor the bridge's own traffic: "+httpAllowKey(rec))
		}
		if len(carries) > 0 {
			t.Errorf("%s: the cloud received %s over HTTP: %.240s", phase, strings.Join(carries, ", "), rec.Method+" "+rec.Path+" "+rec.Body)
		}
	}
	if spot.wantDiscovery != "" {
		t.Fatalf("%s: missing project discovery POST", phase)
	}
	spot.events, spot.http = s.mark()
	return spot
}

// countHTTP is how many requests of one kind the bridge has made so far.
func (s *replaySink) countHTTP(key string) int {
	n := 0
	for _, rec := range s.httpSnapshot() {
		if httpAllowKey(rec) == key {
			n++
		}
	}
	return n
}

// cutAndReturn drops the WebSocket from the cloud side, as an outage would,
// and waits until the bridge is back and has reported its capability again:
// a reconnect re-reports sessions and pending permissions around that step.
func (s *replaySink) cutAndReturn(t *testing.T) {
	t.Helper()
	before, _ := s.mark()
	dials := s.upgrades.Load()
	s.dropWS()
	s.waitUpgrades(t, dials+1)
	s.waitCapability(t, before)
}

// whileCloudIsDown drops the WebSocket and answers the bridge's dials with
// 503 until during returned; then it lets the bridge back in.
func (s *replaySink) whileCloudIsDown(t *testing.T, during func()) {
	t.Helper()
	before, _ := s.mark()
	dials := s.upgrades.Load()
	s.refuseReconnects(true)
	defer s.refuseReconnects(false)
	s.dropWS()
	s.waitRefused(t, 1)
	during()
	s.refuseReconnects(false)
	s.waitUpgrades(t, dials+1)
	s.waitCapability(t, before)
}

func (s *replaySink) waitCapability(t *testing.T, from int) {
	t.Helper()
	s.waitFor(60*time.Second, "bridge:capability_report after the reconnect", func(ev sinkEvent) bool {
		return ev.Seq >= from && ev.Channel == sinkChannelWS && ev.Type == "bridge:capability_report"
	})
	time.Sleep(offWireSettle)
}

// --- 5.9 --------------------------------------------------------------------

// TestDelegationOffTheWire is the counter-example test of rule 9: a bridge
// runs a complete implementer round through the local entry, with content,
// tool calls, permission requests and refused commands in it, and the cloud
// hears nothing — not during the round, not after a reconnect, not after a
// round that ran while the cloud was away. Then an ordinary session says the
// same things and every one of them arrives, which is what makes the first
// part a proof: with the 5.5 early exit gone this test goes red.
func TestDelegationOffTheWire(t *testing.T) {
	eng := useOffWireEngine(t)
	nonce := offWireNonce()
	marker := offWireMarker + nonce
	secret := "offwire-secret-" + nonce
	task := filepath.Join(t.TempDir(), "task.md")
	taskText := "OFFWIRE-TASK-" + nonce + ": read the readme, write the greeting, run the tests"

	sink := newReplaySink(t)
	sink.setDelegationConfig(offWireConfig(t, secret))
	script := filepath.Join(t.TempDir(), "script.jsonl")
	b := startOffWireBridge(t, sink, script)
	b.setUserScannerRules(offWireScannerRules())
	if b.delegation == nil || b.delegationEntry == nil {
		t.Fatalf("delegation is not wired on this bridge (manager up: %v, local entry listening: %v)",
			b.delegation != nil, b.delegationEntry != nil)
	}
	time.Sleep(offWireSettle)
	spot := cloudBlindSpot{}
	spot.events, spot.http = sink.mark()

	// init creates the workspace on this device.
	repo := offWireRepo(t)
	created := offWireParse[delegation.InitResult](t, offWireCall(t, b, eng, delegation.Call{
		Command: delegation.CmdInit, Repo: repo, Name: "offwire", Title: "离线上报检查", NoVerify: true}))
	if created.DelegationID == "" || created.Workspace == "" {
		t.Fatalf("init answered without an id or a workspace: %+v", created)
	}
	spot.forbidden = []string{
		created.DelegationID[3:], // every delegated session id carries the tail of the delegation id
		created.Workspace,        // the workspace path
		"offwire-src-" + nonce,   // the source repo
		marker,                   // the content of the round
		taskText,                 // the task the round was given
		secret,                   // the credential of the profile
	}
	time.Sleep(offWireSettle)
	// Project discovery is an ADR 0016 exception approved by the commander on 2026-12-16 (see task brief).
	// Only init may send this exact label once; the server supplies the timestamp.
	spot.wantDiscovery = `{"project":"` + filepath.Base(repo) + `"}`
	spot = sink.assertCloudBlind(t, "init (the workspace is created)", spot)

	// Round 1: a complete implementer turn.
	offWireWriteScript(t, script, offWireRound(created.Workspace, marker))
	if err := os.WriteFile(task, []byte("【用户原话】"+taskText+"\n【完成标准】\nC1 写好问候语——怎么验：跑测试"), 0o600); err != nil {
		t.Fatalf("write the task: %v", err)
	}
	run := func(command string) delegation.Result {
		t.Helper()
		round := offWireParse[delegation.Result](t, offWireCall(t, b, eng, delegation.Call{
			Command: command, DelegationID: created.DelegationID, Role: delegation.RoleImplementer, MessageFile: task}))
		if round.Status != "completed" || !strings.Contains(round.FinalMessage, marker) {
			t.Fatalf("%s did not complete with the marker in its final message: %+v", command, round)
		}
		return round
	}
	round := run(delegation.CmdStart)
	if round.Session != "fresh" {
		t.Errorf("round 1 should have opened a session, it reports %q", round.Session)
	}
	denied := map[string]string{}
	for _, command := range round.CommandsDenied {
		denied[command.Command] = command.Reason
	}
	wantDenied := map[string]string{
		`git commit -m "ship it"`: policy.ReasonCommit,
		"rm -rf build":            policy.ReasonDelete,
		"npm install left-pad":    policy.ReasonInstall,
	}
	if len(denied) != len(wantDenied) {
		t.Fatalf("the round refused %d commands, the script offers %d to refuse: %v", len(denied), len(wantDenied), denied)
	}
	for command, reason := range wantDenied {
		if denied[command] != reason {
			t.Errorf("command %q was refused with %q, the policy says %q", command, denied[command], reason)
		}
	}
	local := offWireSessions(b)
	if len(local) == 0 {
		t.Fatal("the round left no delegated session on the bridge: the implementer session is kept for the next round")
	}
	localIDs := map[string]bool{}
	for _, sess := range local {
		localIDs[sess.ID] = true
		spot.forbidden = append(spot.forbidden, sess.ID) // the session ids
	}
	time.Sleep(offWireSettle)
	spot = sink.assertCloudBlind(t, "round 1 (执行者跑完一轮后云端一无所知)", spot)
	// ADR 0016: not even the numbers of the round — a round ending no longer
	// uploads anything; the stats are answered when the web asks.
	for i, rec := range sink.httpSnapshot() {
		if i == spot.discoveryAt {
			continue // Only the exact request already checked during init.
		}
		path, _, _ := strings.Cut(rec.Path, "?")
		if strings.HasPrefix(path, "/api/bridge/delegation-") && path != delegation.ConfigPath {
			t.Errorf("round 1 ended and the bridge still reported to %s (ADR 0016)", rec.Path)
		}
	}

	// The cloud goes away and comes back: nothing is re-sent.
	sink.cutAndReturn(t)
	spot = sink.assertCloudBlind(t, "reconnect after round 1 (重连后不补发)", spot)

	// Round 2 runs while the cloud is away, on the session round 1 kept.
	sink.whileCloudIsDown(t, func() {
		if round := run(delegation.CmdSend); round.Session != "continued" {
			t.Errorf("round 2 should have continued the kept session, it reports %q", round.Session)
		}
	})
	spot = sink.assertCloudBlind(t, "round 2, run while the cloud was away", spot)

	// The delegated sessions die while the cloud is away: a reconnect reports
	// dead sessions as stopped, and says nothing about these.
	for _, sess := range offWireSessions(b) {
		if err := sess.Protocol.Disconnect(); err != nil {
			t.Errorf("disconnect delegated session %s: %v", sess.ID, err)
		}
	}
	sink.cutAndReturn(t)
	spot = sink.assertCloudBlind(t, "reconnect after the delegated sessions died", spot)

	pulls := sink.countHTTP("GET " + delegation.ConfigPath)
	if pulls < 3 {
		t.Errorf("init and two rounds made %d config pulls, expected at least 3", pulls)
	}
	t.Logf("so far: %d config pulls, %d other HTTP requests, and nothing of the delegation on the WS", pulls, len(sink.httpSnapshot())-pulls)
	kinds := map[string]int{}
	for _, rec := range sink.httpSnapshot() {
		kinds[httpAllowKey(rec)]++
	}
	var kindList []string
	for kind, n := range kinds {
		kindList = append(kindList, fmt.Sprintf("%s x%d", kind, n))
	}
	sort.Strings(kindList)
	t.Logf("HTTP the blind phases let through: %v", kindList)

	// The sinks are sensitive: an ordinary session says the same things, and
	// every one of them arrives.
	controlFrom, _ := sink.mark()
	said := marker + " — delegation " + created.DelegationID + ", session " + local[0].ID + ", workspace " + created.Workspace
	offWireWriteScript(t, script, offWireCloud(said))
	sink.sendTaskAssign("job-offwire", "task-cloud", "replay", 1)
	sink.waitFor(90*time.Second, "the ordinary session's marker flagged on the WS", func(ev sinkEvent) bool {
		return ev.Seq >= controlFrom && ev.Channel == sinkChannelWS && ev.Type == "security:alert" && offWireEventSession(ev) == "task-cloud"
	})
	time.Sleep(offWireSettle)
	spoken := []string{created.DelegationID, local[0].ID, created.Workspace, marker, "task-cloud"}
	heard := map[string]bool{}
	for _, ev := range sink.snapshot()[controlFrom:] {
		if ev.Channel != sinkChannelWS {
			continue
		}
		for _, secret := range spoken {
			if strings.Contains(string(ev.Raw), secret) {
				heard[secret] = true
			}
		}
	}
	for _, secret := range spoken {
		if !heard[secret] {
			t.Errorf("the WS sink never saw %q from the ordinary session: it is not sensitive to it", secret)
		}
	}
	t.Logf("the ordinary session put %d of %d strings on the WS", len(heard), len(spoken))

	// A dead ordinary session is reported as stopped after a reconnect: the
	// stale-session report works, and it left the delegated sessions out.
	offWireWriteScript(t, script, append(offWirePreamble(),
		offWireFrame{after: "session/prompt", obj: offWireChunk("CLOUD-ALIVE " + nonce)}))
	staleFrom, _ := sink.mark()
	sink.sendTaskAssign("job-offwire", "task-stale", "replay", 1)
	sink.waitFor(90*time.Second, "the second ordinary session's content", func(ev sinkEvent) bool {
		return ev.Seq >= staleFrom && ev.Channel == sinkChannelWS && strings.Contains(string(ev.Raw), "CLOUD-ALIVE "+nonce)
	})
	if sess := b.sessions.Get("task-stale"); sess == nil || sess.Protocol == nil {
		t.Fatal("the second ordinary session is not on the bridge")
	} else if err := sess.Protocol.Disconnect(); err != nil {
		t.Fatalf("disconnect the second ordinary session: %v", err)
	}
	sink.cutAndReturn(t)
	sink.waitFor(30*time.Second, "session:stopped for the ordinary session that died while the cloud was away", func(ev sinkEvent) bool {
		return ev.Seq >= staleFrom && ev.Channel == sinkChannelWS && ev.Type == "session:stopped" && offWireEventSession(ev) == "task-stale"
	})

	// Nothing in the whole run was about a delegated session.
	for _, ev := range sink.snapshot() {
		if id := offWireEventSession(ev); localIDs[id] {
			t.Errorf("a frame about delegated session %s reached the cloud: %s %s %.240s", id, ev.Channel, ev.Type, ev.Raw)
		}
	}
}
