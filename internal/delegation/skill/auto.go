package skill

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// The bridge keeps the entry skill in place on its own (decided 12-04): a
// person who saved a delegation config gets it installed, and a copy an
// earlier build wrote is brought up to date — so `delegate setup` is never a
// step anyone has to remember. A person without a config gets nothing, so
// Claude Code of someone who never delegates is left exactly as it was.

// EntryStateOff: there is no entry skill and the person turned the automatic
// install off (`delegate setup --off`).
const EntryStateOff = "off"

// entryOffName is the file in the bridge's config directory that turns the
// automatic install off.
const entryOffName = "delegate-entry.off"

// Outcome of RemoveEntry when there was nothing of this program's to remove.
const EntryAbsent = "absent"

// EntryOff says whether the automatic install is turned off on this machine.
func EntryOff(bridgeDir string) bool {
	_, err := os.Stat(filepath.Join(bridgeDir, entryOffName))
	return err == nil
}

// SetEntryOff turns the automatic install off or back on.
func SetEntryOff(bridgeDir string, off bool) error {
	path := filepath.Join(bridgeDir, entryOffName)
	if !off {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(bridgeDir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte("Written by `open-agents-bridge delegate setup --off`: the bridge does not install the delegate-entry skill on its own. `delegate setup` turns it back on.\n"), 0o600)
}

// RemoveEntry takes away the entry skill this program wrote into claudeDir,
// and its directory when nothing else is left in it. A file of the person's
// own is left alone with ErrEntryNotOurs.
func RemoveEntry(claudeDir string) (path, outcome string, err error) {
	path, outcome, err = removeOne(EntryPath(claudeDir))
	if err != nil {
		return path, "", err
	}
	// The progress skill goes with it; a file of the person's own stays.
	if _, _, perr := removeOne(ProgressPath(claudeDir)); perr != nil && !errors.Is(perr, ErrEntryNotOurs) {
		return path, "", perr
	}
	return path, outcome, nil
}

func removeOne(path string) (_, outcome string, err error) {
	have, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return path, EntryAbsent, nil
	case err != nil:
		return path, "", err
	case !bytes.Contains(have, []byte(entryMarker)):
		return path, "", fmt.Errorf("%s: %w", path, ErrEntryNotOurs)
	}
	if err := os.Remove(path); err != nil {
		return path, "", err
	}
	// Only an empty directory goes; anything the person put there stays.
	_ = os.Remove(filepath.Dir(path))
	return path, "removed", nil
}

// SyncEntry brings the entry skill in claudeDir in line with the rule above
// and says the state it leaves. configured is whether the account has a saved
// delegation config. outcome is EntryInstalled or EntryUpdated when a file was
// written, "" otherwise; on an error the state is the one found.
func SyncEntry(claudeDir, bridgeDir string, configured bool) (state, path, outcome string, err error) {
	path = EntryPath(claudeDir)
	state = EntryState(claudeDir)
	switch {
	case state == EntryStateMissing && EntryOff(bridgeDir):
		return EntryStateOff, path, "", nil
	case state == EntryStateOutdated, state == EntryStateMissing && configured:
		if _, outcome, err = InstallEntry(claudeDir); err != nil {
			return state, path, "", err
		}
		return EntryStateCurrent, path, outcome, nil
	}
	return state, path, "", nil
}
