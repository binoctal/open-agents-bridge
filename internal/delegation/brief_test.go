package delegation

import (
	"fmt"
	"strings"
	"testing"
)

const goodTask = `【用户原话】待办要能按优先级排序。

【完成标准】
- C1 列表按优先级从高到低排——怎么验：npm test -- todo-sort
- C2 同优先级按创建时间——怎么验：npm test -- todo-sort
`

func TestParseBriefReadsSectionsCriteriaAndQuestions(t *testing.T) {
	b := ParseBrief("前言\n## 【用户原话】 要排序\n更多原话\n**【完成标准】**\n1. C1 第一条\n   ——怎么验：go test\n- **C2**：第二条 作废：用户不要了\n【要回答的问题】\n- Q1 在哪排？\nQ2：谁调用？\n【复述已确认】理解一致")
	if got := b.Sections[SectionUserWords]; got != "要排序\n更多原话" {
		t.Errorf("user words %q", got)
	}
	if len(b.Criteria) != 2 || b.Criteria[0].ID != "C1" || b.Criteria[1].ID != "C2" {
		t.Fatalf("criteria %+v", b.Criteria)
	}
	if !b.Criteria[0].HasHowTo() || !strings.Contains(b.Criteria[0].Text, "第一条") {
		t.Errorf("C1 %+v: continuation line lost", b.Criteria[0])
	}
	if !b.Criteria[1].Void() || len(b.Live()) != 1 {
		t.Errorf("C2 should be withdrawn: %+v", b.Criteria[1])
	}
	if strings.Join(b.Questions, ",") != "Q1,Q2" {
		t.Errorf("questions %v", b.Questions)
	}
	if !b.has(SectionReadbackOK) {
		t.Error("heading with text on the same line should count")
	}
}

func TestCheckBriefPerKind(t *testing.T) {
	cases := []struct {
		name, kind, msg string
		want            []string // substrings, one per expected problem; none = passes
	}{
		{"implementer ok", BriefImplementer, goodTask, nil},
		{"plain text refused", BriefImplementer, "把排序做了", []string{"缺【用户原话】", "缺【完成标准】"}},
		{"criterion without how-to", BriefImplementer, "【用户原话】x\n【完成标准】\nC1 排序\nC2 稳定——怎么验：看", []string{"C1 没写「怎么验」"}},
		{"withdrawn needs no how-to", BriefReadback, "【用户原话】x\n【完成标准】\nC1 排序 作废：不要了\nC2 稳定——怎么验：看", nil},
		{"duplicate ids", BriefImplementer, "【用户原话】x\n【完成标准】\nC1 a——怎么验：b\nC1 c——怎么验：d", []string{"编号重复"}},
		{"explore ok", BriefExplore, "【用户原话】x\n【要回答的问题】\nQ1 排序在哪", nil},
		{"explore without questions", BriefExplore, "【用户原话】x\n【要回答的问题】\n看看代码", []string{"Q 编号"}},
		{"reviewer ok without user words", BriefReviewer, "【完成标准】\nC1 a\n【改动文件】\nsrc/a.ts", nil},
		{"reviewer without files", BriefReviewer, "【完成标准】\nC1 a", []string{"缺【改动文件】"}},
		{"acceptor ok", BriefAcceptor, goodTask, nil},
		{"acceptor with review", BriefAcceptor, goodTask + "\n【评审意见】必改项：无", []string{"评审的字样（必改项、评审意见）"}},
		// The criteria section is the frozen text pasted verbatim; a review
		// word inside its own wording must not fail an acceptance (dl-35r3ot's
		// C2 title carried one and made every acceptance refusal).
		{"acceptor criteria may quote review words", BriefAcceptor, "【用户原话】x\n【完成标准】\nC1 评审建议项落盘——怎么验：单测\n【验收重点】\n逐条核对", nil},
		{"acceptor review words outside criteria still fail", BriefAcceptor, "【用户原话】x\n【完成标准】\nC1 稳定——怎么验：看\n【验收重点】\n必改项都没有", []string{"评审的字样（必改项）"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := CheckBrief(c.kind, ParseBrief(c.msg), nil)
			if len(got) != len(c.want) {
				t.Fatalf("problems %q, want %d", got, len(c.want))
			}
			for i, w := range c.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("problem %d = %q, want it to say %q", i, got[i], w)
				}
			}
		})
	}
}

func TestFrozenCriteria(t *testing.T) {
	frozen := ParseBrief(goodTask).Criteria
	check := func(criteria string) []string {
		return CheckBrief(BriefImplementer, ParseBrief("【用户原话】待办要能按优先级排序。\n【完成标准】\n"+criteria), frozen)
	}
	same := "C1 列表按优先级从高到低排——怎么验：npm test -- todo-sort\nC2   同优先级按创建时间——怎么验：npm  test -- todo-sort"
	if p := check(same); len(p) != 0 {
		t.Errorf("same text with other spaces refused: %q", p)
	}
	withdrawn := "C1 列表按优先级从高到低排——怎么验：npm test -- todo-sort\nC2 同优先级按创建时间——怎么验：npm test -- todo-sort 作废：用户说不用\nC3 新的——怎么验：看"
	if p := check(withdrawn); len(p) != 0 {
		t.Errorf("withdrawal and a new id refused: %q", p)
	}
	if p := check("C1 列表按优先级从高到低排——怎么验：npm test -- todo-sort"); len(p) != 1 || !strings.Contains(p[0], "少了 C2") {
		t.Errorf("missing C2: %q", p)
	}
	if p := check("C1 列表按优先级排——怎么验：npm test\nC2 同优先级按创建时间——怎么验：npm test -- todo-sort"); len(p) != 1 || !strings.Contains(p[0], "C1 的原文") {
		t.Errorf("changed C1: %q", p)
	}
	if p := check(same + "\nC4 跳号——怎么验：看"); len(p) != 1 || !strings.Contains(p[0], "从 C3 起") {
		t.Errorf("gap: %q", p)
	}
	// A message without criteria (a reviewer's has them, but a later kind
	// may not) is not held to the frozen list.
	if p := CheckBrief(BriefExplore, ParseBrief("【用户原话】x\n【要回答的问题】Q1 y"), frozen); len(p) != 0 {
		t.Errorf("explore after freeze: %q", p)
	}
}

func TestBriefErrorSaysEveryProblem(t *testing.T) {
	err := &BriefError{Kind: BriefAcceptor, Problems: []string{"甲", "乙"}}
	msg := err.Error()
	for _, w := range []string{"验收轮", "1. 甲", "2. 乙", "【段落名】"} {
		if !strings.Contains(msg, w) {
			t.Errorf("%q lacks %q", msg, w)
		}
	}
}

func TestVerifyEvidence(t *testing.T) {
	if VerifyEvidence(nil) != "" {
		t.Error("no run, no section")
	}
	got := VerifyEvidence(&VerifyResult{Command: "go test ./...", ExitCode: 1, Output: "FAIL x\n"})
	for _, w := range []string{"【" + SectionVerifyEvidence + "】", "命令：go test ./...", "退出码：1", "FAIL x"} {
		if !strings.Contains(got, w) {
			t.Errorf("%q lacks %q", got, w)
		}
	}
}

// sizedBrief is a brief with the requested numbers of live criteria and
// changed-file lines.
func sizedBrief(criteria, files int) string {
	var b strings.Builder
	b.WriteString("【用户原话】work\n【完成标准】\n")
	for i := 1; i <= criteria; i++ {
		fmt.Fprintf(&b, "C%d 第 %d 条——怎么验：看\n", i, i)
	}
	b.WriteString("【改动文件】\n")
	for i := 1; i <= files; i++ {
		fmt.Fprintf(&b, "internal/file%d.go\n", i)
	}
	return b.String()
}

func TestBriefSizeNoticeOnlyPastTheBounds(t *testing.T) {
	large := sizedBrief(9, 13)
	want := "任务书偏大（9 条标准 / 13 个文件），建议下次拆成多个委托"
	if got := BriefSizeNotice(large); got != want {
		t.Errorf("large notice = %q, want %q", got, want)
	}
	if got := BriefSizeNotice(sizedBrief(9, 0)); got != "任务书偏大（9 条标准 / 0 个文件），建议下次拆成多个委托" {
		t.Errorf("criteria-only notice = %q", got)
	}
	if got := BriefSizeNotice(sizedBrief(1, 13)); got != "任务书偏大（1 条标准 / 13 个文件），建议下次拆成多个委托" {
		t.Errorf("files-only notice = %q", got)
	}
	for name, msg := range map[string]string{
		"both exactly at the bounds": sizedBrief(8, 12),
		"eight criteria":             sizedBrief(8, 0),
		"twelve files":               sizedBrief(1, 12),
		"small":                      sizedBrief(1, 0),
	} {
		if got := BriefSizeNotice(msg); got != "" {
			t.Errorf("%s: notice = %q, want none", name, got)
		}
	}
	withdrawn := strings.Replace(sizedBrief(9, 0), "C9 第 9 条——怎么验：看", "C9 第 9 条——怎么验：看 作废：不要了", 1)
	if got := BriefSizeNotice(withdrawn); got != "" {
		t.Errorf("a withdrawn criterion still counted: %q", got)
	}
}
