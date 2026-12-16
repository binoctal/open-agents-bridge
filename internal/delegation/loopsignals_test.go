package delegation

import (
	"fmt"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// Loop detection (proposal 6): repeats of one call since the last edit and
// long runs without an edit raise signals; phase one only records them.

func repeat(n int, line string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = line
	}
	return out
}

func loopScript(name string, lines ...[]string) string {
	all := []string{name}
	for _, l := range lines {
		all = append(all, l...)
	}
	return script(append(all, "final 完成")...)
}

func signalOf(signals []LoopSignal, kind, target string) *LoopSignal {
	for i := range signals {
		if signals[i].Kind == kind && signals[i].Target == target {
			return &signals[i]
		}
	}
	return nil
}

func loopNotes(events []Event) []Event {
	var out []Event
	for _, e := range counted(events, TypeNote) {
		if strings.Contains(e.Reason, "疑似绕圈") {
			out = append(out, e)
		}
	}
	return out
}

// C1: a round that reads one file again and again, and runs one command
// again and again, gets signals in its result, its record and its stream.
func TestLoopSignalsCatchRepeatedReadsAndCommands(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, loopScript("circling",
		repeat(5, "tool read src/app.go"),
		repeat(5, "tool execute npm   test"),
	))
	res := r.wait(r.submit(RoleImplementer, "circling"))
	assertStatus(t, res, StatusCompleted)

	read := signalOf(res.LoopSignals, LoopRepeatRead, "src/app.go")
	if read == nil || read.Count != 5 {
		t.Errorf("read signal = %+v in %+v, want src/app.go read 5 times", read, res.LoopSignals)
	}
	cmd := signalOf(res.LoopSignals, LoopRepeatCommand, "npm test")
	if cmd == nil || cmd.Count != 5 {
		t.Errorf("command signal = %+v in %+v, want npm test run 5 times", cmd, res.LoopSignals)
	}
	if run := r.run(res.Run); len(run.LoopSignals) != len(res.LoopSignals) {
		t.Errorf("record has %+v, want the result's %+v", run.LoopSignals, res.LoopSignals)
	}
	// One line per pattern, when it crosses its threshold.
	if notes := loopNotes(r.events(res.Run)); len(notes) != 2 {
		t.Errorf("%d loop lines, want 2: %+v", len(notes), notes)
	}
	if st, ok := StatFromRun(Delegation{ID: r.id}, r.run(res.Run)); !ok || st.LoopSignalCount != 2 {
		t.Errorf("stat = %+v (ok %v), want loopSignalCount 2", st.LoopSignalCount, ok)
	}
}

// C2: reading, editing and reading again is the normal pace of work.
func TestLoopSignalsLeaveReadEditReadAlone(t *testing.T) {
	r := newRig(t)
	var lines []string
	for i := 0; i < 6; i++ {
		lines = append(lines, "tool read src/app.go", "tool read src/app.go", "tool read src/app.go", "tool edit src/app.go")
	}
	r.plan(RoleImplementer, loopScript("working", lines))
	res := r.wait(r.submit(RoleImplementer, "working"))
	assertStatus(t, res, StatusCompleted)
	if len(res.LoopSignals) != 0 {
		t.Errorf("LoopSignals = %+v, want none", res.LoopSignals)
	}
	if notes := loopNotes(r.events(res.Run)); len(notes) != 0 {
		t.Errorf("loop lines %+v, want none", notes)
	}
}

// C3: an explore round only reads; a long run without an edit is its job.
func TestLoopSignalsSpareExploreRoundsTheNoEditCount(t *testing.T) {
	r := newRig(t)
	var reads []string
	for i := 0; i < loopNoEditThreshold+5; i++ {
		reads = append(reads, fmt.Sprintf("tool read 文件%03d", i))
	}
	r.plan(RoleImplementer, loopScript("look", reads))
	res := r.wait(r.submit(RoleImplementer, "look", explore))
	assertStatus(t, res, StatusCompleted)
	if len(res.LoopSignals) != 0 {
		t.Errorf("explore LoopSignals = %+v, want none", res.LoopSignals)
	}

	// The same run in a working round is a signal.
	tr := newLoopTracker(false, false, "")
	for i := 0; i < loopNoEditThreshold; i++ {
		tr.observe(endedCall(fmt.Sprintf("c%d", i), "read", fmt.Sprintf("f%d", i)))
	}
	if s := signalOf(tr.list(), LoopNoEdit, ""); s == nil || s.Count != loopNoEditThreshold {
		t.Errorf("working round signals = %+v, want a no-edit signal at %d", tr.list(), loopNoEditThreshold)
	}
}

// An explore round is ended at the fourth read of one file. A repeated
// command is still only a signal: the explore round is read-only, and the
// command may be the check it was asked to run.
func TestExploreRoundStopsOnFourthReadOfOneFile(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, loopScript("look", repeat(loopReadThreshold+2, "tool read src/app.go")))
	res := r.wait(r.submit(RoleImplementer, "look", explore))
	assertStatus(t, res, StatusFailed)
	if !strings.HasPrefix(res.Reason, reasonLooping) || !strings.Contains(res.Reason, "src/app.go") {
		t.Errorf("Reason = %q, want the looping reason naming the file", res.Reason)
	}
	if s := signalOf(res.LoopSignals, LoopRepeatRead, "src/app.go"); s == nil || s.Count != loopReadThreshold {
		t.Errorf("LoopSignals = %+v, want the read signal at %d", res.LoopSignals, loopReadThreshold)
	}
}

func TestExploreRoundDoesNotStopOnARepeatedCommand(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, loopScript("look", repeat(loopCommandThreshold*loopCancelFactor+1, "tool execute npm   test")))
	res := r.wait(r.submit(RoleImplementer, "look", explore))
	assertStatus(t, res, StatusCompleted)
	if s := signalOf(res.LoopSignals, LoopRepeatCommand, "npm test"); s == nil {
		t.Errorf("LoopSignals = %+v, want the repeated command kept as a signal", res.LoopSignals)
	}
}

// C4: phase two is off by default — the round runs to its end however far
// past the threshold it goes; the switch ends it as failed.
func TestLoopCancelIsOffUnlessSwitchedOn(t *testing.T) {
	circling := loopScript("circling", repeat(loopReadThreshold*loopCancelFactor+2, "tool read src/app.go"))

	r := newRig(t)
	r.plan(RoleImplementer, circling)
	res := r.wait(r.submit(RoleImplementer, "circling"))
	assertStatus(t, res, StatusCompleted)
	if len(res.LoopSignals) != 1 {
		t.Errorf("LoopSignals = %+v, want the one read signal", res.LoopSignals)
	}

	below := newRig(t, func(_ *rig, o *Options) { o.LoopCancel = true })
	below.plan(RoleImplementer, loopScript("circling", repeat(loopReadThreshold*loopCancelFactor-1, "tool read src/app.go")))
	kept := below.wait(below.submit(RoleImplementer, "circling"))
	assertStatus(t, kept, StatusCompleted)

	on := newRig(t, func(_ *rig, o *Options) { o.LoopCancel = true })
	on.plan(RoleImplementer, circling)
	stopped := on.wait(on.submit(RoleImplementer, "circling"))
	assertStatus(t, stopped, StatusFailed)
	if !strings.HasPrefix(stopped.Reason, reasonLooping) || !strings.Contains(stopped.Reason, "src/app.go") {
		t.Errorf("Reason = %q, want the looping reason naming the file", stopped.Reason)
	}
	if s := signalOf(stopped.LoopSignals, LoopRepeatRead, "src/app.go"); s == nil || s.Count != loopReadThreshold*loopCancelFactor {
		t.Errorf("LoopSignals = %+v, want the read signal stopped at %d", stopped.LoopSignals, loopReadThreshold*loopCancelFactor)
	}
}

// A working round's repeat read is only a signal at its first threshold;
// the cancellation reason waits for twice it.
func TestLoopTrackerWaitsForTwiceTheThresholdInAWorkingRound(t *testing.T) {
	tr := newLoopTracker(false, false, "/ws")
	for i := 1; i <= loopReadThreshold*loopCancelFactor; i++ {
		_, over := tr.observe(endedCall(fmt.Sprintf("c%d", i), "read", "/ws/a.go"))
		if i < loopReadThreshold*loopCancelFactor && over != "" {
			t.Fatalf("over after %d reads = %q, want none before twice the threshold", i, over)
		}
		if i == loopReadThreshold*loopCancelFactor && over == "" {
			t.Fatal("over is empty at twice the threshold")
		}
	}
}

// A call is counted once, when it ends, with what its updates said.
func TestLoopTrackerCountsACallOnceWhenItEnds(t *testing.T) {
	tr := newLoopTracker(false, false, "/ws")
	for i := 0; i < loopReadThreshold; i++ {
		id := fmt.Sprintf("c%d", i)
		tr.observe(protocol.ToolCall{ID: id, Kind: "read", Status: "pending", Input: map[string]any{"file_path": "/ws/a.go"}})
		tr.observe(protocol.ToolCall{ID: id, Status: "in_progress"})
		if i < loopReadThreshold-1 {
			if fresh, _ := tr.observe(protocol.ToolCall{ID: id, Status: "completed"}); fresh != nil {
				t.Fatalf("signal after %d reads", i+1)
			}
			continue
		}
		fresh, over := tr.observe(protocol.ToolCall{ID: id, Status: "completed"})
		if fresh == nil || fresh.Target != "a.go" || fresh.Count != loopReadThreshold || over != "" {
			t.Errorf("at the threshold: fresh %+v, over %q", fresh, over)
		}
	}
}

func endedCall(id, kind, path string) protocol.ToolCall {
	return protocol.ToolCall{ID: id, Kind: kind, Status: "completed", Input: map[string]any{"file_path": path}}
}
