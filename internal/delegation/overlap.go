package delegation

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// OverlapDelegation is one side of a change overlap.
type OverlapDelegation struct {
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`
	Name  string `json:"name,omitempty"`
}

// ChangeOverlap is the intersection of the changed files of two running
// delegations in one source repository. It is display-only evidence: nothing
// gates or blocks on it.
type ChangeOverlap struct {
	First      OverlapDelegation `json:"first"`
	Second     OverlapDelegation `json:"second"`
	SourceRepo string            `json:"sourceRepo"`
	Files      []string          `json:"files"`
}

// Line is the one-line form shown by delegate list and status.
func (o ChangeOverlap) Line() string {
	return fmt.Sprintf("改动交集：%s × %s · %s：%s",
		overlapSideLabel(o.First), overlapSideLabel(o.Second), o.SourceRepo, strings.Join(o.Files, "、"))
}

func overlapSideLabel(side OverlapDelegation) string {
	name := side.Title
	if name == "" {
		name = side.Name
	}
	if name == "" {
		return side.ID
	}
	return side.ID + "「" + name + "」"
}

// overlapCandidate is a running delegation's changed files, grouped by the
// source repository they belong to.
type overlapCandidate struct {
	delegation Delegation
	bySource   map[string]map[string]bool
}

// computeChangeOverlaps compares the running delegations pairwise. The input
// order is the output order of the first delegation of each pair, so list's
// newest-first order stays stable.
func computeChangeOverlaps(store *Store, delegations []Delegation) []ChangeOverlap {
	if store == nil {
		return nil
	}
	candidates := make([]overlapCandidate, 0, len(delegations))
	for _, d := range delegations {
		if candidate, ok := runningOverlapCandidate(store, d); ok {
			candidates = append(candidates, candidate)
		}
	}
	var out []ChangeOverlap
	for i := 0; i < len(candidates); i++ {
		for j := i + 1; j < len(candidates); j++ {
			a, b := candidates[i], candidates[j]
			for _, source := range sharedSources(a.bySource, b.bySource) {
				files := intersectFileSets(a.bySource[source], b.bySource[source])
				if len(files) == 0 {
					continue
				}
				out = append(out, ChangeOverlap{
					First:      overlapSide(a.delegation),
					Second:     overlapSide(b.delegation),
					SourceRepo: source,
					Files:      files,
				})
			}
		}
	}
	return out
}

// changeOverlapsForDelegation returns the overlaps involving delegationID,
// with that delegation as the first side of every line. A damaged or missing
// record only means less evidence, never a failed command.
func changeOverlapsForDelegation(store *Store, delegationID string) []ChangeOverlap {
	if store == nil {
		return nil
	}
	all, _ := store.List()
	if len(all) == 0 {
		return nil
	}
	overlaps := computeChangeOverlaps(store, all)
	out := make([]ChangeOverlap, 0, len(overlaps))
	for _, overlap := range overlaps {
		switch delegationID {
		case overlap.First.ID:
			out = append(out, overlap)
		case overlap.Second.ID:
			overlap.First, overlap.Second = overlap.Second, overlap.First
			out = append(out, overlap)
		}
	}
	return out
}

// runningOverlapCandidate reads the delegation's rounds. The latest round
// decides whether the delegation runs; its complete absolute file list is the
// one of that round when present, and otherwise the latest earlier record
// that has one. The open record of a running round commonly has no file list
// until the round ends.
func runningOverlapCandidate(store *Store, d Delegation) (overlapCandidate, bool) {
	runs, err := store.Runs(d.ID)
	if err != nil || len(runs) == 0 {
		return overlapCandidate{}, false
	}
	latest := runs[len(runs)-1]
	if latest.Status != StatusRunning || latest.Finished {
		return overlapCandidate{}, false
	}
	files := latest.FilesChangedAbsolute
	if len(files) == 0 {
		for i := len(runs) - 1; i >= 0; i-- {
			if len(runs[i].FilesChangedAbsolute) > 0 {
				files = runs[i].FilesChangedAbsolute
				break
			}
		}
	}
	return overlapCandidate{delegation: d, bySource: changedFilesBySource(d, files)}, true
}

func overlapSide(d Delegation) OverlapDelegation {
	return OverlapDelegation{ID: d.ID, Title: d.Title, Name: d.Name}
}

// changedFilesBySource maps absolute changed paths back to paths relative to
// the repository they belong to, grouped by that repository's source. A
// submodule inside the main worktree wins over the main repository by having
// the longer worktree path.
func changedFilesBySource(d Delegation, files []string) map[string]map[string]bool {
	repos := d.AllRepos()
	sort.SliceStable(repos, func(i, j int) bool {
		return len(filepath.Clean(repos[i].Path)) > len(filepath.Clean(repos[j].Path))
	})
	out := map[string]map[string]bool{}
	for _, file := range files {
		if file == "" {
			continue
		}
		clean := filepath.Clean(file)
		for _, repo := range repos {
			if repo.Path == "" {
				continue
			}
			rel, err := filepath.Rel(filepath.Clean(repo.Path), clean)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			if rel == "." {
				break
			}
			source := repo.SourceRepo
			if source == "" {
				source = repo.Path
			}
			source = filepath.Clean(source)
			if out[source] == nil {
				out[source] = map[string]bool{}
			}
			out[source][filepath.ToSlash(rel)] = true
			break
		}
	}
	return out
}

func sharedSources(a, b map[string]map[string]bool) []string {
	var out []string
	for source := range a {
		if _, ok := b[source]; ok {
			out = append(out, source)
		}
	}
	sort.Strings(out)
	return out
}

func intersectFileSets(a, b map[string]bool) []string {
	out := make([]string, 0, min(len(a), len(b)))
	for file := range a {
		if b[file] {
			out = append(out, file)
		}
	}
	sort.Strings(out)
	return out
}
