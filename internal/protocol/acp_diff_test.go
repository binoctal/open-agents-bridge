package protocol

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestToolCallDiffsReadsDiffContent(t *testing.T) {
	tc := map[string]interface{}{
		"content": []interface{}{
			map[string]interface{}{"type": "content", "content": map[string]interface{}{"type": "text", "text": "x"}},
			map[string]interface{}{"type": "diff", "path": "/a.go", "oldText": "a\n", "newText": "b\n"},
			map[string]interface{}{"type": "diff", "newText": "no path"},
			map[string]interface{}{"type": "diff", "path": "/new.go", "newText": "fresh"},
		},
	}
	got := toolCallDiffs(tc)
	if len(got) != 2 {
		t.Fatalf("want 2 diffs, got %d: %+v", len(got), got)
	}
	if got[0] != (ToolDiff{Path: "/a.go", OldText: "a\n", NewText: "b\n"}) {
		t.Errorf("first diff = %+v", got[0])
	}
	if got[1].Path != "/new.go" || got[1].OldText != "" || got[1].Truncated {
		t.Errorf("second diff = %+v", got[1])
	}
	if toolCallDiffs(map[string]interface{}{}) != nil {
		t.Error("no content should give nil")
	}
}

func TestToolCallDiffsShareOneBudget(t *testing.T) {
	big := strings.Repeat("界", toolDiffBudget/3) // 3 bytes each, fills the budget
	tc := map[string]interface{}{
		"content": []interface{}{
			map[string]interface{}{"type": "diff", "path": "/a", "oldText": big, "newText": big},
			map[string]interface{}{"type": "diff", "path": "/b", "newText": "later"},
		},
	}
	got := toolCallDiffs(tc)
	total := 0
	for _, d := range got {
		total += len(d.OldText) + len(d.NewText)
		if !utf8.ValidString(d.OldText) || !utf8.ValidString(d.NewText) {
			t.Errorf("%s cut inside a rune", d.Path)
		}
	}
	if total > toolDiffBudget {
		t.Errorf("total %d over budget %d", total, toolDiffBudget)
	}
	if !got[0].Truncated || !got[1].Truncated || got[1].NewText != "" {
		t.Errorf("want both marked truncated, the second empty: %+v", got[1])
	}
}

func TestPlanEntries(t *testing.T) {
	raw := []interface{}{
		map[string]interface{}{"content": "read code", "status": "completed", "priority": "high"},
		map[string]interface{}{"content": "", "status": "pending"},
		map[string]interface{}{"content": "write tests"},
		map[string]interface{}{"content": strings.Repeat("x", planEntryMax+10), "status": "in_progress"},
	}
	got := planEntries(raw)
	if len(got) != 3 {
		t.Fatalf("want 3 entries, got %d", len(got))
	}
	if got[0] != (PlanEntry{Content: "read code", Status: "completed", Priority: "high"}) {
		t.Errorf("entry 0 = %+v", got[0])
	}
	if got[1].Status != "pending" {
		t.Errorf("missing status should default to pending, got %q", got[1].Status)
	}
	if !strings.HasSuffix(got[2].Content, "…") || len(got[2].Content) > planEntryMax+len("…") {
		t.Errorf("long step not capped: len %d", len(got[2].Content))
	}
	if planEntries(nil) == nil {
		t.Error("nil input should give an empty list, not nil (web expects an array)")
	}
}
