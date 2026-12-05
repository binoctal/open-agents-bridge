package delegation

import (
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

func TestMapVerifyPaths(t *testing.T) {
	swaps := verifySwaps("/src/app", []workspace.RepoTree{
		{Rel: ".", SourceRepo: "/src/app", Path: "/ws/app"},
		{Rel: "bridge", SourceRepo: "/src/app/bridge", Path: "/ws/app/bridge"},
		{Rel: "../shared", SourceRepo: "/src/shared", Path: "/ws/shared"},
	})
	cases := []struct{ in, want, change string }{
		// dl-uq9qjh: the script of the main repository, by its absolute path.
		{"python3 /src/app/executor/run_video_tests.py", "python3 ./executor/run_video_tests.py", "/src/app/executor/run_video_tests.py → ./executor/run_video_tests.py"},
		{"cd /src/app && npm test", "cd . && npm test", "/src/app → ."},
		{"cd /src/app/ && npm test", "cd ./ && npm test", ""},
		{"go test /src/app/...", "go test ./...", "/src/app/... → ./..."},
		{"go test /src/app/bridge/...", "go test ./bridge/...", "/src/app/bridge/... → ./bridge/..."},
		{"sh '/src/shared/check.sh'", "sh '/ws/shared/check.sh'", "/src/shared/check.sh → /ws/shared/check.sh"},
		{"ARG=/src/app/x.py run", "ARG=./x.py run", ""},
		// Not the repository: a longer name, a path inside another path.
		{"cat /src/apple/x /tmp/src/app/x", "cat /src/apple/x /tmp/src/app/x", ""},
		{"npm test", "npm test", ""},
	}
	for _, c := range cases {
		got, changes := MapVerifyPaths(c.in, swaps)
		if got != c.want {
			t.Errorf("%q → %q, want %q", c.in, got, c.want)
		}
		if c.in == c.want && len(changes) != 0 {
			t.Errorf("%q changed nothing but says %q", c.in, changes)
		}
		if c.change != "" && (len(changes) != 1 || changes[0] != c.change) {
			t.Errorf("%q says %q, want %q", c.in, changes, c.change)
		}
	}
}

// dl-uq9qjh: a verify command written with the source repository's absolute
// path was refused at the end of every round, exit code -1, under a message
// a commander read as a failing test. It now runs on the same file in the
// workspace.
func TestAVerifyCommandWithTheSourcePathRunsInTheWorkspace(t *testing.T) {
	r := newRig(t)
	d := r.delegationRecord()
	withVerify(t, r, "test -e "+d.SourceRepo+"/.git && echo verified-in-workspace")
	r.plan(RoleImplementer, script("work", "text 做完了"))
	res := r.wait(r.submit(RoleImplementer, "work"))
	assertStatus(t, res, StatusCompleted)
	v := res.Verify
	if v == nil || v.ExitCode != 0 || v.Outcome != VerifyPassed || !strings.Contains(v.Output, "verified-in-workspace") {
		t.Fatalf("Verify = %+v, want it run in the workspace and passed", v)
	}
	if v.Command != "test -e ./.git && echo verified-in-workspace" || !strings.Contains(v.PathNote, d.SourceRepo+"/.git → ./.git") {
		t.Errorf("command %q, note %q", v.Command, v.PathNote)
	}
}

// A command the rules refuse never ran: its outcome, the note and the
// evidence for the acceptor all say so, and none reads as a failing test.
func TestARefusedVerifyIsNotATestResult(t *testing.T) {
	r := newRig(t)
	withVerify(t, r, "python3 /opt/elsewhere/run_tests.py")
	r.plan(RoleImplementer, script("work", "text 做完了"))
	res := r.wait(r.submit(RoleImplementer, "work"))
	v := res.Verify
	if v == nil || v.Outcome != VerifyRefused || v.ExitCode != -1 {
		t.Fatalf("Verify = %+v, want refused", v)
	}
	for _, w := range []string{"被委托终端的命令规则拦下，没有运行", "不是测试结果，也不代表通过", "init --id " + r.id + " --verify-cmd"} {
		if !strings.Contains(v.Problem, w) {
			t.Errorf("problem %q lacks %q", v.Problem, w)
		}
	}
	ev := VerifyEvidence(v)
	if !strings.Contains(ev, "没有运行（被命令规则拦下）") || strings.Contains(ev, "退出码") {
		t.Errorf("evidence:\n%s", ev)
	}
	// An old record without the field reads the same.
	old := *v
	old.Outcome = ""
	old.Problem = "委托终端的命令规则不允许：路径在工作区之外"
	if VerifyOutcomeOf(old) != VerifyRefused {
		t.Errorf("an old refusal reads as %q", VerifyOutcomeOf(old))
	}
	for _, c := range []struct {
		v    VerifyResult
		want string
	}{
		{VerifyResult{ExitCode: 0}, VerifyPassed},
		{VerifyResult{ExitCode: 1}, VerifyFailed},
		{VerifyResult{ExitCode: 1, Environment: "ENOSPC"}, VerifyEnvironment},
		{VerifyResult{ExitCode: -1, Problem: "超时"}, VerifyUnfinished},
	} {
		if got := VerifyOutcomeOf(c.v); got != c.want {
			t.Errorf("%+v reads as %q, want %q", c.v, got, c.want)
		}
	}
}

// init writes the source repository's paths of a verify command the way
// they are found from the workspace, and says so; init --id does the same.
func TestEntryInitWritesTheVerifyPathsFromTheWorkspace(t *testing.T) {
	er := newEntryRig(t)
	er.installCommand("mkdir -p node_modules")
	req := initRequest("req-1", er.repo, "web", "")
	req.NoVerify, req.VerifyCommand = false, "python3 "+er.repo+"/scripts/check.py"
	_, res, _ := readInit(t, dialEntry(t, er.entry), req)
	if res.Status != "ok" || res.VerifyCommand != "python3 ./scripts/check.py" {
		t.Fatalf("init = %+v; want the path written from the workspace", res)
	}
	if !hasLine(res.Notices, verifyPathNotice([]string{er.repo + "/scripts/check.py → ./scripts/check.py"})) {
		t.Errorf("notices %q do not say what was rewritten", res.Notices)
	}
	if d, _ := er.store.Load(res.DelegationID); d.VerifyCommand != "python3 ./scripts/check.py" {
		t.Errorf("record VerifyCommand = %q", d.VerifyCommand)
	}

	again := initRequest("req-2", "", "", res.DelegationID)
	again.VerifyCommand = "go test " + er.repo + "/..."
	if _, got, _ := readInit(t, dialEntry(t, er.entry), again); got.Status != "ok" || got.VerifyCommand != "go test ./..." || len(got.Notices) == 0 {
		t.Fatalf("init --id = %+v", got)
	}
}
