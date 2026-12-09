package delegation

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The commander spans (ADR 0011): the usage of a commander's Claude Code
// session records, summed over the closed stretch of a delegation or a
// self-decision, answered as numbers only (ADR 0016: on demand, never
// pushed).

// writeTranscript writes one session record below a Claude Code
// configuration directory, in the projects layout, and answers the
// directory. A line may be as long as a web tool's answer.
func writeTranscript(t *testing.T, claudeDir, sessionID string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(claudeDir, "projects", "-work-app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, sessionID+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// ts is the transcript line of one assistant reply.
func assistantLine(at time.Time, model string, in, out, cacheRead, cacheWrite int64, edits ...string) string {
	blocks := "["
	for i, name := range edits {
		if i > 0 {
			blocks += ","
		}
		blocks += `{"type":"tool_use","name":"` + name + `"}`
	}
	blocks += "]"
	return `{"type":"assistant","timestamp":"` + at.Format(time.RFC3339) + `","message":{"model":"` + model +
		`","usage":{"input_tokens":` + itoa(in) + `,"output_tokens":` + itoa(out) +
		`,"cache_read_input_tokens":` + itoa(cacheRead) + `,"cache_creation_input_tokens":` + itoa(cacheWrite) +
		`},"content":` + blocks + `}}`
}

// userLine is the transcript line of a person's turn; with a tool result it
// is the return of a tool, which counts as no turn.
func userLine(at time.Time, content string) string {
	return `{"type":"user","timestamp":"` + at.Format(time.RFC3339) + `","message":{"role":"user","content":` + content + `}}`
}

func itoa(v int64) string {
	data, _ := json.Marshal(v)
	return string(data)
}

func spanAt(h, m int) time.Time {
	return time.Date(2026, 12, 5, h, m, 0, 0, time.UTC)
}

// One delegation span: the usage of the commander sessions inside the
// delegation's stretch, added up; nothing of the content travels.
func TestDelegationSpanSumsTheCommanderSessions(t *testing.T) {
	store := NewStore(t.TempDir())
	configDir := t.TempDir()
	claudeDir := t.TempDir()
	merged := spanAt(12, 0)
	d := Delegation{ID: "dl-a1b2c3", Name: "demo", SourceRepo: "/work/app", Project: "acme/app",
		Workspace: "/secret/ws", CreatedAt: spanAt(10, 0), MergedAt: &merged,
		CommanderSessions: []string{"sess-1", "sess-2"}}
	if err := store.Create(d); err != nil {
		t.Fatal(err)
	}
	writeTranscript(t, claudeDir, "sess-1",
		// Before the delegation: not counted.
		assistantLine(spanAt(9, 0), "old-model", 999, 999, 0, 0),
		// Inside: usage, an edit, a person's turn.
		assistantLine(spanAt(10, 30), "glm-5.3", 100, 10, 5, 3, "Edit"),
		userLine(spanAt(10, 40), `"改一下那行"`),
		userLine(spanAt(10, 41), `[{"type":"tool_result","content":"ok"}]`),
		assistantLine(spanAt(11, 0), "glm-5.3", 50, 20, 0, 0, "Write", "Edit"),
		// After the merge: not counted.
		assistantLine(spanAt(12, 30), "later", 1, 1, 1, 1),
	)
	// A line no reader could miss: a web tool's answer on one line.
	writeTranscript(t, claudeDir, "sess-2",
		assistantLine(spanAt(11, 30), "glm-5.3", 10, 5, 0, 0),
		`{"type":"assistant","timestamp":"`+spanAt(11, 40).Format(time.RFC3339)+`","message":{"model":"glm-5.3","usage":{"input_tokens":1,"output_tokens":`+itoa(int64(len(strings.Repeat("x", 2<<20))))+`,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"content":[{"type":"tool_use","name":"WebRead"}]},"webResult":"`+strings.Repeat("x", 2<<20)+`"}`,
		"{not json at all",
	)

	r := &SpansReporter{Store: store, ConfigDir: configDir, ClaudeConfigDir: claudeDir}
	spans, err := r.Spans()
	if err != nil || len(spans) != 1 {
		t.Fatalf("spans = %+v %v", spans, err)
	}
	s := spans[0]
	if s.Kind != SpanKindDelegation || s.DelegationID != "dl-a1b2c3" || s.Source != SpanSourceReported {
		t.Fatalf("span = %+v", s)
	}
	if s.InputTokens != 161 || s.OutputTokens != 35+(2<<20) || s.CacheRead != 5 || s.CacheWrite != 3 {
		t.Fatalf("usage = %+v", s)
	}
	if s.UserTurns != 1 || s.FilesEdited != 3 {
		t.Fatalf("turns %d files %d", s.UserTurns, s.FilesEdited)
	}
	if s.Model != "glm-5.3" {
		t.Fatalf("model = %q", s.Model)
	}
	if s.ElapsedMs != merged.Sub(d.CreatedAt).Milliseconds() {
		t.Fatalf("elapsed = %d", s.ElapsedMs)
	}
	blob, _ := json.Marshal(s)
	for _, leak := range []string{"/secret/ws", "/work/app", "改一下那行"} {
		if strings.Contains(string(blob), leak) {
			t.Fatalf("span leaks %q: %s", leak, blob)
		}
	}
}

// A delegation still open has no span; one whose record cannot be found says
// missing with zeros, never an estimate.
func TestDelegationSpanWaitsForClosureAndSaysMissing(t *testing.T) {
	store := NewStore(t.TempDir())
	open := Delegation{ID: "dl-open01", Name: "open", SourceRepo: "/work/app", CreatedAt: spanAt(10, 0), CommanderSessions: []string{"s"}}
	if err := store.Create(open); err != nil {
		t.Fatal(err)
	}
	at := spanAt(11, 0)
	closed := Delegation{ID: "dl-close1", Name: "closed", SourceRepo: "/work/app", CreatedAt: spanAt(10, 0),
		ArchivedAt: &at, CommanderSessions: []string{"no-such-session"}}
	if err := store.Create(closed); err != nil {
		t.Fatal(err)
	}
	r := &SpansReporter{Store: store, ConfigDir: t.TempDir(), ClaudeConfigDir: t.TempDir()}
	spans, err := r.Spans()
	if err != nil || len(spans) != 1 {
		t.Fatalf("spans = %+v %v", spans, err)
	}
	s := spans[0]
	if s.DelegationID != "dl-close1" || s.Source != SpanSourceMissing || s.InputTokens != 0 || s.OutputTokens != 0 {
		t.Fatalf("span = %+v", s)
	}
	// A delegation without any session id reads as missing too.
	noSessions := closed
	noSessions.ID = "dl-noses2"
	noSessions.CommanderSessions = nil
	if err := store.Create(noSessions); err != nil {
		t.Fatal(err)
	}
	spans, _ = r.Spans()
	if len(spans) != 2 {
		t.Fatalf("spans = %+v", spans)
	}
	for _, s := range spans {
		if s.Source != SpanSourceMissing {
			t.Fatalf("span = %+v", s)
		}
	}
}

// A self-decision closes at the session's next word on the work, or at its
// record gone quiet; until then there is no span.
func TestSelfSpanClosesAtTheNextWordOrTheQuietEnd(t *testing.T) {
	configDir := t.TempDir()
	claudeDir := t.TempDir()
	first, err := RecordSelfDecision(configDir, "sess-1", "/work/app", "small", "改一行注释的事")
	if err != nil {
		t.Fatal(err)
	}
	// The decision's At is now; move it where the fixture lives.
	all, _ := SelfDecisionsOf(configDir)
	all[0].At = spanAt(10, 0)
	if err := os.WriteFile(filepath.Join(configDir, selfDecisionsFile), spansJSON(all), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTranscript(t, claudeDir, "sess-1",
		assistantLine(spanAt(10, 30), "glm-5.3", 40, 4, 0, 0),
		assistantLine(spanAt(11, 30), "glm-5.3", 60, 6, 0, 0),
	)

	// Quiet shorter than the silence: no span yet.
	quiet := time.Hour
	r := &SpansReporter{Store: NewStore(configDir), ConfigDir: configDir, ClaudeConfigDir: claudeDir,
		Now: func() time.Time { return spanAt(12, 0) }, Quiet: &quiet}
	if spans, _ := r.Spans(); len(spans) != 0 {
		t.Fatalf("a live session made a span: %+v", spans)
	}

	// Quiet passed: the span ends at the record's last line.
	r.Now = func() time.Time { return spanAt(14, 0) }
	spans, err := r.Spans()
	if err != nil || len(spans) != 1 {
		t.Fatalf("spans = %+v %v", spans, err)
	}
	if spans[0].DecisionID != first.ID || spans[0].Kind != SpanKindSelf || spans[0].ReasonKind != "small" {
		t.Fatalf("span = %+v", spans[0])
	}
	if spans[0].InputTokens != 100 || spans[0].OutputTokens != 10 {
		t.Fatalf("usage = %+v", spans[0])
	}

	// The session's next word closes the span there instead, cutting what
	// falls outside.
	next, err := RecordSelfDecision(configDir, "sess-1", "/work/other", "discussion", "换个说法")
	if err != nil {
		t.Fatal(err)
	}
	all, _ = SelfDecisionsOf(configDir)
	for i := range all {
		if all[i].ID == next.ID {
			all[i].At = spanAt(11, 0)
		}
	}
	if err := os.WriteFile(filepath.Join(configDir, selfDecisionsFile), spansJSON(all), 0o644); err != nil {
		t.Fatal(err)
	}
	spans, _ = r.Spans()
	if len(spans) != 2 {
		t.Fatalf("spans = %+v", spans)
	}
	for _, s := range spans {
		if s.DecisionID == first.ID && (s.EndedAt != spanAt(11, 0).Format(time.RFC3339Nano) || s.InputTokens != 40) {
			t.Fatalf("the first span did not close at the next word: %+v", s)
		}
	}
}

func spansJSON(v any) []byte {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		panic(err)
	}
	return append(data, '\n')
}

// The snapshot carries the spans and the gate events, in the shape the old
// POST body had, with no free text anywhere in it (ADR 0016: asked for, not
// pushed).
func TestSpansSnapshotCarriesSpansAndGateEvents(t *testing.T) {
	store := NewStore(t.TempDir())
	configDir := t.TempDir()
	claudeDir := t.TempDir()
	merged := spanAt(12, 0)
	if err := store.Create(Delegation{ID: "dl-a1b2c3", Name: "demo", SourceRepo: "/work/app", Project: "acme/app",
		CreatedAt: spanAt(10, 0), MergedAt: &merged, CommanderSessions: []string{"sess-1"}}); err != nil {
		t.Fatal(err)
	}
	writeTranscript(t, claudeDir, "sess-1",
		assistantLine(spanAt(10, 30), "glm-5.3", 100, 10, 0, 0, "Edit"),
		userLine(spanAt(10, 40), `"改"`),
	)
	if _, err := RecordSelfDecision(configDir, "sess-1", "/work/app", "small", "秘密说明文字"); err != nil {
		t.Fatal(err)
	}
	// The decision came after the delegation: its stretch is still open.
	if all, _ := SelfDecisionsOf(configDir); len(all) == 1 {
		all[0].At = spanAt(13, 0)
		if err := os.WriteFile(filepath.Join(configDir, selfDecisionsFile), spansJSON(all), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := CountUndeclaredEdit(configDir, "acme/app", spanAt(13, 0)); err != nil {
		t.Fatal(err)
	}
	if err := CountUndeclaredEdit(configDir, "acme/app", spanAt(13, 30)); err != nil {
		t.Fatal(err)
	}

	r := &SpansReporter{Store: store, ConfigDir: configDir, ClaudeConfigDir: claudeDir,
		Now: func() time.Time { return spanAt(14, 0) }}
	// The decision is still live: only the delegation span goes, with the
	// gate events.
	snap, err := r.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var sent SpansSnapshot
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatalf("body %s: %v", body, err)
	}
	if len(sent.Spans) != 1 || sent.Spans[0].DelegationID != "dl-a1b2c3" {
		t.Fatalf("spans = %+v", sent.Spans)
	}
	if len(sent.GateEvents) != 1 || sent.GateEvents[0] != (GateEventRow{Date: "2026-12-05", Project: "acme/app", UndeclaredEdits: 2}) {
		t.Fatalf("gate events = %+v", sent.GateEvents)
	}
	for _, leak := range []string{"秘密说明文字", "/work/app", "sess-1"} {
		if strings.Contains(string(body), leak) {
			t.Fatalf("the snapshot leaks %q: %s", leak, body)
		}
	}

	// An empty machine answers with empty lists, never nulls.
	empty := &SpansReporter{Store: NewStore(t.TempDir()), ConfigDir: t.TempDir(), ClaudeConfigDir: t.TempDir()}
	emptySnap, err := empty.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	emptyBody, _ := json.Marshal(emptySnap)
	if string(emptyBody) != `{"spans":[],"gateEvents":[]}` {
		t.Fatalf("an empty machine answered %s", emptyBody)
	}
}

// One answer is one WS frame, not the batches the uploads went in: past
// MaxSpansPerPost rows — of spans or of gate events — the answer keeps the
// newest and says so.
func TestSpansSnapshotTruncatesToTheNewestRows(t *testing.T) {
	store := NewStore(t.TempDir())
	configDir := t.TempDir()
	base := spanAt(9, 0)
	for i := 0; i <= MaxSpansPerPost; i++ {
		at := base.Add(time.Duration(i) * time.Minute)
		merged := at.Add(time.Minute)
		if err := store.Create(Delegation{ID: fmt.Sprintf("dl-q%05d", i), Name: "cap",
			Project: "acme/app", CreatedAt: at, MergedAt: &merged}); err != nil {
			t.Fatal(err)
		}
	}
	rows := make([]GateEventRow, 0, MaxSpansPerPost+1)
	for i := 0; i <= MaxSpansPerPost; i++ {
		rows = append(rows, GateEventRow{Date: base.AddDate(0, 0, i).Format("2006-01-02"),
			Project: "acme/app", UndeclaredEdits: 1})
	}
	data, err := marshalGateEventRows(rows)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, gateEventsFile), data, 0o644); err != nil {
		t.Fatal(err)
	}

	r := &SpansReporter{Store: store, ConfigDir: configDir, ClaudeConfigDir: t.TempDir()}
	snap, err := r.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Spans) != MaxSpansPerPost || len(snap.GateEvents) != MaxSpansPerPost {
		t.Fatalf("spans = %d, gate events = %d, want the cap %d on both",
			len(snap.Spans), len(snap.GateEvents), MaxSpansPerPost)
	}
	if !snap.Truncated {
		t.Fatal("an answer over the cap must say truncated")
	}
	spansOf := map[string]bool{}
	for _, s := range snap.Spans {
		spansOf[s.DelegationID] = true
	}
	if spansOf["dl-q00000"] {
		t.Fatal("the oldest span survived the cap")
	}
	for _, want := range []string{"dl-q00001", fmt.Sprintf("dl-q%05d", MaxSpansPerPost)} {
		if !spansOf[want] {
			t.Fatalf("the newest spans must survive the cap; %s missing", want)
		}
	}
	dates := map[string]bool{}
	for _, row := range snap.GateEvents {
		dates[row.Date] = true
	}
	if dates[rows[0].Date] {
		t.Fatal("the oldest gate events survived the cap")
	}
	if !dates[rows[MaxSpansPerPost].Date] {
		t.Fatal("the newest gate events must survive the cap")
	}
	if body, _ := json.Marshal(snap); !strings.Contains(string(body), `"truncated":true`) {
		t.Fatalf("the wire carries truncated: %s", body)
	}
}
