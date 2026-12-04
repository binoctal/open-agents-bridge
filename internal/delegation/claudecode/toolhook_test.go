package claudecode_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/delegation/claudecode"
)

// The overlay the hook rides in: a PreToolUse hook over the tools the gate
// judges, running the command the bridge names, in the shape Claude Code
// reads from its settings.
func TestToolHookSettingsShape(t *testing.T) {
	e := &claudecode.Engine{}
	if got := e.ToolHookSettings(""); got != nil {
		t.Errorf("no command gave %v, want no overlay", got)
	}
	blob, _ := json.Marshal(e.ToolHookSettings("'/bin/oab' delegate hook pretool --id dl-x --role implementer"))
	var s struct {
		Hooks struct {
			PreToolUse []struct {
				Matcher string `json:"matcher"`
				Hooks   []struct {
					Type    string `json:"type"`
					Command string `json:"command"`
					Timeout int    `json:"timeout"`
				} `json:"hooks"`
			} `json:"PreToolUse"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(blob, &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Hooks.PreToolUse) != 1 || len(s.Hooks.PreToolUse[0].Hooks) != 1 {
		t.Fatalf("settings = %s, want one hook", blob)
	}
	entry := s.Hooks.PreToolUse[0]
	if entry.Matcher != strings.Join(delegation.HookedTools, "|") {
		t.Errorf("matcher %q, want the tools the gate judges %q", entry.Matcher, delegation.HookedTools)
	}
	h := entry.Hooks[0]
	if h.Type != "command" || !strings.Contains(h.Command, "delegate hook pretool") || h.Timeout != claudecode.ToolHookTimeoutSeconds {
		t.Errorf("hook = %+v", h)
	}
	// The engine waits longer than the hook does, or it would give up first
	// and the call would run unjudged.
	if claudecode.ToolHookTimeoutSeconds <= int((delegation.PreToolWait + 2e9).Seconds()) {
		t.Errorf("the engine waits %ds, not longer than the hook's own deadline", claudecode.ToolHookTimeoutSeconds)
	}
}
