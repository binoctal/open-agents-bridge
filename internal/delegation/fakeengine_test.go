package delegation

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// The stand-in engine: a process that speaks the adapter's wire protocol and
// does what a plan says. A test starts it through the real session manager
// (the "replay" session type points at this test binary) and it plays the
// engine of a delegated round — starting sessions, answering prompts, asking
// permission, running terminal commands through the bridge, failing on cue.
//
// Plans live in one directory per test (fakeEngineDirEnv):
//
//	<role>.proc     what every process of the role reports about itself:
//	                  model=<name>            the model session/new reports
//	                  auth=<kind>             the identity it reports
//	                  start-mode=<mode>       the permission mode it starts in
//	                                          (by default one the bridge never
//	                                          asks for, so it always sets its own)
//	                  mode-fail               session/set_mode gets an error
//	                  crash=<code>            exits before answering anything
//	                  hang                    never answers initialize
//	                  stderr=<text>           a line written to stderr at start
//	                "3:model=x" holds for the third process of the role only.
//	<role>.script   what a prompt gets, in sections keyed by a marker of the
//	                prompt text; "probe" is the first-use check and lines
//	                above every section are the default.
//
//	                  probe
//	                  text OK
//
//	                  add-login
//	                  tool read src/a.ts
//	                  text 做完了
//
//	Directives of a section:
//	  text|final <text>     a chunk of the answer (\n is a newline)
//	  think <text>          a chunk of thought
//	  tool <kind> <target>  a tool call that completes
//	  perm <kind> <options|-> <target>
//	                       a permission request; the options are ids such as
//	                       allow_once,allow_always,reject_once, or "-" for the
//	                       usual ones; an edit that was allowed is carried out
//	  terminal <command>    a terminal command, run by the bridge
//	  write <path> <text>   a file write through the bridge
//	  edit <path> <text>    a file changed by the engine itself, as its own
//	                       edit tool would (an edit asks permission first)
//	  usage <used> <size>   a usage report
//	  model <name>          the session now reports another model
//	  auth <kind>           the session reports another identity
//	  mode <id>             the session reports another permission mode
//	  stderr <text>         a line on stderr
//	  sleep <ms>            wait, or end as cancelled
//	  stall                 say nothing until cancelled
//	  quiet <ms> <times>    wait, saying only what the round never sees, every <ms>
//	  end <stopReason>      end the turn; refuse is end refusal
//	  error <code> <text>   answer the prompt with a JSON-RPC error
//	  exit <code>           leave in the middle of the turn
//
// Every process writes <role>.<n>.env (the names of its environment, the
// values of the test's own variables) and <role>.<n>.log (one JSON object per
// line: what it was asked and what it answered).

const (
	// fakeEngineDirEnv names the directory of the plans and the logs. Only a
	// test sets it, for the engine processes it starts.
	fakeEngineDirEnv = "OA_FAKE_ENGINE_DIR"

	// fakeDefaultAnswer is what the engine answers a prompt with no plan.
	fakeDefaultAnswer = "默认答复"
	// fakeReplyTimeout bounds the wait for one answer from the bridge.
	fakeReplyTimeout = 2 * time.Minute
	// fakeLifetime bounds the life of one engine process.
	fakeLifetime = 10 * time.Minute
	// fakePromptLogChars bounds the prompt text a log line keeps.
	fakePromptLogChars = 4000
)

// TestMain makes the adapter's turn watchdog look often enough to catch the
// stall of a test's round.
func TestMain(m *testing.M) {
	protocol.TurnWatchdogInterval = 200 * time.Millisecond
	os.Exit(m.Run())
}

// TestDelegationEngineHelper is the stand-in engine process. It does nothing
// in a normal test run: only a process started with fakeEngineDirEnv set —
// an engine the session manager launched — runs the wire loop.
func TestDelegationEngineHelper(t *testing.T) {
	dir := os.Getenv(fakeEngineDirEnv)
	if dir == "" {
		return
	}
	os.Exit(runFakeEngine(dir))
}

// fakeProc is what one engine process reports about itself.
type fakeProc struct {
	model     string
	auth      string
	startMode string
	modeFail  bool
	hang      bool
	crashing  bool
	crash     int
	stderr    string
}

// fakeScript is one section of a plan: the lines for prompts holding marker.
type fakeScript struct {
	marker string
	lines  []string
}

// fakeEvent is one line of an engine process's log.
type fakeEvent struct {
	At     int64  `json:"at"`
	Ev     string `json:"ev"`
	Text   string `json:"text,omitempty"`
	Option string `json:"option,omitempty"`
	Path   string `json:"path,omitempty"`
	Cwd    string `json:"cwd,omitempty"`
	Mode   string `json:"mode,omitempty"`
	Exit   *int   `json:"exit,omitempty"`
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
}

// fakeWire is one message of the wire protocol, either direction.
type fakeWire struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *fakeWireError  `json:"error,omitempty"`
}

// fakeWireError is the error object of a reply.
type fakeWireError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// fakeAgent is the state of one engine process.
type fakeAgent struct {
	dir  string
	role string
	n    int
	proc fakeProc

	defaultLines []string
	sections     []fakeScript

	log   *os.File
	logMu sync.Mutex
	outMu sync.Mutex

	cwd       string
	sessionID string
	mode      string
	seq       int

	mu      sync.Mutex
	pending map[string]chan fakeWire

	turnMu  sync.Mutex
	turnEnd chan struct{}
}

func runFakeEngine(dir string) int {
	time.AfterFunc(fakeLifetime, func() { os.Exit(4) })
	role := filepath.Base(os.Getenv(fakeConfigDir))
	if role == "" || role == "." || role == string(filepath.Separator) {
		role = "unknown"
	}
	a := &fakeAgent{dir: dir, role: role, pending: map[string]chan fakeWire{}}
	if err := a.claim(); err != nil {
		fmt.Fprintf(os.Stderr, "fake engine: %v\n", err)
		return 5
	}
	a.proc = parseFakeProc(readFakePlan(filepath.Join(dir, role+".proc")), a.n)
	a.defaultLines, a.sections = parseFakeScript(readFakePlan(filepath.Join(dir, role+".script")))
	a.logf(fakeEvent{Ev: "start", Cwd: os.Getenv("PWD")})
	if a.proc.stderr != "" {
		fmt.Fprintln(os.Stderr, a.proc.stderr)
	}
	if a.proc.crashing {
		code := a.proc.crash
		a.logf(fakeEvent{Ev: "exit", Exit: &code})
		os.Exit(code)
	}
	return a.loop()
}

// claim takes the first free number of the role. The environment file is the
// claim: once a log exists its environment file is complete.
func (a *fakeAgent) claim() error {
	for n := 1; n < 1000; n++ {
		env := filepath.Join(a.dir, fmt.Sprintf("%s.%d.env", a.role, n))
		f, err := os.OpenFile(env, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		a.n = n
		if err := writeFakeEnv(f); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		a.log, err = os.OpenFile(filepath.Join(a.dir, fmt.Sprintf("%s.%d.log", a.role, n)),
			os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		return nil
	}
	return errors.New("too many processes of one role")
}

// writeFakeEnv writes the environment: every name, and the value of the
// variables the test itself put there. A credential is never written out.
func writeFakeEnv(w io.Writer) error {
	names := make([]string, 0, 64)
	seen := map[string]string{}
	for _, kv := range os.Environ() {
		name, value, _ := strings.Cut(kv, "=")
		names = append(names, name)
		seen[name] = value
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		switch {
		case name == fakeAPIKey || name == fakeAuthToken:
			fmt.Fprintf(&b, "%s=<set>\n", name)
		case strings.HasPrefix(name, "FAKE_") || strings.HasPrefix(name, "GIT_CONFIG_"):
			fmt.Fprintf(&b, "%s=%s\n", name, seen[name])
		default:
			fmt.Fprintln(&b, name)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// readFakePlan reads a plan file; a missing one is an empty plan.
func readFakePlan(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

// parseFakeProc reads <role>.proc.
func parseFakeProc(text string, n int) fakeProc {
	p := fakeProc{model: strings.TrimSpace(os.Getenv(fakeModel)), startMode: "acceptEdits"}
	if p.model == "" {
		p.model = "fake-unknown"
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// "3:model=x" holds for the third process of the role only.
		if head, rest, found := strings.Cut(line, ":"); found && !strings.Contains(head, "=") {
			if only, err := strconv.Atoi(head); err != nil || only != n {
				continue
			}
			line = strings.TrimSpace(rest)
		}
		key, value, _ := strings.Cut(line, "=")
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(key) {
		case "model":
			p.model = value
		case "auth":
			p.auth = value
		case "start-mode":
			p.startMode = value
		case "mode-fail":
			p.modeFail = true
		case "hang":
			p.hang = true
		case "crash":
			p.crash, _ = strconv.Atoi(value)
			p.crashing = true
		case "stderr":
			p.stderr = unescapeFake(value)
		default:
			fmt.Fprintf(os.Stderr, "fake engine: unknown setting %q\n", line)
		}
	}
	return p
}

// parseFakeScript reads <role>.script: sections of directives keyed by a
// marker. Lines above every marker are the default script.
func parseFakeScript(text string) (defaultLines []string, sections []fakeScript) {
	cur := fakeScript{}
	close := func() {
		if cur.marker != "" || len(cur.lines) > 0 {
			sections = append(sections, cur)
		}
	}
	for _, raw := range strings.Split(text, "\n") {
		if strings.TrimSpace(raw) == "" || strings.HasPrefix(strings.TrimSpace(raw), "#") {
			continue
		}
		if raw == strings.TrimLeft(raw, " \t") {
			// Not indented: a line that opens a section.
			close()
			cur = fakeScript{marker: strings.TrimSpace(raw)}
			continue
		}
		cur.lines = append(cur.lines, strings.TrimSpace(raw))
	}
	close()
	if len(sections) > 0 && sections[0].marker == "" {
		defaultLines = sections[0].lines
		sections = sections[1:]
	}
	return defaultLines, sections
}

// scriptFor picks the lines for a prompt: the section whose marker the prompt
// holds, the default, or the default answer.
func (a *fakeAgent) scriptFor(prompt string) []string {
	if prompt == probePrompt {
		for _, s := range a.sections {
			if s.marker == "probe" {
				return s.lines
			}
		}
		return []string{"text OK"}
	}
	for _, s := range a.sections {
		if s.marker != "" && strings.Contains(prompt, s.marker) {
			return s.lines
		}
	}
	if len(a.defaultLines) > 0 {
		return a.defaultLines
	}
	return []string{"text " + fakeDefaultAnswer}
}

// unescapeFake turns the "\n" of a plan into a newline.
func unescapeFake(s string) string {
	return strings.ReplaceAll(s, `\n`, "\n")
}

// loop reads the bridge's messages until its end of the pipe closes.
func (a *fakeAgent) loop() int {
	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			a.handle(line)
		}
		if err != nil {
			a.logf(fakeEvent{Ev: "eof"})
			return 3
		}
	}
}

// handle answers one message of the bridge.
func (a *fakeAgent) handle(line []byte) {
	var msg fakeWire
	if err := json.Unmarshal(line, &msg); err != nil {
		fmt.Fprintf(os.Stderr, "fake engine: not JSON: %v\n", err)
		return
	}
	var params struct {
		Cwd    string `json:"cwd"`
		ModeID string `json:"modeId"`
		Reason string `json:"reason"`
		Prompt []struct {
			Text string `json:"text"`
		} `json:"prompt"`
	}
	_ = json.Unmarshal(msg.Params, &params)

	switch msg.Method {
	case "":
		a.deliver(msg)
	case "initialize":
		if a.proc.hang {
			a.logf(fakeEvent{Ev: "hang"})
			return
		}
		a.reply(msg.ID, map[string]any{
			"protocolVersion": 1,
			"agentCapabilities": map[string]any{
				"loadSession": false,
				"promptCapabilities": map[string]any{
					"image": false, "audio": false, "embeddedContext": true,
				},
			},
			"authMethods": []any{},
			"agentInfo":   map[string]any{"name": "fake-engine", "version": "0"},
		})
	case "session/new":
		a.sessionID = fmt.Sprintf("fake-%s-%d", a.role, a.n)
		a.cwd = params.Cwd
		a.mode = a.proc.startMode
		a.logf(fakeEvent{Ev: "session", Text: a.sessionID, Cwd: a.cwd})
		a.reply(msg.ID, map[string]any{
			"sessionId": a.sessionID,
			"modes": map[string]any{
				"currentModeId": a.mode,
				"availableModes": []any{
					map[string]any{"id": "default", "name": "Default"},
					map[string]any{"id": "plan", "name": "Plan"},
					map[string]any{"id": "acceptEdits", "name": "Accept edits"},
				},
			},
			"configOptions": []any{
				map[string]any{"id": "model", "currentValue": a.proc.model},
			},
		})
		if a.proc.auth != "" {
			a.reportAuth(a.proc.auth)
		}
	case "session/set_mode":
		a.logf(fakeEvent{Ev: "set_mode", Mode: params.ModeID})
		if a.proc.modeFail {
			a.replyError(msg.ID, -32602, "mode "+params.ModeID+" is not available")
			return
		}
		a.mode = params.ModeID
		a.reply(msg.ID, map[string]any{})
	case "session/prompt":
		if len(params.Prompt) == 0 {
			a.replyError(msg.ID, -32602, "no prompt")
			return
		}
		a.startTurn(msg.ID, params.Prompt[0].Text)
	case "session/cancel":
		a.logf(fakeEvent{Ev: "cancel", Text: params.Reason})
		a.endTurn()
	case "session/close":
		a.logf(fakeEvent{Ev: "close"})
		if len(msg.ID) > 0 {
			a.reply(msg.ID, map[string]any{})
		}
	default:
		if len(msg.ID) > 0 {
			a.replyError(msg.ID, -32601, "method not found: "+msg.Method)
		}
	}
}

// startTurn runs the script of a prompt on its own goroutine; the loop keeps
// reading while it runs.
func (a *fakeAgent) startTurn(id json.RawMessage, text string) {
	a.logf(fakeEvent{Ev: "prompt", Text: Cut(text, fakePromptLogChars)})
	end := make(chan struct{})
	a.turnMu.Lock()
	a.turnEnd = end
	a.turnMu.Unlock()
	go a.runScript(id, a.scriptFor(text), end)
}

// endTurn signals the turn in flight that the bridge cancelled it.
func (a *fakeAgent) endTurn() {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	if a.turnEnd != nil {
		close(a.turnEnd)
		a.turnEnd = nil
	}
}

// runScript plays the lines of a prompt's script and answers the prompt.
func (a *fakeAgent) runScript(id json.RawMessage, script []string, end <-chan struct{}) {
	stopReason := "end_turn"
	finish := func() {
		a.logf(fakeEvent{Ev: "end", Text: stopReason})
		a.reply(id, map[string]any{"stopReason": stopReason})
	}
	for _, line := range script {
		name, arg, _ := strings.Cut(line, " ")
		switch name {
		case "text", "final":
			a.chunk("agent_message_chunk", arg)
		case "think":
			a.chunk("agent_thought_chunk", arg)
		case "tool":
			kind, target, _ := strings.Cut(arg, " ")
			a.toolCall(kind, target, "completed")
		case "toolfail":
			kind, target, _ := strings.Cut(arg, " ")
			a.toolCall(kind, target, "failed")
		case "perm":
			if !a.permission(arg, end) {
				stopReason = "cancelled"
			}
		case "terminal":
			if !a.terminal(arg, end) {
				stopReason = "cancelled"
			}
		case "write":
			path, content, _ := strings.Cut(arg, " ")
			if !a.writeFile(path, unescapeFake(content), end) {
				stopReason = "cancelled"
			}
		case "edit":
			path, content, _ := strings.Cut(arg, " ")
			a.editFile(path, unescapeFake(content))
		case "usage":
			used, size, _ := strings.Cut(arg, " ")
			a.update("usage_update", map[string]any{"used": fakeNumber(used), "size": fakeNumber(size)})
		case "model":
			a.update("config_option_update", map[string]any{
				"configOptions": []any{map[string]any{"id": "model", "currentValue": arg}},
			})
		case "auth":
			a.reportAuth(arg)
		case "mode":
			a.update("current_mode_update", map[string]any{"currentModeId": arg})
		case "stderr":
			fmt.Fprintln(os.Stderr, unescapeFake(arg))
		case "sleep":
			if !fakeWait(time.Duration(fakeNumber(arg))*time.Millisecond, end) {
				stopReason = "cancelled"
			}
		case "stall":
			fakeWait(fakeLifetime, end)
			stopReason = "cancelled"
			finish()
			return
		case "quiet":
			// "quiet <ms> <times>": for that long in all the agent says only
			// what the bridge does not pass on — an update of a kind the
			// round does not know — one every <ms>. The engine hears its
			// agent; the round hears nothing.
			gap, times, _ := strings.Cut(arg, " ")
			for i := 0; i < int(fakeNumber(times)); i++ {
				if !fakeWait(time.Duration(fakeNumber(gap))*time.Millisecond, end) {
					stopReason = "cancelled"
					break
				}
				a.update("quiet_heartbeat", map[string]any{})
			}
		case "refuse", "end":
			if arg == "" {
				arg = "refusal"
			}
			stopReason = arg
			finish()
			return
		case "error":
			code, message, _ := strings.Cut(arg, " ")
			a.logf(fakeEvent{Ev: "error", Text: message})
			a.replyError(id, int(fakeNumber(code)), unescapeFake(message))
			return
		case "exit":
			code := int(fakeNumber(arg))
			a.logf(fakeEvent{Ev: "exit", Exit: &code})
			os.Exit(code)
		default:
			fmt.Fprintf(os.Stderr, "fake engine: unknown directive %q\n", line)
		}
	}
	finish()
}

// fakeWait waits unless the turn is cancelled; false when it was.
func fakeWait(d time.Duration, end <-chan struct{}) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-end:
		return false
	}
}

func fakeNumber(s string) float64 {
	n, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return n
}

// update sends one session/update notification. The kind of update travels in
// the sessionUpdate field of the update entry; everything else sits beside it.
func (a *fakeAgent) update(kind string, fields map[string]any) {
	fields["sessionUpdate"] = kind
	a.notify("session/update", map[string]any{"sessionId": a.sessionID, "update": fields})
}

// chunk sends a piece of the model's answer or thinking.
func (a *fakeAgent) chunk(kind, text string) {
	a.update(kind, map[string]any{"content": map[string]any{"type": "text", "text": unescapeFake(text)}})
}

// reportAuth sends the identity report of the engine. Like a real engine's it
// also names an account, which must never reach a record.
func (a *fakeAgent) reportAuth(kind string) {
	a.notify("_auth/status_update", map[string]any{
		"sessionId": a.sessionID,
		"authStatus": map[string]any{
			"kind":         kind,
			"email":        "nobody@example.invalid",
			"organization": "no-organization",
		},
	})
}

// toolCall emits a tool call that ends at once with status: completed or
// failed.
func (a *fakeAgent) toolCall(kind, target, status string) {
	id := a.nextID("tc")
	a.update("tool_call", map[string]any{
		"toolCallId": id, "title": target, "kind": kind, "status": "pending",
		"rawInput": fakeToolInput(kind, target),
	})
	a.update("tool_call_update", map[string]any{
		"toolCallId": id, "status": status, "rawOutput": "ok",
	})
}

// fakeToolInput is the input of a call: a command or a path.
func fakeToolInput(kind, target string) map[string]any {
	if kind == "execute" {
		return map[string]any{"command": target}
	}
	return map[string]any{"file_path": target}
}

// permission asks the bridge to decide a tool call and logs the option it
// chose. The line is "perm <kind> <options|-> <target>": the options the
// engine offers or "-" for the usual ones, then the target, which may hold
// spaces. An edit that was allowed is carried out, the way an engine performs
// the call it was allowed. False when the turn was cancelled while waiting.
func (a *fakeAgent) permission(arg string, end <-chan struct{}) bool {
	kind, rest, _ := strings.Cut(arg, " ")
	optionList, target, _ := strings.Cut(rest, " ")
	options := optionList
	if options == "-" {
		options = ""
	}
	if options == "" {
		options = "allow_once,reject_once"
		if kind == "edit" {
			options = "allow_once,allow_always,reject_once"
		}
	}
	id := a.nextID("perm")
	var offered []any
	for _, option := range strings.Split(options, ",") {
		offered = append(offered, map[string]any{
			"optionId": option, "name": strings.ReplaceAll(option, "_", " "), "kind": option,
		})
	}
	a.logf(fakeEvent{Ev: "ask", Text: kind + " " + target})
	reply, ok := a.call("session/request_permission", map[string]any{
		"sessionId": a.sessionID,
		"toolCall": map[string]any{
			"toolCallId": a.nextID("tc"), "title": target, "kind": kind,
			"rawInput": fakeToolInput(kind, target),
		},
		"options": offered,
	}, id, end)
	if !ok {
		return false
	}
	event := fakeEvent{Ev: "perm", Path: target}
	var chosen struct {
		Outcome struct {
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	_ = json.Unmarshal(reply.Result, &chosen)
	if reply.Error != nil || chosen.Outcome.OptionID == "" {
		event.Error = "no option chosen"
		if reply.Error != nil {
			event.Error = reply.Error.Message
		}
	} else {
		event.Option = chosen.Outcome.OptionID
	}
	a.logf(event)
	if kind == "edit" && strings.HasPrefix(event.Option, "allow") {
		a.editFile(target, "changed by "+a.role)
	}
	return true
}

// terminal runs a command through the bridge's terminal and logs how it went.
// False when the turn was cancelled while waiting.
func (a *fakeAgent) terminal(command string, end <-chan struct{}) bool {
	reply, ok := a.call("terminal/create", map[string]any{
		"sessionId": a.sessionID, "command": command, "outputByteLimit": 32000,
	}, a.nextID("req"), end)
	if !ok {
		return false
	}
	if reply.Error != nil {
		a.logf(fakeEvent{Ev: "terminal", Text: command, Error: reply.Error.Message})
		return true
	}
	var created struct {
		TerminalID string `json:"terminalId"`
	}
	_ = json.Unmarshal(reply.Result, &created)
	waited, ok := a.call("terminal/wait_for_exit", map[string]any{"terminalId": created.TerminalID}, a.nextID("req"), end)
	if !ok {
		return false
	}
	served, ok := a.call("terminal/output", map[string]any{"terminalId": created.TerminalID}, a.nextID("req"), end)
	if !ok {
		return false
	}
	a.call("terminal/release", map[string]any{"terminalId": created.TerminalID}, a.nextID("req"), end)
	event := fakeEvent{Ev: "terminal", Text: command}
	// Both replies carry the exit code; the output of the command comes from
	// terminal/output, which an engine reads after the process has exited.
	type exitStatus struct {
		Code int `json:"exitCode"`
	}
	var waitedStatus struct {
		Exit exitStatus `json:"exitStatus"`
	}
	var servedStatus struct {
		Output string     `json:"output"`
		Exit   exitStatus `json:"exitStatus"`
	}
	_ = json.Unmarshal(waited.Result, &waitedStatus)
	_ = json.Unmarshal(served.Result, &servedStatus)
	code := servedStatus.Exit.Code
	if served.Error != nil {
		code = waitedStatus.Exit.Code
		event.Error = served.Error.Message
	}
	event.Exit = &code
	event.Output = servedStatus.Output
	a.logf(event)
	return true
}

// writeFile asks the bridge to write a file and logs the answer it got. False
// when the turn was cancelled while waiting.
func (a *fakeAgent) writeFile(path, content string, end <-chan struct{}) bool {
	reply, ok := a.call("fs/write_text_file", map[string]any{
		"sessionId": a.sessionID, "path": path, "content": content,
	}, a.nextID("req"), end)
	if !ok {
		return false
	}
	event := fakeEvent{Ev: "write", Path: path}
	if reply.Error != nil {
		event.Error = reply.Error.Message
	} else {
		event.Option = "ok"
	}
	a.logf(event)
	return true
}

// editFile changes a file of the workspace the way the engine's own edit tool
// does — on its own, not through the bridge — and logs it. A relative path is
// taken from the session's working directory.
func (a *fakeAgent) editFile(path, content string) {
	full := path
	if !filepath.IsAbs(full) {
		full = filepath.Join(a.cwd, path)
	}
	event := fakeEvent{Ev: "edit", Path: path}
	err := os.MkdirAll(filepath.Dir(full), 0o700)
	if err == nil {
		err = os.WriteFile(full, []byte(content), 0o600)
	}
	if err != nil {
		event.Error = err.Error()
	}
	a.logf(event)
}

// call sends a request to the bridge and waits for its reply. False when the
// turn was cancelled while waiting; a bridge that never answers ends the
// process.
func (a *fakeAgent) call(method string, params map[string]any, id string, end <-chan struct{}) (fakeWire, bool) {
	ch := make(chan fakeWire, 1)
	a.mu.Lock()
	a.pending[id] = ch
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.pending, id)
		a.mu.Unlock()
	}()
	a.send(fakeWire{JSONRPC: "2.0", ID: json.RawMessage(`"` + id + `"`), Method: method, Params: mustJSON(params)})
	timer := time.NewTimer(fakeReplyTimeout)
	defer timer.Stop()
	select {
	case reply := <-ch:
		return reply, true
	case <-end:
		return fakeWire{}, false
	case <-timer.C:
		a.logf(fakeEvent{Ev: "timeout", Text: method})
		os.Exit(6)
		return fakeWire{}, false
	}
}

// deliver hands a reply of the bridge to the request waiting for it. The id
// travels on the wire with its quotes; the waiter is keyed without them.
func (a *fakeAgent) deliver(msg fakeWire) {
	a.mu.Lock()
	ch := a.pending[strings.Trim(string(msg.ID), `"`)]
	a.mu.Unlock()
	if ch == nil {
		fmt.Fprintf(os.Stderr, "fake engine: a reply nobody waits for: %s\n", msg.ID)
		return
	}
	ch <- msg
}

// reply answers a request of the bridge.
func (a *fakeAgent) reply(id json.RawMessage, result any) {
	if len(id) == 0 {
		return
	}
	a.send(fakeWire{JSONRPC: "2.0", ID: id, Result: mustJSON(result)})
}

// replyError refuses a request of the bridge.
func (a *fakeAgent) replyError(id json.RawMessage, code int, message string) {
	a.send(fakeWire{JSONRPC: "2.0", ID: id, Error: &fakeWireError{Code: code, Message: message}})
}

// notify sends a message the bridge does not answer.
func (a *fakeAgent) notify(method string, params any) {
	a.send(fakeWire{JSONRPC: "2.0", Method: method, Params: mustJSON(params)})
}

// send writes one message as one line.
func (a *fakeAgent) send(msg fakeWire) {
	line, err := json.Marshal(msg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake engine: cannot encode a message: %v\n", err)
		os.Exit(7)
		return
	}
	a.outMu.Lock()
	defer a.outMu.Unlock()
	if _, err := os.Stdout.Write(append(line, '\n')); err != nil {
		os.Exit(7)
	}
}

// nextID numbers the requests of one process.
func (a *fakeAgent) nextID(prefix string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seq++
	return fmt.Sprintf("%s-%d", prefix, a.seq)
}

// logf writes one line to the process's log.
func (a *fakeAgent) logf(ev fakeEvent) {
	ev.At = time.Now().UnixMilli()
	line, err := json.Marshal(ev)
	if err != nil {
		return
	}
	a.logMu.Lock()
	defer a.logMu.Unlock()
	if a.log != nil {
		_, _ = a.log.Write(append(line, '\n'))
	}
}

// mustJSON encodes the parameters of a message.
func mustJSON(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return data
}
