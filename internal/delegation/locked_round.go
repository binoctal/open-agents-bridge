package delegation

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

// This file wires ADR 0018's authoritative round-end check into implementer
// rounds. The registry itself is read with locked.go; this file only keeps
// the round's snapshots, chooses candidate paths, and turns workspace facts
// into lockedTouched evidence and problems.

type lockedRepoState struct {
	rel         string
	worktree    string
	branch      string
	base        string
	source      string
	repoKey     string
	registry    string
	raw         []byte
	reg         *LockedRegistry
	loadErr     error
	readErr     error
	snapshotErr error
	released    map[string]bool
	// readFile and fileExists are nil in the ordinary worktree comparison.
	// A branch-tip comparison installs readers that answer from that commit,
	// so pins and indirect guards keep the same judgment after archiving.
	readFile   func(string) ([]byte, bool)
	fileExists func(string) bool
}

func (repo lockedRepoState) contentOf(rel string) ([]byte, bool) {
	if repo.readFile != nil {
		return repo.readFile(rel)
	}
	body, err := os.ReadFile(filepath.Join(repo.worktree, filepath.FromSlash(rel)))
	return body, err == nil
}

func (repo lockedRepoState) hasFile(rel string) bool {
	if repo.fileExists != nil {
		return repo.fileExists(rel)
	}
	info, err := os.Stat(filepath.Join(repo.worktree, filepath.FromSlash(rel)))
	return err == nil && info.Mode().IsRegular()
}

// compareLockedCandidates is a variable so the no-registry test can prove
// that the round-end check never starts a git comparison without candidates.
var compareLockedCandidates = workspace.CompareLockedCandidates

func lockedRegistryPath(source string) string {
	return filepath.Join(source, "docs", "decisions", "LOCKED.yaml")
}

func lockedSnapshotKey(delegationID, repoKey string) string {
	return delegationID + "/" + repoKey
}

// readLockedRepo reads the registry bytes first, so even an invalid registry
// can be fingerprinted, then parses through the strict loader. A missing
// registry is empty, not an error.
func readLockedRepo(repo *lockedRepoState) {
	repo.registry = lockedRegistryPath(repo.source)
	if repo.source == "" {
		repo.readErr = fmt.Errorf("登记表读不到：%s：委托记录没有源检出路径", repo.registry)
		repo.reg = &LockedRegistry{}
		return
	}
	if info, err := os.Stat(repo.source); err != nil || !info.IsDir() {
		if err == nil {
			err = errors.New("不是目录")
		}
		repo.readErr = fmt.Errorf("登记表读不到：%s：源检出 %s 不可读：%v", repo.registry, repo.source, err)
		repo.reg = &LockedRegistry{}
		return
	}
	raw, err := os.ReadFile(repo.registry)
	switch {
	case err == nil:
		repo.raw = raw
	case errors.Is(err, fs.ErrNotExist):
		repo.raw = nil
	default:
		repo.readErr = fmt.Errorf("登记表读不到：%s：%v", repo.registry, err)
		repo.reg = &LockedRegistry{}
		return
	}
	reg, err := LoadLockedRegistry(repo.source)
	if err != nil {
		repo.loadErr = fmt.Errorf("登记表解析失败：%s：%v", repo.registry, err)
		// Keep the raw bytes for the integrity snapshot even though there is
		// no usable list of decisions.
		repo.reg = &LockedRegistry{raw: raw}
		return
	}
	repo.reg = reg
}

// lockedReposOf names every repository whose source checkout can carry a
// locked-decisions registry for this delegation.
func lockedReposOf(d Delegation) []lockedRepoState {
	repos := []lockedRepoState{{
		rel: ".", worktree: d.Workspace, branch: d.Branch, base: d.BaseCommit,
		source: d.SourceRepo, repoKey: d.RepoKey,
	}}
	for _, repo := range d.Repos {
		repos = append(repos, lockedRepoState{
			rel: repo.Rel, worktree: repo.Path, branch: repo.Branch, base: repo.BaseCommit,
			source: repo.SourceRepo, repoKey: repo.RepoKey,
		})
	}
	return repos
}

func lockReleaseIDs(releases []LockRelease) map[string]bool {
	if len(releases) == 0 {
		return nil
	}
	ids := make(map[string]bool, len(releases))
	for _, release := range releases {
		ids[release.ID] = true
	}
	return ids
}

// lockedDecisionAssessment is the judgment of one registry entry against the
// complete candidate changes of one repository. Source is not part of the
// result contract; merge needs it to explain a refusal.
type lockedDecisionAssessment struct {
	touch         LockedTouch
	source        string
	guardModified bool
}

// lockedRepoAssessment is the shared round-end/merge judgment of one
// repository state. It contains no runner or command state: callers format
// its facts for their own reports.
type lockedRepoAssessment struct {
	missingBase bool
	compareErr  error
	decisions   []lockedDecisionAssessment
}

// assessLockedRepo turns an already read registry and repository state into
// touch and guard judgments. Read and parse errors stay on the state itself;
// they mean there is nothing safe to compare here.
func assessLockedRepo(repo lockedRepoState) lockedRepoAssessment {
	out := lockedRepoAssessment{}
	if repo.readErr != nil || repo.loadErr != nil || repo.reg == nil {
		return out
	}
	if !lockedHasCandidates(repo.reg) {
		return out
	}
	if strings.TrimSpace(repo.base) == "" {
		out.missingBase = true
		return out
	}
	changes, err := compareLockedCandidates(repo.worktree, repo.base, lockedCandidateInclude(repo.reg))
	if err != nil {
		out.compareErr = err
		return out
	}
	out.decisions = assessLockedChanges(repo, repo.reg, changes)
	return out
}

// prepareLocked caches every repository's registry at the start of a round
// that may change files. Errors are not refusals here: the authoritative
// round-end report must say precisely what was wrong rather than silence it.
func (r *runner) prepareLocked() {
	if r.req.Role != RoleImplementer || r.readOnly() {
		return
	}
	repos := lockedReposOf(r.d)
	r.lockedRepos = make([]lockedRepoState, 0, len(repos))
	configDir := ""
	if r.m != nil && r.m.opt.Store != nil {
		configDir = r.m.opt.Store.ConfigDir()
	}
	for _, repo := range repos {
		readLockedRepo(&repo)
		if configDir != "" {
			reg := repo.reg
			if reg == nil {
				reg = &LockedRegistry{}
			}
			// Snapshot exactly the bytes read above, including an invalid
			// registry. raw is private to this package, so the parsed value
			// need not be reconstructed.
			reg.raw = repo.raw
			if err := SnapshotLockedRegistry(configDir, lockedSnapshotKey(r.d.ID, repo.repoKey), reg); err != nil {
				repo.snapshotErr = err
			}
		}
		r.lockedRepos = append(r.lockedRepos, repo)
	}
}

// checkLocked is the authoritative round-end check. It runs for implementer
// rounds that may change files, including timed-out and failed rounds.
func (r *runner) checkLocked(status string) {
	if r.req.Role != RoleImplementer || r.readOnly() || status == StatusRefused {
		return
	}
	r.lockedTouched = nil
	r.lockedRegistryDetails = nil
	r.lockedGuardDetails = nil
	r.lockedTouchDetails = nil
	for _, start := range r.lockedRepos {
		r.checkLockedRepo(start)
	}
	// Presentation ranks block touches first. This ordering is evidence only;
	// the aggregate and order of Problems stay untouched.
	sortLockedTouchedBlockFirst(r.lockedTouched)
}

func sortLockedTouchedBlockFirst(touches []LockedTouch) {
	sort.SliceStable(touches, func(i, j int) bool {
		return touches[i].Mode == "block" && touches[j].Mode != "block"
	})
}

func (r *runner) checkLockedRepo(start lockedRepoState) {
	end := start
	end.loadErr, end.readErr, end.snapshotErr = nil, nil, nil
	readLockedRepo(&end)
	registryPath := end.registry
	if registryPath == "" {
		registryPath = start.registry
	}

	if start.readErr != nil {
		r.lockedRegistryDetails = append(r.lockedRegistryDetails, start.readErr.Error())
	}
	if end.readErr != nil && (start.readErr == nil || start.readErr.Error() != end.readErr.Error()) {
		r.lockedRegistryDetails = append(r.lockedRegistryDetails, end.readErr.Error())
	}
	if start.snapshotErr != nil {
		r.lockedRegistryDetails = append(r.lockedRegistryDetails,
			fmt.Sprintf("登记表快照缺失或对不上：%s：快照写不进去：%v", registryPath, start.snapshotErr))
	}

	if r.m != nil && r.m.opt.Store != nil && r.m.opt.Store.ConfigDir() != "" {
		reg := &LockedRegistry{raw: end.raw}
		if end.readErr != nil {
			reg.raw = start.raw
		}
		tampered, err := VerifyLockedSnapshot(r.m.opt.Store.ConfigDir(), lockedSnapshotKey(r.d.ID, start.repoKey), reg)
		switch {
		case err != nil:
			r.lockedRegistryDetails = append(r.lockedRegistryDetails,
				fmt.Sprintf("登记表快照缺失或对不上：%s：%v", registryPath, err))
		case tampered:
			if !lockedAuditChainCovers(r.m.opt.Store.ConfigDir(), start.repoKey, start.raw, reg.raw) {
				r.lockedRegistryDetails = append(r.lockedRegistryDetails,
					fmt.Sprintf("登记表被改：%s：本轮开始后的完整性快照对不上", registryPath))
			}
		}
	}

	if start.loadErr != nil {
		r.lockedRegistryDetails = append(r.lockedRegistryDetails, start.loadErr.Error())
	}
	if end.loadErr != nil && (start.loadErr == nil || start.loadErr.Error() != end.loadErr.Error()) {
		r.lockedRegistryDetails = append(r.lockedRegistryDetails, end.loadErr.Error())
	}
	if end.readErr != nil || end.loadErr != nil || end.reg == nil {
		return
	}
	end.released = lockReleaseIDs(r.d.LockReleases)
	assessment := assessLockedRepo(end)
	if assessment.missingBase {
		r.lockedGuardDetails = append(r.lockedGuardDetails,
			fmt.Sprintf("定案守门检查没能完成：%s：委托记录没有基线提交（不能证明守门文件没变，按被改处理）", start.worktree))
		return
	}
	if assessment.compareErr != nil {
		r.lockedGuardDetails = append(r.lockedGuardDetails,
			fmt.Sprintf("定案守门检查没能完成：%s：%v（不能证明守门文件没变，按被改处理）", start.worktree, assessment.compareErr))
		return
	}
	for _, item := range assessment.decisions {
		r.lockedTouched = append(r.lockedTouched, item.touch)
		if item.guardModified {
			r.lockedGuardDetails = append(r.lockedGuardDetails, lockedGuardDetail(item))
		} else {
			r.lockedTouchDetails = append(r.lockedTouchDetails, lockedTouchDetail(item))
		}
	}
}

func lockedHasCandidates(reg *LockedRegistry) bool {
	for _, d := range reg.Decisions {
		if d.Retired {
			continue
		}
		if len(d.Guards) > 0 || len(d.Paths) > 0 || len(d.Pins) > 0 {
			return true
		}
	}
	return false
}

// lockedCandidateInclude is intentionally broader than the final judgment:
// it selects guard/path/pin candidates plus the indirect guard families, so
// the comparison never hashes every file of the repository. Extra candidates
// cost a hash but do not by themselves count as touches.
func lockedCandidateInclude(reg *LockedRegistry) func(string) bool {
	var patterns []string
	pins := map[string]bool{}
	ancestors := map[string]bool{}
	hasGuards := false
	for _, d := range reg.Decisions {
		if d.Retired {
			continue
		}
		patterns = append(patterns, d.Guards...)
		patterns = append(patterns, d.Paths...)
		for _, pattern := range append(append([]string(nil), d.Guards...), d.Paths...) {
			// A gitlink stands on an ancestor directory of the paths inside it.
			// Select those directories too; otherwise a changed submodule pointer
			// would never become a comparison candidate.
			for dir := pathpkg.Dir(normalizeGlobPath(pattern)); dir != "." && dir != "/"; dir = pathpkg.Dir(dir) {
				ancestors[dir] = true
			}
		}
		if len(d.Guards) > 0 {
			hasGuards = true
		}
		for _, pin := range d.Pins {
			pins[normalizeGlobPath(pin.File)] = true
		}
	}
	if hasGuards {
		patterns = append(patterns,
			"**/package.json",
			"**/__snapshots__/**",
			"**/*.snap",
			"**/vitest.config.*",
			"**/jest.config.*",
			"**/*.setup.*",
			"**/setupTests.*",
		)
	}
	return func(path string) bool {
		normalized := normalizeGlobPath(path)
		return pins[normalized] || ancestors[normalized] || matchesAny(patterns, []string{path})
	}
}

func assessLockedChanges(repo lockedRepoState, reg *LockedRegistry, changes []workspace.LockedCandidateChange) []lockedDecisionAssessment {
	var out []lockedDecisionAssessment
	for _, d := range reg.Decisions {
		if d.Retired {
			continue
		}
		var direct, indirect, pathHits []workspace.LockedCandidateChange
		for _, change := range changes {
			switch {
			case matchesAny(d.Guards, []string{change.Path}) || lockedGitlinkPrefixHit(d.Guards, change):
				direct = append(direct, change)
			case lockedIndirectHit(d, repo, change.Path):
				indirect = append(indirect, change)
			}
			if matchesAny(d.Paths, []string{change.Path}) || lockedGitlinkPrefixHit(d.Paths, change) {
				pathHits = append(pathHits, change)
			}
		}
		pinFiles := lockedPinMisses(repo, d)
		if len(direct) == 0 && len(indirect) == 0 && len(pathHits) == 0 && len(pinFiles) == 0 {
			continue
		}
		pairedDirect, pureRename := lockedRenamePairing(direct, changes)

		files := map[string]bool{}
		for _, list := range [][]workspace.LockedCandidateChange{pairedDirect, indirect, pathHits} {
			for _, change := range list {
				files[lockedDisplayPath(repo.rel, change.Path)] = true
			}
		}
		for _, file := range pinFiles {
			files[lockedDisplayPath(repo.rel, file)] = true
		}
		list := make([]string, 0, len(files))
		for file := range files {
			list = append(list, file)
		}
		sort.Strings(list)
		unlocked := repo.released[d.ID]
		touch := LockedTouch{
			ID: d.ID, Decision: d.Decision, Files: list, Mode: d.Mode,
			Unlocked: unlocked, Indirect: len(indirect) > 0,
		}
		guardHit := len(direct) > 0 || len(indirect) > 0 || len(pinFiles) > 0
		renameOnly := pureRename && len(indirect) == 0 && len(pinFiles) == 0
		out = append(out, lockedDecisionAssessment{
			touch:         touch,
			source:        d.Source,
			guardModified: d.Mode == "block" && guardHit && !renameOnly && !unlocked,
		})
	}
	return out
}

func lockedGuardDetail(item lockedDecisionAssessment) string {
	return fmt.Sprintf("定案 %s 的守门文件被改：%s", orEmpty(item.touch.ID, "（无编号）"), strings.Join(item.touch.Files, "、"))
}

func lockedTouchDetail(item lockedDecisionAssessment) string {
	return fmt.Sprintf("定案 %s 被触及：%s", orEmpty(item.touch.ID, "（无编号）"), strings.Join(item.touch.Files, "、"))
}

func evaluateLockedChanges(repo lockedRepoState, reg *LockedRegistry, changes []workspace.LockedCandidateChange) ([]LockedTouch, []string, []string) {
	var touches []LockedTouch
	var guards []string
	var touchDetails []string
	for _, item := range assessLockedChanges(repo, reg, changes) {
		touches = append(touches, item.touch)
		if item.guardModified {
			guards = append(guards, lockedGuardDetail(item))
		} else {
			touchDetails = append(touchDetails, lockedTouchDetail(item))
		}
	}
	return touches, guards, touchDetails
}

func lockedPinMisses(repo lockedRepoState, d LockedDecision) []string {
	var out []string
	for _, pin := range d.Pins {
		rel, ok := lockedSafeRel(pin.File)
		if !ok {
			out = append(out, pin.File)
			continue
		}
		body, present := repo.contentOf(rel)
		if !present || !bytes.Contains(body, []byte(pin.Contains)) {
			out = append(out, pin.File)
		}
	}
	sort.Strings(out)
	return out
}

func lockedSafeRel(rel string) (string, bool) {
	clean := pathpkg.Clean(filepath.ToSlash(rel))
	if pathpkg.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	return clean, true
}

func lockedDisplayPath(rel, path string) string {
	if rel == "" || rel == "." {
		return filepath.ToSlash(path)
	}
	return pathpkg.Join(rel, path)
}

// lockedGitlinkPrefixHit implements the ADR's gitlink rule: when the changed
// path is a submodule pointer and stands on a directory prefix of a guard or
// governed path, everything under that pointer may have changed. That is
// evidence even though the concrete file inside the submodule is not in this
// repository's tree.
func lockedGitlinkPrefixHit(patterns []string, change workspace.LockedCandidateChange) bool {
	if change.Base.Mode != "160000" && change.Head.Mode != "160000" && change.Worktree.Mode != "160000" {
		return false
	}
	changed := normalizeGlobPath(change.Path)
	for _, pattern := range patterns {
		if strings.HasPrefix(normalizeGlobPath(pattern), changed+"/") {
			return true
		}
	}
	return false
}

func lockedIndirectHit(d LockedDecision, repo lockedRepoState, changed string) bool {
	changed = normalizeGlobPath(changed)
	for _, guard := range d.Guards {
		dir := lockedGuardDir(guard)
		if testDir, ok := lockedSnapshotTestDir(changed); ok && lockedGuardCoversDir(guard, testDir) {
			return true
		}
		if strings.HasSuffix(pathpkg.Base(changed), ".snap") && lockedGuardCoversDir(guard, pathpkg.Dir(changed)) {
			return true
		}
		// A deleted or newly added manifest cannot be found by statting the
		// worktree, but its own path already says which package root it is.
		if pathpkg.Base(changed) == "package.json" {
			packageDir := pathpkg.Dir(changed)
			if dir == packageDir || strings.HasPrefix(dir, packageDir+"/") {
				return true
			}
		}
		root := lockedPackageRoot(repo, dir)
		manifest := lockedJoinSlash(root, "package.json")
		if changed == manifest {
			return true
		}
		if pathpkg.Dir(changed) == root && lockedTestConfigName(pathpkg.Base(changed)) {
			return true
		}
	}
	return false
}

// lockedSnapshotTestDir maps a file under a __snapshots__ directory back to
// the test directory it belongs to.
func lockedSnapshotTestDir(changed string) (string, bool) {
	parts := strings.Split(normalizeGlobPath(changed), "/")
	for i, part := range parts {
		if part != "__snapshots__" {
			continue
		}
		if i == 0 {
			return ".", true
		}
		return pathpkg.Join(parts[:i]...), true
	}
	return "", false
}

// lockedGuardCoversDir answers whether a guard pattern can name a test file
// in dir. For a wildcard, replacing every "*" with one concrete letter gives
// one possible file name; the registry's glob syntax has no character classes
// or negation, so that is enough for this existential check.
func lockedGuardCoversDir(pattern, dir string) bool {
	normalized := normalizeGlobPath(pattern)
	dir = normalizeGlobPath(dir)
	if !strings.Contains(normalized, "*") {
		return pathpkg.Dir(normalized) == dir
	}
	name := strings.ReplaceAll(pathpkg.Base(normalized), "*", "x")
	if name == "" {
		name = "x"
	}
	return matchGlob(normalized, normalizeGlobPath(lockedJoinSlash(dir, name)))
}

func lockedGuardDir(pattern string) string {
	normalized := normalizeGlobPath(pattern)
	if !strings.Contains(normalized, "*") {
		return pathpkg.Dir(normalized)
	}
	parts := strings.Split(normalized, "/")
	prefix := []string{}
	for _, part := range parts {
		if strings.Contains(part, "*") {
			break
		}
		prefix = append(prefix, part)
	}
	if len(prefix) == 0 {
		return "."
	}
	// The last static component of a wildcard file pattern is usually its
	// directory only when the wildcard begins in the file name. Keeping the
	// whole static prefix is the conservative choice.
	return pathpkg.Clean(strings.Join(prefix, "/"))
}

func lockedPackageRoot(repo lockedRepoState, start string) string {
	start = normalizeGlobPath(start)
	for {
		if repo.hasFile(lockedJoinSlash(start, "package.json")) {
			return start
		}
		if start == "." {
			return "."
		}
		start = pathpkg.Dir(start)
	}
}

func lockedJoinSlash(dir, name string) string {
	if dir == "" || dir == "." {
		return name
	}
	return pathpkg.Join(dir, name)
}

func lockedTestConfigName(base string) bool {
	base = strings.ToLower(base)
	return strings.HasPrefix(base, "vitest.config.") || strings.HasPrefix(base, "jest.config.") ||
		strings.Contains(base, ".setup.") || strings.HasPrefix(base, "setuptests.")
}

// markOverturnRegistrationHints adds the "register this as a decision?"
// hint only to files no active registry entry covers. A registry that cannot
// be read or parsed is unknown and conservatively gets no hint.
func (r *runner) markOverturnRegistrationHints(files []workspace.OverturnFile) {
	if len(files) == 0 {
		return
	}
	states := map[string]lockedRepoState{}
	for _, repo := range lockedReposOf(r.d) {
		readLockedRepo(&repo)
		states[repo.rel] = repo
	}
	for i := range files {
		repo, ok := states[files[i].RepoRel]
		if !ok || repo.readErr != nil || repo.loadErr != nil || repo.reg == nil {
			continue
		}
		if !repo.reg.Covers(files[i].RepoPath) {
			files[i].RegisterHint = workspace.OverturnRegisterHint
		}
	}
}

// lockedRenamePairing pairs direct guard deletions with added files from the
// complete candidate comparison. The added side need not match the guard glob:
// a file renamed away from an exact guard path is still the same decision's
// evidence. The result is pure only when every direct change is one half of an
// unambiguous add/delete pair whose content is at least 95% similar. Any
// modification, type change, head-only change or ambiguous pairing fails
// closed and remains guard_modified.
func lockedRenamePairing(direct, all []workspace.LockedCandidateChange) ([]workspace.LockedCandidateChange, bool) {
	if len(direct) == 0 {
		return direct, false
	}
	paired := append([]workspace.LockedCandidateChange(nil), direct...)
	inDirect := map[string]bool{}
	type side struct {
		path  string
		state workspace.LockedFileState
	}
	var deleted, directAdded []side
	for _, change := range direct {
		inDirect[change.Path] = true
		final := change.Worktree
		switch {
		case change.Base.Present && !final.Present:
			deleted = append(deleted, side{change.Path, change.Base})
		case !change.Base.Present && final.Present:
			directAdded = append(directAdded, side{change.Path, final})
		default:
			return direct, false
		}
	}
	if len(deleted) == 0 {
		return direct, false
	}

	used := map[string]bool{}
	for _, old := range deleted {
		best, bestScore, ambiguous := -1, 0.0, false
		for i, candidate := range all {
			if used[candidate.Path] || candidate.Base.Present || !candidate.Worktree.Present {
				continue
			}
			if old.state.Mode != candidate.Worktree.Mode || old.state.Content == nil || candidate.Worktree.Content == nil {
				continue
			}
			score := lockedLineSimilarity(old.state.Content, candidate.Worktree.Content)
			if score > bestScore {
				best, bestScore, ambiguous = i, score, false
			} else if score == bestScore {
				ambiguous = true
			}
		}
		if best < 0 || bestScore < 0.95 || ambiguous {
			return direct, false
		}
		counterpart := all[best]
		used[counterpart.Path] = true
		if !inDirect[counterpart.Path] {
			paired = append(paired, counterpart)
		}
	}
	for _, added := range directAdded {
		if !used[added.path] {
			return direct, false
		}
	}
	return paired, true
}

func lockedLineSimilarity(a, b []byte) float64 {
	if bytes.Equal(a, b) {
		return 1
	}
	linesA := strings.Split(string(a), "\n")
	linesB := strings.Split(string(b), "\n")
	counts := map[string]int{}
	for _, line := range linesA {
		counts[line]++
	}
	common := 0
	for _, line := range linesB {
		if counts[line] > 0 {
			counts[line]--
			common++
		}
	}
	if len(linesA)+len(linesB) == 0 {
		return 1
	}
	return float64(2*common) / float64(len(linesA)+len(linesB))
}
