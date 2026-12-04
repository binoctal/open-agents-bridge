package delegation

import "testing"

func TestVerdictOf(t *testing.T) {
	cases := map[string]struct {
		answer string
		want   string
	}{
		"通过":             {"都验过了。\n\nVERDICT: PASS", VerdictPass},
		"不通过":            {"VERDICT: FAIL", VerdictFail},
		"大小写不敏感":         {"verdict: pass", VerdictPass},
		"全角冒号":           {"VERDICT：PASS", VerdictPass},
		"冒号后有空格":         {"VERDICT:   FAIL", VerdictFail},
		"句末标点":           {"VERDICT: PASS。", VerdictPass},
		"取最后一处":          {"模板里写了 VERDICT: PASS 或 VERDICT: FAIL 的要求\n结论\nVERDICT: FAIL", VerdictFail},
		"取最后一处（反过来）":     {"VERDICT: FAIL\nVERDICT: PASS", VerdictPass},
		"没有结论行":          {"一切正常，可以合并。", VerdictUnknown},
		"空答复":            {"", VerdictUnknown},
		"写了结论但不是那两种写法":   {"VERDICT: PASSED", VerdictUnknown},
		"VERDICT 单独成词不算": {"the verdict is good", VerdictUnknown},
		"PASS 单独成词不算":    {"PASS", VerdictUnknown},
		"前后缀词不算":         {"VERDICT: PASSED\nVERDICT: FAILURE", VerdictUnknown},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := VerdictOf(tc.answer); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAcceptanceOf(t *testing.T) {
	block := func(body string) string { return "```json\n" + body + "\n```\n" }
	cases := map[string]struct {
		answer       string
		wantVerdict  string
		wantCriteria []Criterion
		wantNote     bool
	}{
		"没有 json 块照旧只看结论行": {"C1 MET：……\nVERDICT: PASS", VerdictPass, nil, false},
		"json 与结论行一致": {
			"C1 MET\nC2 UNVERIFIABLE\n" + block(`{"criteria":[{"id":"C1","status":"MET"},{"id":"C2","status":"UNVERIFIABLE"}]}`) + "VERDICT: PASS",
			VerdictPass, []Criterion{{"C1", CriterionMet}, {"C2", CriterionUnverifiable}}, false,
		},
		"写 PASS 但有 NOT_MET 按协议判 FAIL": {
			block(`{"criteria":[{"id":"C1","status":"MET"},{"id":"C2","status":"NOT_MET"}]}`) + "VERDICT: PASS",
			VerdictFail, []Criterion{{"C1", CriterionMet}, {"C2", CriterionNotMet}}, true,
		},
		"没有结论行由逐条判定推出": {
			block(`{"criteria":[{"id":"C1","status":"NOT_MET"}]}`),
			VerdictFail, []Criterion{{"C1", CriterionNotMet}}, true,
		},
		"写 FAIL 但没有 NOT_MET 仍是 FAIL": {
			block(`{"criteria":[{"id":"C1","status":"MET"}]}`) + "VERDICT: FAIL",
			VerdictFail, []Criterion{{"C1", CriterionMet}}, true,
		},
		"大小写与空白归一、不认识的条目丢掉、重复编号取第一个": {
			block(`{"criteria":[{"id":" c1 ","status":"met"},{"id":"X","status":"MET"},{"id":"C2","status":"MAYBE"},{"id":"C1","status":"NOT_MET"}]}`) + "VERDICT: PASS",
			VerdictPass, []Criterion{{"C1", CriterionMet}}, false,
		},
		"取最后一个能读的块": {
			block(`{"criteria":[{"id":"C1","status":"NOT_MET"}]}`) + block(`not json`) + block(`{"criteria":[{"id":"C1","status":"MET"}]}`) + "VERDICT: PASS",
			VerdictPass, []Criterion{{"C1", CriterionMet}}, false,
		},
		"读不懂的块等于没有": {block(`{"criteria": [`) + "VERDICT: FAIL", VerdictFail, nil, false},
		"不带 json 标记的代码块也读": {
			"```\n" + `{"criteria":[{"id":"C3","status":"NOT_MET"}]}` + "\n```\nVERDICT: FAIL",
			VerdictFail, []Criterion{{"C3", CriterionNotMet}}, false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			verdict, criteria, note := AcceptanceOf(tc.answer)
			if verdict != tc.wantVerdict {
				t.Errorf("verdict %q, want %q", verdict, tc.wantVerdict)
			}
			if len(criteria) != len(tc.wantCriteria) {
				t.Fatalf("criteria %+v, want %+v", criteria, tc.wantCriteria)
			}
			for i := range criteria {
				if criteria[i] != tc.wantCriteria[i] {
					t.Errorf("criteria[%d] = %+v, want %+v", i, criteria[i], tc.wantCriteria[i])
				}
			}
			if (note != "") != tc.wantNote {
				t.Errorf("note %q, want one: %v", note, tc.wantNote)
			}
		})
	}
}
