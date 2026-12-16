package delegation

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

// The registration hint appears exactly when no active entry covers the
// overturned file through paths or guards. A retired entry covers nothing.
func TestOverturnRegistrationHintCoverage(t *testing.T) {
	repo := t.TempDir()
	writeRegistryIn(t, repo, `decisions:
  - id: DP
    decision: 源码路径已定
    paths: ["src/**"]
  - id: DG
    decision: 守门文件已定
    guards: ["guard.txt"]
    mode: block
  - id: DR
    decision: 退休条目不算覆盖
    paths: ["retired/**"]
    retired: true
`)
	r := &runner{d: Delegation{Workspace: repo, SourceRepo: repo, RepoKey: "repo", BaseCommit: "base"}}
	files := []workspace.OverturnFile{
		{RepoRel: ".", RepoPath: "src/app.ts", Path: "src/app.ts"},
		{RepoRel: ".", RepoPath: "guard.txt", Path: "guard.txt"},
		{RepoRel: ".", RepoPath: "free.ts", Path: "free.ts"},
		{RepoRel: ".", RepoPath: "retired/x.ts", Path: "retired/x.ts"},
	}
	r.markOverturnRegistrationHints(files)
	for i, want := range []string{"", "", workspace.OverturnRegisterHint, workspace.OverturnRegisterHint} {
		if files[i].RegisterHint != want {
			t.Errorf("%s registerHint = %q, want %q", files[i].RepoPath, files[i].RegisterHint, want)
		}
	}
}

// An unreadable registry is unknown, so the conservative answer is no hint.
func TestOverturnRegistrationHintUnreadableRegistry(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "docs", "decisions", "LOCKED.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &runner{d: Delegation{Workspace: repo, SourceRepo: repo, RepoKey: "repo", BaseCommit: "base"}}
	files := []workspace.OverturnFile{{RepoRel: ".", RepoPath: "free.ts", Path: "free.ts"}}
	r.markOverturnRegistrationHints(files)
	if files[0].RegisterHint != "" {
		t.Fatalf("registerHint = %q, want none for an unreadable registry", files[0].RegisterHint)
	}
}

// seedOverturnBase commits the files the fake implementer will change, then
// moves the delegation's recorded base to that commit. The blame of their
// lines at the base therefore lands on a commit of the last thirty days.
func seedOverturnBase(t *testing.T, r *rig) string {
	t.Helper()
	writeRoundFile(t, r.tree.Path, "overturn.go", "package main\nvar overturned = \"before\"\n")
	writeRoundFile(t, r.tree.Path, "code_test.go", "package main\n\nfunc TestX() {\n  assert.Equal(t, 1, got)\n}\n")
	writeRoundFile(t, r.tree.Path, "watch.txt", "before\n")
	mustGit(t, r, r.tree.Path, "add", "overturn.go", "code_test.go", "watch.txt")
	mustGit(t, r, r.tree.Path, "commit", "-q", "-m", "seed overturn base")
	base := mustGit(t, r, r.tree.Path, "rev-parse", "HEAD")
	d, err := r.store.Load(r.id)
	if err != nil {
		t.Fatal(err)
	}
	d.BaseCommit = base
	if err := r.store.Save(d); err != nil {
		t.Fatal(err)
	}
	return base
}

// One implementation round carries the third-batch evidence end to end: the
// overturn hint in details, assertion excerpts inside testsTouched, the warn
// touch in lockedTouched, and the folded human lines of delegate log. None of
// the new evidence is a Problem.
func TestImplementerRoundCollectsAndPresentsOverturnDetails(t *testing.T) {
	er := newEntryRig(t)
	base := seedOverturnBase(t, er.rig)
	writeRegistryIn(t, er.repo, `decisions:
  - id: DW
    decision: 观察文件不许悄悄改
    paths: ["watch.txt"]
`)
	er.plan(RoleImplementer, script("改证据",
		"edit overturn.go package main\\nvar overturned = \"now\"\\n",
		"edit code_test.go package main\\n\\nfunc TestX() {\\n  assert.Equal(t, 2, got)\\n}\\n",
		"edit watch.txt after\\n",
		"text 做完了",
	))

	res := er.wait(er.submit(RoleImplementer, "改证据"))
	assertStatus(t, res, StatusCompleted)
	if res.Details == nil || len(res.Details.Overturns.Files) != 3 {
		t.Fatalf("details = %s", toJSON(t, res.Details))
	}
	detailBlob, err := json.Marshal(res.Details)
	if err != nil {
		t.Fatal(err)
	}
	var detailFields map[string]json.RawMessage
	if err := json.Unmarshal(detailBlob, &detailFields); err != nil {
		t.Fatal(err)
	}
	if len(detailFields) != 1 || detailFields["overturns"] == nil {
		t.Fatalf("details fields = %s, want only overturns", detailBlob)
	}
	overturnFiles := map[string]workspace.OverturnFile{}
	for _, one := range res.Details.Overturns.Files {
		overturnFiles[one.Path] = one
	}
	file := overturnFiles["overturn.go"]
	if len(file.Ranges) != 1 || file.Ranges[0].Start != 2 || file.Ranges[0].End != 2 {
		t.Fatalf("overturn file = %+v", file)
	}
	if file.Ranges[0].Commit != base[:12] {
		t.Fatalf("overturn commit = %q, want %q", file.Ranges[0].Commit, base[:12])
	}
	if file.RegisterHint != workspace.OverturnRegisterHint || overturnFiles["code_test.go"].RegisterHint != workspace.OverturnRegisterHint {
		t.Fatalf("uncovered hints = %q and %q, want %q", file.RegisterHint, overturnFiles["code_test.go"].RegisterHint, workspace.OverturnRegisterHint)
	}
	if overturnFiles["watch.txt"].RegisterHint != "" {
		t.Fatalf("covered watch.txt hint = %q, want none", overturnFiles["watch.txt"].RegisterHint)
	}
	if len(res.TestsTouched) != 1 || res.TestsTouched[0].Path != "code_test.go" ||
		!reflect.DeepEqual(res.TestsTouched[0].AssertionsChanged, []string{"  assert.Equal(t, 1, got)"}) {
		t.Fatalf("testsTouched = %s", toJSON(t, res.TestsTouched))
	}
	if len(res.LockedTouched) != 1 || res.LockedTouched[0].ID != "DW" || !reflect.DeepEqual(res.LockedTouched[0].Files, []string{"watch.txt"}) {
		t.Fatalf("lockedTouched = %s", toJSON(t, res.LockedTouched))
	}
	for _, problem := range res.Problems {
		if strings.Contains(problem.Kind, "overturn") || strings.Contains(problem.Kind, "assertion") {
			t.Fatalf("new evidence entered problems: %s", toJSON(t, res.Problems))
		}
	}

	run := er.run(1)
	if !reflect.DeepEqual(run.Details, res.Details) {
		t.Fatalf("run details = %s, result %s", toJSON(t, run.Details), toJSON(t, res.Details))
	}
	readback := er.m.resultOf(run)
	if !reflect.DeepEqual(readback.Details, res.Details) {
		t.Fatalf("readback details = %s, result %s", toJSON(t, readback.Details), toJSON(t, res.Details))
	}

	c := dialEntry(t, er.entry)
	lines, blob := c.round(request(CmdLog, "req-overturn-log", er.id))
	var logRes LogResult
	decode(t, blob, &logRes)
	if !reflect.DeepEqual(logRes.Details, res.Details) || !reflect.DeepEqual(logRes.TestsTouched, res.TestsTouched) || !reflect.DeepEqual(logRes.LockedTouched, res.LockedTouched) {
		t.Fatalf("log evidence details=%s tests=%s locked=%s", toJSON(t, logRes.Details), toJSON(t, logRes.TestsTouched), toJSON(t, logRes.LockedTouched))
	}
	wantLine := "其余信号：其他定案触及 1 条 · 测试文件 1 个 · 断言行改动 1 条 · 近期推翻 3 个文件 · 要不要登记成定案 2 个文件"
	found := false
	for _, line := range lines {
		if line == wantLine {
			found = true
		}
	}
	if !found {
		t.Fatalf("log lines lack %q:\n%s", wantLine, strings.Join(lines, "\n"))
	}
}

// A mixed round sorts only the lockedTouched evidence structure: even when
// the warn entry is first in the registry, the block touch is first in the
// result.
func TestLockedTouchedRoundOrdersBlockFirst(t *testing.T) {
	r := newRig(t)
	writeRegistryIn(t, r.repo, `decisions:
  - id: W1
    decision: 警告路径在先
    paths: ["warn.txt"]
  - id: B1
    decision: 阻断守门在后
    guards: ["block.txt"]
    mode: block
`)
	r.plan(RoleImplementer, script("一起改",
		"edit warn.txt warn\\n",
		"edit block.txt block\\n",
		"text 做完了",
	))
	res := r.wait(r.submit(RoleImplementer, "一起改"))
	assertStatus(t, res, StatusCompleted)
	if len(res.LockedTouched) != 2 || res.LockedTouched[0].ID != "B1" || res.LockedTouched[1].ID != "W1" {
		t.Fatalf("lockedTouched order = %s", toJSON(t, res.LockedTouched))
	}
}

// The list view uses the same grading: block evidence one line each, the
// rest exactly one count line under the delegation.
func TestListTextGradesEvidenceLines(t *testing.T) {
	lp := ListedProject{
		DelegationID: "dl-test", Title: "证据", State: ListStateIdle,
		Stages: []ListStage{{Run: 1, Kind: RoleImplementer, Status: StatusCompleted}},
		lockedTouched: []LockedTouch{
			{ID: "B1", Mode: "block", Files: []string{"block-one"}},
			{ID: "W1", Mode: "warn", Files: []string{"warn-one"}},
		},
		testsTouched: []TestTouch{{Path: "x.test.ts", AssertionsChanged: []string{"expect(old).toBe(1)"}}},
		details:      &ResultDetails{Overturns: workspace.OverturnsEvidence{Files: []workspace.OverturnFile{{Path: "x.go"}}}},
	}
	text := listText(ListResult{Project: "demo", Delegations: []ListedProject{lp}})
	blockLine := "  定案 B1（block）触及：block-one\n"
	summaryLine := "  其余信号：其他定案触及 1 条 · 测试文件 1 个 · 断言行改动 1 条 · 近期推翻 1 个文件\n"
	if !strings.Contains(text, blockLine) || !strings.Contains(text, summaryLine) {
		t.Fatalf("list text lacks graded evidence:\n%s", text)
	}
	if strings.Index(text, blockLine) > strings.Index(text, summaryLine) || strings.Count(text, "其余信号：") != 1 {
		t.Fatalf("evidence order or folding wrong:\n%s", text)
	}
}

// Block touches keep their own lines and precede the one folded count line;
// their relative order is stable inside the block group.
func TestLockedTouchedPresentationOrdersBlockFirst(t *testing.T) {
	touches := []LockedTouch{
		{ID: "W1", Mode: "warn", Files: []string{"warn-one"}},
		{ID: "B1", Mode: "block", Files: []string{"block-one"}},
		{ID: "W2", Mode: "warn", Files: []string{"warn-two"}},
		{ID: "B2", Mode: "block", Files: []string{"block-two"}},
	}
	sortLockedTouchedBlockFirst(touches)
	gotIDs := []string{touches[0].ID, touches[1].ID, touches[2].ID, touches[3].ID}
	if !reflect.DeepEqual(gotIDs, []string{"B1", "B2", "W1", "W2"}) {
		t.Fatalf("ordered ids = %v", gotIDs)
	}

	lines := evidencePresentationLines(touches, []TestTouch{{Path: "x.test.ts", AssertionsChanged: []string{"expect(old).toBe(1)"}}}, &ResultDetails{Overturns: workspace.OverturnsEvidence{Files: []workspace.OverturnFile{{Path: "x.go"}}}})
	if len(lines) != 3 {
		t.Fatalf("lines = %#v", lines)
	}
	if lines[0] != "定案 B1（block）触及：block-one" || lines[1] != "定案 B2（block）触及：block-two" {
		t.Fatalf("block lines = %#v", lines[:2])
	}
	wantSummary := "其余信号：其他定案触及 2 条 · 测试文件 1 个 · 断言行改动 1 条 · 近期推翻 1 个文件"
	if lines[2] != wantSummary {
		t.Fatalf("summary = %q, want %q", lines[2], wantSummary)
	}
}

// A block line lists at most five files; the rest folds into the total count.
func TestEvidencePresentationCapsBlockFiles(t *testing.T) {
	lines := evidencePresentationLines([]LockedTouch{{ID: "B", Mode: "block", Files: []string{"one", "two", "three", "four", "five", "six", "seven"}}}, nil, nil)
	want := "定案 B（block）触及：one、two、three、four、five 等 7 个"
	if len(lines) != 1 || lines[0] != want {
		t.Fatalf("lines = %#v, want %q", lines, want)
	}
}
