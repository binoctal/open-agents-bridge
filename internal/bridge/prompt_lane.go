package bridge

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/binoctal/open-agents-bridge/internal/logger"
	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// promptLane is one session's prompt queue, kept off the shared
// messageWorker.
//
// A prompt that arrives while the engine is still on a turn waits here, in
// a queue the web is shown (session:queue_state), until the engine is idle.
// It never cancels the running turn on its own: only the user does, with
// "interrupt and send". Before 12-05 the prompt waited inside the adapter,
// where a turn silent for 60s was cancelled to let it through.
//
// A queue pauses when the user stops the turn, interrupts it, or the session
// reports an error: what was queued then is held until the user resumes it,
// so a queued follow-up never lands on a turn that went wrong. A prompt sent
// to a paused queue goes ahead of the held ones.
type promptLane struct {
	pending []*promptJob
	running bool
	wake    chan struct{}
	// shown is the queue the web was last told about.
	shown string
}

type promptJob struct {
	id     string
	text   string
	queued bool // the web held its transcript line back until the send
	held   bool
	// force skips the wait for an idle engine: an interrupt has already
	// cancelled the turn, and the adapter waits for it to wind down.
	force  bool
	msg    Message
	handle func(Message)
}

// promptQueuePoll is how often a waiting lane checks whether the engine is
// idle (Bridge.promptPoll overrides it in tests).
const promptQueuePoll = 250 * time.Millisecond

// queuePreviewRunes caps the text of a queued prompt in session:queue_state.
const queuePreviewRunes = 200

var promptJobSeq atomic.Int64

func newPromptJob(msg Message, handle func(Message)) *promptJob {
	j := &promptJob{msg: msg, handle: handle}
	if payload, ok := msg.Payload.(map[string]interface{}); ok {
		j.id, _ = payload["messageId"].(string)
		j.text, _ = payload["content"].(string)
		j.queued, _ = payload["queued"].(bool)
	}
	if j.id == "" {
		j.id = fmt.Sprintf("q%d", promptJobSeq.Add(1))
	}
	return j
}

func (b *Bridge) laneLocked(sessionID string) *promptLane {
	if b.promptLanes == nil {
		b.promptLanes = map[string]*promptLane{}
	}
	lane, ok := b.promptLanes[sessionID]
	if !ok {
		lane = &promptLane{wake: make(chan struct{}, 1)}
		b.promptLanes[sessionID] = lane
	}
	return lane
}

// enqueuePrompt queues a prompt at the end of its session's lane.
func (b *Bridge) enqueuePrompt(msg Message, handle func(Message)) {
	b.addPrompt(sessionIDOf(msg), newPromptJob(msg, handle), false)
}

// interruptWithPrompt cancels the session's running turn and sends msg as
// soon as it has wound down. What was queued is held.
func (b *Bridge) interruptWithPrompt(msg Message, handle func(Message)) {
	sessionID := sessionIDOf(msg)
	job := newPromptJob(msg, handle)
	job.force = true
	b.addPrompt(sessionID, job, true)
	b.cancelTurn(sessionID, "superseded by new prompt")
}

func (b *Bridge) addPrompt(sessionID string, job *promptJob, front bool) {
	b.promptLanesMu.Lock()
	lane := b.laneLocked(sessionID)
	if front {
		for _, j := range lane.pending {
			j.held = true
		}
		lane.pending = append([]*promptJob{job}, lane.pending...)
	} else {
		lane.pending = append(lane.pending, job)
	}
	start := !lane.running
	lane.running = true
	b.promptLanesMu.Unlock()

	if start {
		go b.drainPromptLane(sessionID, lane)
	} else {
		lane.poke()
	}
}

func (l *promptLane) poke() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// pausePromptLane holds every prompt still queued for the session.
func (b *Bridge) pausePromptLane(sessionID string) {
	b.editPromptLane(sessionID, func(l *promptLane) {
		for _, j := range l.pending {
			j.held = true
		}
	})
}

// handleQueueEdit applies the web's session:queue_edit: remove one prompt,
// resume the held ones, or clear the queue.
func (b *Bridge) handleQueueEdit(msg Message) {
	payload, _ := msg.Payload.(map[string]interface{})
	sessionID, _ := payload["sessionId"].(string)
	action, _ := payload["action"].(string)
	id, _ := payload["id"].(string)
	if sessionID == "" {
		return
	}
	had := true
	switch action {
	case "remove":
		had = b.editPromptLane(sessionID, func(l *promptLane) {
			for i, j := range l.pending {
				if j.id == id {
					l.pending = append(l.pending[:i:i], l.pending[i+1:]...)
					return
				}
			}
		})
	case "resume":
		had = b.editPromptLane(sessionID, func(l *promptLane) {
			for _, j := range l.pending {
				j.held = false
			}
		})
	case "clear":
		had = b.editPromptLane(sessionID, func(l *promptLane) { l.pending = nil })
	default:
		// Anything else asks what is queued (a page that reloaded): the
		// lane re-sends its queue once it is marked unseen.
		had = b.editPromptLane(sessionID, func(l *promptLane) { l.shown = "?" })
	}
	if !had {
		b.emitQueueState(sessionID, nil, nil)
	}
}

// clearPromptLane drops a session's queue (the session stopped).
func (b *Bridge) clearPromptLane(sessionID string) {
	b.editPromptLane(sessionID, func(l *promptLane) { l.pending = nil })
}

// editPromptLane edits a session's lane; false when it has none.
func (b *Bridge) editPromptLane(sessionID string, edit func(*promptLane)) bool {
	b.promptLanesMu.Lock()
	lane, ok := b.promptLanes[sessionID]
	if !ok {
		b.promptLanesMu.Unlock()
		return false
	}
	edit(lane)
	b.promptLanesMu.Unlock()
	lane.poke()
	return true
}

func (b *Bridge) drainPromptLane(sessionID string, lane *promptLane) {
	for {
		b.promptLanesMu.Lock()
		if len(lane.pending) == 0 {
			lane.running = false
			delete(b.promptLanes, sessionID)
			shown := lane.shown
			b.promptLanesMu.Unlock()
			if shown != "" {
				b.emitQueueState(sessionID, nil, nil)
			}
			return
		}
		idx := -1
		for i, j := range lane.pending {
			if !j.held {
				idx = i
				break
			}
		}
		if idx < 0 || (!lane.pending[idx].force && b.engineBusy(sessionID)) {
			items := b.syncShownLocked(lane)
			b.promptLanesMu.Unlock()
			if items != nil {
				b.emitQueueState(sessionID, *items, nil)
			}
			select {
			case <-lane.wake:
			case <-time.After(b.queuePoll()):
			}
			continue
		}
		job := lane.pending[idx]
		lane.pending = append(lane.pending[:idx:idx], lane.pending[idx+1:]...)
		items := b.syncShownLocked(lane)
		b.promptLanesMu.Unlock()

		if job.queued || items != nil {
			var list []queueItem
			if items != nil {
				list = *items
			} else {
				list = b.currentQueue(lane)
			}
			var sent *promptJob
			if job.queued {
				sent = job
			}
			b.emitQueueState(sessionID, list, sent)
		}
		b.runPromptJob(job)
	}
}

func (b *Bridge) queuePoll() time.Duration {
	if b.promptPoll > 0 {
		return b.promptPoll
	}
	return promptQueuePoll
}

type queueItem struct {
	ID   string `json:"id"`
	Text string `json:"content"`
	Held bool   `json:"held"`
}

func queueItems(pending []*promptJob) []queueItem {
	items := make([]queueItem, 0, len(pending))
	for _, j := range pending {
		items = append(items, queueItem{ID: j.id, Text: queuePreview(j.text), Held: j.held})
	}
	return items
}

func queueSignature(items []queueItem) string {
	var sb strings.Builder
	for _, it := range items {
		sb.WriteString(it.ID)
		if it.Held {
			sb.WriteString("!")
		}
		sb.WriteString("|")
	}
	return sb.String()
}

// syncShownLocked returns the queue when it differs from what the web was
// last shown, and records it as shown; nil when nothing changed.
func (b *Bridge) syncShownLocked(lane *promptLane) *[]queueItem {
	items := queueItems(lane.pending)
	sig := queueSignature(items)
	if sig == lane.shown {
		return nil
	}
	lane.shown = sig
	return &items
}

func (b *Bridge) currentQueue(lane *promptLane) []queueItem {
	b.promptLanesMu.Lock()
	defer b.promptLanesMu.Unlock()
	return queueItems(lane.pending)
}

func queuePreview(s string) string {
	if utf8.RuneCountInString(s) <= queuePreviewRunes {
		return s
	}
	r := []rune(s)
	return string(r[:queuePreviewRunes]) + "…"
}

// engineBusy reports whether the session's engine is still on a turn. An
// engine that cannot tell (PTY) is never busy: its prompts go straight
// through, as before.
func (b *Bridge) engineBusy(sessionID string) bool {
	if b.promptBusy != nil {
		return b.promptBusy(sessionID)
	}
	if b.sessions == nil {
		return false
	}
	sess := b.sessions.Get(sessionID)
	if sess == nil || sess.Protocol == nil {
		return false
	}
	if p, ok := sess.Protocol.GetAdapter().(interface{ IsProcessing() bool }); ok {
		return p.IsProcessing()
	}
	return false
}

// cancelTurn asks the session's engine to stop its current turn.
func (b *Bridge) cancelTurn(sessionID, reason string) {
	if b.sessions == nil {
		return
	}
	sess := b.sessions.Get(sessionID)
	if sess == nil || sess.Protocol == nil {
		return
	}
	b.forgetSessionPermissions(sessionID)
	_ = sess.Protocol.SendMessage(protocol.Message{Type: protocol.MessageTypeCancel, Content: reason})
}

// emitQueueState tells the web what is queued for a session. sent, when
// set, is a prompt whose transcript line the web held back: it was just
// handed to the engine.
func (b *Bridge) emitQueueState(sessionID string, items []queueItem, sent *promptJob) {
	if b.queueEmit != nil {
		b.queueEmit(sessionID, items, sent)
		return
	}
	if b.config == nil {
		return
	}
	if items == nil {
		items = []queueItem{}
	}
	payload := map[string]interface{}{
		"sessionId": sessionID,
		"machineId": b.config.MachineID,
		"items":     items,
	}
	if sent != nil {
		payload["sent"] = map[string]interface{}{"id": sent.id, "content": sent.text}
	}
	_ = b.sendMessage(Message{Type: "session:queue_state", Payload: payload, Timestamp: time.Now().UnixMilli()})
}

// runPromptJob isolates a handler panic to the one prompt, mirroring the
// messageWorker's recover so a bad prompt cannot kill the lane silently.
func (b *Bridge) runPromptJob(job *promptJob) {
	defer func() {
		if r := recover(); r != nil {
			b.logError("[%s] prompt handler panic (type=%s): %v", logger.ModBridge, job.msg.Type, r)
		}
	}()
	job.handle(job.msg)
}
