package delegation

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// archiveVia sends archive for a delegation through the local entry.
func archiveVia(t *testing.T, er *entryRig, requestID, id string, force bool) ArchiveResult {
	t.Helper()
	req := request(CmdArchive, requestID, id)
	req.Force = force
	c := dialEntry(t, er.entry)
	c.send(req)
	_, result := c.answer()
	var res ArchiveResult
	decode(t, result.Result, &res)
	return res
}

func pruneVia(t *testing.T, er *entryRig, requestID string, confirm bool) PruneResult {
	t.Helper()
	req := request(CmdPrune, requestID, "")
	req.Confirm = confirm
	c := dialEntry(t, er.entry)
	c.send(req)
	_, result := c.answer()
	var res PruneResult
	decode(t, result.Result, &res)
	return res
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ADR 0006: archiving a delegation whose worktree holds nothing removes the
// worktree, keeps the branch and the records, and closes it to new rounds.
func TestArchiveRemovesTheWorktreeAndKeepsTheBranchAndRecords(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	if res := runRound(t, er, "one"); res.err != nil {
		t.Fatalf("round = %v", res.err)
	}
	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}

	res := archiveVia(t, er, "req-a", er.id, false)
	if res.Status != "ok" || res.ArchivedAt == nil || len(res.Removed) != 1 || res.Removed[0] != d.Workspace {
		t.Fatalf("archive = %+v", res)
	}
	if res.Summary == nil || res.Summary.Total != 1 || res.Summary.Implementer != 1 || res.Summary.Reviewer != 0 || res.Summary.Acceptor != 0 || res.Summary.Explore != 0 || res.Summary.Readback != 0 || res.Summary.Rework != 0 || res.Summary.CommanderMs != 0 || res.Summary.SpanMs <= 0 {
		t.Fatalf("archive summary = %+v", res.Summary)
	}
	if exists(d.Workspace) {
		t.Fatalf("the worktree %s is still there", d.Workspace)
	}
	if got := mustGit(t, r, r.repo, "rev-parse", "--verify", d.Branch); got == "" {
		t.Fatal("the delegation branch is gone")
	}
	if got := mustGit(t, r, r.repo, "worktree", "list", "--porcelain"); strings.Contains(got, d.Workspace) {
		t.Fatalf("git still lists the worktree: %s", got)
	}
	if runs, err := er.store.Runs(er.id); err != nil || len(runs) != 1 {
		t.Fatalf("records after archive: %d, %v", len(runs), err)
	}
	if after, _ := er.store.Load(er.id); after.ArchivedAt == nil {
		t.Fatal("the record is not marked archived")
	}

	// No more rounds, by the manager or by init --id.
	if _, err := r.m.Submit(Request{DelegationID: er.id, Role: RoleImplementer, Message: "again", RequestID: "req-z"}); !errors.Is(err, ErrArchived) {
		t.Fatalf("Submit after archive = %v, want ErrArchived", err)
	}
	c := dialEntry(t, er.entry)
	if _, ir, _ := readInit(t, c, initRequest("req-i", "", "", er.id)); ir.Status == "ok" || !strings.Contains(ir.Reason, "归档") {
		t.Fatalf("init --id after archive = %+v", ir)
	}

	// Readiness says it is archived; archiving it again is fine.
	c = dialEntry(t, er.entry)
	c.send(request(CmdStatus, "req-s", ""))
	_, result := c.answer()
	var ready Readiness
	decode(t, result.Result, &ready)
	if len(ready.Delegations) != 1 || ready.Delegations[0].ArchivedAt == nil {
		t.Fatalf("readiness delegations = %+v", ready.Delegations)
	}
	if again := archiveVia(t, er, "req-b", er.id, false); again.Status != "ok" {
		t.Fatalf("second archive = %+v", again)
	} else if again.Summary == nil || again.Summary.Total != 1 || again.Summary.Implementer != 1 {
		t.Fatalf("second archive summary = %+v", again.Summary)
	}
}

// Work that is not committed, or committed on a branch no other branch holds,
// is not thrown away unless the person forces it.
func TestArchiveRefusesWorkThatWouldBeLostUnlessForced(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	d, _ := er.store.Load(er.id)

	if err := os.WriteFile(filepath.Join(d.Workspace, "draft.txt"), []byte("draft\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := archiveVia(t, er, "req-1", er.id, false)
	if res.Status != StatusRefused || !strings.Contains(res.Reason, "没提交") || len(res.Repos) != 1 || len(res.Repos[0].Dirty) != 1 {
		t.Fatalf("archive of a dirty worktree = %+v", res)
	}
	if !exists(d.Workspace) {
		t.Fatal("a refused archive removed the worktree")
	}
	if after, _ := er.store.Load(er.id); after.ArchivedAt != nil {
		t.Fatal("a refused archive marked the record")
	}

	// Committed on the delegation branch only: still refused.
	mustGit(t, r, d.Workspace, "add", "-A")
	mustGit(t, r, d.Workspace, "commit", "-q", "-m", "draft")
	res = archiveVia(t, er, "req-2", er.id, false)
	if res.Status != StatusRefused || !strings.Contains(res.Reason, "还没合进") || !res.Repos[0].Changed || res.Repos[0].Merged {
		t.Fatalf("archive of an unmerged branch = %+v", res)
	}

	// Merged into another branch of the source repository: safe.
	tip := mustGit(t, r, d.Workspace, "rev-parse", "HEAD")
	mustGit(t, r, r.repo, "branch", "landed", tip)
	if res = archiveVia(t, er, "req-3", er.id, false); res.Status != "ok" {
		t.Fatalf("archive after merging = %+v", res)
	}
}

func TestArchiveForceRemovesAWorktreeThatHoldsWork(t *testing.T) {
	er := newEntryRig(t)
	d, _ := er.store.Load(er.id)
	if err := os.WriteFile(filepath.Join(d.Workspace, "draft.txt"), []byte("draft\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := archiveVia(t, er, "req-1", er.id, true); res.Status != "ok" || exists(d.Workspace) {
		t.Fatalf("forced archive = %+v", res)
	}
}

// When the source repository is gone (a repository under /tmp, after a
// reboot), its branch went with it. The worktree left behind holds the only
// copy of its files, so archiving it asks for --force; once forced, the
// directory goes even though git can no longer remove it.
func TestArchiveOfADelegationWhoseSourceRepositoryIsGone(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	d, _ := er.store.Load(er.id)
	if err := os.Rename(r.repo, r.repo+"-moved"); err != nil {
		t.Fatal(err)
	}

	res := archiveVia(t, er, "req-1", er.id, false)
	if res.Status != StatusRefused || !strings.Contains(res.Reason, "原仓库") || len(res.Repos) != 1 || !res.Repos[0].SourceGone {
		t.Fatalf("archive with the source gone = %+v", res)
	}
	if !exists(d.Workspace) {
		t.Fatal("a refused archive removed the worktree")
	}
	dry := pruneVia(t, er, "req-2", false)
	if len(dry.Candidates) != 1 || dry.Candidates[0].Safe || !strings.Contains(dry.Candidates[0].Reason, "原仓库") {
		t.Fatalf("prune with the source gone = %+v", dry)
	}

	res = archiveVia(t, er, "req-3", er.id, true)
	if res.Status != "ok" || exists(d.Workspace) {
		t.Fatalf("forced archive with the source gone = %+v", res)
	}
}

// A directory whose .git does not point into the gone source repository is
// not one of its worktrees: archiving never removes it.
func TestArchiveDoesNotRemoveADirectoryThatIsNotTheWorktree(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	d, _ := er.store.Load(er.id)
	if err := os.Rename(r.repo, r.repo+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.Workspace, ".git"), []byte("gitdir: /elsewhere/.git/worktrees/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := archiveVia(t, er, "req-1", er.id, true)
	if res.Status == "ok" || !exists(d.Workspace) {
		t.Fatalf("forced archive of a foreign directory = %+v", res)
	}
}

// A round that runs or waits keeps its delegation, forced or not.
func TestArchiveIsRefusedWhileARoundRuns(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.plan(RoleImplementer, script("", "stall"))
	tk := r.submit(RoleImplementer, "long")
	r.waitFor("the round to run", func() bool { return r.m.Running(er.id) > 0 })

	res := archiveVia(t, er, "req-1", er.id, true)
	if res.Status != StatusRefused || !strings.Contains(res.Reason, "在跑") {
		t.Fatalf("archive while running = %+v", res)
	}
	d, _ := er.store.Load(er.id)
	if !exists(d.Workspace) || d.ArchivedAt != nil {
		t.Fatal("archive while running changed something")
	}
	r.m.Cancel(er.id)
	r.wait(tk)
}

// prune lists first and archives only what is safe, and only when told to.
func TestPruneListsAndThenArchivesOnlyTheSafeDelegations(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	dirty := r.delegation("dirty")
	dd, _ := er.store.Load(dirty)
	if err := os.WriteFile(filepath.Join(dd.Workspace, "x.txt"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gone := r.delegation("gone")
	if res := archiveVia(t, er, "req-g", gone, false); res.Status != "ok" {
		t.Fatalf("archive = %+v", res)
	}

	dry := pruneVia(t, er, "req-1", false)
	if dry.Status != "ok" || dry.Confirmed || dry.Archived != 0 || len(dry.Candidates) != 2 {
		t.Fatalf("dry run = %+v", dry)
	}
	safe := map[string]bool{}
	for _, c := range dry.Candidates {
		safe[c.DelegationID] = c.Safe
		if c.Status != "" {
			t.Fatalf("a dry run archived %+v", c)
		}
	}
	if !safe[er.id] || safe[dirty] {
		t.Fatalf("safe = %v", safe)
	}
	if d, _ := er.store.Load(er.id); d.ArchivedAt != nil {
		t.Fatal("a dry run archived the clean delegation")
	}

	done := pruneVia(t, er, "req-2", true)
	if done.Status != "ok" || done.Archived != 1 {
		t.Fatalf("prune = %+v", done)
	}
	if d, _ := er.store.Load(er.id); d.ArchivedAt == nil {
		t.Fatal("prune did not archive the clean delegation")
	}
	if d, _ := er.store.Load(dirty); d.ArchivedAt != nil || !exists(d.Workspace) {
		t.Fatal("prune archived the dirty delegation")
	}
}

// Online, only a person on the web archives or prunes; a steering session
// cannot.
func TestRemoteArchiveOnlyFromAPersonOnTheWeb(t *testing.T) {
	er := newEntryRig(t)
	for _, cmd := range []RemoteCommand{
		{CorrelationID: "c1", Command: CmdArchive, DelegationID: er.id, Source: RemoteSource{SessionID: "s", GrantID: "g"}},
		{CorrelationID: "c2", Command: CmdArchive, DelegationID: er.id, Source: RemoteSource{SessionID: "s", Origin: UnlockOriginUser}},
		{CorrelationID: "c3", Command: CmdPrune, Source: RemoteSource{}},
	} {
		if code, msg := cmd.problem(); code != ErrCodeBadRequest || !strings.Contains(msg, "网页") {
			t.Fatalf("%s from %+v: %s %s", cmd.Command, cmd.Source, code, msg)
		}
	}
	payload := func(cmd RemoteCommand) []byte {
		b, _ := json.Marshal(cmd)
		return b
	}
	reply := er.entry.ServeRemote(context.Background(), payload(RemoteCommand{CorrelationID: "c4", Command: CmdPrune, Source: RemoteSource{Origin: UnlockOriginUser}}))
	var pr PruneResult
	if err := json.Unmarshal(reply.Data, &pr); !reply.OK || err != nil || pr.Confirmed || len(pr.Candidates) != 1 || !pr.Candidates[0].Safe {
		t.Fatalf("remote prune = %+v (%s)", reply, reply.Data)
	}
	reply = er.entry.ServeRemote(context.Background(), payload(RemoteCommand{CorrelationID: "c5", Command: CmdArchive, DelegationID: er.id,
		Source: RemoteSource{Origin: UnlockOriginUser}, Args: RemoteArgs{Force: true}}))
	var ar ArchiveResult
	if err := json.Unmarshal(reply.Data, &ar); !reply.OK || err != nil || ar.Status != "ok" {
		t.Fatalf("remote archive = %+v (%s)", reply, reply.Data)
	}
}

// MarkArchived never marks a delegation with a queued round.
func TestMarkArchivedRefusesAQueuedRound(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	other := r.delegation("other")
	r.plan(RoleImplementer, script("", "stall"))
	first := r.submit(RoleImplementer, "long")
	r.waitFor("the first round to run", func() bool { return r.m.Running(er.id) > 0 })
	// Same project, same lane: the second waits behind the first.
	second := r.submit(RoleImplementer, "next", to(other))
	if _, err := r.m.MarkArchived(other, time.Now(), nil); !errors.Is(err, ErrArchiveBusy) {
		t.Fatalf("MarkArchived with a queued round = %v", err)
	}
	r.m.Cancel(other)
	r.m.Cancel(er.id)
	r.wait(first)
	r.wait(second)
}
