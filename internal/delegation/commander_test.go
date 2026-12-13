package delegation

import (
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation/claudecode"
	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

func TestCheckCommander(t *testing.T) {
	const third = "gateway.example"
	cases := []struct {
		name           string
		executor       string // the executor profile's interface address
		inherited      string // the main session's
		commanderModel string
		roleModel      string
		refused        bool
		reason         string
	}{
		{name: "执行者无接口地址", executor: "", inherited: "https://" + third},
		{name: "执行者在官方平台，主会话也在", executor: "https://api.engine.invalid", inherited: "https://api.engine.invalid"},
		{name: "执行者在官方平台，主会话在第三方", executor: "https://api.engine.invalid", inherited: "https://" + third},
		{name: "第三方主机且不同", executor: "https://" + third, inherited: "https://other.example"},
		{name: "第三方执行者，主会话没有接口地址", executor: "https://" + third, inherited: ""},
		{name: "第三方主机相同但模型不同", executor: "https://" + third, inherited: "https://" + third, commanderModel: "glm-y", roleModel: "glm-x"},
		{name: "glm 5.4 对 glm 5.3 不拒", executor: "https://" + third, inherited: "https://" + third, commanderModel: "glm-5.4[1m]", roleModel: "glm-5.3"},
		{name: "glm 5.4 对 glm 5.3 flash 不拒", executor: "https://" + third, inherited: "https://" + third, commanderModel: "glm-5.4[1m]", roleModel: "glm-5.3-flash"},
		{name: "第三方主机且模型相同", executor: "https://" + third, inherited: "https://" + third, commanderModel: "glm-x", roleModel: "glm-x", refused: true, reason: "模型也相同（都是 glm-x）。"},
		{name: "相同只差大小写", executor: "https://" + third + "/api", inherited: "https://GATEWAY.EXAMPLE/api", commanderModel: "glm-x", roleModel: "glm-x", refused: true, reason: "模型也相同"},
		{name: "带端口与路径也算相同", executor: "https://" + third + ":8443/api", inherited: "https://" + third + ":8443/other", commanderModel: "glm-x", roleModel: "glm-x", refused: true, reason: "模型也相同"},
		{name: "方括号后缀不影响模型相同", executor: "https://" + third, inherited: "https://" + third, commanderModel: "glm-5.4[1m]", roleModel: "glm-5.4", refused: true, reason: "模型也相同（都是 glm-5.4）。"},
		{name: "读不到主会话模型", executor: "https://" + third, inherited: "https://" + third, commanderModel: "", roleModel: "glm-x", refused: true, reason: "读不到主会话的模型"},
		{name: "角色模型为空", executor: "https://" + third, inherited: "https://" + third, commanderModel: "glm-y", roleModel: "", refused: true, reason: "被启动角色的模型是空的"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := newFakeEngine(t)
			executor := engine.Profile{ID: profileImplementer, Vars: map[string]string{}}
			if tc.executor != "" {
				executor.Vars[fakeBaseURL] = tc.executor
			}
			env := cleanEnv()
			if tc.inherited != "" {
				env = append(cleanEnv(), fakeBaseURL+"="+tc.inherited)
			}
			got := CheckCommander(eng, eng.CommanderHost(env), tc.commanderModel, "", "", executor, tc.roleModel)
			if !tc.refused {
				if got != "" {
					t.Fatalf("want no refusal, got %q", got)
				}
				return
			}
			host := eng.ExecutorHost(executor)
			for _, want := range []string{"当前主会话连的就是执行者的平台", host, "来自主会话传给这条命令的环境", "指挥者和执行者不能在同一个平台上用同一个模型", tc.reason} {
				if !strings.Contains(got, want) {
					t.Fatalf("refusal %q does not say %q", got, want)
				}
			}
		})
	}
}

func TestCheckCommanderRefusesAnAliasThatResolvesToTheRoleModel(t *testing.T) {
	eng := claudecode.New()
	env := []string{
		"ANTHROPIC_BASE_URL=https://gateway.example",
		"ANTHROPIC_MODEL=sonnet",
		"ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-4-6",
	}
	role := engine.Profile{ID: profileImplementer, Vars: map[string]string{"ANTHROPIC_BASE_URL": "https://gateway.example"}}
	got := CheckCommander(eng, eng.CommanderHost(env), eng.CommanderModel(env), "", "", role, "claude-sonnet-4-6")
	if !strings.Contains(got, "模型也相同") {
		t.Fatalf("an alias resolving to the role model was not refused as the same model: %q", got)
	}
}

func TestCheckCommanderRefusesAnUppercaseAliasThatResolvesToTheRoleModel(t *testing.T) {
	eng := claudecode.New()
	env := []string{
		"ANTHROPIC_BASE_URL=https://gateway.example",
		"ANTHROPIC_MODEL=SONNET",
		"ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-4-6",
	}
	role := engine.Profile{ID: profileImplementer, Vars: map[string]string{"ANTHROPIC_BASE_URL": "https://gateway.example"}}
	got := CheckCommander(eng, eng.CommanderHost(env), eng.CommanderModel(env), "", "", role, "claude-sonnet-4-6")
	if !strings.Contains(got, "模型也相同") {
		t.Fatalf("an uppercase alias resolving to the role model was not refused as the same model: %q", got)
	}
}

func TestCheckCommanderRefusesAnAliasWhoseSlotCannotBeRead(t *testing.T) {
	eng := claudecode.New()
	env := []string{
		"ANTHROPIC_BASE_URL=https://gateway.example",
		"ANTHROPIC_MODEL=sonnet",
	}
	role := engine.Profile{ID: profileImplementer, Vars: map[string]string{"ANTHROPIC_BASE_URL": "https://gateway.example"}}
	if got := eng.CommanderModel(env); got != "" {
		t.Fatalf("CommanderModel without the alias's slot = %q, want \"\"", got)
	}
	alias, variable := eng.UnresolvedCommanderAlias(env)
	got := CheckCommander(eng, eng.CommanderHost(env), eng.CommanderModel(env), alias, variable, role, "claude-sonnet-4-6")
	for _, want := range []string{"主会话的模型是别名 sonnet", "ANTHROPIC_DEFAULT_SONNET_MODEL", "读不到实际模型", "无法确认与被启动角色的模型不同"} {
		if !strings.Contains(got, want) {
			t.Fatalf("refusal %q does not say %q", got, want)
		}
	}
}

func TestCheckCommanderRefusesAnAliasWithoutASlot(t *testing.T) {
	eng := claudecode.New()
	env := []string{
		"ANTHROPIC_BASE_URL=https://gateway.example",
		"ANTHROPIC_MODEL=fable",
	}
	role := engine.Profile{ID: profileImplementer, Vars: map[string]string{"ANTHROPIC_BASE_URL": "https://gateway.example"}}
	if got := eng.CommanderModel(env); got != "" {
		t.Fatalf("CommanderModel with an alias that has no slot = %q, want \"\"", got)
	}
	alias, variable := eng.UnresolvedCommanderAlias(env)
	if alias != "fable" || variable != "" {
		t.Fatalf("UnresolvedCommanderAlias = %q, %q; want %q, %q", alias, variable, "fable", "")
	}
	got := CheckCommander(eng, eng.CommanderHost(env), eng.CommanderModel(env), alias, variable, role, "claude-fable-4-6")
	for _, want := range []string{"主会话的模型是别名 fable", "读不到它对应的实际模型", "无法确认与被启动角色的模型不同"} {
		if !strings.Contains(got, want) {
			t.Fatalf("refusal %q does not say %q", got, want)
		}
	}
}

func TestCheckCommanderComparesRoleModelAgainstCommanderModel(t *testing.T) {
	eng := claudecode.New()
	role := engine.Profile{ID: profileImplementer, Vars: map[string]string{"ANTHROPIC_BASE_URL": "https://gateway.example"}}
	got := CheckCommander(eng, "gateway.example", "claude-sonnet-4-6", "", "", role, "sonnet")
	if !strings.Contains(got, "模型也相同") {
		t.Fatalf("role model sonnet and commander model claude-sonnet-4-6 were not refused as the same model: %q", got)
	}
}

func TestCommanderNotice(t *testing.T) {
	eng := newFakeEngine(t)
	withHost := func(host string) []string {
		if host == "" {
			return cleanEnv()
		}
		return append(cleanEnv(), fakeBaseURL+"=https://"+host)
	}

	t.Run("本机登录且没有接口地址", func(t *testing.T) {
		cfg := validConfig()
		if got := CommanderNotice(eng, cfg.Settings.Roles[RoleCommander], cfg, cleanEnv()); got != "" {
			t.Fatalf("want no notice, got %q", got)
		}
	})
	t.Run("本机登录但环境里有接口地址", func(t *testing.T) {
		cfg := validConfig()
		got := CommanderNotice(eng, cfg.Settings.Roles[RoleCommander], cfg, withHost("gateway.example"))
		if !strings.Contains(got, "本机登录") || !strings.Contains(got, "gateway.example") || !strings.Contains(got, "delegate open") {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("档案配置与环境一致", func(t *testing.T) {
		cfg := validConfig()
		row := cfg.Settings.Roles[RoleCommander]
		row.Identity = Identity{Kind: IdentityProfile, ProfileID: profileCommander}
		cfg.Settings.Roles[RoleCommander] = row
		cfg.Profiles[RoleCommander] = Profile{ID: profileCommander, Name: "指挥", Env: map[string]string{fakeBaseURL: "https://commander.example"}}
		if got := CommanderNotice(eng, row, cfg, withHost("COMMANDER.example")); got != "" {
			t.Fatalf("want no notice, got %q", got)
		}
	})
	t.Run("档案配置与环境不同", func(t *testing.T) {
		cfg := validConfig()
		row := cfg.Settings.Roles[RoleCommander]
		row.Identity = Identity{Kind: IdentityProfile, ProfileID: profileCommander}
		cfg.Settings.Roles[RoleCommander] = row
		cfg.Profiles[RoleCommander] = Profile{ID: profileCommander, Name: "指挥", Env: map[string]string{fakeBaseURL: "https://commander.example"}}
		got := CommanderNotice(eng, row, cfg, withHost("other.example"))
		if !strings.Contains(got, "指挥") || !strings.Contains(got, "commander.example") || !strings.Contains(got, "other.example") {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("指挥者的档案已经不存在", func(t *testing.T) {
		cfg := validConfig()
		row := cfg.Settings.Roles[RoleCommander]
		row.Identity = Identity{Kind: IdentityProfile, ProfileID: "gone"}
		cfg.Settings.Roles[RoleCommander] = row
		got := CommanderNotice(eng, row, cfg, cleanEnv())
		if !strings.Contains(got, "已经不存在") {
			t.Fatalf("got %q", got)
		}
	})
}

func TestCommanderSummary(t *testing.T) {
	cfg := validConfig()
	if got := CommanderSummary(cfg.Settings.Roles[RoleCommander], cfg); got != "指挥者：本机登录，模型 big" {
		t.Fatalf("got %q", got)
	}
	row := cfg.Settings.Roles[RoleCommander]
	row.Identity = Identity{Kind: IdentityProfile, ProfileID: profileCommander}
	cfg.Settings.Roles[RoleCommander] = row
	cfg.Profiles[RoleCommander] = Profile{ID: profileCommander, Name: "指挥"}
	if got := CommanderSummary(row, cfg); got != "指挥者：身份档案「指挥」，模型 big" {
		t.Fatalf("got %q", got)
	}
	row.Model = ""
	if got := CommanderSummary(row, cfg); !strings.Contains(got, "未配置") {
		t.Fatalf("got %q", got)
	}
}
