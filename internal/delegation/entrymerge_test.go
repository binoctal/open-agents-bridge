package delegation

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation/policy"
	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// ADR 0005: a project with a sibling repository gets a worktree of each, the
// rounds may write in both, and merge commits in each repository on its own
// delegation branch.
func TestEntryInitAndMergeSpanTheSiblingRepositoriesOfTheProject(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.installCommand("true")
	sibling := r.newRepo()
	cfg := r.copyConfig()
	cfg.Repos = []string{sibling}
	r.setConfig(cfg)

	c := dialEntry(t, er.entry)
	_, res, _ := readInit(t, c, initRequest("req-1", r.repo, "both", ""))
	if res.Status != "ok" {
		t.Fatalf("init = %+v", res)
	}
	if res.Root == "" || len(res.Repos) != 1 || res.Repos[0].Kind != workspace.KindSibling {
		t.Fatalf("root %q, repos %+v", res.Root, res.Repos)
	}
	sib := res.Repos[0]
	if resolved(t, sib.SourceRepo) != resolved(t, sibling) || !strings.HasPrefix(sib.Path, res.Root) || !strings.HasPrefix(res.Workspace, res.Root) {
		t.Fatalf("sibling %+v, workspace %s, root %s", sib, res.Workspace, res.Root)
	}
	d, err := er.store.Load(res.DelegationID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Root != res.Root || len(d.Repos) != 1 {
		t.Fatalf("record %+v", d)
	}

	// The rounds may write in the sibling, relative to the main worktree, but
	// not in its .git.
	rel := filepath.Join(relTo(t, res.Workspace, sib.Path), "lib.go")
	write := func(path string) protocol.PermissionRequest {
		return protocol.PermissionRequest{
			ID: "p-1", Kind: "edit", ToolName: "Edit", Engine: "Edit", ToolInput: map[string]interface{}{"file_path": path},
			Options: []string{"yes", "no"},
			OptionDetails: []protocol.PermissionOption{
				{ID: "allow-once", Name: "Yes", Kind: "allow_once"}, {ID: "reject", Name: "No", Kind: "reject_once"},
			},
		}
	}
	if got := policy.DecideIn(write(rel), d.Scope(), policy.Standard); !got.Allow {
		t.Fatalf("a write in the sibling was refused: %+v", got)
	}
	if got := policy.DecideIn(write(filepath.Join(sib.Path, ".git", "config")), d.Scope(), policy.Standard); got.Allow {
		t.Fatal("a write in the sibling's .git was allowed")
	}

	// What the rounds changed, seen across both, then merged back.
	if err := os.WriteFile(filepath.Join(sib.Path, "lib.go"), []byte("package lib\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(res.Workspace, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := d.ChangedFiles()
	if err != nil || len(files) != 2 {
		t.Fatalf("changed files %v, %v", files, err)
	}

	merge := request(CmdMerge, "req-2", res.DelegationID)
	merge.CommitMessage = "feat: both"
	c = dialEntry(t, er.entry)
	c.send(merge)
	_, result := c.answer()
	var m MergeResult
	decode(t, result.Result, &m)
	if m.Status != "ok" || len(m.Repos) != 2 || m.Repos[0].Kind != workspace.KindSibling || m.Repos[1].Kind != workspace.KindMain {
		t.Fatalf("merge = %+v", m)
	}
	for _, done := range m.Repos {
		if !done.Changed || mustGit(t, r, done.SourceRepo, "rev-parse", done.Branch) != done.Commit {
			t.Fatalf("%s: %+v", done.SourceRepo, done)
		}
		if !strings.Contains(m.Next, "git -C "+done.SourceRepo+" merge --ff-only "+done.Branch) {
			t.Fatalf("next %q does not say how to merge %s", m.Next, done.SourceRepo)
		}
	}
	// The source checkouts are untouched.
	if got := mustGit(t, r, sibling, "status", "--porcelain"); got != "" {
		t.Fatalf("the sibling's checkout changed: %q", got)
	}

	// A second merge has nothing left to commit.
	merge.RequestID = "req-3"
	c = dialEntry(t, er.entry)
	c.send(merge)
	_, result = c.answer()
	decode(t, result.Result, &m)
	if m.Status != "ok" || m.Repos[0].Changed || m.Repos[1].Changed {
		t.Fatalf("second merge = %+v", m)
	}
}

func TestMergeIsRefusedWithoutAMessageAndOnline(t *testing.T) {
	req := request(CmdMerge, "req-1", "dl-a1b2c3")
	if code, msg := req.problem(); code != ErrCodeBadRequest || !strings.Contains(msg, "--commit-message") {
		t.Fatalf("merge without a message: %s %s", code, msg)
	}
	if code, _ := (RemoteCommand{CorrelationID: "c", Command: CmdMerge}).problem(); code != ErrCodeBadRequest {
		t.Fatalf("online merge: %s", code)
	}
}

// Two projects sharing a sibling repository take turns; projects that share
// nothing run side by side, and a round never passes an earlier one that
// wants one of its locks.
func TestRoundsOfProjectsSharingASiblingTakeTurns(t *testing.T) {
	shared := []workspace.RepoTree{{Kind: workspace.KindSibling, SourceRepo: "/work/shared"}}
	mk := func(project string, repos []workspace.RepoTree) *job {
		d := Delegation{ID: "dl-" + project, Project: project, Repos: repos}
		return &job{lane: laneOf(d), locks: locksOf(d)}
	}
	a := mk("a", shared)
	b := mk("b", shared)
	c := mk("c", nil)
	b2 := mk("b", nil)
	m := &Manager{running: map[*job]bool{a: true}, queue: []*job{b, b2, c}}
	if got := m.next(); got != c {
		t.Fatalf("next = %+v, want the round of project c", got)
	}
	if got := m.next(); got != nil {
		t.Fatalf("next = %+v, want none while a holds the shared sibling", got)
	}
	delete(m.running, a)
	if got := m.next(); got != b {
		t.Fatalf("next = %+v, want b", got)
	}
}

// relTo is target relative to base.
func relTo(t *testing.T, base, target string) string {
	t.Helper()
	rel, err := filepath.Rel(base, target)
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

// ADR 0005 addendum: every sibling gets its dependencies installed — with the
// command set for it, else the one its lock file names; one that names none is
// a notice, and a command that fails stops init and names the repository.
func TestEntryInitInstallsTheSiblingRepositories(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	r.installCommand("true")
	configured, bare := r.newRepo(), r.newRepo()
	cfg := r.copyConfig()
	cfg.Repos = []string{configured, bare}
	cfg.RepoInstallCommands = map[string]string{configured: "echo ok > .installed"}
	r.setConfig(cfg)

	c := dialEntry(t, er.entry)
	_, res, _ := readInit(t, c, initRequest("req-1", r.repo, "sibs", ""))
	if res.Status != "ok" || len(res.Repos) != 2 {
		t.Fatalf("init = %+v", res)
	}
	var withCommand workspace.RepoTree
	for _, repo := range res.Repos {
		if resolved(t, repo.SourceRepo) == resolved(t, configured) {
			withCommand = repo
		}
	}
	if len(res.RepoInstalls) != 1 || res.RepoInstalls[0].Repo != withCommand.Rel ||
		res.RepoInstalls[0].Command != "echo ok > .installed" || res.RepoInstalls[0].Status != "ok" {
		t.Fatalf("repo installs %+v", res.RepoInstalls)
	}
	if _, err := os.Stat(filepath.Join(withCommand.Path, ".installed")); err != nil {
		t.Fatalf("the sibling's command did not run in its worktree: %v", err)
	}
	if !strings.Contains(strings.Join(res.Notices, "\n"), "没认出装依赖命令") {
		t.Fatalf("no notice for the sibling without a lock file: %v", res.Notices)
	}

	// A failing sibling command stops init; --id runs it again.
	cfg.RepoInstallCommands = map[string]string{configured: "exit 3"}
	r.setConfig(cfg)
	c = dialEntry(t, er.entry)
	_, res, _ = readInit(t, c, initRequest("req-2", r.repo, "sibs-fail", ""))
	if res.Status != StatusFailed || !strings.Contains(res.Reason, "兄弟仓库") ||
		len(res.RepoInstalls) != 1 || res.RepoInstalls[0].Status != StatusFailed || res.Skill != "ok" {
		t.Fatalf("init with a failing sibling = %+v", res)
	}
	cfg.RepoInstallCommands = map[string]string{configured: "true"}
	r.setConfig(cfg)
	c = dialEntry(t, er.entry)
	_, res, _ = readInit(t, c, initRequest("req-3", "", "", res.DelegationID))
	if res.Status != "ok" || len(res.RepoInstalls) != 1 || res.RepoInstalls[0].Status != "ok" {
		t.Fatalf("init --id = %+v", res)
	}
}
