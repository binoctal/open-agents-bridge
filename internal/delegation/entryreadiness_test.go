package delegation

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// `delegate status` without --id over the socket: the readiness report —
// whether a round could start now, what stands in the way, what is only worth
// knowing, and what to do next.

// askReadiness asks for the report, with changes to the request, and returns
// it with the result as it went over the socket.
func askReadiness(t *testing.T, e *Entry, requestID string, changes ...func(*EntryRequest)) (Readiness, string) {
	t.Helper()
	c := dialEntry(t, e)
	req := request(CmdStatus, requestID, "")
	for _, change := range changes {
		change(&req)
	}
	blob := c.ask(req)
	var res Readiness
	decode(t, blob, &res)
	return res, string(blob)
}

// onlyProblem is the one problem of a report in which one check alone failed.
func onlyProblem(t *testing.T, res Readiness, check string) ReadinessProblem {
	t.Helper()
	if len(res.Problems) != 1 {
		t.Fatalf("problems = %+v; want one, of the %s check", res.Problems, check)
	}
	p := res.Problems[0]
	if p.Check != check {
		t.Fatalf("the problem is of the %s check, want %s: %+v", p.Check, check, p)
	}
	for name, ok := range res.Checks {
		if ok != (name != check) {
			t.Errorf("check %s = %v; want only %s to fail", name, ok, check)
		}
	}
	if res.Ready {
		t.Error("the report says ready although a check failed")
	}
	if !strings.Contains(res.Next, "problems") {
		t.Errorf("next %q does not send the user to the problems", res.Next)
	}
	return p
}

// sameModels tells whether two model entries of a report are the same.
func sameModels(got, want RoleModels) bool {
	return got.Configured == want.Configured && got.Available == want.Available && got.Listed == want.Listed &&
		got.Total == want.Total && got.Note == want.Note && sameList(got.Models, want.Models...)
}

// listedEngine is the stand-in engine whose platforms have a model list: one
// per profile.
type listedEngine struct {
	*fakeEngine
	offer map[string][]string
}

func (e listedEngine) ListModels(_ context.Context, p engine.Profile, _ http.RoundTripper) ([]string, error) {
	return append([]string(nil), e.offer[p.ID]...), nil
}

// Task 6.6, 8.x. Spec delegation-local-entry requirement "提供就绪检查" —
// with everything in place the report names six checks that pass, says why a
// platform's models are not listed, lists the delegations, and names the next
// step. It starts no model process.
func TestEntryReadinessSaysAllIsReady(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig

	res, raw := askReadiness(t, er.entry, "req-1")
	if res.Command != CmdStatus || !res.Ready {
		t.Fatalf("the report is not ready:\n%s", raw)
	}
	if len(res.Checks) != len(ReadinessChecks) {
		t.Fatalf("the report has %d checks, want %d: %v", len(res.Checks), len(ReadinessChecks), res.Checks)
	}
	for _, check := range ReadinessChecks {
		if !res.Checks[check] {
			t.Errorf("check %s failed on a rig where nothing is wrong", check)
		}
	}
	if len(res.Problems) != 0 || res.Problems == nil || len(res.Notices) != 0 || res.Notices == nil {
		t.Fatalf("problems = %q, notices = %q; want empty lists", res.Problems, res.Notices)
	}
	if res.Commander != "指挥者：本机登录，模型 big" {
		t.Errorf("commander = %q", res.Commander)
	}

	// The stand-in has no model list: that is said, and is no problem.
	if len(res.Models) != len(DelegatedRoles) {
		t.Fatalf("models = %+v; want one entry per delegated role", res.Models)
	}
	for role, configured := range map[string]string{RoleImplementer: "glm-x", RoleReviewer: "opus", RoleAcceptor: "sonnet"} {
		want := RoleModels{Configured: configured, Available: true, Models: []string{}, Note: ModelListUnavailable}
		if got := res.Models[role]; !sameModels(got, want) {
			t.Errorf("models of %s = %+v, want %+v", role, got, want)
		}
	}
	// Each role's platform was asked once.
	if got := er.eng.askedProfiles(); !sameList(got, profileImplementer, profileReviewer, profileAcceptor) {
		t.Errorf("the platforms asked for their model lists: %q", got)
	}

	// The delegations that exist, and what to do next.
	if len(res.Delegations) != 1 {
		t.Fatalf("delegations = %+v; want the rig's", res.Delegations)
	}
	if got := res.Delegations[0]; got.DelegationID != r.id || got.Name != "demo" || got.Workspace != r.tree.Path ||
		got.Branch != r.tree.Branch || got.Rounds != 0 || got.Running != 0 {
		t.Errorf("the delegation is listed as %+v", got)
	}
	if !strings.Contains(res.Next, "delegate start --id <编号> --message -") || !strings.Contains(res.Next, "delegations") {
		t.Errorf("next = %q", res.Next)
	}
	// Lists are lists in the JSON as well: a command never reads null.
	for _, want := range []string{`"ready":true`, `"problems":[]`, `"notices":[]`, `"delegations":[`, `"models":{`, `"commander":`} {
		if !strings.Contains(raw, want) {
			t.Errorf("the result JSON does not hold %s:\n%s", want, raw)
		}
	}
	if r.count(RoleImplementer)+r.count(RoleReviewer)+r.count(RoleAcceptor) != 0 {
		t.Fatal("the readiness check started a model process")
	}
	assertNoSecret(t, raw)

	// Once a round ran it is counted. A second report asks the platforms
	// nothing more: the lists of a configuration are read once.
	runRound(t, er, "first")
	asked := er.eng.listCalls.Load()
	again, _ := askReadiness(t, er.entry, "req-2")
	if len(again.Delegations) != 1 || again.Delegations[0].Rounds != 1 || again.Delegations[0].Running != 0 {
		t.Fatalf("after a round the delegation is listed as %+v", again.Delegations)
	}
	if got := er.eng.listCalls.Load(); got != asked {
		t.Errorf("a second report asked for model lists again: %d calls, want %d", got, asked)
	}
}

// A config that cannot be pulled does not end the report. Whose doing it is
// decides the check that fails and what the user is told to do: the cloud's,
// or what was saved in the settings.
func TestEntryReadinessBlamesTheCloudOrTheConfig(t *testing.T) {
	const message = "云端说了什么，这里照原样说"
	for _, c := range []struct{ name, kind, check, hint string }{
		{"the cloud cannot be reached", ErrUnreachable, CheckCloud, hintCloud},
		{"the cloud does not know the route", ErrUnsupported, CheckCloud, hintCloud},
		{"the account is not enabled", ErrDisabled, CheckCloud, hintCloud},
		{"the cloud answers with an error", ErrCloudError, CheckCloud, hintCloud},
		{"nothing was saved", ErrNotConfigured, CheckConfig, hintSettings},
		{"a profile is gone", ErrProfileMissing, CheckConfig, hintSettings},
		{"the config cannot be read", ErrInvalid, CheckConfig, hintSettings},
	} {
		t.Run(c.name, func(t *testing.T) {
			er := newEntryRig(t)
			er.setPullErr(&ConfigError{Kind: c.kind, Message: message})
			res, raw := askReadiness(t, er.entry, "req-1")
			p := onlyProblem(t, res, c.check)
			if p.Message != message || len(p.Names) != 0 || p.Hint != c.hint {
				t.Errorf("problem = %+v; want the pull's message and the hint %q", p, c.hint)
			}
			// Nothing is read from a config that is not there.
			if len(res.Models) != 0 || res.Commander != "" || len(res.Notices) != 0 {
				t.Errorf("the report reads a config it could not pull: %+v", res)
			}
			if er.eng.listCalls.Load() != 0 {
				t.Error("a platform was asked for its model list without a config")
			}
			// The delegations are this computer's own: they are listed all the same.
			if len(res.Delegations) != 1 || res.Delegations[0].DelegationID != er.id {
				t.Errorf("delegations = %+v; want the rig's", res.Delegations)
			}
			assertNoSecret(t, raw)
		})
	}
}

// What is wrong on this computer is said to be: the bridge's own
// environment, settings managed by the organization, a toolchain that cannot
// run the engine. A value never appears — a variable is named by its name.
func TestEntryReadinessNamesWhatIsWrongOnThisComputer(t *testing.T) {
	t.Run("a variable in the bridge's own environment", func(t *testing.T) {
		er := newEntryRig(t)
		e := er.listen(t, "tainted", func(o *EntryOptions) {
			o.ProcessEnv = append(er.processEnv(), fakeAPIKey+"=planted-value")
		})
		res, raw := askReadiness(t, e, "req-1")
		p := onlyProblem(t, res, CheckProcessEnv)
		if p.Message != "bridge 进程环境里带着不该有的变量（"+fakeAPIKey+"）。请在不带这些变量的终端里重启 bridge" {
			t.Errorf("message = %q", p.Message)
		}
		if !sameList(p.Names, fakeAPIKey) || p.Hint != hintProcessEnv {
			t.Errorf("problem = %+v; want the name %s and the hint to restart the bridge", p, fakeAPIKey)
		}
		if strings.Contains(raw, "planted-value") {
			t.Errorf("the value of the variable is in the report:\n%s", raw)
		}
		assertNoSecret(t, raw)
	})

	t.Run("settings managed by the organization", func(t *testing.T) {
		er := newEntryRig(t)
		write := func(text string) {
			if err := os.WriteFile(er.eng.managedPath, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		write(`{"env":{"FAKE_MODEL":"chosen-by-the-organization","FAKE_API_KEY":""}}`)
		res, raw := askReadiness(t, er.entry, "req-1")
		p := onlyProblem(t, res, CheckManagedConfig)
		if p.Message != managedHeadline+"（托管配置里带着 "+fakeModel+"）" {
			t.Errorf("message = %q", p.Message)
		}
		if !sameList(p.Names, fakeModel) || p.Hint != hintManaged {
			t.Errorf("problem = %+v; want the key %s and the hint about the administrator", p, fakeModel)
		}
		if strings.Contains(raw, "chosen-by-the-organization") {
			t.Errorf("a value of the managed settings is in the report:\n%s", raw)
		}
		assertNoSecret(t, raw)

		// A managed file that cannot be read is just as much in the way.
		write(`{"env": `)
		other := er.listen(t, "unreadable", func(o *EntryOptions) { o.ProcessEnv = er.processEnv() })
		res, _ = askReadiness(t, other, "req-1")
		p = onlyProblem(t, res, CheckManagedConfig)
		if p.Message != managedHeadline+"（托管配置读不了："+er.eng.managedPath+"）" || p.Hint != hintManaged {
			t.Errorf("problem = %+v; want the file named and the hint about the administrator", p)
		}
		if !sameList(p.Names, er.eng.managedPath) {
			t.Errorf("names = %q; want the path of the file", p.Names)
		}
	})

	t.Run("a toolchain that cannot run the engine", func(t *testing.T) {
		er := newEntryRig(t)
		const issue = "Claude Code 的适配器需要 node 22 以上；PATH 里是 18"
		e := er.listen(t, "old-node", func(o *EntryOptions) {
			o.Engines = registryOf(toolchainEngine{er.eng, issue})
		})
		res, _ := askReadiness(t, e, "req-1")
		p := onlyProblem(t, res, CheckToolchain)
		if p.Message != issue || p.Hint != hintToolchain || len(p.Names) != 0 {
			t.Errorf("problem = %+v; want the engine's sentence and the hint to restart the bridge", p)
		}
	})
}

// Task 6.6. A platform that has a model list is read, and the configured
// model is looked up in it. One that is not offered is a config problem,
// named for its role.
func TestEntryReadinessChecksTheConfiguredModelsAgainstThePlatform(t *testing.T) {
	er := newEntryRig(t)
	e := er.listen(t, "listed", func(o *EntryOptions) {
		o.Engines = registryOf(listedEngine{er.eng, map[string][]string{
			profileImplementer: {"fake-big-2", "glm-x", "fake-big-1"},
			profileReviewer:    {"opus", "sonnet"},
			profileAcceptor:    {"sonnet"},
		}})
	})
	res, raw := askReadiness(t, e, "req-1")
	if !res.Ready || len(res.Problems) != 0 {
		t.Fatalf("the report is not ready although every model is offered:\n%s", raw)
	}
	want := RoleModels{Configured: "glm-x", Available: true, Listed: true, Total: 3, Models: []string{"fake-big-1", "fake-big-2", "glm-x"}}
	if got := res.Models[RoleImplementer]; !sameModels(got, want) {
		t.Errorf("models of the implementer = %+v, want %+v", got, want)
	}
	if got := res.Models[RoleAcceptor]; got.Total != 1 || !sameList(got.Models, "sonnet") || got.Note != "" {
		t.Errorf("models of the acceptor = %+v", got)
	}

	// A model the platform does not offer.
	er.setRoleModel(RoleAcceptor, "haiku")
	res, raw = askReadiness(t, e, "req-2")
	p := onlyProblem(t, res, CheckConfig)
	if p.Message != "「验收者」配置的模型「haiku」不在这个平台的模型清单里。清单里有：sonnet。请到网页的「委托」页改成其中一个" ||
		p.Hint != hintSettings {
		t.Errorf("problem = %+v", p)
	}
	if got := res.Models[RoleAcceptor]; !got.Listed || got.Available || got.Configured != "haiku" {
		t.Errorf("models of the acceptor = %+v; want the list, and the model not available", got)
	}
	assertNoSecret(t, raw)
}

// A row that cannot run a round is a config problem, named for its role.
func TestEntryReadinessNamesTheRowThatCannotRun(t *testing.T) {
	t.Run("a profile without a credential", func(t *testing.T) {
		er := newEntryRig(t)
		cfg := er.copyConfig()
		p := cfg.Profiles[RoleImplementer]
		p.Env = map[string]string{fakeBaseURL: fakeThirdParty}
		cfg.Profiles[RoleImplementer] = p
		er.setConfig(cfg)
		res, raw := askReadiness(t, er.entry, "req-1")
		got := onlyProblem(t, res, CheckConfig)
		if got.Message != "「执行者」选的身份档案（GLM）里没有凭据（需要 "+fakeAPIKey+"、"+fakeAuthToken+" 之一）" ||
			got.Hint != hintSettings {
			t.Errorf("problem = %+v", got)
		}
		assertNoSecret(t, raw)
	})

	t.Run("an engine this bridge does not know", func(t *testing.T) {
		er := newEntryRig(t)
		er.setRole(RoleReviewer, func(row *RoleConfig) { row.Engine = "codex" })
		res, _ := askReadiness(t, er.entry, "req-1")
		got := onlyProblem(t, res, CheckConfig)
		if got.Message != "roles.reviewer.engine：「评审者」的引擎是「codex」，这个 bridge 不认识" || got.Hint != hintSettings {
			t.Errorf("problem = %+v", got)
		}
		if note := res.Models[RoleReviewer].Note; note != "这个 bridge 不认识「codex」这个引擎" {
			t.Errorf("models of the reviewer = %+v; want a note about the engine", res.Models[RoleReviewer])
		}
	})
}

// The commander row and where the main session sits are the user's own
// choice: they inform, and only the rounds and `delegate open` act on them.
// The report stays ready.
func TestEntryReadinessInformsAboutTheCommander(t *testing.T) {
	er := newEntryRig(t)
	er.setRole(RoleCommander, func(row *RoleConfig) { row.Model = "" })

	res, raw := askReadiness(t, er.entry, "req-1", func(req *EntryRequest) { req.CommanderHost = "gateway.example" })
	if !res.Ready || len(res.Problems) != 0 {
		t.Fatalf("a notice about the commander keeps the report from being ready:\n%s", raw)
	}
	for _, want := range []string{
		"指挥者这一行有问题，只影响 open-agents-bridge delegate open，不影响委托的轮次 — roles.commander.model：「指挥者」的模型是空的",
		"指挥者配置的是「本机登录」，但当前命令的环境里带着接口地址（主机 gateway.example）。" +
			"想让两者一致，可以用 `open-agents-bridge delegate open` 启动主会话",
	} {
		if !hasLine(res.Notices, want) {
			t.Errorf("notices %q do not say %q", res.Notices, want)
		}
	}
	if !hasLine(res.Notices, "现在运行 delegate start 或 delegate send --role implementer 会被拒绝：") ||
		!hasLine(res.Notices, "接口地址 gateway.example") {
		t.Errorf("notices %q do not say that a round would be refused, and why", res.Notices)
	}
	assertNoSecret(t, raw)
}

// The readiness check applies the same model rule as a round: another model
// on the executor's platform is fine; the same model, or one that cannot be
// read, is warned about before the round is asked for.
func TestEntryReadinessComparesModelsOnTheSamePlatform(t *testing.T) {
	cases := []struct {
		name              string
		commanderModel    string
		commanderAlias    string
		commanderVariable string
		warning           string
	}{
		{"another model does not warn", "glm-y", "", "", ""},
		{"the same model warns", "glm-x", "", "", "模型也相同"},
		{"a model that cannot be read warns", "", "", "", "读不到主会话的模型"},
		{"an alias whose variable cannot be read warns", "", "sonnet", "ANTHROPIC_DEFAULT_SONNET_MODEL", "主会话的模型是别名 sonnet"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			er := newEntryRig(t)
			res, _ := askReadiness(t, er.entry, "req-1", func(req *EntryRequest) {
				req.CommanderHost = "gateway.example"
				req.CommanderModel = tc.commanderModel
				req.CommanderModelAlias = tc.commanderAlias
				req.CommanderModelAliasVariable = tc.commanderVariable
			})
			warned := ""
			for _, line := range res.Notices {
				if strings.Contains(line, "现在运行 delegate start 或 delegate send --role implementer 会被拒绝：") {
					warned = line
				}
			}
			if tc.warning == "" {
				if warned != "" {
					t.Fatalf("a different model got the round refusal notice: %q", warned)
				}
				return
			}
			if !strings.Contains(warned, tc.warning) {
				t.Fatalf("notice %q does not say %q; notices %q", warned, tc.warning, res.Notices)
			}
		})
	}
}

// With no delegation yet, the next step is to make one.
func TestEntryReadinessWithoutADelegationSaysToMakeOne(t *testing.T) {
	er := newEntryRig(t)
	e := er.listen(t, "empty", func(o *EntryOptions) { o.Records = NewStore(t.TempDir()) })
	res, raw := askReadiness(t, e, "req-1")
	if !res.Ready {
		t.Fatalf("the report is not ready:\n%s", raw)
	}
	if res.Delegations == nil || len(res.Delegations) != 0 || !strings.Contains(raw, `"delegations":[]`) {
		t.Errorf("delegations = %+v; want an empty list", res.Delegations)
	}
	if res.Next != "运行 open-agents-bridge delegate init --repo <仓库路径> --verify-cmd \"<验证命令>\"，建一个委托工作区" {
		t.Errorf("next = %q", res.Next)
	}
}

// A saved config is one that came or came unusable; only an unreached cloud
// leaves the question open.
func TestHasSavedConfigAndSettled(t *testing.T) {
	for _, tc := range []struct {
		err            error
		saved, settled bool
	}{
		{nil, true, true},
		{&ConfigError{Kind: ErrProfileMissing}, true, true},
		{&ConfigError{Kind: ErrInvalid}, true, true},
		{&ConfigError{Kind: ErrNotConfigured}, false, true},
		{&ConfigError{Kind: ErrDisabled}, false, true},
		{&ConfigError{Kind: ErrUnsupported}, false, true},
		{&ConfigError{Kind: ErrUnreachable}, false, false},
		{&ConfigError{Kind: ErrCloudError}, false, false},
		{errors.New("other"), false, false},
	} {
		if got := HasSavedConfig(tc.err); got != tc.saved {
			t.Errorf("HasSavedConfig(%v) = %v", tc.err, got)
		}
		if got := ConfigPullSettled(tc.err); got != tc.settled {
			t.Errorf("ConfigPullSettled(%v) = %v", tc.err, got)
		}
	}
}

// The no-id status says whether the delegate-entry skill is installed, and a
// missing or outdated one is a notice — never a problem: a round can start
// without it.
func TestEntryReadinessReportsTheEntrySkill(t *testing.T) {
	for _, tc := range []struct {
		state, notice string
	}{
		{"missing", "delegate setup"},
		{"outdated", "不是最新版"},
		{"current", ""},
		{"off", ""},
	} {
		t.Run(tc.state, func(t *testing.T) {
			er := newEntryRig(t)
			var got []bool
			e := er.listen(t, "m-entry-"+tc.state, func(o *EntryOptions) {
				o.EntrySkill = func(configured bool) string { got = append(got, configured); return tc.state }
			})
			res, raw := askReadiness(t, e, "q-entry-"+tc.state)
			// The rig's cloud has a saved config: the reporter may install.
			if len(got) != 1 || !got[0] {
				t.Errorf("reporter called with %v, want [true]", got)
			}
			if res.EntrySkill != tc.state || !strings.Contains(raw, `"entrySkill":"`+tc.state+`"`) {
				t.Errorf("entrySkill = %q in %s", res.EntrySkill, raw)
			}
			said := strings.Join(res.Notices, "\n")
			if tc.notice == "" && strings.Contains(said, "委托入口") {
				t.Errorf("an installed entry got a notice: %q", said)
			}
			if tc.notice != "" && !strings.Contains(said, tc.notice) {
				t.Errorf("notices %q do not say %q", said, tc.notice)
			}
			for _, p := range res.Problems {
				if strings.Contains(p.Message, "委托入口") {
					t.Errorf("the entry skill became a problem: %+v", p)
				}
			}
		})
	}
	// An account that never saved a config: the reporter is told so and
	// must not install.
	{
		er := newEntryRig(t)
		var got []bool
		e := er.listen(t, "m-entry-unsaved", func(o *EntryOptions) {
			o.PullConfig = func(context.Context, string, ...string) (*Config, error) {
				return nil, &ConfigError{Kind: ErrNotConfigured, Message: "还没有委托配置"}
			}
			o.EntrySkill = func(configured bool) string { got = append(got, configured); return "missing" }
		})
		askReadiness(t, e, "q-entry-unsaved")
		if len(got) != 1 || got[0] {
			t.Errorf("reporter called with %v, want [false]", got)
		}
	}
	// Without a reporter the field stays out of the JSON.
	er := newEntryRig(t)
	if _, raw := askReadiness(t, er.entry, "q-entry-none"); strings.Contains(raw, "entrySkill") {
		t.Errorf("entrySkill reported without a reporter: %s", raw)
	}
}
