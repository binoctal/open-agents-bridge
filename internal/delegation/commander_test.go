package delegation

import (
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

func TestCheckCommander(t *testing.T) {
	const third = "gateway.example"
	cases := []struct {
		name      string
		executor  string // the executor profile's interface address
		inherited string // the main session's
		refused   bool
	}{
		{"执行者无接口地址", "", "https://" + third, false},
		{"执行者在官方平台，主会话也在", "https://api.engine.invalid", "https://api.engine.invalid", false},
		{"执行者在官方平台，主会话在第三方", "https://api.engine.invalid", "https://" + third, false},
		{"第三方主机且相同", "https://" + third, "https://" + third, true},
		{"相同只差大小写", "https://" + third + "/api", "https://GATEWAY.EXAMPLE/api", true},
		{"带端口与路径也算相同", "https://" + third + ":8443/api", "https://" + third + ":8443/other", true},
		{"第三方主机且不同", "https://" + third, "https://other.example", false},
		{"第三方执行者，主会话没有接口地址", "https://" + third, "", false},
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
			got := CheckCommander(eng, eng.CommanderHost(env), executor)
			if !tc.refused {
				if got != "" {
					t.Fatalf("want no refusal, got %q", got)
				}
				return
			}
			host := eng.ExecutorHost(executor)
			for _, want := range []string{"当前主会话连的就是执行者的平台", host, "来自主会话传给这条命令的环境", "指挥者和执行者不能在同一个平台上"} {
				if !strings.Contains(got, want) {
					t.Fatalf("refusal %q does not say %q", got, want)
				}
			}
		})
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
