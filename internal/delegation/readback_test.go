package delegation

import (
	"strings"
	"sync"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

func TestCheckReadBackModel(t *testing.T) {
	eng := newFakeEngine(t)
	cases := []struct {
		name       string
		configured string
		reported   string
		refused    bool
	}{
		{"完全相等", "glm-x", "glm-x", false},
		{"首尾空白不算", "glm-x", " glm-x ", false},
		{"带上下文后缀", "glm-x", "glm-x[1m]", false},
		{"家族名别名", "big", "fake-big-9", false},
		{"不一致", "glm-x", "glm-y", true},
		{"会话没有报出模型", "glm-x", "", true},
		{"配置是空的", "", "glm-x", true},
		{"家族名对不上", "big", "fake-small-9", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CheckReadBackModel(eng, tc.configured, tc.reported)
			if !tc.refused {
				if got != "" {
					t.Fatalf("want no refusal, got %q", got)
				}
				return
			}
			if !strings.Contains(got, "「"+tc.configured+"」") || !strings.Contains(got, "「"+tc.reported+"」") {
				t.Fatalf("refusal %q must state both values", got)
			}
		})
	}
}

// slotEngine is an engine that reports a slot of its own for the model a
// session runs on, as the Claude Code engine does over this protocol.
type slotEngine struct {
	engine.Engine
}

func (slotEngine) ModelIn(reported string) string {
	switch strings.ToLower(strings.TrimSpace(reported)) {
	case "default", "opus", "sonnet", "haiku", "fable":
		return ""
	}
	return reported
}

// An engine that reports a slot cannot be compared with a model name: nothing
// is refused for it, and no model is read from it. A slot against a slot, a
// report of nothing, and another model are refused as before.
func TestCheckReadBackModelWhenTheEngineReportsASlot(t *testing.T) {
	eng := slotEngine{newFakeEngine(t)}
	cases := []struct {
		name       string
		configured string
		reported   string
		refused    bool
	}{
		{"a slot for a configured model", "glm-x", "opus", false},
		{"a slot for a configured model of a family", "big", "sonnet", false},
		{"the same slot", "opus", "opus", false},
		{"another slot for a configured slot", "opus", "sonnet", true},
		{"a report of nothing", "glm-x", "", true},
		{"another model", "glm-x", "glm-y", true},
		{"nothing configured", "", "opus", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CheckReadBackModel(eng, tc.configured, tc.reported)
			if !tc.refused {
				if got != "" {
					t.Fatalf("want no refusal, got %q", got)
				}
				return
			}
			if !strings.Contains(got, "「"+tc.configured+"」") || !strings.Contains(got, "「"+tc.reported+"」") {
				t.Fatalf("refusal %q must state both values", got)
			}
		})
	}
}

// The model a round says it ran on is what the session reported, or — for an
// engine that reports a slot — the model the bridge launched it with.
func TestSessionModel(t *testing.T) {
	plain := newFakeEngine(t)
	cases := []struct {
		name     string
		eng      engine.Engine
		launched string
		reported string
		want     string
	}{
		{"a reported model", plain, "glm-x", "glm-y", "glm-y"},
		{"a reported slot without the contract", plain, "glm-x", "opus", "opus"},
		{"a slot with the contract", slotEngine{plain}, "glm-x", "opus", "glm-x"},
		{"a model name reported by a slot engine", slotEngine{plain}, "glm-x", "glm-y", "glm-y"},
		{"a report of nothing", slotEngine{plain}, "glm-x", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SessionModel(tc.eng, tc.launched, tc.reported); got != tc.want {
				t.Errorf("SessionModel(%q, %q) = %q, want %q", tc.launched, tc.reported, got, tc.want)
			}
		})
	}
}

// The model is verified where the bridge decides it: a session is launched
// only with an environment that carries the configured model.
func TestCheckLaunchEnv(t *testing.T) {
	env := map[string]string{fakeModel: "glm-x", "TERM": "xterm"}
	if got := CheckLaunchEnv("glm-x", env); got != "" {
		t.Errorf("an environment with the model: %q", got)
	}
	if got := CheckLaunchEnv("glm-x", nil); !strings.Contains(got, "「glm-x」") || !strings.Contains(got, "不开始") {
		t.Errorf("an environment without the model: %q", got)
	}
	if got := CheckLaunchEnv("glm-x", map[string]string{fakeModel: "glm-y", "OTHER": "glm-x[1m]"}); !strings.Contains(got, "「glm-x」") {
		t.Errorf("a near miss is not the model: %q", got)
	}
	if got := CheckLaunchEnv("", nil); got != "" {
		t.Errorf("nothing configured is nothing to check: %q", got)
	}
}

// guardEngine is an engine that reads settings files of its own which can
// decide a permission. What it finds can change while a round runs.
type guardEngine struct {
	engine.Engine
	mu      sync.Mutex
	problem string
}

func (g *guardEngine) set(problem string) {
	g.mu.Lock()
	g.problem = problem
	g.mu.Unlock()
}

func (g *guardEngine) SessionSettingsProblem(_, _ string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.problem
}

func TestEngineSettingsProblem(t *testing.T) {
	plain := newFakeEngine(t)
	if got := EngineSettingsProblem(plain, "/ws", "/cfg"); got != "" {
		t.Errorf("an engine without the contract is not asked: %q", got)
	}
	if got := EngineSettingsChange(plain, "/ws", "/cfg"); got != "" {
		t.Errorf("an engine without the contract is not asked: %q", got)
	}
	guard := &guardEngine{Engine: plain}
	if got := EngineSettingsProblem(guard, "/ws", "/cfg"); got != "" {
		t.Errorf("an engine that finds nothing: %q", got)
	}
	guard.set("「/cfg/settings.json」里有 permissions.allow")
	got := EngineSettingsProblem(guard, "/ws", "/cfg")
	if want := "这一轮不开始，引擎自己的设置能让它绕过本机策略：「/cfg/settings.json」里有 permissions.allow"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	got = EngineSettingsChange(guard, "/ws", "/cfg")
	if want := "会话运行期间引擎自己的设置变了，能让它绕过本机策略，bridge 把这一轮停下了：「/cfg/settings.json」里有 permissions.allow"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
