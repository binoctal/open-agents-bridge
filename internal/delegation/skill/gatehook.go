package skill

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// The delegation gate (ADR 0011): a PreToolUse hook in the person's Claude
// Code settings that asks this program, before an edit lands in a repository,
// how the work is to be done — delegated, or declared a self-decision. `open-
// agents-bridge delegate setup` writes it; `delegate setup --off` takes it out
// again. It always goes in the user-level settings (the settings file of the
// Claude Code configuration directory, CLAUDE_CONFIG_DIR first): the gate is
// about the person's habit of letting a session edit directly, not about one
// repository.
//
// Only the entry this program wrote is ever touched: a hook command ending in
// the marker below. Everything else in the file — other hooks, permissions,
// environment — is kept as it is, and a file that is not valid JSON is never
// overwritten.

// GateMatcher is the matcher of the gate hook: the tools that change files.
const GateMatcher = "Edit|Write|MultiEdit|NotebookEdit"

// gateMarker ends the command of every gate hook this program writes.
const gateMarker = "delegate gate-check"

// GateHookCommand is the hook command for an executable path.
func GateHookCommand(executable string) string {
	return shellQuote(executable) + " " + gateMarker
}

// IsGateHookCommand tells whether a hook command is the gate hook of this
// program.
func IsGateHookCommand(command string) bool {
	return strings.HasSuffix(strings.TrimSpace(command), gateMarker)
}

// Outcomes of InstallGateHook and RemoveGateHook.
const (
	GateHookInstalled = "installed"
	GateHookUpdated   = "updated"
	GateHookUnchanged = "unchanged"
	GateHookRemoved   = "removed"
	GateHookAbsent    = "absent"
)

// hookEntry is one command of a hook group. Timeout is kept so an entry of
// the person's own round-trips.
type hookEntry struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout,omitempty"`
}

// hookGroup is one matcher group of a hook event.
type hookGroup struct {
	Matcher string      `json:"matcher,omitempty"`
	Hooks   []hookEntry `json:"hooks"`
}

// gateGroupCommand reports the gate-hook command a raw PreToolUse group
// carries, and whether it carries one.
func gateGroupCommand(raw json.RawMessage) (string, bool) {
	var group hookGroup
	if err := json.Unmarshal(raw, &group); err != nil {
		return "", false
	}
	for _, h := range group.Hooks {
		if h.Type == "command" && IsGateHookCommand(h.Command) {
			return h.Command, true
		}
	}
	return "", false
}

// SettingsPath is the Claude Code settings file of a configuration directory.
func SettingsPath(claudeDir string) string {
	return filepath.Join(claudeDir, "settings.json")
}

// InstallGateHook writes the gate hook into the settings of claudeDir, or
// brings the one it wrote before up to date. command is what the hook runs
// (GateHookCommand of this executable). A file that is not valid JSON is
// refused, not overwritten; everything in it that is not this program's gate
// hook is kept as it is.
func InstallGateHook(claudeDir, command string) (path, outcome string, err error) {
	path = SettingsPath(claudeDir)
	root, err := readSettings(path)
	if err != nil {
		return path, "", err
	}
	hooks, err := settingsHooks(path, root)
	if err != nil {
		return path, "", err
	}
	var groups []json.RawMessage
	if raw, ok := hooks["PreToolUse"]; ok {
		if err := json.Unmarshal(raw, &groups); err != nil {
			return path, "", fmt.Errorf("%s 的 hooks.PreToolUse 不是合法 JSON，没有改动它：%w", path, err)
		}
	}

	ours, err := json.Marshal(hookGroup{Matcher: GateMatcher, Hooks: []hookEntry{{Type: "command", Command: command}}})
	if err != nil {
		return path, "", err
	}
	// A group this program wrote is replaced wholesale: it holds nothing but
	// the gate hook. Groups of the person's own are kept byte for byte.
	outcome = GateHookInstalled
	next := make([]json.RawMessage, 0, len(groups)+1)
	for _, raw := range groups {
		cmd, mine := gateGroupCommand(raw)
		if !mine {
			next = append(next, raw)
			continue
		}
		if cmd == command {
			return path, GateHookUnchanged, nil // already there, word for word
		}
		outcome = GateHookUpdated
	}
	next = append(next, json.RawMessage(ours))
	hooks["PreToolUse"] = mustMarshal(next)
	root["hooks"] = mustMarshal(hooks)
	return path, outcome, writeSettings(path, root)
}

// RemoveGateHook takes the gate hook this program wrote out of the settings
// of claudeDir. Nothing else in the file is touched — a hook group that also
// holds hooks of the person's own keeps them and only loses this program's
// entry — and with no gate hook there it says so.
func RemoveGateHook(claudeDir string) (path, outcome string, err error) {
	path = SettingsPath(claudeDir)
	root, err := readSettings(path)
	if err != nil {
		return path, "", err
	}
	hooks, err := settingsHooks(path, root)
	if err != nil {
		return path, "", err
	}
	raw, ok := hooks["PreToolUse"]
	if !ok {
		return path, GateHookAbsent, nil
	}
	var groups []json.RawMessage
	if err := json.Unmarshal(raw, &groups); err != nil {
		return path, "", fmt.Errorf("%s 的 hooks.PreToolUse 不是合法 JSON，没有改动它：%w", path, err)
	}
	next, removed := removeGateHookFromGroups(groups)
	if !removed {
		return path, GateHookAbsent, nil
	}
	if len(next) == 0 {
		delete(hooks, "PreToolUse")
		if len(hooks) == 0 {
			delete(root, "hooks")
		} else {
			root["hooks"] = mustMarshal(hooks)
		}
	} else {
		hooks["PreToolUse"] = mustMarshal(next)
		root["hooks"] = mustMarshal(hooks)
	}
	return path, GateHookRemoved, writeSettings(path, root)
}

// removeGateHookFromGroups takes this program's hook entry out of every group
// of groups. A group that held nothing else goes away; a group that also held
// hooks of the person's own keeps them (rebuilt from its matcher and its
// remaining hooks — a group this program did not write holds nothing but
// those); a group that cannot be parsed is kept as it is.
func removeGateHookFromGroups(groups []json.RawMessage) (next []json.RawMessage, removed bool) {
	next = make([]json.RawMessage, 0, len(groups))
	for _, raw := range groups {
		var group struct {
			Matcher string            `json:"matcher"`
			Hooks   []json.RawMessage `json:"hooks"`
		}
		if err := json.Unmarshal(raw, &group); err != nil {
			next = append(next, raw) // not ours to touch
			continue
		}
		kept := make([]json.RawMessage, 0, len(group.Hooks))
		for _, hookRaw := range group.Hooks {
			var hook hookEntry
			if json.Unmarshal(hookRaw, &hook) == nil &&
				hook.Type == "command" && IsGateHookCommand(hook.Command) {
				removed = true
				continue
			}
			kept = append(kept, hookRaw)
		}
		if len(kept) == len(group.Hooks) {
			next = append(next, raw) // nothing of ours in it: byte for byte
			continue
		}
		if len(kept) > 0 {
			next = append(next, mustMarshal(hookGroup{Matcher: group.Matcher, Hooks: rebuildHooks(kept)}))
		}
	}
	return next, removed
}

// rebuildHooks parses kept raw hook entries back into hookEntry values, so a
// surviving group round-trips through the same shape every other group of
// this file uses.
func rebuildHooks(kept []json.RawMessage) []hookEntry {
	out := make([]hookEntry, 0, len(kept))
	for _, raw := range kept {
		var hook hookEntry
		if err := json.Unmarshal(raw, &hook); err == nil {
			out = append(out, hook)
		}
	}
	return out
}

// readSettings reads a settings file into its keys; a missing one is an empty
// file, a broken one an error (the caller must not overwrite it).
func readSettings(path string) (map[string]json.RawMessage, error) {
	root := map[string]json.RawMessage{}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return root, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("%s 不是合法 JSON，没有改动它：%w", path, err)
	}
	return root, nil
}

// settingsHooks is the hooks object of a settings file.
func settingsHooks(path string, root map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	hooks := map[string]json.RawMessage{}
	raw, ok := root["hooks"]
	if !ok {
		return hooks, nil
	}
	if err := json.Unmarshal(raw, &hooks); err != nil {
		return nil, fmt.Errorf("%s 的 hooks 不是合法 JSON，没有改动它：%w", path, err)
	}
	return hooks, nil
}

// writeSettings puts the settings file in place whole: the new bytes go to a
// temp file beside it, are flushed, and are renamed over it, so a crash or a
// concurrent reader never sees half a file. A file that is already there keeps
// its permissions (a new one is 0600), and a symbolic link is followed to its
// target — the link itself stays a link.
func writeSettings(path string, root map[string]json.RawMessage) error {
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return writeSettingsBytes(path, append(data, '\n'))
}

// writeSettingsBytes puts data in place as the settings file, the way
// writeSettings says.
func writeSettingsBytes(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	target := path
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			target = resolved
		}
	}
	perm := fs.FileMode(0o600)
	if info, err := os.Stat(target); err == nil {
		perm = info.Mode().Perm()
	}
	f, err := os.CreateTemp(filepath.Dir(target), ".settings-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Chmod(perm)
	}
	if werr == nil {
		werr = f.Sync()
	}
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(tmp)
		return werr
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func mustMarshal(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return data
}

// shellQuote makes one shell word of a path: quoted when it holds a space or
// a quote, plain otherwise.
func shellQuote(s string) string {
	if !strings.ContainsAny(s, ` "'\`) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
