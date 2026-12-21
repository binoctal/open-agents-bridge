package mcpserver

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/delegation"
)

// instructions is what the server tells the main session about itself.
const instructions = `open-agents 委托：把一块工作交给便宜模型的执行者去做，再让评审者、验收者看。
工具与 open-agents-bridge delegate 的子命令一一对应，检查与结果完全相同；拆任务、派给谁、改计划、判定验收都由你决定。
看这个项目的委托进度（不用编号）用 delegate_list。常见顺序：delegate_status（这台电脑能否开始）→ delegate_init（建委托工作区，得到委托编号）→ delegate_start（任务书交给执行者，立即返回）→ delegate_wait（等这一轮结束，读结果）→ delegate_send 给评审者/验收者 → delegate_wait → delegate_merge → delegate_archive。适合自己做的工作先记一条 delegate_decide，改代码才不被闸门拦。
第一轮实现之后完成标准冻结：再写【完成标准】时，原文一律用 delegate_criteria 取、整段贴进去，不要凭记忆重写。
start/send 交出这一轮就返回；delegate_wait 可能要很久，Claude Code 会把它转到后台，结束时通知你。任务书的格式见委托工作区里的 delegate-task 技能，格式不对会被拒（退出码 2）。
需要 bridge 已在这台电脑上运行；这些工具不会代为启动 bridge。`

// Arguments are every argument a tool takes; each tool reads its own.
type Arguments struct {
	Machine       string `json:"machine,omitempty"`
	ID            string `json:"id,omitempty"`
	Role          string `json:"role,omitempty"`
	Message       string `json:"message,omitempty"`
	Fresh         bool   `json:"fresh,omitempty"`
	Explore       bool   `json:"explore,omitempty"`
	Readback      bool   `json:"readback,omitempty"`
	Timeout       int    `json:"timeout,omitempty"`
	Repo          string `json:"repo,omitempty"`
	Name          string `json:"name,omitempty"`
	Title         string `json:"title,omitempty"`
	Group         string `json:"group,omitempty"`
	VerifyCommand string `json:"verify_cmd,omitempty"`
	NoVerify      bool   `json:"no_verify_cmd,omitempty"`
	Refresh       bool   `json:"refresh,omitempty"`
	Only          string `json:"only,omitempty"`
	CommitMessage string `json:"commit_message,omitempty"`
	Force         bool   `json:"force,omitempty"`
	ReasonKind    string `json:"reason_kind,omitempty"`
	Reason        string `json:"reason,omitempty"`
	UserSaid      string `json:"user_said,omitempty"`
	Decision      string `json:"decision,omitempty"`
	All           bool   `json:"all,omitempty"`
	Set           string `json:"set,omitempty"`
	Clear         bool   `json:"clear,omitempty"`
	Add           bool   `json:"add,omitempty"`
	Remove        bool   `json:"remove,omitempty"`
	Scope         string `json:"scope,omitempty"`
	Action        string `json:"action,omitempty"`
	groupGiven    bool
	setGiven      bool
	timeoutGiven  bool
}

// UnmarshalJSON remembers whether group, set and timeout were present: an
// empty group is a value of its own for regroup, an empty set is a missing
// plan text rather than a read, and a zero timeout is still a value to check.
func (a *Arguments) UnmarshalJSON(data []byte) error {
	type wire Arguments
	var decoded wire
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&decoded); err != nil {
		return err
	}
	*a = Arguments(decoded)
	var present map[string]json.RawMessage
	if err := json.Unmarshal(data, &present); err != nil {
		return err
	}
	_, a.groupGiven = present["group"]
	_, a.setGiven = present["set"]
	_, a.timeoutGiven = present["timeout"]
	return nil
}

// tool is one delegation command as a tool.
type tool struct {
	name        string
	command     string
	description string
	// props are the arguments the tool takes, required first.
	props    []string
	required []string
}

// propSchemas are the JSON schemas of the arguments.
var propSchemas = map[string]map[string]any{
	"machine":        {"type": "string", "description": "电脑名（配对时的名字）；只配对了一台或只有一台的 bridge 在跑时不用给"},
	"id":             {"type": "string", "description": "编号：多数工具是委托编号（如 dl-a1b2c3）；delegate_auth 中是持续授权编号（sa-a1b2c3）"},
	"role":           {"type": "string", "enum": []string{delegation.RoleImplementer, delegation.RoleReviewer, delegation.RoleAcceptor}, "description": "交给哪个角色：implementer 执行者、reviewer 评审者、acceptor 验收者"},
	"message":        {"type": "string", "description": "任务书全文"},
	"fresh":          {"type": "boolean", "description": "执行者开一个新会话，不接着上一轮"},
	"explore":        {"type": "boolean", "description": "执行者只读探索，不改文件"},
	"readback":       {"type": "boolean", "description": "执行者先复述任务、等你确认再动手"},
	"timeout":        {"type": "integer", "description": "只覆盖这一轮的单轮时限（分钟）；小于 5 拒绝，大于 180 按 180 执行"},
	"repo":           {"type": "string", "description": "源仓库路径；不给就用当前目录"},
	"name":           {"type": "string", "description": "工作区名（英文短名）"},
	"title":          {"type": "string", "description": "给人看的标题，≤40 字"},
	"group":          {"type": "string", "description": "委托归属的事情，≤20 字"},
	"verify_cmd":     {"type": "string", "description": "执行者每轮之后 bridge 在工作区跑的验证命令；不给则按仓库自动识别"},
	"no_verify_cmd":  {"type": "boolean", "description": "不跑验证命令"},
	"refresh":        {"type": "boolean", "description": "再拷一次源仓库的本地设置"},
	"only":           {"type": "string", "description": "只为这些子模块/兄弟仓库建工作树，逗号分隔"},
	"commit_message": {"type": "string", "description": "提交信息"},
	"force":          {"type": "boolean", "description": "工作区里还有没提交或没合回的工作也删（会丢掉这些工作）"},
	"reason_kind":    {"type": "string", "enum": delegation.SelfDecisionKinds, "description": "为什么自己做：small 事小、discussion 只是讨论、user_asked 用户点名要你做、delegation_infra 委托基础设施本身、other 其他"},
	"reason":         {"type": "string", "description": "一句话说明为什么自己做（只留在这台机器上，只有类别在平台询问时离开本机）"},
	"user_said":      {"type": "string", "description": "用户在对话里同意继续、变更定案或给出持续授权的原话，照抄记下"},
	"decision":       {"type": "string", "description": "要解除的定案编号，逗号分隔，如 D1,D2"},
	"all":            {"type": "boolean", "description": "连已归档的委托也列出来"},
	"set":            {"type": "string", "description": "整段替换当前项目计划，1 到 4000 码点，可多行"},
	"clear":          {"type": "boolean", "description": "清除当前项目的计划"},
	"add":            {"type": "boolean", "description": "新增一条持续授权记录"},
	"remove":         {"type": "boolean", "description": "删除 id 指出的持续授权记录"},
	"scope":          {"type": "string", "description": "持续授权覆盖的范围，最多 120 码点"},
	"action":         {"type": "string", "enum": []string{"init", "show"}, "description": "init 把当前生效配置导出成本地文件；show 看生效配置与各字段来源"},
}

var tools = []tool{
	{name: "delegate_list", command: delegation.CmdList,
		description: "列出当前项目（按会话所在目录判断）的委托，不用知道编号：每个委托的各轮阶段（实现/评审/验收，✓ ✗ ● ⏸ ○）、正在跑的那一轮、它在等什么、遇到的问题。结果里的 text 是给用户看的阶段图，原样贴给用户，再解释问题和下一步。",
		props:       []string{"all", "machine"}},
	{name: "delegate_plan", command: delegation.CmdPlan,
		description: "读、整段替换或清除当前项目的多委托计划。计划只是本机记录，给你和用户查；bridge 不判断它、不拿它接闸门，也不会上报。",
		props:       []string{"set", "clear", "machine"}},
	{name: "delegate_auth", command: delegation.CmdAuth,
		description: "记录、列出或删除用户明说过的持续授权。add 时 scope 写范围，user_said 必须照抄用户对话原话，bridge 不生成也不改写；它只是凭据，不是闸门，没有任何代码拿它放行。",
		props:       []string{"add", "remove", "id", "scope", "user_said", "machine"}},
	{name: "delegate_status", command: delegation.CmdStatus,
		description: "看一个委托的现状：有没有轮次在跑、各轮怎么结束的、遇到了什么问题（problems）。不给 id 时说这台电脑现在能不能开始委托。",
		props:       []string{"id", "machine"}},
	{name: "delegate_init", command: delegation.CmdInit,
		description: "建一个委托的工作区（git worktree，含子模块与兄弟仓库），装依赖、放好技能，返回委托编号。给 id 时不新建，只在那个委托的工作区里重跑安装和技能、换验证命令。",
		props:       []string{"repo", "name", "title", "group", "readback", "id", "verify_cmd", "no_verify_cmd", "refresh", "only", "machine"}},
	{name: "delegate_regroup", command: delegation.CmdRegroup,
		description: "改一个已有委托的归属；group 是归属名（≤20 字，空字符串表示清空）。只改归属，不动标题、轮次、合并或归档状态。",
		props:       []string{"id", "group", "machine"}, required: []string{"id", "group"}},
	{name: "delegate_start", command: delegation.CmdStart,
		description: "开始第一轮：任务书交给执行者。交出去就返回（排队或已在跑），用 delegate_wait 等结果。等同 delegate_send 角色 implementer。",
		props:       []string{"id", "message", "explore", "readback", "timeout", "machine"}, required: []string{"id", "message"}},
	{name: "delegate_send", command: delegation.CmdSend,
		description: "把一轮任务交给执行者、评审者或验收者。交出去就返回（排队或已在跑），用 delegate_wait 等结果。",
		props:       []string{"id", "role", "message", "fresh", "explore", "readback", "timeout", "machine"}, required: []string{"id", "role", "message"}},
	{name: "delegate_wait", command: delegation.CmdWait,
		description: "等这个委托当前这一轮结束（或因额度暂停），返回这一轮的结果；没有轮次在跑时返回最近一轮的结果。可能要很久；它从不停止这一轮。结果里的 problems 是这一轮遇到的问题（额度、排队、被拒、失败、超时等），每条都要告诉用户。",
		props:       []string{"id", "machine"}, required: []string{"id"}},
	{name: "delegate_criteria", command: delegation.CmdCriteria,
		description: "只读：打印这个委托冻结的全部完成标准原文（作废的也在），已经是【完成标准】一段，原样贴进下一条带完成标准的任务书，只在原文后标「作废」或接着新增编号。还没冻结（第一轮实现之前）时什么都不打印，进度里说明原因。",
		props:       []string{"id", "machine"}, required: []string{"id"}},
	{name: "delegate_cancel", command: delegation.CmdCancel,
		description: "取消这个委托正在跑或在排队的那一轮。",
		props:       []string{"id", "machine"}, required: []string{"id"}},
	{name: "delegate_unlock", command: delegation.CmdUnlock,
		description: "解开返工闸门（连续检查不过、状态 needs_human 后执行者轮被拒）。只在用户在对话里明确说继续之后用，user_said 照抄用户原话；用户没开口不许调。",
		props:       []string{"id", "user_said", "machine"}, required: []string{"id", "user_said"}},
	{name: "delegate_lock_release", command: delegation.CmdLockRelease,
		description: "解除这个委托对已定案条目的锁定（不是返工闸门 unlock）：用户明确拍板变更定案后用，decision 是编号（逗号分隔），user_said 照抄用户原话。只对这一个委托生效，list 里可见。",
		props:       []string{"id", "decision", "user_said", "machine"}, required: []string{"id", "decision", "user_said"}},
	{name: "delegate_merge", command: delegation.CmdMerge,
		description: "把各轮的改动在委托的每个仓库里提交到委托分支（先子模块、后主仓库）；不动源仓库，结果里写着怎样合回去。",
		props:       []string{"id", "commit_message", "machine"}, required: []string{"id", "commit_message"}},
	{name: "delegate_archive", command: delegation.CmdArchive,
		description: "归档委托：删掉它的工作区，保留委托分支与轮次记录，此后不再接新轮次。有没提交或没合回的工作时默认拒绝。",
		props:       []string{"id", "force", "machine"}, required: []string{"id"}},
	{name: "delegate_decide", command: delegation.CmdDecide,
		description: "记一条自做：这个会话自己做了这块工作（事小、只是讨论、用户点名、或委托基础设施本身），此后这个会话在这个仓库改代码不再被闸门拦。说明文字只留在这台机器上。",
		props:       []string{"reason_kind", "reason", "repo", "machine"}, required: []string{"reason_kind", "reason"}},
	{name: "delegate_config", command: delegation.CmdConfig,
		description: "本地委托配置文件（仓库根的 .open-agents/delegation.json）：action=init 把当前生效的云端卡导出成这个文件（全字段写全；档案身份只写名字，绝不写档案内容；文件已存在时拒绝，要先自己改名或移走）；action=show 看生效配置的来源、文件路径、每个角色的引擎/身份/模型/时限，以及哪些字段来自文件、哪些来自云端卡。仓库定位与 delegate_init 相同。",
		props:       []string{"action", "repo", "machine"}, required: []string{"action"}},
}

func toolNamed(name string) (tool, bool) {
	for _, t := range tools {
		if t.name == name {
			return t, true
		}
	}
	return tool{}, false
}

func toolList() []map[string]any {
	list := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		props := map[string]any{}
		for _, p := range t.props {
			props[p] = propSchemas[p]
		}
		schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(t.required) > 0 {
			schema["required"] = t.required
		}
		entry := map[string]any{"name": t.name, "description": t.description, "inputSchema": schema}
		if t.command == delegation.CmdStatus || t.command == delegation.CmdWait || t.command == delegation.CmdList || t.command == delegation.CmdCriteria {
			entry["annotations"] = map[string]any{"readOnlyHint": true}
		}
		list = append(list, entry)
	}
	return list
}

// call turns the arguments into the delegation command. An argument the tool
// does not take is refused, as the command line refuses a flag it does not
// have; the rest of the checks are the command's own.
func (t tool) call(a Arguments) (delegation.Call, string, string) {
	given := map[string]bool{
		"machine": a.Machine != "", "id": a.ID != "", "role": a.Role != "", "message": a.Message != "",
		"fresh": a.Fresh, "explore": a.Explore, "readback": a.Readback, "timeout": a.timeoutGiven, "repo": a.Repo != "",
		"name": a.Name != "", "title": a.Title != "", "group": a.Group != "" || a.groupGiven, "verify_cmd": a.VerifyCommand != "",
		"no_verify_cmd": a.NoVerify, "refresh": a.Refresh, "only": a.Only != "",
		"commit_message": a.CommitMessage != "", "force": a.Force,
		"reason_kind": a.ReasonKind != "", "reason": a.Reason != "", "user_said": a.UserSaid != "",
		"decision": a.Decision != "", "all": a.All,
		"set": a.setGiven, "clear": a.Clear, "add": a.Add, "remove": a.Remove, "scope": a.Scope != "",
		"action": a.Action != "",
	}
	takes := map[string]bool{}
	for _, p := range t.props {
		takes[p] = true
	}
	var extra []string
	for name, set := range given {
		if set && !takes[name] {
			extra = append(extra, name)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		return delegation.Call{}, "", t.name + " 不接受这些参数：" + strings.Join(extra, ", ")
	}
	for _, r := range t.required {
		if !given[r] {
			return delegation.Call{}, "", t.name + " 缺少参数：" + r
		}
	}
	if a.timeoutGiven && a.Timeout < delegation.MinTimeoutMinutes {
		return delegation.Call{}, "", delegation.ErrTimeoutOverride.Error()
	}
	call := delegation.Call{
		Command:        t.command,
		DelegationID:   a.ID,
		Role:           a.Role,
		Fresh:          a.Fresh,
		Explore:        a.Explore,
		Readback:       a.Readback,
		TimeoutMinutes: a.Timeout,
		Repo:           a.Repo,
		Name:           a.Name,
		Title:          a.Title,
		Group:          a.Group,
		VerifyCommand:  a.VerifyCommand,
		NoVerify:       a.NoVerify,
		Refresh:        a.Refresh,
		Only:           a.Only,
		CommitMessage:  a.CommitMessage,
		Force:          a.Force,
		ReasonKind:     a.ReasonKind,
		Reason:         a.Reason,
		Decision:       a.Decision,
		Machine:        a.Machine,
		All:            a.All,
		PlanSet:        a.setGiven,
		PlanClear:      a.Clear,
		PlanText:       a.Set,
		AuthAdd:        a.Add,
		AuthRemove:     a.Remove,
		AuthID:         a.ID,
		Scope:          a.Scope,
		ConfigAction:   a.Action,
	}
	if t.command == delegation.CmdUnlock || t.command == delegation.CmdLockRelease || t.command == delegation.CmdAuth {
		call.Reason = a.UserSaid
	}
	if t.command == delegation.CmdAuth {
		// auth's id names a standing authorization, not a delegation.
		call.DelegationID = ""
	}
	if t.command == delegation.CmdList {
		call.View = delegation.ViewJSON
	}
	if t.command == delegation.CmdStart || t.command == delegation.CmdSend {
		call.MessageFile = "-"
		call.Detach = true
	}
	return call, a.Message, ""
}
