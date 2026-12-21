package delegation

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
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

func TestStatFromRunCarriesEngineAndIdentitySource(t *testing.T) {
	_, d := statsRig(t)
	run := finishedImplementerRun(d, 1)
	run.Engine = "codex"
	run.IdentitySource = "profile:primary"

	st := mustStatFromRun(t, d, run)
	if st.Engine != "codex" || st.IdentitySource != "profile:primary" {
		t.Fatalf("engine/identitySource = %q/%q", st.Engine, st.IdentitySource)
	}
	blob, _ := json.Marshal(st)
	for _, want := range []string{`"engine":"codex"`, `"identitySource":"profile:primary"`} {
		if !strings.Contains(string(blob), want) {
			t.Fatalf("the wire lost %s: %s", want, blob)
		}
	}

	empty := mustStatFromRun(t, d, finishedImplementerRun(d, 2))
	blob, _ = json.Marshal(empty)
	for _, absent := range []string{`"engine"`, `"identitySource"`} {
		if strings.Contains(string(blob), absent) {
			t.Fatalf("an empty label sent %s: %s", absent, blob)
		}
	}

	longRun := finishedImplementerRun(d, 3)
	longRun.IdentitySource = strings.Repeat("p", maxStatModel+1)
	long := mustStatFromRun(t, d, longRun)
	if long.IdentitySource != strings.Repeat("p", maxStatModel) {
		t.Fatalf("identitySource = %d runes, want the cap %d", utf8.RuneCountInString(long.IdentitySource), maxStatModel)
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
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"whitespace is compressed", "  待办\n加 优先级\t ", "待办 加 优先级"},
		{"exactly forty is kept", strings.Repeat("长", TitleMaxRunes), strings.Repeat("长", TitleMaxRunes)},
		{"long Chinese is cut with an ellipsis", strings.Repeat("长", TitleMaxRunes+5), strings.Repeat("长", TitleMaxRunes-1) + "…"},
		{"short English is kept", "Fix login redirect loop", "Fix login redirect loop"},
		{"a split English word is left out", "abcdefghijklmnopqrstuvwx " + strings.Repeat("x", 20), "abcdefghijklmnopqrstuvwx …"},
		{"a short prefix does not back up", "abc " + strings.Repeat("x", 40), "abc " + strings.Repeat("x", 35) + "…"},
		{"one long word is hard cut", strings.Repeat("a", TitleMaxRunes+1), strings.Repeat("a", TitleMaxRunes-1) + "…"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeTitle(tc.in); got != tc.want {
				t.Errorf("NormalizeTitle(%q) = %q, want %q", tc.in, got, tc.want)
			} else if utf8.RuneCountInString(got) > TitleMaxRunes {
				t.Errorf("NormalizeTitle(%q) has %d runes", tc.in, utf8.RuneCountInString(got))
			}
		})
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

func mustStatFromRun(t *testing.T, d Delegation, run Run) RunStat {
	t.Helper()
	st, ok := StatFromRun(d, run)
	if !ok {
		t.Fatal("an ended round must produce a stat")
	}
	return st
}

func finishedImplementerRun(d Delegation, number int) Run {
	return Run{DelegationID: d.ID, Number: number, Role: RoleImplementer, Status: StatusCompleted, Finished: true}
}

func requireTruncationNote(t *testing.T, notes []string, part string) {
	t.Helper()
	for _, note := range notes {
		if strings.Contains(note, part) {
			return
		}
	}
	t.Fatalf("truncation notes %v do not mention %q", notes, part)
}

func requireBoundedTruncationNotes(t *testing.T, notes []string) {
	t.Helper()
	if len(notes) > maxStatTruncationNotes {
		t.Fatalf("truncation notes = %d, want at most %d", len(notes), maxStatTruncationNotes)
	}
	for _, note := range notes {
		if utf8.RuneCountInString(note) > maxStatTruncationNoteRunes {
			t.Fatalf("truncation note is %d runes, want at most %d: %q", utf8.RuneCountInString(note), maxStatTruncationNoteRunes, note)
		}
	}
}

// ADR 0018 stats channel: locked-decision evidence rides the round row, cut
// to the wire caps without changing the round record it was copied from.
func TestStatFromRunCapsLockedTouchedForTheWire(t *testing.T) {
	_, d := statsRig(t)
	longDecision := strings.Repeat("决", maxStatLockedDecisionRunes+1)
	longFile := strings.Repeat("f", maxStatLockedFileRunes+1)
	touches := make([]LockedTouch, maxStatLockedTouched+4)
	for i := range touches {
		files := make([]string, maxStatLockedFiles+1)
		files[0] = longFile
		for j := 1; j < len(files); j++ {
			files[j] = fmt.Sprintf("src/d%02d-%d.go", i, j)
		}
		touches[i] = LockedTouch{
			ID: fmt.Sprintf("D%d", i+1), Decision: longDecision, Files: files,
			Mode: "block", Unlocked: i%2 == 0, Indirect: true,
		}
	}
	run := finishedImplementerRun(d, 1)
	run.LockedTouched = touches

	st := mustStatFromRun(t, d, run)
	if len(st.LockedTouched) != maxStatLockedTouched {
		t.Fatalf("lockedTouched = %d, want the cap %d", len(st.LockedTouched), maxStatLockedTouched)
	}
	first := st.LockedTouched[0]
	if utf8.RuneCountInString(first.Decision) != maxStatLockedDecisionRunes {
		t.Fatalf("decision = %d runes, want %d", utf8.RuneCountInString(first.Decision), maxStatLockedDecisionRunes)
	}
	if len(first.Files) != maxStatLockedFiles || utf8.RuneCountInString(first.Files[0]) != maxStatLockedFileRunes {
		t.Fatalf("files = %d with first path %d runes, want %d and %d", len(first.Files), utf8.RuneCountInString(first.Files[0]), maxStatLockedFiles, maxStatLockedFileRunes)
	}
	if first.ID != "D1" || first.Mode != "block" || !first.Unlocked || !first.Indirect {
		t.Fatalf("the locked touch shape changed: %+v", first)
	}
	requireTruncationNote(t, st.TruncationNotes, "lockedTouched")
	requireBoundedTruncationNotes(t, st.TruncationNotes)
	if len(run.LockedTouched) != maxStatLockedTouched+4 || len(run.LockedTouched[0].Files) != maxStatLockedFiles+1 {
		t.Fatal("the stats caps mutated the round record's slices")
	}
}

// The overturns evidence keeps its nested shape while the wire caps cut the
// file list, ranges, path and note.
func TestStatFromRunCapsOverturnDetailsForTheWire(t *testing.T) {
	_, d := statsRig(t)
	files := make([]workspace.OverturnFile, maxStatOverturnFiles+1)
	for i := range files {
		ranges := make([]workspace.OverturnRange, maxStatOverturnRanges+1)
		for j := range ranges {
			ranges[j] = workspace.OverturnRange{Start: j + 1, End: j + 2, Commit: fmt.Sprintf("c%d", j), Date: "2026-12-16"}
		}
		files[i] = workspace.OverturnFile{Path: fmt.Sprintf("src/%02d.go", i), Ranges: ranges, RegisterHint: workspace.OverturnRegisterHint}
	}
	files[0].Path = strings.Repeat("路", maxStatOverturnPathRunes+1)
	run := finishedImplementerRun(d, 1)
	run.Details = &ResultDetails{Overturns: workspace.OverturnsEvidence{
		Files: files,
		Note:  strings.Repeat("注", maxStatOverturnNoteRunes+1),
	}}

	st := mustStatFromRun(t, d, run)
	if st.Details == nil {
		t.Fatal("details were not carried")
	}
	got := st.Details.Overturns
	if len(got.Files) != maxStatOverturnFiles || !got.Truncated {
		t.Fatalf("overturn files = %d truncated %v, want %d and true", len(got.Files), got.Truncated, maxStatOverturnFiles)
	}
	first := got.Files[0]
	if len(first.Ranges) != maxStatOverturnRanges || !first.RangesTruncated {
		t.Fatalf("ranges = %d truncated %v, want %d and true", len(first.Ranges), first.RangesTruncated, maxStatOverturnRanges)
	}
	if utf8.RuneCountInString(first.Path) != maxStatOverturnPathRunes || utf8.RuneCountInString(got.Note) != maxStatOverturnNoteRunes {
		t.Fatalf("path/note runes = %d/%d, want %d/%d", utf8.RuneCountInString(first.Path), utf8.RuneCountInString(got.Note), maxStatOverturnPathRunes, maxStatOverturnNoteRunes)
	}
	if first.RegisterHint != workspace.OverturnRegisterHint {
		t.Fatalf("the overturn shape lost its register hint: %+v", first)
	}
	requireTruncationNote(t, st.TruncationNotes, "details.overturns")
	requireBoundedTruncationNotes(t, st.TruncationNotes)
	if len(run.Details.Overturns.Files) != maxStatOverturnFiles+1 || len(run.Details.Overturns.Files[0].Ranges) != maxStatOverturnRanges+1 {
		t.Fatal("the stats caps mutated the round record's details")
	}
}

// The post-merge warning is a short optional label of the round row.
func TestStatFromRunCarriesLockedMergedWarning(t *testing.T) {
	_, d := statsRig(t)
	without := mustStatFromRun(t, d, finishedImplementerRun(d, 1))
	if blob, _ := json.Marshal(without); strings.Contains(string(blob), "lockedMergedWarning") {
		t.Fatalf("an empty warning must not be on the wire: %s", blob)
	}

	warningRun := finishedImplementerRun(d, 2)
	warningRun.LockedMergedWarning = "已合并且推翻了未批准的定案：D1"
	with := mustStatFromRun(t, d, warningRun)
	if with.LockedMergedWarning != warningRun.LockedMergedWarning {
		t.Fatalf("lockedMergedWarning = %q, want %q", with.LockedMergedWarning, warningRun.LockedMergedWarning)
	}
	if blob, _ := json.Marshal(with); !strings.Contains(string(blob), `"lockedMergedWarning":"已合并且推翻了未批准的定案：D1"`) {
		t.Fatalf("the warning is not on the wire: %s", blob)
	}

	longRun := finishedImplementerRun(d, 3)
	longRun.LockedMergedWarning = strings.Repeat("警", maxStatLockedMergedWarningRunes+1)
	long := mustStatFromRun(t, d, longRun)
	if utf8.RuneCountInString(long.LockedMergedWarning) != maxStatLockedMergedWarningRunes {
		t.Fatalf("warning = %d runes, want %d", utf8.RuneCountInString(long.LockedMergedWarning), maxStatLockedMergedWarningRunes)
	}
}

// Test evidence keeps the informational assertion excerpts exactly as the
// collector wrote them; only the number of files is capped on this channel.
func TestStatFromRunCapsTestsTouchedAndKeepsAssertions(t *testing.T) {
	_, d := statsRig(t)
	touches := make([]TestTouch, maxStatTestsTouched+1)
	for i := range touches {
		touches[i] = TestTouch{
			Path:    fmt.Sprintf("pkg/%02d_test.go", i),
			Change:  workspace.TestModified,
			Removed: []string{fmt.Sprintf("TestOld%d", i)},
			Skips:   1,
			AssertionsChanged: []string{
				fmt.Sprintf("expect(value%d).toBe(true)", i),
				"assert response.code == 200",
			},
		}
	}
	run := finishedImplementerRun(d, 1)
	run.TestsTouched = touches

	st := mustStatFromRun(t, d, run)
	if len(st.TestsTouched) != maxStatTestsTouched {
		t.Fatalf("testsTouched = %d, want the cap %d", len(st.TestsTouched), maxStatTestsTouched)
	}
	first := st.TestsTouched[0]
	if first.Path != "pkg/00_test.go" || first.Change != workspace.TestModified || first.Skips != 1 || len(first.Removed) != 1 || first.Removed[0] != "TestOld0" {
		t.Fatalf("the test touch shape changed: %+v", first)
	}
	if len(first.AssertionsChanged) != 2 || first.AssertionsChanged[0] != "expect(value0).toBe(true)" || first.AssertionsChanged[1] != "assert response.code == 200" {
		t.Fatalf("assertionsChanged was not carried exactly: %+v", first.AssertionsChanged)
	}
	requireTruncationNote(t, st.TruncationNotes, "testsTouched")
	requireBoundedTruncationNotes(t, st.TruncationNotes)

	st.TestsTouched[0].AssertionsChanged[0] = "mutated"
	if run.TestsTouched[0].AssertionsChanged[0] == "mutated" {
		t.Fatal("the stats copy shares the round record's assertions slice")
	}
}

// The single-row byte guard sacrifices informational evidence first and the
// round's problems last, saying every drop in order.
func TestStatFromRunSizeGuardDropsEvidenceInOrder(t *testing.T) {
	_, d := statsRig(t)
	problems := make([]Problem, 70)
	for i := range problems {
		problems[i] = Problem{Kind: ProblemToolErrors, Detail: strings.Repeat("p", 1000), Count: 1}
	}
	files := make([]workspace.OverturnFile, maxStatOverturnFiles)
	for i := range files {
		files[i] = workspace.OverturnFile{
			Path:         fmt.Sprintf("src/%02d.go", i),
			Ranges:       []workspace.OverturnRange{{Start: 1, End: 2, Commit: "abc123", Date: "2026-12-16"}},
			RegisterHint: strings.Repeat("h", 1000),
		}
	}
	run := finishedImplementerRun(d, 1)
	run.Problems = problems
	run.TestsTouched = []TestTouch{{Path: "pkg/a_test.go", Change: workspace.TestModified, AssertionsChanged: []string{"expect(x).toBe(true)"}}}
	run.Details = &ResultDetails{Overturns: workspace.OverturnsEvidence{Files: files}}
	run.LockedTouched = []LockedTouch{{ID: "D1", Decision: "定案", Files: []string{"src/a.go"}, Mode: "block"}}

	st := mustStatFromRun(t, d, run)
	blob, _ := json.Marshal(st)
	if len(blob) > maxRunStatBytes {
		t.Fatalf("run stat = %d bytes, want at most %d", len(blob), maxRunStatBytes)
	}
	if st.TestsTouched != nil || st.Details != nil || len(st.LockedTouched) != 0 || len(st.Problems) != 0 {
		t.Fatalf("the oversize row kept evidence or huge problems: %+v", st)
	}
	const prefix = "轮次 stats 超过 64KiB，已丢弃 "
	var drops []string
	for _, note := range st.TruncationNotes {
		if strings.HasPrefix(note, prefix) {
			drops = append(drops, strings.TrimPrefix(note, prefix))
		}
	}
	want := []string{"testsTouched", "details", "lockedTouched", "problems"}
	if len(drops) != len(want) {
		t.Fatalf("drops = %v, want %v (notes %v)", drops, want, st.TruncationNotes)
	}
	for i := range want {
		if drops[i] != want[i] {
			t.Fatalf("drops = %v, want %v", drops, want)
		}
	}
	requireBoundedTruncationNotes(t, st.TruncationNotes)
}
