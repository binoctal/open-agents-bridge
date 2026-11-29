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
