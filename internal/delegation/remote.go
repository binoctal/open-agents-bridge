package delegation

import (
	"context"
	"encoding/json"
	"errors"
	"unicode/utf8"
)

// The online-steering entry (add-delegation-online-steering): the server
// WebSocket hands a cloud session's command to the same Entry machinery the
// local socket serves. One implementation, two doors — the remote door only
// narrows what it accepts, it never loosens anything the local door checks.

// RemoteCommand is the JSON body of a delegation:command message. Its command
// set is the narrow online subset of the local entry that problem() below
// names exactly. Source says which cloud session and
// steering grant the command rode on; the bridge records it on every round it
// starts, so provenance survives grant replacement.
type RemoteCommand struct {
	CorrelationID string `json:"correlationId"`
	Command       string `json:"command"`
	// RequestID is minted by the calling session; the same id on a retry gets
	// the same round, never a second one.
	RequestID    string       `json:"requestId,omitempty"`
	DelegationID string       `json:"delegationId,omitempty"`
	Source       RemoteSource `json:"source"`
	Args         RemoteArgs   `json:"args"`
}

// RemoteSource identifies the online caller. Ids only: nothing here can be
// read as a credential, so it passes every redaction untouched.
type RemoteSource struct {
	SessionID string `json:"sessionId"`
	GrantID   string `json:"grantId"`
	// Origin is "user" when a person on the web sent the command with their
	// own token (the cockpit); the API sets it, a session cannot.
	Origin string `json:"origin,omitempty"`
}

// RemoteArgs carries what each command needs; a field a command does not use
// is simply absent.
type RemoteArgs struct {
	Role     string `json:"role,omitempty"`
	Message  string `json:"message,omitempty"`
	Fresh    bool   `json:"fresh,omitempty"`
	Explore  bool   `json:"explore,omitempty"`
	Readback bool   `json:"readback,omitempty"`
	Repo     string `json:"repo,omitempty"`
	Name     string `json:"name,omitempty"`
	Title    string `json:"title,omitempty"`
	Group    string `json:"group,omitempty"`
	Run      int    `json:"run,omitempty"`
	// VerifyCommand and NoVerify are init's, as on the command line.
	VerifyCommand string `json:"verifyCommand,omitempty"`
	NoVerify      bool   `json:"noVerify,omitempty"`
	Refresh       bool   `json:"refresh,omitempty"`
	Only          string `json:"only,omitempty"`
	// Note is unlock's: what the person decided, kept with the unlock.
	Note string `json:"note,omitempty"`
	// Decision and UserSaid are lock-release's, as on the command line.
	Decision string `json:"decision,omitempty"`
	UserSaid string `json:"userSaid,omitempty"`
	// Force is archive's and Confirm prune's, as on the command line.
	Force   bool `json:"force,omitempty"`
	Confirm bool `json:"confirm,omitempty"`
}

// RemoteReply is the JSON body of a delegation:command_result message. ok is
// false only for wire-level trouble (malformed command, unknown command, the
// delegation subsystem off); a round that was refused by the same checks the
// local entry makes is ok with the refusal in its result, exactly as the
// local command prints it.
type RemoteReply struct {
	CorrelationID string          `json:"correlationId"`
	OK            bool            `json:"ok"`
	Refusal       string          `json:"refusal,omitempty"`
	Data          json.RawMessage `json:"data,omitempty"`
}

// Caps of the remote face. The result caps of the local face (types.go)
// apply first — a remote reply is built from the same results — and the two
// below bound what the wire itself carries.
const (
	// MaxRemoteEventLines is how many event lines a remote `log` returns:
	// the last ones. The record keeps up to MaxEventsPerRound; shipping all
	// of them would blow the frame for no steering value — the session polls
	// status while it waits and reads the full record when back home.
	MaxRemoteEventLines = 40
	// MaxRemoteFrameBytes bounds one delegation:command_result frame. A
	// reply that would exceed it is trimmed (event lines first, then the
	// final message) and marked; the full record stays on this machine.
	MaxRemoteFrameBytes = 64 << 10
	// RemoteFinalMessageChars bounds the answer text a remote `log` carries,
	// the same cap the local Result applies to a finished round's answer.
	RemoteFinalMessageChars = MaxFinalMessageChars
)

// remoteLogLines is how many event lines are dropped at a time when a frame
// must shrink.
const remoteLogTrimStep = 8

// problem says why the command cannot be served at all, with the refusal code
// of the reply. Both are empty when the command is well-formed.
func (c RemoteCommand) problem() (code, message string) {
	if c.CorrelationID == "" {
		return ErrCodeBadRequest, "远端命令缺少 correlationId"
	}
	switch c.Command {
	case CmdInit, CmdStart, CmdSend, CmdStatus, CmdLog, CmdCancel, CmdRegroup, CmdLockRelease:
	case CmdUnlock:
		// Only a person releases the rework gate: the cockpit sends it with
		// the user's own token, no session and no grant behind it. A
		// steering session — the commander itself — cannot.
		switch {
		case c.Source.Origin != UnlockOriginUser || c.Source.SessionID != "" || c.Source.GrantID != "":
			return ErrCodeBadRequest, ErrUnlockOrigin.Error()
		case !ValidID(c.DelegationID):
			return ErrCodeBadRequest, ErrBadID.Error()
		}
		return "", ""
	case CmdArchive, CmdPrune:
		// Archiving removes worktrees: only a person on the web does it
		// online, never a steering session (ADR 0006).
		switch {
		case c.Source.Origin != UnlockOriginUser || c.Source.SessionID != "" || c.Source.GrantID != "":
			return ErrCodeBadRequest, ErrArchiveOrigin.Error()
		case c.Command == CmdArchive && !ValidID(c.DelegationID):
			return ErrCodeBadRequest, ErrBadID.Error()
		}
		return "", ""
	case CmdOpen:
		return ErrCodeBadRequest, "open 没有线上形式：它启动的是本机终端"
	case CmdMerge:
		return ErrCodeBadRequest, "merge 没有线上形式：它在本机的仓库里提交"
	default:
		return ErrCodeBadRequest, "没有「" + c.Command + "」这条线上委托命令"
	}
	// A command that changes state must name its caller: the round it starts
	// (or cancels) carries the source as its receipt. The read-only commands
	// are the web cockpit's too — it pulls readiness and snapshots with the
	// user's own token, and no session or grant stands behind that pull.
	switch c.Command {
	case CmdInit, CmdStart, CmdSend, CmdCancel, CmdRegroup, CmdLockRelease:
		if c.Source.SessionID == "" {
			return ErrCodeBadRequest, "远端命令缺少来源会话（source.sessionId）"
		}
		if c.Source.GrantID == "" {
			return ErrCodeBadRequest, "远端命令缺少授权标识（source.grantId）"
		}
	}
	if c.Command == CmdInit && c.DelegationID == "" && c.Args.Repo == "" {
		return ErrCodeBadRequest, "init 要么带 delegationId（补装已有的工作区），要么带 repo（本机上的仓库路径）"
	}
	return "", ""
}

// RemoteAcceptance is the answer of a remote start or send: the round was
// taken, here is where it sits. A round can run for an hour and more — the
// reply is sent the moment the round is queued, never when it ends; the
// outcome is read later with status and log.
type RemoteAcceptance struct {
	Command      string `json:"command"`
	DelegationID string `json:"delegationId"`
	Run          int    `json:"run"`
	Role         string `json:"role"`
	// Status is "running" or "queued" at the moment of the reply.
	Status    string  `json:"status"`
	RequestID string  `json:"requestId"`
	Source    *Source `json:"source,omitempty"`
	// LockedMergedWarning repeats the post-merge locked-decision mark while
	// it applies (ADR 0018).
	LockedMergedWarning string `json:"lockedMergedWarning,omitempty"`
	// LockedBriefWarnings are the advisory brief-gate lines captured when the
	// round was accepted; they do not wait for the round's end to be visible.
	LockedBriefWarnings []string `json:"lockedBriefWarnings,omitempty"`
}

// RemoteLog is the answer of a remote log: the round's record result plus the
// last event lines, with the flags that say what was cut.
type RemoteLog struct {
	LogResult
	// EventLines are the last lines the round printed, oldest first.
	EventLines []string `json:"eventLines"`
	// EventLinesTruncated says lines were dropped to fit the caps.
	EventLinesTruncated bool `json:"eventLinesTruncated"`
	// FinalMessageTruncated says the answer text was cut for the wire; the
	// record keeps it whole.
	FinalMessageTruncated bool `json:"finalMessageTruncated"`
}

// ServeRemote runs one command that came in online and returns its reply. The
// handlers are the entry's own: init, status, log and cancel are served
// verbatim through a capturing writer, so their answers — and their refusals
// — are the same the local command prints. start and send submit the round
// and answer at once (the local command would stay for the whole round); the
// round runs under keep-running semantics, so nothing on the online side
// going away can cancel it — only an explicit cancel does.
func (e *Entry) ServeRemote(ctx context.Context, payload []byte) RemoteReply {
	var cmd RemoteCommand
	if err := json.Unmarshal(payload, &cmd); err != nil {
		e.opt.Logf("线上委托命令读不懂：%v", err)
		return RemoteReply{OK: false, Refusal: ErrCodeBadRequest + ": payload is not a command"}
	}
	if code, message := cmd.problem(); code != "" {
		e.opt.Logf("线上委托命令被拒：%s（%s）", message, code)
		return RemoteReply{CorrelationID: cmd.CorrelationID, OK: false, Refusal: code + ": " + message}
	}
	switch cmd.Command {
	case CmdUnlock:
		return e.remoteUnlock(cmd)
	case CmdArchive, CmdPrune:
		return e.remoteArchive(ctx, cmd)
	}
	src := &Source{Kind: SourceKindCloudSession, SessionID: cmd.Source.SessionID, GrantID: cmd.Source.GrantID}

	req := EntryRequest{
		V: EntryVersion, RequestID: cmd.RequestID, Command: cmd.Command,
		DelegationID: cmd.DelegationID, Role: cmd.Args.Role, Message: cmd.Args.Message,
		Fresh: cmd.Args.Fresh, Explore: cmd.Args.Explore, Readback: cmd.Args.Readback, Run: cmd.Args.Run, Repo: cmd.Args.Repo, Name: cmd.Args.Name, Title: cmd.Args.Title,
		Group: cmd.Args.Group, VerifyCommand: cmd.Args.VerifyCommand, NoVerify: cmd.Args.NoVerify, Refresh: cmd.Args.Refresh, Only: cmd.Args.Only,
		Decision: cmd.Args.Decision, Reason: cmd.Args.UserSaid,
	}
	// The local entry refuses a malformed request before anything runs; the
	// remote door only narrows, never loosens: the same check runs here, with
	// the same answer the local command would print. requestId included — the
	// API mints one for every command, as the command line does.
	if code, message := req.problem(); code != "" {
		e.opt.Logf("线上委托命令被拒：%s（%s）", message, code)
		return RemoteReply{CorrelationID: cmd.CorrelationID, OK: false, Refusal: code + ": " + message}
	}

	switch cmd.Command {
	case CmdStart, CmdSend:
		return e.remoteSubmit(cmd, src, req)
	case CmdInit, CmdStatus, CmdLog, CmdCancel, CmdRegroup, CmdLockRelease:
		reply := RemoteReply{CorrelationID: cmd.CorrelationID, OK: true}
		out := &captureWriter{}
		switch cmd.Command {
		case CmdInit:
			e.init(ctx, req, out)
		case CmdStatus:
			e.status(ctx, req, out)
		case CmdLog:
			buf := newLineBuffer()
			e.log(req, out, buf)
			buf.close()
		case CmdCancel:
			e.cancel(req, out)
		case CmdRegroup:
			e.regroup(req, out)
		case CmdLockRelease:
			e.lockRelease(req, out)
		}
		if out.failed != "" {
			reply.OK, reply.Refusal = false, out.failed
			return reply
		}
		reply.Data = e.remoteData(cmd.Command, out)
		return e.withinFrame(reply)
	}
	// problem() above already refuses every other command.
	return RemoteReply{CorrelationID: cmd.CorrelationID, OK: false, Refusal: ErrCodeInternal + ": unreachable command"}
}

// remoteSubmit queues a round for an online caller and answers at once. A
// submission the manager refuses is answered with the same refused result the
// local command prints — the checks (queue room, role, message, requestId)
// are the manager's, not the door's.
func (e *Entry) remoteSubmit(cmd RemoteCommand, src *Source, req EntryRequest) RemoteReply {
	role := req.Role
	if req.Command == CmdStart {
		role = RoleImplementer
	}
	tk, err := e.opt.Rounds.Submit(Request{
		DelegationID: req.DelegationID,
		Role:         role,
		Message:      req.Message,
		Fresh:        req.Fresh,
		Explore:      req.Explore,
		Readback:     req.Readback,
		// KeepRunning: the online side drops and reconnects as a matter of
		// course; a round that survives its caller is the design, not a leak.
		KeepRunning: true,
		RequestID:   req.RequestID,
		Source:      src,
	})
	reply := RemoteReply{CorrelationID: cmd.CorrelationID, OK: true}
	if err != nil {
		data, merr := encodeLine(refusedResult(req.DelegationID, role, err))
		if merr != nil {
			reply.OK, reply.Refusal = false, ErrCodeInternal+": "+merr.Error()
			return reply
		}
		reply.Data = data
		return reply
	}
	data, merr := encodeLine(e.acceptance(cmd.Command, req.DelegationID, req.RequestID, tk, src))
	if merr != nil {
		reply.OK, reply.Refusal = false, ErrCodeInternal+": "+merr.Error()
		return reply
	}
	reply.Data = data
	return reply
}

// remoteData shapes a captured answer for the wire. log gets the event lines
// and its own caps; the others are bounded by the results they already are.
func (e *Entry) remoteData(command string, out *captureWriter) json.RawMessage {
	if command != CmdLog {
		return out.resultJSON
	}
	var res LogResult
	if err := json.Unmarshal(out.resultJSON, &res); err != nil {
		return out.resultJSON
	}
	remote := RemoteLog{LogResult: res, EventLines: []string{}}
	lines := out.events
	if len(lines) > MaxRemoteEventLines {
		remote.EventLinesTruncated = true
		lines = lines[len(lines)-MaxRemoteEventLines:]
	}
	remote.EventLines = append(remote.EventLines, lines...)
	if utf8.RuneCountInString(res.FinalMessage) > RemoteFinalMessageChars {
		remote.FinalMessage = Cut(res.FinalMessage, RemoteFinalMessageChars)
		remote.FinalMessageTruncated = true
	}
	// The full answer lives in the record; the wire copy says where.
	data, err := encodeLine(remote)
	if err != nil {
		return out.resultJSON
	}
	return data
}

// withinFrame enforces the single-frame cap on a reply: event lines go first
// (the oldest ones, a few at a time), then the final message, and whatever
// was cut is marked on the reply.
func (e *Entry) withinFrame(reply RemoteReply) RemoteReply {
	size := func() int { return len(marshalReply(reply)) }
	for size() > MaxRemoteFrameBytes {
		var log RemoteLog
		if json.Unmarshal(reply.Data, &log) != nil || len(log.EventLines) == 0 {
			break
		}
		drop := remoteLogTrimStep
		if drop > len(log.EventLines) {
			drop = len(log.EventLines)
		}
		log.EventLines = log.EventLines[drop:]
		log.EventLinesTruncated = true
		data, err := encodeLine(log)
		if err != nil {
			break
		}
		reply.Data = data
	}
	for size() > MaxRemoteFrameBytes {
		var log RemoteLog
		if json.Unmarshal(reply.Data, &log) != nil || log.FinalMessage == "" {
			break
		}
		n := utf8.RuneCountInString(log.FinalMessage)
		if n <= 2*utf8.RuneCountInString(TruncatedMark) {
			log.FinalMessage = ""
		} else {
			log.FinalMessage = Cut(log.FinalMessage, n/2)
		}
		log.FinalMessageTruncated = true
		data, err := encodeLine(log)
		if err != nil {
			break
		}
		reply.Data = data
	}
	return reply
}

func marshalReply(reply RemoteReply) []byte {
	blob, err := json.Marshal(reply)
	if err != nil {
		return nil
	}
	return blob
}

// captureWriter collects what an entry handler replies, so the remote face
// can serve the handler verbatim. A handler only writes one result; events
// pile up beside it. failed carries a wire-level error when the handler could
// not answer at all.
type captureWriter struct {
	events     []string
	resultJSON json.RawMessage
	// earlyDelegation is the id init announces before its long part, the
	// same line a local command prints first.
	earlyDelegation string
	failed          string
}

func (o *captureWriter) event(line string) error {
	o.events = append(o.events, line)
	return nil
}

func (o *captureWriter) delegation(id string) error {
	o.earlyDelegation = id
	return nil
}

func (o *captureWriter) errorReply(code, message string) error {
	o.failed = code + ": " + message
	return nil
}

func (o *captureWriter) result(v any) error {
	blob, err := encodeLine(v)
	if err != nil {
		o.failed = ErrCodeInternal + ": " + err.Error()
		return err
	}
	o.resultJSON = blob
	return nil
}

// DecodeRemoteCommand parses a delegation:command payload for handlers that
// want the command before deciding anything (the bridge logs the refusal for
// a payload it cannot even name).
func DecodeRemoteCommand(payload []byte) (RemoteCommand, error) {
	var cmd RemoteCommand
	err := json.Unmarshal(payload, &cmd)
	return cmd, err
}

// Unlocker is what a round source offers when it keeps a rework gate; the
// bridge's Manager does.
type Unlocker interface {
	Unlock(delegationID, note, origin string) (Gate, error)
}

// UnlockResult is the answer of an unlock.
type UnlockResult struct {
	Command      string `json:"command"`
	DelegationID string `json:"delegationId"`
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
	Gate         *Gate  `json:"gate,omitempty"`
}

// remoteUnlock releases the rework gate of a delegation for a person on the
// web. It has no local form: the commander runs on this machine, and the
// gate is there to stop it from going on alone.
func (e *Entry) remoteUnlock(cmd RemoteCommand) RemoteReply {
	reply := RemoteReply{CorrelationID: cmd.CorrelationID, OK: true}
	res := UnlockResult{Command: CmdUnlock, DelegationID: cmd.DelegationID, Status: "ok"}
	u, ok := e.opt.Rounds.(Unlocker)
	if !ok {
		reply.OK, reply.Refusal = false, ErrCodeUnsupported+": 这个 bridge 没有返工闸门"
		return reply
	}
	gate, err := u.Unlock(cmd.DelegationID, cmd.Args.Note, cmd.Source.Origin)
	if err != nil {
		res.Status, res.Reason = StatusFailed, err.Error()
	}
	if err == nil || errors.Is(err, ErrNotBlocked) {
		res.Gate = &gate
	}
	data, merr := encodeLine(res)
	if merr != nil {
		reply.OK, reply.Refusal = false, ErrCodeInternal+": "+merr.Error()
		return reply
	}
	reply.Data = data
	e.opt.Logf("委托 %s 收到网页解锁请求（%s）", cmd.DelegationID, res.Status)
	return reply
}

// ErrArchiveOrigin: online, only a person on the web archives a delegation.
var ErrArchiveOrigin = errors.New("线上只有用户在网页上可以归档或清理委托")

// remoteArchive archives one delegation, or prunes, for a person on the web.
// The answer is the result the local command prints.
func (e *Entry) remoteArchive(ctx context.Context, cmd RemoteCommand) RemoteReply {
	reply := RemoteReply{CorrelationID: cmd.CorrelationID, OK: true}
	req := EntryRequest{V: EntryVersion, RequestID: cmd.CorrelationID, Command: cmd.Command,
		DelegationID: cmd.DelegationID, Force: cmd.Args.Force, Confirm: cmd.Args.Confirm}
	out := &captureWriter{}
	if cmd.Command == CmdArchive {
		e.archive(ctx, req, out)
	} else {
		e.prune(ctx, req, out)
	}
	if out.failed != "" || out.resultJSON == nil {
		reply.OK, reply.Refusal = false, ErrCodeInternal+": 没有得到结果 "+out.failed
		return reply
	}
	reply.Data = out.resultJSON
	e.opt.Logf("委托%s：网页请求 %s（force=%v confirm=%v）", cmd.DelegationID, cmd.Command, cmd.Args.Force, cmd.Args.Confirm)
	return reply
}
