package skill

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// EntryDirName is the entry skill's directory name, and the name in its
// frontmatter. The entry skill is the one a person installs once into their
// own Claude Code skills, so that a main session in any repository knows a
// delegation can be started; the delegate-task skill stays in each
// delegation workspace.
const EntryDirName = "delegate-entry"

// entryMarker is in every entry skill this program writes: a file carrying it
// may be replaced, a file without it is the person's own and is left alone.
const entryMarker = "<!-- open-agents-bridge delegate setup: generated"

// ProgressDirName is the progress skill's directory name: a companion of the
// entry skill that shows the delegations of the current project
// (`delegate list`). It is installed, updated and removed with the entry
// skill; a file of the person's own at its place is left alone, silently.
const ProgressDirName = "delegate-progress"

//go:embed delegate-entry/SKILL.md delegate-progress/SKILL.md
var entryFS embed.FS

// EntryContent is the entry skill's SKILL.md.
func EntryContent() []byte { return embedded(EntryDirName) }

// ProgressContent is the progress skill's SKILL.md.
func ProgressContent() []byte { return embedded(ProgressDirName) }

func embedded(name string) []byte {
	data, err := entryFS.ReadFile(name + "/SKILL.md")
	if err != nil {
		// The file is embedded at build time; missing it is a broken build.
		panic(err)
	}
	return data
}

// Outcomes of InstallEntry.
const (
	EntryInstalled = "installed"
	EntryUpdated   = "updated"
	EntryUnchanged = "unchanged"
)

// ErrEntryNotOurs is returned when the entry skill's file exists but was not
// written by this program.
var ErrEntryNotOurs = errors.New("not written by open-agents-bridge")

// EntryPath is where the entry skill goes inside a Claude Code configuration
// directory.
func EntryPath(claudeDir string) string {
	return filepath.Join(claudeDir, "skills", EntryDirName, "SKILL.md")
}

// ProgressPath is where the progress skill goes inside a Claude Code
// configuration directory.
func ProgressPath(claudeDir string) string {
	return filepath.Join(claudeDir, "skills", ProgressDirName, "SKILL.md")
}

// InstallEntry writes the entry skill, and its companion the progress skill,
// into the skills of the Claude Code configuration directory claudeDir. A
// file it wrote before is brought up to date; any other file at the entry
// skill's place is left alone with ErrEntryNotOurs, and at the progress
// skill's place is left alone without one. The outcome is the entry skill's,
// or EntryUpdated when only the progress skill was written.
func InstallEntry(claudeDir string) (path, outcome string, err error) {
	path, outcome, err = installOne(EntryPath(claudeDir), EntryContent())
	if err != nil {
		return path, "", err
	}
	_, also, err := installOne(ProgressPath(claudeDir), ProgressContent())
	switch {
	case errors.Is(err, ErrEntryNotOurs):
	case err != nil:
		return path, "", err
	case outcome == EntryUnchanged && also != EntryUnchanged:
		outcome = EntryUpdated
	}
	return path, outcome, nil
}

func installOne(path string, want []byte) (_, outcome string, err error) {
	have, err := os.ReadFile(path)
	switch {
	case err == nil && bytes.Equal(have, want):
		return path, EntryUnchanged, nil
	case err == nil && !bytes.Contains(have, []byte(entryMarker)):
		return path, "", fmt.Errorf("%s: %w", path, ErrEntryNotOurs)
	case err == nil:
		outcome = EntryUpdated
	case errors.Is(err, os.ErrNotExist):
		outcome = EntryInstalled
	default:
		return path, "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return path, "", err
	}
	if err := os.WriteFile(path, want, 0o644); err != nil {
		return path, "", err
	}
	return path, outcome, nil
}

// States of the entry skill in a Claude Code configuration directory, as
// EntryState reports them.
const (
	// EntryStateCurrent: the file is the one this build would write.
	EntryStateCurrent = "current"
	// EntryStateOutdated: an earlier build wrote it; setup brings it up to date.
	EntryStateOutdated = "outdated"
	// EntryStateMissing: there is no entry skill.
	EntryStateMissing = "missing"
	// EntryStateForeign: a file of the person's own sits at that place.
	EntryStateForeign = "foreign"
)

// EntryState says what InstallEntry would find in claudeDir. A file that
// cannot be read counts as missing: setup is what to try either way. It is
// the entry skill's state, except that a current entry skill whose progress
// skill is missing or outdated counts as outdated, so that it gets written.
func EntryState(claudeDir string) string {
	state := stateOf(EntryPath(claudeDir), EntryContent())
	if state != EntryStateCurrent {
		return state
	}
	switch stateOf(ProgressPath(claudeDir), ProgressContent()) {
	case EntryStateMissing, EntryStateOutdated:
		return EntryStateOutdated
	}
	return state
}

func stateOf(path string, want []byte) string {
	have, err := os.ReadFile(path)
	switch {
	case err != nil:
		return EntryStateMissing
	case bytes.Equal(have, want):
		return EntryStateCurrent
	case bytes.Contains(have, []byte(entryMarker)):
		return EntryStateOutdated
	default:
		return EntryStateForeign
	}
}

// ClaudeConfigDir is the Claude Code configuration directory of this
// process's user: CLAUDE_CONFIG_DIR when set, ~/.claude otherwise.
func ClaudeConfigDir() (string, error) {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude"), nil
}
