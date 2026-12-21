package delegation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
	"github.com/binoctal/open-agents-bridge/internal/delegation/policy"
	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
	"github.com/binoctal/open-agents-bridge/internal/logger"
	"github.com/binoctal/open-agents-bridge/internal/protocol"
	"github.com/binoctal/open-agents-bridge/internal/session"
)

// Limits of the round manager that are not part of what a command prints.
const (
	// indexLimit bounds the request ids held in memory. An older one is still
	// found in the records.
	indexLimit = 128
	// inboxLimit bounds the messages waiting for the round's goroutine. An
	// engine that talks faster than the round listens never gets to it under
	// real use; a stand-in that sends thousands of lines at once does.
	inboxLimit = 65536
	// watchSlack is how far behind a watcher may fall before lines are
	// dropped rather than held back.
	watchSlack = 256
	// keptLines is how many lines a watcher that comes late still gets.
	keptLines = 200
	// secretRunes is how long a value under a name the engine does not know
	// as a credential must be before it is hidden as well.
	secretRunes = 12
)

// Why a round ended without running to its end, in the words the user reads.
const (
	reasonInterrupted = "bridge 停止了，这一轮没有跑完；已经改动的文件留在工作区，bridge 不会自动重跑。先把进度告诉用户，等用户重启 bridge 后重发这一轮（默认续同一会话）"
	reasonNeverRan    = "bridge 停止了，这一轮没有启动；bridge 不会自动重跑，等用户重启 bridge 后原样重发"
	// reasonLooping heads the reason of a round phase two of loop detection
	// ended; the skill resends it with --fresh and the signal in hand.
	reasonLooping = "绕圈被停下（looping）"
)

// unknownModel stands in for a model a round ended before it could know.
const unknownModel = "（未知）"

// Errors of Submit. None of them starts a round.
var (
	// ErrQueueFull: eight rounds are already waiting.
	ErrQueueFull = errors.New("这个委托排队的轮次已经到 8 个，这一条没有排进去；等前面的轮次结束再发")
	// ErrStopped: the bridge is stopping.
	ErrStopped = errors.New("bridge 正在停止，这一轮没有启动")
	// ErrNoRequestID: every request carries the caller's requestId.
	ErrNoRequestID = errors.New("请求缺少 requestId")
	// ErrNoMessage: a round needs a task, a review or an acceptance text.
	ErrNoMessage = errors.New("任务内容是空的")
	// ErrFreshRole: only the implementer keeps a session to replace.
	ErrFreshRole = errors.New("只有执行者可以带 --fresh：评审者和验收者每一轮都用新会话")
	// ErrReadbackRole: a readback round is a mode of the implementer.
	ErrReadbackRole = errors.New("只有执行者可以带 --readback：复述轮是执行者只读代码、说出理解和计划的一种运行方式")
	// ErrReadbackExplore: a round is either one or the other.
	ErrReadbackExplore = errors.New("--readback 和 --explore 不能同时带：复述是为了开工，调研只是为了回答问题")
	// ErrExploreRole: an explore round is a mode of the implementer.
	ErrExploreRole = errors.New("只有执行者可以带 --explore：调研轮是执行者只读代码、交回报告的一种运行方式")
	// ErrTimeoutOverride: a per-round limit may not be shorter than the
	// settings minimum; one beyond the maximum is capped instead.
	ErrTimeoutOverride = errors.New("单轮覆盖时限必须是不小于 5 分钟的整数；大于 180 分钟时按 180 分钟执行")
	// ErrVerifyBoth: the two say opposite things.
	ErrVerifyBoth = errors.New("--verify-cmd 和 --no-verify-cmd 不能同时给")
	// ErrVerifyMultiLine: the verify command is one line.
	ErrVerifyMultiLine = errors.New("验证命令只能是一行；多步请用 && 连起来，或写成脚本")
)

// Sessions is what the round manager needs from the session manager. The
// bridge passes its own.
type Sessions interface {
	StartDelegatedSession(spec session.DelegatedSessionSpec) (*session.Session, error)
	Get(id string) *session.Session
	Stop(id string) error
}

// Decision is what the local policy says about one permission request. An
// allowance counts only with the option id of the request's own allow-once
// option; the round manager never picks any other way of allowing.
type Decision struct {
	OptionID string
	Allow    bool
	Reason   string
}

// Decider is the local permission policy of delegated sessions.
type Decider interface {
	Decide(req protocol.PermissionRequest, scope policy.Scope, preset string) Decision
}

// HookDefence is the git-hook defence of delegated terminals.
type HookDefence interface {
	// Env are the variables that point git at hooksDir.
	Env(hooksDir string) []string
	// Install writes the hooks into hooksDir. gitDirs are the git common
	// directories the hooks guard; none guards every repository.
	Install(hooksDir string, gitDirs []string) error
}

// Options wires a Manager. Everything in it is required.
type Options struct {
	Store    *Store
	Sessions Sessions
	// Engines are the engines by id, as the settings name them.
	Engines map[string]engine.Engine
	// PullConfig fetches the delegation config from the cloud and honours
	// the context it is given. profileNames ask the cloud for the profiles
	// of those names (ADR 0019).
	PullConfig func(ctx context.Context, project string, profileNames ...string) (*Config, error)
	// ProcessEnv is the environment the bridge process runs with; a
	// delegated session starts from it.
	ProcessEnv []string
	Decide     Decider
	Hooks      HookDefence
	// OnRoundEnd, when set, is told (on its own goroutine) that a round of
	// the delegation ended and its record was written. Nothing sets it
	// today (the stats upload it once served is gone, ADR 0016); it stays
	// for whoever wants to react to a round's end.
	OnRoundEnd func(delegationID string)
	// OnRoundStart, when set, is told (on its own goroutine) that a round
	// of the delegation started and its open record was written. Nothing
	// sets it today either; kept for the same future use.
	OnRoundStart func(delegationID string)
	// ReworkLimit overrides DefaultReworkLimit when above zero.
	ReworkLimit int
	// ToolHook, when set, is the shell command an engine that can hook its
	// tool calls runs before each of them, for one delegation and role
	// (pretool.go). Empty or unset, no hook is installed.
	ToolHook func(delegationID, role string) string
	// LoopCancel turns on phase two of loop detection for implementer
	// rounds: a round whose loop signal reaches twice its threshold is ended
	// as failed. Off, those signals are only recorded. An explore round's
	// repeated read ends it at the first threshold independently of this
	// switch.
	LoopCancel bool
	// MaxConcurrentRounds caps the rounds under way on the machine; zero
	// means DefaultMaxConcurrentRounds (ADR 0012).
	MaxConcurrentRounds int
}

// Request is one round asked for. A `start` is an implementer's `send`.
type Request struct {
	DelegationID string
	Role         string
	// Message is what the main session wrote: the task, the review or the
	// acceptance text, put into the role's template.
	Message string
	// Fresh asks for a new session even where one could be continued.
	Fresh bool
	// Explore makes the round an explore round: the implementer reads the
	// code and reports back, read-only, on a session of its own; the round
	// fails when the workspace changed under it.
	Explore bool
	// Readback makes the round a readback round (ADR 0007): the implementer
	// reads the code and answers what it understood, its plan and its
	// questions, on its usual session; the round fails when the workspace
	// changed under it.
	Readback bool
	// KeepRunning lets the round finish when the caller goes away.
	KeepRunning bool
	// TimeoutMinutes is this round's own limit; zero uses the effective
	// limit of the role's settings.
	TimeoutMinutes int
	// RequestID is minted by the caller; the same id gets the same round.
	RequestID string
	// Source is set when the command came in online — the cloud session and
	// the steering grant behind it. A local round keeps it nil.
	Source *Source
	// CommanderHost is the interface host the main session inherited from
	// its environment, "" when it inherited none.
	CommanderHost string
	// CommanderModel is the model the main session inherited from its
	// environment, "" when it inherited none. When it cannot be read because
	// an alias's resolving variable is missing, CommanderModelAlias and
	// CommanderModelAliasVariable say which they are.
	CommanderModel              string
	CommanderModelAlias         string
	CommanderModelAliasVariable string
	// CommanderSession is the Claude Code session the command ran in, ""
	// outside one: the spans report reads its transcript (ADR 0011).
	CommanderSession string

	// LockedMergedWarning and LockedBriefWarnings are facts known when the
	// round was accepted. They ride the request so the round's final result
	// still says what the acceptance said even when the registry changes
	// while it runs.
	LockedMergedWarning string
	LockedBriefWarnings []string

	// resume is the record of a round an earlier bridge left waiting for
	// the usage budget; the round goes on from it (ADR 0008).
	resume *Run
}

func (r Request) problem() error {
	switch {
	case !ValidID(r.DelegationID):
		return ErrBadID
	case !IsDelegatedRole(r.Role):
		return fmt.Errorf("「%s」不是可以委托的角色", r.Role)
	case strings.TrimSpace(r.RequestID) == "":
		return ErrNoRequestID
	case r.Message == "":
		return ErrNoMessage
	case r.TimeoutMinutes != 0 && r.TimeoutMinutes < MinTimeoutMinutes:
		return ErrTimeoutOverride
	case r.Fresh && r.Role != RoleImplementer:
		return ErrFreshRole
	case r.Explore && r.Role != RoleImplementer:
		return ErrExploreRole
	case r.Readback && r.Role != RoleImplementer:
		return ErrReadbackRole
	case r.Readback && r.Explore:
		return ErrReadbackExplore
	}
	return nil
}

// Ticket is a round as its caller holds it.
type Ticket struct{ j *job }

// Number is the round's number in the delegation.
func (t *Ticket) Number() int { return t.j.number }

// Role is the role that runs the round.
func (t *Ticket) Role() string { return t.j.req.Role }

// LockedBriefWarnings are the advisory brief-gate lines known when the round
// was accepted. The acceptance and the round's final result share this same
// snapshot even when the registry changes while the round runs.
func (t *Ticket) LockedBriefWarnings() []string {
	return append([]string(nil), t.j.req.LockedBriefWarnings...)
}

// Done is closed once the round is over and Result is set.
func (t *Ticket) Done() <-chan struct{} { return t.j.done }

// Finished tells whether the round is over.
func (t *Ticket) Finished() bool { return t.j.isFinished() }

// Watch returns the lines of the round — those that already went out and
// those still to come — and closes when the round is over or when the caller
// runs the function it returns. A watcher that stops reading loses lines; the
// round never waits for one.
func (t *Ticket) Watch() (<-chan Event, func()) { return t.j.hub.watch() }

// Result is what the round came to. It is set once Done is closed.
func (t *Ticket) Result() Result {
	t.j.mu.Lock()
	defer t.j.mu.Unlock()
	return t.j.result
}

// Release tells the round that its caller went away before the end, and
// what it said on its way out. Unless the caller asked to keep it running, a
// queued round is cancelled and a running one is asked to stop, with a reason
// that says which way the caller went.
func (t *Ticket) Release(keepRunning bool, why LeaveCause) {
	j := t.j
	j.mu.Lock()
	kept := j.kept
	j.mu.Unlock()
	if keepRunning || kept || j.isFinished() {
		return
	}
	if j.m.dequeue(j) {
		j.m.interrupt(j, StatusCancelled, why.reason(false))
		return
	}
	j.askCancel(why.reason(true))
}

// CurrentRound is the round that is running at the moment of a snapshot.
type CurrentRound struct {
	Run       int     `json:"run"`
	Role      string  `json:"role"`
	Status    string  `json:"status"`
	Source    *Source `json:"source,omitempty"`
	ElapsedMs int64   `json:"elapsedMs"`
	LimitMs   int64   `json:"limitMs"`
	// ResumeAt is set while the round waits for the usage budget.
	ResumeAt *time.Time `json:"resumeAt,omitempty"`
	// Note says what the round waits for, when it waits for another one.
	Note string `json:"note,omitempty"`
}

// RoundRow is one round of the history a snapshot carries.
type RoundRow struct {
	Run               int     `json:"run"`
	Role              string  `json:"role"`
	Status            string  `json:"status"`
	Source            *Source `json:"source,omitempty"`
	ElapsedMs         int64   `json:"elapsedMs"`
	Verdict           *string `json:"verdict"`
	Engine            string  `json:"engine,omitempty"`
	IdentitySource    string  `json:"identitySource,omitempty"`
	FilesChangedCount int     `json:"filesChangedCount"`
	DeniedCount       int     `json:"deniedCount"`
	// Problems are what the round ran into (problems.go).
	Problems []Problem `json:"problems,omitempty"`
}

// Snapshot is what `delegate status --id` prints: the delegation, the round
// that is running now if any, and every round so far.
type Snapshot struct {
	DelegationID string `json:"delegationId"`
	Workspace    string `json:"workspace"`
	Branch       string `json:"branch"`
	// RecordDir is where the records of this delegation live.
	RecordDir string `json:"recordDir"`
	// Current is the running round, or null when none is running.
	Current      *CurrentRound `json:"current"`
	RecentEvents []string      `json:"recentEvents"`
	FilesChanged []string      `json:"filesChanged"`
	// FilesChangedCount and FilesChangedTruncated say how large the list of
	// changed files really was.
	FilesChangedCount     int             `json:"filesChangedCount"`
	FilesChangedTruncated bool            `json:"filesChangedTruncated,omitempty"`
	CommandsDenied        []DeniedCommand `json:"commandsDenied"`
	LastAssistantText     string          `json:"lastAssistantText"`
	Rounds                []RoundRow      `json:"rounds"`
	// ReviewSuggestions are the suggestions of the latest reviewer round,
	// flattened and cut for one-line reading. They are local CLI output only.
	ReviewSuggestions []Suggestion `json:"reviewSuggestions,omitempty"`
	// Gate is the rework gate: failed checks in a row, and whether
	// implementer rounds are held until a person unlocks on the web.
	Gate *Gate `json:"gate,omitempty"`
	// Queued says why a queued round of the delegation has not started.
	Queued string `json:"queued,omitempty"`
	// ChangeOverlaps are the display-only intersections of changed files
	// between this running delegation and the others in the same source
	// repositories (ADR 0018).
	ChangeOverlaps []ChangeOverlap `json:"changeOverlaps,omitempty"`
	// LockedMergedWarning is the post-merge locked-decision mark (ADR 0018).
	LockedMergedWarning string `json:"lockedMergedWarning,omitempty"`
	// LockedMergedNote says when the post-merge evidence cannot be recomputed.
	LockedMergedNote string `json:"lockedMergedNote,omitempty"`
}

// Manager runs the delegated rounds of one bridge. Rounds of one delegation
// run one at a time, in the order they came; rounds of different delegations
// run side by side, up to the machine cap (ADR 0012). Each runs on a session of its own, with its record on this
// machine and its result handed to whoever asked. Every session it starts is
// local-only; nothing a delegated session says leaves this machine.
type Manager struct {
	opt    Options
	models *ModelCache

	// submitMu serialises the numbering of rounds.
	submitMu sync.Mutex

	mu      sync.Mutex
	started bool
	queue   []*job
	// running holds the rounds under way, at most one per lane.
	running map[*job]bool
	// retained holds the implementer session each lane may continue.
	retained map[string]*retainedSession
	// verifying holds the verify slot of each project (verifyKey).
	verifying map[string]chan struct{}
	// probes holds the role configurations that passed the first-use check.
	probes map[string]bool
	// index maps "<delegation id>/<requestId>" to the round it produced.
	index  map[string]*job
	order  []string
	owners map[string]*job
	// local holds every session id this manager started in this bridge run.
	local map[string]bool

	stopOnce sync.Once
	stopped  chan struct{}
	wake     chan struct{}
	wg       sync.WaitGroup
}

// retainedSession is the implementer session a later round may continue.
type retainedSession struct {
	delegationID string
	sessionID    string
	// key is the role configuration the session runs under.
	key   string
	usage Usage
	// at is when the session was kept; the oldest goes first when the
	// machine keeps too many.
	at time.Time
}

// NewManager wires a Manager. It does not start anything.
func NewManager(opt Options) (*Manager, error) {
	var missing []string
	switch {
	case opt.Store == nil:
		missing = append(missing, "store")
	case opt.Sessions == nil:
		missing = append(missing, "sessions")
	case opt.PullConfig == nil:
		missing = append(missing, "config pull")
	case len(opt.Engines) == 0:
		missing = append(missing, "engines")
	case opt.Decide == nil:
		missing = append(missing, "policy")
	case opt.Hooks == nil:
		missing = append(missing, "git hooks")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("delegation manager is not wired: no %s", strings.Join(missing, ", "))
	}
	return &Manager{
		opt:      opt,
		models:   &ModelCache{},
		probes:   map[string]bool{},
		index:    map[string]*job{},
		owners:   map[string]*job{},
		running:  map[*job]bool{},
		retained: map[string]*retainedSession{},
		local:    map[string]bool{},
		stopped:  make(chan struct{}),
		wake:     make(chan struct{}, 1),
	}, nil
}

// Start marks what an earlier bridge left behind and begins running rounds.
// A sweep that fails is returned for the log; the manager starts regardless,
// and the sweep runs again on the next start. A manager starts once: one that
// was stopped refuses, and never takes a round it could not run.
func (m *Manager) Start() error {
	_, sweepErr := m.opt.Store.SweepInterrupted(time.Now())
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.stopped:
		return ErrStopped
	default:
	}
	if !m.started {
		if err := m.resumePaused(); err != nil && sweepErr == nil {
			sweepErr = err
		}
		m.started = true
		m.wg.Add(1)
		go m.work()
	}
	return sweepErr
}

// Stop ends every round that has not finished — interrupted, with its session
// closed — and waits StopWait for the running one to write its record. The
// bridge closes whatever is left after that.
func (m *Manager) Stop() {
	m.mu.Lock()
	m.started = false
	queued := m.queue
	m.queue = nil
	running := m.runningRounds()
	m.mu.Unlock()

	m.stopOnce.Do(func() { close(m.stopped) })
	for _, j := range queued {
		if j.req.resume != nil {
			// A round an earlier bridge left waiting for the budget still
			// waits: its record stays paused for the next start (ADR 0008).
			j.mu.Lock()
			res := j.pausedRes
			j.mu.Unlock()
			j.finish(res)
			continue
		}
		m.interrupt(j, StatusInterrupted, reasonNeverRan)
	}
	for _, j := range running {
		j.askCancel("bridge 正在停止，这一轮被中断")
	}
	waited := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(StopWait):
	}

	m.mu.Lock()
	retained := m.retained
	m.retained = map[string]*retainedSession{}
	m.mu.Unlock()
	for _, kept := range retained {
		m.closeSession(kept.sessionID)
	}
}

// Submit queues a round and returns at once. The same requestId on the same
// delegation never runs twice: a retry gets the round the first request
// produced, or the one that is still on its way.
func (m *Manager) Submit(req Request) (*Ticket, error) {
	if err := req.problem(); err != nil {
		return nil, err
	}
	key := req.DelegationID + "/" + req.RequestID
	m.submitMu.Lock()
	defer m.submitMu.Unlock()

	m.mu.Lock()
	alive, known := m.started, m.index[key]
	m.mu.Unlock()
	if !alive {
		return nil, ErrStopped
	}
	if known != nil {
		return &Ticket{known}, nil
	}

	d, err := m.opt.Store.Load(req.DelegationID)
	if err != nil {
		return nil, err
	}
	if d.ArchivedAt != nil {
		return nil, ErrArchived
	}
	run, err := m.opt.Store.FindRequest(req.DelegationID, req.RequestID)
	switch {
	case err == nil:
		return m.replayed(req, run)
	case !errors.Is(err, ErrNotFound):
		return nil, fmt.Errorf("委托记录读不了：%w", err)
	}
	m.mu.Lock()
	paused, resumeAt := m.pausedRound(req.DelegationID)
	m.mu.Unlock()
	if paused != nil {
		return nil, &QuotaPausedError{Run: paused.number, ResumeAt: resumeAt}
	}
	runs, err := m.opt.Store.Runs(req.DelegationID)
	if err != nil {
		return nil, fmt.Errorf("委托记录读不了：%w", err)
	}
	criteria, briefWarnings, err := m.checkBrief(&d, req, runs)
	if err != nil {
		return nil, err
	}
	lockedMark := postmergeLockedMarkOf(d, m.opt.Store)
	req.LockedMergedWarning = lockedMark.Warning
	addMergedTips(&d, lockedMark.resolvedTips)
	req.LockedBriefWarnings = briefWarnings
	if req.Role == RoleImplementer && !req.Explore && !req.Readback {
		if g := gateOf(d, runs, m.reworkLimit()); g.Blocked {
			return nil, &GateError{Gate: g}
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.started {
		return nil, ErrStopped
	}
	if known := m.index[key]; known != nil {
		return &Ticket{known}, nil
	}
	lane := laneOf(d)
	if m.waiting(lane) >= QueueLimit {
		return nil, ErrQueueFull
	}
	nextRun := d.MaxRun + 1
	for _, run := range runs {
		if run.Number >= nextRun {
			nextRun = run.Number + 1
		}
	}
	d.MaxRun = nextRun
	d.Criteria = criteria
	// The session of the commander that asked for the round joins the
	// delegation's sessions, oldest first, once (ADR 0011).
	if req.CommanderSession != "" && !slices.Contains(d.CommanderSessions, req.CommanderSession) {
		d.CommanderSessions = append(d.CommanderSessions, req.CommanderSession)
	}
	if err := m.opt.Store.Save(d); err != nil {
		return nil, fmt.Errorf("委托记录写不了：%w", err)
	}
	j := newJob(m, req, d.MaxRun)
	j.lane = lane
	j.locks = locksOf(d)
	if err := m.opt.Store.SaveRun(j.row(StatusQueued, "")); err != nil {
		return nil, fmt.Errorf("这一轮的记录写不了：%w", err)
	}
	m.queue = append(m.queue, j)
	m.remember(key, j)
	m.signal()
	return &Ticket{j}, nil
}

// checkBrief holds the message to the brief check (ADR 0007) and answers the
// criteria the delegation keeps once the round is taken, plus the warnings
// that passed the deterministic locked-decision gate. A refused message is
// counted on the delegation and nothing else happens.
func (m *Manager) checkBrief(d *Delegation, req Request, runs []Run) ([]BriefCriterion, []string, error) {
	kind := BriefKindOf(req)
	b := ParseBrief(req.Message)
	frozen := d.Criteria
	if len(frozen) == 0 {
		frozen = nil
	}
	problems := CheckBrief(kind, b, frozen)
	readbacks, readOK := 0, false
	for _, run := range runs {
		if run.Readback {
			readbacks++
			if run.Status == StatusCompleted {
				readOK = true
			}
		}
	}
	switch {
	case kind == BriefReadback && readbacks >= MaxReadbacks:
		problems = append(problems, fmt.Sprintf("这个委托已经复述了 %d 轮，不能再复述：理解还对不上，停下来把分歧原样告诉用户，问清楚再继续", readbacks))
	case kind == BriefImplementer && frozen == nil && (d.Readback || len(b.Live()) >= ReadbackThreshold):
		why := "这个委托建立时定了先复述（init --readback）"
		if !d.Readback {
			why = fmt.Sprintf("这条说明有 %d 条标准（%d 条及以上算大任务）", len(b.Live()), ReadbackThreshold)
		}
		if !readOK {
			problems = append(problems, why+"，第一轮实现之前要先有一轮完成的复述：用 send --role implementer --readback（或 start --readback）发同样的说明")
		} else if !b.has(SectionReadbackOK) {
			problems = append(problems, why+"，第一轮实现的说明要带【"+SectionReadbackOK+"】，后面一句话写确认了什么")
		}
	}
	var briefWarnings []string
	if kind == BriefImplementer {
		lockedProblems, warnings := checkLockedBriefGate(*d, b)
		problems = append(problems, lockedProblems...)
		briefWarnings = warnings
	}
	if len(problems) > 0 {
		d.BriefRefusals++
		if err := m.opt.Store.Save(*d); err != nil {
			return nil, nil, fmt.Errorf("委托记录写不了：%w", err)
		}
		return nil, nil, &BriefError{Kind: kind, Problems: problems, DelegationID: d.ID}
	}
	switch {
	case frozen != nil:
		return MergeFrozen(frozen, b.Criteria), briefWarnings, nil
	case kind == BriefImplementer:
		return append([]BriefCriterion(nil), b.Criteria...), briefWarnings, nil
	}
	return nil, nil, nil
}

// replayed answers a requestId that was seen before. The round is never run
// again: its record is returned as it is, or — when a bridge that is gone
// left it unfinished — marked interrupted first.
func (m *Manager) replayed(req Request, run Run) (*Ticket, error) {
	alreadyFinished := run.Finished
	if !run.Finished {
		now := time.Now()
		run.Status = StatusInterrupted
		run.Reason = reasonInterrupted
		run.EndedAt = &now
		run.Finished = true
		if err := m.opt.Store.SaveRun(run); err != nil {
			return nil, fmt.Errorf("这一轮的记录写不了：%w", err)
		}
	}
	j := newJob(m, req, run.Number)
	j.skipEndLog = alreadyFinished
	j.finish(fitResult(Hidden(m.opt.Store, m.resultOf(run))))
	m.mu.Lock()
	m.remember(req.DelegationID+"/"+req.RequestID, j)
	m.mu.Unlock()
	return &Ticket{j}, nil
}

// Cancel stops the rounds of a delegation that have not ended: the queued
// ones at once, the running one by asking its session to stop. It returns the
// numbers of the rounds it touched, lowest first.
func (m *Manager) Cancel(delegationID string) []int {
	if !ValidID(delegationID) {
		return nil
	}
	m.mu.Lock()
	var kept, dropped []*job
	for _, j := range m.queue {
		if j.req.DelegationID == delegationID {
			dropped = append(dropped, j)
		} else {
			kept = append(kept, j)
		}
	}
	m.queue = kept
	current := m.runningOf(delegationID)
	m.mu.Unlock()

	runs := make([]int, 0, len(dropped)+1)
	for _, j := range dropped {
		runs = append(runs, j.number)
	}
	for _, j := range dropped {
		m.interrupt(j, StatusCancelled, "排队时被取消")
	}
	if current != nil && !current.isFinished() {
		current.askCancel("被 cancel 命令取消")
		runs = append(runs, current.number)
	}
	// The running round has the lowest number of all; a caller prints them
	// in the order given.
	sort.Ints(runs)
	return runs
}

// Follow returns the live lines of the delegation's running round and that
// round's number, with a function that ends the watching. ok is false when no
// round of the delegation is running.
func (m *Manager) Follow(delegationID string) (<-chan Event, func(), int, bool) {
	m.mu.Lock()
	j := m.runningOf(delegationID)
	m.mu.Unlock()
	if j == nil {
		return nil, nil, 0, false
	}
	lines, release := j.hub.watch()
	return lines, release, j.number, true
}

// Running returns the number of the delegation's running round, or 0.
func (m *Manager) Running(delegationID string) int {
	m.mu.Lock()
	j := m.runningOf(delegationID)
	m.mu.Unlock()
	if j == nil || j.isFinished() {
		return 0
	}
	return j.number
}

// Owned tells whether a session id belongs to this manager: one it is
// watching now or one it started earlier in this bridge run.
func (m *Manager) Owned(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.owners[sessionID] != nil || m.local[sessionID]
}

// HandleSessionMessage takes what a delegated session reports. It is called
// from the adapter's reader, so it never blocks: the message is queued for
// the round that owns the session, and dropped when no round does.
func (m *Manager) HandleSessionMessage(sessionID string, msg protocol.Message) {
	m.mu.Lock()
	j := m.owners[sessionID]
	retained := m.retainedLane(sessionID) != ""
	m.mu.Unlock()
	switch {
	case j != nil:
		j.push(sessionID, msg)
	case retained && processEnded(msg):
		// The retained session's process is gone; its slot is given up.
		go m.dropRetained(sessionID)
	}
}

// Snapshot returns the state of a delegation at this moment.
func (m *Manager) Snapshot(delegationID string) (Snapshot, error) {
	d, err := m.opt.Store.Load(delegationID)
	if err != nil {
		return Snapshot{}, err
	}
	runs, err := m.opt.Store.Runs(delegationID)
	if err != nil {
		return Snapshot{}, err
	}

	m.mu.Lock()
	j := m.runningOf(delegationID)
	var view liveView
	if j != nil {
		view = j.view()
	}
	queued := m.queueNote(delegationID)
	m.mu.Unlock()

	lockedMark := postmergeLockedMarkOf(d, m.opt.Store)
	snap := Snapshot{
		DelegationID:        d.ID,
		Workspace:           d.Workspace,
		Branch:              d.Branch,
		RecordDir:           m.opt.Store.Dir(delegationID),
		RecentEvents:        []string{},
		FilesChanged:        []string{},
		CommandsDenied:      []DeniedCommand{},
		Rounds:              make([]RoundRow, 0, len(runs)),
		Queued:              queued,
		LockedMergedWarning: lockedMark.Warning,
		LockedMergedNote:    lockedMark.Note,
	}
	gate := gateOf(d, runs, m.reworkLimit())
	snap.Gate = &gate
	for _, run := range runs {
		snap.Rounds = append(snap.Rounds, RoundRow{
			Run:               run.Number,
			Role:              run.Role,
			Status:            run.Status,
			Source:            run.Source,
			ElapsedMs:         run.ElapsedMs,
			Verdict:           run.Verdict,
			Engine:            run.Engine,
			IdentitySource:    run.IdentitySource,
			FilesChangedCount: atLeast(run.FilesChangedCount, len(run.FilesChanged)),
			DeniedCount:       atLeast(run.CommandsDeniedCount, len(run.CommandsDenied)),
			Problems:          run.Problems,
		})
	}
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].Role == RoleReviewer {
			snap.ReviewSuggestions = StatusSuggestions(runs[i].Suggestions)
			break
		}
	}
	if j != nil {
		snap.Current = &CurrentRound{
			Run: j.number, Role: j.req.Role, Status: view.status, Source: j.req.Source,
			ElapsedMs: time.Since(view.started).Milliseconds(), LimitMs: view.limitMs,
			ResumeAt: view.resumeAt, Note: view.note,
		}
		snap.RecentEvents = orEmptyList(view.recent)
		snap.CommandsDenied = orEmptyDenied(view.denied)
		snap.LastAssistantText = view.lastText
	} else if len(runs) > 0 {
		last := runs[len(runs)-1]
		if events, err := m.opt.Store.ReadEvents(delegationID, last.Number); err == nil {
			snap.RecentEvents = lastLines(events)
		}
		snap.CommandsDenied = orEmptyDenied(last.CommandsDenied)
		snap.LastAssistantText = last.FinalMessage
	}
	if files, err := d.ChangedFiles(); err == nil {
		// The count is of every file; the list itself keeps the first ones.
		snap.FilesChangedCount = len(files)
		if len(files) > MaxFilesChanged {
			files = files[:MaxFilesChanged]
			snap.FilesChangedTruncated = true
		}
		snap.FilesChanged = orEmptyList(files)
	}
	return Hidden(m.opt.Store, snap), nil
}

// lastLines returns the last lines of a round's events, oldest first.
func lastLines(events []Event) []string {
	var lines []string
	for _, ev := range events {
		if ev.Line != "" {
			lines = append(lines, ev.Line)
		}
	}
	if len(lines) > RecentLines {
		lines = lines[len(lines)-RecentLines:]
	}
	return orEmptyList(lines)
}

// orEmptyList returns a copy of items that reads as an empty list, never as a
// null, in the result of a command.
func orEmptyList(items []string) []string {
	out := make([]string, 0, len(items))
	return append(out, items...)
}

func orEmptyProblems(items []Problem) []Problem {
	if items == nil {
		return []Problem{}
	}
	return items
}

func orEmptyDenied(items []DeniedCommand) []DeniedCommand {
	out := make([]DeniedCommand, 0, len(items))
	return append(out, items...)
}

// atLeast returns n, or the length of what was kept when n was never set.
func atLeast(n, kept int) int {
	if n >= kept {
		return n
	}
	return kept
}

func processEnded(msg protocol.Message) bool {
	return msg.Type == protocol.MessageTypeStatus && msg.Meta["exit_code"] != nil
}

// work hands the queued rounds out: each lane runs its rounds one at a time,
// in the order they came, and different lanes run side by side as long as
// the machine cap leaves room.
func (m *Manager) work() {
	defer m.wg.Done()
	for {
		m.mu.Lock()
		j := m.next()
		if j == nil {
			m.mu.Unlock()
			select {
			case <-m.wake:
			case <-m.stopped:
				return
			}
			continue
		}
		m.running[j] = true
		m.wg.Add(1)
		m.mu.Unlock()
		go m.runRound(j)
	}
}

// next takes the first queued round whose locks are all free out of the
// queue. A round never passes an earlier one that wants one of its locks, so
// a project's rounds and the rounds touching a shared sibling repository keep
// their order. A full machine hands out nothing. Called with m.mu held.
func (m *Manager) next() *job {
	if m.active() >= m.maxConcurrent() {
		for _, j := range m.queue {
			j.fullWait = true
		}
		return nil
	}
	busy := map[string]bool{}
	for j := range m.running {
		for _, k := range j.lockKeys() {
			busy[k] = true
		}
	}
	for i, j := range m.queue {
		keys := j.lockKeys()
		free := true
		for _, k := range keys {
			if busy[k] {
				free = false
				break
			}
		}
		if !free {
			for _, k := range keys {
				busy[k] = true
			}
			continue
		}
		m.queue = append(m.queue[:i:i], m.queue[i+1:]...)
		return j
	}
	return nil
}

// lockKeys are the locks a round holds while it runs: its lane and every
// repository it changes besides its own.
func (j *job) lockKeys() []string {
	return append([]string{j.lane}, j.locks...)
}

// locksOf names the repositories of a project delegation that other projects
// may share — its siblings — so only one delegation changes each at a time
// (ADR 0005). Submodules are part of their parent's checkout and covered by
// the lane.
func locksOf(d Delegation) []string {
	var out []string
	for _, r := range d.Repos {
		if r.Kind == workspace.KindSibling && r.SourceRepo != "" {
			out = append(out, "sibling:"+filepath.Clean(r.SourceRepo))
		}
	}
	return out
}

func (m *Manager) runRound(j *job) {
	defer m.wg.Done()
	j.mu.Lock()
	j.queued = false
	if !j.finished {
		j.seen.status = StatusRunning
		j.seen.started = time.Now()
	}
	j.mu.Unlock()

	logger.Info("[%s] round start id=%s run=%d role=%s", logger.ModDelegation, j.req.DelegationID, j.number, j.req.Role)
	m.run(j)

	m.mu.Lock()
	delete(m.running, j)
	m.mu.Unlock()
	m.signal()
}

// runningOf returns the delegation's round under way, or nil. Called with
// m.mu held.
func (m *Manager) runningOf(delegationID string) *job {
	for j := range m.running {
		if j.req.DelegationID == delegationID {
			return j
		}
	}
	return nil
}

// runningRounds lists the rounds under way. Called with m.mu held.
func (m *Manager) runningRounds() []*job {
	out := make([]*job, 0, len(m.running))
	for j := range m.running {
		out = append(out, j)
	}
	return out
}

// waiting counts the queued rounds of a lane. Called with m.mu held.
func (m *Manager) waiting(lane string) int {
	n := 0
	for _, j := range m.queue {
		if j.lane == lane {
			n++
		}
	}
	return n
}

// laneOf names the lane a delegation's rounds run in: the delegation itself.
// Each delegation has a workspace and branch of its own, so two delegations
// of one project do not get in each other's way (ADR 0012); what they do
// share is held apart elsewhere — sibling repositories by their locks, the
// budget by the identity wait, verify commands by the project's slot.
func laneOf(d Delegation) string {
	return "delegation:" + d.ID
}

func (m *Manager) run(j *job) {
	defer m.rescue(j)
	newRunner(m, j).round()
}

// rescue ends a round whose goroutine did not come back on its own, so one
// broken round cannot hold up the queue for good.
func (m *Manager) rescue(j *job) {
	if v := recover(); v != nil {
		m.interrupt(j, StatusFailed, fmt.Sprintf("这一轮异常结束：%v", v))
	}
}

// dequeue takes a round out of the queue. It reports false when the round is
// not waiting there any more.
func (m *Manager) dequeue(j *job) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, waiting := range m.queue {
		if waiting == j {
			m.queue = append(m.queue[:i], m.queue[i+1:]...)
			return true
		}
	}
	return false
}

// interrupt ends a round without running it further: its sessions are
// closed, its record is written as over, and whoever watches sees the lines
// that close it. A round that is already over is left as it is.
func (m *Manager) interrupt(j *job, status, reason string) {
	if j.isFinished() {
		return
	}
	m.closeOwned(j)
	run, err := m.opt.Store.LoadRun(j.req.DelegationID, j.number)
	if err != nil {
		run = j.row(status, reason)
	} else {
		now := time.Now()
		run.Status, run.Reason, run.EndedAt, run.Finished = status, reason, &now, true
		if run.StartedAt != nil {
			run.ElapsedMs = now.Sub(*run.StartedAt).Milliseconds()
		}
	}
	stream := newEventStream(j.req.Role, "", time.Now(), func(ev Event) {
		// The lines are written while the record still says the round is open.
		_ = m.opt.Store.AppendEvent(j.req.DelegationID, j.number, ev)
		j.hub.publish(m.opt.Store.Hide(ev))
	})
	stream.Header(j.req.DelegationID, j.number, unknownModel, 0)
	stream.Reason(reason)
	stream.Foot(j.number, status)
	_ = m.opt.Store.SaveRun(run)
	j.finish(fitResult(Hidden(m.opt.Store, m.resultOf(run))))
}

func (m *Manager) signal() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// remember keeps a requestId for the retries of this bridge run.
func (m *Manager) remember(key string, j *job) {
	m.index[key] = j
	m.order = append(m.order, key)
	for len(m.order) > indexLimit {
		oldest := m.order[0]
		m.order = m.order[1:]
		if earlier := m.index[oldest]; earlier != nil && earlier.isFinished() {
			delete(m.index, oldest)
		}
	}
}

// own makes the round the one that receives the session's messages. It is
// called before the session exists: a session reports while it starts.
func (m *Manager) own(sessionID string, j *job) {
	m.mu.Lock()
	m.owners[sessionID] = j
	m.local[sessionID] = true
	m.mu.Unlock()
}

func (m *Manager) disown(sessionID string) {
	m.mu.Lock()
	delete(m.owners, sessionID)
	m.mu.Unlock()
}

// closeSession stops a session of this manager; one that is already gone is
// not an error.
func (m *Manager) closeSession(sessionID string) {
	m.disown(sessionID)
	_ = m.opt.Sessions.Stop(sessionID)
}

// closeOwned stops every session the round still owns.
func (m *Manager) closeOwned(j *job) {
	m.mu.Lock()
	var ids []string
	for sid, owner := range m.owners {
		if owner == j {
			ids = append(ids, sid)
		}
	}
	m.mu.Unlock()
	for _, sid := range ids {
		m.closeSession(sid)
	}
}

// claim settles who uses the lane's retained implementer session. A round of
// the implementer that continues the same delegation under the same
// configuration may take it unless it asked for a fresh session; any other
// round of the lane — another delegation, another role, --fresh — takes the
// slot away. The session found there is returned as stale for the caller to
// close. After the call the slot is empty: the round that took the session
// puts it back when it ends.
func (m *Manager) claim(lane, delegationID, key string, reuse bool) (sid, staleID string, base Usage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	retained := m.retained[lane]
	delete(m.retained, lane)
	if retained == nil {
		return "", "", Usage{}
	}
	if reuse && retained.delegationID == delegationID && retained.key == key {
		return retained.sessionID, "", retained.usage
	}
	return "", retained.sessionID, Usage{}
}

// retain keeps an implementer session for the lane's round after this one. It
// is the only retained session of the lane. The machine keeps at most as many
// as it runs rounds at once (ADR 0012): past that, the session kept longest
// ago is closed, and its delegation opens a new one next time.
func (m *Manager) retain(lane, delegationID, sessionID, key string, usage Usage) {
	m.mu.Lock()
	var closing []string
	if earlier := m.retained[lane]; earlier != nil && earlier.sessionID != sessionID {
		closing = append(closing, earlier.sessionID)
	}
	m.retained[lane] = &retainedSession{delegationID: delegationID, sessionID: sessionID, key: key, usage: usage, at: time.Now()}
	for len(m.retained) > m.maxConcurrent() {
		oldest := ""
		for l, kept := range m.retained {
			if l != lane && (oldest == "" || kept.at.Before(m.retained[oldest].at)) {
				oldest = l
			}
		}
		if oldest == "" {
			break
		}
		closing = append(closing, m.retained[oldest].sessionID)
		delete(m.retained, oldest)
	}
	m.mu.Unlock()
	for _, id := range closing {
		m.closeSession(id)
	}
}

// retainedLane names the lane that keeps the session, or "". Called with m.mu
// held.
func (m *Manager) retainedLane(sessionID string) string {
	for lane, kept := range m.retained {
		if kept.sessionID == sessionID {
			return lane
		}
	}
	return ""
}

func (m *Manager) dropRetained(sessionID string) {
	m.mu.Lock()
	lane := m.retainedLane(sessionID)
	if lane != "" {
		delete(m.retained, lane)
	}
	m.mu.Unlock()
	if lane != "" {
		m.closeSession(sessionID)
	}
}

func (m *Manager) probed(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return key != "" && m.probes[key]
}

func (m *Manager) markProbed(key string) {
	if key == "" {
		return
	}
	m.mu.Lock()
	m.probes[key] = true
	m.mu.Unlock()
}

// rememberConfig teaches the record store which values never reach a file:
// the credentials of every profile in the config — under the names the
// profile's engine knows — and any other value long enough to be one under a
// name the engine does not know. A value that was a credential earlier in
// this bridge run stays closed: a session that was started with it may still
// have it in what it says.
func (m *Manager) rememberConfig(cfg *Config) {
	values := m.opt.Store.HiddenValues()
	for role, p := range cfg.Profiles {
		row, _ := cfg.Settings.Role(role)
		values = append(values, secretsOf(m.opt.Engines[row.Engine], p.Env)...)
	}
	// Named profiles answer a local file's names (ADR 0019); their values
	// are credentials exactly as a role-keyed profile's. The map is keyed by
	// name, so the roles that selected a name show which engine's credential
	// names count.
	for _, row := range cfg.Settings.Roles {
		if row.Identity.Kind != IdentityProfile || row.Identity.Name == "" {
			continue
		}
		if p, ok := cfg.NamedProfiles[row.Identity.Name]; ok {
			values = append(values, secretsOf(m.opt.Engines[row.Engine], p.Env)...)
		}
	}
	m.opt.Store.SetRedactor(NewRedactor(values))
}

// rememberLocalEnv does for the env of a local config source what
// rememberConfig does for a profile's: its credentials never reach a file.
func (m *Manager) rememberLocalEnv(eng engine.Engine, env map[string]string) {
	if len(env) == 0 {
		return
	}
	values := append(m.opt.Store.HiddenValues(), secretsOf(eng, env)...)
	m.opt.Store.SetRedactor(NewRedactor(values))
}

// secretsOf picks the values of an env that must never reach a file: those
// under a credential name the engine knows, and any other value long enough
// to be one, except a model name.
func secretsOf(eng engine.Engine, env map[string]string) []string {
	credentials := map[string]bool{}
	if eng != nil {
		for _, name := range eng.CredentialNames() {
			credentials[name] = true
		}
	}
	var values []string
	for name, value := range env {
		switch {
		case value == "":
		case credentials[name]:
			values = append(values, value)
		case strings.HasSuffix(name, "_MODEL"):
		case utf8.RuneCountInString(value) >= secretRunes:
			values = append(values, value)
		}
	}
	return values
}

// resultOf rebuilds the result a caller gets for a round that is over.
func (m *Manager) resultOf(run Run) Result {
	res := Result{
		DelegationID:            run.DelegationID,
		Run:                     run.Number,
		Role:                    run.Role,
		Status:                  run.Status,
		AuthKind:                run.AuthKind,
		Session:                 run.Session,
		FinalMessage:            run.FinalMessage,
		FinalMessageTruncated:   utf8.RuneCountInString(run.FinalMessage) < run.FinalMessageLen,
		FilesChanged:            orEmptyList(run.FilesChanged),
		FilesChangedCount:       atLeast(run.FilesChangedCount, len(run.FilesChanged)),
		FilesChangedTruncated:   run.FilesChangedTruncated,
		CommandsDenied:          orEmptyDenied(run.CommandsDenied),
		CommandsDeniedCount:     atLeast(run.CommandsDeniedCount, len(run.CommandsDenied)),
		CommandsDeniedTruncated: run.CommandsDeniedCount > len(run.CommandsDenied),
		Source:                  run.Source,
		Usage:                   run.Usage,
		Notices:                 run.Notices,
		Verdict:                 run.Verdict,
		Criteria:                run.Criteria,
		VerdictNote:             run.VerdictNote,
		Escalations:             run.Escalations,
		EscalationNote:          run.EscalationNote,
		Suggestions:             run.Suggestions,
		TestsTouched:            run.TestsTouched,
		LockedTouched:           run.LockedTouched,
		Details:                 run.Details,
		LockedMergedWarning:     run.LockedMergedWarning,
		LoopSignals:             run.LoopSignals,
		CardChanged:             run.CardChanged,
		ConfigSource:            run.ConfigSource,
		ModelChange:             run.ModelChange,
		Reason:                  run.Reason,
		Record:                  m.opt.Store.RunPath(run.DelegationID, run.Number, run.Role),
		ElapsedMs:               run.ElapsedMs,
		QuotaPauses:             len(run.QuotaPauses),
		ResumeAt:                run.ResumeAt,
		Problems:                orEmptyProblems(run.Problems),
	}
	if n := len(run.QuotaPauses); n > 0 && run.Status == StatusQuotaPaused {
		reset := run.QuotaPauses[n-1].ResetAt
		res.ResetAt = &reset
	}
	if run.Model != "" {
		model := run.Model
		res.Model = &model
	}
	return res
}

// fitResult keeps a result within MaxResultBytes. The final answer goes first,
// then the ends of the two lists, then the reason; whatever was cut is
// marked.
func fitResult(res Result) Result {
	size := func() int {
		blob, err := json.Marshal(res)
		if err != nil {
			return 0
		}
		return len(blob)
	}
	if size() <= MaxResultBytes {
		return res
	}
	// halve cuts a text to a half and marks it; a text too short to get any
	// smaller is dropped, so that a result which cannot fit still ends.
	halve := func(text string) string {
		n := utf8.RuneCountInString(text)
		if n <= 2*utf8.RuneCountInString(TruncatedMark) {
			return ""
		}
		return Cut(text, n/2)
	}
	for size() > MaxResultBytes && res.FinalMessage != "" {
		res.FinalMessage = halve(res.FinalMessage)
		res.FinalMessageTruncated = true
	}
	trim := func() {
		if n := len(res.FilesChanged); n > 1 {
			res.FilesChanged = res.FilesChanged[:n-1]
			res.FilesChangedTruncated = true
		} else if n := len(res.CommandsDenied); n > 1 {
			res.CommandsDenied = res.CommandsDenied[:n-1]
			res.CommandsDeniedTruncated = true
		}
	}
	for size() > MaxResultBytes && (len(res.FilesChanged) > 1 || len(res.CommandsDenied) > 1) {
		trim()
	}
	// The verify output is a tail: what it ended with is what matters, so
	// it is cut from the front. The Verify value is copied first; the record
	// shares the pointer.
	if res.Verify != nil && size() > MaxResultBytes {
		v := *res.Verify
		res.Verify = &v
		for size() > MaxResultBytes && v.Output != "" {
			out := []rune(v.Output)
			if len(out) <= 2*utf8.RuneCountInString(TruncatedMark) {
				v.Output = ""
			} else {
				v.Output = TruncatedMark + string(out[len(out)/2:])
			}
			res.Verify.Output = v.Output
		}
	}
	for size() > MaxResultBytes && res.Reason != "" {
		res.Reason = halve(res.Reason)
	}
	return res
}

// job is one round: what it was asked, what it shows while it runs, and how
// it ends.
type job struct {
	m      *Manager
	req    Request
	number int
	hub    *hub
	// done is closed when the round is over.
	done chan struct{}
	// cancel is closed by askCancel, once.
	cancel chan struct{}
	once   sync.Once
	// wake tells the round's goroutine that a message or a change arrived.
	wake chan struct{}

	// lane is the lane the round runs in (laneOf).
	lane string
	// locks are the shared repositories the round holds besides its lane
	// (locksOf).
	locks []string

	mu       sync.Mutex
	queued   bool
	finished bool
	why      string
	inbox    []inboxItem
	// asks are the hooked tool calls waiting for the round (pretool.go).
	asks   []*toolAsk
	seen   liveView
	result Result

	// pausing is true while the round waits for the usage budget, and
	// pausedRes is what it came to at that pause; next is closed when the
	// round next pauses. kept: the round paused once, and no caller leaving
	// cancels it any more (ADR 0008).
	pausing   bool
	pausedRes Result
	next      chan struct{}
	kept      bool
	// identity is who the round spends the budget of (identityOf), known
	// once its config is read; peerWait is true while it waits for the
	// pause of another round on that identity (ADR 0012).
	identity string
	peerWait bool
	// created is when the round was queued; fullWait is set, under m.mu,
	// when the machine's cap of rounds held it in the queue (problems.go).
	created    time.Time
	fullWait   bool
	skipEndLog bool
}

type inboxItem struct {
	sid string
	msg protocol.Message
}

// liveView is what a snapshot shows of a running round. The round's goroutine
// writes it; a snapshot reads a copy.
type liveView struct {
	status   string
	started  time.Time
	limitMs  int64
	recent   []string
	lastText string
	denied   []DeniedCommand
	resumeAt *time.Time
	note     string
}

func newJob(m *Manager, req Request, number int) *job {
	return &job{
		m:       m,
		req:     req,
		number:  number,
		created: time.Now(),
		hub:     newHub(),
		done:    make(chan struct{}),
		cancel:  make(chan struct{}),
		wake:    make(chan struct{}, 1),
		next:    make(chan struct{}),
		queued:  true,
		seen: liveView{
			status: StatusQueued,
			recent: []string{},
			denied: []DeniedCommand{},
		},
	}
}

// row is the round's record. started and limit are what the caller knows.
func (j *job) row(status, reason string) Run {
	run := Run{
		DelegationID:         j.req.DelegationID,
		Number:               j.number,
		Role:                 j.req.Role,
		Status:               status,
		RequestID:            j.req.RequestID,
		Source:               j.req.Source,
		Reason:               reason,
		AuthKind:             nil,
		FilesChanged:         []string{},
		FilesChangedAbsolute: []string{},
		CommandsDenied:       []DeniedCommand{},
	}
	switch status {
	case StatusQueued, StatusRunning:
	default:
		now := time.Now()
		run.Finished = true
		run.EndedAt = &now
	}
	return run
}

func (j *job) push(sid string, msg protocol.Message) {
	j.mu.Lock()
	if j.finished {
		j.mu.Unlock()
		return
	}
	if len(j.inbox) >= inboxLimit && !j.makeRoom(msg) {
		j.mu.Unlock()
		return
	}
	j.inbox = append(j.inbox, inboxItem{sid: sid, msg: msg})
	j.mu.Unlock()
	select {
	case j.wake <- struct{}{}:
	default:
	}
}

// canGiveWay says whether a message is something the model said or did, as
// opposed to what decides the round: a status, an error, a permission
// request, an answer to something the round sent.
func canGiveWay(msg protocol.Message) bool {
	switch msg.Type {
	case protocol.MessageTypeContent, protocol.MessageTypeThought, protocol.MessageTypeToolCall, protocol.MessageTypeUsage:
		return true
	}
	return false
}

// makeRoom frees one place in a full box: the oldest thing the model said or
// did goes first, so that what decides the round always gets in. It returns
// false when the only way to make room is to drop the message itself. The
// caller holds the lock.
func (j *job) makeRoom(msg protocol.Message) bool {
	for i, item := range j.inbox {
		if canGiveWay(item.msg) {
			j.inbox = append(j.inbox[:i], j.inbox[i+1:]...)
			return true
		}
	}
	if canGiveWay(msg) {
		return false
	}
	j.inbox = append(j.inbox[:0], j.inbox[1:]...)
	return true
}

func (j *job) view() liveView {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := j.seen
	out.recent = append([]string(nil), j.seen.recent...)
	out.denied = append([]DeniedCommand(nil), j.seen.denied...)
	return out
}

// show replaces what a snapshot sees of the running round.
func (j *job) show(update func(v *liveView)) {
	j.mu.Lock()
	update(&j.seen)
	j.mu.Unlock()
}

func (j *job) isFinished() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.finished
}

func (j *job) askCancel(reason string) {
	j.mu.Lock()
	if j.why == "" {
		j.why = reason
	}
	j.mu.Unlock()
	j.once.Do(func() { close(j.cancel) })
}

// whyCancel is the reason the round was asked to stop.
func (j *job) whyCancel() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.why
}

func (j *job) finish(res Result) {
	j.mu.Lock()
	if j.finished {
		j.mu.Unlock()
		return
	}
	j.finished = true
	j.result = res
	j.inbox = nil
	logEnd := IsTerminal(res.Status) && !j.skipEndLog
	j.mu.Unlock()
	if logEnd {
		logRoundEnd(res)
	}
	j.hub.close()
	close(j.done)
}

func roundEndLogReason(reason string) string {
	reason = strings.ReplaceAll(reason, "\r\n", " ")
	reason = strings.ReplaceAll(reason, "\n", " ")
	reason = strings.ReplaceAll(reason, "\r", " ")
	const maxReasonRunes = 120
	if utf8.RuneCountInString(reason) <= maxReasonRunes {
		return reason
	}
	return string([]rune(reason)[:maxReasonRunes])
}

func logRoundEnd(res Result) {
	reason := roundEndLogReason(res.Reason)
	if res.Status == StatusCompleted {
		logger.Info("[%s] round end id=%s run=%d role=%s status=%s elapsedMs=%d reason=%s",
			logger.ModDelegation, res.DelegationID, res.Run, res.Role, res.Status, res.ElapsedMs, reason)
		return
	}
	logger.Warn("[%s] round end id=%s run=%d role=%s status=%s elapsedMs=%d reason=%s",
		logger.ModDelegation, res.DelegationID, res.Run, res.Role, res.Status, res.ElapsedMs, reason)
}

// hub hands the lines of a round to whoever watches, live or late.
type hub struct {
	mu    sync.Mutex
	open  bool
	lines []Event
	subs  map[chan Event]struct{}
}

func newHub() *hub {
	return &hub{open: true, subs: map[chan Event]struct{}{}}
}

func (h *hub) publish(ev Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.open {
		return
	}
	h.lines = append(h.lines, ev)
	if len(h.lines) > keptLines {
		h.lines = h.lines[len(h.lines)-keptLines:]
	}
	for ch := range h.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (h *hub) watch() (<-chan Event, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := make(chan Event, len(h.lines)+watchSlack)
	for _, ev := range h.lines {
		ch <- ev
	}
	if h.open {
		h.subs[ch] = struct{}{}
	} else {
		close(ch)
	}
	// release ends the watching; running it twice, or after the round is
	// over, does nothing.
	release := func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, watching := h.subs[ch]; watching {
			delete(h.subs, ch)
			close(ch)
		}
	}
	return ch, release
}

func (h *hub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.open = false
	h.lines = nil
	for ch := range h.subs {
		close(ch)
	}
	h.subs = map[chan Event]struct{}{}
}
