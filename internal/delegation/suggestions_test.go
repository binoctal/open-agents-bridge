package delegation

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func jsonBlock(body string) string { return "```json\n" + body + "\n```\n" }

func TestSuggestionsOfReadsOnlyUsableEntries(t *testing.T) {
	answer := "评审完了。\n" + jsonBlock(`{"suggestions":[
		{"id":"S1","text":" 第一条 "},
		{"id":"S0","text":"编号太小"},
		{"id":"S100","text":"编号太大"},
		{"id":"s2","text":"小写不匹配"},
		{"id":"X","text":"不是建议编号"},
		{"id":"S2","text":"   "},
		{"id":"S1","text":"重复的后一条丢弃"},
		{"id":"S3","text":"第三条"}
	]}`)
	got := SuggestionsOf(answer)
	want := []Suggestion{{ID: "S1", Text: "第一条"}, {ID: "S3", Text: "第三条"}}
	if len(got) != len(want) {
		t.Fatalf("suggestions = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("suggestions[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestSuggestionsOfHasNoBlockMeansNoSuggestions(t *testing.T) {
	if got := SuggestionsOf("没有 json 块"); got != nil {
		t.Errorf("suggestions = %+v, want nil", got)
	}
	if got := SuggestionsOf(jsonBlock(`{"other":[{"id":"S1","text":"x"}]}`)); got != nil {
		t.Errorf("a block without suggestions = %+v, want nil", got)
	}
	if got := SuggestionsOf(jsonBlock(`{"suggestions": [`)); got != nil {
		t.Errorf("bad json = %+v, want nil", got)
	}
}

func TestSuggestionsOfCutsLongTextAndCapsTheList(t *testing.T) {
	long := strings.Repeat("长", MaxSuggestionTextRunes+1)
	got := SuggestionsOf(jsonBlock(`{"suggestions":[{"id":"S1","text":"` + long + `"}]}`))
	if len(got) != 1 || got[0].Text != Cut(long, MaxSuggestionTextRunes) {
		t.Fatalf("long suggestion = %+v", got)
	}

	var entries strings.Builder
	for i := 1; i <= 12; i++ {
		if i > 1 {
			entries.WriteString(",")
		}
		fmt.Fprintf(&entries, `{"id":"S%d","text":"第 %d 条"}`, i, i)
	}
	got = SuggestionsOf(jsonBlock(`{"suggestions":[` + entries.String() + `]}`))
	if len(got) != MaxSuggestions || got[len(got)-1].ID != "S10" {
		t.Fatalf("over the cap suggestions = %+v", got)
	}
}

func TestSuggestionsOfTakesTheLastSuggestionsBlock(t *testing.T) {
	answer := jsonBlock(`{"suggestions":[{"id":"S1","text":"早的一条"}]}`) +
		jsonBlock(`{"criteria":[{"id":"C1","status":"MET"}]}`) +
		jsonBlock(`{"suggestions":[{"id":"S2","text":"晚的一条"}]}`)
	got := SuggestionsOf(answer)
	if len(got) != 1 || got[0] != (Suggestion{ID: "S2", Text: "晚的一条"}) {
		t.Errorf("suggestions = %+v", got)
	}
}

func TestStatusSuggestionsFlattenAndCutOneLine(t *testing.T) {
	got := StatusSuggestions([]Suggestion{{ID: "S1", Text: "第一行\n第二行\t第三行"}})
	if len(got) != 1 || got[0].Text != "第一行 第二行 第三行" {
		t.Fatalf("flattened = %+v", got)
	}
	long := strings.Repeat("长", StatusSuggestionTextRunes+1)
	got = StatusSuggestions([]Suggestion{{ID: "S2", Text: long}})
	wantCut := strings.Repeat("长", StatusSuggestionTextRunes-utf8.RuneCountInString(TruncatedMark)) + TruncatedMark
	if len(got) != 1 || got[0].Text != wantCut || utf8.RuneCountInString(got[0].Text) != StatusSuggestionTextRunes {
		t.Fatalf("cut = %+v", got)
	}
	if got := StatusSuggestions(nil); got != nil {
		t.Errorf("nil = %+v, want nil", got)
	}
}
