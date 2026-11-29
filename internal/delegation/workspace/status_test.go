package workspace

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// What a round reports as changed: every kind of change git knows about, each
// file by itself, and only paths relative to the workspace.

func TestChangedFilesListsEveryKindOfChange(t *testing.T) {
	tree, _ := newWorkspace(t)
	committed := filepath.Join(tree.Path, "README.md")
	writeFile(t, committed, "changed\n")
	writeFile(t, filepath.Join(tree.Path, "added.txt"), "new\n")
	// A directory nobody committed: its files are listed one by one, not as
	// the directory.
	writeFile(t, filepath.Join(tree.Path, "here", "one.txt"), "1\n")
	writeFile(t, filepath.Join(tree.Path, "here", "deeper", "two.txt"), "2\n")
	writeFile(t, filepath.Join(tree.Path, "with space.txt"), " \n")
	if err := os.Remove(filepath.Join(tree.Path, "package.json")); err != nil {
		t.Fatal(err)
	}
	// A staged rename lists the new and the old name.
	gitIn(t, tree.Path, "mv", "packages/web/package.json", "packages/web/pkg.json")

	files, err := ChangedFiles(tree.Path)
	if err != nil {
		t.Fatalf("ChangedFiles: %v", err)
	}
	want := []string{
		"README.md",
		"added.txt",
		"here/deeper/two.txt",
		"here/one.txt",
		"package.json",
		"packages/web/package.json",
		"packages/web/pkg.json",
		"with space.txt",
	}
	if !reflect.DeepEqual(files, want) {
		t.Errorf("ChangedFiles = %q, want %q", files, want)
	}
}

// A change git ignores is not a change: what the build leaves behind — the
// skill the bridge installs, a dependency directory — stays out of the result.
func TestChangedFilesLeavesOutWhatGitIgnores(t *testing.T) {
	tree, _ := newWorkspace(t)
	writeFile(t, filepath.Join(tree.Path, "node_modules", "dep", "index.js"), "")
	writeFile(t, filepath.Join(tree.Path, "packages", "web", "dist", "app.js"), "")
	writeFile(t, filepath.Join(tree.Path, "src.ts"), "")

	files, err := ChangedFiles(tree.Path)
	if err != nil {
		t.Fatalf("ChangedFiles: %v", err)
	}
	if !reflect.DeepEqual(files, []string{"src.ts"}) {
		t.Errorf("ChangedFiles = %q, want the one file that is not ignored", files)
	}
}

// Nothing changed: an empty list, not an error and not a null.
func TestChangedFilesWhenNothingChanged(t *testing.T) {
	tree, _ := newWorkspace(t)
	files, err := ChangedFiles(tree.Path)
	if err != nil || len(files) != 0 {
		t.Errorf("ChangedFiles = %q, %v, want no file and no error", files, err)
	}
}

// A directory that is not a git worktree is an error, so a caller does not
// report "nothing changed" about a workspace that is gone.
func TestChangedFilesOutsideAWorktree(t *testing.T) {
	if _, err := ChangedFiles(t.TempDir()); err == nil {
		t.Error("ChangedFiles in a plain directory gave no error")
	}
}

// The record of a status is read the way git writes it.
func TestChangedFromPorcelain(t *testing.T) {
	cases := []struct {
		name, out string
		want      []string
	}{
		{"nothing", "", nil},
		{"one untracked file", "?? here/one.txt\x00", []string{"here/one.txt"}},
		{"every column pair", "M  a\x00MM b\x00 A c\x00AM d\x00D  e\x00 T f\x00UD g\x00", []string{"a", "b", "c", "d", "e", "f", "g"}},
		{"a rename and a copy", "R  new\x00old\x00C  copy\x00source\x00?? x\x00", []string{"new", "old", "copy", "source", "x"}},
		{"a path with a space and a quote", "?? with space.txt\x00?? \"a\\tb.txt\"\x00", []string{"with space.txt", "\"a\\tb.txt\""}},
		{"a line that is not a record", "junk\x00\x00ab\x00", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := changedFromPorcelain(c.out); !reflect.DeepEqual(got, c.want) {
				t.Errorf("changedFromPorcelain(%q) = %q, want %q", c.out, got, c.want)
			}
		})
	}
}
