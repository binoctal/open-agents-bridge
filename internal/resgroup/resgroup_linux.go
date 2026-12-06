//go:build linux

package resgroup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/logger"
)

// sys is the runner in use; SetRunner swaps it, for a test.
var sys Runner = systemRunner{}

// Under `go test` — in this package or any package above it — no test may
// reach the real systemd: the runner every test binary starts with says the
// user systemd cannot be used, so commands fall back to nice until a test
// swaps in exactly the runner it wants (SetRunner).
func init() {
	if testing.Testing() {
		sys = noSystemdRunner{}
	}
}

// noSystemdRunner is the runner a test binary starts with: a machine without
// a usable user systemd. Probe fails (the command still runs, at a lower
// priority), and nothing else of systemd is ever touched.
type noSystemdRunner struct{}

func (noSystemdRunner) Probe([]string) error {
	return errors.New("测试不连用户级 systemd")
}

// Unreachable behind the failing Probe; a runner that answers anyway keeps
// the contract simple.
func (noSystemdRunner) EnsureSlice([]string, int, int) error { return nil }

func (noSystemdRunner) Stop([]string, string) error { return nil }

func (noSystemdRunner) TotalMemoryMB() int { return 0 }

// SetRunner replaces the layer that touches systemd and returns what puts it
// back. No test may run against the real systemd.
func SetRunner(r Runner) (restore func()) {
	prev := sys
	sys = r
	return func() { sys = prev }
}

// userDirExists says whether a runtime directory of the user exists.
var userDirExists = func(dir string) bool {
	info, err := os.Stat(dir)
	return err == nil && info.IsDir()
}

// systemRunner talks to the user's systemd for real.
type systemRunner struct{}

// systemdTimeout bounds every call into systemd — the probe, the
// set-property of the slice and the stop: a user systemd that hangs must not
// hang a delegated command's start with it. A variable, not a constant, so a
// test can give it a very short one (W7).
var systemdTimeout = 5 * time.Second

// systemdWaitDelay bounds how long a systemd call keeps waiting on its output
// pipes after the child itself is over: killing the direct child leaves the
// pipes open whenever a grandchild of it holds them, and CombinedOutput waits
// for their EOF — which a `sleep 30 &` under a hung systemctl would never
// send. The delay closes the pipes instead (W10). A variable, not a constant,
// so a test can give it a very short one.
var systemdWaitDelay = 1 * time.Second

// timedOut says whether ctx's deadline is what ended the call.
func timedOut(ctx context.Context) bool { return ctx.Err() != nil }

// Probe runs a throwaway true inside a scope of the delegation slice. Only
// when that works is the real command wrapped: a systemd-run that fails at
// run time would not run the command at all, so the group has to prove
// itself first — measured at about the same few milliseconds the wrap costs.
func (systemRunner) Probe(env []string) error {
	bin, err := exec.LookPath("systemd-run")
	if err != nil {
		return fmt.Errorf("找不到 systemd-run：%w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), systemdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--user", "--scope", "--quiet", "--collect",
		"--unit=oadprobe-"+strconv.Itoa(os.Getpid())+"-"+RunUnit(), "--slice="+DelegationSlice, "--", "true")
	cmd.Env = env
	cmd.WaitDelay = systemdWaitDelay
	out, err := cmd.CombinedOutput()
	if err != nil {
		if timedOut(ctx) {
			return fmt.Errorf("systemd %s 没有回应", systemdTimeout)
		}
		say := oneLine(string(out))
		if say == "" {
			return fmt.Errorf("用户级 systemd 创建不了 scope：%w", err)
		}
		return fmt.Errorf("用户级 systemd 创建不了 scope：%s（%w）", say, err)
	}
	return nil
}

// EnsureSlice sets the caps on the one slice every delegated scope lives in
// (decision 3, measured): caps on each scope alone would let the scopes sum
// past the limit — two scopes of 200% each took 4.00 cores — while the caps
// on the slice hold every delegation together to the one budget. The
// properties are runtime-only and survive while the user systemd runs, also
// on a slice without members yet; setting them on every wrap costs the same
// few milliseconds the wrap itself does.
func (systemRunner) EnsureSlice(env []string, cpuCores, memoryMB int) error {
	ctx, cancel := context.WithTimeout(context.Background(), systemdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", "--user", "set-property", "--runtime", DelegationSlice,
		"CPUQuota="+strconv.Itoa(cpuCores*100)+"%",
		"MemoryMax="+strconv.Itoa(memoryMB)+"M",
		"MemorySwapMax=0")
	cmd.Env = env
	cmd.WaitDelay = systemdWaitDelay
	out, err := cmd.CombinedOutput()
	if err != nil {
		if timedOut(ctx) {
			return fmt.Errorf("systemd %s 没有回应", systemdTimeout)
		}
		if say := oneLine(string(out)); say != "" {
			return fmt.Errorf("给 %s 设上限失败：%s（%w）", DelegationSlice, say, err)
		}
		return fmt.Errorf("给 %s 设上限失败：%w", DelegationSlice, err)
	}
	return nil
}

// Stop ends the scope unit; a process that escaped the process group with
// setsid is still inside the cgroup, and this is the only thing that reaches
// it (decision 2). It runs with the same env the scope was started with:
// systemctl --user inherits the bridge's environment, which may lack the
// backfilled XDG_RUNTIME_DIR (W6). What systemctl answered is carried in the
// error, in the shape EnsureSlice uses: the message a stop answers with —
// "Failed to stop …: Unit … not loaded.", the everyday end of a --collect
// scope — is what tells a gone unit from a real failure, and an error bare of
// it could not be told apart (W9).
func (systemRunner) Stop(env []string, unit string) error {
	ctx, cancel := context.WithTimeout(context.Background(), systemdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", "--user", "stop", unit)
	cmd.Env = env
	cmd.WaitDelay = systemdWaitDelay
	out, err := cmd.CombinedOutput()
	if err != nil {
		if timedOut(ctx) {
			return fmt.Errorf("systemd %s 没有回应：%w", systemdTimeout, err)
		}
		if say := oneLine(string(out)); say != "" {
			return fmt.Errorf("停止 %s 失败：%s（%w）", unit, say, err)
		}
		return fmt.Errorf("停止 %s 失败：%w", unit, err)
	}
	return nil
}

// TotalMemoryMB reads the machine's physical memory from /proc/meminfo.
func (systemRunner) TotalMemoryMB() int {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0
		}
		return int(kb / 1024)
	}
	return 0
}

// cgroupRoot is where the cgroup v2 hierarchy is mounted; the tail script
// reads its memory.events through it. A variable, not a constant, so a test
// can point it at a temporary tree with a fake memory.events (C4) — no test
// may read a real cgroup.
var cgroupRoot = "/sys/fs/cgroup"

// tailScriptT is the POSIX shell a tail-wrapped command runs in (W3): it
// runs the command as "$@" — the command name and its arguments are never
// spliced into the script text — and only when the command died with 137 and
// this scope's own oom_kill count rose while it ran, prints a newline and
// the one notice line and exits with the command's own code. The judgement
// has to happen here, inside the scope: a --collect scope is gone the moment
// its command exits, and nothing outside can read its memory.events after
// that (measured: ControlGroup empty, LoadState not-found, memory.events
// unreadable). stdout and stderr pass through untouched. The two %s are the
// cgroup root and the notice line.
const tailScriptT = `cg=$(sed -n 's/^0:://p' /proc/self/cgroup)
ev='%s'"$cg"'/memory.events'
before=$(sed -n 's/^oom_kill //p' "$ev" 2>/dev/null)
"$@"
rc=$?
[ "$rc" -eq 137 ] || exit "$rc"
after=$(sed -n 's/^oom_kill //p' "$ev" 2>/dev/null)
[ -n "$after" ] && [ "$after" != "$before" ] || exit "$rc"
printf '\n%%s\n' '%s'
exit "$rc"`

// wrapMode is the one of three ways a command may end up running.
type wrapMode int

const (
	wrapUntouched wrapMode = iota // the caps are off: the command exactly as given
	wrapNice                      // the group unusable: the priority alone
	wrapScope                     // inside the group
)

// settle is what every wrap starts with: which of the three ways the command
// is to run and — in the scope case — the caps, the XDG entries it needs and
// the full environment every systemd call is to carry (W6). settle itself
// notes the degradation, with the reason (C2, decision 7).
func settle(env []string) (mode wrapMode, extra, full []string, cores, mem int) {
	state.mu.Lock()
	enabled, cores, mem := state.enabled, state.cpuCores, state.memoryMB
	state.mu.Unlock()
	if !enabled {
		return wrapUntouched, nil, nil, 0, 0
	}
	extra, ok := backfillXDG(env, os.Getuid(), userDirExists)
	if !ok {
		noteDegraded(fmt.Sprintf("缺 XDG_RUNTIME_DIR，且 /run/user/%d 不存在，补不上", os.Getuid()))
		return wrapNice, nil, nil, 0, 0
	}
	full = append(append([]string(nil), env...), extra...)
	if err := sys.Probe(full); err != nil {
		noteDegraded(err.Error())
		return wrapNice, nil, nil, 0, 0
	}
	// Each cap is settled on its own (W4): a cpuCores of 8 with memoryMB left
	// at 0 means "keep my eight cores, derive the memory as the machine
	// suggests" — not "re-derive both". And a memory that has to be derived
	// but cannot be read must not become MemoryMax=0M, which caps nothing:
	// that machine gets the fallback instead, with the reason said.
	if cores <= 0 {
		cores, _ = DerivedCaps(runtime.NumCPU(), 0)
	}
	if mem <= 0 {
		total := sys.TotalMemoryMB()
		if total <= 0 {
			noteDegraded("读不到物理内存大小，推算不出内存上限")
			return wrapNice, nil, nil, 0, 0
		}
		_, mem = DerivedCaps(0, total)
	}
	// The caps belong to the slice before any scope is started in it: the
	// scopes of all the delegations share the one budget (decision 3). A
	// slice that cannot be capped is the "scope cannot be created" case of
	// the fallback (decision 7): priority alone, the command still runs, the
	// reason reported.
	if err := sys.EnsureSlice(full, cores, mem); err != nil {
		noteDegraded(err.Error())
		return wrapNice, nil, nil, 0, 0
	}
	// The group works again: what the status says is the state now, not the
	// last failure (Q2 — the notice appears only while the degradation does).
	clearDegraded()
	return wrapScope, extra, full, cores, mem
}

// scopeArgv is the systemd-run command line of a scope of the group, up to
// and including "--": the unit, the slice, the caps — the same values the
// slice itself carries — the OOM policy and the priority (C1).
func scopeArgv(unit string, cores, mem int) []string {
	return []string{
		"--user", "--scope", "--quiet", "--collect",
		"--unit=" + unit, "--slice=" + DelegationSlice,
		"-p", "CPUQuota=" + strconv.Itoa(cores*100) + "%",
		"-p", "MemoryMax=" + strconv.Itoa(mem) + "M",
		"-p", "MemorySwapMax=0",
		"-p", "OOMPolicy=continue",
		"--nice=" + strconv.Itoa(NiceLevel),
		"--",
	}
}

// Wrap is the one place a delegated command is put into the resource group.
// It answers how the command is to be started — wrapped in systemd-run, on
// its own with a lower priority when the group cannot be used, or untouched
// when the caps are off — plus the environment entries the wrap needs
// (XDG_RUNTIME_DIR) and the Launch to keep until the command has ended. env
// is the environment the command would run with; nil means the bridge's own.
//
// The wrapped command is the command itself: this is the form the process of
// a delegated session needs — it becomes the scope's process in place, its
// pid its process group, so a kill of the group still reaches it.
func Wrap(unit, name string, args, env []string) (string, []string, []string, *Launch) {
	if env == nil {
		env = os.Environ()
	}
	mode, extra, full, cores, mem := settle(env)
	switch mode {
	case wrapUntouched:
		return name, args, nil, &Launch{}
	case wrapNice:
		return niceWrap(name, args)
	}
	argv := append(scopeArgv(unit, cores, mem), name)
	argv = append(argv, args...)
	return "systemd-run", argv, extra, &Launch{unit: unit, env: full, inScope: true}
}

// WrapTailed is Wrap for the commands whose output the bridge reads back —
// every terminal command of a delegated session, the verify command and the
// install command: the payload becomes a shell that runs the command as "$@"
// and then, still inside the scope, tells whether the memory cap ended it
// (C4, decision 5). The command is the shell's child, of its process group —
// a kill of the group reaches it — and its exit code and both its streams
// pass through untouched. A session's own process cannot take this form and
// keeps Wrap.
func WrapTailed(unit, name string, args, env []string) (string, []string, []string, *Launch) {
	if env == nil {
		env = os.Environ()
	}
	mode, extra, full, cores, mem := settle(env)
	switch mode {
	case wrapUntouched:
		return name, args, nil, &Launch{}
	case wrapNice:
		return niceWrap(name, args)
	}
	argv := append(scopeArgv(unit, cores, mem),
		"sh", "-c", fmt.Sprintf(tailScriptT, cgroupRoot, OOMNoticeLine), "sh", name)
	argv = append(argv, args...)
	return "systemd-run", argv, extra, &Launch{unit: unit, env: full, inScope: true}
}

// niceWrap lowers the priority of the command without a scope: the group
// could not be used, but the priority still can (decision 7). The command
// runs even without nice rather than not at all.
func niceWrap(name string, args []string) (string, []string, []string, *Launch) {
	l := &Launch{}
	if _, err := exec.LookPath("nice"); err != nil {
		return name, args, nil, l
	}
	return "nice", append([]string{"-n", strconv.Itoa(NiceLevel), "--", name}, args...), nil, l
}

// noteDegraded remembers why the group last fell back, for `delegate status`.
func noteDegraded(reason string) {
	degraded.mu.Lock()
	degraded.reason = reason
	degraded.mu.Unlock()
}

// Unit is the scope the command runs in, "" when it runs in none.
func (l *Launch) Unit() string {
	if l == nil || !l.inScope {
		return ""
	}
	return l.unit
}

// warnStopped is where End's warnings go; a variable so a test can watch
// them (W8).
var warnStopped = logger.Warn

// End stops the command's scope. A process that escaped the process group is
// still inside the cgroup; stopping is what reaches it. Ending again — also
// from two goroutines at once — or a command that never entered a scope, does
// nothing. A unit that is already gone — a --collect scope reaped the moment
// its command exited — is what stopping wanted, not a failure to report: every
// cleanly ended verify or install would otherwise add a warning (W8).
func (l *Launch) End() {
	if l == nil || !l.inScope {
		return
	}
	l.once.Do(func() {
		if err := sys.Stop(l.env, l.unit); err != nil && !unitGone(err) {
			warnStopped("[resgroup] stopping %s: %v", l.unit, err)
		}
	})
}

// unitGone says whether err is only that the unit is no longer there: the
// scope was collected when its command exited, so "not loaded" is success in
// the only thing End wanted (W8). The marks are only the ones systemd itself
// says of a unit that is gone — "not loaded" on the stop of an already
// collected scope, "no such unit" / the NoSuchUnit D-Bus name elsewhere —
// matched lowercased; a wider "not found" would swallow real failures that
// happen to carry it, like "systemctl: command not found" (W9).
func unitGone(err error) bool {
	say := strings.ToLower(err.Error())
	for _, mark := range []string{"not loaded", "no such unit", "nosuchunit"} {
		if strings.Contains(say, mark) {
			return true
		}
	}
	return false
}

// oneLine keeps a command's answer to its first line, trimmed.
func oneLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
