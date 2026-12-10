package delegation

import (
	"errors"
	"strings"
)

// RenderPrompt fills the message into a template: the one {{message}} is
// replaced by the message as it is. The rule is the one the cloud applies when
// the template is saved — exactly one {{message}} and no other {{ … }} token
// — and it is applied again here because the bridge holds no template text of
// its own: a template it cannot render is refused, never replaced.
func RenderPrompt(template, message string) (string, error) {
	if problem := templateProblem(template); problem != "" {
		return "", errors.New("模板" + problem)
	}
	return strings.Replace(template, MessagePlaceholder, message, 1), nil
}

// ExploreNote goes before the message of an explore round. The template stays
// the cloud's; the note only says what kind of round this is. The policy holds
// the round to read-only whatever the model makes of it.
const ExploreNote = "【调研轮】这一轮只读代码、交回报告：不修改、不新建、不删除任何文件，也不运行会改动工作区的命令。报告写清你看到了什么、依据是哪些文件和行、还有哪些不确定。\n\n"

// ReadbackNote goes before the message of a readback round (ADR 0007). The
// session is the implementer's usual one, kept for the implementation that
// follows; the end of the round is held to the workspace it found.
const ReadbackNote = "【复述轮】这一轮先不动手：只读代码，不修改、不新建、不删除任何文件，也不运行会改动工作区的命令。按三段答复：【我的理解】用你自己的话说这件事要做成什么样、每条完成标准怎么算做到；【计划】打算改哪些文件、按什么顺序、怎么验证；【疑问】拿不准、需要指挥者或用户决定的地方，用答复末尾的 json 块列出（和「需要指挥者决定」的格式相同，编号 Q1、Q2……），没有就不写。指挥者确认后，下一轮在这个会话里接着实现。\n\n"

// ImplementerNote goes before the message of an implementation round (ADR
// 0017). The implementer's window is small and the plan is the commander's:
// the executor carries out the brief and does not widen it.
const ImplementerNote = "【执行者须知】你只负责照任务书做：改代码、跑验证，不重新规划，不扩大范围，不顺手改任务书没提的东西。任务书点了文件、函数或行号范围的，只读那一段，不整文件通读，也不全仓库搜索。遇到方案之外、拿不准要怎么做的地方，停下来在答复末尾的 json 块里列成需要指挥者决定的问题，不要自己拿主意。\n\n"

// PromptRefusal turns a rendering failure into the refusal of a round.
func PromptRefusal(kind string, err error) string {
	return TemplateName(kind) + "用不了：" + err.Error()
}
