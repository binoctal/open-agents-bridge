package delegation

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
	"github.com/binoctal/open-agents-bridge/internal/delegation/policy"
	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
	"github.com/binoctal/open-agents-bridge/internal/protocol"
	"github.com/binoctal/open-agents-bridge/internal/quota"
	"github.com/binoctal/open-agents-bridge/internal/session"
)

// Time limits of a round. Variables so a test can shorten them.
var (
	// StartTimeout is how long a session may take to be ready.
	StartTimeout = 60 * time.Second
	// CancelGrace is how long a session gets to stop after it was asked to
	// before it is closed.
	CancelGrace = 10 * time.Second
	// StopWait is how long a stopping bridge waits for the running round to
	// write its record.
	StopWait = 15 * time.Second
	// timeoutUnit is what one configured minute of the time limit lasts. A
	// test shortens it; the settings only take whole minutes of five or more.
	timeoutUnit = time.Minute
	// hostLoginMargin is what a host login's access token must last beyond
	// the round's limit: the first-use check and the round's own close.
	hostLoginMargin = 5 * time.Minute
)

const (
	// pumpInterval is how often a round looks again when nothing wakes it.
	pumpInterval           = 50 * time.Millisecond
	deadlineNoticeMinutes  = 5
	timeoutActivityMinutes = 5
	timeoutGraceMinutes    = 10
	maxTimeoutGraces       = 2
	// probePrompt is what the first-use check sends.
	probePrompt = "只回复 OK"
	// stderrKept is how many of the engine's last stderr lines a failure
	// quotes.
	stderrKept = 5
	// stderrLineChars bounds one quoted stderr line.
	stderrLineChars = 200
	// agentLogsDir is where the engine writes its own logs, under the role's
	// private config directory.
	agentLogsDir = "agent-logs"
	// hooksDirName is the directory of a delegation's git hooks.
	hooksDirName = "hooks"
)

// abort ends the round's flow where it stands. A round is one sequence of
// steps, each of which can refuse; the step that cannot go on raises this,
// and the one place that catches it writes the record.
type abort struct{ status, reason string }

// outcome is why a wait for a session ended.
type outcome uint8

const (
	// outcomeDone: the wait's own condition was met.
	outcomeDone outcome = iota
	// outcomeLimit: the time the wait was given passed.
	outcomeLimit
	// outcomeHalted: the round is being stopped or ran out of time.
	outcomeHalted
)

// failure is what ended a session's turn other than a normal end.
type failure struct{ status, reason string }

// liveSession is a session the round has taken. The round's goroutine alone
// reads and writes it.
type liveSession struct {
	sess *session.Session
	id   string
	// probe is true for the one-off session of the first-use check.
	probe bool
	// exposed is true once the engine said the session is ready.
	exposed bool
	// busy is true from the moment a prompt was sent until the turn ended.
	busy bool
	// said is when the round last handled something the session reported, and
	// when it sent the prompt. It is what the round measures silence from
	// when the engine keeps no time of its own.
	said  time.Time
	spoke bool
	// over is true once the engine said the turn ended.
	over bool
	// stopReason is how the engine said the turn ended.
	stopReason string
	// fail is set when the session reported something that ends the round.
	fail *failure
	// kept is true when the session is left open for a later round.
	kept bool
	// quota is set when the engine said its usage budget ran out.
	quota *quota.Hit
}

// failWith records why the session's round failed and reports whether it did.
// The first failure is the one that counts: it names the cause. What the
// engine reports afterwards — its process leaving, another error, often in
// the same batch of messages — is the consequence, and would turn a stall
// (whose session is dropped) or a precise reason into a vaguer failure.
func (ls *liveSession) failWith(status, reason string) bool {
	if ls.fail != nil {
		return false
	}
	ls.fail = &failure{status, reason}
	return true
}

// stallGrace is how much longer than the engine's longest idle budget the
// round waits before it judges a turn stalled by itself: the watchdog looks
// only every protocol.TurnWatchdogInterval, and it must always look first.
const stallGrace = time.Minute

// stallAfter is how long a busy session may stay silent before the round
// judges it stalled without the engine saying so. A test shortens it.
var stallAfter = func() time.Duration { return protocol.TurnIdleLimit(true) + stallGrace }

// lastHeard is when the engine last heard from its agent or talked to it. A
// frame the round never sees — an update of a kind it does not know — counts
// for the engine and keeps the turn alive; only an engine that keeps no such
// time is measured by what the round handled.
func (ls *liveSession) lastHeard() time.Time {
	if heard, ok := ls.sess.Protocol.LastActivity(); ok {
		return heard
	}
	return ls.said
}

// stalled is the round's own judge of a turn that stopped, behind the
// engine's. The engine's watchdog is the one that knows a stall and reports
// it; the round waits a minute longer than the longest budget that watchdog
// gives a turn, and ends the round itself only when the engine then still
// said nothing — a watchdog that is missing, or that lost track of the turn.
// Without this a round with no time limit could hang forever.
func (r *runner) stalled(ls *liveSession) bool {
	if !ls.busy || r.aborting || time.Since(ls.lastHeard()) <= stallAfter() {
		return false
	}
	return ls.failWith(StatusStalled, "模型这一轮卡死了，这个会话不再使用（"+minutesSeconds(stallAfter())+"内引擎线路上没有任何动静，引擎自己没有报卡死）")
}

// runner runs one round from its first step to its record. Everything in it
// belongs to the round's goroutine; the job is what other goroutines see.
type runner struct {
	m   *Manager
	j   *job
	req Request
	n   int
	// dir is the delegation's record directory; hooks holds this round's
	// git hooks.
	dir   string
	hooks string
	ctx   context.Context

	stream        *eventStream
	started       time.Time
	deadline      time.Time
	headed        bool
	deadlineNoted bool
	graceCount    int
	graceFor      time.Duration

	d    Delegation
	cfg  *Config
	row  RoleConfig
	prof Profile
	eng  engine.Engine
	// source is the local config source of the role ("project", "global"),
	// empty when it runs as a cloud profile (ADR 0005); snapshot is what the
	// global source read this round.
	source   string
	snapshot []byte
	// hostLogin: the global source of the role carries this machine's own
	// login (ADR 0004); prof then holds its access token, and the session
	// starts with the managed-provider switch so the project's files cannot
	// move it to another platform.
	hostLogin bool
	// preset is the permission preset of the role: what the role may do is
	// decided by the local policy from it.
	preset string
	// mode is the engine's permission mode the sessions of the round run in.
	mode  string
	limit time.Duration
	// key is the hash of the role's configuration. It decides whether the
	// first-use check was done and which session may be continued.
	key string

	opened []*liveSession
	task   *liveSession
	// guarded is when the engine's own settings were looked at last.
	guarded time.Time
	// base is the usage the continued session had before this round.
	base   Usage
	reused bool

	sent      bool
	answer    answerLog
	block     strings.Builder
	blockLen  int
	final     string
	denied    []DeniedCommand
	usage     Usage
	seenUsage bool
	authKind  *string
	modelNow  string
	stderr    []string

	events   int
	eventCut bool
	// aborting is true once the round is being stopped: what the session
	// still reports no longer gives the round a status of its own.
	aborting bool
	// before is the fingerprint of the workspace when an explore round took
	// its session; "" for any other round, or before it got that far.
	before string
	// verify is the verify command's run after the round, nil when none ran.
	verify *VerifyResult
	// lockedRepos is the round-start state of every locked-decisions
	// registry; the remaining locked fields are the round-end evidence.
	lockedRepos           []lockedRepoState
	lockedTouched         []LockedTouch
	lockedRegistryDetails []string
	lockedGuardDetails    []string
	lockedTouchDetails    []string
	// loops counts the task session's tool calls for loop signals.
	loops *loopTracker
	// cardChanged: what of the card changed since the last round (recordCard).
	cardChanged []string
	modelChange *ModelChange

	// hits counts the round's runs into the usage budget since the model
	// last did something (progressed); pauses are its waits for the budget
	// and pausedFor their length (ADR 0008).
	hits       int
	progressed bool
	pauses     []QuotaPause
	pausedFor  time.Duration
	// stopNoted: the round already said that the bridge is stopping.
	stopNoted bool
	// peerWaited is how long the round waited for another round's budget
	// pause, verifyWaited for the project's verify slot; readError is why
	// reading the engine's output failed; droppedBase is how many over-cap
	// lines the task session had dropped before this round (problems.go).
	peerWaited   time.Duration
	verifyWaited time.Duration
	readError    string
	droppedBase  int64
}

func newRunner(m *Manager, j *job) *runner {
	return &runner{m: m, j: j, req: j.req, n: j.number}
}

// round is the whole life of one round. Whatever step refuses, the record is
// written once, here.
func (r *runner) round() {
	r.started = time.Now()
	var cancel context.CancelFunc
	r.ctx, cancel = r.context()
	defer cancel()

	status, reason := StatusCompleted, ""
	func() {
		defer func() {
			if v := recover(); v != nil {
				a, ok := v.(abort)
				if !ok {
					panic(v)
				}
				status, reason = a.status, a.reason
			}
		}()
		r.prepare()
	}()
	status, reason = r.checkExplore(status, reason)
	r.end(status, reason)
}

// context is cancelled when the bridge stops or the round is asked to stop,
// so that a request to the cloud or to a platform ends at once.
func (r *runner) context() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-ctx.Done():
		case <-r.m.stopped:
			cancel()
		case <-r.j.cancel:
			cancel()
		}
	}()
	return ctx, cancel
}

func (r *runner) raise(status, reason string) { panic(abort{status, reason}) }

// stopping raises when the bridge or the caller is stopping the round. It
// gives the round the status that belongs to that, whatever else went wrong
// on the way.
func (r *runner) stopping() {
	select {
	case <-r.m.stopped:
		r.noteStop()
		r.raise(StatusInterrupted, reasonInterrupted)
	default:
	}
	select {
	case <-r.j.cancel:
		r.raise(StatusCancelled, r.j.whyCancel())
	default:
	}
}

// halted tells whether the round must not go on waiting. It is not a pure
// predicate: when the deadline has passed it tries grace first, which can move
// r.deadline, count the grace, and note it in the event stream before false is
// returned. Callers must not probe it speculatively; every call at the deadline
// is the decision itself.
func (r *runner) halted() bool {
	select {
	case <-r.m.stopped:
		return true
	default:
	}
	select {
	case <-r.j.cancel:
		return true
	default:
	}
	now := time.Now()
	if r.deadline.IsZero() || now.Before(r.deadline) {
		return false
	}
	return !r.grace()
}

// grace gives an active implementer round one more slice of time. Only the
// implementer is given it: review and acceptance judge what is already there
// and keep their original budget, while the implementer may be in the middle
// of work whose files stay useful. "Active" means the agent has produced
// output after the prompt and the session still had protocol activity within
// the activity window before the deadline: the first half keeps a prompt-only
// turn or a mere echo from looking alive, the second stops a turn that
// finished speaking long ago from being kept open. File edits count through
// their tool-call messages, so no workspace fingerprint is needed. The
// extension is applied here so the decision and its evidence — count,
// duration, deadline, and event note — cannot drift apart.
func (r *runner) grace() bool {
	if r.req.Role != RoleImplementer || r.graceCount >= maxTimeoutGraces || r.task == nil || !r.task.spoke ||
		r.deadline.Sub(r.task.said) > time.Duration(timeoutActivityMinutes)*timeoutUnit {
		return false
	}
	extra := time.Duration(timeoutGraceMinutes) * timeoutUnit
	r.graceCount++
	r.graceFor += extra
	r.deadline = r.deadline.Add(extra)
	if r.stream != nil {
		r.stream.Note(fmt.Sprintf("执行者最近仍有输出，宽限 10 分钟（第 %d 次/共 %d 次）；已改动的文件会保留", r.graceCount, maxTimeoutGraces))
	}
	return true
}

// noteDeadlineSoon warns once while there is still time to finish. The notice
// is deliberately only a notice: the round keeps control of stopping at the
// deadline, and rounds whose whole budget is not longer than the warning
// window are spared a warning that would arrive at once.
func (r *runner) noteDeadlineSoon() {
	if r.deadlineNoted || r.deadline.IsZero() || r.limit <= time.Duration(deadlineNoticeMinutes)*timeoutUnit {
		return
	}
	left := time.Until(r.deadline)
	if left <= 0 || left > time.Duration(deadlineNoticeMinutes)*timeoutUnit {
		return
	}
	r.deadlineNoted = true
	r.stream.Note("还剩 5 分钟到时限，请尽快收尾；已改动的文件会保留")
}

// halt ends a wait the round's own limits cut short. It raises with the
// status that applies; when nothing applies any more — the turn ended in the
// same moment — it returns.
func (r *runner) halt() {
	select {
	case <-r.m.stopped:
		// A stopping bridge closes its sessions; the round is not kept
		// waiting for one to end nicely.
		r.noteStop()
		r.raise(StatusInterrupted, reasonInterrupted)
	default:
	}
	select {
	case <-r.j.cancel:
		r.stopTurn(r.j.whyCancel())
		r.raise(StatusCancelled, r.j.whyCancel())
	default:
	}
	if !r.deadline.IsZero() && !time.Now().Before(r.deadline) {
		r.stopTurn("round time limit")
		r.raise(StatusTimedOut, timeoutReasonWithGrace(r.limit, r.graceCount))
	}
}

// stopTurn asks the task session to end its turn and gives it its grace.
func (r *runner) stopTurn(reason string) {
	ls := r.task
	if ls == nil || ls.sess == nil || !ls.exposed || ls.over || ls.fail != nil {
		return
	}
	r.aborting = true
	_ = ls.sess.Protocol.SendMessage(protocol.Message{Type: protocol.MessageTypeCancel, Content: reason})
	r.pump(ls, func() bool { return ls.over || ls.fail != nil }, CancelGrace)
}

func timeoutReason(limit time.Duration) string {
	return "到了 " + minutesSeconds(limit) + " 的时限，这一轮被停下；已经改动的文件留在工作区"
}

// timeoutReasonWithGrace keeps the original limit in the main sentence and
// adds the graces afterwards: the record's LimitMs stays comparable across
// rounds, while the caller still sees that extra time was already given.
func timeoutReasonWithGrace(limit time.Duration, graces int) string {
	reason := timeoutReason(limit)
	if graces > 0 {
		reason += fmt.Sprintf("；已宽限 %d 次", graces)
	}
	return reason
}

// prepare is the ordered way from the config to the answer. Every step that
// does not pass refuses the round: a session that was not built is not
// built, one that was is closed when the round ends, and the task is never
// sent.
func (r *runner) prepare() {
	r.stream = newEventStream(r.req.Role, "", r.started, r.sink)
	d, err := r.m.opt.Store.Load(r.req.DelegationID)
	if err != nil {
		r.raise(StatusFailed, "读不到委托记录："+err.Error())
	}
	r.d = d
	r.prepareLocked()
	r.stream.workspace = d.Workspace
	r.loops = newLoopTracker(r.req.Explore, r.req.Explore || r.req.Readback, d.Workspace)
	r.hooks = filepath.Join(r.m.opt.Store.Dir(d.ID), hooksDirName)
	if r.req.resume != nil {
		r.waitRestart(*r.req.resume)
	}
	if err := r.m.opt.Store.SaveRun(r.openRow()); err != nil {
		r.raise(StatusFailed, "写不了这一轮的记录："+err.Error())
	}
	if r.m.opt.OnRoundStart != nil {
		// Off this goroutine: a slow cloud never holds up the round.
		go r.m.opt.OnRoundStart(r.d.ID)
	}

	// 1. The config of this very moment, never a cached one.
	r.loadConfig()

	// 1b. A budget another round on the same identity ran into is waited
	// out before anything starts (ADR 0012).
	r.waitPeers()

	// 2. On the executor's platform, only a main session known to use
	// another model may start the round.
	if refusal := CheckCommander(r.eng, r.req.CommanderHost, r.req.CommanderModel, r.req.CommanderModelAlias, r.req.CommanderModelAliasVariable, engineProfile(r.prof), r.row.Model); refusal != "" {
		r.raise(StatusRefused, refusal)
	}

	// 3. Every delegated role must be able to run as its own profile.
	if problems := RoleProblems(Reconcile(r.cfg, r.eng, r.m.opt.ProcessEnv), r.req.Role); len(problems) > 0 {
		r.raise(StatusRefused, DescribeIdentityProblems(problems))
	}

	// 5. The git hooks of this round must be in place before any terminal
	// opens: a hook that cannot be installed stops the round.
	if err := r.m.opt.Hooks.Install(r.hooks, r.gitDirs()); err != nil {
		r.raise(StatusRefused, "装不上 git 钩子，这一轮不开始："+err.Error())
	}

	// 6. The prompt comes from the cloud's template and nowhere else, and
	// the workspace must be there to receive it.
	message := r.req.Message
	switch {
	case r.req.Explore:
		message = ExploreNote + message
	case r.req.Readback:
		message = ReadbackNote + message
	case r.req.Role == RoleImplementer:
		message = ImplementerNote + message + LockedInjection(r.d, r.req.Message)
	case r.req.Role == RoleReviewer:
		message += LockedEvidence(r.latestLockedTouched())
	case r.req.Role == RoleAcceptor:
		// The evidence of the verify command comes from the bridge, not from
		// the commander's copy of it (ADR 0007).
		message += VerifyEvidence(r.latestVerify())
		message += LockedEvidence(r.latestLockedTouched())
	}
	prompt, err := RenderPrompt(TemplateFor(r.cfg.Settings, r.req.Role), message)
	if err != nil {
		r.raise(StatusRefused, PromptRefusal(templateKind(r.req.Role), err))
	}
	if r.req.resume != nil {
		// The task as it was first sent, on a new session.
		prompt = QuotaRestartNote + r.req.Message
	}
	if err := d.CheckWorkspace(); err != nil {
		r.raise(StatusRefused, "委托工作区不可用："+err.Error())
	}

	// 7. An explore or readback round must leave the workspace as it found
	// it: what it looks like now is what the end of the round is held to.
	if r.readOnly() {
		before, err := d.Fingerprint()
		if err != nil {
			r.raise(StatusRefused, "看不清工作区现在的样子，"+r.readOnlyName()+"不开始："+err.Error())
		}
		r.before = before
	}

	// 8. A session — continued or new — whose model reads back as configured.
	r.take()

	// 9. The first round of a role under a configuration proves the role
	// can answer at all.
	r.firstUse()

	// 10. The task: written down first, so a round that sent it always has a
	// record of what it sent. A resumed round keeps the one it was given.
	if r.req.resume == nil {
		if err := r.m.opt.Store.WritePrompt(d.ID, r.n, r.req.Role, prompt); err != nil {
			r.raise(StatusFailed, "任务内容记不下来，这一轮不开始："+err.Error())
		}
	}
	r.ask(prompt)
}

// openRow is the record of the round while it runs.
func (r *runner) openRow() Run {
	started := r.started
	return Run{
		DelegationID:         r.req.DelegationID,
		Number:               r.n,
		Role:                 r.req.Role,
		Status:               StatusRunning,
		RequestID:            r.req.RequestID,
		Source:               r.req.Source,
		Explore:              r.req.Explore,
		Readback:             r.req.Readback,
		AuthKind:             nil,
		StartedAt:            &started,
		LimitMs:              r.limit.Milliseconds(),
		FilesChanged:         []string{},
		FilesChangedAbsolute: []string{},
		CommandsDenied:       []DeniedCommand{},
		QuotaPauses:          r.pauses,
		PausedMs:             r.pausedFor.Milliseconds(),
	}
}

// loadConfig pulls the config, re-checks it, and settles everything the
// round runs with.
func (r *runner) loadConfig() {
	// Every round reads the local file of the source repository again and
	// overlays it on the cloud card field by field (ADR 0019); a file that
	// exists but cannot be used refuses the round — there is no silent
	// fallback to the cloud card.
	cfg, _, _, err := pullEffectiveConfig(r.ctx, r.m.opt.PullConfig, delegationProject(r.d), sourceRepoRoot(r.d.SourceRepo))
	if err != nil {
		r.stopping()
		r.raise(StatusRefused, "拉不到委托配置："+err.Error())
	}
	// Every round runs on the delegation page's card as it is now (hot
	// reload). What changed since the last round is said in the result and
	// the record keeps the card this round ran with.
	r.recordCard(cfg)
	r.cfg = cfg
	r.m.rememberConfig(cfg)
	// The gate-check hook must never wait on a network, so it reads the
	// cached word on the gate; the effective settings — the local file's
	// override included — are what a round runs with.
	_ = WriteGateEnabled(r.m.opt.Store.ConfigDir(), cfg.Settings.GateOn())
	if problems := RoundProblems(CheckSettings(cfg.Settings, r.m.opt.Engines)); len(problems) > 0 {
		r.raise(StatusRefused, DescribeProblems(problems))
	}
	row, _ := cfg.Settings.Role(r.req.Role)
	r.row, r.eng = row, r.m.opt.Engines[row.Engine]
	if IsLocalSource(row.Identity.Kind) {
		r.loadLocalSource(row.Identity.Kind)
	} else {
		p, ok := cfg.Profile(r.req.Role)
		if !ok {
			r.raise(StatusRefused, "「"+RoleName(r.req.Role)+"」选的身份档案在云端已经不存在，请到网页的「委托」页重新选择")
		}
		r.prof = p
	}

	r.preset = PresetReadonly
	if r.req.Role == RoleImplementer && !r.req.Explore {
		r.preset = cfg.Settings.ImplementerPermission
	}
	mode, ok := r.eng.PresetMode(r.preset)
	if !ok {
		r.raise(StatusRefused, "引擎不认识权限「"+r.preset+"」，这一轮不开始")
	}
	r.mode = mode
	limitMinutes, _ := EffectiveLimit(cfg.Settings, r.req.Role, r.req.TimeoutMinutes)
	r.limit = time.Duration(limitMinutes) * timeoutUnit
	r.deadline = r.started.Add(r.limit + r.pausedFor)
	list := r.m.models.list(r.ctx, r.eng, cfg, r.req.Role, nil, true)
	change, refusal := resolveModel(r.eng, row, list)
	if refusal != "" {
		r.stopping()
		r.raise(StatusRefused, refusal)
	}
	if change != nil {
		// Keep the card snapshot and shared config untouched.
		r.modelChange = change
		r.row.Model = change.To
		effective := *cfg
		effective.Settings.Roles = maps.Clone(cfg.Settings.Roles)
		effective.Settings.Roles[r.req.Role] = r.row
		r.cfg = &effective
	}
	r.key, _ = RoleKey(r.cfg, r.eng, r.req.Role)

	r.j.show(func(v *liveView) { v.limitMs = r.limit.Milliseconds() })
	r.stream.Header(r.req.DelegationID, r.n, r.row.Model, r.limit)
	r.headed = true
}

// recordCard notes what of the card changed since the delegation's last round
// and records the card this round runs with. The record is read again before
// it is written, so a field another command changed meanwhile is kept; a
// record that cannot be written only loses the note for the next round.
func (r *runner) recordCard(cfg *Config) {
	r.cardChanged = CardChanges(r.d.Pinned, cfg)
	if r.d.Pinned != nil && len(r.cardChanged) == 0 && r.d.Pinned.Source == EffectiveConfigSource(cfg) {
		return
	}
	pin := PinCard(cfg, time.Now())
	r.d.Pinned = pin
	if d, err := r.m.opt.Store.Load(r.d.ID); err == nil {
		d.Pinned = pin
		_ = r.m.opt.Store.Save(d)
	}
}

// take settles which session the round runs on: the implementer's session
// of the last round when it is the same delegation under the same
// configuration and nobody asked for a fresh one, else a new session. The
// one session kept on the machine is always claimed here: a round that
// cannot continue it closes it. The session the round keeps reads back the
// configured model; one that does not is closed and never receives a task.
func (r *runner) take() {
	// An explore round runs read-only on a session of its own and leaves the
	// implementer's kept session where it is, for the round after it.
	sid, base := "", Usage{}
	if !r.req.Explore {
		keep := r.req.Role == RoleImplementer && !r.req.Fresh
		var staleID string
		sid, staleID, base = r.m.claim(r.j.lane, r.d.ID, r.key, keep)
		if staleID != "" {
			r.m.closeSession(staleID)
		}
	}
	// Nothing runs while a file of the engine's own could let a session act
	// without asking the policy. The session kept from the round before runs
	// under the same files, so it is closed and not gone on with.
	if problem := EngineSettingsProblem(r.eng, r.d.Workspace, r.eng.ConfigDirFor(r.m.opt.Store.Dir(r.d.ID), r.req.Role)); problem != "" {
		if sid != "" {
			r.m.closeSession(sid)
		}
		r.raise(StatusRefused, problem)
	}
	r.guarded = time.Now()
	if sid != "" {
		sess := r.m.opt.Sessions.Get(sid)
		if sess != nil && sess.Protocol != nil && sess.Protocol.IsConnected() &&
			r.readBackProblem(sess.Protocol.ReportedModel()) == "" {
			ls := &liveSession{sess: sess, id: sid, exposed: true}
			r.m.own(sid, r.j)
			r.opened = append(r.opened, ls)
			r.task, r.base, r.reused = ls, base, true
			r.droppedBase = sess.Protocol.DroppedLines()
			r.modelNow = SessionModel(r.eng, r.row.Model, sess.Protocol.ReportedModel())
			return
		}
		// Gone, or no longer on the configured model: it is closed and
		// the round takes a new one.
		r.m.closeSession(sid)
	}
	r.task = r.open(false)
	r.base, r.reused = Usage{}, false
	r.droppedBase = 0
	r.modelNow = r.readBack(r.task)
}

// open starts a session of the role and waits until the engine says it is
// ready and reports the configured model.
func (r *runner) open(probe bool) *liveSession {
	id := r.sessionID(probe)
	// The round owns the id before the session exists: a session reports
	// while it starts.
	r.m.own(id, r.j)
	spec, err := r.spec(id)
	if err != nil {
		r.m.disown(id)
		r.raise(StatusRefused, "建不了这一个角色的私有目录，这一轮不开始："+err.Error())
	}
	// The model a session runs on is the one its launch environment carries;
	// a session that would start without it never starts.
	if problem := CheckLaunchEnv(r.row.Model, spec.Env); problem != "" {
		r.m.disown(id)
		r.raise(StatusRefused, problem)
	}
	// Preparing the launch took a moment; the engine's settings are looked at
	// once more in the moment the session starts, and watched from here on.
	if problem := EngineSettingsProblem(r.eng, r.d.Workspace, r.eng.ConfigDirFor(r.m.opt.Store.Dir(r.d.ID), r.req.Role)); problem != "" {
		r.m.disown(id)
		r.raise(StatusRefused, problem)
	}
	r.guarded = time.Now()
	sess, err := r.m.opt.Sessions.StartDelegatedSession(spec)
	if err != nil {
		r.m.disown(id)
		r.stopping()
		r.raise(StatusFailed, "会话没起来："+err.Error())
	}
	ls := &liveSession{sess: sess, id: id, probe: probe}
	r.opened = append(r.opened, ls)
	r.ready(ls)
	return ls
}

// loadLocalSource settles a role that reads its platform, credential and
// model from this machine's config (ADR 0005). The global config is read
// afresh every round, as a profile's credential is pulled every round; its
// credentials join the values that never reach a file.
func (r *runner) loadLocalSource(source string) {
	local, ok := r.eng.(engine.LocalSources)
	if !ok {
		r.raise(StatusRefused, "「"+RoleName(r.req.Role)+"」的引擎不支持项目配置/全局配置，请选一个身份档案")
	}
	r.source = source
	if source == IdentityGlobal {
		snapshot, err := local.GlobalSnapshot()
		if err != nil {
			r.raise(StatusRefused, "读不了本机全局配置："+err.Error())
		}
		r.snapshot = snapshot
		var doc struct {
			Env map[string]any `json:"env"`
		}
		if json.Unmarshal(snapshot, &doc) == nil {
			env := map[string]string{}
			for k, v := range doc.Env {
				if s, ok := v.(string); ok {
					env[k] = s
				}
			}
			r.m.rememberLocalEnv(r.eng, env)
		}
	}
	if problem := local.LocalSourceProblem(source, r.d.Workspace, r.snapshot); problem != "" {
		r.raise(StatusRefused, "「"+RoleName(r.req.Role)+"」"+problem)
	}
	if source != IdentityGlobal {
		return
	}
	hl, ok := r.eng.(engine.HostLogin)
	if !ok {
		return
	}
	// The token must outlast the round: nothing refreshes it in between.
	limitMinutes, _ := EffectiveLimit(r.cfg.Settings, r.req.Role, r.req.TimeoutMinutes)
	need := time.Duration(limitMinutes)*timeoutUnit + hostLoginMargin
	vars, problem := hl.HostLoginVars(r.snapshot, need)
	if problem != "" {
		r.raise(StatusRefused, "「"+RoleName(r.req.Role)+"」"+problem)
	}
	if vars != nil {
		r.prof = Profile{ID: "host-login", Name: "本机登录", Env: vars}
		r.hostLogin = true
		r.m.rememberLocalEnv(r.eng, vars)
	}
}

// spec is what the session manager needs to start a session: the engine's
// command, the identity the profile and the model give, and the environment
// the terminals of the session start from.
func (r *runner) spec(id string) (session.DelegatedSessionSpec, error) {
	configDir := r.eng.ConfigDirFor(r.m.opt.Store.Dir(r.d.ID), r.req.Role)
	// The engine would make its config directory open to everyone; what the
	// role says is kept there.
	for _, dir := range []string{configDir, filepath.Join(configDir, agentLogsDir)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return session.DelegatedSessionSpec{}, err
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return session.DelegatedSessionSpec{}, err
		}
	}
	if r.source != "" {
		// The engine was checked to know local sources when the config loaded.
		if err := r.eng.(engine.LocalSources).PrepareLocalConfig(r.source, configDir, r.snapshot, r.row.Model); err != nil {
			return session.DelegatedSessionSpec{}, err
		}
	}
	terminalEnv := make([]string, 0, len(r.m.opt.ProcessEnv)+8)
	terminalEnv = append(terminalEnv, r.m.opt.ProcessEnv...)
	terminalEnv = append(terminalEnv, r.m.opt.Hooks.Env(r.hooks)...)
	// With a local config source the engine reads the project's files, which
	// may pin a model of their own; the role's model goes in as a layer that
	// outranks them.
	var overlay map[string]any
	if ov, ok := r.eng.(engine.SessionOverlay); ok && r.source != "" {
		overlay = ov.SessionSettings(r.row.Model)
	}
	// Every tool call that changes or runs something goes past the local
	// policy first, whatever the config source (pretool.go).
	if hk, ok := r.eng.(engine.ToolHooks); ok && r.m.opt.ToolHook != nil {
		if command := r.m.opt.ToolHook(r.d.ID, r.req.Role); command != "" {
			if overlay == nil {
				overlay = map[string]any{}
			}
			for k, v := range hk.ToolHookSettings(command) {
				overlay[k] = v
			}
		}
	}
	return session.DelegatedSessionSpec{
		StartupSettings: overlay,
		DelegationID:    r.d.ID,
		Role:            r.req.Role,
		WorkDir:         r.d.Workspace,
		CLIType:         r.eng.CLIType(),
		SessionID:       id,
		PermissionMode:  r.mode,
		EngineModeID:    r.eng.EngineModeID(r.mode),
		Env: r.eng.LaunchEnv(engine.LaunchInput{
			Profile:   engineProfile(r.prof),
			Model:     r.row.Model,
			ConfigDir: configDir,
			LogDir:    filepath.Join(configDir, agentLogsDir),
			Source:    r.launchSource(),
		}),
		TerminalEnv: terminalEnv,
		NativeTools: nativeToolsOf(r.eng),
	}, nil
}

// launchSource is the config source the launch environment is built for. A
// role on this machine's login is launched as a profile is: its credential is
// in the launch environment and must beat the project's files.
func (r *runner) launchSource() string {
	if r.hostLogin {
		return ""
	}
	return r.source
}

// identitySource is the configuration source of the round as it may be
// recorded: a local source by its kind, a cloud profile by its name (or id
// when the cloud gave no name). It never names a credential or a path.
func (r *runner) identitySource() string {
	kind := r.row.Identity.Kind
	if IsLocalSource(kind) {
		return kind
	}
	if kind != IdentityProfile {
		return ""
	}
	name := r.prof.Name
	if name == "" {
		name = r.prof.ID
	}
	if name == "" {
		name = r.row.Identity.ProfileID
	}
	if name == "" {
		return ""
	}
	return "profile:" + name
}

// sessionID mints the id of a session of the round. It names the delegation,
// the round and the role, so a log line can be traced back.
func (r *runner) sessionID(probe bool) string {
	suffix := strings.TrimPrefix(NewID(), "dl-")
	if probe {
		return fmt.Sprintf("dl-%s-%d-%s-p%s", r.d.ID[3:], r.n, r.req.Role, suffix[:4])
	}
	return fmt.Sprintf("dl-%s-%d-%s-%s", r.d.ID[3:], r.n, r.req.Role, suffix)
}

// ready waits until the engine says the session is ready.
func (r *runner) ready(ls *liveSession) {
	// A session that failed on the way (the engine died, the permission mode
	// could not be applied) ends the wait at once; there is nothing to expose.
	if r.pump(ls, func() bool { return ls.exposed || ls.fail != nil }, StartTimeout) == outcomeHalted {
		r.halt()
	}
	if ls.exposed {
		return
	}
	r.stopping()
	if r.halted() {
		r.halt()
	}
	if ls.fail != nil {
		r.raise(ls.fail.status, ls.fail.reason)
	}
	r.raise(StatusFailed, "会话没能在 "+minutesSeconds(StartTimeout)+" 内准备好"+r.stderrTail())
}

// readBack checks the model the session reports for itself against the
// configured one and returns the model the round says it runs on. A session
// that reports another model receives nothing.
func (r *runner) readBack(ls *liveSession) string {
	reported := ls.sess.Protocol.ReportedModel()
	if refusal := r.readBackProblem(reported); refusal != "" {
		r.raise(StatusRefused, refusal)
	}
	return SessionModel(r.eng, r.row.Model, reported)
}

// readBackProblem is CheckReadBackModel for this round's role. A role that
// follows its local config ("跟随配置", ADR 0005) has no model to hold the
// session to: whatever it reports is what it runs on.
func (r *runner) readBackProblem(reported string) string {
	if r.row.Model == "" && r.source != "" {
		return ""
	}
	return CheckReadBackModel(r.eng, r.row.Model, reported)
}

// firstUse proves, once per role and configuration in this bridge run, that
// the role can answer: a one-off session is asked to reply OK and is closed
// afterwards.
func (r *runner) firstUse() {
	if r.m.probed(r.key) {
		return
	}
	ls := r.open(true)
	model := r.readBack(ls)
	budget := ProbeTimeout
	if left := time.Until(r.deadline); left < budget {
		budget = left
	}
	if budget <= 0 {
		r.halt()
	}
	ls.busy, ls.said = true, time.Now()
	if err := ls.sess.Protocol.SendMessage(protocol.Message{Type: protocol.MessageTypeContent, Content: probePrompt}); err != nil {
		r.probeFailed(model, "任务内容发不出去："+err.Error())
	}
	problem := ""
	waited := r.pump(ls, func() bool { return ls.over || ls.fail != nil }, budget)
	if ls.quota != nil && waited == outcomeDone {
		// The budget ran out before the role could answer: the check is
		// done again once it is back.
		hit, reason := *ls.quota, ls.fail.reason
		r.retire(ls)
		r.waitQuota(hit, reason)
		r.firstUse()
		return
	}
	switch {
	case waited == outcomeHalted:
		r.halt()
		problem = "这一轮在探活结束前被停下"
	case waited == outcomeLimit:
		problem = minutesSeconds(budget) + "内没有结束"
	case ls.fail != nil:
		problem = ls.fail.reason
	case ls.stopReason != "" && ls.stopReason != "end_turn":
		problem = "模型以 " + ls.stopReason + " 结束，没有正常收尾"
	}
	if problem != "" {
		r.probeFailed(model, problem)
	}
	r.stream.Probe(model, true)
	r.m.markProbed(r.key)
	r.progressed = true
	// The check is over: its session has done what it was for and gives its
	// place back before the task begins.
	r.retire(ls)
}

// retire closes a session the round is done with and forgets it. What the
// session still reports is dropped, and it is not closed a second time when
// the round ends.
func (r *runner) retire(ls *liveSession) {
	r.m.closeSession(ls.id)
	_ = r.j.take(ls.id)
	kept := r.opened[:0]
	for _, open := range r.opened {
		if open != ls {
			kept = append(kept, open)
		}
	}
	r.opened = kept
}

func (r *runner) probeFailed(model, problem string) {
	r.stream.Probe(model, false)
	r.raise(StatusRefused, "探活没通过："+RoleName(r.req.Role)+" "+model+"："+problem)
}

// ask sends the prompt and handles what the session reports until the turn
// ends or the round is stopped.
func (r *runner) ask(prompt string) {
	// The task session's model was read back when the round took it, before
	// anything of the task existed.
	ls, message := r.task, prompt
	for {
		r.resetBlock()
		ls.busy, ls.said = true, time.Now()
		if err := ls.sess.Protocol.SendMessage(protocol.Message{Type: protocol.MessageTypeContent, Content: message}); err != nil {
			ls.busy = false
			r.raise(StatusFailed, "任务内容发不出去："+err.Error())
		}
		r.sent = true
		if r.pump(ls, func() bool { return ls.over || ls.fail != nil }, 0) == outcomeHalted {
			r.halt()
		}
		// A stop asked while the turn was ending still counts.
		r.stopping()
		if ls.quota == nil {
			break
		}
		// The usage budget ran out: the round waits for it and goes on
		// (ADR 0008).
		r.blockEnd()
		r.waitQuota(*ls.quota, ls.fail.reason)
		ls, message = r.resumeTask(ls, prompt)
	}
	if ls.fail != nil {
		r.raise(ls.fail.status, ls.fail.reason)
	}
	if !ls.over {
		r.raise(StatusFailed, "这一轮在模型答复之前停下了")
	}
	switch ls.stopReason {
	case "", "end_turn":
	case "cancelled":
		r.raise(StatusCancelled, "模型会话报告这一轮被取消")
	default:
		r.stream.Note("模型这一轮以 " + ls.stopReason + " 收尾")
	}
	r.blockEnd()
}

// pump handles what one session reports until its condition is met, the
// time given passes, or the round must stop. The round's goroutine is the
// only one that touches a session, so nothing it sends interleaves.
func (r *runner) pump(ls *liveSession, until func() bool, limit time.Duration) outcome {
	var limitC <-chan time.Time
	if limit > 0 {
		timer := time.NewTimer(limit)
		defer timer.Stop()
		limitC = timer.C
	}
	// What the session said last is always taken before the wait is given
	// up, so a turn that ended on the limit is not reported as cut short.
	over := func(out outcome) outcome {
		r.drain(ls)
		if until() {
			return outcomeDone
		}
		return out
	}
	for {
		r.drain(ls)
		if until() {
			return outcomeDone
		}
		if r.stalled(ls) {
			// The failure is in; the look at the top of the loop sees it.
			continue
		}
		r.watchSettings()
		if r.aborting {
			// The session was asked to stop; its answer is all that is
			// waited for, whatever else is stopping.
			select {
			case <-r.j.wake:
			case <-limitC:
				return over(outcomeLimit)
			case <-time.After(pumpInterval):
			}
			continue
		}
		r.noteDeadlineSoon()
		if r.halted() {
			return outcomeHalted
		}
		wait := r.stream.Tick()
		if wait < pumpInterval {
			wait = pumpInterval
		}
		timer := time.NewTimer(wait)
		var out outcome
		select {
		case <-r.j.wake:
		case <-limitC:
			out = outcomeLimit
		case <-timer.C:
		case <-r.m.stopped:
			out = outcomeHalted
		case <-r.j.cancel:
			out = outcomeHalted
		}
		timer.Stop()
		if out != outcomeDone {
			return over(out)
		}
	}
}

// drain takes everything the session said since the last look.
func (r *runner) drain(ls *liveSession) {
	r.answerAsks()
	for _, msg := range r.j.take(ls.id) {
		ls.said = time.Now()
		if ls == r.task && r.sent && taskOutput(msg) {
			ls.spoke = true
		}
		r.handle(ls, msg)
	}
}

// taskOutput tells whether a session message is the agent's own output. User
// content is the round's prompt or answer being relayed, not the agent
// working; every other protocol message counts, which is also why file writes
// are covered through tool-call messages without a separate workspace
// fingerprint.
func taskOutput(msg protocol.Message) bool {
	return msg.Type != protocol.MessageTypeContent || msg.Meta["role"] != "user"
}

// watchSettings looks at the engine's own settings while a session of the
// round is live. The round's goroutine calls it from pump, so the look and
// the handling of what a session reports never interleave. The engine takes
// in a settings file written under a running session only a few seconds
// later; a change that would let it act without asking the policy ends the
// round before that. The sessions are closed, not asked to stop: there is
// nothing to wait for from them.
func (r *runner) watchSettings() {
	if time.Since(r.guarded) < SettingsWatchInterval {
		return
	}
	r.guarded = time.Now()
	change := EngineSettingsChange(r.eng, r.d.Workspace, r.eng.ConfigDirFor(r.m.opt.Store.Dir(r.d.ID), r.req.Role))
	if change == "" {
		return
	}
	r.aborting = true
	for _, ls := range r.opened {
		r.m.closeSession(ls.id)
	}
	r.stream.Note(change)
	// A stop already asked for keeps its status.
	r.stopping()
	r.raise(StatusFailed, change)
}

// handle takes one message of a session of the round.
func (r *runner) handle(ls *liveSession, msg protocol.Message) {
	if ls.over {
		// What arrives after the turn ended is dropped; only the usage
		// that follows the end still counts.
		if msg.Type == protocol.MessageTypeUsage {
			r.takeUsage(ls, msg)
		}
		return
	}
	switch msg.Type {
	case protocol.MessageTypePermission:
		r.decide(ls, msg)
	case protocol.MessageTypeContent:
		if msg.Meta["role"] == "user" {
			return
		}
		if text, ok := msg.Content.(string); ok && ls == r.task && r.sent {
			r.progressed = true
			r.text(text)
		}
	case protocol.MessageTypeThought:
		r.blockEnd()
	case protocol.MessageTypeToolCall:
		if tc, ok := msg.Content.(protocol.ToolCall); ok {
			r.blockEnd()
			r.stream.ToolCall(tc)
			if ls == r.task {
				r.progressed = true
				r.watchLoops(tc)
			}
		}
	case protocol.MessageTypeUsage:
		r.takeUsage(ls, msg)
	case protocol.MessageTypeStatus:
		r.status(ls, msg)
	case protocol.MessageTypeError:
		r.error(ls, msg)
	}
}

// watchLoops counts a tool call of the task session. A pattern that crosses
// its threshold gets a line; with Options.LoopCancel set, one that reaches
// twice its threshold ends the round. An explore round's repeated read ends
// it at the first threshold without waiting for that switch.
func (r *runner) watchLoops(tc protocol.ToolCall) {
	if r.loops == nil {
		return
	}
	fresh, over := r.loops.observe(tc)
	if fresh != nil {
		r.stream.Note(loopReason(*fresh))
	}
	if over != "" && (r.m.opt.LoopCancel || r.req.Explore) && !r.aborting {
		r.aborting = true
		for _, ls := range r.opened {
			r.m.closeSession(ls.id)
		}
		r.stream.Note(over + "，这一轮被停下")
		r.stopping()
		r.raise(StatusFailed, reasonLooping+"："+over)
	}
}

// text takes a chunk of the model's answer.
func (r *runner) text(text string) {
	r.answer.add(text)
	r.stream.Text(text)
	if r.blockLen >= MaxFinalFileChars {
		return
	}
	r.block.WriteString(text)
	r.blockLen += utf8.RuneCountInString(text)
}

// blockEnd closes the block of answer text that was streaming: the answer
// that follows the last tool call is the round's answer.
func (r *runner) blockEnd() {
	if text := strings.TrimSpace(r.block.String()); text != "" {
		r.final = text
	}
	r.resetBlock()
}

func (r *runner) resetBlock() {
	r.block.Reset()
	r.blockLen = 0
}

// decide answers a permission request with the local policy. An allowance
// counts only as the request's own allow-once option — never as a way of
// allowing for good — and everything else is refused with the policy's
// reason, which the engine shows in place of what was asked for.
func (r *runner) decide(ls *liveSession, msg protocol.Message) {
	req, ok := msg.Content.(protocol.PermissionRequest)
	if !ok {
		return
	}
	d := r.m.opt.Decide.Decide(req, r.d.Scope(), r.preset)
	once := req.AllowOnceOption()
	var reply protocol.PermissionResponse
	switch {
	case d.Allow && d.OptionID != "" && d.OptionID == once:
		reply = protocol.PermissionResponse{ID: req.ID, OptionID: d.OptionID}
	default:
		reason := d.Reason
		if d.Allow {
			reason = "本地策略放行了，但这个请求没有「只放行这一次」的选项，按拒绝处理"
		}
		reject := req.RejectOption()
		if reject == "" {
			// Nothing can be sent that refuses; the round cannot go on
			// with a request hanging.
			r.stream.Note("引擎的权限请求没有拒绝选项，这一轮停在这里")
			ls.failWith(StatusFailed, "引擎的权限请求没有拒绝选项，这一轮停在这里")
			return
		}
		reply = protocol.PermissionResponse{ID: req.ID, OptionID: reject, Reason: reason}
	}
	if err := ls.sess.Protocol.SendMessage(protocol.Message{Type: protocol.MessageTypePermission, Content: reply}); err != nil {
		ls.failWith(StatusFailed, "权限答复发不出去："+err.Error())
		return
	}
	if reply.OptionID == once {
		r.stream.Allowed(req, d.Reason)
		return
	}
	r.stream.Denied(req, reply.Reason)
}

// status takes a status report of a session.
func (r *runner) status(ls *liveSession, msg protocol.Message) {
	meta := msg.Meta
	switch {
	case meta["exit_code"] != nil:
		ls.over, ls.busy = true, false
		if r.aborting {
			break
		}
		if ls.failWith(StatusFailed, fmt.Sprintf("模型进程退出了（退出码 %v）", meta["exit_code"])+r.stderrTail()) {
			break
		}
		// The failure that came first stands. The exit adds what that one
		// could not have: the last lines of stderr.
		ls.fail.reason += r.stderrTail()
	case msg.Content == protocol.StatusIdle && meta["sessionId"] != nil:
		ls.exposed = true
	case msg.Content == protocol.StatusIdle && meta["stopReason"] != nil:
		ls.over, ls.busy = true, false
		ls.stopReason, _ = meta["stopReason"].(string)
	case msg.Content == "auth_status":
		if kind, _ := meta["authKind"].(string); kind != "" && ls == r.task {
			// The kind of identity the session reports for itself is a
			// receipt in the record, never a reason to refuse.
			r.authKind = &kind
		}
	case msg.Content == "config_update":
		// A model that changes once the round runs is written down as it is
		// — unless the engine reports a slot of its own, which is the same
		// model to the round as before.
		if ls == r.task {
			r.modelNow = SessionModel(r.eng, r.row.Model, ls.sess.Protocol.ReportedModel())
		}
	}
}

// error takes an error report of a session. What the engine wrote on stderr
// is kept for a failure to quote; the rest says how the round ended.
func (r *runner) error(ls *liveSession, msg protocol.Message) {
	detail, _ := msg.Content.(string)
	if msg.Meta["source"] == "stderr" {
		r.stderr = appendTail(r.stderr, Cut(oneLine(detail), stderrLineChars), stderrKept)
		return
	}
	if r.aborting || ls.over {
		return
	}
	if msg.Meta["source"] == "stdout" {
		// The adapter could not read the engine any more and is closing it:
		// the round ends with the read error as its reason, not with a
		// made-up exit code or a time limit later.
		if ls == r.task && r.readError == "" {
			r.readError = Cut(oneLine(detail), 200)
		}
		ls.failWith(StatusFailed, detail)
		return
	}
	if hit, ok := quota.Classify(detail, time.Now(), time.Local); ok {
		if ls.failWith(StatusQuotaPaused, "引擎额度用完："+detail) {
			ls.quota = &hit
		}
		return
	}
	code, named := msg.Meta["code"].(string)
	switch {
	case named && code == "SET_MODE_FAILED":
		ls.failWith(StatusRefused, "引擎没能进入「"+r.mode+"」权限模式，这一轮不开始（引擎原话："+detail+"）")
	case named && code == "DELEGATED_MODE_CHANGED":
		ls.failWith(StatusFailed, "委托会话的权限模式被改掉了，只允许「"+r.mode+"」；这一轮停在这里（引擎原话："+detail+"）")
	case named && code == "TURN_IDLE_TIMEOUT":
		ls.failWith(StatusStalled, "模型这一轮卡死了，这个会话不再使用（引擎原话："+detail+"）")
	case msg.Meta["stopReason"] == "refusal":
		ls.failWith(StatusFailed, "模型拒绝继续（引擎原话："+detail+"）")
	case !named && msg.Meta["code"] != nil:
		ls.failWith(StatusFailed, "引擎报错："+detail)
	}
}

// stderrTail quotes what the engine last wrote on stderr.
func (r *runner) stderrTail() string {
	if len(r.stderr) == 0 {
		return ""
	}
	return "（引擎标准错误的最后几行：" + strings.Join(r.stderr, " | ") + "）"
}

// takeUsage keeps the latest counters of the task session. They count over
// the life of a session, so each one only ever grows here.
func (r *runner) takeUsage(ls *liveSession, msg protocol.Message) {
	stats, ok := msg.Content.(protocol.UsageStats)
	if !ok || ls != r.task {
		return
	}
	// Real counts replace an earlier text-length estimate outright: the
	// estimate can be larger and max() would keep it.
	if stats.Source == protocol.UsageSourceReported && r.usage.Source != protocol.UsageSourceReported {
		r.usage.InputTokens, r.usage.OutputTokens = 0, 0
		r.usage.CacheCreation, r.usage.CacheRead = 0, 0
		r.usage.Source = protocol.UsageSourceReported
	} else if r.usage.Source == "" {
		r.usage.Source = stats.Source
	}
	if stats.Source != protocol.UsageSourceReported && r.usage.Source == protocol.UsageSourceReported {
		// An estimate never overrides real counts; only context/cost move.
		stats.InputTokens, stats.OutputTokens = 0, 0
		stats.CacheCreation, stats.CacheRead = 0, 0
	}
	r.usage.InputTokens = max(r.usage.InputTokens, stats.InputTokens)
	r.usage.OutputTokens = max(r.usage.OutputTokens, stats.OutputTokens)
	r.usage.CacheCreation = max(r.usage.CacheCreation, stats.CacheCreation)
	r.usage.CacheRead = max(r.usage.CacheRead, stats.CacheRead)
	r.usage.ContextSize = max(r.usage.ContextSize, stats.ContextSize)
	if stats.ContextUsed > 0 {
		r.usage.ContextUsed = stats.ContextUsed // occupancy: latest wins
	}
	if stats.CostUSD != nil && (r.usage.CostUSD == nil || *stats.CostUSD > *r.usage.CostUSD) {
		c := *stats.CostUSD
		r.usage.CostUSD = &c
	}
	r.seenUsage = true
}

// sink receives every event line of the round: it goes to whoever watches,
// and into the record while the round is open and under its cap.
func (r *runner) sink(ev Event) {
	store := r.m.opt.Store
	ev = store.Hide(ev)
	r.j.hub.publish(ev)
	// The lines that close or explain a round are always recorded.
	kept := ev.Type == TypeFoot || ev.Type == EventReason || ev.Type == TypeNote
	if !kept && !r.eventCut && r.events >= MaxEventsPerRound {
		r.eventCut = true
		// The note goes through this sink itself, and is kept.
		r.stream.Note("这一轮的事件超过 " + strconv.Itoa(MaxEventsPerRound) + " 条，后面的事件行不再记录；完整答复与改动清单仍会写入结果")
	}
	if kept || r.events < MaxEventsPerRound {
		r.events++
		_ = store.AppendEvent(r.req.DelegationID, r.n, ev)
	}
	r.j.show(func(v *liveView) {
		v.recent = r.stream.Recent()
		// An answer line is typed with the role's name, as a person reads it.
		if ev.Text != "" && ev.Type == RoleName(r.req.Role) {
			v.lastText = ev.Text
		}
		if ev.Decision == DecisionDeny {
			r.denied = append(r.denied, deniedOf(ev))
			v.denied = orEmptyDenied(r.denied)
		}
	})
}

// end closes the round: its sessions, its event stream, its record, and
// hands out its result.
func (r *runner) end(status, reason string) {
	r.blockEnd()
	if r.authKind == nil && r.task != nil {
		if kind := r.task.sess.Protocol.ReportedAuthKind(); kind != "" {
			r.authKind = &kind
		}
	}
	r.settleSessions(status)
	// The verify command's time counts toward the round (ADR 0005); its
	// wait for the project's verify slot is after the time limit (ADR 0012).
	r.runVerify(status)
	if status == StatusTimedOut {
		reason = r.timeoutVerifyReason(reason)
	}
	r.checkLocked(status)
	now := time.Now()
	if !r.headed {
		r.stream.Header(r.req.DelegationID, r.n, orEmpty(r.row.Model, unknownModel), r.limit)
	}
	if status != StatusCompleted {
		r.stream.Reason(reason)
	}
	r.stream.Foot(r.n, status)

	res, run := r.collect(status, reason, now)
	if status == StatusQuotaPaused {
		// The bridge stopped during a pause: the round stays paused for the
		// next start (ADR 0008).
		r.pausedRecord(&res, &run)
	}
	if answer := r.answer.text(); answer != "" {
		_ = r.m.opt.Store.WriteFinal(r.d.ID, r.n, r.req.Role, answer)
	}
	if err := r.m.opt.Store.SaveRun(run); err != nil {
		// The lines are already in the stream; the caller is told that the
		// record of the result is missing. The record still says the round
		// is open, so the next start of the bridge marks it interrupted.
		time.Sleep(100 * time.Millisecond)
		if retry := r.m.opt.Store.SaveRun(run); retry == nil {
			err = nil
		}
		if err != nil {
			r.stream.Note("这一轮的结果没能写进记录：" + Cut(oneLine(err.Error()), MaxEventTextChars))
			if res.Reason != "" {
				res.Reason += "；"
			}
			res.Reason += "结果没能写进记录：" + Cut(oneLine(err.Error()), 200)
		}
	}
	res = fitResult(Hidden(r.m.opt.Store, res))
	r.j.finish(res)
	if r.m.opt.OnRoundEnd != nil {
		// Off this goroutine: a slow cloud never holds up the round.
		go r.m.opt.OnRoundEnd(r.d.ID)
	}
}

// runVerify runs the delegation's verify command in the workspace after a
// completed or timed-out round of the implementer, explore and readback rounds
// aside: they changed nothing to verify. It runs under the rules of a delegated
// terminal and with its git hooks, so it cannot do what the round itself was
// not allowed to. Its outcome is evidence attached to the result, not a
// verdict: the round's status stays as it is.
func (r *runner) runVerify(status string) {
	command := r.d.VerifyCommand
	if command == "" || (status != StatusCompleted && status != StatusTimedOut) || r.req.Role != RoleImplementer || r.readOnly() {
		return
	}
	v := &VerifyResult{Command: command, ExitCode: -1}
	// A command saved before init wrote its source-repository paths the way
	// they are found from the workspace runs with them so written.
	if mapped, changes := MapVerifyPaths(command, verifySwaps(r.d.SourceRepo, r.d.Repos)); len(changes) > 0 {
		v.Command, command = mapped, mapped
		v.PathNote = "源仓库路径换成了工作区里的同一处：" + strings.Join(changes, "；")
		r.stream.Note("验证命令里的" + Cut(v.PathNote, MaxEventTextChars))
	}
	if reason := policy.CommandProblemIn(command, r.d.Scope()); reason != "" {
		v.Outcome = VerifyRefused
		v.Problem = verifyRefusedProblem(reason, r.d.ID)
	} else {
		release := r.takeVerify()
		if release == nil {
			v.Problem = "等同项目的验证命令时这一轮被停下"
		} else {
			r.stream.Note("跑验证命令：" + Cut(oneLine(command), MaxEventTextChars))
			env := append(os.Environ(), r.m.opt.Hooks.Env(r.hooks)...)
			got := workspace.RunVerify(r.ctx, r.d.Workspace, command, env)
			release()
			v.ExitCode, v.Output, v.ElapsedMs, v.Problem = got.ExitCode, got.Output, got.ElapsedMs, got.Problem
		}
	}
	switch {
	case v.Outcome == VerifyRefused:
		r.stream.Note(Cut(oneLine(v.Problem), MaxEventTextChars))
	case v.Problem != "":
		v.Outcome = VerifyUnfinished
		r.stream.Note("验证命令没有跑完：" + Cut(oneLine(v.Problem), MaxEventTextChars))
	case v.ExitCode == 0:
		v.Outcome = VerifyPassed
		r.stream.Note("验证命令通过（退出码 0）")
	default:
		if env := environmentFailureOf(v.ExitCode, v.Output); env != "" {
			v.Outcome, v.Environment = VerifyEnvironment, env
			r.stream.Note("环境失败，不计入闸门，请先查环境（命中：" + Cut(oneLine(env), MaxEventTextChars) + "）")
		} else {
			v.Outcome = VerifyFailed
			r.stream.Note(fmt.Sprintf("验证命令失败（退出码 %d）", v.ExitCode))
		}
	}
	r.verify = v
}

// timeoutVerifyReason adds the partial-work evidence to a timeout reason. The
// caller often reads only that reason, so it must say how many files were left
// changed and what the verify run honestly established instead of hiding the
// evidence in the record alone.
func (r *runner) timeoutVerifyReason(reason string) string {
	if r.verify == nil || r.req.Role != RoleImplementer || r.readOnly() {
		return reason
	}
	files, err := r.d.ChangedFiles()
	if err != nil {
		return joinReason(reason, "验证有结果了，但改动文件数看不清："+err.Error())
	}
	outcome := "验证没有跑完"
	switch VerifyOutcomeOf(*r.verify) {
	case VerifyPassed:
		outcome = "验证通过"
	case VerifyFailed:
		outcome = "验证失败"
	case VerifyEnvironment:
		outcome = "验证遇到环境失败，未能判定"
	case VerifyRefused:
		outcome = "验证命令被命令规则拦下，没有运行"
	}
	return joinReason(reason, fmt.Sprintf("已改 %d 个文件、%s", len(files), outcome))
}

// checkExplore holds an explore round to the workspace it found: one that
// changed it failed, whatever else it came to. A round that never got as far
// as looking at the workspace is left as it ended.
func (r *runner) checkExplore(status, reason string) (string, string) {
	if !r.readOnly() || r.before == "" {
		return status, reason
	}
	after, err := r.d.Fingerprint()
	name := r.readOnlyName()
	switch {
	case err != nil:
		reason = joinReason(reason, name+"结束后看不清工作区："+err.Error())
	case after != r.before && r.req.Readback:
		reason = joinReason(reason, "复述轮改动了工作区：复述轮只读代码、说出理解和计划，不改任何文件")
	case after != r.before:
		reason = joinReason(reason, "调研轮改动了工作区：调研轮只读代码、交回报告，不改任何文件")
	default:
		return status, reason
	}
	if status == StatusCompleted {
		status = StatusFailed
	}
	return status, reason
}

// readOnly tells whether the round may change no file: an explore round
// or a readback round.
func (r *runner) readOnly() bool { return r.req.Explore || r.req.Readback }

func (r *runner) readOnlyName() string {
	if r.req.Readback {
		return "复述轮"
	}
	return "调研轮"
}

// latestVerify is the verify run of the implementer's latest round that had
// one, nil when none did.
func (r *runner) latestVerify() *VerifyResult {
	runs, err := r.m.opt.Store.Runs(r.d.ID)
	if err != nil {
		return nil
	}
	var latest *VerifyResult
	top := 0
	for _, run := range runs {
		if run.Role == RoleImplementer && run.Verify != nil && run.Number > top {
			top, latest = run.Number, run.Verify
		}
	}
	return latest
}

// latestLockedTouched is the locked-decision evidence of the implementer's
// latest implementation round. An empty latest round supersedes earlier
// evidence: the section always describes the most recent implementation.
func (r *runner) latestLockedTouched() []LockedTouch {
	runs, err := r.m.opt.Store.Runs(r.d.ID)
	if err != nil {
		return nil
	}
	var latest []LockedTouch
	top := 0
	for _, run := range runs {
		if run.Role == RoleImplementer && !run.Explore && !run.Readback && run.Number > top {
			top, latest = run.Number, run.LockedTouched
		}
	}
	return latest
}

func joinReason(reason, more string) string {
	if reason == "" {
		return more
	}
	return reason + "；" + more
}

// settleSessions keeps the implementer's session for the round after this
// one when the round completed, and closes every other session of the round.
func (r *runner) settleSessions(status string) {
	keep := status == StatusCompleted && r.req.Role == RoleImplementer && !r.req.Explore && r.task != nil &&
		r.task.sess.Protocol.IsConnected() && !r.bridgeStopping()
	if keep {
		r.task.kept = true
		base := r.base
		if r.seenUsage {
			base = r.usage
		}
		r.m.retain(r.j.lane, r.d.ID, r.task.id, r.key, base)
	}
	for _, ls := range r.opened {
		if !ls.kept {
			r.m.closeSession(ls.id)
		}
	}
}

// noteStop tells whoever follows the round that the bridge is stopping,
// before the round ends: what is kept and how to go on, so the commander
// keeps its progress. Said once per round.
func (r *runner) noteStop() {
	if r.stopNoted || r.stream == nil {
		return
	}
	r.stopNoted = true
	where := ""
	if r.d.Workspace != "" {
		where = "，已经改动的文件留在工作区 " + r.d.Workspace
	}
	r.stream.Note("bridge 正在停止，这一轮中断" + where + "；指挥者先记下进度告诉用户，bridge 重启后重发这一轮")
}

func (r *runner) bridgeStopping() bool {
	select {
	case <-r.m.stopped:
		return true
	default:
		return false
	}
}

// collectOverturnDetails gathers the third-batch overturn evidence. The
// workspace helper already converts timeouts and failures into a note; the
// round only decides whether there is anything worth serializing and adds
// the registry-coverage hint.
func (r *runner) collectOverturnDetails() *ResultDetails {
	evidence := workspace.ProjectOverturns(r.d.Workspace, r.d.BaseCommit, r.d.Repos, workspace.DefaultOverturnTimeout)
	if len(evidence.Files) == 0 && evidence.Note == "" {
		return nil
	}
	r.markOverturnRegistrationHints(evidence.Files)
	for i := range evidence.Files {
		evidence.Files[i].RepoRel = ""
		evidence.Files[i].RepoPath = ""
	}
	return &ResultDetails{Overturns: evidence}
}

// collect puts together what the round came to: the result the caller gets
// and the record kept on this machine.
func (r *runner) collect(status, reason string, now time.Time) (Result, Run) {
	kind := "fresh"
	if r.task == nil {
		kind = ""
	} else if r.reused {
		kind = "continued"
	}
	res := Result{
		DelegationID:          r.d.ID,
		Run:                   r.n,
		Role:                  r.req.Role,
		Status:                status,
		AuthKind:              r.authKind,
		Session:               kind,
		FinalMessage:          Cut(r.final, MaxFinalMessageChars),
		FinalMessageTruncated: utf8.RuneCountInString(r.final) > MaxFinalMessageChars,
		FilesChanged:          []string{},
		CommandsDenied:        orEmptyDenied(r.denied),
		Verdict:               nil,
		Reason:                reason,
		Explore:               r.req.Explore,
		Readback:              r.req.Readback,
		Verify:                r.verify,
		LockedTouched:         r.lockedTouched,
		LockedMergedWarning:   r.req.LockedMergedWarning,
		Record:                r.m.opt.Store.RunPath(r.d.ID, r.n, r.req.Role),
		ElapsedMs:             now.Sub(r.started).Milliseconds(),
	}
	if r.modelNow != "" {
		model := r.modelNow
		res.Model = &model
	}
	if r.task != nil && r.seenUsage {
		res.Usage = &Usage{
			InputTokens:   nonNegative(r.usage.InputTokens - r.base.InputTokens),
			OutputTokens:  nonNegative(r.usage.OutputTokens - r.base.OutputTokens),
			CacheCreation: nonNegative(r.usage.CacheCreation - r.base.CacheCreation),
			CacheRead:     nonNegative(r.usage.CacheRead - r.base.CacheRead),
			ContextSize:   r.usage.ContextSize,
			ContextUsed:   r.usage.ContextUsed,
			Source:        r.usage.Source,
		}
		if r.usage.CostUSD != nil {
			cost := *r.usage.CostUSD
			if r.base.CostUSD != nil {
				cost -= *r.base.CostUSD
			}
			if cost < 0 {
				cost = 0
			}
			res.Usage.CostUSD = &cost
		}
	}
	// A refused round changed nothing; what lies in the workspace is the
	// work of earlier rounds.
	absolute := []string{}
	if status != StatusRefused {
		if files, err := r.d.ChangedFiles(); err == nil {
			res.FilesChangedCount = len(files)
			absolute = make([]string, len(files))
			for i, file := range files {
				absolute[i] = filepath.Join(r.d.Workspace, file)
			}
			if len(files) > MaxFilesChanged {
				files = files[:MaxFilesChanged]
				res.FilesChangedTruncated = true
			}
			// An empty list, not a null, is what a caller reads.
			res.FilesChanged = orEmptyList(files)
		}
	}
	res.CommandsDeniedCount = len(res.CommandsDenied)
	if r.loops != nil {
		res.LoopSignals = r.loops.list()
	}
	res.CardChanged = r.cardChanged
	res.ModelChange = r.modelChange
	res.ConfigSource = EffectiveConfigSource(r.cfg)
	if len(res.CommandsDenied) > MaxDeniedCommands {
		res.CommandsDenied = res.CommandsDenied[:MaxDeniedCommands]
		res.CommandsDeniedTruncated = true
	}
	if r.req.Role == RoleImplementer && !r.req.Explore {
		if notice := BriefSizeNotice(r.req.Message); notice != "" {
			res.Notices = []string{notice}
		}
	}
	res.Notices = append(res.Notices, r.req.LockedBriefWarnings...)
	if status == StatusCompleted && r.req.Role == RoleReviewer {
		res.Suggestions = SuggestionsOf(r.answer.text())
	}
	if status == StatusCompleted && r.req.Role == RoleAcceptor {
		verdict, criteria, note := AcceptanceOf(r.answer.text())
		res.Verdict, res.Criteria, res.VerdictNote = &verdict, criteria, note
	}
	if r.req.Explore && status == StatusCompleted {
		// An explore report may hand questions back the way an implementer
		// does, but the commander only has room for two of them.
		escalations, dropped := escalationsOf(r.answer.text(), maxExploreEscalations)
		res.Escalations = escalations
		if dropped > 0 {
			res.EscalationNote = fmt.Sprintf("调研轮 escalations 至多保留 %d 条，丢弃了 %d 条", maxExploreEscalations, dropped)
		}
	}
	if r.req.Readback && status == StatusCompleted {
		// The questions of a readback come back the way escalations do.
		res.Escalations = EscalationsOf(r.answer.text())
	}
	if r.req.Role == RoleImplementer && !r.readOnly() && status != StatusRefused {
		if status == StatusCompleted {
			res.Escalations = EscalationsOf(r.answer.text())
		}
		// Evidence, not a verdict: a test file that could not be read
		// leaves the list out rather than failing the round.
		if touched, note, err := r.d.TestChangesWithNote(); err == nil {
			if len(touched) > 0 {
				res.TestsTouched = touched
			}
			if note != "" {
				res.Notices = append(res.Notices, note)
			}
		}
		if details := r.collectOverturnDetails(); details != nil {
			res.Details = details
		}
	}
	started, ended := r.started, now
	configuredModel := r.row.Model
	if r.modelChange != nil {
		configuredModel = r.modelChange.From
	}
	run := Run{
		DelegationID:          r.d.ID,
		Number:                r.n,
		Role:                  r.req.Role,
		Status:                status,
		RequestID:             r.req.RequestID,
		Source:                r.req.Source,
		Explore:               r.req.Explore,
		Readback:              r.req.Readback,
		Verify:                r.verify,
		LockedTouched:         r.lockedTouched,
		LockedMergedWarning:   r.req.LockedMergedWarning,
		Session:               kind,
		Model:                 r.modelNow,
		ConfiguredModel:       configuredModel,
		Engine:                r.row.Engine,
		ConfigSource:          EffectiveConfigSource(r.cfg),
		IdentitySource:        r.identitySource(),
		ModelChange:           res.ModelChange,
		AuthKind:              r.authKind,
		StartedAt:             &started,
		EndedAt:               &ended,
		ElapsedMs:             res.ElapsedMs,
		LimitMs:               r.limit.Milliseconds(),
		GraceCount:            r.graceCount,
		GraceMs:               r.graceFor.Milliseconds(),
		FinalMessage:          res.FinalMessage,
		FinalMessageLen:       utf8.RuneCountInString(r.final),
		FilesChanged:          res.FilesChanged,
		FilesChangedAbsolute:  absolute,
		FilesChangedTruncated: res.FilesChangedTruncated,
		FilesChangedCount:     res.FilesChangedCount,
		CommandsDenied:        res.CommandsDenied,
		CommandsDeniedCount:   res.CommandsDeniedCount,
		Usage:                 res.Usage,
		Notices:               res.Notices,
		Verdict:               res.Verdict,
		Criteria:              res.Criteria,
		VerdictNote:           res.VerdictNote,
		Escalations:           res.Escalations,
		EscalationNote:        res.EscalationNote,
		Suggestions:           res.Suggestions,
		TestsTouched:          res.TestsTouched,
		Details:               res.Details,
		LoopSignals:           res.LoopSignals,
		CardChanged:           res.CardChanged,
		Reason:                reason,
		Finished:              true,
		QuotaPauses:           r.pauses,
		PausedMs:              r.pausedFor.Milliseconds(),
	}
	res.QuotaPauses = len(r.pauses)
	res.Problems = problemsOf(r.facts(status, reason, res))
	run.Problems = res.Problems
	return res, run
}

// facts gathers what the round's problems are made of.
func (r *runner) facts(status, reason string, res Result) roundFacts {
	r.m.mu.Lock()
	full := r.j.fullWait
	r.m.mu.Unlock()
	f := roundFacts{
		status:                status,
		reason:                reason,
		pauses:                r.pauses,
		pausedFor:             r.pausedFor,
		peerWaited:            r.peerWaited,
		machineFull:           full,
		verifyWaited:          r.verifyWaited,
		verify:                r.verify,
		readError:             r.readError,
		denied:                res.CommandsDenied,
		deniedCount:           res.CommandsDeniedCount,
		bridgeStopped:         r.stopNoted,
		contextUsed:           r.usage.ContextUsed,
		contextSize:           r.usage.ContextSize,
		registryTampered:      strings.Join(r.lockedRegistryDetails, "；"),
		registryTamperedCount: len(r.lockedRegistryDetails),
		guardModified:         strings.Join(r.lockedGuardDetails, "；"),
		guardModifiedCount:    len(r.lockedGuardDetails),
		lockedTouched:         strings.Join(r.lockedTouchDetails, "；"),
		lockedTouchedCount:    len(r.lockedTouchDetails),
	}
	if !r.started.IsZero() {
		f.queueWaited = r.started.Sub(r.j.created)
	}
	if r.task != nil && r.task.sess != nil && r.task.sess.Protocol != nil {
		f.droppedLines = int(r.task.sess.Protocol.DroppedLines() - r.droppedBase)
	}
	if r.stream != nil {
		f.failedCount = r.stream.failed
		f.failedTools = r.stream.failedSamples
	}
	return f
}

// take removes and returns the messages waiting for one session. What waits
// for another session stays.
func (j *job) take(sessionID string) []protocol.Message {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []protocol.Message
	kept := j.inbox[:0]
	for _, item := range j.inbox {
		if item.sid == sessionID {
			out = append(out, item.msg)
		} else {
			kept = append(kept, item)
		}
	}
	j.inbox = kept
	return out
}

// answerLog keeps the whole answer text of a turn without growing without
// bound: once it is twice the cap of the record file it is folded down to
// its last cap characters — the end of an answer is where its conclusion is.
type answerLog struct {
	chunks []string
	size   int
}

func (l *answerLog) add(text string) {
	if text == "" {
		return
	}
	l.chunks = append(l.chunks, text)
	l.size += len(text)
	if l.size > 2*MaxFinalFileChars {
		folded := tail(strings.Join(l.chunks, ""), MaxFinalFileChars)
		l.chunks, l.size = []string{folded}, len(folded)
	}
}

func (l *answerLog) text() string { return strings.Join(l.chunks, "") }

// deniedOf is the entry of the result for a refused permission request.
func deniedOf(ev Event) DeniedCommand {
	subject := ev.Command
	if subject == "" {
		subject = ev.Path
	}
	if subject == "" {
		subject = ev.Tool
	}
	if subject == "" {
		subject = "（没有说明的调用）"
	}
	return DeniedCommand{Command: subject, Reason: ev.Reason}
}

// appendTail keeps the last n items.
func appendTail(items []string, item string, n int) []string {
	items = append(items, item)
	if len(items) > n {
		items = items[len(items)-n:]
	}
	return items
}

// tail returns the last max characters of a text.
func tail(text string, max int) string {
	if utf8.RuneCountInString(text) <= max {
		return text
	}
	runes := []rune(text)
	return string(runes[len(runes)-max:])
}

func nonNegative(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

// minutesSeconds writes a duration for a person.
func minutesSeconds(d time.Duration) string {
	d = d.Round(time.Second)
	minutes := int(d / time.Minute)
	seconds := int(d/time.Second) % 60
	switch {
	case minutes == 0:
		return strconv.Itoa(seconds) + " 秒"
	case seconds == 0:
		return strconv.Itoa(minutes) + " 分钟"
	}
	return strconv.Itoa(minutes) + " 分 " + strconv.Itoa(seconds) + " 秒"
}

// templateKind names the template a role's rounds use.
func templateKind(role string) string {
	switch role {
	case RoleReviewer:
		return "review"
	case RoleAcceptor:
		return "acceptance"
	}
	return "task"
}

// gitDirs are the git common directories of the delegation's worktrees, the
// repositories the hooks guard. A worktree git cannot place leaves the list
// empty, and the hooks then guard every repository.
func (r *runner) gitDirs() []string {
	repos := r.d.Scope().Repos
	if len(repos) == 0 {
		repos = []string{r.d.Workspace}
	}
	dirs := make([]string, 0, len(repos))
	for _, repo := range repos {
		dir, err := workspace.GitCommonDir(repo)
		if err != nil || dir == "" {
			return nil
		}
		dirs = append(dirs, dir)
	}
	return dirs
}

// nativeToolsOf reports whether the engine edits and runs commands with its
// own tools, so the session offers it no client file or terminal access.
func nativeToolsOf(e engine.Engine) bool {
	n, ok := e.(interface{ NativeTools() bool })
	return ok && n.NativeTools()
}
