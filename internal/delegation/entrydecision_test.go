package delegation

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

func writeSourceFile(t *testing.T, repo, rel, content string) {
	t.Helper()
	path := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func gitPorcelain(t *testing.T, repo string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", repo, "status", "--porcelain", "--untracked-files=all")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git status: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func decisionAddCall(id string) Call {
	return Call{
		Command: CmdDecisionAdd, DelegationID: id,
		Decision: "嵌入画布左侧导航固定 160px",
		Paths:    "apps/web/src/canvas/**",
		Guards:   "apps/web/src/canvas/layout.test.tsx",
		Pins:     "apps/web/src/canvas/Layout.tsx:SIDEBAR_WIDTH = 160",
		Mode:     "warn", ReviewBy: "2099-01-01", Source: "abcdef1234567",
	}
}

// add writes the registry of the source checkout and nothing else: no commit,
// no lock file, no audit file in the repository. A commit-like source prints
// the block-mode hint before the result.
func TestClientDecisionAddWritesOnlyRegistryAndHintsCommitSource(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	if err := cc.Run(decisionAddCall(er.id)); err != nil {
		t.Fatalf("decision add: %v\nstderr:\n%s", err, cc.errs.String())
	}
	if !strings.Contains(cc.errs.String(), "source 是提交号，建议考虑 mode: block") {
		t.Errorf("commit-source hint missing from stderr:\n%s", cc.errs.String())
	}
	var res DecisionWriteResult
	decode(t, json.RawMessage(lastOf(t, cc.outLines())), &res)
	if res.Status != "ok" || res.DecisionID != "D1" || res.SHA256 == "" {
		t.Fatalf("add result = %+v", res)
	}
	reg, err := LoadLockedRegistry(er.repo)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	if len(reg.Decisions) != 1 || reg.Decisions[0].ID != "D1" || reg.Decisions[0].Source != "abcdef1234567" || len(reg.Decisions[0].Pins) != 1 {
		t.Fatalf("registry decisions = %+v", reg.Decisions)
	}
	if status := gitPorcelain(t, er.repo); status != "?? docs/decisions/LOCKED.yaml" {
		t.Fatalf("git status = %q, want only the registry file", status)
	}
	var locks []string
	_ = filepath.WalkDir(er.repo, func(path string, item os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(item.Name(), ".lock") {
			locks = append(locks, path)
		}
		return nil
	})
	if len(locks) != 0 {
		t.Fatalf("lock files in source repository: %v", locks)
	}
}

// add --repo selects the sibling repository by Delegation.Repos[].Rel. The
// main repository's registry is not created as a side effect.
func TestClientDecisionAddRepoSelectsSiblingRepository(t *testing.T) {
	er := newEntryRig(t)
	sibling := er.newRepo()
	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	d.Repos = append(d.Repos, workspace.RepoTree{Rel: "../sibling", SourceRepo: sibling, RepoKey: "sibling"})
	if err := er.store.Save(d); err != nil {
		t.Fatal(err)
	}
	cc := newClient(t, er)
	call := decisionAddCall(er.id)
	call.Repo = "../sibling"
	if err := cc.Run(call); err != nil {
		t.Fatalf("decision add --repo: %v", err)
	}
	reg, err := LoadLockedRegistry(sibling)
	if err != nil || len(reg.Decisions) != 1 {
		t.Fatalf("sibling registry: %+v, %v", reg.Decisions, err)
	}
	if _, err := os.Stat(filepath.Join(er.repo, "docs", "decisions", "LOCKED.yaml")); !os.IsNotExist(err) {
		t.Fatalf("main repository registry exists or cannot be stat'ed: %v", err)
	}
	cc = newClient(t, er)
	call.Repo = "../nowhere"
	err = cc.Run(call)
	if exit := exitOf(t, err); exit.Code != ExitFailed || !strings.Contains(exit.Message, "没有 rel 为") {
		t.Fatalf("bad repo exit = %+v", exit)
	}
}

// list --id without --repo reads every registry of the delegation; narrowing
// it by --repo reads that one repository alone.
func TestClientDecisionListWithIDCoversEveryRepositoryAndNarrowsByRepo(t *testing.T) {
	er := newEntryRig(t)
	sibling := er.newRepo()
	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	d.Repos = append(d.Repos, workspace.RepoTree{Rel: "../sibling", SourceRepo: sibling, RepoKey: "sibling"})
	if err := er.store.Save(d); err != nil {
		t.Fatal(err)
	}

	cc := newClient(t, er)
	if err := cc.Run(decisionAddCall(er.id)); err != nil {
		t.Fatalf("add main: %v", err)
	}
	cc = newClient(t, er)
	inSibling := decisionAddCall(er.id)
	inSibling.Repo = "../sibling"
	inSibling.Decision = "兄弟仓库配置冻结"
	if err := cc.Run(inSibling); err != nil {
		t.Fatalf("add sibling: %v", err)
	}

	cc = newClient(t, er)
	if err := cc.Run(Call{Command: CmdDecisionList, DelegationID: er.id}); err != nil {
		t.Fatalf("list all repositories: %v", err)
	}
	text := cc.out.String()
	for _, want := range []string{"仓库 ../sibling", "仓库 .", "嵌入画布左侧导航固定 160px", "兄弟仓库配置冻结"} {
		if !strings.Contains(text, want) {
			t.Errorf("list across repositories lacks %q:\n%s", want, text)
		}
	}

	cc = newClient(t, er)
	if err := cc.Run(Call{Command: CmdDecisionList, DelegationID: er.id, Repo: "../sibling"}); err != nil {
		t.Fatalf("list sibling repository: %v", err)
	}
	text = cc.out.String()
	if !strings.Contains(text, "兄弟仓库配置冻结") || strings.Contains(text, "嵌入画布左侧导航固定 160px") {
		t.Fatalf("narrowed list is not the sibling repository alone:\n%s", text)
	}
}

// The whole add→retire→list chain: list shows the entry fields, touch and
// release counts, expired review, a stale entry, and the latest retire audit's
// time and verbatim user words.
func TestClientDecisionAddRetireListChain(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	if err := cc.Run(decisionAddCall(er.id)); err != nil {
		t.Fatalf("add D1: %v", err)
	}
	writeSourceFile(t, er.repo, "apps/web/src/canvas/Layout.tsx", "export const SIDEBAR_WIDTH = 160\n")
	writeSourceFile(t, er.repo, "apps/web/src/canvas/layout.test.tsx", "test('layout', () => {})\n")

	cc = newClient(t, er)
	second := decisionAddCall(er.id)
	second.Decision = "旧实验通道不许再改"
	second.Paths, second.Guards = "missing/**", "missing-guard/**"
	second.Pins, second.Mode, second.ReviewBy, second.Source = "", "block", "2000-01-01", "用户说旧通道封存"
	if err := cc.Run(second); err != nil {
		t.Fatalf("add D2: %v", err)
	}

	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	d.LockReleases = []LockRelease{{ID: "D1", At: time.Now(), UserSaid: "用户说宽度可改"}}
	if err := er.store.Save(d); err != nil {
		t.Fatal(err)
	}
	ended := time.Date(2026, 12, 15, 12, 0, 0, 0, time.Local)
	if err := er.store.SaveRun(Run{
		DelegationID: er.id, Number: 1, Role: RoleImplementer, Status: StatusCompleted, EndedAt: &ended,
		LockedTouched: []LockedTouch{{ID: "D1", Files: []string{"apps/web/src/canvas/Layout.tsx"}}},
	}); err != nil {
		t.Fatal(err)
	}

	cc = newClient(t, er)
	retire := Call{Command: CmdDecisionRetire, DelegationID: er.id, Decision: "D1", Reason: "用户说这条已经过时，不用再锁"}
	if err := cc.Run(retire); err != nil {
		t.Fatalf("retire: %v", err)
	}
	var retired DecisionWriteResult
	decode(t, json.RawMessage(lastOf(t, cc.outLines())), &retired)
	if retired.Status != "ok" || retired.DecisionID != "D1" {
		t.Fatalf("retire result = %+v", retired)
	}

	cc = newClient(t, er)
	if err := cc.Run(Call{Command: CmdDecisionList, DelegationID: er.id}); err != nil {
		t.Fatalf("list: %v", err)
	}
	text := cc.out.String()
	for _, want := range []string{
		"D1 [warn] 嵌入画布左侧导航固定 160px",
		"paths: apps/web/src/canvas/**；guards: apps/web/src/canvas/layout.test.tsx",
		"触及 1 次；最近触及：2026-12-15；retired: true",
		"解除 1 次",
		"最近 retire：",
		"原话：用户说这条已经过时，不用再锁",
		"D2 [block] 旧实验通道不许再改",
		"触及 0 次；最近触及：-；retired: false",
		"此条已失效",
		"请复核",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("list output lacks %q:\n%s", want, text)
		}
	}
}

// Without --id list reads the registry of the repository containing the
// caller's directory. It writes nothing.
func TestClientDecisionListWithoutIDUsesCurrentRepository(t *testing.T) {
	er := newEntryRig(t)
	cc := newClient(t, er)
	if err := cc.Run(decisionAddCall(er.id)); err != nil {
		t.Fatalf("add: %v", err)
	}
	cc = newClient(t, er)
	cc.Client.Dir = er.repo
	before := gitPorcelain(t, er.repo)
	if err := cc.Run(Call{Command: CmdDecisionList}); err != nil {
		t.Fatalf("list without --id: %v", err)
	}
	if !strings.Contains(cc.out.String(), "D1 [warn] 嵌入画布左侧导航固定 160px") {
		t.Fatalf("list output:\n%s", cc.out.String())
	}
	if after := gitPorcelain(t, er.repo); after != before {
		t.Fatalf("list changed the repository: before %q after %q", before, after)
	}
}

func TestClientDecisionUsageValidation(t *testing.T) {
	er := newEntryRig(t)
	for _, c := range []struct {
		name string
		call Call
		want string
	}{
		{"missing decision", func() Call { call := decisionAddCall(er.id); call.Decision = ""; return call }(), "--decision"},
		{"missing paths", func() Call { call := decisionAddCall(er.id); call.Paths = ""; return call }(), "--paths"},
		{"missing guards", func() Call { call := decisionAddCall(er.id); call.Guards = ""; return call }(), "--guards"},
		{"decision too long", func() Call { call := decisionAddCall(er.id); call.Decision = strings.Repeat("字", 61); return call }(), "超过 60 字"},
		{"bad mode", func() Call { call := decisionAddCall(er.id); call.Mode = "stop"; return call }(), "warn 或 block"},
		{"bad review date", func() Call { call := decisionAddCall(er.id); call.ReviewBy = "2026-2-3"; return call }(), "YYYY-MM-DD"},
		{"bad pin", func() Call { call := decisionAddCall(er.id); call.Pins = "no-colon"; return call }(), "file:contains"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cc := newClient(t, er)
			err := cc.Run(c.call)
			if exit := exitOf(t, err); exit.Code != ExitUsage || !strings.Contains(exit.Message, c.want) {
				t.Fatalf("exit = %+v, want usage error saying %q", exit, c.want)
			}
		})
	}
}
