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

// The commander decides to delegate on its own once a requirement is settled
// (decided 12-04): the trigger is not a keyword the user has to say, and
// nothing starts before the user agreed to a proposal.
func TestEntrySkillLetsTheCommanderProposeDelegation(t *testing.T) {
	content := string(EntryContent())
	end := strings.Index(content[4:], "\n---\n")
	if end < 0 {
		t.Fatal("entry skill has no frontmatter")
	}
	front := content[:end+4]
	if !strings.Contains(front, "description: 和用户谈定了一项要改代码的需求") {
		t.Errorf("description does not trigger on a settled requirement:\n%s", front)
	}
	if strings.Contains(content, "要你自己改代码时，不要用这一篇") {
		t.Error("entry skill still tells the commander to stay out unless asked")
	}
	for _, want := range []string{"## 委托提案", "回“开工”就开始", "用户同意", "你自己写", "只是只读摸底/调研：读代码、写分析，指挥者自己做，不委托", "- 标题：", "--title \"<提案里的标题>\"", "- 先复述：", "--readback"} {
		if !strings.Contains(content, want) {
			t.Errorf("entry skill lacks %q", want)
		}
	}
	// The proposal comes before init.
	if strings.Index(content, "## 委托提案") > strings.Index(content, "delegate init") {
		t.Error("init is described before the proposal")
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

// The progress skill comes and goes with the entry skill: installed with it,
// written when only it is missing, removed with it, and a file of the
// person's own at its place is left alone without failing the entry skill.
func TestProgressSkillTravelsWithTheEntrySkill(t *testing.T) {
	content := string(ProgressContent())
	if !strings.Contains(content, "name: "+ProgressDirName+"\n") || !strings.Contains(content, entryMarker) ||
		!strings.Contains(content, "open-agents-bridge delegate list") {
		t.Errorf("progress skill:\n%s", content)
	}

	dir := t.TempDir()
	if _, outcome, err := InstallEntry(dir); err != nil || outcome != EntryInstalled {
		t.Fatalf("install: %q %v", outcome, err)
	}
	if have, _ := os.ReadFile(ProgressPath(dir)); !bytes.Equal(have, ProgressContent()) {
		t.Fatal("the progress skill was not written")
	}
	if state := EntryState(dir); state != EntryStateCurrent {
		t.Errorf("state = %q", state)
	}

	// An entry skill from before the progress skill existed: outdated, and
	// installing writes only the progress skill.
	if err := os.Remove(ProgressPath(dir)); err != nil {
		t.Fatal(err)
	}
	if state := EntryState(dir); state != EntryStateOutdated {
		t.Errorf("without the progress skill: state = %q", state)
	}
	if _, outcome, err := InstallEntry(dir); err != nil || outcome != EntryUpdated {
		t.Errorf("reinstall: %q %v", outcome, err)
	}

	if _, outcome, err := RemoveEntry(dir); err != nil || outcome != "removed" {
		t.Fatalf("remove: %q %v", outcome, err)
	}
	if _, err := os.Stat(ProgressPath(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Error("the progress skill stayed after remove")
	}

	// The person's own file at the progress skill's place.
	own := []byte("---\nname: delegate-progress\n---\nmine\n")
	if err := os.MkdirAll(filepath.Dir(ProgressPath(dir)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ProgressPath(dir), own, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := InstallEntry(dir); err != nil || outcome != EntryInstalled {
		t.Errorf("install beside a foreign progress skill: %q %v", outcome, err)
	}
	if state := EntryState(dir); state != EntryStateCurrent {
		t.Errorf("beside a foreign progress skill: state = %q", state)
	}
	if _, _, err := RemoveEntry(dir); err != nil {
		t.Errorf("remove beside a foreign progress skill: %v", err)
	}
	if have, _ := os.ReadFile(ProgressPath(dir)); !bytes.Equal(have, own) {
		t.Error("the person's own progress skill was touched")
	}
}
