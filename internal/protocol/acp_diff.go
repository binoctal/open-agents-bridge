package protocol

// ToolDiff is one file change an engine attached to a tool call (ACP
// tool-call content of type "diff"): the file's text before and after.
type ToolDiff struct {
	Path    string `json:"path"`
	OldText string `json:"oldText,omitempty"`
	NewText string `json:"newText"`
	// Truncated: the texts were cut to fit toolDiffBudget.
	Truncated bool `json:"truncated,omitempty"`
}

// toolDiffBudget caps the diff text carried on one message, all diffs
// together, so a rewrite of a large file cannot blow up a WS frame.
const toolDiffBudget = 64 * 1024

// toolCallDiffs reads the diffs in a tool call's content[]. Nil when there
// are none.
func toolCallDiffs(toolCall map[string]interface{}) []ToolDiff {
	content, _ := toolCall["content"].([]interface{})
	var diffs []ToolDiff
	budget := toolDiffBudget
	for _, c := range content {
		cm, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if t, _ := cm["type"].(string); t != "diff" {
			continue
		}
		path, _ := cm["path"].(string)
		newText, _ := cm["newText"].(string)
		oldText, _ := cm["oldText"].(string)
		if path == "" {
			continue
		}
		d := ToolDiff{Path: path}
		d.OldText, budget, d.Truncated = takeBudget(oldText, budget)
		var cut bool
		d.NewText, budget, cut = takeBudget(newText, budget)
		d.Truncated = d.Truncated || cut
		diffs = append(diffs, d)
	}
	return diffs
}

// takeBudget returns s cut to the remaining budget (at a rune boundary),
// the budget left, and whether s was cut.
func takeBudget(s string, budget int) (string, int, bool) {
	if len(s) <= budget {
		return s, budget - len(s), false
	}
	cut := budget
	for cut > 0 && cut < len(s) && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut], 0, true
}

// PlanEntry is one step of an engine's plan (ACP session/update "plan").
type PlanEntry struct {
	Content  string `json:"content"`
	Status   string `json:"status"`             // pending, in_progress, completed
	Priority string `json:"priority,omitempty"` // high, medium, low
}

// planEntries reads a plan update's entries; each update carries the whole
// plan, so the latest replaces what came before.
func planEntries(raw interface{}) []PlanEntry {
	list, _ := raw.([]interface{})
	entries := make([]PlanEntry, 0, len(list))
	for _, e := range list {
		m, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		content, _ := m["content"].(string)
		if content == "" {
			continue
		}
		status, _ := m["status"].(string)
		if status == "" {
			status = "pending"
		}
		priority, _ := m["priority"].(string)
		entries = append(entries, PlanEntry{Content: capPlanText(content), Status: status, Priority: priority})
	}
	return entries
}

// planEntryMax caps one plan step's text.
const planEntryMax = 2000

func capPlanText(s string) string {
	if len(s) <= planEntryMax {
		return s
	}
	out, _, _ := takeBudget(s, planEntryMax)
	return out + "…"
}
