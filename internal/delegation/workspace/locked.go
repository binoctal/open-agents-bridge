package workspace

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// lockedContentMaxBytes bounds the file bodies kept for rename similarity.
// The object ids still decide whether a bigger file changed; only the
// similarity comparison is unavailable then.
const lockedContentMaxBytes = 1024 * 1024

// LockedFileState is one side of a locked-file comparison: the file as the
// base commit knew it, as HEAD knows it, or as the worktree has it now.
// Content is the file or symlink body when it is small enough to keep; nil
// means unavailable, not empty.
type LockedFileState struct {
	Present bool
	Mode    string
	OID     string
	Content []byte
}

// LockedCandidateChange is one candidate path whose HEAD side or worktree
// side differs from the delegation's base commit.
type LockedCandidateChange struct {
	Path     string
	Base     LockedFileState
	Head     LockedFileState
	Worktree LockedFileState
}

// CompareLockedCandidates compares only the paths include accepts. It first
// reads the path lists of the base tree, HEAD and the worktree, filters their
// union, and only then hashes or reads those candidates. Rename detection is
// deliberately absent: the old and the new path each appear as their own side
// of a rename. The complete filtered list is used; nothing here is truncated.
func CompareLockedCandidates(dir, base string, include func(string) bool) ([]LockedCandidateChange, error) {
	if strings.TrimSpace(base) == "" {
		return nil, errors.New("没有给出基线提交，做不了定案守门比对")
	}
	baseTree, err := lockedTree(dir, base)
	if err != nil {
		return nil, err
	}
	headTree, err := lockedTree(dir, "HEAD")
	if err != nil {
		return nil, err
	}
	worktreePaths, err := lockedWorktreePaths(dir)
	if err != nil {
		return nil, err
	}

	seen := map[string]bool{}
	for path := range baseTree {
		seen[path] = true
	}
	for path := range headTree {
		seen[path] = true
	}
	for path := range worktreePaths {
		seen[path] = true
	}
	selected := map[string]bool{}
	deletedCandidate := false
	for path := range seen {
		if include != nil && !include(path) {
			continue
		}
		selected[path] = true
		_, inHead := headTree[path]
		missing := false
		if baseTree[path].mode != "" {
			_, statErr := os.Lstat(filepath.Join(dir, filepath.FromSlash(path)))
			missing = errors.Is(statErr, fs.ErrNotExist)
		}
		if baseTree[path].mode != "" && (missing || !inHead) {
			deletedCandidate = true
		}
	}
	// A deleted guard may have been renamed to a path the guard pattern does
	// not itself match. Additions are the only possible counterparts, so once
	// such a deletion exists they become candidates too; unchanged files still
	// stay out of the hashing pass.
	if deletedCandidate {
		for path := range seen {
			_, inHead := headTree[path]
			if baseTree[path].mode == "" && (inHead || worktreePaths[path]) {
				selected[path] = true
			}
		}
	}
	paths := make([]string, 0, len(selected))
	for path := range selected {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	out := make([]LockedCandidateChange, 0, len(paths))
	for _, path := range paths {
		baseState, err := lockedTreeState(dir, baseTree[path])
		if err != nil {
			return nil, err
		}
		headState, err := lockedTreeState(dir, headTree[path])
		if err != nil {
			return nil, err
		}
		worktreeState, err := lockedWorktreeState(dir, path)
		if err != nil {
			return nil, err
		}
		if lockedSameState(baseState, worktreeState) && lockedSameState(baseState, headState) {
			continue
		}
		out = append(out, LockedCandidateChange{Path: path, Base: baseState, Head: headState, Worktree: worktreeState})
	}
	return out, nil
}

// CompareLockedRefs compares the trees of two commits, using the second one
// as both the HEAD and the final side of the returned changes. It is the
// branch-tip form of CompareLockedCandidates: no worktree is needed, so a
// merged delegation can still be checked after its worktree was archived.
func CompareLockedRefs(dir, base, head string, include func(string) bool) ([]LockedCandidateChange, error) {
	if strings.TrimSpace(base) == "" {
		return nil, errors.New("没有给出基线提交，做不了定案守门比对")
	}
	if strings.TrimSpace(head) == "" {
		return nil, errors.New("没有给出分支提交，做不了定案守门比对")
	}
	baseTree, err := lockedTree(dir, base)
	if err != nil {
		return nil, err
	}
	headTree, err := lockedTree(dir, head)
	if err != nil {
		return nil, err
	}

	seen := map[string]bool{}
	for path := range baseTree {
		seen[path] = true
	}
	for path := range headTree {
		seen[path] = true
	}
	selected := map[string]bool{}
	deletedCandidate := false
	for path := range seen {
		if include != nil && !include(path) {
			continue
		}
		selected[path] = true
		_, inHead := headTree[path]
		if baseTree[path].mode != "" && !inHead {
			deletedCandidate = true
		}
	}
	if deletedCandidate {
		for path := range seen {
			if baseTree[path].mode == "" && headTree[path].mode != "" {
				selected[path] = true
			}
		}
	}
	paths := make([]string, 0, len(selected))
	for path := range selected {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	out := make([]LockedCandidateChange, 0, len(paths))
	for _, path := range paths {
		baseState, err := lockedTreeState(dir, baseTree[path])
		if err != nil {
			return nil, err
		}
		headState, err := lockedTreeState(dir, headTree[path])
		if err != nil {
			return nil, err
		}
		if lockedSameState(baseState, headState) {
			continue
		}
		out = append(out, LockedCandidateChange{Path: path, Base: baseState, Head: headState, Worktree: headState})
	}
	return out, nil
}

// LockedFileAt reads one file's state at a commit. A missing path is a zero
// state, not an error.
func LockedFileAt(dir, rev, path string) (LockedFileState, error) {
	out, err := gitRun(dir, "ls-tree", "-z", rev, "--", path)
	if err != nil {
		return LockedFileState{}, err
	}
	want := filepath.ToSlash(path)
	for _, item := range strings.Split(out, "\x00") {
		if item == "" {
			continue
		}
		meta, name, ok := strings.Cut(item, "\t")
		if !ok {
			return LockedFileState{}, fmt.Errorf("git ls-tree 输出读不懂：%q", item)
		}
		if filepath.ToSlash(name) != want {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			return LockedFileState{}, fmt.Errorf("git ls-tree 输出读不懂：%q", meta)
		}
		return lockedTreeState(dir, lockedTreeEntry{mode: fields[0], kind: fields[1], oid: fields[2]})
	}
	return LockedFileState{}, nil
}

// LockedFileContentAt reads the whole blob of one file at a commit. Unlike
// the comparison states it is not capped: pins must answer whether a literal
// is still there exactly as the worktree check does. A missing or non-blob
// path reports present false.
func LockedFileContentAt(dir, rev, path string) ([]byte, bool, error) {
	state, err := LockedFileAt(dir, rev, path)
	if err != nil || !state.Present || state.OID == "" || state.Mode == "160000" || strings.HasPrefix(state.Mode, "04") {
		return nil, false, err
	}
	body, err := gitRun(dir, "cat-file", "blob", state.OID)
	if err != nil {
		return nil, true, err
	}
	return []byte(body), true, nil
}

type lockedTreeEntry struct {
	mode, kind, oid string
}

// lockedTree reads one commit's recursive tree. There is no rename pass:
// every path is compared under the name the tree gives it.
func lockedTree(dir, rev string) (map[string]lockedTreeEntry, error) {
	out, err := gitRun(dir, "ls-tree", "-r", "-z", rev)
	if err != nil {
		return nil, err
	}
	tree := map[string]lockedTreeEntry{}
	for _, item := range strings.Split(out, "\x00") {
		if item == "" {
			continue
		}
		meta, path, ok := strings.Cut(item, "\t")
		if !ok {
			return nil, fmt.Errorf("git ls-tree 输出读不懂：%q", item)
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			return nil, fmt.Errorf("git ls-tree 输出读不懂：%q", meta)
		}
		tree[filepath.ToSlash(path)] = lockedTreeEntry{mode: fields[0], kind: fields[1], oid: fields[2]}
	}
	return tree, nil
}

// lockedWorktreePaths lists tracked and ordinary untracked files without
// consulting git status, so assume-unchanged entries remain visible.
func lockedWorktreePaths(dir string) (map[string]bool, error) {
	paths := map[string]bool{}
	for _, args := range [][]string{
		{"ls-files", "-z", "--cached"},
		{"ls-files", "-z", "--others", "--exclude-standard"},
	} {
		out, err := gitRun(dir, args...)
		if err != nil {
			return nil, err
		}
		for _, path := range strings.Split(out, "\x00") {
			if path != "" {
				paths[filepath.ToSlash(path)] = true
			}
		}
	}
	return paths, nil
}

func lockedTreeState(dir string, entry lockedTreeEntry) (LockedFileState, error) {
	if entry.mode == "" {
		return LockedFileState{}, nil
	}
	state := LockedFileState{Present: true, Mode: entry.mode, OID: entry.oid}
	if entry.kind != "blob" {
		return state, nil
	}
	body, err := gitRun(dir, "cat-file", "blob", entry.oid)
	if err != nil {
		return LockedFileState{}, err
	}
	if len(body) <= lockedContentMaxBytes {
		state.Content = []byte(body)
	}
	return state, nil
}

// lockedWorktreeState hashes the candidate as it lies. git hash-object is
// never given -w: the comparison writes nothing to the object database.
func lockedWorktreeState(dir, path string) (LockedFileState, error) {
	full := filepath.Join(dir, filepath.FromSlash(path))
	info, err := os.Lstat(full)
	if errors.Is(err, fs.ErrNotExist) {
		return LockedFileState{}, nil
	}
	if err != nil {
		return LockedFileState{}, fmt.Errorf("定案守门候选 %s 查不了：%w", path, err)
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(full)
		if err != nil {
			return LockedFileState{}, fmt.Errorf("定案守门候选 %s 的符号链接读不了：%w", path, err)
		}
		oid, err := lockedHashStdin(dir, []byte(target))
		if err != nil {
			return LockedFileState{}, err
		}
		return LockedFileState{Present: true, Mode: "120000", OID: oid, Content: []byte(target)}, nil
	case info.Mode().IsRegular():
		oid, err := gitRun(dir, "hash-object", "--", path)
		if err != nil {
			return LockedFileState{}, err
		}
		mode := "100644"
		if info.Mode().Perm()&0o111 != 0 {
			mode = "100755"
		}
		state := LockedFileState{Present: true, Mode: mode, OID: strings.TrimSpace(oid)}
		if body, err := os.ReadFile(full); err == nil && len(body) <= lockedContentMaxBytes {
			state.Content = body
		}
		return state, nil
	case info.IsDir():
		// A directory where a file used to be is a type change. When the path is
		// a gitlink, its checked-out commit is the state git would record.
		state := LockedFileState{Present: true, Mode: "040000"}
		if head, err := gitRun(dir, "-C", full, "rev-parse", "--verify", "HEAD^{commit}"); err == nil {
			state.Mode, state.OID = "160000", strings.TrimSpace(head)
		}
		return state, nil
	default:
		return LockedFileState{Present: true, Mode: "other"}, nil
	}
}

func lockedHashStdin(dir string, body []byte) (string, error) {
	cmd := exec.Command("git", "--no-optional-locks", "-C", dir, "hash-object", "--stdin")
	cmd.Env = append(gitEnv(), "GIT_OPTIONAL_LOCKS=0")
	cmd.Stdin = bytes.NewReader(body)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git hash-object --stdin 失败：%s：%w", strings.TrimSpace(stderr.String()), err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func lockedSameState(a, b LockedFileState) bool {
	return a.Present == b.Present && a.Mode == b.Mode && a.OID == b.OID
}
