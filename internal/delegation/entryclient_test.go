package delegation

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/claudecode"
)

// The command line side (`open-agents-bridge delegate …`) against the real
// entry of a rig, and against a bridge that answers something else: what it
// prints, in what order, and how it ends.

// clientOf is a command line wired to the entry of a rig, with buffers for
// what it prints.
type clientOf struct {
	*Client
	out, errs bytes.Buffer
}

// newClient wires a command line to the entry of the rig. Its environment is
// a clean one: a main session that inherited the executor's platform is the
// case of another test.
func newClient(t *testing.T, er *entryRig) *clientOf {
	t.Helper()
	cc := &clientOf{}
	cc.Client = &Client{
		Out:       &cc.out,
		Err:       &cc.errs,
		Stdin:     strings.NewReader(""),
		Env:       er.processEnv(),
		Dir:       t.TempDir(),
		ConfigDir: er.cfgDir,
		Engine:    er.eng,
		ResolveMachine: func(string) (string, error) {
			return testMachine, nil
		},
		// The entry says where it listens: the rig moves it to a short directory
		// when the path of a socket would not fit the address of one.
		Dial: func(string) (net.Conn, error) {
			return net.Dial("unix", er.entry.Path())
		},
	}
	return cc
}

// outLines is what the command printed on its standard output.
func (cc *clientOf) outLines() []string {
	return splitLines(cc.out.String())
}

// lastOf is the last line a command printed: the one the main session reads.
func lastOf(t *testing.T, lines []string) string {
	t.Helper()
	if len(lines) == 0 {
		t.Fatal("the command printed nothing")
	}
	return lines[len(lines)-1]
}

func splitLines(text string) []string {
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// exitOf is how a command that could not do what was asked ended.
func exitOf(t *testing.T, err error) *ExitError {
	t.Helper()
	var e *ExitError
	if !errors.As(err, &e) {
		t.Fatalf("the command ended with %v, want an *ExitError", err)
	}
	return e
}

// writeTask is a file holding a task.
func writeTask(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "task.md")
	text = briefOf(Request{Role: RoleImplementer, Message: text})
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// refusedLine reads the last line of an output as the refusal of a round and
// checks it: the shape of a round's result, whatever went wrong.
func refusedLine(t *testing.T, lines []string, id, role, reason string) {
	t.Helper()
	var res Result
	decode(t, json.RawMessage(lastOf(t, lines)), &res)
	if res.DelegationID != id || res.Role != role || res.Status != StatusRefused || res.Reason != reason {
		t.Errorf("the last line is the result of a round that was refused with %q:\n%s", reason, lastOf(t, lines))
	}
	if res.FilesChanged == nil || res.CommandsDenied == nil {
		t.Errorf("the refusal does not carry empty lists:\n%s", lastOf(t, lines))
	}
}

// Task 6.4, 6.5. Spec delegation-local-entry requirement "输出按后台命令的
// 习惯约定": the id of the delegation is the first line, the result the
// last, and the lines of the round go to the standard error as they come.
func TestClientProjectDiscovery(t *testing.T) {
	for _, source := range []string{"project", "account"} {
		t.Run(source, func(t *testing.T) {
			reports := make(chan string, 5)
			er := newEntryRigWith(t, func(_ *rig, _ *Options, opt *EntryOptions) {
				opt.ReportProject = func(name string) { reports <- name }
			})
			cfg := validConfig()
			cfg.Source = source
			er.setConfig(cfg)
			project := filepath.Base(er.repo)
			want := "Project " + project + " -> no match, using account default members"
			calls := []Call{{Command: CmdInit, Repo: er.repo, Name: "web", Title: "测试委托"}, {Command: CmdStatus}, {Command: CmdStatus, DelegationID: er.id}}
			if source == "project" {
				want = "Project " + project + " -> matched project card"
				calls[0], calls[1] = calls[1], calls[0]
			}
			for i, call := range calls {
				cc := newClient(t, er)
				cc.Dir = er.repo
				err := cc.Run(call)
				if !json.Valid([]byte(lastOf(t, cc.outLines()))) || strings.Count(cc.errs.String(), want+"\n") != 1 {
					t.Fatalf("%s: %v, stdout=%q stderr=%q", call.Command, err, cc.out.String(), cc.errs.String())
				}
				if i == 0 {
					select {
					case name := <-reports:
						if name != project {
							t.Fatalf("reported %q, want %q", name, project)
						}
					case <-time.After(time.Second):
						t.Fatalf("%s did not report", call.Command)
					}
				}
			}
			er.entry.mu.Lock()
			at := er.entry.seen[project]
			er.entry.mu.Unlock()
			er.entry.reportProject(project, at.Add(time.Hour-time.Second))
			select {
			case name := <-reports:
				t.Fatalf("duplicate report: %s", name)
			case <-time.After(50 * time.Millisecond):
			}
			er.entry.reportProject(project, at.Add(time.Hour))
			select {
			case <-reports:
			case <-time.After(time.Second):
				t.Fatal("did not report again after an hour")
			}
		})
	}
}

func TestClientStartPrintsTheIDFirstAndTheResultLast(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	er.plan(RoleImplementer, script("first", "final 做完了"))

	if err := cc.Run(Call{Command: CmdStart, DelegationID: er.id, MessageFile: writeTask(t, "first\n把登录页改成邮箱登录\n")}); err != nil {
		t.Fatalf("start: %v", err)
	}
	lines := cc.outLines()
	if len(lines) < 2 || lines[0] != "delegation_id="+er.id {
		t.Fatalf("the output does not start with the id of the delegation: %q", lines)
	}
	if got := strings.Count(cc.out.String(), "delegation_id="); got != 1 {
		t.Errorf("the id is printed %d times, want once", got)
	}
	var res Result
	decode(t, json.RawMessage(lastOf(t, lines)), &res)
	if res.DelegationID != er.id || res.Role != RoleImplementer || res.Status != StatusCompleted {
		t.Errorf("the last line is the result of %+v", res)
	}
	if !strings.Contains(res.FinalMessage, "做完了") {
		t.Errorf("the result's answer is %q", res.FinalMessage)
	}
	// Nothing else is on the standard output.
	for _, line := range lines[1 : len(lines)-1] {
		t.Errorf("a line that is neither the id nor the result is on the standard output: %q", line)
	}
	// The progress is on the standard error, as text.
	progress := cc.errs.String()
	if !strings.Contains(progress, "委托 "+er.id+"  第 1 轮  执行者 glm-x") || !strings.Contains(progress, "第 1 轮结束：完成") {
		t.Errorf("the standard error does not show the round:\n%s", progress)
	}
	assertNoSecret(t, cc.out.String(), progress)
}

// The task is read from a file, or from the standard input.
func TestClientReadsTheTaskFromTheStandardInput(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	er.plan(RoleImplementer, script("from-stdin", "final 做完了"))
	cc.Stdin = strings.NewReader(asked(RoleImplementer, "from-stdin\n把按钮改成紫色") + "\n")

	if err := cc.Run(Call{Command: CmdStart, DelegationID: er.id, MessageFile: "-"}); err != nil {
		t.Fatalf("start: %v", err)
	}
	prompts := er.prompts(RoleImplementer)
	if len(prompts) == 0 || !strings.Contains(prompts[0], "把按钮改成紫色") {
		t.Errorf("the engine was not asked what came on the standard input: %q", prompts)
	}
}

// A command that is wrong ends with 2 before anything is started, and its
// last line is readable like any other answer.
func TestClientRefusesACommandThatIsWrong(t *testing.T) {
	er := newEntryRig(t)
	file := writeTask(t, "first\n")
	missing := filepath.Join(t.TempDir(), "missing.md")
	for _, c := range []struct {
		name   string
		call   Call
		reason string
	}{
		{"a role that cannot be delegated", Call{Command: CmdSend, DelegationID: er.id, Role: "boss", MessageFile: file},
			"「boss」不是可以委托的角色"},
		{"send without a role", Call{Command: CmdSend, DelegationID: er.id, MessageFile: file},
			"send 必须带角色：--role implementer、reviewer 或 acceptor"},
		{"no message at all", Call{Command: CmdStart, DelegationID: er.id},
			"读不到任务内容：--message 没有给：带一个文件，或 - 从标准输入读"},
		{"a task file that is not there", Call{Command: CmdStart, DelegationID: er.id, MessageFile: missing},
			"读不到任务内容：open " + missing + ": no such file or directory"},
		{"--fresh for a role that is not the implementer", Call{Command: CmdSend, DelegationID: er.id, Role: RoleReviewer, MessageFile: file, Fresh: true},
			"只有执行者可以带 --fresh：评审者和验收者每一轮都用新会话"},
		{"a task of more than a request may hold", Call{Command: CmdStart, DelegationID: er.id, MessageFile: writeTask(t, strings.Repeat("长", MaxRequestBytes/3+10))},
			"请求超过 1 MiB：任务内容太长了"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cc := newClient(t, er)
			e := exitOf(t, cc.Run(c.call))
			if e.Code != ExitUsage || e.Message != c.reason {
				t.Fatalf("the command ended with %d %q, want %d %q", e.Code, e.Message, ExitUsage, c.reason)
			}
			// The refusal is the result of the role that was asked for: the
			// implementer's for start.
			role := c.call.Role
			if c.call.Command == CmdStart {
				role = RoleImplementer
			}
			refusedLine(t, cc.outLines(), er.id, role, c.reason)
			// The id is the first line only once the request was found well
			// formed; what was sent and refused is the request's size alone.
			idLines := strings.Count(cc.out.String(), "delegation_id=")
			if sent := c.reason == "请求超过 1 MiB：任务内容太长了"; (idLines == 1) != sent {
				t.Errorf("the id is on %d lines; want %v", idLines, sent)
			}
		})
	}
	if er.m.Running(er.id) != 0 || er.count(RoleImplementer) != 0 {
		t.Error("a command that was wrong started a round")
	}

	// A machine name that names nothing.
	cc := newClient(t, er)
	cc.ResolveMachine = func(string) (string, error) { return "", errors.New("machine name is required") }
	e := exitOf(t, cc.Run(Call{Command: CmdStatus}))
	if e.Code != ExitUsage || e.Message != "machine name is required" {
		t.Errorf("the command ended with %d %q", e.Code, e.Message)
	}

	// A resolver that found no bridge running keeps its exit code.
	cc.ResolveMachine = func(string) (string, error) {
		return "", &ExitError{Code: ExitNoBridge, Message: "bridge 没有在运行"}
	}
	e = exitOf(t, cc.Run(Call{Command: CmdStatus}))
	if e.Code != ExitNoBridge || e.Message != "bridge 没有在运行" {
		t.Errorf("no bridge: the command ended with %d %q", e.Code, e.Message)
	}
}

// Exit 3 is the bridge's absence, said as such: the command does not start a
// bridge on its own, and says so.
func TestClientSaysWhenThereIsNoBridge(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	// No bridge listens under this configuration directory.
	cc.ConfigDir = t.TempDir()
	cc.Dial = func(path string) (net.Conn, error) { return net.Dial("unix", path) }
	nowhere := SocketPath(cc.ConfigDir, testMachine)

	e := exitOf(t, cc.Run(Call{Command: CmdStart, DelegationID: er.id, MessageFile: writeTask(t, "first\n")}))
	if e.Code != ExitNoBridge || !strings.Contains(e.Message, "bridge 没有在运行（连不上 "+nowhere+"）") ||
		!strings.Contains(e.Message, "委托命令不会代为启动 bridge") {
		t.Fatalf("the command ended with %d %q", e.Code, e.Message)
	}
	lines := cc.outLines()
	if len(lines) != 2 || lines[0] != "delegation_id="+er.id {
		t.Fatalf("the output is %q; want the id and the refusal", lines)
	}
	refusedLine(t, lines, er.id, RoleImplementer, e.Message)

	// A command that is not a round ends with a line of the same kind.
	e = exitOf(t, cc.Run(Call{Command: CmdStatus, DelegationID: er.id}))
	if e.Code != ExitNoBridge {
		t.Errorf("status ended with %d, want %d", e.Code, ExitNoBridge)
	}
	var failure Failure
	decode(t, json.RawMessage(lastOf(t, cc.outLines())), &failure)
	if failure.Command != CmdStatus || failure.DelegationID != er.id || failure.Status != StatusFailed || failure.Reason != e.Message {
		t.Errorf("the last line is %+v", failure)
	}
}

// pipeTo answers whatever the command sends with reply — from a bridge that
// is not the one of the rig — and closes the connection.
func (cc *clientOf) pipeTo(t *testing.T, answer func(request string) (reply string)) {
	t.Helper()
	client, server := net.Pipe()
	cc.Dial = func(string) (net.Conn, error) { return client, nil }
	done := make(chan struct{})
	go func() {
		defer close(done)
		line, err := bufio.NewReader(server).ReadString('\n')
		if err != nil {
			server.Close()
			return
		}
		if reply := answer(strings.TrimSpace(line)); reply != "" {
			_, _ = io.WriteString(server, reply)
		}
		server.Close()
	}()
	t.Cleanup(func() {
		_ = client.Close()
		<-done
	})
}

// A bridge that speaks another version, one that cannot handle the command,
// and one that goes away before the result: each is told apart, and the
// output ends with a line the main session can read all the same.
func TestClientReadsABridgeThatAnswersSomethingElse(t *testing.T) {
	const sent = "委托入口说的协议是第 2 版，这条命令说的是第 1 版；请重启 bridge"
	for _, c := range []struct {
		name   string
		reply  string
		code   int
		reason string
	}{
		{"another version", `{"type":"error","error":"UNSUPPORTED","message":"` + sent + `"}` + "\n",
			ExitNoBridge, "bridge 和这条命令说的不是同一版委托协议（" + sent + "）。请重启 bridge 后重试"},
		{"a command it cannot handle", `{"type":"error","error":"INTERNAL","message":"记录目录写不进去"}` + "\n",
			ExitFailed, "bridge 处理不了这条命令：记录目录写不进去"},
		{"a request it refuses", `{"type":"error","error":"BAD_REQUEST","message":"轮次序号从 1 起，0 表示最近一轮"}` + "\n",
			ExitUsage, "轮次序号从 1 起，0 表示最近一轮"},
		{"gone before the result", "",
			ExitNoBridge, "bridge 在这条命令给出结果之前就断了连接（start）。正在跑的这一轮会记为中断，bridge 不会自己重跑"},
		{"an answer that is not the protocol", "hello there\n",
			ExitFailed, "bridge 的回答读不懂：hello there"},
	} {
		t.Run(c.name, func(t *testing.T) {
			er := newEntryRig(t)
			cc := newClient(t, er)
			cc.pipeTo(t, func(request string) string {
				if !strings.Contains(request, `"command":"start"`) || !strings.Contains(request, `"v":1`) {
					t.Errorf("the request sent is not the one agreed on: %s", request)
				}
				return c.reply
			})
			e := exitOf(t, cc.Run(Call{Command: CmdStart, DelegationID: er.id, MessageFile: writeTask(t, "first\n")}))
			if e.Code != c.code || e.Message != c.reason {
				t.Errorf("the command ended with %d %q, want %d %q", e.Code, e.Message, c.code, c.reason)
			}
			refusedLine(t, cc.outLines(), er.id, RoleImplementer, c.reason)
		})
	}
}

// A round that is refused ends with 1. The id was printed all the same, the
// reason is on the standard error as it comes and in the result.
func TestClientEndsWithOneWhenTheRoundIsRefused(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	// The main session inherited the executor's platform.
	cc.Env = append(cc.Env, fakeBaseURL+"="+fakeThirdParty)

	e := exitOf(t, cc.Run(Call{Command: CmdStart, DelegationID: er.id, MessageFile: writeTask(t, wellFormed(Request{Role: RoleImplementer, Message: "first"}))}))
	if e.Code != ExitFailed || e.Message != "start 没有成功：这一轮已拒绝" {
		t.Fatalf("the command ended with %d %q", e.Code, e.Message)
	}
	lines := cc.outLines()
	if len(lines) != 2 || lines[0] != "delegation_id="+er.id {
		t.Fatalf("the output is %q; want the id and the result", lines)
	}
	var res Result
	decode(t, json.RawMessage(lines[1]), &res)
	if res.Status != StatusRefused || !strings.Contains(res.Reason, "指挥者和执行者不能在同一个平台上") {
		t.Errorf("the result is %+v", res)
	}
	if !strings.Contains(cc.errs.String(), "指挥者和执行者不能在同一个平台上") {
		t.Errorf("the standard error does not say why:\n%s", cc.errs.String())
	}
	if er.count(RoleImplementer) != 0 {
		t.Error("a refused round started a model process")
	}
}

// The command line reads the main session's model from the environment it
// inherited and sends it with the platform host: on the same platform, a
// different model starts the round.
func TestClientCarriesTheCommanderModelToTheRoundCheck(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	er.plan(RoleImplementer, script("first", "final 做完了"))
	cc.Env = append(cc.Env, fakeBaseURL+"="+fakeThirdParty, fakeModel+"=glm-y")

	if err := cc.Run(Call{Command: CmdStart, DelegationID: er.id, MessageFile: writeTask(t, wellFormed(Request{Role: RoleImplementer, Message: "first"}))}); err != nil {
		t.Fatalf("start with another model on the same platform: %v", err)
	}
	var res Result
	decode(t, json.RawMessage(lastOf(t, cc.outLines())), &res)
	if res.Status != StatusCompleted || strings.Contains(res.Reason, "指挥者和执行者不能在同一个平台上") {
		t.Fatalf("the round was refused although the models differ: %+v", res)
	}
}

// An alias whose resolving variable is missing rides the same request as the
// empty model, so the daemon's refusal can say which variable is missing.
func TestClientCarriesAnUnresolvedCommanderAliasToTheRoundCheck(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	cc.Engine = claudecode.New()
	cc.Env = append(cc.Env, "ANTHROPIC_BASE_URL="+fakeThirdParty, "ANTHROPIC_MODEL=sonnet")

	e := exitOf(t, cc.Run(Call{Command: CmdStart, DelegationID: er.id, MessageFile: writeTask(t, wellFormed(Request{Role: RoleImplementer, Message: "first"}))}))
	if e.Code != ExitFailed {
		t.Fatalf("the command ended with %d %q, want a refused round", e.Code, e.Message)
	}
	var res Result
	decode(t, json.RawMessage(lastOf(t, cc.outLines())), &res)
	for _, want := range []string{"主会话的模型是别名 sonnet", "ANTHROPIC_DEFAULT_SONNET_MODEL", "读不到实际模型"} {
		if !strings.Contains(res.Reason, want) {
			t.Fatalf("reason %q does not say %q", res.Reason, want)
		}
	}
	if er.count(RoleImplementer) != 0 {
		t.Error("a refused round started a model process")
	}
}

// init carries the group the command line parsed into the entry request.
func TestClientInitCarriesTheGroup(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	var sent EntryRequest
	cc.pipeTo(t, func(request string) string {
		if err := json.Unmarshal([]byte(request), &sent); err != nil {
			t.Errorf("the request is not JSON: %v", err)
		}
		return `{"type":"delegation","delegationId":"dl-a1b2c3"}` + "\n" +
			`{"type":"result","result":{"command":"init","status":"ok"}}` + "\n"
	})
	if err := cc.Run(Call{Command: CmdInit, Group: "日志改进", Title: "测试委托"}); err != nil {
		t.Fatalf("init: %v", err)
	}
	if sent.Command != CmdInit || sent.Group != "日志改进" {
		t.Fatalf("the request was %+v, want the group passed on", sent)
	}
}

// A new init without a title ends the way the command line's other failed
// init results end: exit 1 with the failed result as the last line.
func TestClientInitWithoutTitleEndsAsAFailedInit(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	e := exitOf(t, cc.Run(Call{Command: CmdInit, Repo: er.repo, Name: "web", NoVerify: true}))
	if e.Code != ExitFailed || !strings.Contains(e.Message, "--title") {
		t.Fatalf("the command ended with %d %q, want a --title failure", e.Code, e.Message)
	}
	var res InitResult
	decode(t, json.RawMessage(lastOf(t, cc.outLines())), &res)
	if res.Status != StatusFailed || !strings.Contains(res.Reason, "--title") || res.DelegationID != "" {
		t.Fatalf("the last line is %+v, want a --title refusal", res)
	}
}

// regroup rewrites the group alone: the record read back has it normalized,
// an empty one clears it, and the title and the merge and archive state are
// byte for byte what they were. A delegation that does not exist fails the
// command with a non-zero exit.
func TestClientRegroupChangesOnlyTheGroup(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	merged := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	archived := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	before, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	before.Title = "原有标题"
	before.MergedAt = &merged
	before.ArchivedAt = &archived
	if err := er.store.Save(before); err != nil {
		t.Fatal(err)
	}

	if err := cc.Run(Call{Command: CmdRegroup, DelegationID: er.id, Group: "  日志\n改进  第一期  "}); err != nil {
		t.Fatalf("regroup: %v", err)
	}
	var res RegroupResult
	decode(t, json.RawMessage(lastOf(t, cc.outLines())), &res)
	if res.Status != "ok" || res.Group != "日志 改进 第一期" {
		t.Fatalf("regroup result = %+v", res)
	}
	assertOnlyGroupChanged := func(wantGroup string) {
		t.Helper()
		got, err := er.store.Load(er.id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Group != wantGroup || got.Title != before.Title || got.MergedAt == nil || !got.MergedAt.Equal(merged) ||
			got.ArchivedAt == nil || !got.ArchivedAt.Equal(archived) {
			t.Fatalf("record after regroup = %+v; want only group %q changed", got, wantGroup)
		}
	}
	assertOnlyGroupChanged("日志 改进 第一期")

	if err := cc.Run(Call{Command: CmdRegroup, DelegationID: er.id, Group: ""}); err != nil {
		t.Fatalf("regroup clearing: %v", err)
	}
	assertOnlyGroupChanged("")

	err = cc.Run(Call{Command: CmdRegroup, DelegationID: "dl-zzzzzz", Group: "日志改进"})
	if exit := exitOf(t, err); exit.Code == 0 {
		t.Fatal("regroup of a delegation that does not exist exited with 0")
	}
	var failure Failure
	decode(t, json.RawMessage(lastOf(t, cc.outLines())), &failure)
	if failure.Command != CmdRegroup || failure.Status != StatusFailed || failure.Reason == "" {
		t.Fatalf("the last line of a missing delegation is %+v", failure)
	}
}

// How a command ends follows its result: showing what was recorded is a
// success whatever the round came to, following one to its end is not.
func TestClientEndsByTheResult(t *testing.T) {
	for _, c := range []struct {
		name   string
		call   Call
		result string
		code   int
		reason string
	}{
		{"a round that completed", Call{Command: CmdSend}, `{"status":"completed"}`, ExitOK, ""},
		{"a round that failed", Call{Command: CmdSend}, `{"status":"failed"}`, ExitFailed, "send 没有成功：这一轮失败"},
		{"a round that timed out", Call{Command: CmdStart}, `{"status":"timed_out"}`, ExitFailed, "start 没有成功：这一轮超时"},
		{"a report that is ready", Call{Command: CmdStatus}, `{"command":"status","ready":true,"problems":[]}`, ExitOK, ""},
		{"a report that is not ready", Call{Command: CmdStatus}, `{"command":"status","ready":false,"problems":[{}]}`, ExitFailed,
			"status 没有成功：现在还不能开始委托，见 problems"},
		{"a status of a delegation", Call{Command: CmdStatus}, `{"command":"status","status":"ok"}`, ExitOK, ""},
		{"a log of a round that failed", Call{Command: CmdLog}, `{"command":"log","run":2,"status":"failed"}`, ExitOK, ""},
		{"a log with no round to show", Call{Command: CmdLog}, `{"command":"log","run":0}`, ExitFailed, "log 没有成功：没有可看的记录"},
		{"a log with no round and a reason", Call{Command: CmdLog}, `{"command":"log","run":0,"reason":"这个委托还没有跑过任何一轮"}`, ExitFailed,
			"log 没有成功：这个委托还没有跑过任何一轮"},
		{"a log that followed a round to its failure", Call{Command: CmdLog}, `{"command":"log","run":2,"followed":true,"status":"failed"}`, ExitFailed,
			"log 没有成功：这一轮失败"},
		{"a log that followed a round to its end", Call{Command: CmdLog}, `{"command":"log","run":2,"followed":true,"status":"completed"}`, ExitOK, ""},
		{"an init that made the workspace", Call{Command: CmdInit}, `{"command":"init","status":"ok"}`, ExitOK, ""},
		{"an init that stopped on the way", Call{Command: CmdInit}, `{"command":"init","status":"failed","reason":"工作区已建、依赖未装好：exit status 3"}`, ExitFailed,
			"init 没有成功：工作区已建、依赖未装好：exit status 3"},
		{"a status of another kind", Call{Command: CmdCancel}, `{"command":"cancel","status":"failed"}`, ExitFailed, "cancel 没有成功：状态是 failed"},
		{"a result that is not the protocol", Call{Command: CmdCancel}, `nope`, ExitFailed, "bridge 的结果读不懂：nope"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cc := &clientOf{}
			cc.Client = &Client{Out: &cc.out, Err: &cc.errs}
			err := cc.finish(c.call, json.RawMessage(c.result), &cc.out, io.Discard, func(code int, format string, args ...any) error {
				return &ExitError{Code: code, Message: fmt.Sprintf(format, args...)}
			})
			if c.code == ExitOK {
				if err != nil {
					t.Fatalf("the command ended with %v, want success", err)
				}
			} else if e := exitOf(t, err); e.Code != c.code || e.Message != c.reason {
				t.Fatalf("the command ended with %d %q, want %d %q", e.Code, e.Message, c.code, c.reason)
			}
			// The result is the last line, as it came.
			if lines := cc.outLines(); len(lines) != 1 || lines[0] != c.result {
				t.Errorf("the output is %q, want the result as it came", lines)
			}
		})
	}
}

// `delegate log` and `delegate status` against the entry: what they print
// and how they end.
func TestClientLogAndStatusAgainstTheEntry(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)

	// Nothing recorded yet.
	e := exitOf(t, cc.Run(Call{Command: CmdLog, DelegationID: er.id}))
	if e.Code != ExitFailed || e.Message != "log 没有成功：这个委托还没有跑过任何一轮" {
		t.Fatalf("log ended with %d %q", e.Code, e.Message)
	}
	var log LogResult
	decode(t, json.RawMessage(lastOf(t, cc.outLines())), &log)
	if log.Run != 0 || log.DelegationID != er.id {
		t.Errorf("the result is %+v", log)
	}

	// A recorded round: its lines on the standard error, the result last.
	runRound(t, er, "first")
	cc = newClient(t, er)
	if err := cc.Run(Call{Command: CmdLog, DelegationID: er.id}); err != nil {
		t.Fatalf("log: %v", err)
	}
	decode(t, json.RawMessage(lastOf(t, cc.outLines())), &log)
	if log.Run != 1 || log.Status != StatusCompleted || log.Events == 0 {
		t.Fatalf("the result is %+v", log)
	}
	printed := splitLines(cc.errs.String())
	if got := len(printed); got != log.Events {
		t.Errorf("%d lines are on the standard error, the result counts %d", got, log.Events)
	}
	if len(printed) == 0 || !strings.HasPrefix(printed[0], "共 1 轮（实现 1·评审 0·验收 0）") {
		t.Errorf("the first printed line is not the round data: %q", printed)
	}

	// The report without an id ends with 0 when a round could start now, and
	// with 1 otherwise.
	if err := cc.Run(Call{Command: CmdStatus}); err != nil {
		t.Fatalf("status: %v", err)
	}
	if last := lastOf(t, cc.outLines()); !strings.Contains(last, `"ready":true`) {
		t.Errorf("the last line is %s", last)
	}
	er.setPullErr(&ConfigError{Kind: ErrUnreachable, Message: "云端不可达：连接超时"})
	e = exitOf(t, cc.Run(Call{Command: CmdStatus}))
	if e.Code != ExitFailed || e.Message != "status 没有成功：现在还不能开始委托，见 problems" {
		t.Errorf("status ended with %d %q", e.Code, e.Message)
	}
	if last := lastOf(t, cc.outLines()); !strings.Contains(last, `"ready":false`) || !strings.Contains(last, "云端不可达：连接超时") {
		t.Errorf("the last line is %s", last)
	}
}

// started is what a main session was started with, as the command line
// would have replaced itself with it.
type started struct {
	program   string
	args, env []string
	dir       string
}

func (s *started) envMap() map[string]string {
	out := map[string]string{}
	for _, kv := range s.env {
		name, value, _ := strings.Cut(kv, "=")
		out[name] = value
	}
	return out
}

// keepDir puts the test back into its directory when it ends: `delegate
// open` with an id changes into the workspace before it starts the main
// session.
func keepDir(t *testing.T) {
	t.Helper()
	before, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(before) })
}

// Task 5.11, 5.12. `delegate open` for the host login: the main session is
// started with the model of the commander's row, inside the workspace of the
// delegation, without anything of an identity the terminal happened to carry.
func TestClientOpenStartsTheMainSessionOfTheHostLogin(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	keepDir(t)
	cc := newClient(t, er)
	cc.Env = append(cc.Env, fakeAPIKey+"=an-identity-of-the-terminal", fakeModel+"=old", "KEEP_ME=1")
	var s *started
	cc.Exec = func(program string, args, env []string) error {
		dir, err := os.Getwd()
		if err != nil {
			return err
		}
		s = &started{program: program, args: args, env: env, dir: dir}
		return nil
	}

	if err := cc.Run(Call{Command: CmdOpen, DelegationID: r.id, Args: []string{"--continue"}}); err != nil {
		t.Fatalf("open: %v", err)
	}
	if s == nil {
		t.Fatal("the main session was not started")
	}
	if s.program != "fake-cli" || !sameList(s.args, "--model", "big", "--continue") {
		t.Errorf("the main session is %s %q", s.program, s.args)
	}
	if s.dir != r.tree.Path {
		t.Errorf("the main session is started in %s, want the workspace %s", s.dir, r.tree.Path)
	}
	// What the terminal inherited, without an identity, a model or a platform;
	// the host login adds nothing.
	if want := er.processEnv(); len(s.env) != len(want)+1 {
		t.Errorf("the environment is %q, want %q and KEEP_ME=1", s.env, want)
	}
	env := s.envMap()
	for _, name := range []string{fakeAPIKey, fakeModel, fakeAuthToken, fakeBaseURL, fakeOther, fakeManaged} {
		if _, there := env[name]; there {
			t.Errorf("the environment of the main session carries %s", name)
		}
	}
	if env["KEEP_ME"] != "1" || env["PATH"] == "" || env["HOME"] == "" {
		t.Errorf("the environment is %q: what is the user's own was not kept", s.env)
	}
	// Nothing is printed: the process gives way to the main session.
	if cc.out.String() != "" || cc.errs.String() != "" {
		t.Errorf("open printed %q and %q", cc.out.String(), cc.errs.String())
	}
	assertNoSecret(t, strings.Join(er.logOf(), "\n"))
}

// For a profile, the environment is the one a session of the profile is
// started with: the profile's identity replaces whatever the terminal
// carried under the same name.
func TestClientOpenStartsTheMainSessionOfAProfile(t *testing.T) {
	er := newEntryRig(t)
	keepDir(t)
	er.setRole(RoleCommander, func(row *RoleConfig) {
		row.Identity = Identity{Kind: IdentityProfile, ProfileID: profileCommander}
	})
	cc := newClient(t, er)
	cc.Env = append(cc.Env, fakeAPIKey+"=an-identity-of-the-terminal")
	var s *started
	cc.Exec = func(program string, args, env []string) error {
		s = &started{program: program, args: args, env: env}
		return nil
	}
	profile := engineProfile(validConfig().Profiles[RoleCommander])

	if err := cc.Run(Call{Command: CmdOpen}); err != nil {
		t.Fatalf("open: %v", err)
	}
	if s == nil || !sameList(s.args, "--model", "big") {
		t.Fatalf("the main session was started as %+v", s)
	}
	env := s.envMap()
	if env[fakeAPIKey] != profile.Vars[fakeAPIKey] || env[fakeModel] != "big" || env[fakeManaged] != "1" {
		t.Errorf("the environment of the main session is not the profile's")
	}
	if env[fakeAPIKey] == "an-identity-of-the-terminal" {
		t.Error("the identity of the terminal was kept")
	}
	assertNoSecret(t, strings.Join(er.logOf(), "\n"))
}

// What `delegate open` cannot do ends with 1 and a result the main session
// can read — the process gives way to nothing.
func TestClientOpenRefusesWhatItCannotStart(t *testing.T) {
	t.Run("a refusal of the bridge", func(t *testing.T) {
		er := newEntryRig(t)
		er.setPullErr(&ConfigError{Kind: ErrDisabled, Message: "这个账号还没有开通委托功能"})
		cc := newClient(t, er)
		cc.Exec = func(string, []string, []string) error {
			t.Error("a main session was started although open was refused")
			return nil
		}
		e := exitOf(t, cc.Run(Call{Command: CmdOpen}))
		if e.Code != ExitFailed || e.Message != "主会话不能按指挥者的配置启动：拉不到委托配置：这个账号还没有开通委托功能" {
			t.Fatalf("open ended with %d %q", e.Code, e.Message)
		}
		var res OpenResult
		decode(t, json.RawMessage(lastOf(t, cc.outLines())), &res)
		if res.Command != CmdOpen || res.Status != StatusRefused || res.Reason != "拉不到委托配置：这个账号还没有开通委托功能" {
			t.Errorf("the last line is %+v", res)
		}
	})

	t.Run("a main session that does not start", func(t *testing.T) {
		er := newEntryRig(t)
		cc := newClient(t, er)
		cc.Exec = func(string, []string, []string) error { return errors.New("executable not found in $PATH") }
		e := exitOf(t, cc.Run(Call{Command: CmdOpen}))
		if e.Code != ExitFailed || e.Message != "主会话启动不了（fake-cli）：executable not found in $PATH" {
			t.Errorf("open ended with %d %q", e.Code, e.Message)
		}
	})

	t.Run("a command line without an engine", func(t *testing.T) {
		er := newEntryRig(t)
		cc := newClient(t, er)
		cc.Engine = nil
		e := exitOf(t, cc.Run(Call{Command: CmdOpen}))
		if e.Code != ExitUsage || e.Message != "这条命令没有接引擎：不能启动主会话" {
			t.Errorf("open ended with %d %q", e.Code, e.Message)
		}
	})
}

// A command line that was not wired says so, and prints nothing.
func TestClientThatIsNotWired(t *testing.T) {
	var out bytes.Buffer
	err := (&Client{Out: &out}).Run(Call{Command: CmdStatus})
	var e *ExitError
	if err == nil || errors.As(err, &e) || !strings.Contains(err.Error(), "not wired") {
		t.Fatalf("the command ended with %v, want a plain error", err)
	}
	if out.Len() != 0 {
		t.Errorf("the command printed %q", out.String())
	}
}

// ADR 0007: a brief the check refuses ends the command with the usage exit
// code, says every problem on the standard error, and starts nothing.
func TestClientEndsWithTwoWhenTheBriefIsRefused(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	path := filepath.Join(t.TempDir(), "task.md")
	if err := os.WriteFile(path, []byte("把排序做了\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := exitOf(t, cc.Run(Call{Command: CmdStart, DelegationID: er.id, MessageFile: path}))
	if e.Code != ExitUsage {
		t.Fatalf("the command ended with %d %q, want %d", e.Code, e.Message, ExitUsage)
	}
	if !strings.Contains(e.Message, "缺【用户原话】") || !strings.Contains(e.Message, "缺【完成标准】") {
		t.Errorf("the error does not say what is missing: %q", e.Message)
	}
	if er.count(RoleImplementer) != 0 {
		t.Error("a refused brief started a model process")
	}
}

// A detached start ends with exit 0 on the acceptance, and its request asks
// the bridge to keep the round running: a bridge older than detach follows
// the round, and the round must survive a caller that leaves it (ADR 0010).
func TestClientDetachedStartEndsOnTheAcceptance(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	er.plan(RoleImplementer, plans(script("first", "sleep 200", "final 做完了"), script("", "text OK")))

	if err := cc.Run(Call{Command: CmdStart, DelegationID: er.id, Detach: true, MessageFile: writeTask(t, "first\n改登录页\n")}); err != nil {
		t.Fatalf("detached start: %v", err)
	}
	var acc RemoteAcceptance
	decode(t, json.RawMessage(lastOf(t, cc.outLines())), &acc)
	if acc.Command != CmdStart || acc.Run != 1 {
		t.Fatalf("the last line is %+v", acc)
	}
	er.rig.waitRun(1, StatusCompleted)

	cc2 := newClient(t, er)
	var sent EntryRequest
	cc2.pipeTo(t, func(request string) string {
		_ = json.Unmarshal([]byte(request), &sent)
		return `{"type":"result","result":{"command":"send","delegationId":"` + er.id + `","run":2,"role":"reviewer","status":"queued","requestId":"x"}}` + "\n"
	})
	if err := cc2.Run(Call{Command: CmdSend, DelegationID: er.id, Role: RoleReviewer, Detach: true, MessageFile: writeTask(t, "看一下\n")}); err != nil {
		t.Fatalf("detached send queued: %v", err)
	}
	if !sent.Detach || !sent.KeepRunning {
		t.Fatalf("the request was detach=%v keepRunning=%v", sent.Detach, sent.KeepRunning)
	}
}

// lock-release records each existing registry id once, with the user's words
// and the time; releasing the same id again replaces the old entry instead of
// adding another one.
func TestClientLockReleaseRecordsAndReplaces(t *testing.T) {
	er := newEntryRig(t)
	writeRegistryIn(t, er.repo, `decisions:
  - id: D1
    decision: 宽度固定
    guards: ["guard-one.test.ts"]
    mode: block
  - id: D2
    decision: 颜色固定
    guards: ["guard-two.test.ts"]
    mode: block
`)
	cc := newClient(t, er)
	call := Call{Command: CmdLockRelease, DelegationID: er.id, Decision: " D1, D2 ,D1 ", Reason: "  用户说宽度可以改成 64  "}
	if err := cc.Run(call); err != nil {
		t.Fatalf("lock-release: %v", err)
	}
	var res LockReleaseResult
	decode(t, json.RawMessage(lastOf(t, cc.outLines())), &res)
	if res.Status != "ok" || strings.Join(res.Released, ",") != "D1,D2" {
		t.Fatalf("lock-release result = %+v", res)
	}
	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.LockReleases) != 2 || d.LockReleases[0].ID != "D1" || d.LockReleases[1].ID != "D2" {
		t.Fatalf("lockReleases = %+v", d.LockReleases)
	}
	if d.LockReleases[0].UserSaid != "用户说宽度可以改成 64" || d.LockReleases[0].At.IsZero() {
		t.Fatalf("first release = %+v", d.LockReleases[0])
	}

	cc = newClient(t, er)
	call.Decision, call.Reason = "D1", "用户改口说宽度用 80"
	if err := cc.Run(call); err != nil {
		t.Fatalf("lock-release again: %v", err)
	}
	d, err = er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.LockReleases) != 2 || d.LockReleases[0].ID != "D1" || d.LockReleases[0].UserSaid != "用户改口说宽度用 80" {
		t.Fatalf("after replacement lockReleases = %+v", d.LockReleases)
	}
}

// Missing decisions, empty user words, overlong words and malformed ids are
// wrong command lines: exit 2 with the reason, before anything reaches the
// bridge.
func TestClientLockReleaseUsageErrors(t *testing.T) {
	er := newEntryRig(t)
	writeRegistryIn(t, er.repo, `decisions:
  - id: D1
    decision: 宽度固定
    guards: ["guard-one.test.ts"]
    mode: block
`)
	for _, c := range []struct {
		name     string
		decision string
		userSaid string
		want     string
	}{
		{"missing decision", "", "用户说可以改", "--decision"},
		{"empty user words", "D1", "  \t ", "--user-said"},
		{"user words too long", "D1", strings.Repeat("字", 501), "500"},
		{"malformed decision", "D1,D/2", "用户说可以改", "字母、数字、下划线和连字符"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cc := newClient(t, er)
			err := cc.Run(Call{Command: CmdLockRelease, DelegationID: er.id, Decision: c.decision, Reason: c.userSaid})
			if exit := exitOf(t, err); exit.Code != ExitUsage {
				t.Fatalf("exit = %d %q, want %d", exit.Code, exit.Message, ExitUsage)
			}
			var failure Failure
			decode(t, json.RawMessage(lastOf(t, cc.outLines())), &failure)
			if failure.Command != CmdLockRelease || failure.Status != StatusFailed || !strings.Contains(failure.Reason, c.want) {
				t.Fatalf("failure = %+v, want reason saying %q", failure, c.want)
			}
		})
	}
}

func TestClientLockReleaseMissingDelegation(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	err := cc.Run(Call{Command: CmdLockRelease, DelegationID: "dl-zzzzzz", Decision: "D1", Reason: "用户说可以改"})
	if exit := exitOf(t, err); exit.Code != ExitFailed {
		t.Fatalf("exit = %d, want %d", exit.Code, ExitFailed)
	}
	var failure Failure
	decode(t, json.RawMessage(lastOf(t, cc.outLines())), &failure)
	if failure.Command != CmdLockRelease || failure.Status != StatusFailed || !strings.Contains(failure.Reason, "委托记录不存在") {
		t.Fatalf("failure = %+v", failure)
	}
}

// Only ids present in an active registry entry may be released. A retired
// entry does not count, and the refusal says what can be released now.
func TestClientLockReleaseUnknownDecisionAndRetired(t *testing.T) {
	er := newEntryRig(t)
	writeRegistryIn(t, er.repo, `decisions:
  - id: D1
    decision: 宽度固定
    guards: ["guard-one.test.ts"]
    mode: block
  - id: D2
    decision: 旧定案
    guards: ["guard-two.test.ts"]
    mode: block
    retired: true
`)
	for _, id := range []string{"D9", "D2"} {
		cc := newClient(t, er)
		err := cc.Run(Call{Command: CmdLockRelease, DelegationID: er.id, Decision: id, Reason: "用户说可以改"})
		if exit := exitOf(t, err); exit.Code != ExitFailed {
			t.Fatalf("%s: exit = %d, want %d", id, exit.Code, ExitFailed)
		}
		var failure Failure
		decode(t, json.RawMessage(lastOf(t, cc.outLines())), &failure)
		if !strings.Contains(failure.Reason, "定案编号不在有效登记表里") || !strings.Contains(failure.Reason, "当前可解除：D1") {
			t.Fatalf("%s: failure = %+v", id, failure)
		}
	}
	if d, err := er.store.Load(er.id); err != nil || len(d.LockReleases) != 0 {
		t.Fatalf("a refused release changed the record: %+v, %v", d.LockReleases, err)
	}
}

// A registry that cannot be read proves nothing, so the release is refused
// and the reason says where reading failed.
func TestClientLockReleaseUnknownUnreadableRegistry(t *testing.T) {
	er := newEntryRig(t)
	if err := os.MkdirAll(filepath.Join(er.repo, "docs", "decisions", "LOCKED.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	cc := newClient(t, er)
	err := cc.Run(Call{Command: CmdLockRelease, DelegationID: er.id, Decision: "D1", Reason: "用户说可以改"})
	if exit := exitOf(t, err); exit.Code != ExitFailed {
		t.Fatalf("exit = %d, want %d", exit.Code, ExitFailed)
	}
	var failure Failure
	decode(t, json.RawMessage(lastOf(t, cc.outLines())), &failure)
	if !strings.Contains(failure.Reason, "登记表读不到") || !strings.Contains(failure.Reason, "LOCKED.yaml") {
		t.Fatalf("failure = %+v", failure)
	}
}
