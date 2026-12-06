package bridge

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The G17 replay assertion suite. Each test drives a REAL Bridge — WS dial
// to the sink, task dispatch, ACP session over a spawned shim process,
// turn end, exit callback — and asserts the lifecycle contract against the
// merged uplink sequence. Nothing here skips: no provider key, no network,
// no claude binary is involved (the "agent" is a committed script played by
// this test binary's helper process).

// countMatching counts events matching pred in the current snapshot.
func (s *replaySink) countMatching(pred func(sinkEvent) bool) int {
	n := 0
	for _, ev := range s.snapshot() {
		if pred(ev) {
			n++
		}
	}
	return n
}

// waitTurnIdle waits until the session's turn is over: an agent:status idle
// that follows a non-idle status for the same session (the adapter's
// session-ready idle can land first and must not count). It returns that
// final idle event.
func (s *replaySink) waitTurnIdle(t *testing.T, sessionID string) sinkEvent {
	t.Helper()
	// waitFor holds the sink lock and rescans the whole log on every wake-up,
	// so the predicate's state is rebuilt whenever a scan starts over (Seq
	// goes backwards).
	sawBusy := false
	lastSeq := -1
	return s.waitFor(20*time.Second, "agent:status idle after a turn for session "+sessionID,
		func(ev sinkEvent) bool {
			if ev.Seq <= lastSeq {
				sawBusy = false
			}
			lastSeq = ev.Seq
			if ev.Channel != sinkChannelWS || ev.Type != "agent:status" {
				return false
			}
			var p struct {
				SessionID string `json:"sessionId"`
				Status    string `json:"status"`
			}
			if json.Unmarshal(ev.Payload, &p) != nil || p.SessionID != sessionID {
				return false
			}
			if p.Status != "idle" {
				sawBusy = true
				return false
			}
			return sawBusy
		})
}

// goldenEvent is the normalized comparison unit for the golden diff.
type goldenEvent struct {
	Channel string
	Type    string
	Payload []byte
}

// waitHeldReplayEngine waits until the replay shim parked on the hold file
// is running as a child of this test process, and returns its PID. The shim
// is found by the hold file in its environment, which only this test's
// engine carries.
// The second result is false where the running system cannot list a
// process's children, in which case no PID was found.
func waitHeldReplayEngine(t *testing.T, timeout time.Duration, hold, desc string) (int, bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		pids, ok := replayEnginePIDs()
		if !ok {
			t.Log("this system cannot list child processes; the engine is not checked")
			return 0, false
		}
		for pid := range pids {
			if processStartedWithEnv(pid, "OA_REPLAY_HOLD_UNTIL="+hold) {
				return pid, true
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s: none of the running replay engines names the hold file; running: %s",
				desc, describeReplayEngines(pids))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitReplayEngineGone waits until the replay engine with this PID is no
// longer running as a child of this test process.
func waitReplayEngineGone(t *testing.T, timeout time.Duration, pid int, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		pids, ok := replayEnginePIDs()
		if !ok {
			t.Log("this system cannot list child processes; the engine is not checked")
			return
		}
		if !pids[pid] {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; it is still running (%s); running: %s",
				desc, describeProcess(pid), describeReplayEngines(pids))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// replayEnginePIDs returns the PIDs of the replay shims running as direct
// children of this process (this binary started with
// -test.run=TestReplayAgentHelper).
// Go starts children from any thread, so every thread's child list is read.
// The second result is false where the running system cannot list a
// process's children, in which case the set is meaningless.
func replayEnginePIDs() (map[int]bool, bool) {
	taskDir := "/proc/self/task"
	threads, err := os.ReadDir(taskDir)
	if err != nil {
		return nil, false
	}
	pids, listed := map[int]bool{}, false
	seen := map[int]bool{}
	for _, thread := range threads {
		raw, err := os.ReadFile(filepath.Join(taskDir, thread.Name(), "children"))
		if err != nil {
			continue
		}
		listed = true
		for _, field := range strings.Fields(string(raw)) {
			pid, err := strconv.Atoi(field)
			if err != nil || seen[pid] {
				continue
			}
			seen[pid] = true
			cmdline, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
			if err == nil && strings.Contains(string(cmdline), "-test.run=TestReplayAgentHelper") {
				pids[pid] = true
			}
		}
	}
	return pids, listed
}

// processStartedWithEnv reports whether the process was started with this
// NAME=VALUE entry in its environment.
func processStartedWithEnv(pid int, entry string) bool {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	if err != nil {
		return false
	}
	// Entries are NUL-separated and the last one is NUL-terminated too.
	return strings.Contains("\x00"+string(raw), "\x00"+entry+"\x00")
}

// describeReplayEngines lists replay shims for a timeout message, lowest PID
// first.
func describeReplayEngines(pids map[int]bool) string {
	list := make([]int, 0, len(pids))
	for pid := range pids {
		list = append(list, pid)
	}
	sort.Ints(list)
	if len(list) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(list))
	for _, pid := range list {
		parts = append(parts, describeProcess(pid))
	}
	return fmt.Sprintf("%d (%s)", len(list), strings.Join(parts, "; "))
}

// describeProcess gives a process's state and age for a timeout message. On a
// loaded machine "still running" alone cannot tell an engine nobody stopped
// from one that was signalled and has not been scheduled out yet.
func describeProcess(pid int) string {
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return fmt.Sprintf("pid %d: gone", pid)
	}
	// comm sits in parentheses and may contain spaces, so the fields are
	// counted from the closing one.
	raw := string(stat)
	i := strings.LastIndex(raw, ") ")
	if i < 0 {
		return fmt.Sprintf("pid %d", pid)
	}
	fields := strings.Fields(raw[i+2:])
	state := "?"
	if len(fields) > 0 {
		state = fields[0]
	}
	age := "age unknown"
	// The start time is the 20th field, in clock ticks since boot
	// (USER_HZ, 100 on the architectures this suite runs on). A diagnostic
	// only: it tolerates being wrong.
	if len(fields) > 19 {
		if start, err := strconv.ParseFloat(fields[19], 64); err == nil {
			if uptime, err := os.ReadFile("/proc/uptime"); err == nil {
				if up, err := strconv.ParseFloat(strings.Fields(string(uptime))[0], 64); err == nil {
					age = fmt.Sprintf("%.1fs old", up-start/100.0)
				}
			}
		}
	}
	return fmt.Sprintf("pid %d state %s, %s", pid, state, age)
}
