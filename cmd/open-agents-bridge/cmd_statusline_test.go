package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/delegation/skill"
)

// `delegate statusline --install` writes the status line when the settings
// have none, says so when it is there, and leaves one of the person's own.
func TestDelegateStatuslineInstall(t *testing.T) {
	c := newCLI(t)
	claudeDir := filepath.Join(c.home, ".claude")
	if code := c.run(t, "delegate", "statusline", "--install"); code != 0 {
		t.Fatalf("exit code %d: %s%s", code, c.out.String(), c.errs.String())
	}
	if state, cmd, _ := skill.StatuslineState(claudeDir); state != skill.StatuslineOurs || !strings.HasSuffix(cmd, " delegate statusline") {
		t.Fatalf("state %q, command %q", state, cmd)
	}
	if code := c.run(t, "delegate", "statusline", "--install"); code != 0 || !strings.Contains(c.out.String(), "已经在显示") {
		t.Fatalf("again: exit code %d: %s", code, c.out.String())
	}

	own := `{"statusLine": {"type": "command", "command": "my-line"}}`
	if err := os.WriteFile(skill.SettingsPath(claudeDir), []byte(own), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := c.run(t, "delegate", "statusline", "--install"); code != delegation.ExitFailed {
		t.Fatalf("a statusLine of the person's own: exit code %d", code)
	}
	if !strings.Contains(c.out.String(), "my-line") {
		t.Errorf("the refusal does not say how to show both:\n%s", c.out.String())
	}
	if data, _ := os.ReadFile(skill.SettingsPath(claudeDir)); string(data) != own {
		t.Fatalf("the settings were rewritten: %s", data)
	}
}

// `delegate statusline --install` also brings a statusLine of its own up to
// date: one without a refreshInterval gets one, and the command says so; one
// that has an interval already is left alone with the usual words.
func TestDelegateStatuslineInstallAddsTheRefreshInterval(t *testing.T) {
	c := newCLI(t)
	claudeDir := filepath.Join(c.home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ours := `{"statusLine": {"type": "command", "command": "open-agents-bridge delegate statusline", "padding": 1}, "theme": "dark"}`
	if err := os.WriteFile(skill.SettingsPath(claudeDir), []byte(ours), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := c.run(t, "delegate", "statusline", "--install"); code != 0 {
		t.Fatalf("exit code %d: %s%s", code, c.out.String(), c.errs.String())
	}
	if !strings.Contains(c.out.String(), "refreshInterval") || !strings.Contains(c.out.String(), "5") || !strings.Contains(c.out.String(), "刷新") {
		t.Fatalf("the update does not say what it did:\n%s", c.out.String())
	}
	data, err := os.ReadFile(skill.SettingsPath(claudeDir))
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	var line struct {
		Padding         int `json:"padding"`
		RefreshInterval int `json:"refreshInterval"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(root["statusLine"], &line); err != nil || line.Padding != 1 || line.RefreshInterval != 5 {
		t.Fatalf("padding %d, refreshInterval %d, err %v", line.Padding, line.RefreshInterval, err)
	}
	if string(bytes.TrimSpace(root["theme"])) != `"dark"` {
		t.Fatalf("the rest of the file changed: %s", data)
	}
	// One that has an interval already keeps the words of "unchanged" and
	// its bytes.
	again, _ := os.ReadFile(skill.SettingsPath(claudeDir))
	if code := c.run(t, "delegate", "statusline", "--install"); code != 0 || !strings.Contains(c.out.String(), "已经在显示") {
		t.Fatalf("again: exit code %d: %s", code, c.out.String())
	}
	if data, _ := os.ReadFile(skill.SettingsPath(claudeDir)); !bytes.Equal(data, again) {
		t.Fatalf("the settings were rewritten: %s", data)
	}
}

// The readiness check and the stage view say, on the standard error, that the
// status bar can show delegations — until it does. The result stays on the
// standard output and the exit code is untouched.
func TestDelegateStatusHintsAtTheStatusline(t *testing.T) {
	c := newCLI(t)
	listenFakeBridge(t, c, answering)
	if code := c.run(t, "delegate", "status"); code != 0 {
		t.Fatalf("exit code %d: %s", code, c.errs.String())
	}
	if !strings.Contains(c.errs.String(), "statusline --install") || strings.Contains(c.out.String(), "statusline") {
		t.Fatalf("out %q, errs %q", c.out.String(), c.errs.String())
	}
	if code := c.run(t, "delegate", "status", "--id", testDelegation); code != 0 || strings.Contains(c.errs.String(), "statusline") {
		t.Fatalf("status of one delegation hints: %d %q", code, c.errs.String())
	}
	if code := c.run(t, "delegate", "statusline", "--install"); code != 0 {
		t.Fatalf("install: %d", code)
	}
	if code := c.run(t, "delegate", "status"); code != 0 || strings.Contains(c.errs.String(), "statusline") {
		t.Fatalf("hints once installed: %d %q", code, c.errs.String())
	}
}
