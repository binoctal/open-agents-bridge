package delegation

import (
	"strings"
	"testing"
)

func TestRenderPrompt(t *testing.T) {
	got, err := RenderPrompt("任务：{{message}}\n做完报告。", "给网关加一个限流中间件")
	if err != nil {
		t.Fatal(err)
	}
	if got != "任务：给网关加一个限流中间件\n做完报告。" {
		t.Fatalf("got %q", got)
	}
	// The message is inserted as it is, in one pass: a brace pair inside it is
	// not expanded again.
	got, err = RenderPrompt("{{message}}", "把 {{message}} 这个占位符原样写进文档")
	if err != nil || got != "把 {{message}} 这个占位符原样写进文档" {
		t.Fatalf("got %q err=%v", got, err)
	}
}

func TestRenderPromptRefusesWhatItCannotRender(t *testing.T) {
	cases := map[string]string{
		"空的":      "",
		"没有占位符":   "去做",
		"两处占位符":   "{{message}} 和 {{message}}",
		"隔了一处的两处": "{{message}}{{ message }}",
		"不认识的占位符": "{{message}} {{repo}}",
		"太长":      strings.Repeat("字", MaxTemplateLength+1) + "{{message}}",
	}
	for name, template := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := RenderPrompt(template, "做这件事")
			if err == nil || got != "" {
				t.Fatalf("template must be refused, got %q err=%v", got, err)
			}
			if strings.Contains(err.Error(), "做这件事") {
				t.Fatalf("the error carries the message: %v", err)
			}
		})
	}
}

func TestPromptRefusalNamesTheTemplate(t *testing.T) {
	_, err := RenderPrompt("", "x")
	for kind, want := range map[string]string{"task": "任务书模板", "review": "评审模板", "acceptance": "验收模板"} {
		if got := PromptRefusal(kind, err); !strings.HasPrefix(got, want) {
			t.Fatalf("got %q", got)
		}
	}
}
