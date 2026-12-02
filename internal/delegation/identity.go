package delegation

import (
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// Codes of an identity problem.
const (
	ProbProfileMissing  = "profile-missing"
	ProbNoCredential    = "no-credential"
	ProbOtherPlatform   = "other-platform"
	ProbSameProfile     = "same-profile"
	ProbProcessEnv      = "process-env"
	ProbManagedSettings = "managed-settings"
)

// IdentityProblem names a role and what is wrong with the identity it would
// run with. Role is empty when the whole bridge is at fault (its process
// environment, or settings an administrator manages), which refuses every
// role. Names holds variable and key names — never a value.
type IdentityProblem struct {
	Code    string
	Role    string
	Message string
	Names   []string
}

// Reconcile is the deterministic check before any model process starts. It
// reads the config, the bridge process environment and the engine's managed
// settings; it calls no model. The result is empty when every delegated role
// may run.
func Reconcile(cfg *Config, eng engine.Engine, processEnv []string) []IdentityProblem {
	var out []IdentityProblem
	profiles := map[string]engine.Profile{}
	for _, role := range DelegatedRoles {
		// A local config source has no cloud profile to check: its settings
		// live on this machine and are checked at init (ADR 0005).
		if row, ok := cfg.Settings.Role(role); ok && IsLocalSource(row.Identity.Kind) {
			continue
		}
		p, ok := cfg.Profile(role)
		if !ok {
			out = append(out, IdentityProblem{
				Code: ProbProfileMissing, Role: role,
				Message: "「" + RoleName(role) + "」选的身份档案在云端已经不存在，请到网页的「委托」页重新选择",
			})
			continue
		}
		profile := engineProfile(p)
		profiles[role] = profile
		if problem := eng.ProfileProblem(profile); !problem.None() {
			out = append(out, IdentityProblem{
				Code: profileProblemCode(problem.Code), Role: role,
				Message: "「" + RoleName(role) + "」选的身份档案" + profileProblemText(eng, problem, p),
				Names:   []string{problem.Key},
			})
		}
	}
	// The executor's profile must differ from the reviewer's and the
	// acceptor's; the two may share one.
	for _, other := range []string{RoleReviewer, RoleAcceptor} {
		if executor, ok := profiles[RoleImplementer]; ok {
			if mate, ok := profiles[other]; ok && executor.ID == mate.ID {
				out = append(out, IdentityProblem{
					Code: ProbSameProfile, Role: other,
					Message: "「执行者」和「" + RoleName(other) + "」不能选同一个身份档案",
				})
			}
		}
	}
	// Delegated sessions inherit the bridge process environment: a variable
	// no profile sets would leak into "this role uses that profile".
	if names := eng.TaintedProcessEnv(processEnv); len(names) > 0 {
		out = append(out, IdentityProblem{
			Code: ProbProcessEnv,
			Message: "bridge 进程环境里带着不该有的变量（" + strings.Join(names, "、") +
				"）。请在不带这些变量的终端里重启 bridge",
			Names: names,
		})
	}
	if keys, ok := eng.TaintedManagedSettings(); !ok || len(keys) > 0 {
		problem := IdentityProblem{Code: ProbManagedSettings, Names: keys}
		switch {
		case !ok:
			problem.Message = "这台电脑上的企业托管 Claude 配置读不了，委托不能开始（" + strings.Join(eng.ManagedSettingsPaths(), "、") + "）"
		default:
			problem.Message = "这台电脑上有企业托管的 Claude 配置（" + strings.Join(eng.ManagedSettingsPaths(), "、") +
				"），它压得过 bridge 给委托会话的身份与模型，委托不能开始（" + strings.Join(keys, "、") + "）"
		}
		out = append(out, problem)
	}
	return out
}

func profileProblemCode(code string) string {
	if code == engine.OtherPlatform {
		return ProbOtherPlatform
	}
	return ProbNoCredential
}

// profileProblemText finishes the message of a profile problem. The variable
// names come from the adapter: which ones authenticate is its knowledge.
func profileProblemText(eng engine.Engine, problem engine.Problem, p Profile) string {
	name := "（" + p.Name + "）"
	if p.Name == "" {
		name = ""
	}
	if problem.Code == engine.OtherPlatform {
		return name + "里带着平台选择变量 " + problem.Key + "：委托会话只走档案的接口地址与凭据"
	}
	return name + "里没有凭据（需要 " + strings.Join(eng.CredentialNames(), "、") + " 之一）"
}

// RoleProblems returns the problems that refuse a round of one role: the
// role's own and those of the whole bridge. It is empty when the role may run.
func RoleProblems(problems []IdentityProblem, role string) []IdentityProblem {
	var out []IdentityProblem
	for _, p := range problems {
		if p.Role == "" || p.Role == role {
			out = append(out, p)
		}
	}
	return out
}

// DescribeIdentityProblems joins identity problems into one line.
func DescribeIdentityProblems(problems []IdentityProblem) string {
	parts := make([]string, 0, len(problems))
	for _, p := range problems {
		parts = append(parts, p.Message)
	}
	return strings.Join(parts, "；")
}
