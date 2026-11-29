package protocol

import (
	"os"
	"path/filepath"
	"strings"
)

// PathInsideDir reports whether path lies inside dir, following symlinks on
// both sides. A path that does not exist yet is judged by its deepest
// existing ancestor, so a symlink cannot lead a new file out of dir. A
// relative path is taken as relative to the current working directory; pass
// an absolute path when that is not what the engine meant.
func PathInsideDir(dir, path string) bool {
	root, ok := resolveDir(dir)
	if !ok || path == "" {
		return false
	}
	target, ok := resolvePath(path)
	if !ok {
		return false
	}
	return target == root || strings.HasPrefix(target, root+string(os.PathSeparator))
}

// resolveDir returns the symlink-resolved absolute form of a directory that
// must exist.
func resolveDir(dir string) (string, bool) {
	if dir == "" {
		return "", false
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	return resolved, true
}

// resolvePath returns the absolute path with every existing component's
// symlinks resolved. An error other than "does not exist" (for example a
// cycle, or a permission failure) makes the result unusable.
func resolvePath(path string) (string, bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err == nil {
		return resolved, true
	}
	if !os.IsNotExist(err) {
		return "", false
	}
	// Walk up to the deepest existing ancestor, resolve it, and put the
	// missing tail back.
	tail := ""
	current := abs
	for {
		parent := filepath.Dir(current)
		if parent == current {
			return "", false
		}
		tail = filepath.Join(filepath.Base(current), tail)
		resolved, err := filepath.EvalSymlinks(parent)
		if err == nil {
			return filepath.Join(resolved, tail), true
		}
		if !os.IsNotExist(err) {
			return "", false
		}
		current = parent
	}
}

// baseTerminalEnv is the environment a terminal command starts from.
func (a *ACPAdapter) baseTerminalEnv() []string {
	if a.terminalEnv != nil {
		return append([]string(nil), a.terminalEnv...)
	}
	return os.Environ()
}

// terminalGuardEnv returns the git hook defence entries of the terminal
// environment (GIT_CONFIG_*). They are appended after whatever the engine
// asked for, so the defence cannot be shadowed.
func (a *ACPAdapter) terminalGuardEnv() []string {
	var out []string
	for _, kv := range a.terminalEnv {
		if strings.HasPrefix(kv, "GIT_CONFIG_") {
			out = append(out, kv)
		}
	}
	return out
}
