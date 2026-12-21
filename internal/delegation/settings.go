package delegation

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// SettingsProblem names one thing wrong in the settings the cloud sent.
type SettingsProblem struct {
	// Field is the dotted path of the value, e.g. "templates.review".
	Field  string
	Reason string
}

// MessagePlaceholder is the one placeholder a template may contain.
const MessagePlaceholder = "{{message}}"

// placeholderToken matches every {{ … }} token; a brace inside a token makes
// it no token at all — the same rule the cloud applies when saving.
var placeholderToken = regexp.MustCompile(`\{\{[^{}]*\}\}`)

// TemplateName is what a template is called in a message.
func TemplateName(kind string) string {
	switch kind {
	case "task":
		return "任务书模板"
	case "review":
		return "评审模板"
	case "acceptance":
		return "验收模板"
	}
	return kind + " 模板"
}

// EffectiveLimit is the time limit of one round: a positive per-round
// override first, capped at the role maximum; then the role's own setting;
// then the settings' single time limit.
func EffectiveLimit(settings Settings, role string, override int) (minutes int, capped bool) {
	if override > 0 {
		if override > MaxRoleTimeoutMinutes {
			return MaxRoleTimeoutMinutes, true
		}
		return override, false
	}
	if row, ok := settings.Role(role); ok && row.TimeoutMinutes != 0 {
		return row.TimeoutMinutes, false
	}
	return settings.TimeoutMinutes, false
}

// CheckSettings re-checks what the cloud validated when the settings were
// saved. A cloud and a bridge can be different versions, and a round must not
// start on settings this bridge cannot read. The list is empty when all is
// well.
func CheckSettings(s Settings, engines map[string]engine.Engine) []SettingsProblem {
	var out []SettingsProblem
	add := func(field, format string, args ...any) {
		out = append(out, SettingsProblem{Field: field, Reason: fmt.Sprintf(format, args...)})
	}
	for _, role := range append([]string{RoleCommander}, DelegatedRoles...) {
		field := "roles." + role
		row, ok := s.Role(role)
		if !ok {
			add(field, "委托配置里缺「%s」这一行", RoleName(role))
			continue
		}
		if engines[row.Engine] == nil {
			add(field+".engine", "「%s」的引擎是「%s」，这个 bridge 不认识", RoleName(role), row.Engine)
		}
		// A local config source may leave the model to its config ("跟随配置").
		followsConfig := row.Model == "" && IsLocalSource(row.Identity.Kind)
		if problem := modelProblem(row.Model); problem != "" && !followsConfig {
			add(field+".model", "「%s」的模型%s", RoleName(role), problem)
		}
		if row.TimeoutMinutes != 0 && (row.TimeoutMinutes < MinTimeoutMinutes || row.TimeoutMinutes > MaxRoleTimeoutMinutes) {
			add(field+".timeoutMinutes", "「%s」的单轮时限必须是 %d–%d 分钟的整数", RoleName(role), MinTimeoutMinutes, MaxRoleTimeoutMinutes)
		}
		switch row.Identity.Kind {
		case IdentityProfile:
			// The cloud card selects a profile by id; a local file selects
			// one by name (ADR 0019). Either is a selection.
			if row.Identity.ProfileID == "" && row.Identity.Name == "" {
				add(field+".identity", "「%s」还没有选身份档案", RoleName(role))
			}
		case IdentityHostLogin:
			// Only the commander may run as whoever is logged in here.
			if IsDelegatedRole(role) {
				add(field+".identity", "「%s」不能用本机登录，请选一个身份档案", RoleName(role))
			}
		case IdentityProject, IdentityGlobal:
			if !IsDelegatedRole(role) {
				add(field+".identity", "「%s」不能用本机配置来源", RoleName(role))
			} else if eng := engines[row.Engine]; eng != nil {
				// An engine this bridge does not know is said under .engine.
				if _, ok := eng.(engine.LocalSources); !ok {
					add(field+".identity", "「%s」的引擎「%s」只能用身份档案；项目配置/全局配置只给 Claude Code", RoleName(role), row.Engine)
				}
			}
		default:
			add(field+".identity", "「%s」的身份写法不认识", RoleName(role))
		}
	}
	if s.TimeoutMinutes < MinTimeoutMinutes || s.TimeoutMinutes > MaxTimeoutMinutes {
		add("timeoutMinutes", "单次超时必须是 %d–%d 分钟的整数", MinTimeoutMinutes, MaxTimeoutMinutes)
	}
	if s.ImplementerPermission != PresetStandard && s.ImplementerPermission != PresetReadonly {
		add("implementerPermission", "执行者权限只能是「标准」或「只读」")
	}
	// Lengths count characters, as the cloud does when it validates.
	if strings.ContainsAny(s.InstallCommand, "\r\n") || utf8.RuneCountInString(s.InstallCommand) > MaxInstallCommand {
		add("installCommand", "装依赖命令必须是单行，不超过 %d 字符", MaxInstallCommand)
	}
	for _, kind := range []string{"task", "review", "acceptance"} {
		template := templateOf(s, kind)
		if problem := templateProblem(template); problem != "" {
			add("templates."+kind, "%s%s：请到网页的「委托」页改正", TemplateName(kind), problem)
		}
	}
	return out
}

// templateOf returns one template of the settings.
func templateOf(s Settings, kind string) string {
	switch kind {
	case "task":
		return s.Templates.Task
	case "review":
		return s.Templates.Review
	}
	return s.Templates.Acceptance
}

// TemplateFor returns the template a role's rounds are written with.
func TemplateFor(s Settings, role string) string {
	switch role {
	case RoleReviewer:
		return s.Templates.Review
	case RoleAcceptor:
		return s.Templates.Acceptance
	}
	return s.Templates.Task
}

// modelProblem says what is wrong with a model name, "" when nothing.
func modelProblem(model string) string {
	switch {
	case model == "":
		return "是空的"
	case utf8.RuneCountInString(model) > MaxModelLength:
		return "太长（最多 120 字符）"
	case strings.IndexFunc(model, unicode.IsSpace) >= 0:
		return "里有空白字符"
	}
	return ""
}

// templateProblem says what is wrong with a template, "" when nothing.
func templateProblem(template string) string {
	switch {
	case template == "":
		return "是空的"
	case utf8.RuneCountInString(template) > MaxTemplateLength:
		return "太长（最多 20,000 字符）"
	case strings.Count(template, MessagePlaceholder) != 1:
		return "里必须恰好有一处 " + MessagePlaceholder
	case len(placeholderToken.FindAllString(template, -1)) != 1:
		return "里有不认识的占位符（只认 " + MessagePlaceholder + "）"
	}
	return ""
}

// RoundProblems returns the problems that stop a round. The round reads
// every row but the commander's — that row is for the readiness check and
// `delegate open` — so a problem in it alone does not refuse a round.
func RoundProblems(problems []SettingsProblem) []SettingsProblem {
	var out []SettingsProblem
	for _, p := range problems {
		if strings.HasPrefix(p.Field, "roles."+RoleCommander+".") || p.Field == "roles."+RoleCommander {
			continue
		}
		out = append(out, p)
	}
	return out
}

// DescribeProblems joins problems into one line for the user.
func DescribeProblems(problems []SettingsProblem) string {
	parts := make([]string, 0, len(problems))
	for _, p := range problems {
		parts = append(parts, p.Reason)
	}
	return strings.Join(parts, "；")
}
