package bridge

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/protocol"
	"github.com/binoctal/open-agents-bridge/internal/session"
)

// add-local-delegation 5.5 and 5.6, on a replay bridge: the two tests look
// at the bridge from the session manager's side (what a session emitted) and
// from the cloud's side (what the sink received).

// offWireTap sits between the session manager and the bridge's output
// callback: it keeps what every session emitted, then hands it on. It is
// installed before any session exists.
type offWireTap struct {
	mu   sync.Mutex
	byID map[string][]protocol.Message
	wake chan struct{} // closed and replaced whenever a message arrives
}

func newOffWireTap() *offWireTap {
	return &offWireTap{byID: map[string][]protocol.Message{}, wake: make(chan struct{})}
}

func (tap *offWireTap) wrap(next func(string, protocol.Message)) func(string, protocol.Message) {
	return func(sessionID string, msg protocol.Message) {
		tap.mu.Lock()
		tap.byID[sessionID] = append(tap.byID[sessionID], msg)
		close(tap.wake)
		tap.wake = make(chan struct{})
		tap.mu.Unlock()
		next(sessionID, msg)
	}
}

// of returns what a session emitted so far.
func (tap *offWireTap) of(sessionID string) []protocol.Message {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	return append([]protocol.Message(nil), tap.byID[sessionID]...)
}

// offWireWait bounds every wait of these tests. A replayed turn answers
// within a second; waiting longer only delays a failure.
const offWireWait = 30 * time.Second

// waitUntil blocks until the session emitted a message that matches, and
// returns everything it emitted by then. what names what is waited for: a
// session that lost its process fails as soon as that is seen, and one that
// is still connected fails after offWireWait — with what it emitted and
// where the bridge's goroutines stand, because a turn that does not end is
// stuck in one of them.
func (tap *offWireTap) waitUntil(t *testing.T, sess *session.Session, what string, matches func(protocol.Message) bool) []protocol.Message {
	t.Helper()
	deadline := time.Now().Add(offWireWait)
	for {
		// The list and the channel come out of one critical section. Taken
		// apart, a message can land between the two: it closes the channel
		// about to be taken and installs a new one, and this waiter then
		// sleeps on the new one with the message already in the list — for
		// good when nothing follows it, as with the end of a turn.
		tap.mu.Lock()
		got := append([]protocol.Message(nil), tap.byID[sess.ID]...)
		wake := tap.wake
		tap.mu.Unlock()
		for _, msg := range got {
			if matches(msg) {
				return got
			}
		}
		if sess.Protocol != nil && !sess.Protocol.IsConnected() {
			t.Fatalf("the session lost its process before it emitted %s; it emitted %s", what, offWireList(got))
		}
		select {
		case <-wake:
		case <-time.After(time.Until(deadline)):
			t.Fatalf("the session did not emit %s within %s; it emitted %s\n\nWhere the bridge's goroutines stand:\n%s",
				what, offWireWait, offWireList(tap.of(sess.ID)), offWireWhere())
		}
	}
}

// offWireList describes what a session emitted, message by message.
func offWireList(messages []protocol.Message) string {
	if len(messages) == 0 {
		return "nothing"
	}
	lines := make([]string, 0, len(messages))
	for i, msg := range messages {
		meta := make([]string, 0, len(msg.Meta))
		for key, value := range msg.Meta {
			meta = append(meta, fmt.Sprintf("%s=%v", key, value))
		}
		sort.Strings(meta)
		lines = append(lines, fmt.Sprintf("  %d. %s %s %v", i+1, msg.Type, offWireClip(fmt.Sprint(msg.Content), 200), meta))
	}
	return fmt.Sprintf("%d messages:\n%s", len(messages), strings.Join(lines, "\n"))
}

// offWireClip shortens text to its first n bytes.
func offWireClip(text string, n int) string {
	if len(text) <= n {
		return text
	}
	return text[:n] + "…"
}

// offWireWhere lists the goroutines of the session, protocol and delegation
// packages: where a session that stopped emitting is stuck shows among them.
func offWireWhere() string {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	var kept []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "open-agents-bridge/internal/session.") ||
			strings.Contains(g, "open-agents-bridge/internal/protocol.") ||
			strings.Contains(g, "open-agents-bridge/internal/delegation.") {
			kept = append(kept, g)
		}
	}
	if len(kept) == 0 {
		return "  (no goroutine of the session, protocol or delegation packages is running)"
	}
	const shown = 30
	if len(kept) > shown {
		return strings.Join(kept[:shown], "\n\n") + fmt.Sprintf("\n\n  (and %d more)", len(kept)-shown)
	}
	return strings.Join(kept, "\n\n")
}

// settled waits until a session's output has stopped growing and returns how
// much it emitted, so that a count taken from here means something.
func (tap *offWireTap) settled(t *testing.T, sessionID string) int {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	last, stableSince := -1, time.Now()
	for {
		got := len(tap.of(sessionID))
		if got != last {
			last, stableSince = got, time.Now()
		} else if time.Since(stableSince) >= 500*time.Millisecond {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %s never stopped emitting: %s", sessionID, offWireList(tap.of(sessionID)))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func offWireTypes(messages []protocol.Message) string {
	counts := map[protocol.MessageType]int{}
	for _, msg := range messages {
		counts[msg.Type]++
	}
	return fmt.Sprintf("%d messages: %v", len(messages), counts)
}

// turnOver tells whether a status message ends a turn.
func turnOver(msg protocol.Message) bool {
	return msg.Type == protocol.MessageTypeStatus &&
		fmt.Sprint(msg.Content) == string(protocol.StatusIdle) && msg.Meta["stopReason"] != nil
}

// startLocalOnlySession opens a delegated session straight on the session
// manager, the way the delegation subsystem does.
func startLocalOnlySession(t *testing.T, b *Bridge) *session.Session {
	t.Helper()
	sess, err := b.sessions.StartDelegatedSession(session.DelegatedSessionSpec{
		DelegationID:   "dl-" + offWireNonce(),
		Role:           delegation.RoleImplementer,
		WorkDir:        t.TempDir(),
		CLIType:        "replay",
		PermissionMode: "default",
	})
	if err != nil {
		t.Fatalf("start a delegated session: %v", err)
	}
	if !sess.IsLocalOnly() {
		t.Fatal("the session the manager started as delegated is not local-only")
	}
	if sess.Protocol == nil || !sess.Protocol.IsConnected() {
		t.Fatalf("the delegated session exists but has no connected process (protocol nil: %v)", sess.Protocol == nil)
	}
	return sess
}

func promptSession(t *testing.T, sess *session.Session, text string) {
	t.Helper()
	if err := sess.Protocol.SendMessage(protocol.Message{Type: protocol.MessageTypeContent, Content: text}); err != nil {
		t.Fatalf("send a prompt to session %s: %v", sess.ID, err)
	}
}

// outletState is what the bridge keeps for a session once its output went
// past the early exit: a status tracker, an output channel, and — the
// permission request the script raises being "outlet-perm" — which session
// that request is registered for.
func outletState(b *Bridge, id string) (tracked, channel bool, owner string) {
	b.statusTrackersMu.Lock()
	_, tracked = b.statusTrackers[id]
	b.statusTrackersMu.Unlock()
	b.sessionDispMu.Lock()
	_, channel = b.sessionDisp[id]
	b.sessionDispMu.Unlock()
	b.permSessionMu.RLock()
	owner = b.permSessionMap["outlet-perm"]
	b.permSessionMu.RUnlock()
	return tracked, channel, owner
}

// --- 5.5 --------------------------------------------------------------------

// TestDelegatedOutputSkipsTracking is the unit test of the early exit: a
// message of a delegated (local-only) session reaches neither the status
// tracking nor the content scanning — through the output callback the
// sessions use (dispatchSessionOutput) and through forwardSessionOutput,
// which the callback feeds. An ordinary session plays the same script and
// every one of those paths runs for it, which is what makes the first part a
// proof.
func TestDelegatedOutputSkipsTracking(t *testing.T) {
	useOffWireEngine(t)
	canary := offWireMarker + offWireNonce()
	sink := newReplaySink(t)
	script := filepath.Join(t.TempDir(), "script.jsonl")
	b := startOffWireBridge(t, sink, script)
	b.setUserScannerRules(offWireScannerRules())
	offWireWriteScript(t, script, offWireOutlet(canary, true))

	tap := newOffWireTap()
	b.sessions.SetOutputCallback(tap.wrap(b.dispatchSessionOutput))

	sess := startLocalOnlySession(t, b)
	promptSession(t, sess, "write the greeting")
	emitted := tap.waitUntil(t, sess, "the end of its turn", turnOver)

	// The session did emit one of each: the test below checks something.
	saw := map[protocol.MessageType]int{}
	for _, msg := range emitted {
		saw[msg.Type]++
	}
	for _, typ := range []protocol.MessageType{
		protocol.MessageTypeContent, protocol.MessageTypeThought,
		protocol.MessageTypeToolCall, protocol.MessageTypePermission,
	} {
		if saw[typ] == 0 {
			t.Errorf("the delegated session emitted no %s message: the test would check nothing (%s)", typ, offWireTypes(emitted))
		}
	}

	// keptOff fails when the bridge kept anything for the delegated session,
	// or when the cloud received anything about it up to the watermark upto.
	keptOff := func(step string, upto int) {
		t.Helper()
		tracked, channel, owner := outletState(b, sess.ID)
		if tracked {
			t.Errorf("%s: the delegated session has a status tracker: status tracking ran for it", step)
		}
		if channel {
			t.Errorf("%s: the delegated session has an output channel: dispatch ran for it", step)
		}
		if owner != "" && owner != "task-outlet" {
			t.Errorf("%s: permission outlet-perm is registered for session %q: the cloud permission path ran for it", step, owner)
		}
		for _, ev := range sink.snapshot()[:upto] {
			raw := string(ev.Raw)
			if strings.Contains(raw, sess.ID) || strings.Contains(raw, canary) ||
				(ev.Channel == sinkChannelWS && ev.Type == "security:alert") {
				t.Errorf("%s: the cloud received %s %s: %.240s", step, ev.Channel, ev.Type, raw)
			}
		}
	}
	time.Sleep(offWireSettle)
	delegatedDone, _ := sink.mark()
	keptOff("after the delegated turn", delegatedDone)

	// The second outlet, called directly.
	b.forwardSessionOutput(sess.ID, protocol.Message{Type: protocol.MessageTypeContent, Content: canary + " again"})
	b.dispatchSessionOutput(sess.ID, protocol.Message{Type: protocol.MessageTypeContent, Content: canary + " once more"})
	time.Sleep(offWireSettle)
	directDone, _ := sink.mark()
	keptOff("through forwardSessionOutput directly", directDone)

	// The control: an ordinary session plays the same script, but its turn
	// does not end — the bridge's state for it can be read while it is alive.
	controlFrom, _ := sink.mark()
	offWireWriteScript(t, script, offWireOutlet(canary, false))
	sink.sendTaskAssign("job-outlet", "task-outlet", "replay", 1)
	sink.waitFor(offWireWait, "the ordinary session's canary flagged by the scanner", func(ev sinkEvent) bool {
		return ev.Seq >= controlFrom && ev.Channel == sinkChannelWS && ev.Type == "security:alert" && offWireEventSession(ev) == "task-outlet"
	})
	sink.waitFor(offWireWait, "the ordinary session's permission request", func(ev sinkEvent) bool {
		return ev.Seq >= controlFrom && ev.Channel == sinkChannelWS && ev.Type == "permission:request" && offWireEventSession(ev) == "task-outlet"
	})
	sink.waitFor(offWireWait, "the ordinary session's tool call", func(ev sinkEvent) bool {
		return ev.Seq >= controlFrom && ev.Channel == sinkChannelWS && ev.Type == "tool:call" && offWireEventSession(ev) == "task-outlet"
	})
	sink.waitFor(offWireWait, "the ordinary session's status", func(ev sinkEvent) bool {
		return ev.Seq >= controlFrom && ev.Channel == sinkChannelWS && ev.Type == "agent:status" && offWireEventSession(ev) == "task-outlet"
	})
	sink.waitFor(offWireWait, "the ordinary session's canary on the WS", func(ev sinkEvent) bool {
		return ev.Seq >= controlFrom && ev.Channel == sinkChannelWS && strings.Contains(string(ev.Raw), canary)
	})
	tracked, channel, owner := outletState(b, "task-outlet")
	if !tracked || !channel || owner != "task-outlet" {
		t.Errorf("the ordinary session should have a status tracker, an output channel and own its permission request: tracker %v, channel %v, owner %q",
			tracked, channel, owner)
	}
	keptOff("after the ordinary session ran", controlFrom)
}

// --- 5.6 --------------------------------------------------------------------

// TestCloudQueriesSkipLocalOnly is the spec scenario 「云端查不到委托会话」
// through the bridge, next to a cloud session whose own paths must not move:
// the session list, the status re-report after a reconnect, the fallback
// broadcast of a permission answer, and the credential health report.
func TestCloudQueriesSkipLocalOnly(t *testing.T) {
	useOffWireEngine(t)
	sink := newReplaySink(t)
	script := filepath.Join(t.TempDir(), "script.jsonl")
	b := startOffWireBridge(t, sink, script)
	tap := newOffWireTap()
	b.sessions.SetOutputCallback(tap.wrap(b.dispatchSessionOutput))

	// An ordinary session waits at a permission request.
	offWireWriteScript(t, script, offWireHold("hold-7", "CLOUD-BEFORE-HOLD", "CLOUD-AFTER-HOLD"))
	sink.sendTaskAssign("job-enum", "task-enum", "replay", 1)
	sink.waitFor(offWireWait, "the ordinary session's permission request", func(ev sinkEvent) bool {
		return ev.Channel == sinkChannelWS && ev.Type == "permission:request" && offWireEventSession(ev) == "task-enum"
	})

	// A delegated session waits at its own.
	offWireWriteScript(t, script, offWireHold("solo-1", "DELEGATED-BEFORE-HOLD", "DELEGATED-AFTER-HOLD"))
	sess := startLocalOnlySession(t, b)
	promptSession(t, sess, "touch the file")
	tap.waitUntil(t, sess, "its permission request", func(msg protocol.Message) bool {
		return msg.Type == protocol.MessageTypePermission
	})

	listed := func(step string) []string {
		t.Helper()
		from, _ := sink.mark()
		sink.send(t, "acp:query_status", map[string]any{"machineId": replayMachineID})
		ev := sink.waitFor(30*time.Second, "acp:status for "+step, func(ev sinkEvent) bool {
			return ev.Seq >= from && ev.Channel == sinkChannelWS && ev.Type == "acp:status"
		})
		var status struct {
			Sessions []struct {
				ID string `json:"id"`
			} `json:"sessions"`
		}
		if err := json.Unmarshal(ev.Payload, &status); err != nil {
			t.Fatalf("acp:status for %s is not JSON: %v\n%s", step, err, ev.Payload)
		}
		var ids []string
		for _, s := range status.Sessions {
			ids = append(ids, s.ID)
		}
		return ids
	}
	check := func(step string, ids []string) {
		t.Helper()
		has := map[string]bool{}
		for _, id := range ids {
			has[id] = true
		}
		if !has["task-enum"] {
			t.Errorf("%s: the session list the cloud gets has no ordinary session in it: %v", step, ids)
		}
		if has[sess.ID] {
			t.Errorf("%s: the cloud's session list names the delegated session: %v", step, ids)
		}
	}
	check("the first query", listed("the first query"))

	// The cloud answers the delegated session's request: it must not arrive.
	before := tap.settled(t, sess.ID)
	sink.sendPermissionResponse("solo-1", "allow", true)
	time.Sleep(offWireSettle)
	if got := len(tap.of(sess.ID)); got != before {
		t.Errorf("the permission answer the cloud sent reached the delegated session: %d messages before, %d after (%s)",
			before, got, offWireTypes(tap.of(sess.ID)[before:]))
	}

	// Reconnect: the status re-report and the re-sent permission request
	// name the ordinary session only.
	reconnectFrom, _ := sink.mark()
	sink.cutAndReturn(t)
	sink.waitFor(30*time.Second, "session:status for the ordinary session after the reconnect", func(ev sinkEvent) bool {
		return ev.Seq >= reconnectFrom && ev.Channel == sinkChannelWS && ev.Type == "session:status" && offWireEventSession(ev) == "task-enum"
	})
	sink.waitFor(30*time.Second, "the ordinary session's permission request re-sent after the reconnect", func(ev sinkEvent) bool {
		return ev.Seq >= reconnectFrom && ev.Channel == sinkChannelWS && ev.Type == "permission:request" && offWireEventSession(ev) == "task-enum"
	})
	check("the query after the reconnect", listed("the query after the reconnect"))

	// Credential health: reported for the ordinary session, not for the
	// delegated one.
	healthFrom, _ := sink.mark()
	b.handleCredentialHealth(sess.ID, session.CredentialDead)
	b.handleCredentialHealth("task-enum", session.CredentialDead)
	sink.waitFor(30*time.Second, "the ordinary session's auth_required status", func(ev sinkEvent) bool {
		return ev.Seq >= healthFrom && ev.Channel == sinkChannelWS && ev.Type == "agent:status" &&
			offWireEventSession(ev) == "task-enum" && strings.Contains(string(ev.Payload), string(protocol.StatusAuthRequired))
	})

	// The cloud answers its own session's request, and the session goes on.
	sink.sendPermissionResponse("hold-7", "allow", true)
	sink.waitFor(offWireWait, "the ordinary session's content after its permission was answered", func(ev sinkEvent) bool {
		return ev.Channel == sinkChannelWS && strings.Contains(string(ev.Raw), "CLOUD-AFTER-HOLD")
	})
	time.Sleep(offWireSettle)

	// Nothing in the whole run was about the delegated session, and it never
	// got past its permission request.
	for _, ev := range sink.snapshot() {
		if ev.Channel != sinkChannelWS {
			continue
		}
		if offWireEventSession(ev) == sess.ID || strings.Contains(string(ev.Raw), sess.ID) || strings.Contains(string(ev.Raw), "DELEGATED-") {
			t.Errorf("the cloud heard of the delegated session: %s %.240s", ev.Type, ev.Raw)
		}
	}
	for _, msg := range tap.of(sess.ID) {
		if msg.Type == protocol.MessageTypeContent && strings.Contains(fmt.Sprint(msg.Content), "DELEGATED-AFTER-HOLD") {
			t.Errorf("the delegated session went past the permission request the cloud tried to answer")
		}
	}
}
