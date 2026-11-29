package delegation

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Design D24: what is known about one engine is in one place. The rest of the
// delegation subsystem is written against the engine interface and names no
// engine: no variable the Claude Code CLI reads, no path of its configuration,
// and — away from the package that puts the skill into a workspace — no
// directory layout of any engine.

// engineKnowledge lists what it finds of an engine outside the engine's own
// adapter, among the files that are built: each finding names the file, its
// line and the word. adapter is where that knowledge belongs, live holds the
// tests against the real engine, and skillWriter is the one package allowed to
// keep a default layout for the skill.
func engineKnowledge(root, adapter, live, skillWriter string) []string {
	var found []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			found = append(found, path+": "+err.Error())
			return nil
		}
		if d.IsDir() {
			if path == filepath.Join(root, adapter) || path == filepath.Join(root, live) {
				return fs.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			found = append(found, path+": "+err.Error())
			return nil
		}
		words := []string{"ANTHROPIC_", "CLAUDE_CODE_", "claude-config"}
		if filepath.Dir(path) != filepath.Join(root, skillWriter) {
			words = append(words, ".claude/")
		}
		for i, line := range strings.Split(string(body), "\n") {
			for _, word := range words {
				if strings.Contains(line, word) {
					found = append(found, fmt.Sprintf("%s:%d: %s", filepath.ToSlash(path), i+1, word))
				}
			}
		}
		return nil
	})
	sort.Strings(found)
	return found
}

func TestEngineKnowledgeStaysInTheAdapter(t *testing.T) {
	if found := engineKnowledge(".", "claudecode", "livecheck", "workspace"); len(found) != 0 {
		t.Errorf("what is known about one engine lives in claudecode/ (design D24); found elsewhere:\n%s",
			strings.Join(found, "\n"))
	}
}

// The guard sees a name of the engine in the rest of the subsystem, and is
// quiet about the adapter, about the tests, about the default layout of the
// skill in the one package that keeps it.
func TestEngineKnowledgeGuardSeesWhatItShould(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"round.go":                     "x := os.Getenv(\"CLAUDE_CODE_X\")\n",
		"claudecode/engine.go":         "\"ANTHROPIC_API_KEY\"\n\"CLAUDE_CONFIG_DIR\"\n\"claude-config\"\n",
		"livecheck/identity_test.go":   "\"ANTHROPIC_API_KEY\"\n",
		"livecheck/stub.go":            "\"ANTHROPIC_AUTH_TOKEN\"\n",
		"policy/policy_test.go":        "\"CLAUDE_CODE_\"\n\".claude/\"\n",
		"workspace/skill.go":           "const rel = \".claude/skills/\"\n",
		"workspace/install.go":         "\"ANTHROPIC_API_KEY\"\n",
		"workspace/nested/helpers.go":  "\".claude/\"\n",
		"skill/delegate-task/SKILL.md": "ANTHROPIC_ and .claude/ on every line\n",
		"entry.go":                     "// says nothing of any engine\n\"CLAUDE\"\n",
	}
	for rel, body := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		"round.go:1: CLAUDE_CODE_",
		"workspace/install.go:1: ANTHROPIC_",
		"workspace/nested/helpers.go:1: .claude/",
	}
	got := engineKnowledge(root, "claudecode", "livecheck", "workspace")
	for i := range got {
		got[i] = strings.TrimPrefix(got[i], filepath.ToSlash(root)+"/")
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("found:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
