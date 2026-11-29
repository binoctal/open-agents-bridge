package delegation

import (
	"os"
	"strings"
	"testing"
)

func TestReconcileAcceptsACleanConfig(t *testing.T) {
	eng := newFakeEngine(t)
	if problems := Reconcile(validConfig(), eng, cleanEnv()); len(problems) != 0 {
		t.Fatalf("a clean config has problems: %+v", problems)
	}
}

func TestReconcileReportsAMissingCredential(t *testing.T) {
	eng := newFakeEngine(t)
	cfg := validConfig()
	cfg.Profiles[RoleReviewer] = Profile{ID: profileReviewer, Name: "Claude 评审", Env: map[string]string{fakeBaseURL: "https://x"}}
	problems := Reconcile(cfg, eng, cleanEnv())
	if len(problems) != 1 {
		t.Fatalf("want one problem, got %+v", problems)
	}
	p := problems[0]
	if p.Code != ProbNoCredential || p.Role != RoleReviewer {
		t.Fatalf("got %+v", p)
	}
	// The reason names the role, the profile and the credentials it needs — by
	// name, and never a value.
	for _, want := range []string{"评审者", "Claude 评审", "没有凭据", fakeAPIKey, fakeAuthToken} {
		if !strings.Contains(p.Message, want) {
			t.Fatalf("message %q does not say %q", p.Message, want)
		}
	}
	assertNoSecret(t, p.Message)
}

func TestReconcileReportsAProfileOnAnotherPlatform(t *testing.T) {
	eng := newFakeEngine(t)
	cfg := validConfig()
	cfg.Profiles[RoleAcceptor].Env[fakeOther] = "1"
	problems := Reconcile(cfg, eng, cleanEnv())
	if len(problems) != 1 || problems[0].Code != ProbOtherPlatform || problems[0].Role != RoleAcceptor || problems[0].Names[0] != fakeOther {
		t.Fatalf("got %+v", problems)
	}
	if !strings.Contains(problems[0].Message, fakeOther) {
		t.Fatalf("message %q does not name the variable", problems[0].Message)
	}
}

func TestReconcileReportsAGoneProfile(t *testing.T) {
	eng := newFakeEngine(t)
	cfg := validConfig()
	delete(cfg.Profiles, RoleImplementer)
	problems := Reconcile(cfg, eng, cleanEnv())
	if len(problems) != 1 || problems[0].Code != ProbProfileMissing || problems[0].Role != RoleImplementer {
		t.Fatalf("got %+v", problems)
	}
	// A profile that is there but was not selected as a profile identity.
	cfg = validConfig()
	row := cfg.Settings.Roles[RoleImplementer]
	row.Identity = Identity{Kind: IdentityHostLogin}
	cfg.Settings.Roles[RoleImplementer] = row
	problems = Reconcile(cfg, eng, cleanEnv())
	if len(problems) != 1 || problems[0].Code != ProbProfileMissing {
		t.Fatalf("host-login on a delegated role must not pass reconcile: %+v", problems)
	}
}

func TestReconcileSeparatesTheExecutorFromJudgeProfiles(t *testing.T) {
	eng := newFakeEngine(t)
	// Which base profile each judge role runs with.
	cases := []struct {
		name    string
		review  string
		accept  string
		wantBad bool
	}{
		{"执行者与评审者同一档案", RoleImplementer, RoleAcceptor, true},
		{"执行者与验收者同一档案", RoleReviewer, RoleImplementer, true},
		{"执行者与评审者、验收者都是同一个档案", RoleImplementer, RoleImplementer, true},
		{"三个角色各不相同", RoleReviewer, RoleAcceptor, false},
		{"评审者与验收者可以共用一个档案", RoleReviewer, RoleReviewer, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := validConfig()
			cfg := validConfig()
			cfg.Profiles[RoleReviewer] = base.Profiles[tc.review]
			row := cfg.Settings.Roles[RoleReviewer]
			row.Identity.ProfileID = base.Profiles[tc.review].ID
			cfg.Settings.Roles[RoleReviewer] = row
			cfg.Profiles[RoleAcceptor] = base.Profiles[tc.accept]
			row = cfg.Settings.Roles[RoleAcceptor]
			row.Identity.ProfileID = base.Profiles[tc.accept].ID
			cfg.Settings.Roles[RoleAcceptor] = row
			var same []IdentityProblem
			for _, p := range Reconcile(cfg, eng, cleanEnv()) {
				if p.Code == ProbSameProfile {
					same = append(same, p)
				}
			}
			if tc.wantBad && len(same) == 0 {
				t.Fatal("want a same-profile problem")
			}
			if !tc.wantBad && len(same) != 0 {
				t.Fatalf("want no same-profile problem, got %+v", same)
			}
		})
	}
}

func TestReconcileRefusesEveryRoleOnATaintedProcessEnvironment(t *testing.T) {
	eng := newFakeEngine(t)
	for _, name := range fakeTainted {
		t.Run(name, func(t *testing.T) {
			env := append(cleanEnv(), name+"=leaked-value")
			problems := Reconcile(validConfig(), eng, env)
			var tainted []IdentityProblem
			for _, p := range problems {
				if p.Code == ProbProcessEnv {
					tainted = append(tainted, p)
				}
			}
			if len(tainted) != 1 || tainted[0].Role != "" {
				t.Fatalf("want one bridge-wide problem, got %+v", problems)
			}
			if len(tainted[0].Names) != 1 || tainted[0].Names[0] != name {
				t.Fatalf("names = %v, want [%s]", tainted[0].Names, name)
			}
			if !strings.Contains(tainted[0].Message, name) {
				t.Fatalf("message %q does not name the variable", tainted[0].Message)
			}
			// Every delegated role is refused by it.
			for _, role := range DelegatedRoles {
				if mine := RoleProblems(problems, role); len(mine) != 1 {
					t.Fatalf("%s: want to be refused, got %+v", role, mine)
				}
			}
		})
	}
	// A variable nobody cares about is fine.
	if problems := Reconcile(validConfig(), eng, append(cleanEnv(), "OTHER=1")); len(problems) != 0 {
		t.Fatalf("an unrelated variable must not refuse: %+v", problems)
	}
}

func TestReconcileRefusesOnManagedSettings(t *testing.T) {
	eng := newFakeEngine(t)

	t.Run("托管配置压得过 bridge", func(t *testing.T) {
		writeManaged(t, eng.managedPath, `{"env":{"`+fakeModel+`":"someone-elses-model"}}`)
		problems := Reconcile(validConfig(), eng, cleanEnv())
		if len(problems) != 1 || problems[0].Code != ProbManagedSettings || problems[0].Role != "" {
			t.Fatalf("got %+v", problems)
		}
		if len(problems[0].Names) != 1 || problems[0].Names[0] != fakeModel {
			t.Fatalf("names = %v", problems[0].Names)
		}
		for _, want := range []string{"企业托管", fakeModel, eng.managedPath} {
			if !strings.Contains(problems[0].Message, want) {
				t.Fatalf("message %q does not say %q", problems[0].Message, want)
			}
		}
		if strings.Contains(problems[0].Message, "someone-elses-model") {
			t.Fatalf("message carries the managed value: %q", problems[0].Message)
		}
		for _, role := range DelegatedRoles {
			if len(RoleProblems(problems, role)) != 1 {
				t.Fatalf("%s must be refused by the managed settings", role)
			}
		}
	})

	t.Run("托管配置里没有身份与模型", func(t *testing.T) {
		writeManaged(t, eng.managedPath, `{"env":{"SOMETHING_ELSE":"1"}}`)
		if problems := Reconcile(validConfig(), eng, cleanEnv()); len(problems) != 0 {
			t.Fatalf("an unrelated managed setting must not refuse: %+v", problems)
		}
	})

	t.Run("托管配置读不了", func(t *testing.T) {
		writeManaged(t, eng.managedPath, `{not json`)
		problems := Reconcile(validConfig(), eng, cleanEnv())
		if len(problems) != 1 || problems[0].Code != ProbManagedSettings {
			t.Fatalf("an unreadable managed file must refuse: %+v", problems)
		}
	})

	t.Run("没有托管配置", func(t *testing.T) {
		fresh := newFakeEngine(t)
		if _, err := os.Stat(fresh.managedPath); !os.IsNotExist(err) {
			t.Fatal("the managed path exists before anything wrote it")
		}
		if problems := Reconcile(validConfig(), fresh, cleanEnv()); len(problems) != 0 {
			t.Fatalf("no managed file must not refuse: %+v", problems)
		}
	})
}

func writeManaged(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileCollectsEveryProblem(t *testing.T) {
	eng := newFakeEngine(t)
	cfg := validConfig()
	delete(cfg.Profiles, RoleImplementer)
	cfg.Profiles[RoleAcceptor] = Profile{ID: profileAcceptor, Name: "验收"}
	env := append(cleanEnv(), fakeAPIKey+"=leaked")
	problems := Reconcile(cfg, eng, env)
	codes := map[string]int{}
	for _, p := range problems {
		codes[p.Code]++
	}
	if codes[ProbProfileMissing] != 1 || codes[ProbNoCredential] != 1 || codes[ProbProcessEnv] != 1 || len(problems) != 3 {
		t.Fatalf("got %+v", problems)
	}
	// The reviewer alone may run.
	for _, role := range DelegatedRoles {
		mine := RoleProblems(problems, role)
		if role == RoleReviewer {
			if len(mine) != 1 || mine[0].Code != ProbProcessEnv {
				t.Fatalf("reviewer: %+v", mine)
			}
		} else if len(mine) < 2 {
			t.Fatalf("%s: want its own problem and the bridge's, got %+v", role, mine)
		}
	}
	assertNoSecret(t, DescribeIdentityProblems(problems))
}
