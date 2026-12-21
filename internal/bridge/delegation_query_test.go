package bridge

// delegation:query coverage (ADR 0016): the bridge answers the round stats,
// the commander spans and the attention list where the web asks from, with
// the exact body the old POST carried — and pushes nothing on its own.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
	"github.com/binoctal/open-agents-bridge/internal/delegation/policy"
	"github.com/binoctal/open-agents-bridge/internal/protocol"
	"github.com/binoctal/open-agents-bridge/internal/session"
)

// stubSessions stands in for the bridge's session manager: a query test
// never starts a round, so every method is a refusal or a miss.
type stubSessions struct{}

func (stubSessions) StartDelegatedSession(session.DelegatedSessionSpec) (*session.Session, error) {
	return nil, errors.New("no sessions in a query test")
}
func (stubSessions) Get(string) *session.Session { return nil }
func (stubSessions) Stop(string) error           { return nil }

// stubPolicy decides nothing and installs no hooks: the wiring only needs
// the manager to accept it.
type stubPolicy struct{}

func (stubPolicy) Decide(protocol.PermissionRequest, policy.Scope, string) delegation.Decision {
	return delegation.Decision{}
}

func (stubPolicy) Env(string) []string            { return nil }
func (stubPolicy) Install(string, []string) error { return nil }

// queryBridge is a bridge with just enough of the delegation side wired for
// a query: a real manager on the store, and the two reporters the answers
// are worked out from.
func queryBridge(store *delegation.Store, configDir, claudeDir string) (*Bridge, error) {
	mgr, err := delegation.NewManager(delegation.Options{
		Store:    store,
		Sessions: stubSessions{},
		Engines:  map[string]engine.Engine{"offwire": offWireEngine{}},
		PullConfig: func(context.Context, string, ...string) (*delegation.Config, error) {
			return nil, errors.New("no cloud in a query test")
		},
		Decide: stubPolicy{},
		Hooks:  stubPolicy{},
	})
	if err != nil {
		return nil, err
	}
	b := &Bridge{config: &config.Config{ServerURL: "ws://127.0.0.1:1"}}
	b.delegation = mgr
	b.delegationStats = &delegation.StatsReporter{Store: store}
	b.delegationSpans = &delegation.SpansReporter{Store: store, ConfigDir: configDir, ClaudeConfigDir: claudeDir}
	return b, nil
}

// askQuery hands one delegation:query to the bridge and returns the single
// answer it buffered (the bridge is not connected, so every send buffers).
func askQuery(t *testing.T, b *Bridge, kind string) delegationQueryResult {
	t.Helper()
	b.handleDelegationQuery(Message{
		Type:      "delegation:query",
		Payload:   map[string]any{"correlationId": "corr-q", "kind": kind},
		Timestamp: time.Now().UnixMilli(),
	})
	b.offlineMu.Lock()
	buffered := append([]Message(nil), b.offlineBuf...)
	b.offlineBuf = nil
	b.offlineMu.Unlock()
	if len(buffered) != 1 || buffered[0].Type != "delegation:query_result" {
		t.Fatalf("buffered %d messages, want one delegation:query_result: %+v", len(buffered), buffered)
	}
	blob, err := json.Marshal(buffered[0].Payload)
	if err != nil {
		t.Fatal(err)
	}
	var reply delegationQueryResult
	if err := json.Unmarshal(blob, &reply); err != nil {
		t.Fatalf("the answer is not a query result: %v (%s)", err, blob)
	}
	return reply
}

// queryData marshals the data of one answer, for shape and leak checks.
func queryData(t *testing.T, reply delegationQueryResult) string {
	t.Helper()
	if !reply.OK {
		t.Fatalf("reply = %+v, want ok", reply)
	}
	data, err := json.Marshal(reply.Data)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestDelegationQueryStatsAnswersTheOldPostBody(t *testing.T) {
	store := delegation.NewStore(t.TempDir())
	secret := "SECRET-ANSWER-of-the-round"
	start := time.Now().Add(-2 * time.Minute)
	d := delegation.Delegation{ID: "dl-qa0001", Name: "stats", Project: "acme/app",
		Workspace: "/secret/ws", CreatedAt: start}
	if err := store.Create(d); err != nil {
		t.Fatal(err)
	}
	pass := delegation.VerdictPass
	cost := 0.5
	ended := delegation.Run{DelegationID: d.ID, Number: 1, Role: delegation.RoleImplementer,
		Status: delegation.StatusCompleted, StartedAt: &start, EndedAt: &start,
		FinalMessage: secret, Reason: "SECRET-REASON", Verdict: &pass, Finished: true,
		Usage: &delegation.Usage{InputTokens: 100, OutputTokens: 5, CacheRead: 7, CacheCreation: 3, ContextUsed: 90, CostUSD: &cost, Source: "reported"}}
	open := delegation.Run{DelegationID: d.ID, Number: 2, Role: delegation.RoleAcceptor,
		Status: delegation.StatusRunning, StartedAt: &start}
	for _, run := range []delegation.Run{ended, open} {
		if err := store.SaveRun(run); err != nil {
			t.Fatal(err)
		}
	}
	b, err := queryBridge(store, t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	reply := askQuery(t, b, "stats")
	if reply.CorrelationID != "corr-q" || reply.Kind != "stats" {
		t.Fatalf("reply = %+v", reply)
	}
	data := queryData(t, reply)

	// The shape is the old POST body — {runs: [...]} — and the old upload
	// checks hold on it: every field on the allow-list, nothing free-text.
	if problems, _ := statsBodyLeak(data); len(problems) > 0 {
		t.Fatalf("the answer is not the old body: %v (%s)", problems, data)
	}
	var sent struct {
		Runs []map[string]any `json:"runs"`
	}
	if err := json.Unmarshal([]byte(data), &sent); err != nil {
		t.Fatalf("data %s: %v", data, err)
	}
	if len(sent.Runs) != 2 {
		t.Fatalf("runs = %d, want the ended and the running round", len(sent.Runs))
	}
	if sent.Runs[0]["status"] != "completed" || sent.Runs[1]["status"] != "running" {
		t.Fatalf("runs = %v", sent.Runs)
	}
	for _, leak := range []string{secret, "SECRET-REASON", "/secret/ws"} {
		if strings.Contains(data, leak) {
			t.Fatalf("the answer leaks %q: %s", leak, data)
		}
	}
}

// One answer is one WS frame: past the old upload batch cap the reply keeps
// the newest MaxRunStatsPerPost rows and says so with truncated.
func TestDelegationQueryCapsTheStatsAnswer(t *testing.T) {
	store := delegation.NewStore(t.TempDir())
	d := delegation.Delegation{ID: "dl-qa0005", Name: "cap", Project: "acme/app",
		Workspace: "/secret/ws", CreatedAt: time.Now().Add(-delegation.MaxRunStatsPerPost * time.Minute)}
	if err := store.Create(d); err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-delegation.MaxRunStatsPerPost * time.Minute)
	for i := 0; i <= delegation.MaxRunStatsPerPost; i++ {
		at := base.Add(time.Duration(i) * time.Minute)
		run := delegation.Run{DelegationID: d.ID, Number: i + 1, Role: delegation.RoleImplementer,
			Status: delegation.StatusCompleted, StartedAt: &at, EndedAt: &at, Finished: true,
			Model: fmt.Sprintf("m-%03d", i)}
		if err := store.SaveRun(run); err != nil {
			t.Fatal(err)
		}
	}
	b, err := queryBridge(store, t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	reply := askQuery(t, b, "stats")
	data := queryData(t, reply)

	var sent struct {
		Runs      []map[string]any `json:"runs"`
		Truncated bool             `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(data), &sent); err != nil {
		t.Fatalf("data %s: %v", data, err)
	}
	if len(sent.Runs) != delegation.MaxRunStatsPerPost {
		t.Fatalf("runs = %d, want the cap %d", len(sent.Runs), delegation.MaxRunStatsPerPost)
	}
	if !sent.Truncated || !strings.Contains(data, `"truncated":true`) {
		t.Fatalf("an answer over the cap must carry truncated:true: %s", data)
	}
	kept := map[string]bool{}
	for _, run := range sent.Runs {
		if model, _ := run["model"].(string); model != "" {
			kept[model] = true
		}
	}
	if kept["m-000"] {
		t.Fatalf("the oldest round survived the cap: %s", data)
	}
	for _, want := range []string{"m-001", fmt.Sprintf("m-%03d", delegation.MaxRunStatsPerPost)} {
		if !kept[want] {
			t.Fatalf("the newest rounds must survive the cap; %s missing: %s", want, data)
		}
	}
}

func TestDelegationQuerySpansAnswersTheOldPostBody(t *testing.T) {
	store := delegation.NewStore(t.TempDir())
	configDir := t.TempDir()
	claudeDir := t.TempDir()
	merged := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	if err := store.Create(delegation.Delegation{ID: "dl-qa0002", Name: "spans", SourceRepo: "/work/app",
		Project: "acme/app", CreatedAt: merged.Add(-2 * time.Hour), MergedAt: &merged,
		CommanderSessions: []string{"sess-q"}}); err != nil {
		t.Fatal(err)
	}
	// The transcript of the commander session, inside the span: one reply
	// with usage and an edit, one person's turn — and secrets none of which
	// may reach the answer.
	dir := filepath.Join(claudeDir, "projects", "-work-app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	at := func(h, m int) string { return time.Date(2026, 12, 5, h, m, 0, 0, time.UTC).Format(time.RFC3339) }
	transcript := strings.Join([]string{
		`{"type":"assistant","timestamp":"` + at(10, 30) + `","message":{"model":"glm-5.3","usage":{"input_tokens":100,"output_tokens":10,"cache_read_input_tokens":5,"cache_creation_input_tokens":3},"content":[{"type":"tool_use","name":"Edit"}]}}`,
		`{"type":"user","timestamp":"` + at(10, 40) + `","message":{"role":"user","content":"改一下那行"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "sess-q.jsonl"), []byte(transcript), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := delegation.RecordSelfDecision(configDir, "sess-q", "/work/app", "small", "秘密说明文字"); err != nil {
		t.Fatal(err)
	}
	if err := delegation.CountUndeclaredEdit(configDir, "acme/app", merged); err != nil {
		t.Fatal(err)
	}
	b, err := queryBridge(store, configDir, claudeDir)
	if err != nil {
		t.Fatal(err)
	}

	reply := askQuery(t, b, "spans")
	if reply.CorrelationID != "corr-q" || reply.Kind != "spans" {
		t.Fatalf("reply = %+v", reply)
	}
	data := queryData(t, reply)

	// The shape is the old POST body: spans and gate events, numbers and
	// labels only.
	var sent delegation.SpansSnapshot
	if err := json.Unmarshal([]byte(data), &sent); err != nil {
		t.Fatalf("data %s: %v", data, err)
	}
	if len(sent.Spans) != 1 || sent.Spans[0].DelegationID != "dl-qa0002" {
		t.Fatalf("spans = %+v", sent.Spans)
	}
	if sent.Spans[0].InputTokens != 100 || sent.Spans[0].OutputTokens != 10 ||
		sent.Spans[0].CacheRead != 5 || sent.Spans[0].CacheWrite != 3 ||
		sent.Spans[0].UserTurns != 1 || sent.Spans[0].FilesEdited != 1 || sent.Spans[0].Model != "glm-5.3" {
		t.Fatalf("span = %+v", sent.Spans[0])
	}
	if len(sent.GateEvents) != 1 || sent.GateEvents[0].Project != "acme/app" || sent.GateEvents[0].UndeclaredEdits != 1 {
		t.Fatalf("gate events = %+v", sent.GateEvents)
	}
	for _, leak := range []string{"秘密说明文字", "/work/app", "sess-q", "改一下那行"} {
		if strings.Contains(data, leak) {
			t.Fatalf("the answer leaks %q: %s", leak, data)
		}
	}
}

func TestDelegationQueryAttentionAnswersTheOldPostBody(t *testing.T) {
	store := delegation.NewStore(t.TempDir())
	end := time.Date(2026, 12, 5, 10, 3, 0, 0, time.UTC)
	d := delegation.Delegation{ID: "dl-qa0003", Name: "attention", Title: "修登录", CreatedAt: end.Add(-time.Hour)}
	if err := store.Create(d); err != nil {
		t.Fatal(err)
	}
	escalated := delegation.Run{DelegationID: d.ID, Number: 1, Role: delegation.RoleImplementer,
		Status: delegation.StatusCompleted, Finished: true, EndedAt: &end,
		Escalations: []delegation.Escalation{{ID: "Q1", Question: "用哪个库？"}}}
	if err := store.SaveRun(escalated); err != nil {
		t.Fatal(err)
	}
	b, err := queryBridge(store, t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	reply := askQuery(t, b, "attention")
	if reply.CorrelationID != "corr-q" || reply.Kind != "attention" {
		t.Fatalf("reply = %+v", reply)
	}
	data := queryData(t, reply)

	// The shape is the old POST body: {items: [...]}, with the reason and
	// since when — never the question itself.
	var sent struct {
		Items []delegation.AttentionItem `json:"items"`
	}
	if err := json.Unmarshal([]byte(data), &sent); err != nil {
		t.Fatalf("data %s: %v", data, err)
	}
	if len(sent.Items) != 1 {
		t.Fatalf("items = %+v", sent.Items)
	}
	item := sent.Items[0]
	if item.DelegationID != d.ID || item.Reason != delegation.AttentionEscalation ||
		item.Since != end.Format(time.RFC3339) || item.Title != "修登录" {
		t.Fatalf("item = %+v", item)
	}
	if strings.Contains(data, "用哪个库") {
		t.Fatalf("the answer leaks the escalation question: %s", data)
	}
}

func TestDelegationQueryUnknownKindRefuses(t *testing.T) {
	store := delegation.NewStore(t.TempDir())
	b, err := queryBridge(store, t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	reply := askQuery(t, b, "mystery")
	if reply.OK || reply.Error != "unknown_kind" || reply.Data != nil || reply.Kind != "mystery" {
		t.Fatalf("reply = %+v, want ok:false with unknown_kind", reply)
	}
	if reply.CorrelationID != "corr-q" {
		t.Fatalf("reply = %+v, want the correlationId echoed", reply)
	}
}

func TestDelegationQueryWithoutTheManagerRefuses(t *testing.T) {
	// A bridge run whose delegation side could not be wired answers no
	// numbers instead of hanging the page.
	b := &Bridge{config: &config.Config{ServerURL: "ws://127.0.0.1:1"}}
	reply := askQuery(t, b, "stats")
	if reply.OK || reply.Error != "no_delegation" {
		t.Fatalf("reply = %+v, want ok:false with no_delegation", reply)
	}
}

func TestDelegationQueryWithoutACorrelationIdRefuses(t *testing.T) {
	store := delegation.NewStore(t.TempDir())
	b, err := queryBridge(store, t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b.handleDelegationQuery(Message{
		Type:      "delegation:query",
		Payload:   map[string]any{"kind": "stats"},
		Timestamp: time.Now().UnixMilli(),
	})
	b.offlineMu.Lock()
	buffered := append([]Message(nil), b.offlineBuf...)
	b.offlineBuf = nil
	b.offlineMu.Unlock()
	if len(buffered) != 1 || buffered[0].Type != "delegation:query_result" {
		t.Fatalf("buffered %d messages, want one refusal", len(buffered))
	}
	blob, _ := json.Marshal(buffered[0].Payload)
	var reply delegationQueryResult
	if err := json.Unmarshal(blob, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.OK || !strings.HasPrefix(reply.Error, "INTERNAL") {
		t.Fatalf("reply = %+v, want a wire-level refusal", reply)
	}
}

// The bridge starts with a delegation manager and something to say — ended
// rounds, a closed span, a delegation that waits — and none of it may reach
// the cloud on its own (ADR 0016): the old first reports went out at once on
// start and the tick then repeated them every attentionInterval (60s). This
// watch covers the immediate reports; the tick's code is gone with the loop
// that carried it.
func TestAStartedBridgeUploadsNoDelegationReports(t *testing.T) {
	useOffWireEngine(t)
	sink := newReplaySink(t)
	script := filepath.Join(t.TempDir(), "script.jsonl")
	offWireWriteScript(t, script, nil)
	b := startReplayBridgeWith(t, sink, script, 1, func(home string) {
		store := delegation.NewStore(config.ConfigDir())
		merged := time.Now().Add(-time.Hour)
		escalated := time.Now().Add(-30 * time.Minute)
		if err := store.Create(delegation.Delegation{ID: "dl-qa0004", Name: "seed", Project: "acme/app",
			CreatedAt: merged.Add(-2 * time.Hour), MergedAt: &merged}); err != nil {
			t.Fatalf("seed the store: %v", err)
		}
		seed := []delegation.Run{
			{DelegationID: "dl-qa0004", Number: 1, Role: delegation.RoleImplementer,
				Status: delegation.StatusCompleted, Finished: true, EndedAt: &escalated,
				Escalations: []delegation.Escalation{{ID: "Q1", Question: "用哪个库？"}}},
		}
		for _, run := range seed {
			if err := store.SaveRun(run); err != nil {
				t.Fatalf("seed a round: %v", err)
			}
		}
	})
	if b.delegation == nil || b.delegationStats == nil || b.delegationSpans == nil {
		t.Fatalf("the delegation side is not wired: manager %v stats %v spans %v",
			b.delegation != nil, b.delegationStats != nil, b.delegationSpans != nil)
	}

	// The old reports (a Backfill of every ended round, the spans, the
	// attention list) left in the first moments of a start.
	time.Sleep(2 * time.Second)
	for _, rec := range sink.httpSnapshot() {
		switch rec.Path {
		case "/api/bridge/delegation-runs", "/api/bridge/delegation-commander-spans", "/api/bridge/delegation-attention":
			t.Errorf("a started bridge reported on its own to %s (ADR 0016): %.120s", rec.Path, rec.Body)
		}
	}
}
