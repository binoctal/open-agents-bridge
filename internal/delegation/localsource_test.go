package delegation

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// localFake is the fake engine with local config sources (ADR 0005).
type localFake struct {
	*fakeEngine
	snapshot []byte
	problems map[string]string
	// copied is what CopyLocalSettings says; "" is "none".
	copied  string
	refresh []bool
}

func (l *localFake) GlobalSnapshot() ([]byte, error) { return l.snapshot, nil }
func (l *localFake) LocalSourceProblem(source, _ string, _ []byte) string {
	return l.problems[source]
}
func (l *localFake) PrepareLocalConfig(_, _ string, _ []byte, _ string) error { return nil }
func (l *localFake) CopyLocalSettings(_, _ string, overwrite bool) (string, string, error) {
	l.refresh = append(l.refresh, overwrite)
	if l.copied == "" {
		return "none", "local.json", nil
	}
	return l.copied, "local.json", nil
}

var _ engine.LocalSources = (*localFake)(nil)

func withSource(s Settings, role, kind, model string) Settings {
	row := s.Roles[role]
	row.Identity, row.Model = Identity{Kind: kind}, model
	s.Roles[role] = row
	return s
}

func TestCheckSettingsLocalSources(t *testing.T) {
	plain := newFakeEngine(t)
	local := &localFake{fakeEngine: newFakeEngine(t)}

	// A delegated role of an engine with local sources may follow its config.
	s := withSource(validSettings(), RoleImplementer, IdentityProject, "")
	s = withSource(s, RoleReviewer, IdentityGlobal, "")
	if problems := CheckSettings(s, registryOf(local)); len(problems) != 0 {
		t.Fatalf("local sources with no model must pass: %+v", problems)
	}
	// A profile row still needs a model.
	s = withSource(validSettings(), RoleAcceptor, IdentityProfile, "")
	if problems := CheckSettings(s, registryOf(local)); len(problems) == 0 {
		t.Fatal("a profile row without a model must be refused")
	}
	// An engine without local sources cannot carry them.
	s = withSource(validSettings(), RoleImplementer, IdentityGlobal, "glm-x")
	problems := CheckSettings(s, registryOf(plain))
	if len(problems) != 1 || problems[0].Field != "roles.implementer.identity" || !strings.Contains(problems[0].Reason, "只能用身份档案") {
		t.Fatalf("engine without local sources: %+v", problems)
	}
	// The commander is never a local source: it is the main session.
	s = withSource(validSettings(), RoleCommander, IdentityProject, "big")
	problems = CheckSettings(s, registryOf(local))
	if len(problems) != 1 || problems[0].Field != "roles.commander.identity" {
		t.Fatalf("commander with a local source: %+v", problems)
	}
}

func TestLocalSourceProblems(t *testing.T) {
	local := &localFake{fakeEngine: newFakeEngine(t), problems: map[string]string{IdentityProject: "项目配置里没有平台地址"}}
	cfg := validConfig()
	cfg.Settings = withSource(cfg.Settings, RoleReviewer, IdentityProject, "")
	cfg.Settings = withSource(cfg.Settings, RoleAcceptor, IdentityGlobal, "")
	engines := map[string]engine.Engine{RoleImplementer: local, RoleReviewer: local, RoleAcceptor: local}
	got := LocalSourceProblems(cfg, engines, "/ws")
	if len(got) != 1 || !strings.Contains(got[0], "评审") || !strings.Contains(got[0], "项目配置里没有平台地址") {
		t.Fatalf("problems = %q, want the reviewer's alone", got)
	}
	// An engine without local sources is named, not skipped.
	plain := newFakeEngine(t)
	got = LocalSourceProblems(cfg, map[string]engine.Engine{RoleReviewer: plain}, "/ws")
	if len(got) != 1 || !strings.Contains(got[0], "不支持项目配置") {
		t.Fatalf("problems = %q", got)
	}
}

func TestLocalSourceModels(t *testing.T) {
	local := &localFake{fakeEngine: newFakeEngine(t)}
	cfg := validConfig()
	cfg.Project = "acme/shop"
	cfg.Settings = withSource(cfg.Settings, RoleImplementer, IdentityGlobal, "")

	list := (&ModelCache{}).List(context.Background(), local, cfg, RoleImplementer, nil)
	if !list.Unverified || list.Note != ModelListLocalSource {
		t.Fatalf("list = %+v, want no list asked for", list)
	}
	if problem := CheckModel(local, "", ModelList{Models: []string{"a"}, Total: 1}); problem != "" {
		t.Fatalf("no configured model is nothing to check: %q", problem)
	}

	// The key of a local source follows the project: the session of one
	// project is not continued under another.
	k1, ok1 := RoleKey(cfg, local, RoleImplementer)
	other := validConfig()
	other.Project = "acme/blog"
	other.Settings = cfg.Settings
	k2, ok2 := RoleKey(other, local, RoleImplementer)
	if !ok1 || !ok2 || k1 == k2 {
		t.Fatalf("keys %q/%v %q/%v must exist and differ by project", k1, ok1, k2, ok2)
	}
}

func TestPullConfigAsksForTheProject(t *testing.T) {
	g := &fakeGetter{body: []byte(goodConfigBody), status: 200}
	if _, err := PullConfig(context.Background(), g, "acme/shop & co"); err != nil {
		t.Fatal(err)
	}
	if want := ConfigPath + "?project=acme%2Fshop+%26+co"; len(g.paths) != 1 || g.paths[0] != want {
		t.Fatalf("asked %v, want %s", g.paths, want)
	}
}

func TestStatCarriesExploreAndVerify(t *testing.T) {
	_, d := statsRig(t)
	at := time.Now()
	run := Run{DelegationID: d.ID, Number: 1, Role: RoleImplementer, Status: StatusCompleted, Finished: true, StartedAt: &at, EndedAt: &at}

	st, _ := StatFromRun(d, run)
	if st.Explore || st.VerifyExitCode != nil {
		t.Fatalf("a plain round: %+v", st)
	}
	run.Explore = true
	run.Verify = &VerifyResult{ExitCode: 2}
	st, _ = StatFromRun(d, run)
	if !st.Explore || st.VerifyExitCode == nil || *st.VerifyExitCode != 2 {
		t.Fatalf("explore + verify 2: %+v", st)
	}
	// Out of the API's range is "did not run to an exit".
	run.Verify = &VerifyResult{ExitCode: 300}
	if st, _ = StatFromRun(d, run); *st.VerifyExitCode != -1 {
		t.Fatalf("exit 300 sent as %d, want -1", *st.VerifyExitCode)
	}
}

func TestRedactorKeepsEachValueOnce(t *testing.T) {
	r := NewRedactor([]string{"secret-1", "secret-1", "secret-2"})
	if len(r.values) != 2 {
		t.Fatalf("values = %q", r.values)
	}
}

func localEntryRig(t *testing.T, local *localFake) *entryRig {
	t.Helper()
	er := newEntryRigWith(t, func(_ *rig, o *Options, entry *EntryOptions) {
		o.Engines = registryOf(local)
		entry.Engines = registryOf(local)
	})
	er.installCommand("true")
	return er
}

// ADR 0004/0005: init copies the source's local settings, keeps the copy out
// of git, and refuses a local source with no platform or credentials.
func TestEntryInitCopiesLocalSettingsAndChecksLocalSources(t *testing.T) {
	local := &localFake{fakeEngine: newFakeEngine(t), copied: "copied"}
	er := localEntryRig(t, local)
	_, res, _ := readInit(t, dialEntry(t, er.entry), initRequest("req-1", er.repo, "web", ""))
	if res.Status != "ok" || res.LocalSettings != "copied" {
		t.Fatalf("init = %+v", res)
	}
	exclude := mustGit(t, er.rig, res.Workspace, "rev-parse", "--path-format=absolute", "--git-common-dir")
	data, err := os.ReadFile(filepath.Join(exclude, "info", "exclude"))
	if err != nil || !strings.Contains(string(data), "\n/local.json\n") {
		t.Fatalf("info/exclude = %q, %v; want the copy kept out of git", data, err)
	}

	// --refresh copies again over the copy.
	again := initRequest("req-2", "", "", res.DelegationID)
	again.Refresh = true
	if _, got, _ := readInit(t, dialEntry(t, er.entry), again); got.Status != "ok" {
		t.Fatalf("init --id --refresh = %+v", got)
	}
	if n := len(local.refresh); n < 2 || local.refresh[0] || !local.refresh[n-1] {
		t.Fatalf("overwrite per copy = %v; want false then true", local.refresh)
	}

	// A role on the project source without credentials stops init, after
	// the workspace is made.
	local.problems = map[string]string{IdentityProject: "项目配置里没有平台地址或凭据"}
	er.setRole(RoleReviewer, func(row *RoleConfig) { row.Identity, row.Model = Identity{Kind: IdentityProject}, "" })
	_, res, _ = readInit(t, dialEntry(t, er.entry), initRequest("req-3", er.repo, "api", ""))
	if res.Status != StatusFailed || res.DelegationID == "" || !strings.Contains(res.Reason, "「评审者」项目配置里没有平台地址或凭据") {
		t.Fatalf("init = %+v", res)
	}
}
