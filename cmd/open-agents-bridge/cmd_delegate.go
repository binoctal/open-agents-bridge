package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/delegation/claudecode"
	"github.com/binoctal/open-agents-bridge/internal/delegation/skill"
	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
	"github.com/spf13/cobra"
)

// `open-agents-bridge delegate …`: the seven commands the main session of a
// delegation runs (design D7 of add-local-delegation). They go to the bridge
// that is already running on this machine and never start one. Nothing here
// names an identity, a model or an engine: those are the cloud's card (D22).

// machineNamedBy is the machine a command acts for, as the command line or
// the environment names it: "" when neither does. `start` and the delegation
// commands read it the same way.
func machineNamedBy(flag string) string {
	if flag != "" {
		return flag
	}
	return os.Getenv("OPEN_AGENTS_MACHINE")
}

// delegateMachine is the machine identity the delegation commands talk to:
// the machine -d names, else the one OPEN_AGENTS_MACHINE names, else — in a
// cloud session container — the one the session environment names. The bridge
// listens for each machine identity on a socket of its own.
func delegateMachine(flag string) (string, error) {
	name := machineNamedBy(flag)
	if name == "" {
		if config.SessionEnvActive() {
			cfg, err := config.FromSessionEnv()
			if err != nil {
				return "", err
			}
			if cfg.MachineID == "" {
				return "", errors.New("the session environment names no machine")
			}
			return cfg.MachineID, nil
		}
		names, _ := config.ListMachines()
		if len(names) == 0 {
			return "", errors.New("machine name is required: pass -d <machine>. No machines are paired yet: run 'open-agents-bridge pair' first")
		}
		id, running := onlyMachine(names)
		if id != "" {
			return id, nil
		}
		if running == 0 {
			// Nothing to choose between: no bridge runs at all. Say so with
			// the code of a bridge that is down, not as a wrong command line.
			return "", &delegation.ExitError{Code: delegation.ExitNoBridge, Message: fmt.Sprintf(
				"bridge 没有在运行：这台电脑配对了几台机器（%s），没有一台的 bridge 在跑。委托命令不会代为启动 bridge：请先运行 open-agents-bridge start -d <电脑名>，再重试这条命令",
				strings.Join(names, ", "))}
		}
		return "", fmt.Errorf("machine name is required: pass -d <machine>. Paired machines: %s", strings.Join(names, ", "))
	}
	cfg, err := config.LoadMachine(name)
	if err != nil {
		return "", fmt.Errorf("machine '%s' is not paired. Run 'open-agents-bridge machines' to see the paired ones", name)
	}
	if cfg.MachineID == "" {
		return "", fmt.Errorf("machine '%s' has no machine id: pair it again", name)
	}
	return cfg.MachineID, nil
}

// onlyMachine is the machine nothing has to name: the one paired machine, or
// — among several — the one whose bridge is running here ("" when there is
// none such), and how many of their bridges run. Machines without an id do
// not count.
func onlyMachine(names []string) (string, int) {
	var ids []string
	for _, name := range names {
		if cfg, err := config.LoadMachine(name); err == nil && cfg.MachineID != "" {
			ids = append(ids, cfg.MachineID)
		}
	}
	if len(ids) == 1 {
		return ids[0], 1
	}
	var running []string
	for _, id := range ids {
		if bridgeListening(delegation.SocketPath(config.ConfigDir(), id)) {
			running = append(running, id)
		}
	}
	if len(running) == 1 {
		return running[0], 1
	}
	return "", len(running)
}

// bridgeListening tells whether a bridge answers on the local entry socket.
var bridgeListening = func(path string) bool {
	conn, err := net.DialTimeout("unix", path, 300*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// dialDelegate reaches the local entry of the bridge of a machine.
func dialDelegate(path string) (net.Conn, error) {
	return net.Dial("unix", path)
}

// wireDelegateClient is the command line of the delegation commands as this
// program runs it.
func wireDelegateClient() *delegation.Client {
	return &delegation.Client{
		Out:            os.Stdout,
		Err:            os.Stderr,
		Stdin:          os.Stdin,
		Env:            os.Environ(),
		ConfigDir:      config.ConfigDir(),
		Engine:         claudecode.New(),
		ResolveMachine: delegateMachine,
		Dial:           dialDelegate,
		Exec:           delegation.ExecMainSession,
	}
}

var (
	// newDelegateClient makes the command line a delegation command runs on.
	// A test puts one of its own in place.
	newDelegateClient = wireDelegateClient
	// delegateCmd is `open-agents-bridge delegate`.
	delegateCmd = newDelegateCmd()
)

// newDelegateCmd makes `delegate` with its commands. Each command takes
// the flags named for it — and no others.
func newDelegateCmd() *cobra.Command {
	delegate := &cobra.Command{
		Use:   "delegate",
		Short: "Hand work to other models through the bridge of this machine",
		Long: `Delegate hands a task to another model — or has one review the
work — through the bridge that is already running on this machine.
Who does what (the engine, the identity and the model of each role) is
saved on the cloud: no command here changes it.

Progress goes to the standard error, one line per event. The result is one
line of JSON, the last line of the standard output. A command that starts
a round prints delegation_id=<id> as its first line.

Exit codes:
  0  the round completed
  1  it ended another way, or the command was refused
  2  the command line is wrong
  3  the bridge is not running, or is of another version
  4  the engine's usage budget ran out: the round is paused and goes on
     by itself at the reset time; follow it with wait --id

Examples:
  open-agents-bridge delegate init --repo /work/app --name checkout
  open-agents-bridge delegate start --id dl-a1b2c3 --message task.md
  open-agents-bridge delegate send --id dl-a1b2c3 --role reviewer --message -
  open-agents-bridge delegate log --id dl-a1b2c3 --follow
  open-agents-bridge delegate cancel --id dl-a1b2c3`,
		// Alone it shows this help. A word that is not one of the commands is
		// a wrong command line, as it is for the program itself.
		Args:                  cobra.NoArgs,
		DisableFlagsInUseLine: true,
		SilenceUsage:          true,
		SilenceErrors:         true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	delegate.AddCommand(
		delegateCommand("init [--repo <path>] [--name <name>] [--title <title>] [--group <group>] [--readback] [--id <id>]",
			"Make the workspace of a delegation",
			`Makes the workspace of a delegation: a worktree of a repository, with
what the saved install command asks for and with the skill of the main
session. The id of the delegation is printed first, the result last.

--group names the thing the delegation belongs to, one line of at most 20
characters; list groups the delegations by it.

--verify-cmd is the command the bridge runs in the workspace after every
round of the implementer (its exit code and the tail of its output go into
the result). Without it a new delegation detects one from the repository
(go.mod: go test ./..., Cargo.toml: cargo test, package.json with a test
script: its package manager's test), and runs none when nothing is found;
--no-verify-cmd runs none at all.

With --id there is nothing to make: the install command and the skill are
run again in the workspace of that delegation, and --verify-cmd or
--no-verify-cmd replaces what the delegation runs after a round.

The source repository's .claude/settings.local.json is copied into the
workspace without permissions and hooks; --refresh copies it again over the
copy already there.

The project is the repository, all its submodules and the sibling
repositories added to the project on the delegation page: each gets a
worktree, laid out as in the source. --only names the submodules and
siblings to make worktrees of, separated by commas.

--readback makes the first implementation round wait for a readback round
the main session confirmed (a task with five or more criteria waits for one
anyway).`,
			"machine", "repo", "name", "title", "group", "readback", "id", "verify-cmd", "no-verify-cmd", "refresh", "only"),
		delegateCommand("regroup --id <id> --group <group>",
			"Change the group of an existing delegation",
			`Changes the group of an existing delegation, normalized to one line
of at most 20 characters. --group "" clears it. Nothing else of the record
changes: not its title, rounds, merge state or archive state.`,
			"machine", "id", "group"),
		delegateCommand("start --id <id> --message <file>",
			"Start the first round: the task goes to the implementer",
			`Starts the first round of a delegation: the task goes to the
implementer. The task is read from a file, or from the standard input when
the file is -.

It is the same as delegate send --role implementer.

The bridge checks the task's sections before the round starts (ADR 0007);
a task that lacks one is refused with exit code 2 and the reason.

--timeout <minutes> overrides the round's time limit only this once; a
value above 180 minutes is capped at 180.`,
			"machine", "id", "message", "keep-running", "explore", "readback", "timeout"),
		delegateCommand("send --id <id> --role <role> --message <file>",
			"Give a task to the implementer, a reviewer or the acceptor",
			`Gives a task to one role: the implementer, a reviewer or the
acceptor. The task is read from a file, or from the standard input when
the file is -.

The bridge checks the task's sections before the round starts (ADR 0007);
a task that lacks one is refused with exit code 2 and the reason.

--timeout <minutes> overrides the round's time limit only this once; a
value above 180 minutes is capped at 180.`,
			"machine", "id", "role", "message", "keep-running", "fresh", "explore", "readback", "timeout"),
		delegateCommand("status [--id <id>]",
			"Show a delegation, or whether this machine can start one",
			`Shows a delegation: whether a round is running, and how its rounds
ended. Without --id it says whether this machine can start a delegation
at all.`,
			"machine", "id"),
		delegateCommand("list [--all] [--json | --line]",
			"Show the delegations of this project, as stages",
			`Shows the delegations of the project this directory belongs to — no id
needed — newest first, each as its stages:

  ① 实现 ✓ → ② 评审 ✓ → ③ 实现 ● 3分

✓ ended well, ✗ ended badly or failed acceptance, ● runs now, ⏸ waits for
the engine's usage budget, ○ is queued. Under each one: what the round under
way waits for, and the problems of that round or of the latest one (quota,
denied commands, failed tools, timeouts).

A delegation belongs to the project when it was made from a repository of
the same project (its origin remote, or else the directory name), or when
this directory is inside its workspace. Archived ones are left out unless
--all is given.

--json prints the result as JSON instead; --line prints one line for a
status bar (nothing when the project has no delegation). It reads only the
records of this machine: no model, no cloud.`,
			"machine", "all", "json", "line"),
		delegateCommand("criteria --id <id> [--json]",
			"Print the frozen completion criteria of a delegation",
			`Prints the completion criteria frozen at the first implementation round,
withdrawn ones included, word for word, as the 【完成标准】 section of a
message: paste it as it is into the next message that carries criteria and
only add a withdrawal after an original text, or new ids after the last.
Before the first implementation round nothing is frozen: the standard
output stays empty and the standard error says so. --json prints the
result as JSON instead. It reads only the record: nothing changes.`,
			"machine", "id", "json"),
		delegateCommand("plan [--set <text> | --clear] [--json]",
			"Read, replace or clear the commander plan of this project",
			`Reads the commander plan of the project this directory belongs to and
prints it with its last update time. --set replaces the whole plan (1 to
4000 runes, newlines allowed); --clear removes it. The plan is only a local
record for the commander and the user: no gate, round or report consumes it.
--json prints the result as JSON instead.`,
			"machine", "set", "clear", "json"),
		delegateCommand("auth [--add --scope <scope> --user-said <text> | --remove --id <id>] [--json]",
			"Record or show standing authorizations the user explicitly said",
			`Lists the standing authorizations recorded on this machine, newest last.
--add records one: --scope says what it covers and --user-said carries the
user's exact words, unrewritten. --remove removes one by its sa-xxxxxx id.
These records are evidence for the commander and the user alone: no gate,
round or report consumes them. --json prints the result as JSON instead.`,
			"machine", "add", "remove", "id", "scope", "user-said", "json"),
		delegateCommand("log --id <id> [--run <n>]",
			"Show what was recorded of a round",
			`Shows what was recorded of a round: its events, the answer of the
model, the files it changed and the commands it was denied. With --follow
it keeps showing the lines of a round until the round ends.`,
			"machine", "id", "run", "follow"),
		delegateCommand("wait --id <id>",
			"Wait for the current round of a delegation",
			`Follows the round of a delegation that is running, paused or queued,
as start and send do, until it ends or next pauses for the usage budget.
It never stops the round: killing this command leaves the round running.
With no round under way it prints the result of the latest one.`,
			"machine", "id"),
		delegateCommand("cancel --id <id>",
			"Cancel the round of a delegation",
			`Cancels the round of a delegation that is running, or waiting to
run.`,
			"machine", "id"),
		delegateCommand("unlock --id <id> --user-said \"<text>\"",
			"Release the rework gate of a delegation, as the user said to",
			`Releases the rework gate of a delegation that stopped taking
implementer rounds after too many failed checks in a row. Run it only after
the user said, in the conversation, to go on: --user-said carries their
words, kept with the unlock. The failures so far stop counting. The user can
also unlock it on the web.`,
			"machine", "id", "user-said"),
		delegateCommand("lock-release --id <id> --decision <D1[,D2]> --user-said \"<text>\"",
			"Release locked decisions for one delegation, as the user approved",
			`Releases entries of the locked-decisions registry for one delegation
alone (ADR 0018). Run it only after the user approved changing those
decisions: --user-said carries their words, kept with the release and shown
in delegate list. This is not the rework gate's unlock.`,
			"machine", "id", "decision", "user-said"),
		newDelegateDecisionCmd(),
		newDelegateConfigCmd(),
		delegateCommand("open [--id <id>] [-- <argument>...]",
			"Start a main session the way the commander's row says",
			`Starts a Claude Code main session in this directory, with the
identity and the model the commander's row names. On success this process
becomes that session and prints nothing. With --id the session starts in
the workspace of that delegation. What follows -- is passed to claude.

How the main session is started is up to you: started by hand, every other
delegation command behaves the same.`,
			"machine", "id"),
		delegateCommand("merge --id <id> --commit-message <text>",
			"Commit what the rounds changed, in every repository of the delegation",
			`Commits what the rounds changed in each repository of the delegation —
submodules first, then siblings, then the main repository, whose commit
records the submodules' new commits — on the delegation's own branch in
that repository. The source checkouts are not touched: the result says
how to merge each branch into them. Local only.`,
			"machine", "id", "commit-message"),
		delegateCommand("archive --id <id> [--force]",
			"Remove the worktrees of a delegation, keeping its branches and records",
			`Archives a delegation: its worktrees are removed, its delegation
branches and the records of its rounds stay, and it takes no more rounds.
It is refused while a round runs or waits, and when a worktree holds
changes that are not committed or a delegation branch is in no other
branch of its source repository; --force removes them anyway, losing that
work. Archiving one again finishes removing what is left.`,
			"machine", "id", "force"),
		delegateCommand("prune [--yes]",
			"Archive every delegation that can go without losing work",
			`Lists the delegations that are not archived and whether each can be
archived without losing work: no round running or waiting, nothing left
uncommitted, every delegation branch merged or never moved. Nothing
changes unless --yes is given; then the safe ones are archived, each
checked again first.`,
			"machine", "yes"),
		delegateCommand("decide --self --reason-kind <kind> --reason \"<text>\"",
			"Record that this session will do the work itself",
			`Records a self-decision (ADR 0011): the Claude Code session that
runs this says it will do this piece of work itself — because it is small,
it is a discussion, the user asked for it directly, or it is the delegation
infrastructure itself. From then on the gate-check hook lets this session
edit that repository's code.

--reason-kind is one of small, discussion, user_asked, delegation_infra,
other; --reason is one line of at most 500 characters. The reason text
stays on this machine: only the kind ever leaves it, and only when the
platform asks (ADR 0016).

The session is read from CLAUDE_CODE_SESSION_ID (set for every process
Claude Code starts, MCP servers included); without one the decision is
refused. --repo names the repository (default: the repository of this
directory). The decision holds for this session in that repository alone.`,
			"machine", "self", "reason-kind", "reason", "repo"),
	)
	delegate.AddCommand(newDelegateStatuslineCmd())
	delegate.AddCommand(newDelegateHookCmd())
	delegate.AddCommand(newDelegateGateCheckCmd())
	delegate.AddCommand(newDelegateSetupCmd())
	return delegate
}

// statuslineTimeout bounds how long the status line waits for the bridge: a
// status bar redraws often and must never hang.
const statuslineTimeout = 2 * time.Second

// statuslineInput is the part of what Claude Code hands a status line command
// on its standard input that the line needs.
type statuslineInput struct {
	Cwd       string `json:"cwd"`
	Workspace struct {
		CurrentDir string `json:"current_dir"`
	} `json:"workspace"`
}

// newDelegateStatuslineCmd is `delegate statusline`: the status line command
// of Claude Code. It prints the one line of `delegate list --line` for the
// directory Claude Code names, and nothing — never an error — when the bridge
// is not running, is slow, or the project has no delegation.
func newDelegateStatuslineCmd() *cobra.Command {
	var machine string
	var install bool
	cmd := &cobra.Command{
		Use:   "statusline",
		Short: "Print the delegations of this project on one line, for the Claude Code status line",
		Long: `Prints one line about the delegations of the project — the rounds under
way and their stages — for the status line of Claude Code. Put it in the
Claude Code settings:

  "statusLine": {"type": "command", "command": "open-agents-bridge delegate statusline"}

It reads the directory from what Claude Code gives on the standard input
(workspace.current_dir), or uses this directory. It prints nothing and exits
0 when the bridge is not running, does not answer within two seconds, or the
project has no delegation.

With --install it writes that statusLine into your Claude Code user settings
(the settings.json of CLAUDE_CONFIG_DIR, or of ~/.claude) when they have none.
A statusLine of your own is never replaced: Claude Code runs one command
there, so --install says how to show both and changes nothing.`,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if install {
				return installStatusline(cmd.OutOrStdout())
			}
			dir := ""
			if data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 1<<20)); err == nil {
				var in statuslineInput
				if json.Unmarshal(data, &in) == nil {
					dir = in.Workspace.CurrentDir
					if dir == "" {
						dir = in.Cwd
					}
				}
			}
			var buf bytes.Buffer
			client := newDelegateClient()
			client.Out, client.Err, client.Dir = &buf, io.Discard, dir
			done := make(chan error, 1)
			go func() {
				done <- client.Run(delegation.Call{Command: delegation.CmdList, Machine: machine, View: delegation.ViewLine})
			}()
			select {
			case err := <-done:
				if err == nil {
					_, _ = cmd.OutOrStdout().Write(buf.Bytes())
				}
			case <-time.After(statuslineTimeout):
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&machine, "machine", "d", "", "Machine whose bridge to ask (default: OPEN_AGENTS_MACHINE)")
	cmd.Flags().BoolVar(&install, "install", false, "write this status line into your Claude Code settings, when they have no statusLine, and give it a refresh interval when it lacks one")
	return cmd
}

// statuslineProgram is how the statusLine names this program: by its name
// when the PATH finds it, so an upgrade that moves the binary keeps the line
// working, and by its path otherwise.
func statuslineProgram() string {
	if _, err := exec.LookPath("open-agents-bridge"); err == nil {
		return "open-agents-bridge"
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return exe
	}
	return "open-agents-bridge"
}

// installStatusline is `delegate statusline --install`.
func installStatusline(out io.Writer) error {
	claudeDir, err := skill.ClaudeConfigDir()
	if err != nil {
		return err
	}
	command := skill.StatuslineCommand(statuslineProgram())
	path, outcome, existing, err := skill.InstallStatusline(claudeDir, command)
	if err != nil {
		return &delegation.ExitError{Code: delegation.ExitFailed, Message: err.Error()}
	}
	switch outcome {
	case skill.StatuslineUnchanged:
		fmt.Fprintf(out, "状态栏已经在显示委托进度：%s\n", path)
	case skill.StatuslineUpdated:
		fmt.Fprintf(out, "已给 %s 的 statusLine 补上 refreshInterval: 5：状态栏现在每 5 秒刷新一次，委托进度会自己动。\n", path)
	case skill.StatuslineRefused:
		fmt.Fprintf(out, "%s 里已经有你自己的状态栏，没有改动它。\n%s\n", path, skill.StatuslineCombineHint(existing, command))
		return &delegation.ExitError{Code: delegation.ExitFailed, Message: "没有安装：statusLine 已经有别的命令"}
	default:
		fmt.Fprintf(out, "已把委托状态栏写进 %s\n重开 Claude Code 会话后，状态栏会显示当前项目的委托进度（bridge 在跑、项目有委托时）。\n", path)
	}
	return nil
}

// statuslineHint is the one line that tells a person the status bar does not
// show delegations yet, or "" when it does, or when the settings cannot be
// read (a hint is never worth an error).
func statuslineHint() string {
	claudeDir, err := skill.ClaudeConfigDir()
	if err != nil {
		return ""
	}
	state, _, err := skill.StatuslineState(claudeDir)
	if err != nil || state == skill.StatuslineOurs {
		return ""
	}
	if state == skill.StatuslineForeign {
		return "提示：Claude Code 状态栏是你自己的命令，没有显示委托进度；open-agents-bridge delegate statusline --install 会说明怎么两者都显示"
	}
	return "提示：Claude Code 状态栏还没显示委托进度；运行 open-agents-bridge delegate statusline --install 打开它"
}

// newDelegateGateCheckCmd is `delegate gate-check`: the PreToolUse hook that
// asks, before an edit lands in a repository, how the work is to be done —
// delegated, or declared a self-decision (ADR 0011). `delegate setup` writes
// it into the Claude Code user settings; no person types it. Exit code 2
// refuses the edit (the reason on the standard error); anything else allows
// it. It runs on this machine alone and never waits on the bridge or the
// cloud: a check that itself fails allows the edit and says so in the log.
func newDelegateGateCheckCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:           "gate-check",
		Short:         "Ask whether this session may edit the code of a repository",
		Hidden:        true,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := io.ReadAll(cmd.InOrStdin())
			if err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "gate-check 读不到 hook 输入，放行："+err.Error())
				return nil
			}
			var in delegation.GateCheckInput
			if err := json.Unmarshal(data, &in); err != nil {
				// Not a hook's input: there is nothing to judge.
				fmt.Fprintln(cmd.ErrOrStderr(), "gate-check 读不懂 hook 输入，放行："+err.Error())
				return nil
			}
			claudeDir, err := skill.ClaudeConfigDir()
			if err != nil {
				claudeDir = ""
			}
			v := delegation.GateCheck(in, delegation.GateCheckOptions{
				ConfigDir:       config.ConfigDir(),
				ClaudeConfigDir: claudeDir,
			})
			if v.Problem != "" {
				delegation.LogGateCheck(config.ConfigDir(), "放行（"+v.Problem+"）")
			}
			if v.Counted {
				delegation.LogGateCheck(config.ConfigDir(), "闸门关着，一次未表态改动记了数")
			}
			if v.Allow {
				return nil
			}
			delegation.LogGateCheck(config.ConfigDir(), "拦下一次未表态改动")
			fmt.Fprintln(cmd.ErrOrStderr(), v.Deny)
			return &delegation.ExitError{Code: 2, Message: v.Deny}
		},
	}
	return cmd
}

// newDelegateSetupCmd is `delegate setup`: it installs the entry skill into
// the person's own Claude Code skills, so that a main session opened in any
// repository knows a delegation can be started there, and the gate hook
// (ADR 0011) into the person's Claude Code user settings. A running bridge
// does the skill by itself once a delegation config is saved
// (skill.SyncEntry); this is the way to do it without one, into a single
// repository, or to turn that off.
func newDelegateSetupCmd() *cobra.Command {
	var repo string
	var off bool
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Let Claude Code in any repository start a delegation",
		Long: `Installs the delegate-entry skill into your Claude Code skills
($CLAUDE_CONFIG_DIR/skills, or ~/.claude/skills). With it, a Claude Code
session in any repository knows that work can be delegated: say "delegate
this" and it makes the delegation and directs it.

It also writes the gate hook into your Claude Code user settings
($CLAUDE_CONFIG_DIR/settings.json, or ~/.claude/settings.json): before a
session edits the code of a repository that can delegate, it must have said
how — delegated the work (delegate init) or recorded a self-decision
(delegate decide --self). Markdown, the Claude configuration, delegation
workspaces and a repository without the skill always pass; the gate can be
turned off on the Delegation page of the web app. Running setup again never
duplicates the hook.

A running bridge installs the skill by itself once a delegation config is
saved on the Delegation page, and keeps it up to date, so this command is
only needed without a running bridge.

With --repo, the skill goes into that repository only
(<repo>/.claude/skills/delegate-entry), kept out of git through the
repository's info/exclude. The gate hook always goes in the user-level
settings, whatever --repo names.

With --off, the skill is taken out of your Claude Code skills, the bridge
stops installing it, and the gate hook is taken out of the user-level
settings; running setup without --off turns both back on.

A file of your own at those places is never touched, and nothing else in
the settings file is changed.`,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			if off {
				if repo != "" {
					return fmt.Errorf("--off and --repo cannot be used together: remove <repo>/.claude/skills/%s yourself", skill.EntryDirName)
				}
				dir, err := skill.ClaudeConfigDir()
				if err != nil {
					return err
				}
				// The gate hook of the user settings goes with the skill.
				// Only the entry this program wrote is taken out.
				if path, outcome, err := skill.RemoveGateHook(dir); err != nil {
					return err
				} else if outcome == skill.GateHookRemoved {
					fmt.Fprintf(out, "Removed the delegation gate hook: %s\n", path)
				} else {
					fmt.Fprintf(out, "The delegation gate hook is not installed (%s).\n", path)
				}
				if err := skill.SetEntryOff(config.ConfigDir(), true); err != nil {
					return err
				}
				path, outcome, err := skill.RemoveEntry(dir)
				if err != nil {
					return err
				}
				if outcome == skill.EntryAbsent {
					fmt.Fprintf(out, "The delegate-entry skill is not installed (%s).\n", path)
				} else {
					fmt.Fprintf(out, "Removed the delegate-entry skill: %s\n", path)
				}
				fmt.Fprintln(out, "The bridge will not install them again; run 'open-agents-bridge delegate setup' to turn them back on.")
				return nil
			}
			// The gate hook goes in the user-level settings whatever --repo
			// names: the gate is about the person's habit of editing
			// directly, not about one repository.
			claudeDir, err := skill.ClaudeConfigDir()
			if err != nil {
				return err
			}
			exe, err := os.Executable()
			if err == nil && exe != "" {
				if real, linkErr := filepath.EvalSymlinks(exe); linkErr == nil {
					exe = real
				}
				path, outcome, err := skill.InstallGateHook(claudeDir, skill.GateHookCommand(exe))
				if err != nil {
					return err
				}
				switch outcome {
				case skill.GateHookUnchanged:
					fmt.Fprintf(out, "The delegation gate hook is up to date: %s\n", path)
				case skill.GateHookUpdated:
					fmt.Fprintf(out, "Updated the delegation gate hook: %s\n", path)
				default:
					fmt.Fprintf(out, "Installed the delegation gate hook: %s\n", path)
				}
			}
			dir := claudeDir
			if repo != "" {
				dir, err = repoClaudeDir(repo)
			}
			if err != nil {
				return err
			}
			path, outcome, err := skill.InstallEntry(dir)
			if err != nil {
				return err
			}
			if repo != "" {
				if err := workspace.ExcludeEntrySkill(repo); err != nil {
					return err
				}
			} else if err := skill.SetEntryOff(config.ConfigDir(), false); err != nil {
				return err
			}
			switch outcome {
			case skill.EntryUnchanged:
				fmt.Fprintf(out, "The delegate-entry skill is up to date: %s\n", path)
			case skill.EntryUpdated:
				fmt.Fprintf(out, "Updated the delegate-entry skill: %s\n", path)
			default:
				fmt.Fprintf(out, "Installed the delegate-entry skill: %s\n", path)
			}
			where := "a repository"
			if repo != "" {
				where = "this repository"
			}
			fmt.Fprintf(out, "Keep 'open-agents-bridge start' running, open Claude Code in %s, and ask it to delegate the work.\n", where)
			return nil
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "install into this repository only instead of your Claude Code skills")
	cmd.Flags().BoolVar(&off, "off", false, "remove the skill and the delegation gate hook from your Claude Code settings")
	return cmd
}

// repoClaudeDir is the .claude directory at the top of the git repository
// that holds path.
func repoClaudeDir(path string) (string, error) {
	out, err := exec.Command("git", "-C", path, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", fmt.Errorf("%s is not inside a git repository", path)
	}
	return filepath.Join(strings.TrimSpace(string(out)), ".claude"), nil
}

// newDelegateHookCmd is `delegate hook pretool`: the command a delegated
// session's engine runs before each tool call that edits or runs something
// (docs/delegation-loop-hardening-proposal.md, proposal 4). The bridge writes
// it into the session's startup settings; no person types it. It always
// exits 0: a refusal is printed for the engine, never signalled by a code.
func newDelegateHookCmd() *cobra.Command {
	hook := &cobra.Command{Use: "hook", Hidden: true, SilenceUsage: true, SilenceErrors: true}
	var socket, id, role string
	pretool := &cobra.Command{
		Use:           "pretool --socket <path> --id <id> --role <role>",
		Short:         "Ask the bridge whether a delegated session may make a tool call",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			delegation.PreToolHook(cmd.InOrStdin(), cmd.OutOrStdout(), func() (net.Conn, error) {
				if socket == "" {
					return nil, errors.New("no socket")
				}
				return dialDelegate(socket)
			}, id, role)
			return nil
		},
	}
	pretool.Flags().StringVar(&socket, "socket", "", "Socket of the local entry of the bridge")
	pretool.Flags().StringVar(&id, "id", "", "Id of the delegation")
	pretool.Flags().StringVar(&role, "role", "", "Role of the session")
	hook.AddCommand(pretool)
	return hook
}

// delegateCommand makes one delegation command with the flags named for it.
// Each flag is defined once, here and nowhere else.
func delegateCommand(use, short, long string, flags ...string) *cobra.Command {
	f := &delegateFlags{}
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Long:  long,
		// How the command ended is said once, by exitCode: the reason, and
		// the usage when the command line is wrong.
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return f.perform(cmd, args)
		},
	}
	for _, name := range flags {
		f.define(cmd, name)
	}
	return cmd
}

// delegateFlags are the flags of one delegation command.
type delegateFlags struct {
	machine, id, name, title, group, repo, message, role string
	timeout, verifyCmd                                   string
	keepRunning, fresh, explore, follow, readback        bool
	noVerifyCmd, refresh                                 bool
	force, yes, self                                     bool
	all, asJSON, asLine                                  bool
	only, commitMessage                                  string
	reasonKind, reason, userSaid, decision               string
	paths, guards, pins, mode, reviewBy, source          string
	setText, scope                                       string
	clear, add, remove                                   bool
	run                                                  int
}

// define adds to a command the flag of one name.
func (f *delegateFlags) define(cmd *cobra.Command, name string) {
	flags := cmd.Flags()
	switch name {
	case "machine":
		flags.StringVarP(&f.machine, "machine", "d", "", "Machine whose bridge runs the command (default: OPEN_AGENTS_MACHINE)")
	case "id":
		description := "Id of the delegation, as printed by delegate init"
		if strings.HasPrefix(cmd.Use, "auth ") {
			description = "Id of the standing authorization to remove (sa-xxxxxx)"
		}
		flags.StringVar(&f.id, "id", "", description)
	case "name":
		flags.StringVar(&f.name, "name", "", "Short name of the delegation; its workspace and branch are named after it")
	case "title":
		flags.StringVar(&f.title, "title", "", "What people read the delegation by, one line of at most 40 characters (e.g. the task in a few words)")
	case "group":
		flags.StringVar(&f.group, "group", "", "Thing the delegation belongs to, one line of at most 20 characters")
	case "repo":
		description := "Repository the workspace is made from, an absolute path (default: the repository of this directory)"
		if strings.HasPrefix(cmd.Use, "add --id ") || strings.HasPrefix(cmd.Use, "retire --id ") || strings.HasPrefix(cmd.Use, "list [--id ") {
			description = "Repository of the delegation by its rel (default: the main repository)"
		}
		flags.StringVar(&f.repo, "repo", "", description)
	case "message":
		flags.StringVar(&f.message, "message", "", "File the task is read from; - reads the standard input")
	case "role":
		flags.StringVar(&f.role, "role", "", "Who is given the task: implementer, reviewer or acceptor")
	case "keep-running":
		flags.BoolVar(&f.keepRunning, "keep-running", false, "Let the round run to its end when this command goes away before it")
	case "fresh":
		flags.BoolVar(&f.fresh, "fresh", false, "Start from a new session instead of the implementer's last one (implementer only)")
	case "explore":
		flags.BoolVar(&f.explore, "explore", false, "Explore round: the implementer reads the code and reports back without changing any file (implementer only)")
	case "readback":
		flags.BoolVar(&f.readback, "readback", false, "Readback: the implementer reads the code and says what it understood, its plan and its questions, changing no file (implementer only); on init, the first implementation round must follow one")
	case "timeout":
		flags.StringVar(&f.timeout, "timeout", "", "Time limit of this round in minutes (5 or more; values above 180 are capped at 180)")
	case "verify-cmd":
		flags.StringVar(&f.verifyCmd, "verify-cmd", "", "Command the bridge runs in the workspace after every round of the implementer, e.g. \"go test ./...\"")
	case "no-verify-cmd":
		flags.BoolVar(&f.noVerifyCmd, "no-verify-cmd", false, "Make the delegation without a verify command")
	case "refresh":
		flags.BoolVar(&f.refresh, "refresh", false, "Copy the source repository's local settings into the workspace again")
	case "only":
		flags.StringVar(&f.only, "only", "", "Submodules and sibling repositories to make worktrees of, separated by commas (default: all)")
	case "commit-message":
		flags.StringVar(&f.commitMessage, "commit-message", "", "Message of the commit made in each repository")
	case "run":
		flags.IntVar(&f.run, "run", 0, "Round to show, counting from 1; 0 is the latest")
	case "force":
		flags.BoolVar(&f.force, "force", false, "Archive even when a worktree holds work that is not merged; that work is lost")
	case "yes":
		flags.BoolVar(&f.yes, "yes", false, "Archive the safe delegations instead of only listing them")
	case "follow":
		flags.BoolVar(&f.follow, "follow", false, "Keep showing the lines of the round until it ends")
	case "self":
		flags.BoolVar(&f.self, "self", false, "Decide that this session does the work itself")
	case "reason-kind":
		flags.StringVar(&f.reasonKind, "reason-kind", "", "Kind of the reason: small, discussion, user_asked, delegation_infra or other")
	case "all":
		flags.BoolVar(&f.all, "all", false, "Show the archived delegations too")
	case "json":
		flags.BoolVar(&f.asJSON, "json", false, "Print the result as JSON")
	case "line":
		flags.BoolVar(&f.asLine, "line", false, "Print one line for a status bar")
	case "user-said":
		description := "The user's words saying to go on (kept with the unlock)"
		if strings.HasPrefix(cmd.Use, "lock-release ") {
			description = "The user's words approving the locked-decision change (kept with the release)"
		}
		if strings.HasPrefix(cmd.Use, "auth ") {
			description = "The user's exact words giving the standing authorization (stored unrewritten)"
		}
		if strings.HasPrefix(cmd.Use, "retire --id ") {
			description = "The user's exact words retiring the locked decision (shown by decision list)"
		}
		flags.StringVar(&f.userSaid, "user-said", "", description)
	case "set":
		flags.StringVar(&f.setText, "set", "", "Replace the project plan with this whole text (1 to 4000 runes)")
	case "clear":
		flags.BoolVar(&f.clear, "clear", false, "Clear the project plan")
	case "add":
		flags.BoolVar(&f.add, "add", false, "Add a standing authorization")
	case "remove":
		flags.BoolVar(&f.remove, "remove", false, "Remove a standing authorization")
	case "scope":
		flags.StringVar(&f.scope, "scope", "", "What the standing authorization covers (at most 120 runes)")
	case "decision":
		description := "Locked decision ids to release, separated by commas (e.g. D1,D2)"
		if strings.HasPrefix(cmd.Use, "add --id ") {
			description = "The locked decision itself, one line of at most 60 characters"
		}
		if strings.HasPrefix(cmd.Use, "retire --id ") {
			description = "Id of the locked decision to retire (e.g. D1)"
		}
		flags.StringVar(&f.decision, "decision", "", description)
	case "paths":
		flags.StringVar(&f.paths, "paths", "", "Path globs the locked decision governs, separated by commas")
	case "guards":
		flags.StringVar(&f.guards, "guards", "", "Guard test path globs of the locked decision, separated by commas")
	case "pins":
		flags.StringVar(&f.pins, "pins", "", "Pinned facts as file:contains items, separated by commas")
	case "mode":
		flags.StringVar(&f.mode, "mode", "", "warn or block (default: warn)")
	case "review-by":
		flags.StringVar(&f.reviewBy, "review-by", "", "Date the locked decision should be reviewed by, YYYY-MM-DD")
	case "source":
		flags.StringVar(&f.source, "source", "", "Commit id or the user's words the locked decision comes from")
	case "reason":
		flags.StringVar(&f.reason, "reason", "", "One line saying why this session does the work itself (kept on this machine)")
	}
}

// perform makes the call of one command and hands it to the command line.
// What is wrong with the command line is said here, before anything reaches a
// bridge.
func (f *delegateFlags) perform(cmd *cobra.Command, args []string) error {
	call := delegation.Call{Command: cmd.Name(), Machine: f.machine}
	if cmd.Parent() != nil && cmd.Parent().Name() == "decision" {
		switch cmd.Name() {
		case "add":
			call.Command = delegation.CmdDecisionAdd
		case "list":
			call.Command = delegation.CmdDecisionList
		case "retire":
			call.Command = delegation.CmdDecisionRetire
		}
	}
	if cmd.Parent() != nil && cmd.Parent().Name() == "config" {
		call.Command = delegation.CmdConfig
		call.ConfigAction = cmd.Name()
	}
	// No command takes a word of its own. `open` takes what follows --.
	switch atDash := cmd.ArgsLenAtDash(); {
	case atDash > 0:
		return f.usage(cmd, "arguments of the main session go after --")
	case call.Command == delegation.CmdOpen && atDash == 0:
		call.Args = args
	case len(args) > 0:
		return f.usage(cmd, "%s takes no arguments: %s", call.Command, strings.Join(args, " "))
	}
	call.DelegationID, call.Role, call.MessageFile = f.id, f.role, f.message
	call.KeepRunning, call.Fresh, call.Run, call.Follow = f.keepRunning, f.fresh, f.run, f.follow
	call.Explore, call.Readback = f.explore, f.readback
	call.VerifyCommand, call.NoVerify, call.Refresh = f.verifyCmd, f.noVerifyCmd, f.refresh
	call.Repo, call.Name, call.Title, call.Group = f.repo, f.name, f.title, f.group
	call.Only, call.CommitMessage = f.only, f.commitMessage
	call.Force, call.Confirm = f.force, f.yes
	call.ReasonKind, call.Reason = f.reasonKind, f.reason
	call.Decision = f.decision
	call.Paths, call.Guards, call.Pins = f.paths, f.guards, f.pins
	call.Mode, call.ReviewBy, call.Source = f.mode, f.reviewBy, f.source
	call.All = f.all
	call.PlanSet, call.PlanClear, call.PlanText = cmd.Flags().Changed("set"), f.clear, f.setText
	call.AuthAdd, call.AuthRemove, call.AuthID, call.Scope = f.add, f.remove, f.id, f.scope
	if call.Command == delegation.CmdAuth {
		// auth's --id names a standing authorization, not a delegation.
		call.DelegationID = ""
	}
	switch {
	case f.asJSON:
		call.View = delegation.ViewJSON
	case f.asLine:
		call.View = delegation.ViewLine
	}
	switch call.Command {
	case delegation.CmdList:
		if f.asJSON && f.asLine {
			return f.usage(cmd, "--json and --line do not go together")
		}
	case delegation.CmdStart, delegation.CmdSend:
		if cmd.Flags().Changed("timeout") {
			minutes, err := strconv.Atoi(f.timeout)
			if err != nil || minutes < delegation.MinTimeoutMinutes {
				return f.usage(cmd, "%s", delegation.ErrTimeoutOverride.Error())
			}
			call.TimeoutMinutes = minutes
		}
		switch {
		case f.id == "":
			return f.usage(cmd, "--id is required: the id printed by delegate init")
		case f.message == "":
			return f.usage(cmd, "--message is required: a file, or - for the standard input")
		case f.role == "" && call.Command == delegation.CmdSend:
			return f.usage(cmd, "--role is required: implementer, reviewer or acceptor")
		}
	case delegation.CmdInit:
		switch {
		case f.verifyCmd != "" && f.noVerifyCmd:
			return f.usage(cmd, "--verify-cmd and --no-verify-cmd do not go together")
		}
	case delegation.CmdMerge:
		switch {
		case f.id == "":
			return f.usage(cmd, "--id is required: the id printed by delegate init")
		case strings.TrimSpace(f.commitMessage) == "":
			return f.usage(cmd, "--commit-message is required")
		}
	case delegation.CmdLog, delegation.CmdCancel, delegation.CmdArchive, delegation.CmdWait, delegation.CmdCriteria:
		if f.id == "" {
			return f.usage(cmd, "--id is required: the id printed by delegate init")
		}
	case delegation.CmdRegroup:
		switch {
		case f.id == "":
			return f.usage(cmd, "--id is required: the id printed by delegate init")
		case !cmd.Flags().Changed("group"):
			return f.usage(cmd, "--group is required: a group name, or \"\" to clear it")
		}
	case delegation.CmdPlan:
		setGiven := cmd.Flags().Changed("set")
		switch {
		case setGiven && f.clear:
			return f.usage(cmd, "--set and --clear do not go together")
		case setGiven && f.setText == "":
			return f.usage(cmd, "--set requires the plan text")
		}
	case delegation.CmdAuth:
		scopeGiven, userSaidGiven, idGiven := cmd.Flags().Changed("scope"), cmd.Flags().Changed("user-said"), cmd.Flags().Changed("id")
		switch {
		case f.add && f.remove:
			return f.usage(cmd, "--add and --remove do not go together")
		case f.add:
			switch {
			case idGiven:
				return f.usage(cmd, "--add does not take --id")
			case !scopeGiven || f.scope == "":
				return f.usage(cmd, "--scope is required: what the standing authorization covers")
			case !userSaidGiven || f.userSaid == "":
				return f.usage(cmd, "--user-said is required: the user's exact words")
			}
			call.Reason = f.userSaid
		case f.remove:
			switch {
			case scopeGiven || userSaidGiven:
				return f.usage(cmd, "--remove does not take --scope or --user-said")
			case !idGiven || f.id == "":
				return f.usage(cmd, "--id is required: the standing authorization to remove")
			case !delegation.ValidStandingAuthorizationID(f.id):
				return f.usage(cmd, "--id must be sa- plus six lower-case letters or digits")
			}
		case scopeGiven || userSaidGiven || idGiven:
			return f.usage(cmd, "--scope, --user-said and --id go with --add or --remove")
		}
	case delegation.CmdDecisionAdd:
		switch {
		case f.id == "":
			return f.usage(cmd, "--id is required: the id printed by delegate init")
		case strings.TrimSpace(f.decision) == "":
			return f.usage(cmd, "--decision is required: the locked decision in one line")
		case utf8.RuneCountInString(strings.TrimSpace(f.decision)) > 60:
			return f.usage(cmd, "--decision is over 60 characters")
		case strings.TrimSpace(f.paths) == "":
			return f.usage(cmd, "--paths is required: path globs, separated by commas")
		case strings.TrimSpace(f.guards) == "":
			return f.usage(cmd, "--guards is required: guard test path globs, separated by commas")
		case f.mode != "" && f.mode != "warn" && f.mode != "block":
			return f.usage(cmd, "--mode must be warn or block")
		}
		if f.reviewBy != "" {
			if _, err := time.Parse("2006-01-02", f.reviewBy); err != nil {
				return f.usage(cmd, "--review-by must be YYYY-MM-DD")
			}
		}
	case delegation.CmdDecisionRetire:
		switch {
		case f.id == "":
			return f.usage(cmd, "--id is required: the id printed by delegate init")
		case strings.TrimSpace(f.decision) == "":
			return f.usage(cmd, "--decision is required: the locked decision id to retire")
		case strings.TrimSpace(f.userSaid) == "":
			return f.usage(cmd, "--user-said is required: the user's exact words")
		}
		call.Reason = f.userSaid
	case delegation.CmdDecisionList:
		if f.repo != "" && f.id == "" {
			return f.usage(cmd, "--repo only goes with --id: it names one repository of that delegation")
		}
	case delegation.CmdUnlock:
		switch {
		case f.id == "":
			return f.usage(cmd, "--id is required: the id printed by delegate init")
		case strings.TrimSpace(f.userSaid) == "":
			return f.usage(cmd, "--user-said is required: the user's words saying to go on")
		}
		call.Reason = f.userSaid
	case delegation.CmdLockRelease:
		switch {
		case f.id == "":
			return f.usage(cmd, "--id is required: the id printed by delegate init")
		case strings.TrimSpace(f.decision) == "":
			return f.usage(cmd, "--decision is required: locked decision ids, separated by commas")
		case strings.TrimSpace(f.userSaid) == "":
			return f.usage(cmd, "--user-said is required: the user's words approving the locked-decision change")
		}
		call.Reason = f.userSaid
	case delegation.CmdDecide:
		switch {
		case !f.self:
			return f.usage(cmd, "--self is required: decide records that this session does the work itself")
		case f.reasonKind == "":
			return f.usage(cmd, "--reason-kind is required: small, discussion, user_asked, delegation_infra or other")
		case f.reason == "":
			return f.usage(cmd, "--reason is required: one line saying why")
		}
	}
	client := newDelegateClient()
	if (call.Command == delegation.CmdStart || call.Command == delegation.CmdSend) && !call.Detach {
		stop := followSignals(client)
		defer stop()
	}
	err := client.Run(call)
	// The readiness check and the stage view say once more, on the standard
	// error, that the status bar can show delegations. The result and the
	// exit code stay as they were.
	if err == nil && (call.Command == delegation.CmdStatus && call.DelegationID == "" ||
		call.Command == delegation.CmdList && call.View == delegation.ViewText) {
		if hint := statuslineHint(); hint != "" {
			fmt.Fprintln(cmd.ErrOrStderr(), hint)
		}
	}
	return err
}

// followSignals readies a start or send that follows its round for the two
// ways it can be cut short. A closed output (`| head`) no longer kills the
// process with SIGPIPE: the write fails, the command says so and follows the
// round to its end. SIGINT, SIGTERM and SIGHUP end it, after it told the
// bridge which one, so that the round cancelled for it says why.
func followSignals(client *delegation.Client) (stop func()) {
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	ends := make(chan os.Signal, 1)
	signal.Notify(ends, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	client.Signals = ends
	return func() {
		signal.Stop(ends)
		signal.Stop(pipe)
	}
}

// usage is a command line that is wrong. The reason and the usage of the
// command are said by exitCode; the code is 2.
func (f *delegateFlags) usage(cmd *cobra.Command, format string, args ...any) error {
	return &delegation.ExitError{Code: delegation.ExitUsage, Message: fmt.Sprintf(format, args...)}
}
