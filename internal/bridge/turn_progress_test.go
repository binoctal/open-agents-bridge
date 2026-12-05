package bridge

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

func TestTrackerTurnStartsOnLeavingIdleAndClearsOnIdle(t *testing.T) {
	tr := &statusTracker{}
	if !tr.turnStarted().IsZero() {
		t.Fatal("a fresh tracker has no turn")
	}
	tr.observePrompt()
	start := tr.turnStarted()
	if start.IsZero() {
		t.Fatal("a prompt starts a turn")
	}
	tr.transition(protocol.StatusToolExecuting, false)
	if !tr.turnStarted().Equal(start) {
		t.Fatal("progress within a turn keeps its start")
	}
	tr.transition(protocol.StatusIdle, false)
	if !tr.turnStarted().IsZero() {
		t.Fatal("idle ends the turn")
	}
}

type progressRig struct {
	b      *Bridge
	tokens atomic.Int64
	mu     sync.Mutex
	got    []int64
}

func newProgressRig(sessionID string) *progressRig {
	r := &progressRig{}
	r.b = &Bridge{
		statusTrackers:   map[string]*statusTracker{},
		turnProgressPoll: 5 * time.Millisecond,
	}
	r.b.turnTokens = func(string) (int64, bool) { return r.tokens.Load(), true }
	r.b.progressEmit = func(_ string, _ time.Time, n int64) {
		r.mu.Lock()
		r.got = append(r.got, n)
		r.mu.Unlock()
	}
	r.b.statusTrackerFor(sessionID).observePrompt()
	return r
}

func (r *progressRig) reports() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int64(nil), r.got...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestTurnProgressReportsTheTurnsOwnOutputOnlyWhenItGrows(t *testing.T) {
	r := newProgressRig("s1")
	r.tokens.Store(1000) // earlier turns
	start := r.b.statusTrackerFor("s1").turnStarted()
	r.b.watchTurnProgress("s1", start)
	r.b.watchTurnProgress("s1", start) // same turn: no second reporter

	r.tokens.Store(1040)
	waitFor(t, "first report", func() bool { return len(r.reports()) >= 1 })
	time.Sleep(30 * time.Millisecond) // no growth, no reports
	r.tokens.Store(1100)
	waitFor(t, "second report", func() bool { return len(r.reports()) >= 2 })

	got := r.reports()
	if len(got) != 2 || got[0] != 40 || got[1] != 100 {
		t.Fatalf("reports = %v, want [40 100]", got)
	}
}

func TestTurnProgressStopsWhenTheTurnEnds(t *testing.T) {
	r := newProgressRig("s1")
	start := r.b.statusTrackerFor("s1").turnStarted()
	r.b.watchTurnProgress("s1", start)
	r.b.statusTrackerFor("s1").transition(protocol.StatusIdle, true)
	waitFor(t, "reporter to stop", func() bool {
		r.b.turnWatch.mu.Lock()
		defer r.b.turnWatch.mu.Unlock()
		_, ok := r.b.turnWatch.turns["s1"]
		return !ok
	})
	r.tokens.Store(500)
	time.Sleep(30 * time.Millisecond)
	if got := r.reports(); len(got) != 0 {
		t.Fatalf("an ended turn reported %v", got)
	}
}

func TestTurnProgressSilentForEnginesWithoutAnEstimate(t *testing.T) {
	b := &Bridge{statusTrackers: map[string]*statusTracker{}}
	b.statusTrackerFor("s1").observePrompt()
	b.watchTurnProgress("s1", b.statusTrackerFor("s1").turnStarted())
	b.turnWatch.mu.Lock()
	defer b.turnWatch.mu.Unlock()
	if len(b.turnWatch.turns) != 0 {
		t.Fatal("no estimate, no reporter")
	}
}
