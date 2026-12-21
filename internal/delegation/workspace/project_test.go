package workspace

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeRemoteKeepsOnlyThePathOnTheHost(t *testing.T) {
	cases := map[string]string{
		"git@github.com:acme/web.git":                 "acme/web",
		"https://github.com/acme/web":                 "acme/web",
		"https://user:token@github.com/acme/web.git":  "acme/web",
		"ssh://git@git.example.com:2222/acme/web.git": "acme/web",
		"https://gitlab.com/group/sub/repo.git/":      "group/sub/repo",
		"  git@github.com:acme/web.git\n":             "acme/web",
		"/srv/git/web.git":                            "",
		"../web":                                      "",
		"file:///srv/git/web.git":                     "",
		`C:\repos\web`:                                "",
		"":                                            "",
	}
	for in, want := range cases {
		if got := NormalizeRemote(in); got != want {
			t.Errorf("NormalizeRemote(%q) = %q, want %q", in, got, want)
		}
	}
	long := "https://h/" + strings.Repeat("a", 200) + "/repo"
	if got := NormalizeRemote(long); len([]rune(got)) != maxProjectLength || !strings.HasSuffix(got, "/repo") {
		t.Errorf("an overlong path must keep its end, got %q", got)
	}
}

func TestProjectNameUsesOriginThenTheDirectory(t *testing.T) {
	isolateGit(t)
	repo := newRepo(t, map[string]string{"a.txt": "a"})
	if got, want := ProjectName(repo), filepath.Base(repo); got != want {
		t.Fatalf("without origin: got %q, want %q", got, want)
	}
	gitIn(t, repo, "remote", "add", "origin", "git@github.com:acme/web.git")
	if got := ProjectName(filepath.Join(repo)); got != "acme/web" {
		t.Fatalf("with origin: got %q", got)
	}
	tree, _ := newWorkspace(t)
	if tree.Project == "" {
		t.Fatal("a new workspace must carry its project")
	}
}

func TestRepoRootTracesALinkedWorktreeToTheSourceCheckout(t *testing.T) {
	isolateGit(t)
	repo := newRepo(t, map[string]string{"a.txt": "a"})
	worktree := filepath.Join(t.TempDir(), "linked-worktree")
	gitIn(t, repo, "worktree", "add", "--detach", worktree)
	child := filepath.Join(worktree, "child")
	writeFile(t, filepath.Join(child, "x.txt"), "x")
	if got, want := RepoRoot(child), filepath.Clean(repo); got != want {
		t.Fatalf("RepoRoot of a linked worktree child = %q, want the source checkout %q", got, want)
	}
}

func TestProjectNameForWorkDir(t *testing.T) {
	isolateGit(t)

	withOrigin := newRepo(t, map[string]string{"a.txt": "a"})
	gitIn(t, withOrigin, "remote", "add", "origin", "git@github.com:acme/web.git")
	got := ProjectNameForWorkDir(withOrigin)
	if got != "acme/web" {
		t.Errorf("with origin: got %q, want acme/web", got)
	}
	for _, forbidden := range []string{"@", "://", "/tmp"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("project %q must not contain %q", got, forbidden)
		}
	}

	withoutOrigin := newRepo(t, map[string]string{"a.txt": "a"})
	if got, want := ProjectNameForWorkDir(withoutOrigin), filepath.Base(withoutOrigin); got != want {
		t.Errorf("without origin: got %q, want %q", got, want)
	}

	worktree := filepath.Join(t.TempDir(), "random-worktree-name")
	gitIn(t, withoutOrigin, "worktree", "add", "--detach", worktree)
	if got, want := ProjectNameForWorkDir(worktree), filepath.Base(withoutOrigin); got != want {
		t.Errorf("linked worktree: got %q, want source repository name %q", got, want)
	}
	writeFile(t, filepath.Join(worktree, "child", "x.txt"), "x")
	if got, want := ProjectNameForWorkDir(filepath.Join(worktree, "child")), filepath.Base(withoutOrigin); got != want {
		t.Errorf("linked worktree child: got %q, want source repository name %q", got, want)
	}

	plain := t.TempDir()
	if got, want := ProjectNameForWorkDir(plain), filepath.Base(plain); got != want {
		t.Errorf("outside git: got %q, want %q", got, want)
	}
}
