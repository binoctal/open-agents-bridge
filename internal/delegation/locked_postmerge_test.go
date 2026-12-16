package delegation

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// C1: a successful merge writes the touch snapshot into the delegation
// record. A warn entry whose paths are touched and not released reads
// unlocked:false; a released one reads unlocked:true.
func TestMergeWritesLockedSnapshotWithUnlockedFlags(t *testing.T) {
	er := newEntryRig(t)
	writeRegistryIn(t, er.repo, `decisions:
  - id: DW
    decision: 警告条目
    paths: ["warned.txt"]
    mode: warn
  - id: DR
    decision: 解除过的条目
    paths: ["released.txt"]
    mode: warn
`)
	writeRoundFile(t, er.tree.Path, "warned.txt", "warn\n")
	writeRoundFile(t, er.tree.Path, "released.txt", "released\n")
	addLockReleases(t, er, er.id, LockRelease{ID: "DR", UserSaid: "用户同意", At: time.Now()})

	if res := runMergeForTest(t, er, er.id, "feat: snapshot"); res.Status != "ok" {
		t.Fatalf("merge = %+v", res)
	}
	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	if d.MergedLocked == nil {
		t.Fatal("record has no merge snapshot")
	}
	byID := map[string]LockedTouch{}
	for _, touch := range d.MergedLocked.Touches {
		byID[touch.ID] = touch
	}
	tw, ok := byID["DW"]
	if !ok {
		t.Fatalf("snapshot lacks DW: %+v", d.MergedLocked.Touches)
	}
	if tw.Unlocked {
		t.Errorf("DW unlocked = true, want false")
	}
	tr, ok := byID["DR"]
	if !ok {
		t.Fatalf("snapshot lacks DR: %+v", d.MergedLocked.Touches)
	}
	if !tr.Unlocked {
		t.Errorf("DR unlocked = false, want true")
	}
}

// C1: a merge that touched nothing writes an empty snapshot, which is not
// the same as no snapshot at all.
func TestMergeWithoutTouchesWritesAnEmptySnapshot(t *testing.T) {
	er := newEntryRig(t)
	writeRoundFile(t, er.tree.Path, "ordinary.txt", "ordinary\n")
	if res := runMergeForTest(t, er, er.id, "feat: ordinary"); res.Status != "ok" {
		t.Fatalf("merge = %+v", res)
	}
	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	if d.MergedLocked == nil {
		t.Fatal("record has no merge snapshot; want an empty one")
	}
	if len(d.MergedLocked.Touches) != 0 {
		t.Errorf("touches = %+v, want none", d.MergedLocked.Touches)
	}
}

// mergedAndMarked is a delegation merged through `delegate merge` with the
// warn entry DW touched and not released.
func mergedAndMarked(t *testing.T, er *entryRig) {
	t.Helper()
	writeRegistryIn(t, er.repo, `decisions:
  - id: DW
    decision: 警告条目
    paths: ["warned.txt"]
    mode: warn
`)
	writeRoundFile(t, er.tree.Path, "warned.txt", "warn\n")
	if res := runMergeForTest(t, er, er.id, "feat: marked"); res.Status != "ok" {
		t.Fatalf("merge = %+v", res)
	}
}

// C1: the snapshot survives archiving — the worktree goes, the record keeps
// it, and list --all and log still read the delegation's records.
func TestMergedLockedSnapshotSurvivesArchiving(t *testing.T) {
	er := newEntryRig(t)
	if res := runRound(t, er, "before-archive"); res.err != nil {
		t.Fatalf("round = %v", res.err)
	}
	mergedAndMarked(t, er)
	// Archiving asks for the branch to be somewhere else; merge it into the
	// source repository as the printed instructions say.
	mustGit(t, er.rig, er.repo, "merge", "-q", "--no-edit", er.tree.Branch)
	if res := archiveVia(t, er, "req-archive", er.id, false); res.Status != "ok" {
		t.Fatalf("archive = %+v", res)
	}

	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	if d.MergedLocked == nil || len(d.MergedLocked.Touches) == 0 {
		t.Fatalf("snapshot after archive = %+v", d.MergedLocked)
	}
	found := false
	for _, touch := range d.MergedLocked.Touches {
		if touch.ID == "DW" && !touch.Unlocked {
			found = true
		}
	}
	if !found {
		t.Errorf("DW unlocked:false missing after archive: %+v", d.MergedLocked.Touches)
	}

	res := askList(t, er, er.repo, true)
	if !strings.Contains(res.Text, "已合并且推翻了未批准的定案：DW") {
		t.Errorf("list --all lacks the mark after archiving:\n%s", res.Text)
	}

	c := dialEntry(t, er.entry)
	var log LogResult
	decode(t, c.ask(request(CmdLog, "req-log-archive", er.id)), &log)
	if log.Status != StatusCompleted || log.Run != 1 {
		t.Errorf("log after archiving = %+v", log)
	}
}

// C2: a merged delegation whose snapshot holds an unresolved touch is marked
// in list and status output with the entry ids; one without is not.
func TestPostmergeMarkingInListAndStatus(t *testing.T) {
	t.Run("marked", func(t *testing.T) {
		er := newEntryRig(t)
		mergedAndMarked(t, er)
		res := askList(t, er, er.repo, false)
		if !strings.Contains(res.Text, "已合并且推翻了未批准的定案：DW") {
			t.Errorf("list text lacks the mark:\n%s", res.Text)
		}
		found := false
		for _, lp := range res.Delegations {
			if lp.DelegationID == er.id {
				found = true
				if lp.LockedMergedWarning == "" {
					t.Errorf("listed delegation lacks the warning: %+v", lp)
				}
			}
		}
		if !found {
			t.Fatal("the delegation is not listed")
		}

		snap, err := er.m.Snapshot(er.id)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(snap.LockedMergedWarning, "DW") {
			t.Errorf("status snapshot warning = %q", snap.LockedMergedWarning)
		}
		status, blob := askStatus(t, er.entry, "req-status-marked", er.id)
		if status.Status != "ok" || !strings.Contains(string(blob), "已合并且推翻了未批准的定案：DW") {
			t.Errorf("status output lacks the mark: %s", blob)
		}
	})

	t.Run("not marked without unresolved touches", func(t *testing.T) {
		er := newEntryRig(t)
		writeRoundFile(t, er.tree.Path, "ordinary.txt", "ordinary\n")
		if res := runMergeForTest(t, er, er.id, "feat: clean"); res.Status != "ok" {
			t.Fatalf("merge = %+v", res)
		}
		res := askList(t, er, er.repo, false)
		if strings.Contains(res.Text, "已合并且推翻了未批准的定案") {
			t.Errorf("clean merge marked:\n%s", res.Text)
		}
	})

	t.Run("mark goes away after a lock-release", func(t *testing.T) {
		er := newEntryRig(t)
		mergedAndMarked(t, er)
		addLockReleases(t, er, er.id, LockRelease{ID: "DW", UserSaid: "事后批准", At: time.Now()})
		res := askList(t, er, er.repo, false)
		if strings.Contains(res.Text, "已合并且推翻了未批准的定案") {
			t.Errorf("released entry still marked:\n%s", res.Text)
		}
	})

	t.Run("mark goes away when the entry is retired", func(t *testing.T) {
		er := newEntryRig(t)
		mergedAndMarked(t, er)
		writeRegistryIn(t, er.repo, `decisions:
  - id: DW
    decision: 警告条目
    paths: ["warned.txt"]
    mode: warn
    retired: true
`)
		res := askList(t, er, er.repo, false)
		if strings.Contains(res.Text, "已合并且推翻了未批准的定案") {
			t.Errorf("retired entry still marked:\n%s", res.Text)
		}
	})
}

// C3: a manually merged delegation — the branch is in the source repository,
// the record has neither MergedAt nor a snapshot — is recomputed against the
// current registry and marked the same way.
func TestPostmergeMarkingRecomputedForAManualMerge(t *testing.T) {
	er := newEntryRig(t)
	writeRegistryIn(t, er.repo, `decisions:
  - id: DW
    decision: 警告条目
    paths: ["warned.txt"]
    mode: warn
`)
	writeRoundFile(t, er.tree.Path, "warned.txt", "warn\n")
	mustGit(t, er.rig, er.tree.Path, "add", "warned.txt")
	mustGit(t, er.rig, er.tree.Path, "commit", "-q", "-m", "manual work")
	mustGit(t, er.rig, er.repo, "merge", "-q", "--no-edit", er.tree.Branch)

	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	if d.MergedAt != nil || d.MergedLocked != nil {
		t.Fatalf("the record should have neither MergedAt nor a snapshot: %+v, %+v", d.MergedAt, d.MergedLocked)
	}

	res := askList(t, er, er.repo, false)
	if !strings.Contains(res.Text, "已合并且推翻了未批准的定案：DW") {
		t.Errorf("list text lacks the recomputed mark:\n%s", res.Text)
	}

	if res := archiveVia(t, er, "req-archive-manual", er.id, false); res.Status != "ok" {
		t.Fatalf("archive = %+v", res)
	}
	res = askList(t, er, er.repo, true)
	if !strings.Contains(res.Text, "已合并且推翻了未批准的定案：DW") {
		t.Errorf("list --all after archiving lacks the recomputed mark:\n%s", res.Text)
	}
}

// manuallyMergedWarnedBranch makes the no-snapshot manual-merge fixture: the
// delegation branch contains a warned path and is merged into the source
// checkout, while the delegation record still has neither MergedAt nor a
// snapshot. It returns the delegation branch tip before anything deletes it.
func manuallyMergedWarnedBranch(t *testing.T, er *entryRig) string {
	t.Helper()
	writeRegistryIn(t, er.repo, `decisions:
  - id: DW
    decision: 警告条目
    paths: ["warned.txt"]
    mode: warn
`)
	writeRoundFile(t, er.tree.Path, "warned.txt", "warn\n")
	mustGit(t, er.rig, er.tree.Path, "add", "warned.txt")
	mustGit(t, er.rig, er.tree.Path, "commit", "-q", "-m", "manual work")
	tip := mustGit(t, er.rig, er.repo, "rev-parse", er.tree.Branch)
	mustGit(t, er.rig, er.repo, "merge", "-q", "--no-edit", er.tree.Branch)
	return tip
}

// Reviewer must-fix: recomputation itself writes a resolved branch tip back
// to a record that has no snapshot; the archive write is not the only one.
func TestPostmergeRecomputeStoresResolvedTip(t *testing.T) {
	er := newEntryRig(t)
	tip := manuallyMergedWarnedBranch(t, er)
	res := askList(t, er, er.repo, false)
	if !strings.Contains(res.Text, "已合并且推翻了未批准的定案：DW") {
		t.Fatalf("list lacks the recomputed mark:\n%s", res.Text)
	}
	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	if d.MergedTips[d.RepoKey] != tip {
		t.Errorf("tips after recomputation = %+v, want main tip %s", d.MergedTips, tip)
	}
}

// The round-admission save rewrites the delegation record; the tips learned
// while computing its warning must ride that save instead of being overwritten.
func TestPostmergeTipSurvivesRoundAdmissionSave(t *testing.T) {
	er := newEntryRig(t)
	tip := manuallyMergedWarnedBranch(t, er)
	er.plan(RoleImplementer, script("继续", "text 做完了"))
	res := er.wait(er.submit(RoleImplementer, "继续干"))
	assertStatus(t, res, StatusCompleted)
	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	if d.MergedTips[d.RepoKey] != tip {
		t.Errorf("tips after round admission = %+v, want main tip %s", d.MergedTips, tip)
	}
}

// Reviewer must-fix: archive stores the branch tip of a no-snapshot record,
// so deleting the manually merged branch afterwards does not lose the red mark.
func TestPostmergeArchivedTipSurvivesBranchDeletion(t *testing.T) {
	er := newEntryRig(t)
	tip := manuallyMergedWarnedBranch(t, er)
	if res := archiveVia(t, er, "req-archive-tip", er.id, false); res.Status != "ok" {
		t.Fatalf("archive = %+v", res)
	}
	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	if d.MergedTips[d.RepoKey] != tip {
		t.Fatalf("archived tips = %+v, want main tip %s", d.MergedTips, tip)
	}
	mustGit(t, er.rig, er.repo, "branch", "-d", er.tree.Branch)

	res := askList(t, er, er.repo, true)
	if !strings.Contains(res.Text, "已合并且推翻了未批准的定案：DW") {
		t.Errorf("list --all after deleting the branch lacks the recomputed mark:\n%s", res.Text)
	}
	if strings.Contains(res.Text, "触及无法重算") {
		t.Errorf("a record with an archived tip degraded instead:\n%s", res.Text)
	}
	status, blob := askStatus(t, er.entry, "req-status-deleted-branch-tip", er.id)
	if status.Status != "ok" || !strings.Contains(string(blob), "已合并且推翻了未批准的定案：DW") {
		t.Errorf("status after deleting the branch lacks the recomputed mark: %s", blob)
	}
}

// Reviewer must-fix: when there is neither a snapshot nor a recorded tip and
// the branch is gone, list/status say so instead of silently skipping the
// delegation; they still do not fail or invent the red mark.
func TestPostmergeWithoutTipDegradesAfterBranchDeletion(t *testing.T) {
	er := newEntryRig(t)
	manuallyMergedWarnedBranch(t, er)
	if res := archiveVia(t, er, "req-archive-no-tip", er.id, false); res.Status != "ok" {
		t.Fatalf("archive = %+v", res)
	}
	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	d.MergedTips = nil
	if err := er.store.Save(d); err != nil {
		t.Fatal(err)
	}
	mustGit(t, er.rig, er.repo, "branch", "-d", er.tree.Branch)

	res := askList(t, er, er.repo, true)
	if !strings.Contains(res.Text, "已合并但触及无法重算（分支已删）") {
		t.Errorf("list --all lacks the degraded note:\n%s", res.Text)
	}
	if strings.Contains(res.Text, "已合并且推翻了未批准的定案") {
		t.Errorf("the degraded delegation was marked red without evidence:\n%s", res.Text)
	}
	status, blob := askStatus(t, er.entry, "req-status-deleted-branch-no-tip", er.id)
	if status.Status != "ok" {
		t.Fatalf("status failed for a deleted branch: %+v", status)
	}
	if !strings.Contains(string(blob), "已合并但触及无法重算（分支已删）") {
		t.Errorf("status lacks the degraded note: %s", blob)
	}
}

// The degraded note does not depend on archiving first: deleting the ref
// underneath a worktree that is still present is the same no-tip situation.
func TestPostmergeWithoutTipDegradesWithWorktreeStillPresent(t *testing.T) {
	er := newEntryRig(t)
	manuallyMergedWarnedBranch(t, er)
	mustGit(t, er.rig, er.repo, "update-ref", "-d", "refs/heads/"+er.tree.Branch)

	res := askList(t, er, er.repo, false)
	if !strings.Contains(res.Text, "已合并但触及无法重算（分支已删）") {
		t.Errorf("list lacks the degraded note while the worktree is still present:\n%s", res.Text)
	}
}

// C1 regression: an old record without the mergedLocked field decodes to a
// nil snapshot, distinct from a present snapshot whose touch list is empty.
func TestOldRecordWithoutMergedLockedDecodesToNilSnapshot(t *testing.T) {
	var old Delegation
	if err := json.Unmarshal([]byte(`{"schema":1,"delegationId":"dl-old123"}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.MergedLocked != nil {
		t.Fatalf("old record snapshot = %+v, want nil", old.MergedLocked)
	}
	var empty Delegation
	if err := json.Unmarshal([]byte(`{"schema":1,"delegationId":"dl-old123","mergedLocked":{"touches":[]}}`), &empty); err != nil {
		t.Fatal(err)
	}
	if empty.MergedLocked == nil {
		t.Fatal("a present empty snapshot decoded as nil")
	}
	if len(empty.MergedLocked.Touches) != 0 {
		t.Errorf("empty snapshot touches = %+v", empty.MergedLocked.Touches)
	}
}

func TestPostmergeRecomputeReadsPinsAtTheBranchTip(t *testing.T) {
	er := newEntryRig(t)
	writeRegistryIn(t, er.repo, `decisions:
  - id: DP
    decision: 宽度固定
    pins: [{file: "src/config.ts", contains: "160"}]
    mode: warn
`)
	writeRoundFile(t, er.tree.Path, "src/config.ts", "width = 120\n")
	mustGit(t, er.rig, er.tree.Path, "add", "src/config.ts")
	mustGit(t, er.rig, er.tree.Path, "commit", "-q", "-m", "manual pin work")
	mustGit(t, er.rig, er.repo, "merge", "-q", "--no-edit", er.tree.Branch)
	if res := archiveVia(t, er, "req-archive-manual-pin", er.id, false); res.Status != "ok" {
		t.Fatalf("archive = %+v", res)
	}

	res := askList(t, er, er.repo, true)
	if !strings.Contains(res.Text, "已合并且推翻了未批准的定案：DP") {
		t.Errorf("list --all lacks the recomputed pin mark:\n%s", res.Text)
	}
}

func TestPostmergeRecomputeReadsIndirectGuardFilesAtTheBranchTip(t *testing.T) {
	er := newEntryRig(t)
	writeRegistryIn(t, er.repo, `decisions:
  - id: DI
    decision: 测试守住行为
    guards: ["src/foo.test.ts"]
    mode: warn
`)
	writeRoundFile(t, er.tree.Path, "package.json", "{}\n")
	mustGit(t, er.rig, er.tree.Path, "add", "package.json")
	mustGit(t, er.rig, er.tree.Path, "commit", "-q", "-m", "manual indirect work")
	mustGit(t, er.rig, er.repo, "merge", "-q", "--no-edit", er.tree.Branch)
	if res := archiveVia(t, er, "req-archive-manual-indirect", er.id, false); res.Status != "ok" {
		t.Fatalf("archive = %+v", res)
	}

	res := askList(t, er, er.repo, true)
	if !strings.Contains(res.Text, "已合并且推翻了未批准的定案：DI") {
		t.Errorf("list --all lacks the recomputed indirect mark:\n%s", res.Text)
	}
}

func TestPostmergeMarkingRecomputedForAnOldRecordWithoutASnapshot(t *testing.T) {
	er := newEntryRig(t)
	mergedAndMarked(t, er)
	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	d.MergedLocked = nil
	if err := er.store.Save(d); err != nil {
		t.Fatal(err)
	}

	res := askList(t, er, er.repo, false)
	if !strings.Contains(res.Text, "已合并且推翻了未批准的定案：DW") {
		t.Errorf("list text lacks the recomputed mark for an old record:\n%s", res.Text)
	}
}

// C3: an unreadable registry never fails list, it only has nothing to say.
func TestPostmergeRecomputeSkipsAnUnreadableRegistry(t *testing.T) {
	er := newEntryRig(t)
	writeRoundFile(t, er.tree.Path, "warned.txt", "warn\n")
	mustGit(t, er.rig, er.tree.Path, "add", "warned.txt")
	mustGit(t, er.rig, er.tree.Path, "commit", "-q", "-m", "manual work")
	mustGit(t, er.rig, er.repo, "merge", "-q", "--no-edit", er.tree.Branch)
	writeRegistryIn(t, er.repo, "decisions: [\n")

	res := askList(t, er, er.repo, false)
	if res.Status != "ok" {
		t.Fatalf("list failed with an unreadable registry: %+v", res)
	}
	if strings.Contains(res.Text, "已合并且推翻了未批准的定案") {
		t.Errorf("nothing should be marked without a readable registry:\n%s", res.Text)
	}
	status, _ := askStatus(t, er.entry, "req-status-unreadable-registry", er.id)
	if status.Status != "ok" {
		t.Fatalf("status failed with an unreadable registry: %+v", status)
	}
}

// C4: the one-line output carries the same mark, with or without active
// delegations.
func TestListLineCarriesThePostmergeMark(t *testing.T) {
	marked := ListedProject{
		Title: "已合并的", State: ListStateIdle,
		LockedMergedWarning: "已合并且推翻了未批准的定案：D1,D3",
	}
	line := listLine(ListResult{Delegations: []ListedProject{marked}})
	if !strings.Contains(line, "已合并且推翻了未批准的定案：D1,D3") {
		t.Errorf("line without active rounds = %q", line)
	}

	active := ListedProject{Title: "在跑的", State: ListStateActive, Stages: []ListStage{
		{Run: 1, Kind: RoleImplementer, Status: StatusRunning, ElapsedMs: 61000, Live: true},
	}}
	line = listLine(ListResult{Delegations: []ListedProject{active, marked}})
	if !strings.Contains(line, "已合并且推翻了未批准的定案：D1,D3") || !strings.Contains(line, "在跑的") {
		t.Errorf("line with an active round = %q", line)
	}

	clean := ListedProject{Title: "干净的", State: ListStateIdle}
	line = listLine(ListResult{Delegations: []ListedProject{clean}})
	if strings.Contains(line, "已合并且推翻了未批准的定案") {
		t.Errorf("clean line marked = %q", line)
	}
}

// C5: the next round of a marked delegation repeats the warning in its
// result, and the round itself starts as usual.
func TestRoundOfMarkedDelegationRepeatsTheWarning(t *testing.T) {
	er := newEntryRig(t)
	mergedAndMarked(t, er)
	er.plan(RoleImplementer, script("继续", "text 做完了"))

	res := er.wait(er.submit(RoleImplementer, "继续干"))
	assertStatus(t, res, StatusCompleted)
	if !strings.Contains(res.LockedMergedWarning, "已合并且推翻了未批准的定案：DW") {
		t.Errorf("round result warning = %q", res.LockedMergedWarning)
	}
	runs, err := er.store.Runs(er.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) == 0 || !strings.Contains(runs[len(runs)-1].LockedMergedWarning, "DW") {
		t.Errorf("run record warning = %+v", runs)
	}
}

// C5: the detached acceptance of a marked delegation carries the warning.
func TestDetachAcceptanceCarriesTheWarning(t *testing.T) {
	er := newEntryRig(t)
	mergedAndMarked(t, er)
	er.plan(RoleImplementer, script("继续", "text 做完了"))

	req := request(CmdSend, "req-detach", er.id)
	req.Role = RoleImplementer
	req.Message = wellFormed(Request{Role: RoleImplementer, Message: "继续干"})
	req.Detach = true
	_, blob := dialEntry(t, er.entry).round(req)
	var acc RemoteAcceptance
	decode(t, blob, &acc)
	if !strings.Contains(acc.LockedMergedWarning, "已合并且推翻了未批准的定案：DW") {
		t.Errorf("acceptance = %+v", acc)
	}
}

func TestRemoteAcceptanceCarriesTheWarning(t *testing.T) {
	er := newEntryRig(t)
	mergedAndMarked(t, er)
	er.plan(RoleImplementer, script("继续", "text 做完了"))

	cmd := remoteCommand(CmdSend, "mt-postmerge-send", er.id)
	cmd.Args.Role = RoleImplementer
	cmd.Args.Message = wellFormed(Request{Role: RoleImplementer, Message: "继续干"})
	reply := remoteCall(t, er.entry, cmd)
	if !reply.OK {
		t.Fatalf("the remote send was not served: %s", reply.Refusal)
	}
	var acc RemoteAcceptance
	decode(t, reply.Data, &acc)
	if !strings.Contains(acc.LockedMergedWarning, "已合并且推翻了未批准的定案：DW") {
		t.Errorf("remote acceptance = %+v", acc)
	}
	er.waitRun(1, StatusCompleted)
}
