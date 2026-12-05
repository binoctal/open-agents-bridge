package protocol

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Fake ACP agent that writes the params of session/new to a file.
const fakeParamsAgent = `
import sys, json, os
for line in sys.stdin:
    m = json.loads(line)
    meth = m.get("method")
    rid = m.get("id")
    if meth == "initialize":
        r = {"agentInfo": {"name": "fake", "version": "1"}}
    elif meth == "session/new":
        open(os.environ["PARAMS_OUT"], "w").write(json.dumps(m.get("params")))
        r = {"sessionId": "s1"}
    else:
        continue
    sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": rid, "result": r}) + "\n"); sys.stdout.flush()
`

func sessionNewParams(t *testing.T, settings map[string]any) map[string]any {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "params.json")
	a := NewACPAdapter()
	t.Cleanup(func() { a.Disconnect() })
	err := a.Connect(AdapterConfig{
		Command: "python3", Args: []string{"-c", fakeParamsAgent}, WorkDir: dir,
		CustomEnv: map[string]string{"PARAMS_OUT": out}, PermissionMode: "default",
		StartupSettings: settings,
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	// The file exists before the agent has finished writing it: wait for
	// a whole JSON document, not for the file.
	waitFor(t, "session/new params", func() bool {
		data, err := os.ReadFile(out)
		return err == nil && json.Valid(data)
	})
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var params map[string]any
	if err := json.Unmarshal(data, &params); err != nil {
		t.Fatal(err)
	}
	return params
}

func TestSessionNewCarriesStartupSettingsAsMeta(t *testing.T) {
	params := sessionNewParams(t, map[string]any{
		"model": "m1", "env": map[string]any{"ANTHROPIC_MODEL": "m1"},
	})
	meta, _ := params["_meta"].(map[string]any)
	cc, _ := meta["claudeCode"].(map[string]any)
	opts, _ := cc["options"].(map[string]any)
	settings, _ := opts["settings"].(map[string]any)
	if settings["model"] != "m1" {
		t.Fatalf("settings overlay missing in session/new: %v", params)
	}
	if env, _ := settings["env"].(map[string]any); env["ANTHROPIC_MODEL"] != "m1" {
		t.Fatalf("env overlay missing: %v", settings)
	}
}

func TestSessionNewSendsNoMetaWithoutStartupSettings(t *testing.T) {
	params := sessionNewParams(t, nil)
	if _, ok := params["_meta"]; ok {
		t.Fatalf("no overlay must send no _meta: %v", params)
	}
}
