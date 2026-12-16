package delegation

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// The five types of the event lines: the role's name for a line of answer
// text, and one each for a read, an edit, a command and a refusal.
const (
	EventRead = "读"
	EventEdit = "改"
	EventRun  = "跑"
	EventDeny = "被拒"

	// Types of the lines that frame a round and repeat the last event.
	TypeHead      = "head"
	TypeFoot      = "foot"
	TypeHeartbeat = "heartbeat"
	// TypeDecision marks the entry of an allowed permission request, which
	// has no line of its own.
	TypeDecision = "decision"

	// EventProbe is the line of the first-use check of a role.
	EventProbe = "探活"
	// EventReason is the line that says why a round ended as it did; it is
	// always the line before the one that closes the round.
	EventReason = "原因"

	// TypeNote marks a line the bridge wrote itself in a round's stream.
	TypeNote = "note"

	// DecisionAllow and DecisionDeny are the values of Event.Decision.
	DecisionAllow = "allow"
	DecisionDeny  = "deny"
)

const (
	// MaxTextLineColumns bounds the answer text one line shows.
	MaxTextLineColumns = 100
	// RecentLines is how many lines a status snapshot repeats.
	RecentLines = 10
	// typeColumns is the width the type takes on every line.
	typeColumns = 8
	// maxTextBuffer bounds the answer text of one block kept for the record.
	maxTextBuffer = 2 * MaxEventTextChars
	// textQueueLimit bounds the answer lines waiting for their turn.
	textQueueLimit = 3
	// inputValueChars bounds one value of the input summary.
	inputValueChars = 500

	outcomePass = "通过"
	outcomeFail = "失败"
	outcomeHalt = "中断"
	outcomeDeny = "被拒"

	cutMark = "…"
)

var (
	// TextLineGap is the smallest gap between two lines of answer text.
	TextLineGap = time.Second
	// CommandGrace is how long a command may run before its line goes out
	// without an outcome; a command that ends sooner gets one line.
	CommandGrace = 2 * time.Second
)

// HeadLine opens a round's event stream. A round that ended before its config
// was known has no limit to show.
func HeadLine(id string, n int, role, model string, timeout time.Duration) string {
	limit := "时限未知"
	if timeout > 0 {
		limit = "时限 " + minutesSeconds(timeout)
	}
	return "委托 " + id + "  第 " + strconv.Itoa(n) + " 轮  " + RoleName(role) + " " + model + "    " + limit
}

// FootLine closes a round's event stream.
func FootLine(n int, status string, elapsed time.Duration) string {
	return "第 " + strconv.Itoa(n) + " 轮结束：" + StatusName(status) + "，用时 " +
		strconv.Itoa(int(elapsed.Minutes())) + " 分 " + strconv.Itoa(int(elapsed.Seconds())%60) + " 秒"
}

// HeartbeatLine repeats the last event while nothing new arrives. A heartbeat
// is never the event it repeats, so the lines do not grow into each other.
func HeartbeatLine(last string) string {
	if last == "" {
		return "仍在进行"
	}
	if len(last) > 6 && last[2] == ':' && last[5] == ' ' {
		// Without the elapsed time of the line it repeats.
		last = last[6:]
	}
	return "仍在进行，最近：" + last
}

// eventStream turns what a round's session reports into the lines a person
// reads. One stream belongs to one round and is used from one goroutine: the
// round's own.
//
// A line is the elapsed time, a type that takes eight display columns, and
// content. Every line goes to the sink, which appends it to the round's
// record and hands it to whoever is watching.
type eventStream struct {
	role string
	// roleName is the role's name as the lines show it.
	roleName  string
	workspace string
	start     time.Time
	sink      func(Event)
	now       func() time.Time

	// lastEvent is the last line that is not a heartbeat.
	lastEvent string
	// lastLineAt is when the last line went out, a heartbeat included.
	lastLineAt time.Time
	lastTextAt time.Time
	textQueue  []pendingText
	buffer     strings.Builder
	// tookLine is true once the block that is streaming gave its line.
	tookLine bool
	calls    map[string]*callLine
	recent   []string
	// failed counts the tool calls that ended failed, refusals aside;
	// failedSamples are the first few of them (problems.go).
	failed        int
	failedSamples []string
}

// pendingText is the first line of a block of answer text, waiting for its
// turn, with the block it came from.
type pendingText struct {
	first string
	full  string
}

// callLine is a tool call the stream has seen the start of and not the end.
type callLine struct {
	title   string
	kind    string
	command string
	path    string
	input   string
	start   time.Time
	// sent is true once the line that opens the call is out.
	sent   bool
	denied bool
}

func newEventStream(role, workspace string, start time.Time, sink func(Event)) *eventStream {
	return &eventStream{
		role:       role,
		roleName:   RoleName(role),
		workspace:  workspace,
		start:      start,
		sink:       sink,
		now:        time.Now,
		lastLineAt: start,
		calls:      map[string]*callLine{},
	}
}

// Header opens the stream.
func (e *eventStream) Header(id string, n int, model string, timeout time.Duration) {
	e.emitRaw(e.now(), Event{Type: TypeHead, Line: HeadLine(id, n, e.role, model, timeout)})
}

// Foot closes the stream after the last answer line has had its turn.
func (e *eventStream) Foot(n int, status string) {
	e.BlockEnd()
	now := e.now()
	// The last answer is not held back for its turn.
	e.lastTextAt = now.Add(-TextLineGap)
	e.flushText(now)
	e.emitRaw(now, Event{Type: TypeFoot, Line: FootLine(n, status, now.Sub(e.start))})
}

// Text takes a chunk of the model's answer. The line of a block goes out as
// soon as its first line is complete; the rest of the block is neither shown
// nor kept.
func (e *eventStream) Text(chunk string) {
	if chunk == "" {
		return
	}
	if e.tookLine {
		e.buffer.Reset()
		return
	}
	e.buffer.WriteString(chunk)
	text := strings.TrimLeft(e.buffer.String(), " \t\r\n")
	e.buffer.Reset()
	e.buffer.WriteString(text)
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		e.queueLine(text[:i])
		return
	}
	if e.buffer.Len() > maxTextBuffer {
		// One long line: it is shown cut.
		e.queueLine(text)
	}
}

// BlockEnd closes the block of answer text that was streaming: what comes
// next belongs to another block. A block gives one line, its first.
func (e *eventStream) BlockEnd() {
	if text := strings.TrimSpace(e.buffer.String()); text != "" {
		e.queueLine(text)
	}
	e.buffer.Reset()
	e.tookLine = false
}

// queueLine takes the first line of the block that is streaming.
func (e *eventStream) queueLine(first string) {
	e.tookLine = true
	e.buffer.Reset()
	first = strings.TrimRight(first, " \t\r")
	if first == "" {
		return
	}
	e.queueText(pendingText{first: first, full: Cut(first, MaxEventTextChars)})
}

// ToolCall takes a tool call message: the start of a call or its end.
func (e *eventStream) ToolCall(tc protocol.ToolCall) {
	now := e.now()
	call := e.calls[tc.ID]
	if call == nil {
		// Whatever the model was saying before it reached for a tool is a
		// block of its own.
		e.BlockEnd()
		call = &callLine{start: now}
		e.calls[tc.ID] = call
	}
	if tc.Name != "" {
		call.title = tc.Name
	}
	if tc.Kind != "" {
		call.kind = tc.Kind
	}
	if cmd := toolCommand(tc.Input); cmd != "" {
		call.command = cmd
	}
	if p := toolPath(tc.Input, e.workspace); p != "" {
		call.path = p
	}
	if summary := inputSummary(tc.Input); summary != "" {
		call.input = summary
	}
	if !toolEnded(tc.Status) {
		e.openCall(call)
		return
	}
	e.closeCall(call, now, tc.Status)
	delete(e.calls, tc.ID)
}

// openCall puts out the line that opens a call. A command's line waits: the
// command may end within the grace and get a single line with its outcome.
func (e *eventStream) openCall(call *callLine) {
	if call.sent || call.denied {
		return
	}
	switch call.kind {
	case "read", "search", "fetch":
		e.toolLine(call.start, call, EventRead, "")
	case "edit":
		e.toolLine(call.start, call, EventEdit, "")
	}
	// execute waits; think, switch_mode, other and an engine that said
	// nothing get no line.
}

// closeCall puts out how a call ended. A command always says how it ended; a
// read or an edit only when it did not go through.
func (e *eventStream) closeCall(call *callLine, now time.Time, status string) {
	e.openCall(call)
	if call.denied {
		// The refusal line already said it.
		return
	}
	outcome := toolOutcome(status)
	if status == "failed" {
		e.failed++
		if len(e.failedSamples) < maxProblemSamples {
			e.failedSamples = append(e.failedSamples, Cut(call.subject(), 80))
		}
	}
	switch call.kind {
	case "execute":
		at := now
		if !call.sent {
			// Short command: one line, timed when it started.
			at = call.start
		}
		e.toolLine(at, call, EventRun, outcome)
	case "read", "search", "fetch":
		if outcome != "" && outcome != outcomePass {
			e.toolLine(now, call, EventRead, outcome)
		}
	case "edit":
		if outcome != "" && outcome != outcomePass {
			e.toolLine(now, call, EventEdit, outcome)
		}
	}
}

// toolLine writes the line of a call. An empty outcome is the line that
// opens the call.
func (e *eventStream) toolLine(at time.Time, call *callLine, typ, outcome string) {
	content := call.subject()
	ev := Event{Tool: call.title, Path: call.path, Command: oneLine(call.command), Input: call.input, Outcome: outcome}
	if outcome != "" {
		content += "   " + outcome
	} else {
		call.sent = true
	}
	e.emit(at, typ, padType(typ)+content, ev)
}

// Denied records a refused permission request and puts out its line. The
// call it refused gets no line of its own afterwards.
func (e *eventStream) Denied(req protocol.PermissionRequest, reason string) {
	now := e.now()
	call := &callLine{title: req.ToolName, kind: req.Kind, start: now}
	if req.Engine != "" {
		call.title = req.Engine
	}
	call.command = toolCommand(req.ToolInput)
	call.path = toolPath(req.ToolInput, e.workspace)
	call.input = inputSummary(req.ToolInput)
	for _, open := range e.calls {
		if open.kind == call.kind && open.command == call.command && open.path == call.path {
			open.denied = true
			call.title = orEmpty(call.title, open.title)
			call.input = orEmpty(call.input, open.input)
		}
	}
	content := call.subject() + "   " + reason
	e.emit(now, EventDeny, padType(EventDeny)+content, Event{Tool: call.title, Path: call.path,
		Command: oneLine(call.command), Input: call.input, Outcome: outcomeDeny, Reason: reason, Decision: DecisionDeny})
}

// Allowed records a permission request that was granted. It has no line: the
// call it released has one.
func (e *eventStream) Allowed(req protocol.PermissionRequest, reason string) {
	e.emitRaw(e.now(), Event{Type: TypeDecision, Tool: orEmpty(req.Engine, req.ToolName),
		Path: toolPath(req.ToolInput, e.workspace), Command: oneLine(toolCommand(req.ToolInput)),
		Input: inputSummary(req.ToolInput), Decision: DecisionAllow, Reason: reason})
}

// ProbeLine is the line of a first-use check.
func ProbeLine(role, model string, ok bool) string {
	outcome := outcomeFail
	if ok {
		outcome = outcomePass
	}
	return padType(EventProbe) + RoleName(role) + " " + model + "   " + outcome
}

// ReasonLine is the line that says why a round ended as it did.
func ReasonLine(reason string) string {
	return padType(EventReason) + oneLine(reason)
}

// Probe puts out the line of a first-use check.
func (e *eventStream) Probe(model string, ok bool) {
	outcome := outcomeFail
	if ok {
		outcome = outcomePass
	}
	e.emit(e.now(), EventProbe, ProbeLine(e.role, model, ok), Event{Outcome: outcome})
}

// Reason puts out why the round is about to end as it does.
func (e *eventStream) Reason(reason string) {
	if reason == "" {
		return
	}
	e.emit(e.now(), EventReason, ReasonLine(reason), Event{Reason: Cut(oneLine(reason), MaxEventTextChars)})
}

// Note puts out a line the bridge wrote itself. It has no type of its own:
// the text starts where the content of every line starts.
func (e *eventStream) Note(text string) {
	e.emit(e.now(), TypeNote, strings.Repeat(" ", typeColumns)+text, Event{Reason: Cut(text, MaxEventTextChars)})
}

// Tick lets time pass: a waiting command line, a waiting answer line or a
// heartbeat goes out when its moment has come. It returns how long the
// caller may wait before the next tick matters.
func (e *eventStream) Tick() time.Duration {
	now := e.now()
	e.flushText(now)
	for _, id := range e.openCallIDs() {
		call := e.calls[id]
		if call.kind == "execute" && !call.sent && !call.denied && now.Sub(call.start) >= CommandGrace {
			e.toolLine(now, call, EventRun, "")
		}
	}
	if now.Sub(e.lastLineAt) >= HeartbeatAfter {
		e.emit(now, TypeHeartbeat, HeartbeatLine(e.lastEvent), Event{Type: TypeHeartbeat})
	}
	return e.untilNext(now)
}

// untilNext is when something waiting goes out if nothing else happens.
func (e *eventStream) untilNext(now time.Time) time.Duration {
	wait := HeartbeatAfter - now.Sub(e.lastLineAt)
	if len(e.textQueue) > 0 {
		wait = shorter(wait, TextLineGap-now.Sub(e.lastTextAt))
	}
	for _, id := range e.openCallIDs() {
		call := e.calls[id]
		if call.kind == "execute" && !call.sent && !call.denied {
			wait = shorter(wait, CommandGrace-now.Sub(call.start))
		}
	}
	if wait < 0 {
		return 0
	}
	return wait
}

func shorter(a, b time.Duration) time.Duration {
	if b < a {
		return b
	}
	return a
}

// openCallIDs lists the open calls, oldest first.
func (e *eventStream) openCallIDs() []string {
	ids := make([]string, 0, len(e.calls))
	for id := range e.calls {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return e.calls[ids[i]].start.Before(e.calls[ids[j]].start) })
	return ids
}

// Recent returns the last lines, oldest first. A heartbeat is not among
// them: it would only repeat what is already the last.
func (e *eventStream) Recent() []string {
	return append([]string(nil), e.recent...)
}

func (e *eventStream) queueText(p pendingText) {
	if len(e.textQueue) >= textQueueLimit {
		// The newest line says the most about where the round is.
		e.textQueue = e.textQueue[1:]
	}
	e.textQueue = append(e.textQueue, p)
	e.flushText(e.now())
}

// flushText puts out the answer lines whose turn has come.
func (e *eventStream) flushText(now time.Time) {
	for len(e.textQueue) > 0 && now.Sub(e.lastTextAt) >= TextLineGap {
		p := e.textQueue[0]
		e.textQueue = e.textQueue[1:]
		e.lastTextAt = now
		e.emit(now, e.roleName, padType(e.roleName)+cutColumns(p.first, MaxTextLineColumns),
			Event{Type: e.roleName, Text: p.full})
	}
}

// emit sends an event with a timed line: the elapsed time, then content,
// which already carries the type padded to its eight columns. A heartbeat
// has no type and starts with its own words.
func (e *eventStream) emit(at time.Time, typ, content string, ev Event) {
	ev.Type = typ
	ev.Line = elapsedClock(at.Sub(e.start)) + " " + content
	e.emitRaw(at, ev)
}

// emitRaw sends an event whose line is given as it is: the lines that open
// and close a round carry no elapsed time.
func (e *eventStream) emitRaw(at time.Time, ev Event) {
	now := e.now()
	ev.At = at
	ev.OffsetMs = at.Sub(e.start).Milliseconds()
	if ev.Line != "" {
		e.lastLineAt = now
		if ev.Type != TypeHeartbeat {
			// A heartbeat only says that the last event is still the last.
			e.lastEvent = ev.Line
			e.recent = append(e.recent, ev.Line)
			if len(e.recent) > RecentLines {
				e.recent = e.recent[len(e.recent)-RecentLines:]
			}
		}
	}
	e.sink(ev)
}

// subject is what the line of a call shows.
func (c *callLine) subject() string {
	switch c.kind {
	case "execute":
		if c.command != "" {
			return oneLine(c.command)
		}
	default:
		if c.path != "" {
			return c.path
		}
		if c.command != "" {
			return oneLine(c.command)
		}
	}
	if c.title != "" {
		return oneLine(c.title)
	}
	return "（没有说明的调用）"
}

// toolEnded tells whether a status ends a tool call.
func toolEnded(status string) bool {
	return status == "completed" || status == "failed" || status == "cancelled"
}

// toolOutcome names how a call ended.
func toolOutcome(status string) string {
	switch status {
	case "completed":
		return outcomePass
	case "failed":
		return outcomeFail
	case "cancelled":
		return outcomeHalt
	}
	return ""
}

// toolCommand returns the command of a call, or "".
func toolCommand(input map[string]interface{}) string {
	if input == nil {
		return ""
	}
	cmd, _ := input["command"].(string)
	return strings.TrimSpace(cmd)
}

// toolPath returns the path a call works on, relative to the workspace when
// it lies inside it.
func toolPath(input map[string]interface{}, workspace string) string {
	if input == nil {
		return ""
	}
	for _, key := range []string{"file_path", "path", "notebook_path"} {
		if p, ok := input[key].(string); ok && p != "" {
			return relativeTo(workspace, p)
		}
	}
	return ""
}

// relativeTo writes a path the way the lines and the result do: relative to
// the workspace when the path lies inside it, absolute otherwise.
func relativeTo(workspace, path string) string {
	if workspace == "" || !filepath.IsAbs(path) {
		return path
	}
	if rel, err := filepath.Rel(workspace, path); err == nil && !escapes(rel) {
		return rel
	}
	// The engine may report the path through a symbolic link the workspace
	// does not use.
	ws, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return path
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		if rel, err := filepath.Rel(ws, filepath.Join(dir, filepath.Base(path))); err == nil && !escapes(rel) {
			return rel
		}
	}
	return path
}

// escapes tells whether a relative path leaves its base.
func escapes(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// inputSummary is what the record keeps of a call's input: its keys and a cut
// value each. A tool's output never comes here.
func inputSummary(input map[string]interface{}) string {
	if len(input) == 0 {
		return ""
	}
	keys := make([]string, 0, len(input))
	for k := range input {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+valueText(input[k]))
	}
	return Cut(strings.Join(parts, " "), MaxEventTextChars)
}

func valueText(v interface{}) string {
	var text string
	if s, ok := v.(string); ok {
		text = s
	} else if blob, err := json.Marshal(v); err == nil {
		text = string(blob)
	} else {
		return "?"
	}
	return strconv.Quote(Cut(text, inputValueChars))
}

// firstLine returns the first line with something on it, on one line.
func firstLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return oneLine(line)
		}
	}
	return ""
}

// oneLine folds the line breaks of a text into a visible mark, so an event
// is one line however the engine wrote it.
func oneLine(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return strings.ReplaceAll(text, "\n", "\\n")
}

// padType pads the type of a line to its eight display columns.
func padType(typ string) string {
	if gap := typeColumns - displayWidth(typ); gap > 0 {
		return typ + strings.Repeat(" ", gap)
	}
	return typ
}

// elapsedClock is the time since the round started, as minutes and seconds.
func elapsedClock(d time.Duration) string {
	return fmt.Sprintf("%02d:%02d", int(d/time.Minute), int(d/time.Second)%60)
}

// cutColumns shortens a text to at most max display columns and marks it.
func cutColumns(text string, max int) string {
	width := 0
	for i, r := range text {
		w := runeWidth(r)
		if width+w > max {
			return text[:i] + cutMark
		}
		width += w
	}
	return text
}

// displayWidth counts the columns a text takes.
func displayWidth(text string) int {
	width := 0
	for _, r := range text {
		width += runeWidth(r)
	}
	return width
}

// runeWidth is 2 for the wide runes of CJK text and emoji, 1 for the rest.
func runeWidth(r rune) int {
	switch {
	case r == 0x200B, unicode.Is(unicode.Mn, r), unicode.Is(unicode.Me, r):
		return 0
	case r < 0x1100:
		return 1
	case r <= 0x115F, // Hangul Jamo
		r >= 0x2E80 && r <= 0xA4CF && r != 0x303F, // CJK radicals to Yi
		r >= 0xAC00 && r <= 0xD7A3,                // Hangul syllables
		r >= 0xF900 && r <= 0xFAFF,                // CJK compatibility ideographs
		r >= 0xFE10 && r <= 0xFE19,                // vertical forms
		r >= 0xFE30 && r <= 0xFE6F,                // CJK compatibility forms, full-width signs
		r >= 0xFF00 && r <= 0xFF60,                // full-width forms
		r >= 0xFFE0 && r <= 0xFFE6,
		r >= 0x1F300 && r <= 0x1F64F, // emoji
		r >= 0x1F680 && r <= 0x1F6FF,
		r >= 0x1F900 && r <= 0x1F9FF,
		r >= 0x20000 && r <= 0x3FFFD:
		return 2
	}
	return 1
}

func orEmpty(first, second string) string {
	if first != "" {
		return first
	}
	return second
}
