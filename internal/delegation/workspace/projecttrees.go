package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A project (ADR 0005) is the repository the commander works in, every
// submodule of it, and the sibling repositories added to the project by hand.
// A delegation of a project gets a worktree of each, laid out the way the
// source checkouts are: a submodule sits at its place inside the worktree of
// its parent, and siblings sit next to the main repository at the same
// relative place, so relative paths and build scripts work unchanged.

// Kinds of a repository of a project.
const (
	KindMain      = "main"
	KindSubmodule = "submodule"
	KindSibling   = "sibling"
)

// RepoTree is the worktree of one repository of a project delegation.
type RepoTree struct {
	Kind string `json:"kind"`
	// Name is what --only takes: the project name of a main or sibling
	// repository, the path of a submodule inside its parent.
	Name string `json:"name"`
	// Rel is the place relative to the main worktree, with slashes: "." for
	// the main repository, "bridge" for a submodule, "../shared" for a sibling.
	Rel        string `json:"rel"`
	Path       string `json:"path"`
	Branch     string `json:"branch"`
	BaseCommit string `json:"baseCommit"`
	RepoKey    string `json:"repoKey"`
	SourceRepo string `json:"sourceRepo"`
	// Added is a sibling's path as it was added on the delegation page: the
	// key of its install command there. Empty for the others.
	Added string `json:"added,omitempty"`
}

// Tree is the repository as a single-repository Tree.
func (r RepoTree) Tree() Tree {
	return Tree{Path: r.Path, Branch: r.Branch, BaseCommit: r.BaseCommit, RepoKey: r.RepoKey, SourceRepo: r.SourceRepo}
}

// ProjectSpec is what a project delegation's worktrees are made from.
type ProjectSpec struct {
	ConfigDir string
	// Repo is the main repository, or a directory inside it; "" is the
	// current directory.
	Repo string
	// ID is the delegation's id (dl-xxxxxx). It is required even though the
	// workspace directory is named after the project and Name: a project is
	// made only for a minted delegation.
	ID   string
	Name string
	// Siblings are the absolute paths of the sibling repositories. One that
	// is not on this machine is skipped with a notice: the list is the
	// project's, and another machine may be where it lives.
	Siblings []string
	// Only, when not empty, keeps the submodules and siblings it names. The
	// main repository is always made: the main session runs in it.
	Only []string
}

// Project is the worktrees made for a project delegation.
type Project struct {
	// Root holds every worktree. Without siblings it is the main worktree.
	Root string
	Main Tree
	// Repos are the other repositories in the order they are merged back:
	// submodules deepest first, then siblings.
	Repos []RepoTree
	// Skipped says, for the user, what was left out and why.
	Skipped []string
}

// All lists the main repository first and then the others.
func (p *Project) All() []RepoTree {
	main := RepoTree{Kind: KindMain, Name: p.Main.Project, Rel: ".", Path: p.Main.Path, Branch: p.Main.Branch,
		BaseCommit: p.Main.BaseCommit, RepoKey: p.Main.RepoKey, SourceRepo: p.Main.SourceRepo}
	return append([]RepoTree{main}, p.Repos...)
}

// planned is a repository found in the source checkouts, before its worktree
// is made.
type planned struct {
	kind   string
	name   string
	source string // root of the source checkout
	base   string // commit the worktree starts from
	rel    string // place relative to the main worktree
	depth  int    // nesting of a submodule, for the merge order
	added  string // a sibling's path as added on the delegation page
}

// CreateProject makes the worktrees of a project delegation. Every worktree
// is on a branch of the same name in its own repository. Nothing is written
// to a source checkout but the worktree registration and the branch.
func CreateProject(spec ProjectSpec) (*Project, error) {
	if spec.ConfigDir == "" {
		return nil, errors.New("没有给出配置目录，放不下委托工作区")
	}
	repo := spec.Repo
	if repo == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("找不到当前目录：%w", err)
		}
		repo = wd
	}
	if info, err := os.Stat(repo); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("「%s」不是目录", repo)
	}
	mainRoot, err := gitOutput(repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("「%s」不在 git 仓库里（在仓库里运行，或者用 --repo 指定一个仓库）：%w", repo, err)
	}
	mainBase, err := gitOutput(mainRoot, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, fmt.Errorf("「%s」还没有提交，委托工作区无从建起：%w", mainRoot, err)
	}
	configDir, err := filepath.Abs(spec.ConfigDir)
	if err != nil {
		return nil, fmt.Errorf("定不了配置目录的位置：%w", err)
	}

	p := &Project{}
	only := onlySet(spec.Only)
	matched := map[string]bool{}
	keep := func(names ...string) bool {
		if only == nil {
			return true
		}
		for _, n := range names {
			if only[n] {
				matched[n] = true
				return true
			}
		}
		return false
	}

	// Siblings: each an existing repository of its own, once.
	var siblings []planned
	seen := map[string]bool{samePath(mainRoot): true}
	for _, s := range spec.Siblings {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !filepath.IsAbs(s) {
			p.Skipped = append(p.Skipped, fmt.Sprintf("兄弟仓库「%s」不是绝对路径，没有开工作树", s))
			continue
		}
		if info, err := os.Stat(s); err != nil || !info.IsDir() {
			p.Skipped = append(p.Skipped, fmt.Sprintf("兄弟仓库「%s」在这台电脑上找不到，没有开工作树", s))
			continue
		}
		root, err := gitOutput(s, "rev-parse", "--show-toplevel")
		if err != nil {
			p.Skipped = append(p.Skipped, fmt.Sprintf("「%s」不是 git 仓库，没有开工作树", s))
			continue
		}
		if seen[samePath(root)] {
			continue
		}
		seen[samePath(root)] = true
		name := ProjectName(root)
		if !keep(name, filepath.Base(root), root) {
			continue
		}
		base, err := gitOutput(root, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			p.Skipped = append(p.Skipped, fmt.Sprintf("兄弟仓库「%s」还没有提交，没有开工作树", root))
			continue
		}
		siblings = append(siblings, planned{kind: KindSibling, name: name, source: root, base: base, added: s})
	}

	// The layout: alone, the main worktree is where a single repository's
	// goes; with siblings, every repository sits below one root at its place
	// relative to the directory the source checkouts share.
	key := repoKey(mainRoot)
	if spec.ID == "" {
		return nil, errors.New("没有给出委托编号，不能建委托工作区")
	}
	projectShort := repoPartOfProjectName(ProjectName(mainRoot))
	worktreesDir := shortProjectDir(configDir, projectShort, spec.Name)
	var mainRel string
	if len(siblings) > 0 {
		roots := []string{mainRoot}
		for _, s := range siblings {
			roots = append(roots, s.source)
		}
		ancestor := commonAncestor(roots)
		mainRel = relOrSelf(ancestor, mainRoot)
		for i := range siblings {
			siblings[i].rel = relSlash(mainRoot, siblings[i].source)
		}
		// A sibling inside the main checkout would land inside the main
		// worktree, where the main repository's files are; that works the
		// same way. Its place is still relative to the main repository.
	}

	// Submodules, below the main repository and below every sibling.
	var subs []planned
	for _, parent := range append([]planned{{kind: KindMain, source: mainRoot, base: mainBase, rel: "."}}, siblings...) {
		found, skipped := submodulesOf(parent.source, parent.base, parent.rel, 1)
		p.Skipped = append(p.Skipped, skipped...)
		for _, s := range found {
			if keep(s.name, filepath.Base(s.name), ProjectName(s.source)) {
				subs = append(subs, s)
			}
		}
	}
	if only != nil {
		var unknown []string
		for n := range only {
			if !matched[n] {
				unknown = append(unknown, n)
			}
		}
		if len(unknown) > 0 {
			sort.Strings(unknown)
			return nil, fmt.Errorf("--only 里的「%s」不是这个项目的子模块或兄弟仓库", strings.Join(unknown, "」「"))
		}
	}

	// One free name for every repository: the directory, and the branch in
	// each repository that gets one.
	sources := []string{mainRoot}
	for _, s := range append(append([]planned{}, siblings...), subs...) {
		sources = append(sources, s.source)
	}
	dir, branch, err := freeProjectName(sources, worktreesDir, sanitizeName(spec.Name))
	if err != nil {
		return nil, err
	}
	p.Root = dir
	mainPath := dir
	if mainRel != "" {
		mainPath = filepath.Join(dir, filepath.FromSlash(mainRel))
	}
	if err := os.MkdirAll(filepath.Dir(mainPath), 0o755); err != nil {
		return nil, fmt.Errorf("建不了「%s」：%w", filepath.Dir(mainPath), err)
	}
	if err := addWorktree(mainRoot, mainPath, branch, mainBase); err != nil {
		return nil, err
	}
	p.Main = Tree{Path: mainPath, Branch: branch, BaseCommit: mainBase, RepoKey: key, SourceRepo: mainRoot, Project: ProjectName(mainRoot)}

	// Siblings before the submodules: a submodule of a sibling goes inside
	// the sibling's worktree.
	for _, s := range siblings {
		path := filepath.Join(mainPath, filepath.FromSlash(s.rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("建不了「%s」：%w", filepath.Dir(path), err)
		}
		if err := addWorktree(s.source, path, branch, s.base); err != nil {
			return nil, err
		}
		p.Repos = append(p.Repos, s.tree(path, branch))
	}
	// Parents before children: the worktree of a parent leaves an empty
	// directory where its submodule goes.
	sort.SliceStable(subs, func(i, j int) bool { return subs[i].depth < subs[j].depth })
	var made []RepoTree
	for _, s := range subs {
		path := filepath.Join(mainPath, filepath.FromSlash(s.rel))
		if !isDir(filepath.Dir(path)) {
			p.Skipped = append(p.Skipped, fmt.Sprintf("子模块「%s」的上层没有开工作树，它也没有开", s.rel))
			continue
		}
		if err := addWorktree(s.source, path, branch, s.base); err != nil {
			return nil, err
		}
		made = append(made, s.tree(path, branch))
	}
	// Merged back deepest first, then the siblings, then the main repository.
	sort.SliceStable(made, func(i, j int) bool {
		return strings.Count(made[i].Rel, "/") > strings.Count(made[j].Rel, "/")
	})
	p.Repos = append(made, p.Repos...)
	return p, nil
}

func (s planned) tree(path, branch string) RepoTree {
	return RepoTree{Kind: s.kind, Name: s.name, Rel: s.rel, Path: path, Branch: branch, BaseCommit: s.base,
		RepoKey: repoKey(s.source), SourceRepo: s.source, Added: s.added}
}

// submodulesOf lists the initialized submodules of a source checkout at a
// commit, and below them theirs. A submodule that is not checked out in the
// source, or whose recorded commit it does not have, is skipped with a notice.
func submodulesOf(root, commit, rel string, depth int) ([]planned, []string) {
	listing, err := gitOutput(root, "ls-tree", "-r", "-z", commit)
	if err != nil {
		return nil, []string{fmt.Sprintf("列不出「%s」的子模块：%v", root, err)}
	}
	var found []planned
	var skipped []string
	for _, record := range strings.Split(listing, "\x00") {
		meta, path, ok := strings.Cut(record, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 || fields[0] != "160000" {
			continue
		}
		sub := filepath.Join(root, filepath.FromSlash(path))
		place := joinRel(rel, path)
		top, err := gitOutput(sub, "rev-parse", "--show-toplevel")
		if err != nil || samePath(top) != samePath(sub) {
			skipped = append(skipped, fmt.Sprintf("子模块「%s」在源仓库里没有检出（git submodule update --init），没有开工作树", place))
			continue
		}
		if _, err := gitOutput(sub, "cat-file", "-e", fields[2]+"^{commit}"); err != nil {
			skipped = append(skipped, fmt.Sprintf("子模块「%s」里没有记录的提交 %s（先 git -C %s fetch），没有开工作树", place, short(fields[2]), sub))
			continue
		}
		found = append(found, planned{kind: KindSubmodule, name: path, source: top, base: fields[2], rel: place, depth: depth})
		deeper, more := submodulesOf(top, fields[2], place, depth+1)
		found = append(found, deeper...)
		skipped = append(skipped, more...)
	}
	return found, skipped
}

// addWorktree registers a worktree of repo at path on a new branch at base.
// An empty directory at path — what the parent's checkout leaves where a
// submodule goes — is taken.
func addWorktree(repo, path, branch, base string) error {
	cmd := exec.Command("git", "worktree", "add", path, "-b", branch, base)
	cmd.Dir = repo
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil && !worktreeReady(repo, path, base) {
		return fmt.Errorf("git worktree add 失败（%s）：%s：%w", repo, strings.TrimSpace(string(out)), err)
	}
	return nil
}

// shortProjectDir is where a new delegation's worktrees go: wt/<project>-<name>,
// both parts cleaned into one path component. The project part is the
// repository part of its project name (owner/repo), at most 16 characters;
// the delegation's name is at most 20. The whole component stays within 40
// characters. Delegations recorded before this layout keep working: their
// records hold absolute paths.
func shortProjectDir(configDir, projectShort, name string) string {
	projectShort = capNamePart(sanitizeName(projectShort), 16)
	name = capNamePart(sanitizeName(name), 20)
	dir := projectShort + "-" + name
	return filepath.Join(configDir, "wt", dir)
}

// repoPartOfProjectName keeps the repository part of owner/repo; a project
// without an origin is already only the repository directory's name.
func repoPartOfProjectName(project string) string {
	if at := strings.LastIndex(project, "/"); at >= 0 {
		return project[at+1:]
	}
	return project
}

func capNamePart(name string, max int) string {
	if len(name) > max {
		name = strings.Trim(name[:max], "-._")
	}
	if name == "" {
		return fallbackName
	}
	return name
}

// freeProjectName picks the directory and the branch of a new project
// delegation: the branch keeps its timestamp name and must be free in every
// repository, the directory is the short one and gets a numbered suffix when
// something already sits there (an init that died before its record was
// written leaves one behind).
func freeProjectName(repos []string, dir, name string) (path, branch string, err error) {
	branch, err = freeBranchName(repos, name)
	if err != nil {
		return "", "", err
	}
	path, err = freeDir(dir)
	return path, branch, err
}

// freeBranchName advances the timestamp until the branch is free in every
// repository of the project.
func freeBranchName(repos []string, name string) (string, error) {
	start := now()
	for attempt := 0; attempt < maxNameAttempts; attempt++ {
		branch := branchPrefix + name + "-" + start.Add(time.Duration(attempt)*time.Second).Format(timestampLayout)
		taken := false
		for _, repo := range repos {
			if refExists(repo, "refs/heads/"+branch) {
				taken = true
				break
			}
		}
		if !taken {
			return branch, nil
		}
	}
	return "", fmt.Errorf("叫「%s」的委托工作区找不到空分支名：试了 %d 次后放弃", name, maxNameAttempts)
}

// freeDir walks suffixes -2, -3 … until one is free.
func freeDir(dir string) (string, error) {
	for attempt := 0; attempt < maxNameAttempts; attempt++ {
		path := dir
		if attempt > 0 {
			path = dir + "-" + strconv.Itoa(attempt+1)
		}
		if _, err := os.Lstat(path); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("查不了「%s」是否空着：%w", path, err)
		}
		return path, nil
	}
	return "", fmt.Errorf("叫「%s」的委托工作区找不到空目录：试了 %d 次后放弃", dir, maxNameAttempts)
}

// CheckRepos checks every worktree of a project delegation the way Check
// checks one.
func CheckRepos(repos []RepoTree) error {
	for _, r := range repos {
		t := r.Tree()
		if err := Check(&t); err != nil {
			return err
		}
	}
	return nil
}

// ProjectChangedFiles is ChangedFiles over the main worktree and the others,
// each path relative to the main worktree. A submodule's own entry in its
// parent (the moved pointer) is left out: the files below it are listed.
func ProjectChangedFiles(main string, repos []RepoTree) ([]string, error) {
	files, err := ChangedFiles(main)
	if err != nil {
		return nil, err
	}
	places := map[string]bool{}
	for _, r := range repos {
		places[r.Rel] = true
	}
	var out []string
	for _, f := range files {
		if !places[f] {
			out = append(out, f)
		}
	}
	for _, r := range repos {
		got, err := ChangedFiles(r.Path)
		if err != nil {
			return nil, err
		}
		for _, f := range got {
			rel := joinRel(r.Rel, f)
			if !places[rel] {
				out = append(out, rel)
			}
		}
	}
	sort.Strings(out)
	return slices.Compact(out), nil
}

// ProjectFingerprint is Fingerprint over the main worktree and the others.
func ProjectFingerprint(main string, repos []RepoTree) (string, error) {
	parts := []string{}
	sum, err := Fingerprint(main)
	if err != nil {
		return "", err
	}
	parts = append(parts, sum)
	for _, r := range repos {
		sum, err := Fingerprint(r.Path)
		if err != nil {
			return "", err
		}
		parts = append(parts, r.Rel+"="+sum)
	}
	return strings.Join(parts, ";"), nil
}

// onlySet is the names --only gave, nil when it gave none.
func onlySet(names []string) map[string]bool {
	var set map[string]bool
	for _, n := range names {
		for _, part := range strings.Split(n, ",") {
			if part = strings.TrimSpace(part); part != "" {
				if set == nil {
					set = map[string]bool{}
				}
				set[strings.Trim(part, "/")] = true
			}
		}
	}
	return set
}

// commonAncestor is the deepest directory every path lies in.
func commonAncestor(paths []string) string {
	common := filepath.Clean(paths[0])
	for _, p := range paths[1:] {
		p = filepath.Clean(p)
		for !within(common, p) {
			parent := filepath.Dir(common)
			if parent == common {
				break
			}
			common = parent
		}
	}
	return common
}

func within(dir, path string) bool {
	return path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator))
}

// relOrSelf is path relative to dir with slashes; "" when they are the same.
func relOrSelf(dir, path string) string {
	rel, err := filepath.Rel(dir, path)
	if err != nil || rel == "." {
		return ""
	}
	return filepath.ToSlash(rel)
}

func relSlash(from, to string) string {
	rel, err := filepath.Rel(from, to)
	if err != nil {
		return filepath.ToSlash(to)
	}
	return filepath.ToSlash(rel)
}

func joinRel(rel, path string) string {
	if rel == "." || rel == "" {
		return path
	}
	return rel + "/" + path
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
