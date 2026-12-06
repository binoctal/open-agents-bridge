package skill

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
)

// The delegation status line: `delegate statusline --install` puts the
// statusLine of the person's Claude Code user settings in place, so the
// status bar shows the delegations of the project. A statusLine of the
// person's own is never replaced: Claude Code runs a single command there,
// and which one is the person's choice. The file is edited as text — one key
// added before its closing brace — so its keys keep their order and its
// layout; the result is parsed again before it is written.

// statuslineMarker ends the command of the status line this program offers.
const statuslineMarker = "delegate statusline"

// StatuslineCommand is the statusLine command for a program: its name on the
// PATH when that resolves, so the line survives an upgrade that moves the
// binary.
func StatuslineCommand(program string) string {
	return shellQuote(program) + " " + statuslineMarker
}

// IsStatuslineCommand tells whether a statusLine command is the delegation
// status line, alone or inside a command of the person's own that also runs
// it.
func IsStatuslineCommand(command string) bool {
	return strings.Contains(command, statuslineMarker)
}

// States of the statusLine setting.
const (
	StatuslineAbsent  = "absent"  // no statusLine at all
	StatuslineOurs    = "ours"    // runs the delegation status line
	StatuslineForeign = "foreign" // runs something else
)

// Outcomes of InstallStatusline.
const (
	StatuslineInstalled = "installed"
	StatuslineUpdated   = "updated" // ours, and the refresh interval was added
	StatuslineUnchanged = "unchanged"
	StatuslineRefused   = "refused"
)

// statuslineRefreshSeconds is how often Claude Code is told to rerun the
// status line: without it the line waits for an event, so a delegation in
// progress does not move on its own.
const statuslineRefreshSeconds = 5

// statuslineSetting is the statusLine key of a settings file.
type statuslineSetting struct {
	Type            string `json:"type"`
	Command         string `json:"command"`
	RefreshInterval int    `json:"refreshInterval,omitempty"`
}

// StatuslineState reads the statusLine of the settings of claudeDir: whether
// there is one, and whether it runs the delegation status line. command is
// the one it runs, when there is one.
func StatuslineState(claudeDir string) (state, command string, err error) {
	root, err := readSettings(SettingsPath(claudeDir))
	if err != nil {
		return "", "", err
	}
	return statuslineOf(root)
}

func statuslineOf(root map[string]json.RawMessage) (state, command string, err error) {
	raw, ok := root["statusLine"]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return StatuslineAbsent, "", nil
	}
	var line statuslineSetting
	if err := json.Unmarshal(raw, &line); err != nil {
		return StatuslineForeign, strings.TrimSpace(string(raw)), nil
	}
	if line.Type == "command" && IsStatuslineCommand(line.Command) {
		return StatuslineOurs, line.Command, nil
	}
	if line.Command == "" {
		return StatuslineForeign, strings.TrimSpace(string(raw)), nil
	}
	return StatuslineForeign, line.Command, nil
}

// InstallStatusline puts the delegation status line in the settings of
// claudeDir when they have no statusLine. One that already runs it is left as
// it is, except that a statusLine of this program's own without a
// refreshInterval gets one (updated) — Claude Code reruns the line only on
// events, so without the interval a delegation in progress does not move. A
// refreshInterval that is there already, whatever its value, is the person's
// own and is not touched (unchanged). A statusLine that runs something else
// is left as it is too (refused), and existing says what it runs. A file that
// is not valid JSON is an error and is not touched.
func InstallStatusline(claudeDir, command string) (path, outcome, existing string, err error) {
	path = SettingsPath(claudeDir)
	data, err := os.ReadFile(path)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return path, "", "", err
	}
	root := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &root); err != nil {
			return path, "", "", fmt.Errorf("%s 不是合法 JSON，没有改动它：%w", path, err)
		}
	}
	state, have, err := statuslineOf(root)
	if err != nil {
		return path, "", "", err
	}
	switch state {
	case StatuslineOurs:
		outcome, existing, err = statuslineAddRefresh(path, data, root, have)
		return path, outcome, existing, err
	case StatuslineForeign:
		return path, StatuslineRefused, have, nil
	}
	value, err := json.Marshal(statuslineSetting{Type: "command", Command: command, RefreshInterval: statuslineRefreshSeconds})
	if err != nil {
		return path, "", "", err
	}
	next, err := addTopLevelKey(data, "statusLine", value)
	if err != nil {
		return path, "", "", fmt.Errorf("%s：%w", path, err)
	}
	return path, StatuslineInstalled, "", writeSettingsBytes(path, next)
}

// statuslineAddRefresh is the ours case of InstallStatusline: the statusLine
// of root gets a refreshInterval when it has none (updated), and is left
// alone when it has one (unchanged) — its value is the person's own. The key
// is added to the object as it stands in data, as text, so its other fields
// and every other part of the file keep their bytes; what comes out is
// parsed again before anything is written.
func statuslineAddRefresh(path string, data []byte, root map[string]json.RawMessage, have string) (outcome, existing string, err error) {
	raw := root["statusLine"]
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		// statuslineOf called this ours, so it parsed as an object; a file
		// that says otherwise now is left alone.
		return StatuslineUnchanged, have, nil
	}
	if _, ok := fields["refreshInterval"]; ok {
		return StatuslineUnchanged, have, nil
	}
	replacement, err := addStatuslineRefreshInterval(raw, statuslineRefreshSeconds)
	if err != nil {
		return "", "", fmt.Errorf("%s：%w", path, err)
	}
	next, err := putStatuslineValue(data, raw, replacement)
	if err != nil {
		return "", "", fmt.Errorf("%s：%w", path, err)
	}
	// Nothing is written before the new bytes are read back: the file must
	// still parse, hold the same top-level keys, and its statusLine must
	// carry the interval as a number.
	var after map[string]json.RawMessage
	if err := json.Unmarshal(next, &after); err != nil {
		return "", "", fmt.Errorf("%s：加上 refreshInterval 之后不再是合法 JSON，没有改动它：%w", path, err)
	}
	if len(after) != len(root) {
		return "", "", fmt.Errorf("%s：加上 refreshInterval 会动到别的键，没有改动它", path)
	}
	for key, was := range root {
		if key != "statusLine" && !bytes.Equal(after[key], was) {
			return "", "", fmt.Errorf("%s：加上 refreshInterval 会改到 %s，没有改动它", path, key)
		}
	}
	var line map[string]json.RawMessage
	if err := json.Unmarshal(after["statusLine"], &line); err != nil {
		return "", "", fmt.Errorf("%s：加上 refreshInterval 之后 statusLine 不再是对象，没有改动它：%w", path, err)
	}
	if got := string(bytes.TrimSpace(line["refreshInterval"])); got != strconv.Itoa(statuslineRefreshSeconds) {
		return "", "", fmt.Errorf("%s：refreshInterval 没有加上（读到 %q），没有改动它", path, got)
	}
	return StatuslineUpdated, have, writeSettingsBytes(path, next)
}

// addStatuslineRefreshInterval returns raw — the bytes of the statusLine
// object as they stand in the file — with the refreshInterval key added, as
// text: before the closing brace, after a comma when the object holds keys
// already, on a line of its own indented like the first key when the object
// is written across lines, as tight as the object is when it is not. The
// result must parse as an object holding the key, or nothing is returned.
func addStatuslineRefreshInterval(raw []byte, seconds int) ([]byte, error) {
	key, _ := json.Marshal("refreshInterval")
	value, _ := json.Marshal(seconds)
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, errors.New("statusLine 不是一个 JSON 对象，没有改动它")
	}
	inner := trimmed[1 : len(trimmed)-1]
	// The blank runs inside the braces: before the first key and after the
	// last one. They say how the object is written, so the added key matches.
	open, close := leadingBlank(inner), trailingBlank(inner)
	if len(bytes.TrimSpace(inner)) == 0 {
		// An object with no keys at all (one that runs our line has at least
		// a command, but the function stands on its own): one key, tight.
		return []byte("{\"" + string(key) + "\":" + string(value) + "}"), nil
	}
	var entry string
	switch {
	case bytes.ContainsRune(inner, '\n'):
		// Across lines: a line of the indent of the first key, closed the
		// way the object closes.
		indent := open[strings.LastIndex(open, "\n")+1:]
		entry = ",\n" + indent + string(key) + ": " + string(value) + string(close)
	case len(open) > 0 || len(close) > 0 || roomyColons(inner):
		// One line with room in it: keep its spacing.
		entry = ", " + string(key) + ": " + string(value) + string(close)
	default:
		entry = "," + string(key) + ":" + string(value)
	}
	out := append([]byte{'{'}, bytes.TrimRight(inner, " \t\r\n")...)
	out = append(out, entry...)
	out = append(out, '}')
	var check map[string]json.RawMessage
	if err := json.Unmarshal(out, &check); err != nil {
		return nil, fmt.Errorf("加上 refreshInterval 之后 statusLine 不再是合法 JSON，没有改动它：%w", err)
	}
	if got := string(bytes.TrimSpace(check["refreshInterval"])); got != string(value) {
		return nil, errors.New("加上 refreshInterval 没有成功，没有改动它")
	}
	return out, nil
}

// putStatuslineValue returns data with the value of the top-level statusLine
// key — the bytes raw, as they stand in data — replaced by replacement: the
// span of raw is found behind the key and its colon, and every byte around
// it is kept as it is. The key name is checked to really be followed by the
// value, so a "statusLine" inside a string of the file does not fool it.
func putStatuslineValue(data, raw, replacement []byte) ([]byte, error) {
	const name = `"statusLine"`
	for from := 0; from < len(data); {
		at := bytes.Index(data[from:], []byte(name))
		if at < 0 {
			break
		}
		at += from
		i := at + len(name)
		for i < len(data) && isJSONBlank(data[i]) {
			i++
		}
		if i < len(data) && data[i] == ':' {
			i++
			for i < len(data) && isJSONBlank(data[i]) {
				i++
			}
			if bytes.HasPrefix(data[i:], raw) {
				out := append([]byte{}, data[:i]...)
				out = append(out, replacement...)
				out = append(out, data[i+len(raw):]...)
				return out, nil
			}
		}
		from = at + 1
	}
	return nil, errors.New("找不到 statusLine 的位置，没有改动它")
}

// isJSONBlank says whether b is the whitespace JSON allows between tokens.
func isJSONBlank(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

// roomyColons says whether the object writes its colons with room behind
// them ("key": value), the way an object written tight does not
// ("key":value).
func roomyColons(inner []byte) bool {
	i := bytes.IndexByte(inner, ':')
	return i >= 0 && i+1 < len(inner) && (inner[i+1] == ' ' || inner[i+1] == '\t')
}

// leadingBlank is the run of JSON whitespace at the head of b, and
// trailingBlank the one at its tail.
func leadingBlank(b []byte) string {
	n := 0
	for n < len(b) && isJSONBlank(b[n]) {
		n++
	}
	return string(b[:n])
}

func trailingBlank(b []byte) string {
	n := len(b)
	for n > 0 && isJSONBlank(b[n-1]) {
		n--
	}
	return string(b[n:])
}

// addTopLevelKey adds one key to the JSON object in data, as text: before the
// closing brace, after a comma when the object holds keys already, indented
// like a file written with two spaces. An empty or missing file becomes an
// object of that key alone. The result must parse as an object holding the
// key, or nothing is returned.
func addTopLevelKey(data []byte, key string, value json.RawMessage) ([]byte, error) {
	name, _ := json.Marshal(key)
	entry := "  " + string(name) + ": " + string(value)
	trimmed := bytes.TrimSpace(data)
	var out []byte
	if len(trimmed) == 0 {
		out = []byte("{\n" + entry + "\n}\n")
	} else {
		end := bytes.LastIndexByte(data, '}')
		if end < 0 || !bytes.HasPrefix(trimmed, []byte("{")) {
			return nil, errors.New("不是一个 JSON 对象，没有改动它")
		}
		head := bytes.TrimRight(data[:end], " \t\r\n")
		sep := ",\n"
		if bytes.HasSuffix(head, []byte("{")) {
			sep = "\n"
		}
		out = append(append([]byte{}, head...), []byte(sep+entry+"\n}")...)
		out = append(out, data[end+1:]...)
		if !bytes.HasSuffix(out, []byte("\n")) {
			out = append(out, '\n')
		}
	}
	var check map[string]json.RawMessage
	if err := json.Unmarshal(out, &check); err != nil {
		return nil, fmt.Errorf("加上 %s 之后不再是合法 JSON，没有改动它：%w", key, err)
	}
	if _, ok := check[key]; !ok {
		return nil, fmt.Errorf("加上 %s 没有成功，没有改动它", key)
	}
	return out, nil
}

// StatuslineCombineHint is what to say when the person's settings run a
// status line of their own: how to show both on one line.
func StatuslineCombineHint(existing, ours string) string {
	return fmt.Sprintf(`Claude Code 只运行一条状态栏命令，现在的是：
  %s
想两者都显示，可写一个小脚本（标准输入要同时交给两条命令），例如：
  #!/bin/sh
  in=$(cat)
  a=$(printf '%%s' "$in" | %s)
  b=$(printf '%%s' "$in" | %s)
  printf '%%s  %%s\n' "$a" "$b"
再把 statusLine.command 指向这个脚本。`, existing, existing, ours)
}
