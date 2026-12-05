package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newProjectFixture makes, below one directory: app (the main repository)
// with a submodule lib at app/lib, and shared, a sibling repository.
func newProjectFixture(t *testing.T) (base, app, lib, shared string) {
	t.Helper()
	isolateGit(t)
	base = t.TempDir()
	mk := func(name string, files map[string]string) string {
		dir := filepath.Join(base, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		gitIn(t, dir, "init", "-q", "-b", "main")
		gitIn(t, dir, "config", "user.email", "test@example.com")
		gitIn(t, dir, "config", "user.name", "Test")
		for n, c := range files {
			writeFile(t, filepath.Join(dir, n), c)
		}
		gitIn(t, dir, "add", "-A")
		gitIn(t, dir, "commit", "-q", "-m", "init")
		return dir
	}
	libOrigin := mk("lib-origin", map[string]string{"lib.go": "package lib\n"})
	app = mk("app", map[string]string{"main.go": "package main\n"})
	gitIn(t, app, "-c", "protocol.file.allow=always", "submodule", "add", "-q", libOrigin, "lib")
	gitIn(t, app, "commit", "-q", "-m", "add lib")
	lib = filepath.Join(app, "lib")
	gitIn(t, lib, "config", "user.email", "test@example.com")
	gitIn(t, lib, "config", "user.name", "Test")
	shared = mk("shared", map[string]string{"shared.go": "package shared\n"})
	return base, app, lib, shared
}

func TestCreateProjectLaysOutSubmodulesAndSiblingsLikeTheSource(t *testing.T) {
	_, app, lib, shared := newProjectFixture(t)
	p, err := CreateProject(ProjectSpec{ConfigDir: t.TempDir(), Repo: app, ID: "dl-a1b2c3", Name: "x", Siblings: []string{shared, "/nowhere/at/all"}})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if filepath.Base(p.Main.Path) != "app" || filepath.Dir(p.Main.Path) != p.Root {
		t.Fatalf("main worktree at %s, root %s", p.Main.Path, p.Root)
	}
	if got := readFile(t, filepath.Join(p.Main.Path, "lib", "lib.go")); got != "package lib\n" {
		t.Fatalf("submodule content: %q", got)
	}
	if got := readFile(t, filepath.Join(p.Main.Path, "..", "shared", "shared.go")); got != "package shared\n" {
		t.Fatalf("sibling content: %q", got)
	}
	if len(p.Repos) != 2 || p.Repos[0].Kind != KindSubmodule || p.Repos[0].Rel != "lib" || p.Repos[1].Kind != KindSibling || p.Repos[1].Rel != "../shared" {
		t.Fatalf("repos: %+v", p.Repos)
	}
	for _, r := range p.All() {
		if gitLine(t, r.Path, "rev-parse", "--abbrev-ref", "HEAD") != p.Main.Branch {
			t.Fatalf("%s not on %s", r.Path, p.Main.Branch)
		}
	}
	if !gitListsWorktree(t, lib, p.Repos[0].Path) {
		t.Fatalf("submodule worktree is not one of the source submodule's")
	}
	if len(p.Skipped) != 1 || !strings.Contains(p.Skipped[0], "/nowhere/at/all") {
		t.Fatalf("skipped: %v", p.Skipped)
	}
	// The source checkouts are untouched.
	if out := gitLine(t, app, "status", "--porcelain"); out != "" {
		t.Fatalf("source changed: %q", out)
	}
}

func TestCreateProjectWithoutSiblingsKeepsTheSingleRepositoryLayout(t *testing.T) {
	_, app, _, _ := newProjectFixture(t)
	p, err := CreateProject(ProjectSpec{ConfigDir: t.TempDir(), Repo: app, ID: "dl-b2c3d4", Name: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Root != p.Main.Path || filepath.Base(p.Main.Path) != "b2c3d4" {
		t.Fatalf("root %s main %s", p.Root, p.Main.Path)
	}
	if len(p.Repos) != 1 || p.Repos[0].Rel != "lib" {
		t.Fatalf("repos: %+v", p.Repos)
	}
}

func TestOnlyKeepsTheNamedRepositoriesAndRefusesUnknownNames(t *testing.T) {
	_, app, _, shared := newProjectFixture(t)
	p, err := CreateProject(ProjectSpec{ConfigDir: t.TempDir(), Repo: app, ID: "dl-c3d4e5", Name: "x", Siblings: []string{shared}, Only: []string{"shared"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Repos) != 1 || p.Repos[0].Kind != KindSibling {
		t.Fatalf("repos: %+v", p.Repos)
	}
	if _, err := CreateProject(ProjectSpec{ConfigDir: t.TempDir(), Repo: app, ID: "dl-d4e5f6", Name: "y", Only: []string{"lib,nope"}}); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("unknown --only name: %v", err)
	}
}

// The short workspace directory (2026-12-05): a new delegation's worktrees go
// in wt/<the first eight of the repo key>/<the id without dl->, so the path
// below the workspace stays short — dl-ey3kkv ran past a file system's name
// limit with the old worktrees/<key>/delegate-<name>-<timestamp> layout. The
// branch keeps its old name, and a directory that is taken gets a suffix.
func TestCreateProjectUsesAShortDirectoryNamedAfterTheDelegation(t *testing.T) {
	_, app, _, _ := newProjectFixture(t)
	configDir := t.TempDir()
	freezeTime(t, time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	p, err := CreateProject(ProjectSpec{ConfigDir: configDir, Repo: app, ID: "dl-9z8y7x", Name: "gate-hook"})
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(configDir, p.Root)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("wt", repoKey(app)[:8], "9z8y7x"); rel != want {
		t.Fatalf("the workspace directory is %s, want %s", rel, want)
	}
	if len(rel) > 32 {
		t.Fatalf("the workspace directory %s is longer than 32 bytes", rel)
	}
	// The branch is named the way it always was.
	if p.Main.Branch != "delegate/gate-hook-20261205-120000" {
		t.Fatalf("the branch is %s", p.Main.Branch)
	}

	// A delegation of the same id whose directory is already there — an init
	// that died before its record was written — gets a different directory.
	second, err := CreateProject(ProjectSpec{ConfigDir: configDir, Repo: app, ID: "dl-9z8y7x", Name: "other"})
	if err != nil {
		t.Fatal(err)
	}
	if second.Root == p.Root || !strings.HasPrefix(filepath.Base(second.Root), "9z8y7x-") {
		t.Fatalf("the colliding workspace is %s, want a suffix on %s", second.Root, p.Root)
	}
}

func TestChangedFilesAndFingerprintSeeEveryRepository(t *testing.T) {
	_, app, _, shared := newProjectFixture(t)
	p, err := CreateProject(ProjectSpec{ConfigDir: t.TempDir(), Repo: app, ID: "dl-e5f6a7", Name: "x", Siblings: []string{shared}})
	if err != nil {
		t.Fatal(err)
	}
	before, err := ProjectFingerprint(p.Main.Path, p.Repos)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(p.Main.Path, "lib", "new.go"), "package lib\n")
	writeFile(t, filepath.Join(p.Main.Path, "..", "shared", "shared.go"), "package shared // changed\n")
	after, _ := ProjectFingerprint(p.Main.Path, p.Repos)
	if before == after {
		t.Fatal("fingerprint did not change")
	}
	files, err := ProjectChangedFiles(p.Main.Path, p.Repos)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(files, ",") != "../shared/shared.go,lib/new.go" {
		t.Fatalf("files: %v", files)
	}
}

func TestCommitReposCommitsSubmodulesFirstAndMovesThePointer(t *testing.T) {
	_, app, lib, shared := newProjectFixture(t)
	p, err := CreateProject(ProjectSpec{ConfigDir: t.TempDir(), Repo: app, ID: "dl-f6a7b8", Name: "x", Siblings: []string{shared}})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range p.All() {
		gitIn(t, r.Path, "config", "user.email", "test@example.com")
		gitIn(t, r.Path, "config", "user.name", "Test")
	}
	writeFile(t, filepath.Join(p.Main.Path, "lib", "lib.go"), "package lib // v2\n")
	writeFile(t, filepath.Join(p.Main.Path, "main.go"), "package main // v2\n")

	order := append(append([]RepoTree{}, p.Repos...), p.All()[0])
	done, err := CommitRepos(context.Background(), order, "do it")
	if err != nil {
		t.Fatalf("CommitRepos: %v", err)
	}
	if len(done) != 3 || !done[0].Changed || done[1].Changed || !done[2].Changed {
		t.Fatalf("committed: %+v", done)
	}
	// The submodule's commit is on the branch in the source submodule
	// repository, and the main commit records it.
	if got := gitLine(t, lib, "rev-parse", p.Main.Branch); got != done[0].Commit {
		t.Fatalf("submodule branch %s, commit %s", got, done[0].Commit)
	}
	pointer := strings.Fields(gitLine(t, app, "ls-tree", p.Main.Branch, "lib"))[2]
	if pointer != done[0].Commit {
		t.Fatalf("pointer %s, want %s", pointer, done[0].Commit)
	}
	if out := gitLine(t, p.Main.Path, "status", "--porcelain"); out != "" {
		t.Fatalf("main worktree not clean: %q", out)
	}
}
