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
	"sync"
	"testing"
	"time"
)

// The tests of the local entry and of the command line that talks to it. They
// share a rig with the entry listening on it, and a connection that speaks
// the protocol by hand.

// testMachine is the machine identity the entry of a test listens as.
const testMachine = "m1"

// entryRig is a rig with the local entry listening on it.
type entryRig struct {
	*rig
	entry *Entry
	mu    sync.Mutex
	said  []string
}

func newEntryRig(t *testing.T) *entryRig {
	t.Helper()
	return newEntryRigWith(t)
}

// newEntryRigWith is a rig whose bridge run is made with changes: what its
// process environment holds, or the engines it knows. The rounds and the
// commands of one bridge run see the same, so both are changed together.
// newEntryRigWith is a rig whose bridge run is made with changes: what its
// process environment holds, or the engines it knows. The rounds and the
// commands of one bridge run see the same, so a change is made for both —
// once with the options of the rounds, once with those of the commands — and
// is written to hold for either.
func newEntryRigWith(t *testing.T, changes ...func(*rig, *Options, *EntryOptions)) *entryRig {
	t.Helper()
	er := new(entryRig)
	var opt *Options
	er.rig = newRig(t, func(r *rig, o *Options) {
		opt = o
		for _, change := range changes {
			change(r, o, &EntryOptions{})
		}
	})
	er.entry = er.listen(t, testMachine, func(entry *EntryOptions) {
		for _, change := range changes {
			change(er.rig, opt, entry)
		}
	})
	return er
}

// options is what an entry of this rig is made from, as machine. changes
// touch the options before the entry is made.
func (er *entryRig) options(t *testing.T, machine string, changes ...func(*EntryOptions)) EntryOptions {
	t.Helper()
	opt := EntryOptions{
		ConfigDir:  er.cfgDir,
		MachineID:  machine,
		Rounds:     er.m.Rounds(),
		Records:    er.store,
		PullConfig: er.pull,
		Engines:    registryOf(er.eng),
		ProcessEnv: er.processEnv(),
		PathEnv:    t.TempDir(),
		Logf: func(format string, args ...any) {
			er.mu.Lock()
			defer er.mu.Unlock()
			er.said = append(er.said, fmt.Sprintf(format, args...))
		},
	}
	for _, change := range changes {
		change(&opt)
	}
	return opt
}

// listen starts one more entry on the directories of the rig, as machine.
func (er *entryRig) listen(t *testing.T, machine string, changes ...func(*EntryOptions)) *Entry {
	t.Helper()
	opt := er.options(t, machine, changes...)
	// The address of a unix socket is limited to 107 bytes, and the TempDir of
	// a subtest is long. An entry needs the directory for its socket alone.
	if path := SocketPath(opt.ConfigDir, opt.MachineID); len(path) > 100 {
		opt.ConfigDir = shortDir(t)
	}
	e, err := NewEntry(opt)
	if err != nil {
		t.Fatalf("NewEntry: %v", err)
	}
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(e.Stop)
	return e
}

// shortDir is an empty directory of the test's own with a short path, removed
// when the test ends.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "oa-entry")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// logOf is what the entry logged.
func (er *entryRig) logOf() []string {
	er.mu.Lock()
	defer er.mu.Unlock()
	return append([]string(nil), er.said...)
}

// expectPeer makes the entry accept the connections of uid alone: another
// user's connection is closed without being read.
func expectPeer(e *Entry, uid int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.peerUID = uid
}

// entryConn is one connection to the entry that speaks the protocol of the
// command line by hand.
type entryConn struct {
	t      *testing.T
	conn   net.Conn
	reader *bufio.Reader
}

func dialEntry(t *testing.T, e *Entry) *entryConn {
	t.Helper()
	conn, err := net.Dial("unix", e.Path())
	if err != nil {
		t.Fatalf("dial %s: %v", e.Path(), err)
	}
	t.Cleanup(func() { conn.Close() })
	return &entryConn{t: t, conn: conn, reader: bufio.NewReader(conn)}
}

// send writes one request line and keeps the write side open, as the command
// line does.
func (c *entryConn) send(req EntryRequest) {
	c.t.Helper()
	line, err := encodeLine(req)
	if err != nil {
		c.t.Fatal(err)
	}
	c.say(string(line) + "\n")
}

// say writes bytes as they are.
func (c *entryConn) say(text string) {
	c.t.Helper()
	if _, err := io.WriteString(c.conn, text); err != nil {
		c.t.Fatalf("write to the entry: %v", err)
	}
}

// close is the command going away.
func (c *entryConn) close() { _ = c.conn.Close() }

// errBadReply says the entry wrote a line that is not a reply.
var errBadReply = errors.New("a reply is not one line of JSON")

// readLine reads the next line of the answer without ending the test. An
// error says that the connection ended without another line.
func (c *entryConn) readLine() (EntryReply, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(testTimeout))
	raw, err := c.reader.ReadBytes('\n')
	_ = c.conn.SetReadDeadline(time.Time{})
	if err != nil {
		return EntryReply{}, err
	}
	var r EntryReply
	if err := json.Unmarshal(bytes.TrimSpace(raw), &r); err != nil {
		return EntryReply{}, fmt.Errorf("%w: %q", errBadReply, raw)
	}
	return r, nil
}

// reply reads the next line of the answer. An error says that the connection
// ended without another line.
func (c *entryConn) reply() (EntryReply, error) {
	c.t.Helper()
	r, err := c.readLine()
	if errors.Is(err, errBadReply) {
		c.t.Fatal(err.Error())
	}
	return r, err
}

// writeRaw writes bytes as they are and says whether it could, for a
// connection written from the background.
func (c *entryConn) writeRaw(text string) error {
	_, err := io.WriteString(c.conn, text)
	return err
}

// readAll reads everything up to the result line without ending the test, for
// a connection read in the background: a connection that ends first answers
// with its error.
func (c *entryConn) readAll() (lines []string, blob json.RawMessage, err error) {
	for {
		r, err := c.readLine()
		if err != nil {
			return lines, nil, err
		}
		switch r.Type {
		case ReplyResult:
			return lines, r.Result, nil
		case ReplyError:
			return lines, nil, fmt.Errorf("error reply %s: %s", r.Error, r.Message)
		case ReplyEvent:
			lines = append(lines, r.Line)
		case ReplyDelegation:
		default:
			return lines, nil, fmt.Errorf("a reply of a kind never agreed on: %q", r.Type)
		}
	}
}

// ask sends one request that is not a round and returns the result as JSON.
func (c *entryConn) ask(req EntryRequest) json.RawMessage {
	c.t.Helper()
	c.send(req)
	_, result := c.answer()
	return result.Result
}

// answer reads everything up to the result line: the replies before it and
// the result itself. Anything else ends the test.
func (c *entryConn) answer() (before []EntryReply, result EntryReply) {
	c.t.Helper()
	for {
		r, err := c.reply()
		if err != nil {
			c.t.Fatalf("the connection ended before a result, after %d replies: %v", len(before), err)
		}
		switch r.Type {
		case ReplyResult:
			return before, r
		case ReplyError:
			c.t.Fatalf("error reply %s: %s", r.Error, r.Message)
		case ReplyEvent, ReplyDelegation:
			before = append(before, r)
		default:
			c.t.Fatalf("a reply of a kind never agreed on: %+v", r)
		}
	}
}

// request is a request of a test with the fields every request needs.
func request(command, requestID, delegationID string) EntryRequest {
	return EntryRequest{V: EntryVersion, RequestID: requestID, Command: command, DelegationID: delegationID}
}

// round sends start or send and reads the whole answer: its lines and the
// result as JSON.
func (c *entryConn) round(req EntryRequest) (lines []string, blob json.RawMessage) {
	c.t.Helper()
	c.send(req)
	before, result := c.answer()
	for _, r := range before {
		if r.Type != ReplyEvent {
			c.t.Fatalf("a round answered something that is not an event first: %+v", r)
		}
		lines = append(lines, r.Line)
	}
	return lines, result.Result
}

// decode reads a result into v.
func decode(t *testing.T, blob json.RawMessage, v any) {
	t.Helper()
	if err := json.Unmarshal(blob, v); err != nil {
		t.Fatalf("result is not the shape agreed on: %v\n%s", err, blob)
	}
}

// startRequest is a request of the first round.
func startRequest(requestID, delegationID, message string) EntryRequest {
	req := request(CmdStart, requestID, delegationID)
	req.Message = briefOf(Request{Role: RoleImplementer, Message: message})
	return req
}

// sendRequest is a request of a round for a role.
func sendRequest(requestID, delegationID, role, message string) EntryRequest {
	req := request(CmdSend, requestID, delegationID)
	req.Role, req.Message = role, briefOf(Request{Role: role, Message: message})
	return req
}

// roundAnswer is what a connection that asked for something ended with: what
// came before the result, the result, or the error that ended the connection.
type roundAnswer struct {
	lines []string
	blob  json.RawMessage
	err   error
}

// begun is a request sent from a connection of its own whose answer is being
// read in the background. A round can only be watched from another
// connection while it runs.
type begun struct {
	conn   *entryConn
	answer <-chan roundAnswer
}

// begin sends a request and reads its whole answer in the background.
func begin(t *testing.T, e *Entry, req EntryRequest) *begun {
	t.Helper()
	c := dialEntry(t, e)
	ch := make(chan roundAnswer, 1)
	c.send(req)
	go func() {
		lines, blob, err := c.readAll()
		ch <- roundAnswer{lines: lines, blob: blob, err: err}
	}()
	return &begun{conn: c, answer: ch}
}

// waitAnswer ends the test unless the answer is there in time.
func (b *begun) waitAnswer(t *testing.T, what string) roundAnswer {
	t.Helper()
	select {
	case got := <-b.answer:
		if got.err != nil {
			t.Fatalf("%s: the connection ended without a result: %v", what, got.err)
		}
		return got
	case <-time.After(testTimeout):
		t.Fatalf("%s: no answer in %s", what, testTimeout)
		return roundAnswer{}
	}
}

// waitClosed ends the test unless the connection ended without a result.
func (b *begun) waitClosed(t *testing.T, what string) {
	t.Helper()
	select {
	case got := <-b.answer:
		if got.err == nil {
			t.Fatalf("%s: the connection came to a result: %s", what, got.blob)
		}
	case <-time.After(testTimeout):
		t.Fatalf("%s: the connection stayed open for %s", what, testTimeout)
	}
}

// logged tells whether the entry logged a line that holds text.
func (er *entryRig) logged(text string) bool {
	for _, line := range er.logOf() {
		if strings.Contains(line, text) {
			return true
		}
	}
	return false
}

// setRole changes the row of a role in what the next pull returns. The rows
// are one map that every copy shares, so the map is copied here.
func (r *rig) setRole(role string, change func(*RoleConfig)) {
	r.t.Helper()
	cfg := r.copyConfig()
	roles := make(map[string]RoleConfig, len(cfg.Settings.Roles))
	for name, row := range cfg.Settings.Roles {
		roles[name] = row
	}
	row := roles[role]
	change(&row)
	roles[role] = row
	cfg.Settings.Roles = roles
	r.setConfig(cfg)
}

// runRound runs one round of the implementer to its end through the entry.
// The prompt holds marker, which is the section the stand-in engine plays.
func runRound(t *testing.T, er *entryRig, marker string) roundAnswer {
	t.Helper()
	er.plan(RoleImplementer, script(marker, "final 做完了"))
	return begin(t, er.entry, startRequest("req-"+marker, er.id, marker)).waitAnswer(t, "the round")
}

// waitRun waits until round n has one of the statuses and returns its record.
func (r *rig) waitRun(n int, statuses ...string) Run {
	r.t.Helper()
	var run Run
	r.waitFor(fmt.Sprintf("round %d to be %s", n, strings.Join(statuses, " or ")), func() bool {
		got, err := r.store.LoadRun(r.id, n)
		if err != nil {
			return false
		}
		run = got
		for _, status := range statuses {
			if run.Status == status {
				return true
			}
		}
		return false
	})
	return run
}

// hasLine tells whether one of the lines holds text.
func hasLine(lines []string, text string) bool {
	for _, line := range lines {
		if strings.Contains(line, text) {
			return true
		}
	}
	return false
}

func TestEntryRequestProblem(t *testing.T) {
	cases := []struct {
		name   string
		change func(*EntryRequest)
		code   string
		want   string
	}{
		{"no version", func(r *EntryRequest) { r.V = 0; r.Command = CmdStatus }, ErrCodeUnsupported, "第 1 版"},
		{"a version of the future", func(r *EntryRequest) { r.V = EntryVersion + 1; r.Command = CmdStatus }, ErrCodeUnsupported, "第 2 版"},
		{"no requestId", func(r *EntryRequest) { r.RequestID = ""; r.Command = CmdStatus }, ErrCodeBadRequest, "requestId"},
		{"a requestId too long", func(r *EntryRequest) { r.RequestID = strings.Repeat("x", 129); r.Command = CmdStatus }, ErrCodeBadRequest, "requestId"},
		{"no command", func(r *EntryRequest) { r.Command = "" }, ErrCodeBadRequest, "没有「」"},
		{"a command that does not exist", func(r *EntryRequest) { r.Command = "deploy" }, ErrCodeBadRequest, "没有「deploy」"},
		{"start without an id", func(r *EntryRequest) { r.Command, r.DelegationID, r.Message = CmdStart, "", "x" }, ErrCodeBadRequest, "委托编号格式不对"},
		{"an id with a slash", func(r *EntryRequest) { r.Command, r.DelegationID, r.Message = CmdStart, "dl-../../x", "x" }, ErrCodeBadRequest, "委托编号格式不对"},
		{"an id too long for the pattern", func(r *EntryRequest) { r.Command, r.DelegationID, r.Message = CmdStart, "dl-a1b2c3d", "x" }, ErrCodeBadRequest, "委托编号格式不对"},
		{"start for another role", func(r *EntryRequest) { r.Command, r.Message, r.Role = CmdStart, "x", RoleReviewer }, ErrCodeBadRequest, "start 是执行者第一轮的简写"},
		{"start without a message", func(r *EntryRequest) { r.Command = CmdStart }, ErrCodeBadRequest, "任务内容是空的"},
		{"send without a role", func(r *EntryRequest) { r.Command, r.Message = CmdSend, "x" }, ErrCodeBadRequest, "send 必须带角色"},
		{"send for the commander", func(r *EntryRequest) { r.Command, r.Message, r.Role = CmdSend, "x", RoleCommander }, ErrCodeBadRequest, "不是可以委托的角色"},
		{"send with --fresh for the reviewer", func(r *EntryRequest) {
			r.Command, r.Message, r.Role, r.Fresh = CmdSend, "x", RoleReviewer, true
		}, ErrCodeBadRequest, "只有执行者可以带 --fresh"},
		{"send with spaces for a message", func(r *EntryRequest) { r.Command, r.Message, r.Role = CmdSend, " \n\t", RoleReviewer }, ErrCodeBadRequest, "任务内容是空的"},
		{"status with a bad id", func(r *EntryRequest) { r.Command, r.DelegationID = CmdStatus, "nope" }, ErrCodeBadRequest, "委托编号格式不对"},
		{"cancel without an id", func(r *EntryRequest) { r.Command, r.DelegationID = CmdCancel, "" }, ErrCodeBadRequest, "委托编号格式不对"},
		{"log without an id", func(r *EntryRequest) { r.Command, r.DelegationID = CmdLog, "" }, ErrCodeBadRequest, "委托编号格式不对"},
		{"unlock without the user's words", func(r *EntryRequest) { r.Command, r.Reason = CmdUnlock, "  " }, ErrCodeBadRequest, "--user-said"},
		{"log of round zero of the past", func(r *EntryRequest) { r.Command, r.Run = CmdLog, -1 }, ErrCodeBadRequest, "轮次序号从 1 起"},
		{"init with an id and a repo", func(r *EntryRequest) { r.Command, r.Repo = CmdInit, "/repo" }, ErrCodeBadRequest, "带 --id 重跑时不接 --repo、--name、--title、--group 和 --readback"},
		{"init with an id and a title", func(r *EntryRequest) { r.Command, r.Title = CmdInit, "待办" }, ErrCodeBadRequest, "带 --id 重跑时不接 --repo、--name、--title、--group 和 --readback"},
		{"init with an id and a group", func(r *EntryRequest) { r.Command, r.Group = CmdInit, "日志改进" }, ErrCodeBadRequest, "带 --id 重跑时不接 --repo、--name、--title、--group 和 --readback"},
		{"init with an id and a readback", func(r *EntryRequest) { r.Command, r.Readback = CmdInit, true }, ErrCodeBadRequest, "带 --id 重跑时不接 --repo、--name、--title、--group 和 --readback"},
		{"a readback for a reviewer", func(r *EntryRequest) { r.Command, r.Role, r.Message, r.Readback = CmdSend, RoleReviewer, "x", true }, ErrCodeBadRequest, "--readback"},
		{"init with a relative repo", func(r *EntryRequest) { r.Command, r.DelegationID, r.Repo = CmdInit, "", "../repo" }, ErrCodeBadRequest, "--repo 必须是绝对路径"},
		{"init with a relative cwd", func(r *EntryRequest) { r.Command, r.DelegationID, r.Cwd = CmdInit, "", "." }, ErrCodeBadRequest, "cwd 必须是绝对路径"},
		{"init with both verify flags", func(r *EntryRequest) {
			r.Command, r.DelegationID, r.Cwd, r.VerifyCommand, r.NoVerify = CmdInit, "", "/work/repo", "make test", true
		}, ErrCodeBadRequest, "不能同时给"},
		{"init with a verify command of two lines", func(r *EntryRequest) {
			r.Command, r.DelegationID, r.Cwd, r.VerifyCommand = CmdInit, "", "/work/repo", "make\nmake test"
		}, ErrCodeBadRequest, "只能是一行"},
		{"open with a bad id", func(r *EntryRequest) { r.Command, r.DelegationID = CmdOpen, "x" }, ErrCodeBadRequest, "委托编号格式不对"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := request(CmdStatus, "req-1", "dl-a1b2c3")
			c.change(&req)
			code, message := req.problem()
			if code != c.code {
				t.Fatalf("code = %q (%s), want %q", code, message, c.code)
			}
			if !strings.Contains(message, c.want) {
				t.Fatalf("message %q does not say %q", message, c.want)
			}
		})
	}
}

// Every command is well-formed as the command line sends it, and only start,
// send, cancel, log and merge are about one delegation.
func TestEntryRequestIsWellFormedAsTheCommandLineSendsIt(t *testing.T) {
	const id = "dl-a1b2c3"
	good := []struct {
		name string
		req  EntryRequest
	}{
		{"init in the working directory", EntryRequest{Command: CmdInit, Cwd: "/work/repo", VerifyCommand: "go test ./..."}},
		{"init of a repository with a name", EntryRequest{Command: CmdInit, Repo: "/work/repo", Name: "web", NoVerify: true}},
		{"init run again", EntryRequest{Command: CmdInit, DelegationID: id}},
		{"init run again with a verify command", EntryRequest{Command: CmdInit, DelegationID: id, VerifyCommand: "npm test"}},
		{"start", EntryRequest{Command: CmdStart, DelegationID: id, Message: "m"}},
		{"start kept running", EntryRequest{Command: CmdStart, DelegationID: id, Message: "m", KeepRunning: true}},
		{"send", EntryRequest{Command: CmdSend, DelegationID: id, Role: RoleImplementer, Message: "m"}},
		{"send to a new session, kept running", EntryRequest{
			Command: CmdSend, DelegationID: id, Role: RoleImplementer, Message: "m", Fresh: true, KeepRunning: true,
		}},
		{"send to the reviewer", EntryRequest{Command: CmdSend, DelegationID: id, Role: RoleReviewer, Message: "m", KeepRunning: true}},
		{"send to the acceptor", EntryRequest{Command: CmdSend, DelegationID: id, Role: RoleAcceptor, Message: "m"}},
		{"status", EntryRequest{Command: CmdStatus}},
		{"status of a delegation", EntryRequest{Command: CmdStatus, DelegationID: id}},
		{"log", EntryRequest{Command: CmdLog, DelegationID: id}},
		{"log of one round", EntryRequest{Command: CmdLog, DelegationID: id, Run: 2}},
		{"log following", EntryRequest{Command: CmdLog, DelegationID: id, Follow: true}},
		{"cancel", EntryRequest{Command: CmdCancel, DelegationID: id}},
		{"unlock", EntryRequest{Command: CmdUnlock, DelegationID: id, Reason: "继续吧"}},
		{"lock-release", EntryRequest{Command: CmdLockRelease, DelegationID: id, Decision: "D1,D2", Reason: "宽度改成 64"}},
		{"wait", EntryRequest{Command: CmdWait, DelegationID: id}},
		{"open", EntryRequest{Command: CmdOpen}},
		{"open in a workspace", EntryRequest{Command: CmdOpen, DelegationID: id, Cwd: "/work/delegate-web"}},
		{"init of some repositories of a project", EntryRequest{Command: CmdInit, Repo: "/work/repo", Only: "lib,shared", NoVerify: true}},
		{"criteria", EntryRequest{Command: CmdCriteria, DelegationID: id}},
		{"plan read", EntryRequest{Command: CmdPlan, Cwd: "/work/repo"}},
		{"plan set", EntryRequest{Command: CmdPlan, Cwd: "/work/repo", PlanSet: true, PlanText: "先做登录"}},
		{"plan clear", EntryRequest{Command: CmdPlan, Cwd: "/work/repo", PlanClear: true}},
		{"auth list", EntryRequest{Command: CmdAuth}},
		{"auth add", EntryRequest{Command: CmdAuth, AuthAdd: true, Scope: "全部收官", Reason: "这批全部收官不用再问"}},
		{"auth remove", EntryRequest{Command: CmdAuth, AuthRemove: true, AuthID: "sa-a1b2c3"}},
		{"merge", EntryRequest{Command: CmdMerge, DelegationID: id, CommitMessage: "feat: x"}},
		{"archive", EntryRequest{Command: CmdArchive, DelegationID: id, Force: true}},
		{"prune", EntryRequest{Command: CmdPrune, Confirm: true}},
		{"regroup", EntryRequest{Command: CmdRegroup, DelegationID: id, Group: "日志改进"}},
		{"regroup clearing", EntryRequest{Command: CmdRegroup, DelegationID: id}},
	}
	for _, c := range good {
		req := c.req
		req.V, req.RequestID = EntryVersion, "req-1"
		if code, message := req.problem(); code != "" {
			t.Errorf("%s: a well-formed request was refused: %s %s", c.name, code, message)
		}
	}
	if got := strings.Join(EntryCommands, " "); got != "init start send wait status list criteria plan auth log cancel unlock lock-release decide open merge archive prune regroup config" {
		t.Fatalf("the commands are %q", got)
	}
	for _, command := range EntryCommands {
		req := request(command, "req-1", "")
		req.NoVerify = command == CmdInit
		code, message := req.problem()
		aboutOne := command == CmdStart || command == CmdSend || command == CmdCancel || command == CmdWait || command == CmdLog || command == CmdCriteria || command == CmdUnlock || command == CmdLockRelease || command == CmdMerge || command == CmdArchive || command == CmdRegroup
		switch {
		case aboutOne && code != ErrCodeBadRequest:
			t.Errorf("%s without an id was not refused as a bad request: %q %s", command, code, message)
		case !aboutOne && code != "":
			t.Errorf("%s needs no id, was refused: %s %s", command, code, message)
		}
	}
}

// The socket of the entry sits in the configuration directory, one per
// machine. An identity that cannot be part of a file name, or a path too long
// for the kernel, gets a short name hashed from the identity instead.
func TestSocketPath(t *testing.T) {
	local := string(filepath.Separator) + "local" + string(filepath.Separator)
	for _, id := range []string{"m-1", "M_1-a"} {
		want := "/cfg" + local + "delegate-" + id + ".sock"
		if got := SocketPath("/cfg", id); got != want {
			t.Fatalf("SocketPath(%q) = %q, want %q", id, got, want)
		}
	}
	seen := map[string]string{}
	for _, id := range []string{"m/1", "m 1", "m.1", "", "机器", "a\nb"} {
		path := SocketPath("/cfg", id)
		name := strings.TrimPrefix(path, "/cfg"+local+"delegate-")
		if name == path || !strings.HasSuffix(name, ".sock") || len(name) != len("0123456789ab.sock") {
			t.Fatalf("%q got %q, which is not a hashed socket name", id, path)
		}
		for _, c := range name[:12] {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				t.Fatalf("%q got %q, which is not a hashed socket name", id, path)
			}
		}
		if other, clash := seen[name]; clash {
			t.Fatalf("%q and %q share the socket name %s", other, id, name)
		}
		seen[name] = id
		if again := SocketPath("/cfg", id); again != path {
			t.Fatalf("SocketPath(%q) is not stable: %q, then %q", id, path, again)
		}
	}
	// An identity that is plain is hashed only when the path would not fit.
	long := strings.Repeat("m", 80)
	if got, want := SocketPath("/cfg", long), "/cfg"+local+"delegate-"+long+".sock"; got != want {
		t.Fatalf("a path that fits was hashed: %q, want %q", got, want)
	}
	// The hashed name is longer than the name of a short identity, so it is
	// for identities that cannot be part of a file name and for long ones. A
	// directory of 74 bytes is the longest it fits under.
	fits := "/" + strings.Repeat("d", 73)
	path := SocketPath(fits, strings.Repeat("m", 200))
	if !strings.HasPrefix(path, fits+local+"delegate-") || len(path) != maxSocketPath {
		t.Fatalf("a long identity in %s was not hashed into the space left: %q", fits, path)
	}
	// Past that the hashed name does not fit, and the entry cannot listen
	// there: that is the listener's error to report, and the bridge carries on
	// without the entry. A short plain identity has room a little longer.
	if len(SocketPath("/"+strings.Repeat("d", 74), "")) <= maxSocketPath {
		t.Fatal("a directory of 75 bytes still fits; the limit moved")
	}
	if len(SocketPath("/"+strings.Repeat("d", 84), "m")) != maxSocketPath {
		t.Fatalf("a short identity in a directory of 85 bytes: %q", SocketPath("/"+strings.Repeat("d", 84), "m"))
	}
	if len(SocketPath("/"+strings.Repeat("d", 85), "m")) <= maxSocketPath {
		t.Fatal("a directory of 86 bytes still fits; the limit moved")
	}
}

func TestNameOfBranch(t *testing.T) {
	cases := []struct{ branch, want string }{
		{"delegate/demo", "demo"},
		{"delegate/demo-20261129-093000", "demo"},
		{"delegate/my-app-20261129-093000", "my-app"},
		{"delegate/20261129-093000-20261129-093000", "20261129-093000"},
		{"delegate/a-b", "a-b"},
		{"delegate/x-2026113-093000", "x-2026113-093000"},
		{"delegate/20261129-093000", "20261129-093000"},
		{"main", "main"},
		{"", ""},
	}
	for _, c := range cases {
		if got := nameOfBranch(c.branch); got != c.want {
			t.Errorf("nameOfBranch(%q) = %q, want %q", c.branch, got, c.want)
		}
	}
}

// A failed pull is the cloud's doing for some kinds, and what the user saved
// for the rest.
func TestCloudFailure(t *testing.T) {
	for _, kind := range []string{ErrUnreachable, ErrUnsupported, ErrDisabled, ErrCloudError} {
		if !cloudFailure(kind) {
			t.Errorf("%s is not counted as the cloud's failure", kind)
		}
	}
	for _, kind := range []string{ErrNotConfigured, ErrProfileMissing, ErrInvalid, "", "something-new"} {
		if cloudFailure(kind) {
			t.Errorf("%q is counted as the cloud's failure", kind)
		}
	}
}

// A reply is one line of JSON that a terminal shows as it is: no HTML
// escaping, Chinese as Chinese, a line break inside a line of text shown as
// the two characters it is escaped to.
func TestEncodeLineKeepsCharactersAsTheyAre(t *testing.T) {
	line, err := encodeLine(map[string]string{"text": "a <b> & \"c\"\n下一行"})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.ContainsAny(line, "\n") {
		t.Fatalf("a reply is more than one line: %q", line)
	}
	const encoded = "a <b> & \\\"c\\\"\\n下一行"
	if !strings.Contains(string(line), encoded) {
		t.Fatalf("the line does not keep its characters:\n%s", line)
	}
	for _, escaped := range []string{"\\u003c", "\\u003e", "\\u0026", "\\u4e0b"} {
		if strings.Contains(string(line), escaped) {
			t.Fatalf("%q was escaped:\n%s", escaped, line)
		}
	}
}

// The lines of a round wait in the buffer for a command that reads slowly,
// and a command that is gone stops the waiting at once.
func TestLineBufferHandsLinesToASlowReader(t *testing.T) {
	b := newLineBuffer()
	b.add("一", "二")
	if line, ok := b.next(); !ok || line != "一" {
		t.Fatalf("first line = %q, %v", line, ok)
	}
	b.add("三")
	b.close()
	for _, want := range []string{"二", "三"} {
		if line, ok := b.next(); !ok || line != want {
			t.Fatalf("after close, line = %q, %v; want %q", line, ok, want)
		}
	}
	if _, ok := b.next(); ok {
		t.Fatal("a closed buffer gave a fourth line")
	}

	// close wakes a reader that is waiting.
	closing := newLineBuffer()
	woke := make(chan bool, 1)
	go func() {
		_, ok := closing.next()
		woke <- ok
	}()
	closing.close()
	if ok := <-woke; ok {
		t.Fatal("a buffer closed with nothing in it gave a line")
	}

	// abort wakes a reader too, and nothing more is handed out.
	gone := newLineBuffer()
	gone.add("never shown")
	gone.abort()
	select {
	case ok := <-abortRead(gone):
		if ok {
			t.Fatal("an aborted buffer gave its line")
		}
	case <-time.After(testTimeout):
		t.Fatal("abort did not wake a waiting reader")
	}
	gone.add("later")
	if _, ok := gone.next(); ok || !gone.aborted() {
		t.Fatalf("after abort: line %v, aborted %v", ok, gone.aborted())
	}
}

func abortRead(b *lineBuffer) <-chan bool {
	ch := make(chan bool, 1)
	go func() {
		_, ok := b.next()
		ch <- ok
	}()
	return ch
}

// The environment of a main session started by `delegate open` is what the
// command inherited without anything that names an identity, a model or a
// platform, plus what the bridge answered.
func TestMainSessionEnv(t *testing.T) {
	eng := newFakeEngine(t)
	inherited := []string{"PATH=/bin", "FAKE_API_KEY=not-for-the-session", "HOME=/home/nobody", "FAKE_MODEL=old", "LANG=C"}
	got := MainSessionEnv(eng, inherited, map[string]string{"FAKE_MODEL": "big", "FAKE_PROVIDER_MANAGED_BY_HOST": "1"})
	if want := []string{"PATH=/bin", "HOME=/home/nobody", "LANG=C", "FAKE_MODEL=big", "FAKE_PROVIDER_MANAGED_BY_HOST=1"}; !sameList(got, want...) {
		t.Fatalf("environment = %q, want %q", got, want)
	}
	got = MainSessionEnv(eng, inherited, nil)
	if want := []string{"PATH=/bin", "HOME=/home/nobody", "LANG=C"}; got == nil || !sameList(got, want...) {
		t.Fatalf("environment without an answer = %q, want %q", got, want)
	}
}

// toolchainEngine is the stand-in engine with the toolchain check of the real
// one: it says issue, nothing more.
type toolchainEngine struct {
	*fakeEngine
	issue string
}

func (e toolchainEngine) ToolchainIssue(string) string { return e.issue }
