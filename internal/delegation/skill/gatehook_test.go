package skill

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The gate hook of the Claude Code settings (ADR 0011): setup writes one
// marked entry into the user-level settings, never twice, and --off takes
// exactly that entry out again — nothing else in the file is touched, and a
// file that is not valid JSON is refused rather than overwritten.

func TestInstallGateHookWritesTheMarkedEntry(t *testing.T) {
	dir := t.TempDir()
	path, outcome, err := InstallGateHook(dir, GateHookCommand("/usr/local/bin/open-agents-bridge"))
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(dir, "settings.json") || outcome != GateHookInstalled {
		t.Fatalf("install = %s %s", path, outcome)
	}
	var root map[string]json.RawMessage
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	var pre struct {
		PreToolUse []hookGroup `json:"PreToolUse"`
	}
	if err := json.Unmarshal(root["hooks"], &pre); err != nil {
		t.Fatal(err)
	}
	if len(pre.PreToolUse) != 1 {
		t.Fatalf("PreToolUse groups = %d", len(pre.PreToolUse))
	}
	g := pre.PreToolUse[0]
	if g.Matcher != GateMatcher || len(g.Hooks) != 1 || g.Hooks[0].Type != "command" {
		t.Fatalf("group = %+v", g)
	}
	if !IsGateHookCommand(g.Hooks[0].Command) {
		t.Fatalf("command %q is not recognized as ours", g.Hooks[0].Command)
	}
}

// A second setup with the same executable changes nothing.
func TestInstallGateHookIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	command := GateHookCommand("/usr/local/bin/open-agents-bridge")
	if _, outcome, err := InstallGateHook(dir, command); err != nil || outcome != GateHookInstalled {
		t.Fatalf("first install = %s %v", outcome, err)
	}
	before, err := os.ReadFile(SettingsPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	_, outcome, err := InstallGateHook(dir, command)
	if err != nil || outcome != GateHookUnchanged {
		t.Fatalf("second install = %s %v", outcome, err)
	}
	after, err := os.ReadFile(SettingsPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("the file changed:\n%s\n%s", before, after)
	}
}

// An update replaces the entry this program wrote — say the executable
// moved — and keeps the person's own.
func TestInstallGateHookUpdatesAndKeepsOtherEntries(t *testing.T) {
	dir := t.TempDir()
	settings := `{
  "permissions": {"allow": ["Bash(go test:*)"]},
  "env": {"FOO": "bar"},
  "hooks": {
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "my-own-hook", "timeout": 30}]},
      {"matcher": "` + GateMatcher + `", "hooks": [{"type": "command", "command": "/old/path ` + gateMarker + `"}]}
    ],
    "Stop": [{"hooks": [{"type": "command", "command": "stop-hook"}]}]
  }
}`
	if err := os.WriteFile(SettingsPath(dir), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}
	_, outcome, err := InstallGateHook(dir, GateHookCommand("/new/path/open-agents-bridge"))
	if err != nil || outcome != GateHookUpdated {
		t.Fatalf("install = %s %v", outcome, err)
	}
	data, err := os.ReadFile(SettingsPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	var root struct {
		Permissions map[string][]string `json:"permissions"`
		Env         map[string]string   `json:"env"`
		Hooks       struct {
			PreToolUse []hookGroup `json:"PreToolUse"`
			Stop       []hookGroup `json:"Stop"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "my-own-hook") || !strings.Contains(string(data), "stop-hook") {
		t.Fatalf("a hook of the person's own was dropped:\n%s", data)
	}
	if len(root.Hooks.PreToolUse) != 2 || len(root.Hooks.Stop) != 1 {
		t.Fatalf("groups changed: %+v", root.Hooks)
	}
	if len(root.Permissions["allow"]) != 1 || root.Env["FOO"] != "bar" {
		t.Fatalf("settings of the person's own were dropped:\n%s", data)
	}
	ours := 0
	for _, g := range root.Hooks.PreToolUse {
		for _, h := range g.Hooks {
			if IsGateHookCommand(h.Command) {
				ours++
				if !strings.Contains(h.Command, "/new/path/open-agents-bridge") {
					t.Fatalf("the old command stayed: %s", h.Command)
				}
			}
		}
	}
	if ours != 1 {
		t.Fatalf("gate hooks = %d", ours)
	}
}

// --off takes the marked entry out and leaves everything else.
func TestRemoveGateHookTakesOnlyTheMarkedEntry(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := InstallGateHook(dir, GateHookCommand("/usr/local/bin/open-agents-bridge")); err != nil {
		t.Fatal(err)
	}
	// A group of the person's own beside it.
	root := map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				map[string]any{"matcher": "Bash", "hooks": []any{map[string]any{"type": "command", "command": "mine"}}},
			},
			"Stop": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "stop"}}}},
		},
		"model": "sonnet",
	}
	blob, _ := json.Marshal(root)
	if err := os.WriteFile(SettingsPath(dir), blob, 0o644); err != nil {
		t.Fatal(err)
	}
	// The person's write dropped our entry; put it back beside theirs.
	if _, _, err := InstallGateHook(dir, GateHookCommand("/usr/local/bin/open-agents-bridge")); err != nil {
		t.Fatal(err)
	}
	_, outcome, err := RemoveGateHook(dir)
	if err != nil || outcome != GateHookRemoved {
		t.Fatalf("remove = %s %v", outcome, err)
	}
	data, err := os.ReadFile(SettingsPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), gateMarker) {
		t.Fatalf("the gate hook stayed:\n%s", data)
	}
	for _, keep := range []string{"mine", "stop", "sonnet"} {
		if !strings.Contains(string(data), keep) {
			t.Fatalf("%s was dropped:\n%s", keep, data)
		}
	}
	// Removing again says there is none.
	if _, outcome, _ := RemoveGateHook(dir); outcome != GateHookAbsent {
		t.Fatalf("second remove = %s", outcome)
	}
}

// A settings file that is not valid JSON is refused, never overwritten.
func TestGateHookRefusesBrokenSettings(t *testing.T) {
	dir := t.TempDir()
	broken := "{not json"
	if err := os.WriteFile(SettingsPath(dir), []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := InstallGateHook(dir, GateHookCommand("/x")); err == nil {
		t.Fatal("a broken settings file was accepted")
	}
	if _, _, err := RemoveGateHook(dir); err == nil {
		t.Fatal("a broken settings file was accepted on removal")
	}
	data, err := os.ReadFile(SettingsPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != broken {
		t.Fatalf("the broken file was touched:\n%s", data)
	}
}

// A symbolic-link settings file is written through, not replaced: the link
// stays a link and the file it points at gets the new content.
func TestGateHookSettingsSymlinkIsFollowed(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real-settings.json")
	if err := os.WriteFile(real, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := SettingsPath(dir)
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := InstallGateHook(dir, GateHookCommand("/usr/local/bin/open-agents-bridge")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the settings link was replaced: %v %v", info, err)
	}
	data, err := os.ReadFile(real)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), gateMarker) {
		t.Fatalf("the link's target was not written:\n%s", data)
	}
	if _, outcome, err := RemoveGateHook(dir); err != nil || outcome != GateHookRemoved {
		t.Fatalf("remove = %s %v", outcome, err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the settings link was replaced on removal: %v %v", info, err)
	}
}

// A new settings file is 0600; one that is already there keeps its bits.
func TestGateHookSettingsPermissions(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := InstallGateHook(dir, GateHookCommand("/x")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(SettingsPath(dir)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("a new settings file = %v %v", info, err)
	}
	if err := os.Chmod(SettingsPath(dir), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := InstallGateHook(dir, GateHookCommand("/y")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(SettingsPath(dir)); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("permissions of an existing settings file = %v %v", info, err)
	}
}

// A write that cannot land leaves what is there alone and no temp file behind.
func TestGateHookWriteFailureLeavesTheFileAlone(t *testing.T) {
	dir := t.TempDir()
	// The settings path occupied by a directory: the rename onto it cannot
	// succeed, so the write fails after the temp file was created.
	if err := os.Mkdir(SettingsPath(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := InstallGateHook(dir, GateHookCommand("/x")); err == nil {
		t.Fatal("a write onto a directory succeeded")
	}
	info, err := os.Lstat(SettingsPath(dir))
	if err != nil || !info.IsDir() {
		t.Fatalf("the directory was disturbed: %v %v", info, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".settings-") {
			t.Fatalf("a temp file was left behind: %s", e.Name())
		}
	}
}

// --off in a group that also holds hooks of the person's own takes only this
// program's entry; the group and its other hooks stay.
func TestRemoveGateHookKeepsTheGroupOfOtherHooks(t *testing.T) {
	dir := t.TempDir()
	settings := `{
  "hooks": {
    "PreToolUse": [
      {"matcher": "` + GateMatcher + `", "hooks": [
        {"type": "command", "command": "my-own-hook", "timeout": 30},
        {"type": "command", "command": "/usr/local/bin/open-agents-bridge ` + gateMarker + `"}
      ]},
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "another-own-hook"}]}
    ]
  }
}`
	if err := os.WriteFile(SettingsPath(dir), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}
	_, outcome, err := RemoveGateHook(dir)
	if err != nil || outcome != GateHookRemoved {
		t.Fatalf("remove = %s %v", outcome, err)
	}
	data, err := os.ReadFile(SettingsPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	var root struct {
		Hooks struct {
			PreToolUse []hookGroup `json:"PreToolUse"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	if len(root.Hooks.PreToolUse) != 2 {
		t.Fatalf("groups = %d:\n%s", len(root.Hooks.PreToolUse), data)
	}
	for _, keep := range []string{"my-own-hook", "another-own-hook", "matcher"} {
		if !strings.Contains(string(data), keep) {
			t.Fatalf("%s was dropped:\n%s", keep, data)
		}
	}
	if strings.Contains(string(data), gateMarker) {
		t.Fatalf("the gate hook stayed:\n%s", data)
	}
	// The mixed group keeps its matcher and its own hook's timeout.
	for _, g := range root.Hooks.PreToolUse {
		for _, h := range g.Hooks {
			if h.Command == "my-own-hook" {
				if g.Matcher != GateMatcher || h.Timeout != 30 {
					t.Fatalf("the mixed group was rebuilt wrong: %+v %+v", g, h)
				}
			}
		}
	}
}
