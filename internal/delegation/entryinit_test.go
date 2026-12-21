package delegation

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// `delegate init` over the socket: the workspace of a delegation and its
// record, a run that stops on the way and is finished with --id, and what is
// refused.

// installCommand makes the next pull name command as the one that installs
// the dependencies. A test must not run a real package manager.
func (r *rig) installCommand(command string) {
	cfg := r.copyConfig()
	cfg.Settings.InstallCommand = command
	r.setConfig(cfg)
}

// initRequest is `delegate init` of a repository, or — with an id — of the
// delegation whose workspace is to be finished.
func initRequest(requestID, repo, name, id string) EntryRequest {
	req := request(CmdInit, requestID, id)
	req.Repo, req.Name = repo, name
	// A new delegation says whether it has a verify command (ADR 0005); the
	// tests that are about it set one. It also has a title unless the test
	// clears it; init --id must not carry one.
	req.NoVerify = id == ""
	if id == "" {
		req.Title = "测试委托"
	}
	return req
}

// readInit asks for init and reads the whole answer: what came before the
// result, the result, and the result as it went over the socket.
func readInit(t *testing.T, c *entryConn, req EntryRequest) (before []EntryReply, res InitResult, raw string) {
	t.Helper()
	c.send(req)
	replies, result := c.answer()
	decode(t, result.Result, &res)
	return replies, res, string(result.Result)
}

// resolved is a path with its symbolic links resolved, as git prints paths.
func resolved(t *testing.T, path string) string {
	t.Helper()
	out, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// mustGit runs git in a directory and returns what it printed.
func mustGit(t *testing.T, r *rig, dir string, args ...string) string {
	t.Helper()
	out, err := r.git(dir, args...)
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(out)
}

// workspaces is how many delegation workspaces lie under the configuration
// directory for the repository of the rig: the rig's own, made in the legacy
// worktrees/<key>/delegate-* layout, plus one wt/<project>-<name> directory
// per delegation made since.
func workspaces(t *testing.T, er *entryRig) int {
	t.Helper()
	n := 0
	for _, pattern := range []string{
		filepath.Join(er.cfgDir, "wt", "*"),
		filepath.Join(er.cfgDir, "worktrees", er.tree.RepoKey, "delegate-*"),
	} {
		entries, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		n += len(entries)
	}
	return n
}

// Task 7.1–7.3. Spec delegation-workspace scenario "一条命令建好委托工作区":
// one command makes a worktree of the repository on a branch of its own,
// installs the dependencies with the command the cloud names, puts the skill
// where the engine of the main session reads it, and records the delegation.
func TestEntryInitMakesAWorkspace(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.installCommand("mkdir -p node_modules")

	c := dialEntry(t, er.entry)
	before, res, raw := readInit(t, c, initRequest("req-1", r.repo, "web", ""))
	// The id is the first thing the command line prints, on a line of its
	// own, and is the one the result names.
	if len(before) != 1 || before[0].Type != ReplyDelegation || before[0].DelegationID == "" {
		t.Fatalf("init answered before its result: %+v", before)
	}
	if res.Command != CmdInit || res.Status != "ok" || res.Reason != "" {
		t.Fatalf("init = %+v", res)
	}
	if !ValidID(res.DelegationID) || before[0].DelegationID != res.DelegationID {
		t.Fatalf("the id went out as %q and the result says %q", before[0].DelegationID, res.DelegationID)
	}
	if res.Name != "web" || !strings.HasPrefix(res.Branch, "delegate/web-") {
		t.Fatalf("the delegation is %q on branch %q; want \"web\" on delegate/web-…", res.Name, res.Branch)
	}

	// A linked worktree of the repository, under the configuration directory,
	// at the commit the repository was at, in a short directory that names
	// the project and the delegation.
	if filepath.Dir(res.Workspace) != filepath.Join(er.cfgDir, "wt") || !strings.HasSuffix(filepath.Base(res.Workspace), "-web") {
		t.Fatalf("the workspace is %s; want a wt/<project>-web directory", res.Workspace)
	}
	if !fileExists(filepath.Join(res.Workspace, "README.md")) {
		t.Fatalf("%s is not a checkout of the repository", res.Workspace)
	}
	if resolved(t, res.SourceRepo) != resolved(t, r.repo) {
		t.Fatalf("the workspace was made from %s, want %s", res.SourceRepo, r.repo)
	}
	if res.BaseCommit == "" || res.BaseCommit != mustGit(t, r, r.repo, "rev-parse", "HEAD") {
		t.Fatalf("the base commit is %q; want HEAD %s", res.BaseCommit, mustGit(t, r, r.repo, "rev-parse", "HEAD"))
	}
	if got := mustGit(t, r, res.Workspace, "rev-parse", "--abbrev-ref", "HEAD"); got != res.Branch {
		t.Fatalf("the workspace is on branch %s, the result says %s", got, res.Branch)
	}

	// The dependencies: the configured command, in the workspace.
	if res.Install == nil || res.Install.Command != "mkdir -p node_modules" || res.Install.Status != "ok" || res.Install.Output != "" {
		t.Fatalf("install = %+v", res.Install)
	}
	if !fileExists(filepath.Join(res.Workspace, "node_modules")) {
		t.Fatalf("the install command did not run in %s", res.Workspace)
	}

	// The skill is where the engine of the main session reads it, and git
	// does not show it.
	if res.Skill != "ok" {
		t.Fatalf("skill = %q", res.Skill)
	}
	if !fileExists(filepath.Join(r.eng.SkillDir(res.Workspace), "SKILL.md")) {
		t.Fatalf("the skill is not in %s", r.eng.SkillDir(res.Workspace))
	}
	if got := mustGit(t, r, res.Workspace, "status", "--porcelain", "--untracked-files=all"); got != "" {
		t.Fatalf("the new workspace is not clean:\n%s", got)
	}

	// What the user reads before starting the main session.
	if res.Commander != "指挥者：本机登录，模型 big" {
		t.Fatalf("commander = %q", res.Commander)
	}
	if res.Notices == nil || len(res.Notices) != 0 {
		t.Fatalf("notices = %q, want an empty list", res.Notices)
	}
	for _, want := range []string{"cd " + res.Workspace, "delegate start --id " + res.DelegationID} {
		if !strings.Contains(res.Next, want) {
			t.Errorf("next %q does not say %q", res.Next, want)
		}
	}

	// The delegation is recorded, and is the only one made.
	d, err := er.store.Load(res.DelegationID)
	if err != nil {
		t.Fatalf("the delegation was not recorded: %v", err)
	}
	if d.Workspace != res.Workspace || d.Name != "web" || d.Branch != res.Branch || d.SourceRepo != res.SourceRepo {
		t.Fatalf("the record is %+v; want the workspace %s", d, res.Workspace)
	}
	if got := workspaces(t, er); got != 2 {
		t.Fatalf("%d delegation worktrees exist; want the rig's and this one", got)
	}
	// init starts no session.
	if r.count(RoleImplementer)+r.count(RoleReviewer)+r.count(RoleAcceptor) != 0 {
		t.Fatal("init started a model process")
	}
	assertNoSecret(t, raw)
}

// Task 7.2. Spec scenario "按云端配置安装依赖" — a command that fails is
// reported as it is: the workspace is there, the dependencies are not, but
// the skill is, so the main session knows how to delegate all the same. The id went out all the same, and a
// second run with --id finishes the same workspace: nothing new is made.
func TestEntryInitStopsAtTheDependenciesAndIsFinishedWithTheID(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.installCommand("echo boom >&2; exit 3")

	c := dialEntry(t, er.entry)
	before, res, raw := readInit(t, c, initRequest("req-1", r.repo, "web", ""))
	if len(before) != 1 || before[0].Type != ReplyDelegation || before[0].DelegationID == "" {
		t.Fatalf("init answered before its result: %+v", before)
	}
	if res.Status != StatusFailed || res.DelegationID != before[0].DelegationID {
		t.Fatalf("init = %+v (id %q went out first)", res, before[0].DelegationID)
	}
	if !strings.HasPrefix(res.Reason, "工作区已建、skill 已装好，依赖未装好：") || !strings.Contains(res.Reason, "exit status 3") {
		t.Fatalf("reason = %q", res.Reason)
	}
	if res.Install == nil || res.Install.Status != StatusFailed || !strings.Contains(res.Install.Output, "boom") {
		t.Fatalf("install = %+v; want the failure and what the command printed", res.Install)
	}
	if res.Skill != "ok" || !fileExists(filepath.Join(r.eng.SkillDir(res.Workspace), "SKILL.md")) {
		t.Fatalf("skill = %q: it was not installed before the dependencies", res.Skill)
	}
	if !fileExists(res.Workspace) {
		t.Fatal("the workspace is not there")
	}
	if d, err := er.store.Load(res.DelegationID); err != nil || d.Workspace != res.Workspace {
		t.Fatalf("the delegation was not recorded: %+v, %v", d, err)
	}
	for _, want := range []string{"delegate init --id " + res.DelegationID, "工作区已经建好"} {
		if !strings.Contains(res.Next, want) {
			t.Errorf("next %q does not say %q", res.Next, want)
		}
	}
	assertNoSecret(t, raw)

	// With the command put right, the same delegation is finished. A
	// connection carries one request, so the second run dials again.
	r.installCommand("mkdir -p node_modules")
	c = dialEntry(t, er.entry)
	before, again, raw := readInit(t, c, initRequest("req-2", "", "", res.DelegationID))
	if len(before) != 1 || before[0].DelegationID != res.DelegationID {
		t.Fatalf("the second run answered before its result: %+v; want the id %q first", before, res.DelegationID)
	}
	if again.Command != CmdInit || again.Status != "ok" || again.Reason != "" {
		t.Fatalf("the second run = %+v", again)
	}
	if again.DelegationID != res.DelegationID || again.Workspace != res.Workspace ||
		again.Name != res.Name || again.Branch != res.Branch {
		t.Fatalf("the second run is about another delegation: %+v; want %+v", again, res)
	}
	if again.Install == nil || again.Install.Status != "ok" || again.Skill != "ok" {
		t.Fatalf("the second run did not finish: %+v", again)
	}
	if !fileExists(filepath.Join(r.eng.SkillDir(res.Workspace), "SKILL.md")) || !fileExists(filepath.Join(res.Workspace, "node_modules")) {
		t.Fatal("the second run left the dependencies or the skill out")
	}
	if got := workspaces(t, er); got != 2 {
		t.Fatalf("%d delegation worktrees exist; the second run made another", got)
	}
	if list, _ := er.store.List(); len(list) != 2 {
		t.Fatalf("%d delegations are recorded; the second run made another", len(list))
	}
	assertNoSecret(t, raw)
}

// No install command on the card — or the retired default npm install — goes
// by the repository's files: a Go repository gets go mod download, and a
// repository that names nothing is left alone with a notice, not handed to
// npm.
func TestEntryInitDetectsTheInstallCommandWhenTheCardNamesNone(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	for _, tool := range []string{"go", "npm"} {
		script := "#!/bin/sh\necho \"" + tool + " $*\" >> " + calls + "\n"
		if err := os.WriteFile(filepath.Join(bin, tool), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ran := func() string { b, _ := os.ReadFile(calls); return string(b) }

	t.Run("a Go repository", func(t *testing.T) {
		er := newEntryRig(t)
		r := er.rig
		if err := os.WriteFile(filepath.Join(r.repo, "go.mod"), []byte("module demo\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, r, r.repo, "add", "go.mod")
		mustGit(t, r, r.repo, "commit", "-q", "-m", "go module")
		os.Remove(calls)
		r.installCommand("npm install")

		_, res, _ := readInit(t, dialEntry(t, er.entry), initRequest("req-1", r.repo, "web", ""))
		if res.Status != "ok" || res.Install == nil || res.Install.Command != "go mod download" || res.Install.Status != "ok" {
			t.Fatalf("init = %+v, install = %+v", res, res.Install)
		}
		if got := ran(); got != "go mod download\n" {
			t.Fatalf("ran %q, want go mod download alone", got)
		}
		if strings.Join(res.Notices, "\n") != "委托页没填装依赖命令，按仓库认出：go mod download" {
			t.Fatalf("notices = %q", res.Notices)
		}
	})

	t.Run("a repository that names nothing", func(t *testing.T) {
		er := newEntryRig(t)
		r := er.rig
		os.Remove(calls)
		r.installCommand("")

		_, res, _ := readInit(t, dialEntry(t, er.entry), initRequest("req-1", r.repo, "web", ""))
		if res.Status != "ok" || res.Install == nil || res.Install.Status != InstallSkipped || res.Install.Command != "" || res.Skill != "ok" {
			t.Fatalf("init = %+v, install = %+v", res, res.Install)
		}
		if got := ran(); got != "" {
			t.Fatalf("ran %q, want nothing", got)
		}
		if len(res.Notices) != 1 || !strings.Contains(res.Notices[0], "没装依赖") || !strings.Contains(res.Notices[0], "init --id "+res.DelegationID) {
			t.Fatalf("notices = %q", res.Notices)
		}
	})
}

// What init cannot do is said as it is, and nothing is left half-made: no
// workspace without a config, no delegation without a workspace.
func TestEntryInitRefusesWhatItCannotServe(t *testing.T) {
	newCases := func(t *testing.T) (*entryRig, *entryConn, int) {
		er := newEntryRig(t)
		er.installCommand("mkdir -p node_modules")
		return er, dialEntry(t, er.entry), workspaces(t, er)
	}
	failed := func(t *testing.T, er *entryRig, before []EntryReply, res InitResult, made, want int, reason string) {
		t.Helper()
		if len(before) != 0 {
			t.Fatalf("a failed init answered before its result: %+v", before)
		}
		if res.Status != StatusFailed || !strings.Contains(res.Reason, reason) {
			t.Fatalf("init = %+v; want a failure saying %q", res, reason)
		}
		if res.DelegationID != "" || res.Install != nil || res.Skill != "" {
			t.Fatalf("a failed init says it made something: %+v", res)
		}
		if !strings.Contains(res.Next, "delegate init --repo") {
			t.Errorf("next %q does not say how to start over", res.Next)
		}
		if got := workspaces(t, er); got != made {
			t.Fatalf("%d delegation worktrees exist; want %d", got, made)
		}
		if list, _ := er.store.List(); len(list) != want {
			t.Fatalf("%d delegations are recorded; want %d", len(list), want)
		}
	}

	t.Run("no config for this account", func(t *testing.T) {
		er, c, made := newCases(t)
		er.setPullErr(&ConfigError{Kind: ErrDisabled, Code: "DELEGATION_DISABLED", Message: "这个账号还没有开通委托功能"})
		before, res, _ := readInit(t, c, initRequest("req-1", er.repo, "web", ""))
		failed(t, er, before, res, made, 1, "拉不到委托配置：这个账号还没有开通委托功能")
		if er.config().Settings.InstallCommand != "mkdir -p node_modules" {
			t.Fatal("the pull error changed the config")
		}
	})

	t.Run("an install command of two lines", func(t *testing.T) {
		er, c, made := newCases(t)
		er.installCommand("npm install\necho another line")
		before, res, _ := readInit(t, c, initRequest("req-1", er.repo, "web", ""))
		failed(t, er, before, res, made, 1, "装依赖命令不可用：装依赖命令必须是单行")
	})

	t.Run("a verify command the rules refuse", func(t *testing.T) {
		er, c, made := newCases(t)
		req := initRequest("req-1", er.repo, "web", "")
		req.NoVerify, req.VerifyCommand = false, "git push"
		before, res, _ := readInit(t, c, req)
		failed(t, er, before, res, made, 1, "验证命令不能用")
	})

	t.Run("a directory that is not a repository", func(t *testing.T) {
		er, c, made := newCases(t)
		before, res, _ := readInit(t, c, initRequest("req-1", t.TempDir(), "web", ""))
		failed(t, er, before, res, made, 1, "建不了委托工作区：")
		if !strings.Contains(res.Reason, "不在 git 仓库里") {
			t.Errorf("reason = %q; want it to say the directory is not in a repository", res.Reason)
		}
	})

	t.Run("an id that names nothing", func(t *testing.T) {
		er, c, made := newCases(t)
		before, res, _ := readInit(t, c, initRequest("req-1", "", "", "dl-zzzzzz"))
		failed(t, er, before, res, made, 1, ErrNotFound.Error())
	})

	t.Run("a recorded workspace that is gone", func(t *testing.T) {
		er, c, made := newCases(t)
		id, err := er.store.MintID()
		if err != nil {
			t.Fatal(err)
		}
		if err := er.store.Create(Delegation{
			ID: id, Name: "gone", RepoKey: er.tree.RepoKey, SourceRepo: er.repo,
			Workspace: filepath.Join(t.TempDir(), "not-there"), Branch: "delegate/gone-20261129-120000", BaseCommit: er.tree.BaseCommit,
			CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		before, res, _ := readInit(t, c, initRequest("req-1", "", "", id))
		if len(before) != 0 {
			t.Fatalf("a failed init answered before its result: %+v", before)
		}
		if res.Status != StatusFailed || !strings.HasPrefix(res.Reason, "这个委托的工作区不能用了：") {
			t.Fatalf("init = %+v; want a failure about the workspace", res)
		}
		for _, want := range []string{"不存在了", "delegate init --repo <仓库路径> --verify-cmd \"<验证命令>\" 另建一个"} {
			if !strings.Contains(res.Reason, want) {
				t.Errorf("reason %q does not say %q", res.Reason, want)
			}
		}
		// The advice comes with the workspace error itself; the handler must
		// not repeat it.
		if got := strings.Count(res.Reason, "delegate init --repo"); got != 1 {
			t.Errorf("reason %q names delegate init %d times, want once", res.Reason, got)
		}
		if got := workspaces(t, er); got != made {
			t.Fatalf("%d delegation worktrees exist; want %d", got, made)
		}
	})

	t.Run("--id with a repository", func(t *testing.T) {
		er, c, made := newCases(t)
		c.send(initRequest("req-1", er.repo, "web", "dl-zzzzzz"))
		reply, err := c.reply()
		if err != nil {
			t.Fatalf("no reply: %v", err)
		}
		if reply.Type != ReplyError || reply.Error != ErrCodeBadRequest || !strings.Contains(reply.Message, "带 --id 重跑时不接 --repo、--name、--title、--group 和 --readback") {
			t.Fatalf("reply = %+v; want a bad request", reply)
		}
		if got := workspaces(t, er); got != made {
			t.Fatalf("%d delegation worktrees exist; want %d", got, made)
		}
	})
}

// What would stop a round — or only `delegate open` — is said at init, as
// notices: the user reads it before starting the main session. It does not
// keep init from making the workspace.
func TestEntryInitSaysWhatWouldStopARound(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.installCommand("true")
	r.setRole(RoleImplementer, func(row *RoleConfig) { row.Model = "" })
	r.setRole(RoleReviewer, func(row *RoleConfig) { row.Identity.ProfileID = "gone" })
	r.setRole(RoleCommander, func(row *RoleConfig) { row.Model = "" })

	c := dialEntry(t, er.entry)
	_, res, raw := readInit(t, c, initRequest("req-1", r.repo, "web", ""))
	if res.Status != "ok" || res.DelegationID == "" {
		t.Fatalf("init = %+v; want the workspace made all the same", res)
	}
	for _, want := range []string{
		"roles.implementer.model：「执行者」的模型是空的",
		"「评审者」选的身份档案在云端已经不存在，请到网页的「委托」页重新选择",
		"roles.commander.model：「指挥者」的模型是空的",
	} {
		if !hasLine(res.Notices, want) {
			t.Errorf("notices %q do not say %q", res.Notices, want)
		}
	}
	assertNoSecret(t, raw)
}

// ADR 0005 amendment (2026-12-03): a new delegation without a verify flag
// takes the command the repository names, and runs none when it names none.
func TestEntryInitDetectsTheVerifyCommand(t *testing.T) {
	er := newEntryRig(t)
	er.installCommand("mkdir -p node_modules")

	plain := initRequest("req-1", er.repo, "plain", "")
	plain.NoVerify = false
	_, res, _ := readInit(t, dialEntry(t, er.entry), plain)
	if res.Status != "ok" || res.VerifyCommand != "" {
		t.Fatalf("init of a repository naming no test = %+v; want ok without a verify command", res)
	}
	if !strings.Contains(strings.Join(res.Notices, "\n"), "认不出测试命令") {
		t.Errorf("notices %q do not say no verify command was found", res.Notices)
	}
	if d, err := er.store.Load(res.DelegationID); err != nil || d.VerifyCommand != "" || d.NoVerify {
		t.Fatalf("record = %+v, %v", d, err)
	}

	if err := os.WriteFile(filepath.Join(er.repo, "go.mod"), []byte("module example.com/x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gomod := initRequest("req-2", er.repo, "gomod", "")
	gomod.NoVerify = false
	_, res, _ = readInit(t, dialEntry(t, er.entry), gomod)
	if res.Status != "ok" || res.VerifyCommand != "go test ./..." {
		t.Fatalf("init of a Go repository = %+v; want go test ./...", res)
	}
	if d, err := er.store.Load(res.DelegationID); err != nil || d.VerifyCommand != "go test ./..." {
		t.Fatalf("record = %+v, %v; want the detected command saved", d, err)
	}

	// --no-verify-cmd still means none, whatever the repository says.
	off := initRequest("req-3", er.repo, "off", "")
	_, res, _ = readInit(t, dialEntry(t, er.entry), off)
	if res.Status != "ok" || res.VerifyCommand != "" {
		t.Fatalf("init --no-verify-cmd = %+v", res)
	}
}

// A delegation carries a title people can read: init saves it on one line of
// at most 40 characters, and init --id answers with the one it has. A new
// delegation without one makes nothing.
func TestEntryInitSavesTheTitle(t *testing.T) {
	er := newEntryRig(t)
	er.installCommand("mkdir -p node_modules")
	req := initRequest("req-1", er.repo, "web", "")
	req.Title = "  待办加优先级\n和截止日期  "
	_, res, _ := readInit(t, dialEntry(t, er.entry), req)
	if res.Status != "ok" || res.Title != "待办加优先级 和截止日期" || res.Name != "web" {
		t.Fatalf("init = %+v; want the title on one line next to the name", res)
	}
	if d, err := er.store.Load(res.DelegationID); err != nil || d.Title != res.Title {
		t.Fatalf("record = %+v, %v; want the title saved", d, err)
	}
	_, again, _ := readInit(t, dialEntry(t, er.entry), request(CmdInit, "req-2", res.DelegationID))
	if again.Status != "ok" || again.Title != res.Title {
		t.Fatalf("init --id = %+v; want the saved title", again)
	}

	for _, title := range []string{"", " \n\t "} {
		beforeWorkspaces := workspaces(t, er)
		beforeRecords, err := filepath.Glob(filepath.Join(er.cfgDir, "delegations", "dl-*"))
		if err != nil {
			t.Fatal(err)
		}
		untitled := initRequest("req-3", er.repo, "api", "")
		untitled.Title = title
		before, res, _ := readInit(t, dialEntry(t, er.entry), untitled)
		if res.Status != StatusFailed || !strings.Contains(res.Reason, "--title") || res.DelegationID != "" {
			t.Fatalf("init with title %q = %+v; want a --title refusal", title, res)
		}
		if !strings.Contains(res.Next, "--title \"<标题>\"") {
			t.Fatalf("next %q does not include the required title placeholder", res.Next)
		}
		if len(before) != 0 {
			t.Fatalf("a refused init answered before its result: %+v", before)
		}
		afterRecords, err := filepath.Glob(filepath.Join(er.cfgDir, "delegations", "dl-*"))
		if err != nil {
			t.Fatal(err)
		}
		if len(afterRecords) != len(beforeRecords) || workspaces(t, er) != beforeWorkspaces {
			t.Fatalf("a refused init left records %d→%d or workspaces %d→%d", len(beforeRecords), len(afterRecords), beforeWorkspaces, workspaces(t, er))
		}
	}
}

// A delegation carries the thing it belongs to: init saves it on one line of
// at most 20 characters, answers with it, and init --id answers with the one
// it has.
func TestEntryInitSavesTheGroup(t *testing.T) {
	er := newEntryRig(t)
	er.installCommand("mkdir -p node_modules")
	req := initRequest("req-1", er.repo, "web", "")
	req.Group = "  日志\n改进  第一期  "
	_, res, raw := readInit(t, dialEntry(t, er.entry), req)
	if res.Status != "ok" || res.Group != "日志 改进 第一期" {
		t.Fatalf("init = %+v; want the group on one line", res)
	}
	if !strings.Contains(raw, `"group":"日志 改进 第一期"`) {
		t.Fatalf("the result JSON does not carry the group: %s", raw)
	}
	if d, err := er.store.Load(res.DelegationID); err != nil || d.Group != res.Group {
		t.Fatalf("record = %+v, %v; want the group saved", d, err)
	}
	_, again, _ := readInit(t, dialEntry(t, er.entry), request(CmdInit, "req-2", res.DelegationID))
	if again.Status != "ok" || again.Group != res.Group {
		t.Fatalf("init --id = %+v; want the saved group", again)
	}

	ungrouped := initRequest("req-3", er.repo, "api", "")
	_, res, _ = readInit(t, dialEntry(t, er.entry), ungrouped)
	if res.Status != "ok" || res.Group != "" {
		t.Fatalf("init without a group = %+v; want none", res)
	}
}

// ADR 0005「验证命令必填」: init saves the verify command on the delegation and
// says it in its result; init --id with a verify flag replaces it.
func TestEntryInitSavesTheVerifyCommand(t *testing.T) {
	er := newEntryRig(t)
	er.installCommand("mkdir -p node_modules")
	req := initRequest("req-1", er.repo, "web", "")
	req.NoVerify, req.VerifyCommand = false, "  go test ./...  "
	_, res, _ := readInit(t, dialEntry(t, er.entry), req)
	if res.Status != "ok" || res.VerifyCommand != "go test ./..." {
		t.Fatalf("init = %+v; want ok with the verify command", res)
	}
	d, err := er.store.Load(res.DelegationID)
	if err != nil || d.VerifyCommand != "go test ./..." || d.NoVerify {
		t.Fatalf("record = %+v, %v; want the verify command saved", d, err)
	}

	again := initRequest("req-2", "", "", res.DelegationID)
	again.VerifyCommand = "npm test"
	if _, got, _ := readInit(t, dialEntry(t, er.entry), again); got.Status != "ok" || got.VerifyCommand != "npm test" {
		t.Fatalf("init --id = %+v; want the new verify command", got)
	}
	if d, _ = er.store.Load(res.DelegationID); d.VerifyCommand != "npm test" {
		t.Fatalf("record VerifyCommand = %q after init --id", d.VerifyCommand)
	}

	off := initRequest("req-3", "", "", res.DelegationID)
	off.NoVerify = true
	if _, got, _ := readInit(t, dialEntry(t, er.entry), off); got.Status != "ok" || got.VerifyCommand != "" {
		t.Fatalf("init --id --no-verify-cmd = %+v", got)
	}
	if d, _ = er.store.Load(res.DelegationID); d.VerifyCommand != "" || !d.NoVerify {
		t.Fatalf("record = %+v after --no-verify-cmd", d)
	}

	// Without a verify flag, init --id leaves the record as it is.
	if _, got, _ := readInit(t, dialEntry(t, er.entry), initRequest("req-4", "", "", res.DelegationID)); got.Status != "ok" {
		t.Fatalf("init --id = %+v", got)
	}
	if d, _ = er.store.Load(res.DelegationID); !d.NoVerify {
		t.Fatalf("record = %+v; init --id without a flag changed it", d)
	}
}
