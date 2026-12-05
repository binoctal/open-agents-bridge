package delegation

import (
	"fmt"
	"path/filepath"
	"time"
)

// DefaultMaxConcurrentRounds is how many rounds a machine runs side by side
// when its config says nothing (ADR 0012).
const DefaultMaxConcurrentRounds = 4

// maxConcurrent is the machine cap on rounds under way.
func (m *Manager) maxConcurrent() int {
	if m.opt.MaxConcurrentRounds > 0 {
		return m.opt.MaxConcurrentRounds
	}
	return DefaultMaxConcurrentRounds
}

// active counts the rounds that hold a place under the machine cap: a round
// that waits for the usage budget — its own pause or that of a round on the
// same engine identity — holds none. Called with m.mu held.
func (m *Manager) active() int {
	n := 0
	for j := range m.running {
		if !j.idle() {
			n++
		}
	}
	return n
}

// idle tells whether the round waits for the usage budget.
func (j *job) idle() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.pausing || j.peerWait
}

// queueNote says why a queued round of the delegation has not started yet,
// or "" when none is queued. Called with m.mu held.
func (m *Manager) queueNote(delegationID string) string {
	busy := map[string]bool{}
	for j := range m.running {
		for _, k := range j.lockKeys() {
			busy[k] = true
		}
	}
	full := m.active() >= m.maxConcurrent()
	place := 0
	for _, j := range m.queue {
		blocked := ""
		for _, k := range j.lockKeys() {
			if busy[k] {
				blocked = k
				break
			}
		}
		if blocked == "" {
			place++
		}
		if j.req.DelegationID != delegationID {
			for _, k := range j.lockKeys() {
				busy[k] = true
			}
			continue
		}
		switch {
		case blocked == j.lane:
			return "等这个委托的上一轮结束"
		case blocked != "":
			return "等改同一个兄弟仓库的委托先跑完"
		case full:
			return fmt.Sprintf("整机已满 %d 轮，排第 %d 位", m.maxConcurrent(), place)
		}
		return "马上开跑"
	}
	return ""
}

// identityOf names who a role's rounds spend the budget of: the engine and
// the identity it runs as, the model aside (ADR 0012).
func identityOf(row RoleConfig, source string) string {
	who := row.Identity.ProfileID
	if source != "" {
		who = "local:" + source
	}
	return row.Engine + "|" + row.Identity.Kind + "|" + who
}

// peerPause answers the latest resume time among the rounds paused for the
// budget of the identity, other than the asking one.
func (m *Manager) peerPause(identity string, self *job) (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var latest time.Time
	found := false
	for j := range m.running {
		if j == self {
			continue
		}
		j.mu.Lock()
		same := j.identity == identity && j.pausing && j.seen.resumeAt != nil
		var at time.Time
		if same {
			at = *j.seen.resumeAt
		}
		j.mu.Unlock()
		if same && (!found || at.After(latest)) {
			latest, found = at, true
		}
	}
	return latest, found
}

// waitPeers holds a round that would run into a budget another round already
// ran into, until that round's resume time: starting now would only run into
// it again (ADR 0012). The wait holds no place under the machine cap and does
// not count toward the round's time limit.
func (r *runner) waitPeers() {
	identity := identityOf(r.row, r.source)
	r.j.mu.Lock()
	r.j.identity = identity
	r.j.mu.Unlock()
	for {
		resumeAt, ok := r.m.peerPause(identity, r.j)
		if !ok || !resumeAt.After(time.Now()) {
			return
		}
		note := "同一引擎身份额度暂停中，预计 " + clockOf(resumeAt) + " 后开跑"
		r.stream.Note(note)
		at := resumeAt
		r.j.mu.Lock()
		r.j.peerWait = true
		r.j.seen.note = note
		r.j.seen.resumeAt = &at
		r.j.mu.Unlock()
		r.m.signal()

		began := time.Now()
		func() {
			defer func() {
				r.j.mu.Lock()
				r.j.peerWait = false
				r.j.seen.note = ""
				r.j.seen.resumeAt = nil
				r.j.mu.Unlock()
			}()
			r.waitUntil(resumeAt)
		}()
		// Like a pause of its own, the wait moves the deadline and is kept
		// as paused time (ADR 0008).
		waited := time.Since(began)
		r.pausedFor += waited
		r.peerWaited += waited
		if !r.deadline.IsZero() {
			r.deadline = r.deadline.Add(waited)
		}
	}
}

// waitUntil sleeps until the time, or ends the round when the bridge stops
// or the caller cancels. The round has not started its session yet, so a
// stopping bridge interrupts it.
func (r *runner) waitUntil(at time.Time) {
	timer := time.NewTimer(time.Until(at))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-r.m.stopped:
	case <-r.j.cancel:
	}
	r.stopping()
}

// verifyKey names what verify commands are serialized on: the project, else
// the source repository, else the workspace.
func verifyKey(d Delegation) string {
	switch {
	case d.Project != "":
		return "project:" + d.Project
	case d.SourceRepo != "":
		return "repo:" + filepath.Clean(d.SourceRepo)
	}
	return "workspace:" + filepath.Clean(d.Workspace)
}

// verifyLock is the slot of a project's verify command: one runs at a time,
// because test suites of one project fight over ports and machine load (ADR
// 0012).
func (m *Manager) verifyLock(key string) chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.verifying == nil {
		m.verifying = map[string]chan struct{}{}
	}
	slot := m.verifying[key]
	if slot == nil {
		slot = make(chan struct{}, 1)
		m.verifying[key] = slot
	}
	return slot
}

// takeVerify waits for the project's verify slot. It answers a release, or
// nil when the round was stopped before it got the slot.
func (r *runner) takeVerify() func() {
	slot := r.m.verifyLock(verifyKey(r.d))
	select {
	case slot <- struct{}{}:
		return func() { <-slot }
	default:
	}
	r.stream.Note("等同项目的验证命令")
	began := time.Now()
	select {
	case slot <- struct{}{}:
	case <-r.ctx.Done():
		return nil
	}
	r.verifyWaited += time.Since(began)
	return func() { <-slot }
}
