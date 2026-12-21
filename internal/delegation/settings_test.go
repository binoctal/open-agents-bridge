package delegation

import (
	"strings"
	"testing"
)

func TestCheckSettingsAcceptsAValidBlock(t *testing.T) {
	eng := newFakeEngine(t)
	if problems := CheckSettings(validSettings(), registryOf(eng)); len(problems) != 0 {
		t.Fatalf("a valid block has problems: %+v", problems)
	}
}

func TestCheckSettingsRoleTimeout(t *testing.T) {
	eng := newFakeEngine(t)
	for _, minutes := range []int{0, 5, 180} {
		s := validSettings()
		row := s.Roles[RoleImplementer]
		row.TimeoutMinutes = minutes
		s.Roles[RoleImplementer] = row
		if problems := CheckSettings(s, registryOf(eng)); len(problems) != 0 {
			t.Errorf("role timeout %d: problems = %+v", minutes, problems)
		}
	}
	for _, minutes := range []int{4, 181} {
		s := validSettings()
		row := s.Roles[RoleImplementer]
		row.TimeoutMinutes = minutes
		s.Roles[RoleImplementer] = row
		problems := CheckSettings(s, registryOf(eng))
		found := false
		for _, p := range problems {
			if p.Field == "roles.implementer.timeoutMinutes" {
				found = true
			}
		}
		if !found {
			t.Errorf("role timeout %d: want a problem on roles.implementer.timeoutMinutes, got %+v", minutes, problems)
		}
	}
}

func TestEffectiveLimit(t *testing.T) {
	settings := validSettings()
	row := settings.Roles[RoleReviewer]
	row.TimeoutMinutes = 20
	settings.Roles[RoleReviewer] = row
	settings.TimeoutMinutes = 30
	cases := []struct {
		name        string
		role        string
		override    int
		wantMinutes int
		wantCapped  bool
	}{
		{"override wins over the role and the single setting", RoleReviewer, 25, 25, false},
		{"an override beyond the maximum is capped", RoleReviewer, 200, 180, true},
		{"the role's own setting is used without an override", RoleReviewer, 0, 20, false},
		{"a role without one falls back to the single setting", RoleImplementer, 0, 30, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			minutes, capped := EffectiveLimit(settings, tc.role, tc.override)
			if minutes != tc.wantMinutes || capped != tc.wantCapped {
				t.Fatalf("EffectiveLimit = %d, %v; want %d, %v", minutes, capped, tc.wantMinutes, tc.wantCapped)
			}
		})
	}
}

func TestCheckSettingsNamesWhatIsWrong(t *testing.T) {
	long := strings.Repeat("x", MaxModelLength+1)
	cases := []struct {
		name   string
		change func(s *Settings)
		field  string
		reason string
	}{
		{"执行者的引擎不认识", func(s *Settings) { r := s.Roles[RoleImplementer]; r.Engine = "codex"; s.Roles[RoleImplementer] = r }, "roles.implementer.engine", "这个 bridge 不认识"},
		{"模型是空的", func(s *Settings) { r := s.Roles[RoleReviewer]; r.Model = ""; s.Roles[RoleReviewer] = r }, "roles.reviewer.model", "是空的"},
		{"模型里有空白", func(s *Settings) { r := s.Roles[RoleAcceptor]; r.Model = "opus 5"; s.Roles[RoleAcceptor] = r }, "roles.acceptor.model", "空白"},
		{"模型太长", func(s *Settings) { r := s.Roles[RoleImplementer]; r.Model = long; s.Roles[RoleImplementer] = r }, "roles.implementer.model", "太长"},
		{"带上下文后缀的模型名是合法的", func(s *Settings) { r := s.Roles[RoleImplementer]; r.Model = "glm-x[1m]"; s.Roles[RoleImplementer] = r }, "", ""},
		{"执行者不能用本机登录", func(s *Settings) {
			r := s.Roles[RoleImplementer]
			r.Identity = Identity{Kind: IdentityHostLogin}
			s.Roles[RoleImplementer] = r
		}, "roles.implementer.identity", "不能用本机登录"},
		{"评审者不能用本机登录", func(s *Settings) {
			r := s.Roles[RoleReviewer]
			r.Identity = Identity{Kind: IdentityHostLogin}
			s.Roles[RoleReviewer] = r
		}, "roles.reviewer.identity", "不能用本机登录"},
		{"验收者不能用本机登录", func(s *Settings) {
			r := s.Roles[RoleAcceptor]
			r.Identity = Identity{Kind: IdentityHostLogin}
			s.Roles[RoleAcceptor] = r
		}, "roles.acceptor.identity", "不能用本机登录"},
		{"指挥者用本机登录是合法的", func(s *Settings) {
			r := s.Roles[RoleCommander]
			r.Identity = Identity{Kind: IdentityHostLogin}
			s.Roles[RoleCommander] = r
		}, "", ""},
		{"档案编号是空的", func(s *Settings) {
			r := s.Roles[RoleImplementer]
			r.Identity = Identity{Kind: IdentityProfile}
			s.Roles[RoleImplementer] = r
		}, "roles.implementer.identity", "还没有选身份档案"},
		{"身份写法不认识", func(s *Settings) {
			r := s.Roles[RoleImplementer]
			r.Identity = Identity{Kind: "apikey"}
			s.Roles[RoleImplementer] = r
		}, "roles.implementer.identity", "写法不认识"},
		{"缺执行者这一行", func(s *Settings) { delete(s.Roles, RoleImplementer) }, "roles.implementer", "缺「执行者」这一行"},
		{"缺指挥者这一行", func(s *Settings) { delete(s.Roles, RoleCommander) }, "roles.commander", "缺「指挥者」这一行"},
		{"超时太小", func(s *Settings) { s.TimeoutMinutes = 4 }, "timeoutMinutes", "5–120"},
		{"超时太大", func(s *Settings) { s.TimeoutMinutes = 121 }, "timeoutMinutes", "5–120"},
		{"边界值合法", func(s *Settings) { s.TimeoutMinutes = 120 }, "", ""},
		{"权限不认识", func(s *Settings) { s.ImplementerPermission = "bypassPermissions" }, "implementerPermission", "「标准」或「只读」"},
		{"装依赖命令多行", func(s *Settings) { s.InstallCommand = "npm install\nrm -rf /" }, "installCommand", "单行"},
		{"装依赖命令太长", func(s *Settings) { s.InstallCommand = strings.Repeat("x", MaxInstallCommand+1) }, "installCommand", "不超过 500"},
		{"任务书模板是空的", func(s *Settings) { s.Templates.Task = "" }, "templates.task", "任务书模板是空的"},
		{"评审模板是空的", func(s *Settings) { s.Templates.Review = "" }, "templates.review", "评审模板是空的"},
		{"验收模板是空的", func(s *Settings) { s.Templates.Acceptance = "" }, "templates.acceptance", "验收模板是空的"},
		{"任务书模板没有占位符", func(s *Settings) { s.Templates.Task = "去做" }, "templates.task", "恰好有一处 {{message}}"},
		{"评审模板有两处占位符", func(s *Settings) { s.Templates.Review = "{{message}} 再 {{message}}" }, "templates.review", "恰好有一处"},
		{"验收模板有不认识的占位符", func(s *Settings) { s.Templates.Acceptance = "{{message}} {{repo}}" }, "templates.acceptance", "不认识的占位符"},
		{"第二处 message 也算不认识的占位符", func(s *Settings) { s.Templates.Task = "{{message}} {{ message }}" }, "templates.task", "不认识的占位符"},
		{"花括号包住的不算占位符", func(s *Settings) { s.Templates.Task = "{{message}} {{a{b}c}}" }, "", ""},
		{"模板里的 JSON 示例不算占位符", func(s *Settings) { s.Templates.Task = "{{message}} 输出 {\"a\":1}" }, "", ""},
		{"模板太长", func(s *Settings) { s.Templates.Review = strings.Repeat("字", MaxTemplateLength+1) + "{{message}}" }, "templates.review", "太长"},
	}
	eng := newFakeEngine(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := validSettings()
			tc.change(&s)
			problems := CheckSettings(s, registryOf(eng))
			if tc.field == "" {
				if len(problems) != 0 {
					t.Fatalf("want no problems, got %+v", problems)
				}
				return
			}
			found := false
			for _, p := range problems {
				if p.Field == tc.field && strings.Contains(p.Reason, tc.reason) {
					found = true
				}
			}
			if !found {
				t.Fatalf("want a problem on %s saying %q, got %+v", tc.field, tc.reason, problems)
			}
		})
	}
}

// An empty template is refused and the reason says which template it is: the
// bridge holds no prompt text to fall back to.
func TestEmptyTemplateRefusesAndNamesItself(t *testing.T) {
	eng := newFakeEngine(t)
	for kind, field := range map[string]string{"task": "templates.task", "review": "templates.review", "acceptance": "templates.acceptance"} {
		s := validSettings()
		switch kind {
		case "task":
			s.Templates.Task = ""
		case "review":
			s.Templates.Review = ""
		default:
			s.Templates.Acceptance = ""
		}
		problems := RoundProblems(CheckSettings(s, registryOf(eng)))
		if len(problems) != 1 || problems[0].Field != field {
			t.Fatalf("%s empty: want one round problem on %s, got %+v", kind, field, problems)
		}
		if _, err := RenderPrompt(templateOf(s, kind), "做这件事"); err == nil {
			t.Fatalf("%s empty: the renderer must refuse", kind)
		}
	}
}

func TestRoundProblemsIgnoreTheCommanderRow(t *testing.T) {
	eng := newFakeEngine(t)
	s := validSettings()
	row := s.Roles[RoleCommander]
	row.Model = ""
	row.Engine = "unknown"
	s.Roles[RoleCommander] = row
	all := CheckSettings(s, registryOf(eng))
	if len(all) != 2 {
		t.Fatalf("the commander's problems must still be reported for the readiness check: %+v", all)
	}
	if round := RoundProblems(all); len(round) != 0 {
		t.Fatalf("a commander-row problem alone must not refuse a round: %+v", round)
	}
	// The same problem on a delegated role does refuse.
	s = validSettings()
	row = s.Roles[RoleAcceptor]
	row.Model = ""
	s.Roles[RoleAcceptor] = row
	if round := RoundProblems(CheckSettings(s, registryOf(eng))); len(round) != 1 || round[0].Field != "roles.acceptor.model" {
		t.Fatalf("an acceptor problem must refuse the round: %+v", round)
	}
}

func TestTemplateFor(t *testing.T) {
	s := validSettings()
	if TemplateFor(s, RoleImplementer) != s.Templates.Task || TemplateFor(s, RoleReviewer) != s.Templates.Review ||
		TemplateFor(s, RoleAcceptor) != s.Templates.Acceptance {
		t.Fatal("a role got another role's template")
	}
}

func TestDescribeProblems(t *testing.T) {
	got := DescribeProblems([]SettingsProblem{{Reason: "甲"}, {Reason: "乙"}})
	if got != "甲；乙" {
		t.Fatalf("got %q", got)
	}
}
