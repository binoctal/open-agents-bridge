package delegation

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func decisionWriteInput() lockedDecisionAddInput {
	return lockedDecisionAddInput{
		Decision: "嵌入画布左侧导航固定 160px",
		Paths:    []string{"apps/web/src/canvas/**"},
		Guards:   []string{"apps/web/src/canvas/layout.test.tsx"},
		Pins:     []LockedPin{{File: "apps/web/src/canvas/Layout.tsx", Contains: "SIDEBAR_WIDTH = 160"}},
		Mode:     "warn",
		ReviewBy: "2099-01-01",
		Source:   "用户说左侧导航固定 160px",
	}
}

func TestLockedDecisionAddAllocatesIDsAndWritesDefaults(t *testing.T) {
	for _, c := range []struct {
		name     string
		existing string
		wantID   string
	}{
		{"empty registry", "", "D1"},
		{"retired ids still count", "decisions:\n  - id: D1\n    decision: 第一条\n    retired: false\n  - id: D2\n    decision: 第二条\n    retired: true\n", "D3"},
		{"gap does not get reused", "decisions:\n  - id: D7\n    decision: 第七条\n    retired: true\n", "D8"},
	} {
		t.Run(c.name, func(t *testing.T) {
			configDir := t.TempDir()
			source := t.TempDir()
			if c.existing != "" {
				writeRegistryIn(t, source, c.existing)
			}
			repo := lockedRepoState{rel: ".", source: source, repoKey: "repo"}
			now := time.Date(2026, 12, 16, 10, 30, 0, 0, time.Local)
			written, err := writeLockedDecisionAdd(configDir, "dl-aaaaaa", repo, decisionWriteInput(), now)
			if err != nil {
				t.Fatalf("add: %v", err)
			}
			if written.ID != c.wantID {
				t.Fatalf("id = %s, want %s", written.ID, c.wantID)
			}
			reg, err := LoadLockedRegistry(source)
			if err != nil {
				t.Fatalf("load after add: %v", err)
			}
			if len(reg.Decisions) == 0 {
				t.Fatal("no decision was written")
			}
			got := reg.Decisions[len(reg.Decisions)-1]
			if got.ID != c.wantID || got.Decision != decisionWriteInput().Decision || got.Approved != "2026-12-16" || got.Retired {
				t.Fatalf("written entry = %+v", got)
			}
			if len(got.Paths) != 1 || len(got.Guards) != 1 || len(got.Pins) != 1 || got.Mode != "warn" || got.ReviewBy != "2099-01-01" || got.Source == "" {
				t.Fatalf("written fields = %+v", got)
			}
		})
	}
}

func TestLockedDecisionWritePreservesCommentsAndLeavesNoLockInSource(t *testing.T) {
	configDir := t.TempDir()
	source := t.TempDir()
	writeRegistryIn(t, source, `# 登记表头部说明：逐字保留
decisions:
  # D1 是人手写的定案，不能改它的语义
  - id: D1
    decision: 第一条
    paths: ["src/**"]  # 行尾注释也保留
    guards: ["tests/guard.test.ts"]
    mode: warn
    retired: false
# 文件尾部说明：也逐字保留
`)
	repo := lockedRepoState{rel: ".", source: source, repoKey: "repo"}
	if _, err := writeLockedDecisionAdd(configDir, "dl-aaaaaa", repo, decisionWriteInput(), time.Now()); err != nil {
		t.Fatalf("add: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(source, "docs", "decisions", "LOCKED.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, comment := range []string{
		"# 登记表头部说明：逐字保留",
		"# D1 是人手写的定案，不能改它的语义",
		"# 行尾注释也保留",
		"# 文件尾部说明：也逐字保留",
	} {
		if !strings.Contains(text, comment) {
			t.Errorf("comment %q missing after write:\n%s", comment, text)
		}
	}
	var locks []string
	_ = filepath.WalkDir(source, func(path string, item os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(item.Name(), ".lock") {
			locks = append(locks, path)
		}
		return nil
	})
	if len(locks) != 0 {
		t.Fatalf("lock files left in source repository: %v", locks)
	}
}

func TestLockedDecisionAddPreservesExistingBytes(t *testing.T) {
	raw := `# 头部注释和缩进都保持原样
decisions:
    -   id: D1
        decision: 第一条
        paths: ["src/**"]  # 行尾注释不动
        guards: ["tests/guard.test.ts"]
`
	var id string
	got, err := mutateLockedRegistryAdd([]byte(raw), decisionWriteInput(), time.Date(2026, 12, 16, 0, 0, 0, 0, time.Local), &id)
	if err != nil {
		t.Fatalf("add mutate: %v", err)
	}
	if !strings.HasPrefix(string(got), raw) {
		t.Fatalf("existing bytes were rewritten:\n--- got ---\n%s\n--- original ---\n%s", got, raw)
	}
	if id != "D2" || !strings.Contains(string(got)[len(raw):], "id: D2") {
		t.Fatalf("appended fragment: id=%s\n%s", id, string(got)[len(raw):])
	}
}

func TestLockedDecisionAddCreatesHeaderedRegistry(t *testing.T) {
	configDir := t.TempDir()
	source := t.TempDir()
	repo := lockedRepoState{rel: ".", source: source, repoKey: "repo"}
	if _, err := writeLockedDecisionAdd(configDir, "dl-aaaaaa", repo, decisionWriteInput(), time.Now()); err != nil {
		t.Fatalf("add: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(source, "docs", "decisions", "LOCKED.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.HasPrefix(text, "# 定案登记表（ADR 0018）\n") || !strings.Contains(text, "decisions:") {
		t.Fatalf("new registry has no explanatory header or decisions list:\n%s", text)
	}
}

func TestLockedDecisionAddAndRetireUpdateSnapshotAndAudit(t *testing.T) {
	configDir := t.TempDir()
	source := t.TempDir()
	repo := lockedRepoState{rel: ".", source: source, repoKey: "repo"}
	now := time.Now()
	written, err := writeLockedDecisionAdd(configDir, "dl-aaaaaa", repo, decisionWriteInput(), now)
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	reg, err := LoadLockedRegistry(source)
	if err != nil {
		t.Fatalf("load after add: %v", err)
	}
	if tampered, err := VerifyLockedSnapshot(configDir, lockedSnapshotKey("dl-aaaaaa", "repo"), reg); err != nil || tampered {
		t.Fatalf("snapshot after add: tampered=%v err=%v", tampered, err)
	}
	afterAdd, err := os.ReadFile(filepath.Join(source, "docs", "decisions", "LOCKED.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !lockedAuditChainCovers(configDir, "repo", nil, afterAdd) {
		t.Fatal("the audited add does not explain the change from no registry")
	}

	if _, err := writeLockedDecisionRetire(configDir, "dl-aaaaaa", repo, written.ID, "用户说这条不用锁了", now.Add(time.Minute)); err != nil {
		t.Fatalf("retire: %v", err)
	}
	reg, err = LoadLockedRegistry(source)
	if err != nil {
		t.Fatalf("load after retire: %v", err)
	}
	if len(reg.Decisions) != 1 || !reg.Decisions[0].Retired {
		t.Fatalf("retired entry = %+v", reg.Decisions)
	}
	if tampered, err := VerifyLockedSnapshot(configDir, lockedSnapshotKey("dl-aaaaaa", "repo"), reg); err != nil || tampered {
		t.Fatalf("snapshot after retire: tampered=%v err=%v", tampered, err)
	}
	audits, err := lockedCommandAudits(configDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(audits) != 2 || audits[0].Command != CmdDecisionAdd || audits[1].Command != CmdDecisionRetire {
		t.Fatalf("audits = %+v", audits)
	}
	if audits[1].DecisionID != written.ID || audits[1].UserSaid != "用户说这条不用锁了" || audits[1].BeforeSHA256 == "" || audits[1].AfterSHA256 == "" {
		t.Fatalf("retire audit = %+v", audits[1])
	}
	afterRetire, err := os.ReadFile(filepath.Join(source, "docs", "decisions", "LOCKED.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !lockedAuditChainCovers(configDir, "repo", nil, afterRetire) {
		t.Fatal("the add→retire audit chain does not explain the final registry")
	}
	if lockedAuditChainCovers(configDir, "repo", nil, append(afterRetire, '\n')) {
		t.Fatal("an unaudited extra change is covered by the audit chain")
	}
}

func TestLockedDecisionConcurrentAddsStayChained(t *testing.T) {
	configDir := t.TempDir()
	source := t.TempDir()
	repo := lockedRepoState{rel: ".", source: source, repoKey: "repo"}
	const n = 4
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			input := decisionWriteInput()
			input.Decision = strings.Repeat("定", i+1)
			_, err := writeLockedDecisionAdd(configDir, "dl-aaaaaa", repo, input, time.Now())
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent add: %v", err)
		}
	}
	reg, err := LoadLockedRegistry(source)
	if err != nil || len(reg.Decisions) != n {
		t.Fatalf("registry after concurrent adds: %+v, %v", reg.Decisions, err)
	}
	seen := map[string]bool{}
	for _, d := range reg.Decisions {
		if seen[d.ID] {
			t.Fatalf("duplicate id in %+v", reg.Decisions)
		}
		seen[d.ID] = true
	}
	final, err := os.ReadFile(filepath.Join(source, "docs", "decisions", "LOCKED.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !lockedAuditChainCovers(configDir, "repo", nil, final) {
		t.Fatal("concurrent audited adds do not form a continuous chain")
	}
}

func TestLockedDecisionValidationAndCommitHashHintShape(t *testing.T) {
	valid := decisionWriteInput()
	for _, c := range []struct {
		name   string
		change func(*lockedDecisionAddInput)
		want   string
	}{
		{"empty decision", func(in *lockedDecisionAddInput) { in.Decision = " " }, "--decision"},
		{"decision too long", func(in *lockedDecisionAddInput) { in.Decision = strings.Repeat("字", 61) }, "超过 60 字"},
		{"missing paths", func(in *lockedDecisionAddInput) { in.Paths = nil }, "--paths"},
		{"missing guards", func(in *lockedDecisionAddInput) { in.Guards = nil }, "--guards"},
		{"bad mode", func(in *lockedDecisionAddInput) { in.Mode = "stop" }, "warn 或 block"},
		{"bad review date", func(in *lockedDecisionAddInput) { in.ReviewBy = "2026-2-3" }, "YYYY-MM-DD"},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := valid
			c.change(&in)
			err := validateLockedDecisionAdd(in)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %v, want one saying %q", err, c.want)
			}
		})
	}
	for _, c := range []struct {
		text string
		want bool
	}{
		{"abcdef1", true}, {"0123456789abcdef0123456789abcdef01234567", true},
		{"abcdef", false}, {"abcdefg", false}, {"用户说可以", false}, {"", false},
	} {
		if got := looksLikeCommitHash(c.text); got != c.want {
			t.Errorf("looksLikeCommitHash(%q) = %v, want %v", c.text, got, c.want)
		}
	}
}

func TestLockedDecisionRetireChangesOnlyTheBooleanToken(t *testing.T) {
	raw := `# 头部注释保持原位
decisions:
    -   id: D1
        decision: 第一条
        retired: false  # 行尾注释保持原位
    - id: D2
      decision: 第二条
      retired: false
# 尾部注释保持原位
`
	got, err := mutateLockedRegistryRetire([]byte(raw), "D1")
	if err != nil {
		t.Fatalf("retire mutate: %v", err)
	}
	want := strings.Replace(raw, "retired: false", "retired: true", 1)
	if string(got) != want {
		t.Fatalf("retire changed more than the boolean token:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestLockedDecisionRetireErrors(t *testing.T) {
	configDir := t.TempDir()
	source := t.TempDir()
	writeRegistryIn(t, source, `decisions:
  - id: D1
    decision: 第一条
    mode: warn
    retired: true
`)
	repo := lockedRepoState{rel: ".", source: source, repoKey: "repo"}
	if _, err := writeLockedDecisionRetire(configDir, "dl-aaaaaa", repo, "D9", "用户说不用锁", time.Now()); err == nil || !strings.Contains(err.Error(), "没有定案 D9") {
		t.Fatalf("missing id error = %v", err)
	}
	if _, err := writeLockedDecisionRetire(configDir, "dl-aaaaaa", repo, "D1", "用户说不用锁", time.Now()); err == nil || !strings.Contains(err.Error(), "已经 retired") {
		t.Fatalf("already retired error = %v", err)
	}
}

// An audited decision write made by another delegation while this round runs
// is not registry tampering: the round-end hash differs from the round-start
// hash, but the audit chain derives it exactly.
func TestLockedRoundEndAcceptsAuditedDecisionWriteFromAnotherDelegation(t *testing.T) {
	r := newRig(t)
	writeRegistryIn(t, r.repo, `decisions:
  - id: D1
    decision: 第一条
    mode: warn
`)
	other := r.delegation("other")
	r.plan(RoleImplementer, script("等一下", "sleep 1200", "text 做完了"))

	tk := r.submit(RoleImplementer, "跑一轮", func(req *Request) { req.DelegationID = other })
	r.waitProcesses(RoleImplementer, 1)
	repo := lockedRepoState{rel: ".", source: r.repo, repoKey: r.tree.RepoKey}
	if _, err := writeLockedDecisionAdd(r.cfgDir, r.id, repo, decisionWriteInput(), time.Now()); err != nil {
		t.Fatalf("audited add: %v", err)
	}

	res := r.wait(tk)
	assertStatus(t, res, StatusCompleted)
	if problemOf(res.Problems, ProblemRegistryTampered) != nil {
		t.Fatalf("audited decision write was reported as registry_tampered: %s", toJSON(t, res.Problems))
	}
}
