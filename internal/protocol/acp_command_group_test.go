//go:build !windows

package protocol

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The commands of a delegated session end with the session — a command that
// is still running, and one that put itself in the background. They all run
// in a process group of the session, led by a holder that takes the group
// down when the bridge lets go of it. A session the cloud can see keeps the
// behaviour it always had.

// processState returns the state letter and the process group of a process
// from its stat line, or "" when there is no such process.
func processState(t *testing.T, pid int) (state string, pgid int) {
	t.Helper()
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		if os.IsNotExist(err) {
			return "", 0
		}
		t.Fatalf("read /proc/%d/stat: %v", pid, err)
	}
	// The command name sits in parentheses and may hold spaces or a
	// parenthesis of its own.
	fields := strings.Fields(string(data[strings.LastIndex(string(data), ")")+1:]))
	pgid, err = strconv.Atoi(fields[2])
	if err != nil {
		t.Fatalf("process group of %d: %v", pid, err)
	}
	return fields[0], pgid
}

// gone tells whether a process has ended: it no longer exists, or only its
// entry is left for a parent that has not collected it.
func gone(t *testing.T, pid int) bool {
	t.Helper()
	state, _ := processState(t, pid)
	return state == "" || state == "Z"
}

func waitGone(t *testing.T, what string, pids ...int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		left := map[int]bool{}
		for _, pid := range pids {
			if !gone(t, pid) {
				left[pid] = true
			}
		}
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s still running after the session ended: %v", what, left)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func aliveInGroup(t *testing.T, what string, pid, pgid int) {
	t.Helper()
	state, got := processState(t, pid)
	if state == "" || state == "Z" {
		t.Fatalf("%s (pid %d) is not running", what, pid)
	}
	if got != pgid {
		t.Fatalf("%s (pid %d) runs in process group %d, want %d", what, pid, got, pgid)
	}
}

// approveTerminal sends a gated command, approves it and returns its
// terminal id.
func approveTerminal(t *testing.T, a *ACPAdapter, msgs chan Message, command string) string {
	t.Helper()
	a.handleMessage(terminalCreateFrame(command))
	var req PermissionRequest
	select {
	case m := <-msgs:
		req, _ = m.Content.(PermissionRequest)
	case <-time.After(5 * time.Second):
		t.Fatalf("no permission request for %q", command)
	}
	if req.ID == nil {
		t.Fatalf("the message for %q is not a permission request", command)
	}
	id, ok := req.ID.(string)
	if !ok || id == "" {
		t.Fatalf("the permission request for %q has id %v", command, req.ID)
	}
	if err := a.SendMessage(Message{Type: MessageTypePermission, Content: PermissionResponse{ID: id, OptionID: "allow_once"}}); err != nil {
		t.Fatalf("send permission response: %v", err)
	}
	return id
}

// backgroundSleep is a command that leaves a sleep in the background and
// prints its pid.
func backgroundSleep(seconds int) string {
	return "nohup sleep " + strconv.Itoa(seconds) + " >/dev/null 2>&1 & echo $!"
}

// pidPrinted reads the pid a finished command printed.
func pidPrinted(t *testing.T, done *terminalState) int {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(done.output))
	if err != nil {
		t.Fatalf("the command printed %q, want the pid it left behind", done.output)
	}
	return pid
}

// startDetached runs a background sleep through the gate and returns its pid.
func startDetached(t *testing.T, a *ACPAdapter, msgs chan Message, seconds int) int {
	t.Helper()
	done := waitTerminalDone(t, a, approveTerminal(t, a, msgs, backgroundSleep(seconds)))
	if done.exitCode != 0 {
		t.Fatalf("the background command ended with exit %d: %q", done.exitCode, done.output)
	}
	return pidPrinted(t, done)
}

// holderPID is the pid of the holder leading the session's process group.
func holderPID(t *testing.T, a *ACPAdapter) int {
	t.Helper()
	a.terminalMu.RLock()
	defer a.terminalMu.RUnlock()
	if a.commands == nil {
		t.Fatal("the session started no command group")
	}
	return a.commands.pgid
}

func requireProcFS(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc to tell the processes of a group apart")
	}
}

func TestDelegatedCommandsEndWithTheSession(t *testing.T) {
	requireProcFS(t)
	a, msgs, _ := newDelegatedAdapter(t, true, "default")

	// A command that puts itself in the background, and one that keeps
	// running in the foreground.
	detached := startDetached(t, a, msgs, 300)
	running := approveTerminal(t, a, msgs, "sleep 301")
	holder := holderPID(t, a)
	// Approved is not started: wait until the command runs before ending
	// the session, or the test would cover a command that never began.
	waitForProcess(t, "sleep 301", holder)

	// Both run in the group of the session, which its holder leads and
	// keeps alive while the session runs.
	aliveInGroup(t, "the background command", detached, holder)
	aliveInGroup(t, "the holder of the session's group", holder, holder)

	if err := a.Disconnect(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	runner := findProcess(t, "sleep 301", holder)
	waitGone(t, "the session's processes", detached, holder)
	if runner != 0 {
		waitGone(t, "the running command", runner)
	}
	state := waitTerminalDone(t, a, running)
	if state.exitCode != -1 {
		t.Errorf("the running command ended with exit %d, want the -1 of a killed command", state.exitCode)
	}

	// Ending again is harmless.
	a.endCommands()
}

// The bridge itself going away ends them too: the holder acts on the end
// of its input alone, which is what the bridge's exit amounts to.
func TestDelegatedCommandsEndWhenTheBridgeLetsGo(t *testing.T) {
	requireProcFS(t)
	a, msgs, _ := newDelegatedAdapter(t, true, "default")
	detached := startDetached(t, a, msgs, 304)
	holder := holderPID(t, a)
	aliveInGroup(t, "the background command", detached, holder)

	a.terminalMu.RLock()
	a.commands.stdin.Close()
	a.terminalMu.RUnlock()
	waitGone(t, "the session's processes", detached, holder)
}

// A session the cloud can see is left as it was: it gets no process group,
// its commands run in the bridge's own group, and one that is still running
// when the session ends keeps running.
func TestOrdinaryCommandsKeepTheBridgeGroup(t *testing.T) {
	requireProcFS(t)
	a, msgs, _ := newDelegatedAdapter(t, false, "accept-edits")

	// The relaxed check of a cloud session bans the ampersand and the
	// redirects on a command line, so a foreground command stands in for
	// one that stays behind.
	a.handleMessage(terminalCreateFrame("tail -f /dev/null"))
	pid := waitForProcess(t, "tail -f /dev/null", syscall.Getpgrp())
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	aliveInGroup(t, "the running command", pid, syscall.Getpgrp())
	select {
	case m := <-msgs:
		t.Fatalf("a command of a cloud session in accept-edits mode was gated: %v", m.Type)
	case <-time.After(200 * time.Millisecond):
	}

	if err := a.Disconnect(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if gone(t, pid) {
		t.Fatal("a command of a cloud session was ended with its session")
	}
	a.terminalMu.RLock()
	group, ended := a.commands, a.commandsEnded
	a.terminalMu.RUnlock()
	if group != nil || ended {
		t.Fatal("a cloud session was given a process group")
	}
}

// waitForProcess returns the pid of the process in the given group whose
// command line is exactly argv.
func waitForProcess(t *testing.T, argv string, pgid int) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if pid := findProcess(t, argv, pgid); pid != 0 {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("no process %q in group %d", argv, pgid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func findProcess(t *testing.T, argv string, pgid int) int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatalf("read /proc: %v", err)
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile("/proc/" + entry.Name() + "/cmdline")
		if err != nil || strings.TrimRight(strings.ReplaceAll(string(data), "\x00", " "), " ") != argv {
			continue
		}
		if state, got := processState(t, pid); state != "" && state != "Z" && got == pgid {
			return pid
		}
	}
	return 0
}

// A command approved just as its session ended does not start: nothing is
// left that could end its process group.
func TestDelegatedCommandDoesNotStartAfterTheSessionEnded(t *testing.T) {
	a, msgs, _ := newDelegatedAdapter(t, true, "default")
	if err := a.Disconnect(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	a.handleMessage(terminalCreateFrame(backgroundSleep(305)))
	req := (<-msgs).Content.(PermissionRequest)
	id, ok := req.ID.(string)
	if !ok {
		t.Fatalf("the permission request has id %v", req.ID)
	}
	if !a.resolvePendingTerminal(id, true, "") {
		t.Fatal("the command was not waiting for approval")
	}
	done := waitTerminalDone(t, a, id)
	if done.exitCode == 0 || !strings.HasPrefix(done.output, "Command not started: ") {
		t.Fatalf("the command answered exit %d, output %q", done.exitCode, done.output)
	}
	a.terminalMu.RLock()
	started := a.commands != nil
	a.terminalMu.RUnlock()
	if started {
		t.Fatal("a process group was started for a session that had ended")
	}
}

// A command whose shell did not start says why, instead of failing bare.
func TestDelegatedCommandSaysWhyItDidNotStart(t *testing.T) {
	a, msgs, _ := newDelegatedAdapter(t, true, "default")
	a.workDir = filepath.Join(t.TempDir(), "missing")
	done := waitTerminalDone(t, a, approveTerminal(t, a, msgs, "echo never"))
	if done.exitCode == 0 || !strings.HasPrefix(done.output, "Command not started: ") {
		t.Fatalf("the command answered exit %d, output %q", done.exitCode, done.output)
	}
	if strings.Contains(done.output, "never") {
		t.Fatalf("the command ran after all: %q", done.output)
	}
}
