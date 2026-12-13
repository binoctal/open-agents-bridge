package delegation

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

func TestLockedEvidenceOrderingFilesAndFixedAsk(t *testing.T) {
	if LockedEvidence(nil) != "" {
		t.Fatal("empty touches produced a section")
	}
	files := []string{"f1.ts", "f2.ts", "f3.ts", "f4.ts", "f5.ts", "f6.ts", "f7.ts"}
	got := LockedEvidence([]LockedTouch{
		{ID: "D9", Decision: "警告条目", Mode: "warn", Files: []string{"warn.ts"}},
		{ID: "D3", Decision: "已批准条目", Mode: "block", Unlocked: true, Files: []string{"released.ts"}},
		{ID: "D1", Decision: "拦住这条", Mode: "block", Files: files},
	})
	wantLine := "D1「拦住这条」（模式 block，未解除，涉及：f1.ts、f2.ts、f3.ts、f4.ts、f5.ts 等 7 个）"
	for _, want := range []string{
		"【" + SectionLockedTouched + "】",
		wantLine,
		"D3「已批准条目」（模式 block，已解除，涉及：released.ts）",
		"结论里对每个编号逐条写 `D1: 沿用` 或 `D1: 已批准`，缺了会标「未核对」。",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("evidence lacks %q:\n%s", want, got)
		}
	}
	if !(strings.Index(got, "D1「") < strings.Index(got, "D9「") && strings.Index(got, "D9「") < strings.Index(got, "D3「")) {
		t.Errorf("block unresolved did not sort first, stable order otherwise:\n%s", got)
	}
}

func TestLockedEvidenceFoldsAfterEightLines(t *testing.T) {
	touches := make([]LockedTouch, 0, 10)
	for i := 1; i <= 10; i++ {
		touches = append(touches, LockedTouch{
			ID: fmt.Sprintf("D%d", i), Decision: fmt.Sprintf("第 %d 条", i), Mode: "warn", Files: []string{fmt.Sprintf("f%d.ts", i)},
		})
	}
	got := LockedEvidence(touches)
	for i := 1; i <= 8; i++ {
		if !strings.Contains(got, fmt.Sprintf("D%d「", i)) {
			t.Errorf("line D%d missing:\n%s", i, got)
		}
	}
	for i := 9; i <= 10; i++ {
		if strings.Contains(got, fmt.Sprintf("D%d「", i)) {
			t.Errorf("line D%d should have been folded:\n%s", i, got)
		}
	}
	if !strings.Contains(got, "另有 2 条触及定案未逐条列出。") {
		t.Errorf("fold count missing:\n%s", got)
	}
}

func seedLockedEvidenceRun(t *testing.T, r *rig, number int, touches []LockedTouch) {
	t.Helper()
	run := Run{
		DelegationID: r.id, Number: number, Role: RoleImplementer,
		Status: StatusCompleted, Finished: true, LockedTouched: touches,
		Verify: &VerifyResult{Command: "go test ./...", ExitCode: 0, Output: "ok\n"},
	}
	if err := r.store.SaveRun(run); err != nil {
		t.Fatal(err)
	}
}

func TestLockedEvidenceReachesReviewerAndAcceptorAfterVerify(t *testing.T) {
	r := newRig(t)
	d := r.delegationRecord()
	d.MaxRun = 1
	if err := r.store.Save(d); err != nil {
		t.Fatal(err)
	}
	touches := []LockedTouch{{ID: "D1", Decision: "侧栏固定", Mode: "block", Files: []string{"src/sidebar.ts"}}}
	seedLockedEvidenceRun(t, r, 1, touches)
	r.plan(RoleReviewer, script("review", "text 没有必改项"))
	r.plan(RoleAcceptor, script("accept", "text C1 MET\\nVERDICT: PASS"))

	r.wait(r.submit(RoleReviewer, "review"))
	reviewer := r.prompts(RoleReviewer)
	if len(reviewer) == 0 || !strings.Contains(reviewer[len(reviewer)-1], "【"+SectionLockedTouched+"】") ||
		!strings.Contains(reviewer[len(reviewer)-1], "D1「侧栏固定」") {
		t.Fatalf("reviewer prompt lacks locked evidence: %q", reviewer)
	}

	r.wait(r.submit(RoleAcceptor, "accept"))
	acceptor := r.prompts(RoleAcceptor)
	if len(acceptor) == 0 {
		t.Fatal("acceptor was not prompted")
	}
	last := acceptor[len(acceptor)-1]
	verifyAt := strings.Index(last, "【"+SectionVerifyEvidence+"】")
	lockedAt := strings.Index(last, "【"+SectionLockedTouched+"】")
	if verifyAt < 0 || lockedAt < 0 || lockedAt < verifyAt {
		t.Fatalf("acceptor prompt verify at %d, locked at %d:\n%s", verifyAt, lockedAt, last)
	}
	if !strings.Contains(last, "退出码：0") || !strings.Contains(last, "D1「侧栏固定」") {
		t.Errorf("acceptor prompt lost evidence:\n%s", last)
	}
}

func TestLockedEvidenceEmptyLatestImplementationRoundAddsNothing(t *testing.T) {
	r := newRig(t)
	d := r.delegationRecord()
	d.MaxRun = 2
	if err := r.store.Save(d); err != nil {
		t.Fatal(err)
	}
	seedLockedEvidenceRun(t, r, 1, []LockedTouch{{ID: "D1", Decision: "旧触及", Mode: "block", Files: []string{"old.ts"}}})
	seedLockedEvidenceRun(t, r, 2, nil)
	r.plan(RoleReviewer, script("review", "text 没有必改项"))

	r.wait(r.submit(RoleReviewer, "review"))
	prompts := r.prompts(RoleReviewer)
	if len(prompts) == 0 || strings.Contains(prompts[len(prompts)-1], "【"+SectionLockedTouched+"】") {
		t.Fatalf("an empty latest implementation round still sent locked evidence: %q", prompts)
	}
}

func lockedInjectionDelegation(mainRepo, mainWorktree string) Delegation {
	return Delegation{ID: "dl-testinj", RepoKey: "main", SourceRepo: mainRepo, Workspace: mainWorktree}
}

func TestLockedInjectSelectsPathsAndGuards(t *testing.T) {
	repo := t.TempDir()
	writeRegistryIn(t, repo, `decisions:
  - id: D1
    decision: 源码路径已定
    paths: ["src/**"]
  - id: D2
    decision: 守门测试已定
    paths: ["tests/**"]
    guards: ["tests/guard.test.ts"]
    mode: block
  - id: D3
    decision: 没有命中
    paths: ["other/**"]
`)
	d := lockedInjectionDelegation(repo, repo)
	got := LockedInjection(d, "改 ./Src/App.go，并看 `tests/guard.test.ts`。")
	for _, want := range []string{
		"【" + SectionLockedInject + "】",
		"D1「源码路径已定」（模式 warn；管辖：src/**）",
		"D2「守门测试已定」（模式 block；管辖：tests/**）",
		"另有定案：D3 没有命中",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("injection lacks %q:\n%s", want, got)
		}
	}
}

func TestLockedInjectWritesAtMostFiveAndIndexesTheRest(t *testing.T) {
	repo := t.TempDir()
	var b strings.Builder
	b.WriteString("decisions:\n")
	for i := 1; i <= 7; i++ {
		fmt.Fprintf(&b, "  - id: D%d\n    decision: 第 %d 条定案\n    paths: [\"src/**\"]\n", i, i)
	}
	writeRegistryIn(t, repo, b.String())
	d := lockedInjectionDelegation(repo, repo)
	got := LockedInjection(d, "改 src/app.go")
	for i := 1; i <= 5; i++ {
		if !strings.Contains(got, fmt.Sprintf("D%d「", i)) {
			t.Errorf("D%d line missing:\n%s", i, got)
		}
	}
	for i := 6; i <= 7; i++ {
		if strings.Contains(got, fmt.Sprintf("D%d「", i)) {
			t.Errorf("D%d should be in the index, not a line:\n%s", i, got)
		}
		if !strings.Contains(got, fmt.Sprintf("D%d 第 %d 条定案", i, i)) {
			t.Errorf("D%d index entry missing:\n%s", i, got)
		}
	}
}

func TestLockedInjectNoHitStillIndexesActiveEntries(t *testing.T) {
	repo := t.TempDir()
	writeRegistryIn(t, repo, `decisions:
  - id: D2
    decision: 第二条定案标题很长很长长长长长长长长长
    paths: ["other/**"]
  - id: D3
    decision: 第三条
    paths: ["elsewhere/**"]
`)
	d := lockedInjectionDelegation(repo, repo)
	got := LockedInjection(d, "改 src/app.go")
	if strings.Contains(got, "「") || !strings.Contains(got, "另有定案：") {
		t.Fatalf("no-hit injection:\n%s", got)
	}
	if !strings.Contains(got, "D2 ") || !strings.Contains(got, "D3 第三条") {
		t.Errorf("index entries missing:\n%s", got)
	}
	line := ""
	for _, one := range strings.Split(got, "\n") {
		if strings.HasPrefix(one, "另有定案：") {
			line = one
		}
	}
	title := strings.Split(strings.TrimPrefix(line, "另有定案："), "；")[0]
	title = strings.TrimSpace(strings.TrimPrefix(title, "D2"))
	if len([]rune(title)) > 20 {
		t.Errorf("index title over 20 runes: %q", title)
	}
}

func TestLockedInjectWithoutPathTokensAddsNothing(t *testing.T) {
	repo := t.TempDir()
	writeRegistryIn(t, repo, `decisions:
  - id: D1
    decision: 源码路径已定
    paths: ["src/**"]
`)
	d := lockedInjectionDelegation(repo, repo)
	if got := LockedInjection(d, "把这件事做完"); got != "" {
		t.Errorf("a brief without path tokens produced %q", got)
	}
}

func TestLockedInjectNoRegistryOrOnlyRetiredAddsNothing(t *testing.T) {
	missing := lockedInjectionDelegation(t.TempDir(), t.TempDir())
	if got := LockedInjection(missing, "改 src/app.go"); got != "" {
		t.Errorf("missing registry produced %q", got)
	}

	repo := t.TempDir()
	writeRegistryIn(t, repo, `decisions:
  - id: D1
    decision: 已作废
    paths: ["src/**"]
    retired: true
`)
	retired := lockedInjectionDelegation(repo, repo)
	if got := LockedInjection(retired, "改 src/app.go"); got != "" {
		t.Errorf("retired entries produced %q", got)
	}
}

func TestLockedInjectReadsSiblingRegistries(t *testing.T) {
	mainRepo := t.TempDir()
	mainWorktree := t.TempDir()
	siblingRepo := t.TempDir()
	siblingWorktree := t.TempDir()
	writeRegistryIn(t, siblingRepo, `decisions:
  - id: D8
    decision: 兄弟仓库的定案
    paths: ["src/**"]
`)
	d := lockedInjectionDelegation(mainRepo, mainWorktree)
	d.Repos = []workspace.RepoTree{{
		Kind: workspace.KindSibling, Name: "sibling", Rel: "../sibling",
		Path: siblingWorktree, RepoKey: "sibling", SourceRepo: siblingRepo,
	}}
	named := filepath.Join(siblingRepo, "src", "a.go")
	got := LockedInjection(d, "改 "+named)
	if !strings.Contains(got, "D8「兄弟仓库的定案」") {
		t.Fatalf("sibling registry was not read:\n%s", got)
	}
}

func TestLockedInjectImplementerPrompt(t *testing.T) {
	r := newRig(t)
	writeRegistryIn(t, r.repo, `decisions:
  - id: D1
    decision: 源码路径已定
    paths: ["src/**"]
`)
	r.plan(RoleImplementer, script("命中", "text 做完了"))
	brief := "命中\n【用户原话】做\n【完成标准】\nC1 做——怎么验：看\n【补充说明】\n改 src/app.go"
	r.wait(r.submit(RoleImplementer, brief))
	prompts := r.prompts(RoleImplementer)
	if len(prompts) == 0 {
		t.Fatal("implementer was not prompted")
	}
	last := prompts[len(prompts)-1]
	if !strings.Contains(last, ImplementerNote) || !strings.Contains(last, "【"+SectionLockedInject+"】") ||
		!strings.Contains(last, "D1「源码路径已定」") {
		t.Fatalf("implementer prompt lacks injection:\n%s", last)
	}
}

func TestFrozenCriteriaStayByteIdenticalWhenBriefRepeats(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, script("重复", "text 做完了"))
	brief := "重复\n【用户原话】做\n【完成标准】\nC1 做——怎么验：看"

	r.wait(r.submit(RoleImplementer, brief))
	first := append([]BriefCriterion(nil), r.delegationRecord().Criteria...)
	r.wait(r.submit(RoleImplementer, brief))
	second := r.delegationRecord().Criteria
	if !reflect.DeepEqual(first, second) || len(first) != 1 || first[0].Text != "做——怎么验：看" {
		t.Fatalf("frozen criteria first %+v, second %+v", first, second)
	}
}
