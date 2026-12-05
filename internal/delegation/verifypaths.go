package delegation

import (
	"path/filepath"
	"sort"
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

// A verify command runs in the delegation's workspace, under the rules of a
// delegated terminal: a path outside the workspace is refused. A command
// written in the source repository often names its files by their absolute
// path there (`python3 /src/app/executor/run_tests.py`), which passes when
// the command is checked against the source repository and is refused at the
// end of every round. The same file is in the workspace: the bridge writes
// such a path the way it is found from the workspace instead.

// pathSwap is one source path and what stands for it from the workspace: a
// path relative to the main worktree ("." for the main repository itself, so
// that its files read `./executor/x.py` and `go test /src/app/...` becomes
// `go test ./...`), or a worktree's absolute path for a sibling outside it.
type pathSwap struct {
	source, place string
}

// verifySwaps are the swaps of a delegation's trees, the deepest source
// first so that a submodule's path is taken before its parent's.
func verifySwaps(sourceRepo string, repos []workspace.RepoTree) []pathSwap {
	var swaps []pathSwap
	seen := map[string]bool{}
	add := func(source, place string) {
		source = filepath.Clean(source)
		if source == "" || source == "." || !filepath.IsAbs(source) || seen[source] {
			return
		}
		seen[source] = true
		swaps = append(swaps, pathSwap{source: source, place: place})
		// The same repository through its real path (a temp dir behind a
		// link, a home reached through one), when that is another path.
		if real, err := filepath.EvalSymlinks(source); err == nil && !seen[real] {
			seen[real] = true
			swaps = append(swaps, pathSwap{source: real, place: place})
		}
	}
	for _, r := range repos {
		switch {
		case r.Rel == "" || r.Rel == ".":
			add(r.SourceRepo, ".")
		case strings.HasPrefix(r.Rel, ".."):
			add(r.SourceRepo, r.Path)
		default:
			add(r.SourceRepo, "./"+r.Rel)
		}
	}
	add(sourceRepo, ".")
	sort.SliceStable(swaps, func(i, j int) bool { return len(swaps[i].source) > len(swaps[j].source) })
	return swaps
}

// MapVerifyPaths writes each source-repository path of command the way it is
// found from the workspace, and says what it changed ("old → new"), nothing
// when it changed nothing. Only a whole path is taken: one that starts the
// command or follows a character that cannot be in a path, and ends at the
// end of the command, at a slash or at a character that cannot be in a name.
func MapVerifyPaths(command string, swaps []pathSwap) (string, []string) {
	if command == "" || len(swaps) == 0 {
		return command, nil
	}
	var b strings.Builder
	var changes []string
	for i := 0; i < len(command); {
		if command[i] == '/' && (i == 0 || !pathByte(command[i-1])) {
			if sw, n, ok := swapAt(command[i:], swaps); ok {
				old, rest := command[i:i+n], command[i+n:]
				b.WriteString(sw.place)
				changes = append(changes, pathOf(old, rest)+" → "+pathOf(sw.place, rest))
				i += n
				continue
			}
		}
		b.WriteByte(command[i])
		i++
	}
	return b.String(), changes
}

// swapAt is the swap whose source starts s as a whole path, and its length.
func swapAt(s string, swaps []pathSwap) (pathSwap, int, bool) {
	for _, sw := range swaps {
		if !strings.HasPrefix(s, sw.source) {
			continue
		}
		n := len(sw.source)
		if n == len(s) || s[n] == '/' || !nameByte(s[n]) {
			return sw, n, true
		}
	}
	return pathSwap{}, 0, false
}

// pathOf is the path a change names: what was written plus the rest up to
// where the path ends, so that the note reads `/src/app/x.py → x.py`.
func pathOf(head, rest string) string {
	end := 0
	for end < len(rest) && (nameByte(rest[end]) || rest[end] == '/') {
		end++
	}
	return head + rest[:end]
}

// pathByte is a byte that can stand right before a path's slash inside a
// longer path or word.
func pathByte(c byte) bool { return nameByte(c) || c == '/' || c == '~' || c == '$' }

// nameByte is a byte that can be in a file name in a command line.
func nameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-' || c == '+' || c == '@' || c >= 0x80
}

// verifyPathNotice is what init says of a verify command it rewrote.
func verifyPathNotice(changes []string) string {
	return "验证命令在工作区里跑，路径按工作区写：源仓库里的路径已换成工作区里的同一处（" + strings.Join(changes, "；") + "）。以后写验证命令用相对工作区的路径"
}

// verifyRefusedProblem is the problem of a verify command the rules of a
// delegated terminal refused: it never ran, so it is no test result and no
// pass, and the commander fixes the command, not the code.
func verifyRefusedProblem(reason, id string) string {
	return "验证命令被委托终端的命令规则拦下，没有运行（" + reason + "）。这不是测试结果，也不代表通过：先改验证命令，路径按相对工作区写，" +
		"用 open-agents-bridge delegate init --id " + id + " --verify-cmd '<相对工作区的命令>' 换掉"
}
