package skill

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSyncEntryInstallsOnlyForAConfiguredAccount(t *testing.T) {
	claude, bridge := t.TempDir(), t.TempDir()

	state, _, outcome, err := SyncEntry(claude, bridge, false)
	if err != nil || state != EntryStateMissing || outcome != "" {
		t.Fatalf("no config: state=%q outcome=%q err=%v, want missing and nothing written", state, outcome, err)
	}
	if _, err := os.Stat(EntryPath(claude)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no config must not write the skill: %v", err)
	}

	state, path, outcome, err := SyncEntry(claude, bridge, true)
	if err != nil || state != EntryStateCurrent || outcome != EntryInstalled || path != EntryPath(claude) {
		t.Fatalf("config saved: state=%q outcome=%q path=%q err=%v", state, outcome, path, err)
	}
	if state, _, outcome, _ = SyncEntry(claude, bridge, true); state != EntryStateCurrent || outcome != "" {
		t.Fatalf("second sync: state=%q outcome=%q, want current and nothing written", state, outcome)
	}
}

func TestSyncEntryUpdatesAnOldCopyEvenWithoutAConfig(t *testing.T) {
	claude, bridge := t.TempDir(), t.TempDir()
	writeEntry(t, claude, entryMarker+" old -->\n# old\n")
	state, _, outcome, err := SyncEntry(claude, bridge, false)
	if err != nil || state != EntryStateCurrent || outcome != EntryUpdated {
		t.Fatalf("state=%q outcome=%q err=%v, want an update", state, outcome, err)
	}
}

func TestSyncEntryLeavesAForeignFileAlone(t *testing.T) {
	claude, bridge := t.TempDir(), t.TempDir()
	writeEntry(t, claude, "# mine\n")
	state, _, outcome, err := SyncEntry(claude, bridge, true)
	if err != nil || state != EntryStateForeign || outcome != "" {
		t.Fatalf("state=%q outcome=%q err=%v", state, outcome, err)
	}
	if got, _ := os.ReadFile(EntryPath(claude)); string(got) != "# mine\n" {
		t.Fatalf("foreign file changed: %q", got)
	}
}

func TestEntryOffKeepsTheSkillAwayUntilTurnedBackOn(t *testing.T) {
	claude, bridge := t.TempDir(), t.TempDir()
	if _, _, err := InstallEntry(claude); err != nil {
		t.Fatal(err)
	}
	if err := SetEntryOff(bridge, true); err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := RemoveEntry(claude); err != nil || outcome != "removed" {
		t.Fatalf("remove: outcome=%q err=%v", outcome, err)
	}
	if _, err := os.Stat(filepath.Dir(EntryPath(claude))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the empty skill directory should go: %v", err)
	}
	state, _, outcome, err := SyncEntry(claude, bridge, true)
	if err != nil || state != EntryStateOff || outcome != "" {
		t.Fatalf("off: state=%q outcome=%q err=%v", state, outcome, err)
	}
	if err := SetEntryOff(bridge, false); err != nil {
		t.Fatal(err)
	}
	if err := SetEntryOff(bridge, false); err != nil {
		t.Fatalf("turning on twice: %v", err)
	}
	if state, _, outcome, _ = SyncEntry(claude, bridge, true); state != EntryStateCurrent || outcome != EntryInstalled {
		t.Fatalf("back on: state=%q outcome=%q", state, outcome)
	}
}

func TestRemoveEntryKeepsWhatIsNotOurs(t *testing.T) {
	claude := t.TempDir()
	if _, outcome, err := RemoveEntry(claude); err != nil || outcome != EntryAbsent {
		t.Fatalf("nothing there: outcome=%q err=%v", outcome, err)
	}
	writeEntry(t, claude, "# mine\n")
	if _, _, err := RemoveEntry(claude); !errors.Is(err, ErrEntryNotOurs) {
		t.Fatalf("foreign: err=%v, want ErrEntryNotOurs", err)
	}
	// Ours, next to a file of the person's own: only ours goes.
	if err := os.WriteFile(EntryPath(claude), EntryContent(), 0o644); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(filepath.Dir(EntryPath(claude)), "notes.md")
	if err := os.WriteFile(extra, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := RemoveEntry(claude); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(extra); err != nil {
		t.Fatalf("the person's file must stay: %v", err)
	}
}

func writeEntry(t *testing.T, claude, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(EntryPath(claude)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(EntryPath(claude), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
