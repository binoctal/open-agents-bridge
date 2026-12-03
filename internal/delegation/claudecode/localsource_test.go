package claudecode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation/engine"
)

func writeJSON(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readDoc(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return doc
}

func TestGlobalSnapshotKeepsOnlyPlatformCredentialAndModel(t *testing.T) {
	dir := t.TempDir()
	e := New(WithGlobalConfigDir(dir))
	if snap, err := e.GlobalSnapshot(); snap != nil || err != nil {
		t.Fatalf("no file: %s %v", snap, err)
	}
	writeJSON(t, filepath.Join(dir, "settings.json"), `{
		"env": {"ANTHROPIC_BASE_URL": "https://glm.example.invalid", "ANTHROPIC_AUTH_TOKEN": "tok-123456"},
		"model": "glm-5.3", "apiKeyHelper": "",
		"permissions": {"allow": ["Bash(*)"]}, "hooks": {"PreToolUse": [{}]}, "theme": "dark"}`)
	snap, err := e.GlobalSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	_ = json.Unmarshal(snap, &doc)
	if len(doc) != 2 || doc["env"] == nil || doc["model"] != "glm-5.3" {
		t.Fatalf("snapshot = %s, want env and model alone", snap)
	}
	writeJSON(t, filepath.Join(dir, "settings.json"), `{not json`)
	if _, err := e.GlobalSnapshot(); err == nil {
		t.Fatal("a torn global file must be an error")
	}
}

func TestLocalSourceProblem(t *testing.T) {
	e := New(WithGlobalConfigDir(t.TempDir()))
	ws := t.TempDir()
	if p := e.LocalSourceProblem(engine.SourceProject, ws, nil); !strings.Contains(p, "全局配置") {
		t.Fatalf("project without settings: %q, want a pointer to the global source", p)
	}
	// A non-string env value does not break the reading of the rest.
	writeJSON(t, filepath.Join(ws, ".claude", "settings.local.json"), `{"env": {"X": 1, "ANTHROPIC_API_KEY": "k"}}`)
	if p := e.LocalSourceProblem(engine.SourceProject, ws, nil); p != "" {
		t.Fatalf("project with a key in its local settings: %q", p)
	}
	if p := e.LocalSourceProblem(engine.SourceGlobal, ws, nil); !strings.Contains(p, "身份档案") {
		t.Fatalf("global without a snapshot: %q", p)
	}
	if p := e.LocalSourceProblem(engine.SourceGlobal, ws, []byte(`{"apiKeyHelper":"/bin/key"}`)); p != "" {
		t.Fatalf("global with a key helper: %q", p)
	}
}

func TestPrepareLocalConfig(t *testing.T) {
	e := New()
	cfg := t.TempDir()
	snap := []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://glm.example.invalid","ANTHROPIC_MODEL":"old"},"model":"old"}`)
	if err := e.PrepareLocalConfig(engine.SourceGlobal, cfg, snap, "glm-5.4"); err != nil {
		t.Fatal(err)
	}
	doc := readDoc(t, filepath.Join(cfg, "settings.json"))
	env := doc["env"].(map[string]any)
	if env["ANTHROPIC_BASE_URL"] != "https://glm.example.invalid" || env["ANTHROPIC_MODEL"] != "glm-5.4" || doc["model"] != "glm-5.4" {
		t.Fatalf("global + model: %v", doc)
	}
	// The project source writes nothing but the pins; with no model, nothing.
	if err := e.PrepareLocalConfig(engine.SourceProject, cfg, snap, ""); err != nil {
		t.Fatal(err)
	}
	if doc := readDoc(t, filepath.Join(cfg, "settings.json")); len(doc) != 0 {
		t.Fatalf("project, follow config: %v, want an empty document", doc)
	}
}

func TestCopyLocalSettingsDropsWhatDecidesAPermission(t *testing.T) {
	e := New()
	src, ws := t.TempDir(), t.TempDir()
	if status, _, err := e.CopyLocalSettings(src, ws, false); status != "none" || err != nil {
		t.Fatalf("nothing to copy: %s %v", status, err)
	}
	writeJSON(t, filepath.Join(src, ".claude", "settings.local.json"),
		`{"env":{"ANTHROPIC_API_KEY":"k"},"permissions":{"allow":["Bash(*)"]},"hooks":{"PreToolUse":[{}]}}`)
	status, rel, err := e.CopyLocalSettings(src, ws, false)
	if status != "copied" || err != nil || rel != ".claude/settings.local.json" {
		t.Fatalf("copy: %s %s %v", status, rel, err)
	}
	dst := filepath.Join(ws, rel)
	doc := readDoc(t, dst)
	if doc["permissions"] != nil || doc["hooks"] != nil || doc["env"] == nil {
		t.Fatalf("copied = %v", doc)
	}
	if problem := e.SessionSettingsProblem(ws, t.TempDir()); problem != "" {
		t.Fatalf("the copy must pass the settings guard: %q", problem)
	}
	// The source is never changed.
	if src := readDoc(t, filepath.Join(src, rel)); src["permissions"] == nil {
		t.Fatal("the source file was changed")
	}
	// A copy already there is kept, and replaced on refresh.
	writeJSON(t, filepath.Join(src, rel), `{"env":{"ANTHROPIC_API_KEY":"k2"}}`)
	if status, _, _ := e.CopyLocalSettings(src, ws, false); status != "kept" {
		t.Fatalf("second copy: %s, want kept", status)
	}
	if status, _, _ := e.CopyLocalSettings(src, ws, true); status != "copied" {
		t.Fatalf("refresh: %s", status)
	}
	if env := readDoc(t, dst)["env"].(map[string]any); env["ANTHROPIC_API_KEY"] != "k2" {
		t.Fatalf("refresh did not replace the copy: %v", env)
	}
}

func TestLaunchEnvOfALocalSourceLeavesTheProviderToTheSettings(t *testing.T) {
	got := New().LaunchEnv(engine.LaunchInput{
		Model: "glm-5.4", ConfigDir: "/records/claude-config/implementer", Source: engine.SourceGlobal,
	})
	if _, ok := got["CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST"]; ok {
		t.Error("a local source must not switch the provider to the launch env")
	}
	if got["ANTHROPIC_MODEL"] != "glm-5.4" || got["CLAUDE_CONFIG_DIR"] != "/records/claude-config/implementer" {
		t.Errorf("env = %v, want the model pin and the private dir", got)
	}
}

func TestSessionSettingsCarriesTheModelInEnvAndKey(t *testing.T) {
	e := New()
	if got := e.SessionSettings(""); got != nil {
		t.Fatalf("no model, no overlay; got %v", got)
	}
	got := e.SessionSettings("glm-5.3")
	if got["model"] != "glm-5.3" {
		t.Fatalf("model key missing: %v", got)
	}
	env, _ := got["env"].(map[string]any)
	for _, k := range modelPins {
		if env[k] != "glm-5.3" {
			t.Errorf("%s not pinned in overlay: %v", k, env)
		}
	}
	for k := range env {
		for _, c := range credentials {
			if k == c {
				t.Errorf("overlay must never carry a credential, has %s", k)
			}
		}
	}
}
