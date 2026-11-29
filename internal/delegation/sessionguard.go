package delegation

import (
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// Two checks stand before any session of a role starts. What a session
// reports for its model is weak — an engine may report a slot of its own
// instead of the model — so the model is verified where the bridge decides
// it: in the environment the session is launched with.

// CheckLaunchEnv tells why the environment a session is about to be launched
// with cannot run the configured model, and "" when it can: some variable
// must hold the configured name, as the engine's LaunchEnv puts it. No
// configured model is nothing to check.
func CheckLaunchEnv(model string, env map[string]string) string {
	if model == "" {
		return ""
	}
	for _, value := range env {
		if value == model {
			return ""
		}
	}
	return "引擎的启动环境里没有带上配置的模型「" + model + "」，这一轮不开始"
}

// EngineSettingsProblem tells why no session may be started for a workspace:
// a file the engine reads would let it act without asking the local policy.
// "" when nothing stands in the way. Only an engine that reads such files
// (engine.SettingsGuard) is asked; the reason it gives names files and keys.
func EngineSettingsProblem(eng engine.Engine, workspace, configDir string) string {
	problem := engineSettingsProblem(eng, workspace, configDir)
	if problem == "" {
		return ""
	}
	return "这一轮不开始，引擎自己的设置能让它绕过本机策略：" + problem
}

// SettingsWatchInterval is how often the engine's settings are looked at while
// a session of a round is live. Measured with the real engine (2026-11-29): a
// settings file written while a session runs is taken in about three seconds
// later, so a change is seen well before it counts.
var SettingsWatchInterval = 500 * time.Millisecond

// EngineSettingsChange tells why a round that runs must stop: the engine's own
// settings changed while a session was live, in a way that would let it act
// without asking the local policy. "" when nothing stands in the way. It is
// the same look as EngineSettingsProblem, worded for a round that began.
func EngineSettingsChange(eng engine.Engine, workspace, configDir string) string {
	problem := engineSettingsProblem(eng, workspace, configDir)
	if problem == "" {
		return ""
	}
	return "会话运行期间引擎自己的设置变了，能让它绕过本机策略，bridge 把这一轮停下了：" + problem
}

func engineSettingsProblem(eng engine.Engine, workspace, configDir string) string {
	guard, ok := eng.(engine.SettingsGuard)
	if !ok {
		return ""
	}
	return guard.SessionSettingsProblem(workspace, configDir)
}
