package workspace

import (
	"context"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

// maxProjectLength is the cap of a project name; the stats API enforces the same.
const maxProjectLength = 128

// ProjectName names the project a repository belongs to, for the stats
// channel (ADR 0003): its origin remote reduced to the path on the host
// ("owner/repo"), or — without a usable origin — the repository directory's
// name. It never holds a host, a credential or a local path.
func ProjectName(repo string) string {
	if repo == "" {
		return ""
	}
	if remote, err := gitOutput(repo, "remote", "get-url", "origin"); err == nil {
		if name := NormalizeRemote(remote); name != "" {
			return name
		}
	}
	root := repo
	if top, err := gitOutput(repo, "rev-parse", "--show-toplevel"); err == nil && top != "" {
		root = top
	}
	return capProject(filepath.Base(filepath.Clean(root)))
}

// ProjectNameForWorkDir names the project a session working directory belongs
// to. Unlike ProjectName — whose input is already a repository — a linked
// worktree without an origin is traced back to the source checkout through
// the shared git directory, so the random worktree directory name never
// becomes the project name.
func ProjectNameForWorkDir(dir string) string {
	if dir == "" {
		return ""
	}
	if remote, err := projectGitOutput(dir, "remote", "get-url", "origin"); err == nil {
		if name := NormalizeRemote(remote); name != "" {
			return name
		}
	}
	root, err := projectGitOutput(dir, "rev-parse", "--show-toplevel")
	if err != nil || root == "" {
		return capProject(filepath.Base(filepath.Clean(dir)))
	}
	if common, err := projectGitOutput(dir, "rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil && common != "" {
		common = filepath.Clean(common)
		if filepath.Base(common) == ".git" {
			root = filepath.Dir(common)
		}
	}
	return capProject(filepath.Base(filepath.Clean(root)))
}

// RepoRoot is the root of the repository dir belongs to; "" when dir is in
// no repository. A linked worktree is traced back to the source checkout
// through the shared git directory, so a file kept at the source repository's
// root is found from a worktree of it too.
func RepoRoot(dir string) string {
	if dir == "" {
		return ""
	}
	root, err := projectGitOutput(dir, "rev-parse", "--show-toplevel")
	if err != nil || root == "" {
		return ""
	}
	if common, err := projectGitOutput(dir, "rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil && common != "" {
		common = filepath.Clean(common)
		if filepath.Base(common) == ".git" {
			root = filepath.Dir(common)
		}
	}
	return filepath.Clean(root)
}

// projectGitOutput is a git lookup bounded to three seconds: session
// reporting runs off the request path, but an unbounded git child could still
// pin a reporting goroutine forever.
func projectGitOutput(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return gitOutputCtx(ctx, dir, args...)
}

// NormalizeRemote reduces a git remote to the path on its host, without
// ".git": "git@github.com:acme/web.git", "https://user:token@github.com/acme/web"
// and "ssh://git@host:22/acme/web.git" all give "acme/web". A local path or
// file:// remote gives "" (its path is not a name worth sending).
func NormalizeRemote(remote string) string {
	r := strings.TrimSpace(remote)
	if r == "" {
		return ""
	}
	var path string
	switch {
	case strings.Contains(r, "://"):
		u, err := url.Parse(r)
		if err != nil || u.Scheme == "file" || u.Host == "" {
			return ""
		}
		path = u.Path
	case !strings.HasPrefix(r, "/") && !strings.HasPrefix(r, ".") && strings.Contains(r, ":"):
		// scp-like: [user@]host:path; "C:\\repo" is a Windows path, not a host.
		at := strings.Index(r, ":")
		if at == 1 {
			return ""
		}
		path = r[at+1:]
	default:
		return ""
	}
	path = strings.Trim(path, "/")
	path = strings.TrimSuffix(path, ".git")
	path = strings.Trim(path, "/")
	if path == "" || strings.ContainsAny(path, "\r\n") {
		return ""
	}
	return capProject(path)
}

// capProject keeps the end of an overlong name: the repository's own name is
// the part worth keeping.
func capProject(name string) string {
	runes := []rune(name)
	if len(runes) <= maxProjectLength {
		return name
	}
	return string(runes[len(runes)-maxProjectLength:])
}
