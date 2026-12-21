package delegation

// `delegate config` (ADR 0019): init exports the effective configuration of
// the repository into its local file .open-agents/delegation.json; show says
// the effective configuration and which of its fields the file takes over.
// Both need the cloud card, so they are entry commands of the bridge, which
// holds the token.

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Actions of `delegate config`.
const (
	ConfigActionInit = "init"
	ConfigActionShow = "show"
)

// ConfigResult is the answer of `delegate config`.
type ConfigResult struct {
	Command string `json:"command"`
	Action  string `json:"action"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	// Path is the local file's absolute path: the one init wrote, or the one
	// in effect for show. Exists tells init's refusal apart: the file was
	// already there, nothing was written, and the command line ends with
	// exit code 2.
	Path   string `json:"path,omitempty"`
	Exists bool   `json:"exists,omitempty"`
	// SettingsProblem marks init's refusal to export a cloud card this bridge
	// would itself reject; the command line ends with exit code 2 as well.
	SettingsProblem bool `json:"settingsProblem,omitempty"`
	// Source is the effective configuration source: "local-file", "project"
	// or "account".
	Source  string           `json:"source,omitempty"`
	Project string           `json:"project,omitempty"`
	Roles   []ConfigRoleShow `json:"roles,omitempty"`
	// TopFields are the fields outside the roles — timeoutMinutes,
	// implementerPermission, installCommand, gateEnabled, templates.* — by
	// where the effective value comes from.
	TopFromFile  []string `json:"topFromFile,omitempty"`
	TopFromCloud []string `json:"topFromCloud,omitempty"`
	// Text is the human reading of show; init's says what was written.
	Text string `json:"text,omitempty"`
}

// ConfigRoleShow is one role of `delegate config show`.
type ConfigRoleShow struct {
	Role           string `json:"role"`
	Engine         string `json:"engine"`
	Model          string `json:"model"`
	Identity       string `json:"identity"`
	TimeoutMinutes int    `json:"timeoutMinutes,omitempty"`
	// FromFile and FromCloud are the role's fields — engine, identity,
	// model, timeoutMinutes — by where the effective value comes from.
	FromFile  []string `json:"fromFile,omitempty"`
	FromCloud []string `json:"fromCloud,omitempty"`
}

// config answers `delegate config`. The action is show when none was given.
func (e *Entry) config(ctx context.Context, req EntryRequest, out replyWriter) {
	action := req.ConfigAction
	if action == "" {
		action = ConfigActionShow
	}
	res := ConfigResult{Command: CmdConfig, Action: action, Status: StatusRefused}
	refuse := func(reason string) { res.Reason = reason; _ = out.result(res) }

	root := e.requestRepoRoot(req)
	if root == "" {
		refuse("推断不出这个目录属于哪个仓库：在项目的仓库目录里运行，或用 --repo 给出仓库的绝对路径")
		return
	}
	project := e.requestProject(req)
	res.Project = project

	if action == ConfigActionInit {
		e.configInit(ctx, project, root, res, out)
		return
	}
	e.configShow(ctx, project, root, res, out)
}

// configInit exports the cloud card as the repository's local file. A file
// that is already there is never touched: the export is refused and the
// command line ends with exit code 2.
func (e *Entry) configInit(ctx context.Context, project, root string, res ConfigResult, out replyWriter) {
	refuse := func(reason string) { res.Reason = reason; _ = out.result(res) }

	// The cloud card, not a merge: no file may exist yet — the check below
	// and the atomic write together close the race — so the effective
	// configuration is the cloud card as it is now.
	cfg, err := e.opt.PullConfig(ctx, project)
	if err != nil {
		refuse("拉不到委托配置：" + err.Error())
		return
	}
	if cfg == nil {
		refuse("云端没有给出委托配置")
		return
	}
	if problems := CheckSettings(cfg.Settings, e.opt.Engines); len(problems) > 0 {
		parts := make([]string, 0, len(problems))
		for _, problem := range problems {
			parts = append(parts, problem.Field+"："+problem.Reason)
		}
		res.SettingsProblem = true
		refuse("云端委托卡本身的配置有问题，不能导出成本地文件（导出后每条命令都会被拒）：" + strings.Join(parts, "；") + "。请先到网页的「委托」页改正并保存")
		return
	}
	file, err := exportLocalFile(cfg)
	if err != nil {
		refuse(err.Error())
		return
	}
	path := LocalConfigPath(root)
	if err := WriteLocalFile(root, file, false); err != nil {
		if errors.Is(err, ErrLocalConfigExists) {
			res.Exists = true
			res.Path = path
			res.Reason = "本地配置文件已经存在：" + path + "。要重新导出，请先自己改名或移走它"
			_ = out.result(res)
			return
		}
		refuse("写不出本地配置文件：" + err.Error())
		return
	}
	res.Status = "ok"
	res.Path = path
	res.Source = EffectiveConfigSource(cfg)
	res.Text = "已把当前生效的委托配置写进 " + path + "。改里面的字段就会按字段覆盖云端卡；改完用 open-agents-bridge delegate config show 看生效结果。"
	_ = out.result(res)
}

// exportLocalFile shapes the cloud card as a local file of version 1, with
// every field written. A profile identity is written by the name the cloud
// card carries for the role — never the id, never any of the profile's
// content.
func exportLocalFile(cfg *Config) (*LocalFile, error) {
	file := &LocalFile{Version: 1, Roles: map[string]LocalRole{}}
	for _, role := range append([]string{RoleCommander}, DelegatedRoles...) {
		row, ok := cfg.Settings.Role(role)
		if !ok {
			return nil, fmt.Errorf("云端卡缺「%s」这一行，导不出来", RoleName(role))
		}
		engine, model := row.Engine, row.Model
		out := &LocalRole{Engine: &engine, Model: &model}
		switch row.Identity.Kind {
		case IdentityProfile:
			name := ""
			if p, ok := cfg.Profiles[role]; ok {
				name = p.Name
			}
			if row.Identity.Name != "" {
				name = row.Identity.Name
			}
			if name == "" {
				return nil, fmt.Errorf("「%s」的身份档案在云端卡里没有名字，导不出来；请改用 project 或 global 后重试", RoleName(role))
			}
			out.Identity = &LocalIdentity{Kind: IdentityProfile, Name: name}
		case IdentityHostLogin, IdentityProject, IdentityGlobal:
			out.Identity = &LocalIdentity{Kind: row.Identity.Kind}
		default:
			return nil, fmt.Errorf("「%s」的身份写法不认识，导不出来", RoleName(role))
		}
		// Only the delegated roles may carry a timeout in the file; zero is
		// no setting and stays unwritten, which reads as the same value.
		if role != RoleCommander && row.TimeoutMinutes != 0 {
			minutes := row.TimeoutMinutes
			out.TimeoutMinutes = &minutes
		}
		file.Roles[role] = *out
	}
	timeout := cfg.Settings.TimeoutMinutes
	file.TimeoutMinutes = &timeout
	permission := cfg.Settings.ImplementerPermission
	file.ImplementerPermission = &permission
	install := cfg.Settings.InstallCommand
	file.InstallCommand = &install
	gate := cfg.Settings.GateOn()
	file.GateEnabled = &gate
	task, review, acceptance := cfg.Settings.Templates.Task, cfg.Settings.Templates.Review, cfg.Settings.Templates.Acceptance
	file.Templates = &LocalTemplates{Task: &task, Review: &review, Acceptance: &acceptance}
	return file, nil
}

// configShow says the effective configuration and, field by field, where it
// comes from.
func (e *Entry) configShow(ctx context.Context, project, root string, res ConfigResult, out replyWriter) {
	refuse := func(reason string) { res.Reason = reason; _ = out.result(res) }

	cfg, file, path, err := pullEffectiveConfig(ctx, e.opt.PullConfig, project, root)
	if err != nil {
		refuse("拉不到委托配置：" + err.Error())
		return
	}
	// The gate-check hook reads the effective setting — after the local
	// file's field-level takeover — never the cloud card alone.
	_ = WriteGateEnabled(e.opt.Records.ConfigDir(), cfg.Settings.GateOn())
	shown := BuildConfigShow(cfg, file)
	res.Status = "ok"
	res.Path = path
	res.Source = shown.Source
	res.Roles = shown.Roles
	res.TopFromFile = shown.TopFromFile
	res.TopFromCloud = shown.TopFromCloud
	res.Text = configShowText(res, cfg)
	_ = out.result(res)
}

// ConfigShowData is the machine-readable form of `delegate config show`: the
// effective values plus, field by field, whether each came from the local
// file or stayed with the cloud card.
type ConfigShowData struct {
	Source       string           `json:"source"`
	Roles        []ConfigRoleShow `json:"roles"`
	TopFromFile  []string         `json:"topFromFile,omitempty"`
	TopFromCloud []string         `json:"topFromCloud,omitempty"`
}

// BuildConfigShow works out the provenance view of an effective config. It is
// the one implementation shared by the local `delegate config show` command
// and the server-WS local-config command channel (ADR 0019).
func BuildConfigShow(cfg *Config, file *LocalFile) ConfigShowData {
	out := ConfigShowData{Source: EffectiveConfigSource(cfg), Roles: []ConfigRoleShow{}}
	for _, role := range append([]string{RoleCommander}, DelegatedRoles...) {
		row, _ := cfg.Settings.Role(role)
		shown := ConfigRoleShow{
			Role:           role,
			Engine:         row.Engine,
			Model:          row.Model,
			Identity:       identityName(row.Identity),
			TimeoutMinutes: row.TimeoutMinutes,
		}
		var lr *LocalRole
		if file != nil && file.Roles != nil {
			if row, ok := file.Roles[role]; ok {
				lr = &row
			}
		}
		for _, field := range []string{"engine", "identity", "model", "timeoutMinutes"} {
			fromFile := false
			if lr != nil {
				switch field {
				case "engine":
					fromFile = lr.Engine != nil
				case "identity":
					fromFile = lr.Identity != nil
				case "model":
					fromFile = lr.Model != nil
				case "timeoutMinutes":
					fromFile = lr.TimeoutMinutes != nil
				}
			}
			if fromFile {
				shown.FromFile = append(shown.FromFile, field)
			} else {
				shown.FromCloud = append(shown.FromCloud, field)
			}
		}
		out.Roles = append(out.Roles, shown)
	}
	for _, field := range []string{"timeoutMinutes", "implementerPermission", "installCommand", "gateEnabled", "templates.task", "templates.review", "templates.acceptance"} {
		fromFile := false
		if file != nil {
			switch field {
			case "timeoutMinutes":
				fromFile = file.TimeoutMinutes != nil
			case "implementerPermission":
				fromFile = file.ImplementerPermission != nil
			case "installCommand":
				fromFile = file.InstallCommand != nil
			case "gateEnabled":
				fromFile = file.GateEnabled != nil
			case "templates.task":
				fromFile = file.Templates != nil && file.Templates.Task != nil
			case "templates.review":
				fromFile = file.Templates != nil && file.Templates.Review != nil
			case "templates.acceptance":
				fromFile = file.Templates != nil && file.Templates.Acceptance != nil
			}
		}
		if fromFile {
			out.TopFromFile = append(out.TopFromFile, field)
		} else {
			out.TopFromCloud = append(out.TopFromCloud, field)
		}
	}
	return out
}

// configShowText is the human reading of show: the source and the file first,
// then one line per role.
func configShowText(res ConfigResult, cfg *Config) string {
	var b strings.Builder
	source := configSourceName(res.Source)
	if res.Source == ConfigSourceLocalFile {
		fmt.Fprintf(&b, "配置来源：%s（%s）\n", source, res.Path)
	} else {
		fmt.Fprintf(&b, "配置来源：%s（没有本地文件接管）\n", source)
	}
	for _, role := range res.Roles {
		timeout := "默认"
		if role.TimeoutMinutes != 0 {
			timeout = fmt.Sprintf("%d 分钟", role.TimeoutMinutes)
		}
		fmt.Fprintf(&b, "%s：引擎 %s，模型 %s，身份 %s，单轮时限 %s", RoleName(role.Role), orDash(role.Engine), orDash(role.Model), role.Identity, timeout)
		if len(role.FromFile) > 0 {
			fmt.Fprintf(&b, "；来自文件：%s", strings.Join(role.FromFile, "、"))
		}
		b.WriteString("\n")
	}
	if len(res.TopFromFile) > 0 {
		fmt.Fprintf(&b, "顶层字段来自文件：%s\n", strings.Join(res.TopFromFile, "、"))
	}
	if len(res.TopFromCloud) > 0 && res.Source == ConfigSourceLocalFile {
		fmt.Fprintf(&b, "顶层字段来自云端卡：%s\n", strings.Join(res.TopFromCloud, "、"))
	}
	return strings.TrimRight(b.String(), "\n")
}
