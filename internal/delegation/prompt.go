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

// PromptRefusal turns a rendering failure into the refusal of a round.
func PromptRefusal(kind string, err error) string {
	return TemplateName(kind) + "用不了：" + err.Error()
}
