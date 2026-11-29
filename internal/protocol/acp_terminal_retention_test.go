package protocol

import (
	"strings"
	"testing"
	"time"
)

// A command keeps its output and exit status for the engine to read for the
// retention, and is then dropped. Finished commands always went that way;
// refused ones used to stay until the engine released the terminal or the
// session ended, and a delegated session is refused by policy many times over
// a long life.

// terminalCount is how many commands the adapter still holds.
func terminalCount(a *ACPAdapter) int {
	a.terminalMu.RLock()
	defer a.terminalMu.RUnlock()
	return len(a.terminals)
}

// waitForTerminalCount waits until the adapter holds n commands.
func waitForTerminalCount(t *testing.T, a *ACPAdapter, n int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	tick := time.Tick(10 * time.Millisecond)
	for terminalCount(a) != n {
		select {
		case <-tick:
		case <-deadline:
			t.Fatalf("commands held = %d, want %d", terminalCount(a), n)
		}
	}
}

func TestTerminalRetentionDefault(t *testing.T) {
	if got := NewACPAdapter().terminalRetention; got != 30*time.Second {
		t.Fatalf("a new adapter keeps a command for %s, want 30s", got)
	}
}

func TestRefusedTerminalIsDroppedAfterRetention(t *testing.T) {
	a, msgs := newGatedAdapter(t, "default")
	a.terminalRetention = 80 * time.Millisecond

	a.handleMessage(terminalCreateFrame("echo should-not-run"))
	id := (<-msgs).Content.(PermissionRequest).ID.(string)
	if err := a.SendMessage(Message{Type: MessageTypePermission, Content: PermissionResponse{ID: id, OptionID: "reject_once"}}); err != nil {
		t.Fatalf("send permission response: %v", err)
	}

	// Readable at once: the engine asks for the exit of a command it was denied.
	done := waitTerminalDone(t, a, id)
	if done.exitCode != 126 || !strings.Contains(done.output, "rejected") {
		t.Fatalf("refused command: exit=%d output=%q", done.exitCode, done.output)
	}
	if got := terminalCount(a); got != 1 {
		t.Fatalf("commands held right after the refusal = %d, want the refused one", got)
	}
	waitForTerminalCount(t, a, 0)
}

// Nobody answered the request in time: the same drop as a refusal.
func TestTimedOutTerminalIsDroppedAfterRetention(t *testing.T) {
	a, msgs := newGatedAdapter(t, "default")
	a.terminalRetention = 80 * time.Millisecond
	a.permPromptTimeout = 30 * time.Millisecond

	a.handleMessage(terminalCreateFrame("echo never-answered"))
	id := (<-msgs).Content.(PermissionRequest).ID.(string)

	done := waitTerminalDone(t, a, id)
	if done.exitCode != 126 {
		t.Fatalf("timed-out command: exit=%d output=%q", done.exitCode, done.output)
	}
	waitForTerminalCount(t, a, 0)
}

// A command the security check refuses ends through finishTerminal and is
// dropped the same way.
func TestSecurityRefusedTerminalIsDroppedAfterRetention(t *testing.T) {
	a, _ := newGatedAdapter(t, "accept-edits")
	a.terminalRetention = 80 * time.Millisecond
	a.terminals["term_security"] = &terminalState{doneChan: make(chan struct{})}

	a.finishTerminal("term_security", "Command rejected: not allowed here", 126)
	done := waitTerminalDone(t, a, "term_security")
	if done.exitCode != 126 || !strings.Contains(done.output, "not allowed here") {
		t.Fatalf("security refusal: exit=%d output=%q", done.exitCode, done.output)
	}
	waitForTerminalCount(t, a, 0)

	// An id the adapter does not hold is not an error, and holds nothing back.
	a.finishTerminal("term_never_created", "Command rejected: gone already", 126)
	if got := terminalCount(a); got != 0 {
		t.Fatalf("commands held after finishing an unknown id = %d, want 0", got)
	}
}

// A finished command stays for the retention, not less: the engine reads the
// output after it asked for the exit.
func TestFinishedTerminalStaysForRetention(t *testing.T) {
	a, _ := newGatedAdapter(t, "accept-edits")
	a.terminalRetention = 1 * time.Second

	a.handleMessage(terminalCreateFrame("echo kept-a-while"))
	id := lastTerminalID(a)
	done := waitTerminalDone(t, a, id)
	if done.exitCode != 0 || !strings.Contains(done.output, "kept-a-while") {
		t.Fatalf("command: exit=%d output=%q", done.exitCode, done.output)
	}
	// The drop is scheduled when the result is stored, which is before the
	// line above returned; a retention of a second leaves room to look.
	if got := terminalCount(a); got != 1 {
		t.Fatalf("commands held right after the command finished = %d, want 1", got)
	}
	waitForTerminalCount(t, a, 0)
}
