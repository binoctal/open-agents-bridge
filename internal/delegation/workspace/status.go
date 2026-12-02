package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// ChangedFiles lists what git reports as changed in a worktree — modified,
// added, removed, untracked — as paths relative to the worktree, sorted. A
// path that was renamed lists both its new and its old name. The list is what
// git answers at the moment of the call; nothing is staged, committed or
// cleaned here.
func ChangedFiles(dir string) ([]string, error) {
	cmd := exec.Command("git", "--no-optional-locks", "-C", dir, "status", "--porcelain", "--untracked-files=all", "-z")
	cmd.Env = append(gitEnv(), "GIT_OPTIONAL_LOCKS=0")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("列不出「%s」里改动的文件：%w", dir, err)
	}
	files := changedFromPorcelain(string(out))
	sort.Strings(files)
	return files, nil
}

// changedFromPorcelain reads the NUL-separated records of
// `git status --porcelain -z`. A record is "XY PATH" — two status columns, a
// space, then the path from the fourth character; one whose status starts with
// R or C (renamed, copied) is followed by a record holding the old path.
func changedFromPorcelain(out string) []string {
	records := strings.Split(out, "\x00")
	var files []string
	for i := 0; i < len(records); i++ {
		record := records[i]
		if len(record) < 4 || record[2] != ' ' {
			continue
		}
		if path := record[3:]; path != "" {
			files = append(files, filepath.ToSlash(path))
		}
		if record[0] != 'R' && record[0] != 'C' {
			continue
		}
		i++
		if i < len(records) && records[i] != "" {
			files = append(files, filepath.ToSlash(records[i]))
		}
	}
	return files
}

// Fingerprint sums up the state of a worktree: the commit it stands on, what
// git reports as changed, and the content of every changed file. Two equal
// fingerprints mean nothing in the worktree changed between them, as far as
// git sees it (ignored files are not looked at).
func Fingerprint(dir string) (string, error) {
	head, err := gitOutput(dir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	cmd := exec.Command("git", "--no-optional-locks", "-C", dir, "status", "--porcelain", "--untracked-files=all", "-z")
	cmd.Env = append(gitEnv(), "GIT_OPTIONAL_LOCKS=0")
	status, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("列不出「%s」里改动的文件：%w", dir, err)
	}
	files := changedFromPorcelain(string(status))
	sort.Strings(files)
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00", head, status)
	for _, file := range files {
		fmt.Fprintf(h, "%s\x00", file)
		content, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(file)))
		switch {
		case err == nil:
			sum := sha256.Sum256(content)
			h.Write(sum[:])
		case errors.Is(err, fs.ErrNotExist):
			h.Write([]byte("missing"))
		default:
			// A directory (a submodule) or an unreadable file: its name and
			// status are summed, its content is not.
			h.Write([]byte("unread"))
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
