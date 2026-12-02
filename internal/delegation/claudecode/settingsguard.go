package claudecode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// The engine reads settings files of its own when a session starts, and again
// while it runs. Whatever they say about permissions is the engine's decision,
// not the local policy's. Measured with the real engine (2026-11-28/29):
//   - the rules of the workspace's local settings, the rules of the private
//     settings, and the rules of the project settings once the private file
//     holds a trust record for the workspace each let an edit or a command
//     through without the client being asked;
//   - a hook that runs before a tool and answers "allow" does so wherever it
//     is configured;
//   - a file written while a session runs is taken in about three seconds
//     later.
//
// So the files are checked before any session of a role starts and watched
// while one is live.

// settingsDoc is the part of a settings document that decides or moves a
// permission.
type settingsDoc struct {
	Permissions map[string]json.RawMessage `json:"permissions"`
	Hooks       map[string]json.RawMessage `json:"hooks"`
}

// decidingKeys names what in a settings document decides a permission: every
// key under permissions that says something, and every hook event that has
// hooks. Sorted.
func decidingKeys(doc settingsDoc) []string {
	var keys []string
	for name, raw := range doc.Permissions {
		if !emptyJSON(raw) {
			keys = append(keys, "permissions."+name)
		}
	}
	for event, raw := range doc.Hooks {
		if !emptyJSON(raw) {
			keys = append(keys, "hooks."+event)
		}
	}
	sort.Strings(keys)
	return keys
}

// looseningKeys names the settings that would let the engine edit or run a
// command without asking the client, or reach beyond the workspace: allow
// rules, another default mode, additional directories, and a hook that runs
// before a tool and can allow it. Sorted.
func looseningKeys(doc settingsDoc) []string {
	var keys []string
	if !emptyJSON(doc.Permissions["allow"]) {
		keys = append(keys, "permissions.allow")
	}
	if mode := strings.TrimSpace(string(doc.Permissions["defaultMode"])); !emptyJSON(doc.Permissions["defaultMode"]) && !strings.EqualFold(mode, `"default"`) {
		keys = append(keys, "permissions.defaultMode")
	}
	if !emptyJSON(doc.Permissions["additionalDirectories"]) {
		keys = append(keys, "permissions.additionalDirectories")
	}
	if !emptyJSON(doc.Hooks["PreToolUse"]) {
		keys = append(keys, "hooks.PreToolUse")
	}
	sort.Strings(keys)
	return keys
}

// emptyJSON tells whether a value says nothing: absent, null, "", an empty
// object or an empty list.
func emptyJSON(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == `""` {
		return true
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) == nil {
		return len(list) == 0
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) == nil {
		return len(object) == 0
	}
	return false
}

// readSettingsDoc reads a settings file. ok is false when the file is there
// but cannot be read or parsed; missing is not a problem.
func readSettingsDoc(path string) (doc settingsDoc, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		// The engine ignores a file that is not there, and so does the guard.
		return doc, os.IsNotExist(err)
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return doc, false
	}
	return doc, true
}

// SessionSettingsProblem is the check before a session of a role starts, and
// again while one is live. It refuses what would let the engine act without
// asking the local policy:
//
//   - the private settings of the role (the bridge writes only platform,
//     credential and model keys there, for a local config source);
//   - a trust record in the private file the engine keeps beside them — the
//     allow rules of the workspace's project settings apply only in a
//     workspace that record says is trusted;
//   - the local settings of the workspace, where a main session keeps the
//     allowances its user clicked;
//   - a hook of the project settings that runs before a tool: it can allow
//     the call itself, trusted or not.
//
// The rest of the committed project settings are the workspace's own
// configuration and take effect as they are. The reason names files and keys.
func (e *Engine) SessionSettingsProblem(workspace, configDir string) string {
	const howTo = "。委托会话启动时会读它，有了这些项就能不问本机策略直接动手"

	private := filepath.Join(configDir, "settings.json")
	doc, ok := readSettingsDoc(private)
	switch {
	case !ok:
		return "「" + private + "」读不出来（不是合法的 JSON），而委托会话启动时会读它"
	case len(decidingKeys(doc)) > 0:
		return "「" + private + "」里有 " + strings.Join(decidingKeys(doc), "、") + "；bridge 只在这里写平台、凭据与模型" + howTo
	}

	if problem := trustProblem(filepath.Join(configDir, ".claude.json")); problem != "" {
		return problem
	}

	// The local settings of the workspace: a main session keeps the
	// allowances its user clicked here.
	local := filepath.Join(workspace, ".claude", "settings.local.json")
	doc, ok = readSettingsDoc(local)
	switch {
	case !ok:
		return "工作区的「" + local + "」读不出来（不是合法的 JSON），而委托会话启动时会读它"
	case len(decidingKeys(doc)) > 0:
		return "工作区的「" + local + "」里有 " + strings.Join(decidingKeys(doc), "、") + "；主会话里点过「不再询问」就会写到这里" + howTo + "。把这些项从这个文件里去掉再开始"
	}

	// Measured (2026-11-29): a PreToolUse hook that answers "allow" lets an
	// edit or a command through without the client being asked, with or
	// without a trust record; a PermissionRequest hook does not.
	project := filepath.Join(workspace, ".claude", "settings.json")
	doc, ok = readSettingsDoc(project)
	switch {
	case !ok:
		return "工作区的「" + project + "」读不出来（不是合法的 JSON），而委托会话启动时会读它"
	case !emptyJSON(doc.Hooks["PreToolUse"]):
		return "工作区的「" + project + "」里有 hooks.PreToolUse；项目里的 PreToolUse 钩子能自己放行一次操作，不问本机策略。把它从项目设置里去掉，这个工作区才能委托"
	}
	return ""
}

// trustProblem tells why the private file of the engine says a workspace is
// trusted. The private directory belongs to the sessions of one role, which
// never answer a trust question: any trust record in it is not theirs.
func trustProblem(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		// The engine rewrites this file while it runs; one that is not there,
		// or torn in the middle of a write, holds no record the engine reads.
		return ""
	}
	var doc struct {
		Projects map[string]struct {
			Trusted *bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return ""
	}
	trusted := 0
	for _, project := range doc.Projects {
		if project.Trusted != nil && *project.Trusted {
			trusted++
		}
	}
	if trusted == 0 {
		return ""
	}
	return "「" + path + "」里有 " + strconv.Itoa(trusted) + " 条「工作区已信任」的记录（hasTrustDialogAccepted）。工作区已信任时，里面已提交的权限规则就不问本机策略了"
}
