//go:build linux

package protocol

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/resgroup"
)

// The resource group of a delegated session (ADR 0013): the session's own
// process and every terminal command of it run capped, under the one
// delegation slice; the commander's session runs exactly as it always did;
// the session's end stops every scope it owns. All of it against a fake of
// the systemd layer — no test starts a real scope.

// resgroupFake is protocol's fake of the systemd layer (resgroup.Runner).
type resgroupFake struct {
	mu       sync.Mutex
	probeErr error
	stops    []string
}

func (f *resgroupFake) Probe([]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.probeErr
}

func (f *resgroupFake) Stop(env []string, unit string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops = append(f.stops, unit)
	return nil
}

// The caps on the shared slice are the resgroup package's own concern; the
// fake grants them.
func (f *resgroupFake) EnsureSlice([]string, int, int) error { return nil }

func (f *resgroupFake) TotalMemoryMB() int { return 65536 }

func (f *resgroupFake) stopped() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.stops...)
}

// useResgroupFake installs the fake as the systemd layer for the test and
// puts the default caps back afterwards.
func useResgroupFake(t *testing.T, f *resgroupFake) {
	t.Helper()
	restore := resgroup.SetRunner(f)
	t.Cleanup(func() {
		restore()
		resgroup.Configure(true, 0, 0)
	})
}

// capturedCommand is what the fake process layer of a terminal command was
// handed.
type capturedCommand struct {
	mu    sync.Mutex
	name  string
	args  []string
	fired bool
}

// captureTerminalProcess replaces the layer that runs a terminal command, so
// the command is captured — wrapped into the resource group or not — and
// answered without anything starting. answer runs inside the fake layer; its
// result is what the command is booked as having printed and how it ended.
func captureTerminalProcess(t *testing.T, answer func(cmd *exec.Cmd) ([]byte, error)) *capturedCommand {
	t.Helper()
	c := &capturedCommand{}
	prev := runTerminalProcess
	runTerminalProcess = func(a *ACPAdapter, cmd *exec.Cmd) ([]byte, error) {
		c.mu.Lock()
		c.name, c.args, c.fired = cmd.Path, cmd.Args, true
		c.mu.Unlock()
		if answer == nil {
			return []byte{}, nil
		}
		return answer(cmd)
	}
	t.Cleanup(func() { runTerminalProcess = prev })
	return c
}

func (c *capturedCommand) command() (string, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.name, c.args
}

// waitFired waits until the captured command reached the process layer —
// which the scope is kept from before, so this is also the point from which
// the command's scope is on record.
func (c *capturedCommand) waitFired(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		fired := c.fired
		c.mu.Unlock()
		if fired {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the command never reached the process layer")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// unitArg finds the --unit=... entry of a wrapped command line, "" when there
// is none.
func unitArg(args []string) string {
	for _, a := range args {
		if strings.HasPrefix(a, "--unit=") {
			return strings.TrimPrefix(a, "--unit=")
		}
	}
	return ""
}

// assertWrapped says the captured command line is the systemd-run wrap: the
// slice, the caps, the swap ban, the OOM policy and the priority (C1).
func assertWrapped(t *testing.T, name string, args []string, wantUnit string) {
	t.Helper()
	if filepath.Base(name) != "systemd-run" {
		t.Fatalf("the command runs through %q, want systemd-run", name)
	}
	if got := unitArg(args); got != wantUnit {
		t.Errorf("the scope is %q, want %q", got, wantUnit)
	}
	for _, want := range []string{
		"--user", "--scope", "--slice=" + resgroup.DelegationSlice,
		"-p", "CPUQuota=", "-p", "MemoryMax=", "-p", "MemorySwapMax=0",
		"-p", "OOMPolicy=continue", "--nice=" + strconv.Itoa(resgroup.NiceLevel),
	} {
		found := false
		for _, a := range args {
			if a == want || strings.HasPrefix(a, want) && strings.HasSuffix(want, "=") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("the wrapped command line misses %q: %q", want, args)
		}
	}
}

// A delegated session's own process — the executor's, the reviewer's, the
// acceptor's — joins the resource group (C1).
func TestDelegatedSessionProcessJoinsTheResourceGroup(t *testing.T) {
	f := &resgroupFake{}
	useResgroupFake(t, f)
	resgroup.Configure(true, 4, 4096)
	a, _, _ := newDelegatedAdapter(t, true, "default")
	a.sessionMark = "wrap01"

	cmd, launch := a.sessionLaunch(AdapterConfig{
		Command: "claude-acp", Args: []string{"--mode", "m"},
		Delegated: true, WorkDir: t.TempDir(),
	}, []string{"PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR=/run/user/0"})

	assertWrapped(t, cmd.Path, cmd.Args, resgroup.SessionUnit("wrap01"))
	if !strings.Contains(strings.Join(cmd.Args, " "), "claude-acp --mode m") {
		t.Errorf("the engine command is not the payload of the wrap: %q", cmd.Args)
	}
	if got := launch.Unit(); got != resgroup.SessionUnit("wrap01") {
		t.Errorf("launch.Unit() = %q, want the session scope", got)
	}
}

// The commander's session — the one the user works in — is never wrapped
// (C1).
func TestCommanderSessionProcessStaysOutOfTheGroup(t *testing.T) {
	f := &resgroupFake{}
	useResgroupFake(t, f)
	resgroup.Configure(true, 4, 4096)
	a, _, _ := newDelegatedAdapter(t, false, "default")

	cmd, launch := a.sessionLaunch(AdapterConfig{
		Command: "claude-acp", Args: []string{"-p"},
		Delegated: false, WorkDir: t.TempDir(),
	}, []string{"PATH=/usr/bin:/bin"})

	if cmd.Path != "claude-acp" || len(cmd.Args) != 2 || cmd.Args[0] != "claude-acp" || cmd.Args[1] != "-p" {
		t.Fatalf("the commander's session command is %q %q, want it untouched", cmd.Path, cmd.Args)
	}
	if launch != nil {
		t.Fatalf("the commander's session got a launch (%q), want none", launch.Unit())
	}
}

// Every terminal command of a delegated session is wrapped on its own:
// cgroup membership follows the parent process, not the process group (C1).
func TestDelegatedTerminalCommandJoinsTheResourceGroup(t *testing.T) {
	f := &resgroupFake{}
	useResgroupFake(t, f)
	resgroup.Configure(true, 4, 4096)
	captured := captureTerminalProcess(t, nil)
	a, msgs, _ := newDelegatedAdapter(t, true, "default")
	a.sessionMark = "wrap02"

	done := waitTerminalDone(t, a, approveTerminal(t, a, msgs, "npm run test:unit src/platform"))

	if done.exitCode != 0 {
		t.Fatalf("the wrapped command ended with exit %d", done.exitCode)
	}
	name, args := captured.command()
	assertWrapped(t, name, args, resgroup.TerminalUnit("wrap02", 1))
	if payload := strings.Join(args, " "); !strings.Contains(payload, "sh -c npm run test:unit src/platform") {
		t.Errorf("the shell command is not the payload of the wrap: %q", args)
	}
}

// A terminal command of the commander's session runs exactly as it always
// did (C1).
func TestCommanderTerminalCommandStaysOutOfTheGroup(t *testing.T) {
	f := &resgroupFake{}
	useResgroupFake(t, f)
	resgroup.Configure(true, 4, 4096)
	captured := captureTerminalProcess(t, nil)
	a, msgs, _ := newDelegatedAdapter(t, false, "default")

	done := waitTerminalDone(t, a, approveTerminal(t, a, msgs, "echo boss"))
	if done.exitCode != 0 {
		t.Fatalf("the command ended with exit %d", done.exitCode)
	}
	name, args := captured.command()
	if filepath.Base(name) != "sh" || len(args) != 3 || args[0] != "sh" || args[1] != "-c" || args[2] != "echo boss" {
		t.Fatalf("the commander's command is %q %q, want a plain sh -c", name, args)
	}
	if len(f.stopped()) != 0 {
		t.Errorf("scopes were stopped for the commander's session: %q", f.stopped())
	}
}

// The end of a delegated session stops its own scope and every terminal
// command's scope — the one way a process that escaped the process group is
// still reached (C6).
func TestTheSessionEndStopsEveryScope(t *testing.T) {
	f := &resgroupFake{}
	useResgroupFake(t, f)
	resgroup.Configure(true, 4, 4096)
	captureTerminalProcess(t, nil)
	a, msgs, _ := newDelegatedAdapter(t, true, "default")
	a.sessionMark = "stopall01"

	for _, command := range []string{"go test ./...", "npm run build"} {
		waitTerminalDone(t, a, approveTerminal(t, a, msgs, command))
	}
	// What Connect would have kept: the launch of the session's own process.
	_, a.sessionScope = a.sessionLaunch(AdapterConfig{
		Command: "claude-acp", Delegated: true, WorkDir: t.TempDir(),
	}, []string{"PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR=/run/user/0"})

	if err := a.Disconnect(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}

	got := map[string]bool{}
	for _, unit := range f.stopped() {
		got[unit] = true
	}
	want := []string{
		resgroup.TerminalUnit("stopall01", 1),
		resgroup.TerminalUnit("stopall01", 2),
		resgroup.SessionUnit("stopall01"),
	}
	for _, unit := range want {
		if !got[unit] {
			t.Errorf("the session end did not stop %q; stopped: %q", unit, f.stopped())
		}
	}
	if len(f.stopped()) != len(want) {
		t.Errorf("stopped %q, want exactly %q", f.stopped(), want)
	}
}

// A command that is still running when its session ends has its scope
// stopped all the same: the scope is kept from before the command starts, so
// the end of the session takes it with it — the command that escaped its
// process group with setsid is still inside the cgroup (W5, C6).
func TestTheSessionEndStopsTheScopeOfACommandStillRunning(t *testing.T) {
	f := &resgroupFake{}
	useResgroupFake(t, f)
	resgroup.Configure(true, 4, 4096)
	release := make(chan struct{})
	captured := captureTerminalProcess(t, func(cmd *exec.Cmd) ([]byte, error) {
		<-release
		return []byte("still running when the session ended"), nil
	})
	a, msgs, _ := newDelegatedAdapter(t, true, "default")
	a.sessionMark = "stoprun1"

	id := approveTerminal(t, a, msgs, "sleep 300")
	// The scope is on record before the process layer is entered; waiting for
	// the layer means waiting for the record.
	captured.waitFired(t)

	if err := a.Disconnect(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	want := resgroup.TerminalUnit("stoprun1", 1)
	if stops := f.stopped(); len(stops) != 1 || stops[0] != want {
		t.Fatalf("the session end stopped %q, want exactly the scope of the still-running command %q", stops, want)
	}

	close(release)
	waitTerminalDone(t, a, id)
}

// A scope that arrives only after the session has ended — a command that was
// still on its way when the end came — is stopped at once, not parked on a
// list nobody will ever read (W5).
func TestAScopeRegisteredAfterTheEndIsStoppedAtOnce(t *testing.T) {
	f := &resgroupFake{}
	useResgroupFake(t, f)
	resgroup.Configure(true, 4, 4096)
	a, _, _ := newDelegatedAdapter(t, true, "default")

	// The session ends before the command's scope is registered.
	a.endCommands()

	_, _, _, launch := resgroup.Wrap(resgroup.RunUnit(), "sh", []string{"-c", "true"},
		[]string{"PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR=/run/user/0"})
	if got := launch.Unit(); got == "" {
		t.Fatal("the wrap entered no scope, the test proves nothing")
	}
	a.rememberTerminalScope(launch)

	if stops := f.stopped(); len(stops) != 1 || stops[0] != launch.Unit() {
		t.Fatalf("stopped %q, want the late scope %q stopped at once", stops, launch.Unit())
	}
	a.terminalMu.RLock()
	parked := len(a.terminalScopes)
	a.terminalMu.RUnlock()
	if parked != 0 {
		t.Fatalf("the late scope was parked on the ended session's list (%d entries), want none", parked)
	}
}

// Without scopes to stop — the group degraded to nice, or the caps turned
// off — the session's end stops nothing (C6).
func TestTheSessionEndStopsNothingWithoutScopes(t *testing.T) {
	cases := []struct {
		name    string
		degrade bool
		capsOn  bool
	}{
		{"the group fell back to nice", true, true},
		{"the caps are off", false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &resgroupFake{}
			if c.degrade {
				f.probeErr = errors.New("用户级 systemd 创建不了 scope：down")
			}
			useResgroupFake(t, f)
			resgroup.Configure(c.capsOn, 4, 4096)
			// No capture here: the command really runs, unwrapped or nice'd.
			a, msgs, _ := newDelegatedAdapter(t, true, "default")
			a.sessionMark = "stopnone1"

			done := waitTerminalDone(t, a, approveTerminal(t, a, msgs, "echo plain"))
			if done.exitCode != 0 || strings.TrimSpace(done.output) != "plain" {
				t.Fatalf("the command answered exit %d, output %q", done.exitCode, done.output)
			}
			if err := a.Disconnect(); err != nil {
				t.Fatalf("disconnect: %v", err)
			}
			if stops := f.stopped(); len(stops) != 0 {
				t.Fatalf("the session end stopped %q, want nothing without scopes", stops)
			}
		})
	}
}

// A session that is no longer connected still has its scope stopped: the
// engine dying on its own — the stdout-EOF path clears the connected flag
// before anyone calls Disconnect — is exactly when a process that escaped the
// group with setsid is left over, and stopping the scope is the only thing
// that still reaches it (C6).
func TestDisconnectAfterEngineExitStopsTheSessionScope(t *testing.T) {
	f := &resgroupFake{}
	useResgroupFake(t, f)
	resgroup.Configure(true, 4, 4096)
	a, _, _ := newDelegatedAdapter(t, true, "default")
	a.sessionMark = "dead01"
	// What Connect would have kept: the launch of the session's own process.
	_, a.sessionScope = a.sessionLaunch(AdapterConfig{
		Command: "claude-acp", Delegated: true, WorkDir: t.TempDir(),
	}, []string{"PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR=/run/user/0"})

	// The engine went away on its own: the read loop's stdout-EOF path.
	a.connected.Store(false)

	if err := a.Disconnect(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	want := resgroup.SessionUnit("dead01")
	if stops := f.stopped(); len(stops) != 1 || stops[0] != want {
		t.Fatalf("the disconnect after the engine's exit stopped %q, want exactly the session scope %q", stops, want)
	}
	if a.sessionScope != nil {
		t.Fatal("the session's scope was not let go after it was stopped")
	}
}

// The engine's own tree is swept on the not-connected path as well: an engine
// that went away on its own may have left children behind in its process
// group (C6).
func TestDisconnectAfterEngineExitKillsTheEngineTree(t *testing.T) {
	f := &resgroupFake{}
	useResgroupFake(t, f)
	resgroup.Configure(true, 4, 4096)
	a, _, _ := newDelegatedAdapter(t, true, "default")

	// A stand-in engine: it exits at once, leaving a child in its group.
	cmd := exec.Command("sh", "-c", "sleep 300 >/dev/null 2>&1 & echo $!")
	setProcessGroup(cmd)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run the stand-in engine: %v", err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("the stand-in engine printed %q, want the pid it left behind", out)
	}
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	a.cmd = cmd
	a.sessionScope = nil

	// The engine went away on its own; Disconnect still sweeps its group.
	a.connected.Store(false)
	if err := a.Disconnect(); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	waitGone(t, "the engine's child", child)
}

// Without a scope to stop — the group degraded to nice, or the caps are off —
// the not-connected teardown stops nothing (C6). A session that never
// connected (no cmd, no scope at all) is safe on the same path.
func TestDisconnectAfterEngineExitWithoutScopesStopsNothing(t *testing.T) {
	cases := []struct {
		name    string
		degrade bool
		capsOn  bool
	}{
		{"the group fell back to nice", true, true},
		{"the caps are off", false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &resgroupFake{}
			if c.degrade {
				f.probeErr = errors.New("用户级 systemd 创建不了 scope：down")
			}
			useResgroupFake(t, f)
			resgroup.Configure(c.capsOn, 4, 4096)
			a, _, _ := newDelegatedAdapter(t, true, "default")
			a.sessionMark = "deadnon1"
			// What Connect would have kept: without a usable group this is
			// the nice wrap, whose launch is in no scope.
			_, a.sessionScope = a.sessionLaunch(AdapterConfig{
				Command: "claude-acp", Delegated: true, WorkDir: t.TempDir(),
			}, []string{"PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR=/run/user/0"})
			if got := a.sessionScope.Unit(); got != "" {
				t.Fatalf("the session's launch is in scope %q, want none for this case", got)
			}

			a.connected.Store(false)
			if err := a.Disconnect(); err != nil {
				t.Fatalf("disconnect: %v", err)
			}
			if stops := f.stopped(); len(stops) != 0 {
				t.Fatalf("the teardown stopped %q, want nothing without a scope", stops)
			}
		})
	}
	// The never-connected session: no cmd, no scope, nothing may panic.
	t.Run("the session never connected", func(t *testing.T) {
		f := &resgroupFake{}
		useResgroupFake(t, f)
		resgroup.Configure(true, 4, 4096)
		a, _, _ := newDelegatedAdapter(t, true, "default")
		a.connected.Store(false)
		if err := a.Disconnect(); err != nil {
			t.Fatalf("disconnect: %v", err)
		}
		if stops := f.stopped(); len(stops) != 0 {
			t.Fatalf("the teardown stopped %q, want nothing", stops)
		}
	})
}

// Disconnecting again — once through the connected teardown, once on the
// not-connected path a later caller may take — stops the session's scope
// exactly once (C6).
func TestDisconnectTwiceStopsTheSessionScopeOnce(t *testing.T) {
	f := &resgroupFake{}
	useResgroupFake(t, f)
	resgroup.Configure(true, 4, 4096)
	a, _, _ := newDelegatedAdapter(t, true, "default")
	a.sessionMark = "deadtwice1"
	_, a.sessionScope = a.sessionLaunch(AdapterConfig{
		Command: "claude-acp", Delegated: true, WorkDir: t.TempDir(),
	}, []string{"PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR=/run/user/0"})

	// The first disconnect is the ordinary one (connected); the second is the
	// redundant call every later path may make.
	for i := 0; i < 2; i++ {
		if err := a.Disconnect(); err != nil {
			t.Fatalf("disconnect %d: %v", i+1, err)
		}
	}
	want := resgroup.SessionUnit("deadtwice1")
	if stops := f.stopped(); len(stops) != 1 || stops[0] != want {
		t.Fatalf("two disconnects stopped %q, want the session scope %q exactly once", stops, want)
	}
}
