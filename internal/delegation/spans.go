package delegation

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The commander spans (ADR 0011): what a delegation and a self-decision cost
// the person who commanded them, read from the commander's own Claude Code
// session records and uploaded as numbers only. A span is one closed stretch
// of one commander's time — a delegation from its init to its merge or
// archive, a self-decision from its record to the session's next word on how
// work is done or to the session's end — with the usage of the assistant
// replies inside it added up. No prompt, no answer, no reason text, no file
// name or path ever leaves the machine: spans and gate events carry counts,
// labels and times only.

// CommanderSpansPath is the device-token route the spans go to.
const CommanderSpansPath = "/api/bridge/delegation-commander-spans"

// MaxSpansPerPost is the cap of spans in one upload; the API refuses more.
const MaxSpansPerPost = 200

// Kinds of a span.
const (
	SpanKindDelegation = "delegation"
	SpanKindSelf       = "self"
)

// Sources of a span's numbers.
const (
	SpanSourceReported = "reported"
	SpanSourceMissing  = "missing"
)

// CommanderSpan is one closed stretch of a commander's time. The API upserts
// on (machine, kind, id), so sending a span again is harmless.
type CommanderSpan struct {
	Kind         string `json:"kind"`
	DelegationID string `json:"delegationId,omitempty"`
	DecisionID   string `json:"decisionId,omitempty"`
	Project      string `json:"project,omitempty"`
	ReasonKind   string `json:"reasonKind,omitempty"`
	Model        string `json:"model,omitempty"`
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
	CacheRead    int64  `json:"cacheRead"`
	CacheWrite   int64  `json:"cacheWrite"`
	Source       string `json:"source"`
	StartedAt    string `json:"startedAt"`
	EndedAt      string `json:"endedAt"`
	ElapsedMs    int64  `json:"elapsedMs"`
	UserTurns    int    `json:"userTurns"`
	FilesEdited  int    `json:"filesEdited"`
}

// selfSpanQuiet is how long a session's record must have gone quiet before
// its last line is read as the session's end: a self-decision span closes at
// the session's next word on how work is done, or at its end, and an end can
// only be seen by the record falling silent. Upserts make an early close
// harmless: a later report with fuller numbers overwrites it.
var selfSpanQuiet = 2 * time.Hour

// transcriptEntry is one line of a Claude Code session record, as far as the
// spans read it. A line may be longer than any scanner buffer (a web tool
// once answered with 1.4 MB on one line), so the reader takes whole lines
// without a cap.
type transcriptEntry struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Message   json.RawMessage `json:"message"`
}

// assistantRecord is the message of an assistant line.
type assistantRecord struct {
	Model  string          `json:"model"`
	Usage  json.RawMessage `json:"usage"`
	Blocks []struct {
		Type string `json:"type"`
		Name string `json:"name"`
	} `json:"content"`
}

// usageRecord is the usage of one assistant reply.
type usageRecord struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

// userRecord is the message of a user line: a person's turn, or the return of
// a tool — the latter counts as no turn.
type userRecord struct {
	Content json.RawMessage `json:"content"`
}

// sessionTranscript is one session's record: its span of time and its
// entries, in the order the file holds them.
type sessionTranscript struct {
	First   time.Time
	Last    time.Time
	entries []transcriptEntry
}

// editTools are the tools whose calls the spans count as files edited.
var editTools = map[string]bool{"Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true}

// safeSessionID tells whether a session id can name a file: the id comes out
// of an environment variable, and a path of the person's own is not a session
// record.
func safeSessionID(id string) bool {
	if id == "" || len(id) > 128 || strings.ContainsAny(id, "/\\:") {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// transcriptOf finds and reads the session record of one session id: the
// projects directories of the Claude Code configuration hold it, one file
// named <id>.jsonl. ok is false when there is none or none of it can be
// read — the caller reports a missing span, never an estimate.
func transcriptOf(claudeDir, sessionID string) (sessionTranscript, bool) {
	var out sessionTranscript
	if claudeDir == "" || !safeSessionID(sessionID) {
		return out, false
	}
	matches, err := filepath.Glob(filepath.Join(claudeDir, "projects", "*", sessionID+".jsonl"))
	if err != nil || len(matches) == 0 {
		return out, false
	}
	sort.Strings(matches)
	for _, path := range matches {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var e transcriptEntry
			if json.Unmarshal([]byte(line), &e) != nil {
				continue // a line the record writes for itself, or a bad one
			}
			at, err := time.Parse(time.RFC3339, e.Timestamp)
			if err != nil {
				continue
			}
			if out.First.IsZero() || at.Before(out.First) {
				out.First = at
			}
			if at.After(out.Last) {
				out.Last = at
			}
			out.entries = append(out.entries, e)
		}
	}
	return out, len(out.entries) > 0
}

// spanUsage is the summed usage of one interval, with what else a span says.
type spanUsage struct {
	Input, Output, CacheRead, CacheWrite int64
	UserTurns, FilesEdited               int
	modelOutput                          map[string]int64
}

func (u *spanUsage) addUsage(v usageRecord) {
	u.Input += v.InputTokens
	u.Output += v.OutputTokens
	u.CacheRead += v.CacheReadInputTokens
	u.CacheWrite += v.CacheCreationInputTokens
}

// model is the model the interval ran on: the one with the most output
// tokens, the first alphabetically among equals.
func (u spanUsage) model() string {
	best, bestOut := "", int64(-1)
	for m, out := range u.modelOutput {
		if out > bestOut || (out == bestOut && m < best) {
			best, bestOut = m, out
		}
	}
	return best
}

// usageIn adds up one transcript's entries with a timestamp in [from, to]:
// the usage of every assistant reply, the person's turns, the edit calls.
// Both ends count — the last line of a session's record is part of its work.
func usageIn(t sessionTranscript, from, to time.Time) spanUsage {
	var u spanUsage
	u.modelOutput = map[string]int64{}
	in := func(at time.Time) bool { return !at.Before(from) && !at.After(to) }
	for _, e := range t.entries {
		at, err := time.Parse(time.RFC3339, e.Timestamp)
		if err != nil || !in(at) {
			continue
		}
		switch e.Type {
		case "assistant":
			var msg assistantRecord
			if json.Unmarshal(e.Message, &msg) != nil {
				continue
			}
			if len(msg.Usage) > 0 {
				var v usageRecord
				if json.Unmarshal(msg.Usage, &v) == nil {
					u.addUsage(v)
				}
			}
			if msg.Model != "" {
				u.modelOutput[msg.Model] += v0Output(msg.Usage)
			}
			for _, b := range msg.Blocks {
				if b.Type == "tool_use" && editTools[b.Name] {
					u.FilesEdited++
				}
			}
		case "user":
			var msg userRecord
			if json.Unmarshal(e.Message, &msg) != nil {
				continue
			}
			if personTurn(msg.Content) {
				u.UserTurns++
			}
		}
	}
	return u
}

// v0Output reads the output tokens of a usage blob again, for the model
// count; a blob without them counts as none.
func v0Output(raw json.RawMessage) int64 {
	var v usageRecord
	if json.Unmarshal(raw, &v) != nil {
		return 0
	}
	return v.OutputTokens
}

// personTurn tells whether the content of a user line is a person's turn:
// plain text, or a block of text — never the return of a tool.
func personTurn(content json.RawMessage) bool {
	if len(content) == 0 {
		return false
	}
	if content[0] == '"' {
		var s string
		return json.Unmarshal(content, &s) == nil && strings.TrimSpace(s) != ""
	}
	var blocks []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return false
	}
	for _, b := range blocks {
		if b.Type == "tool_result" {
			return false
		}
	}
	for _, b := range blocks {
		if b.Type == "text" {
			return true
		}
	}
	return false
}

// SpansReporter uploads the commander spans and the gate events (ADR 0011).
// Like the round-stats reporter it upserts: every report sends every closed
// span again, so a lost upload heals at the next one.
type SpansReporter struct {
	// Store reads the delegations and their runs.
	Store *Store
	// ConfigDir is the bridge's configuration directory: the self-decisions
	// and the gate events live there.
	ConfigDir string
	// ClaudeConfigDir is the Claude Code configuration directory
	// (CLAUDE_CONFIG_DIR or ~/.claude); the session records live under it.
	ClaudeConfigDir string
	Post            StatPoster
	// Ready, when set, must pass before the machine token leaves.
	Ready func() error
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Quiet is how long a session record must be silent before its last
	// line is read as the session's end; nil means selfSpanQuiet.
	Quiet *time.Duration
}

// now is the reporter's clock.
func (r *SpansReporter) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// quiet is the silence that reads as a session's end.
func (r *SpansReporter) quiet() time.Duration {
	if r.Quiet != nil {
		return *r.Quiet
	}
	return selfSpanQuiet
}

// Spans works out every closed span of this machine. A delegation that is
// neither merged nor archived has none yet; a self-decision whose session has
// said nothing since and has not gone quiet has none yet.
func (r *SpansReporter) Spans() ([]CommanderSpan, error) {
	list, err := r.Store.List()
	if err != nil && len(list) == 0 {
		return nil, err
	}
	decided, err := SelfDecisionsOf(r.ConfigDir)
	if err != nil {
		return nil, err
	}
	var spans []CommanderSpan
	for _, d := range list {
		if s, ok := r.delegationSpan(d, list, decided); ok {
			spans = append(spans, s)
		}
	}
	for _, sd := range decided {
		if s, ok := r.selfSpan(sd, list, decided); ok {
			spans = append(spans, s)
		}
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].StartedAt != spans[j].StartedAt {
			return spans[i].StartedAt < spans[j].StartedAt
		}
		return spans[i].Kind < spans[j].Kind
	})
	return spans, nil
}

// delegationSpan is the closed span of one delegation: from its init to its
// merge or its archive, whichever came first. A delegation still open has no
// span: it is sent once, complete, after it closes.
func (r *SpansReporter) delegationSpan(d Delegation, all []Delegation, decided []SelfDecision) (CommanderSpan, bool) {
	end := time.Time{}
	if d.MergedAt != nil {
		end = *d.MergedAt
	}
	if d.ArchivedAt != nil && (end.IsZero() || d.ArchivedAt.Before(end)) {
		end = *d.ArchivedAt
	}
	if end.IsZero() || end.Before(d.CreatedAt) {
		return CommanderSpan{}, false
	}
	s := CommanderSpan{
		Kind:         SpanKindDelegation,
		DelegationID: d.ID,
		Project:      cutRunes(delegationProject(d), maxStatProject),
		Source:       SpanSourceReported,
		StartedAt:    d.CreatedAt.UTC().Format(time.RFC3339Nano),
		EndedAt:      end.UTC().Format(time.RFC3339Nano),
		ElapsedMs:    end.Sub(d.CreatedAt).Milliseconds(),
	}
	var total spanUsage
	total.modelOutput = map[string]int64{}
	read := false
	for _, sid := range d.CommanderSessions {
		t, ok := transcriptOf(r.ClaudeConfigDir, sid)
		if !ok {
			continue
		}
		read = true
		u := usageIn(t, d.CreatedAt, end)
		total.Input += u.Input
		total.Output += u.Output
		total.CacheRead += u.CacheRead
		total.CacheWrite += u.CacheWrite
		total.UserTurns += u.UserTurns
		total.FilesEdited += u.FilesEdited
		for m, out := range u.modelOutput {
			total.modelOutput[m] += out
		}
	}
	if !read {
		// No session, or no record of one: the span says so, with zeros —
		// never an estimate.
		s.Source = SpanSourceMissing
		return s, true
	}
	s.InputTokens, s.OutputTokens = total.Input, total.Output
	s.CacheRead, s.CacheWrite = total.CacheRead, total.CacheWrite
	s.UserTurns, s.FilesEdited = total.UserTurns, total.FilesEdited
	s.Model = cutRunes(total.model(), maxStatModel)
	return s, true
}

// selfSpan is the closed span of one self-decision: from its record to the
// session's next word on how work is done — the next self-decision of that
// session, or a delegation it commanded — or to the session's end, seen as
// the session's record gone quiet.
func (r *SpansReporter) selfSpan(sd SelfDecision, all []Delegation, decided []SelfDecision) (CommanderSpan, bool) {
	end := time.Time{}
	note := func(at time.Time) {
		if end.IsZero() || at.Before(end) {
			end = at
		}
	}
	for _, other := range decided {
		if other.SessionID == sd.SessionID && other.At.After(sd.At) {
			note(other.At)
		}
	}
	for _, d := range all {
		if d.CreatedAt.After(sd.At) {
			for _, sid := range d.CommanderSessions {
				if sid == sd.SessionID {
					note(d.CreatedAt)
				}
			}
		}
	}
	t, have := transcriptOf(r.ClaudeConfigDir, sd.SessionID)
	if end.IsZero() {
		// No next word: the span closes only at the session's end, and an
		// end is only the record gone quiet.
		if !have || t.Last.IsZero() || r.now().Sub(t.Last) < r.quiet() {
			return CommanderSpan{}, false
		}
		end = t.Last
	}
	if end.Before(sd.At) || end.Equal(sd.At) {
		return CommanderSpan{}, false
	}
	s := CommanderSpan{
		Kind:       SpanKindSelf,
		DecisionID: sd.ID,
		Project:    cutRunes(projectOf(sd.Repo), maxStatProject),
		ReasonKind: sd.Kind,
		Source:     SpanSourceReported,
		StartedAt:  sd.At.UTC().Format(time.RFC3339Nano),
		EndedAt:    end.UTC().Format(time.RFC3339Nano),
		ElapsedMs:  end.Sub(sd.At).Milliseconds(),
	}
	if !have {
		s.Source = SpanSourceMissing
		return s, true
	}
	u := usageIn(t, sd.At, end)
	s.InputTokens, s.OutputTokens, s.CacheRead, s.CacheWrite = u.Input, u.Output, u.CacheRead, u.CacheWrite
	s.UserTurns, s.FilesEdited = u.UserTurns, u.FilesEdited
	s.Model = cutRunes(u.model(), maxStatModel)
	return s, true
}

// spansBody is what one upload carries.
type spansBody struct {
	Spans      []CommanderSpan `json:"spans"`
	GateEvents []GateEventRow  `json:"gateEvents"`
}

// Report uploads every closed span and the gate events. A failure is left to
// the next report: upserts make every report complete on its own.
func (r *SpansReporter) Report() error {
	if r.Post == nil {
		return nil
	}
	spans, err := r.Spans()
	if err != nil {
		return err
	}
	events, err := GateEventRows(r.ConfigDir)
	if err != nil {
		return err
	}
	if len(spans) == 0 && len(events) == 0 {
		return nil
	}
	if r.Ready != nil {
		if err := r.Ready(); err != nil {
			return err
		}
	}
	if events == nil {
		events = []GateEventRow{}
	}
	for start := 0; start < len(spans); start += MaxSpansPerPost {
		end := min(start+MaxSpansPerPost, len(spans))
		body, status, err := r.Post.PostWithStatusTimeout(CommanderSpansPath,
			spansBody{Spans: spans[start:end], GateEvents: events}, StatsPostTimeout)
		if err != nil && status == 0 {
			return err
		}
		if status < 200 || status >= 300 {
			return &StatsError{Status: status, Body: cutRunes(string(body), 200)}
		}
	}
	if len(spans) == 0 {
		// The gate events alone still go: the counts they carry are the
		// report's other half.
		body, status, err := r.Post.PostWithStatusTimeout(CommanderSpansPath,
			spansBody{Spans: []CommanderSpan{}, GateEvents: events}, StatsPostTimeout)
		if err != nil && status == 0 {
			return err
		}
		if status < 200 || status >= 300 {
			return &StatsError{Status: status, Body: cutRunes(string(body), 200)}
		}
	}
	return nil
}
