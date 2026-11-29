package delegation

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// `delegate open` over the socket: what the main session — the commander —
// is to be started with, for the host login and for a profile, and what is
// refused. It starts nothing itself.

// askOpen asks for open, for a delegation when id is given, and returns the
// answer with the result as it went over the socket.
func askOpen(t *testing.T, e *Entry, requestID, id string) (OpenResult, string) {
	t.Helper()
	c := dialEntry(t, e)
	blob := c.ask(request(CmdOpen, requestID, id))
	var res OpenResult
	decode(t, blob, &res)
	return res, string(blob)
}

// textUnder is everything written under a directory, as one text.
func textUnder(t *testing.T, dir string) string {
	t.Helper()
	var out strings.Builder
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out.WriteString(path)
		out.WriteString("\n")
		out.Write(data)
		out.WriteString("\n")
		return nil
	})
	if err != nil {
		t.Fatalf("read what is under %s: %v", dir, err)
	}
	return out.String()
}

// refuseOpen is what a refused open looks like: the reason and nothing a
// main session could be started with.
func refuseOpen(t *testing.T, er *entryRig, res OpenResult, reason string) {
	t.Helper()
	if res.Command != CmdOpen || res.Status != StatusRefused {
		t.Fatalf("open = %+v; want a refusal saying %q", res, reason)
	}
	if !strings.Contains(res.Reason, reason) {
		t.Errorf("reason = %q, want it to say %q", res.Reason, reason)
	}
	if res.Kind != "" || res.Env != nil || res.Workspace != "" {
		t.Errorf("a refused open says how to start a main session: %+v", res)
	}
	if er.logged("主会话按") {
		t.Error("a refused open was logged as a main session started")
	}
}

// Task 5.11, 5.12. Spec delegation-local-entry requirement "可选：按卡片配置
// 启动主会话" — for the host login the answer is the model alone: nothing of
// an identity is handed out, and what was inherited stays the user's own.
func TestEntryOpenAnswersTheHostLogin(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig
	// Only the commander's row is this command's to read.
	er.setRole(RoleImplementer, func(row *RoleConfig) { row.Model = "" })

	res, raw := askOpen(t, er.entry, "req-1", "")
	if res.Status != "ready" || res.Kind != OpenKindHostLogin || res.Model != "big" || res.Reason != "" {
		t.Fatalf("open = %s", raw)
	}
	if res.Env != nil || strings.Contains(raw, `"env"`) || strings.Contains(raw, "FAKE_") {
		t.Errorf("the host login hands out an environment:\n%s", raw)
	}
	if res.Workspace != "" {
		t.Errorf("open without an id names the workspace %q", res.Workspace)
	}
	// With the id of a delegation, the main session is to run in its workspace.
	res, _ = askOpen(t, er.entry, "req-2", r.id)
	if res.Status != "ready" || res.Kind != OpenKindHostLogin || res.Workspace != r.tree.Path {
		t.Fatalf("open for the delegation = %+v", res)
	}
	if !er.logged("委托：主会话按「host-login」启动（big）") {
		t.Errorf("nothing says the main session was answered: %q", er.logOf())
	}
	assertNoSecret(t, raw+strings.Join(er.logOf(), "\n"))
	if r.count(RoleImplementer)+r.count(RoleReviewer)+r.count(RoleAcceptor) != 0 {
		t.Fatal("open started a model process")
	}
}

// For a profile the answer is the environment a session of that profile is
// started with. It carries the profile's credential, so it goes to the
// command alone: it is in no log and in no record.
func TestEntryOpenAnswersAProfileWithAnEnvironment(t *testing.T) {
	er := newEntryRig(t)
	er.setRole(RoleCommander, func(row *RoleConfig) {
		row.Identity = Identity{Kind: IdentityProfile, ProfileID: profileCommander}
	})
	profile := engineProfile(validConfig().Profiles[RoleCommander])

	res, raw := askOpen(t, er.entry, "req-1", "")
	if res.Status != "ready" || res.Kind != OpenKindEnv || res.Model != "big" {
		t.Fatalf("open = %s", raw)
	}
	want := er.eng.LaunchEnv(engine.LaunchInput{Profile: profile, Model: "big"})
	if len(res.Env) == 0 || len(res.Env) != len(want) {
		t.Fatalf("env = %q, want what a session of the profile is started with", res.Env)
	}
	for name, value := range want {
		if res.Env[name] != value {
			t.Errorf("env has %s=%q, want the profile's", name, res.Env[name])
		}
	}
	if res.Workspace != "" || !er.logged("委托：主会话按「env」启动（big）") {
		t.Errorf("open = %+v, log %q", res, er.logOf())
	}
	// The credential is in the answer alone — never in a log or a record.
	if res.Env[fakeAPIKey] == "" || res.Env[fakeAPIKey] != profile.Vars[fakeAPIKey] {
		t.Errorf("env does not carry the profile's credential under %s", fakeAPIKey)
	}
	assertNoSecret(t, strings.Join(er.logOf(), "\n"), textUnder(t, er.store.Root()))
}

// What cannot be started is refused with the reason. Only the commander's row
// and the main session's own surrounding are looked at.
func TestEntryOpenRefusesWhatItCannotStart(t *testing.T) {
	t.Run("no config", func(t *testing.T) {
		er := newEntryRig(t)
		er.setPullErr(&ConfigError{Kind: ErrDisabled, Message: "这个账号还没有开通委托功能"})
		res, _ := askOpen(t, er.entry, "req-1", "")
		refuseOpen(t, er, res, "拉不到委托配置：这个账号还没有开通委托功能")
	})

	t.Run("a row with an engine this bridge does not know", func(t *testing.T) {
		er := newEntryRig(t)
		er.setRole(RoleCommander, func(row *RoleConfig) { row.Engine = "codex" })
		res, _ := askOpen(t, er.entry, "req-1", "")
		refuseOpen(t, er, res, "指挥者这一行有问题：「指挥者」的引擎是「codex」，这个 bridge 不认识")
	})

	t.Run("an identity of a kind never agreed on", func(t *testing.T) {
		er := newEntryRig(t)
		er.setRole(RoleCommander, func(row *RoleConfig) { row.Identity = Identity{Kind: "weird"} })
		res, _ := askOpen(t, er.entry, "req-1", "")
		refuseOpen(t, er, res, "指挥者这一行有问题：「指挥者」的身份写法不认识")
	})

	t.Run("a profile that is gone", func(t *testing.T) {
		er := newEntryRig(t)
		er.setRole(RoleCommander, func(row *RoleConfig) {
			row.Identity = Identity{Kind: IdentityProfile, ProfileID: "gone"}
		})
		res, _ := askOpen(t, er.entry, "req-1", "")
		refuseOpen(t, er, res, "指挥者选的身份档案在云端已经不存在，请到设置页的「委托」卡片重新选择")
	})

	t.Run("a profile without a credential", func(t *testing.T) {
		er := newEntryRig(t)
		er.setRole(RoleCommander, func(row *RoleConfig) {
			row.Identity = Identity{Kind: IdentityProfile, ProfileID: profileCommander}
		})
		cfg := er.copyConfig()
		cfg.Profiles[RoleCommander] = Profile{ID: profileCommander, Name: "指挥", Env: map[string]string{}}
		er.setConfig(cfg)
		res, _ := askOpen(t, er.entry, "req-1", "")
		refuseOpen(t, er, res, "「指挥者」选的身份档案（指挥）里没有凭据（需要 "+fakeAPIKey+"、"+fakeAuthToken+" 之一）")
	})

	t.Run("settings managed by the organization", func(t *testing.T) {
		er := newEntryRig(t)
		path := er.eng.managedPath
		write := func(text string) {
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		write(`{"env":{"FAKE_MODEL":"chosen-by-the-organization"}}`)
		res, _ := askOpen(t, er.entry, "req-1", "")
		refuseOpen(t, er, res, "delegate open 不能用：里面带着 "+fakeModel)
		if strings.Contains(res.Reason, "chosen-by-the-organization") || !strings.Contains(res.Reason, path) {
			t.Errorf("reason = %q; want the file named and no value", res.Reason)
		}

		// A managed file that cannot be read is just as much in the way.
		write(`{"env": `)
		res, _ = askOpen(t, er.entry, "req-2", "")
		refuseOpen(t, er, res, "delegate open 不能用：读不了")
	})

	t.Run("an id that names nothing", func(t *testing.T) {
		er := newEntryRig(t)
		res, _ := askOpen(t, er.entry, "req-1", "dl-zzzzzz")
		refuseOpen(t, er, res, ErrNotFound.Error())
	})

	t.Run("a recorded workspace that is gone", func(t *testing.T) {
		er := newEntryRig(t)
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
		res, _ := askOpen(t, er.entry, "req-1", id)
		refuseOpen(t, er, res, "这个委托的工作区不能用了：")
	})
}
