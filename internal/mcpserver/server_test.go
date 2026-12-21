package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation"
)

// session is a server on pipes, as a client sees it.
type session struct {
	t     *testing.T
	in    *io.PipeWriter
	out   *bufio.Reader
	done  chan error
	mu    sync.Mutex
	calls []delegation.Call
	msgs  []string
}

func newSession(t *testing.T, run Runner) *session {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &session{t: t, in: inW, out: bufio.NewReader(outR), done: make(chan error, 1)}
	srv := &Server{Name: "open-agents", Version: "test", Run: func(ctx context.Context, call delegation.Call, message string, out, errw io.Writer) (int, string) {
		s.mu.Lock()
		s.calls = append(s.calls, call)
		s.msgs = append(s.msgs, message)
		s.mu.Unlock()
		return run(ctx, call, message, out, errw)
	}}
	go func() {
		s.done <- srv.Serve(context.Background(), inR, outW)
		outW.Close()
	}()
	t.Cleanup(func() {
		inW.Close()
		select {
		case <-s.done:
		case <-time.After(5 * time.Second):
			t.Error("the server did not end after its input closed")
		}
	})
	return s
}

func (s *session) send(v any) {
	s.t.Helper()
	line, err := json.Marshal(v)
	if err != nil {
		s.t.Fatal(err)
	}
	if _, err := s.in.Write(append(line, '\n')); err != nil {
		s.t.Fatal(err)
	}
}

type response struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

func (s *session) read() response {
	s.t.Helper()
	ch := make(chan response, 1)
	go func() {
		line, err := s.out.ReadBytes('\n')
		if err != nil {
			close(ch)
			return
		}
		var r response
		if err := json.Unmarshal(line, &r); err != nil {
			s.t.Errorf("not JSON on the output: %q", line)
		}
		ch <- r
	}()
	select {
	case r, ok := <-ch:
		if !ok {
			s.t.Fatal("the output ended")
		}
		return r
	case <-time.After(5 * time.Second):
		s.t.Fatal("no answer")
		return response{}
	}
}

func (s *session) request(id int, method string, params any) response {
	s.t.Helper()
	s.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	return s.read()
}

type toolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

func (s *session) tool(id int, name string, args map[string]any) toolResult {
	s.t.Helper()
	r := s.request(id, "tools/call", map[string]any{"name": name, "arguments": args})
	if r.Error != nil {
		s.t.Fatalf("%s: rpc error %+v", name, r.Error)
	}
	var tr toolResult
	if err := json.Unmarshal(r.Result, &tr); err != nil || len(tr.Content) != 1 {
		s.t.Fatalf("%s: answer %s", name, r.Result)
	}
	return tr
}

func ok(ctx context.Context, call delegation.Call, message string, out, errw io.Writer) (int, string) {
	fmt.Fprintln(out, `{"command":"`+call.Command+`","status":"ok"}`)
	return 0, ""
}

func TestInitializeAnswersTheClientsVersionAndTools(t *testing.T) {
	s := newSession(t, ok)
	r := s.request(1, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "t", "version": "1"}})
	var init struct {
		ProtocolVersion string         `json:"protocolVersion"`
		Capabilities    map[string]any `json:"capabilities"`
		ServerInfo      struct{ Name string }
		Instructions    string
	}
	if err := json.Unmarshal(r.Result, &init); err != nil {
		t.Fatal(err)
	}
	if init.ProtocolVersion != "2025-06-18" || init.Capabilities["tools"] == nil || init.ServerInfo.Name != "open-agents" || init.Instructions == "" {
		t.Fatalf("initialize = %s", r.Result)
	}
	// A notification is not answered; the next request is.
	s.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	r = s.request(2, "initialize", map[string]any{"protocolVersion": "1999-01-01"})
	_ = json.Unmarshal(r.Result, &init)
	if init.ProtocolVersion != protocolVersions[0] || string(r.ID) != "2" {
		t.Fatalf("an unknown version is answered with %q (id %s)", init.ProtocolVersion, r.ID)
	}

	r = s.request(3, "tools/list", map[string]any{})
	var list struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema struct {
				Properties map[string]any `json:"properties"`
				Required   []string       `json:"required"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(r.Result, &list); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range list.Tools {
		names = append(names, tl.Name)
		for _, req := range tl.InputSchema.Required {
			if tl.InputSchema.Properties[req] == nil {
				t.Errorf("%s requires %s, which it does not describe", tl.Name, req)
			}
		}
		for p := range tl.InputSchema.Properties {
			if propSchemas[p] == nil {
				t.Errorf("%s takes %s, which has no schema", tl.Name, p)
			}
		}
	}
	want := "delegate_list delegate_plan delegate_auth delegate_status delegate_init delegate_regroup delegate_start delegate_send delegate_wait delegate_criteria delegate_cancel delegate_unlock delegate_lock_release delegate_merge delegate_archive delegate_decide delegate_config"
	if strings.Join(names, " ") != want {
		t.Fatalf("tools = %v", names)
	}

	if r := s.request(4, "resources/list", nil); r.Error == nil || r.Error.Code != codeNoMethod {
		t.Fatalf("an unknown method = %+v", r)
	}
	if r := s.request(5, "ping", nil); r.Error != nil {
		t.Fatalf("ping = %+v", r.Error)
	}
}

// start and send hand the round over: the task goes in as the standard
// input and the call is detached.
func TestStartAndSendHandTheRoundOver(t *testing.T) {
	s := newSession(t, ok)
	tr := s.tool(1, "delegate_start", map[string]any{"id": "dl-a1b2c3", "message": "任务书全文"})
	if tr.IsError || !strings.Contains(tr.Content[0].Text, `"command":"start"`) {
		t.Fatalf("start = %+v", tr)
	}
	tr = s.tool(2, "delegate_send", map[string]any{"id": "dl-a1b2c3", "role": "reviewer", "message": "看一下", "machine": "box"})
	if tr.IsError {
		t.Fatalf("send = %+v", tr)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	start, send := s.calls[0], s.calls[1]
	if start.Command != delegation.CmdStart || !start.Detach || start.MessageFile != "-" || s.msgs[0] != "任务书全文" {
		t.Fatalf("start call = %+v, message %q", start, s.msgs[0])
	}
	if send.Command != delegation.CmdSend || send.Role != "reviewer" || !send.Detach || send.Machine != "box" || s.msgs[1] != "看一下" {
		t.Fatalf("send call = %+v", send)
	}
}

// delegate_start and delegate_send expose timeout and forward it as the
// one-round override of the command line call.
func TestStartAndSendTimeoutIsForwarded(t *testing.T) {
	for _, name := range []string{"delegate_start", "delegate_send"} {
		tool, ok := toolNamed(name)
		if !ok {
			t.Fatalf("no tool %s", name)
		}
		found := false
		for _, prop := range tool.props {
			found = found || prop == "timeout"
		}
		if !found || propSchemas["timeout"]["type"] != "integer" {
			t.Errorf("%s timeout prop = %v, schema %+v", name, found, propSchemas["timeout"])
		}
	}

	s := newSession(t, ok)
	if tr := s.tool(1, "delegate_start", map[string]any{"id": "dl-a1b2c3", "message": "任务书", "timeout": 45}); tr.IsError {
		t.Fatalf("start with timeout = %+v", tr)
	}
	if tr := s.tool(2, "delegate_send", map[string]any{"id": "dl-a1b2c3", "role": "reviewer", "message": "看一下", "timeout": 30}); tr.IsError {
		t.Fatalf("send with timeout = %+v", tr)
	}
	s.mu.Lock()
	calls := append([]delegation.Call(nil), s.calls...)
	s.mu.Unlock()
	if len(calls) != 2 || calls[0].TimeoutMinutes != 45 || calls[1].TimeoutMinutes != 30 {
		t.Fatalf("calls = %+v", calls)
	}
	if tr := s.tool(3, "delegate_start", map[string]any{"id": "dl-a1b2c3", "message": "任务书", "timeout": 3}); !tr.IsError ||
		!strings.Contains(tr.Content[0].Text, "不小于 5 分钟") {
		t.Fatalf("start with timeout 3 = %+v", tr)
	}
}

// delegate_init passes the group to the command line call.
func TestInitToolCarriesTheGroup(t *testing.T) {
	s := newSession(t, ok)
	tr := s.tool(1, "delegate_init", map[string]any{"group": "日志改进"})
	if tr.IsError {
		t.Fatalf("init = %+v", tr)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calls) != 1 || s.calls[0].Command != delegation.CmdInit || s.calls[0].Group != "日志改进" {
		t.Fatalf("calls = %+v", s.calls)
	}
}

// Each tool takes its own arguments only, and its required ones.
func TestToolsRefuseArgumentsTheyDoNotTake(t *testing.T) {
	s := newSession(t, ok)
	for i, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"delegate_wait", map[string]any{"id": "dl-a1b2c3", "force": true}, "不接受这些参数：force"},
		{"delegate_send", map[string]any{"id": "dl-a1b2c3", "message": "m"}, "缺少参数：role"},
		{"delegate_merge", map[string]any{"id": "dl-a1b2c3"}, "缺少参数：commit_message"},
		{"delegate_unlock", map[string]any{"id": "dl-a1b2c3"}, "缺少参数：user_said"},
		{"delegate_lock_release", map[string]any{"id": "dl-a1b2c3", "user_said": "可以改"}, "缺少参数：decision"},
		{"delegate_status", map[string]any{"bogus": 1}, "参数读不懂"},
	} {
		tr := s.tool(i+1, c.tool, c.args)
		if !tr.IsError || !strings.Contains(tr.Content[0].Text, c.want) {
			t.Errorf("%s %v = %+v", c.tool, c.args, tr)
		}
	}
	if r := s.request(9, "tools/call", map[string]any{"name": "delegate_open"}); r.Error == nil {
		t.Fatalf("an unknown tool = %s", r.Result)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calls) != 0 {
		t.Fatalf("a refused call ran: %+v", s.calls)
	}
}

// delegate_regroup turns into the regroup command with the id and the group
// as given; an empty group is a value too, so it can clear the record.
func TestRegroupTool(t *testing.T) {
	s := newSession(t, ok)
	tr := s.tool(1, "delegate_regroup", map[string]any{"id": "dl-a1b2c3", "group": "日志改进"})
	if tr.IsError {
		t.Fatalf("regroup = %+v", tr)
	}
	tr = s.tool(2, "delegate_regroup", map[string]any{"id": "dl-a1b2c3", "group": ""})
	if tr.IsError {
		t.Fatalf("regroup clearing = %+v", tr)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calls) != 2 {
		t.Fatalf("calls = %+v", s.calls)
	}
	for i, want := range []string{"日志改进", ""} {
		call := s.calls[i]
		if call.Command != delegation.CmdRegroup || call.DelegationID != "dl-a1b2c3" || call.Group != want {
			t.Fatalf("call %d = %+v, want group %q", i, call, want)
		}
	}
	if tr := s.tool(3, "delegate_regroup", map[string]any{"id": "dl-a1b2c3"}); !tr.IsError || !strings.Contains(tr.Content[0].Text, "缺少参数：group") {
		t.Fatalf("regroup without a group = %+v", tr)
	}
}

// delegate_plan turns into the plan command: a set keeps even an empty
// string marked as given, while clear and a bare read are their own forms.
func TestPlanTool(t *testing.T) {
	s := newSession(t, ok)
	text := "第一步：收官\n第二步：授权"
	for id, args := range []map[string]any{
		{"set": text},
		{"set": ""},
		{"clear": true},
		{},
	} {
		if tr := s.tool(id+1, "delegate_plan", args); tr.IsError {
			t.Fatalf("plan %v = %+v", args, tr)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calls) != 4 {
		t.Fatalf("calls = %+v", s.calls)
	}
	for i, call := range s.calls {
		if call.Command != delegation.CmdPlan {
			t.Fatalf("call %d = %+v", i, call)
		}
	}
	if !s.calls[0].PlanSet || s.calls[0].PlanText != text || s.calls[0].PlanClear {
		t.Errorf("set call = %+v", s.calls[0])
	}
	if !s.calls[1].PlanSet || s.calls[1].PlanText != "" {
		t.Errorf("empty set did not stay a set: %+v", s.calls[1])
	}
	if s.calls[2].PlanSet || !s.calls[2].PlanClear {
		t.Errorf("clear call = %+v", s.calls[2])
	}
	if s.calls[3].PlanSet || s.calls[3].PlanClear || s.calls[3].PlanText != "" {
		t.Errorf("read call = %+v", s.calls[3])
	}
}

// delegate_auth turns into the auth command. user_said is passed verbatim as
// the call's reason; the record commands are local evidence, not gate input.
func TestAuthTool(t *testing.T) {
	s := newSession(t, ok)
	words := "  这批全部收官不用再问。  "
	for id, args := range []map[string]any{
		{"add": true, "scope": "这批收官", "user_said": words},
		{"remove": true, "id": "sa-a1b2c3"},
		{},
	} {
		if tr := s.tool(id+1, "delegate_auth", args); tr.IsError {
			t.Fatalf("auth %v = %+v", args, tr)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calls) != 3 {
		t.Fatalf("calls = %+v", s.calls)
	}
	add, remove, list := s.calls[0], s.calls[1], s.calls[2]
	if add.Command != delegation.CmdAuth || !add.AuthAdd || add.Scope != "这批收官" || add.Reason != words || add.AuthID != "" {
		t.Errorf("add call = %+v", add)
	}
	if remove.Command != delegation.CmdAuth || !remove.AuthRemove || remove.AuthID != "sa-a1b2c3" || remove.Scope != "" || remove.Reason != "" {
		t.Errorf("remove call = %+v", remove)
	}
	if list.Command != delegation.CmdAuth || list.AuthAdd || list.AuthRemove || list.Scope != "" || list.Reason != "" || list.AuthID != "" {
		t.Errorf("list call = %+v", list)
	}
	if tr := s.tool(4, "delegate_auth", map[string]any{"add": true, "force": true}); !tr.IsError || !strings.Contains(tr.Content[0].Text, "不接受这些参数：force") {
		t.Errorf("auth with an argument it does not take = %+v", tr)
	}
}

// delegate_lock_release turns into the lock-release command with the id, the
// comma-separated decision list and the user's words as given.
func TestLockReleaseTool(t *testing.T) {
	s := newSession(t, ok)
	tr := s.tool(1, "delegate_lock_release", map[string]any{"id": "dl-a1b2c3", "decision": "D1,D2", "user_said": "用户说可以改"})
	if tr.IsError {
		t.Fatalf("lock-release = %+v", tr)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calls) != 1 {
		t.Fatalf("calls = %+v", s.calls)
	}
	call := s.calls[0]
	if call.Command != delegation.CmdLockRelease || call.DelegationID != "dl-a1b2c3" || call.Decision != "D1,D2" || call.Reason != "用户说可以改" {
		t.Fatalf("call = %+v", call)
	}
}

// delegate_decide records a self-decision the way the command line does: the
// same command, the kind and the reason as its arguments (ADR 0011).
func TestDecideTool(t *testing.T) {
	s := newSession(t, ok)
	tr := s.tool(1, "delegate_decide", map[string]any{"reason_kind": "small", "reason": "改一行注释"})
	if tr.IsError {
		t.Fatalf("decide = %+v", tr)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calls) != 1 {
		t.Fatalf("calls = %+v", s.calls)
	}
	call := s.calls[0]
	if call.Command != delegation.CmdDecide || call.ReasonKind != "small" || call.Reason != "改一行注释" {
		t.Fatalf("call = %+v", call)
	}
	// The required arguments are required.
	if tr := s.tool(2, "delegate_decide", map[string]any{"reason_kind": "small"}); !tr.IsError || !strings.Contains(tr.Content[0].Text, "缺少参数：reason") {
		t.Fatalf("decide without a reason = %+v", tr)
	}
	// An argument no tool of these takes is refused.
	if tr := s.tool(3, "delegate_decide", map[string]any{"reason_kind": "small", "reason": "x", "force": true}); !tr.IsError || !strings.Contains(tr.Content[0].Text, "不接受这些参数：force") {
		t.Fatalf("decide with force = %+v", tr)
	}
}

// A command that did not succeed is an error with its exit code and the end
// of its progress; a round paused for the usage budget is not.
func TestAnswerCarriesTheExitAndTheProgressTail(t *testing.T) {
	s := newSession(t, func(ctx context.Context, call delegation.Call, message string, out, errw io.Writer) (int, string) {
		for i := 1; i <= ProgressTail+5; i++ {
			fmt.Fprintf(errw, "line %d\n", i)
		}
		fmt.Fprintln(out, `{"status":"failed"}`)
		if call.Command == delegation.CmdWait {
			return delegation.ExitQuotaPaused, "暂停"
		}
		return delegation.ExitFailed, "这一轮失败"
	})
	tr := s.tool(1, "delegate_cancel", map[string]any{"id": "dl-a1b2c3"})
	text := tr.Content[0].Text
	if !tr.IsError || !strings.Contains(text, "退出码 1：这一轮失败") || !strings.Contains(text, "前 5 行略去") ||
		strings.Contains(text, "line 5\n") || !strings.HasSuffix(text, fmt.Sprintf("line %d", ProgressTail+5)) {
		t.Fatalf("answer = %v\n%s", tr.IsError, text)
	}
	if tr := s.tool(2, "delegate_wait", map[string]any{"id": "dl-a1b2c3"}); tr.IsError || !strings.Contains(tr.Content[0].Text, "退出码 4") {
		t.Fatalf("a paused round = %+v", tr)
	}
}

// Calls run side by side: a wait does not hold up a status, and a wait the
// client cancels ends its command and is not answered.
func TestCallsRunSideBySideAndCancel(t *testing.T) {
	waiting := make(chan struct{})
	ended := make(chan struct{})
	s := newSession(t, func(ctx context.Context, call delegation.Call, message string, out, errw io.Writer) (int, string) {
		if call.Command == delegation.CmdWait {
			close(waiting)
			<-ctx.Done()
			close(ended)
			return delegation.ExitNoBridge, "cut"
		}
		return ok(ctx, call, message, out, errw)
	})
	s.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "delegate_wait", "arguments": map[string]any{"id": "dl-a1b2c3"}}})
	<-waiting
	if tr := s.tool(2, "delegate_status", nil); tr.IsError {
		t.Fatalf("status = %+v", tr)
	}
	s.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": 1}})
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled wait kept running")
	}
	// The next answer is the ping's, not the cancelled wait's.
	if r := s.request(3, "ping", nil); string(r.ID) != "3" {
		t.Fatalf("answer id = %s", r.ID)
	}
}

func TestTailWriterKeepsTheLastLines(t *testing.T) {
	w := &tailWriter{max: 2}
	_, _ = io.WriteString(w, "a\nb")
	_, _ = io.WriteString(w, "c\nd\n"+strings.Repeat("长", maxProgressLine+10))
	got := w.lines()
	if len(got) != 2 || got[0] != "d" || got[1] != strings.Repeat("长", maxProgressLine)+"…" || w.dropped != 2 {
		t.Fatalf("lines = %q, dropped %d", got, w.dropped)
	}
}

// An input that ends while a call runs leaves it to finish and answer: a
// client may write its requests and close its side.
func TestCallsUnderWayAnswerAfterTheInputEnds(t *testing.T) {
	release := make(chan struct{})
	s := newSession(t, func(ctx context.Context, call delegation.Call, message string, out, errw io.Writer) (int, string) {
		select {
		case <-release:
		case <-ctx.Done():
			return delegation.ExitNoBridge, "cancelled"
		}
		return ok(ctx, call, message, out, errw)
	})
	s.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "delegate_status", "arguments": map[string]any{}}})
	s.in.Close()
	close(release)
	r := s.read()
	var tr toolResult
	_ = json.Unmarshal(r.Result, &tr)
	if tr.IsError || len(tr.Content) != 1 || !strings.Contains(tr.Content[0].Text, `"status":"ok"`) {
		t.Fatalf("answer = %s", r.Result)
	}
}

// delegate_criteria prints the frozen criteria as the section to paste, as
// the command line does without --json; it is read-only and takes an id.
func TestCriteriaPrintsTheSectionToPaste(t *testing.T) {
	section := "【完成标准】\nC1 加一个按钮——怎么验：点它\n"
	s := newSession(t, func(ctx context.Context, call delegation.Call, message string, out, errw io.Writer) (int, string) {
		fmt.Fprint(out, section)
		return 0, ""
	})
	tr := s.tool(1, "delegate_criteria", map[string]any{"id": "dl-a1b2c3"})
	if tr.IsError || tr.Content[0].Text != strings.TrimSpace(section) {
		t.Fatalf("criteria = %+v", tr)
	}
	if len(s.calls) != 1 {
		t.Fatalf("calls = %+v", s.calls)
	}
	call := s.calls[0]
	if call.Command != delegation.CmdCriteria || call.DelegationID != "dl-a1b2c3" || call.View != delegation.ViewText || call.Detach {
		t.Errorf("call = %+v", call)
	}
	if tr := s.tool(2, "delegate_criteria", map[string]any{}); !tr.IsError || !strings.Contains(tr.Content[0].Text, "缺少参数：id") {
		t.Errorf("criteria without an id = %+v", tr)
	}
	read := false
	for _, entry := range toolList() {
		if entry["name"] == "delegate_criteria" {
			_, read = entry["annotations"].(map[string]any)
		}
	}
	if !read {
		t.Error("delegate_criteria is not marked read-only")
	}
}
