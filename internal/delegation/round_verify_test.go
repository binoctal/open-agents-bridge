package delegation

import (
	"strings"
	"testing"
)

// withVerify saves a verify command on the rig's delegation, as init does.
func withVerify(t *testing.T, r *rig, command string) {
	t.Helper()
	d, err := r.store.Load(r.id)
	if err != nil {
		t.Fatal(err)
	}
	d.VerifyCommand = command
	if err := r.store.Save(d); err != nil {
		t.Fatal(err)
	}
}

// ADR 0005「验证命令必填」: after a completed round of the implementer the
// bridge runs the verify command in the workspace, and its exit code and the
// tail of its output go into both the result and the record.
func TestVerifyRunsAfterACompletedImplementerRound(t *testing.T) {
	r := newRig(t)
	withVerify(t, r, "test -f here/x.txt && echo verified")
	r.plan(RoleImplementer, script("work", "edit here/x.txt done", "text 做完了"))
	res := r.wait(r.submit(RoleImplementer, "work"))
	assertStatus(t, res, StatusCompleted)
	if res.Verify == nil {
		t.Fatal("Result.Verify = nil, want the verify run")
	}
	if res.Verify.ExitCode != 0 || res.Verify.Problem != "" || !strings.Contains(res.Verify.Output, "verified") {
		t.Errorf("Verify = %+v, want exit 0 with its output", *res.Verify)
	}
	if res.Verify.Command != "test -f here/x.txt && echo verified" {
		t.Errorf("Verify.Command = %q", res.Verify.Command)
	}
	if run := r.run(res.Run); run.Verify == nil || run.Verify.ExitCode != 0 {
		t.Errorf("Run.Verify = %+v, want the verify run recorded", run.Verify)
	}
}

// A failing verify command is evidence, not a verdict: the round completed.
func TestAFailingVerifyLeavesTheRoundCompleted(t *testing.T) {
	r := newRig(t)
	withVerify(t, r, "test -f no-such-file")
	r.plan(RoleImplementer, script("work", "text 做完了"))
	res := r.wait(r.submit(RoleImplementer, "work"))
	assertStatus(t, res, StatusCompleted)
	if res.Verify == nil || res.Verify.ExitCode != 1 {
		t.Errorf("Verify = %+v, want exit 1", res.Verify)
	}
}

// A verify failure that hit an environment signature (envfail.go, dl-ey3kkv):
// the round's report, result and record all say it was the environment, and
// the rework gate does not count it, however many pile up.
func TestAnEnvironmentVerifyFailureDoesNotCountTowardTheGate(t *testing.T) {
	r := newRig(t)
	// The command prints an environment signature and then fails, the way a
	// tool does when the machine gives out; both halves stay inside the rules
	// a verify command is held to.
	withVerify(t, r, `printf 'node:internal/fs/sync: ENOSPC: no space left on device, write\n' && test -f no-such-file`)
	for i := 0; i < 3; i++ {
		r.plan(RoleImplementer, script("work", "text 做完了"))
		res := r.wait(r.submit(RoleImplementer, "work"))
		assertStatus(t, res, StatusCompleted)
		if res.Verify == nil || res.Verify.ExitCode != 1 || res.Verify.Environment == "" {
			t.Fatalf("round %d Verify = %+v, want the environment failure recorded", i+1, res.Verify)
		}
		if !strings.Contains(res.Verify.Environment, "ENOSPC") {
			t.Errorf("Environment = %q, want the hit line", res.Verify.Environment)
		}
		if run := r.run(res.Run); run.Verify == nil || run.Verify.Environment != res.Verify.Environment {
			t.Errorf("run record Verify = %+v, want the same classification", run.Verify)
		}
	}
	// The round-end report said what every report must say.
	events, err := r.store.ReadEvents(r.id, 3)
	if err != nil {
		t.Fatal(err)
	}
	var said string
	for _, ev := range events {
		if strings.Contains(ev.Line, "环境失败") {
			said = ev.Line
			break
		}
	}
	for _, want := range []string{"环境失败，不计入闸门，请先查环境", "ENOSPC"} {
		if !strings.Contains(said, want) {
			t.Fatalf("the round report never said %q: %q", want, said)
		}
	}
	// The gate did not count any of them, and the delegation is not held.
	if _, err := r.m.Submit(Request{DelegationID: r.id, Role: RoleImplementer, Message: asked(RoleImplementer, "again"), RequestID: "env-1"}); err != nil {
		t.Fatalf("Submit after three environment failures = %v, want it taken", err)
	}
	snap, err := r.m.Snapshot(r.id)
	if err != nil || snap.Gate == nil {
		t.Fatalf("snapshot (%v): %+v", err, snap.Gate)
	}
	if snap.Gate.FailStreak != 0 || snap.Gate.Blocked || len(snap.Gate.Environments) != 2 {
		t.Fatalf("gate = %+v, want no streak, the last two hits carried", snap.Gate)
	}
}

// The verify command is held to the rules of a delegated terminal.
func TestAVerifyCommandTheRulesRefuseDoesNotRun(t *testing.T) {
	r := newRig(t)
	withVerify(t, r, "git push")
	r.plan(RoleImplementer, script("work", "text 做完了"))
	res := r.wait(r.submit(RoleImplementer, "work"))
	assertStatus(t, res, StatusCompleted)
	if res.Verify == nil || res.Verify.ExitCode != -1 || !strings.Contains(res.Verify.Problem, "命令规则") {
		t.Errorf("Verify = %+v, want refused by the command rules", res.Verify)
	}
}

// Verify runs only after implementer work that completed or timed out; reviewers and explore rounds run none.
func TestVerifyRunsOnlyAfterCompletedOrTimedOutImplementerWork(t *testing.T) {
	r := newRig(t)
	withVerify(t, r, "echo verified")
	r.plan(RoleImplementer, script("look", "text 看过了"))
	r.plan(RoleReviewer, script("review", "text 没问题"))
	if res := r.wait(r.submit(RoleImplementer, "look", explore)); res.Verify != nil {
		t.Errorf("explore round Verify = %+v, want none", *res.Verify)
	}
	if res := r.wait(r.submit(RoleReviewer, "review")); res.Verify != nil {
		t.Errorf("reviewer round Verify = %+v, want none", *res.Verify)
	}
}

// A delegation made before verify commands runs none.
func TestADelegationWithoutAVerifyCommandRunsNone(t *testing.T) {
	r := newRig(t)
	r.plan(RoleImplementer, script("work", "text 做完了"))
	if res := r.wait(r.submit(RoleImplementer, "work")); res.Verify != nil {
		t.Errorf("Verify = %+v, want none", *res.Verify)
	}
}

// The result keeps the end of a long verify output when it has to shrink.
func TestFitResultCutsTheVerifyOutputFromTheFront(t *testing.T) {
	long := strings.Repeat("noise ", MaxResultBytes/3) + "THE END"
	res := Result{DelegationID: "dl-abc123", FilesChanged: []string{}, CommandsDenied: []DeniedCommand{},
		Verify: &VerifyResult{Command: "x", Output: long}}
	got := fitResult(res)
	if !strings.HasSuffix(got.Verify.Output, "THE END") || len(got.Verify.Output) >= len(long) {
		t.Errorf("Verify.Output = %d bytes ending %q", len(got.Verify.Output), got.Verify.Output[max(0, len(got.Verify.Output)-10):])
	}
	if res.Verify.Output != long {
		t.Error("fitResult changed the caller's Verify")
	}
}
