package delegation

import (
	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// LocalSourceProblems says, for each delegated role whose row uses a local
// config source (project or global, ADR 0005), why a round of it would be
// refused in workspace: no platform or credentials in the project's or the
// machine's settings, or an engine that has no local sources. A row of an
// engine this bridge does not know is left to the settings check.
func LocalSourceProblems(cfg *Config, engines map[string]engine.Engine, workspace string) []string {
	var problems []string
	for _, role := range DelegatedRoles {
		row, ok := cfg.Settings.Role(role)
		if !ok || !IsLocalSource(row.Identity.Kind) {
			continue
		}
		eng := engines[role]
		if eng == nil {
			continue
		}
		local, ok := eng.(engine.LocalSources)
		if !ok {
			problems = append(problems, "「"+RoleName(role)+"」的引擎不支持项目配置/全局配置，请选一个身份档案")
			continue
		}
		var snapshot []byte
		if row.Identity.Kind == IdentityGlobal {
			var err error
			if snapshot, err = local.GlobalSnapshot(); err != nil {
				problems = append(problems, "「"+RoleName(role)+"」读不了本机全局配置："+err.Error())
				continue
			}
		}
		if problem := local.LocalSourceProblem(row.Identity.Kind, workspace, snapshot); problem != "" {
			problems = append(problems, "「"+RoleName(role)+"」"+problem)
		}
	}
	return problems
}

// requestWorkspace is where a command's rounds would read project settings:
// the named delegation's workspace, else the repository or directory the
// command names.
func (e *Entry) requestWorkspace(req EntryRequest) string {
	if req.DelegationID != "" {
		if d, err := e.opt.Records.Load(req.DelegationID); err == nil {
			return d.Workspace
		}
		return ""
	}
	if req.Repo != "" {
		return req.Repo
	}
	return req.Cwd
}
