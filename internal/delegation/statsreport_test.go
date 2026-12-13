package delegation

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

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

// ADR 0016: nothing is uploaded anymore — RunStats works out the same rows
// the old uploads carried, and the answer shape stays {runs: [...]}.
func TestRunStatsCarriesEveryEndedAndOpenRound(t *testing.T) {
	store, d := statsRig(t)
	for n := 1; n <= 3; n++ {
		if err := store.SaveRun(Run{DelegationID: d.ID, Number: n, Role: RoleImplementer, Status: StatusCompleted, Finished: true}); err != nil {
			t.Fatal(err)
		}
	}
	// A round under way travels too, as running — the old uploads sent it in
	// a post of its own; one answer carries both kinds now.
	start := time.Now().Add(-90 * time.Second)
	if err := store.SaveRun(Run{DelegationID: d.ID, Number: 4, Role: RoleReviewer, Status: StatusRunning, StartedAt: &start, LimitMs: 600000}); err != nil {
		t.Fatal(err)
	}
	r := &StatsReporter{Store: store}
	snap, err := r.RunStats()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Runs) != 4 {
		t.Fatalf("stats = %d rows, want the 3 ended and the 1 running", len(snap.Runs))
	}
	body, _ := json.Marshal(snap)
	for _, want := range []string{`"runs":[`, `"status":"completed"`, `"status":"running"`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("the answer body lost %s: %s", want, body)
		}
	}
	// Under the cap the body stays the old POST shape: no truncated field.
	if snap.Truncated || strings.Contains(string(body), "truncated") {
		t.Fatalf("an answer under the cap must not say truncated: %s", body)
	}
}

// An empty machine answers with an empty list, never a null.
func TestRunStatsOfAnEmptyMachineIsEmpty(t *testing.T) {
	r := &StatsReporter{Store: NewStore(t.TempDir())}
	snap, err := r.RunStats()
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(snap)
	if string(body) != `{"runs":[]}` {
		t.Fatalf("body = %s, want an empty list", body)
	}
}

// One answer is one WS frame, not the batches the uploads went in: past
// MaxRunStatsPerPost rows the answer keeps the newest and says so.
func TestRunStatsTruncatesToTheNewestRows(t *testing.T) {
	store, d := statsRig(t)
	base := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	for i := 0; i <= MaxRunStatsPerPost; i++ {
		at := base.Add(time.Duration(i) * time.Minute)
		run := Run{DelegationID: d.ID, Number: i + 1, Role: RoleImplementer, Status: StatusCompleted,
			StartedAt: &at, EndedAt: &at, Finished: true, Model: fmt.Sprintf("m-%03d", i)}
		if err := store.SaveRun(run); err != nil {
			t.Fatal(err)
		}
	}
	r := &StatsReporter{Store: store}
	snap, err := r.RunStats()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Runs) != MaxRunStatsPerPost {
		t.Fatalf("runs = %d, want the cap %d", len(snap.Runs), MaxRunStatsPerPost)
	}
	if !snap.Truncated {
		t.Fatal("an answer over the cap must say truncated")
	}
	kept := map[string]bool{}
	for _, st := range snap.Runs {
		kept[st.Model] = true
	}
	if kept["m-000"] {
		t.Fatal("the oldest round survived the cap")
	}
	for _, want := range []string{"m-001", fmt.Sprintf("m-%03d", MaxRunStatsPerPost)} {
		if !kept[want] {
			t.Fatalf("the newest rounds must survive the cap; %s missing: %+v", want, snap.Runs)
		}
	}
	if body, _ := json.Marshal(snap); !strings.Contains(string(body), `"truncated":true`) {
		t.Fatalf("the wire carries truncated: %s", body)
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
	r := &StatsReporter{Store: store}
	stats, _, err := r.statsOf(d)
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

// The group is what the web groups the rows by; it is normalized like the
// record keeps it, and a delegation without one sends no field at all.
func TestStatCarriesTheGroupWhenThereIsOne(t *testing.T) {
	_, d := statsRig(t)
	start := time.Now()
	ended := Run{DelegationID: d.ID, Number: 1, Role: RoleImplementer, Status: StatusCompleted, StartedAt: &start, EndedAt: &start, Finished: true}
	open := Run{DelegationID: d.ID, Number: 2, Role: RoleImplementer, Status: StatusRunning, StartedAt: &start}

	st, _ := StatFromRun(d, ended)
	if blob, _ := json.Marshal(st); strings.Contains(string(blob), "delegationGroup") {
		t.Fatalf("a groupless delegation sent a group: %s", blob)
	}
	openStat, ok := StatOfOpenRun(d, open, time.Now())
	if !ok {
		t.Fatal("an open round made no stat")
	}
	if blob, _ := json.Marshal(openStat); strings.Contains(string(blob), "delegationGroup") {
		t.Fatalf("a groupless open row sent a group: %s", blob)
	}

	d.Group = "  日志\n改进  "
	st, _ = StatFromRun(d, ended)
	if st.DelegationGroup != "日志 改进" {
		t.Fatalf("ended stat group = %q", st.DelegationGroup)
	}
	if blob, _ := json.Marshal(st); !strings.Contains(string(blob), `"delegationGroup":"日志 改进"`) {
		t.Fatalf("the ended row's group is not on the wire: %s", blob)
	}
	openStat, _ = StatOfOpenRun(d, open, time.Now())
	if openStat.DelegationGroup != "日志 改进" {
		t.Fatalf("open stat group = %q", openStat.DelegationGroup)
	}
	if blob, _ := json.Marshal(openStat); !strings.Contains(string(blob), `"delegationGroup":"日志 改进"`) {
		t.Fatalf("the open row's group is not on the wire: %s", blob)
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

// A round under way is worked out as running: no end and no usage, the time
// so far instead. An ended round never makes one.
func TestStatOfOpenRunShapesTheRunningRow(t *testing.T) {
	store, d := statsRig(t)
	start := time.Now().Add(-90 * time.Second)
	ended := Run{DelegationID: d.ID, Number: 1, Role: RoleImplementer, Status: StatusCompleted, StartedAt: &start, EndedAt: &start, Finished: true}
	open := Run{DelegationID: d.ID, Number: 2, Role: RoleReviewer, Status: StatusRunning, StartedAt: &start, LimitMs: 600000}
	for _, run := range []Run{ended, open} {
		if err := store.SaveRun(run); err != nil {
			t.Fatal(err)
		}
	}
	st, ok := StatOfOpenRun(d, open, time.Now())
	if !ok || st.Status != StatusRunning || st.EndedAt != "" || st.Usage != nil || st.ElapsedMs < 89000 || st.Run != 2 {
		t.Fatalf("open stat = %+v %v", st, ok)
	}
	if _, ok := StatOfOpenRun(d, ended, time.Now()); ok {
		t.Fatal("an ended round made an open stat")
	}
}
