package workspace

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// Committed is what merging back did in one repository.
type Committed struct {
	Kind       string `json:"kind"`
	Rel        string `json:"rel"`
	SourceRepo string `json:"sourceRepo"`
	Branch     string `json:"branch"`
	// Commit is the head of the branch afterwards.
	Commit string `json:"commit"`
	// Changed tells whether a commit was made: false when the repository
	// had nothing to commit.
	Changed bool `json:"changed"`
}

// CommitRepos merges a project delegation back (ADR 0005): each repository,
// in the order given — submodules deepest first, then siblings, then the main
// repository — is checked and what changed in its worktree is committed on
// its delegation branch, in its own repository. A parent committed after its
// submodules records their new commits. It stops at the first repository it
// cannot commit; the ones before it stay committed.
func CommitRepos(ctx context.Context, repos []RepoTree, message string) ([]Committed, error) {
	message = strings.TrimSpace(message)
	if message == "" {
		return nil, fmt.Errorf("提交说明是空的")
	}
	var out []Committed
	for _, r := range repos {
		t := r.Tree()
		if err := Check(&t); err != nil {
			return out, err
		}
		if conflicted, err := gitOutput(r.Path, "diff", "--name-only", "--diff-filter=U"); err != nil {
			return out, err
		} else if conflicted != "" {
			return out, fmt.Errorf("「%s」还有没解决的冲突：%s", r.Path, strings.ReplaceAll(conflicted, "\n", "、"))
		}
		if _, err := gitOutputCtx(ctx, r.Path, "add", "-A"); err != nil {
			return out, err
		}
		changed := !gitQuiet(ctx, r.Path, "diff", "--cached", "--quiet")
		if changed {
			if _, err := gitOutputCtx(ctx, r.Path, "commit", "-m", message); err != nil {
				return out, fmt.Errorf("「%s」提交失败：%w", r.Path, err)
			}
		}
		head, err := gitOutput(r.Path, "rev-parse", "HEAD")
		if err != nil {
			return out, err
		}
		out = append(out, Committed{Kind: r.Kind, Rel: r.Rel, SourceRepo: r.SourceRepo, Branch: r.Branch, Commit: head, Changed: changed})
	}
	return out, nil
}

// gitOutputCtx is gitOutput bounded by a context.
func gitOutputCtx(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s 失败：%s：%w", strings.Join(args, " "), strings.TrimSpace(string(out)), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// gitQuiet reports whether a git command that answers by its exit code
// answered 0.
func gitQuiet(ctx context.Context, dir string, args ...string) bool {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	return cmd.Run() == nil
}
