package bridge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// QuotaResumeText is what an armed session is sent once its quota resets
// (ADR 0008 §5).
const QuotaResumeText = "继续"

// quotaResumeMargin is how long after the engine's reset time the resume is
// sent, so a clock a little ahead of the platform's does not hit it again.
const quotaResumeMargin = time.Minute

// Quota-resume states sent on session:quota_resume_state.
const (
	quotaResumeArmed     = "armed"     // will send QuotaResumeText at resumeAt
	quotaResumeWaiting   = "waiting"   // enabled, no hit to resume from yet
	quotaResumeOff       = "off"       // not enabled
	quotaResumeSent      = "sent"      // just sent QuotaResumeText
	quotaResumeCancelled = "cancelled" // the user wrote first
)

type quotaResumeEntry struct {
	Enabled bool `json:"enabled"`
	// ResetAt is the last quota hit's reset time; zero once resumed or
	// cancelled.
	ResetAt time.Time `json:"resetAt,omitempty"`
}

// QuotaResumeState is one session's auto-continue setting as the web sees it.
type QuotaResumeState struct {
	SessionID string
	Enabled   bool
	State     string
	ResetAt   time.Time
	ResumeAt  time.Time
}

// quotaResumer keeps the "continue after the quota resets" setting of
// ordinary sessions. The setting lives in a file on this machine, so it holds
// with the web closed and across bridge restarts. A nil quotaResumer (a
// Bridge built bare in tests) does nothing.
type quotaResumer struct {
	mu      sync.Mutex
	path    string
	margin  time.Duration
	now     func() time.Time
	entries map[string]*quotaResumeEntry
	timers  map[string]*time.Timer
	// send delivers QuotaResumeText to a session; emit reports a state.
	send func(sessionID string)
	emit func(QuotaResumeState)
}

func newQuotaResumer(path string, send func(string), emit func(QuotaResumeState)) *quotaResumer {
	r := &quotaResumer{
		path:    path,
		margin:  quotaResumeMargin,
		now:     time.Now,
		entries: map[string]*quotaResumeEntry{},
		timers:  map[string]*time.Timer{},
		send:    send,
		emit:    emit,
	}
	if path != "" {
		if data, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(data, &r.entries)
		}
	}
	return r
}

// Start arms every saved session whose quota has not been resumed yet; one
// whose resume time passed while the bridge was down is sent right away.
func (r *quotaResumer) Start() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, e := range r.entries {
		if e.Enabled && !e.ResetAt.IsZero() {
			r.armLocked(id, e)
		}
	}
}

// Hit records a session's quota error. An enabled session is armed again,
// so one tick of the box carries it over every hit until the user writes.
func (r *quotaResumer) Hit(sessionID string, resetAt time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.entries[sessionID]
	if e == nil {
		// Remembered in memory only: a session nobody enabled leaves no
		// trace in the file.
		e = &quotaResumeEntry{}
		r.entries[sessionID] = e
	}
	e.ResetAt = resetAt
	if e.Enabled {
		r.armLocked(sessionID, e)
		r.saveLocked()
		r.emitLocked(sessionID, e, quotaResumeArmed)
	}
}

// Set turns a session's auto-continue on or off.
func (r *quotaResumer) Set(sessionID string, enabled bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.entries[sessionID]
	if e == nil {
		e = &quotaResumeEntry{}
		r.entries[sessionID] = e
	}
	e.Enabled = enabled
	r.stopLocked(sessionID)
	state := quotaResumeOff
	if enabled {
		state = quotaResumeWaiting
		if !e.ResetAt.IsZero() {
			r.armLocked(sessionID, e)
			state = quotaResumeArmed
		}
	}
	if !enabled && e.ResetAt.IsZero() {
		delete(r.entries, sessionID)
	}
	r.saveLocked()
	r.emitLocked(sessionID, e, state)
}

// UserSent cancels a pending resume: the user wrote to the session first.
func (r *quotaResumer) UserSent(sessionID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.entries[sessionID]
	if e == nil {
		return
	}
	pending := e.Enabled && !e.ResetAt.IsZero()
	r.stopLocked(sessionID)
	delete(r.entries, sessionID)
	r.saveLocked()
	if pending {
		r.emitLocked(sessionID, &quotaResumeEntry{}, quotaResumeCancelled)
	}
}

// Forget drops a session that ended.
func (r *quotaResumer) Forget(sessionID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.entries[sessionID]; !ok {
		return
	}
	r.stopLocked(sessionID)
	delete(r.entries, sessionID)
	r.saveLocked()
}

// State reports a session's current setting.
func (r *quotaResumer) State(sessionID string) QuotaResumeState {
	if r == nil {
		return QuotaResumeState{SessionID: sessionID, State: quotaResumeOff}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.entries[sessionID]
	if e == nil {
		return QuotaResumeState{SessionID: sessionID, State: quotaResumeOff}
	}
	return r.stateLocked(sessionID, e, r.currentLocked(sessionID, e))
}

func (r *quotaResumer) currentLocked(sessionID string, e *quotaResumeEntry) string {
	switch {
	case !e.Enabled:
		return quotaResumeOff
	case r.timers[sessionID] != nil:
		return quotaResumeArmed
	default:
		return quotaResumeWaiting
	}
}

func (r *quotaResumer) armLocked(sessionID string, e *quotaResumeEntry) {
	r.stopLocked(sessionID)
	wait := e.ResetAt.Add(r.margin).Sub(r.now())
	if wait < 0 {
		wait = 0
	}
	resetAt := e.ResetAt
	r.timers[sessionID] = time.AfterFunc(wait, func() { r.fire(sessionID, resetAt) })
}

func (r *quotaResumer) fire(sessionID string, resetAt time.Time) {
	r.mu.Lock()
	e := r.entries[sessionID]
	// A newer hit or a cancel replaced this timer: it is not ours to act on.
	if e == nil || !e.Enabled || !e.ResetAt.Equal(resetAt) {
		r.mu.Unlock()
		return
	}
	delete(r.timers, sessionID)
	e.ResetAt = time.Time{}
	r.saveLocked()
	r.emitLocked(sessionID, e, quotaResumeSent)
	r.mu.Unlock()
	if r.send != nil {
		r.send(sessionID)
	}
}

func (r *quotaResumer) stopLocked(sessionID string) {
	if t := r.timers[sessionID]; t != nil {
		t.Stop()
		delete(r.timers, sessionID)
	}
}

func (r *quotaResumer) stateLocked(sessionID string, e *quotaResumeEntry, state string) QuotaResumeState {
	s := QuotaResumeState{SessionID: sessionID, Enabled: e.Enabled, State: state, ResetAt: e.ResetAt}
	if state == quotaResumeArmed {
		s.ResumeAt = e.ResetAt.Add(r.margin)
	}
	return s
}

func (r *quotaResumer) emitLocked(sessionID string, e *quotaResumeEntry, state string) {
	if r.emit != nil {
		r.emit(r.stateLocked(sessionID, e, state))
	}
}

// saveLocked writes the enabled sessions; the rest live only in memory.
func (r *quotaResumer) saveLocked() {
	if r.path == "" {
		return
	}
	keep := map[string]*quotaResumeEntry{}
	for id, e := range r.entries {
		if e.Enabled {
			keep[id] = e
		}
	}
	data, err := json.MarshalIndent(keep, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o700); err != nil {
		return
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, r.path)
}
