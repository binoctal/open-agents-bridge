//go:build linux

package resgroup

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRunner is the systemd layer of every test here: it never starts a real
// scope. stops records every scope that was stopped; calls records the order
// the layer was used in; slices records every EnsureSlice — the set-property
// of the shared slice — with the env it was handed; probeEnv, sliceEnv and
// stopEnv record the environment each kind of call carried (W6). The methods
// lock, so an End from another goroutine races nothing.
type fakeRunner struct {
	mu        sync.Mutex
	probeErr  error
	ensureErr error
	stopErr   error
	stops     []string
	totalMem  int
	calls     []string
	slices    [][2]int
	probeEnv  []string
	sliceEnv  []string
	stopEnv   [][]string
}

func (f *fakeRunner) Probe(env []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "probe")
	f.probeEnv = append([]string(nil), env...)
	return f.probeErr
}

func (f *fakeRunner) EnsureSlice(env []string, cpuCores, memoryMB int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "slice")
	f.slices = append(f.slices, [2]int{cpuCores, memoryMB})
	f.sliceEnv = append([]string(nil), env...)
	return f.ensureErr
}

func (f *fakeRunner) Stop(env []string, unit string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "stop")
	f.stops = append(f.stops, unit)
	f.stopEnv = append(f.stopEnv, append([]string(nil), env...))
	return f.stopErr
}

func (f *fakeRunner) TotalMemoryMB() int { return f.totalMem }

// envXDG is an environment a user systemd is happy with, without depending on
// the machine the test runs on.
var envXDG = []string{"PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR=/run/user/0"}

// withRunner swaps the systemd layer for f and puts the whole package back
// the way it was when the test ends.
func withRunner(t *testing.T, f *fakeRunner) {
	t.Helper()
	prevRunner := sys
	prevDir := userDirExists
	sys = f
	t.Cleanup(func() {
		sys = prevRunner
		userDirExists = prevDir
		Configure(true, 0, 0)
		clearDegraded()
	})
}

// A delegated command that runs in the group is started through systemd-run,
// in a scope of the one delegation slice, capped in CPU and memory, without
// swap, with only the over-limit process killed, at a lower priority (C1,
// decisions 2–4).
func TestWrapBuildsTheCappedScopeCommandLine(t *testing.T) {
	f := &fakeRunner{}
	withRunner(t, f)
	Configure(true, 6, 8192)

	name, args, extra, launch := Wrap(SessionUnit("mk1"), "sh", []string{"-c", "make test"}, envXDG)

	if name != "systemd-run" {
		t.Fatalf("the command is started through %q, want systemd-run", name)
	}
	want := []string{
		"--user", "--scope", "--quiet", "--collect",
		"--unit=oadelegation-mk1.scope",
		"--slice=oadelegation.slice",
		"-p", "CPUQuota=600%",
		"-p", "MemoryMax=8192M",
		"-p", "MemorySwapMax=0",
		"-p", "OOMPolicy=continue",
		"--nice=10",
		"--", "sh", "-c", "make test",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("the wrapped command line is\n%q\nwant\n%q", args, want)
	}
	if len(extra) != 0 {
		t.Errorf("extra environment = %q, want none when XDG_RUNTIME_DIR is set", extra)
	}
	if got := launch.Unit(); got != "oadelegation-mk1.scope" {
		t.Errorf("launch.Unit() = %q", got)
	}
}

// Caps left at 0 are derived from the machine: a quarter of the cores (at
// least two) and half the memory the runner reports (C3).
func TestWrapDerivesTheCapsFromTheMachineWhenUnset(t *testing.T) {
	f := &fakeRunner{totalMem: 65536}
	withRunner(t, f)
	Configure(true, 0, 0)

	_, args, _, _ := Wrap(SessionUnit("mk2"), "sh", []string{"-c", "true"}, envXDG)

	cores, mem := DerivedCaps(runtime.NumCPU(), 65536)
	for _, want := range []struct{ flag, value string }{
		{"-p", "CPUQuota=" + strconv.Itoa(cores*100) + "%"},
		{"-p", "MemoryMax=" + strconv.Itoa(mem) + "M"},
	} {
		found := false
		for i := 0; i+1 < len(args); i++ {
			if args[i] == want.flag && args[i+1] == want.value {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("the derived caps miss %q %q in %q", want.flag, want.value, args)
		}
	}
}

// enabled=false wraps nothing at all: the command runs exactly as before
// (C3, decision 6).
func TestWrapWithCapsOffWrapsNothing(t *testing.T) {
	f := &fakeRunner{}
	withRunner(t, f)
	Configure(false, 6, 8192)

	name, args, extra, launch := Wrap(SessionUnit("mk3"), "npm", []string{"test"}, envXDG)

	if name != "npm" || !reflect.DeepEqual(args, []string{"test"}) {
		t.Fatalf("with the caps off the command is %q %q, want npm test untouched", name, args)
	}
	if extra != nil {
		t.Errorf("extra environment = %q, want none", extra)
	}
	if got := launch.Unit(); got != "" {
		t.Errorf("launch.Unit() = %q, want no scope", got)
	}
	launch.End()
	if len(f.stops) != 0 {
		t.Errorf("stopping was called for %q, want none with the caps off", f.stops)
	}
	if StatusNotice() != "" {
		t.Errorf("StatusNotice() = %q, want none when the caps are off on purpose (Q2)", StatusNotice())
	}
}

// The caps live on the one slice every delegation shares, not on each scope
// alone: EnsureSlice — the set-property of oadelegation.slice — runs with the
// wrap's caps, before the scope command line is handed out (W1, decision 3).
func TestWrapSetsTheCapsOnTheSharedSlice(t *testing.T) {
	f := &fakeRunner{}
	withRunner(t, f)
	Configure(true, 6, 8192)

	name, _, _, _ := Wrap(SessionUnit("sl1"), "sh", []string{"-c", "true"}, envXDG)

	if name != "systemd-run" {
		t.Fatalf("the command runs through %q, want systemd-run", name)
	}
	if len(f.slices) != 1 || f.slices[0] != [2]int{6, 8192} {
		t.Fatalf("EnsureSlice was called with %v, want once with (6, 8192)", f.slices)
	}
	// The probe proves the group, the slice gets its caps, and only then is
	// the wrapped scope command line handed out.
	if !reflect.DeepEqual(f.calls, []string{"probe", "slice"}) {
		t.Fatalf("calls = %q, want probe then slice before the scope command", f.calls)
	}
}

// Caps derived from the machine reach the slice too, not only the scope (W1).
func TestTheDerivedCapsReachTheSharedSlice(t *testing.T) {
	f := &fakeRunner{totalMem: 65536}
	withRunner(t, f)
	Configure(true, 0, 0)

	Wrap(SessionUnit("sl2"), "sh", []string{"-c", "true"}, envXDG)

	cores, mem := DerivedCaps(runtime.NumCPU(), 65536)
	if len(f.slices) != 1 || f.slices[0] != [2]int{cores, mem} {
		t.Fatalf("EnsureSlice was called with %v, want the derived (%d, %d)", f.slices, cores, mem)
	}
}

// A slice that cannot be capped is the "scope cannot be created" fallback:
// priority alone, the command still runs, the reason — carrying what
// systemctl said on its first line — in the notice (W1, C2).
func TestASliceThatCannotBeCappedFallsBackToNiceAndSaysWhy(t *testing.T) {
	f := &fakeRunner{ensureErr: errors.New("给 oadelegation.slice 设上限失败：Failed to connect to bus（exit status 1）")}
	withRunner(t, f)
	Configure(true, 6, 8192)

	name, args, _, launch := Wrap(SessionUnit("sl3"), "sh", []string{"-c", "true"}, envXDG)

	if name != "nice" || !reflect.DeepEqual(args, []string{"-n", "10", "--", "sh", "-c", "true"}) {
		t.Fatalf("the fallback is %q %q, want nice around the command", name, args)
	}
	if got := launch.Unit(); got != "" {
		t.Errorf("launch.Unit() = %q, want no scope", got)
	}
	notice := StatusNotice()
	for _, want := range []string{"设上限失败", "Failed to connect to bus", "退回只降优先级"} {
		if !strings.Contains(notice, want) {
			t.Errorf("StatusNotice() = %q, want it to say %q", notice, want)
		}
	}
}

// With the caps off the slice is left alone: no probe, no set-property (W1).
func TestCapsOffTouchesNoSlice(t *testing.T) {
	f := &fakeRunner{}
	withRunner(t, f)
	Configure(false, 6, 8192)

	Wrap(SessionUnit("sl4"), "sh", []string{"-c", "true"}, envXDG)

	if len(f.calls) != 0 {
		t.Fatalf("calls = %q, want the systemd layer untouched with the caps off", f.calls)
	}
}

// When the group cannot be used the command still runs, at a lower priority,
// and the reason is there for `delegate status` to say — never a silent
// degradation (C2, decision 7).
func TestWrapFallsBackToNiceAndSaysWhy(t *testing.T) {
	noXDG := []string{"PATH=/usr/bin:/bin"}
	cases := []struct {
		name       string
		probeErr   error
		env        []string
		userDir    bool
		reasonWord string
	}{
		{
			"the user systemd cannot be reached",
			errors.New("用户级 systemd 创建不了 scope：Failed to connect to bus"),
			envXDG, true, "Failed to connect to bus",
		},
		{
			"creating the scope fails",
			errors.New("用户级 systemd 创建不了 scope：Scope oadelegation-x.scope already exists"),
			envXDG, true, "already exists",
		},
		{
			"XDG_RUNTIME_DIR is missing and cannot be filled in",
			nil, noXDG, false, "XDG_RUNTIME_DIR",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeRunner{probeErr: c.probeErr}
			withRunner(t, f)
			userDirExists = func(string) bool { return c.userDir }
			Configure(true, 6, 8192)

			name, args, _, launch := Wrap(SessionUnit("mk4"), "sh", []string{"-c", "true"}, c.env)

			if name == "systemd-run" {
				t.Fatalf("the command was wrapped in a scope despite %q", c.reasonWord)
			}
			if name != "nice" || !reflect.DeepEqual(args, []string{"-n", "10", "--", "sh", "-c", "true"}) {
				t.Fatalf("the fallback is %q %q, want nice -n 10 -- around the command", name, args)
			}
			if got := launch.Unit(); got != "" {
				t.Errorf("launch.Unit() = %q, want no scope", got)
			}
			notice := StatusNotice()
			if notice == "" {
				t.Fatal("StatusNotice() is empty, want the reason of the fallback")
			}
			if !strings.Contains(notice, c.reasonWord) || !strings.Contains(notice, "退回只降优先级") {
				t.Errorf("StatusNotice() = %q, want it to carry %q and say it fell back to priority alone", notice, c.reasonWord)
			}
		})
	}
}

// A command of a degraded machine still runs and still answers — the group is
// a protection, not a requirement (C2).
func TestADegradedCommandStillRuns(t *testing.T) {
	f := &fakeRunner{probeErr: errors.New("用户级 systemd 创建不了 scope：down")}
	withRunner(t, f)
	Configure(true, 6, 8192)

	name, args, _, launch := Wrap(RunUnit(), "sh", []string{"-c", "echo still-runs"}, envXDG)

	out, err := exec.Command(name, args...).Output()
	if err != nil {
		t.Fatalf("the degraded command did not run: %v", err)
	}
	if strings.TrimSpace(string(out)) != "still-runs" {
		t.Fatalf("the degraded command printed %q", out)
	}
	if got := launch.Unit(); got != "" {
		t.Errorf("launch.Unit() = %q, want no scope for a degraded command", got)
	}
}

// The notice says the state now: a fallback that later works again stops
// being reported, and neither caps off on purpose nor a fresh configuration
// is a degradation (Q2).
func TestTheDegradationNoticeFollowsTheCurrentState(t *testing.T) {
	f := &fakeRunner{}
	withRunner(t, f)
	Configure(true, 6, 8192)

	f.probeErr = errors.New("用户级 systemd 创建不了 scope：gone")
	Wrap(SessionUnit("mk5"), "sh", []string{"-c", "true"}, envXDG)
	if StatusNotice() == "" {
		t.Fatal("the fallback left no notice")
	}

	f.probeErr = nil
	Wrap(SessionUnit("mk5"), "sh", []string{"-c", "true"}, envXDG)
	if StatusNotice() != "" {
		t.Fatalf("StatusNotice() = %q, want none once the group works again", StatusNotice())
	}

	f.probeErr = errors.New("用户级 systemd 创建不了 scope：gone again")
	Wrap(SessionUnit("mk5"), "sh", []string{"-c", "true"}, envXDG)
	if StatusNotice() == "" {
		t.Fatal("the second fallback left no notice")
	}
	Configure(true, 6, 8192)
	if StatusNotice() != "" {
		t.Fatalf("StatusNotice() = %q, want a fresh configuration to start unreported", StatusNotice())
	}
}

// The tailed wrap hands the command to a shell inside the scope, so the
// notice of the memory cap is decided while the scope still lives (W3): the
// payload is `sh -c <script> sh <name> <args…>`, the script never carries
// the command's own text (it runs it as "$@"), and it holds the cgroup root
// and the one notice line (C4).
func TestWrapTailedBuildsTheScriptedScopeCommandLine(t *testing.T) {
	f := &fakeRunner{}
	withRunner(t, f)
	Configure(true, 6, 8192)

	name, args, extra, launch := WrapTailed(TerminalUnit("tl1", 1), "sh", []string{"-c", "make test"}, envXDG)

	if name != "systemd-run" {
		t.Fatalf("the command runs through %q, want systemd-run", name)
	}
	dash := -1
	for i, a := range args {
		if a == "--" {
			dash = i
			break
		}
	}
	if dash < 0 {
		t.Fatalf("the wrapped command line has no payload marker: %q", args)
	}
	// Before the marker the scope line of C1 — the same properties the slice
	// carries — under the tailed unit's name.
	head := args[:dash]
	for _, want := range []string{
		"--user", "--scope", "--unit=" + TerminalUnit("tl1", 1),
		"--slice=" + DelegationSlice, "-p", "CPUQuota=600%", "-p", "MemoryMax=8192M",
		"-p", "MemorySwapMax=0", "-p", "OOMPolicy=continue", "--nice=10",
	} {
		found := false
		for _, a := range head {
			if a == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("the scope line misses %q: %q", want, head)
		}
	}
	// After it the tail shell around the command itself.
	tail := args[dash+1:]
	if len(tail) != 7 || tail[0] != "sh" || tail[1] != "-c" || tail[3] != "sh" || tail[4] != "sh" || tail[5] != "-c" || tail[6] != "make test" {
		t.Fatalf("the payload is %q, want sh -c <script> sh sh -c <command>", tail)
	}
	script := tail[2]
	if !strings.Contains(script, "oom_kill") {
		t.Errorf("the script does not read oom_kill: %q", script)
	}
	if !strings.Contains(script, cgroupRoot) {
		t.Errorf("the script does not read through the cgroup root %q", cgroupRoot)
	}
	if !strings.Contains(script, OOMNoticeLine) {
		t.Errorf("the script does not carry the one notice line: %q", script)
	}
	if strings.Contains(script, "make test") {
		t.Errorf("the script carries the command's own text: %q", script)
	}
	if len(extra) != 0 {
		t.Errorf("extra environment = %q, want none when XDG_RUNTIME_DIR is set", extra)
	}
	if got := launch.Unit(); got != TerminalUnit("tl1", 1) {
		t.Errorf("launch.Unit() = %q", got)
	}
}

// The tail script decides the notice, and only inside the scope can it: a
// real sh runs the real script against a fake memory.events — laid where
// this test process's own /proc/self/cgroup says its cgroup is, under a
// temporary root the script is pointed at — and the command bumps that file
// itself, which is what the kernel's oom_kill counter does while it runs
// (C4, W3).
func TestTheTailScriptTellsOfTheMemoryCap(t *testing.T) {
	root := t.TempDir()
	rel := ""
	for _, line := range strings.Split(readFileT(t, "/proc/self/cgroup"), "\n") {
		if p, ok := strings.CutPrefix(line, "0::"); ok && p != "" {
			rel = p
			break
		}
	}
	if rel == "" {
		t.Fatal("/proc/self/cgroup has no 0:: entry to place a fake memory.events under")
	}
	events := filepath.Join(root, filepath.FromSlash(rel), "memory.events")
	if err := os.MkdirAll(filepath.Dir(events), 0o755); err != nil {
		t.Fatal(err)
	}
	prevRoot := cgroupRoot
	cgroupRoot = root
	t.Cleanup(func() { cgroupRoot = prevRoot })
	script := fmt.Sprintf(tailScriptT, cgroupRoot, OOMNoticeLine)

	cases := []struct {
		name    string
		events  string // "" leaves no memory.events at all
		command string
		want    string // what the output is after the command's own part
		wantRC  int
	}{
		{
			"a risen oom_kill with the 137 tells of the cap",
			"oom 1\noom_kill 2\n",
			"echo line-one; echo 'oom_kill 3' > " + events + "; exit 137",
			"line-one\n\n" + OOMNoticeLine + "\n", 137,
		},
		{
			"an unchanged oom_kill with the 137 says nothing",
			"oom_kill 2\n",
			"exit 137", "", 137,
		},
		{
			"a risen oom_kill with another exit code says nothing",
			"oom_kill 2\n",
			"echo 'oom_kill 9' > " + events + "; exit 3", "", 3,
		},
		{
			"an unreadable memory.events says nothing",
			"",
			"exit 137", "", 137,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.events == "" {
				os.Remove(events)
			} else if err := os.WriteFile(events, []byte(c.events), 0o644); err != nil {
				t.Fatal(err)
			}
			// A real sh, the real script, the command as "$@".
			cmd := exec.Command("sh", "-c", script, "sh", "sh", "-c", c.command)
			out, err := cmd.Output()
			rc := 0
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				rc = exitErr.ExitCode()
			} else if err != nil {
				t.Fatalf("the tail shell did not run: %v", err)
			}
			if rc != c.wantRC {
				t.Errorf("exit = %d, want the command's own %d", rc, c.wantRC)
			}
			if got := string(out); got != c.want {
				t.Errorf("output = %q, want %q", got, c.want)
			}
		})
	}
}

// readFileT is os.ReadFile with the failure said once.
func readFileT(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The real thing, only when asked for by name: OA_RESGROUP_REAL=1 with a
// reachable user systemd and node. No default run ever touches the real
// systemd — which is why every other test here swaps the layer (SetRunner).
func TestTheRealScopeTellsOfTheMemoryCap(t *testing.T) {
	if os.Getenv("OA_RESGROUP_REAL") != "1" {
		t.Skip("set OA_RESGROUP_REAL=1 to run against the real user systemd")
	}
	if _, err := exec.LookPath("systemd-run"); err != nil {
		t.Skipf("systemd-run: %v", err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node: %v", err)
	}
	restore := SetRunner(systemRunner{})
	t.Cleanup(func() {
		restore()
		Configure(true, 0, 0)
	})
	// A small memory cap and a command that goes far past it.
	Configure(true, 2, 300)
	env := os.Environ()
	unit := RunUnit()
	name, args, extra, launch := WrapTailed(unit, node,
		[]string{"-e", "const b=[];for(;;)b.push(Buffer.alloc(1<<20))"}, env)

	cmd := exec.Command(name, args...)
	cmd.Env = append(append([]string(nil), env...), extra...)
	out, err := cmd.CombinedOutput()
	launch.End()

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("the capped node allocation did not fail: %v", err)
	}
	if rc := exitErr.ExitCode(); rc != 137 {
		t.Errorf("exit = %d, want the 137 kept", rc)
	}
	if !strings.HasSuffix(string(out), OOMNoticeLine+"\n") {
		t.Errorf("output does not end with the notice: %q", out)
	}
	// Nothing of the delegation is left behind.
	left, err := exec.Command("systemctl", "--user", "list-units", "--all", "--no-legend", "oadelegation-*").Output()
	if err != nil {
		t.Fatalf("list-units: %v", err)
	}
	if strings.Contains(string(left), "oadelegation-") {
		t.Errorf("scopes survived the command: %q", string(left))
	}
}

// Ending a launch stops its scope exactly once — the one way a process that
// escaped the process group is still reached (C6, decision 2).
func TestLaunchEndStopsTheScopeOnce(t *testing.T) {
	f := &fakeRunner{}
	withRunner(t, f)
	Configure(true, 6, 8192)
	_, _, _, launch := Wrap(SessionUnit("mk6"), "sh", []string{"-c", "true"}, envXDG)

	launch.End()
	launch.End()
	if !reflect.DeepEqual(f.stops, []string{"oadelegation-mk6.scope"}) {
		t.Fatalf("stops = %q, want the scope stopped exactly once", f.stops)
	}
}

// A launch that never entered a scope — the caps off, or the nice fallback —
// stops nothing, and a nil launch is nothing at all (C6).
func TestLaunchEndDoesNothingOutsideAScope(t *testing.T) {
	f := &fakeRunner{probeErr: errors.New("用户级 systemd 创建不了 scope：down")}
	withRunner(t, f)
	Configure(true, 6, 8192)
	_, _, _, launch := Wrap(SessionUnit("mk7"), "sh", []string{"-c", "true"}, envXDG)

	launch.End()
	if len(f.stops) != 0 {
		t.Fatalf("stops = %q, want none for a command outside any scope", f.stops)
	}

	var none *Launch
	none.End()
	if got := none.Unit(); got != "" {
		t.Errorf("a nil launch claims the scope %q", got)
	}
}

// SetRunner hands back what puts the previous runner in place.
func TestSetRunnerRestores(t *testing.T) {
	first := &fakeRunner{}
	restore := SetRunner(first)
	if sys != Runner(first) {
		t.Fatal("SetRunner did not install the runner")
	}
	second := &fakeRunner{}
	restore2 := SetRunner(second)
	restore2()
	if sys != Runner(first) {
		t.Fatal("the inner restore did not put the first runner back")
	}
	restore()
	if sys == Runner(first) {
		t.Fatal("the outer restore did nothing")
	}
}

// Each cap is settled on its own (W4): a cpuCores of 8 with memoryMB left at
// 0 keeps the eight cores and derives only the memory — a 0 or an unset value
// means "derive this one", never "re-derive both". And a memory that has to
// be derived but cannot be read must not become MemoryMax=0M, which caps
// nothing: that machine falls back to nice with the reason said (C2, C3).
func TestEachCapIsSettledOnItsOwn(t *testing.T) {
	derivedCores, _ := DerivedCaps(runtime.NumCPU(), 0)
	cases := []struct {
		name      string
		cpuCores  int
		memoryMB  int
		totalMem  int
		wantNice  bool
		wantCores int
		wantMem   int
		reason    string
	}{
		{"only the cpu is given, the memory is derived", 8, 0, 65536, false, 8, 32768, ""},
		{"only the memory is given, the cpu is derived", 0, 4096, 65536, false, derivedCores, 4096, ""},
		{"both are given, nothing is derived", 8, 4096, 65536, false, 8, 4096, ""},
		{"neither is given, both are derived", 0, 0, 65536, false, derivedCores, 32768, ""},
		{"a memory to derive that cannot be read", 6, 0, 0, true, 0, 0, "读不到物理内存大小"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeRunner{totalMem: c.totalMem}
			withRunner(t, f)
			Configure(true, c.cpuCores, c.memoryMB)

			name, args, _, launch := Wrap(SessionUnit("own1"), "sh", []string{"-c", "true"}, envXDG)

			if c.wantNice {
				if name != "nice" {
					t.Fatalf("the command runs through %q, want the nice fallback", name)
				}
				if got := launch.Unit(); got != "" {
					t.Errorf("launch.Unit() = %q, want no scope", got)
				}
				if notice := StatusNotice(); !strings.Contains(notice, c.reason) {
					t.Errorf("StatusNotice() = %q, want it to carry %q", notice, c.reason)
				}
				if len(f.slices) != 0 {
					t.Errorf("EnsureSlice was called with %v, want none on a machine that cannot be capped", f.slices)
				}
				return
			}
			if name != "systemd-run" {
				t.Fatalf("the command runs through %q, want systemd-run", name)
			}
			if len(f.slices) != 1 || f.slices[0] != [2]int{c.wantCores, c.wantMem} {
				t.Fatalf("EnsureSlice was called with %v, want once with (%d, %d)", f.slices, c.wantCores, c.wantMem)
			}
			// The scope the command runs in carries the same pair, not a
			// re-derived one.
			for _, want := range []string{
				"CPUQuota=" + strconv.Itoa(c.wantCores*100) + "%",
				"MemoryMax=" + strconv.Itoa(c.wantMem) + "M",
			} {
				found := false
				for _, a := range args {
					if a == want {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("the scope's caps miss %q: %q", want, args)
				}
			}
		})
	}
}

// The backfilled XDG_RUNTIME_DIR reaches every systemd call, not only the
// probe: EnsureSlice and Stop run systemctl --user, which inherits the
// bridge's own environment — without the handoff the backfill would be
// pointless for them (W6).
func TestTheBackfilledXDGReachesEverySystemdCall(t *testing.T) {
	f := &fakeRunner{}
	withRunner(t, f)
	userDirExists = func(string) bool { return true }
	Configure(true, 6, 8192)

	want := "XDG_RUNTIME_DIR=/run/user/" + strconv.Itoa(os.Getuid())
	_, _, extra, launch := Wrap(SessionUnit("xdg1"), "sh", []string{"-c", "true"}, []string{"PATH=/usr/bin:/bin"})
	if len(extra) != 1 || extra[0] != want {
		t.Fatalf("extra = %q, want [%q]", extra, want)
	}
	for _, got := range []struct {
		what string
		env  []string
	}{
		{"Probe", f.probeEnv},
		{"EnsureSlice", f.sliceEnv},
	} {
		if !envHas(got.env, want) {
			t.Errorf("%s ran without %q: %q", got.what, want, got.env)
		}
	}
	launch.End()
	if len(f.stopEnv) != 1 || !envHas(f.stopEnv[0], want) {
		t.Fatalf("Stop ran with %q, want it to carry %q", f.stopEnv, want)
	}
}

// envHas says whether env carries the entry kv as it stands.
func envHas(env []string, kv string) bool {
	for _, e := range env {
		if e == kv {
			return true
		}
	}
	return false
}

// fakeSystemdDir writes a systemctl, a systemd-run and a nice of the test's
// own into a directory nothing else lives in. The scripts are whatever the
// test passes: sleepers that never answer, or quiet stand-ins that succeed.
func fakeSystemdDir(t *testing.T, systemctl, systemdRun string) string {
	t.Helper()
	dir := t.TempDir()
	for _, bin := range []struct{ name, script string }{
		{"systemctl", systemctl},
		{"systemd-run", systemdRun},
		{"nice", "#!/bin/sh\nexec \"$@\"\n"},
	} {
		p := filepath.Join(dir, bin.name)
		if err := os.WriteFile(p, []byte(bin.script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// usePath points the test process at dir and puts the previous PATH back.
func usePath(t *testing.T, dir string) {
	t.Helper()
	prev := os.Getenv("PATH")
	os.Setenv("PATH", dir)
	t.Cleanup(func() { os.Setenv("PATH", prev) })
}

// shortenSystemdTimeout gives the systemd calls a very short bound for this
// test and puts the real one back.
func shortenSystemdTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := systemdTimeout
	systemdTimeout = d
	t.Cleanup(func() { systemdTimeout = prev })
}

// A user systemd that never answers must not hang a delegated command's
// start: the probe gives up within the bound, the command degrades to nice
// and the notice says why (W7).
func TestAProbeThatNeverAnswersDegradesWithinTheBound(t *testing.T) {
	restore := SetRunner(systemRunner{})
	t.Cleanup(func() {
		restore()
		Configure(true, 0, 0)
		clearDegraded()
	})
	sleep := "#!/bin/sh\nexec sleep 30\n"
	usePath(t, fakeSystemdDir(t, sleep, sleep))
	shortenSystemdTimeout(t, 100*time.Millisecond)
	Configure(true, 6, 8192)

	start := time.Now()
	name, args, _, launch := Wrap(SessionUnit("slow1"), "sh", []string{"-c", "true"}, envXDG)
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("giving up on the hung probe took %s", took)
	}
	if name != "nice" || !reflect.DeepEqual(args, []string{"-n", "10", "--", "sh", "-c", "true"}) {
		t.Fatalf("the fallback is %q %q, want nice around the command", name, args)
	}
	if got := launch.Unit(); got != "" {
		t.Errorf("launch.Unit() = %q, want no scope", got)
	}
	if notice := StatusNotice(); !strings.Contains(notice, "没有回应") {
		t.Errorf("StatusNotice() = %q, want it to say systemd never answered", notice)
	}
}

// The set-property of the slice gives up within the bound too: a probe that
// works and a systemctl that hangs is the same degradation, said the same
// way (W7).
func TestASetPropertyThatNeverAnswersDegradesWithinTheBound(t *testing.T) {
	restore := SetRunner(systemRunner{})
	t.Cleanup(func() {
		restore()
		Configure(true, 0, 0)
		clearDegraded()
	})
	usePath(t, fakeSystemdDir(t, "#!/bin/sh\nexec sleep 30\n", "#!/bin/sh\nexit 0\n"))
	shortenSystemdTimeout(t, 100*time.Millisecond)
	Configure(true, 6, 8192)

	start := time.Now()
	name, _, _, _ := Wrap(SessionUnit("slow2"), "sh", []string{"-c", "true"}, envXDG)
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("giving up on the hung set-property took %s", took)
	}
	if name != "nice" {
		t.Fatalf("the command runs through %q, want the nice fallback", name)
	}
	if notice := StatusNotice(); !strings.Contains(notice, "没有回应") {
		t.Errorf("StatusNotice() = %q, want it to say systemd never answered", notice)
	}
}

// Stopping a scope gives up within the bound as well: the error it answers
// with is the caller's to log, never a hang to wait out (W7).
func TestAStopThatNeverAnswersGivesUpWithinTheBound(t *testing.T) {
	usePath(t, fakeSystemdDir(t, "#!/bin/sh\nexec sleep 30\n", "#!/bin/sh\nexit 0\n"))
	shortenSystemdTimeout(t, 100*time.Millisecond)

	start := time.Now()
	err := systemRunner{}.Stop(envXDG, "oadelegation-slow3.scope")
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("giving up on the hung stop took %s", took)
	}
	if err == nil {
		t.Fatal("a hung systemctl stop answered success")
	}
}

// A grandchild holding the output pipes must not stall the systemd call: the
// context bound kills the direct child, but the `sleep 30 &` it left behind
// keeps the pipe open, and without the wait delay CombinedOutput would wait
// for that grandchild's EOF — thirty seconds here, forever in the worst case.
// The delay closes the pipes instead (W10).
func TestAGrandchildHoldingThePipeDoesNotStallTheSystemdCall(t *testing.T) {
	usePath(t, fakeSystemdDir(t, "#!/bin/sh\nsleep 30 &\nsleep 30\n", "#!/bin/sh\nexit 0\n"))
	shortenSystemdTimeout(t, 100*time.Millisecond)
	prev := systemdWaitDelay
	systemdWaitDelay = 100 * time.Millisecond
	t.Cleanup(func() { systemdWaitDelay = prev })

	start := time.Now()
	err := systemRunner{}.EnsureSlice(envXDG, 2, 1024)
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("EnsureSlice waited %s on a grandchild holding the pipe", took)
	}
	if err == nil {
		t.Fatal("EnsureSlice succeeded against a systemctl that never answered")
	}
}

// Ending a scope that is already gone — collected the moment its command
// exited — is what stopping wanted, and logs nothing; a real failure still
// logs (W8).
func TestEndingAGoneScopeIsQuietAndOtherFailuresAreNot(t *testing.T) {
	f := &fakeRunner{stopErr: errors.New("Failed to stop oadelegation-q1.scope: Unit oadelegation-q1.scope not loaded.")}
	withRunner(t, f)
	Configure(true, 6, 8192)
	var logged []string
	prev := warnStopped
	warnStopped = func(format string, args ...interface{}) {
		logged = append(logged, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() { warnStopped = prev })

	_, _, _, gone := Wrap(SessionUnit("q1"), "sh", []string{"-c", "true"}, envXDG)
	gone.End()
	if !reflect.DeepEqual(f.stops, []string{"oadelegation-q1.scope"}) {
		t.Fatalf("stops = %q, want the gone scope stopped", f.stops)
	}
	if len(logged) != 0 {
		t.Fatalf("ending a collected scope logged %q, want silence", logged)
	}

	f.mu.Lock()
	f.stopErr = errors.New("Failed to connect to bus: No medium found")
	f.mu.Unlock()
	_, _, _, live := Wrap(SessionUnit("q2"), "sh", []string{"-c", "true"}, envXDG)
	live.End()
	if len(logged) != 1 || !strings.Contains(logged[0], "No medium found") {
		t.Fatalf("a real stop failure logged %q, want the failure and nothing else", logged)
	}
}

// Ending a launch from two goroutines at once stops its scope exactly once
// (W8).
func TestEndingFromTwoGoroutinesStopsOnce(t *testing.T) {
	f := &fakeRunner{}
	withRunner(t, f)
	Configure(true, 6, 8192)
	_, _, _, launch := Wrap(SessionUnit("q3"), "sh", []string{"-c", "true"}, envXDG)

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			launch.End()
		}()
	}
	wg.Wait()
	if !reflect.DeepEqual(f.stops, []string{"oadelegation-q3.scope"}) {
		t.Fatalf("stops = %q, want the scope stopped exactly once", f.stops)
	}
}

// The same judgement through the real runner — Stop's own output handling,
// not a hand-written error of a fake runner: what the systemctl of the fake
// systemd printed on stop reaches the error End sees, so the "not loaded" of
// an already collected scope keeps End quiet, while a bus that cannot be
// reached — and a systemctl that cannot even be run, whose "command not found"
// a looser match used to swallow — is a failure whose reason is in the log
// (W9).
func TestEndingThroughTheRealRunnerQuietsAGoneUnitAndLogsRealFailures(t *testing.T) {
	cases := []struct {
		name    string
		say     string // what the fake systemctl answers a stop with
		code    int
		wantLog bool
	}{
		{"a unit already collected by --collect", "Failed to stop x.scope: Unit x.scope not loaded.", 5, false},
		{"a bus that cannot be reached", "Failed to connect to bus: No medium found", 1, true},
		{"a systemctl that cannot be run", "systemctl: command not found", 127, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			restore := SetRunner(systemRunner{})
			t.Cleanup(func() {
				restore()
				Configure(true, 0, 0)
				clearDegraded()
			})
			// The fake systemctl answers a stop with the case's line and code;
			// everything else it is asked — the set-property of the slice — it
			// lets succeed, so the wrap really enters a scope. The marker says
			// the stop was truly asked for: silence about a stop never made
			// would prove nothing.
			marker := filepath.Join(t.TempDir(), "stopped")
			stop := "#!/bin/sh\n" +
				"if [ \"$2\" = stop ]; then\n" +
				"  echo ran >> " + strconv.Quote(marker) + "\n" +
				"  echo " + strconv.Quote(c.say) + " >&2\n" +
				"  exit " + strconv.Itoa(c.code) + "\n" +
				"fi\n" +
				"exit 0\n"
			usePath(t, fakeSystemdDir(t, stop, "#!/bin/sh\nexit 0\n"))
			Configure(true, 6, 8192)
			var logged []string
			prev := warnStopped
			warnStopped = func(format string, args ...interface{}) {
				logged = append(logged, fmt.Sprintf(format, args...))
			}
			t.Cleanup(func() { warnStopped = prev })

			name, _, _, launch := Wrap(SessionUnit("real1"), "sh", []string{"-c", "true"}, envXDG)
			if name != "systemd-run" {
				t.Fatalf("the command runs through %q, want it in a scope of the fake systemd", name)
			}
			launch.End()
			if _, err := os.Stat(marker); err != nil {
				t.Fatal("the fake systemctl was never asked to stop, so the log below says nothing yet")
			}
			if !c.wantLog {
				if len(logged) != 0 {
					t.Fatalf("ending a collected scope logged %q, want silence", logged)
				}
				return
			}
			if len(logged) != 1 {
				t.Fatalf("logged %q, want the one stop failure", logged)
			}
			if !strings.Contains(logged[0], c.say) {
				t.Errorf("the warning %q does not carry what systemctl said: %q", logged[0], c.say)
			}
		})
	}
}
