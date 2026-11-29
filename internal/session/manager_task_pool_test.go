package session

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func putTaskSession(m *Manager, id string, connecting bool) *Session {
	s := putSession(m, id, "active")
	s.SetMultiAgentMetadata("job-"+id, id)
	m.mu.Lock()
	s.connecting = connecting
	m.mu.Unlock()
	return s
}

func TestActiveTaskCount_IgnoresInteractiveSessions(t *testing.T) {
	m := NewManager()
	for _, id := range []string{"chat-1", "chat-2", "chat-3"} {
		putSession(m, id, "active")
	}
	if got := m.ActiveTaskCount(); got != 0 {
		t.Fatalf("ActiveTaskCount with 3 interactive = %d, want 0", got)
	}
	if got := m.ActiveCount(); got != 3 {
		t.Fatalf("ActiveCount must keep counting all sessions, got %d", got)
	}
}

func TestStartTaskSession_InteractiveDoNotBlock(t *testing.T) {
	m := NewManager()
	for _, id := range []string{"chat-1", "chat-2", "chat-3"} {
		putSession(m, id, "active")
	}
	// Admission passes (the failure below is the unknown CLI, not a full pool).
	_, err := m.StartTaskSession("no-such-cli", ".", "t1", "j1", 80, 24, "default")
	if errors.Is(err, ErrTaskPoolFull) {
		t.Fatal("3 interactive sessions must not fill the task pool")
	}
}

func TestStartTaskSession_FullPoolRejectsAndFreesOnEnd(t *testing.T) {
	m := NewManager()
	for _, id := range []string{"t1", "t2", "t3"} {
		putTaskSession(m, id, false)
	}
	if _, err := m.StartTaskSession("no-such-cli", ".", "t4", "j4", 80, 24, "default"); !errors.Is(err, ErrTaskPoolFull) {
		t.Fatalf("4th task: err = %v, want ErrTaskPoolFull", err)
	}
	m.mu.Lock()
	m.sessions["t1"].Status = "completed"
	m.mu.Unlock()
	if _, err := m.StartTaskSession("no-such-cli", ".", "t4", "j4", 80, 24, "default"); errors.Is(err, ErrTaskPoolFull) {
		t.Fatal("slot freed by a finished task must admit the next one")
	}
}

func TestStartTaskSession_ConnectingTaskOccupiesSlot(t *testing.T) {
	m := NewManager()
	putTaskSession(m, "t1", true)
	putTaskSession(m, "t2", true)
	putTaskSession(m, "t3", true)
	if got := m.ActiveTaskCount(); got != 3 {
		t.Fatalf("sessions still in Connect must count, got %d", got)
	}
}

func TestStartTaskSession_RegistersTaskIdentityAtCreation(t *testing.T) {
	m := NewManager()
	seen := make(chan *Session, 1)
	m.testHookTaskRegistered = func() {
		m.mu.RLock()
		seen <- m.sessions["t1"]
		m.mu.RUnlock()
	}
	go func() { _, _ = m.StartTaskSession("no-such-cli", ".", "t1", "j1", 80, 24, "default") }()
	s := <-seen
	if s == nil {
		t.Fatal("session not registered when hook ran")
	}
	job, task, started := s.GetMultiAgentMetadata()
	if job != "j1" || task != "t1" || started.IsZero() || !s.IsTaskSession() {
		t.Fatalf("identity not set at registration: job=%q task=%q started=%v", job, task, started)
	}
}

// A task session is registered — and so stoppable — before its engine starts,
// and the stop fires the exit callback right there. When the engine then fails
// to start, creation must yield to that stop: the caller learns the task was
// stopped (and reports nothing more) instead of a creation error it would turn
// into a second terminal. The engine that finishes starting after the stop is
// covered by the bridge replay suite (TestReplayTaskStoppedWhileStartingReportsOnce).
func TestStartTaskSession_StoppedWhileEngineFailsToStart(t *testing.T) {
	m := NewManager()
	exits := make(chan int, 4)
	m.SetExitCallback(func(sessionID string, exitCode int, _ []byte) {
		if sessionID != "t-stopped" {
			t.Errorf("exit callback for session %q, want t-stopped", sessionID)
		}
		exits <- exitCode
	})
	m.testHookTaskRegistered = func() {
		if err := m.StopWithExitCode("t-stopped", 0); err != nil {
			t.Errorf("stop the registered task session: %v", err)
		}
	}

	_, err := m.StartTaskSession("no-such-cli", ".", "t-stopped", "j-stopped", 80, 24, "default")
	if !errors.Is(err, ErrStoppedWhileStarting) {
		t.Fatalf("err = %v, want ErrStoppedWhileStarting", err)
	}
	select {
	case code := <-exits:
		if code != 0 {
			t.Fatalf("exit code = %d, want the one the stop asked for (0)", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the stop must fire the exit callback")
	}
	select {
	case code := <-exits:
		t.Fatalf("exit callback fired a second time (code %d): a failed start reported a task the stop already reported", code)
	default:
	}
	if s := m.Get("t-stopped"); s != nil {
		t.Fatal("the stopped task session must not stay registered")
	}
	if got := m.ActiveTaskCount(); got != 0 {
		t.Fatalf("task sessions after a stopped start = %d, want 0", got)
	}

	// Control: the same failure with no stop in between is still an ordinary
	// creation error, which the caller reports.
	if _, err := m.StartTaskSession("no-such-cli", ".", "t-plain", "j-plain", 80, 24, "default"); err == nil || errors.Is(err, ErrStoppedWhileStarting) {
		t.Fatalf("unstopped failing start: err = %v, want a creation error other than ErrStoppedWhileStarting", err)
	}
	select {
	case <-exits:
		t.Fatal("a task that was never stopped must not fire the exit callback")
	default:
	}
}

// The failing start of a task that was stopped and dispatched again under the
// same id must leave the newer dispatch alone: dropCreating removes only the
// session it registered.
func TestStartTaskSession_FailedStartKeepsNewerDispatch(t *testing.T) {
	m := NewManager()
	var newer *Session
	m.testHookTaskRegistered = func() {
		_ = m.StopWithExitCode("t-same", 0)
		newer = putTaskSession(m, "t-same", true)
	}

	_, err := m.StartTaskSession("no-such-cli", ".", "t-same", "j-same", 80, 24, "default")
	if !errors.Is(err, ErrStoppedWhileStarting) {
		t.Fatalf("err = %v, want ErrStoppedWhileStarting", err)
	}
	if newer == nil || m.Get("t-same") != newer {
		t.Fatal("the newer dispatch registered under the same id must survive the older start's failure")
	}
	if got := m.ActiveTaskCount(); got != 1 {
		t.Fatalf("task sessions = %d, want exactly the newer dispatch", got)
	}
}

func TestStartTaskSession_ConcurrentAdmissionNeverExceedsPool(t *testing.T) {
	m := NewManager()
	release := make(chan struct{})
	m.testHookTaskRegistered = func() { <-release }

	const n = 12
	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted, full := 0, 0
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := string(rune('a' + i))
			_, err := m.StartTaskSession("no-such-cli", ".", id, "j", 80, 24, "default")
			mu.Lock()
			defer mu.Unlock()
			if errors.Is(err, ErrTaskPoolFull) {
				full++
			} else {
				admitted++
			}
		}(i)
	}
	// Wait until every goroutine is either parked in the hook or rejected.
	for {
		mu.Lock()
		f := full
		mu.Unlock()
		if f == n-m.MaxConcurrent() {
			break
		}
	}
	if got := m.ActiveTaskCount(); got != m.MaxConcurrent() {
		t.Fatalf("registered tasks = %d, want exactly %d", got, m.MaxConcurrent())
	}
	close(release)
	wg.Wait()
	if admitted != m.MaxConcurrent() {
		t.Fatalf("admitted = %d, want %d", admitted, m.MaxConcurrent())
	}
}
