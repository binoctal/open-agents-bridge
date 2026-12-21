package delegation

import (
	"context"
	"errors"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
	"github.com/binoctal/open-agents-bridge/internal/delegation/skill"
)

// The checks of the readiness report. bridge is always true — the answer
// comes from the bridge — and is listed so the report names all six.
const (
	CheckBridge        = "bridge"
	CheckCloud         = "cloud"
	CheckConfig        = "config"
	CheckProcessEnv    = "processEnv"
	CheckManagedConfig = "managedConfig"
	CheckToolchain     = "toolchain"
)

// ReadinessChecks lists the checks in the order of a report.
var ReadinessChecks = []string{CheckBridge, CheckCloud, CheckConfig, CheckProcessEnv, CheckManagedConfig, CheckToolchain}

// What to do about each kind of problem.
const (
	hintSettings   = "到网页的「委托」页改正后保存，再运行一次 open-agents-bridge delegate status"
	hintLocalFile  = "改正这个本地文件，或把它移走，再运行一次 open-agents-bridge delegate status"
	hintCloud      = "等云端恢复、网络通了以后再运行一次 open-agents-bridge delegate status"
	hintProcessEnv = "在不带这些变量的终端里重启 bridge"
	hintManaged    = "请联系单位的管理员，或换一台没有托管配置的电脑"
	hintToolchain  = "在带完整工具链的终端里重启 bridge"

	managedHeadline = "这台电脑上的 Claude 配置由单位托管，用不了委托"
)

// Readiness is the answer of `delegate status` without --id: whether a round
// could start now, what stands in the way and what to do about it, what is
// only worth knowing, the model list of each role's platform, and the
// delegations that exist.
type Readiness struct {
	ProjectLine string `json:"projectLine,omitempty"`

	Command  string             `json:"command"`
	Ready    bool               `json:"ready"`
	Checks   map[string]bool    `json:"checks"`
	Problems []ReadinessProblem `json:"problems"`
	Notices  []string           `json:"notices"`
	// Commander is the commander row as configured.
	Commander string `json:"commander,omitempty"`
	// Models holds one entry per delegated role.
	Models      map[string]RoleModels `json:"models"`
	Delegations []ReadinessDelegation `json:"delegations"`
	// EntrySkill is the state of the delegate-entry skill in the Claude Code
	// configuration of the user the bridge runs as (skill.EntryState):
	// current, outdated, missing or foreign; empty when not looked at.
	EntrySkill string `json:"entrySkill,omitempty"`
	Next       string `json:"next"`
}

// ReadinessProblem is one thing that keeps a round from starting, with the
// check it belongs to and what to do about it. Names holds variable and key
// names — never a value.
type ReadinessProblem struct {
	Check   string   `json:"check"`
	Message string   `json:"message"`
	Names   []string `json:"names,omitempty"`
	Hint    string   `json:"hint"`
}

// RoleModels is what the platform of one role offers, as far as it could be
// obtained.
type RoleModels struct {
	// Configured is the model of the role's row.
	Configured string `json:"configured"`
	// Available is false only when the platform's own list proves the model
	// cannot be used there.
	Available bool `json:"available"`
	// Listed is false when the platform gave no list.
	Listed bool `json:"listed"`
	// Total is the size of the list; Models holds at most fifty of it.
	Total  int      `json:"total"`
	Models []string `json:"models"`
	// Note says why there is no list, when there is none.
	Note string `json:"note,omitempty"`
}

// ReadinessDelegation is one delegation that exists, in a readiness report.
type ReadinessDelegation struct {
	DelegationID string `json:"delegationId"`
	Name         string `json:"name"`
	Title        string `json:"title,omitempty"`
	Workspace    string `json:"workspace"`
	Branch       string `json:"branch"`
	// Rounds is how many rounds were recorded; Running is the number of the
	// round that runs now, 0 when none does.
	Rounds  int `json:"rounds"`
	Running int `json:"running"`
	// ArchivedAt is when the delegation was archived (ADR 0006); nil while
	// it is not.
	ArchivedAt *time.Time `json:"archivedAt,omitempty"`
}

// readiness is the check before anything is started: it reads the config, the
// bridge's own environment and the engine's settings, and calls no model. A
// failure of the config pull does not end the report — what can be checked
// without the config still is.
func (e *Entry) readiness(ctx context.Context, req EntryRequest) Readiness {
	res := Readiness{
		Command:     CmdStatus,
		Checks:      map[string]bool{},
		Problems:    []ReadinessProblem{},
		Notices:     []string{},
		Models:      map[string]RoleModels{},
		Delegations: []ReadinessDelegation{},
	}
	for _, check := range ReadinessChecks {
		res.Checks[check] = true
	}
	fail := func(check, message string, names []string, hint string) {
		res.Checks[check] = false
		res.Problems = append(res.Problems, ReadinessProblem{Check: check, Message: message, Names: names, Hint: hint})
	}
	notice := func(text string) {
		if text != "" {
			res.Notices = append(res.Notices, text)
		}
	}

	cfg, err := e.projectConfig(ctx, req, &res.ProjectLine)
	pulled := err == nil
	configured := HasSavedConfig(err)
	if err != nil {
		// The cloud that cannot be reached, does not know the route, has not
		// enabled the account, or answers with an error, is a cloud problem;
		// a config that cannot be used is a config problem.
		check, hint := CheckCloud, hintCloud
		var ce *ConfigError
		if errors.As(err, &ce) && !cloudFailure(ce.Kind) {
			check, hint = CheckConfig, hintSettings
			// Only the local file's own invalidity points at the file: a
			// profile the cloud cannot find is fixed on the web, as its
			// message already says.
			if ce.Kind == ErrLocalFile {
				hint = hintLocalFile
			}
		}
		fail(check, err.Error(), nil, hint)
		cfg = &Config{}
	}

	// The engine of each role that has one this bridge knows.
	engines := e.roleEngines(cfg)

	// What the cloud sent and what this bridge can read of it. The commander's
	// row is not a round's to read: a problem in it alone only informs. A config
	// that did not come is checked for nothing else: the pull's failure is said
	// once, not as a config with every row missing.
	if pulled {
		for _, problem := range CheckSettings(cfg.Settings, e.opt.Engines) {
			what := problem.Field + "：" + problem.Reason
			if strings.HasPrefix(problem.Field, "roles."+RoleCommander+".") || problem.Field == "roles."+RoleCommander {
				notice("指挥者这一行有问题，只影响 open-agents-bridge delegate open，不影响委托的轮次 — " + what)
				continue
			}
			check, hint := CheckConfig, hintSettings
			if problem.Field == "installCommand" {
				hint = "到网页的「委托」页改正装依赖命令后保存，再运行 open-agents-bridge delegate init"
			}
			fail(check, what, nil, hint)
		}
	}

	// Who each role would run as.
	for _, problem := range e.identityProblems(cfg, engines) {
		switch problem.Code {
		case ProbProcessEnv:
			fail(CheckProcessEnv, problem.Message, problem.Names, hintProcessEnv)
		case ProbManagedSettings:
			// The report says the one sentence of the check, then where the
			// managed file is and which of its keys it is about — never a value.
			names, readable := e.managedDetail(engines)
			what := "托管配置读不了：" + strings.Join(names, "、")
			if readable {
				what = "托管配置里带着 " + strings.Join(names, "、")
			}
			fail(CheckManagedConfig, managedHeadline+"（"+what+"）", names, hintManaged)
		default:
			fail(CheckConfig, problem.Message, problem.Names, hintSettings)
		}
	}

	// Roles that read the project's or the machine's own settings need a
	// platform and credentials there.
	if pulled {
		if where := e.requestWorkspace(req); where != "" {
			for _, problem := range LocalSourceProblems(cfg, engines, where) {
				fail(CheckConfig, problem, nil, hintSettings)
			}
		}
	}

	// Which models each platform offers, and whether the configured one is
	// among them. A platform without a list is no problem: the list is a
	// check, not a requirement.
	var implementerModel string
	for _, role := range DelegatedRoles {
		row, ok := cfg.Settings.Role(role)
		if !ok {
			continue
		}
		entry := RoleModels{Configured: row.Model, Available: true, Models: []string{}}
		eng := engines[role]
		if eng == nil {
			entry.Note = "这个 bridge 不认识「" + row.Engine + "」这个引擎"
		} else {
			list := e.models.list(ctx, eng, cfg, role, nil, eng.ProbesHostModels())
			if list.Unverified {
				entry.Note = list.Note
			} else {
				entry.Listed, entry.Total, entry.Models = true, list.Total, head(list.Models, MaxModelsListed)
				change, problem := resolveModel(eng, row, list)
				if change != nil {
					row.Model = change.To
					entry.Note = change.Text
				}
				if problem != "" {
					entry.Available = false
					fail(CheckConfig, "「"+RoleName(role)+"」"+problem, nil, hintSettings)
				}
			}
		}
		res.Models[role] = entry
		if role == RoleImplementer {
			implementerModel = row.Model
		}
	}

	// Where the main session sits, next to what the commander row says. Both
	// are the user's own choice of how to start the main session: they inform.
	if row, ok := cfg.Settings.Role(RoleCommander); ok {
		res.Commander = CommanderSummary(row, cfg)
		if eng := engines[RoleCommander]; eng != nil {
			notice(CommanderNoticeForHost(eng, row, cfg, req.CommanderHost))
		}
	}
	if eng := engines[RoleImplementer]; eng != nil {
		if p, ok := cfg.Profile(RoleImplementer); ok {
			if refusal := CheckCommander(eng, req.CommanderHost, req.CommanderModel, req.CommanderModelAlias, req.CommanderModelAliasVariable, engineProfile(p), implementerModel); refusal != "" {
				notice("现在运行 delegate start 或 delegate send --role implementer 会被拒绝：" + refusal)
			}
		}
	}

	// Whether the bridge's own process can run a session of each engine.
	seen := map[string]bool{}
	for _, role := range DelegatedRoles {
		eng := engines[role]
		if eng == nil || seen[eng.ID()] {
			continue
		}
		seen[eng.ID()] = true
		if tc, ok := eng.(Toolchain); ok {
			if issue := tc.ToolchainIssue(e.pathEnv()); issue != "" {
				fail(CheckToolchain, issue, nil, hintToolchain)
			}
		}
	}

	// The resource group of delegated processes only informs: a machine
	// without it still delegates, at a lower priority and without caps
	// (ADR 0013, decision 7 — the degradation has to be visible).
	if e.opt.ResourceCapNotice != nil {
		notice(e.opt.ResourceCapNotice())
	}

	// The delegations that exist, newest first.
	delegations, err := e.opt.Records.List()
	if err != nil {
		notice("有些委托记录读不出来：" + err.Error())
	}
	sort.Slice(delegations, func(i, j int) bool { return delegations[i].CreatedAt.After(delegations[j].CreatedAt) })
	for _, d := range delegations {
		runs, _ := e.opt.Records.Runs(d.ID)
		res.Delegations = append(res.Delegations, ReadinessDelegation{
			DelegationID: d.ID, Name: d.Name, Title: d.Title, Workspace: d.Workspace, Branch: d.Branch,
			Rounds:     len(runs),
			Running:    e.opt.Rounds.Running(d.ID),
			ArchivedAt: d.ArchivedAt,
		})
	}

	// Whether Claude Code in any repository knows it can delegate. It never
	// keeps a round from starting: a workspace made by hand works without it.
	// With a saved config the bridge installs it here, so a refresh of the
	// web page right after saving is all a person has to do.
	if e.opt.EntrySkill != nil {
		res.EntrySkill = e.opt.EntrySkill(configured)
		switch res.EntrySkill {
		case skill.EntryStateMissing:
			notice("未安装委托入口：在网页「委托」页保存配置后 bridge 会自动装上；也可以现在运行 open-agents-bridge delegate setup")
		case skill.EntryStateOutdated:
			notice("委托入口不是最新版：运行 open-agents-bridge delegate setup 更新")
		}
	}

	res.Ready = true
	for _, check := range ReadinessChecks {
		res.Ready = res.Ready && res.Checks[check]
	}
	switch {
	case !res.Ready:
		res.Next = "先按 problems 里的 hint 处理，再运行一次 open-agents-bridge delegate status"
	case len(res.Delegations) == 0:
		res.Next = "运行 open-agents-bridge delegate init --repo <仓库路径> --verify-cmd \"<验证命令>\"，建一个委托工作区"
	default:
		res.Next = "到委托工作区里运行 open-agents-bridge delegate start --id <编号> --message -，发出第一轮；已有的委托见 delegations"
	}
	return res
}

// roleEngines is the engine of every role whose row names one this bridge
// knows, by role.
func (e *Entry) roleEngines(cfg *Config) map[string]engine.Engine {
	engines := map[string]engine.Engine{}
	for _, role := range append([]string{RoleCommander}, DelegatedRoles...) {
		if row, ok := cfg.Settings.Role(role); ok && e.opt.Engines[row.Engine] != nil {
			engines[role] = e.opt.Engines[row.Engine]
		}
	}
	return engines
}

// cloudFailure says whether a failed pull is the cloud's doing rather than a
// matter of what the user saved.
// HasSavedConfig says whether a config pull that ended with err shows the
// account has saved a delegation config: one that came, or one that came but
// cannot be used as it stands. A cloud that was not reached says nothing.
func HasSavedConfig(err error) bool {
	if err == nil {
		return true
	}
	var ce *ConfigError
	return errors.As(err, &ce) && (ce.Kind == ErrProfileMissing || ce.Kind == ErrInvalid)
}

// ConfigPullSettled says whether a pull that ended with err is an answer
// (configured or not) rather than a cloud that could not be asked yet.
func ConfigPullSettled(err error) bool {
	var ce *ConfigError
	if err == nil || !errors.As(err, &ce) {
		return err == nil
	}
	return ce.Kind != ErrUnreachable && ce.Kind != ErrCloudError
}

func cloudFailure(kind string) bool {
	switch kind {
	case ErrUnreachable, ErrUnsupported, ErrDisabled, ErrCloudError:
		return true
	}
	return false
}

// identityProblems runs the identity check of every delegated role with the
// engine of that role, and once per engine for the bridge as a whole.
func (e *Entry) identityProblems(cfg *Config, engines map[string]engine.Engine) []IdentityProblem {
	var out []IdentityProblem
	seenBridge := map[string]bool{}
	seenEngine := map[string]bool{}
	for _, role := range DelegatedRoles {
		eng := engines[role]
		if eng == nil {
			continue
		}
		problems := Reconcile(cfg, eng, e.opt.ProcessEnv)
		for _, p := range problems {
			switch {
			case p.Role == role:
				out = append(out, p)
			case p.Role == "" && !seenEngine[eng.ID()] && !seenBridge[p.Code]:
				seenBridge[p.Code] = true
				out = append(out, p)
			}
		}
		seenEngine[eng.ID()] = true
	}
	return out
}

// managedDetail says what is wrong with the managed settings, for the first
// engine in use that has a problem with them: where the managed file is and
// which of its keys override a delegated session, or that it cannot be read.
// It holds key names and paths, never a value.
func (e *Entry) managedDetail(engines map[string]engine.Engine) ([]string, bool) {
	seen := map[string]bool{}
	for _, role := range DelegatedRoles {
		eng := engines[role]
		if eng == nil || seen[eng.ID()] {
			continue
		}
		seen[eng.ID()] = true
		if keys, ok := eng.TaintedManagedSettings(); !ok {
			return eng.ManagedSettingsPaths(), false
		} else if len(keys) > 0 {
			return keys, true
		}
	}
	return nil, true
}

// pathEnv is the PATH the toolchain is looked up in.
func (e *Entry) pathEnv() string {
	if e.opt.PathEnv != "" {
		return e.opt.PathEnv
	}
	return os.Getenv("PATH")
}
