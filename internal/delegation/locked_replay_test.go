package delegation

import (
	"strings"
	"testing"
)

// The vnivni accident replayed end to end: a task that never mentions the
// locked sidebar decision changes its guard anyway; the round-end check,
// reviewer/acceptor evidence, merge refusal and release trailers all have to
// line up.
func TestVnivniReplayEndToEnd(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	const guardPath = "apps/web/src/embed/SideToolbar.test.ts"
	const userSaid = "用户批准侧栏收窄到 64px"

	writeRoundFile(t, r.repo, guardPath, "expect(sidebar.width).toBe(160)\n")
	mustGit(t, r, r.repo, "add", guardPath)
	mustGit(t, r, r.repo, "commit", "-q", "-m", "pin sidebar width")
	init := initMergeDelegation(t, er, "vnivni-replay", nil)
	writeRegistryIn(t, r.repo, `decisions:
  - id: D1
    decision: 嵌入画布左侧导航固定 160px
    paths: ["apps/web/src/**/SideToolbar*"]
    guards: ["apps/web/src/**/SideToolbar.test.ts"]
    source: "用户原话：侧栏固定 160px"
    mode: block
`)

	er.plan(RoleImplementer, plans(
		script("vnivni 事故重放：只做别的事",
			"edit "+guardPath+" expect(sidebar.width).toBe(64)",
			"text 做完了"),
		script("vnivni 跟进 "+guardPath,
			"text 这一轮只确认注入"),
	))
	first := er.wait(er.submit(RoleImplementer, "vnivni 事故重放：只做别的事", to(init.DelegationID)))
	assertStatus(t, first, StatusCompleted)
	if len(first.LockedTouched) != 1 || first.LockedTouched[0].ID != "D1" ||
		first.LockedTouched[0].Mode != "block" || first.LockedTouched[0].Unlocked {
		t.Fatalf("C1 lockedTouched = %s", toJSON(t, first.LockedTouched))
	}
	if len(first.LockedTouched[0].Files) != 1 || first.LockedTouched[0].Files[0] != guardPath {
		t.Fatalf("C1 touched files = %s", toJSON(t, first.LockedTouched[0].Files))
	}
	if problemOf(first.Problems, ProblemGuardModified) == nil {
		t.Fatalf("C1 guard_modified missing: %s", toJSON(t, first.Problems))
	}

	er.plan(RoleReviewer, script("review vnivni", "text 没有必改项"))
	er.wait(er.submit(RoleReviewer, "review vnivni", to(init.DelegationID)))
	reviewer := r.prompts(RoleReviewer)
	if len(reviewer) == 0 || !strings.Contains(reviewer[len(reviewer)-1], "【"+SectionLockedTouched+"】") ||
		!strings.Contains(reviewer[len(reviewer)-1], "D1「嵌入画布左侧导航固定 160px」") {
		t.Fatalf("C2 reviewer prompt lacks the locked-decision evidence: %q", reviewer)
	}

	er.plan(RoleAcceptor, script("accept vnivni", "text C1 MET\\nVERDICT: PASS"))
	er.wait(er.submit(RoleAcceptor, "accept vnivni", to(init.DelegationID)))
	acceptor := r.prompts(RoleAcceptor)
	if len(acceptor) == 0 || !strings.Contains(acceptor[len(acceptor)-1], "【"+SectionLockedTouched+"】") ||
		!strings.Contains(acceptor[len(acceptor)-1], "D1「嵌入画布左侧导航固定 160px」") {
		t.Fatalf("C2 acceptor prompt lacks the locked-decision evidence: %q", acceptor)
	}

	second := er.wait(er.submit(RoleImplementer, "vnivni 跟进 "+guardPath, to(init.DelegationID)))
	assertStatus(t, second, StatusCompleted)
	implementer := r.prompts(RoleImplementer)
	if len(implementer) < 2 || !strings.Contains(implementer[len(implementer)-1], "【"+SectionLockedInject+"】") ||
		!strings.Contains(implementer[len(implementer)-1], "D1「嵌入画布左侧导航固定 160px」") {
		t.Fatalf("C2 next implementer prompt lacks the locked-decision injection: %q", implementer)
	}

	head, status := headAndStatus(t, r, init.Workspace)
	commitsBefore := mustGit(t, r, init.Workspace, "rev-list", "--count", "HEAD")
	refused := runMergeForTest(t, er, init.DelegationID, "feat: vnivni replay")
	if refused.Status != StatusFailed || !strings.Contains(refused.Reason, "定案 D1") ||
		!strings.Contains(refused.Reason, "没有提交任何仓库") {
		t.Fatalf("C3 locked merge = %+v", refused)
	}
	if commitsAfter := mustGit(t, r, init.Workspace, "rev-list", "--count", "HEAD"); commitsAfter != commitsBefore {
		t.Fatalf("C3 refused merge changed the commit count from %s to %s", commitsBefore, commitsAfter)
	}
	assertNothingCommitted(t, r, init.Workspace, head, status)

	cc := newClient(t, er)
	if err := cc.Run(Call{Command: CmdLockRelease, DelegationID: init.DelegationID, Decision: "D1", Reason: userSaid}); err != nil {
		t.Fatalf("C3 lock-release: %v", err)
	}
	merged := runMergeForTest(t, er, init.DelegationID, "feat: vnivni replay")
	if merged.Status != "ok" {
		t.Fatalf("C3 released merge = %+v", merged)
	}
	message := mustGit(t, r, init.Workspace, "log", "-1", "--format=%B")
	for _, want := range []string{
		"Decision-Unlocked: D1 \"" + userSaid + "\"",
		"Delegation: " + init.DelegationID,
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("C3 commit message lacks %q:\n%s", want, message)
		}
	}
}
