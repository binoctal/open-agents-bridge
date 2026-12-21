package delegation

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// The command line side of the local entry: what `open-agents-bridge delegate
// …` does. It never starts a bridge and never starts a model process. It sends
// one request to the socket of the bridge that is already running and prints
// what comes back in the shape a background command is read by.

// Exit codes of a delegation command.
const (
	// ExitOK: the command did what was asked.
	ExitOK = 0
	// ExitFailed: it was refused, or the round ended in another way than
	// completed.
	ExitFailed = 1
	// ExitUsage: the command itself was wrong.
	ExitUsage = 2
	// ExitNoBridge: the bridge is not running, or speaks another version.
	ExitNoBridge = 3
	// ExitQuotaPaused: the round waits for the engine's usage budget and
	// goes on by itself; `wait --id` follows it (ADR 0008).
	ExitQuotaPaused = 4
)

// ExitError is the failure of a delegation command, with the code the process
// ends with.
type ExitError struct {
	Code    int
	Message string
}

func (e *ExitError) Error() string { return e.Message }

// ExitCode is what the command line reads to end with this code.
func (e *ExitError) ExitCode() int { return e.Code }

// Failure is the last line of a command that could not do what was asked. It
// has a command and a status like any other answer, so the main session reads
// one shape whatever happened.
type Failure struct {
	Command      string `json:"command"`
	DelegationID string `json:"delegationId,omitempty"`
	Status       string `json:"status"`
	Reason       string `json:"reason"`
}

// Client runs one delegation command. The fields a test does not set get the
// real one.
type Client struct {
	// Out receives what the main session reads: the id of the delegation
	// first, the result last.
	Out io.Writer
	// Err receives the progress: the lines of the round as they come.
	Err io.Writer
	// Stdin is read when the message file is "-".
	Stdin io.Reader
	// Env is the environment the command inherited.
	Env []string
	// Dir is the working directory of the command.
	Dir string
	// ConfigDir is the configuration directory of the bridge.
	ConfigDir string
	// Engine is the one the commander runs on; `delegate open` needs it.
	Engine engine.Engine
	// ResolveMachine gives the machine identity of a machine name.
	ResolveMachine func(name string) (string, error)
	// Dial, Exec and NewRequestID are the outside world.
	Dial         func(path string) (net.Conn, error)
	Exec         func(program string, args, env []string) error
	NewRequestID func() string
	// Signals are the signals that end a start or send command while it
	// follows its round; nil ends it the way the runtime does. The command
	// tells the bridge which one, so the round cancelled for it says so.
	Signals <-chan os.Signal
}

// Call is one delegation command as the command line parsed it.
type Call struct {
	Command      string
	DelegationID string
	Role         string
	// MessageFile names the file the task is read from; "-" is the standard
	// input.
	MessageFile string
	KeepRunning bool
	// Detach makes start and send end as soon as the bridge accepts the
	// round; the round keeps running and wait follows it.
	Detach  bool
	Fresh   bool
	Explore bool
	// TimeoutMinutes is start's and send's --timeout, this round only; zero
	// uses the effective limit of the role's settings.
	TimeoutMinutes int
	// Readback is start's and send's --readback, and init's.
	Readback bool
	// VerifyCommand and NoVerify are init's --verify-cmd and --no-verify-cmd.
	VerifyCommand string
	NoVerify      bool
	// Refresh is init's --refresh.
	Refresh bool
	// Only is init's --only.
	Only string
	// CommitMessage is merge's --commit-message.
	CommitMessage string
	// Force is archive's --force; Confirm is prune's --yes.
	Force   bool
	Confirm bool
	Run     int
	Follow  bool
	Repo    string
	Name    string
	Title   string
	Group   string
	// Machine is what -d named, "" when nothing did.
	Machine string
	// ReasonKind and Reason are decide's --reason-kind and --reason (ADR
	// 0011). The reason text stays on this machine; only the kind is ever
	// reported. Reason is also unlock's and lock-release's user-said text;
	// Decision is lock-release's comma-separated decision list.
	ReasonKind string
	Reason     string
	Decision   string
	Paths      string
	Guards     string
	Pins       string
	Mode       string
	ReviewBy   string
	Source     string
	// Args are the words after -- of `delegate open`.
	Args []string
	// All is list's --all. View is how list, plan and auth print: ViewText
	// (the default), ViewJSON or ViewLine.
	All  bool
	View string
	// PlanSet and PlanClear are plan's operations; PlanText is the whole
	// replacement text. AuthAdd and AuthRemove are auth's operations; AuthID
	// is the record to remove and Scope the recorded scope. Reason carries
	// auth's verbatim user-said, as it does unlock's and lock-release's.
	PlanSet    bool
	PlanClear  bool
	PlanText   string
	AuthAdd    bool
	AuthRemove bool
	AuthID     string
	Scope      string
	// ConfigAction is config's operation: "init" or "show" (empty is show).
	ConfigAction string
}

// How `delegate list` prints its answer.
const (
	ViewText = ""
	ViewJSON = "json"
	ViewLine = "line"
)

// Run performs the command. It answers nil when the command did what was
// asked, and otherwise an *ExitError — after writing a line the main session
// can read as the last line of the output.
func (c *Client) Run(call Call) error {
	out, errw := c.Out, c.Err
	if out == nil {
		out = os.Stdout
	}
	if errw == nil {
		errw = os.Stderr
	}
	role := call.Role
	if call.Command == CmdStart {
		role = RoleImplementer
	}
	fail := func(code int, format string, args ...any) error {
		e := &ExitError{Code: code, Message: fmt.Sprintf(format, args...)}
		c.printFailure(out, call, role, e.Message)
		return e
	}
	if !peerSupported {
		return fail(ExitNoBridge, "%s", ErrUnsupportedSystem.Error())
	}
	if c.ResolveMachine == nil || c.Dial == nil {
		return errors.New("delegation command is not wired: no way to find the bridge")
	}
	dir := c.Dir
	if dir == "" {
		if wd, err := os.Getwd(); err == nil {
			dir = wd
		}
	}
	req := EntryRequest{
		V:              EntryVersion,
		RequestID:      c.requestID(),
		Command:        call.Command,
		DelegationID:   call.DelegationID,
		Role:           call.Role,
		Fresh:          call.Fresh,
		Explore:        call.Explore,
		Readback:       call.Readback,
		TimeoutMinutes: call.TimeoutMinutes,
		KeepRunning:    call.KeepRunning || call.Detach,
		Detach:         call.Detach,
		Run:            call.Run,
		Follow:         call.Follow,
		Repo:           call.Repo,
		Name:           call.Name,
		Title:          call.Title,
		Group:          call.Group,
		Cwd:            dir,
		VerifyCommand:  call.VerifyCommand,
		NoVerify:       call.NoVerify,
		Refresh:        call.Refresh,
		Only:           call.Only,
		CommitMessage:  call.CommitMessage,
		Force:          call.Force,
		Confirm:        call.Confirm,
		All:            call.All,
		ReasonKind:     call.ReasonKind,
		Reason:         call.Reason,
		Decision:       call.Decision,
		Paths:          call.Paths,
		Guards:         call.Guards,
		Pins:           call.Pins,
		Mode:           call.Mode,
		ReviewBy:       call.ReviewBy,
		Source:         call.Source,
		PlanSet:        call.PlanSet,
		PlanClear:      call.PlanClear,
		PlanText:       call.PlanText,
		AuthAdd:        call.AuthAdd,
		AuthRemove:     call.AuthRemove,
		AuthID:         call.AuthID,
		Scope:          call.Scope,
		ConfigAction:   call.ConfigAction,
	}
	// The platform and model the command's environment points at are the ones
	// the main session inherited: the bridge cannot see them, the command
	// tells it.
	if c.Engine != nil {
		req.CommanderHost = strings.TrimSpace(c.Engine.CommanderHost(c.Env))
		req.CommanderModel = strings.TrimSpace(c.Engine.CommanderModel(c.Env))
		if namer, ok := c.Engine.(engine.CommanderModelNamer); ok {
			req.CommanderModelAlias, req.CommanderModelAliasVariable = namer.UnresolvedCommanderAlias(c.Env)
		}
		// The commander session the command runs in, if it runs in one: the
		// gate and the spans report speak of it (ADR 0011).
		req.SessionID = c.Engine.SessionID(c.Env)
	}
	if call.Command == CmdStart || call.Command == CmdSend {
		message, err := c.message(call.MessageFile)
		if err != nil {
			return fail(ExitUsage, "读不到任务内容：%v", err)
		}
		req.Message = message
	}
	if code, message := req.problem(); code != "" {
		exit := ExitUsage
		if code == ErrCodeUnsupported {
			exit = ExitNoBridge
		}
		return fail(exit, "%s", message)
	}
	if (call.Command == CmdStart || call.Command == CmdSend) && call.TimeoutMinutes > MaxRoleTimeoutMinutes {
		fmt.Fprintf(errw, "提示：单轮时限已封顶为 %d 分钟\n", MaxRoleTimeoutMinutes)
	}
	machine, err := c.ResolveMachine(call.Machine)
	if err != nil {
		// A resolver that knows the bridge is down says so with its own code.
		var exit *ExitError
		if errors.As(err, &exit) {
			return fail(exit.Code, "%s", exit.Message)
		}
		return fail(ExitUsage, "%v", err)
	}
	// The id is the first line of the output of a command that starts a
	// round, whatever the round comes to.
	if call.Command == CmdStart || call.Command == CmdSend {
		fmt.Fprintln(out, "delegation_id="+call.DelegationID)
	}
	path := SocketPath(c.ConfigDir, machine)
	conn, err := c.Dial(path)
	if err != nil {
		return fail(ExitNoBridge, "bridge 没有在运行（连不上 %s）。委托命令不会代为启动 bridge：请先运行 open-agents-bridge start -d <电脑名>，再重试这条命令", path)
	}
	defer conn.Close()
	line, err := encodeLine(req)
	if err != nil {
		return fail(ExitUsage, "请求写不出来：%v", err)
	}
	if len(line)+1 > MaxRequestBytes {
		return fail(ExitUsage, "请求超过 1 MiB：任务内容太长了")
	}
	// The request is written and the write side stays open: the bridge reads
	// an end of file as the command being gone.
	if _, err := conn.Write(append(line, '\n')); err != nil {
		return fail(ExitNoBridge, "请求发不出去（%s）：%v", path, err)
	}
	if (call.Command != CmdStart && call.Command != CmdSend) || call.Detach {
		return c.readAnswers(call, conn, out, errw, fail, nil)
	}
	f := newFollower(call, conn, out, errw)
	out, errw = f.out, f.errw
	stop := f.watch(c.Signals)
	defer stop()
	err = c.readAnswers(call, conn, out, errw, fail, f.leftFor)
	if errors.Is(err, errLeft) {
		return f.leaving(f.leftFor(), fail)
	}
	return err
}

// errLeft is what readAnswers answers when the connection ended because the
// command itself is leaving for a signal: nothing was said yet.
var errLeft = errors.New("the command left for a signal")

// readAnswers prints what the bridge answers until the result.
// left, when set, tells a connection the command closed itself for a
// signal from one the bridge broke.
func (c *Client) readAnswers(call Call, conn net.Conn, out, errw io.Writer, fail func(int, string, ...any) error, left func() os.Signal) error {
	reader := bufio.NewReader(conn)
	for {
		raw, err := reader.ReadBytes('\n')
		if err != nil && left != nil && left() != nil {
			return errLeft
		}
		if len(raw) == 0 {
			return fail(ExitNoBridge, "bridge 在这条命令给出结果之前就断了连接（%s）。正在跑的这一轮会记为中断，bridge 不会自己重跑", call.Command)
		}
		var reply EntryReply
		if jsonErr := json.Unmarshal(raw, &reply); jsonErr != nil {
			return fail(ExitFailed, "bridge 的回答读不懂：%s", strings.TrimSpace(string(raw)))
		}
		switch reply.Type {
		case ReplyEvent:
			fmt.Fprintln(errw, reply.Line)
		case ReplyDelegation:
			fmt.Fprintln(out, "delegation_id="+reply.DelegationID)
		case ReplyResult:
			return c.finish(call, reply.Result, out, errw, fail)
		case ReplyError:
			switch reply.Error {
			case ErrCodeUnsupported:
				return fail(ExitNoBridge, "bridge 和这条命令说的不是同一版委托协议（%s）。请重启 bridge 后重试", reply.Message)
			case ErrCodeInternal:
				return fail(ExitFailed, "bridge 处理不了这条命令：%s", reply.Message)
			}
			return fail(ExitUsage, "%s", reply.Message)
		}
		if err != nil {
			// The line was cut, or nothing follows it.
			return fail(ExitNoBridge, "bridge 在这条命令给出结果之前就断了连接（%s）。正在跑的这一轮会记为中断，bridge 不会自己重跑", call.Command)
		}
	}
}

// answerHead is what a result says about how the command ended.
type answerHead struct {
	ProjectLine string `json:"projectLine,omitempty"`

	Command  string `json:"command"`
	Status   string `json:"status"`
	Ready    *bool  `json:"ready"`
	Followed bool   `json:"followed"`
	Run      int    `json:"run"`
	Reason   string `json:"reason"`
	// ResumeAt is set on a round paused for the usage budget.
	ResumeAt *time.Time `json:"resumeAt"`
}

// finish prints the result as the last line and says how the command ended.
func (c *Client) finish(call Call, blob json.RawMessage, out, errw io.Writer, fail func(int, string, ...any) error) error {
	if call.Command == CmdOpen {
		return c.openMainSession(call, blob, out, fail)
	}
	if call.Command == CmdList {
		return printList(call, blob, out, fail)
	}
	if call.Command == CmdCriteria {
		return printCriteria(call, blob, out, errw, fail)
	}
	if call.Command == CmdPlan {
		return printPlan(call, blob, out, errw, fail)
	}
	if call.Command == CmdAuth {
		return printAuth(call, blob, out, fail)
	}
	if call.Command == CmdStatus {
		printStatusOverlapLines(blob, out)
	}
	if call.Command == CmdDecisionList {
		return printDecisionList(blob, out, fail)
	}
	if call.Command == CmdConfig {
		return printConfig(call, blob, out, fail)
	}
	fmt.Fprintln(out, string(blob))
	var head answerHead
	if err := json.Unmarshal(blob, &head); err != nil {
		return fail(ExitFailed, "bridge 的结果读不懂：%s", strings.TrimSpace(string(blob)))
	}
	if head.ProjectLine != "" && (call.Command == CmdInit || call.Command == CmdStatus) {
		fmt.Fprintln(errw, head.ProjectLine)
	}
	code, what := ExitOK, ""
	switch {
	case call.Detach && (head.Command == CmdStart || head.Command == CmdSend):
		// The acceptance of a round handed over: queued or running is what
		// was asked for.
		if head.Status != StatusQueued && head.Status != StatusRunning {
			code, what = ExitFailed, orEmpty(head.Reason, "状态是 "+head.Status)
		}
	case head.Command == CmdStatus && head.Ready != nil:
		if !*head.Ready {
			code, what = ExitFailed, "现在还不能开始委托，见 problems"
		}
	case head.Command == CmdLog:
		// Showing what was recorded is a success whatever the round came to;
		// following a round to its end is not.
		switch {
		case head.Run == 0:
			code, what = ExitFailed, orEmpty(head.Reason, "没有可看的记录")
		case head.Followed && head.Status != StatusCompleted:
			code, what = ExitFailed, "这一轮"+StatusName(head.Status)
		}
	case head.Command != "":
		if head.Status != "ok" && head.Status != "ready" {
			code, what = ExitFailed, orEmpty(head.Reason, "状态是 "+head.Status)
		}
	case head.Status == StatusQuotaPaused:
		code, what = ExitQuotaPaused, "引擎额度用完，这一轮暂停"
		if head.ResumeAt != nil {
			what += "，" + clockOf(*head.ResumeAt) + " 自动续跑"
		}
		what += "；用 wait --id 等它结束"
	default:
		if head.Status != StatusCompleted {
			code, what = ExitFailed, "这一轮"+StatusName(head.Status)
		}
	}
	if code == ExitOK {
		return nil
	}
	return &ExitError{Code: code, Message: call.Command + " 没有成功：" + what}
}

// printStatusOverlapLines prints the display-only overlap warnings of a
// status answer before its JSON result. The last output line stays the JSON.
func printStatusOverlapLines(blob json.RawMessage, out io.Writer) {
	var res StatusResult
	if err := json.Unmarshal(blob, &res); err != nil {
		return
	}
	for _, overlap := range res.ChangeOverlaps {
		fmt.Fprintln(out, overlap.Line())
	}
}

// printList prints the answer of list the way --json or --line asks: the
// stage view by default, the result as JSON, or the one status-bar line
// (nothing at all when the project has no delegation).
func printList(call Call, blob json.RawMessage, out io.Writer, fail func(int, string, ...any) error) error {
	if call.View == ViewJSON {
		fmt.Fprintln(out, string(blob))
	}
	var res ListResult
	if err := json.Unmarshal(blob, &res); err != nil {
		return fail(ExitFailed, "bridge 的结果读不懂：%s", strings.TrimSpace(string(blob)))
	}
	switch call.View {
	case ViewLine:
		if res.Line != "" {
			fmt.Fprintln(out, res.Line)
		}
	case ViewText:
		if res.Status == "ok" {
			fmt.Fprintln(out, res.Text)
		}
	}
	if res.Status != "ok" {
		return &ExitError{Code: ExitFailed, Message: "list 没有成功：" + orEmpty(res.Reason, "状态是 "+res.Status)}
	}
	return nil
}

// printConfig prints the answer of `delegate config`: the human text first,
// the JSON result last — as every delegate command prints one JSON line for
// the main session to read. init's refusal for a file already there ends
// with exit code 2, and nothing was written.
func printConfig(call Call, blob json.RawMessage, out io.Writer, fail func(int, string, ...any) error) error {
	var res ConfigResult
	if err := json.Unmarshal(blob, &res); err != nil {
		return fail(ExitFailed, "bridge 的结果读不懂：%s", strings.TrimSpace(string(blob)))
	}
	if res.Text != "" {
		fmt.Fprintln(out, res.Text)
	}
	fmt.Fprintln(out, string(blob))
	if res.Status == "ok" {
		return nil
	}
	if res.Exists {
		return &ExitError{Code: ExitUsage, Message: "config init 没有成功：" + orEmpty(res.Reason, "文件已经存在")}
	}
	if res.SettingsProblem {
		return &ExitError{Code: ExitUsage, Message: "config init 没有成功：" + orEmpty(res.Reason, "云端委托卡本身的配置有问题")}
	}
	return &ExitError{Code: ExitFailed, Message: "config " + res.Action + " 没有成功：" + orEmpty(res.Reason, "状态是 "+res.Status)}
}

// openMainSession replaces the command line with the main session, started
// the way the commander's row says. A refusal is a result like any other.
func (c *Client) openMainSession(call Call, blob json.RawMessage, out io.Writer, fail func(int, string, ...any) error) error {
	var reply OpenResult
	if err := json.Unmarshal(blob, &reply); err != nil {
		return fail(ExitFailed, "bridge 的结果读不懂：%s", strings.TrimSpace(string(blob)))
	}
	if reply.Status != "ready" {
		fmt.Fprintln(out, string(blob))
		return &ExitError{Code: ExitFailed, Message: "主会话不能按指挥者的配置启动：" + reply.Reason}
	}
	if c.Engine == nil || c.Exec == nil {
		return fail(ExitUsage, "这条命令没有接引擎：不能启动主会话")
	}
	env := MainSessionEnv(c.Engine, c.Env, reply.Env)
	if reply.Workspace != "" {
		if err := os.Chdir(reply.Workspace); err != nil {
			return fail(ExitFailed, "进不了委托工作区 %s：%v", reply.Workspace, err)
		}
	}
	program, args := c.Engine.MainSessionCommand(reply.Model)
	if err := c.Exec(program, append(args, call.Args...), env); err != nil {
		return fail(ExitFailed, "主会话启动不了（%s）：%v", program, err)
	}
	return nil
}

// MainSessionEnv is the environment the main session is started with: the one
// the command inherited, without anything that names an identity, a model or a
// platform, plus what the bridge answered. A key the bridge answers replaces
// the inherited one.
func MainSessionEnv(eng engine.Engine, inherited []string, reply map[string]string) []string {
	out := make([]string, 0, len(inherited)+len(reply))
	for _, kv := range eng.SanitizeMainSessionEnv(inherited) {
		name, _, _ := strings.Cut(kv, "=")
		if _, replaced := reply[name]; !replaced {
			out = append(out, kv)
		}
	}
	keys := make([]string, 0, len(reply))
	for key := range reply {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		out = append(out, key+"="+reply[key])
	}
	return out
}

// printDecisionList prints the registry in the person-facing form. The JSON
// result remains the protocol shape inside the bridge; the command line is
// for reading the decisions themselves.
func printDecisionList(blob json.RawMessage, out io.Writer, fail func(int, string, ...any) error) error {
	var res DecisionListResult
	if err := json.Unmarshal(blob, &res); err != nil {
		return fail(ExitFailed, "bridge 的结果读不懂：%s", strings.TrimSpace(string(blob)))
	}
	if res.Status != "ok" {
		return fail(ExitFailed, "%s", orEmpty(res.Reason, "状态是 "+res.Status))
	}
	text := res.Text
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	fmt.Fprint(out, text)
	return nil
}

// printFailure writes the line a failed command ends with: the shape of a
// refused result for a round, a Failure for everything else.
func (c *Client) printFailure(out io.Writer, call Call, role, reason string) {
	var v any
	switch call.Command {
	case CmdStart, CmdSend:
		v = refusedResult(call.DelegationID, role, errors.New(reason))
	default:
		v = Failure{Command: call.Command, DelegationID: call.DelegationID, Status: StatusFailed, Reason: reason}
	}
	line, err := encodeLine(v)
	if err != nil {
		return
	}
	fmt.Fprintln(out, string(line))
}

// message reads the task from its file, or from the standard input.
func (c *Client) message(file string) (string, error) {
	if file == "" {
		return "", errors.New("--message 没有给：带一个文件，或 - 从标准输入读")
	}
	if file == "-" {
		if c.Stdin == nil {
			c.Stdin = os.Stdin
		}
		data, err := io.ReadAll(c.Stdin)
		if err != nil {
			return "", errors.New("标准输入读不了：" + err.Error())
		}
		return string(data), nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// requestID makes the id that tells a round from a replay of the same
// command.
func (c *Client) requestID() string {
	if c.NewRequestID != nil {
		return c.NewRequestID()
	}
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("req-%d", os.Getpid())
	}
	return hex.EncodeToString(buf[:])
}
