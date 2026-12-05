package bridge

import (
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func laneMsg(sessionID string, n int) Message {
	return Message{Type: "chat:send", Payload: map[string]interface{}{"sessionId": sessionID, "n": n}}
}

// A prompt waiting on a busy turn must not stall the caller (the shared
// messageWorker) nor another session's prompts.
func TestEnqueuePromptDoesNotBlockCallerOrOtherSessions(t *testing.T) {
	b := &Bridge{}
	release := make(chan struct{})
	otherRan := make(chan struct{})

	returned := make(chan struct{})
	go func() {
		b.enqueuePrompt(laneMsg("s1", 1), func(Message) { <-release })
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("enqueuePrompt blocked the caller while the prompt handler was busy")
	}

	b.enqueuePrompt(laneMsg("s2", 1), func(Message) { close(otherRan) })
	select {
	case <-otherRan:
	case <-time.After(time.Second):
		t.Fatal("a busy session's prompt blocked another session")
	}
	close(release)
}

func TestEnqueuePromptKeepsPerSessionOrder(t *testing.T) {
	b := &Bridge{}
	var mu sync.Mutex
	var got []int
	var wg sync.WaitGroup
	gate := make(chan struct{})

	const n = 50
	wg.Add(n)
	for i := 0; i < n; i++ {
		b.enqueuePrompt(laneMsg("s1", i), func(m Message) {
			<-gate
			mu.Lock()
			got = append(got, m.Payload.(map[string]interface{})["n"].(int))
			mu.Unlock()
			wg.Done()
		})
	}
	close(gate)
	wg.Wait()

	for i, v := range got {
		if v != i {
			t.Fatalf("prompt order broken at %d: got %v", i, got)
		}
	}

	// Drained lanes are released so idle sessions do not accumulate.
	deadline := time.Now().Add(time.Second)
	for {
		b.promptLanesMu.Lock()
		left := len(b.promptLanes)
		b.promptLanesMu.Unlock()
		if left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("lane not released after drain: %d left", left)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestEnqueuePromptSurvivesHandlerPanic(t *testing.T) {
	b := &Bridge{}
	done := make(chan struct{})
	b.enqueuePrompt(laneMsg("s1", 1), func(Message) { panic("boom") })
	b.enqueuePrompt(laneMsg("s1", 2), func(Message) { close(done) })
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("lane died after a handler panic")
	}
}

// queueRig is a bridge whose engine is busy until told otherwise and whose
// session:queue_state sends are recorded.
type queueRig struct {
	b    *Bridge
	mu   sync.Mutex
	busy bool
	sent []string // texts handed to the engine, in order
	view [][]queueItem
	echo []string // ids reported back as sent
}

func newQueueRig(t *testing.T) *queueRig {
	t.Helper()
	r := &queueRig{busy: true}
	r.b = &Bridge{promptPoll: 5 * time.Millisecond}
	r.b.promptBusy = func(string) bool { r.mu.Lock(); defer r.mu.Unlock(); return r.busy }
	r.b.queueEmit = func(_ string, items []queueItem, sent *promptJob) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.view = append(r.view, items)
		if sent != nil {
			r.echo = append(r.echo, sent.id)
		}
	}
	return r
}

func (r *queueRig) send(id, text string, extra map[string]interface{}) {
	p := map[string]interface{}{"sessionId": "s1", "messageId": id, "content": text, "queued": true}
	for k, v := range extra {
		p[k] = v
	}
	msg := Message{Type: "session:send", Payload: p}
	handle := func(m Message) {
		r.mu.Lock()
		r.sent = append(r.sent, m.Payload.(map[string]interface{})["content"].(string))
		r.mu.Unlock()
	}
	if extra["interrupt"] == true {
		r.b.interruptWithPrompt(msg, handle)
	} else {
		r.b.enqueuePrompt(msg, handle)
	}
}

func (r *queueRig) setBusy(v bool) { r.mu.Lock(); r.busy = v; r.mu.Unlock() }

func (r *queueRig) waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		r.mu.Lock()
		done := ok()
		r.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			r.mu.Lock()
			defer r.mu.Unlock()
			t.Fatalf("timed out waiting for %s: sent=%v view=%v", what, r.sent, r.view)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (r *queueRig) lastView() []queueItem {
	if len(r.view) == 0 {
		return nil
	}
	return r.view[len(r.view)-1]
}

func TestQueuedPromptWaitsForAnIdleEngineAndIsShown(t *testing.T) {
	r := newQueueRig(t)
	r.send("m1", "first", nil)
	r.send("m2", "second", nil)
	r.waitFor(t, "two queued items shown", func() bool { return len(r.lastView()) == 2 })
	r.mu.Lock()
	if len(r.sent) != 0 {
		t.Fatalf("a prompt went to a busy engine: %v", r.sent)
	}
	r.mu.Unlock()

	r.setBusy(false)
	r.waitFor(t, "both sent", func() bool { return len(r.sent) == 2 })
	r.waitFor(t, "empty queue shown", func() bool { return r.lastView() != nil && len(r.lastView()) == 0 })
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sent[0] != "first" || r.sent[1] != "second" {
		t.Fatalf("order: %v", r.sent)
	}
	if len(r.echo) != 2 || r.echo[0] != "m1" || r.echo[1] != "m2" {
		t.Fatalf("the web is told each held-back line was sent: %v", r.echo)
	}
}

func TestPausedQueueHoldsUntilResumeAndNewPromptsGoFirst(t *testing.T) {
	r := newQueueRig(t)
	r.send("m1", "old", nil)
	r.waitFor(t, "queued", func() bool { return len(r.lastView()) == 1 })
	r.b.pausePromptLane("s1")
	r.waitFor(t, "shown held", func() bool { v := r.lastView(); return len(v) == 1 && v[0].Held })

	r.setBusy(false)
	r.send("m2", "new", nil)
	r.waitFor(t, "new sent", func() bool { return len(r.sent) == 1 })
	time.Sleep(30 * time.Millisecond)
	r.mu.Lock()
	if len(r.sent) != 1 || r.sent[0] != "new" {
		t.Fatalf("a held prompt was sent: %v", r.sent)
	}
	r.mu.Unlock()

	r.b.handleQueueEdit(Message{Payload: map[string]interface{}{"sessionId": "s1", "action": "resume"}})
	r.waitFor(t, "old sent after resume", func() bool { return len(r.sent) == 2 && r.sent[1] == "old" })
}

func TestInterruptGoesFirstWithoutWaitingAndHoldsTheRest(t *testing.T) {
	r := newQueueRig(t)
	r.send("m1", "queued", nil)
	r.waitFor(t, "queued", func() bool { return len(r.lastView()) == 1 })
	r.send("m2", "now", map[string]interface{}{"interrupt": true})
	r.waitFor(t, "interrupt sent", func() bool { return len(r.sent) == 1 })
	r.setBusy(false)
	time.Sleep(30 * time.Millisecond)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sent[0] != "now" || len(r.sent) != 1 {
		t.Fatalf("sent: %v", r.sent)
	}
	if v := r.lastView(); len(v) != 1 || !v[0].Held {
		t.Fatalf("the earlier prompt is held after an interrupt: %v", v)
	}
}

func TestRemoveDropsAQueuedPrompt(t *testing.T) {
	r := newQueueRig(t)
	r.send("m1", "keep", nil)
	r.send("m2", "drop", nil)
	r.waitFor(t, "queued", func() bool { return len(r.lastView()) == 2 })
	r.b.handleQueueEdit(Message{Payload: map[string]interface{}{"sessionId": "s1", "action": "remove", "id": "m2"}})
	r.waitFor(t, "one left", func() bool { return len(r.lastView()) == 1 })
	r.setBusy(false)
	r.waitFor(t, "sent", func() bool { return len(r.sent) == 1 })
	time.Sleep(20 * time.Millisecond)
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.sent) != 1 || r.sent[0] != "keep" {
		t.Fatalf("sent: %v", r.sent)
	}
}

func TestQueueEditOnAnIdleSessionReportsAnEmptyQueue(t *testing.T) {
	r := newQueueRig(t)
	r.b.handleQueueEdit(Message{Payload: map[string]interface{}{"sessionId": "s1", "action": "list"}})
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.view) != 1 || len(r.view[0]) != 0 {
		t.Fatalf("view: %v", r.view)
	}
}

func TestQueuePreviewIsCapped(t *testing.T) {
	long := strings.Repeat("字", queuePreviewRunes+10)
	if got := queuePreview(long); utf8.RuneCountInString(got) != queuePreviewRunes+1 {
		t.Fatalf("preview runes: %d", utf8.RuneCountInString(got))
	}
}
