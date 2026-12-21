package delegation

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

// The tests of the online-steering face (add-delegation-online-steering):
// ServeRemote serves the same machinery the local entry serves, answers a
// start at once whatever the round takes, and records where the command
// came from — the checks and the answers are the local door's, narrowed by
// the caps of the wire.

// remoteCall serves one command straight on the entry — the way the bridge
// does once the server WebSocket has handed the command over.
func remoteCall(t *testing.T, e *Entry, cmd RemoteCommand) RemoteReply {
	t.Helper()
	blob, err := json.Marshal(cmd)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	return e.ServeRemote(ctx, blob)
}

// remoteCommand is a well-formed remote command of a test: the ids every
// command needs and a source of the test's own.
func remoteCommand(command, requestID, delegationID string) RemoteCommand {
	return RemoteCommand{
		CorrelationID: "corr-" + requestID,
		Command:       command,
		RequestID:     requestID,
		DelegationID:  delegationID,
		Source:        RemoteSource{SessionID: "sess-1", GrantID: "grant-1"},
	}
}

// remoteStart is a start of the test's own with a source and a task.
func remoteStart(requestID, delegationID, sessionID, grantID, message string) RemoteCommand {
	cmd := remoteCommand(CmdStart, requestID, delegationID)
	cmd.Source = RemoteSource{SessionID: sessionID, GrantID: grantID}
	cmd.Args.Message = briefOf(Request{Role: RoleImplementer, Message: message})
	return cmd
}

// Every remote command is well-formed as the API sends it, and what is not
// a remote command — no correlation, no source, a command that does not
// exist, open, an init with neither an id nor a repo — says so.
func TestRemoteCommandProblem(t *testing.T) {
	wellFormed := func(command string) RemoteCommand {
		cmd := remoteCommand(command, "req-1", "dl-a1b2c3")
		switch command {
		case CmdInit:
			cmd.DelegationID = ""
			cmd.Args.Repo = "/work/repo"
		case CmdStart:
			cmd.Args.Message = "做点事"
		case CmdSend:
			cmd.Args.Role, cmd.Args.Message = RoleImplementer, "做点事"
		case CmdLockRelease:
			cmd.Args.Decision, cmd.Args.UserSaid = "D1", "用户说可以改"
		}
		return cmd
	}
	for _, command := range []string{CmdInit, CmdStart, CmdSend, CmdStatus, CmdLog, CmdCancel, CmdRegroup, CmdLockRelease} {
		if code, message := wellFormed(command).problem(); code != "" {
			t.Errorf("%s: a well-formed remote command was refused: %s %s", command, code, message)
		}
	}
	// The read-only commands are the web cockpit's too: it pulls them with
	// the user's own token, and no session or grant stands behind that pull.
	for _, command := range []string{CmdStatus, CmdLog} {
		cmd := wellFormed(command)
		cmd.Source = RemoteSource{}
		if code, message := cmd.problem(); code != "" {
			t.Errorf("%s without a source was refused: %s %s", command, code, message)
		}
	}
	cases := []struct {
		name   string
		change func(*RemoteCommand)
		want   string
	}{
		{"no correlationId", func(c *RemoteCommand) { c.CorrelationID = "" }, "correlationId"},
		{"no session", func(c *RemoteCommand) { c.Source.SessionID = "" }, "source.sessionId"},
		{"no grant", func(c *RemoteCommand) { c.Source.GrantID = "" }, "source.grantId"},
		{"a command that does not exist", func(c *RemoteCommand) { c.Command = "deploy" }, "没有「deploy」"},
		{"open", func(c *RemoteCommand) { c.Command = CmdOpen }, "open 没有线上形式"},
		{"init without an id and a repo", func(c *RemoteCommand) {
			c.Command, c.DelegationID, c.Args.Repo = CmdInit, "", ""
		}, "init 要么带 delegationId"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Start stands for the state-changing commands: those are the
			// ones that must name their caller.
			cmd := wellFormed(CmdStart)
			c.change(&cmd)
			code, message := cmd.problem()
			if code != ErrCodeBadRequest {
				t.Fatalf("code = %q (%s), want %q", code, message, ErrCodeBadRequest)
			}
			if !strings.Contains(message, c.want) {
				t.Fatalf("message %q does not say %q", message, c.want)
			}
		})
	}
}

// The remote door only narrows: what the local entry refuses — a malformed
// id, an empty task, a send without a role, open, a command that does not
// exist — is refused here too, as a wire-level refusal the entry logs.
func TestServeRemoteRefusesWhatTheLocalEntryRefuses(t *testing.T) {
	er := newEntryRig(t)
	send := func() RemoteCommand {
		c := remoteCommand(CmdSend, "req-send", er.id)
		c.Args.Message = "做点事"
		return c
	}
	cases := []struct {
		name string
		cmd  RemoteCommand
		want string
	}{
		{"a command that does not exist", remoteCommand("deploy", "req-1", er.id), "没有「deploy」"},
		{"open", remoteCommand(CmdOpen, "req-2", er.id), "open 没有线上形式"},
		{"an id that is not one", remoteCommand(CmdStart, "req-3", "nope"), "委托编号格式不对"},
		{"start without a task", remoteCommand(CmdStart, "req-4", er.id), "任务内容是空的"},
		{"send without a role", send(), "send 必须带角色"},
		{"lock-release without a decision", remoteCommand(CmdLockRelease, "req-lock-release-missing", er.id), "--decision"},
		{"no requestId", func() RemoteCommand {
			c := remoteCommand(CmdStatus, "req-5", er.id)
			c.RequestID = ""
			return c
		}(), "requestId"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reply := remoteCall(t, er.entry, c.cmd)
			if reply.OK {
				t.Fatalf("the command was served: %s", reply.Data)
			}
			if !strings.Contains(reply.Refusal, ErrCodeBadRequest) || !strings.Contains(reply.Refusal, c.want) {
				t.Fatalf("refusal = %q, want %s saying %q", reply.Refusal, ErrCodeBadRequest, c.want)
			}
		})
	}
	if !er.logged("线上委托命令被拒") {
		t.Fatal("the entry did not log the refusal")
	}
}

// A remote init carries the group into the same entry request the local
// command makes: the record and the answer have it normalized.
func TestServeRemoteInitCarriesTheGroup(t *testing.T) {
	er := newEntryRig(t)
	er.installCommand("true")
	cmd := remoteCommand(CmdInit, "req-init", "")
	cmd.Args.Repo = er.repo
	cmd.Args.Name = "web"
	cmd.Args.Title = "远程委托"
	cmd.Args.Group = "  日志\n改进  "
	cmd.Args.NoVerify = true
	reply := remoteCall(t, er.entry, cmd)
	if !reply.OK {
		t.Fatalf("remote init was refused: %s", reply.Refusal)
	}
	var res InitResult
	decode(t, reply.Data, &res)
	if res.Status != "ok" || res.Group != "日志 改进" {
		t.Fatalf("remote init = %+v; want the group on one line", res)
	}
	if d, err := er.store.Load(res.DelegationID); err != nil || d.Group != res.Group {
		t.Fatalf("record = %+v, %v; want the group saved", d, err)
	}
}

// A remote regroup reaches the same handler the local entry serves: the
// answer and the record carry the normalized group.
func TestServeRemoteRegroup(t *testing.T) {
	er := newEntryRig(t)
	cmd := remoteCommand(CmdRegroup, "req-regroup", er.id)
	cmd.Args.Group = "  日志\n改进  "
	reply := remoteCall(t, er.entry, cmd)
	if !reply.OK {
		t.Fatalf("remote regroup was refused: %s", reply.Refusal)
	}
	var res RegroupResult
	decode(t, reply.Data, &res)
	if res.Status != "ok" || res.Group != "日志 改进" {
		t.Fatalf("remote regroup = %+v", res)
	}
	if d, err := er.store.Load(er.id); err != nil || d.Group != res.Group {
		t.Fatalf("record = %+v, %v; want the group saved", d, err)
	}
}

// A remote lock-release reaches the same handler the local entry serves: the
// answer lists the released ids and the record carries the user's words.
func TestServeRemoteLockRelease(t *testing.T) {
	er := newEntryRig(t)
	writeRegistryIn(t, er.repo, `decisions:
  - id: D1
    decision: 守门文件不许改
    guards: ["guard.txt"]
    mode: block
`)
	cmd := remoteCommand(CmdLockRelease, "req-lock-release", er.id)
	cmd.Args.Decision = "D1"
	cmd.Args.UserSaid = "用户说守门可以改"
	reply := remoteCall(t, er.entry, cmd)
	if !reply.OK {
		t.Fatalf("remote lock-release was refused: %s", reply.Refusal)
	}
	var res LockReleaseResult
	decode(t, reply.Data, &res)
	if res.Status != "ok" || len(res.Released) != 1 || res.Released[0] != "D1" {
		t.Fatalf("remote lock-release = %+v", res)
	}
	if d, err := er.store.Load(er.id); err != nil || len(d.LockReleases) != 1 || d.LockReleases[0].UserSaid != "用户说守门可以改" {
		t.Fatalf("record = %+v, %v; want the release saved", d.LockReleases, err)
	}
}

// A round commanded online is taken at once — the answer says where it
// sits, never how it ended — and carries its source, the cloud session and
// the grant, in its acceptance, its record, its snapshot row and its
// result. A round commanded from the local terminal carries none, and a
// grant that was replaced does not rewrite the history of the rounds the
// old one ran.
func TestServeRemoteRecordsWhereTheCommandCameFrom(t *testing.T) {
	er := newEntryRig(t)
	er.plan(RoleImplementer, script("线上任务", "text 远程正在做", "final 远程做完了"))

	reply := remoteCall(t, er.entry, remoteStart("mt-1", er.id, "sess-9", "grant-9", "线上任务"))
	if !reply.OK {
		t.Fatalf("the round was not taken: %s", reply.Refusal)
	}
	var acc RemoteAcceptance
	decode(t, reply.Data, &acc)
	if acc.Run != 1 || acc.Role != RoleImplementer || acc.RequestID != "mt-1" {
		t.Fatalf("acceptance = %+v", acc)
	}
	if acc.Status != StatusQueued && acc.Status != StatusRunning {
		t.Fatalf("acceptance status = %q, want queued or running", acc.Status)
	}
	if acc.Source == nil || acc.Source.Kind != SourceKindCloudSession ||
		acc.Source.SessionID != "sess-9" || acc.Source.GrantID != "grant-9" {
		t.Fatalf("acceptance source = %+v", acc.Source)
	}

	run := er.waitRun(1, StatusCompleted)
	if run.Source == nil || run.Source.SessionID != "sess-9" || run.Source.GrantID != "grant-9" {
		t.Fatalf("the record carries no source: %+v", run.Source)
	}
	snap, err := er.m.Snapshot(er.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Rounds) != 1 || snap.Rounds[0].Source == nil || snap.Rounds[0].Source.GrantID != "grant-9" {
		t.Fatalf("the snapshot row carries no source: %+v", snap.Rounds)
	}

	// The local door commands round 2: no source anywhere, not even in the
	// result it waits for.
	er.plan(RoleImplementer, script("本地任务", "final 本地做完了"))
	res := er.wait(er.submit(RoleImplementer, "本地任务", keepRunning))
	assertStatus(t, res, StatusCompleted)
	if res.Source != nil {
		t.Fatalf("a local round's result carries a source: %+v", res.Source)
	}
	if run := er.run(2); run.Source != nil {
		t.Fatalf("a local round's record carries a source: %+v", run.Source)
	}

	// A second grant commands round 3: the new rounds answer to it, and the
	// history of round 1 keeps the ids it was run under.
	er.plan(RoleImplementer, script("换授权", "final 换了授权也做完了"))
	reply = remoteCall(t, er.entry, remoteStart("mt-3", er.id, "sess-10", "grant-10", "换授权"))
	if !reply.OK {
		t.Fatalf("the round was not taken: %s", reply.Refusal)
	}
	decode(t, reply.Data, &acc)
	if acc.Run != 3 {
		t.Fatalf("the second grant began round %d, want 3", acc.Run)
	}
	er.waitRun(3, StatusCompleted)
	if run := er.run(3); run.Source == nil || run.Source.GrantID != "grant-10" {
		t.Fatalf("round 3 carries no source of its own: %+v", run.Source)
	}
	if run := er.run(1); run.Source == nil || run.Source.GrantID != "grant-9" {
		t.Fatalf("a replaced grant rewrote history: %+v", run.Source)
	}
}

// The session retries with the same requestId and gets the same round,
// never a second one; the round ends only by an explicit cancel — the
// online caller going away cancels nothing.
func TestServeRemoteFoldsTheSameRequestID(t *testing.T) {
	er := newEntryRig(t)
	er.plan(RoleImplementer, script("重复请求", "sleep 800", "final 折叠着做完了"))
	start := func() RemoteAcceptance {
		t.Helper()
		reply := remoteCall(t, er.entry, remoteStart("mt-dup", er.id, "sess-1", "grant-1", "重复请求"))
		if !reply.OK {
			t.Fatalf("the round was not taken: %s", reply.Refusal)
		}
		var acc RemoteAcceptance
		decode(t, reply.Data, &acc)
		return acc
	}
	if acc := start(); acc.Run != 1 {
		t.Fatalf("the first acceptance = %+v", acc)
	}
	er.waitFor("round 1 to run", func() bool { return er.m.Running(er.id) == 1 })
	if acc := start(); acc.Run != 1 {
		t.Fatalf("a retry began round %d, want the same round 1", acc.Run)
	}

	reply := remoteCall(t, er.entry, remoteCommand(CmdCancel, "mt-cancel", er.id))
	if !reply.OK {
		t.Fatalf("the cancel was not served: %s", reply.Refusal)
	}
	var cancelled CancelResult
	decode(t, reply.Data, &cancelled)
	if len(cancelled.Cancelled) != 1 || cancelled.Cancelled[0] != 1 {
		t.Fatalf("cancelled = %+v, want round 1", cancelled)
	}
	run := er.waitRun(1, StatusCancelled)
	if run.RequestID != "mt-dup" {
		t.Fatalf("the round's requestId = %q, want mt-dup", run.RequestID)
	}
	runs, err := er.store.Runs(er.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("%d rounds were recorded for one request", len(runs))
	}
}

// A round the manager refuses is answered with the refusal the local
// command prints — ok on the wire, the refusal in the result — and status
// and log answer through the same handlers: their results are the results
// the local door prints, and a remote log carries the tail of the event
// lines with the flags that say what was cut.
func TestServeRemoteServesStatusAndLog(t *testing.T) {
	er := newEntryRig(t)
	er.plan(RoleImplementer, script("查状态", "text 中途一句话", "final 远程做完了"))
	if reply := remoteCall(t, er.entry, remoteStart("mt-st", er.id, "sess-1", "grant-1", "查状态")); !reply.OK {
		t.Fatalf("the round was not taken: %s", reply.Refusal)
	}
	er.waitRun(1, StatusCompleted)

	// A round for a delegation that does not exist: the refusal the local
	// command prints, ok on the wire.
	reply := remoteCall(t, er.entry, remoteStart("mt-none", "dl-zzzzzz", "sess-1", "grant-1", "不存在的委托"))
	if !reply.OK {
		t.Fatalf("a refused round must stay ok on the wire: %s", reply.Refusal)
	}
	var refused Result
	decode(t, reply.Data, &refused)
	if refused.Status != StatusRefused || refused.Reason == "" {
		t.Fatalf("refused = %+v", refused)
	}

	// Status.
	reply = remoteCall(t, er.entry, remoteCommand(CmdStatus, "mt-status", er.id))
	if !reply.OK {
		t.Fatalf("the status was not served: %s", reply.Refusal)
	}
	var status StatusResult
	decode(t, reply.Data, &status)
	if status.Status != "ok" || status.Snapshot.DelegationID != er.id {
		t.Fatalf("status = %+v", status)
	}
	if len(status.Rounds) != 1 || status.Rounds[0].Source == nil || status.Rounds[0].Source.SessionID != "sess-1" {
		t.Fatalf("the snapshot row carries no source: %+v", status.Rounds)
	}

	// A status of a delegation that does not exist answers, it does not hang.
	reply = remoteCall(t, er.entry, remoteCommand(CmdStatus, "mt-missing", "dl-zzzzzz"))
	if !reply.OK {
		t.Fatalf("the status was not served: %s", reply.Refusal)
	}
	decode(t, reply.Data, &status)
	if status.Status == "ok" {
		t.Fatalf("a delegation that does not exist answered ok: %+v", status)
	}

	// Log of the round.
	logCommand := remoteCommand(CmdLog, "mt-log", er.id)
	logCommand.Args.Run = 1
	reply = remoteCall(t, er.entry, logCommand)
	if !reply.OK {
		t.Fatalf("the log was not served: %s", reply.Refusal)
	}
	var log RemoteLog
	decode(t, reply.Data, &log)
	if log.Command != CmdLog || log.Run != 1 || log.Status != StatusCompleted {
		t.Fatalf("log = %+v", log)
	}
	if !strings.Contains(log.FinalMessage, "远程做完了") {
		t.Fatalf("the answer text is missing: %q", log.FinalMessage)
	}
	if log.Events == 0 || len(log.EventLines) == 0 {
		t.Fatalf("the round left no lines: events %d, lines %d", log.Events, len(log.EventLines))
	}
	if len(log.EventLines) > MaxRemoteEventLines || log.EventLinesTruncated {
		t.Fatalf("a short round was cut: %d lines, truncated %v", len(log.EventLines), log.EventLinesTruncated)
	}
	if log.Record == "" || log.RecordDir == "" {
		t.Fatal("the log does not say where the record on this machine is")
	}
}

// A remote log carries the last MaxRemoteEventLines event lines: the record
// keeps everything, the wire carries the tail, and the flag says lines were
// dropped. Tool calls give a round one event line each.
func TestServeRemoteLogCapsTheEventLinesToTheTail(t *testing.T) {
	er := newEntryRig(t)
	lines := []string{"线上长轮"}
	for i := 1; i <= MaxRemoteEventLines+5; i++ {
		lines = append(lines, fmt.Sprintf("tool read 文件%03d", i))
	}
	er.plan(RoleImplementer, script(lines...))
	if reply := remoteCall(t, er.entry, remoteStart("mt-long", er.id, "sess-1", "grant-1", "线上长轮")); !reply.OK {
		t.Fatalf("the round was not taken: %s", reply.Refusal)
	}
	er.waitRun(1, StatusCompleted)

	reply := remoteCall(t, er.entry, remoteCommand(CmdLog, "mt-tail", er.id))
	if !reply.OK {
		t.Fatalf("the log was not served: %s", reply.Refusal)
	}
	var log RemoteLog
	decode(t, reply.Data, &log)
	if len(log.EventLines) != MaxRemoteEventLines {
		t.Fatalf("%d event lines, want the cap %d", len(log.EventLines), MaxRemoteEventLines)
	}
	if !log.EventLinesTruncated {
		t.Fatal("lines were dropped without the flag saying so")
	}
	joined := strings.Join(log.EventLines, "\n")
	if !strings.Contains(joined, "文件045") {
		t.Fatal("the tail does not hold the last lines")
	}
	if strings.Contains(joined, "文件001") {
		t.Fatal("the tail still holds the first lines")
	}
	// The record on this machine keeps them all.
	if got := len(er.lines(1)); got < MaxRemoteEventLines+5 {
		t.Fatalf("the record kept %d lines of a longer round", got)
	}
}

// One reply is bounded by the frame: event lines go first, a few at a time,
// then the answer text halves, and whatever was cut is marked — the record
// keeps it whole. The answer text has a cap of its own, the local one.
func TestRemoteReplyWithinTheFrame(t *testing.T) {
	replyOf := func(lines, lineChars, answerChars int) RemoteReply {
		ev := make([]string, lines)
		for i := range ev {
			ev[i] = strings.Repeat("行", lineChars)
		}
		data, err := encodeLine(RemoteLog{
			LogResult:  LogResult{Command: CmdLog, FinalMessage: strings.Repeat("答", answerChars)},
			EventLines: ev,
		})
		if err != nil {
			t.Fatal(err)
		}
		return RemoteReply{CorrelationID: "c", OK: true, Data: data}
	}

	// A reply that fits passes untouched.
	small := replyOf(2, 10, 10)
	if kept := (&Entry{}).withinFrame(small); string(kept.Data) != string(small.Data) {
		t.Fatalf("a fitting reply was touched:\n%s\n%s", small.Data, kept.Data)
	}

	// Lines go first: with a short answer, the lines are dropped until the
	// frame fits and the answer stays whole.
	fatLines := replyOf(MaxRemoteEventLines, 3000, 100)
	trimmed := (&Entry{}).withinFrame(fatLines)
	if size := len(marshalReply(trimmed)); size > MaxRemoteFrameBytes {
		t.Fatalf("the frame is %d bytes, want at most %d", size, MaxRemoteFrameBytes)
	}
	var log RemoteLog
	decode(t, trimmed.Data, &log)
	if !log.EventLinesTruncated || len(log.EventLines) >= MaxRemoteEventLines {
		t.Fatalf("lines were not cut: %d left, truncated %v", len(log.EventLines), log.EventLinesTruncated)
	}
	if log.FinalMessageTruncated {
		t.Fatalf("a short answer was cut: %q", log.FinalMessage)
	}

	// A reply whose answer alone cannot fit: the lines are gone and the
	// answer halves until it fits, marked.
	fatAnswer := replyOf(2, 10, 30000)
	trimmed = (&Entry{}).withinFrame(fatAnswer)
	if size := len(marshalReply(trimmed)); size > MaxRemoteFrameBytes {
		t.Fatalf("the frame is %d bytes, want at most %d", size, MaxRemoteFrameBytes)
	}
	decode(t, trimmed.Data, &log)
	if !log.FinalMessageTruncated || log.FinalMessage == "" {
		t.Fatalf("the answer was not marked: truncated %v, %d chars",
			log.FinalMessageTruncated, utf8.RuneCountInString(log.FinalMessage))
	}

	// The answer text of a log is cut at the cap of the local result, the
	// event lines beside it are empty and not nil, and a command that is not
	// log passes its result through untouched.
	res := LogResult{
		Command: CmdLog, Status: StatusCompleted,
		FinalMessage:   strings.Repeat("长", RemoteFinalMessageChars+500),
		FilesChanged:   []string{},
		CommandsDenied: []DeniedCommand{},
	}
	blob, err := encodeLine(res)
	if err != nil {
		t.Fatal(err)
	}
	out := &captureWriter{resultJSON: blob}
	data := (&Entry{}).remoteData(CmdLog, out)
	var shaped RemoteLog
	decode(t, data, &shaped)
	capWithMark := RemoteFinalMessageChars + utf8.RuneCountInString(TruncatedMark)
	if !shaped.FinalMessageTruncated || utf8.RuneCountInString(shaped.FinalMessage) > capWithMark {
		t.Fatalf("the answer was not cut at its cap: truncated %v, %d chars",
			shaped.FinalMessageTruncated, utf8.RuneCountInString(shaped.FinalMessage))
	}
	if shaped.EventLines == nil || len(shaped.EventLines) != 0 {
		t.Fatalf("event lines = %#v, want an empty list", shaped.EventLines)
	}
	if pass := (&Entry{}).remoteData(CmdStatus, out); string(pass) != string(blob) {
		t.Fatalf("a result that is not a log was reshaped:\n%s\n%s", blob, pass)
	}
}
