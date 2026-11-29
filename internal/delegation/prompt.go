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

// PromptRefusal turns a rendering failure into the refusal of a round.
func PromptRefusal(kind string, err error) string {
	return TemplateName(kind) + "用不了：" + err.Error()
}
