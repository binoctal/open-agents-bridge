package claudecode

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

// The local config sources of a delegated role (ADR 0005). The settings files
// of the engine name the platform, credential and model the role runs with:
//
//   - project: the workspace's own .claude/settings.json and
//     settings.local.json (the latter copied in by init, without permission
//     or hook keys);
//   - global: this machine's global settings, of which only what names a
//     platform, a credential or a model is kept (GlobalSnapshot) and written
//     into the role's private config directory.
//
// The private config directory stays the role's own either way, so nothing a
// main session keeps in the global directory (trust records, allowances,
// hooks) reaches a delegated session.

// keptGlobalKeys are the top-level keys of the global settings the snapshot
// keeps: they name the platform, the credential or the model.
var keptGlobalKeys = []string{"env", "model", "apiKeyHelper"}

// platformKeys are the env names that say where the requests go or what
// authenticates them; one of them makes a local source usable.
var platformKeys = []string{envBaseURL, envAPIKey, envAuthToken, envOAuthToken}

// globalDir is the directory the global source reads.
func (e *Engine) globalDir() string {
	if e.globalConfigDir != "" {
		return e.globalConfigDir
	}
	if dir := os.Getenv(envConfigDir); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude")
}

// GlobalSnapshot reads the global settings and keeps the platform, credential
// and model keys. nil when the file is not there or keeps nothing.
func (e *Engine) GlobalSnapshot() ([]byte, error) {
	dir := e.globalDir()
	if dir == "" {
		return nil, errors.New("找不到本机的全局配置目录")
	}
	path := filepath.Join(dir, "settings.json")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, errors.New("「" + path + "」不是合法的 JSON")
	}
	kept := map[string]json.RawMessage{}
	for _, key := range keptGlobalKeys {
		if raw, ok := doc[key]; ok && !emptyJSON(raw) {
			kept[key] = raw
		}
	}
	if len(kept) == 0 {
		return nil, nil
	}
	return json.Marshal(kept)
}

// LocalSourceProblem tells why a source cannot carry a role.
func (e *Engine) LocalSourceProblem(source, workspace string, snapshot []byte) string {
	switch source {
	case engine.SourceProject:
		files := []string{
			filepath.Join(workspace, ".claude", "settings.json"),
			filepath.Join(workspace, ".claude", "settings.local.json"),
		}
		for _, path := range files {
			data, err := os.ReadFile(path)
			if err == nil && namesPlatform(data) {
				return ""
			}
		}
		return "项目配置里没有平台地址或凭据（在「" + strings.Join(files, "」「") + "」的 env 里找 " +
			strings.Join(platformKeys, "、") + "）：给项目写上，或把这个角色改成「全局配置」"
	case engine.SourceGlobal:
		if namesPlatform(snapshot) {
			return ""
		}
		// Without a platform of its own the global source runs on this
		// machine's login (hostlogin.go); whether the token lasts the round
		// is the round's check.
		if _, _, err := e.hostLogin(); err == nil {
			return ""
		}
		return "本机全局配置（" + filepath.Join(e.globalDir(), "settings.json") + "）里没有平台地址或凭据（env 里的 " +
			strings.Join(platformKeys, "、") + "，或 apiKeyHelper），这台电脑也没有登录 Claude Code：" +
			"写上，或在终端运行 claude 并 /login 登录，或给这个角色选一个身份档案"
	}
	return "不认识的配置来源「" + source + "」"
}

// namesPlatform tells whether a settings document names a platform address
// or a credential.
func namesPlatform(data []byte) bool {
	var doc struct {
		Env          map[string]any `json:"env"`
		APIKeyHelper any            `json:"apiKeyHelper"`
	}
	if len(data) == 0 || json.Unmarshal(data, &doc) != nil {
		return false
	}
	if helper, _ := doc.APIKeyHelper.(string); strings.TrimSpace(helper) != "" {
		return true
	}
	for _, key := range platformKeys {
		if value, _ := doc.Env[key].(string); strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

// PrepareLocalConfig writes the private settings of a role's session. For the
// global source they are the snapshot; for the project source nothing but the
// model pins, so the project's own files decide the rest. A set model is
// pinned in the env of these settings as well as in the launch env.
func (e *Engine) PrepareLocalConfig(source, configDir string, snapshot []byte, model string) error {
	doc := map[string]any{}
	if source == engine.SourceGlobal && len(snapshot) > 0 {
		if err := json.Unmarshal(snapshot, &doc); err != nil {
			return errors.New("全局配置快照读不懂")
		}
	}
	if model != "" {
		env := map[string]any{}
		if current, ok := doc["env"].(map[string]any); ok {
			env = current
		}
		for _, k := range pinsFor(model) {
			env[k] = model
		}
		doc["env"] = env
		doc["model"] = model
	}
	// Written every round, empty when there is nothing to say: what an
	// earlier round wrote must not linger.
	path := filepath.Join(configDir, "settings.json")
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// CopyLocalSettings copies <source>/.claude/settings.local.json into the
// workspace with permissions and hooks dropped (ADR 0004): the settings guard
// refuses a workspace whose local settings decide a permission.
func (e *Engine) CopyLocalSettings(sourceRepo, workspace string, overwrite bool) (string, string, error) {
	const rel = ".claude/settings.local.json"
	data, err := os.ReadFile(filepath.Join(sourceRepo, rel))
	if errors.Is(err, fs.ErrNotExist) {
		return "none", rel, nil
	}
	if err != nil {
		return "", rel, err
	}
	dst := filepath.Join(workspace, rel)
	if !overwrite {
		if _, err := os.Stat(dst); err == nil {
			return "kept", rel, nil
		}
	}
	stripped, err := StripDecidingSettings(data)
	if err != nil {
		return "", rel, errors.New("「" + filepath.Join(sourceRepo, rel) + "」" + err.Error())
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", rel, err
	}
	if err := os.WriteFile(dst, append(stripped, '\n'), 0o600); err != nil {
		return "", rel, err
	}
	return "copied", rel, nil
}

// StripDecidingSettings drops permissions and hooks from a settings document.
func StripDecidingSettings(data []byte) ([]byte, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, errors.New("不是合法的 JSON")
	}
	delete(doc, "permissions")
	delete(doc, "hooks")
	return json.MarshalIndent(doc, "", "  ")
}

// SessionSettings is the startup settings layer that carries the role's model.
// A project's own settings file may pin ANTHROPIC_MODEL in its env block, and
// that block outranks the process environment and the private user-layer
// file; only a layer passed at session start with the env block and the model
// written together wins (measured 2026-12-03, CLI 2.1.332).
func (e *Engine) SessionSettings(model string) map[string]any {
	if model == "" {
		return nil
	}
	env := make(map[string]any, len(modelPins))
	for _, k := range pinsFor(model) {
		env[k] = model
	}
	return map[string]any{"model": model, "env": env}
}

// ToolHookTimeoutSeconds bounds one run of the tool hook inside Claude Code.
// The hook itself gives up on the bridge well before (delegation.PreToolWait).
const ToolHookTimeoutSeconds = 15

// ToolHookSettings is the PreToolUse hook every tool call that edits a file
// or runs a command goes through. Claude Code runs it next to any hook the
// project has, and a refusal from either refuses the call, with the reason
// handed to the model (measured 2026-12-04 against the adapter in use).
func (e *Engine) ToolHookSettings(command string) map[string]any {
	if command == "" {
		return nil
	}
	return map[string]any{"hooks": map[string]any{
		"PreToolUse": []any{map[string]any{
			"matcher": strings.Join(delegationHookedTools, "|"),
			"hooks": []any{map[string]any{
				"type":    "command",
				"command": command,
				"timeout": ToolHookTimeoutSeconds,
			}},
		}},
	}}
}

// delegationHookedTools are the tools the hook covers; it is the list the
// delegation package names (HookedTools), kept here so this package does not
// import it.
var delegationHookedTools = []string{"Bash", "Edit", "Write", "MultiEdit", "NotebookEdit"}

var _ engine.ToolHooks = (*Engine)(nil)
var _ engine.LocalSources = (*Engine)(nil)
var _ engine.SessionOverlay = (*Engine)(nil)
