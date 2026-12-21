package delegation

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The local entry as the command line meets it over its socket: who may
// connect, what it refuses to read, and what the seven commands answer.

// The socket is for the bridge's user alone: its directory and the socket are
// closed to everyone else, and a connection of another user is closed before
// it is read. The kernel names the user at the other end. Whether it would
// name another user needs another user, which a test cannot become without
// the administrator's password; so the entry is asked to expect another one.
func TestEntryListensOnlyForItsOwnUser(t *testing.T) {
	er := newEntryRig(t)
	e := er.entry
	if info, err := os.Stat(filepath.Dir(e.Path())); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the directory of the socket is %v, %v; want a directory for the user alone", info, err)
	}
	if info, err := os.Stat(e.Path()); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the socket is %v, %v; want a socket for the user alone", info, err)
	}

	// Of a connection of this test the kernel says it is this user.
	conn, err := net.Dial("unix", e.Path())
	if err != nil {
		t.Fatal(err)
	}
	uid, err := peerUser(conn)
	conn.Close()
	if err != nil || uid != os.Getuid() {
		t.Fatalf("the kernel says the connection is of user %d (%v); this test runs as %d", uid, err, os.Getuid())
	}

	// A connection of another user is closed without being read.
	expectPeer(e, os.Getuid()+1)
	other := dialEntry(t, e)
	other.say("not even a request\n")
	if _, err := other.reply(); err == nil {
		t.Fatal("a connection of another user got a reply")
	}
	if !er.logged("对方是系统用户") {
		t.Fatalf("the refusal was not logged: %q", er.logOf())
	}

	// The bridge's own user is answered again.
	expectPeer(e, os.Getuid())
	own := dialEntry(t, e)
	var ready Readiness
	decode(t, own.ask(request(CmdStatus, "req-own", "")), &ready)
	if ready.Command != CmdStatus {
		t.Fatalf("status answered %q", ready.Command)
	}
}

func TestEntryRefusesWhatItCannotRead(t *testing.T) {
	er := newEntryRig(t)
	e := er.entry
	const lead = `"v":1,"requestId":"r","command":"send","delegationId":"dl-a1b2c3","role":"implementer","message":"`
	cases := []struct {
		name, line, code, message string
	}{
		{"not JSON", "{not json\n", ErrCodeBadRequest, "请求不是一行读得懂的 JSON"},
		{"an empty line", "\n", ErrCodeBadRequest, "请求不是一行读得懂的 JSON"},
		{"a version the bridge does not speak", `{"v":2,"requestId":"r","command":"status"}` + "\n", ErrCodeUnsupported, "第 2 版"},
		{"no requestId", `{"v":1,"command":"status"}` + "\n", ErrCodeBadRequest, "requestId"},
		{"a command that does not exist", `{"v":1,"requestId":"r","command":"deploy"}` + "\n", ErrCodeBadRequest, "没有「deploy」"},
		{"a request past the cap", `{` + lead + strings.Repeat("m", MaxRequestBytes) + `"}` + "\n", ErrCodeTooLarge, "请求超过 1 MiB"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			conn := dialEntry(t, e)
			if len(c.line) > 1<<16 {
				// The entry stops reading past the cap, so the rest is not
				// read: write it from the background and let it fail.
				go func() { _ = conn.writeRaw(c.line) }()
			} else {
				conn.say(c.line)
			}
			reply, err := conn.reply()
			if err != nil {
				t.Fatalf("no reply: %v", err)
			}
			if reply.Type != ReplyError || reply.Error != c.code || !strings.Contains(reply.Message, c.message) {
				t.Fatalf("reply = %+v; want error %s saying %q", reply, c.code, c.message)
			}
			if next, err := conn.reply(); err == nil {
				t.Fatalf("the connection stayed open after an error reply: %+v", next)
			}
		})
	}
	// Nothing of that reached the rounds: no record was written.
	if runs, _ := er.store.Runs(er.id); len(runs) != 0 {
		t.Fatalf("a refused request left records: %d", len(runs))
	}
}

// A timeout override rides the entry request into the round itself: the
// opening line and the record carry it rather than the configured setting.
func TestEntryRoundUsesTimeoutOverride(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.proc(RoleImplementer, "auth=api_key")
	r.plan(RoleImplementer, script("task-timeout", "text 做完了"))
	req := startRequest("req-timeout", r.id, "task-timeout")
	req.TimeoutMinutes = 10

	lines, blob := dialEntry(t, er.entry).round(req)
	var res Result
	decode(t, blob, &res)
	assertStatus(t, res, StatusCompleted)
	limit := 10 * 200 * time.Millisecond
	if len(lines) == 0 || lines[0] != HeadLine(r.id, 1, RoleImplementer, "glm-x", limit) {
		t.Fatalf("the round does not open with the override:\n%s", strings.Join(lines, "\n"))
	}
	if run := r.run(1); run.LimitMs != limit.Milliseconds() {
		t.Fatalf("record LimitMs = %d, want the override's %d", run.LimitMs, limit.Milliseconds())
	}
}

// A round's lines come as the round goes on, not at the end; the result is
// the last line; and cancel from another connection ends it.
func TestEntryRoundShowsItsLinesWhileItRuns(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.proc(RoleImplementer, "auth=api_key")
	r.plan(RoleImplementer, plans(
		script("task-live", "text 第一段", "tool read README.md", "stall"),
		script("", "text OK")))

	c := dialEntry(t, er.entry)
	c.send(startRequest("req-1", r.id, "task-live"))
	var lines []string
	until := func(what string) string {
		t.Helper()
		for {
			reply, err := c.reply()
			if err != nil {
				t.Fatalf("the connection ended before the line of %s: %v; got %q", what, err, lines)
			}
			if reply.Type != ReplyEvent {
				t.Fatalf("got a %s reply before the line of %s: %s", reply.Type, what, reply.Result)
			}
			lines = append(lines, reply.Line)
			if strings.Contains(reply.Line, what) {
				return reply.Line
			}
		}
	}
	// The first line is the header; one configured minute is a fifth of a
	// second in a test, so thirty of them read as six seconds.
	if head := until("第 1 轮"); head != "委托 "+r.id+"  第 1 轮  执行者 glm-x    时限 6 秒" {
		t.Fatalf("the first line is %q", head)
	}
	if probe := until("探活"); !strings.HasSuffix(probe, "执行者 glm-x   通过") {
		t.Fatalf("the line of the first-use check is %q", probe)
	}
	if text := until("第一段"); !strings.Contains(text, "执行者") || !strings.HasSuffix(text, "第一段") {
		t.Fatalf("the line of the answer is %q", text)
	}
	until("README.md")
	// All of that came while the round is still going.
	if running := r.m.Running(r.id); running != 1 {
		t.Fatalf("rounds running = %d, want 1: the lines came only at the end", running)
	}

	// cancel from another connection ends the round, and the first command
	// gets the result.
	other := dialEntry(t, er.entry)
	var stopped CancelResult
	decode(t, other.ask(request(CmdCancel, "req-2", r.id)), &stopped)
	if stopped.Status != "ok" || len(stopped.Cancelled) != 1 || stopped.Cancelled[0] != 1 {
		t.Fatalf("cancel answered %+v", stopped)
	}
	for {
		reply, err := c.reply()
		if err != nil {
			t.Fatalf("the connection ended before the result: %v", err)
		}
		if reply.Type == ReplyResult {
			var res Result
			decode(t, reply.Result, &res)
			if res.Status != StatusCancelled || res.Reason != "被 cancel 命令取消" || res.Run != 1 {
				t.Fatalf("result = %s", reply.Result)
			}
			break
		}
		lines = append(lines, reply.Line)
	}
	if last := lines[len(lines)-1]; !strings.HasPrefix(last, "第 1 轮结束：已取消，用时") {
		t.Fatalf("the last line is %q", last)
	}
	if !hasLine(lines, "被 cancel 命令取消") {
		t.Fatalf("no line says why the round ended: %q", lines)
	}
	assertNoSecret(t, strings.Join(lines, "\n"))
	if run := r.run(1); run.Status != StatusCancelled || !run.Finished {
		t.Fatalf("the record says %s, finished %v", run.Status, run.Finished)
	}
	if !er.logged("委托 " + r.id + " 第 1 轮（执行者）已取消") {
		t.Fatalf("the round's end was not logged: %q", er.logOf())
	}
}

// A round that runs to its end: every kind of line is there, the result is
// the last line, and send reaches the other roles under their own names.
func TestEntryRoundStreamsItsLinesAndEndsWithTheResult(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.proc(RoleImplementer, "auth=api_key")
	r.plan(RoleImplementer, script("task-one", "text 改好了", "tool read README.md", "final 做完了"))

	c := dialEntry(t, er.entry)
	lines, blob := c.round(startRequest("req-1", r.id, "task-one 把 README 改好"))
	joined := strings.Join(lines, "\n")
	if len(lines) < 6 {
		t.Fatalf("too few lines:\n%s", joined)
	}
	if head := lines[0]; !strings.HasPrefix(head, "委托 "+r.id+"  第 1 轮  执行者 glm-x    时限 ") {
		t.Fatalf("the first line is %q", head)
	}
	if !hasLine(lines, "探活") || !hasLine(lines, "通过") {
		t.Fatalf("no line of the first-use check:\n%s", joined)
	}
	// Two blocks of answer text are two lines.
	if strings.Count(joined, "改好了") != 1 || strings.Count(joined, "做完了") != 1 {
		t.Fatalf("the answer is not shown as it came:\n%s", joined)
	}
	if last := lines[len(lines)-1]; !strings.HasPrefix(last, "第 1 轮结束：完成，用时") {
		t.Fatalf("the last line is %q", last)
	}
	var res Result
	decode(t, blob, &res)
	if res.DelegationID != r.id || res.Run != 1 || res.Role != RoleImplementer || res.Status != StatusCompleted {
		t.Fatalf("result = %s", blob)
	}
	if res.AuthKind == nil || *res.AuthKind != "api_key" {
		t.Fatalf("the identity the session reported is %v", res.AuthKind)
	}
	if !strings.Contains(res.FinalMessage, "做完了") {
		t.Fatalf("final message = %q", res.FinalMessage)
	}
	if res.Record != r.store.RunPath(r.id, 1, RoleImplementer) || !fileExists(res.Record) {
		t.Fatalf("record = %q", res.Record)
	}
	// Lists are lists, even empty ones, and the whole stays within its cap.
	for _, want := range []string{`"filesChanged":[`, `"commandsDenied":[`} {
		if !strings.Contains(string(blob), want) {
			t.Fatalf("the result has no %s: %s", want, blob)
		}
	}
	if len(blob) > MaxResultBytes {
		t.Fatalf("the result is %d bytes, the cap is %d", len(blob), MaxResultBytes)
	}
	assertNoSecret(t, joined, string(blob))

	// The reviewer is reached with send, under its own name and model.
	r.plan(RoleReviewer, script("review-one", "final 可以合并"))
	c = dialEntry(t, er.entry)
	lines, blob = c.round(sendRequest("req-2", r.id, RoleReviewer, "review-one 请评审"))
	if head := lines[0]; !strings.HasPrefix(head, "委托 "+r.id+"  第 2 轮  评审者 opus") {
		t.Fatalf("the first line is %q", head)
	}
	decode(t, blob, &res)
	if res.Run != 2 || res.Role != RoleReviewer || res.Status != StatusCompleted {
		t.Fatalf("result = %s", blob)
	}
	assertNoSecret(t, strings.Join(lines, "\n"), string(blob))
}

// On the executor's platform, a main session known to use another model may
// start its round: the model it reported rides the entry request.
func TestEntryRoundStartsOnTheSamePlatformWithAnotherModel(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.proc(RoleImplementer, "auth=api_key")
	r.plan(RoleImplementer, script("task-one", "final 做完了"))

	req := startRequest("req-other-model", r.id, "task-one 把 README 改好")
	req.CommanderHost = "gateway.example"
	req.CommanderModel = "glm-5.4[1m]"
	c := dialEntry(t, er.entry)
	lines, blob := c.round(req)
	var res Result
	decode(t, blob, &res)
	if res.Status != StatusCompleted || res.Run != 1 || res.Role != RoleImplementer {
		t.Fatalf("result = %s; lines %q", blob, lines)
	}
	if strings.Contains(res.Reason, "指挥者和执行者不能在同一个平台上") {
		t.Fatalf("a different model was refused as the same platform: %q", res.Reason)
	}
}

// A round that cannot start starts nothing: no model process — or, when the
// model is read back from a session it opened, that one process, asked
// nothing — and no prompt. The result has the shape of a round's and says
// why.
//
// Task 6.5. Spec requirements 「拿不到可用的委托配置就拒绝」「主会话不得连在
// 执行者的平台上」「开跑前对账身份」「每类角色首次使用时探活并回读模型」
// 「本机登录与用户级配置改不了委托会话的平台、凭据与模型」.
func TestEntryRefusalStartsNothing(t *testing.T) {
	cases := []struct {
		name string
		// setUp changes what the cloud sends, or what this computer has.
		setUp func(t *testing.T, r *rig)
		// bridge makes the bridge run otherwise than the rig's: with another
		// environment, or with a platform that has a model list. The rounds
		// and the commands are made with the same.
		bridge func(r *rig, opt *Options, entry *EntryOptions)
		// req is the request; nil is a start of the rig's delegation.
		req func(r *rig) EntryRequest
		// started is how many model processes the refusal may have opened:
		// one when the model is read back from a session, none otherwise.
		started int
		reason  string
	}{
		{name: "the cloud cannot be reached", setUp: func(t *testing.T, r *rig) {
			r.setPullErr(&ConfigError{Kind: ErrUnreachable, Message: "云端不可达：连接超时"})
		}, reason: "拉不到委托配置：云端不可达：连接超时"},
		{name: "an answer of the cloud that is not the config", setUp: func(t *testing.T, r *rig) {
			_, err := ClassifyAnswer(http.StatusNotFound, []byte("<html>Not Found</html>"))
			r.setPullErr(err)
		}, reason: "云端暂不支持委托"},
		{name: "the account is not enabled for delegation", setUp: func(t *testing.T, r *rig) {
			r.setPullErr(&ConfigError{Kind: ErrDisabled, Message: "这个账号还没有开通委托功能"})
		}, reason: "拉不到委托配置：这个账号还没有开通委托功能"},
		{name: "nothing was saved yet", setUp: func(t *testing.T, r *rig) {
			r.setPullErr(&ConfigError{Kind: ErrNotConfigured})
		}, reason: "拉不到委托配置"},
		{name: "the executor has no model", setUp: func(t *testing.T, r *rig) {
			r.setRole(RoleImplementer, func(row *RoleConfig) { row.Model = "" })
		}, reason: "「执行者」的模型是空的"},
		{name: "the executor's profile is gone", setUp: func(t *testing.T, r *rig) {
			cfg := r.copyConfig()
			delete(cfg.Profiles, RoleImplementer)
			r.setConfig(cfg)
		}, reason: "「执行者」选的身份档案在云端已经不存在"},
		{name: "the executor's profile has no credential", setUp: func(t *testing.T, r *rig) {
			cfg := r.copyConfig()
			delete(cfg.Profiles[RoleImplementer].Env, fakeAPIKey)
			r.setConfig(cfg)
		}, reason: "没有凭据"},
		// The executor's profile must differ from the reviewer's and the
		// acceptor's: their rounds are what is refused by it.
		{name: "the reviewer shares the executor's profile", setUp: func(t *testing.T, r *rig) {
			cfg := r.copyConfig()
			cfg.Profiles[RoleReviewer] = cfg.Profiles[RoleImplementer]
			r.setConfig(cfg)
			r.setRole(RoleReviewer, func(row *RoleConfig) { row.Identity.ProfileID = profileImplementer })
		}, req: func(r *rig) EntryRequest {
			return sendRequest("req-same", r.id, RoleReviewer, "评审一下")
		}, reason: "「执行者」和「评审者」不能选同一个身份档案"},
		{name: "the acceptor shares the executor's profile", setUp: func(t *testing.T, r *rig) {
			cfg := r.copyConfig()
			cfg.Profiles[RoleAcceptor] = cfg.Profiles[RoleImplementer]
			r.setConfig(cfg)
			r.setRole(RoleAcceptor, func(row *RoleConfig) { row.Identity.ProfileID = profileImplementer })
		}, req: func(r *rig) EntryRequest {
			return sendRequest("req-same", r.id, RoleAcceptor, "验收一下")
		}, reason: "「执行者」和「验收者」不能选同一个身份档案"},
		{name: "a variable in the bridge's own environment", bridge: func(r *rig, opt *Options, entry *EntryOptions) {
			entry.ProcessEnv = append(r.processEnv(), fakeAPIKey+"=planted-value")
			opt.ProcessEnv = entry.ProcessEnv
		}, reason: "bridge 进程环境里带着不该有的变量（" + fakeAPIKey + "）"},
		{name: "settings managed by the organization", setUp: func(t *testing.T, r *rig) {
			text := `{"env":{"` + fakeModel + `":"chosen-by-the-organization"}}`
			if err := os.WriteFile(r.eng.managedPath, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}, reason: "这台电脑上有企业托管的 Claude 配置"},
		{name: "a model the platform does not offer", bridge: func(r *rig, opt *Options, entry *EntryOptions) {
			entry.Engines = registryOf(listedEngine{r.eng, map[string][]string{profileImplementer: {"fake-big"}}})
			opt.Engines = entry.Engines
		}, reason: "配置的模型「glm-x」不在这个平台的模型清单里。清单里有：fake-big。"},
		// The list is read for the platform of the round's own role: the
		// reviewer's and the acceptor's models are checked the same way.
		{name: "a model the reviewer's platform does not offer", bridge: func(r *rig, opt *Options, entry *EntryOptions) {
			entry.Engines = registryOf(listedEngine{r.eng, map[string][]string{profileReviewer: {"sonnet"}}})
			opt.Engines = entry.Engines
		}, req: func(r *rig) EntryRequest {
			return sendRequest("req-list", r.id, RoleReviewer, "评审一下")
		}, reason: "配置的模型「opus」不在这个平台的模型清单里。清单里有：sonnet。"},
		{name: "a model the acceptor's platform does not offer", bridge: func(r *rig, opt *Options, entry *EntryOptions) {
			entry.Engines = registryOf(listedEngine{r.eng, map[string][]string{profileAcceptor: {"opus"}}})
			opt.Engines = entry.Engines
		}, req: func(r *rig) EntryRequest {
			return sendRequest("req-list", r.id, RoleAcceptor, "验收一下")
		}, reason: "配置的模型「sonnet」不在这个平台的模型清单里。清单里有：opus。"},
		{name: "the main session is on the executor's platform", req: func(r *rig) EntryRequest {
			req := startRequest("req-host", r.id, "把接口改一下")
			req.CommanderHost = "gateway.example"
			return req
		}, reason: "指挥者和执行者不能在同一个平台上"},
		// The model a session runs on is the one its launch environment carries:
		// an engine that would start a session without it starts none.
		{name: "the engine's launch environment carries no model", bridge: func(r *rig, opt *Options, entry *EntryOptions) {
			entry.Engines = registryOf(dropModelEngine{r.eng})
			opt.Engines = entry.Engines
		}, reason: "引擎的启动环境里没有带上配置的模型「glm-x」，这一轮不开始"},
		// A file the engine reads on its own would let a session act without
		// asking the policy: no session starts, not even the first-use check.
		{name: "the engine's own settings decide permissions", bridge: func(r *rig, opt *Options, entry *EntryOptions) {
			entry.Engines = registryOf(&guardEngine{Engine: r.eng, problem: "「/tmp/engine/settings.json」里有 permissions.allow"})
			opt.Engines = entry.Engines
		}, reason: "这一轮不开始，引擎自己的设置能让它绕过本机策略：「/tmp/engine/settings.json」里有 permissions.allow"},
		// The session of the task was opened to read its model back; it is
		// closed at once and receives nothing — not even the first-use check.
		{name: "the session reports another model", setUp: func(t *testing.T, r *rig) {
			r.proc(RoleImplementer, "model=glm-y")
		}, started: 1, reason: "会话报出的模型与配置的不一致：配置的是「glm-x」，会话报出的是「glm-y」。这个会话不会收到任务内容"},
		// A delegation that is not there has no round to record: this alone
		// is refused before any round exists.
		{name: "there is no such delegation", req: func(r *rig) EntryRequest {
			return startRequest("req-none", "dl-zzzzzz", "把接口改一下")
		}, reason: "委托记录不存在"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var er *entryRig
			if c.bridge != nil {
				er = newEntryRigWith(t, c.bridge)
			} else {
				er = newEntryRig(t)
			}
			r := er.rig
			if c.setUp != nil {
				c.setUp(t, r)
			}
			r.plan(RoleImplementer, script("", "final 不该跑到这里"))
			req := startRequest("req-1", r.id, "把接口改一下")
			if c.req != nil {
				req = c.req(r)
			}
			conn := dialEntry(t, er.entry)
			lines, blob := conn.round(req)
			var res Result
			decode(t, blob, &res)
			if res.Status != StatusRefused || !strings.Contains(res.Reason, c.reason) {
				t.Fatalf("result = %s", blob)
			}
			if res.FilesChanged == nil || len(res.FilesChanged) != 0 || res.CommandsDenied == nil {
				t.Fatalf("a round that never ran reports changes: %s", blob)
			}
			if len(lines) == 0 {
				if c.reason != "委托记录不存在" {
					t.Fatalf("the refusal is not recorded as a round: %s", blob)
				}
			} else {
				last := lines[len(lines)-1]
				if !strings.HasPrefix(last, "第 1 轮结束：已拒绝，用时") || !hasLine(lines, c.reason) {
					t.Fatalf("the refusal is not shown as a round that was refused:\n%q", lines)
				}
			}
			// No model process beyond the one the model was read back from,
			// and no process was asked anything.
			for _, role := range DelegatedRoles {
				if got := r.count(role); got > c.started {
					t.Fatalf("the refusal started %d %s processes", got, RoleName(role))
				}
				if got := r.prompts(role); len(got) != 0 {
					t.Fatalf("the refusal sent the %s a prompt: %q", RoleName(role), got)
				}
			}
			if fileExists(r.runFile(res.Run, res.Role, ".prompt.md")) {
				t.Error("the prompt of the task was written down")
			}
			if got := localSessions(r); len(got) != 0 {
				t.Errorf("sessions left open: %q", got)
			}
			// What a managed file says stays in it: the name of the key alone
			// is told. So for a variable planted in the environment.
			all := strings.Join(lines, "\n") + string(blob)
			for _, private := range []string{"chosen-by-the-organization", "planted-value"} {
				if strings.Contains(all, private) {
					t.Errorf("a value is in the answer:\n%s", all)
				}
			}
			if c.reason == "这台电脑上有企业托管的 Claude 配置" && !strings.Contains(res.Reason, fakeModel) {
				t.Errorf("reason %q does not name the key", res.Reason)
			}
			assertNoSecret(t, all)
		})
	}
}

// A command that goes away before its round ends cancels the round.
func TestEntryClientGoneCancelsTheRound(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.plan(RoleImplementer, plans(script("task-stall", "stall"), script("", "text OK")))

	round := begin(t, er.entry, startRequest("req-1", r.id, "task-stall 一直等"))
	r.waitPrompt(RoleImplementer, 1)
	round.conn.close()

	run := r.waitRun(1, StatusCancelled)
	if run.Reason != reasonCallerLeft || !run.Finished {
		t.Fatalf("the record says %s, %q", run.Status, run.Reason)
	}
	round.waitClosed(t, "the start command")
	// Nothing is left running.
	r.waitIdle()
}

// ... unless the round was asked to keep running.
func TestEntryClientGoneKeepsARoundAskedToKeepRunning(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.plan(RoleImplementer, plans(script("task-slow", "sleep 400", "final 做完了"), script("", "text OK")))

	req := startRequest("req-1", r.id, "task-slow 慢慢做")
	req.KeepRunning = true
	round := begin(t, er.entry, req)
	r.waitPrompt(RoleImplementer, 1)
	round.conn.close()

	run := r.waitRun(1, StatusCompleted)
	if run.Reason != "" || !strings.Contains(run.FinalMessage, "做完了") {
		t.Fatalf("the record says %s, %q, %q", run.Status, run.Reason, run.FinalMessage)
	}
	round.waitClosed(t, "the start command")
}

// A round that was waiting for the one before it is not started for a command
// that is gone.
func TestEntryQueuedRoundIsNotStartedForAGoneClient(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.plan(RoleImplementer, plans(
		script("one", "stall"),
		script("two", "final 第二轮"),
		script("", "text OK")))

	first := begin(t, er.entry, startRequest("req-1", r.id, "one"))
	r.waitPrompt(RoleImplementer, 1)
	second := begin(t, er.entry, sendRequest("req-2", r.id, RoleImplementer, "two"))
	r.waitRun(2, StatusQueued)
	second.conn.close()

	run := r.waitRun(2, StatusCancelled)
	if run.Reason != reasonNeverStarted || !run.Finished {
		t.Fatalf("the record says %s, %q", run.Status, run.Reason)
	}
	second.waitClosed(t, "the second command")
	for _, prompt := range r.prompts(RoleImplementer) {
		if strings.Contains(prompt, "two") {
			t.Fatalf("a round whose command was gone was started: %q", prompt)
		}
	}
	if r.count(RoleImplementer) != 2 {
		t.Fatalf("the implementer started %d processes; want the task and the first-use check", r.count(RoleImplementer))
	}

	// The first round is still the first command's to end.
	if running := r.m.Running(r.id); running != 1 {
		t.Fatalf("rounds running = %d, want 1", running)
	}
	c := dialEntry(t, er.entry)
	var stopped CancelResult
	decode(t, c.ask(request(CmdCancel, "req-3", r.id)), &stopped)
	if len(stopped.Cancelled) != 1 || stopped.Cancelled[0] != 1 {
		t.Fatalf("cancel answered %+v", stopped)
	}
	var res Result
	decode(t, first.waitAnswer(t, "the first round").blob, &res)
	if res.Status != StatusCancelled || res.Reason != "被 cancel 命令取消" {
		t.Fatalf("the first round ended as %s, %q", res.Status, res.Reason)
	}
}

// The same requestId is the same round, however many times it is sent: a
// command that retries after a lost connection gets the round's result, not a
// second round.
func TestEntryReplaysARequestAsTheSameRound(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.plan(RoleImplementer, script("once", "final 只做一次"))

	req := startRequest("req-same", r.id, "once 只做一次")
	first := begin(t, er.entry, req).waitAnswer(t, "the first command")
	again := begin(t, er.entry, req).waitAnswer(t, "the second command with the same requestId")
	var a, b Result
	decode(t, first.blob, &a)
	decode(t, again.blob, &b)
	if a.Run != 1 || b.Run != 1 || a.Status != StatusCompleted || b.Status != StatusCompleted {
		t.Fatalf("the two answers are rounds %d (%s) and %d (%s)", a.Run, a.Status, b.Run, b.Status)
	}
	if len(again.lines) != 0 {
		t.Fatalf("a round that is over streamed lines again: %q", again.lines)
	}
	runs, _ := r.store.Runs(r.id)
	if len(runs) != 1 || r.count(RoleImplementer) != 2 {
		t.Fatalf("%d rounds recorded, %d processes; want one round, the task and its first-use check", len(runs), r.count(RoleImplementer))
	}
}

// Stopping the entry ends what it serves — every connection, a round's and a
// follower's — and takes the socket away. The round itself is not the entry's
// to stop: it goes on until the bridge stops its rounds.
func TestEntryStopEndsWhatItServes(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	e := er.entry
	r.plan(RoleImplementer, plans(script("task-stall", "stall"), script("", "text OK")))

	round := begin(t, er.entry, startRequest("req-1", r.id, "task-stall"))
	r.waitPrompt(RoleImplementer, 1)
	follow := request(CmdLog, "req-2", r.id)
	follow.Follow = true
	follower := begin(t, er.entry, follow)

	stopped := make(chan struct{})
	go func() {
		e.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop waited for the round to end")
	}
	round.waitClosed(t, "the round's command")
	follower.waitClosed(t, "the follower")

	if fileExists(e.Path()) {
		t.Fatalf("the socket %s is still there", e.Path())
	}
	if conn, err := net.Dial("unix", e.Path()); err == nil {
		conn.Close()
		t.Fatal("something still answers on the socket of a stopped entry")
	}
	// The entry does not come back within the same bridge run, and stopping
	// twice changes nothing.
	if err := e.Start(); err == nil || !strings.Contains(err.Error(), "已经停过") {
		t.Fatalf("Start after Stop = %v", err)
	}
	e.Stop()
	if !er.logged("委托入口已停止") {
		t.Fatalf("the stop was not logged: %q", er.logOf())
	}

	// The round went on. The bridge stops it next, and the record says so.
	if running := r.m.Running(r.id); running != 1 {
		t.Fatalf("rounds running = %d, want 1: stopping the entry stopped the round", running)
	}
	r.m.Stop()
	if run := r.waitRun(1, StatusInterrupted); !strings.Contains(run.Reason, "bridge 停止了") {
		t.Fatalf("the record says %s, %q", run.Status, run.Reason)
	}
}

// One socket, one bridge: a second entry on the same socket gives way, a
// file that is not a socket is left alone and reported.
func TestEntryOneListenerPerSocket(t *testing.T) {
	er := newEntryRig(t)

	twin, err := NewEntry(er.options(t, testMachine))
	if err != nil {
		t.Fatal(err)
	}
	if err := twin.Start(); err == nil || !strings.Contains(err.Error(), "另一个 bridge 正在通过") {
		t.Fatalf("a second entry on the same socket: %v", err)
	}
	twin.Stop()
	// The first one still serves.
	if res, _ := askStatus(t, er.entry, "req-1", er.id); res.Status != "ok" {
		t.Fatalf("the first entry no longer serves: %+v", res)
	}

	// A file that is not a socket stays where it is.
	path := SocketPath(er.cfgDir, "taken")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	blocker, err := NewEntry(er.options(t, "taken"))
	if err != nil {
		t.Fatal(err)
	}
	if err := blocker.Start(); err == nil || !strings.Contains(err.Error(), "不是套接字的文件占着") {
		t.Fatalf("an entry over a file that is not a socket: %v", err)
	}
	blocker.Stop()
	if data, err := os.ReadFile(path); err != nil || string(data) != "not a socket" {
		t.Fatalf("the file was changed: %q, %v", data, err)
	}
}

// askStatus is what `delegate status --id` answers for a delegation, and the
// result as JSON.
func askStatus(t *testing.T, e *Entry, requestID, id string) (StatusResult, json.RawMessage) {
	t.Helper()
	c := dialEntry(t, e)
	blob := c.ask(request(CmdStatus, requestID, id))
	var res StatusResult
	decode(t, blob, &res)
	return res, blob
}

func TestEntryStatusReportsADelegation(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig

	// Before any round.
	res, blob := askStatus(t, er.entry, "req-1", r.id)
	if res.Status != "ok" || res.Command != CmdStatus {
		t.Fatalf("status = %s", blob)
	}
	if res.Snapshot.DelegationID != r.id || res.Workspace != r.tree.Path || res.Branch != r.tree.Branch {
		t.Fatalf("snapshot = %s", blob)
	}
	if res.Current != nil || res.Rounds == nil || len(res.Rounds) != 0 {
		t.Fatalf("a delegation that never ran: %s", blob)
	}
	// Lists are lists, even empty ones.
	for _, want := range []string{`"recentEvents":[`, `"filesChanged":[`, `"commandsDenied":[`, `"rounds":[`, `"current":null`} {
		if !strings.Contains(string(blob), want) {
			t.Fatalf("the result has no %s: %s", want, blob)
		}
	}

	// While a round runs: the text of the answer is a line once its block has
	// ended, which a tool call ends.
	r.plan(RoleImplementer, plans(script("task-status", "text 进展", "tool read README.md", "stall"), script("", "text OK")))
	round := begin(t, er.entry, startRequest("req-2", r.id, "task-status"))
	r.waitPrompt(RoleImplementer, 1)
	er.rig.waitFor("the lines of the round to be shown", func() bool {
		res, _ := askStatus(t, er.entry, "req-peek", r.id)
		return res.Current != nil && res.Current.Run == 1 && res.Current.Role == RoleImplementer &&
			res.Current.Status == StatusRunning && res.Current.LimitMs == 6000 &&
			res.LastAssistantText == "进展" && hasLine(res.RecentEvents, "进展") && hasLine(res.RecentEvents, "README.md")
	})
	stop := dialEntry(t, er.entry)
	_ = stop.ask(request(CmdCancel, "req-3", r.id))
	round.waitAnswer(t, "the round")

	res, blob = askStatus(t, er.entry, "req-4", r.id)
	if res.Current != nil || len(res.Rounds) != 1 || res.Rounds[0].Run != 1 || res.Rounds[0].Status != StatusCancelled {
		t.Fatalf("status after the round = %s", blob)
	}
	if res.Rounds[0].Engine != fakeEngineID || res.Rounds[0].IdentitySource != "profile:GLM" {
		t.Fatalf("round engine/identitySource = %q/%q: %s", res.Rounds[0].Engine, res.Rounds[0].IdentitySource, blob)
	}
	if len(res.RecentEvents) == 0 || !hasLine(res.RecentEvents, "第 1 轮结束：已取消") {
		t.Fatalf("the lines of the last round are not shown: %q", res.RecentEvents)
	}
	assertNoSecret(t, string(blob))

	// A delegation that does not exist.
	c := dialEntry(t, er.entry)
	blob = c.ask(request(CmdStatus, "req-5", "dl-zzzzzz"))
	decode(t, blob, &res)
	if res.Status != StatusFailed || !strings.Contains(res.Reason, "委托记录不存在") {
		t.Fatalf("status of an unknown delegation = %s", blob)
	}
}

// The list of changed files is cut at its cap, and the true count is there.
func TestSnapshotTruncatesTheFileList(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	for i := 0; i <= MaxFilesChanged; i++ {
		if err := os.WriteFile(filepath.Join(r.tree.Path, fmt.Sprintf("f%03d.txt", i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	res, blob := askStatus(t, er.entry, "req-1", r.id)
	if res.FilesChangedCount != MaxFilesChanged+1 {
		t.Fatalf("files changed = %d, want %d: %s", res.FilesChangedCount, MaxFilesChanged+1, blob)
	}
	if len(res.FilesChanged) != MaxFilesChanged || !res.FilesChangedTruncated {
		t.Fatalf("%d files listed, truncated %v; want %d and true", len(res.FilesChanged), res.FilesChangedTruncated, MaxFilesChanged)
	}
	for _, want := range []string{`"filesChangedCount":201`, `"filesChangedTruncated":true`} {
		if !strings.Contains(string(blob), want) {
			t.Fatalf("the result has no %s", want)
		}
	}
}

// `delegate log` of a round that is over prints what the record kept, then
// the result.
func TestEntryLogShowsARecordedRound(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig

	// The delegation exists but never ran.
	c := dialEntry(t, er.entry)
	var res LogResult
	decode(t, c.ask(request(CmdLog, "req-0", r.id)), &res)
	if res.Status != StatusFailed || res.Reason != "这个委托还没有跑过任何一轮" {
		t.Fatalf("log of a delegation that never ran = %+v", res)
	}
	// No such delegation.
	c = dialEntry(t, er.entry)
	decode(t, c.ask(request(CmdLog, "req-u", "dl-zzzzzz")), &res)
	if res.Status != StatusFailed || !strings.Contains(res.Reason, "委托记录不存在") {
		t.Fatalf("log of a delegation that is not there = %+v", res)
	}
	// A round that was never recorded.
	fresh := r.delegation("empty")
	req := request(CmdLog, "req-99", fresh)
	req.Run = 99
	c = dialEntry(t, er.entry)
	decode(t, c.ask(req), &res)
	if res.Status != StatusFailed || res.Reason == "" {
		t.Fatalf("log of a round that was never recorded = %+v", res)
	}

	runRound(t, er, "log-me")
	recorded := r.lines(1)
	latest := request(CmdLog, "req-1", r.id)
	byNumber := request(CmdLog, "req-2", r.id)
	byNumber.Run = 1
	for _, req := range []EntryRequest{latest, byNumber} {
		c := dialEntry(t, er.entry)
		lines, blob := c.round(req)
		shown := lines
		wantEvents := len(recorded)
		if req.Run == 0 {
			wantEvents++
			if len(lines) == 0 || !strings.HasPrefix(lines[0], "共 1 轮（实现 1·评审 0·验收 0）· 返工 0 · 指挥者间隔 ") || !strings.Contains(lines[0], " · 首轮起 ") {
				t.Fatalf("the first line is not the round data: %q", lines)
			}
			shown = lines[1:]
		}
		if !sameList(shown, recorded...) {
			t.Fatalf("the lines are not the record's:\n%q\n%q", shown, recorded)
		}
		decode(t, blob, &res)
		if res.Command != CmdLog || res.DelegationID != r.id || res.Run != 1 || res.Role != RoleImplementer || res.Status != StatusCompleted {
			t.Fatalf("result = %s", blob)
		}
		if res.Followed || res.Events != wantEvents || !strings.Contains(res.FinalMessage, "做完了") {
			t.Fatalf("result = %s", blob)
		}
		if res.Engine != fakeEngineID || res.IdentitySource != "profile:GLM" {
			t.Fatalf("engine/identitySource = %q/%q in %s", res.Engine, res.IdentitySource, blob)
		}
		if res.Summary == nil || res.Summary.Total != 1 || res.Summary.Implementer != 1 || res.Summary.Reviewer != 0 || res.Summary.Acceptor != 0 || res.Summary.Explore != 0 || res.Summary.Readback != 0 || res.Summary.Rework != 0 || res.Summary.CommanderMs != 0 || res.Summary.SpanMs <= 0 {
			t.Fatalf("summary = %+v in %s", res.Summary, blob)
		}
		if res.Record != r.store.RunPath(r.id, 1, RoleImplementer) || res.RecordDir != r.store.Dir(r.id) || !fileExists(res.Record) {
			t.Fatalf("record = %q, directory = %q", res.Record, res.RecordDir)
		}
		if res.FilesChanged == nil || res.FilesChangedAbsolute == nil || res.CommandsDenied == nil {
			t.Fatalf("lists are missing: %s", blob)
		}
		assertNoSecret(t, strings.Join(lines, "\n"), string(blob))
	}
}

// `delegate log --follow` of a round that runs shows it to its end; a command
// that follows before the round begins waits a moment for it.
func TestEntryLogFollowsARunningRound(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.plan(RoleImplementer, plans(
		script("task-follow", "text 一", "tool read README.md", "sleep 900", "text 二", "final 完成"),
		script("", "text OK")))

	round := begin(t, er.entry, startRequest("req-1", r.id, "task-follow"))
	r.waitPrompt(RoleImplementer, 1)
	follow := request(CmdLog, "req-2", r.id)
	follow.Follow = true
	c := dialEntry(t, er.entry)
	lines, blob := c.round(follow)
	var res LogResult
	decode(t, blob, &res)
	if !res.Followed || res.Status != StatusCompleted || res.Run != 1 {
		t.Fatalf("result = %s", blob)
	}
	recorded := r.lines(1)
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "共 1 轮（实现 1·评审 0·验收 0）") {
		t.Fatalf("the first followed line is not the round data: %q", lines)
	}
	shown := lines[1:]
	if !sameList(shown, recorded...) {
		t.Fatalf("the followed lines are not the round's lines:\n%q\n%q", shown, recorded)
	}
	for _, want := range []string{"一", "二", "第 1 轮结束：完成"} {
		if !hasLine(lines, want) {
			t.Fatalf("no line with %q:\n%q", want, lines)
		}
	}
	got := round.waitAnswer(t, "the round")
	if !sameList(got.lines, recorded...) {
		t.Fatalf("the round's command saw other lines:\n%q\n%q", got.lines, recorded)
	}

	// A follower that comes first waits for the round.
	later := r.delegation("later")
	follow = request(CmdLog, "req-3", later)
	follow.Follow = true
	c = dialEntry(t, er.entry)
	ch := make(chan roundAnswer, 1)
	c.send(follow)
	go func() {
		lines, blob, err := c.readAll()
		ch <- roundAnswer{lines: lines, blob: blob, err: err}
	}()
	r.sleep(600 * time.Millisecond)
	answered := false
	select {
	case <-ch:
		answered = true
	default:
	}
	if answered {
		t.Fatal("a follower gave up before the round began")
	}
	begin(t, er.entry, startRequest("req-4", later, "task-follow 稍后才开始")).waitAnswer(t, "the later round")
	select {
	case got := <-ch:
		if got.err != nil {
			t.Fatalf("the follower ended with %v", got.err)
		}
		decode(t, got.blob, &res)
		if !res.Followed || res.Status != StatusCompleted || res.Run != 1 {
			t.Fatalf("result = %s", got.blob)
		}
		if len(got.lines) < 2 || !strings.HasPrefix(got.lines[0], "共 1 轮（实现 1·评审 0·验收 0）") || !strings.HasPrefix(got.lines[1], "委托 "+later+"  第 1 轮  执行者 glm-x") {
			t.Fatalf("the follower came in late: %q", got.lines)
		}
	case <-time.After(testTimeout):
		t.Fatal("the follower never answered")
	}
}

// cancel stops the round that runs and the rounds that wait, and says which.
func TestEntryCancelStopsTheRound(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.plan(RoleImplementer, plans(script("task-cancel", "stall"), script("", "text OK")))

	first := begin(t, er.entry, startRequest("req-1", r.id, "task-cancel"))
	r.waitPrompt(RoleImplementer, 1)
	second := begin(t, er.entry, sendRequest("req-2", r.id, RoleReviewer, "task-cancel 评审"))
	r.waitRun(2, StatusQueued)

	c := dialEntry(t, er.entry)
	blob := c.ask(request(CmdCancel, "req-3", r.id))
	var res CancelResult
	decode(t, blob, &res)
	if res.Command != CmdCancel || res.Status != "ok" || len(res.Cancelled) != 2 || res.Cancelled[0] != 1 || res.Cancelled[1] != 2 {
		t.Fatalf("cancel = %s", blob)
	}
	var a, b Result
	decode(t, first.waitAnswer(t, "the first round").blob, &a)
	decode(t, second.waitAnswer(t, "the second round").blob, &b)
	if a.Status != StatusCancelled || a.Reason != "被 cancel 命令取消" {
		t.Fatalf("the running round ended as %s, %q", a.Status, a.Reason)
	}
	if b.Status != StatusCancelled || !strings.Contains(b.Reason, "排队时被取消") || b.Run != 2 {
		t.Fatalf("the waiting round ended as %s, %q", b.Status, b.Reason)
	}
	if r.count(RoleReviewer) != 0 {
		t.Fatalf("a round cancelled while waiting started %d reviewer processes", r.count(RoleReviewer))
	}

	// Nothing left to stop.
	c = dialEntry(t, er.entry)
	blob = c.ask(request(CmdCancel, "req-4", r.id))
	decode(t, blob, &res)
	if res.Status != "ok" || res.Cancelled == nil || len(res.Cancelled) != 0 || !strings.Contains(string(blob), `"cancelled":[]`) {
		t.Fatalf("cancel with nothing to stop = %s", blob)
	}
	c = dialEntry(t, er.entry)
	blob = c.ask(request(CmdCancel, "req-5", "dl-zzzzzz"))
	decode(t, blob, &res)
	if res.Status != StatusFailed || !strings.Contains(res.Reason, "委托记录不存在") {
		t.Fatalf("cancel of an unknown delegation = %s", blob)
	}
}

// A detached start answers with the acceptance as soon as the round is
// accepted, and the round runs to its end with nobody following it; wait
// picks up its result (ADR 0010).
func TestEntryDetachedStartAnswersAtOnceAndTheRoundRunsOn(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.plan(RoleImplementer, plans(script("task-slow", "sleep 400", "final 做完了"), script("", "text OK")))

	req := startRequest("req-1", r.id, "task-slow 慢慢做")
	req.Detach = true
	got := begin(t, er.entry, req).waitAnswer(t, "the detached start")
	var acc RemoteAcceptance
	decode(t, got.blob, &acc)
	if acc.Command != CmdStart || acc.DelegationID != r.id || acc.Run != 1 || acc.Role != RoleImplementer || acc.RequestID != "req-1" {
		t.Fatalf("acceptance = %+v", acc)
	}
	if acc.Status != StatusRunning && acc.Status != StatusQueued {
		t.Fatalf("acceptance status = %q", acc.Status)
	}

	run := r.waitRun(1, StatusCompleted)
	if run.Reason != "" || !strings.Contains(run.FinalMessage, "做完了") {
		t.Fatalf("the record says %s, %q, %q", run.Status, run.Reason, run.FinalMessage)
	}
	waited := begin(t, er.entry, request(CmdWait, "req-2", r.id)).waitAnswer(t, "wait")
	var res Result
	decode(t, waited.blob, &res)
	if res.Run != 1 || res.Status != StatusCompleted {
		t.Fatalf("wait answered run %d %s", res.Run, res.Status)
	}
}

// A detached round the bridge refuses answers the refused result, as an
// attached one does.
func TestEntryDetachedStartRefusedAnswersTheRefusal(t *testing.T) {
	er := newEntryRig(t)
	req := startRequest("req-1", "dl-000000", "task 做")
	req.Detach = true
	got := begin(t, er.entry, req).waitAnswer(t, "the detached start")
	var res Result
	decode(t, got.blob, &res)
	if res.Status != StatusRefused {
		t.Fatalf("status = %q, want refused: %s", res.Status, got.blob)
	}
}
