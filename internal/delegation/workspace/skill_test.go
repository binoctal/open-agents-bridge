package workspace

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/delegation/skill"
)

// skillDir is where the tests put the skill inside a workspace: the layout
// of the engine this bridge has, which is also the default.
func skillDir(workspace string) string { return DefaultSkillDir(workspace) }

// skillFiles is the skill as it was embedded.
func skillFiles(t *testing.T) map[string]string {
	t.Helper()
	files, err := skill.Files()
	if err != nil {
		t.Fatalf("skill.Files: %v", err)
	}
	if _, ok := files["SKILL.md"]; !ok {
		t.Fatalf("the skill has no SKILL.md: %v", files)
	}
	return files
}

func fileMode(t *testing.T, path string) fs.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Mode().Perm()
}

// excludeEntry is what InstallSkill appends to the shared info/exclude for
// the skill directory rel: the comment and the rule, once.
func excludeEntry(rel string) string { return excludeComment(rel) + "\n" + "/" + rel + "/" + "\n" }

// Task 7.3 and 7.6. Spec delegation-workspace scenarios "装上委托 skill 且不显脏"
// and "主检出不受影响": the skill is in the workspace where the engine looks
// for it, git does not show it, and the source checkout is as it was.
func TestInstallSkillWritesTheSkillAndKeepsItOutOfGit(t *testing.T) {
	tree, repo := newWorkspace(t)
	sourceBefore := readCheckout(t, repo)
	ignoreBefore := trackedIgnoreRules(t, repo)
	if len(ignoreBefore) < 2 {
		t.Fatalf("the fixture should hold more than one .gitignore: %v", ignoreBefore)
	}
	logBefore := gitIn(t, repo, "log", "--all", "--format=%H %s")
	refsBefore := gitIn(t, repo, "for-each-ref")
	exclude := excludeFile(t, tree.Path)
	before := readFile(t, exclude)

	if err := InstallSkill(tree.Path, ""); err != nil {
		t.Fatalf("InstallSkill: %v", err)
	}

	// Every file of the skill is there, byte for byte.
	for name, content := range skillFiles(t) {
		path := filepath.Join(skillDir(tree.Path), filepath.FromSlash(name))
		if got := readFile(t, path); got != content {
			t.Errorf("%s was not written as embedded", path)
		}
		if got := fileMode(t, path); got != skillFileMode {
			t.Errorf("%s has mode %o, want %o", path, got, skillFileMode)
		}
	}
	text := readFile(t, filepath.Join(skillDir(tree.Path), "SKILL.md"))
	frontmatter, _, ok := strings.Cut(strings.TrimPrefix(text, "---\n"), "\n---\n")
	if !ok || !strings.HasPrefix(text, "---\nname: "+skill.DirName+"\n") || !strings.Contains(frontmatter, "description:") {
		t.Errorf("SKILL.md does not start with a frontmatter naming the skill:\n%s", firstLines(text, 5))
	}
	for _, dir := range []string{".claude", ".claude/skills", ".claude/skills/" + skill.DirName} {
		path := filepath.Join(tree.Path, filepath.FromSlash(dir))
		if got := fileMode(t, path); got != skillDirMode {
			t.Errorf("%s has mode %o, want %o", path, got, skillDirMode)
		}
	}

	// Nothing to commit in the workspace, and nothing untracked either.
	if got := gitIn(t, tree.Path, "status", "--porcelain", "--untracked-files=all"); got != "" {
		t.Errorf("the skill shows in git status of the workspace:\n%s", got)
	}
	// What keeps it out is the shared exclude file, not a .gitignore.
	why := gitLine(t, tree.Path, "check-ignore", "-v", "--", ".claude/skills/"+skill.DirName+"/SKILL.md")
	if !strings.Contains(why, "info/exclude") || !strings.Contains(why, ":"+excludeRule+"\t") {
		t.Errorf("git check-ignore says: %q, want the rule %q from info/exclude", why, excludeRule)
	}
	// No version-controlled ignore file was made or changed for it, in the
	// workspace or in the source checkout.
	for _, dir := range []string{tree.Path, repo} {
		if got := trackedIgnoreRules(t, dir); !maps.Equal(got, ignoreBefore) {
			t.Errorf("%s: a version-controlled ignore file changed.\nbefore: %v\nafter:  %v", dir, ignoreBefore, got)
		}
	}

	// Exactly one entry was appended to the shared file: the comment line and
	// the rule line, nothing of what was there rewritten.
	want := before
	if !strings.HasSuffix(want, "\n") {
		want += "\n"
	}
	want += excludeEntry(defaultSkillRel)
	if got := readFile(t, exclude); got != want {
		t.Errorf("info/exclude = %q, want %q", got, want)
	}
	// It is the source checkout's file as well: one entry for the repository.
	if got := readFile(t, excludeFile(t, repo)); got != want {
		t.Errorf("the source checkout sees another info/exclude: %q", got)
	}

	// Nothing was staged or committed anywhere.
	if got := gitIn(t, repo, "log", "--all", "--format=%H %s"); got != logBefore {
		t.Errorf("commits appeared in the repository:\n%s", got)
	}
	if got := gitIn(t, repo, "for-each-ref"); got != refsBefore {
		t.Errorf("refs changed in the repository:\n%s", got)
	}

	// 7.6: the source checkout is as it was, and the skill is not in it.
	if after := readCheckout(t, repo); after != sourceBefore {
		t.Errorf("the source checkout changed.\nbefore: %+v\nafter:  %+v", sourceBefore, after)
	}
	if _, err := os.Stat(filepath.Join(repo, ".claude")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("InstallSkill wrote something into the source checkout's .claude (err=%v)", err)
	}
}

// Running it again changes nothing: not the skill files, not the shared
// info/exclude, not any directory on the way.
func TestInstallSkillTwiceChangesNothing(t *testing.T) {
	tree, repo := newWorkspace(t)
	if err := InstallSkill(tree.Path, ""); err != nil {
		t.Fatalf("first InstallSkill: %v", err)
	}
	exclude := excludeFile(t, tree.Path)
	skillFile := filepath.Join(skillDir(tree.Path), "SKILL.md")
	// Everything the first run wrote or made: two files and four directories.
	touched := []string{
		exclude, skillFile,
		filepath.Join(tree.Path, ".claude"),
		filepath.Join(tree.Path, ".claude", "skills"),
		skillDir(tree.Path),
		filepath.Dir(exclude),
	}
	// Rewind what the first run wrote: a later rewrite would show as a new time.
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	written := map[string]string{}
	for _, path := range touched {
		if path == exclude || path == skillFile {
			written[path] = readFile(t, path)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatalf("set the time of %s: %v", path, err)
		}
	}
	statusBefore := gitIn(t, tree.Path, "status", "--porcelain")

	for i := 0; i < 2; i++ {
		if err := InstallSkill(tree.Path, ""); err != nil {
			t.Fatalf("InstallSkill again: %v", err)
		}
	}
	for _, path := range touched {
		if want := written[path]; want != "" && readFile(t, path) != want {
			t.Errorf("%s was rewritten by a repeated InstallSkill", path)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(old) {
			t.Errorf("%s was touched by a repeated InstallSkill: %s", path, info.ModTime())
		}
	}
	if got := countLines(readFile(t, exclude), excludeRule); got != 1 {
		t.Errorf("info/exclude has the rule %d times, want once:\n%s", got, readFile(t, exclude))
	}
	if got := gitIn(t, tree.Path, "status", "--porcelain"); got != statusBefore {
		t.Errorf("a repeated InstallSkill changed git status of the workspace:\n%s", got)
	}
	if got := gitLine(t, repo, "rev-list", "--count", "--all"); got != "1" {
		t.Errorf("the repository has %s commits, want the one it was made with", got)
	}
}

// A skill file that is not the embedded one is replaced, wherever it came
// from. The mode of a file that was already there is left alone.
func TestInstallSkillReplacesACopyThatDiffers(t *testing.T) {
	tree, _ := newWorkspace(t)
	stale := filepath.Join(skillDir(tree.Path), "SKILL.md")
	writeFile(t, stale, "# an older version of the skill\n")
	if err := os.Chmod(stale, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := InstallSkill(tree.Path, ""); err != nil {
		t.Fatalf("InstallSkill: %v", err)
	}
	if got := readFile(t, stale); got != skillFiles(t)["SKILL.md"] {
		t.Errorf("the outdated skill file was kept:\n%s", got)
	}
	if got := fileMode(t, stale); got != 0o600 {
		t.Errorf("a file that was already there got its mode changed to %o", got)
	}
}

// The entry goes in only when the rule is missing. A commented-out copy
// excludes nothing and does not count.
func TestInstallSkillAddsTheEntryOnlyWhenTheRuleIsMissing(t *testing.T) {
	entry := excludeEntry(defaultSkillRel)
	for _, c := range []struct{ name, before, want string }{
		{"an empty file", "", entry},
		{"a file that ends without a newline", "# my own notes", "# my own notes\n" + entry},
		{"a file that ends with a newline", "# my own notes\n", "# my own notes\n" + entry},
		{"the rule is already there", "# mine\n" + excludeRule + "\n", "# mine\n" + excludeRule + "\n"},
		{"the rule is there with trailing spaces", excludeRule + "  \n", excludeRule + "  \n"},
		{"only a commented-out copy", "# " + excludeRule + "\n", "# " + excludeRule + "\n" + entry},
	} {
		tree, _ := newWorkspace(t)
		exclude := excludeFile(t, tree.Path)
		writeFile(t, exclude, c.before)
		if err := InstallSkill(tree.Path, ""); err != nil {
			t.Errorf("%s: InstallSkill: %v", c.name, err)
			continue
		}
		if got := readFile(t, exclude); got != c.want {
			t.Errorf("%s: info/exclude = %q, want %q", c.name, got, c.want)
		}
	}
}

// A repository made from an empty template has no info/ directory at all.
func TestInstallSkillCreatesTheInfoDirectoryWhenTheRepositoryHasNone(t *testing.T) {
	isolateGit(t)
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q", "-b", "main", "--template="+t.TempDir())
	gitIn(t, repo, "config", "user.email", "test@example.com")
	gitIn(t, repo, "config", "user.name", "Test")
	writeFile(t, filepath.Join(repo, "README.md"), "x\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "init")
	tree, err := CreateWorktree(t.TempDir(), repo, "plain")
	if err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	exclude := excludeFile(t, tree.Path)
	if _, err := os.Stat(filepath.Dir(exclude)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the fixture should have no info directory (err=%v)", err)
	}

	if err := InstallSkill(tree.Path, ""); err != nil {
		t.Fatalf("InstallSkill: %v", err)
	}
	if got := readFile(t, exclude); got != excludeEntry(defaultSkillRel) {
		t.Errorf("info/exclude = %q, want %q", got, excludeEntry(defaultSkillRel))
	}
	if got := fileMode(t, filepath.Dir(exclude)); got != skillDirMode {
		t.Errorf("the info directory has mode %o, want %o", got, skillDirMode)
	}
	if got := fileMode(t, exclude); got != skillFileMode {
		t.Errorf("info/exclude has mode %o, want %o", got, skillFileMode)
	}
	if got := gitIn(t, tree.Path, "status", "--porcelain"); got != "" {
		t.Errorf("the skill shows in git status of the workspace:\n%s", got)
	}
}

func TestInstallSkillRefusesWhatItCannotWriteTo(t *testing.T) {
	isolateGit(t)
	if err := InstallSkill("", ""); err == nil {
		t.Error("InstallSkill with no workspace did not fail")
	}
	// Not inside any repository: there is no shared info/exclude to write to.
	if err := InstallSkill(t.TempDir(), ""); err == nil || !strings.Contains(err.Error(), "info/exclude") {
		t.Errorf("InstallSkill outside a repository = %v, want an error about info/exclude", err)
	}

	// Something that is not a directory sits where .claude has to go. Then
	// nothing is appended to the shared file either.
	tree, _ := newWorkspace(t)
	exclude := excludeFile(t, tree.Path)
	writeFile(t, filepath.Join(tree.Path, ".claude"), "a file in the way\n")
	before := readFile(t, exclude)
	err := InstallSkill(tree.Path, "")
	if err == nil || !strings.Contains(err.Error(), "不是目录") {
		t.Errorf("InstallSkill = %v, want an error naming what is in the way", err)
	}
	if got := readFile(t, exclude); got != before {
		t.Errorf("a failed InstallSkill changed info/exclude:\n%s", got)
	}
}

// Task 7.3: the place is the engine's to say. A skill put where another
// engine reads it is kept out of git by a rule of its own, and the default
// directory is not made; a directory outside the workspace is refused
// before anything is written.
func TestInstallSkillGoesWhereTheEngineReadsIt(t *testing.T) {
	tree, _ := newWorkspace(t)
	exclude := excludeFile(t, tree.Path)
	before := readFile(t, exclude)

	// Outside the workspace, and the workspace itself.
	for _, dir := range []string{t.TempDir(), filepath.Join(t.TempDir(), "skills", skill.DirName), tree.Path} {
		if err := InstallSkill(tree.Path, dir); err == nil || !strings.Contains(err.Error(), "不在委托工作区") {
			t.Errorf("InstallSkill(%s) = %v, want a refusal naming the workspace", dir, err)
		}
	}
	if got := readFile(t, exclude); got != before {
		t.Errorf("a refused InstallSkill changed info/exclude:\n%s", got)
	}
	if pathExists(skillDir(tree.Path)) {
		t.Errorf("a refused InstallSkill made %s", skillDir(tree.Path))
	}

	// Where the engine of another name reads it.
	const rel = ".other-engine/skills/" + skill.DirName
	dir := filepath.Join(tree.Path, filepath.FromSlash(rel))
	if err := InstallSkill(tree.Path, dir); err != nil {
		t.Fatalf("InstallSkill: %v", err)
	}
	for name, content := range skillFiles(t) {
		if got := readFile(t, filepath.Join(dir, filepath.FromSlash(name))); got != content {
			t.Errorf("%s was not written as embedded", name)
		}
	}
	if pathExists(skillDir(tree.Path)) {
		t.Errorf("the default directory was made as well: %s", skillDir(tree.Path))
	}
	why := gitLine(t, tree.Path, "check-ignore", "-v", "--", rel+"/SKILL.md")
	if !strings.Contains(why, "info/exclude") || !strings.Contains(why, ":/"+rel+"/\t") {
		t.Errorf("git check-ignore says: %q, want the rule of %s from info/exclude", why, rel)
	}
	if got := gitIn(t, tree.Path, "status", "--porcelain", "--untracked-files=all"); got != "" {
		t.Errorf("the skill shows in git status of the workspace:\n%s", got)
	}
	want := before
	if !strings.HasSuffix(want, "\n") {
		want += "\n"
	}
	if got := readFile(t, exclude); got != want+excludeEntry(rel) {
		t.Errorf("info/exclude = %q, want %q", got, want+excludeEntry(rel))
	}
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func firstLines(text string, n int) string {
	lines := strings.Split(text, "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}
