package mcpserver

// The delegate_config tool of ADR 0019: listed, and its arguments become the
// config command's call exactly as the command line parses them.

import (
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation"
)

func TestDelegateConfigToolListed(t *testing.T) {
	var found map[string]any
	for _, entry := range toolList() {
		if entry["name"] == "delegate_config" {
			found = entry
		}
	}
	if found == nil {
		t.Fatal("delegate_config is not in the tool list")
	}
	schema, ok := found["inputSchema"].(map[string]any)
	if !ok {
		t.Fatalf("inputSchema = %v", found["inputSchema"])
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok || props["action"] == nil {
		t.Errorf("action is not an argument: %v", schema["properties"])
	}
	required, _ := schema["required"].([]string)
	if len(required) != 1 || required[0] != "action" {
		t.Errorf("required = %v, want [action]", schema["required"])
	}
}

func TestDelegateConfigCall(t *testing.T) {
	tool, ok := toolNamed("delegate_config")
	if !ok {
		t.Fatal("no delegate_config tool")
	}
	a := Arguments{Action: "init", Repo: "/work/repo", Machine: "m"}
	call, _, problem := tool.call(a)
	if problem != "" {
		t.Fatalf("call refused: %s", problem)
	}
	if call.Command != delegation.CmdConfig || call.ConfigAction != "init" || call.Repo != "/work/repo" {
		t.Errorf("call = %+v", call)
	}

	// Without an action the tool itself refuses, as the command line would.
	_, _, problem = tool.call(Arguments{})
	if problem == "" {
		t.Error("no action was not refused")
	}
	// An argument the tool does not take is refused too.
	_, _, problem = tool.call(Arguments{Action: "show", ID: "dl-x"})
	if problem == "" {
		t.Error("a foreign argument was not refused")
	}
}
