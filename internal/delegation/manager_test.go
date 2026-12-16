package delegation

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/session"
)

// How rounds are run: one at a time and in order, each within its limit, and
// what becomes of a round that stalls, dies, is stopped, cancelled, left
// behind by a restart or asked about while it runs.

// mtSubmit queues a request and fails the test when the bridge refuses it.
func mtSubmit(t *testing.T, m *Manager, req Request) *Ticket {
	t.Helper()
	tk, err := m.Submit(req)
	if err != nil {
		t.Fatalf("Submit(%s %q): %v", req.Role, req.RequestID, err)
	}
	return tk
}

// mtCopyTree copies a directory tree as it lies: what a crash leaves on disk.
func mtCopyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
	if err != nil {
		t.Fatalf("copying %s to %s: %v", src, dst, err)
	}
}

// mtTaskProcess is the engine process that was sent the n-th task of a role,
// the probe left out.
func mtTaskProcess(t *testing.T, r *rig, role string, n int) *fakeProcess {
	t.Helper()
	seen := 0
	for _, p := range r.logs(role) {
		for _, ev := range p.events {
			if ev.Ev == "prompt" && ev.Text != probePrompt {
				seen++
				if seen == n {
					return p
				}
			}
		}
	}
	t.Fatalf("%s was sent %d tasks, not %d", role, seen, n)
	return nil
}

// mtEventText is the text of the first event of a kind a process logged.
func mtEventText(events []fakeEvent, ev string) string {
	if found := find(events, ev); found != nil {
		return found.Text
	}
	return ""
}

// mtBodies is what lines say: without the clocks that open them and without
// the lines a round repeats when nothing comes.
func mtBodies(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if !strings.Contains(line, "仍在进行") {
			out = append(out, utBody(line))
		}
	}
	return out
}

// mtReadLines takes the lines of a stream of events until it closes.
func mtReadLines(ch <-chan Event) <-chan []string {
	out := make(chan []string, 1)
	go func() {
		var lines []string
		for ev := range ch {
			if ev.Line != "" {
				lines = append(lines, ev.Line)
			}
		}
		out <- lines
	}()
	return out
}

// mtDrain is what mtReadLines read, or the end of the test.
func mtDrain(t *testing.T, ch <-chan []string, what string) []string {
	t.Helper()
	select {
	case lines := <-ch:
		return lines
	case <-time.After(testTimeout):
		t.Fatalf("%s never saw the stream close", what)
		return nil
	}
}

// Rounds run one at a time: a round that comes later waits, without a session
// and without its clock running, and takes its turn in the order it came.
func TestRoundsRunOneAtATimeInOrder(t *testing.T) {
	r := newRig(t)
	r.plan(RoleReviewer, plans(
		script("甲批", "sleep 800", "text 甲批看完了"),
		script("乙批", "text 乙批看完了"),
		script("丙批", "text 丙批看完了"),
		script("丁批", "text 丁批看完了")))
	messages := []string{"看甲批", "看乙批", "看丙批", "看丁批"}

	var tickets []*Ticket
	for _, message := range messages {
		tickets = append(tickets, mtSubmit(t, r.m, r.request(RoleReviewer, message)))
	}

	// While the first runs, the others wait: no session, no clock.
	r.waitPrompt(RoleReviewer, 1)
	if got := r.m.Running(r.id); got != 1 {
		t.Fatalf("the running round is %d, want 1", got)
	}
	snap, err := r.m.Snapshot(r.id)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if cur := snap.Current; cur == nil || cur.Run != 1 || cur.Role != RoleReviewer || cur.Status != StatusRunning {
		t.Errorf("current = %+v, want round 1 of the reviewer running", cur)
	}
	if len(snap.Rounds) != len(messages) {
		t.Fatalf("the history has %d rows, want %d", len(snap.Rounds), len(messages))
	}
	for n := 2; n <= len(messages); n++ {
		run := r.run(n)
		if run.Status != StatusQueued || run.StartedAt != nil || run.Reason != "" {
			t.Errorf("round %d = %s, started %v, reason %q; want waiting, never started", n, run.Status, run.StartedAt, run.Reason)
		}
		if row := snap.Rounds[n-1]; row.Status != StatusQueued || row.ElapsedMs != 0 {
			t.Errorf("row %d = %+v, want waiting with no time counted", n, row)
		}
	}
	// One session is open, that of the running round: the probe's was closed
	// before the task began, and a waiting round has none.
	if got := r.count(RoleReviewer); got != 2 || len(localSessions(r)) != 1 {
		t.Errorf("%d processes of the reviewer started and %d sessions are open; want the probe, the task and one session",
			got, len(localSessions(r)))
	}

	for i, tk := range tickets {
		res := r.wait(tk)
		assertStatus(t, res, StatusCompleted)
		if res.Run != i+1 || res.FinalMessage != strings.TrimPrefix(messages[i], "看")+"看完了" {
			t.Errorf("round %d came back as round %d with the answer %q", i+1, res.Run, res.FinalMessage)
		}
	}
	// Each turn ended before the next began, in the order the rounds came.
	spans := r.turns(RoleReviewer, false)
	if len(spans) != len(messages) {
		t.Fatalf("%d turns ran, want %d", len(spans), len(messages))
	}
	for i, span := range spans {
		if span.prompt != "评审："+asked(RoleReviewer, messages[i]) {
			t.Errorf("turn %d was asked %q", i+1, span.prompt)
		}
		if span.end == 0 || (i > 0 && spans[i-1].end > span.start) {
			t.Errorf("turn %d runs from %d to %d, after a turn that ended at %d", i+1, span.start, span.end, spans[max(i-1, 0)].end)
		}
	}
	for n := 1; n < len(messages); n++ {
		earlier, later := r.run(n), r.run(n+1)
		if later.StartedAt == nil || earlier.EndedAt == nil || later.StartedAt.Before(*earlier.EndedAt) {
			t.Errorf("round %d started at %v, before round %d ended at %v", n+1, later.StartedAt, n, earlier.EndedAt)
		}
	}
	if got := r.count(RoleReviewer); got != len(messages)+1 {
		t.Errorf("%d processes of the reviewer started, want the probe and one per round", got)
	}
}

// A stale delegation record must not make a later round reuse a number: the
// run records are the durable evidence of the numbers already handed out.
func TestSubmitNumbersFromRunRecordsWhenMaxRunIsStale(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, plans(
		script("一", "sleep 800", "text 一完了"),
		script("二", "text 二完了"),
		script("三", "text 三完了")))
	first := r.submit(RoleImplementer, "干一")
	r.waitPrompt(RoleImplementer, 1)
	second := r.submit(RoleImplementer, "干二")
	if first.Number() != 1 || second.Number() != 2 {
		t.Fatalf("first rounds = %d, %d; want 1, 2", first.Number(), second.Number())
	}

	d, err := r.store.Load(r.id)
	if err != nil {
		t.Fatal(err)
	}
	d.MaxRun = 1
	if err := r.store.Save(d); err != nil {
		t.Fatal(err)
	}
	third := r.submit(RoleImplementer, "干三")
	if third.Number() != 3 {
		t.Fatalf("round after a stale MaxRun = %d, want 3", third.Number())
	}
}

// Eight rounds of a delegation may wait behind the one that runs; a ninth has
// no place until a place frees up. Another delegation has a queue of its own
// (ADR 0012).
func TestQueueHoldsEightRounds(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, script("占着", "sleep 1500", "text 占完了"))
	other := r.delegation("two")

	tickets := []*Ticket{r.submit(RoleImplementer, "干占着")}
	r.waitPrompt(RoleImplementer, 1)
	for n := 2; n <= QueueLimit+1; n++ {
		tk, err := r.m.Submit(r.request(RoleImplementer, "干占着"))
		if err != nil {
			t.Fatalf("Submit of round %d: %v", n, err)
		}
		if tk.Number() != n {
			t.Fatalf("the round submitted %d is number %d", n, tk.Number())
		}
		tickets = append(tickets, tk)
	}

	// The next request is refused whoever asks, and leaves nothing behind.
	if _, err := r.m.Submit(r.request(RoleImplementer, "干占着")); !errors.Is(err, ErrQueueFull) {
		t.Errorf("the tenth round got %v, want ErrQueueFull", err)
	}
	elsewhere, err := r.m.Submit(r.request(RoleReviewer, "别处的", to(other)))
	if err != nil {
		t.Fatalf("a round of another delegation got %v, want a place in its own queue", err)
	}
	r.m.Cancel(other)
	r.wait(elsewhere)
	d, err := r.store.Load(r.id)
	if err != nil || d.MaxRun != QueueLimit+1 {
		t.Errorf("the delegation counts %d rounds (%v), want %d: a refused one is not numbered", d.MaxRun, err, QueueLimit+1)
	}
	if runs, err := r.store.Runs(r.id); err != nil || len(runs) != QueueLimit+1 {
		t.Errorf("%d rounds are on record (%v), want %d", len(runs), err, QueueLimit+1)
	}

	// A place that frees up goes to the next one.
	r.wait(tickets[0])
	r.waitFor("round 2 to start", func() bool { return r.m.Running(r.id) == 2 })
	tenth, err := r.m.Submit(r.request(RoleImplementer, "干占着"))
	if err != nil || tenth.Number() != QueueLimit+2 {
		t.Fatalf("the next round got %v and number %d, want a place as round %d", err, tenth.Number(), QueueLimit+2)
	}
	tickets = append(tickets, tenth)

	got := r.m.Cancel(r.id)
	if want := []int{2, 3, 4, 5, 6, 7, 8, 9, 10}; !reflect.DeepEqual(got, want) {
		t.Errorf("Cancel returned %v, want the rounds it stopped from the lowest: %v", got, want)
	}
	for _, tk := range tickets[1:] {
		assertStatus(t, r.wait(tk), StatusCancelled)
	}
}

// With room for one round on the machine (ADR 0012), rounds of two
// delegations take turns in the order they came.
func TestMachineCapOfOneTakesTurns(t *testing.T) {
	r := newRig(t, func(_ *rig, o *Options) { o.MaxConcurrentRounds = 1 })
	r.plan(RoleImplementer, script("甲活", "sleep 1500", "text 甲活做完了"))
	r.plan(RoleReviewer, script("乙活", "sleep 1500", "text 乙活看完了"))
	other := r.delegation("two")

	here := mtSubmit(t, r.m, r.request(RoleImplementer, "干甲活"))
	there := mtSubmit(t, r.m, r.request(RoleReviewer, "看乙活", to(other)))
	hereAgain := mtSubmit(t, r.m, r.request(RoleImplementer, "再干甲活"))
	thereAgain := mtSubmit(t, r.m, r.request(RoleReviewer, "再看乙活", to(other)))
	for _, tk := range []*Ticket{here, there, hereAgain, thereAgain} {
		assertStatus(t, r.wait(tk), StatusCompleted)
	}

	order := []Run{r.runOf(r.id, 1), r.runOf(other, 1), r.runOf(r.id, 2), r.runOf(other, 2)}
	for i := 1; i < len(order); i++ {
		earlier, later := order[i-1], order[i]
		if later.StartedAt == nil || earlier.EndedAt == nil || later.StartedAt.Before(*earlier.EndedAt) {
			t.Errorf("%s round %d began at %v, before %s round %d ended at %v",
				later.Role, later.Number, later.StartedAt, earlier.Role, earlier.Number, earlier.EndedAt)
		}
	}
	// No turn of one delegation overlapped a turn of the other, the probes
	// included.
	coding, looking := r.turns(RoleImplementer, true), r.turns(RoleReviewer, true)
	if len(coding) != 3 || len(looking) != 3 {
		t.Fatalf("%d implementer turns and %d reviewer turns ran, want the probe and two tasks each", len(coding), len(looking))
	}
	for _, coded := range coding {
		for _, looked := range looking {
			if coded.end == 0 || looked.end == 0 || coded.start < looked.end && looked.start < coded.end {
				t.Errorf("an implementer turn (%d–%d) overlaps a reviewer turn (%d–%d)", coded.start, coded.end, looked.start, looked.end)
			}
		}
	}
}

// A round that reaches its limit is stopped, marked as timed out, and what it
// changed stays in the workspace.
func TestRoundStopsAtItsTimeLimit(t *testing.T) {
	r := newRig(t)
	r.setTimeout(20) // twenty minutes that last four seconds
	limit := 20 * 200 * time.Millisecond
	r.plan(RoleImplementer, script("到点", "edit here/one.txt x", "text 做了一半", "sleep 60000"))

	res := r.wait(r.submit(RoleImplementer, "干到点"))

	if res.Status != StatusTimedOut {
		t.Fatalf("status = %s (%s), want %s", res.Status, res.Reason, StatusTimedOut)
	}
	if res.Reason != timeoutReason(limit) {
		t.Errorf("reason = %q", res.Reason)
	}
	if res.FinalMessage != "做了一半" || res.FinalMessageTruncated {
		t.Errorf("finalMessage = %q: what the model said before the limit is kept", res.FinalMessage)
	}
	// What was changed is kept — in the workspace and in the result.
	kept := fileExists(filepath.Join(r.tree.Path, "here/one.txt"))
	if !kept || !sameList(res.FilesChanged, "here/one.txt") || res.FilesChangedCount != 1 {
		t.Errorf("the change was not kept: on disk %v, filesChanged %q (count %d)", kept, res.FilesChanged, res.FilesChangedCount)
	}
	// The session was asked to end its turn, and told why.
	task := mtTaskProcess(t, r, RoleImplementer, 1)
	if got := mtEventText(task.events, "cancel"); got != "round time limit" {
		t.Errorf("the engine was told %q, want the time limit", got)
	}
	run := r.run(1)
	if run.Status != StatusTimedOut || !run.Finished || run.LimitMs != limit.Milliseconds() || run.Reason != res.Reason {
		t.Errorf("record = %s, finished %v, limit %d, reason %q", run.Status, run.Finished, run.LimitMs, run.Reason)
	}
	if run.ElapsedMs < limit.Milliseconds() || run.ElapsedMs >= 2*limit.Milliseconds() {
		t.Errorf("the round is counted as %d ms, want from its limit of %d ms", run.ElapsedMs, limit.Milliseconds())
	}
	bodies := rrBodies(r.lines(1))
	if len(bodies) < 2 || bodies[0] != HeadLine(r.id, 1, RoleImplementer, "glm-x", limit) ||
		!strings.HasPrefix(bodies[len(bodies)-1], "第 1 轮结束：超时，用时 ") {
		t.Errorf("the lines do not open with the limit and close as timed out:\n%s", strings.Join(bodies, "\n"))
	}
}

// The limit counts from the moment a round really begins, not from the moment
// it was asked for.
func TestTimeQueuedDoesNotCount(t *testing.T) {
	r := newRig(t)
	r.setTimeout(20)
	limit := 20 * 200 * time.Millisecond
	r.plan(RoleImplementer, plans(
		script("先来的", "sleep 2500", "text 先来的做完了"),
		script("后到的", "sleep 2000", "text 后到的做完了")))

	first := r.submit(RoleImplementer, "干先来的")
	askedFor := time.Now()
	late := r.submit(RoleImplementer, "干后到的")

	assertStatus(t, r.wait(first), StatusCompleted)
	res := r.wait(late)
	assertStatus(t, res, StatusCompleted)

	// The later round ran its whole two seconds: had the time it spent waiting
	// counted, it would have been cut a second and a half in.
	one, two := r.run(1), r.run(2)
	if two.StartedAt == nil || two.EndedAt == nil || one.EndedAt == nil {
		t.Fatal("the rounds have no start or end on record")
	}
	if waited := two.StartedAt.Sub(askedFor); waited < 1500*time.Millisecond {
		t.Errorf("round 2 began %v after it was asked for; want it to wait for round 1", waited)
	}
	if two.StartedAt.Before(*one.EndedAt) {
		t.Errorf("round 2 began at %v, before round 1 ended at %v", two.StartedAt, one.EndedAt)
	}
	if !two.EndedAt.After(askedFor.Add(limit)) {
		t.Errorf("round 2 ended %v after it was asked for, inside its limit of %v: the waiting counted",
			two.EndedAt.Sub(askedFor), limit)
	}
	if two.LimitMs != limit.Milliseconds() || two.ElapsedMs < 2000 || two.ElapsedMs >= limit.Milliseconds() || two.Reason != "" {
		t.Errorf("round 2: limit %d ms, elapsed %d ms, reason %q; want %d ms counted from its real start",
			two.LimitMs, two.ElapsedMs, two.Reason, limit.Milliseconds())
	}
	if res.FinalMessage != "后到的做完了" || res.ElapsedMs < 2000 {
		t.Errorf("result: answer %q, elapsed %d ms", res.FinalMessage, res.ElapsedMs)
	}
	if bodies := rrBodies(r.lines(2)); len(bodies) == 0 || bodies[0] != HeadLine(r.id, 2, RoleImplementer, "glm-x", limit) {
		t.Errorf("round 2 does not open with its own limit:\n%s", strings.Join(bodies, "\n"))
	}
}

// A round whose engine says nothing for too long is marked as stalled, its
// session is dropped, and the next round gets a session of its own.
func TestRoundStallsWhenNothingHappens(t *testing.T) {
	r := newRig(t)
	r.setIdle(800 * time.Millisecond)
	r.plan(RoleImplementer, plans(
		script("卡住", "stall"),
		script("再来", "text 再来一次做完了")))

	res := r.wait(r.submit(RoleImplementer, "干卡住"))

	if res.Status != StatusStalled {
		t.Fatalf("status = %s (%s), want %s", res.Status, res.Reason, StatusStalled)
	}
	if !strings.Contains(res.Reason, "卡死") || !strings.Contains(res.Reason, "这个会话不再使用") {
		t.Errorf("reason = %q, want the stall and that the session is dropped", res.Reason)
	}
	// It is the engine's watchdog that said so, not the round's own judgement.
	if !strings.Contains(res.Reason, "引擎原话") || strings.Contains(res.Reason, "引擎自己没有报卡死") {
		t.Errorf("reason = %q, want the engine's own report quoted", res.Reason)
	}
	run := r.run(1)
	if run.Status != StatusStalled || !run.Finished || run.Reason != res.Reason {
		t.Errorf("record = %s, finished %v, reason %q", run.Status, run.Finished, run.Reason)
	}
	// The stalled session is closed, not kept for what comes next.
	r.waitFor("the stalled session to be closed", func() bool { return len(localSessions(r)) == 0 })

	next := r.wait(r.submit(RoleImplementer, "干再来"))

	assertStatus(t, next, StatusCompleted)
	if next.Run != 2 || next.Session != "fresh" || next.FinalMessage != "再来一次做完了" {
		t.Errorf("the next round = %d, session %q, answer %q; want a round of its own with a fresh session", next.Run, next.Session, next.FinalMessage)
	}
}

// The round keeps its own eye on a turn that stopped, behind the engine's.
// The engine's watchdog is the one that reports a stall; when it does not —
// it is missing, or it lost track of the turn — the round waits past the
// longest idle budget that watchdog gives a turn and ends itself. A round
// with no time limit must not be able to hang forever.
func TestRoundStallsByItselfWhenTheEngineDoesNotReportIt(t *testing.T) {
	r := newRig(t)
	// The engine's watchdog is told to wait an hour: what ends the round is
	// the round's own judgement.
	r.setIdle(time.Hour)
	swap(r, &stallAfter, func() time.Duration { return 700 * time.Millisecond })
	r.plan(RoleImplementer, plans(
		script("卡住", "stall"),
		script("再来", "text 再来一次做完了")))

	res := r.wait(r.submit(RoleImplementer, "干卡住"))

	if res.Status != StatusStalled {
		t.Fatalf("status = %s (%s), want %s", res.Status, res.Reason, StatusStalled)
	}
	if !strings.Contains(res.Reason, "卡死") || !strings.Contains(res.Reason, "这个会话不再使用") ||
		!strings.Contains(res.Reason, "引擎自己没有报卡死") || strings.Contains(res.Reason, "引擎原话") {
		t.Errorf("reason = %q, want the stall judged by the round, said in its own words", res.Reason)
	}
	run := r.run(1)
	if run.Status != StatusStalled || !run.Finished || run.Reason != res.Reason {
		t.Errorf("record = %s, finished %v, reason %q", run.Status, run.Finished, run.Reason)
	}
	r.waitFor("the stalled session to be closed", func() bool { return len(localSessions(r)) == 0 })

	next := r.wait(r.submit(RoleImplementer, "干再来"))

	assertStatus(t, next, StatusCompleted)
	if next.Run != 2 || next.Session != "fresh" || next.FinalMessage != "再来一次做完了" {
		t.Errorf("the next round = %d, session %q, answer %q; want a round of its own with a fresh session", next.Run, next.Session, next.FinalMessage)
	}
}

// The round judges by what the engine heard on the wire, not by what it was
// shown itself. An agent that goes on sending updates of a kind the round
// does not know is alive, and its turn runs to the end; the same while with
// nothing on the wire is a stall.
func TestRoundJudgesAStallByWhatTheEngineHeard(t *testing.T) {
	r := newRig(t)
	r.setIdle(time.Hour)
	swap(r, &stallAfter, func() time.Duration { return 1500 * time.Millisecond })
	// Quiet for the round for 2.4 s: twelve frames it never sees, 200 ms apart.
	r.plan(RoleImplementer, plans(
		script("安静", "quiet 200 12", "text 安静着做完了"),
		script("无声", "sleep 3000", "text 不该到这里")))

	quiet := r.wait(r.submit(RoleImplementer, "干安静"))

	assertStatus(t, quiet, StatusCompleted)
	if quiet.FinalMessage != "安静着做完了" {
		t.Errorf("answer = %q, want the round to have run to the end of the turn", quiet.FinalMessage)
	}

	silent := r.wait(r.submit(RoleImplementer, "干无声"))

	assertStatus(t, silent, StatusStalled)
	if !strings.Contains(silent.Reason, "引擎自己没有报卡死") {
		t.Errorf("reason = %q, want the stall judged by the round", silent.Reason)
	}
}

// A round whose engine process dies ends as failed with the reason, and what
// it changed stays.
func TestRoundFailsWhenTheProcessDies(t *testing.T) {
	check := func(t *testing.T, r *rig, res Result) {
		t.Helper()
		assertStatus(t, res, StatusFailed)
		if res.Reason == "" {
			t.Fatal("the result carries no reason")
		}
		run := r.run(res.Run)
		if run.Status != StatusFailed || !run.Finished || run.Reason != res.Reason {
			t.Errorf("record = %s, finished %v, reason %q; want failed with the result's reason %q",
				run.Status, run.Finished, run.Reason, res.Reason)
		}
		bodies := rrBodies(r.lines(res.Run))
		if len(bodies) == 0 || !strings.HasPrefix(bodies[len(bodies)-1], "第 1 轮结束：失败，用时 ") {
			t.Errorf("the lines do not close as failed:\n%s", strings.Join(bodies, "\n"))
		}
		// What the round changed before the process died is kept.
		kept := fileExists(filepath.Join(r.tree.Path, "here/one.txt"))
		if !kept || !sameList(res.FilesChanged, "here/one.txt") || res.FilesChangedCount != 1 {
			t.Errorf("the change was not kept: on disk %v, filesChanged %q (count %d)", kept, res.FilesChanged, res.FilesChangedCount)
		}
	}

	t.Run("in the middle of the task", func(t *testing.T) {
		r := newRig(t)
		r.plan(RoleImplementer, script("干到一半死", "edit here/one.txt x", "stderr engine exploded: disk full", "sleep 800", "exit 7"))

		res := r.wait(r.submit(RoleImplementer, "干到一半死"))

		check(t, r, res)
		for _, part := range []string{"退出码 7", "引擎标准错误的最后几行", "engine exploded: disk full"} {
			if !strings.Contains(res.Reason, part) {
				t.Errorf("reason %q does not say %q", res.Reason, part)
			}
		}
		// The queue goes on: the next round takes a session of its own.
		next := r.wait(r.submit(RoleImplementer, "干再来"))
		assertStatus(t, next, StatusCompleted)
		if next.Run != 2 || next.Session != "fresh" || next.FinalMessage != fakeDefaultAnswer {
			t.Errorf("the next round = %d, session %q, answer %q; want a round of its own on a fresh session",
				next.Run, next.Session, next.FinalMessage)
		}
	})

	// A process that ends cleanly is not an answer: the round is over when the
	// turn ends with a stop reason, never because the process went away.
	t.Run("quietly, before the answer", func(t *testing.T) {
		r := newRig(t)
		r.plan(RoleImplementer, script("干到一半悄悄退出", "edit here/one.txt x", "sleep 300", "exit 0"))

		res := r.wait(r.submit(RoleImplementer, "干到一半悄悄退出"))

		check(t, r, res)
		if !strings.Contains(res.Reason, "退出码 0") || strings.Contains(res.Reason, "引擎标准错误") {
			t.Errorf("reason %q, want the exit code and no standard error quoted", res.Reason)
		}
	})
}

// A bridge that stops ends every open round as interrupted — the running one
// and those waiting — and takes nothing more.
func TestBridgeStopInterruptsEveryOpenRound(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, plans(
		script("长跑", "sleep 60000"),
		script("没轮到", "text 没轮到")))

	running := r.submit(RoleImplementer, "干长跑")
	r.waitPrompt(RoleImplementer, 1)
	queued := r.submit(RoleImplementer, "干没轮到")

	r.m.Stop()

	first, second := r.wait(running), r.wait(queued)
	for _, res := range []Result{first, second} {
		assertStatus(t, res, StatusInterrupted)
	}
	if first.Reason != reasonInterrupted {
		t.Errorf("the running round: reason %q, want %q", first.Reason, reasonInterrupted)
	}
	if second.Reason != reasonNeverRan {
		t.Errorf("the waiting round: reason %q, want %q", second.Reason, reasonNeverRan)
	}
	for n := 1; n <= 2; n++ {
		run := r.run(n)
		if run.Status != StatusInterrupted || !run.Finished || run.EndedAt == nil {
			t.Errorf("record %d = %s, finished %v, ended %v; want interrupted and closed", n, run.Status, run.Finished, run.EndedAt)
		}
	}
	// The round that was waiting never reached the model, and its lines say
	// what became of it.
	if prompts := r.prompts(RoleImplementer); len(prompts) != 1 {
		t.Errorf("the implementer was asked %q, want the one task that had begun", prompts)
	}
	want := []string{HeadLine(r.id, 2, RoleImplementer, unknownModel, 0), ReasonLine(reasonNeverRan), FootLine(2, StatusInterrupted, 0)}
	if got := rrBodies(r.lines(2)); !reflect.DeepEqual(got, want) {
		t.Errorf("lines of the waiting round = %q, want %q", got, want)
	}
	// No session is left open, and nothing more is taken.
	r.waitFor("every session to be closed", func() bool { return len(localSessions(r)) == 0 })
	if _, err := r.m.Submit(r.request(RoleImplementer, "干再来")); !errors.Is(err, ErrStopped) {
		t.Errorf("Submit after Stop got %v, want ErrStopped", err)
	}
	if err := r.m.Start(); !errors.Is(err, ErrStopped) {
		t.Errorf("Start after Stop got %v, want ErrStopped", err)
	}
	r.m.Stop() // a second stop is harmless
}

// A bridge that goes away leaves no round open: the next start marks what it
// finds waiting or running as interrupted, nothing runs again on its own, and
// the same requestId gets that round's outcome rather than a second run.
func TestRestartMarksOpenRoundsInterruptedAndNeverReruns(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, plans(
		script("做过的", "edit here/one.txt x", "text 做过的做完了"),
		script("没做完", "sleep 60000"),
		script("没轮到", "text 没轮到"),
		script("重启之后", "text 重启之后做完了")))

	done := r.wait(r.submit(RoleImplementer, "干做过的", asRequest("mt-one")))
	assertStatus(t, done, StatusCompleted)
	r.submit(RoleImplementer, "干没做完", asRequest("mt-two"))
	r.waitPrompt(RoleImplementer, 2)
	r.submit(RoleImplementer, "干没轮到", asRequest("mt-three"))

	// The bridge goes away without a word: what lies on disk is all there is.
	crashed := t.TempDir()
	mtCopyTree(t, r.store.Root(), filepath.Join(crashed, "delegations"))
	r.m.Stop()

	// The bridge comes back over those records, with sessions of its own.
	store := NewStore(crashed)
	sessions := session.NewManager()
	again, err := NewManager(Options{
		Store:      store,
		Sessions:   sessions,
		Engines:    registryOf(r.eng),
		PullConfig: r.pull,
		ProcessEnv: r.processEnv(),
		Decide:     r.decider,
		Hooks:      r.hooks,
	})
	if err != nil {
		t.Fatalf("NewManager after the restart: %v", err)
	}
	sessions.SetOutputCallback(again.HandleSessionMessage)
	t.Cleanup(func() {
		again.Stop()
		sessions.StopAll()
	})
	if err := again.Start(); err != nil {
		t.Fatalf("Start after the restart: %v", err)
	}

	record := func(n int) Run {
		t.Helper()
		run, err := store.LoadRun(r.id, n)
		if err != nil {
			t.Fatalf("record %d after the restart: %v", n, err)
		}
		return run
	}
	if run := record(1); run.Status != StatusCompleted {
		t.Errorf("round 1 = %s after the restart, want the finished round left alone", run.Status)
	}
	for n := 2; n <= 3; n++ {
		run := record(n)
		if run.Status != StatusInterrupted || !run.Finished || run.EndedAt == nil || run.Reason != reasonInterrupted {
			t.Errorf("round %d = %s, finished %v, ended %v, reason %q; want interrupted, closed, %q",
				n, run.Status, run.Finished, run.EndedAt, run.Reason, reasonInterrupted)
		}
	}
	// The same requestId does not run the round again: it answers at once with
	// what became of it.
	retried := mtSubmit(t, again, r.request(RoleImplementer, "干没轮到", asRequest("mt-three")))
	select {
	case <-retried.Done():
	default:
		t.Fatal("the requestId of an interrupted round queued the round again")
	}
	if got := retried.Result(); got.Run != 3 || got.Status != StatusInterrupted || got.Reason != reasonInterrupted {
		t.Errorf("the retry got round %d, %s (%s)", got.Run, got.Status, got.Reason)
	}
	// A new round is the next one: the interrupted ones do not run on their
	// own, and what the finished round changed is still there.
	fresh := r.wait(mtSubmit(t, again, r.request(RoleImplementer, "干重启之后")))
	assertStatus(t, fresh, StatusCompleted)
	if fresh.Run != 4 || fresh.Session != "fresh" || fresh.FinalMessage != "重启之后做完了" {
		t.Errorf("the round after the restart = %d, session %q, answer %q; want the next round with a session of its own",
			fresh.Run, fresh.Session, fresh.FinalMessage)
	}
	want := []string{"任务：" + asked(RoleImplementer, "干做过的"), "任务：" + asked(RoleImplementer, "干没做完"), "任务：" + asked(RoleImplementer, "干重启之后")}
	if got := r.prompts(RoleImplementer); !reflect.DeepEqual(got, want) {
		t.Errorf("the implementer was asked %q, want %q: nothing runs twice", got, want)
	}
	snap, err := again.Snapshot(r.id)
	if err != nil {
		t.Fatalf("Snapshot after the restart: %v", err)
	}
	kept := fileExists(filepath.Join(r.tree.Path, "here/one.txt"))
	if !kept || !sameList(snap.FilesChanged, "here/one.txt") || len(snap.Rounds) != 4 {
		t.Errorf("the change was not kept or the history is not whole: on disk %v, filesChanged %q, %d rows",
			kept, snap.FilesChanged, len(snap.Rounds))
	}
}

// A caller that goes away before its round ends cancels it — unless it said
// the round may keep running. A round that already ended is left alone.
func TestCallerReleaseCancelsUnlessAskedToKeepRunning(t *testing.T) {
	t.Run("a running round is cancelled", func(t *testing.T) {
		r := newRig(t)
		r.plan(RoleImplementer, script("做一半", "edit here/one.txt x", "sleep 60000"))
		tk := r.submit(RoleImplementer, "干做一半")
		r.waitPrompt(RoleImplementer, 1)
		path := filepath.Join(r.tree.Path, "here/one.txt")
		r.waitFor("the first change of the round", func() bool { return fileExists(path) })

		tk.Release(false, LeaveCause{})

		res := r.wait(tk)
		assertStatus(t, res, StatusCancelled)
		if res.Reason != reasonCallerLeft {
			t.Errorf("reason = %q, want %q", res.Reason, reasonCallerLeft)
		}
		// The session was asked to stop, and what the round changed is kept.
		task := mtTaskProcess(t, r, RoleImplementer, 1)
		if got := mtEventText(task.events, "cancel"); got != reasonCallerLeft {
			t.Errorf("the engine was told %q, want %q", got, reasonCallerLeft)
		}
		if !fileExists(path) || !sameList(res.FilesChanged, "here/one.txt") {
			t.Errorf("the change was not kept: on disk %v, filesChanged %q", fileExists(path), res.FilesChanged)
		}
		run := r.run(1)
		if run.Status != StatusCancelled || !run.Finished || run.Reason != reasonCallerLeft {
			t.Errorf("record = %s, finished %v, reason %q", run.Status, run.Finished, run.Reason)
		}
	})

	t.Run("a round asked to keep running finishes", func(t *testing.T) {
		r := newRig(t)
		r.plan(RoleImplementer, script("留着跑", "edit here/one.txt x", "sleep 800", "text 留着跑完了"))
		tk := r.submit(RoleImplementer, "干留着跑", keepRunning, asRequest("mt-kept"))

		tk.Release(true, LeaveCause{})

		res := r.wait(tk)
		assertStatus(t, res, StatusCompleted)
		if res.FinalMessage != "留着跑完了" {
			t.Errorf("answer = %q", res.FinalMessage)
		}
		// The result is there for whoever asks for it later.
		snap, err := r.m.Snapshot(r.id)
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		if snap.Current != nil || len(snap.Rounds) != 1 || snap.Rounds[0].Status != StatusCompleted ||
			snap.LastAssistantText != "留着跑完了" {
			t.Errorf("snapshot = %s", toJSON(t, snap))
		}
		if full, err := r.store.ReadFinal(r.id, 1); err != nil || full != "留着跑完了" {
			t.Errorf("full answer on record = %q (%v)", full, err)
		}
		again := mtSubmit(t, r.m, r.request(RoleImplementer, "干留着跑", asRequest("mt-kept")))
		if !again.Finished() {
			t.Fatal("the requestId of a finished round queued a round")
		}
		if got := again.Result(); !reflect.DeepEqual(got, res) {
			t.Errorf("the same requestId got %+v, want the result it already had: %+v", got, res)
		}
	})

	t.Run("a waiting round is taken out of the queue", func(t *testing.T) {
		r := newRig(t)
		r.plan(RoleImplementer, plans(
			script("先跑", "sleep 800", "text 先跑完了"),
			script("后排", "text 后排完了")))
		first := r.submit(RoleImplementer, "干先跑")
		r.waitPrompt(RoleImplementer, 1)
		second := r.submit(RoleImplementer, "干后排")

		second.Release(false, LeaveCause{})

		if !second.Finished() {
			t.Fatal("the waiting round is not closed at once")
		}
		res := second.Result()
		assertStatus(t, res, StatusCancelled)
		if res.Reason != reasonNeverStarted {
			t.Errorf("reason = %q, want %q", res.Reason, reasonNeverStarted)
		}
		want := []string{HeadLine(r.id, 2, RoleImplementer, unknownModel, 0), ReasonLine(reasonNeverStarted), FootLine(2, StatusCancelled, 0)}
		if got := rrBodies(r.lines(2)); !reflect.DeepEqual(got, want) {
			t.Errorf("lines = %q, want %q", got, want)
		}
		// The running round is not disturbed, the waiting round never reached
		// the model, and its place is free.
		assertStatus(t, r.wait(first), StatusCompleted)
		if prompts := r.prompts(RoleImplementer); !reflect.DeepEqual(prompts, []string{"任务：" + asked(RoleImplementer, "干先跑")}) {
			t.Errorf("the implementer was asked %q", prompts)
		}
		third := r.wait(r.submit(RoleImplementer, "干后排"))
		assertStatus(t, third, StatusCompleted)
		if third.Run != 3 {
			t.Errorf("the next round is number %d, want 3", third.Run)
		}
	})

	t.Run("a round that ended is left alone", func(t *testing.T) {
		r := newRig(t)
		r.plan(RoleImplementer, script("早完了", "text 早完了"))
		tk := r.submit(RoleImplementer, "干早完了")
		res := r.wait(tk)

		tk.Release(false, LeaveCause{})
		tk.Release(true, LeaveCause{})

		if got := tk.Result(); res.Status != StatusCompleted || !reflect.DeepEqual(got, res) {
			t.Errorf("after Release the round is %s, want the finished round untouched", got.Status)
		}
		if run := r.run(1); run.Status != StatusCompleted {
			t.Errorf("record = %s", run.Status)
		}
	})
}

// A requestId runs one round: a retry while the round runs, and one after it
// ended, get that round and never a second one.
func TestSubmitWithTheSameRequestIDReturnsTheSameRound(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, script("同一个请求", "sleep 800", "text 同一个请求做完了"))
	other := r.delegation("two")

	first := mtSubmit(t, r.m, r.request(RoleImplementer, "干同一个请求", asRequest("mt-same")))
	r.waitPrompt(RoleImplementer, 1)
	// While it runs: the same round, whatever else the retry says.
	again := mtSubmit(t, r.m, r.request(RoleImplementer, "干点别的", asRequest("mt-same")))
	if again.Number() != 1 || again.Done() != first.Done() {
		t.Errorf("the retry got round %d with a life of its own, want the round that runs", again.Number())
	}
	res := r.wait(first)
	assertStatus(t, res, StatusCompleted)

	late := mtSubmit(t, r.m, r.request(RoleImplementer, "干同一个请求", asRequest("mt-same")))
	if !late.Finished() {
		t.Fatal("the retry after the round queued a round")
	}
	if got := late.Result(); !reflect.DeepEqual(got, res) {
		t.Errorf("the retry got %+v, want %+v", got, res)
	}
	// One round ran, and it is the one on record under that requestId.
	if got := r.count(RoleImplementer); got != 2 {
		t.Errorf("%d processes of the implementer started, want the probe and one task", got)
	}
	if prompts := r.prompts(RoleImplementer); !reflect.DeepEqual(prompts, []string{"任务：" + asked(RoleImplementer, "干同一个请求")}) {
		t.Errorf("the implementer was asked %q", prompts)
	}
	d, err := r.store.Load(r.id)
	if err != nil || d.MaxRun != 1 {
		t.Errorf("the delegation counts %d rounds (%v), want 1", d.MaxRun, err)
	}
	if run := r.run(1); run.RequestID != "mt-same" {
		t.Errorf("the record names requestId %q", run.RequestID)
	}

	// The same requestId on another delegation is another request.
	there := r.wait(mtSubmit(t, r.m, r.request(RoleImplementer, "干同一个请求", asRequest("mt-same"), to(other))))
	assertStatus(t, there, StatusCompleted)
	if there.DelegationID != other || there.Run != 1 {
		t.Errorf("the other delegation got round %d of %s, want its own round 1", there.Run, there.DelegationID)
	}
}

// The cancel command stops the rounds of one delegation that have not ended:
// those waiting at once, the running one by asking its session to stop. It
// names the rounds it stopped from the lowest, and touches nothing else.
func TestCancelStopsTheQueuedAndTheRunningRound(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, plans(
		script("长跑", "sleep 60000"),
		script("排队一", "text 一"),
		script("排队二", "text 二"),
		script("取消之后", "sleep 60000"),
		script("之后还能跑", "text 之后还能跑完了")))
	other := r.delegation("two")

	running := r.submit(RoleImplementer, "干长跑")
	r.waitPrompt(RoleImplementer, 1)
	one := r.submit(RoleImplementer, "干排队一")
	two := r.submit(RoleImplementer, "干排队二")

	if got, want := r.m.Cancel(r.id), []int{1, 2, 3}; !reflect.DeepEqual(got, want) {
		t.Errorf("Cancel returned %v, want the rounds it stopped from the lowest: %v", got, want)
	}

	first, second, third := r.wait(running), r.wait(one), r.wait(two)
	for i, res := range []Result{first, second, third} {
		assertStatus(t, res, StatusCancelled)
		if res.Run != i+1 {
			t.Errorf("the result is for round %d, want %d", res.Run, i+1)
		}
	}
	if first.Reason != "被 cancel 命令取消" {
		t.Errorf("the running round: reason %q", first.Reason)
	}
	for _, res := range []Result{second, third} {
		if res.Reason != "排队时被取消" {
			t.Errorf("a waiting round: reason %q", res.Reason)
		}
	}
	// The running round's session was asked to stop and told why; the waiting
	// rounds never reached the model.
	task := mtTaskProcess(t, r, RoleImplementer, 1)
	if got := mtEventText(task.events, "cancel"); got != "被 cancel 命令取消" {
		t.Errorf("the engine was told %q", got)
	}
	if prompts := r.prompts(RoleImplementer); !reflect.DeepEqual(prompts, []string{"任务：" + asked(RoleImplementer, "干长跑")}) {
		t.Errorf("the implementer was asked %q", prompts)
	}

	// A malformed id stops nothing; another delegation's rounds are not touched.
	if got := r.m.Cancel("nope"); got != nil {
		t.Errorf("Cancel(nope) returned %v, want nothing", got)
	}
	fourth := r.submit(RoleImplementer, "干取消之后")
	r.waitPrompt(RoleImplementer, 2)
	if got := r.m.Cancel(other); len(got) != 0 {
		t.Errorf("Cancel of another delegation returned %v", got)
	}
	if got := r.m.Running(r.id); got != 4 {
		t.Fatalf("the running round is %d, want 4 still running", got)
	}
	if got, want := r.m.Cancel(r.id), []int{4}; !reflect.DeepEqual(got, want) {
		t.Errorf("Cancel returned %v, want %v", got, want)
	}
	fourthRes := r.wait(fourth)
	assertStatus(t, fourthRes, StatusCancelled)
	if fourthRes.Reason != "被 cancel 命令取消" {
		t.Errorf("the running round: reason %q", fourthRes.Reason)
	}

	// The bridge still runs what comes next.
	fifth := r.wait(r.submit(RoleImplementer, "干之后还能跑"))
	assertStatus(t, fifth, StatusCompleted)
	if fifth.Run != 5 || fifth.FinalMessage != "之后还能跑完了" {
		t.Errorf("the next round = %d with answer %q", fifth.Run, fifth.FinalMessage)
	}
}

// A round can be asked about while it runs — as often as needed, without
// disturbing it — and a delegation that has no round running tells what its
// rounds became.
func TestSnapshotDescribesTheRunningRound(t *testing.T) {
	r := newRig(t)
	r.decider.deny("rm -rf", "不删文件")
	r.decider.deny("git push", "仓库策略：不许推送")
	r.setTimeout(60) // a limit long enough for everything asked below
	limit := 60 * 200 * time.Millisecond
	r.plan(RoleImplementer, plans(
		// The read after the answer closes its block, so its line goes out
		// while the round runs: a line leaves when its first line is complete.
		script("进行中", "tool edit here/one.txt", "edit here/one.txt x", "perm execute - rm -rf /",
			"text 改到一半了", "tool read here/one.txt", "sleep 60000"),
		script("实现", "edit here/two.txt x", "text 实现完了"),
		script("返工", "edit here/three.txt x", "text 返工完了")))
	r.plan(RoleReviewer, script("评审", "perm execute - git push", "text 评审完了"))
	r.plan(RoleAcceptor, script("验收", "text 对照验收标准逐条看过了", "text VERDICT: PASS"))

	snapshot := func(what string) Snapshot {
		t.Helper()
		snap, err := r.m.Snapshot(r.id)
		if err != nil {
			t.Fatalf("Snapshot %s: %v", what, err)
		}
		return snap
	}

	// No round yet: where things are, and nothing else.
	snap := snapshot("before any round")
	if snap.DelegationID != r.id || snap.Workspace != r.tree.Path || snap.Branch != r.tree.Branch ||
		snap.RecordDir != r.store.Dir(r.id) || snap.Current != nil || len(snap.Rounds) != 0 {
		t.Errorf("snapshot before any round = %s", toJSON(t, snap))
	}
	blob := toJSON(t, snap)
	if !strings.Contains(blob, `"current":null`) || !strings.Contains(blob, `"rounds":[]`) {
		t.Errorf("snapshot before any round = %s", blob)
	}
	if snap.FilesChanged == nil || snap.RecentEvents == nil || snap.CommandsDenied == nil {
		t.Errorf("an empty list comes out as null: %s", blob)
	}

	// While a round runs.
	tk := r.submit(RoleImplementer, "干进行中")
	r.waitFor("the round to be half way", func() bool {
		snap, err := r.m.Snapshot(r.id)
		return err == nil && anyLineHas(snap.RecentEvents, "读      here/one.txt")
	})
	snap = snapshot("while a round runs")
	if cur := snap.Current; cur == nil || cur.Run != 1 || cur.Role != RoleImplementer || cur.Status != StatusRunning ||
		cur.LimitMs != limit.Milliseconds() || cur.ElapsedMs < 0 || cur.ElapsedMs >= limit.Milliseconds() {
		t.Errorf("current = %+v, want round 1 of the implementer running with its limit", cur)
	}
	want := []string{
		HeadLine(r.id, 1, RoleImplementer, "glm-x", limit),
		ProbeLine(RoleImplementer, "glm-x", true),
		"改      here/one.txt",
		"被拒    rm -rf /   不删文件",
		"执行者  改到一半了",
		"读      here/one.txt",
	}
	if got := mtBodies(snap.RecentEvents); !reflect.DeepEqual(got, want) {
		t.Errorf("lines so far = %q, want %q", got, want)
	}
	if !sameDenied(snap.CommandsDenied, DeniedCommand{Command: "rm -rf /", Reason: "不删文件"}) {
		t.Errorf("commandsDenied = %+v", snap.CommandsDenied)
	}
	if snap.LastAssistantText != "改到一半了" {
		t.Errorf("lastAssistantText = %q", snap.LastAssistantText)
	}
	if !sameList(snap.FilesChanged, "here/one.txt") || snap.FilesChangedCount != 1 {
		t.Errorf("filesChanged = %q (count %d)", snap.FilesChanged, snap.FilesChangedCount)
	}
	// Asking again does not disturb the round.
	for i := 1; i <= 5; i++ {
		if again := snapshot("again"); again.Current == nil || again.Current.Run != 1 {
			t.Fatalf("after %d more questions the round no longer runs: %+v", i, again.Current)
		}
	}
	if got := r.m.Running(r.id); got != 1 {
		t.Errorf("the running round is %d, want 1", got)
	}

	// The caller goes away: nothing runs, and the round is told as it ended.
	tk.Release(false, LeaveCause{})
	assertStatus(t, r.wait(tk), StatusCancelled)
	snap = snapshot("after the round")
	if snap.Current != nil || len(snap.Rounds) != 1 {
		t.Fatalf("snapshot after the round = %s", toJSON(t, snap))
	}
	if row := snap.Rounds[0]; row.Run != 1 || row.Role != RoleImplementer || row.Status != StatusCancelled ||
		row.ElapsedMs <= 0 || row.FilesChangedCount != 1 || row.DeniedCount != 1 || row.Verdict != nil {
		t.Errorf("row = %+v", row)
	}
	if !anyLineHas(snap.RecentEvents, ReasonLine(reasonCallerLeft)) {
		t.Errorf("the last lines do not say why the round ended: %q", snap.RecentEvents)
	}
	if bodies := rrBodies(snap.RecentEvents); len(bodies) == 0 ||
		!strings.HasPrefix(bodies[len(bodies)-1], "第 1 轮结束：已取消，用时 ") {
		t.Errorf("the last lines do not close the round:\n%s", strings.Join(bodies, "\n"))
	}

	// Four rounds later — work, a review, rework and acceptance — the history
	// has a row for each round, and the acceptance row its verdict.
	kinds := []string{RoleImplementer, RoleReviewer, RoleImplementer, RoleAcceptor}
	messages := []string{"干实现", "看评审", "干返工", "干验收"}
	for i := range kinds {
		res := r.wait(r.submit(kinds[i], messages[i]))
		assertStatus(t, res, StatusCompleted)
		if res.Run != i+2 {
			t.Errorf("%s came back as round %d, want %d", kinds[i], res.Run, i+2)
		}
	}
	snap = snapshot("after four more rounds")
	blob = toJSON(t, snap)
	if snap.Current != nil || len(snap.Rounds) != 5 {
		t.Fatalf("history = %s", blob)
	}
	roles := []string{RoleImplementer, RoleImplementer, RoleReviewer, RoleImplementer, RoleAcceptor}
	for i := 0; i < 4; i++ {
		row := snap.Rounds[i]
		if row.Run != i+1 || row.Role != roles[i] || row.ElapsedMs <= 0 || row.Verdict != nil {
			t.Errorf("row %d = %+v, want %s with time counted and no verdict", i+1, row, roles[i])
		}
		if i > 0 && row.Status != StatusCompleted {
			t.Errorf("row %d = %s, want completed", i+1, row.Status)
		}
	}
	if row := snap.Rounds[2]; row.DeniedCount != 1 {
		t.Errorf("the review row = %+v, want the one command it was refused", row)
	}
	if row := snap.Rounds[4]; row.Run != 5 || row.Role != RoleAcceptor || row.Status != StatusCompleted ||
		row.ElapsedMs <= 0 || row.Verdict == nil || *row.Verdict != VerdictPass {
		t.Errorf("the acceptance row = %+v, want completed with verdict %s", row, VerdictPass)
	}
	if got := strings.Count(blob, `"verdict":"PASS"`); got != 1 {
		t.Errorf("the snapshot says PASS %d times, want once", got)
	}
	// What lies in the workspace now, with nothing running.
	if snap.FilesChangedCount != 3 || !sameList(snap.FilesChanged, "here/one.txt", "here/three.txt", "here/two.txt") {
		t.Errorf("filesChanged = %q (count %d)", snap.FilesChanged, snap.FilesChangedCount)
	}
	assertNoSecret(t, blob)

	// An id that is well formed but unknown, and one that is not an id.
	if _, err := r.m.Snapshot("dl-000000"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Snapshot of an unknown delegation got %v, want ErrNotFound", err)
	}
	if _, err := r.m.Snapshot("nope"); !errors.Is(err, ErrBadID) {
		t.Errorf("Snapshot(nope) got %v, want ErrBadID", err)
	}
}

// What a watcher sees live is what the record keeps: every line of the round,
// whenever the watching began.
func TestWatchedLinesAreTheRecordedLines(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, script("看着", "tool read src/a.ts", "sleep 900", "text 看完了"))

	tk := r.submit(RoleImplementer, "干看着")
	fromTheStart, releaseStart := tk.Watch()
	defer releaseStart()
	startLines := mtReadLines(fromTheStart)

	r.waitPrompt(RoleImplementer, 1)
	joined, releaseJoined, number, ok := r.m.Follow(r.id)
	defer releaseJoined()
	if !ok || number != 1 {
		t.Fatalf("Follow = %v for round %d, want the running round", ok, number)
	}
	joinedLines := mtReadLines(joined)

	// A watcher that leaves at once gets nothing more — however many times it
	// says so.
	brief, releaseBrief := tk.Watch()
	releaseBrief()
	releaseBrief()
	closed := false
	for !closed {
		select {
		case _, open := <-brief:
			closed = !open
		case <-time.After(testTimeout):
			t.Fatal("a watcher that left is still attached")
		}
	}

	assertStatus(t, r.wait(tk), StatusCompleted)
	recorded := r.lines(1)
	for _, watcher := range []struct {
		what string
		got  []string
	}{
		{"the watcher from the start", mtDrain(t, startLines, "the watcher from the start")},
		{"the one who joined late", mtDrain(t, joinedLines, "the one who joined late")},
	} {
		if !reflect.DeepEqual(watcher.got, recorded) {
			t.Errorf("%s saw %q, want the record's lines %q", watcher.what, watcher.got, recorded)
		}
	}
	if !anyLineHas(recorded, "仍在进行，最近：读      src/a.ts") {
		t.Errorf("the record does not repeat the last line while nothing comes: %q", recorded)
	}
	if _, _, _, ok := r.m.Follow(r.id); ok {
		t.Error("Follow works with no round running")
	}
}

// A request the bridge could not run is refused before anything is written.
func TestManagerRefusesARequestItCannotRun(t *testing.T) {
	r := newRig(t)
	sound := Request{DelegationID: r.id, Role: RoleImplementer, Message: "干活", RequestID: "mt-problem"}
	cases := []struct {
		name   string
		change func(*Request)
		want   error  // nil: any refusal
		says   string // a part of the refusal
	}{
		{"a delegation id that is not an id", func(q *Request) { q.DelegationID = "nope" }, ErrBadID, ""},
		{"the commander role", func(q *Request) { q.Role = RoleCommander }, nil, "不是可以委托的角色"},
		{"a role that does not exist", func(q *Request) { q.Role = "boss" }, nil, "不是可以委托的角色"},
		{"no requestId", func(q *Request) { q.RequestID = "" }, ErrNoRequestID, ""},
		{"a blank requestId", func(q *Request) { q.RequestID = "  \t " }, ErrNoRequestID, ""},
		{"no message", func(q *Request) { q.Message = "" }, ErrNoMessage, ""},
		{"a fresh reviewer", func(q *Request) { q.Role, q.Fresh = RoleReviewer, true }, ErrFreshRole, ""},
		{"a fresh acceptor", func(q *Request) { q.Role, q.Fresh = RoleAcceptor, true }, ErrFreshRole, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := sound
			tc.change(&req)
			err := req.problem()
			if err == nil {
				t.Fatal("problem() = nil, want a refusal")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("problem() = %v, want %v", err, tc.want)
			}
			if tc.says != "" && !strings.Contains(err.Error(), tc.says) {
				t.Errorf("problem() = %q, want it to say %q", err, tc.says)
			}
			if _, err := r.m.Submit(req); err == nil {
				t.Error("Submit took a request problem() refuses")
			}
		})
	}

	// What can run: a sound request, and a fresh one for the implementer.
	for _, req := range []Request{sound, {DelegationID: r.id, Role: RoleImplementer, Message: "换个会话", RequestID: "mt-fresh", Fresh: true}} {
		if err := req.problem(); err != nil {
			t.Errorf("problem() = %v, want nil for %+v", err, req)
		}
	}
	// Nothing was written for the refused ones, and the first round taken is
	// round 1.
	if d, err := r.store.Load(r.id); err != nil || d.MaxRun != 0 {
		t.Errorf("the delegation counts %d rounds (%v), want 0", d.MaxRun, err)
	}
	if runs, err := r.store.Runs(r.id); err != nil || len(runs) != 0 {
		t.Errorf("%d rounds are on record (%v), want none", len(runs), err)
	}
	res := r.wait(r.submit(RoleImplementer, "干活"))
	assertStatus(t, res, StatusCompleted)
	if res.Run != 1 {
		t.Errorf("the first round taken is number %d", res.Run)
	}
}

// The prompt file of a round is the template as the message fills it — what
// the model was asked, nothing less.
func TestRoundPromptFileHoldsWhatTheModelWasAsked(t *testing.T) {
	r := newRig(t)
	text := "把登录页的按钮改成紫色"
	want := map[string]string{
		RoleImplementer: "任务：" + asked(RoleImplementer, text),
		RoleReviewer:    "评审：" + asked(RoleReviewer, text),
		RoleAcceptor:    "验收：" + asked(RoleAcceptor, text),
	}
	for _, role := range DelegatedRoles {
		t.Run(role, func(t *testing.T) {
			res := r.wait(r.submit(role, text))
			assertStatus(t, res, StatusCompleted)
			if got := r.promptFile(res.Run, role); got != want[role] {
				t.Errorf("prompt file = %q, want %q", got, want[role])
			}
			// The file lies beside the round's record, under its number and
			// role, and says what the model was sent.
			path := filepath.Join(r.store.Dir(r.id), "runs", fmt.Sprintf("%d-%s.prompt.md", res.Run, role))
			if !fileExists(path) {
				t.Errorf("%s is missing", path)
			}
			if prompts := r.prompts(role); !reflect.DeepEqual(prompts, []string{want[role]}) {
				t.Errorf("%s was asked %q, want %q", role, prompts, want[role])
			}
		})
	}
}

// ADR 0012: rounds of two delegations run side by side under the default cap.
func TestRoundsOfTwoDelegationsRunSideBySide(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, script("甲活", "sleep 1500", "text 甲活做完了"))
	r.plan(RoleReviewer, script("乙活", "sleep 1500", "text 乙活看完了"))
	other := r.delegation("two")

	here := mtSubmit(t, r.m, r.request(RoleImplementer, "干甲活"))
	there := mtSubmit(t, r.m, r.request(RoleReviewer, "看乙活", to(other)))
	for _, tk := range []*Ticket{here, there} {
		assertStatus(t, r.wait(tk), StatusCompleted)
	}
	a, b := r.runOf(r.id, 1), r.runOf(other, 1)
	if a.StartedAt == nil || b.StartedAt == nil || a.EndedAt == nil || b.EndedAt == nil ||
		!a.StartedAt.Before(*b.EndedAt) || !b.StartedAt.Before(*a.EndedAt) {
		t.Errorf("the rounds did not overlap: %v–%v and %v–%v", a.StartedAt, a.EndedAt, b.StartedAt, b.EndedAt)
	}
}
