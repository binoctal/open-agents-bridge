package skill

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const ourLine = "open-agents-bridge delegate statusline"

func writeFile(t *testing.T, dir, text string) string {
	t.Helper()
	path := SettingsPath(dir)
	if err := os.WriteFile(path, []byte(text), 0o640); err != nil {
		t.Fatal(err)
	}
	return path
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestInstallStatuslineCreatesAMissingFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "claude")
	path, outcome, _, err := InstallStatusline(dir, ourLine)
	if err != nil || outcome != StatuslineInstalled {
		t.Fatalf("outcome %q, err %v", outcome, err)
	}
	if state, cmd, _ := StatuslineState(dir); state != StatuslineOurs || cmd != ourLine {
		t.Fatalf("state %q %q", state, cmd)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("a new file is %v, not 0600", info.Mode().Perm())
	}
}

func TestInstallStatuslineKeepsTheFileAsItWas(t *testing.T) {
	dir := t.TempDir()
	before := "{\n  \"zeta\": 1,\n  \"alpha\": {\"x\": [1, 2]},\n  \"theme\": \"dark\"\n}\n"
	path := writeFile(t, dir, before)
	_, outcome, _, err := InstallStatusline(dir, ourLine)
	if err != nil || outcome != StatuslineInstalled {
		t.Fatalf("outcome %q, err %v", outcome, err)
	}
	after := readFile(t, path)
	want := "{\n  \"zeta\": 1,\n  \"alpha\": {\"x\": [1, 2]},\n  \"theme\": \"dark\",\n  \"statusLine\": {\"type\":\"command\",\"command\":\"open-agents-bridge delegate statusline\"}\n}\n"
	if after != want {
		t.Fatalf("the file became\n%s\nnot\n%s", after, want)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o640 {
		t.Errorf("the file lost its permissions: %v", info.Mode().Perm())
	}
}

func TestInstallStatuslineIntoAnEmptyObject(t *testing.T) {
	for _, text := range []string{"{}", "{ }\n", "", "\n"} {
		dir := t.TempDir()
		path := writeFile(t, dir, text)
		if _, outcome, _, err := InstallStatusline(dir, ourLine); err != nil || outcome != StatuslineInstalled {
			t.Fatalf("%q: outcome %q, err %v", text, outcome, err)
		}
		var root map[string]json.RawMessage
		if err := json.Unmarshal([]byte(readFile(t, path)), &root); err != nil || len(root) != 1 {
			t.Fatalf("%q: became %q (%v)", text, readFile(t, path), err)
		}
	}
}

func TestInstallStatuslineLeavesOneThatRunsItAlone(t *testing.T) {
	dir := t.TempDir()
	before := `{"statusLine": {"type": "command", "command": "/opt/oa/open-agents-bridge delegate statusline"}}`
	path := writeFile(t, dir, before)
	_, outcome, existing, err := InstallStatusline(dir, ourLine)
	if err != nil || outcome != StatuslineUnchanged || !strings.Contains(existing, "/opt/oa") {
		t.Fatalf("outcome %q, existing %q, err %v", outcome, existing, err)
	}
	if readFile(t, path) != before {
		t.Fatal("the file was rewritten")
	}
}

func TestInstallStatuslineRefusesToReplaceAnotherOne(t *testing.T) {
	dir := t.TempDir()
	before := `{"statusLine": {"type": "command", "command": "~/bin/my-line.sh"}}`
	path := writeFile(t, dir, before)
	_, outcome, existing, err := InstallStatusline(dir, ourLine)
	if err != nil || outcome != StatuslineRefused || existing != "~/bin/my-line.sh" {
		t.Fatalf("outcome %q, existing %q, err %v", outcome, existing, err)
	}
	if readFile(t, path) != before {
		t.Fatal("the file was rewritten")
	}
	hint := StatuslineCombineHint(existing, ourLine)
	if !strings.Contains(hint, existing) || !strings.Contains(hint, ourLine) {
		t.Errorf("the hint does not name both commands:\n%s", hint)
	}
}

func TestInstallStatuslineNeverTouchesABrokenFile(t *testing.T) {
	dir := t.TempDir()
	before := "{\n  // a comment\n  \"theme\": \"dark\"\n}\n"
	path := writeFile(t, dir, before)
	if _, _, _, err := InstallStatusline(dir, ourLine); err == nil {
		t.Fatal("a file that is not JSON was accepted")
	}
	if readFile(t, path) != before {
		t.Fatal("the file was rewritten")
	}
}

func TestStatuslineStateWithoutAFile(t *testing.T) {
	if state, _, err := StatuslineState(t.TempDir()); err != nil || state != StatuslineAbsent {
		t.Fatalf("state %q, err %v", state, err)
	}
}
