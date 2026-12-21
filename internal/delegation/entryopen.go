package delegation

import (
	"context"
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// Kinds of identity `delegate open` answers with.
const (
	OpenKindHostLogin = IdentityHostLogin
	OpenKindEnv       = "env"
)

// OpenResult is the answer of `delegate open`: what the main session is to be
// started with. For the host login it is the model alone. For a profile it is
// an environment, which carries the profile's credentials: it goes over the
// socket into the memory of the command that asked and is written nowhere.
type OpenResult struct {
	Command string            `json:"command"`
	Status  string            `json:"status"`
	Kind    string            `json:"kind,omitempty"`
	Model   string            `json:"model,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	// Workspace is the delegation workspace the main session is to run in,
	// when an id was given.
	Workspace string `json:"workspace,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// open says how the main session — the commander — is to be started on the
// platform and with the model its row names. It starts nothing itself: the
// command line replaces itself with the main session, or reports the refusal.
func (e *Entry) open(ctx context.Context, req EntryRequest, out replyWriter) {
	res := OpenResult{Command: CmdOpen, Status: StatusRefused}
	refuse := func(reason string) { res.Reason = reason; _ = out.result(res) }

	// The local file of the source repository takes the card over field by
	// field (ADR 0019); a file that cannot be used refuses the command.
	cfg, _, _, err := pullEffectiveConfig(ctx, e.opt.PullConfig, e.requestProject(req), e.requestRepoRoot(req))
	if err != nil {
		refuse("拉不到委托配置：" + err.Error())
		return
	}
	// The gate-check hook reads the effective setting — after the local
	// file's field-level takeover — never the cloud card alone.
	_ = WriteGateEnabled(e.opt.Records.ConfigDir(), cfg.Settings.GateOn())
	// Only the commander's row is read here; the delegated roles are not this
	// command's to check.
	for _, problem := range CheckSettings(cfg.Settings, e.opt.Engines) {
		if problem.Field == "roles."+RoleCommander || strings.HasPrefix(problem.Field, "roles."+RoleCommander+".") {
			refuse("指挥者这一行有问题：" + problem.Reason)
			return
		}
	}
	row, _ := cfg.Settings.Role(RoleCommander)
	eng := e.opt.Engines[row.Engine]
	res.Model = row.Model

	if req.DelegationID != "" {
		d, err := e.opt.Records.Load(req.DelegationID)
		if err != nil {
			refuse(err.Error())
			return
		}
		if err := d.CheckWorkspace(); err != nil {
			refuse("这个委托的工作区不能用了：" + err.Error())
			return
		}
		res.Workspace = d.Workspace
	}

	// A managed setting overrides whatever the main session is started with,
	// for the host login and for a profile alike.
	if keys, ok := eng.TaintedManagedSettings(); !ok || len(keys) > 0 {
		what := "读不了"
		if ok {
			what = "里面带着 " + strings.Join(keys, "、")
		}
		refuse("这台电脑上有企业托管的 Claude 配置（" + strings.Join(eng.ManagedSettingsPaths(), "、") + "），它压得过 bridge 给主会话的身份与模型，" +
			"delegate open 不能用：" + what)
		return
	}

	switch row.Identity.Kind {
	case IdentityHostLogin:
		res.Kind, res.Status = OpenKindHostLogin, "ready"
	case IdentityProfile:
		p, ok := cfg.Profile(RoleCommander)
		if !ok {
			refuse("指挥者选的身份档案在云端已经不存在，请到网页的「委托」页重新选择")
			return
		}
		profile := engineProfile(p)
		if problem := eng.ProfileProblem(profile); !problem.None() {
			refuse("「指挥者」选的身份档案" + profileProblemText(eng, problem, p))
			return
		}
		// The same launch environment a delegated session of this profile
		// would get, minus what belongs to a session of the bridge's own.
		res.Kind, res.Status = OpenKindEnv, "ready"
		res.Env = eng.LaunchEnv(engine.LaunchInput{Profile: profile, Model: row.Model})
	default:
		refuse("指挥者的身份写法不认识")
	}
	if res.Status == "ready" {
		e.opt.Logf("委托：主会话按「%s」启动（%s）", res.Kind, row.Model)
	}
	_ = out.result(res)
}
