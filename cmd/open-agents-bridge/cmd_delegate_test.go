package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/delegation/claudecode"
	"github.com/binoctal/open-agents-bridge/internal/delegation/skill"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// `open-agents-bridge delegate …` as the main session runs it. Task 6.3: the
// seven commands of design D7, the flags they take and the ones they do not,
// the exit codes, and that no command ever starts a bridge.

const (
	testMachineName = "work"
	testMachineID   = "m1"
	testDelegation  = "dl-a1b2c3"
)

// executed is a main session `delegate open` wanted to start.
type executed struct {
	program string
	args    []string
	env     []string
}

// cli is the command line of the program under a test: a home of its own with
// one paired machine, what the commands printed, and the command line they ran
// on — wired as the program wires it, writing to buffers.
type cli struct {
	home  string
	out   bytes.Buffer
	errs  bytes.Buffer
	stdin *strings.Reader
	// dials are the sockets the commands tried to reach.
	dials []string
	// dial is how they tried; exec is what `delegate open` did instead of
	// replacing this process.
	dial func(path string) (net.Conn, error)
	exec *executed
}

// newCLI puts the command line of the program in a home of its own.
func newCLI(t *testing.T) *cli {
	t.Helper()
	// A short home of its own: nothing of the user's bridge configuration is
	// read, and the socket path stays within what the system accepts.
	home, err := os.MkdirTemp("", "oadl")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("OPEN_AGENTS_MACHINE", "")
	t.Setenv("SESSION_TOKEN", "")
	// The Claude Code settings are the ones of this home.
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if err := config.SaveMachine(testMachineName, &config.Config{MachineID: testMachineID}); err != nil {
		t.Fatal(err)
	}
	c := &cli{home: home, stdin: strings.NewReader(""), dial: dialDelegate}
	previous, previousCmd := newDelegateClient, delegateCmd
	newDelegateClient = func() *delegation.Client {
		client := previous()
		client.Out, client.Err, client.Stdin = &c.out, &c.errs, c.stdin
		// The environment of a test process is nobody's business: the commands
		// get one that is clean.
		client.Env = []string{"PATH=/bin", "HOME=" + home, "LANG=C"}
		client.Dial = func(path string) (net.Conn, error) {
			c.dials = append(c.dials, path)
			return c.dial(path)
		}
		client.Exec = func(program string, args, env []string) error {
			c.exec = &executed{program: program, args: args, env: env}
			return nil
		}
		return client
	}
	// A fresh command tree: the flags of a command keep the value of an
	// earlier run in a process that runs more than one.
	rootCmd.RemoveCommand(previousCmd)
	delegateCmd = newDelegateCmd()
	rootCmd.AddCommand(delegateCmd)
	rootCmd.SetOut(&c.out)
	rootCmd.SetErr(&c.errs)
	t.Cleanup(func() {
		newDelegateClient = previous
		rootCmd.RemoveCommand(delegateCmd)
		delegateCmd = previousCmd
		rootCmd.AddCommand(previousCmd)
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		if err := os.RemoveAll(home); err != nil {
			t.Error(err)
		}
	})
	return c
}

// run performs one command line and answers the code the process ends with.
func (c *cli) run(t *testing.T, args ...string) int {
	t.Helper()
	c.out.Reset()
	c.errs.Reset()
	rootCmd.SetArgs(args)
	return run()
}

// lines splits what a command printed on the standard output.
func (c *cli) lines(t *testing.T) []string {
	t.Helper()
	text := strings.TrimSuffix(c.out.String(), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// last decodes the last line of the standard output, the result of the command.
func (c *cli) last(t *testing.T, v any) {
	t.Helper()
	lines := c.lines(t)
	if len(lines) == 0 {
		t.Fatal("nothing on the standard output")
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), v); err != nil {
		t.Fatalf("the last line is not JSON: %s", lines[len(lines)-1])
	}
}

// socket is where the bridge of the paired machine would listen.
func (c *cli) socket() string {
	return delegation.SocketPath(config.ConfigDir(), testMachineID)
}

// delegateCommands are the seven commands, in the order of the help.
func delegateCommands(t *testing.T) []*cobra.Command {
	t.Helper()
	var cmds []*cobra.Command
	for _, cmd := range delegateCmd.Commands() {
		// A hidden command is the engine's (the tool hook), not a person's.
		if !cmd.Hidden {
			cmds = append(cmds, cmd)
		}
	}
	sort.Slice(cmds, func(i, j int) bool { return cmds[i].Name() < cmds[j].Name() })
	return cmds
}

// flagNames are all the flags a command takes, its own and the inherited.
func flagNames(cmd *cobra.Command) []string {
	var names []string
	take := func(flags *pflag.FlagSet) {
		flags.VisitAll(func(flag *pflag.Flag) { names = append(names, flag.Name) })
	}
	take(cmd.NonInheritedFlags())
	take(cmd.InheritedFlags())
	sort.Strings(names)
	return names
}

// The help lists its commands, and nothing else to run.
//
// Spec scenario 「`delegate --help` 列出七条子命令」.
func TestDelegateHelpListsItsCommands(t *testing.T) {
	c := newCLI(t)
	if code := c.run(t, "delegate", "--help"); code != 0 {
		t.Fatalf("exit code %d, errors:\n%s", code, c.errs.String())
	}
	var listed []string
	inList := false
	for _, line := range c.lines(t) {
		if strings.HasPrefix(line, "Available Commands:") {
			inList = true
			continue
		}
		// The list ends at its first line that is not an entry.
		if !inList {
			continue
		}
		if !strings.HasPrefix(line, "  ") {
			break
		}
		if fields := strings.Fields(line); len(fields) > 0 {
			listed = append(listed, fields[0])
		}
	}
	want := []string{"archive", "auth", "cancel", "config", "criteria", "decide", "decision", "init", "list", "lock-release", "log", "merge", "open", "plan", "prune", "regroup", "send", "setup", "start", "status", "statusline", "unlock", "wait"}
	if strings.Join(listed, " ") != strings.Join(want, " ") {
		t.Fatalf("the help lists %q, not %q:\n%s", listed, want, c.out.String())
	}
	// The program lists `delegate` among its commands.
	if code := c.run(t, "--help"); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if !strings.Contains(c.out.String(), "  delegate ") {
		t.Errorf("the program's help does not list delegate:\n%s", c.out.String())
	}
	// Alone, the command shows the same help.
	if code := c.run(t, "delegate"); code != 0 || !strings.Contains(c.out.String(), "Available Commands:") {
		t.Fatalf("alone: exit code %d, output:\n%s", code, c.out.String())
	}
}

// Each command takes the flags of design D7 and no others: nothing names an
// identity, a model, an engine or a permission (design D22).
//
// Spec scenario 「`send --help` 里没有档案或模型参数」.
func TestDelegateCommandsTakeOnlyTheirOwnFlags(t *testing.T) {
	c := newCLI(t)
	want := map[string][]string{
		"archive":      {"force", "help", "id", "machine"},
		"auth":         {"add", "help", "id", "json", "machine", "remove", "scope", "user-said"},
		"cancel":       {"help", "id", "machine"},
		"config":       {"help"},
		"decide":       {"help", "machine", "reason", "reason-kind", "repo", "self"},
		"decision":     {"help"},
		"init":         {"group", "help", "id", "machine", "name", "no-verify-cmd", "only", "readback", "refresh", "repo", "title", "verify-cmd"},
		"criteria":     {"help", "id", "json", "machine"},
		"list":         {"all", "help", "json", "line", "machine"},
		"lock-release": {"decision", "help", "id", "machine", "user-said"},
		"log":          {"follow", "help", "id", "machine", "run"},
		"merge":        {"commit-message", "help", "id", "machine"},
		"open":         {"help", "id", "machine"},
		"plan":         {"clear", "help", "json", "machine", "set"},
		"prune":        {"help", "machine", "yes"},
		"regroup":      {"group", "help", "id", "machine"},
		"send":         {"explore", "fresh", "help", "id", "keep-running", "machine", "message", "readback", "role", "timeout"},
		"setup":        {"help", "off", "repo"},
		"start":        {"explore", "help", "id", "keep-running", "machine", "message", "readback", "timeout"},
		"status":       {"help", "id", "machine"},
		"statusline":   {"help", "install", "machine"},
		"unlock":       {"help", "id", "machine", "user-said"},
		"wait":         {"help", "id", "machine"},
	}
	commands := delegateCommands(t)
	if len(commands) != len(want) {
		t.Fatalf("%d commands, not %d", len(commands), len(want))
	}
	for _, cmd := range commands {
		// Every command takes --help; the library adds it when the command runs.
		cmd.InitDefaultHelpFlag()
		if got := flagNames(cmd); strings.Join(got, " ") != strings.Join(want[cmd.Name()], " ") {
			t.Errorf("%s takes the flags %q, not %q", cmd.Name(), got, want[cmd.Name()])
		}
	}
	if code := c.run(t, "delegate", "send", "--help"); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	_, flags, _ := strings.Cut(c.out.String(), "Flags:")
	for _, word := range []string{"profile", "model", "engine", "identity", "permission"} {
		if strings.Contains(strings.ToLower(flags), word) {
			t.Errorf("the flags of send mention %q:\n%s", word, flags)
		}
	}
}

// A bridge that is not running ends the command with 3, says so, and is not
// started by the command.
//
// Spec: the commands never start a bridge (it is started by the user alone).
func TestDelegateEndsWithThreeWhenNoBridgeIsRunning(t *testing.T) {
	c := newCLI(t)
	t.Setenv("OPEN_AGENTS_MACHINE", testMachineName)
	before := daemons(t)
	code := c.run(t, "delegate", "status")
	if code != delegation.ExitNoBridge {
		t.Fatalf("exit code %d, output:\n%s%s", code, c.out.String(), c.errs.String())
	}
	var failure delegation.Failure
	c.last(t, &failure)
	path := c.socket()
	if failure.Command != "status" || failure.Status != "failed" || !strings.Contains(failure.Reason, "bridge 没有在运行") || !strings.Contains(failure.Reason, path) {
		t.Errorf("the result does not say the bridge is not running at %s: %+v", path, failure)
	}
	if !strings.Contains(c.errs.String(), "Error: bridge 没有在运行") || !strings.Contains(c.errs.String(), "委托命令不会代为启动 bridge") {
		t.Errorf("the reason is not on the standard error:\n%s", c.errs.String())
	}
	if strings.Contains(c.errs.String(), "Usage:") {
		t.Errorf("a bridge that is not running is not a wrong command line:\n%s", c.errs.String())
	}
	// It tried the bridge of the machine -d names, and made nothing.
	if strings.Join(c.dials, " ") != path {
		t.Errorf("dialled %q, not %s", c.dials, path)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the command left something at the socket path: %v", err)
	}
	if got := daemons(t); got != before {
		t.Errorf("%d bridge daemons before the command, %d after", before, got)
	}
	// A command that starts a round ends the same way, result line and all.
	c.stdin = strings.NewReader("把接口改一下")
	code = c.run(t, "delegate", "start", "-d", testMachineName, "--id", testDelegation, "--message", "-")
	if code != delegation.ExitNoBridge || len(c.dials) != 2 {
		t.Fatalf("start: exit code %d, dialled %q", code, c.dials)
	}
	lines := c.lines(t)
	if len(lines) != 2 || lines[0] != "delegation_id="+testDelegation {
		t.Fatalf("start printed %q", lines)
	}
	var result delegation.Result
	if err := json.Unmarshal([]byte(lines[1]), &result); err != nil {
		t.Fatalf("the last line is not a result: %s", lines[1])
	}
	if result.Status != delegation.StatusRefused || result.Role != delegation.RoleImplementer || !strings.Contains(result.Reason, "bridge 没有在运行") {
		t.Errorf("the result is not the refusal of a round: %s", lines[1])
	}
	if got := daemons(t); got != before {
		t.Errorf("%d bridge daemons before the commands, %d after", before, got)
	}
}

// A machine that is not paired is a wrong command line: nothing is dialled.
func TestDelegateNamesTheMachineItDials(t *testing.T) {
	c := newCLI(t)
	code := c.run(t, "delegate", "status", "-d", "elsewhere")
	if code != delegation.ExitUsage || len(c.dials) != 0 {
		t.Fatalf("exit code %d, dialled %q", code, c.dials)
	}
	var failure delegation.Failure
	c.last(t, &failure)
	if failure.Reason != "machine 'elsewhere' is not paired. Run 'open-agents-bridge machines' to see the paired ones" {
		t.Errorf("reason %q", failure.Reason)
	}
	if !strings.Contains(c.errs.String(), "Usage:") {
		t.Errorf("a wrong command line does not show the usage:\n%s", c.errs.String())
	}
}

// What the bridge would refuse is refused before anything is sent, with the
// words of the bridge, and the line a main session reads.
func TestDelegateRefusesWhatIsWrongBeforeDialing(t *testing.T) {
	cases := []struct {
		name, role, id, task string
		fresh, explore, rb   bool
		reason               string
	}{
		{name: "a role that is not a role", role: "boss", id: testDelegation, task: "做点什么",
			reason: "「boss」不是可以委托的角色"},
		{name: "an id that is not an id", role: "reviewer", id: "not-an-id", task: "评审一下",
			reason: "委托编号"},
		{name: "a task that is empty", role: "reviewer", id: testDelegation, task: " \n\t\n",
			reason: "任务内容"},
		{name: "a fresh session for a reviewer", role: "reviewer", id: testDelegation, task: "评审一下", fresh: true,
			reason: "只有执行者可以带 --fresh：评审者和验收者每一轮都用新会话"},
		{name: "an explore round for a reviewer", role: "reviewer", id: testDelegation, task: "评审一下", explore: true,
			reason: "只有执行者可以带 --explore"},
		{name: "a readback for a reviewer", role: "reviewer", id: testDelegation, task: "评审一下", rb: true,
			reason: "--readback"},
		{name: "a readback that is also an explore", role: "implementer", id: testDelegation, task: "看一下", explore: true, rb: true,
			reason: "--readback"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCLI(t)
			c.stdin = strings.NewReader(tc.task)
			args := []string{"delegate", "send", "--id", tc.id, "--role", tc.role, "--message", "-"}
			if tc.fresh {
				args = append(args, "--fresh")
			}
			if tc.explore {
				args = append(args, "--explore")
			}
			if tc.rb {
				args = append(args, "--readback")
			}
			code := c.run(t, args...)
			if code != delegation.ExitUsage || len(c.dials) != 0 {
				t.Fatalf("exit code %d, dialled %q, output:\n%s%s", code, c.dials, c.out.String(), c.errs.String())
			}
			var result delegation.Result
			c.last(t, &result)
			if result.DelegationID != tc.id || result.Role != tc.role || result.Status != delegation.StatusRefused || !strings.Contains(result.Reason, tc.reason) {
				t.Errorf("the result does not say why: %s", c.lines(t)[0])
			}
			if !strings.Contains(c.errs.String(), "Error: "+strings.TrimSpace(result.Reason)) || len(c.lines(t)) != 1 {
				t.Errorf("the refusal is not said once on each side:\n%s---\n%s", c.out.String(), c.errs.String())
			}
		})
	}
}

// A command line that is wrong is said with the usage of the command, ends
// with 2, and reaches no bridge.
func TestDelegateSaysWhatIsWrongWithTheCommandLine(t *testing.T) {
	cases := []struct {
		args   []string
		reason string
	}{
		{args: []string{"delegate", "start", "--message", "-"}, reason: "--id is required: the id printed by delegate init"},
		{args: []string{"delegate", "start", "--id", testDelegation}, reason: "--message is required: a file, or - for the standard input"},
		{args: []string{"delegate", "send", "--id", testDelegation, "--message", "-"}, reason: "--role is required: implementer, reviewer or acceptor"},
		{args: []string{"delegate", "log"}, reason: "--id is required: the id printed by delegate init"},
		{args: []string{"delegate", "cancel"}, reason: "--id is required: the id printed by delegate init"},
		{args: []string{"delegate", "lock-release", "--id", testDelegation, "--user-said", "可以改"}, reason: "--decision is required: locked decision ids, separated by commas"},
		{args: []string{"delegate", "lock-release", "--id", testDelegation, "--decision", "D1"}, reason: "--user-said is required: the user's words approving the locked-decision change"},
		{args: []string{"delegate", "send", "--id", testDelegation, "--role", "reviewer", "--model", "big", "--message", "-"}, reason: "unknown flag: --model"},
		{args: []string{"delegate", "send", "--id", testDelegation, "--role", "reviewer", "--profile", "pc", "--message", "-"}, reason: "unknown flag: --profile"},
		{args: []string{"delegate", "start", "--id", testDelegation, "--role", "implementer", "--message", "-"}, reason: "unknown flag: --role"},
		{args: []string{"delegate", "status", "extra"}, reason: "status takes no arguments: extra"},
		{args: []string{"delegate", "open", "--continue"}, reason: "unknown flag: --continue"},
		{args: []string{"delegate", "open", "--id", testDelegation, "stay", "--", "--continue"}, reason: "arguments of the main session go after --"},
		{args: []string{"delegate", "bogus"}, reason: `unknown command "bogus" for "open-agents-bridge delegate"`},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args[1:], " "), func(t *testing.T) {
			c := newCLI(t)
			c.stdin = strings.NewReader("做点什么")
			code := c.run(t, tc.args...)
			if code != delegation.ExitUsage || len(c.dials) != 0 || c.out.Len() != 0 {
				t.Fatalf("exit code %d, dialled %q, output:\n%s%s", code, c.dials, c.out.String(), c.errs.String())
			}
			if !strings.Contains(c.errs.String(), "Error: "+tc.reason) || !strings.Contains(c.errs.String(), "Usage:") {
				t.Errorf("the reason %q and the usage are not said:\n%s", tc.reason, c.errs.String())
			}
		})
	}
}

// fakeBridge listens where the bridge of the paired machine listens, keeps
// what it is asked, and answers each request with lines of the test's making.
type fakeBridge struct {
	mu       sync.Mutex
	requests []delegation.EntryRequest
	answer   func(delegation.EntryRequest) []string
}

// listenFakeBridge starts a bridge that answers with answer.
func listenFakeBridge(t *testing.T, c *cli, answer func(delegation.EntryRequest) []string) *fakeBridge {
	t.Helper()
	path := c.socket()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	b := &fakeBridge{answer: answer}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			b.serve(conn)
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	return b
}

// serve answers the one request of a connection.
func (b *fakeBridge) serve(conn net.Conn) {
	defer conn.Close()
	raw, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil && len(raw) == 0 {
		return
	}
	var req delegation.EntryRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return
	}
	b.mu.Lock()
	b.requests = append(b.requests, req)
	lines := b.answer(req)
	b.mu.Unlock()
	for _, line := range lines {
		if _, err := fmt.Fprintln(conn, line); err != nil {
			return
		}
	}
}

// asked is what the bridge was asked so far.
func (b *fakeBridge) asked(t *testing.T) []delegation.EntryRequest {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]delegation.EntryRequest(nil), b.requests...)
}

// answering makes a bridge that answers the seven commands the way the real
// one does when all goes well, and fails the round of a reviewer.
func answering(req delegation.EntryRequest) []string {
	switch req.Command {
	case delegation.CmdInit:
		return []string{
			`{"type":"delegation","delegationId":"` + testDelegation + `"}`,
			`{"type":"result","result":{"command":"init","status":"ok"}}`,
		}
	case delegation.CmdOpen:
		return []string{`{"type":"result","result":{"command":"open","status":"ready","kind":"host-login","model":"big"}}`}
	case delegation.CmdStatus:
		return []string{`{"type":"result","result":{"command":"status","status":"ok"}}`}
	}
	role, status := req.Role, delegation.StatusCompleted
	if role == "" {
		role = delegation.RoleImplementer
	}
	if role == delegation.RoleReviewer {
		status = delegation.StatusFailed
	}
	result, err := json.Marshal(map[string]any{
		"delegationId": req.DelegationID, "run": 1, "role": role, "status": status,
		"model": "glm-x", "filesChanged": []string{}, "commandsDenied": []string{},
	})
	if err != nil {
		return nil
	}
	event, err := json.Marshal(delegation.EntryReply{
		Type: delegation.ReplyEvent,
		Line: "委托 " + req.DelegationID + "  第 1 轮  " + role,
	})
	if err != nil {
		return nil
	}
	return []string{string(event), `{"type":"result","result":` + string(result) + `}`}
}

// The commands reach the bridge of the machine through its socket, in the
// shape the bridge reads, and print what it answers the way a main session
// reads it (design D7).
func TestDelegateTalksToTheBridgeOfTheMachine(t *testing.T) {
	c := newCLI(t)
	b := listenFakeBridge(t, c, answering)
	path := c.socket()

	// A round that completes: the id first, the result last, the progress on
	// the standard error, and the code 0.
	c.stdin = strings.NewReader("把接口改一下\n")
	code := c.run(t, "delegate", "start", "-d", testMachineName, "--id", testDelegation, "--message", "-")
	if code != delegation.ExitOK {
		t.Fatalf("exit code %d, output:\n%s%s", code, c.out.String(), c.errs.String())
	}
	lines := c.lines(t)
	if len(lines) != 2 || lines[0] != "delegation_id="+testDelegation {
		t.Fatalf("the standard output is %q", lines)
	}
	var result delegation.Result
	if err := json.Unmarshal([]byte(lines[1]), &result); err != nil {
		t.Fatalf("the last line is not a result: %s", lines[1])
	}
	if result.Status != delegation.StatusCompleted || result.Role != delegation.RoleImplementer || result.Model == nil || *result.Model != "glm-x" {
		t.Errorf("the result is not the one the bridge answered: %s", lines[1])
	}
	if !strings.Contains(c.errs.String(), "委托 "+testDelegation+"  第 1 轮  implementer") {
		t.Errorf("the progress is not on the standard error:\n%s", c.errs.String())
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	asked := b.asked(t)
	if len(asked) != 1 {
		t.Fatalf("the bridge was asked %d times", len(asked))
	}
	req := asked[0]
	if req.V != delegation.EntryVersion || req.Command != delegation.CmdStart || req.DelegationID != testDelegation || req.Role != "" || req.Message != "把接口改一下\n" || req.Cwd != wd {
		t.Errorf("the bridge was asked %+v", req)
	}
	if req.RequestID == "" || len(req.RequestID) > 128 {
		t.Errorf("the request has the id %q", req.RequestID)
	}

	// A round that fails in another way ends with 1, result line and all.
	c.stdin = strings.NewReader("评审一下\n")
	code = c.run(t, "delegate", "send", "-d", testMachineName, "--id", testDelegation, "--role", "reviewer", "--message", "-")
	if code != delegation.ExitFailed {
		t.Fatalf("send: exit code %d, output:\n%s%s", code, c.out.String(), c.errs.String())
	}
	c.last(t, &result)
	if result.Status != delegation.StatusFailed || result.Role != delegation.RoleReviewer {
		t.Errorf("the result is not the one the bridge answered: %s", c.lines(t)[len(c.lines(t))-1])
	}
	if !strings.Contains(c.errs.String(), "Error: send 没有成功：这一轮失败") {
		t.Errorf("how the round ended is not said:\n%s", c.errs.String())
	}
	if asked = b.asked(t); len(asked) != 2 || asked[1].Command != delegation.CmdSend || asked[1].Role != delegation.RoleReviewer || asked[1].Message != "评审一下\n" {
		t.Errorf("the bridge was asked %+v", asked)
	}

	// The machine comes from the environment when -d does not name one.
	t.Setenv("OPEN_AGENTS_MACHINE", testMachineName)
	if code := c.run(t, "delegate", "status", "--id", testDelegation); code != delegation.ExitOK {
		t.Fatalf("status: exit code %d, output:\n%s%s", code, c.out.String(), c.errs.String())
	}
	// `init` hears the id of the delegation before its result.
	if code := c.run(t, "delegate", "init", "-d", testMachineName, "--verify-cmd", "go test ./...", "--group", "日志改进", "--title", "日志改进"); code != delegation.ExitOK {
		t.Fatalf("init: exit code %d, output:\n%s%s", code, c.out.String(), c.errs.String())
	}
	if asked = b.asked(t); asked[len(asked)-1].VerifyCommand != "go test ./..." || asked[len(asked)-1].Group != "日志改进" {
		t.Errorf("init asked %+v, want the verify command and group passed on", asked[len(asked)-1])
	}
	if lines = c.lines(t); len(lines) != 2 || lines[0] != "delegation_id="+testDelegation || !strings.Contains(lines[1], `"command":"init"`) {
		t.Errorf("init printed %q", lines)
	}
	asked = b.asked(t)
	if len(asked) != 4 || asked[2].Command != delegation.CmdStatus || asked[2].DelegationID != testDelegation || asked[3].Command != delegation.CmdInit || asked[3].Repo != "" || asked[3].Cwd != wd {
		t.Errorf("the bridge was asked %+v", asked)
	}
	// Every command went to the socket of that machine alone.
	for _, dialled := range c.dials {
		if dialled != path {
			t.Errorf("a command dialled %s, not %s", dialled, path)
		}
	}
	if len(c.dials) != 4 {
		t.Errorf("%d commands reached a socket", len(c.dials))
	}
}

// start and send take a one-round --timeout: too small or not an integer is
// a wrong command line, one beyond the maximum is passed on capped, and no
// flag leaves the usual setting in force.
func TestDelegateTimeoutFlag(t *testing.T) {
	for _, value := range []string{"3", "abc"} {
		c := newCLI(t)
		c.stdin = strings.NewReader("做点什么")
		code := c.run(t, "delegate", "start", "-d", testMachineName, "--id", testDelegation, "--message", "-", "--timeout", value)
		if code != delegation.ExitUsage || len(c.dials) != 0 {
			t.Fatalf("--timeout %s: exit code %d, dialled %q", value, code, c.dials)
		}
		if !strings.Contains(c.errs.String(), "不小于 5 分钟") || !strings.Contains(c.errs.String(), "180") {
			t.Errorf("--timeout %s does not explain the range:\n%s", value, c.errs.String())
		}
	}

	run := func(args ...string) (*cli, *fakeBridge, int) {
		c := newCLI(t)
		b := listenFakeBridge(t, c, answering)
		c.stdin = strings.NewReader("做点什么")
		return c, b, c.run(t, args...)
	}
	c, b, code := run("delegate", "start", "-d", testMachineName, "--id", testDelegation, "--message", "-", "--timeout", "200")
	if code != delegation.ExitOK {
		t.Fatalf("--timeout 200: exit code %d, output:\n%s%s", code, c.out.String(), c.errs.String())
	}
	if !strings.Contains(c.errs.String(), "已封顶为 180 分钟") {
		t.Errorf("--timeout 200 does not say it was capped:\n%s", c.errs.String())
	}
	asked := b.asked(t)
	if len(asked) != 1 || asked[0].TimeoutMinutes != 200 {
		t.Fatalf("--timeout 200 request = %+v", asked)
	}

	_, b, code = run("delegate", "send", "-d", testMachineName, "--id", testDelegation, "--role", "implementer", "--message", "-", "--timeout", "45")
	if code != delegation.ExitOK {
		t.Fatalf("send --timeout 45: exit code %d", code)
	}
	if asked = b.asked(t); len(asked) != 1 || asked[0].TimeoutMinutes != 45 {
		t.Fatalf("send --timeout 45 request = %+v", asked)
	}

	_, b, code = run("delegate", "send", "-d", testMachineName, "--id", testDelegation, "--role", "implementer", "--message", "-")
	if code != delegation.ExitOK {
		t.Fatalf("send without --timeout: exit code %d", code)
	}
	if asked = b.asked(t); len(asked) != 1 || asked[0].TimeoutMinutes != 0 {
		t.Fatalf("send without --timeout request = %+v", asked)
	}
}

// `delegate regroup` is a command line of its own: it requires --id and an
// explicit --group, passes both to the bridge, and accepts an empty group as
// the value that clears the record.
func TestDelegateRegroupReachesTheBridge(t *testing.T) {
	c := newCLI(t)
	b := listenFakeBridge(t, c, func(req delegation.EntryRequest) []string {
		return []string{`{"type":"result","result":{"command":"regroup","delegationId":"` + req.DelegationID + `","status":"ok","group":"` + req.Group + `"}}`}
	})
	if code := c.run(t, "delegate", "regroup", "-d", testMachineName, "--id", testDelegation, "--group", "日志改进"); code != delegation.ExitOK {
		t.Fatalf("regroup: exit code %d, output:\n%s%s", code, c.out.String(), c.errs.String())
	}
	if code := c.run(t, "delegate", "regroup", "-d", testMachineName, "--id", testDelegation, "--group", ""); code != delegation.ExitOK {
		t.Fatalf("regroup clearing: exit code %d, output:\n%s%s", code, c.out.String(), c.errs.String())
	}
	asked := b.asked(t)
	if len(asked) != 2 {
		t.Fatalf("the bridge was asked %+v", asked)
	}
	for i, want := range []string{"日志改进", ""} {
		if asked[i].Command != delegation.CmdRegroup || asked[i].DelegationID != testDelegation || asked[i].Group != want {
			t.Fatalf("request %d = %+v, want group %q", i, asked[i], want)
		}
	}
	// A command line is one process in real use; the check above already ran
	// regroup twice on this command tree, so the missing-flag case gets a
	// fresh one, as the first invocation of a process would see it.
	c = newCLI(t)
	b = listenFakeBridge(t, c, func(req delegation.EntryRequest) []string { return nil })
	if code := c.run(t, "delegate", "regroup", "-d", testMachineName, "--id", testDelegation); code != delegation.ExitUsage {
		t.Fatalf("regroup without --group: exit code %d, want %d", code, delegation.ExitUsage)
	}
	if got := len(b.asked(t)); got != 0 {
		t.Fatalf("a wrong command line reached the bridge: %d requests", got)
	}
}

// `delegate plan` passes its whole replacement text, its clear operation or
// its bare read to the bridge; wrong combinations never leave the machine.
func TestDelegatePlanReachesTheBridge(t *testing.T) {
	answer := func(req delegation.EntryRequest) []string {
		result, err := json.Marshal(map[string]any{
			"command": "plan", "status": "ok", "project": "repo", "found": !req.PlanClear,
			"text": req.PlanText, "updatedAt": "2026-02-03T04:05:06Z",
		})
		if err != nil {
			return nil
		}
		return []string{`{"type":"result","result":` + string(result) + `}`}
	}
	text := "第一步：收官\n第二步：授权"
	run := func(args ...string) (*cli, *fakeBridge, int) {
		c := newCLI(t)
		b := listenFakeBridge(t, c, answer)
		return c, b, c.run(t, args...)
	}
	c, b, code := run("delegate", "plan", "-d", testMachineName, "--set", text)
	if code != delegation.ExitOK {
		t.Fatalf("set: exit code %d, output:\n%s%s", code, c.out.String(), c.errs.String())
	}
	if !strings.Contains(c.out.String(), text) || !strings.Contains(c.out.String(), "最后更新") {
		t.Errorf("set printed:\n%s", c.out.String())
	}
	setAsked := b.asked(t)
	if len(setAsked) != 1 || setAsked[0].Command != delegation.CmdPlan || !setAsked[0].PlanSet || setAsked[0].PlanText != text || setAsked[0].PlanClear {
		t.Fatalf("set request = %+v", setAsked)
	}

	_, b, code = run("delegate", "plan", "-d", testMachineName, "--clear")
	if code != delegation.ExitOK {
		t.Fatalf("clear: exit code %d", code)
	}
	clearAsked := b.asked(t)
	if len(clearAsked) != 1 || clearAsked[0].Command != delegation.CmdPlan || clearAsked[0].PlanSet || !clearAsked[0].PlanClear {
		t.Fatalf("clear request = %+v", clearAsked)
	}

	_, b, code = run("delegate", "plan", "-d", testMachineName)
	if code != delegation.ExitOK {
		t.Fatalf("read: exit code %d", code)
	}
	readAsked := b.asked(t)
	if len(readAsked) != 1 || readAsked[0].Command != delegation.CmdPlan || readAsked[0].PlanSet || readAsked[0].PlanClear || readAsked[0].PlanText != "" {
		t.Fatalf("read request = %+v", readAsked)
	}

	for _, args := range [][]string{
		{"delegate", "plan", "--set", text, "--clear"},
		{"delegate", "plan", "--set", ""},
	} {
		c = newCLI(t)
		b = listenFakeBridge(t, c, answer)
		if code := c.run(t, args...); code != delegation.ExitUsage {
			t.Errorf("%v: exit code %d, want %d", args, code, delegation.ExitUsage)
		}
		if got := len(b.asked(t)); got != 0 {
			t.Errorf("%v reached the bridge: %d requests", args, got)
		}
	}
}

// `delegate auth` passes the scope and the user's exact words to the bridge,
// and passes remove's standing-authorization id rather than a delegation id.
func TestDelegateAuthReachesTheBridge(t *testing.T) {
	answer := func(req delegation.EntryRequest) []string {
		result, err := json.Marshal(map[string]any{
			"command": "auth", "status": "ok", "records": []any{},
			"record":  map[string]any{"id": "sa-a1b2c3", "scope": req.Scope, "userSaid": req.Reason, "at": "2026-02-03T04:05:06Z"},
			"removed": req.AuthID,
		})
		if err != nil {
			return nil
		}
		return []string{`{"type":"result","result":` + string(result) + `}`}
	}
	words := "  这批全部收官不用再问。  "
	run := func(args ...string) (*cli, *fakeBridge, int) {
		c := newCLI(t)
		b := listenFakeBridge(t, c, answer)
		return c, b, c.run(t, args...)
	}
	c, b, code := run("delegate", "auth", "-d", testMachineName, "--add", "--scope", "这批收官", "--user-said", words)
	if code != delegation.ExitOK {
		t.Fatalf("add: exit code %d, output:\n%s%s", code, c.out.String(), c.errs.String())
	}
	if !strings.Contains(c.out.String(), "原话："+words) {
		t.Errorf("add printed:\n%s", c.out.String())
	}
	addAsked := b.asked(t)
	if len(addAsked) != 1 || addAsked[0].Command != delegation.CmdAuth || !addAsked[0].AuthAdd || addAsked[0].Scope != "这批收官" || addAsked[0].Reason != words || addAsked[0].AuthID != "" || addAsked[0].DelegationID != "" {
		t.Fatalf("add request = %+v", addAsked)
	}

	_, b, code = run("delegate", "auth", "-d", testMachineName, "--remove", "--id", "sa-a1b2c3")
	if code != delegation.ExitOK {
		t.Fatalf("remove: exit code %d", code)
	}
	removeAsked := b.asked(t)
	if len(removeAsked) != 1 || removeAsked[0].Command != delegation.CmdAuth || !removeAsked[0].AuthRemove || removeAsked[0].AuthID != "sa-a1b2c3" || removeAsked[0].DelegationID != "" {
		t.Fatalf("remove request = %+v", removeAsked)
	}

	_, b, code = run("delegate", "auth", "-d", testMachineName)
	if code != delegation.ExitOK {
		t.Fatalf("list: exit code %d", code)
	}
	listAsked := b.asked(t)
	if len(listAsked) != 1 || listAsked[0].Command != delegation.CmdAuth || listAsked[0].AuthAdd || listAsked[0].AuthRemove || listAsked[0].Scope != "" || listAsked[0].Reason != "" {
		t.Fatalf("list request = %+v", listAsked)
	}

	for _, args := range [][]string{
		{"delegate", "auth", "--add", "--remove"},
		{"delegate", "auth", "--add", "--user-said", "可以"},
		{"delegate", "auth", "--add", "--scope", "这批"},
		{"delegate", "auth", "--remove"},
		{"delegate", "auth", "--remove", "--id", "dl-a1b2c3"},
		{"delegate", "auth", "--scope", "这批"},
	} {
		c = newCLI(t)
		b = listenFakeBridge(t, c, answer)
		if code := c.run(t, args...); code != delegation.ExitUsage {
			t.Errorf("%v: exit code %d, want %d", args, code, delegation.ExitUsage)
		}
		if got := len(b.asked(t)); got != 0 {
			t.Errorf("%v reached the bridge: %d requests", args, got)
		}
	}
}

// `delegate lock-release` passes the delegation, comma-separated decisions and
// the user's words to the bridge, then prints the bridge's result unchanged.
func TestDelegateLockReleaseReachesTheBridge(t *testing.T) {
	c := newCLI(t)
	b := listenFakeBridge(t, c, func(req delegation.EntryRequest) []string {
		return []string{`{"type":"result","result":{"command":"lock-release","delegationId":"` + req.DelegationID + `","status":"ok","released":["` + req.Decision + `"],"userSaid":"` + req.Reason + `"}}`}
	})
	if code := c.run(t, "delegate", "lock-release", "-d", testMachineName, "--id", testDelegation, "--decision", "D1,D2", "--user-said", "用户说可以改"); code != delegation.ExitOK {
		t.Fatalf("lock-release: exit code %d, output:\n%s%s", code, c.out.String(), c.errs.String())
	}
	asked := b.asked(t)
	if len(asked) != 1 {
		t.Fatalf("the bridge was asked %+v", asked)
	}
	got := asked[0]
	if got.Command != delegation.CmdLockRelease || got.DelegationID != testDelegation || got.Decision != "D1,D2" || got.Reason != "用户说可以改" {
		t.Fatalf("request = %+v", got)
	}
}

// `delegate open` becomes the main session the bridge answers: the program of
// the engine with the arguments of the answer, then what followed -- (design
// D19). A refusal is said like any other.
func TestDelegateOpenStartsTheMainSessionTheBridgeAnswers(t *testing.T) {
	c := newCLI(t)
	b := listenFakeBridge(t, c, answering)
	code := c.run(t, "delegate", "open", "-d", testMachineName, "--id", testDelegation, "--", "--continue", "--model", "small")
	if code != delegation.ExitOK || c.out.Len() != 0 || c.errs.Len() != 0 {
		t.Fatalf("exit code %d, output:\n%s%s", code, c.out.String(), c.errs.String())
	}
	if c.exec == nil {
		t.Fatal("no main session was started")
	}
	if c.exec.program != "claude" || strings.Join(c.exec.args, " ") != "--model big --continue --model small" {
		t.Errorf("the main session was started as %s %q", c.exec.program, c.exec.args)
	}
	for _, kv := range c.exec.env {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "ANTHROPIC_") {
			t.Errorf("the main session inherits %s", name)
		}
	}
	asked := b.asked(t)
	if len(asked) != 1 || asked[0].Command != delegation.CmdOpen || asked[0].DelegationID != testDelegation {
		t.Errorf("the bridge was asked %+v", asked)
	}
}

// The command line of the program starts the main session for real: nothing
// short of replacing the process with it.
func TestTheProgramWiresTheCommandLineOfTheDelegationCommands(t *testing.T) {
	client := wireDelegateClient()
	if client.Out != os.Stdout || client.Err != os.Stderr || client.Stdin != os.Stdin {
		t.Error("the commands do not print to the standard streams")
	}
	if _, ok := client.Engine.(*claudecode.Engine); !ok {
		t.Errorf("the commands run on %T, not the Claude Code engine", client.Engine)
	}
	if client.ConfigDir != config.ConfigDir() {
		t.Errorf("the commands look for the bridge under %s, not %s", client.ConfigDir, config.ConfigDir())
	}
	if client.ResolveMachine == nil || client.Dial == nil {
		t.Error("the commands have no way to find the bridge")
	}
	if reflect.ValueOf(client.Exec).Pointer() != reflect.ValueOf(delegation.ExecMainSession).Pointer() {
		t.Error("`delegate open` would not replace the process with the main session")
	}
}

// A refusal of `delegate open` is said like any other refusal: the result on
// the standard output, the reason on the standard error, and 1.
func TestDelegateOpenSaysWhenItIsRefused(t *testing.T) {
	c := newCLI(t)
	listenFakeBridge(t, c, func(delegation.EntryRequest) []string {
		return []string{`{"type":"result","result":{"command":"open","status":"refused","reason":"拉不到委托配置：云端不可达"}}`}
	})
	code := c.run(t, "delegate", "open", "-d", testMachineName)
	if code != delegation.ExitFailed || c.exec != nil {
		t.Fatalf("exit code %d, started %+v", code, c.exec)
	}
	var answer struct {
		Command, Status, Reason string
	}
	c.last(t, &answer)
	if answer.Command != "open" || answer.Status != "refused" || answer.Reason != "拉不到委托配置：云端不可达" {
		t.Errorf("the result is %+v", answer)
	}
	if !strings.Contains(c.errs.String(), "Error: 主会话不能按指挥者的配置启动：拉不到委托配置：云端不可达") {
		t.Errorf("the reason is not said:\n%s", c.errs.String())
	}
}

// The machine a delegation command talks to is read the way `start` reads it:
// the flag, then the environment, then — in a cloud session container — the
// session environment.
func TestDelegateMachineIsReadAsStartReadsIt(t *testing.T) {
	c := newCLI(t)
	// Nothing named, nothing paired.
	t.Setenv("HOME", t.TempDir())
	if _, err := delegateMachine(""); err == nil || err.Error() != "machine name is required: pass -d <machine>. No machines are paired yet: run 'open-agents-bridge pair' first" {
		t.Errorf("without a machine and without a pairing: %v", err)
	}
	t.Setenv("HOME", c.home)
	if err := config.SaveMachine("broken", &config.Config{}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, flag, env string
		id              string
		reason          string
	}{
		{name: "the flag", flag: testMachineName, id: testMachineID},
		{name: "the environment", env: testMachineName, id: testMachineID},
		{name: "the flag over the environment", flag: testMachineName, env: "broken", id: testMachineID},
		// The one machine with an id is the one nothing has to name.
		{name: "neither", id: testMachineID},
		{name: "a machine that is not paired", flag: "elsewhere", reason: "machine 'elsewhere' is not paired. Run 'open-agents-bridge machines' to see the paired ones"},
		{name: "a machine without an id", flag: "broken", reason: "machine 'broken' has no machine id: pair it again"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OPEN_AGENTS_MACHINE", tc.env)
			id, err := delegateMachine(tc.flag)
			if tc.reason != "" {
				if err == nil || err.Error() != tc.reason {
					t.Fatalf("got %q, %v", id, err)
				}
				return
			}
			if err != nil || id != tc.id {
				t.Fatalf("got %q, %v", id, err)
			}
		})
	}
	if machineNamedBy("a") != "a" {
		t.Errorf("machineNamedBy(a) = %q", machineNamedBy("a"))
	}
}

// `delegate setup` installs the entry skill into the person's Claude Code
// configuration directory, and running it again changes nothing.
func TestDelegateSetupInstallsTheEntrySkill(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HOME", t.TempDir())
	for i, want := range []string{"Installed", "up to date"} {
		var out bytes.Buffer
		cmd := newDelegateSetupCmd()
		cmd.SetOut(&out)
		cmd.SetArgs(nil)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		if !strings.Contains(out.String(), want) {
			t.Errorf("run %d said %q, want %q", i, out.String(), want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "skills", "delegate-entry", "SKILL.md")); err != nil {
		t.Error(err)
	}
}

// --off takes the skill away and keeps the bridge from installing it again;
// a plain setup turns that back on.
func TestDelegateSetupOffAndBackOn(t *testing.T) {
	claude, home := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("HOME", home)
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := newDelegateSetupCmd()
		cmd.SetOut(&out)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}
	if _, err := run(); err != nil {
		t.Fatal(err)
	}
	said, err := run("--off")
	if err != nil || !strings.Contains(said, "Removed") {
		t.Fatalf("--off said %q err=%v", said, err)
	}
	if !skill.EntryOff(config.ConfigDir()) {
		t.Fatal("--off did not turn the automatic install off")
	}
	if state, _, _, _ := skill.SyncEntry(claude, config.ConfigDir(), true); state != skill.EntryStateOff {
		t.Fatalf("after --off the bridge would install: state %q", state)
	}
	if said, err = run("--off"); err != nil || !strings.Contains(said, "not installed") {
		t.Fatalf("second --off said %q err=%v", said, err)
	}
	if _, err := run("--off", "--repo", t.TempDir()); err == nil {
		t.Fatal("--off with --repo was accepted")
	}
	if _, err := run(); err != nil {
		t.Fatal(err)
	}
	if skill.EntryOff(config.ConfigDir()) {
		t.Fatal("setup did not turn the automatic install back on")
	}
	if skill.EntryState(claude) != skill.EntryStateCurrent {
		t.Fatal("setup did not install the skill again")
	}
}

// --repo puts the entry skill into one repository and keeps it out of git.
func TestDelegateSetupRepoInstallsIntoTheRepository(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	sub := filepath.Join(repo, "pkg")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		var out bytes.Buffer
		cmd := newDelegateSetupCmd()
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"--repo", sub})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		if !strings.Contains(out.String(), "this repository") {
			t.Errorf("run %d said %q", i, out.String())
		}
	}
	if _, err := os.Stat(filepath.Join(repo, ".claude", "skills", "delegate-entry", "SKILL.md")); err != nil {
		t.Error(err)
	}
	exclude, _ := os.ReadFile(filepath.Join(repo, ".git", "info", "exclude"))
	if got := strings.Count(string(exclude), "\n/.claude/skills/delegate-entry/\n"); got != 1 {
		t.Errorf("info/exclude holds the rule %d times:\n%s", got, exclude)
	}
	if got := strings.Count(string(exclude), "\n/.claude/skills/delegate-progress/\n"); got != 1 {
		t.Errorf("info/exclude holds the progress rule %d times:\n%s", got, exclude)
	}
	status, _ := exec.Command("git", "-C", repo, "status", "--porcelain").Output()
	if len(status) != 0 {
		t.Errorf("git status shows the skill: %s", status)
	}

	notRepo := t.TempDir()
	cmd := newDelegateSetupCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"--repo", notRepo})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "not inside a git repository") {
		t.Errorf("outside a repository: %v", err)
	}
}

// Among several paired machines, the one whose bridge is running is the one
// nothing has to name; with none or two running a name is still required.
func TestDelegateMachinePicksTheOneRunningBridge(t *testing.T) {
	c := newCLI(t)
	t.Setenv("HOME", c.home)
	t.Setenv("OPEN_AGENTS_MACHINE", "")
	if err := config.SaveMachine("laptop", &config.Config{MachineID: "machine-laptop"}); err != nil {
		t.Fatal(err)
	}
	running := map[string]bool{}
	was := bridgeListening
	t.Cleanup(func() { bridgeListening = was })
	bridgeListening = func(path string) bool { return running[path] }
	socket := func(id string) string { return delegation.SocketPath(config.ConfigDir(), id) }

	// None running is a bridge that is down (exit 3), not a wrong command line.
	_, err := delegateMachine("")
	var exit *delegation.ExitError
	if !errors.As(err, &exit) || exit.Code != delegation.ExitNoBridge || !strings.Contains(exit.Message, "laptop, work") {
		t.Errorf("none running: %v", err)
	}
	running[socket("machine-laptop")] = true
	if id, err := delegateMachine(""); err != nil || id != "machine-laptop" {
		t.Errorf("laptop running: %q, %v", id, err)
	}
	running[socket(testMachineID)] = true
	if _, err := delegateMachine(""); err == nil {
		t.Error("two running: want a name required")
	}
}

// In a cloud session container the machine comes from the session environment,
// as it does for `start`.
func TestDelegateMachineInACloudSessionContainer(t *testing.T) {
	keepEnv(t)
	for key, value := range map[string]string{
		"SESSION_TOKEN": "sst_test", "USER_ID": "user-1", "SHADOW_MACHINE_ID": "shadow-1",
		"API_BASE_URL": "https://example.invalid", "SESSION_ID": "session-1",
	} {
		t.Setenv(key, value)
	}
	id, err := delegateMachine("")
	if err != nil || id != "shadow-1" {
		t.Fatalf("got %q, %v", id, err)
	}
	// A session environment that names no machine is not a machine.
	t.Setenv("SHADOW_MACHINE_ID", "")
	if _, err := delegateMachine(""); err == nil {
		t.Error("a session without a machine answered a machine")
	}
}

// keepEnv puts the environment of the process back when the test is over.
func keepEnv(t *testing.T) {
	t.Helper()
	before := os.Environ()
	t.Cleanup(func() {
		for _, kv := range os.Environ() {
			name, _, _ := strings.Cut(kv, "=")
			_ = os.Unsetenv(name)
		}
		for _, kv := range before {
			name, value, _ := strings.Cut(kv, "=")
			_ = os.Setenv(name, value)
		}
	})
}

// Another command that fails is said as before and ends with 1.
func TestOtherCommandsStillEndWithOne(t *testing.T) {
	c := newCLI(t)
	probe := &cobra.Command{
		Use:   "probe-fails",
		Short: "A command that fails, for a test",
		RunE: func(cmd *cobra.Command, args []string) error {
			return errors.New("it did not work")
		},
	}
	rootCmd.AddCommand(probe)
	t.Cleanup(func() { rootCmd.RemoveCommand(probe) })
	if code := c.run(t, "probe-fails"); code != 1 {
		t.Fatalf("exit code %d", code)
	}
	if !strings.Contains(c.errs.String(), "it did not work") {
		t.Errorf("the reason is not said:\n%s", c.errs.String())
	}
}

// daemons counts the bridge daemons in the process table: processes started
// as `open-agents-bridge start`.
func daemons(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Skip("no process table to read:", err)
	}
	count := 0
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil {
			continue
		}
		words := bytes.Split(data, []byte{0})
		for i, word := range words[:max(len(words)-1, 0)] {
			if filepath.Base(string(word)) == "open-agents-bridge" && i+1 < len(words) && string(words[i+1]) == "start" {
				count++
			}
		}
	}
	return count
}

// The two verify flags say opposite things; the command line refuses them
// together before anything is sent. Neither is needed (ADR 0005 amendment).
func TestDelegateInitVerifyFlags(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"both", []string{"--verify-cmd", "make test", "--no-verify-cmd"}, "do not go together"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCLI(t)
			args := append([]string{"delegate", "init", "-d", testMachineName}, tc.args...)
			if code := c.run(t, args...); code != delegation.ExitUsage {
				t.Fatalf("exit code %d, want %d", code, delegation.ExitUsage)
			}
			if !strings.Contains(c.out.String()+c.errs.String(), tc.want) {
				t.Errorf("output does not say %q:\n%s%s", tc.want, c.out.String(), c.errs.String())
			}
		})
	}
	// With --id the delegation exists, and a new one detects its command:
	// no verify flag is needed either way.
	for _, args := range [][]string{{"--id", testDelegation}, {"--name", "web", "--title", "测试委托"}} {
		c := newCLI(t)
		listenFakeBridge(t, c, answering)
		if code := c.run(t, append([]string{"delegate", "init", "-d", testMachineName}, args...)...); code != delegation.ExitOK {
			t.Fatalf("init %v: exit code %d, output:\n%s%s", args, code, c.out.String(), c.errs.String())
		}
	}
}

// The tool hook is the engine's command: hidden, one subcommand, and it never
// fails — with no bridge it prints the refusal and exits 0.
func TestDelegateHookIsHiddenAndRefusesWithoutBridge(t *testing.T) {
	var hook *cobra.Command
	for _, cmd := range delegateCmd.Commands() {
		if cmd.Name() == "hook" {
			hook = cmd
		}
	}
	if hook == nil || !hook.Hidden {
		t.Fatalf("delegate hook = %v, want a hidden command", hook)
	}
	if subs := hook.Commands(); len(subs) != 1 || subs[0].Name() != "pretool" {
		t.Fatalf("delegate hook has %d subcommands, want pretool alone", len(subs))
	}
	c := newCLI(t)
	rootCmd.SetIn(strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"ls"}}`))
	t.Cleanup(func() { rootCmd.SetIn(nil) })
	socket := filepath.Join(t.TempDir(), "none.sock")
	if code := c.run(t, "delegate", "hook", "pretool", "--socket", socket, "--id", "dl-abcdef", "--role", "implementer"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	if out := c.out.String(); !strings.Contains(out, `"permissionDecision":"deny"`) || !strings.Contains(out, "bridge 不在") {
		t.Errorf("output %q, want the refusal for a missing bridge", out)
	}
}
