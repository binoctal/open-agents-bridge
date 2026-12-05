package bridge

import (
	"sync"
	"time"
)

// turnProgressEvery is how often a running turn reports its approximate
// output so far (session:turn_progress). Bridge.turnProgressPoll overrides
// it in tests.
const turnProgressEvery = 2 * time.Second

// turnWatch remembers which turn each session's progress reporter follows,
// so a status report for the same turn does not start a second one.
type turnWatch struct {
	mu    sync.Mutex
	turns map[string]time.Time
}

// watchTurnProgress reports, every turnProgressEvery while the turn that
// started at start runs, how many output tokens it has produced so far
// (estimated from text length; the engine's own count only comes with the
// turn's end). An engine that keeps no estimate (PTY) reports nothing.
func (b *Bridge) watchTurnProgress(sessionID string, start time.Time) {
	b.turnWatch.mu.Lock()
	if b.turnWatch.turns == nil {
		b.turnWatch.turns = map[string]time.Time{}
	}
	if b.turnWatch.turns[sessionID].Equal(start) {
		b.turnWatch.mu.Unlock()
		return
	}
	base, ok := b.outputEstimate(sessionID)
	if !ok {
		b.turnWatch.mu.Unlock()
		return
	}
	b.turnWatch.turns[sessionID] = start
	b.turnWatch.mu.Unlock()

	every := turnProgressEvery
	if b.turnProgressPoll > 0 {
		every = b.turnProgressPoll
	}
	go func() {
		defer b.endTurnWatch(sessionID, start)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		last := int64(0)
		for range ticker.C {
			if !b.turnStillRunning(sessionID, start) {
				return
			}
			cur, ok := b.outputEstimate(sessionID)
			if !ok {
				return
			}
			n := cur - base
			if n <= last {
				continue
			}
			last = n
			b.emitTurnProgress(sessionID, start, n)
		}
	}()
}

func (b *Bridge) endTurnWatch(sessionID string, start time.Time) {
	b.turnWatch.mu.Lock()
	defer b.turnWatch.mu.Unlock()
	if b.turnWatch.turns[sessionID].Equal(start) {
		delete(b.turnWatch.turns, sessionID)
	}
}

// turnStillRunning reads the session's tracker without creating one: a
// session that went away must not grow a fresh tracker here.
func (b *Bridge) turnStillRunning(sessionID string, start time.Time) bool {
	b.statusTrackersMu.Lock()
	t := b.statusTrackers[sessionID]
	b.statusTrackersMu.Unlock()
	return t != nil && t.turnStarted().Equal(start)
}

func (b *Bridge) outputEstimate(sessionID string) (int64, bool) {
	if b.turnTokens != nil {
		return b.turnTokens(sessionID)
	}
	if b.sessions == nil {
		return 0, false
	}
	sess := b.sessions.Get(sessionID)
	if sess == nil || sess.Protocol == nil {
		return 0, false
	}
	if e, ok := sess.Protocol.GetAdapter().(interface{ EstimatedOutputTokens() int64 }); ok {
		return e.EstimatedOutputTokens(), true
	}
	return 0, false
}

func (b *Bridge) emitTurnProgress(sessionID string, start time.Time, tokens int64) {
	if b.progressEmit != nil {
		b.progressEmit(sessionID, start, tokens)
		return
	}
	if b.config == nil {
		return
	}
	_ = b.sendMessage(Message{
		Type: "session:turn_progress",
		Payload: map[string]interface{}{
			"sessionId":     sessionID,
			"machineId":     b.config.MachineID,
			"turnStartedAt": start.UnixMilli(),
			"outputTokens":  tokens,
		},
		Timestamp: time.Now().UnixMilli(),
	})
}
