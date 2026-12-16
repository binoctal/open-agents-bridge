package delegation

import (
	"errors"
	"strings"
	"testing"
)

func readback(req *Request) { req.Readback = true }

// refuse submits a round the brief check should refuse and returns its error.
func (r *rig) refuse(role, message string, opts ...func(*Request)) *BriefError {
	r.t.Helper()
	r.seq++
	req := Request{DelegationID: r.id, Role: role, Message: message, RequestID: "req-refused-" + string(rune('a'+r.seq))}
	for _, opt := range opts {
		opt(&req)
	}
	_, err := r.m.Submit(req)
	var be *BriefError
	if !errors.As(err, &be) {
		r.t.Fatalf("Submit(%s) = %v, want a brief refusal", role, err)
	}
	return be
}

func (r *rig) delegationRecord() Delegation {
	r.t.Helper()
	d, err := r.store.Load(r.id)
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

const bigBrief = "【用户原话】排序要全做好\n【完成标准】\nC1 一——怎么验：看\nC2 二——怎么验：看\nC3 三——怎么验：看\nC4 四——怎么验：看\nC5 五——怎么验：看\n"

// ADR 0007: a brief without its sections starts no round, counts a refusal
// on the delegation and opens no session.
func TestABadBriefIsRefusedAndCounted(t *testing.T) {
	r := newRig(t)
	be := r.refuse(RoleImplementer, "把排序做了")
	if len(be.Problems) != 2 {
		t.Errorf("problems %q", be.Problems)
	}
	r.refuse(RoleAcceptor, "【用户原话】x\n【完成标准】\nC1 a——怎么验：b\n【评审意见】必改项：无")
	if d := r.delegationRecord(); d.BriefRefusals != 2 || d.MaxRun != 0 {
		t.Errorf("BriefRefusals = %d, MaxRun = %d; want 2 refusals and no round", d.BriefRefusals, d.MaxRun)
	}
	if r.count(RoleImplementer) != 0 {
		t.Error("a refused brief started the implementer")
	}
}

// The first implementer round taken freezes its criteria; a later brief that
// rewrites one is refused.
func TestTheFirstImplementerRoundFreezesTheCriteria(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, script("work", "text 做完了"))
	r.wait(r.submit(RoleImplementer, "【用户原话】work\n【完成标准】\nC1 排序——怎么验：npm test"))
	d := r.delegationRecord()
	if len(d.Criteria) != 1 || d.Criteria[0].ID != "C1" {
		t.Fatalf("frozen criteria %+v", d.Criteria)
	}
	be := r.refuse(RoleImplementer, "【用户原话】work\n【完成标准】\nC1 排序和过滤——怎么验：npm test")
	for _, w := range []string{"C1 的原文", "冻结时原文：C1 排序——怎么验：npm test", "delegate criteria --id " + r.id} {
		if !strings.Contains(be.Error(), w) {
			t.Errorf("refusal %q lacks %q", be.Error(), w)
		}
	}
}

// A delegation made with --readback takes no implementer round before a
// completed readback; the readback runs in the implementer's own session,
// runs no verify, hands its questions back, and the confirmed implementer
// round continues that session.
func TestReadbackComesFirstAndKeepsTheSession(t *testing.T) {
	r := newRig(t)
	d := r.delegationRecord()
	d.Readback = true
	if err := r.store.Save(d); err != nil {
		t.Fatal(err)
	}
	withVerify(t, r, "echo verified")
	be := r.refuse(RoleImplementer, "【用户原话】work\n【完成标准】\nC1 排序——怎么验：看")
	if !strings.Contains(be.Error(), "--readback") {
		t.Errorf("refusal %q, want it to point at a readback", be.Error())
	}
	q := `text 【我的理解】排序\n` + "```json" + `\n{"escalations":[{"id":"Q1","question":"升序还是降序？"}]}\n` + "```"
	r.plan(RoleImplementer, plans(
		script("work", "perm read - src/a.ts", q),
		script("work", "edit here/x.txt done", "text 做完了")))
	rb := r.wait(r.submit(RoleImplementer, "【用户原话】work\n【完成标准】\nC1 排序——怎么验：看", readback))
	assertStatus(t, rb, StatusCompleted)
	if !rb.Readback || rb.Verify != nil || len(rb.Escalations) != 1 || rb.Escalations[0].ID != "Q1" {
		t.Errorf("readback result %+v", rb)
	}
	prompts := r.prompts(RoleImplementer)
	if !strings.Contains(prompts[0], ReadbackNote) {
		t.Errorf("prompt %q lacks the readback note", prompts[0])
	}
	be = r.refuse(RoleImplementer, "【用户原话】work\n【完成标准】\nC1 排序——怎么验：看")
	if !strings.Contains(be.Error(), SectionReadbackOK) {
		t.Errorf("refusal %q, want it to ask for the confirmation", be.Error())
	}
	impl := r.wait(r.submit(RoleImplementer, "【用户原话】work\n【完成标准】\nC1 排序——怎么验：看\n【复述已确认】升序"))
	assertStatus(t, impl, StatusCompleted)
	if impl.Session == "fresh" {
		t.Error("the implementer round after the readback did not continue its session")
	}
	if impl.Verify == nil {
		t.Error("the implementer round ran no verify")
	}
}

// Five live criteria make a large task: readback required without --readback.
func TestFiveCriteriaAskForAReadback(t *testing.T) {
	r := newRig(t)
	be := r.refuse(RoleImplementer, bigBrief)
	if !strings.Contains(be.Error(), "5 条标准") {
		t.Errorf("refusal %q", be.Error())
	}
}

// A readback that changed the workspace failed; after three readbacks a
// fourth is refused.
func TestReadbackIsReadOnlyAndLimited(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, plans(
		script("work", "edit here/x.txt changed", "text 理解了"),
		script("work", "text 理解了"),
		script("work", "text 理解了")))
	first := r.wait(r.submit(RoleImplementer, bigBrief+"work", readback))
	assertStatus(t, first, StatusFailed)
	if !strings.Contains(first.Reason, "复述轮") {
		t.Errorf("Reason = %q", first.Reason)
	}
	r.wait(r.submit(RoleImplementer, bigBrief+"work", readback))
	r.wait(r.submit(RoleImplementer, bigBrief+"work", readback))
	be := r.refuse(RoleImplementer, bigBrief+"work", readback)
	if !strings.Contains(be.Error(), "不能再复述") {
		t.Errorf("refusal %q", be.Error())
	}
}

// A large implementer brief runs as always; only its result and record carry
// the advisory notice, and a brief exactly at the bounds carries none.
func TestLargeBriefNoticeReachesResultAndRecord(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, script("work", "text 做完了"))
	large := sizedBrief(1, 13)
	res := r.wait(r.submit(RoleImplementer, large))
	assertStatus(t, res, StatusCompleted)
	want := []string{"任务书偏大（1 条标准 / 13 个文件），建议下次拆成多个委托"}
	if !sameList(res.Notices, want...) {
		t.Fatalf("notices = %q, want %q", res.Notices, want)
	}
	if run := r.run(res.Run); !sameList(run.Notices, want...) {
		t.Errorf("the record's notices = %q, want %q", run.Notices, want)
	}

	atBounds := sizedBrief(1, 12)
	res = r.wait(r.submit(RoleImplementer, atBounds))
	assertStatus(t, res, StatusCompleted)
	if len(res.Notices) != 0 {
		t.Errorf("at the bound notices = %q, want none", res.Notices)
	}
}

// The same notice applies to a readback brief with too many live criteria.
func TestLargeReadbackBriefNoticeReachesResult(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, script("work", "text 【我的理解】work"))
	res := r.wait(r.submit(RoleImplementer, sizedBrief(9, 0), readback))
	assertStatus(t, res, StatusCompleted)
	want := "任务书偏大（9 条标准 / 0 个文件），建议下次拆成多个委托"
	if len(res.Notices) != 1 || res.Notices[0] != want {
		t.Errorf("notices = %q, want %q", res.Notices, want)
	}
}

// The acceptor's brief gets the latest verify run appended by the bridge.
func TestTheAcceptorGetsTheLatestVerify(t *testing.T) {
	r := newRig(t)
	withVerify(t, r, "echo verified-by-bridge")
	r.plan(RoleImplementer, script("work", "edit here/x.txt done", "text 做完了"))
	r.plan(RoleAcceptor, script("judge", "text C1 MET\nVERDICT: PASS"))
	r.wait(r.submit(RoleImplementer, "work"))
	r.wait(r.submit(RoleAcceptor, "judge"))
	prompts := r.prompts(RoleAcceptor)
	last := prompts[len(prompts)-1]
	if !strings.Contains(last, "【"+SectionVerifyEvidence+"】") || !strings.Contains(last, "verified-by-bridge") {
		t.Errorf("acceptor prompt %q lacks the verify evidence", last)
	}
}
