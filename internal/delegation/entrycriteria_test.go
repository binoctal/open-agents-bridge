package delegation

import (
	"encoding/json"
	"strings"
	"testing"
)

// The criteria C4 and C6 of dl-uq9qjh as they were frozen: each with a note
// added in brackets after the original text, which a commander leaves out
// when it writes the criteria again from memory.
const (
	uqC4 = "比对：`compare` 返回平均差、差超过 16 级的像素占比、最佳平移（±6 像素内搜索），并按 ADR-0018 决策 3 的线给出通过或不通过：元素位置偏差不超过 2 像素、栅格化耗时不超过 3 秒、平均差与超 16 级占比在你在注释里写明依据的阈值内。——怎么验：已知答案自测。同一张图通过；平移 3 像素的图、改动了一块内容的图都不通过；不能只测通过的情形。(按补充说明 10 的 Q5 解读:compare 判平移与差分两条线,3 秒线由 build_card_face 用 rasterize 的耗时判。)"
	uqC6 = "不破坏现有测试：`python3 /home/mason/Documents/code_projects/private/siboost/executor/run_video_tests.py` 全过。新测试文件名要匹配该脚本的规则 test_video_[tc]*.py，用 test_video_cardface.py；该脚本零个测试会判失败的保护不能被绕开。——怎么验：运行上面的命令，退出码 0。(你的会话读不了工作区外路径,按补充说明 10 的 Q1 跑工作区内同一脚本。)"
)

func uqFrozen() []BriefCriterion {
	return []BriefCriterion{
		{ID: "C1", Text: "卡面能生成——怎么验：跑脚本"},
		{ID: "C4", Text: uqC4},
		{ID: "C6", Text: uqC6},
	}
}

// A refusal over frozen criteria quotes each one as it was frozen and says
// where the message departs from it: the commander pastes, not guesses.
func TestFrozenRefusalQuotesTheOriginalAndTheChange(t *testing.T) {
	c4 := uqC4[:strings.Index(uqC4, "(按补充说明")]
	c6 := strings.Replace(uqC6, "/home/mason/Documents/code_projects/private/siboost/executor/", "executor/", 1)
	msg := "【用户原话】继续\n【完成标准】\nC1 卡面能生成——怎么验：跑脚本\nC4 " + c4 + "\nC6 " + c6 + "\n"
	problems := CheckBrief(BriefImplementer, ParseBrief(msg), uqFrozen())
	if len(problems) != 2 {
		t.Fatalf("problems %q", problems)
	}
	for i, want := range [][]string{
		{"C4 的原文", "冻结时原文：C4 " + uqC4, "少了原文结尾的「(按补充说明 10 的 Q5"},
		{"C6 的原文", "冻结时原文：C6 " + uqC6, "少了「/home/mason/Documents/code_projects/private/siboost/」", "python3 」之后"},
	} {
		for _, w := range want {
			if !strings.Contains(problems[i], w) {
				t.Errorf("problem %d lacks %q:\n%s", i+1, w, problems[i])
			}
		}
	}
	msgErr := (&BriefError{Kind: BriefImplementer, Problems: problems, DelegationID: "dl-uq9qjh"}).Error()
	if !strings.Contains(msgErr, "open-agents-bridge delegate criteria --id dl-uq9qjh") {
		t.Errorf("the refusal does not name the command that prints the criteria:\n%s", msgErr)
	}
}

func TestCriterionDiff(t *testing.T) {
	cases := []struct{ frozen, now, want string }{
		{"排序——怎么验：看", "排序——怎么验：看 还要过滤", "原文后面多了「还要过滤」，但没写「作废」"},
		{"排序——怎么验：看", "排序和过滤——怎么验：看", "这次多出「和过滤」（在「排序」之后）"},
		{"按优先级排序——怎么验：看", "排序——怎么验：看", "这次少了「按优先级」（在开头）"},
		{"按升序排——怎么验：看", "按降序排——怎么验：看", "冻结时是「升」，这次写成「降」（在「按」之后）"},
	}
	for _, c := range cases {
		if got := criterionDiff(c.frozen, c.now); !strings.Contains(got, c.want) {
			t.Errorf("diff(%q, %q) = %q, want %q", c.frozen, c.now, got, c.want)
		}
	}
}

// A missing id is quoted too, so it can be put back word for word.
func TestFrozenRefusalQuotesAMissingCriterion(t *testing.T) {
	msg := "【用户原话】继续\n【完成标准】\nC1 卡面能生成——怎么验：跑脚本\nC4 " + uqC4 + "\n"
	problems := CheckBrief(BriefImplementer, ParseBrief(msg), uqFrozen())
	if len(problems) != 1 || !strings.Contains(problems[0], "少了 C6") || !strings.Contains(problems[0], "C6 "+uqC6) {
		t.Fatalf("problems %q", problems)
	}
}

// `delegate criteria` prints the frozen list, withdrawn ones included, as a
// section that passes the check as it is.
func TestCriteriaCommandPrintsTheFrozenSection(t *testing.T) {
	er := newEntryRig(t)
	r := er.rig

	// Nothing frozen yet: an empty standard output, the reason on the error.
	cc := newClient(t, er)
	if err := cc.Run(Call{Command: CmdCriteria, DelegationID: r.id}); err != nil {
		t.Fatalf("before the freeze: %v", err)
	}
	if cc.out.Len() != 0 || !strings.Contains(cc.errs.String(), "还没有冻结") {
		t.Errorf("before the freeze: out %q, err %q", cc.out.String(), cc.errs.String())
	}

	d := r.delegationRecord()
	d.Criteria = append(uqFrozen(), BriefCriterion{ID: "C7", Text: "旧要求——怎么验：看 作废：用户说不用"})
	if err := r.store.Save(d); err != nil {
		t.Fatal(err)
	}
	cc = newClient(t, er)
	if err := cc.Run(Call{Command: CmdCriteria, DelegationID: r.id}); err != nil {
		t.Fatalf("text: %v (%s)", err, cc.errs.String())
	}
	text := cc.out.String()
	want := "【完成标准】\nC1 卡面能生成——怎么验：跑脚本\nC4 " + uqC4 + "\nC6 " + uqC6 + "\nC7 旧要求——怎么验：看 作废：用户说不用\n"
	if text != want {
		t.Errorf("text:\n%s\nwant:\n%s", text, want)
	}
	if p := CheckBrief(BriefImplementer, ParseBrief("【用户原话】继续\n"+text), d.Criteria); len(p) != 0 {
		t.Errorf("the printed section is refused: %q", p)
	}

	cc = newClient(t, er)
	if err := cc.Run(Call{Command: CmdCriteria, DelegationID: r.id, View: ViewJSON}); err != nil {
		t.Fatalf("json: %v", err)
	}
	var res CriteriaResult
	if err := json.Unmarshal(cc.out.Bytes(), &res); err != nil || !res.Frozen || len(res.Criteria) != 4 || len(res.Withdrawn) != 1 || res.Withdrawn[0] != "C7" {
		t.Errorf("json: %v %+v", err, res)
	}
	// It is read-only.
	if after := r.delegationRecord(); after.BriefRefusals != d.BriefRefusals || len(after.Criteria) != 4 {
		t.Errorf("the record changed: %+v", after)
	}

	cc = newClient(t, er)
	if err := cc.Run(Call{Command: CmdCriteria, DelegationID: "dl-zzzzzz"}); err == nil {
		t.Error("an unknown delegation answered no error")
	}
}
