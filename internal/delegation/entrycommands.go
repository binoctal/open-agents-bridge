package delegation

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// How long `delegate log --follow` waits for a round that has not begun, and
// how often it looks.
const (
	followGrace = 3 * time.Second
	followPoll  = 50 * time.Millisecond
)

// The commands that look at delegations: a round (start and send), status,
// log and cancel. init and open have a file of their own.

// round runs one round for a command: it streams the lines as they come and
// ends with the result. A command that goes away before the end cancels the
// round, unless the round was asked to keep running.
func (e *Entry) round(ctx context.Context, req EntryRequest, out replyWriter, buf *lineBuffer) {
	role := req.Role
	if req.Command == CmdStart {
		role = RoleImplementer
	}
	tk, err := e.opt.Rounds.Submit(Request{
		DelegationID:                req.DelegationID,
		Role:                        role,
		Message:                     req.Message,
		Fresh:                       req.Fresh,
		Explore:                     req.Explore,
		Readback:                    req.Readback,
		KeepRunning:                 req.KeepRunning || req.Detach,
		TimeoutMinutes:              req.TimeoutMinutes,
		RequestID:                   req.RequestID,
		CommanderHost:               req.CommanderHost,
		CommanderModel:              req.CommanderModel,
		CommanderModelAlias:         req.CommanderModelAlias,
		CommanderModelAliasVariable: req.CommanderModelAliasVariable,
		// The session of the commander that asked for the round: the spans
		// report reads its transcript (ADR 0011).
		CommanderSession: req.SessionID,
	})
	if err != nil {
		// A brief the check refused is the caller's mistake, like a missing
		// flag: it ends the command with the usage exit code (ADR 0007).
		var brief *BriefError
		if errors.As(err, &brief) {
			_ = out.errorReply(ErrCodeBadRequest, brief.Error())
			return
		}
		// So is a round asked for while the last one waits for the usage
		// budget (ADR 0008).
		var paused *QuotaPausedError
		if errors.As(err, &paused) {
			_ = out.errorReply(ErrCodeBadRequest, paused.Error())
			return
		}
		// Nothing was started. The answer has the shape of a result, so the
		// command line need not tell the two apart.
		_ = out.result(refusedResult(req.DelegationID, role, err))
		return
	}
	if req.Detach {
		// Handed over: the answer is the acceptance, the round goes on with
		// nobody following it, and wait picks it up.
		buf.close()
		_ = out.result(e.acceptance(req.Command, req.DelegationID, req.RequestID, tk, nil))
		return
	}
	e.follow(tk, tk.Paused(), out, buf, func() { e.leaving(req, tk, callerWordsOf(ctx)) })
}

// acceptance is the answer to a round handed over without being followed:
// the run it got and whether it is running or still queued.
func (e *Entry) acceptance(command, id, requestID string, tk RoundTicket, src *Source) RemoteAcceptance {
	status := StatusQueued
	if e.opt.Rounds.Running(id) == tk.Number() {
		status = StatusRunning
	}
	acc := RemoteAcceptance{
		Command: command, DelegationID: id, Run: tk.Number(),
		Role: tk.Role(), Status: status, RequestID: requestID, Source: src,
		LockedBriefWarnings: tk.LockedBriefWarnings(),
	}
	if d, err := e.opt.Records.Load(id); err == nil {
		acc.LockedMergedWarning = postmergeLockedMarkOf(d, e.opt.Records).Warning
	}
	return acc
}

// follow streams the lines of a round and ends with its result, or with
// what it came to when it pauses for the usage budget. gone is what is done
// when the caller goes away first.
func (e *Entry) follow(tk RoundTicket, paused <-chan struct{}, out replyWriter, buf *lineBuffer, gone func()) {
	lines, release := tk.Watch()
	defer release()
	e.spawn(func() { e.pump(lines, paused, buf) })
	for {
		line, ok := buf.next()
		if !ok {
			break
		}
		if out.event(line) != nil {
			gone()
			return
		}
	}
	if buf.aborted() {
		gone()
		return
	}
	var res Result
	select {
	case <-tk.Done():
		res = tk.Result()
	default:
		select {
		case <-tk.Done():
			res = tk.Result()
		case <-paused:
			res = tk.PausedResult()
		case <-e.stoppedCh:
			gone()
			return
		}
	}
	if out.result(res) != nil {
		gone()
		return
	}
	e.opt.Logf("委托 %s 第 %d 轮（%s）%s", res.DelegationID, res.Run, RoleName(res.Role), StatusName(res.Status))
}

// wait follows the delegation's current round, as start and send do, until
// it ends or next pauses. It never stops the round; with none under way it
// answers the result of the latest one (ADR 0008).
func (e *Entry) wait(req EntryRequest, out replyWriter, buf *lineBuffer) {
	tk := e.opt.Rounds.Current(req.DelegationID)
	if tk == nil {
		buf.close()
		res, err := e.opt.Rounds.LastResult(req.DelegationID)
		if err != nil {
			_ = out.result(refusedResult(req.DelegationID, "", err))
			return
		}
		_ = out.result(res)
		return
	}
	e.follow(tk, tk.NextPause(), out, buf, func() {})
}

// pump moves the lines of a stream into the buffer until the stream ends or
// the entry stops. The stream drops a line for a watcher that does not keep
// up; a round must never wait for a terminal, so everything the stream gives
// is moved at once. Stopping with the entry is what lets Stop return while a
// round is still running: the round goes on, only nobody is shown its lines.
func (e *Entry) pump(lines <-chan Event, paused <-chan struct{}, buf *lineBuffer) {
	defer buf.close()
	for {
		select {
		case <-e.stoppedCh:
			return
		case <-paused:
			// The round waits for the usage budget: its lines so far are
			// handed on, and the stream ends here for this command.
			for {
				select {
				case ev, ok := <-lines:
					if !ok {
						return
					}
					if ev.Line != "" {
						buf.add(ev.Line)
					}
				default:
					return
				}
			}
		case ev, ok := <-lines:
			if !ok {
				return
			}
			if ev.Line != "" {
				buf.add(ev.Line)
			}
		}
	}
}

// refusedResult is the answer to a round that was never submitted: the shape
// of a result, the reason of the refusal, and nothing that ran.
func refusedResult(delegationID, role string, err error) Result {
	res := Result{
		DelegationID:   delegationID,
		Role:           role,
		Status:         StatusRefused,
		FilesChanged:   []string{},
		CommandsDenied: []DeniedCommand{},
		Problems:       []Problem{},
		Reason:         err.Error(),
	}
	var held *GateError
	if errors.As(err, &held) {
		res.Status = StatusNeedsHuman
		gate := held.Gate
		res.Gate = &gate
	}
	return res
}

// StatusResult is the answer of `delegate status --id`: the snapshot of the
// delegation, behind the fields every answer of the entry carries.
type StatusResult struct {
	ProjectLine string `json:"projectLine,omitempty"`

	Command string `json:"command"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Snapshot
}

func (e *Entry) status(ctx context.Context, req EntryRequest, out replyWriter) {
	if req.DelegationID == "" {
		_ = out.result(e.readiness(ctx, req))
		return
	}
	snap, err := e.opt.Rounds.Snapshot(req.DelegationID)
	if err != nil {
		_ = out.result(StatusResult{Command: CmdStatus, Status: StatusFailed, Reason: err.Error(), Snapshot: Snapshot{DelegationID: req.DelegationID}})
		return
	}
	res := StatusResult{Command: CmdStatus, Status: "ok", Snapshot: snap}
	res.ChangeOverlaps = changeOverlapsForDelegation(e.opt.Records, req.DelegationID)
	_, _ = e.projectConfig(ctx, req, &res.ProjectLine)
	_ = out.result(res)
}

// LogResult is the answer of `delegate log`: the round's status and full
// answer, the files it changed, what it was denied, and where its record is.
// The event lines came before it on the same connection.
type LogResult struct {
	Command              string          `json:"command"`
	DelegationID         string          `json:"delegationId"`
	Run                  int             `json:"run"`
	Role                 string          `json:"role"`
	Status               string          `json:"status"`
	Events               int             `json:"events"`
	Followed             bool            `json:"followed"`
	Summary              *RunSummary     `json:"summary,omitempty"`
	FinalMessage         string          `json:"finalMessage"`
	FilesChanged         []string        `json:"filesChanged"`
	FilesChangedAbsolute []string        `json:"filesChangedAbsolute"`
	CommandsDenied       []DeniedCommand `json:"commandsDenied"`
	TestsTouched         []TestTouch     `json:"testsTouched,omitempty"`
	LockedTouched        []LockedTouch   `json:"lockedTouched,omitempty"`
	Details              *ResultDetails  `json:"details,omitempty"`
	Verdict              *string         `json:"verdict"`
	Criteria             []Criterion     `json:"criteria,omitempty"`
	VerdictNote          string          `json:"verdictNote,omitempty"`
	Engine               string          `json:"engine,omitempty"`
	IdentitySource       string          `json:"identitySource,omitempty"`
	RecordDir            string          `json:"recordDir"`
	Record               string          `json:"record"`
	Reason               string          `json:"reason,omitempty"`
}

// log prints what a round showed, then its result. Without --follow the lines
// are the ones the record keeps. With --follow, while the round runs, the
// lines are the round's live ones and the answer waits for the end.
func (e *Entry) log(req EntryRequest, out replyWriter, buf *lineBuffer) {
	res := LogResult{
		Command:              CmdLog,
		DelegationID:         req.DelegationID,
		FilesChanged:         []string{},
		FilesChangedAbsolute: []string{},
		CommandsDenied:       []DeniedCommand{},
	}
	number := req.Run
	if number == 0 {
		if running := e.opt.Rounds.Running(req.DelegationID); running > 0 {
			number = running
		}
	}
	if number == 0 {
		runs, err := e.opt.Records.Runs(req.DelegationID)
		if err != nil {
			res.Status, res.Reason = StatusFailed, err.Error()
			_ = out.result(res)
			return
		}
		for _, run := range runs {
			if run.Number > number {
				number = run.Number
			}
		}
	}
	if number == 0 && req.Follow {
		// A command that follows a round it has only just asked for can be
		// here first: the round is given a moment to begin.
		number = e.awaitRound(req.DelegationID, buf)
	}
	if number == 0 {
		// No round was ever recorded: say whether the delegation exists.
		res.Status = StatusFailed
		if _, err := e.opt.Records.Load(req.DelegationID); err != nil {
			res.Reason = err.Error()
		} else {
			res.Reason = "这个委托还没有跑过任何一轮"
		}
		_ = out.result(res)
		return
	}

	summary, err := e.runSummary(req.DelegationID)
	if err != nil {
		res.Status, res.Reason = StatusFailed, err.Error()
		_ = out.result(res)
		return
	}
	res.Summary = &summary
	if req.Run == 0 {
		res.Events++
		if out.event(summaryLine(summary)) != nil {
			return
		}
	}

	var lines <-chan Event
	var release func()
	if req.Follow {
		if ch, rel, running, ok := e.opt.Rounds.Follow(req.DelegationID); ok && (req.Run == 0 || req.Run == running) {
			lines, release, number = ch, rel, running
		}
	}
	if lines != nil {
		res.Followed = true
		e.spawn(func() { e.pump(lines, nil, buf) })
	} else {
		events, err := e.opt.Records.ReadEvents(req.DelegationID, number)
		if err != nil {
			res.Status, res.Reason = StatusFailed, err.Error()
			_ = out.result(res)
			return
		}
		for _, ev := range events {
			if ev.Line == "" {
				continue
			}
			res.Events++
			if out.event(ev.Line) != nil {
				return
			}
		}
	}
	if lines != nil {
		for {
			line, ok := buf.next()
			if !ok {
				break
			}
			res.Events++
			if out.event(line) != nil {
				release()
				return
			}
		}
		// A watcher is not a caller of the round: when the command or the
		// bridge goes away, the round simply runs on.
		if buf.aborted() {
			release()
			return
		}
	}
	e.logResult(&res, number)
	for _, line := range evidencePresentationLines(res.LockedTouched, res.TestsTouched, res.Details) {
		res.Events++
		if out.event(line) != nil {
			return
		}
	}
	_ = out.result(res)
}

// awaitRound waits a moment for a round of the delegation to begin and answers
// its number; 0 when none began, the command went away, or the bridge stops.
func (e *Entry) awaitRound(delegationID string, buf *lineBuffer) int {
	deadline := time.Now().Add(followGrace)
	for time.Now().Before(deadline) {
		select {
		case <-e.stoppedCh:
			return 0
		default:
		}
		if buf.aborted() {
			return 0
		}
		if running := e.opt.Rounds.Running(delegationID); running > 0 {
			return running
		}
		time.Sleep(followPoll)
	}
	return 0
}

// logResult fills res from the record of round number.
func (e *Entry) logResult(res *LogResult, number int) {
	run, err := e.opt.Records.LoadRun(res.DelegationID, number)
	if err != nil {
		res.Status, res.Reason = StatusFailed, err.Error()
		return
	}
	run = Hidden(e.opt.Records, run)
	res.Run, res.Role, res.Status, res.Reason = run.Number, run.Role, run.Status, run.Reason
	res.FinalMessage, _ = e.opt.Records.ReadFinal(res.DelegationID, number)
	res.FilesChanged = orEmptyList(run.FilesChanged)
	res.FilesChangedAbsolute = orEmptyList(run.FilesChangedAbsolute)
	res.CommandsDenied = orEmptyDenied(run.CommandsDenied)
	res.TestsTouched = run.TestsTouched
	res.LockedTouched = run.LockedTouched
	res.Details = run.Details
	res.Verdict, res.Criteria, res.VerdictNote = run.Verdict, run.Criteria, run.VerdictNote
	res.Engine, res.IdentitySource = run.Engine, run.IdentitySource
	res.RecordDir = e.opt.Records.Dir(res.DelegationID)
	res.Record = e.opt.Records.RunPath(res.DelegationID, number, run.Role)
}

// CancelResult is the answer of `delegate cancel`: the rounds it stopped.
type CancelResult struct {
	Command      string `json:"command"`
	DelegationID string `json:"delegationId"`
	Status       string `json:"status"`
	Cancelled    []int  `json:"cancelled"`
	Reason       string `json:"reason,omitempty"`
}

func (e *Entry) cancel(req EntryRequest, out replyWriter) {
	res := CancelResult{Command: CmdCancel, DelegationID: req.DelegationID, Status: "ok", Cancelled: []int{}}
	if _, err := e.opt.Records.Load(req.DelegationID); err != nil {
		res.Status, res.Reason = StatusFailed, err.Error()
	} else if numbers := e.opt.Rounds.Cancel(req.DelegationID); len(numbers) > 0 {
		res.Cancelled = numbers
	}
	_ = out.result(res)
}

// unlock releases the rework gate because the person said, in the
// conversation, to go on; their words are kept with the unlock.
func (e *Entry) unlock(req EntryRequest, out replyWriter) {
	u, ok := e.opt.Rounds.(Unlocker)
	if !ok {
		_ = out.errorReply(ErrCodeUnsupported, "这个 bridge 没有返工闸门")
		return
	}
	res := UnlockResult{Command: CmdUnlock, DelegationID: req.DelegationID, Status: "ok"}
	gate, err := u.Unlock(req.DelegationID, req.Reason, UnlockOriginConversation)
	if err != nil {
		res.Status, res.Reason = StatusFailed, err.Error()
	}
	if err == nil || errors.Is(err, ErrNotBlocked) {
		res.Gate = &gate
	}
	_ = out.result(res)
	e.opt.Logf("委托 %s 收到对话里的解锁（%s）", req.DelegationID, res.Status)
}

// maxLockReleaseUserSaidRunes bounds the user's words kept with a release.
const maxLockReleaseUserSaidRunes = 500

func validLockReleaseDecisionID(id string) bool {
	if id == "" {
		return false
	}
	for _, c := range []byte(id) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// parseLockReleaseDecisions reads --decision: comma-separated ids, trimmed
// and deduplicated in the order they first appear.
func parseLockReleaseDecisions(text string) ([]string, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("lock-release 必须带定案编号：--decision D1[,D2]")
	}
	seen := map[string]bool{}
	var ids []string
	for _, piece := range strings.Split(text, ",") {
		id := strings.TrimSpace(piece)
		if !validLockReleaseDecisionID(id) {
			return nil, fmt.Errorf("定案编号「%s」只能含字母、数字、下划线和连字符", id)
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func lockReleaseUserSaid(text string) (string, error) {
	userSaid := strings.TrimSpace(text)
	if userSaid == "" {
		return "", errors.New("lock-release 必须带用户原话：--user-said \"<用户原话>\"")
	}
	if utf8.RuneCountInString(userSaid) > maxLockReleaseUserSaidRunes {
		return "", fmt.Errorf("用户原话超过 %d 字", maxLockReleaseUserSaidRunes)
	}
	return userSaid, nil
}

// lockReleaseProblem is the command-line shape check of lock-release; empty
// means well-formed.
func lockReleaseProblem(decision, userSaid string) string {
	if _, err := parseLockReleaseDecisions(decision); err != nil {
		return err.Error()
	}
	if _, err := lockReleaseUserSaid(userSaid); err != nil {
		return err.Error()
	}
	return ""
}

// lockReleaseRegistry reads every source checkout's registry and collects the
// ids a release may name: active entries only, across every repository of the
// delegation. Any registry that cannot be read or parsed is a problem: without
// it the command cannot prove what it is releasing.
func lockReleaseRegistry(d Delegation) (available map[string]bool, problems []string) {
	available = map[string]bool{}
	for _, repo := range lockedReposOf(d) {
		readLockedRepo(&repo)
		if repo.readErr != nil {
			problems = append(problems, repo.readErr.Error())
			continue
		}
		if repo.loadErr != nil {
			problems = append(problems, repo.loadErr.Error())
			continue
		}
		if repo.reg == nil {
			problems = append(problems, fmt.Sprintf("登记表读不到：%s", repo.registry))
			continue
		}
		for _, decision := range repo.reg.Decisions {
			if !decision.Retired && decision.ID != "" {
				available[decision.ID] = true
			}
		}
	}
	return available, problems
}

func sortedLockReleaseIDs(ids map[string]bool) []string {
	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// LockReleaseResult is the answer of `delegate lock-release`: the decision ids
// the delegation record now carries a release for.
type LockReleaseResult struct {
	Command      string   `json:"command"`
	DelegationID string   `json:"delegationId"`
	Status       string   `json:"status"`
	Released     []string `json:"released"`
	Reason       string   `json:"reason,omitempty"`
}

// lockRelease records the person's approval to change locked decisions for
// this delegation alone. The registry entries themselves stay untouched.
func (e *Entry) lockRelease(req EntryRequest, out replyWriter) {
	res := LockReleaseResult{Command: CmdLockRelease, DelegationID: req.DelegationID, Status: "ok", Released: []string{}}
	ids, err := parseLockReleaseDecisions(req.Decision)
	if err == nil {
		req.Reason, err = lockReleaseUserSaid(req.Reason)
	}
	if err != nil {
		res.Status, res.Reason = StatusFailed, err.Error()
		_ = out.result(res)
		return
	}
	d, err := e.opt.Records.Load(req.DelegationID)
	if err != nil {
		res.Status, res.Reason = StatusFailed, err.Error()
		_ = out.result(res)
		return
	}
	available, problems := lockReleaseRegistry(d)
	switch {
	case len(problems) > 0:
		res.Status, res.Reason = StatusFailed, strings.Join(problems, "；")
	default:
		var missing []string
		for _, id := range ids {
			if !available[id] {
				missing = append(missing, id)
			}
		}
		if len(missing) > 0 {
			current := sortedLockReleaseIDs(available)
			if len(current) == 0 {
				current = []string{"（无）"}
			}
			res.Status, res.Reason = StatusFailed, fmt.Sprintf("定案编号不在有效登记表里：%s；当前可解除：%s", strings.Join(missing, "、"), strings.Join(current, "、"))
		}
	}
	if res.Reason == "" {
		now := time.Now()
		for _, id := range ids {
			release := LockRelease{ID: id, UserSaid: req.Reason, At: now}
			replaced := false
			for i := range d.LockReleases {
				if d.LockReleases[i].ID == id {
					d.LockReleases[i] = release
					replaced = true
					break
				}
			}
			if !replaced {
				d.LockReleases = append(d.LockReleases, release)
			}
		}
		if err := e.opt.Records.Save(d); err != nil {
			res.Status, res.Reason = StatusFailed, "委托记录写不下来："+err.Error()
		} else {
			res.Released = ids
		}
	}
	_ = out.result(res)
	e.opt.Logf("委托 %s 解除定案（%s）", req.DelegationID, res.Status)
}

// RegroupResult is the answer of `delegate regroup`: the group the record
// keeps now; empty when it was cleared.
type RegroupResult struct {
	Command      string `json:"command"`
	DelegationID string `json:"delegationId"`
	Status       string `json:"status"`
	Group        string `json:"group,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

// regroup changes the one metadata field of a delegation that says what it
// belongs to. Everything else of the record is rewritten as it was read.
func (e *Entry) regroup(req EntryRequest, out replyWriter) {
	res := RegroupResult{Command: CmdRegroup, DelegationID: req.DelegationID, Status: "ok"}
	d, err := e.opt.Records.Load(req.DelegationID)
	if err != nil {
		res.Status, res.Reason = StatusFailed, err.Error()
		_ = out.result(res)
		return
	}
	d.Group = NormalizeGroup(req.Group)
	if err := e.opt.Records.Save(d); err != nil {
		res.Status, res.Reason = StatusFailed, "委托记录写不下来："+err.Error()
	} else {
		res.Group = d.Group
	}
	_ = out.result(res)
	e.opt.Logf("委托 %s 改归属（%s）", req.DelegationID, res.Status)
}
