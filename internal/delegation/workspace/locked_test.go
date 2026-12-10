package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func includeAllLocked(string) bool { return true }

func includeLocked(paths ...string) func(string) bool {
	want := map[string]bool{}
	for _, path := range paths {
		want[path] = true
	}
	return func(path string) bool { return want[path] }
}

func lockedChangesByPath(t *testing.T, dir, base string, include func(string) bool) map[string]LockedCandidateChange {
	t.Helper()
	changes, err := CompareLockedCandidates(dir, base, include)
	if err != nil {
		t.Fatalf("CompareLockedCandidates: %v", err)
	}
	out := map[string]LockedCandidateChange{}
	for _, change := range changes {
		out[change.Path] = change
	}
	return out
}

func TestCompareLockedCandidatesFindsContentChange(t *testing.T) {
	isolateGit(t)
	repo := newRepo(t, map[string]string{"guard.txt": "before\n"})
	base := gitLine(t, repo, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(repo, "guard.txt"), "after\n")

	changes := lockedChangesByPath(t, repo, base, includeLocked("guard.txt"))
	change, ok := changes["guard.txt"]
	if !ok {
		t.Fatalf("guard.txt missing from %+v", changes)
	}
	if !change.Base.Present || !change.Worktree.Present || change.Base.OID == change.Worktree.OID {
		t.Fatalf("unexpected states: %+v", change)
	}
}

func TestCompareLockedCandidatesFindsDeletedFile(t *testing.T) {
	isolateGit(t)
	repo := newRepo(t, map[string]string{"guard.txt": "before\n"})
	base := gitLine(t, repo, "rev-parse", "HEAD")
	if err := os.Remove(filepath.Join(repo, "guard.txt")); err != nil {
		t.Fatal(err)
	}

	changes := lockedChangesByPath(t, repo, base, includeLocked("guard.txt"))
	change, ok := changes["guard.txt"]
	if !ok || !change.Base.Present || change.Worktree.Present {
		t.Fatalf("unexpected deletion states: %+v in %+v", change, changes)
	}
}

func TestCompareLockedCandidatesFindsSymlinkTypeChange(t *testing.T) {
	isolateGit(t)
	repo := newRepo(t, map[string]string{"guard.txt": "before\n", "target.txt": "target\n"})
	base := gitLine(t, repo, "rev-parse", "HEAD")
	path := filepath.Join(repo, "guard.txt")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target.txt", path); err != nil {
		t.Fatal(err)
	}

	changes := lockedChangesByPath(t, repo, base, includeLocked("guard.txt"))
	change, ok := changes["guard.txt"]
	if !ok || change.Base.Mode != "100644" || change.Worktree.Mode != "120000" {
		t.Fatalf("unexpected type states: %+v in %+v", change, changes)
	}
}

func TestCompareLockedCandidatesFindsAssumeUnchangedChange(t *testing.T) {
	isolateGit(t)
	repo := newRepo(t, map[string]string{"guard.txt": "before\n"})
	base := gitLine(t, repo, "rev-parse", "HEAD")
	gitIn(t, repo, "update-index", "--assume-unchanged", "guard.txt")
	writeFile(t, filepath.Join(repo, "guard.txt"), "after\n")
	if status := gitIn(t, repo, "status", "--porcelain"); strings.Contains(status, "guard.txt") {
		t.Fatalf("test setup needs an invisible assume-unchanged change, got %q", status)
	}

	changes := lockedChangesByPath(t, repo, base, includeLocked("guard.txt"))
	if _, ok := changes["guard.txt"]; !ok {
		t.Fatalf("assume-unchanged change missing from %+v", changes)
	}
}

func TestCompareLockedCandidatesFindsCommittedChange(t *testing.T) {
	isolateGit(t)
	repo := newRepo(t, map[string]string{"guard.txt": "before\n"})
	base := gitLine(t, repo, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(repo, "guard.txt"), "committed\n")
	gitIn(t, repo, "add", "guard.txt")
	gitIn(t, repo, "commit", "-q", "-m", "change guard")
	// Put the worktree content back. HEAD still differs from the base, and
	// that committed change must be evidence even with no net worktree diff.
	writeFile(t, filepath.Join(repo, "guard.txt"), "before\n")

	changes := lockedChangesByPath(t, repo, base, includeLocked("guard.txt"))
	change, ok := changes["guard.txt"]
	if !ok || change.Head.OID == change.Base.OID || change.Worktree.OID != change.Base.OID {
		t.Fatalf("unexpected committed-change states: %+v in %+v", change, changes)
	}
}

func TestCompareLockedCandidatesFindsRenameBothSides(t *testing.T) {
	isolateGit(t)
	repo := newRepo(t, map[string]string{"old-name.txt": "same\n"})
	base := gitLine(t, repo, "rev-parse", "HEAD")
	if err := os.Rename(filepath.Join(repo, "old-name.txt"), filepath.Join(repo, "new-name.txt")); err != nil {
		t.Fatal(err)
	}

	changes := lockedChangesByPath(t, repo, base, includeLocked("old-name.txt"))
	oldSide, oldOK := changes["old-name.txt"]
	newSide, newOK := changes["new-name.txt"]
	if !oldOK || !newOK || !oldSide.Base.Present || oldSide.Worktree.Present || newSide.Base.Present || !newSide.Worktree.Present {
		t.Fatalf("rename sides missing or wrong: old %+v new %+v all %+v", oldSide, newSide, changes)
	}
}

func TestCompareLockedCandidatesUsesCompleteListBeyondTruncation(t *testing.T) {
	isolateGit(t)
	files := map[string]string{}
	for i := 1; i <= 250; i++ {
		files[fmt.Sprintf("files/f%03d.txt", i)] = "before\n"
	}
	repo := newRepo(t, files)
	base := gitLine(t, repo, "rev-parse", "HEAD")
	for i := 1; i <= 250; i++ {
		writeFile(t, filepath.Join(repo, filepath.FromSlash(fmt.Sprintf("files/f%03d.txt", i))), "after\n")
	}

	changes, err := CompareLockedCandidates(repo, base, includeAllLocked)
	if err != nil {
		t.Fatalf("CompareLockedCandidates: %v", err)
	}
	if len(changes) != 250 {
		t.Fatalf("len(changes) = %d, want 250", len(changes))
	}
	if changes[229].Path != "files/f230.txt" {
		t.Fatalf("change 230 = %q, want files/f230.txt", changes[229].Path)
	}
}
