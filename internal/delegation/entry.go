package delegation

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// The local entry is the bridge's second door: a Unix socket under the
// configuration directory that only the system user the bridge runs as can
// connect to. The `open-agents-bridge delegate …` commands speak to it — one
// request line in, event lines and one result line out — and nothing a
// delegation says or writes ever leaves the machine through it.

// EntryVersion is the version of the protocol the entry speaks. A command of
// another version is answered UNSUPPORTED and told to restart the bridge.
const EntryVersion = 1

// MaxRequestBytes bounds the one request line a connection may send.
const MaxRequestBytes = 1 << 20

// The commands of the entry. Only start and send run a round; the others
// never start a model process.
const (
	CmdInit   = "init"
	CmdStart  = "start"
	CmdSend   = "send"
	CmdStatus = "status"
	CmdLog    = "log"
	CmdCancel = "cancel"
	CmdOpen   = "open"
	CmdMerge  = "merge"
	// CmdUnlock releases the rework gate: from a person on the web
	// (remote.go), or locally once the person said in the conversation to go
	// on, with their words (--user-said).
	CmdUnlock = "unlock"
	// CmdLockRelease releases entries of the locked-decisions registry for
	// one delegation alone, after the person approved changing them
	// (ADR 0018); it is not the rework gate's unlock.
	CmdLockRelease = "lock-release"
	// CmdArchive removes the worktrees of a delegation and keeps its
	// branches and records; CmdPrune archives every delegation that can go
	// without losing work (ADR 0006).
	CmdArchive = "archive"
	CmdPrune   = "prune"
	// CmdWait follows the delegation's current round to its end or its next
	// pause, and never stops it (ADR 0008).
	CmdWait = "wait"
	// CmdDecide records a self-decision (ADR 0011): the session sending it
	// says it will do this piece of work itself.
	CmdDecide = "decide"
	// CmdRegroup changes only the group of an existing delegation; an empty
	// group clears it.
	CmdRegroup = "regroup"
	// CmdList shows the delegations of the command's project as stages.
	CmdList = "list"
	// CmdCriteria prints the criteria frozen at the first implementation
	// round, withdrawn ones included, ready to paste into a message.
	CmdCriteria = "criteria"
	// CmdPlan reads, replaces or clears the commander plan of the command's
	// project; CmdAuth records, lists or removes standing authorizations.
	// Both are local records only: no gate, round or report consumes them.
	CmdPlan = "plan"
	CmdAuth = "auth"
	// The decision commands maintain docs/decisions/LOCKED.yaml in a source
	// checkout (ADR 0018). They are local entry commands only: neither the
	// remote door nor the MCP tools expose them in this batch.
	CmdDecisionAdd    = "decision-add"
	CmdDecisionList   = "decision-list"
	CmdDecisionRetire = "decision-retire"
	// CmdConfig exports the effective delegation configuration into the
	// repository's local file (init), or shows it with the source of every
	// field (show) (ADR 0019).
	CmdConfig = "config"
)

// EntryCommands lists the commands in the order the help shows them.
var EntryCommands = []string{CmdInit, CmdStart, CmdSend, CmdWait, CmdStatus, CmdList, CmdCriteria, CmdPlan, CmdAuth, CmdLog, CmdCancel, CmdUnlock, CmdLockRelease, CmdDecide, CmdOpen, CmdMerge, CmdArchive, CmdPrune, CmdRegroup, CmdConfig}

// Codes of an error reply. UNSUPPORTED means the command and the bridge do
// not speak the same protocol.
const (
	ErrCodeUnsupported = "UNSUPPORTED"
	ErrCodeBadRequest  = "BAD_REQUEST"
	ErrCodeTooLarge    = "TOO_LARGE"
	ErrCodeInternal    = "INTERNAL"
)

// Kinds of reply lines.
const (
	ReplyEvent      = "event"
	ReplyDelegation = "delegation"
	ReplyResult     = "result"
	ReplyError      = "error"
)

// ErrUnsupportedSystem is what a delegation command answers where the bridge
// does not listen.
var ErrUnsupportedSystem = errors.New("当前系统不支持委托")

const (
	// maxSocketPath is what the address of a Unix socket can hold.
	maxSocketPath = 107
	// maxRequestIDLength bounds the id a caller gives a request.
	maxRequestIDLength = 128
	// requestReadTimeout bounds how long a connection may take to send its
	// one request line.
	requestReadTimeout = time.Minute
	// writeTimeout bounds one reply: a command that does not read its
	// answer for this long is gone.
	writeTimeout = 2 * time.Minute
	// staleProbeTimeout bounds the probe that tells a dead socket file from
	// a live listener.
	staleProbeTimeout = 300 * time.Millisecond
	// acceptRetryDelay is how long the listener waits after an error.
	acceptRetryDelay = 50 * time.Millisecond
)

// EntryRequest is the one line a command sends. DelegationID names the
// delegation. Repo and Cwd say where init makes a workspace: the daemon's
// working directory is not the command's, so a command always names its own.
// CommanderHost is the platform host the command's environment points at,
// which is the one the main session inherited. CommanderModel is the model
// the main session inherited the same way; when it cannot be read because an
// alias's resolving variable is missing, CommanderModelAlias and
// CommanderModelAliasVariable say which they are.
type EntryRequest struct {
	V            int    `json:"v"`
	RequestID    string `json:"requestId"`
	Command      string `json:"command"`
	DelegationID string `json:"delegationId,omitempty"`
	Role         string `json:"role,omitempty"`
	Message      string `json:"message,omitempty"`
	Fresh        bool   `json:"fresh,omitempty"`
	Explore      bool   `json:"explore,omitempty"`
	Readback     bool   `json:"readback,omitempty"`
	KeepRunning  bool   `json:"keepRunning,omitempty"`
	// TimeoutMinutes is this round's own limit; zero uses the effective
	// limit of the role's settings. A bridge older than the field ignores it.
	TimeoutMinutes int `json:"timeoutMinutes,omitempty"`
	// Detach makes start and send answer as soon as the round is accepted,
	// with an Acceptance, and keeps the round running without its caller:
	// the MCP tools hand a round over and follow it with wait (ADR 0010).
	// A bridge older than the field ignores it and follows the round.
	Detach                      bool   `json:"detach,omitempty"`
	Run                         int    `json:"run,omitempty"`
	Follow                      bool   `json:"follow,omitempty"`
	Repo                        string `json:"repo,omitempty"`
	Name                        string `json:"name,omitempty"`
	Title                       string `json:"title,omitempty"`
	Group                       string `json:"group,omitempty"`
	Cwd                         string `json:"cwd,omitempty"`
	CommanderHost               string `json:"commanderBaseUrlHost,omitempty"`
	CommanderModel              string `json:"commanderModel,omitempty"`
	CommanderModelAlias         string `json:"commanderModelAlias,omitempty"`
	CommanderModelAliasVariable string `json:"commanderModelAliasVariable,omitempty"`
	// VerifyCommand is the command init saves for the bridge to run after
	// every round of the implementer; NoVerify says, explicitly, that the
	// delegation has none (ADR 0005).
	VerifyCommand string `json:"verifyCommand,omitempty"`
	NoVerify      bool   `json:"noVerify,omitempty"`
	// Refresh makes init copy the source repository's local settings into
	// the workspace again, over the copy already there (ADR 0004).
	Refresh bool `json:"refresh,omitempty"`
	// Only names the submodules and sibling repositories init makes
	// worktrees of, separated by commas; empty makes all (ADR 0005).
	Only string `json:"only,omitempty"`
	// CommitMessage is the commit message of merge.
	CommitMessage string `json:"commitMessage,omitempty"`
	// Force makes archive remove worktrees that still hold work; Confirm
	// makes prune archive, where without it prune only lists (ADR 0006).
	Force   bool `json:"force,omitempty"`
	Confirm bool `json:"confirm,omitempty"`
	// All makes list show the archived delegations too.
	All bool `json:"all,omitempty"`
	// Tool and ToolInput are the hooked tool call of pretool (pretool.go).
	Tool      string         `json:"tool,omitempty"`
	ToolInput map[string]any `json:"toolInput,omitempty"`
	// SessionID is the commander session the command runs in (the engine's
	// SessionID of its environment), filled by the client: the gate and the
	// spans report speak of the commander session (ADR 0011).
	SessionID string `json:"sessionId,omitempty"`
	// ReasonKind and Reason are the --reason-kind and --reason of decide;
	// Reason is also unlock's, lock-release's and decision-retire's
	// --user-said. Decision is lock-release's comma-separated --decision
	// list, decision-add's decision text, or decision-retire's one id.
	ReasonKind string `json:"reasonKind,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Decision   string `json:"decision,omitempty"`
	// Paths, Guards, Pins, Mode, ReviewBy and Source are decision-add's
	// registry fields as the command line received them. Repo already names
	// the repository selection for all three decision commands.
	Paths    string `json:"paths,omitempty"`
	Guards   string `json:"guards,omitempty"`
	Pins     string `json:"pins,omitempty"`
	Mode     string `json:"mode,omitempty"`
	ReviewBy string `json:"reviewBy,omitempty"`
	Source   string `json:"source,omitempty"`
	// PlanSet and PlanClear are plan's operations; PlanText is --set's whole
	// text. AuthAdd and AuthRemove are auth's operations; AuthID is the
	// record --remove names, Scope its scope, and Reason also carries auth's
	// verbatim --user-said.
	PlanSet    bool   `json:"planSet,omitempty"`
	PlanClear  bool   `json:"planClear,omitempty"`
	PlanText   string `json:"planText,omitempty"`
	AuthAdd    bool   `json:"authAdd,omitempty"`
	AuthRemove bool   `json:"authRemove,omitempty"`
	AuthID     string `json:"authId,omitempty"`
	Scope      string `json:"scope,omitempty"`
	// ConfigAction is config's operation: "init" or "show" (ADR 0019).
	ConfigAction string `json:"configAction,omitempty"`
}

// problem says why a request cannot be served, with the code of the error
// reply. Both are empty when the request is well-formed.
func (r EntryRequest) problem() (code, message string) {
	if r.V != EntryVersion {
		return ErrCodeUnsupported, fmt.Sprintf("委托入口说的协议是第 %d 版，这条命令说的是第 %d 版；请重启 bridge", EntryVersion, r.V)
	}
	if r.RequestID == "" || len(r.RequestID) > maxRequestIDLength {
		return ErrCodeBadRequest, "请求缺少 requestId，或 requestId 超过 128 个字节"
	}
	badID := func() (string, string) { return ErrCodeBadRequest, ErrBadID.Error() }
	switch r.Command {
	case CmdStart, CmdSend:
		role := r.Role
		if r.Command == CmdStart {
			if role != "" && role != RoleImplementer {
				return ErrCodeBadRequest, "start 是执行者第一轮的简写；别的角色用 send --role"
			}
			role = RoleImplementer
		}
		switch {
		case !ValidID(r.DelegationID):
			return badID()
		case role == "":
			return ErrCodeBadRequest, "send 必须带角色：--role implementer、reviewer 或 acceptor"
		case !IsDelegatedRole(role):
			return ErrCodeBadRequest, fmt.Sprintf("「%s」不是可以委托的角色", role)
		case strings.TrimSpace(r.Message) == "":
			return ErrCodeBadRequest, ErrNoMessage.Error()
		case r.TimeoutMinutes != 0 && r.TimeoutMinutes < MinTimeoutMinutes:
			return ErrCodeBadRequest, ErrTimeoutOverride.Error()
		case r.Fresh && role != RoleImplementer:
			return ErrCodeBadRequest, ErrFreshRole.Error()
		case r.Explore && role != RoleImplementer:
			return ErrCodeBadRequest, ErrExploreRole.Error()
		case r.Readback && role != RoleImplementer:
			return ErrCodeBadRequest, ErrReadbackRole.Error()
		case r.Readback && r.Explore:
			return ErrCodeBadRequest, ErrReadbackExplore.Error()
		}
	case CmdStatus:
		if r.DelegationID != "" && !ValidID(r.DelegationID) {
			return badID()
		}
	case CmdCancel, CmdWait, CmdCriteria, CmdRegroup:
		if !ValidID(r.DelegationID) {
			return badID()
		}
	case CmdUnlock:
		switch {
		case !ValidID(r.DelegationID):
			return badID()
		case strings.TrimSpace(r.Reason) == "":
			return ErrCodeBadRequest, ErrUnlockUserSaid.Error()
		}
	case CmdLockRelease:
		switch {
		case !ValidID(r.DelegationID):
			return badID()
		default:
			if message := lockReleaseProblem(r.Decision, r.Reason); message != "" {
				return ErrCodeBadRequest, message
			}
		}
	case CmdLog:
		switch {
		case !ValidID(r.DelegationID):
			return badID()
		case r.Run < 0:
			return ErrCodeBadRequest, "轮次序号从 1 起，0 表示最近一轮"
		}
	case CmdInit:
		if r.DelegationID != "" {
			if !ValidID(r.DelegationID) {
				return badID()
			}
			if r.Repo != "" || r.Name != "" || r.Title != "" || r.Group != "" || r.Readback {
				return ErrCodeBadRequest, "带 --id 重跑时不接 --repo、--name、--title、--group 和 --readback：委托是已经建好的那一个"
			}
		}
		for _, where := range []struct{ flag, value string }{{"--repo", r.Repo}, {"cwd", r.Cwd}} {
			if where.value != "" && !filepath.IsAbs(where.value) {
				return ErrCodeBadRequest, where.flag + " 必须是绝对路径：" + where.value
			}
		}
		switch {
		case r.VerifyCommand != "" && r.NoVerify:
			return ErrCodeBadRequest, ErrVerifyBoth.Error()
		case strings.ContainsAny(r.VerifyCommand, "\r\n"):
			return ErrCodeBadRequest, ErrVerifyMultiLine.Error()
		}
	case CmdOpen:
		if r.DelegationID != "" && !ValidID(r.DelegationID) {
			return badID()
		}
	case CmdMerge:
		switch {
		case !ValidID(r.DelegationID):
			return badID()
		case strings.TrimSpace(r.CommitMessage) == "":
			return ErrCodeBadRequest, "merge 必须带提交说明：--commit-message \"<说明>\""
		}
	case CmdArchive:
		if !ValidID(r.DelegationID) {
			return badID()
		}
	case CmdDecide:
		// The rest — a missing session, the reason, the reason-kind — is
		// judged where the one source of the rules is, selfdecision.go.
		for _, where := range []struct{ flag, value string }{{"--repo", r.Repo}, {"cwd", r.Cwd}} {
			if where.value != "" && !filepath.IsAbs(where.value) {
				return ErrCodeBadRequest, where.flag + " 必须是绝对路径：" + where.value
			}
		}
	case CmdPrune:
	case CmdConfig:
		if r.ConfigAction != "" && r.ConfigAction != ConfigActionInit && r.ConfigAction != ConfigActionShow {
			return ErrCodeBadRequest, "config 的动作只有 init 和 show"
		}
		for _, where := range []struct{ flag, value string }{{"--repo", r.Repo}, {"cwd", r.Cwd}} {
			if where.value != "" && !filepath.IsAbs(where.value) {
				return ErrCodeBadRequest, where.flag + " 必须是绝对路径：" + where.value
			}
		}
	case CmdList:
		if r.Cwd != "" && !filepath.IsAbs(r.Cwd) {
			return ErrCodeBadRequest, "cwd 必须是绝对路径：" + r.Cwd
		}
	case CmdPlan:
		if r.Cwd != "" && !filepath.IsAbs(r.Cwd) {
			return ErrCodeBadRequest, "cwd 必须是绝对路径：" + r.Cwd
		}
		switch {
		case r.PlanSet && r.PlanClear:
			return ErrCodeBadRequest, "--set 和 --clear 不能一起用"
		case !r.PlanSet && r.PlanText != "":
			return ErrCodeBadRequest, "计划文本只能随 --set 给出"
		case r.PlanSet:
			if err := validProjectPlanText(r.PlanText); err != nil {
				return ErrCodeBadRequest, err.Error()
			}
		}
	case CmdAuth:
		switch {
		case r.AuthAdd && r.AuthRemove:
			return ErrCodeBadRequest, "--add 和 --remove 不能一起用"
		case r.AuthAdd:
			if r.AuthID != "" {
				return ErrCodeBadRequest, "--add 不接 --id"
			}
			if err := validateStandingAuthorization(r.Scope, r.Reason); err != nil {
				return ErrCodeBadRequest, err.Error()
			}
		case r.AuthRemove:
			switch {
			case !ValidStandingAuthorizationID(r.AuthID):
				return ErrCodeBadRequest, "--remove 的 id 必须是 sa- 加 6 位小写字母数字"
			case r.Scope != "" || r.Reason != "":
				return ErrCodeBadRequest, "--remove 不接 --scope 或 --user-said"
			}
		case r.Scope != "" || r.Reason != "" || r.AuthID != "":
			return ErrCodeBadRequest, "scope、user-said 和 id 只能随 --add 或 --remove 给出"
		}
	case CmdDecisionAdd:
		if !ValidID(r.DelegationID) {
			return badID()
		}
		paths, pathErr := splitCommaList(r.Paths, "--paths")
		guards, guardErr := splitCommaList(r.Guards, "--guards")
		pins, pinErr := parseLockedPins(r.Pins)
		if pathErr == nil && guardErr == nil && pinErr == nil {
			if err := validateLockedDecisionAdd(lockedDecisionAddInput{
				Decision: r.Decision, Paths: paths, Guards: guards, Pins: pins,
				Mode: r.Mode, ReviewBy: r.ReviewBy, Source: r.Source,
			}); err != nil {
				return ErrCodeBadRequest, err.Error()
			}
		} else {
			for _, err := range []error{pathErr, guardErr, pinErr} {
				if err != nil {
					return ErrCodeBadRequest, err.Error()
				}
			}
		}
	case CmdDecisionRetire:
		switch {
		case !ValidID(r.DelegationID):
			return badID()
		case strings.TrimSpace(r.Decision) == "":
			return ErrCodeBadRequest, "--decision 是必填的：要 retire 的定案编号"
		case strings.TrimSpace(r.Reason) == "":
			return ErrCodeBadRequest, "--user-said 是必填的：用户原话"
		}
	case CmdDecisionList:
		if r.DelegationID != "" && !ValidID(r.DelegationID) {
			return badID()
		}
		if r.DelegationID == "" && r.Cwd != "" && !filepath.IsAbs(r.Cwd) {
			return ErrCodeBadRequest, "cwd 必须是绝对路径：" + r.Cwd
		}
	case CmdPreTool:
		switch {
		case !ValidID(r.DelegationID):
			return badID()
		case !IsDelegatedRole(r.Role):
			return ErrCodeBadRequest, fmt.Sprintf("「%s」不是可以委托的角色", r.Role)
		case strings.TrimSpace(r.Tool) == "":
			return ErrCodeBadRequest, "pretool 必须带工具名"
		}
	default:
		return ErrCodeBadRequest, "没有「" + r.Command + "」这条委托命令"
	}
	return "", ""
}

// EntryReply is one line of an answer: an event while a round runs, the id
// of a delegation that was just made, the result, or an error.
type EntryReply struct {
	Type         string          `json:"type"`
	Line         string          `json:"line,omitempty"`
	DelegationID string          `json:"delegationId,omitempty"`
	Result       json.RawMessage `json:"result,omitempty"`
	Error        string          `json:"error,omitempty"`
	Message      string          `json:"message,omitempty"`
}

// RoundTicket is a round as the local entry holds it: what a command needs
// to stream its lines, hand out its result and say that the caller left.
type RoundTicket interface {
	Number() int
	Role() string
	// LockedBriefWarnings are the advisory brief-gate lines captured when the
	// round was accepted.
	LockedBriefWarnings() []string
	Done() <-chan struct{}
	Watch() (<-chan Event, func())
	Result() Result
	Release(keepRunning bool, why LeaveCause)
	// Paused is closed when the round waits for the usage budget — at once
	// when it already does; NextPause only at a pause that starts later.
	// PausedResult is what the round came to at its latest pause.
	Paused() <-chan struct{}
	NextPause() <-chan struct{}
	PausedResult() Result
}

// RoundSource is what runs the rounds behind the local entry. The bridge
// passes its Manager; a test passes something of its own.
type RoundSource interface {
	Submit(req Request) (RoundTicket, error)
	Cancel(delegationID string) []int
	Follow(delegationID string) (<-chan Event, func(), int, bool)
	Snapshot(delegationID string) (Snapshot, error)
	Running(delegationID string) int
	// Current is the delegation's round that has not ended — running,
	// paused or queued — or nil. LastResult is the result of its latest
	// round.
	Current(delegationID string) RoundTicket
	LastResult(delegationID string) (Result, error)
}

// Rounds makes a Manager answer the local entry.
func (m *Manager) Rounds() RoundSource { return managerRounds{m} }

type managerRounds struct{ m *Manager }

func (s managerRounds) Submit(req Request) (RoundTicket, error) {
	tk, err := s.m.Submit(req)
	if err != nil {
		return nil, err
	}
	if tk == nil {
		return nil, ErrStopped
	}
	return tk, nil
}

func (s managerRounds) Cancel(delegationID string) []int { return s.m.Cancel(delegationID) }

func (s managerRounds) Current(delegationID string) RoundTicket {
	if tk := s.m.Current(delegationID); tk != nil {
		return tk
	}
	return nil
}

func (s managerRounds) LastResult(delegationID string) (Result, error) {
	return s.m.LastResult(delegationID)
}

func (s managerRounds) Follow(delegationID string) (<-chan Event, func(), int, bool) {
	return s.m.Follow(delegationID)
}

func (s managerRounds) Snapshot(delegationID string) (Snapshot, error) {
	return s.m.Snapshot(delegationID)
}

func (s managerRounds) Running(delegationID string) int { return s.m.Running(delegationID) }

func (s managerRounds) Unlock(delegationID, note, origin string) (Gate, error) {
	return s.m.Unlock(delegationID, note, origin)
}

// Toolchain is implemented by an engine that can say what the environment of
// the bridge lacks for a session of its engine: "" when nothing is missing.
type Toolchain interface {
	ToolchainIssue(pathEnv string) string
}

// EntryOptions wires the entry.
type EntryOptions struct {
	// ConfigDir is the bridge's configuration directory; the socket is made
	// under it.
	ConfigDir string
	// MachineID is the machine identity the bridge runs as; the socket is
	// named after it.
	MachineID string
	// Rounds runs the rounds.
	Rounds RoundSource
	// Records keeps the delegations.
	Records *Store
	// PullConfig fetches the config from the cloud. profileNames ask the
	// cloud for the profiles of those names (ADR 0019).
	PullConfig func(ctx context.Context, project string, profileNames ...string) (*Config, error)
	// ReportProject runs asynchronously, independently of the command's result.
	ReportProject func(project string)
	// Engines are the engines this bridge knows, by id.
	Engines map[string]engine.Engine
	// ProcessEnv is the environment the bridge process runs in.
	ProcessEnv []string
	// PathEnv is the PATH the bridge runs with; empty means its own.
	PathEnv string
	// Logf receives a line per refused connection and per start and stop.
	Logf func(format string, args ...any)
	// EntrySkill brings the delegate-entry skill in line (skill.SyncEntry)
	// and reports its state for the no-id status; configured is whether the
	// status found a saved delegation config. nil leaves it out.
	EntrySkill func(configured bool) string
	// ResourceCapNotice, when set, is asked for the notice about the
	// delegation resource group (resgroup.StatusNotice): why it is not in
	// effect on this machine. nil leaves it out.
	ResourceCapNotice func() string
}

// Entry listens for the commands of the system user the bridge runs as.
type Entry struct {
	opt    EntryOptions
	path   string
	models *ModelCache
	seen   map[string]time.Time // guarded by mu

	// peerUID is the only user whose connections are read. The kernel says
	// who connects; a test sets another value to see the refusal.
	peerUID int

	mu    sync.Mutex
	ln    net.Listener
	conns map[net.Conn]struct{}
	// started and stopped are set once each, under mu.
	started bool
	stopped bool

	stopping atomic.Bool
	// stoppedCh is closed by Stop; whoever waits on a round waits on it too.
	stoppedCh chan struct{}
	wg        sync.WaitGroup
}

// NewEntry makes the entry of one bridge run. It listens only after Start.
func NewEntry(opt EntryOptions) (*Entry, error) {
	switch {
	case opt.ConfigDir == "":
		return nil, errors.New("delegation entry is not wired: no configuration directory")
	case opt.MachineID == "":
		return nil, errors.New("delegation entry is not wired: no machine id")
	case opt.Rounds == nil:
		return nil, errors.New("delegation entry is not wired: no rounds")
	case opt.Records == nil:
		return nil, errors.New("delegation entry is not wired: no records")
	case opt.PullConfig == nil:
		return nil, errors.New("delegation entry is not wired: no way to pull the config")
	}
	if opt.Engines == nil {
		opt.Engines = map[string]engine.Engine{}
	}
	if opt.Logf == nil {
		opt.Logf = func(string, ...any) {}
	}
	return &Entry{
		opt:       opt,
		path:      SocketPath(opt.ConfigDir, opt.MachineID),
		models:    &ModelCache{},
		peerUID:   os.Getuid(),
		conns:     map[net.Conn]struct{}{},
		stoppedCh: make(chan struct{}),
	}, nil
}

// Path is the socket the entry listens on.
func (e *Entry) Path() string { return e.path }

// SocketPath is where the entry of one machine identity listens:
// <配置目录>/local/delegate-<机器编号>.sock. The address of a Unix socket is
// short and an id may not fit it, or may carry a character a file name cannot:
// then the id is replaced by a hash of itself.
func SocketPath(configDir, machineID string) string {
	name := "delegate-" + machineID + ".sock"
	if !plainSocketID(machineID) || len(filepath.Join(configDir, "local", name)) > maxSocketPath {
		sum := sha256.Sum256([]byte(machineID))
		name = "delegate-" + hex.EncodeToString(sum[:])[:12] + ".sock"
	}
	return filepath.Join(configDir, "local", name)
}

// plainSocketID tells whether an id can be part of a file name as it is.
func plainSocketID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// Start listens. A bridge run listens once: after Stop the entry stays closed.
func (e *Entry) Start() error {
	if !peerSupported {
		return ErrUnsupportedSystem
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.stopped:
		return errors.New("委托入口已经停过，同一次 bridge 运行里不再启动")
	case e.started:
		return errors.New("委托入口已经启动")
	}
	dir := filepath.Dir(e.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("委托入口的目录建不了（%s）：%w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("委托入口的目录权限设不了（%s）：%w", dir, err)
	}
	if err := clearStaleSocket(e.path); err != nil {
		return err
	}
	ln, err := net.Listen("unix", e.path)
	if err != nil {
		return fmt.Errorf("委托入口监听不了（%s）：%w", e.path, err)
	}
	if err := os.Chmod(e.path, 0o600); err != nil {
		ln.Close()
		return fmt.Errorf("委托入口的套接字权限设不了（%s）：%w", e.path, err)
	}
	e.ln = ln
	e.started = true
	go e.accept(ln)
	e.opt.Logf("委托入口在监听：%s", e.path)
	return nil
}

// Stop closes the listener and every connection and waits for the commands
// being served. A round is not cancelled here — the bridge stops its rounds
// first, so that a command gets the round's result, and the entry only reports
// that it is going. A round that is still running does not hold Stop back:
// its lines are no longer shown once the entry has stopped.
func (e *Entry) Stop() {
	e.mu.Lock()
	if e.stopped {
		e.mu.Unlock()
		return
	}
	e.stopped = true
	e.stopping.Store(true)
	ln := e.ln
	e.ln = nil
	conns := make([]net.Conn, 0, len(e.conns))
	for c := range e.conns {
		conns = append(conns, c)
	}
	e.mu.Unlock()
	close(e.stoppedCh)
	if ln != nil {
		ln.Close()
	}
	for _, c := range conns {
		c.Close()
	}
	e.wg.Wait()
	if ln != nil {
		if err := os.Remove(e.path); err != nil && !os.IsNotExist(err) {
			e.opt.Logf("委托入口的套接字（%s）删不掉：%v", e.path, err)
		}
		e.opt.Logf("委托入口已停止：%s", e.path)
	}
}

// clearStaleSocket removes what a stopped bridge left at path: a socket file
// nobody answers. Anything else stays — a file that is not a socket, or a
// socket another bridge answers on — and the caller fails.
func clearStaleSocket(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("委托入口的旧套接字看不了（%s）：%w", path, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("委托入口要用的路径（%s）被一个不是套接字的文件占着", path)
	}
	conn, err := net.DialTimeout("unix", path, staleProbeTimeout)
	if err == nil {
		conn.Close()
		return fmt.Errorf("另一个 bridge 正在通过 %s 提供委托，这一份不再监听", path)
	}
	if !staleSocketRefused(err) {
		return fmt.Errorf("委托入口的旧套接字（%s）探不通：%v", path, err)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("委托入口的旧套接字（%s）删不掉：%w", path, err)
	}
	return nil
}

func (e *Entry) accept(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if e.stopping.Load() {
				return
			}
			e.opt.Logf("委托入口接受连接出错：%v", err)
			time.Sleep(acceptRetryDelay)
			continue
		}
		if !e.track(conn) {
			conn.Close()
			return
		}
		go func() {
			defer e.wg.Done()
			e.serve(conn)
		}()
	}
}

// track counts a connection in what Stop waits for. It answers false — and
// counts nothing — once the entry is stopping, so Stop can never return
// while a connection is about to be served.
func (e *Entry) track(c net.Conn) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopping.Load() {
		return false
	}
	e.conns[c] = struct{}{}
	e.wg.Add(1)
	return true
}

func (e *Entry) untrack(c net.Conn) {
	e.mu.Lock()
	delete(e.conns, c)
	e.mu.Unlock()
}

// spawn runs f in the background and counts it in what Stop waits for. It is
// called only from a connection's goroutine, which is counted itself.
func (e *Entry) spawn(f func()) {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		f()
	}()
}

func (e *Entry) serve(conn net.Conn) {
	defer e.untrack(conn)
	defer conn.Close()
	e.mu.Lock()
	own := e.peerUID
	e.mu.Unlock()
	uid, err := peerUser(conn)
	switch {
	case err != nil:
		e.opt.Logf("委托入口拒绝了 %s 上的一条连接：内核说不出对方是谁（%v）", e.path, err)
		return
	case uid != own:
		e.opt.Logf("委托入口拒绝了 %s 上的一条连接：对方是系统用户 %d，bridge 运行在系统用户 %d 下", e.path, uid, own)
		return
	}
	// The request is one line, and nothing beyond its cap is ever read.
	reader := bufio.NewReader(io.LimitReader(conn, MaxRequestBytes+1))
	req, code, message, ok := readRequest(conn, reader)
	if !ok {
		return
	}
	out := &entryWriter{conn: conn}
	if code != "" {
		e.opt.Logf("委托入口拒绝了一条请求：%s（%s）", message, code)
		_ = out.errorReply(code, message)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	buf := newLineBuffer()
	words := &callerWords{}
	ctx = withCallerWords(ctx, words)
	e.spawn(func() { e.watchClient(conn, reader, words, cancel, buf) })
	e.dispatch(ctx, req, out, buf)
}

// readRequest reads the one request line. ok is false when the connection is
// to be closed without an answer; code is set when an error reply is due.
func readRequest(conn net.Conn, reader *bufio.Reader) (req EntryRequest, code, message string, ok bool) {
	_ = conn.SetReadDeadline(time.Now().Add(requestReadTimeout))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	line, err := reader.ReadBytes('\n')
	switch {
	case len(line) == 0:
		// Closed, or nothing said within the time: nothing to answer.
		return req, "", "", false
	case len(line) > MaxRequestBytes:
		return req, ErrCodeTooLarge, "请求超过 1 MiB，没有被读完", true
	case err != nil:
		// The line never ended: closed, or cut off by the time limit.
		return req, "", "", false
	}
	line = bytes.TrimSuffix(line, []byte("\n"))
	line = bytes.TrimSuffix(line, []byte("\r"))
	if err := json.Unmarshal(line, &req); err != nil {
		return req, ErrCodeBadRequest, "请求不是一行读得懂的 JSON", true
	}
	if code, message = req.problem(); code != "" {
		return req, code, message, true
	}
	return req, "", "", true
}

// watchClient ends the command's context once nobody is left to read its
// answer. A command sends one line and then only reads, but for the words it
// may say on its way out (CallerWord), which are kept for the reason of a
// round it leaves: an end of file, an error, or the bridge closing the
// connection all mean it is gone. The reader may still hold bytes after the
// request; they are read first, as the start of what follows it.
func (e *Entry) watchClient(conn net.Conn, reader *bufio.Reader, words *callerWords, cancel context.CancelFunc, buf *lineBuffer) {
	rest, _ := reader.Peek(reader.Buffered())
	words.listen(io.MultiReader(bytes.NewReader(append([]byte(nil), rest...)), conn))
	cancel()
	buf.abort()
}

func (e *Entry) dispatch(ctx context.Context, req EntryRequest, out replyWriter, buf *lineBuffer) {
	switch req.Command {
	case CmdStart, CmdSend:
		e.round(ctx, req, out, buf)
	case CmdWait:
		e.wait(req, out, buf)
	case CmdStatus:
		e.status(ctx, req, out)
	case CmdLog:
		e.log(req, out, buf)
	case CmdCancel:
		e.cancel(req, out)
	case CmdUnlock:
		e.unlock(req, out)
	case CmdLockRelease:
		e.lockRelease(req, out)
	case CmdInit:
		e.init(ctx, req, out)
	case CmdOpen:
		e.open(ctx, req, out)
	case CmdMerge:
		e.merge(ctx, req, out)
	case CmdArchive:
		e.archive(ctx, req, out)
	case CmdPrune:
		e.prune(ctx, req, out)
	case CmdDecide:
		e.decide(req, out)
	case CmdRegroup:
		e.regroup(req, out)
	case CmdList:
		e.list(ctx, req, out)
	case CmdConfig:
		e.config(ctx, req, out)
	case CmdCriteria:
		e.criteria(req, out)
	case CmdPlan:
		e.plan(req, out)
	case CmdAuth:
		e.auth(req, out)
	case CmdDecisionAdd:
		e.decisionAdd(req, out)
	case CmdDecisionList:
		e.decisionList(req, out)
	case CmdDecisionRetire:
		e.decisionRetire(req, out)
	case CmdPreTool:
		e.preTool(ctx, req, out)
	}
}

// preTool answers a tool hook. A round source that judges no hooks refuses
// the call: the hook was installed by a bridge that does.
func (e *Entry) preTool(ctx context.Context, req EntryRequest, out replyWriter) {
	gate, ok := e.opt.Rounds.(ToolGate)
	answer := PreToolAnswer{Reason: reasonGateNoRound}
	if ok {
		answer = gate.PreTool(ctx, req.DelegationID, req.Role, req.Tool, req.ToolInput)
	}
	_ = out.result(answer)
}

// DecideResult is the answer of `delegate decide`: the self-decision that
// was recorded.
type DecideResult struct {
	Command string `json:"command"`
	Status  string `json:"status"`
	// ID is the record's own id, sd-xxxxxx.
	ID string `json:"id,omitempty"`
	// Repo and Kind echo what was recorded; Session is the session the
	// decision holds for.
	Repo    string `json:"repo,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Session string `json:"session,omitempty"`
	Next    string `json:"next"`
	Reason  string `json:"reason,omitempty"`
}

// decide records a self-decision (ADR 0011): the session that sends it says
// this piece of work it will do itself, and the gate lets its edits of that
// repository through. The reason text never leaves this machine.
func (e *Entry) decide(req EntryRequest, out replyWriter) {
	repo := req.Repo
	if repo == "" {
		repo = req.Cwd
	}
	sd, err := RecordSelfDecision(e.opt.ConfigDir, req.SessionID, repo, req.ReasonKind, req.Reason)
	if err != nil {
		var refusal *ErrSelfDecisionProblem
		if errors.As(err, &refusal) {
			_ = out.errorReply(ErrCodeBadRequest, refusal.Reason)
			return
		}
		_ = out.errorReply(ErrCodeInternal, "自决记录写不下来："+err.Error())
		return
	}
	_ = out.result(DecideResult{Command: CmdDecide, Status: "ok",
		ID: sd.ID, Repo: sd.Repo, Kind: sd.Kind, Session: sd.SessionID,
		Next: "自决已登记：这个会话在 " + sd.Repo + " 里改代码不再拦。理由只留在这台机器上，只有 kind 在平台询问时离开本机"})
}

// leaving is called when the command that asked for a round went away before
// the round ended: the round is cancelled unless it was told to keep running.
// When the bridge itself is stopping nothing is released — its own stop ends
// the round and records it.
func (e *Entry) leaving(req EntryRequest, tk RoundTicket, words *callerWords) {
	if e.stopping.Load() {
		return
	}
	tk.Release(req.KeepRunning, words.Cause())
}

// encodeLine returns v as one JSON line. HTML characters stay as they are: a
// result holds code and paths, and the main session reads the line as it is.
func encodeLine(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// entryWriter writes the reply lines of one connection.
type entryWriter struct {
	conn net.Conn
}

// replyWriter is the answering side of an entry command: the socket
// connection for a local command, a capturing buffer for an online one
// (remote.go). Every line a command can say goes through these four, so the
// handlers serve both doors verbatim.
type replyWriter interface {
	event(line string) error
	delegation(id string) error
	errorReply(code, message string) error
	result(v any) error
}

func (o *entryWriter) write(r EntryReply) error {
	blob, err := encodeLine(r)
	if err != nil {
		return err
	}
	_ = o.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, err = o.conn.Write(append(blob, '\n'))
	return err
}

func (o *entryWriter) event(line string) error {
	return o.write(EntryReply{Type: ReplyEvent, Line: line})
}

func (o *entryWriter) delegation(id string) error {
	return o.write(EntryReply{Type: ReplyDelegation, DelegationID: id})
}

func (o *entryWriter) errorReply(code, message string) error {
	return o.write(EntryReply{Type: ReplyError, Error: code, Message: message})
}

// result writes the last line of an answer. A result that cannot be encoded
// is a bug; it is answered as an error rather than left hanging.
func (o *entryWriter) result(v any) error {
	blob, err := encodeLine(v)
	if err != nil {
		return o.errorReply(ErrCodeInternal, "结果写不出来")
	}
	return o.write(EntryReply{Type: ReplyResult, Result: blob})
}

// lineBuffer keeps the lines of a round between the stream that produces
// them and the connection that prints them. The stream drops a line for a
// watcher that does not keep up — a slow terminal must not slow a round — so
// a pump moves every line in here at once and the connection takes its time.
type lineBuffer struct {
	mu    sync.Mutex
	cond  *sync.Cond
	lines []string
	over  bool // the stream ended: no line follows
	gone  bool // nobody reads on: the rest is dropped
}

func newLineBuffer() *lineBuffer {
	b := &lineBuffer{}
	b.cond = sync.NewCond(&b.mu)
	return b
}

func (b *lineBuffer) add(lines ...string) {
	b.mu.Lock()
	b.lines = append(b.lines, lines...)
	b.mu.Unlock()
	b.cond.Broadcast()
}

func (b *lineBuffer) close() {
	b.mu.Lock()
	b.over = true
	b.mu.Unlock()
	b.cond.Broadcast()
}

// abort wakes a reader and tells it that nothing it prints is read any more.
func (b *lineBuffer) abort() {
	b.mu.Lock()
	b.gone = true
	b.mu.Unlock()
	b.cond.Broadcast()
}

func (b *lineBuffer) aborted() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gone
}

// next returns the next line, waiting for one. ok is false when the stream
// is over or aborted.
func (b *lineBuffer) next() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for len(b.lines) == 0 && !b.over && !b.gone {
		b.cond.Wait()
	}
	if b.gone || len(b.lines) == 0 {
		return "", false
	}
	line := b.lines[0]
	b.lines = b.lines[1:]
	return line, true
}

// requestProject is the project a command works in, the label its config is
// pulled for (ADR 0005): the delegation's when the command names one, else
// that of the repository (or working directory) it was run for.
func (e *Entry) requestProject(req EntryRequest) string {
	if req.DelegationID != "" {
		if d, err := e.opt.Records.Load(req.DelegationID); err == nil {
			return delegationProject(d)
		}
		return ""
	}
	dir := req.Repo
	if dir == "" {
		dir = req.Cwd
	}
	if dir == "" {
		return ""
	}
	return projectOf(dir)
}

// requestRepoRoot is the root of the source repository a command works in —
// where the local delegation configuration file lives (ADR 0019): the
// delegation's recorded source repository when the command names one, else
// the root of the repository (or working directory) it was run for. Empty
// means no root could be inferred and there is no local file.
func (e *Entry) requestRepoRoot(req EntryRequest) string {
	if req.DelegationID != "" {
		if d, err := e.opt.Records.Load(req.DelegationID); err == nil {
			return sourceRepoRoot(d.SourceRepo)
		}
		return ""
	}
	dir := req.Repo
	if dir == "" {
		dir = req.Cwd
	}
	if dir == "" {
		return ""
	}
	return repoRootOf(dir)
}

func (e *Entry) reportProject(project string, now time.Time) {
	if project == "" || e.opt.ReportProject == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if now.Sub(e.seen[project]) < time.Hour {
		return
	}
	if e.seen == nil {
		e.seen = make(map[string]time.Time)
	}
	for name, at := range e.seen {
		if now.Sub(at) >= time.Hour {
			delete(e.seen, name)
		}
	}
	e.seen[project] = now
	go e.opt.ReportProject(project)
}

// Only init and status discover projects. Other configuration pulls stay read-only.
func (e *Entry) projectConfig(ctx context.Context, req EntryRequest, line *string) (*Config, error) {
	project := e.requestProject(req)
	e.reportProject(project, time.Now())
	// The local file of the source repository takes the card over field by
	// field (ADR 0019); a file that cannot be used refuses the command, it
	// never falls back to the cloud card in silence.
	cfg, _, _, err := pullEffectiveConfig(ctx, e.opt.PullConfig, project, e.requestRepoRoot(req))
	if err == nil && cfg != nil {
		// The gate-check hook reads the effective setting — after the local
		// file's field-level takeover — never the cloud card alone.
		_ = WriteGateEnabled(e.opt.Records.ConfigDir(), cfg.Settings.GateOn())
	}
	if project != "" {
		label := strings.NewReplacer("\r", " ", "\n", " ").Replace(project)
		message := "configuration unavailable"
		if err == nil && cfg != nil {
			message = "no match, using account default members"
			if cfg.ConfigSource == ConfigSourceLocalFile {
				message = "local file takes over"
			} else if cfg.Source == "project" {
				message = "matched project card"
			}
		} else {
			// A local file that cannot be used is never fallen back from in
			// silence: its reason — the file's path and the field at fault,
			// never a value of it — is what the user is told.
			var ce *ConfigError
			if errors.As(err, &ce) && (ce.Kind == ErrLocalFile || ce.Kind == ErrProfileMissing) {
				message = ce.Message
			}
		}
		*line = "Project " + label + " -> " + message
	}
	return cfg, err
}
