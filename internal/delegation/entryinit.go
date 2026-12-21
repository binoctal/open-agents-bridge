package delegation

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
	"github.com/binoctal/open-agents-bridge/internal/delegation/policy"
	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

// InitResult is the answer of `delegate init`: the delegation that was made,
// or the one that was named, and how far its workspace got. The id of the
// delegation goes out on a line of its own before it, so a command knows the
// id even when the installing of the dependencies fails.
type InitResult struct {
	ProjectLine  string `json:"projectLine,omitempty"`
	Command      string `json:"command"`
	Status       string `json:"status"`
	DelegationID string `json:"delegationId,omitempty"`
	Name         string `json:"name,omitempty"`
	Title        string `json:"title,omitempty"`
	Group        string `json:"group,omitempty"`
	// Readback says the first implementation round must follow a readback.
	Readback   bool   `json:"readback,omitempty"`
	Workspace  string `json:"workspace,omitempty"`
	Branch     string `json:"branch,omitempty"`
	SourceRepo string `json:"sourceRepo,omitempty"`
	BaseCommit string `json:"baseCommit,omitempty"`
	// VerifyCommand is what the bridge runs after every round of the
	// implementer; empty when the delegation has none.
	VerifyCommand string       `json:"verifyCommand,omitempty"`
	Install       *InitInstall `json:"install,omitempty"`
	// RepoInstalls say how installing went in each sibling repository, in
	// the order of Repos; a submodule is installed with its parent.
	RepoInstalls []InitInstall `json:"repoInstalls,omitempty"`
	// Skill is "ok" once the skill is in the workspace.
	Skill string `json:"skill,omitempty"`
	// LocalSettings says what became of the source repository's local
	// settings: "copied", "kept" (already in the workspace) or "none".
	LocalSettings string `json:"localSettings,omitempty"`
	// Root holds every worktree when the project has sibling repositories;
	// Repos are the worktrees besides Workspace — submodules and siblings
	// (ADR 0005).
	Root      string               `json:"root,omitempty"`
	Repos     []workspace.RepoTree `json:"repos,omitempty"`
	Commander string               `json:"commander,omitempty"`
	// Card says whose member card the delegation runs with: "project" or
	// "account" (ADR 0004). Repinned: init --id found the card changed since
	// the delegation's last run (rounds follow it anyway: hot reload).
	Card     string   `json:"card,omitempty"`
	CardNote string   `json:"cardNote,omitempty"`
	Repinned bool     `json:"repinned,omitempty"`
	Notices  []string `json:"notices"`
	Next     string   `json:"next"`
	Reason   string   `json:"reason,omitempty"`
}

// InstallSkipped is the status of an install that did not run: no command
// was configured and the repository names none.
const InstallSkipped = "skipped"

// InitInstall says how installing the dependencies went. Output is the end of
// what the command printed, and only when it failed.
type InitInstall struct {
	// Repo is the sibling repository it ran in, by its Rel; empty for the
	// main worktree.
	Repo    string `json:"repo,omitempty"`
	Command string `json:"command"`
	Status  string `json:"status"`
	Output  string `json:"output,omitempty"`
}

// init makes a delegation: a worktree of the repository on a branch of its
// own, with the dependencies and the skill installed, and a record of it.
// With an id it only finishes the workspace of that delegation, for when the
// first run stopped at the dependencies.
//
// The config is pulled first: a delegation is not made for an account that
// has none. The command's connection bounds the installing — a command that
// goes away stops it, and the workspace stays for a second run with --id.
func (e *Entry) init(ctx context.Context, req EntryRequest, out replyWriter) {
	res := InitResult{Command: CmdInit, Notices: []string{}}
	fail := func(reason string) {
		res.Status, res.Reason = StatusFailed, reason
		if res.DelegationID != "" {
			res.Next = "按 reason 处理后，运行 open-agents-bridge delegate init --id " + res.DelegationID +
				"：工作区已经建好，这一条只把剩下的装完"
		} else {
			res.Next = "按 reason 处理后，运行 open-agents-bridge delegate init --repo <仓库路径> --title \"<标题>\" --verify-cmd \"<验证命令>\""
		}
		_ = out.result(res)
	}

	cfg, err := e.projectConfig(ctx, req, &res.ProjectLine)
	if err != nil {
		fail("拉不到委托配置：" + err.Error())
		return
	}
	// Installing reads the delegation page as it is now, pinned card or not:
	// after a failed install the user fixes the command there and runs
	// init --id again. Rounds never install.
	installCommand := cfg.Settings.InstallCommand
	// The installing is the only part of init that reads a setting. The rest
	// of the settings belongs to the rounds and is reported as notices.
	for _, problem := range CheckSettings(cfg.Settings, e.opt.Engines) {
		if problem.Field == "installCommand" {
			fail("装依赖命令不可用：" + problem.Reason)
			return
		}
	}

	var tree workspace.Tree
	var root string
	var repos []workspace.RepoTree
	if req.DelegationID != "" {
		d, err := e.opt.Records.Load(req.DelegationID)
		if err != nil {
			fail(err.Error())
			return
		}
		if d.ArchivedAt != nil {
			fail(ErrArchived.Error())
			return
		}
		tree = workspace.Tree{Path: d.Workspace, Branch: d.Branch, BaseCommit: d.BaseCommit, RepoKey: d.RepoKey, SourceRepo: d.SourceRepo, Project: delegationProject(d)}
		root, repos = d.Root, d.Repos
		if err := d.CheckWorkspace(); err != nil {
			// The error says itself how to get a new workspace.
			fail("这个委托的工作区不能用了：" + err.Error())
			return
		}
		changed := false
		// A verify command given again replaces the saved one: the delegation
		// was made before verify commands, or the command changed.
		if req.VerifyCommand != "" || req.NoVerify {
			command := strings.TrimSpace(req.VerifyCommand)
			if mapped, changes := MapVerifyPaths(command, verifySwaps(d.SourceRepo, d.Repos)); len(changes) > 0 {
				command = mapped
				res.Notices = append(res.Notices, verifyPathNotice(changes))
			}
			if reason := verifyRefusalIn(command, d.Scope()); reason != "" {
				fail(reason)
				return
			}
			d.VerifyCommand, d.NoVerify = command, req.NoVerify
			changed = true
		}
		// Rounds follow the delegation page's card as it is now (hot reload);
		// init --id records it and says whether it changed since the last run.
		if d.Pinned == nil || len(CardChanges(d.Pinned, cfg)) > 0 || d.Pinned.Source != cfg.Source {
			d.Pinned, changed = PinCard(cfg, time.Now()), true
			res.Repinned = true
		}
		// The session that finished the workspace joins the delegation's
		// sessions, once (ADR 0011).
		if req.SessionID != "" && !slices.Contains(d.CommanderSessions, req.SessionID) {
			d.CommanderSessions = append(d.CommanderSessions, req.SessionID)
			changed = true
		}
		if changed {
			if err := e.opt.Records.Save(d); err != nil {
				fail("委托记录写不下来：" + err.Error())
				return
			}
		}
		res.Card = cardOf(d.Pinned)
		res.DelegationID, res.Name, res.Title, res.Group, res.VerifyCommand = d.ID, d.Name, d.Title, d.Group, d.VerifyCommand
		res.Readback = d.Readback
	} else {
		repo := req.Repo
		if repo == "" {
			repo = req.Cwd
		}
		if NormalizeTitle(req.Title) == "" {
			fail("新委托需要 --title：标题是人在列表、汇报和网页里认出这个委托的名字")
			return
		}
		// The verify command is judged before anything is made: a refused one
		// leaves no workspace behind.
		command := strings.TrimSpace(req.VerifyCommand)
		if reason := verifyRefusal(command, repo); reason != "" {
			fail(reason)
			return
		}
		// None given and none refused: the repository says how it is tested
		// (ADR 0005 amendment, 2026-12-03). What is detected obeys the same
		// command rules; one they refuse is dropped, not an error.
		if command == "" && !req.NoVerify {
			if detected := workspace.DetectVerifyCommand(repo); detected == "" {
				res.Notices = append(res.Notices, "没给验证命令，仓库里也认不出测试命令：每轮之后不跑验证")
			} else if reason := verifyRefusal(detected, repo); reason != "" {
				res.Notices = append(res.Notices, "没给验证命令；按仓库认出的 "+detected+" 不能用，每轮之后不跑验证："+reason)
			} else {
				command = detected
				res.Notices = append(res.Notices, "没给验证命令，按仓库认出："+detected+"（要换用 init --id <编号> --verify-cmd）")
			}
		}
		// The id is minted before anything is made: a mint that cannot find a
		// free id must leave no worktree behind.
		id, err := e.opt.Records.MintID()
		if err != nil {
			fail("委托编号发不出来：" + err.Error())
			return
		}
		// The project is the repository, its submodules and the siblings
		// added on the delegation page; --only keeps some of them.
		made, err := workspace.CreateProject(workspace.ProjectSpec{ConfigDir: e.opt.ConfigDir, Repo: repo, ID: id, Name: req.Name,
			Siblings: cfg.Repos, Only: onlyList(req.Only)})
		if err != nil {
			fail("建不了委托工作区：" + err.Error())
			return
		}
		tree, repos = made.Main, made.Repos
		if made.Root != made.Main.Path {
			root = made.Root
		}
		res.Notices = append(res.Notices, made.Skipped...)
		// The command was judged against the source repository, where its
		// absolute paths are inside; it runs in the workspace, where they are
		// not. They are written the way they are found from the workspace.
		if mapped, changes := MapVerifyPaths(command, verifySwaps(tree.SourceRepo, repos)); len(changes) > 0 {
			command = mapped
			res.Notices = append(res.Notices, verifyPathNotice(changes))
		}
		res.Name = nameOfBranch(tree.Branch)
		res.Title = NormalizeTitle(req.Title)
		res.Group = NormalizeGroup(req.Group)
		newRecord := Delegation{
			ID: id, Name: res.Name, Title: res.Title, Group: res.Group, RepoKey: tree.RepoKey, SourceRepo: tree.SourceRepo, Project: tree.Project,
			Workspace: tree.Path, Branch: tree.Branch, BaseCommit: tree.BaseCommit, CreatedAt: time.Now(),
			VerifyCommand: command, NoVerify: req.NoVerify, Root: root, Repos: repos,
			Pinned: PinCard(cfg, time.Now()), Readback: req.Readback,
		}
		// The session the init ran in is the delegation's first commander
		// session (ADR 0011).
		if req.SessionID != "" {
			newRecord.CommanderSessions = []string{req.SessionID}
		}
		if err := e.opt.Records.Create(newRecord); err != nil {
			fail("委托记录写不下来：" + err.Error())
			return
		}
		res.DelegationID, res.VerifyCommand, res.Readback = id, command, req.Readback
		res.Card = cardOf(&PinnedCard{Source: cfg.Source})
	}
	res.CardNote = cardNote(res, tree.Project)
	res.Workspace, res.Branch, res.SourceRepo, res.BaseCommit = tree.Path, tree.Branch, tree.SourceRepo, tree.BaseCommit
	res.Root, res.Repos = root, repos
	// The id goes out first: the command line prints it before anything else,
	// and the next steps take minutes.
	if out.delegation(res.DelegationID) != nil {
		return
	}

	// The skill goes in first: it takes no time and cannot fail on the
	// repository, and a main session started in a workspace whose
	// dependencies did not install still knows how to delegate.
	res.Skill = "ok"
	if err := workspace.InstallSkill(tree.Path, e.skillDir(cfg, tree.Path)); err != nil {
		res.Skill = StatusFailed
		fail("工作区已建，但 skill 没装上：" + err.Error())
		return
	}
	// No command on the card (or the retired default npm install) goes by
	// the repository's files, the way the siblings do; when they say nothing
	// the dependencies are left alone.
	command, detected := workspace.ResolveInstallCommand(tree.Path, installCommand)
	switch {
	case command == "":
		res.Install = &InitInstall{Status: InstallSkipped}
		res.Notices = append(res.Notices, "委托页没填装依赖命令，仓库里也认不出（没有锁文件或 package.json、go.mod 之类）：没装依赖；需要的话在委托页填一条，再运行 init --id "+res.DelegationID)
	default:
		if detected {
			res.Notices = append(res.Notices, "委托页没填装依赖命令，按仓库认出："+command)
		}
		res.Install = &InitInstall{Command: command, Status: "ok"}
		if output, err := workspace.InstallDeps(ctx, &tree, command); err != nil {
			res.Install.Status, res.Install.Output = StatusFailed, output
			fail("工作区已建、skill 已装好，依赖未装好：" + err.Error())
			return
		}
	}
	if reason := e.installSiblings(ctx, cfg, repos, &res); reason != "" {
		fail(reason)
		return
	}

	// The source repository's local settings follow the workspace, without
	// what decides a permission; --refresh copies them again.
	status, err := e.copyLocalSettings(cfg, tree, req.Refresh)
	if err != nil {
		fail("工作区已建好，但本机设置没复制过来：" + err.Error())
		return
	}
	res.LocalSettings = status
	// A role that reads the project's or the machine's own settings needs a
	// platform and credentials there; without them no round could start.
	if problems := LocalSourceProblems(cfg, e.roleEngines(cfg), tree.Path); len(problems) > 0 {
		fail(strings.Join(problems, "；"))
		return
	}

	// What would stop a round, or only the main session, is said here too:
	// the user reads it before starting the main session, not after.
	for _, problem := range CheckSettings(cfg.Settings, e.opt.Engines) {
		res.Notices = append(res.Notices, problem.Field+"："+problem.Reason)
	}
	for _, problem := range e.identityProblems(cfg, e.roleEngines(cfg)) {
		res.Notices = append(res.Notices, problem.Message)
	}
	if row, ok := cfg.Settings.Role(RoleCommander); ok {
		res.Commander = CommanderSummary(row, cfg)
	}
	res.Status = "ok"
	res.Next = "先 cd " + tree.Path + "，在里面启动主会话（指挥者），再运行 open-agents-bridge delegate start --id " +
		res.DelegationID + " --message - 发第一轮"
	_ = out.result(res)
}

// installSiblings installs the dependencies of every sibling repository of
// the delegation: with the command set for it on the delegation page, or the
// one its lock file names. A sibling that names none is reported in a notice
// and left alone; a command that fails stops init the way the main one does.
// It says why init stops, "" when it goes on.
func (e *Entry) installSiblings(ctx context.Context, cfg *Config, repos []workspace.RepoTree, res *InitResult) string {
	for _, r := range repos {
		if r.Kind != workspace.KindSibling {
			continue
		}
		command, configured := strings.TrimSpace(cfg.RepoInstallCommands[r.Added]), true
		if command == "" {
			command, configured = workspace.DetectInstallCommand(r.Path), false
		}
		if command == "" {
			res.Notices = append(res.Notices, "兄弟仓库 "+r.Rel+" 没认出装依赖命令（没有锁文件），没装；需要的话在委托页给它填一条")
			continue
		}
		if configured && utf8.RuneCountInString(command) > MaxInstallCommand {
			return fmt.Sprintf("兄弟仓库 %s 的装依赖命令不能超过 %d 字符", r.Rel, MaxInstallCommand)
		}
		install := InitInstall{Repo: r.Rel, Command: command, Status: "ok"}
		tree := r.Tree()
		output, err := workspace.InstallDeps(ctx, &tree, command)
		if err != nil {
			install.Status, install.Output = StatusFailed, output
		}
		res.RepoInstalls = append(res.RepoInstalls, install)
		if err != nil {
			return "工作区已建、兄弟仓库 " + r.Rel + " 的依赖未装好：" + err.Error() +
				"（可在委托页给这个仓库改装依赖命令，填 true 跳过）"
		}
	}
	return ""
}

// copyLocalSettings copies the source repository's local settings into the
// workspace once per engine of the delegation that has local sources, and
// keeps the copy out of git. It says what it did, "none" when no engine copies.
func (e *Entry) copyLocalSettings(cfg *Config, tree workspace.Tree, overwrite bool) (string, error) {
	status := "none"
	seen := map[string]bool{}
	for _, eng := range e.roleEngines(cfg) {
		local, ok := eng.(engine.LocalSources)
		if !ok || seen[eng.ID()] {
			continue
		}
		seen[eng.ID()] = true
		got, rel, err := local.CopyLocalSettings(tree.SourceRepo, tree.Path, overwrite)
		if err != nil {
			return "", err
		}
		if got == "copied" {
			if err := workspace.ExcludeFile(tree.Path, rel); err != nil {
				return "", err
			}
		}
		if got != "none" {
			status = got
		}
	}
	return status, nil
}

// verifyRefusal says why the verify command cannot be saved, "" when it can
// (or when there is none). It is held to the rules of a delegated terminal:
// the bridge runs it in the workspace, unattended, after every round.
func verifyRefusal(command, dir string) string {
	if command == "" {
		return ""
	}
	if reason := policy.CommandProblem(command, dir); reason != "" {
		return "验证命令不能用（委托终端的命令规则不允许）：" + reason
	}
	return ""
}

// verifyRefusalIn is verifyRefusal against a delegation's whole scope.
func verifyRefusalIn(command string, scope policy.Scope) string {
	if command == "" {
		return ""
	}
	if reason := policy.CommandProblemIn(command, scope); reason != "" {
		return "验证命令不能用（委托终端的命令规则不允许）：" + reason + "。验证命令在工作区里跑，路径按相对工作区写"
	}
	return ""
}

// skillDir is where the skill goes: where the engine of the commander — the
// main session the skill is for — reads skills inside the workspace. An
// engine this bridge does not know gets the layout of the first one it does.
func (e *Entry) skillDir(cfg *Config, workspaceDir string) string {
	engines := e.roleEngines(cfg)
	for _, role := range append([]string{RoleCommander}, DelegatedRoles...) {
		if eng := engines[role]; eng != nil {
			return eng.SkillDir(workspaceDir)
		}
	}
	return workspace.DefaultSkillDir(workspaceDir)
}

// nameOfBranch is the short name a delegation's branch was made from. The
// branch is delegate/<name>-<timestamp>, and the name may hold dashes itself,
// so the timestamp is cut as a whole.
func nameOfBranch(branch string) string {
	name, _ := strings.CutPrefix(branch, "delegate/")
	const stampLength = len("20060102-150405")
	if len(name) > stampLength && name[len(name)-stampLength-1] == '-' && isStamp(name[len(name)-stampLength:]) {
		name = name[:len(name)-stampLength-1]
	}
	return name
}

// isStamp tells whether s is the timestamp of a branch name: eight digits, a
// dash, six digits.
func isStamp(s string) bool {
	const stampLength = len("20060102-150405")
	if len(s) != stampLength || s[8] != '-' {
		return false
	}
	for i, c := range []byte(s) {
		if i != 8 && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// onlyList splits --only: names separated by commas, blanks dropped.
func onlyList(only string) []string {
	var out []string
	for _, name := range strings.Split(only, ",") {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// cardOf names whose card a delegation keeps: "project" for the project's own,
// "account" for the account's (also from a cloud before per-project cards).
func cardOf(p *PinnedCard) string {
	if p != nil && p.Source == "project" {
		return "project"
	}
	return "account"
}

// cardNote says which members the delegation runs with and that changes on
// the delegation page reach it from the next round (ADR 0004, hot reload).
func cardNote(res InitResult, project string) string {
	which := "账号的默认成员配置"
	if res.Card == "project" {
		which = "项目「" + project + "」自己的成员配置"
	}
	return "用的是委托页现在的" + which + "；之后在委托页改，下一轮起就按新的"
}
