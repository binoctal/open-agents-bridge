package delegation

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The gate-check of an edit (ADR 0011): a repository that can delegate asks
// the session how the work is to be done before its code changes. Everything
// the check cannot hold to the rules passes; a refusal names the two ways
// out; a gate turned off on the cloud counts instead of refusing.

// gateRepo makes a repository with the delegate-entry skill installed in it,
// so the gate has something to say about its files.
func gateRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo := t.TempDir()
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	git("init", "-q", "-b", "main")
	git("config", "user.email", "test@example.com")
	git("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "init")
	// The skill: the mark of a repository that can delegate.
	if err := os.MkdirAll(filepath.Join(repo, ".claude", "skills", "delegate-entry"), 0o755); err != nil {
		t.Fatal(err)
	}
	return repo
}

// gateOpts are the options of a check against one configuration directory.
func gateOpts(t *testing.T, configDir string) GateCheckOptions {
	t.Helper()
	return GateCheckOptions{ConfigDir: configDir, ClaudeConfigDir: filepath.Join(configDir, "claude")}
}

// editOf is the hook input of one edit of a file.
func editOf(session, cwd, file string) GateCheckInput {
	return GateCheckInput{SessionID: session, Cwd: cwd, ToolName: "Edit",
		ToolInput: map[string]any{"file_path": file}}
}

func TestGateCheckAllowsWhatTheGateDoesNotGuard(t *testing.T) {
	repo := gateRepo(t)
	configDir := t.TempDir()
	opt := gateOpts(t, configDir)

	cases := []struct {
		name string
		in   GateCheckInput
	}{
		{"markdown", editOf("", repo, filepath.Join(repo, "NOTES.md"))},
		{"the Claude configuration", editOf("", repo, filepath.Join(opt.ClaudeConfigDir, "settings.json"))},
		{"a file outside any repository", editOf("", repo, filepath.Join(configDir, "plain", "main.go"))},
		{"a tool call that names no file", GateCheckInput{SessionID: "s", Cwd: repo, ToolName: "Edit", ToolInput: map[string]any{}}},
	}
	for _, c := range cases {
		if v := GateCheck(c.in, opt); !v.Allow || v.Deny != "" || v.Problem != "" || v.Counted {
			t.Errorf("%s: verdict = %+v, want a plain pass", c.name, v)
		}
	}

	// A repository without the skill cannot delegate: the gate says nothing.
	bare := t.TempDir()
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = bare
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	git("init", "-q", "-b", "main")
	if v := GateCheck(editOf("", bare, filepath.Join(bare, "main.go")), opt); !v.Allow {
		t.Errorf("a repository without the skill: verdict = %+v, want a pass", v)
	}
}

// A file inside the workspace of a delegation passes, and so does the edit of
// a session that made a delegation of the repository.
func TestGateCheckAllowsDelegatedWork(t *testing.T) {
	repo := gateRepo(t)
	configDir := t.TempDir()
	opt := gateOpts(t, configDir)
	store := NewStore(configDir)
	workspace := filepath.Join(configDir, "wt", "demo")
	if err := store.Create(Delegation{ID: "dl-a1b2c3", Name: "demo", SourceRepo: repo,
		Workspace: workspace, Root: workspace, CommanderSessions: []string{"sess-1"}}); err != nil {
		t.Fatal(err)
	}

	// Inside the delegation's workspace.
	if v := GateCheck(editOf("", repo, filepath.Join(workspace, "app", "main.go")), opt); !v.Allow || v.Problem != "" {
		t.Fatalf("an edit in the workspace: verdict = %+v", v)
	}
	// The session that made the delegation, editing the source repository.
	if v := GateCheck(editOf("sess-1", repo, filepath.Join(repo, "main.go")), opt); !v.Allow {
		t.Fatalf("the commander session: verdict = %+v", v)
	}
	// Another session, another repository: still refused below.
	if v := GateCheck(editOf("sess-2", repo, filepath.Join(repo, "main.go")), opt); v.Allow {
		t.Fatalf("another session: verdict = %+v, want a refusal", v)
	}
}

// A session that recorded a self-decision for the repository edits freely.
func TestGateCheckAllowsASelfDecision(t *testing.T) {
	repo := gateRepo(t)
	configDir := t.TempDir()
	opt := gateOpts(t, configDir)
	if _, err := RecordSelfDecision(configDir, "sess-1", repo, "small", "改一行注释"); err != nil {
		t.Fatal(err)
	}
	if v := GateCheck(editOf("sess-1", repo, filepath.Join(repo, "main.go")), opt); !v.Allow {
		t.Fatalf("verdict = %+v, want a pass", v)
	}
	// The decision holds for this session alone.
	if v := GateCheck(editOf("sess-2", repo, filepath.Join(repo, "main.go")), opt); v.Allow {
		t.Fatalf("another session: verdict = %+v, want a refusal", v)
	}
	// And only with a session id: a record without one opens nothing.
	if _, err := RecordSelfDecision(configDir, "", repo, "small", "没有会话"); err == nil {
		t.Fatal("a decision without a session was recorded")
	}
}

// The refusal names the two ways out and the repository.
func TestGateCheckRefusesWithTheTwoWaysOut(t *testing.T) {
	repo := gateRepo(t)
	opt := gateOpts(t, t.TempDir())
	v := GateCheck(editOf("sess-9", repo, filepath.Join(repo, "main.go")), opt)
	if v.Allow || v.Counted || v.Problem != "" {
		t.Fatalf("verdict = %+v, want a refusal", v)
	}
	for _, want := range []string{"delegate init", "delegate decide --self", "delegate_decide", repo} {
		if !strings.Contains(v.Deny, want) {
			t.Errorf("deny %q does not say %q", v.Deny, want)
		}
	}
}

// With the gate off on the cloud, an undeclared edit is counted under
// (date, project), not refused.
func TestGateCheckCountsWhenTheGateIsOff(t *testing.T) {
	repo := gateRepo(t)
	configDir := t.TempDir()
	opt := gateOpts(t, configDir)
	if err := WriteGateEnabled(configDir, false); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 5, 9, 30, 0, 0, time.UTC)
	opt.Now = func() time.Time { return now }
	v := GateCheck(editOf("sess-1", repo, filepath.Join(repo, "main.go")), opt)
	if !v.Allow || !v.Counted {
		t.Fatalf("verdict = %+v, want a counted pass", v)
	}
	rows, err := GateEventRows(configDir)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %v %v", rows, err)
	}
	want := GateEventRow{Date: "2026-12-05", Project: filepath.Base(repo), UndeclaredEdits: 1}
	if rows[0] != want {
		t.Fatalf("row = %+v, want %+v", rows[0], want)
	}
	// Without a cache the gate is on: the default of the setting itself.
	other := GateCheckOptions{ConfigDir: t.TempDir(), ClaudeConfigDir: opt.ClaudeConfigDir, Now: opt.Now}
	if v := GateCheck(editOf("s", repo, filepath.Join(repo, "main.go")), other); v.Allow {
		t.Fatalf("no cache: verdict = %+v, want the gate's own default (on)", v)
	}
}

// A check that itself fails allows the edit and says why: the gate never
// stands in the way of the work by being broken.
func TestGateCheckAllowsWhenItCannotReadTheStore(t *testing.T) {
	repo := gateRepo(t)
	// A configuration directory that cannot be read: a file where the
	// delegations directory belongs.
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	v := GateCheck(editOf("s", repo, filepath.Join(repo, "main.go")), GateCheckOptions{ConfigDir: blocked})
	if !v.Allow || v.Problem == "" {
		t.Fatalf("verdict = %+v, want a pass with the trouble said", v)
	}
}

// A git that cannot be run at all is a trouble to log, not a refusal; a
// directory that is no repository is neither (nothing the gate guards).
func TestGateCheckAllowsWhenGitItselfFails(t *testing.T) {
	repo := gateRepo(t)
	opt := gateOpts(t, t.TempDir())
	// No git to be found: every invocation fails outright.
	path := os.Getenv("PATH")
	t.Setenv("PATH", "")
	v := GateCheck(editOf("s", repo, filepath.Join(repo, "main.go")), opt)
	if !v.Allow || v.Problem == "" {
		t.Fatalf("verdict = %+v, want a pass that says git itself failed", v)
	}
	if !strings.Contains(v.Problem, "git") {
		t.Fatalf("problem %q does not name git", v.Problem)
	}
	// A plain directory with a PATH again: no repository, no trouble logged.
	t.Setenv("PATH", path)
	plain := t.TempDir()
	v = GateCheck(editOf("s", plain, filepath.Join(plain, "main.go")), opt)
	if !v.Allow || v.Problem != "" {
		t.Fatalf("outside any repository: verdict = %+v, want a plain pass", v)
	}
}

// A repository reached through a symbolic link is still that repository: a
// delegation recorded under one spelling of the root covers the session under
// the other spelling too, or a session that had delegated would be refused.
func TestGateCheckMatchesARepoThroughASymlink(t *testing.T) {
	repo := gateRepo(t)
	link := filepath.Join(t.TempDir(), "link-to-repo")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	configDir := t.TempDir()
	opt := gateOpts(t, configDir)
	store := NewStore(configDir)
	// The delegation was recorded through the link.
	if err := store.Create(Delegation{ID: "dl-l1n2k3", Name: "linked", SourceRepo: link,
		Workspace: filepath.Join(configDir, "wt", "linked"), Root: filepath.Join(configDir, "wt", "linked"),
		CommanderSessions: []string{"sess-1"}}); err != nil {
		t.Fatal(err)
	}
	// The session edits the repository by its real path.
	if v := GateCheck(editOf("sess-1", repo, filepath.Join(repo, "main.go")), opt); !v.Allow {
		t.Fatalf("the real path after a linked delegation: verdict = %+v, want a pass", v)
	}
	// A self-decision recorded through the link opens the real path the same
	// way: the file is written by hand so the link's spelling is kept.
	decision := []SelfDecision{{ID: "sd-aaa111", SessionID: "sess-2", Repo: link, Kind: "small", Reason: "x",
		At: time.Now()}}
	blob, err := json.MarshalIndent(decision, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, selfDecisionsFile), append(blob, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if v := GateCheck(editOf("sess-2", repo, filepath.Join(repo, "main.go")), opt); !v.Allow {
		t.Fatalf("the real path after a linked self-decision: verdict = %+v, want a pass", v)
	}
}

// The counts survive hooks running at once: every hook is its own process, so
// the read-modify-write is guarded by a lock across them, and a reader never
// sees half a file while they run.
func TestCountUndeclaredEditSurvivesConcurrency(t *testing.T) {
	configDir := t.TempDir()
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	const writers = 8
	const perWriter = 25
	var wg sync.WaitGroup
	stopReads := make(chan struct{})
	var readErr atomic.Value
	// A reader all the while: whatever it sees must be a whole file.
	go func() {
		for {
			select {
			case <-stopReads:
				return
			default:
			}
			if _, err := GateEventRows(configDir); err != nil {
				readErr.Store(err)
				return
			}
			runtime.Gosched()
		}
	}()
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				if err := CountUndeclaredEdit(configDir, "acme/app", at); err != nil {
					t.Errorf("count: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(stopReads)
	if err, _ := readErr.Load().(error); err != nil {
		t.Fatalf("a reader saw a broken file: %v", err)
	}
	rows, err := GateEventRows(configDir)
	if err != nil {
		t.Fatal(err)
	}
	want := writers * perWriter
	if len(rows) != 1 || rows[0].UndeclaredEdits != want {
		t.Fatalf("rows = %+v, want one row of %d", rows, want)
	}
}
