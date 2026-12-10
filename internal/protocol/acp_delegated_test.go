package protocol

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Delegated sessions (local-only, every permission decided by local policy):
// the adapter must hand the policy what the engine knows about a call, and
// must not leave a way around the policy whatever the session's mode.

// newDelegatedAdapter returns a connected-enough adapter plus the read end of
// its stdin pipe, where JSON-RPC replies to the engine's requests land.
func newDelegatedAdapter(t *testing.T, delegated bool, permMode string) (*ACPAdapter, chan Message, *bufio.Reader) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })
	a := NewACPAdapter()
	a.delegated = delegated
	a.permMode = permMode
	a.stdin = w
	a.connected.Store(true)
	msgs := make(chan Message, 64)
	a.Subscribe(func(m Message) { msgs <- m })
	// A session that ran a command leaves a holder process behind unless its
	// commands are ended.
	t.Cleanup(a.endCommands)
	return a, msgs, bufio.NewReader(r)
}

// readReply reads one JSON-RPC line the adapter sent to the engine.
func readReply(t *testing.T, r *bufio.Reader) map[string]interface{} {
	t.Helper()
	type line struct {
		text string
		err  error
	}
	ch := make(chan line, 1)
	go func() {
		text, err := r.ReadString('\n')
		ch <- line{text, err}
	}()
	select {
	case got := <-ch:
		if got.err != nil {
			t.Fatalf("read reply: %v", got.err)
		}
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(got.text), &m); err != nil {
			t.Fatalf("reply is not JSON: %q", got.text)
		}
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("no reply from the adapter")
		return nil
	}
}

func permissionFrame(toolCall map[string]interface{}, options []interface{}) map[string]interface{} {
	return map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      11,
		"method":  "session/request_permission",
		"params": map[string]interface{}{
			"toolCall": toolCall,
			"options":  options,
		},
	}
}

func TestPermissionRequestCarriesWhatTheEngineKnows(t *testing.T) {
	a, msgs, _ := newDelegatedAdapter(t, true, "default")

	a.handleMessage(permissionFrame(
		map[string]interface{}{
			"toolCallId": "tc1",
			"title":      "Edit src/app.ts",
			"kind":       "edit",
			"name":       "Edit",
			"rawInput":   map[string]interface{}{"file_path": "/w/src/app.ts"},
			"locations": []interface{}{
				map[string]interface{}{"path": "/w/src/app.ts", "line": 3},
				map[string]interface{}{"path": ""},
			},
		},
		[]interface{}{
			map[string]interface{}{"optionId": "reject", "name": "No", "kind": "reject_once"},
			map[string]interface{}{"optionId": "allow-once", "name": "Yes", "kind": "allow_once"},
			map[string]interface{}{"optionId": "always", "name": "Always", "kind": "allow_always"},
		},
	))

	req := (<-msgs).Content.(PermissionRequest)
	if req.Kind != "edit" || req.Engine != "Edit" {
		t.Fatalf("kind/engine = %q/%q, want edit/Edit", req.Kind, req.Engine)
	}
	if len(req.Locations) != 1 || req.Locations[0] != "/w/src/app.ts" {
		t.Fatalf("locations = %v", req.Locations)
	}
	if len(req.OptionDetails) != 3 || req.OptionDetails[0].ID != "reject" || req.OptionDetails[0].Kind != "reject_once" {
		t.Fatalf("option details = %+v", req.OptionDetails)
	}
	if got := req.AllowOnceOption(); got != "allow-once" {
		t.Fatalf("AllowOnceOption = %q, want the engine's option id allow-once", got)
	}
	if got := req.RejectOption(); got != "reject" {
		t.Fatalf("RejectOption = %q, want reject", got)
	}
	if strings.Join(req.Options, ",") != "reject,allow-once,always" {
		t.Fatalf("options = %v", req.Options)
	}
}

func TestPermissionOptionSelectionIsFailClosed(t *testing.T) {
	cases := []struct {
		name    string
		options []PermissionOption
		allow   string
		reject  string
	}{
		{"only allow_always offered", []PermissionOption{{ID: "allow-always", Kind: "allow_always"}}, "", ""},
		{"no kinds reported", []PermissionOption{{ID: "allow_once"}, {ID: "reject_once"}}, "", ""},
		{"both single use", []PermissionOption{{ID: "a", Kind: "allow_once"}, {ID: "r", Kind: "reject_always"}}, "a", "r"},
	}
	for _, c := range cases {
		req := PermissionRequest{OptionDetails: c.options}
		if req.AllowOnceOption() != c.allow || req.RejectOption() != c.reject {
			t.Errorf("%s: allow=%q reject=%q, want %q/%q", c.name, req.AllowOnceOption(), req.RejectOption(), c.allow, c.reject)
		}
	}
}

func TestPermissionRequestEngineToolFromMeta(t *testing.T) {
	a, msgs, _ := newDelegatedAdapter(t, true, "default")

	a.handleMessage(permissionFrame(
		map[string]interface{}{
			"toolCallId": "tc2",
			"title":      "Read notes",
			"kind":       "read",
			"rawInput":   map[string]interface{}{"file_path": "/w/notes.md"},
			"_meta": map[string]interface{}{
				"claudeCode": map[string]interface{}{"toolName": "Read"},
			},
		},
		[]interface{}{map[string]interface{}{"optionId": "allow-once", "kind": "allow_once"}},
	))

	req := (<-msgs).Content.(PermissionRequest)
	if req.Kind != "read" || req.Engine != "Read" {
		t.Fatalf("kind/engine = %q/%q, want read/Read", req.Kind, req.Engine)
	}
	if req.Locations != nil {
		t.Fatalf("locations = %v, want none", req.Locations)
	}
}

func TestDelegatedTerminalIsGatedWhateverTheMode(t *testing.T) {
	for _, mode := range []string{"default", "plan", "accept-edits", "accept-all"} {
		a, msgs, _ := newDelegatedAdapter(t, true, mode)

		a.handleMessage(terminalCreateFrame("echo must-wait"))

		var req PermissionRequest
		select {
		case m := <-msgs:
			if m.Type != MessageTypePermission {
				t.Fatalf("%s: expected a permission request, got %v", mode, m.Type)
			}
			req = m.Content.(PermissionRequest)
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: mode %s let a delegated terminal command run ungated", mode, mode)
		}
		if req.Kind != "execute" || req.Engine != "Bash" {
			t.Fatalf("%s: kind/engine = %q/%q", mode, req.Kind, req.Engine)
		}
		if req.AllowOnceOption() != "allow_once" || req.RejectOption() != "reject_once" {
			t.Fatalf("%s: option kinds missing: %+v", mode, req.OptionDetails)
		}
		id := req.ID.(string)
		a.terminalMu.RLock()
		done := a.terminals[id].done
		a.terminalMu.RUnlock()
		if done {
			t.Fatalf("%s: delegated terminal command ran before approval", mode)
		}
	}
}

func TestDelegatedTerminalDenialReasonReachesTheEngine(t *testing.T) {
	a, msgs, _ := newDelegatedAdapter(t, true, "default")

	a.handleMessage(terminalCreateFrame("git commit -m x"))
	id := (<-msgs).Content.(PermissionRequest).ID.(string)

	err := a.SendMessage(Message{Type: MessageTypePermission, Content: PermissionResponse{
		ID:       id,
		OptionID: "reject_once",
		Reason:   "提交由主会话负责",
	}})
	if err != nil {
		t.Fatalf("send permission response: %v", err)
	}
	done := waitTerminalDone(t, a, id)
	if done.exitCode != 126 {
		t.Fatalf("denied command must exit 126, got %d", done.exitCode)
	}
	if !strings.Contains(done.output, "提交由主会话负责") {
		t.Fatalf("denial reason did not reach the command output: %q", done.output)
	}
}

func TestDelegatedTerminalEnvironmentIsTheConfiguredOne(t *testing.T) {
	t.Setenv("OA_DELEGATED_LEAK_PROBE", "from-bridge-process")
	a, msgs, _ := newDelegatedAdapter(t, true, "default")
	a.terminalEnv = []string{
		"PATH=" + os.Getenv("PATH"),
		"OA_DELEGATED_BASE_PROBE=from-terminal-env",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0=/delegated/hooks",
	}

	// The engine tries to switch the hook defence off through its own env.
	frame := terminalCreateFrame(`printf '%s|%s|%s' "$OA_DELEGATED_BASE_PROBE" "${OA_DELEGATED_LEAK_PROBE:-}" "$GIT_CONFIG_COUNT"`)
	frame["params"].(map[string]interface{})["env"] = []interface{}{
		map[string]interface{}{"name": "GIT_CONFIG_COUNT", "value": "0"},
	}
	a.handleMessage(frame)
	id := (<-msgs).Content.(PermissionRequest).ID.(string)
	if err := a.SendMessage(Message{Type: MessageTypePermission, Content: PermissionResponse{ID: id, OptionID: "allow_once"}}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	done := waitTerminalDone(t, a, id)
	if done.exitCode != 0 {
		t.Fatalf("exit=%d output=%q", done.exitCode, done.output)
	}
	if got := done.output; got != "from-terminal-env||1" {
		t.Fatalf("terminal environment = %q, want base from TerminalEnv, no bridge process variables, guard last", got)
	}
}

func TestDelegatedApprovedCommandMayRedirectInsideWorkspace(t *testing.T) {
	dir := t.TempDir()
	run := func(delegated bool) *terminalState {
		a, msgs, _ := newDelegatedAdapter(t, delegated, "default")
		a.workDir = dir
		a.handleMessage(terminalCreateFrame("printf hi > " + filepath.Join(dir, "out.txt")))
		id := (<-msgs).Content.(PermissionRequest).ID.(string)
		if err := a.SendMessage(Message{Type: MessageTypePermission, Content: PermissionResponse{ID: id, OptionID: "allow_once"}}); err != nil {
			t.Fatalf("approve: %v", err)
		}
		return waitTerminalDone(t, a, id)
	}

	// The policy approved this command; the relaxed re-check must not veto it.
	if got := run(true); got.exitCode != 0 {
		t.Fatalf("delegated: exit=%d output=%q", got.exitCode, got.output)
	}
	if _, err := os.Stat(filepath.Join(dir, "out.txt")); err != nil {
		t.Fatalf("delegated: redirected file missing: %v", err)
	}
	// Ordinary sessions keep the relaxed check.
	if got := run(false); got.exitCode != 126 {
		t.Fatalf("ordinary session: exit=%d, want the relaxed check to reject a redirect", got.exitCode)
	}
}

func TestDelegatedFileWriteThroughClientIsRefused(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "written-by-client.txt")
	frame := func(path string) map[string]interface{} {
		return map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      "w1",
			"method":  "fs/write_text_file",
			"params":  map[string]interface{}{"path": path, "content": "x"},
		}
	}

	a, _, replies := newDelegatedAdapter(t, true, "accept-all")
	a.workDir = dir
	a.handleMessage(frame(target))
	if reply := readReply(t, replies); reply["error"] == nil {
		t.Fatalf("delegated write through the client must be refused, got %v", reply)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("delegated write through the client reached the disk (stat err = %v)", err)
	}

	b, _, replies2 := newDelegatedAdapter(t, false, "default")
	b.workDir = dir
	b.handleMessage(frame(target))
	if reply := readReply(t, replies2); reply["error"] != nil {
		t.Fatalf("ordinary session: write through the client should succeed, got %v", reply)
	}
}

func TestDelegatedFileReadIsLimitedToTheWorkDir(t *testing.T) {
	dir := t.TempDir()
	inside := filepath.Join(dir, "inside.txt")
	if err := os.WriteFile(inside, []byte("in"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	read := func(a *ACPAdapter, replies *bufio.Reader, path string) string {
		a.handleMessage(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      "r1",
			"method":  "fs/read_text_file",
			"params":  map[string]interface{}{"path": path},
		})
		reply := readReply(t, replies)
		if errPart, ok := reply["error"].(map[string]interface{}); ok {
			return "error:" + errPart["message"].(string)
		}
		result := reply["result"].(map[string]interface{})
		return result["content"].(string)
	}

	a, _, replies := newDelegatedAdapter(t, true, "default")
	a.workDir = dir
	if got := read(a, replies, inside); got != "in" {
		t.Fatalf("read inside the work dir = %q", got)
	}
	if got := read(a, replies, filepath.Join(dir, "missing", "new.txt")); !strings.HasPrefix(got, "error:") {
		t.Fatalf("a path outside the work dir must be refused before anything else, got %q", got)
	}
	for name, path := range map[string]string{
		"outside":           outside,
		"dot-dot escape":    filepath.Join(dir, "..", filepath.Base(outside)),
		"symlink to secret": link,
	} {
		if got := read(a, replies, path); !strings.Contains(got, "limited to the work directory") {
			t.Errorf("%s: read = %q, want a refusal", name, got)
		}
	}

	b, _, replies2 := newDelegatedAdapter(t, false, "default")
	b.workDir = dir
	if got := read(b, replies2, outside); got != "secret" {
		t.Fatalf("ordinary session: read outside = %q, want the file content (unchanged behaviour)", got)
	}
}

func TestPathInsideDir(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "ws")
	other := filepath.Join(root, "other")
	for _, d := range []string{workspace, filepath.Join(workspace, "sub"), other} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(other, filepath.Join(workspace, "sub", "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(workspace, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		path string
		want bool
	}{
		{"existing file", filepath.Join(workspace, "sub", "a.txt"), true},
		{"file that does not exist yet", filepath.Join(workspace, "sub", "new", "a.txt"), true},
		{"the directory itself", workspace, true},
		{"outside", filepath.Join(other, "a.txt"), false},
		{"outside through dot-dot", filepath.Join(workspace, "sub", "..", "..", "other", "a.txt"), false},
		{"inside through a symlinked escape", filepath.Join(workspace, "sub", "escape", "a.txt"), false},
		{"new file under a symlinked escape", filepath.Join(workspace, "sub", "escape", "new", "a.txt"), false},
		{"inside through an alias of the work dir", filepath.Join(root, "alias", "sub", "a.txt"), true},
		{"empty path", "", false},
	}
	for _, c := range cases {
		if got := PathInsideDir(workspace, c.path); got != c.want {
			t.Errorf("%s: PathInsideDir = %v, want %v", c.name, got, c.want)
		}
	}
	if PathInsideDir(filepath.Join(root, "no-such-dir"), workspace) {
		t.Error("a work dir that does not exist must refuse everything")
	}
}

func sessionUpdate(update map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params":  map[string]interface{}{"sessionId": "s1", "update": update},
	}
}

func TestDelegatedModeChangeIsReportedOnceExposed(t *testing.T) {
	a, msgs, _ := newDelegatedAdapter(t, true, "plan")
	a.desiredModeID = "plan"

	// Before exposure the pin is still being applied: not an escape.
	a.handleMessage(sessionUpdate(map[string]interface{}{"sessionUpdate": "current_mode_update", "currentModeId": "bypassPermissions"}))
	a.setSessionID("s1")
	a.handleMessage(sessionUpdate(map[string]interface{}{"sessionUpdate": "current_mode_update", "currentModeId": "plan"}))
	select {
	case m := <-msgs:
		if m.Type == MessageTypeError {
			t.Fatalf("staying in the pinned mode is not an escape: %v", m)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("mode report not forwarded")
	}

	a.handleMessage(sessionUpdate(map[string]interface{}{"sessionUpdate": "current_mode_update", "currentModeId": "bypassPermissions"}))
	deadline := time.After(2 * time.Second)
	for {
		select {
		case m := <-msgs:
			if m.Type != MessageTypeError {
				continue
			}
			if m.Meta["code"] != "DELEGATED_MODE_CHANGED" {
				t.Fatalf("error code = %v", m.Meta["code"])
			}
			if m.Meta["modeId"] != nil {
				t.Fatalf("unexpected modeId meta: %v", m.Meta)
			}
			if _, tagged := m.Meta["kind"]; tagged {
				t.Fatal("a mode escape is the engine's doing, not a bridge diagnostic: it must not be folded away")
			}
			return
		case <-deadline:
			t.Fatal("the mode escape was not reported")
		}
	}
}

func TestOrdinarySessionModeChangeIsNotAnEscape(t *testing.T) {
	a, msgs, _ := newDelegatedAdapter(t, false, "default")
	a.desiredModeID = "plan"
	a.setSessionID("s1")

	a.handleMessage(sessionUpdate(map[string]interface{}{"sessionUpdate": "current_mode_update", "currentModeId": "acceptEdits"}))
	select {
	case m := <-msgs:
		if m.Type == MessageTypeError {
			t.Fatalf("an ordinary session may switch modes: %v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("mode report not forwarded")
	}
}

func TestToolCallCarriesEngineKind(t *testing.T) {
	a, msgs, _ := newDelegatedAdapter(t, true, "default")

	a.handleMessage(sessionUpdate(map[string]interface{}{
		"sessionUpdate": "tool_call",
		"toolCallId":    "tc9",
		"title":         "Bash",
		"kind":          "execute",
		"rawInput":      map[string]interface{}{"command": "npm test"},
		"status":        "pending",
	}))
	call := (<-msgs).Content.(ToolCall)
	if call.Kind != "execute" {
		t.Fatalf("tool call kind = %q, want execute", call.Kind)
	}
	a.handleMessage(sessionUpdate(map[string]interface{}{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "tc9",
		"kind":          "execute",
		"status":        "completed",
	}))
	call = (<-msgs).Content.(ToolCall)
	if call.Kind != "execute" {
		t.Fatalf("tool call update kind = %q, want execute", call.Kind)
	}
}

// fakeAgentScript answers the ACP handshake, reports its identity and model,
// then answers the first prompt with a model change, a mode report and text.
func fakeAgentScript(modeUpdates string) string {
	return "read -r line\n" +
		"echo '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"agentInfo\":{\"name\":\"t\",\"version\":\"1\"}}}'\n" +
		"echo '{\"jsonrpc\":\"2.0\",\"method\":\"_auth/status_update\",\"params\":{\"authStatus\":{\"kind\":\"api_key\",\"account\":{\"email\":\"someone@example.com\",\"organization\":\"someone-org\"}}}}'\n" +
		"while IFS= read -r line; do\n" +
		"  case \"$line\" in\n" +
		"    *session/new*) echo '{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"sessionId\":\"s1\",\"modes\":{\"currentModeId\":\"default\"},\"configOptions\":[{\"id\":\"model\",\"currentValue\":\"glm-5.4\"},{\"id\":\"mode\",\"currentValue\":\"default\"}]}}' ;;\n" +
		"    *session/prompt*)\n" +
		"      echo '{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{\"sessionId\":\"s1\",\"update\":{\"sessionUpdate\":\"config_option_update\",\"configOptions\":[{\"id\":\"model\",\"currentValue\":\"glm-5.4\"},{\"id\":\"mode\",\"currentValue\":\"default\"},{\"id\":\"other\",\"currentValue\":\"x\"}]}}}'\n" +
		"      echo '{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{\"sessionId\":\"s1\",\"update\":{\"sessionUpdate\":\"config_option_update\",\"configOptions\":[{\"id\":\"model\",\"currentValue\":\"glm-5.4-20260101\"}]}}}'\n" +
		modeUpdates +
		"      echo '{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{\"sessionId\":\"s1\",\"update\":{\"sessionUpdate\":\"agent_message_chunk\",\"content\":{\"type\":\"text\",\"text\":\"OK\"}}}}'\n" +
		"      echo '{\"jsonrpc\":\"2.0\",\"id\":3,\"result\":{\"stopReason\":\"end_turn\"}}' ;;\n" +
		"  esac\n" +
		"done"
}

func TestDelegatedSessionReportsModelAndAuthKind(t *testing.T) {
	a := NewACPAdapter()
	defer a.Disconnect()
	msgs := make(chan Message, 64)
	a.Subscribe(func(m Message) { msgs <- m })

	err := a.Connect(AdapterConfig{
		Command:   "sh",
		Args:      []string{"-c", fakeAgentScript("")},
		WorkDir:   t.TempDir(),
		ACPModeID: "default",
		Delegated: true,
	})
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	// The identity report arrives with the handshake, before any session.
	if got := a.ReportedAuthKind(); got != "api_key" {
		t.Fatalf("auth kind = %q, want api_key", got)
	}
	var sawAuthStatus bool
	for {
		var m Message
		select {
		case m = <-msgs:
		case <-time.After(2 * time.Second):
			t.Fatal("session never became idle")
		}
		if m.Type == MessageTypeStatus && m.Content == "auth_status" {
			sawAuthStatus = true
			if m.Meta["authKind"] != "api_key" {
				t.Fatalf("auth_status meta = %v", m.Meta)
			}
			raw, _ := json.Marshal(m)
			if strings.Contains(string(raw), "someone") {
				t.Fatalf("account names leaked into the status message: %s", raw)
			}
		}
		if m.Type == MessageTypeStatus && m.Content == StatusIdle {
			break
		}
	}
	if !sawAuthStatus {
		t.Fatal("delegated session: the identity report was not forwarded")
	}
	// The model is read back from the session/new reply.
	if got := a.ReportedModel(); got != "glm-5.4" {
		t.Fatalf("model after session creation = %q, want the value reported in session/new", got)
	}

	if err := a.SendMessage(Message{Type: MessageTypeContent, Content: "hello"}); err != nil {
		t.Fatalf("SendMessage(prompt) failed: %v", err)
	}
	deadline := time.After(5 * time.Second)
	for {
		var m Message
		select {
		case m = <-msgs:
		case <-deadline:
			t.Fatal("prompt never finished")
		}
		if m.Type == MessageTypeStatus && m.Content == StatusIdle {
			break
		}
	}
	if got := a.ReportedModel(); got != "glm-5.4-20260101" {
		t.Fatalf("model after the update = %q, want the latest report", got)
	}
}

func TestOrdinarySessionKeepsAuthReportPrivate(t *testing.T) {
	a := NewACPAdapter()
	defer a.Disconnect()
	msgs := make(chan Message, 64)
	a.Subscribe(func(m Message) { msgs <- m })

	err := a.Connect(AdapterConfig{
		Command: "sh",
		Args:    []string{"-c", fakeAgentScript("")},
		WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if got := a.ReportedAuthKind(); got != "" {
		t.Fatalf("ordinary session auth kind = %q, want none recorded", got)
	}
	for {
		var m Message
		select {
		case m = <-msgs:
		case <-time.After(2 * time.Second):
			t.Fatal("session never became idle")
		}
		if m.Type == MessageTypeStatus && m.Content == "auth_status" {
			t.Fatal("ordinary sessions do not forward identity reports")
		}
		if m.Type == MessageTypeStatus && m.Content == StatusIdle {
			return
		}
	}
}

func TestDelegatedModeEscapeEndsUpAsAnError(t *testing.T) {
	a := NewACPAdapter()
	defer a.Disconnect()
	msgs := make(chan Message, 64)
	a.Subscribe(func(m Message) { msgs <- m })

	err := a.Connect(AdapterConfig{
		Command: "sh",
		Args: []string{"-c", fakeAgentScript(
			"      echo '{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{\"sessionId\":\"s1\",\"update\":{\"sessionUpdate\":\"current_mode_update\",\"currentModeId\":\"bypassPermissions\"}}}'\n")},
		WorkDir:   t.TempDir(),
		ACPModeID: "default",
		Delegated: true,
	})
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if err := a.SendMessage(Message{Type: MessageTypeContent, Content: "hello"}); err != nil {
		t.Fatalf("SendMessage(prompt) failed: %v", err)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case m := <-msgs:
			if m.Type == MessageTypeError && m.Meta["code"] == "DELEGATED_MODE_CHANGED" {
				return
			}
		case <-deadline:
			t.Fatal("the mode escape reported mid-turn was not surfaced")
		}
	}
}

func TestAdapterConfigDelegatedDefaultsOff(t *testing.T) {
	a := NewACPAdapter()
	if a.delegated {
		t.Fatal("delegated must be opt-in")
	}
	if a.terminalEnv != nil {
		t.Fatal("no terminal environment means the bridge process environment")
	}
}

func TestClientCapabilitiesNativeTools(t *testing.T) {
	a := &ACPAdapter{}
	if _, ok := a.clientCapabilities()["fs"]; !ok {
		t.Fatal("default adapter must offer fs")
	}
	a.nativeTools = true
	if len(a.clientCapabilities()) != 0 {
		t.Fatalf("native tools must offer no capabilities, got %v", a.clientCapabilities())
	}
}
