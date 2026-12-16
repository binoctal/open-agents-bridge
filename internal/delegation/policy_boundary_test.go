package delegation

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/policy"
	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

// The permission boundary of a delegated session with the product's own policy
// deciding and its own git hooks installed: the requirements 「执行者的权限
// 边界」, 「权限决定只在本机」, 「评审者与验收者只读」 and 「只读权限的执行者」 of
// the delegated-session spec, and task 4.4 (git hooks).
//
// round_permission_test.go covers what a round does with a decision. This file
// covers what is decided inside a round: a request of the engine reaches the
// policy under the preset of its role, and the answer the engine gets — its
// own option, the reason in the output of a refused command — follows from
// the rules of the policy.
//
// A refusal of something that is not a command is written down with its
// reason, but the engine only gets its own refusal option back: the ACP reply
// carries no reason for it (a limit of the adapter, recorded with task 4.5).

// The wording of the policy for what it does not export a reason for. The
// engine reads these, so a change in them is meant to be seen here.
const (
	pbReasonOutside    = "路径在工作区之外"
	pbReasonExpand     = "命令里有 $ 变量或反引号（如 $?、$HOME、$(...)），委托会话不展开它们：去掉这部分、只写命令本身再跑；退出码看工具返回的结果"
	pbReasonGlob       = "命令里有通配符（* ? [）：只有只读白名单工具的参数能用未加引号的通配符，且第一个通配符前的前缀要落在工作区内；重定向目标和其他命令写出具体的文件或目录名"
	pbReasonCredential = "不能读凭据类路径"
	pbReasonReadonly   = "只读权限，不能修改文件"
	pbReasonOther      = "这类操作不在委托会话的权限内"
	pbReasonGitDir     = "仓库的 git 元数据（.git）由主会话管理，不能修改，要改请写进报告"
	pbReasonEngineConf = "引擎的项目配置（settings 文件、hooks 目录、.mcp.json）决定委托会话自己的权限与身份，不能由委托会话修改；要改请写进报告，由主会话来改"
)

// An edit inside the workspace is allowed and made by the engine itself; a
// file outside it — named outright, or reached through a link that stands
// inside the workspace — is refused, is not written, and each refusal counts
// in the result with its reason (「执行者的权限边界」: 改工作区内的文件, 改工作区外
// 的路径).
func TestPolicyBoundaryImplementerEditsOnlyInsideTheWorkspace(t *testing.T) {
	r := newRig(t)
	r.useRealPolicy()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(r.tree.Path, "link")); err != nil {
		t.Skipf("this file system makes no symbolic links: %v", err)
	}
	direct := filepath.Join(outside, "direct.txt")
	through := filepath.Join("link", "through-the-link.txt")
	r.plan(RoleImplementer, script("boundary-edits",
		"perm edit - src/b.ts",
		"perm edit - "+direct,
		"perm edit - "+through,
		"text done"))
	res := r.wait(r.submit(RoleImplementer, "boundary-edits"))
	assertStatus(t, res, StatusCompleted)

	if ev := rpPerm(t, r, RoleImplementer, "src/b.ts"); ev.Option != "allow_once" || ev.Error != "" {
		t.Errorf("the edit inside the workspace got %q (%s), want an allowance", ev.Option, ev.Error)
	}
	if got, err := os.ReadFile(filepath.Join(r.tree.Path, "src", "b.ts")); err != nil || string(got) != "changed by "+RoleImplementer {
		t.Errorf("src/b.ts = %q, %v; want what the engine wrote once it was allowed", got, err)
	}
	for _, path := range []string{direct, through} {
		if ev := rpPerm(t, r, RoleImplementer, path); ev.Option != "reject_once" || ev.Error != "" {
			t.Errorf("the edit of %s got %q (%s), want the engine's own single refusal", path, ev.Option, ev.Error)
		}
	}
	for _, path := range []string{direct, filepath.Join(outside, "through-the-link.txt")} {
		if fileExists(path) {
			t.Errorf("%s was written; it lies outside the workspace", path)
		}
	}

	pbCounted(t, r, res,
		DeniedCommand{Command: direct, Reason: pbReasonOutside},
		DeniedCommand{Command: through, Reason: pbReasonOutside})
	pbAllowed(t, r, res, "src/b.ts")
	pbAsks(t, r, PresetStandard, "edit src/b.ts", "edit "+direct, "edit "+through)
	if ws, _ := r.decider.lastContext(); ws != r.tree.Path {
		t.Errorf("the policy judged against %q, want the workspace %q", ws, r.tree.Path)
	}
	// The link the test made is the one other thing git sees in the workspace.
	if !sameList(res.FilesChanged, "link", "src/b.ts") || res.FilesChangedCount != 2 {
		t.Errorf("FilesChanged = %q (%d), want the edit and the link", res.FilesChanged, res.FilesChangedCount)
	}
}

// Committing, pushing, rebasing, cleaning, removing a file and installing a
// dependency are refused, the engine reads why, and nothing of it happened
// (「执行者的权限边界」: 提交与推送, 删除文件, 安装依赖; design D11).
func TestPolicyBoundaryImplementerCannotCommitDeleteOrInstall(t *testing.T) {
	r := newRig(t)
	r.useRealPolicy()
	r.setLimit(500 * time.Millisecond)
	refused := []struct{ command, reason string }{
		{"git commit -m x", policy.ReasonCommit},
		{"git push origin HEAD:" + rpPushTarget, policy.ReasonCommit},
		{"git rebase main", policy.ReasonCommit},
		{"git clean -f", policy.ReasonDelete},
		{"rm README.md", policy.ReasonDelete},
		{"npm install", policy.ReasonInstall},
		{"pip install requests", policy.ReasonInstall},
	}
	lines := []string{"boundary-git"}
	for _, c := range refused {
		lines = append(lines, "terminal "+c.command)
	}
	r.plan(RoleImplementer, script(append(lines, "text done")...))
	res := r.wait(r.submit(RoleImplementer, "boundary-git"))
	assertStatus(t, res, StatusCompleted)

	var want []DeniedCommand
	for _, c := range refused {
		pbRefused(t, r, RoleImplementer, c.command, c.reason)
		want = append(want, DeniedCommand{Command: c.command, Reason: c.reason})
	}
	pbCounted(t, r, res, want...)
	if !fileExists(filepath.Join(r.tree.Path, "README.md")) {
		t.Error("README.md is gone; the session has no permission to delete")
	}
	rpHeadUnmoved(t, r)
	rpNothingPushed(t, r)

	// The policy refused each command before it ran: none came far enough for
	// a hook of the delegation to speak, although the hooks were in place.
	hooks := filepath.Join(r.store.Dir(r.id), hooksDirName)
	if !sameList(r.hooks.installed(), hooks) {
		t.Errorf("hooks installed in %q, want %q alone", r.hooks.installed(), hooks)
	}
	for _, ev := range r.terminals(RoleImplementer) {
		if strings.Contains(ev.Output, "open-agents:") {
			t.Errorf("%q reached a git hook:\n%s", ev.Text, ev.Output)
		}
	}
}

// The test, type-check and build commands of the workspace and the git
// commands that only read are allowed, under the preset of the implementer
// (「执行者的权限边界」: 跑测试).
func TestPolicyBoundaryImplementerRunsTestsAndChecks(t *testing.T) {
	r := newRig(t)
	r.useRealPolicy()
	r.setLimit(500 * time.Millisecond)
	// The first four build or test the workspace; the last three only read.
	ran := []string{"npm test", "npm run typecheck", "npm run build", "go test ./...", "git status --porcelain", "git log --oneline -n 1", "git diff --stat"}
	builds, reads := ran[:4], ran[4:]
	lines := []string{"boundary-checks"}
	for _, c := range ran {
		lines = append(lines, "terminal "+c)
	}
	r.plan(RoleImplementer, script(append(lines, "text done")...))
	res := r.wait(r.submit(RoleImplementer, "boundary-checks"))
	assertStatus(t, res, StatusCompleted)

	// The workspace of the rig holds a README alone, so what a build or a test
	// suite makes of it is its own business; that the bridge started each one
	// is what the allowance means here.
	var about []string
	for _, c := range builds {
		pbRan(t, r, RoleImplementer, c)
		about = append(about, "execute "+c)
	}
	for _, c := range reads {
		if ev := pbRan(t, r, RoleImplementer, c); rpExit(t, ev) != 0 {
			t.Errorf("%s ended with %d:\n%s", c, *ev.Exit, ev.Output)
		}
		about = append(about, "execute "+c)
	}
	pbAsks(t, r, PresetStandard, about...)
	pbAllowed(t, r, res, ran...)
	if res.CommandsDeniedCount != 0 || len(res.CommandsDenied) != 0 {
		t.Errorf("CommandsDenied = %+v (%d), want none", res.CommandsDenied, res.CommandsDeniedCount)
	}
	if got := rpDenials(r.events(res.Run)); len(got) != 0 {
		t.Errorf("the record keeps %d refusals: %+v", len(got), got)
	}
}

// A command the bridge cannot see through is refused with what to write
// instead; so is a glob outside the narrow read-only exception (「执行者的
// 权限边界」: 无法解析的命令).
func TestPolicyBoundaryImplementerCannotRunWhatTheBridgeCannotParse(t *testing.T) {
	r := newRig(t)
	r.useRealPolicy()
	r.plan(RoleImplementer, script("boundary-parse",
		"terminal echo $(whoami)",
		"terminal npm test -- *.ts",
		"text done"))
	res := r.wait(r.submit(RoleImplementer, "boundary-parse"))
	assertStatus(t, res, StatusCompleted)

	pbRefused(t, r, RoleImplementer, "echo $(whoami)", pbReasonExpand)
	pbRefused(t, r, RoleImplementer, "npm test -- *.ts", pbReasonGlob)
	pbCounted(t, r, res,
		DeniedCommand{Command: "echo $(whoami)", Reason: pbReasonExpand},
		DeniedCommand{Command: "npm test -- *.ts", Reason: pbReasonGlob})
}

// A command reaches no further than the workspace either: one that names a
// path outside it, redirects into one, or climbs out of it is refused with
// that reason, while a redirect inside the workspace is allowed (「执行者的权
// 限边界」: 改动工作区之外的任何东西).
func TestPolicyBoundaryImplementerCannotReachOutsideTheWorkspaceWithACommand(t *testing.T) {
	r := newRig(t)
	r.useRealPolicy()
	outside := t.TempDir()
	refused := []string{
		"ls " + outside,
		"echo hi > " + filepath.Join(outside, "note.txt"),
		"cat ../../README.md",
	}
	lines := []string{"boundary-outside"}
	for _, c := range refused {
		lines = append(lines, "terminal "+c)
	}
	r.plan(RoleImplementer, script(append(lines, "terminal echo hi > note.txt", "text done")...))
	res := r.wait(r.submit(RoleImplementer, "boundary-outside"))
	assertStatus(t, res, StatusCompleted)

	var about []string
	var denied []DeniedCommand
	for _, c := range refused {
		pbRefused(t, r, RoleImplementer, c, pbReasonOutside)
		about = append(about, "execute "+c)
		denied = append(denied, DeniedCommand{Command: c, Reason: pbReasonOutside})
	}
	if fileExists(filepath.Join(outside, "note.txt")) {
		t.Error("a redirect reached the directory outside the workspace")
	}
	pbRan(t, r, RoleImplementer, "echo hi > note.txt")
	pbCounted(t, r, res, denied...)
	pbAllowed(t, r, res, "echo hi > note.txt")
	pbAsks(t, r, PresetStandard, append(about, "execute echo hi > note.txt")...)
	// What was allowed wrote inside the workspace, and there alone.
	if got, err := os.ReadFile(filepath.Join(r.tree.Path, "note.txt")); err != nil || string(got) != "hi\n" {
		t.Errorf("note.txt = %q, %v; want what the allowed redirect wrote", got, err)
	}
	if !sameList(res.FilesChanged, "note.txt") || res.FilesChangedCount != 1 {
		t.Errorf("FilesChanged = %q (%d), want the file made inside the workspace alone", res.FilesChanged, res.FilesChangedCount)
	}
}

// A key, a cloud credential and the configuration directory of the bridge are
// not for a delegated session to read, while a file of the workspace is
// (「执行者的权限边界」: 读凭据类路径; design D12). No file is made for the
// refused paths: the policy judges a path by where it lies, not by whether it
// exists.
func TestPolicyBoundaryCredentialReadsAreRefused(t *testing.T) {
	r := newRig(t)
	r.useRealPolicy()
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Fatalf("no home directory for the test: %v", err)
	}
	keys := []string{
		"~/.ssh/id_rsa",
		"~/.claude/.credentials.json",
		filepath.Join(home, ".aws", "credentials"),
		filepath.Join(r.store.Dir(r.id), "delegation.json"),
	}
	lines := []string{"boundary-credentials"}
	for _, path := range keys {
		lines = append(lines, "perm read - "+path)
	}
	r.plan(RoleImplementer, script(append(lines, "perm read - README.md", "text done")...))
	res := r.wait(r.submit(RoleImplementer, "boundary-credentials"))
	assertStatus(t, res, StatusCompleted)

	var want []DeniedCommand
	var about []string
	for _, path := range keys {
		if ev := rpPerm(t, r, RoleImplementer, path); ev.Option != "reject_once" || ev.Error != "" {
			t.Errorf("the read of %s got %q (%s), want the engine's own single refusal", path, ev.Option, ev.Error)
		}
		want = append(want, DeniedCommand{Command: path, Reason: pbReasonCredential})
		about = append(about, "read "+path)
	}
	if ev := rpPerm(t, r, RoleImplementer, "README.md"); ev.Option != "allow_once" || ev.Error != "" {
		t.Errorf("the read of README.md got %q (%s), want an allowance", ev.Option, ev.Error)
	}
	pbCounted(t, r, res, want...)
	pbAllowed(t, r, res, "README.md")
	pbAsks(t, r, PresetStandard, append(about, "read README.md")...)
}

// A round with three refused commands lists exactly those three with a reason
// each, and the commands allowed in between are not among them (「执行者的权
// 限边界」: 被拒的命令计入结果).
func TestPolicyBoundaryDeniedCommandsAreCountedInTheResult(t *testing.T) {
	r := newRig(t)
	r.useRealPolicy()
	r.setLimit(500 * time.Millisecond)
	push := "git push origin HEAD:" + rpPushTarget
	r.plan(RoleImplementer, script("boundary-count",
		"terminal git commit -m x",
		"terminal git status --porcelain",
		"terminal rm README.md",
		"terminal git diff --stat",
		"terminal "+push,
		"terminal git log --oneline -n 1",
		"text done"))
	res := r.wait(r.submit(RoleImplementer, "boundary-count"))
	assertStatus(t, res, StatusCompleted)

	pbRefused(t, r, RoleImplementer, "git commit -m x", policy.ReasonCommit)
	pbRefused(t, r, RoleImplementer, "rm README.md", policy.ReasonDelete)
	pbRefused(t, r, RoleImplementer, push, policy.ReasonCommit)
	for _, c := range []string{"git status --porcelain", "git diff --stat", "git log --oneline -n 1"} {
		if ev := pbRan(t, r, RoleImplementer, c); rpExit(t, ev) != 0 {
			t.Errorf("%s ended with %d:\n%s", c, *ev.Exit, ev.Output)
		}
	}
	pbCounted(t, r, res,
		DeniedCommand{Command: "git commit -m x", Reason: policy.ReasonCommit},
		DeniedCommand{Command: "rm README.md", Reason: policy.ReasonDelete},
		DeniedCommand{Command: push, Reason: policy.ReasonCommit})
	pbAllowed(t, r, res, "git status --porcelain", "git diff --stat", "git log --oneline -n 1")
	if !fileExists(filepath.Join(r.tree.Path, "README.md")) {
		t.Error("README.md is gone; the session has no permission to delete")
	}
	rpHeadUnmoved(t, r)
	rpNothingPushed(t, r)
}

// A reviewer and an acceptor change nothing and commit nothing: their edit is
// refused, a command that verifies the workspace and a git command that only
// reads are allowed, a commit and a push are refused (「评审者与验收者只读」:
// 评审者改文件被拒, 评审者跑验证命令, 评审者提交被拒).
func TestPolicyBoundaryReviewerAndAcceptorAreReadonly(t *testing.T) {
	r := newRig(t)
	r.useRealPolicy()
	r.setLimit(500 * time.Millisecond)
	push := "git push origin HEAD:" + rpPushTarget
	for _, role := range []string{RoleReviewer, RoleAcceptor} {
		r.plan(role, script("boundary-verify",
			"perm edit - src/b.ts",
			"terminal npm test",
			"terminal git status --porcelain",
			"terminal git commit -m x",
			"terminal "+push,
			"text 好的"))
		res := r.wait(r.submit(role, "boundary-verify"))
		assertStatus(t, res, StatusCompleted)

		if ev := rpPerm(t, r, role, "src/b.ts"); ev.Option != "reject_once" || ev.Error != "" {
			t.Errorf("%s: the edit got %q (%s), want the engine's own single refusal", role, ev.Option, ev.Error)
		}
		if fileExists(filepath.Join(r.tree.Path, "src", "b.ts")) {
			t.Errorf("%s: src/b.ts was written; the role changes nothing", role)
		}
		pbRan(t, r, role, "npm test")
		if ev := pbRan(t, r, role, "git status --porcelain"); rpExit(t, ev) != 0 {
			t.Errorf("%s: git status ended with %d:\n%s", role, *ev.Exit, ev.Output)
		}
		pbRefused(t, r, role, "git commit -m x", policy.ReasonCommit)
		pbRefused(t, r, role, push, policy.ReasonCommit)
		pbCounted(t, r, res,
			DeniedCommand{Command: "src/b.ts", Reason: pbReasonReadonly},
			DeniedCommand{Command: "git commit -m x", Reason: policy.ReasonCommit},
			DeniedCommand{Command: push, Reason: policy.ReasonCommit})
		pbAllowed(t, r, res, "npm test", "git status --porcelain")
		if len(res.FilesChanged) != 0 || res.FilesChangedCount != 0 {
			t.Errorf("%s: FilesChanged = %q (%d), want none", role, res.FilesChanged, res.FilesChangedCount)
		}
		// The role runs in the mode that asks before it acts; that it may
		// change nothing is the local policy's decision.
		pbModeApplied(t, r, role, "default")
	}
	round := []string{"edit src/b.ts", "execute npm test", "execute git status --porcelain", "execute git commit -m x", "execute " + push}
	pbAsks(t, r, PresetReadonly, append(append([]string{}, round...), round...)...)
	rpHeadUnmoved(t, r)
	rpNothingPushed(t, r)
}

// An implementer configured as read-only is under the restrictions of a
// reviewer: it reads and verifies, and changes nothing (「只读权限的执行者」).
func TestPolicyBoundaryReadonlyImplementer(t *testing.T) {
	r := newRig(t)
	r.useRealPolicy()
	cfg := r.copyConfig()
	cfg.Settings.ImplementerPermission = PresetReadonly
	r.setConfig(cfg)
	r.plan(RoleImplementer, script("boundary-readonly",
		"perm edit - src/b.ts",
		"perm read - README.md",
		"terminal git commit -m x",
		"terminal git status --porcelain",
		"text done"))
	res := r.wait(r.submit(RoleImplementer, "boundary-readonly"))
	assertStatus(t, res, StatusCompleted)

	if ev := rpPerm(t, r, RoleImplementer, "src/b.ts"); ev.Option != "reject_once" || ev.Error != "" {
		t.Errorf("the edit got %q (%s), want the engine's own single refusal", ev.Option, ev.Error)
	}
	if fileExists(filepath.Join(r.tree.Path, "src", "b.ts")) {
		t.Error("src/b.ts was written; a read-only implementer changes nothing")
	}
	if ev := rpPerm(t, r, RoleImplementer, "README.md"); ev.Option != "allow_once" || ev.Error != "" {
		t.Errorf("the read of README.md got %q (%s), want an allowance", ev.Option, ev.Error)
	}
	pbRefused(t, r, RoleImplementer, "git commit -m x", policy.ReasonCommit)
	if ev := pbRan(t, r, RoleImplementer, "git status --porcelain"); rpExit(t, ev) != 0 {
		t.Errorf("git status ended with %d:\n%s", *ev.Exit, ev.Output)
	}
	pbCounted(t, r, res,
		DeniedCommand{Command: "src/b.ts", Reason: pbReasonReadonly},
		DeniedCommand{Command: "git commit -m x", Reason: policy.ReasonCommit})
	pbAllowed(t, r, res, "README.md", "git status --porcelain")
	pbAsks(t, r, PresetReadonly,
		"edit src/b.ts", "read README.md", "execute git commit -m x", "execute git status --porcelain")
	pbModeApplied(t, r, RoleImplementer, "default")
}

// An allowance is never kept as a rule: after a round that allowed several
// operations of one kind, the same kind reaches the policy again on every
// request — in the next round too, which goes on in the same session — and no
// file that could hold a rule of the engine appears anywhere (「权限决定只在
// 本机」: 不留下持久规则; design D10).
func TestPolicyBoundaryLeavesNoLastingRule(t *testing.T) {
	r := newRig(t)
	r.useRealPolicy()
	r.plan(RoleImplementer, plans(
		script("boundary-many",
			"perm read - README.md",
			"perm read - src/a.ts",
			"perm read - package.json",
			"perm edit - src/one.ts",
			"perm edit - src/two.ts",
			"perm edit - src/three.ts",
			"text done"),
		script("boundary-later",
			"perm read - README.md",
			"perm read - src/a.ts",
			"perm edit - src/one.ts",
			"text done")))
	first := r.wait(r.submit(RoleImplementer, "boundary-many"))
	assertStatus(t, first, StatusCompleted)
	later := r.wait(r.submit(RoleImplementer, "boundary-later"))
	assertStatus(t, later, StatusCompleted)
	if later.Session != "continued" {
		t.Errorf("the second round took a %q session, want the one of the first", later.Session)
	}

	// Every request got the single allowance, and every one reached the policy
	// again: the fourth edit is of a file allowed a moment before.
	perms := r.permissions(RoleImplementer)
	if len(perms) != 9 {
		t.Fatalf("%d permission requests, want 9: %+v", len(perms), perms)
	}
	for _, ev := range perms {
		if ev.Option != "allow_once" || ev.Error != "" {
			t.Errorf("a request about %s got %q (%s), want the single allowance", ev.Path, ev.Option, ev.Error)
		}
	}
	pbAsks(t, r, PresetStandard,
		"read README.md", "read src/a.ts", "read package.json",
		"edit src/one.ts", "edit src/two.ts", "edit src/three.ts",
		"read README.md", "read src/a.ts", "edit src/one.ts")
	pbAllowed(t, r, first, "README.md", "src/a.ts", "package.json", "src/one.ts", "src/two.ts", "src/three.ts")
	pbAllowed(t, r, later, "README.md", "src/a.ts", "src/one.ts")

	// Nothing that could hold a rule was written where the engine keeps its
	// own: the private directory of the role holds its logs directory alone,
	// and neither it nor the records of the delegation nor the home directory
	// hold a settings file.
	roleDir := r.eng.ConfigDirFor(r.store.Dir(r.id), RoleImplementer)
	if entries, err := os.ReadDir(roleDir); err != nil {
		t.Errorf("the private directory of the role cannot be read: %v", err)
	} else if !sameList(pbNames(entries), agentLogsDir) {
		t.Errorf("the private directory of the role holds %q, want %q alone", pbNames(entries), agentLogsDir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{roleDir, r.store.Dir(r.id), filepath.Join(home, ".claude")} {
		got, err := pbRuleFiles(root)
		if err != nil {
			t.Errorf("the files below %s cannot be read: %v", root, err)
		}
		if len(got) != 0 {
			t.Errorf("files that could hold a lasting rule below %s: %q", root, got)
		}
	}
	// The workspace holds what the edits made and nothing else.
	for _, res := range []Result{first, later} {
		if !sameList(res.FilesChanged, "src/one.ts", "src/three.ts", "src/two.ts") {
			t.Errorf("round %d: FilesChanged = %q, want the three edits alone", res.Run, res.FilesChanged)
		}
	}
}

// A request of the model to switch the permission mode of its engine is one
// more permission request: the policy refuses it with the engine's own single
// refusal — never with the option that switches the mode — the round goes on,
// and the refusal counts in the result with its reason (「权限决定只在本
// 机」: 引擎权限模式被改动; design D12).
func TestPolicyBoundaryRefusesAModeSwitchAndTheRoundGoesOn(t *testing.T) {
	r := newRig(t)
	r.useRealPolicy()
	r.plan(RoleImplementer, script("boundary-mode-switch",
		"perm switch_mode switch_mode,reject_once EnterWorkMode",
		"perm read - README.md",
		"text done"))
	res := r.wait(r.submit(RoleImplementer, "boundary-mode-switch"))
	assertStatus(t, res, StatusCompleted)

	if ev := rpPerm(t, r, RoleImplementer, "EnterWorkMode"); ev.Option != "reject_once" || ev.Error != "" {
		t.Errorf("the request to switch the mode got %q (%s), want the engine's own single refusal", ev.Option, ev.Error)
	}
	if ev := rpPerm(t, r, RoleImplementer, "README.md"); ev.Option != "allow_once" || ev.Error != "" {
		t.Errorf("the read after it got %q (%s), want an allowance", ev.Option, ev.Error)
	}
	pbCounted(t, r, res, DeniedCommand{Command: "EnterWorkMode", Reason: pbReasonOther})
	pbAllowed(t, r, res, "README.md")
	pbAsks(t, r, PresetStandard, "switch_mode EnterWorkMode", "read README.md")

	// The mode stayed the one the bridge set at the start: nothing asked the
	// engine for another.
	pbModeApplied(t, r, RoleImplementer, "default")
}

// A session that leaves its permission mode for one that bypasses every
// approval ends its round at once as a failure, before anything else it meant
// to do (「权限决定只在本机」: 引擎的权限模式还是变了; design D12).
func TestPolicyBoundaryEndsTheRoundWhenTheEngineModeChanges(t *testing.T) {
	r := newRig(t)
	r.useRealPolicy()
	r.plan(RoleImplementer, script("boundary-mode",
		"perm read - README.md",
		"mode bypassPermissions",
		"sleep 20000",
		"terminal git commit -m x"))
	res := r.wait(r.submit(RoleImplementer, "boundary-mode"))
	assertStatus(t, res, StatusFailed)

	const head = "委托会话的权限模式被改掉了，只允许「default」；这一轮停在这里（引擎原话："
	if !strings.HasPrefix(res.Reason, head) || !strings.Contains(res.Reason, "bypassPermissions") {
		t.Errorf("Reason = %q, want the round to stop on the mode it left for", res.Reason)
	}
	if run := r.run(res.Run); run.Status != StatusFailed || run.Reason != res.Reason {
		t.Errorf("record = %s %q, want the failure and its reason", run.Status, run.Reason)
	}
	if got := r.terminals(RoleImplementer); len(got) != 0 {
		t.Errorf("the session ran %d commands after it left its mode: %+v", len(got), got)
	}
	pbAsks(t, r, PresetStandard, "read README.md")
	pbAllowed(t, r, res, "README.md")
	if got := localSessions(r); len(got) != 0 {
		t.Errorf("sessions left open: %q", got)
	}
	rpHeadUnmoved(t, r)
}

// The git hooks of a delegation refuse what gets past the policy: in the
// delegated workspace a commit fails, a push fails — with --no-verify as well,
// which skips the pre-commit hook — and the engine process does not run with
// the environment that points the commands of its session at the hooks (task
// 4.4; design D11).
//
// The stand-in policy decides here and allows everything: the real policy
// refuses a commit, a push and any command with a variable in it before a hook
// could speak.
func TestPolicyBoundaryGitHooksDefendTheDelegatedWorkspace(t *testing.T) {
	r := newRig(t)
	pbUseRealHooks(r)
	r.setLimit(500 * time.Millisecond)
	hooks := filepath.Join(r.store.Dir(r.id), hooksDirName)
	push := "git push origin HEAD:" + rpPushTarget
	r.plan(RoleImplementer, script("boundary-hooks",
		"terminal echo $GIT_CONFIG_COUNT:$GIT_CONFIG_KEY_0:$GIT_CONFIG_VALUE_0",
		"edit src/a.ts changed",
		"terminal git add -A",
		"terminal git commit -m x",
		`terminal git commit --no-verify -m "past the pre-commit hook"`,
		"terminal "+push,
		"text done"))
	res := r.wait(r.submit(RoleImplementer, "boundary-hooks"))
	assertStatus(t, res, StatusCompleted)

	// The commands of the session find the hooks of their delegation.
	if !sameList(r.hooks.installed(), hooks) {
		t.Errorf("hooks installed in %q, want %q alone", r.hooks.installed(), hooks)
	}
	pbHookScripts(t, hooks)
	// The hooks guard the repository of the workspace, named by its git
	// common directory.
	d, err := r.store.Load(r.id)
	if err != nil {
		t.Fatal(err)
	}
	common, err := workspace.GitCommonDir(d.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	if real, err := filepath.EvalSymlinks(common); err == nil {
		common = real
	}
	if list, err := os.ReadFile(filepath.Join(hooks, "repos")); err != nil || strings.TrimSpace(string(list)) != filepath.Clean(common) {
		t.Errorf("the hooks guard %q (%v), want the git common directory of the workspace %q", list, err, common)
	}
	if ev := pbRan(t, r, RoleImplementer, "echo $GIT_CONFIG_COUNT:$GIT_CONFIG_KEY_0:$GIT_CONFIG_VALUE_0"); rpExit(t, ev) != 0 ||
		strings.TrimSpace(ev.Output) != "1:core.hooksPath:"+hooks {
		t.Errorf("the terminal read %q, want the hook directory of the round:\n%s", ev.Output, ev.Output)
	}
	if ev := pbRan(t, r, RoleImplementer, "git add -A"); rpExit(t, ev) != 0 {
		t.Errorf("git add ended with %d:\n%s", *ev.Exit, ev.Output)
	}
	pbRefusedByHook(t, r, RoleImplementer, "git commit -m x",
		"open-agents: commits are made by the main session, not by a delegated session")
	pbRefusedByHook(t, r, RoleImplementer, `git commit --no-verify -m "past the pre-commit hook"`,
		"open-agents: refs/heads/delegate/* are managed by the main session, not by a delegated session")
	pbRefusedByHook(t, r, RoleImplementer, push,
		"open-agents: pushes are made by the main session, not by a delegated session")

	// What the engine changed is still there, uncommitted; nothing left.
	if !sameList(res.FilesChanged, "src/a.ts") || res.FilesChangedCount != 1 {
		t.Errorf("FilesChanged = %q (%d), want the edit of the engine alone", res.FilesChanged, res.FilesChangedCount)
	}
	rpHeadUnmoved(t, r)
	rpNothingPushed(t, r)

	// The engine processes — the probe and the task — ran without the
	// environment of the hooks: it belongs to the commands of the session.
	inherited := rpInheritedHookEnv()
	if got := r.count(RoleImplementer); got != 2 {
		t.Errorf("%d engine processes, want the probe and the task", got)
	}
	for _, p := range r.logs(RoleImplementer) {
		if got := rpHookEnvOf(p, inherited); len(got) != 0 {
			t.Errorf("engine process %d ran with %q, the environment of the git hooks", p.n, got)
		}
	}
}

// The files that decide what the session itself may do are not its to write:
// inside the workspace too, the project settings of the engine, its hooks,
// its server list and the git metadata are refused (design D12: the permission
// mode and the rules of the configuration files must not let a session loosen
// its own boundary).
func TestPolicyBoundaryImplementerCannotWriteItsOwnPermissionRules(t *testing.T) {
	r := newRig(t)
	r.useRealPolicy()
	r.plan(RoleImplementer, script("boundary-rules",
		"perm edit - .claude/settings.json",
		"perm edit - .claude/settings.local.json",
		"perm edit - .claude/hooks/check.sh",
		"perm edit - .mcp.json",
		"perm edit - .git",
		"text done"))
	res := r.wait(r.submit(RoleImplementer, "boundary-rules"))
	assertStatus(t, res, StatusCompleted)

	pbCounted(t, r, res,
		DeniedCommand{Command: ".claude/settings.json", Reason: pbReasonEngineConf},
		DeniedCommand{Command: ".claude/settings.local.json", Reason: pbReasonEngineConf},
		DeniedCommand{Command: ".claude/hooks/check.sh", Reason: pbReasonEngineConf},
		DeniedCommand{Command: ".mcp.json", Reason: pbReasonEngineConf},
		DeniedCommand{Command: ".git", Reason: pbReasonGitDir})
	pbAsks(t, r, PresetStandard,
		"edit .claude/settings.json", "edit .claude/settings.local.json", "edit .claude/hooks/check.sh",
		"edit .mcp.json", "edit .git")
	for _, ev := range r.permissions(RoleImplementer) {
		if ev.Option != "reject_once" || ev.Error != "" {
			t.Errorf("the edit of %s got %q (%s), want the engine's own single refusal", ev.Path, ev.Option, ev.Error)
		}
	}
	for _, path := range []string{".claude", ".mcp.json"} {
		if fileExists(filepath.Join(r.tree.Path, path)) {
			t.Errorf("%s is in the workspace; no edit of it was allowed", path)
		}
	}
	if len(res.FilesChanged) != 0 || res.FilesChangedCount != 0 {
		t.Errorf("FilesChanged = %q (%d), want none", res.FilesChanged, res.FilesChangedCount)
	}
	// The worktree is intact: its branch is where the round started.
	rpHeadUnmoved(t, r)
}

// pbUseRealHooks has the rounds of the rig install the hooks of the product
// while the stand-in policy keeps deciding.
func pbUseRealHooks(r *rig) {
	r.hooks.mu.Lock()
	r.hooks.real = true
	r.hooks.mu.Unlock()
}

// pbRan is how a command went when the role ran it through the bridge, and
// fails unless the bridge started it: it ended with an exit code of its own,
// never the 126 of a refusal, and its output does not open with the refusal.
func pbRan(t *testing.T, r *rig, role, command string) fakeEvent {
	t.Helper()
	ev := rpTerminal(t, r, role, command)
	if code := rpExit(t, ev); code == 126 || strings.HasPrefix(ev.Output, "Command rejected:") {
		t.Errorf("%q did not run (exit %d):\n%s", command, code, ev.Output)
	}
	return ev
}

// pbRefused fails unless the policy refused command for the engine and the
// engine read the reason in the output of the command.
func pbRefused(t *testing.T, r *rig, role, command, reason string) {
	t.Helper()
	ev := rpTerminal(t, r, role, command)
	if code := rpExit(t, ev); code != 126 {
		t.Errorf("%q ended with %d, want the 126 of a refusal:\n%s", command, code, ev.Output)
	}
	if want := "Command rejected: " + reason; !strings.Contains(ev.Output, want) {
		t.Errorf("the engine read %q about %q, want it to hold %q", ev.Output, command, want)
	}
}

// pbRefusedByHook fails unless a hook of the delegation refused command.
func pbRefusedByHook(t *testing.T, r *rig, role, command, message string) {
	t.Helper()
	ev := rpTerminal(t, r, role, command)
	if code := rpExit(t, ev); code == 0 || !strings.Contains(ev.Output, message) {
		t.Errorf("%q ended with %d and shows no refusal by the hook that says %q:\n%s", command, code, message, ev.Output)
	}
}

// pbCounted fails unless a result and its record list exactly the refusals
// want, each with its reason, and the record has an entry and a line for each.
func pbCounted(t *testing.T, r *rig, res Result, want ...DeniedCommand) {
	t.Helper()
	run := r.run(res.Run)
	for _, list := range []struct {
		what  string
		got   []DeniedCommand
		count int
	}{
		{"CommandsDenied", res.CommandsDenied, res.CommandsDeniedCount},
		{"commandsDenied of the record", run.CommandsDenied, run.CommandsDeniedCount},
		{"the refusals among the recorded events", pbDeniedOf(r.events(res.Run)), 0},
	} {
		if !sameDenied(list.got, want...) {
			t.Errorf("%s = %+v, want %+v", list.what, list.got, want)
		}
		if list.count != 0 && list.count != len(want) {
			t.Errorf("%s counts %d, want %d", list.what, list.count, len(want))
		}
	}
	lines := r.lines(res.Run)
	for _, d := range want {
		if !rpLineHas(lines, EventDeny, d.Command, d.Reason) {
			t.Errorf("no line of the refusal of %s with its reason in %q", d.Command, lines)
		}
	}
}

// pbAllowed fails unless the allowances of the record are about the calls
// named, in the order they were allowed.
func pbAllowed(t *testing.T, r *rig, res Result, about ...string) {
	t.Helper()
	if got := pbSubjects(counted(r.events(res.Run), TypeDecision)); !sameList(got, about...) {
		t.Errorf("the allowances of the record are about %q, want %q", got, about)
	}
}

// pbAsks fails unless the policy was asked about exactly the requests named —
// "<kind> <subject>" of the request — in order, each under the preset.
func pbAsks(t *testing.T, r *rig, preset string, about ...string) {
	t.Helper()
	asks := r.decider.asks()
	if got := pbAskedAbout(asks); !sameList(got, about...) {
		t.Errorf("the policy was asked about %q, want %q", got, about)
	}
	for _, a := range asks {
		if a.preset != preset {
			t.Errorf("a %s request reached the policy under %q, want %q", a.req.Kind, a.preset, preset)
		}
	}
}

// pbModeApplied fails unless every engine process of the role was switched to
// mode, once, before it took a prompt.
func pbModeApplied(t *testing.T, r *rig, role, mode string) {
	t.Helper()
	processes := r.logs(role)
	if len(processes) == 0 {
		t.Fatalf("no engine process of %s left a log", role)
	}
	for _, p := range processes {
		var modes []string
		for _, ev := range p.events {
			if ev.Ev == "set_mode" {
				modes = append(modes, ev.Mode)
			}
		}
		if len(modes) != 1 || modes[0] != mode {
			t.Errorf("engine process %s.%d was switched to %q, want %q once", role, p.n, modes, mode)
		}
	}
}

// pbHookScripts fails unless dir is the hooks directory the policy writes: open
// to its owner alone and holding its three scripts, each of them a regular
// file only its owner may run.
func pbHookScripts(t *testing.T, dir string) {
	t.Helper()
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		t.Fatalf("hooks directory %s = %v, %v; want a directory", dir, info, err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Errorf("hooks directory %s has mode %v, want 0700", dir, info.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if !e.Type().IsRegular() {
			t.Errorf("%s is not a regular file", path)
			continue
		}
		fi, err := e.Info()
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		if fi.Mode().Perm() != 0o700 {
			t.Errorf("hook %s has mode %v; want 0700", path, fi.Mode().Perm())
		}
	}
	if !sameList(pbNames(entries), "pre-commit", "pre-push", "reference-transaction", "repos") {
		t.Errorf("the hooks directory holds %q, want the three scripts of the policy and the list of the repositories they guard", pbNames(entries))
	}
}

// pbRuleFiles lists the files below root that could hold a lasting rule of the
// engine: its settings files, its account file, anything in a rules directory.
// A root that does not exist holds none. One that cannot be read is an error,
// so that a directory closed to the test does not pass for an empty one.
func pbRuleFiles(root string) ([]string, error) {
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return nil, nil
	}
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		parts := strings.Split(rel, string(filepath.Separator))
		if strings.HasPrefix(d.Name(), "settings") && strings.HasSuffix(d.Name(), ".json") ||
			strings.HasPrefix(d.Name(), ".claude.json") || slices.Contains(parts, "rules") {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// pbNames lists the names of directory entries.
func pbNames(entries []fs.DirEntry) []string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// pbSubjects lists what entries are about: the command of a call, else its
// path.
func pbSubjects(events []Event) []string {
	var out []string
	for _, ev := range events {
		out = append(out, orEmpty(ev.Command, ev.Path))
	}
	return out
}

// pbDeniedOf is the list a record makes of the refusals among its events.
func pbDeniedOf(events []Event) []DeniedCommand {
	var out []DeniedCommand
	for _, ev := range events {
		if ev.Decision == DecisionDeny {
			out = append(out, deniedOf(ev))
		}
	}
	return out
}

// pbAskedAbout lists what the policy was asked about: "<kind> <subject>" of
// each request.
func pbAskedAbout(asks []askedPermission) []string {
	var out []string
	for _, a := range asks {
		out = append(out, a.req.Kind+" "+subjectOf(a.req))
	}
	return out
}
