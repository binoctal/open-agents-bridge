package delegation

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

func writeRegistryIn(t *testing.T, repo, content string) {
	t.Helper()
	dir := filepath.Join(repo, "docs", "decisions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "LOCKED.yaml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeRoundFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func lockedTestRepo(worktree string) lockedRepoState {
	return lockedRepoState{rel: ".", worktree: worktree, base: "base", source: worktree, repoKey: "repo"}
}

func lockedChange(path string) workspace.LockedCandidateChange {
	return workspace.LockedCandidateChange{
		Path:     path,
		Base:     workspace.LockedFileState{Present: true, Mode: "100644", OID: "old", Content: []byte("old\n")},
		Worktree: workspace.LockedFileState{Present: true, Mode: "100644", OID: "new", Content: []byte("new\n")},
	}
}

// The same block entry and the same guard change are a guard violation while
// locked, and only touch evidence once that id is released. The release input
// is per delegation: the state without it keeps the old behavior exactly.
func TestLockedRoundEndReleaseChangesOnlyThatDelegationsJudgment(t *testing.T) {
	worktree := t.TempDir()
	reg := &LockedRegistry{Decisions: []LockedDecision{{
		ID: "D1", Decision: "守门文件不许改", Mode: "block", Guards: []string{"guard.txt"},
	}}}
	changes := []workspace.LockedCandidateChange{lockedChange("guard.txt")}

	locked := lockedTestRepo(worktree)
	touches, guards, touchDetails := evaluateLockedChanges(locked, reg, changes)
	if len(touches) != 1 || touches[0].Unlocked || len(guards) != 1 || len(touchDetails) != 0 {
		t.Fatalf("locked: touches %+v guards %+v details %+v", touches, guards, touchDetails)
	}

	released := lockedTestRepo(worktree)
	released.released = map[string]bool{"D1": true}
	touches, guards, touchDetails = evaluateLockedChanges(released, reg, changes)
	if len(touches) != 1 || !touches[0].Unlocked || !reflect.DeepEqual(touches[0].Files, []string{"guard.txt"}) {
		t.Fatalf("released touches = %+v", touches)
	}
	if len(guards) != 0 || len(touchDetails) != 1 {
		t.Fatalf("released guards %+v details %+v", guards, touchDetails)
	}
}

func TestLockedRoundEndReportsGuardModifiedAndPersistsResult(t *testing.T) {
	r := newRig(t)
	writeRegistryIn(t, r.repo, `decisions:
  - id: D1
    decision: 守门文件不许改
    guards: ["guard.txt"]
    mode: block
`)
	r.plan(RoleImplementer, script("改守门", "edit guard.txt changed\\n", "text 做完了"))

	res := r.wait(r.submit(RoleImplementer, "改守门"))
	assertStatus(t, res, StatusCompleted)
	if problemOf(res.Problems, ProblemGuardModified) == nil {
		t.Fatalf("guard_modified missing: %s", toJSON(t, res.Problems))
	}
	if problemOf(res.Problems, ProblemLockedTouched) != nil {
		t.Fatalf("guard violation must not also be folded into locked_touched: %s", toJSON(t, res.Problems))
	}
	if len(res.LockedTouched) != 1 || res.LockedTouched[0].ID != "D1" || res.LockedTouched[0].Mode != "block" ||
		res.LockedTouched[0].Unlocked || res.LockedTouched[0].Indirect || !reflect.DeepEqual(res.LockedTouched[0].Files, []string{"guard.txt"}) {
		t.Fatalf("lockedTouched = %s", toJSON(t, res.LockedTouched))
	}
	run := r.run(1)
	if !reflect.DeepEqual(run.LockedTouched, res.LockedTouched) {
		t.Fatalf("run lockedTouched = %s, result %s", toJSON(t, run.LockedTouched), toJSON(t, res.LockedTouched))
	}
	readback := r.m.resultOf(run)
	if !reflect.DeepEqual(readback.LockedTouched, res.LockedTouched) {
		t.Fatalf("readback lockedTouched = %s, result %s", toJSON(t, readback.LockedTouched), toJSON(t, res.LockedTouched))
	}
}

// A guard change still on disk is judged again in the next round. After the
// delegation's own lock-release it stays in lockedTouched with Unlocked=true,
// but no longer produces guard_modified.
func TestLockedRoundEndHonorsLockRelease(t *testing.T) {
	er := newEntryRig(t)
	writeRegistryIn(t, er.repo, `decisions:
  - id: D1
    decision: 守门文件不许改
    guards: ["guard.txt"]
    mode: block
`)
	er.plan(RoleImplementer, plans(
		script("改守门", "edit guard.txt changed\\n", "text 做完了"),
		script("不动", "text 守门改动还在"),
	))

	locked := er.wait(er.submit(RoleImplementer, "改守门"))
	assertStatus(t, locked, StatusCompleted)
	if problemOf(locked.Problems, ProblemGuardModified) == nil {
		t.Fatalf("before release guard_modified missing: %s", toJSON(t, locked.Problems))
	}
	cc := newClient(t, er)
	if err := cc.Run(Call{Command: CmdLockRelease, DelegationID: er.id, Decision: "D1", Reason: "用户说守门可以改"}); err != nil {
		t.Fatalf("lock-release: %v", err)
	}

	released := er.wait(er.submit(RoleImplementer, "再看一眼"))
	assertStatus(t, released, StatusCompleted)
	if problemOf(released.Problems, ProblemGuardModified) != nil {
		t.Fatalf("after release guard_modified still present: %s", toJSON(t, released.Problems))
	}
	if problemOf(released.Problems, ProblemLockedTouched) == nil {
		t.Fatalf("after release locked_touched missing: %s", toJSON(t, released.Problems))
	}
	if len(released.LockedTouched) != 1 || released.LockedTouched[0].ID != "D1" || !released.LockedTouched[0].Unlocked ||
		!reflect.DeepEqual(released.LockedTouched[0].Files, []string{"guard.txt"}) {
		t.Fatalf("after release lockedTouched = %s", toJSON(t, released.LockedTouched))
	}
}

func TestLockedRoundEndPathsOnlyHasLockedTouchedWithoutGuardModified(t *testing.T) {
	r := newRig(t)
	writeRegistryIn(t, r.repo, `decisions:
  - id: D2
    decision: 源码路径被盯住
    paths: ["src/**"]
    guards: ["tests/guard.test.ts"]
    mode: block
`)
	r.plan(RoleImplementer, script("改源码", "edit src/app.ts changed\\n", "text 做完了"))

	res := r.wait(r.submit(RoleImplementer, "改源码"))
	assertStatus(t, res, StatusCompleted)
	if problemOf(res.Problems, ProblemLockedTouched) == nil {
		t.Fatalf("locked_touched missing: %s", toJSON(t, res.Problems))
	}
	if problemOf(res.Problems, ProblemGuardModified) != nil {
		t.Fatalf("guard_modified must not appear: %s", toJSON(t, res.Problems))
	}
	if len(res.LockedTouched) != 1 || res.LockedTouched[0].ID != "D2" || res.LockedTouched[0].Indirect {
		t.Fatalf("lockedTouched = %s", toJSON(t, res.LockedTouched))
	}
}

func TestLockedRoundEndChecksTimedOutAndFailedRounds(t *testing.T) {
	r := newRig(t)
	r.setTimeout(10)
	writeRegistryIn(t, r.repo, `decisions:
  - id: DT
    decision: 超时轮的守门
    guards: ["timeout-guard.txt"]
    mode: block
  - id: DF
    decision: 失败轮的守门
    guards: ["failed-guard.txt"]
    mode: block
`)
	r.plan(RoleImplementer, plans(
		script("超时", "edit timeout-guard.txt changed\\n", "sleep 60000"),
		script("失败", "edit failed-guard.txt changed\\n", "exit 7"),
	))

	timedOut := r.wait(r.submit(RoleImplementer, "让这一轮超时"))
	assertStatus(t, timedOut, StatusTimedOut)
	if problemOf(timedOut.Problems, ProblemGuardModified) == nil {
		t.Fatalf("timed-out round lacks guard_modified: %s", toJSON(t, timedOut.Problems))
	}
	failed := r.wait(r.submit(RoleImplementer, "让这一轮失败"))
	assertStatus(t, failed, StatusFailed)
	if problemOf(failed.Problems, ProblemGuardModified) == nil {
		t.Fatalf("failed round lacks guard_modified: %s", toJSON(t, failed.Problems))
	}
}

func TestLockedRoundEndMarksRegistryTampered(t *testing.T) {
	r := newRig(t)
	writeRegistryIn(t, r.repo, `decisions:
  - id: D1
    decision: 守门文件不许改
    guards: ["guard.txt"]
    mode: block
`)
	registry := filepath.Join(r.repo, "docs", "decisions", "LOCKED.yaml")
	r.plan(RoleImplementer, script("篡改", fmt.Sprintf("edit %s decisions: []\n", filepath.ToSlash(registry)), "text 做完了"))

	res := r.wait(r.submit(RoleImplementer, "篡改登记表"))
	assertStatus(t, res, StatusCompleted)
	p := problemOf(res.Problems, ProblemRegistryTampered)
	if p == nil || !strings.Contains(p.Detail, "登记表被改") || !strings.Contains(p.Detail, "LOCKED.yaml") {
		t.Fatalf("registry_tampered = %+v, all %s", p, toJSON(t, res.Problems))
	}
}

func TestLockedRoundEndReportsRegistryParseFailureFileAndLine(t *testing.T) {
	r := newRig(t)
	writeRegistryIn(t, r.repo, "decisions:\n  - id: D1\n    decision: [broken\n")
	r.plan(RoleImplementer, script("不动", "text 做完了"))

	res := r.wait(r.submit(RoleImplementer, "不动"))
	assertStatus(t, res, StatusCompleted)
	p := problemOf(res.Problems, ProblemRegistryTampered)
	if p == nil || !strings.Contains(p.Detail, "登记表解析失败") || !strings.Contains(p.Detail, "LOCKED.yaml") || !strings.Contains(p.Detail, "line") {
		t.Fatalf("parse failure detail = %+v, all %s", p, toJSON(t, res.Problems))
	}
}

func TestLockedRoundEndReportsUnreadableRegistry(t *testing.T) {
	r := newRig(t)
	// A directory at the registry path keeps the source checkout itself valid
	// but makes the registry unreadable as a file.
	if err := os.MkdirAll(filepath.Join(r.repo, "docs", "decisions", "LOCKED.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.plan(RoleImplementer, script("不动", "text 做完了"))

	res := r.wait(r.submit(RoleImplementer, "不动"))
	assertStatus(t, res, StatusCompleted)
	p := problemOf(res.Problems, ProblemRegistryTampered)
	if p == nil || !strings.Contains(p.Detail, "登记表读不到") || !strings.Contains(p.Detail, "LOCKED.yaml") {
		t.Fatalf("unreadable detail = %+v, all %s", p, toJSON(t, res.Problems))
	}
}

func TestLockedRoundEndNoRegistryLeavesEmptyAndSkipsGitComparison(t *testing.T) {
	calls := 0
	old := compareLockedCandidates
	compareLockedCandidates = func(dir, base string, include func(string) bool) ([]workspace.LockedCandidateChange, error) {
		calls++
		return nil, nil
	}
	defer func() { compareLockedCandidates = old }()

	r := newRig(t)
	r.plan(RoleImplementer, script("普通", "edit ordinary.txt changed\\n", "text 做完了"))
	res := r.wait(r.submit(RoleImplementer, "普通"))
	assertStatus(t, res, StatusCompleted)
	if calls != 0 {
		t.Fatalf("git comparison calls = %d, want 0", calls)
	}
	if len(res.LockedTouched) != 0 || problemOf(res.Problems, ProblemLockedTouched) != nil ||
		problemOf(res.Problems, ProblemGuardModified) != nil || problemOf(res.Problems, ProblemRegistryTampered) != nil {
		t.Fatalf("locked evidence without a registry: touches %s problems %s", toJSON(t, res.LockedTouched), toJSON(t, res.Problems))
	}
}

func TestLockedRoundEndRegistryWithoutCandidatesSkipsGitComparison(t *testing.T) {
	calls := 0
	old := compareLockedCandidates
	compareLockedCandidates = func(dir, base string, include func(string) bool) ([]workspace.LockedCandidateChange, error) {
		calls++
		return nil, nil
	}
	defer func() { compareLockedCandidates = old }()

	r := newRig(t)
	writeRegistryIn(t, r.repo, "decisions: []\n")
	r.plan(RoleImplementer, script("普通", "edit ordinary.txt changed\\n", "text 做完了"))
	res := r.wait(r.submit(RoleImplementer, "普通"))
	assertStatus(t, res, StatusCompleted)
	if calls != 0 {
		t.Fatalf("git comparison calls = %d, want 0", calls)
	}
	if len(res.LockedTouched) != 0 {
		t.Fatalf("lockedTouched = %s", toJSON(t, res.LockedTouched))
	}
}

func TestLockedPinsMissingLiteralProducesTouch(t *testing.T) {
	worktree := t.TempDir()
	writeRoundFile(t, worktree, "src/config.ts", "width = 120\n")
	reg := &LockedRegistry{Decisions: []LockedDecision{{
		ID: "DP", Decision: "宽度固定", Mode: "block", Guards: []string{"src/config.test.ts"},
		Pins: []LockedPin{{File: "src/config.ts", Contains: "160"}},
	}}}

	touches, guards, _ := evaluateLockedChanges(lockedTestRepo(worktree), reg, nil)
	if len(touches) != 1 || !reflect.DeepEqual(touches[0].Files, []string{"src/config.ts"}) {
		t.Fatalf("touches = %+v", touches)
	}
	if len(guards) == 0 {
		t.Fatalf("missing pin of a block decision must be a guard violation")
	}
}

func TestLockedPinsPresentLiteralProducesNoTouch(t *testing.T) {
	worktree := t.TempDir()
	writeRoundFile(t, worktree, "src/config.ts", "width = 160\n")
	reg := &LockedRegistry{Decisions: []LockedDecision{{
		ID: "DP", Decision: "宽度固定", Mode: "block", Guards: []string{"src/config.test.ts"},
		Pins: []LockedPin{{File: "src/config.ts", Contains: "160"}},
	}}}

	touches, guards, _ := evaluateLockedChanges(lockedTestRepo(worktree), reg, nil)
	if len(touches) != 0 || len(guards) != 0 {
		t.Fatalf("touches = %+v guards = %+v", touches, guards)
	}
}

func TestLockedIndirectGuardMarksSnapshotManifestAndConfigs(t *testing.T) {
	worktree := t.TempDir()
	writeRoundFile(t, worktree, "package.json", "{}\n")
	reg := &LockedRegistry{Decisions: []LockedDecision{{
		ID: "DI", Decision: "测试守住行为", Mode: "block", Guards: []string{"src/foo.test.ts"},
	}}}
	for _, path := range []string{
		"src/__snapshots__/foo.test.ts.snap",
		"src/foo.test.ts.snap",
		"package.json",
		"vitest.config.ts",
		"jest.config.js",
		"vitest.setup.ts",
		"test.setup.ts",
	} {
		touches, _, _ := evaluateLockedChanges(lockedTestRepo(worktree), reg, []workspace.LockedCandidateChange{lockedChange(path)})
		if len(touches) != 1 || !touches[0].Indirect {
			t.Fatalf("%s: touches = %+v", path, touches)
		}
	}

	wildcard := &LockedRegistry{Decisions: []LockedDecision{{
		ID: "DGlob", Decision: "一批测试守住行为", Mode: "block", Guards: []string{"src/**/*.test.ts"},
	}}}
	touches, _, _ := evaluateLockedChanges(lockedTestRepo(worktree), wildcard,
		[]workspace.LockedCandidateChange{lockedChange("src/nested/__snapshots__/foo.test.ts.snap")})
	if len(touches) != 1 || !touches[0].Indirect {
		t.Fatalf("nested wildcard snapshot touches = %+v", touches)
	}
	touches, _, _ = evaluateLockedChanges(lockedTestRepo(worktree), reg,
		[]workspace.LockedCandidateChange{lockedChange("src/nested/__snapshots__/foo.test.ts.snap")})
	if len(touches) != 0 {
		t.Fatalf("snapshot outside the exact guard's directory touched it: %+v", touches)
	}

	writeRoundFile(t, worktree, "packages/web/package.json", "{}\n")
	nested := &LockedRegistry{Decisions: []LockedDecision{{
		ID: "DN", Decision: "嵌套包的测试守住行为", Mode: "block", Guards: []string{"packages/web/src/foo.test.ts"},
	}}}
	for _, path := range []string{"packages/web/package.json", "packages/web/vitest.config.ts"} {
		touches, _, _ := evaluateLockedChanges(lockedTestRepo(worktree), nested, []workspace.LockedCandidateChange{lockedChange(path)})
		if len(touches) != 1 || !touches[0].Indirect {
			t.Fatalf("%s: nested touches = %+v", path, touches)
		}
	}
}

func TestLockedGitlinkPrefixOfGuardIsRecorded(t *testing.T) {
	worktree := t.TempDir()
	reg := &LockedRegistry{Decisions: []LockedDecision{{
		ID: "DG", Decision: "子模块里的测试守住行为", Mode: "block", Guards: []string{"lib/foo.test.ts"},
	}}}
	if include := lockedCandidateInclude(reg); !include("lib") {
		t.Fatalf("gitlink path is not a comparison candidate")
	}
	change := workspace.LockedCandidateChange{
		Path:     "lib",
		Base:     workspace.LockedFileState{Present: true, Mode: "160000", OID: "old"},
		Worktree: workspace.LockedFileState{Present: true, Mode: "160000", OID: "new"},
	}

	touches, guards, _ := evaluateLockedChanges(lockedTestRepo(worktree), reg, []workspace.LockedCandidateChange{change})
	if len(touches) != 1 || !reflect.DeepEqual(touches[0].Files, []string{"lib"}) {
		t.Fatalf("touches = %+v", touches)
	}
	if len(guards) != 1 {
		t.Fatalf("gitlink guard violation missing: %+v", guards)
	}
}

func TestLockedWarnTouchHasLockedTouchedWithoutGuardModified(t *testing.T) {
	r := newRig(t)
	writeRegistryIn(t, r.repo, `decisions:
  - id: DW
    decision: 只提醒
    guards: ["guard.txt"]
    mode: warn
`)
	r.plan(RoleImplementer, script("改提醒守门", "edit guard.txt changed\\n", "text 做完了"))

	res := r.wait(r.submit(RoleImplementer, "改提醒守门"))
	assertStatus(t, res, StatusCompleted)
	if len(res.LockedTouched) != 1 || res.LockedTouched[0].ID != "DW" || res.LockedTouched[0].Mode != "warn" {
		t.Fatalf("lockedTouched = %s", toJSON(t, res.LockedTouched))
	}
	if problemOf(res.Problems, ProblemLockedTouched) == nil {
		t.Fatalf("locked_touched missing: %s", toJSON(t, res.Problems))
	}
	if problemOf(res.Problems, ProblemGuardModified) != nil {
		t.Fatalf("guard_modified must not appear: %s", toJSON(t, res.Problems))
	}
}

func TestLockedPureRenameHighSimilarityIsInformational(t *testing.T) {
	worktree := t.TempDir()
	var oldLines, newLines []string
	for i := 1; i <= 100; i++ {
		line := fmt.Sprintf("line %d", i)
		oldLines = append(oldLines, line)
		if i == 100 {
			line = "line changed"
		}
		newLines = append(newLines, line)
	}
	reg := &LockedRegistry{Decisions: []LockedDecision{{
		ID: "DR", Decision: "守门文件不许改", Mode: "block", Guards: []string{"guard-old.txt"},
	}}}
	changes := []workspace.LockedCandidateChange{
		{
			Path:     "guard-old.txt",
			Base:     workspace.LockedFileState{Present: true, Mode: "100644", OID: "old", Content: []byte(strings.Join(oldLines, "\n") + "\n")},
			Worktree: workspace.LockedFileState{},
		},
		{
			Path:     "guard-new.txt",
			Base:     workspace.LockedFileState{},
			Worktree: workspace.LockedFileState{Present: true, Mode: "100644", OID: "new", Content: []byte(strings.Join(newLines, "\n") + "\n")},
		},
	}

	touches, guards, _ := evaluateLockedChanges(lockedTestRepo(worktree), reg, changes)
	if len(touches) != 1 {
		t.Fatalf("touches = %+v", touches)
	}
	if len(guards) != 0 {
		t.Fatalf("high-similarity rename produced guards = %+v", guards)
	}
}
