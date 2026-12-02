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
