package bridge

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type resumeRig struct {
	mu     sync.Mutex
	sent   []string
	states []QuotaResumeState
	sentCh chan string
}

func newResumeRig() *resumeRig { return &resumeRig{sentCh: make(chan string, 4)} }

func (g *resumeRig) resumer(path string) *quotaResumer {
	r := newQuotaResumer(path, func(id string) {
		g.mu.Lock()
		g.sent = append(g.sent, id)
		g.mu.Unlock()
		g.sentCh <- id
	}, func(s QuotaResumeState) {
		g.mu.Lock()
		g.states = append(g.states, s)
		g.mu.Unlock()
	})
	r.margin = 20 * time.Millisecond
	return r
}

func (g *resumeRig) lastState(t *testing.T) QuotaResumeState {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.states) == 0 {
		t.Fatal("no state was reported")
	}
	return g.states[len(g.states)-1]
}

func (g *resumeRig) waitSent(t *testing.T, want string) {
	t.Helper()
	select {
	case id := <-g.sentCh:
		if id != want {
			t.Fatalf("continued %q, want %q", id, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("session %s was never continued", want)
	}
}

func (g *resumeRig) noSend(t *testing.T, within time.Duration) {
	t.Helper()
	select {
	case id := <-g.sentCh:
		t.Fatalf("session %s was continued, want nothing sent", id)
	case <-time.After(within):
	}
}

func TestQuotaResumeOffByDefault(t *testing.T) {
	g := newResumeRig()
	r := g.resumer("")
	r.Hit("s1", time.Now())
	g.noSend(t, 150*time.Millisecond)
	if st := r.State("s1"); st.State != quotaResumeOff || st.Enabled {
		t.Fatalf("state = %+v, want off", st)
	}
}

func TestQuotaResumeContinuesAfterTheReset(t *testing.T) {
	g := newResumeRig()
	r := g.resumer("")
	r.Hit("s1", time.Now().Add(30*time.Millisecond))
	r.Set("s1", true)
	if st := g.lastState(t); st.State != quotaResumeArmed || st.ResumeAt.IsZero() {
		t.Fatalf("after ticking: %+v, want armed with a resume time", st)
	}
	g.waitSent(t, "s1")
	if st := g.lastState(t); st.State != quotaResumeSent || !st.Enabled {
		t.Fatalf("after continuing: %+v, want sent and still enabled", st)
	}
	// Still ticked: the next hit is armed with no new tick.
	r.Hit("s1", time.Now())
	if st := g.lastState(t); st.State != quotaResumeArmed {
		t.Fatalf("second hit: %+v, want armed", st)
	}
	g.waitSent(t, "s1")
}

func TestQuotaResumeTickedBeforeTheHitWaits(t *testing.T) {
	g := newResumeRig()
	r := g.resumer("")
	r.Set("s1", true)
	if st := g.lastState(t); st.State != quotaResumeWaiting {
		t.Fatalf("state = %+v, want waiting", st)
	}
	g.noSend(t, 80*time.Millisecond)
}

func TestQuotaResumeUserWritingFirstCancelsIt(t *testing.T) {
	g := newResumeRig()
	r := g.resumer("")
	r.Hit("s1", time.Now().Add(80*time.Millisecond))
	r.Set("s1", true)
	r.UserSent("s1")
	if st := g.lastState(t); st.State != quotaResumeCancelled || st.Enabled {
		t.Fatalf("state = %+v, want cancelled", st)
	}
	g.noSend(t, 250*time.Millisecond)
}

func TestQuotaResumeUntickStopsIt(t *testing.T) {
	g := newResumeRig()
	r := g.resumer("")
	r.Hit("s1", time.Now().Add(50*time.Millisecond))
	r.Set("s1", true)
	r.Set("s1", false)
	if st := g.lastState(t); st.State != quotaResumeOff {
		t.Fatalf("state = %+v, want off", st)
	}
	g.noSend(t, 200*time.Millisecond)
}

func TestQuotaResumeOutlivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quota-resume.json")
	g := newResumeRig()
	r := g.resumer(path)
	r.Hit("s1", time.Now().Add(time.Hour))
	r.Set("s1", true)
	r.Hit("s2", time.Now().Add(time.Hour)) // never ticked: not saved

	g2 := newResumeRig()
	r2 := g2.resumer(path)
	r2.mu.Lock()
	_, s2Saved := r2.entries["s2"]
	e, s1Saved := r2.entries["s1"]
	if s1Saved {
		// Its resume time passed while the bridge was down.
		e.ResetAt = time.Now().Add(-time.Minute)
	}
	r2.mu.Unlock()
	if s2Saved || !s1Saved {
		t.Fatalf("saved s1=%v s2=%v, want only the ticked s1", s1Saved, s2Saved)
	}
	r2.Start()
	g2.waitSent(t, "s1") // its resume time passed while the bridge was down
}

func TestQuotaResumeNilIsHarmless(t *testing.T) {
	var r *quotaResumer
	r.Start()
	r.Hit("s1", time.Now())
	r.Set("s1", true)
	r.UserSent("s1")
	r.Forget("s1")
	if st := r.State("s1"); st.State != quotaResumeOff {
		t.Fatalf("state = %+v", st)
	}
}
