package delegation

import (
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// RefusalCommanderPlatform is the code of a round refused because the main
// session sits on the executor's platform.
const RefusalCommanderPlatform = "COMMANDER_ON_EXECUTOR_PLATFORM"

// CheckCommander compares the platform and model the main session inherited
// with the role's. It returns "" when the round may start, else a refusal
// that states the fact and nothing about how the main session should be
// started.
//
// The rule fires only when the role's profile names a third-party host and
// the main session inherited the same host. Even then, two different models
// of that platform are fine: the round is refused when the models agree, and
// conservatively also when either model is unknown. A role on the engine's
// own platform is fine wherever the main session sits.
func CheckCommander(eng engine.Engine, reportedHost string, commanderModel string, commanderModelAlias string, commanderModelAliasVariable string, role engine.Profile, roleModel string) string {
	executorHost := eng.ExecutorHost(role)
	if executorHost == "" || eng.IsOfficialHost(executorHost) {
		return ""
	}
	if !strings.EqualFold(strings.TrimSpace(executorHost), strings.TrimSpace(reportedHost)) {
		return ""
	}
	if strings.TrimSpace(commanderModel) != "" && strings.TrimSpace(roleModel) != "" && !eng.ModelMatches(roleModel, commanderModel) {
		return ""
	}
	refusal := "当前主会话连的就是执行者的平台（接口地址 " + executorHost + "，来自主会话传给这条命令的环境）。指挥者和执行者不能在同一个平台上用同一个模型。"
	switch {
	case strings.TrimSpace(commanderModel) == "":
		alias, aliasVariable := strings.TrimSpace(commanderModelAlias), strings.TrimSpace(commanderModelAliasVariable)
		if alias != "" && aliasVariable != "" {
			return refusal + "主会话的模型是别名 " + alias + "，环境里没有它对应的 " + aliasVariable + "，读不到实际模型，无法确认与被启动角色的模型不同。"
		}
		if alias != "" {
			return refusal + "主会话的模型是别名 " + alias + "，bridge 读不到它对应的实际模型，无法确认与被启动角色的模型不同。"
		}
		names := "主会话的模型变量"
		if namer, ok := eng.(engine.CommanderModelNamer); ok {
			if joined := strings.Join(namer.CommanderModelNames(), "、"); joined != "" {
				names = joined
			}
		}
		return refusal + "读不到主会话的模型（环境里没有 " + names + "），无法确认与被启动角色的模型不同。"
	case strings.TrimSpace(roleModel) == "":
		return refusal + "被启动角色的模型是空的，无法确认与主会话的模型不同。"
	default:
		return refusal + "模型也相同（都是 " + roleModel + "）。"
	}
}

// CommanderNotice says how the commander row and the environment the command
// inherited differ. Both are returned when they agree: nothing is wrong when
// a user starts the main session their own way, so this only informs.
func CommanderNotice(eng engine.Engine, commander RoleConfig, cfg *Config, commandEnv []string) string {
	return CommanderNoticeForHost(eng, commander, cfg, eng.CommanderHost(commandEnv))
}

// CommanderNoticeForHost is CommanderNotice for a host that was already read
// from the environment of the command. The local entry works this way: the
// daemon's own environment is not the one the command inherited, so the
// command line reads the host and sends it.
func CommanderNoticeForHost(eng engine.Engine, commander RoleConfig, cfg *Config, reported string) string {
	reported = strings.TrimSpace(reported)
	switch commander.Identity.Kind {
	case IdentityHostLogin:
		if reported != "" {
			return "指挥者配置的是「本机登录」，但当前命令的环境里带着接口地址（主机 " + reported +
				"）。想让两者一致，可以用 `open-agents-bridge delegate open` 启动主会话"
		}
	case IdentityProfile:
		p, ok := cfg.Profile(RoleCommander)
		if !ok {
			return "指挥者选的身份档案已经不存在，`delegate open` 会被拒；请到网页的「委托」页重新选择"
		}
		configured := eng.ExecutorHost(engineProfile(p))
		if !strings.EqualFold(configured, reported) {
			return "指挥者配置的是身份档案「" + p.Name + "」（" + describeHost(eng, configured) +
				"），当前命令的环境里" + describeInherited(eng, reported) +
				"。想让两者一致，可以用 `open-agents-bridge delegate open` 启动主会话"
		}
	}
	return ""
}

// CommanderSummary states the commander's identity and model as configured.
func CommanderSummary(commander RoleConfig, cfg *Config) string {
	identity := "本机登录"
	if commander.Identity.Kind == IdentityProfile {
		identity = "身份档案「" + commander.Identity.ProfileID + "」"
		if p, ok := cfg.Profile(RoleCommander); ok && p.Name != "" {
			identity = "身份档案「" + p.Name + "」"
		}
	}
	model := commander.Model
	if model == "" {
		model = "（未配置）"
	}
	return "指挥者：" + identity + "，模型 " + model
}

// describeHost names a configured platform without its path or credentials.
func describeHost(eng engine.Engine, host string) string {
	if host == "" {
		return "没有接口地址，即 Anthropic 官方"
	}
	return "接口地址主机 " + host
}

// describeInherited names the platform the command's environment points at.
func describeInherited(eng engine.Engine, reported string) string {
	if reported == "" {
		return "没有接口地址"
	}
	return "的接口地址主机是 " + reported
}
