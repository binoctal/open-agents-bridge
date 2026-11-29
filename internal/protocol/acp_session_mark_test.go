//go:build linux

package protocol

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// envEntries lists the entries of env that set name.
func envEntries(env []string, name string) []string {
	var out []string
	for _, entry := range env {
		if strings.HasPrefix(entry, name+"=") {
			out = append(out, entry)
		}
	}
	return out
}

// startMarkedSleep starts a sleep of its own — in a session of its own, its
// shell gone, the way a command detached inside the engine's is — that
// carries mark in its environment. What it returns is its pid, unless the
// caller passes "" for mark: the process then has no mark at all.
func startMarkedSleep(t *testing.T, mark string, seconds int) int {
	t.Helper()
	cmd := exec.Command("sh", "-c", "nohup sleep "+strconv.Itoa(seconds)+" >/dev/null 2>&1 & echo $!")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	if mark != "" {
		cmd.Env = append(cmd.Env, mark)
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("start the sleep: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		t.Fatalf("the shell printed %q, want the sleep's pid", out)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	deadline := time.Now().Add(5 * time.Second)
	for {
		if state, _ := processState(t, pid); state != "" && state != "Z" {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sleep %d is not running", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLaunchEnvMarksDelegatedSessionsOnly(t *testing.T) {
	// A mark the bridge's own environment carries must never reach an engine.
	t.Setenv(SessionMarkEnv, "inherited-from-the-bridge")
	t.Setenv("PATH", "/usr/bin:/bin")
	config := AdapterConfig{
		Env:       map[string]string{"FROM_CONFIG": "1"},
		CustomEnv: map[string]string{"FROM_PROFILE": "1", "PATH": ""},
	}
	logDir := filepath.Join(t.TempDir(), "adapter-log")

	plain, _, _ := newDelegatedAdapter(t, false, "default")
	delegated, _, _ := newDelegatedAdapter(t, true, "default")
	plainEnv := plain.launchEnv(config, logDir)
	if got := envEntries(plainEnv, SessionMarkEnv); len(got) != 0 {
		t.Fatalf("an ordinary session's environment carries a mark: %v", got)
	}

	// The mark is made when the session connects, not before.
	if delegated.sessionMark != "" {
		t.Fatalf("a session that was never connected already has a mark: %q", delegated.sessionMark)
	}
	delegated.sessionMark = "0123456789abcdef01234567"
	marked := delegated.launchEnv(config, logDir)
	want := SessionMarkEnv + "=0123456789abcdef01234567"
	if got := envEntries(marked, SessionMarkEnv); !reflect.DeepEqual(got, []string{want}) {
		t.Fatalf("a delegated session's environment marks it as %v, want exactly [%s]", got, want)
	}
	// Nothing else differs between the two, the log directory included.
	if !reflect.DeepEqual(envEntries(marked, "CLAUDE_AGENT_LOGS"), envEntries(plainEnv, "CLAUDE_AGENT_LOGS")) {
		t.Fatalf("the adapter log variable differs: %v vs %v",
			envEntries(marked, "CLAUDE_AGENT_LOGS"), envEntries(plainEnv, "CLAUDE_AGENT_LOGS"))
	}
	if got := envEntries(marked, "PATH"); len(got) != 0 {
		t.Fatalf("an empty profile entry no longer unsets its variable: %v", got)
	}
	if got := envEntries(marked, "FROM_CONFIG"); !reflect.DeepEqual(got, []string{"FROM_CONFIG=1"}) {
		t.Fatalf("the configured variable is missing: %v", got)
	}
	if _, err := os.Stat(logDir); err != nil {
		t.Fatalf("the adapter log directory was not created: %v", err)
	}
}

func TestDelegatedSessionEndsTheProcessesItLeftBehind(t *testing.T) {
	a, _, _ := newDelegatedAdapter(t, true, "default")
	a.sessionMark = "session-one"
	left := startMarkedSleep(t, SessionMarkEnv+"=session-one", 406)
	// A process of another session, marked as such, started the same way.
	other := startMarkedSleep(t, SessionMarkEnv+"=session-two", 407)
	// A process of this session that dropped the mark from its environment.
	scrubbed := startMarkedSleep(t, "", 408)

	if err := a.Disconnect(); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	waitGone(t, "the process the session left behind", left)
	// Only this session's: another session ends its own, a scrubbed process is
	// not found (no sandbox).
	for what, pid := range map[string]int{"another session's process": other, "the process without a mark": scrubbed} {
		if state, _ := processState(t, pid); state == "" || state == "Z" {
			t.Fatalf("%s (pid %d) was ended by a session it does not belong to", what, pid)
		}
	}
	if a.sessionMark != "" {
		t.Fatalf("the mark outlived the session: %q", a.sessionMark)
	}
	// Ending again has nothing left to do.
	if err := a.Disconnect(); err != nil {
		t.Fatalf("Disconnect again: %v", err)
	}
}

func TestOrdinarySessionEndsNothingByMark(t *testing.T) {
	a, _, _ := newDelegatedAdapter(t, false, "default")
	pid := startMarkedSleep(t, SessionMarkEnv+"=some-session", 409)
	if err := a.Disconnect(); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if state, _ := processState(t, pid); state == "" || state == "Z" {
		t.Fatalf("an ordinary session ended the process %d", pid)
	}
}

func TestSweepMarkedEndsWhatItFindsAndCountsOnce(t *testing.T) {
	mark := SessionMarkEnv + "=sweep-" + strconv.Itoa(os.Getpid())
	pid := startMarkedSleep(t, mark, 410)
	if ended := sweepMarked(mark); ended != 1 {
		t.Fatalf("sweepMarked signalled %d processes, want 1", ended)
	}
	waitGone(t, "the swept process", pid)
	if ended := sweepMarked(mark); ended != 0 {
		t.Fatalf("a second sweep signalled %d processes, want 0", ended)
	}
	// What does not carry the mark exactly is not found: the value of another
	// variable ending in it, included.
	near := startMarkedSleep(t, "OTHER="+mark, 411)
	sweepMarked(mark)
	if state, _ := processState(t, near); state == "" || state == "Z" {
		t.Fatalf("a process whose other variable ends in the mark (pid %d) was ended", near)
	}
}
