// Package resgroup puts the processes a delegation starts into one capped
// resource group (ADR 0013). On Linux every delegated process — the session
// process of the executor, reviewer or acceptor, each command they run
// through their terminal, the verify command and the install command — runs
// inside a systemd user scope under oadelegation.slice, capped in CPU and
// memory, without swap, at a lower priority; the commander is the session
// the user works in and is never wrapped. Other platforms keep the behaviour
// they always had (decision 8).
package resgroup

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// OOMNoticeLine is the one line appended to a command's output when the
// memory cap of the resource group ended it (decision 5): a bare exit code
// 137 reads like a test failure and invites retrying the same thing. The
// tail script inside the scope (WrapTailed) prints it; this constant is the
// one place the wording lives.
const OOMNoticeLine = "这条命令因委托内存上限被终止，请降低并发或分批运行。"

// DelegationSlice is the one resource group every delegated process is capped
// by; all delegations share it. The name carries no dash: systemd would split
// a dashed name into a hierarchy of nested slices (decision 2).
const DelegationSlice = "oadelegation.slice"

// NiceLevel is the priority delegated processes are lowered to.
const NiceLevel = 10

// Runner is the layer that touches systemd. Tests swap it (SetRunner) so that
// no test ever starts a real scope. Every call carries the same env — the
// command's own with XDG_RUNTIME_DIR backfilled — because systemctl --user
// inherits the bridge's environment, not the wrapped command's (W6): without
// that, a backfilled variable reaches the probe alone.
type Runner interface {
	// Probe says whether a user systemd scope can be created right now, with
	// env (which carries XDG_RUNTIME_DIR). The error says why not.
	Probe(env []string) error
	// EnsureSlice sets the caps on the one resource group every delegation
	// shares (decision 3): the limits live on the slice, so all scopes
	// together — all sessions and all their commands — stay within them. It
	// is called before every wrap; the error says why it failed.
	EnsureSlice(env []string, cpuCores, memoryMB int) error
	// Stop ends the scope unit.
	Stop(env []string, unit string) error
	// TotalMemoryMB is the machine's physical memory in MB; 0 when unknown.
	TotalMemoryMB() int
}

// Launch is one delegated command's place in the resource group: what scope
// it runs in, and whether it is in one at all. The zero Launch — and every
// Launch on a platform without the feature, or with the caps turned off —
// wraps nothing: Unit is empty and End is a no-op. It keeps the env the scope
// was started with, so End stops through the same door (W6).
type Launch struct {
	unit    string
	env     []string
	inScope bool
	once    sync.Once
}

// state is the process-wide configuration of the resource group (Configure).
var state = struct {
	mu       sync.Mutex
	enabled  bool
	cpuCores int // 0: derived from the machine
	memoryMB int // 0: derived from the machine
}{enabled: true}

// Configure settles what the caps are: enabled false turns the whole group
// off, and a zero cpuCores or memoryMB means "derive from the machine".
func Configure(enabled bool, cpuCores, memoryMB int) {
	state.mu.Lock()
	state.enabled, state.cpuCores, state.memoryMB = enabled, cpuCores, memoryMB
	state.mu.Unlock()
	// A new configuration starts with no degradation on record: caps off or
	// freshly enabled is a state the user chose, not a fallback to report
	// (Q2).
	clearDegraded()
}

// clearDegraded forgets a remembered fallback: caps turned off, or the group
// back to working, are no degradation (Q2 — no notice then).
func clearDegraded() {
	degraded.mu.Lock()
	degraded.reason = ""
	degraded.mu.Unlock()
}

// DerivedCaps is what the caps are on a machine with so many cores and so
// much memory: a quarter of the cores but at least two — never more than the
// machine has — and half the memory (decision 3).
func DerivedCaps(cores, totalMemoryMB int) (cpuCores, memoryMB int) {
	cpuCores = cores / 4
	if cpuCores < 2 {
		cpuCores = 2
	}
	if cores > 0 && cpuCores > cores {
		cpuCores = cores
	}
	return cpuCores, totalMemoryMB / 2
}

// SessionUnit is the scope name of a delegated session's own process.
func SessionUnit(mark string) string {
	return "oadelegation-" + mark + ".scope"
}

// TerminalUnit is the scope name of one terminal command of that session:
// every command is wrapped on its own, because cgroup membership follows the
// parent process, not the process group (decision 2).
func TerminalUnit(mark string, seq int) string {
	return "oadelegation-" + mark + "-t" + strconv.Itoa(seq) + ".scope"
}

// runSeq keeps the unit names of commands outside a session unique.
var runSeq atomic.Int64

// RunUnit mints the scope name of a delegated command that belongs to no
// session: the verify command and the install command.
func RunUnit() string {
	return fmt.Sprintf("oadelegation-run-%d-%d.scope", runSeq.Add(1), time.Now().UnixNano())
}

// degraded holds why the resource group last fell back to priority alone.
// The reason has to be visible: a silent degradation is what decision 7
// forbids.
var degraded struct {
	mu     sync.Mutex
	reason string
}

// StatusNotice is the notice of `delegate status` about the resource group:
// why it is not in effect right now, "" when it is (or is turned off on
// purpose — a user's own choice is no state worth reporting).
func StatusNotice() string {
	degraded.mu.Lock()
	defer degraded.mu.Unlock()
	if degraded.reason == "" {
		return ""
	}
	return "委托的资源组没有生效，已退回只降优先级：" + degraded.reason
}

// backfillXDG makes sure env carries XDG_RUNTIME_DIR, which a user systemd
// needs: without it systemd-run cannot reach the user manager at all. dir (a
// function so a test needs no /run of its own) says whether a runtime
// directory exists. The returned extra entries are to be appended to the
// command's environment; ok is false when the variable is missing and cannot
// be filled in.
func backfillXDG(env []string, uid int, dir func(string) bool) (extra []string, ok bool) {
	for _, kv := range env {
		if strings.HasPrefix(kv, "XDG_RUNTIME_DIR=") {
			return nil, true
		}
	}
	runtimeDir := fmt.Sprintf("/run/user/%d", uid)
	if !dir(runtimeDir) {
		return nil, false
	}
	return []string{"XDG_RUNTIME_DIR=" + runtimeDir}, true
}
