package delegation

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakePoster struct {
	mu     sync.Mutex
	status int
	bodies []string
}

func (f *fakePoster) PostWithStatusTimeout(path string, body any, _ time.Duration) ([]byte, int, error) {
	data, _ := json.Marshal(body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bodies = append(f.bodies, path+" "+string(data))
	return []byte(`{}`), f.status, nil
}

func statsRig(t *testing.T) (*Store, Delegation) {
	t.Helper()
	store := NewStore(t.TempDir())
	d := Delegation{ID: "dl-abc123", Name: "checkout", Workspace: "/secret/ws", CreatedAt: time.Now()}
	if err := store.Create(d); err != nil {
		t.Fatal(err)
	}
	return store, d
}

func TestStatFromRunCarriesNumbersNeverContent(t *testing.T) {
	_, d := statsRig(t)
	pass := VerdictPass
	cost := 0.12
	start := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	run := Run{
		DelegationID: d.ID, Number: 2, Role: RoleAcceptor, Status: StatusCompleted,
		Source: &Source{Kind: "cloud", SessionID: "s", GrantID: "g"}, Session: "fresh", Model: "glm-5.3",
		StartedAt: &start, EndedAt: &start, ElapsedMs: 1000, LimitMs: 60000,
		FinalMessage: "SECRET ANSWER", FilesChanged: []string{"secret.go"}, Reason: "SECRET REASON",
		FilesChangedCount: 1, CommandsDeniedCount: 2, Verdict: &pass, Finished: true,
		Usage: &Usage{InputTokens: 10, OutputTokens: 5, CacheRead: 100, CacheCreation: 7, ContextUsed: 30, CostUSD: &cost, Source: "reported"},
	}
	st, ok := StatFromRun(d, run)
	if !ok {
		t.Fatal("an ended round must produce a stat")
	}
	blob, _ := json.Marshal(st)
	for _, leak := range []string{"SECRET", "secret.go", "/secret/ws"} {
		if strings.Contains(string(blob), leak) {
			t.Fatalf("stat leaks %q: %s", leak, blob)
		}
	}
	if st.Source != "cloud" || st.Verdict != "PASS" || st.Usage.CacheWrite != 7 || *st.Usage.CostUSD != 0.12 {
		t.Fatalf("stat fields wrong: %s", blob)
	}

	run.Finished = false
	run.Status = StatusRunning
	if _, ok := StatFromRun(d, run); ok {
		t.Fatal("an open round must not be sent")
	}
}

// ADR 0007: how clear the briefs were travels with each round's numbers.
func TestStatFromRunCarriesTheBriefClarity(t *testing.T) {
	_, d := statsRig(t)
	d.BriefRefusals = 3
	fail := VerdictFail
	run := Run{DelegationID: d.ID, Number: 4, Role: RoleAcceptor, Status: StatusCompleted, Finished: true, Verdict: &fail,
		Criteria: []Criterion{{ID: "C1", Status: CriterionMet}, {ID: "C2", Status: CriterionUnverifiable}, {ID: "C3", Status: CriterionUnverifiable}}}
	st, _ := StatFromRun(d, run)
	if st.UnverifiableCount != 2 || st.BriefRefusals != 3 || st.Readback || st.EscalationCount != 0 {
		t.Fatalf("stat = %+v", st)
	}
	rb := Run{DelegationID: d.ID, Number: 1, Role: RoleImplementer, Status: StatusCompleted, Finished: true, Readback: true,
		Escalations: []Escalation{{ID: "Q1"}, {ID: "Q2"}}}
	st, _ = StatFromRun(d, rb)
	if !st.Readback || st.EscalationCount != 2 {
		t.Fatalf("readback stat = %+v", st)
	}
}

func TestOldRecordUsageIsMarkedEstimated(t *testing.T) {
	_, d := statsRig(t)
	run := Run{DelegationID: d.ID, Number: 1, Role: RoleImplementer, Status: StatusCompleted, Finished: true,
		Usage: &Usage{InputTokens: 349, OutputTokens: 12956}}
	st, _ := StatFromRun(d, run)
	if st.Usage.Source != "estimated" {
		t.Fatalf("a record without a source must be estimated, got %q", st.Usage.Source)
	}
}

func TestReporterSyncsEndedRoundsAndBatches(t *testing.T) {
	store, d := statsRig(t)
	for n := 1; n <= MaxRunStatsPerPost+1; n++ {
		if err := store.SaveRun(Run{DelegationID: d.ID, Number: n, Role: RoleImplementer, Status: StatusCompleted, Finished: true}); err != nil {
			t.Fatal(err)
		}
	}
	// An open round is held back.
	_ = store.SaveRun(Run{DelegationID: d.ID, Number: MaxRunStatsPerPost + 2, Role: RoleReviewer, Status: StatusRunning})
	post := &fakePoster{status: 200}
	r := &StatsReporter{Store: store, Post: post}
	if err := r.Sync(d.ID); err != nil {
		t.Fatal(err)
	}
	if len(post.bodies) != 2 {
		t.Fatalf("want 2 posts (cap %d), got %d", MaxRunStatsPerPost, len(post.bodies))
	}
	if !strings.HasPrefix(post.bodies[0], RunStatsPath+" ") || strings.Contains(strings.Join(post.bodies, ""), `"status":"running"`) {
		t.Fatalf("unexpected upload: %.200s", post.bodies[0])
	}
}

func TestReporterSaysWhenTheCloudRefuses(t *testing.T) {
	store, d := statsRig(t)
	_ = store.SaveRun(Run{DelegationID: d.ID, Number: 1, Role: RoleImplementer, Status: StatusFailed, Finished: true})
	r := &StatsReporter{Store: store, Post: &fakePoster{status: 403}}
	err := r.Backfill()
	if se, ok := err.(*StatsError); !ok || se.Status != 403 {
		t.Fatalf("want a StatsError 403, got %v", err)
	}
}

func TestStatCarriesTheProjectAndOldRecordsGetOne(t *testing.T) {
	store, d := statsRig(t)
	run := Run{DelegationID: d.ID, Number: 1, Role: RoleImplementer, Status: StatusCompleted, Finished: true}
	if err := store.SaveRun(run); err != nil {
		t.Fatal(err)
	}
	d.Project = "acme/web"
	if st, _ := StatFromRun(d, run); st.Project != "acme/web" {
		t.Fatalf("project not carried: %q", st.Project)
	}

	old := projectOf
	t.Cleanup(func() { projectOf = old })
	projectOf = func(repo string) string { return "from:" + repo }
	d.Project, d.SourceRepo = "", "/src/web"
	r := &StatsReporter{Store: store, Post: &fakePoster{status: 200}}
	stats, err := r.statsOf(d)
	if err != nil || len(stats) != 1 || stats[0].Project != "from:/src/web" {
		t.Fatalf("old record must get a project from its source repo: %+v %v", stats, err)
	}
}

// The title is what people read the delegation by, so it travels with the
// numbers; a delegation from before titles sends none.
func TestStatCarriesTheTitle(t *testing.T) {
	_, d := statsRig(t)
	start := time.Now()
	run := Run{DelegationID: d.ID, Number: 1, Role: RoleImplementer, Status: StatusCompleted, StartedAt: &start, EndedAt: &start, Finished: true}
	if st, _ := StatFromRun(d, run); st.DelegationTitle != "" {
		t.Fatalf("an untitled delegation sent title %q", st.DelegationTitle)
	}
	d.Title = "待办加优先级和截止日期"
	st, _ := StatFromRun(d, run)
	if st.DelegationTitle != d.Title || st.DelegationName != "checkout" {
		t.Fatalf("stat = %+v; want the title next to the name", st)
	}
	if blob, _ := json.Marshal(st); !strings.Contains(string(blob), `"delegationTitle":"待办加优先级和截止日期"`) {
		t.Fatalf("the title is not on the wire: %s", blob)
	}
}

func TestNormalizeTitleKeepsOneShortLine(t *testing.T) {
	long := strings.Repeat("长", TitleMaxRunes+5)
	for in, want := range map[string]string{
		"":                        "",
		"  待办\n加 优先级\t ":          "待办 加 优先级",
		long:                      strings.Repeat("长", TitleMaxRunes),
		"Fix login redirect loop": "Fix login redirect loop",
	} {
		if got := NormalizeTitle(in); got != want {
			t.Errorf("NormalizeTitle(%q) = %q, want %q", in, got, want)
		}
	}
}
