package workspace

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/delegation/skill"
)

// defaultSkillRel is where a skill goes inside a workspace when no engine
// says otherwise, as the engine names it: the layout Claude Code reads.
const defaultSkillRel = ".claude/skills/" + skill.DirName

// excludeComment is the comment line that precedes the exclude rule of the
// skill directory rel inside a workspace. It names what put the rule there,
// so nobody has to guess.
func excludeComment(rel string) string {
	return "# open-agents-bridge delegate: delegation workspaces carry the " + skill.DirName + " skill in " + rel +
		"/; it is generated, so it is kept out of git. Local to this clone; info/exclude is not version-controlled."
}

// skillFileMode and skillDirMode are what InstallSkill creates: the skill is
// read by the engine and by git, it is not a secret.
const (
	skillFileMode fs.FileMode = 0o644
	skillDirMode  fs.FileMode = 0o755
)

// DefaultSkillDir is where a skill goes inside a workspace when no engine
// says otherwise: the layout Claude Code reads.
func DefaultSkillDir(workspace string) string {
	return filepath.Join(workspace, filepath.FromSlash(defaultSkillRel))
}

// InstallSkill writes the delegate-task skill into dir and adds one commented
// entry to the repository's shared info/exclude that keeps it out of git
// status. dir is where the engine of the main session — the one the skill is
// for — reads skills inside the workspace: the engine's SkillDir. Empty is
// DefaultSkillDir; a directory outside the workspace is refused.
//
// Running it again changes nothing: a file that already holds its content is
// left alone, and the entry is added only when its rule is missing.
func InstallSkill(workspace, dir string) error {
	if workspace == "" {
		return errors.New("没有委托工作区，skill 没处装")
	}
	if dir == "" {
		dir = DefaultSkillDir(workspace)
	}
	rel, err := skillRel(workspace, dir)
	if err != nil {
		return err
	}
	files, err := skill.Files()
	if err != nil {
		return err
	}
	// A fixed order keeps the error of a half-installed skill reproducible.
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := writeSkillFile(filepath.Join(dir, filepath.FromSlash(name)), files[name]); err != nil {
			return fmt.Errorf("装不上 %s skill：%w", skill.DirName, err)
		}
	}
	return excludeSkillDir(workspace, rel)
}

// skillRel is the skill directory as a path inside the workspace. A skill
// outside it could not be kept out of git status, and would not be found by
// a main session started in the workspace.
func skillRel(workspace, dir string) (string, error) {
	root, err := filepath.Abs(workspace)
	if err != nil {
		return "", fmt.Errorf("定不了委托工作区「%s」的位置：%w", workspace, err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("定不了 skill 目录「%s」的位置：%w", dir, err)
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("skill 目录「%s」不在委托工作区「%s」里面", dir, workspace)
	}
	return filepath.ToSlash(rel), nil
}

// writeSkillFile makes path hold content, creating the directories on the
// way. A file that already holds the content is not touched. Whatever this
// function creates gets its mode exactly, whatever the umask.
func writeSkillFile(path, content string) error {
	if err := mkdirExact(filepath.Dir(path)); err != nil {
		return err
	}
	_, statErr := os.Stat(path)
	switch {
	case statErr == nil:
		if old, err := os.ReadFile(path); err == nil && string(old) == content {
			return nil
		}
	case errors.Is(statErr, fs.ErrNotExist):
		// Created below.
	default:
		return statErr
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, skillFileMode)
	if err != nil {
		return err
	}
	if errors.Is(statErr, fs.ErrNotExist) {
		_ = f.Chmod(skillFileMode)
	}
	_, writeErr := f.WriteString(content)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

// mkdirExact creates dir and whichever of its parents are missing, each
// exactly 0755. Directories that exist are left as they are.
func mkdirExact(dir string) error {
	var missing []string
	for path := dir; ; path = filepath.Dir(path) {
		info, err := os.Stat(path)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("「%s」不是目录", path)
			}
			break
		}
		// A path below a file fails with another error than "not found". It is
		// walked up like a missing one: the file itself is met a step later
		// and named. Any other reason comes back from Mkdir.
		missing = append(missing, path)
		if parent := filepath.Dir(path); parent == path {
			break
		}
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], skillDirMode); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := os.Chmod(missing[i], skillDirMode); err != nil {
			return err
		}
	}
	return nil
}

// excludeSkillDir adds the entry for rel, a directory inside the workspace,
// to the repository's shared info/exclude. The file is only appended to, in
// one write, and only when the rule is not there yet: nothing that is
// already in it is rewritten.
func excludeSkillDir(workspace, rel string) error {
	return appendExclude(workspace, "/"+rel+"/", excludeComment(rel))
}

// ExcludeFile keeps rel, a file inside the workspace that the bridge copied
// in, out of git: a rule in the repository's shared info/exclude, added the
// same way as the skill directory's.
func ExcludeFile(workspace, rel string) error {
	return appendExclude(workspace, "/"+filepath.ToSlash(rel),
		"# open-agents-bridge delegate: "+rel+" is copied into delegation workspaces from the source repository; it is kept out of git. Local to this clone.")
}

func appendExclude(workspace, rule, comment string) error {
	common, err := gitOutput(workspace, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return fmt.Errorf("找不到「%s」共用的 info/exclude：%w", workspace, err)
	}
	exclude := filepath.Join(common, "info", "exclude")
	if err := mkdirExact(filepath.Dir(exclude)); err != nil {
		return fmt.Errorf("建不了「%s」所在的目录：%w", exclude, err)
	}

	// O_APPEND makes the one write below land whole, even when another init
	// adds the same entry at the same moment (the worst case is a harmless
	// second copy of the rule).
	f, err := os.OpenFile(exclude, os.O_RDWR|os.O_CREATE|os.O_APPEND, skillFileMode)
	if err != nil {
		return fmt.Errorf("打不开「%s」：%w", exclude, err)
	}
	defer f.Close()
	old, err := io.ReadAll(f)
	if err != nil {
		return fmt.Errorf("读不了「%s」：%w", exclude, err)
	}
	if hasRule(old, rule) {
		return nil
	}
	entry := comment + "\n" + rule + "\n"
	if len(old) > 0 && old[len(old)-1] != '\n' {
		entry = "\n" + entry
	}
	if _, err := f.WriteString(entry); err != nil {
		return fmt.Errorf("写不了「%s」：%w", exclude, err)
	}
	return nil
}

// hasRule reports whether the file already has the rule as a line of its
// own. A commented-out copy does not count: it excludes nothing.
func hasRule(content []byte, rule string) bool {
	for _, line := range strings.Split(string(content), "\n") {
		if strings.TrimRight(line, " \t\r") == rule {
			return true
		}
	}
	return false
}

// ExcludeEntrySkill keeps the delegate-entry skill that `delegate setup
// --repo` put into the repository, and its companion delegate-progress, out
// of git: a rule each in its shared info/exclude, added the same way as the
// delegate-task skill's.
func ExcludeEntrySkill(repo string) error {
	for _, name := range []string{skill.EntryDirName, skill.ProgressDirName} {
		rel := ".claude/skills/" + name
		if err := appendExclude(repo, "/"+rel+"/",
			"# open-agents-bridge delegate setup --repo: the "+name+" skill in "+rel+
				"/ is generated, so it is kept out of git. Local to this clone; info/exclude is not version-controlled."); err != nil {
			return err
		}
	}
	return nil
}
