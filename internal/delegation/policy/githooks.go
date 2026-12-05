package policy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The git hook defence of a delegated session (design D11). The bridge pins
// git's hook directory for the terminal commands of the session through the
// environment; the hooks then refuse what the session must never do itself:
// commit, push, and move the branches the main session owns. It is defence in
// depth behind the command policy, not a sandbox:
//
//   - `--no-verify` skips pre-commit and pre-push;
//   - `git -c core.hooksPath=...` on the command line wins over the
//     environment, which is why the policy denies `-c` and why the bridge
//     appends these entries after whatever the engine asked for;
//   - reference-transaction covers only the refs updated in the pinned
//     repository, not a push to another repository;
//   - in a repository that has a refs/heads/delegate/* ref, `git gc` and
//     `git pack-refs` fail as well, because packing rewrites that ref.

// HookEnv returns the environment that pins git's hook directory for the
// terminal commands of one delegated session: GIT_CONFIG_COUNT / _KEY_n / _VALUE_n.
//
// hooksDir must be an absolute path that InstallHooks has filled. An empty
// hooksDir returns nil: without a hooks directory there is nothing to pin, and
// a relative path would resolve against whatever directory git runs in.
//
// The entries use the fixed index 0. When the bridge process environment
// already carries GIT_CONFIG_COUNT, ours replaces its first entry; the bridge
// appends ours after the engine's own entries so that ours is the last word.
func HookEnv(hooksDir string) []string {
	if hooksDir == "" {
		return nil
	}
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0=" + hooksDir,
	}
}

// reposFile names the file in the hooks directory that lists the git common
// directories the hooks guard, one absolute path per line.
const reposFile = "repos"

// repoGuard lets the hooks pass in a repository the delegation does not own:
// the hook environment reaches every git a terminal or a verify command runs,
// and a test suite that commits in a repository of its own under the
// temporary directory must not be refused. Without the list every repository
// is guarded, as before the list existed.
const repoGuard = `dir=$(dirname "$0")
if [ -f "$dir/` + reposFile + `" ]; then
	common=$(cd "$(git rev-parse --path-format=absolute --git-common-dir 2>/dev/null)" 2>/dev/null && pwd -P) || common=""
	if [ -n "$common" ] && ! grep -qxF "$common" "$dir/` + reposFile + `"; then
		cat >/dev/null 2>&1
		exit 0
	fi
fi`

// hook is one script InstallHooks writes.
type hook struct {
	name   string
	script string
}

// hookScripts lists the hooks in the order they are installed.
var hookScripts = []hook{
	{
		name: "pre-commit",
		script: `#!/bin/sh
# Installed by open-agents bridge for a delegated session.
` + repoGuard + `
echo "open-agents: commits are made by the main session, not by a delegated session" >&2
exit 1
`,
	},
	{
		name: "pre-push",
		script: `#!/bin/sh
# Installed by open-agents bridge for a delegated session.
` + repoGuard + `
echo "open-agents: pushes are made by the main session, not by a delegated session" >&2
exit 1
`,
	},
	{
		name: "reference-transaction",
		script: `#!/bin/sh
# Installed by open-agents bridge for a delegated session.
` + repoGuard + `
# git writes one "<old-value> <new-value> <ref-name>" line per updated ref.
# The hook runs for the "prepared" step of every ref transaction and again
# for its "committed" or "aborted" step; a non-zero exit aborts the whole
# transaction, so the message shows twice for a refused one.
while read -r old new ref || [ -n "$ref" ]; do
	case "$ref" in
	refs/heads/delegate/*)
		echo "open-agents: refs/heads/delegate/* are managed by the main session, not by a delegated session" >&2
		exit 1
		;;
	esac
done
exit 0
`,
	},
}

// InstallHooks writes the hook scripts into hooksDir (created 0700, scripts 0700).
// gitDirs are the git common directories of the delegation's repositories:
// given, the hooks refuse only there and let every other repository be;
// none, they refuse everywhere.
//
// Each script is written to a temporary file in hooksDir first and renamed
// over its final name, so git never sees a half-written hook: an empty or
// truncated pre-commit would exit 0 and let the commit through. An existing
// hooks directory is narrowed to 0700 as well; a directory others can write
// to lets them plant hooks. Installing twice is harmless.
func InstallHooks(hooksDir string, gitDirs ...string) error {
	if hooksDir == "" {
		return errors.New("没有给 git 钩子目录")
	}
	if err := os.MkdirAll(hooksDir, 0o700); err != nil {
		return fmt.Errorf("建不了 git 钩子目录「%s」：%w", hooksDir, err)
	}
	if err := os.Chmod(hooksDir, 0o700); err != nil {
		return fmt.Errorf("git 钩子目录「%s」的权限收不窄：%w", hooksDir, err)
	}
	// The list goes in before the hooks: a hook that reads half a list
	// would let a guarded repository through.
	if len(gitDirs) > 0 {
		lines := make([]string, 0, len(gitDirs))
		for _, d := range gitDirs {
			if real, err := filepath.EvalSymlinks(d); err == nil {
				d = real
			}
			lines = append(lines, filepath.Clean(d))
		}
		if err := writeHook(filepath.Join(hooksDir, reposFile), strings.Join(lines, "\n")+"\n"); err != nil {
			return err
		}
	}
	for _, h := range hookScripts {
		if err := writeHook(filepath.Join(hooksDir, h.name), h.script); err != nil {
			return err
		}
	}
	return nil
}

// writeHook writes one hook script with mode 0700 and renames it into place.
func writeHook(path, script string) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("建不了 git 钩子「%s」：%w", filepath.Base(path), err)
	}
	tmp := f.Name()
	installed := false
	// Only the temporary file this call created is removed, and only when it
	// could not be installed.
	defer func() {
		if !installed {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o700); err != nil {
		f.Close()
		return fmt.Errorf("git 钩子「%s」的权限设不了：%w", filepath.Base(path), err)
	}
	if _, err := f.WriteString(script); err != nil {
		f.Close()
		return fmt.Errorf("写不了 git 钩子「%s」：%w", filepath.Base(path), err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("关不掉 git 钩子「%s」：%w", filepath.Base(path), err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("装不上 git 钩子「%s」：%w", filepath.Base(path), err)
	}
	installed = true
	return nil
}
