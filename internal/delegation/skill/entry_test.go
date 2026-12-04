package skill

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEntrySkillNamesItselfAndPointsAtTheWorkspaceSkill(t *testing.T) {
	content := string(EntryContent())
	if !strings.Contains(content, "name: "+EntryDirName+"\n") {
		t.Error("entry skill frontmatter does not name delegate-entry")
	}
	if !strings.Contains(content, entryMarker) {
		t.Error("entry skill lacks the generated marker")
	}
	if !strings.Contains(content, ".claude/skills/"+DirName+"/SKILL.md") {
		t.Error("entry skill does not point at the workspace skill")
	}
}

func TestInstallEntryWritesUpdatesAndLeavesOthersAlone(t *testing.T) {
	dir := t.TempDir()
	path, outcome, err := InstallEntry(dir)
	if err != nil || outcome != EntryInstalled || path != filepath.Join(dir, "skills", "delegate-entry", "SKILL.md") {
		t.Fatalf("first install: %q %q %v", path, outcome, err)
	}
	if _, outcome, err = InstallEntry(dir); err != nil || outcome != EntryUnchanged {
		t.Fatalf("second install: %q %v", outcome, err)
	}

	// An older text of ours is brought up to date.
	if err := os.WriteFile(path, []byte(entryMarker+" old -->\nold"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, outcome, err = InstallEntry(dir); err != nil || outcome != EntryUpdated {
		t.Fatalf("update: %q %v", outcome, err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, EntryContent()) {
		t.Error("update did not write the current text")
	}

	// A file of the person's own is kept.
	mine := []byte("my own skill")
	if err := os.WriteFile(path, mine, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err = InstallEntry(dir); !errors.Is(err, ErrEntryNotOurs) {
		t.Fatalf("someone else's file: %v", err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, mine) {
		t.Error("someone else's file was changed")
	}
}

func TestEntryStateTellsTheFourCases(t *testing.T) {
	dir := t.TempDir()
	if got := EntryState(dir); got != EntryStateMissing {
		t.Errorf("empty dir: %q", got)
	}
	path, _, err := InstallEntry(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := EntryState(dir); got != EntryStateCurrent {
		t.Errorf("installed: %q", got)
	}
	if err := os.WriteFile(path, []byte(entryMarker+" old -->\nold"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := EntryState(dir); got != EntryStateOutdated {
		t.Errorf("old text: %q", got)
	}
	if err := os.WriteFile(path, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := EntryState(dir); got != EntryStateForeign {
		t.Errorf("own file: %q", got)
	}
}

func TestClaudeConfigDirPrefersTheVariable(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "/x/claude")
	if got, _ := ClaudeConfigDir(); got != "/x/claude" {
		t.Errorf("got %q", got)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("HOME", "/h")
	if got, _ := ClaudeConfigDir(); got != filepath.Join("/h", ".claude") {
		t.Errorf("got %q", got)
	}
}
