package delegation

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runMergeForTest(t *testing.T, er *entryRig, delegationID, message string) MergeResult {
	t.Helper()
	req := request(CmdMerge, "req-merge", delegationID)
	req.CommitMessage = message
	c := dialEntry(t, er.entry)
	c.send(req)
	_, result := c.answer()
	var out MergeResult
	decode(t, result.Result, &out)
	return out
}

func headAndStatus(t *testing.T, r *rig, dir string) (string, string) {
	t.Helper()
	return mustGit(t, r, dir, "rev-parse", "HEAD"), mustGit(t, r, dir, "status", "--porcelain")
}

func assertNothingCommitted(t *testing.T, r *rig, dir, head, status string) {
	t.Helper()
	gotHead, gotStatus := headAndStatus(t, r, dir)
	if gotHead != head {
		t.Fatalf("HEAD moved from %s to %s", head, gotHead)
	}
	if gotStatus != status {
		t.Fatalf("worktree status changed from %q to %q", status, gotStatus)
	}
}

func addLockReleases(t *testing.T, er *entryRig, delegationID string, releases ...LockRelease) {
	t.Helper()
	d, err := er.store.Load(delegationID)
	if err != nil {
		t.Fatal(err)
	}
	d.LockReleases = append(d.LockReleases, releases...)
	if err := er.store.Save(d); err != nil {
		t.Fatal(err)
	}
}

func initMergeDelegation(t *testing.T, er *entryRig, name string, siblings []string) InitResult {
	t.Helper()
	r := er.rig
	r.installCommand("true")
	cfg := r.copyConfig()
	cfg.Repos = siblings
	r.setConfig(cfg)
	c := dialEntry(t, er.entry)
	_, res, _ := readInit(t, c, initRequest("req-init-"+name, r.repo, name, ""))
	if res.Status != "ok" {
		t.Fatalf("init = %+v", res)
	}
	return res
}

func TestMergePrecheckRefusesMainRepoViolationBeforeCommit(t *testing.T) {
	er := newEntryRig(t)
	writeRegistryIn(t, er.repo, `decisions:
  - id: D1
    decision: 守门文件不许改
    guards: ["README.md"]
    source: "用户拍板的原话"
    mode: block
`)
	writeRoundFile(t, er.tree.Path, "README.md", "# changed\n")
	head, status := headAndStatus(t, er.rig, er.tree.Path)

	res := runMergeForTest(t, er, er.id, "feat: change")
	if res.Status != StatusFailed {
		t.Fatalf("merge = %+v", res)
	}
	for _, want := range []string{
		"没有提交任何仓库", "定案 D1", "守门文件不许改", "用户拍板的原话", "README.md",
		"delegate lock-release --decision D1 --user-said", "改掉对该文件的改动后再合并",
	} {
		if !strings.Contains(res.Reason, want) {
			t.Fatalf("reason lacks %q: %s", want, res.Reason)
		}
	}
	assertNothingCommitted(t, er.rig, er.tree.Path, head, status)
}

func TestMergePrecheckRefusesSiblingViolationBeforeAnyRepositoryCommits(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	sibling := r.newRepo()
	init := initMergeDelegation(t, er, "pre-sibling", []string{sibling})
	if len(init.Repos) != 1 {
		t.Fatalf("repos = %+v", init.Repos)
	}
	sib := init.Repos[0]
	writeRegistryIn(t, sibling, `decisions:
  - id: DS
    decision: 兄弟仓库守门不许改
    guards: ["README.md"]
    source: "用户批准的边界"
    mode: block
`)
	writeRoundFile(t, sib.Path, "README.md", "# sibling changed\n")
	mainHead, mainStatus := headAndStatus(t, r, init.Workspace)
	sibHead, sibStatus := headAndStatus(t, r, sib.Path)

	res := runMergeForTest(t, er, init.DelegationID, "feat: sibling")
	if res.Status != StatusFailed || !strings.Contains(res.Reason, "定案 DS") || !strings.Contains(res.Reason, "兄弟仓库守门不许改") {
		t.Fatalf("merge = %+v", res)
	}
	assertNothingCommitted(t, r, init.Workspace, mainHead, mainStatus)
	assertNothingCommitted(t, r, sib.Path, sibHead, sibStatus)
}

func TestMergePrecheckRefusesRegistryParseFailure(t *testing.T) {
	er := newEntryRig(t)
	writeRegistryIn(t, er.repo, "decisions:\n  - id: D1\n    decision: [broken\n")
	writeRoundFile(t, er.tree.Path, "ordinary.txt", "changed\n")
	head, status := headAndStatus(t, er.rig, er.tree.Path)

	res := runMergeForTest(t, er, er.id, "feat: ordinary")
	if res.Status != StatusFailed || !strings.Contains(res.Reason, "登记表解析失败") || !strings.Contains(res.Reason, "LOCKED.yaml") {
		t.Fatalf("merge = %+v", res)
	}
	assertNothingCommitted(t, er.rig, er.tree.Path, head, status)
}

func TestMergePrecheckRefusesUnreadableRegistry(t *testing.T) {
	er := newEntryRig(t)
	if err := os.MkdirAll(filepath.Join(er.repo, "docs", "decisions", "LOCKED.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeRoundFile(t, er.tree.Path, "ordinary.txt", "changed\n")
	head, status := headAndStatus(t, er.rig, er.tree.Path)

	res := runMergeForTest(t, er, er.id, "feat: ordinary")
	if res.Status != StatusFailed || !strings.Contains(res.Reason, "登记表读不到") || !strings.Contains(res.Reason, "LOCKED.yaml") {
		t.Fatalf("merge = %+v", res)
	}
	assertNothingCommitted(t, er.rig, er.tree.Path, head, status)
}

func TestMergePrecheckRefusesMissingBaseline(t *testing.T) {
	er := newEntryRig(t)
	writeRegistryIn(t, er.repo, `decisions:
  - id: D1
    decision: 守门文件不许改
    guards: ["README.md"]
    mode: block
`)
	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	d.BaseCommit = ""
	if err := er.store.Save(d); err != nil {
		t.Fatal(err)
	}
	writeRoundFile(t, er.tree.Path, "ordinary.txt", "changed\n")
	head, status := headAndStatus(t, er.rig, er.tree.Path)

	res := runMergeForTest(t, er, er.id, "feat: ordinary")
	if res.Status != StatusFailed || !strings.Contains(res.Reason, "没有基线提交") {
		t.Fatalf("merge = %+v", res)
	}
	assertNothingCommitted(t, er.rig, er.tree.Path, head, status)
}

func TestMergePrecheckAllowsReleasedWarnMissingRegistryAndLateRelease(t *testing.T) {
	t.Run("released block touch", func(t *testing.T) {
		er := newEntryRig(t)
		writeRegistryIn(t, er.repo, `decisions:
  - id: D1
    decision: 守门文件不许改
    guards: ["README.md"]
    mode: block
`)
		writeRoundFile(t, er.tree.Path, "README.md", "# changed\n")
		addLockReleases(t, er, er.id, LockRelease{ID: "D1", UserSaid: "用户说可以改", At: time.Now()})
		if res := runMergeForTest(t, er, er.id, "feat: released"); res.Status != "ok" {
			t.Fatalf("merge = %+v", res)
		}
	})

	t.Run("warn touch", func(t *testing.T) {
		er := newEntryRig(t)
		writeRegistryIn(t, er.repo, `decisions:
  - id: DW
    decision: 只提醒
    guards: ["README.md"]
    mode: warn
`)
		writeRoundFile(t, er.tree.Path, "README.md", "# changed\n")
		if res := runMergeForTest(t, er, er.id, "feat: warn"); res.Status != "ok" {
			t.Fatalf("merge = %+v", res)
		}
	})

	t.Run("no registry", func(t *testing.T) {
		er := newEntryRig(t)
		writeRoundFile(t, er.tree.Path, "README.md", "# changed\n")
		if res := runMergeForTest(t, er, er.id, "feat: no registry"); res.Status != "ok" {
			t.Fatalf("merge = %+v", res)
		}
	})

	t.Run("release recorded after the round started", func(t *testing.T) {
		er := newEntryRig(t)
		writeRegistryIn(t, er.repo, `decisions:
  - id: DL
    decision: 晚解除也生效
    guards: ["guard.txt"]
    mode: block
`)
		er.plan(RoleImplementer, script("改守门", "edit guard.txt changed\\n", "text 做完了"))
		round := er.wait(er.submit(RoleImplementer, "改守门"))
		assertStatus(t, round, StatusCompleted)
		if problemOf(round.Problems, ProblemGuardModified) == nil {
			t.Fatalf("round lacks guard_modified: %s", toJSON(t, round.Problems))
		}
		addLockReleases(t, er, er.id, LockRelease{ID: "DL", UserSaid: "用户后来同意", At: time.Now()})
		if res := runMergeForTest(t, er, er.id, "feat: late release"); res.Status != "ok" {
			t.Fatalf("merge = %+v", res)
		}
	})
}

func TestMergePrecheckAllowsPureRenameWithHighSimilarity(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	var oldLines, newLines []string
	for i := 1; i <= 100; i++ {
		line := fmt.Sprintf("line %d", i)
		oldLines = append(oldLines, line)
		if i == 100 {
			line = "line changed"
		}
		newLines = append(newLines, line)
	}
	writeRoundFile(t, r.repo, "guard-old.txt", strings.Join(oldLines, "\n")+"\n")
	mustGit(t, r, r.repo, "add", "guard-old.txt")
	mustGit(t, r, r.repo, "commit", "-q", "-m", "add guard")
	init := initMergeDelegation(t, er, "pure-rename", nil)
	writeRegistryIn(t, r.repo, `decisions:
  - id: DR
    decision: 守门文件不许改
    guards: ["guard-old.txt"]
    mode: block
`)
	if err := os.Rename(filepath.Join(init.Workspace, "guard-old.txt"), filepath.Join(init.Workspace, "guard-new.txt")); err != nil {
		t.Fatal(err)
	}
	writeRoundFile(t, init.Workspace, "guard-new.txt", strings.Join(newLines, "\n")+"\n")

	if res := runMergeForTest(t, er, init.DelegationID, "feat: rename"); res.Status != "ok" {
		t.Fatalf("merge = %+v", res)
	}
}

func TestMergeTrailerWritesSortedSanitizedDecisionTrailers(t *testing.T) {
	er := newEntryRig(t)
	writeRegistryIn(t, er.repo, `decisions:
  - id: D2
    decision: 第二个守门
    guards: ["guard-two.txt"]
    mode: block
  - id: D1
    decision: 第一个守门
    guards: ["guard-one.txt"]
    mode: block
`)
	writeRoundFile(t, er.tree.Path, "guard-one.txt", "one\n")
	writeRoundFile(t, er.tree.Path, "guard-two.txt", "two\n")
	addLockReleases(t, er, er.id,
		LockRelease{ID: "D2", UserSaid: "第一行\n\"可以\" 改", At: time.Now()},
		LockRelease{ID: "D1", UserSaid: "同意改", At: time.Now()},
	)

	res := runMergeForTest(t, er, er.id, "feat: locked")
	if res.Status != "ok" {
		t.Fatalf("merge = %+v", res)
	}
	message := mustGit(t, er.rig, er.tree.Path, "log", "-1", "--format=%B")
	want := "feat: locked\n\n" +
		"Decision-Unlocked: D1 \"同意改\"\n" +
		"Decision-Unlocked: D2 \"第一行 '可以' 改\"\n" +
		"Delegation: " + er.id
	if message != want {
		t.Fatalf("commit message:\n%s\nwant:\n%s", message, want)
	}
}

func TestMergeTrailerAbsentWithoutAnUnlockedTouch(t *testing.T) {
	er := newEntryRig(t)
	writeRegistryIn(t, er.repo, `decisions:
  - id: D1
    decision: 守门文件不许改
    guards: ["guard.txt"]
    mode: block
`)
	addLockReleases(t, er, er.id, LockRelease{ID: "D1", UserSaid: "同意改", At: time.Now()})
	writeRoundFile(t, er.tree.Path, "ordinary.txt", "ordinary\n")

	res := runMergeForTest(t, er, er.id, "feat: ordinary")
	if res.Status != "ok" {
		t.Fatalf("merge = %+v", res)
	}
	if message := mustGit(t, er.rig, er.tree.Path, "log", "-1", "--format=%B"); message != "feat: ordinary" {
		t.Fatalf("commit message %q, want the original message", message)
	}
}

func TestMergeTrailerUserSaidTruncatesAfterEightyRunes(t *testing.T) {
	got := lockedMergeUserSaid(strings.Repeat("字", 81))
	if !strings.HasSuffix(got, "…") || len([]rune(got)) != 81 {
		t.Fatalf("truncated userSaid %q (%d runes)", got, len([]rune(got)))
	}
}
