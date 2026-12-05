package skill

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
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
	StatuslineUnchanged = "unchanged"
	StatuslineRefused   = "refused"
)

// statuslineSetting is the statusLine key of a settings file.
type statuslineSetting struct {
	Type    string `json:"type"`
	Command string `json:"command"`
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
// it is (unchanged); one that runs something else is left as it is too
// (refused), and existing says what it runs. A file that is not valid JSON is
// an error and is not touched.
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
		return path, StatuslineUnchanged, have, nil
	case StatuslineForeign:
		return path, StatuslineRefused, have, nil
	}
	value, err := json.Marshal(statuslineSetting{Type: "command", Command: command})
	if err != nil {
		return path, "", "", err
	}
	next, err := addTopLevelKey(data, "statusLine", value)
	if err != nil {
		return path, "", "", fmt.Errorf("%s：%w", path, err)
	}
	return path, StatuslineInstalled, "", writeSettingsBytes(path, next)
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
