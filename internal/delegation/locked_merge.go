package delegation

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// lockedMergeRepo is one repository's merge-time locked-decision judgment.
type lockedMergeRepo struct {
	state      lockedRepoState
	assessment lockedRepoAssessment
}

// lockedMergePrecheck is the answer of reading every registry again at merge
// time and applying the shared judgment before the first repository commits.
type lockedMergePrecheck struct {
	repos    []lockedMergeRepo
	releases map[string]LockRelease
}

func lockReleasesByID(releases []LockRelease) map[string]LockRelease {
	out := make(map[string]LockRelease, len(releases))
	for _, release := range releases {
		out[release.ID] = release
	}
	return out
}

func checkLockedMerge(d Delegation) lockedMergePrecheck {
	out := lockedMergePrecheck{releases: lockReleasesByID(d.LockReleases)}
	released := lockReleaseIDs(d.LockReleases)
	for _, repo := range lockedReposOf(d) {
		readLockedRepo(&repo)
		repo.released = released
		out.repos = append(out.repos, lockedMergeRepo{state: repo, assessment: assessLockedRepo(repo)})
	}
	return out
}

// snapshot is the merge-time record of every locked decision the precheck
// found touched. It is never nil: a successful merge with no touch still
// writes an empty snapshot, which is not the same as an old record without
// one.
func (p lockedMergePrecheck) snapshot() *MergedLockedSnapshot {
	touches := []LockedTouch{}
	for _, repo := range p.repos {
		for _, item := range repo.assessment.decisions {
			touches = append(touches, item.touch)
		}
	}
	return &MergedLockedSnapshot{Touches: touches}
}

func lockedDecisionHasCandidates(d LockedDecision) bool {
	return len(d.Guards) > 0 || len(d.Paths) > 0 || len(d.Pins) > 0
}

func lockedHasBlockCandidates(reg *LockedRegistry) bool {
	if reg == nil {
		return false
	}
	for _, d := range reg.Decisions {
		if !d.Retired && d.Mode == "block" && lockedDecisionHasCandidates(d) {
			return true
		}
	}
	return false
}

func lockedMergeRepoLabel(repo lockedRepoState) string {
	if repo.rel == "" || repo.rel == "." {
		return "主仓库"
	}
	return "仓库 " + repo.rel
}

// refusalReason itemizes everything that makes the merge unsafe. A decision
// line carries the evidence and the two ways forward required by ADR 0018;
// registry and comparison failures fail closed because they cannot prove the
// guard files are unchanged.
func (p lockedMergePrecheck) refusalReason() string {
	var lines []string
	for _, repo := range p.repos {
		label := lockedMergeRepoLabel(repo.state)
		if repo.state.readErr != nil {
			lines = append(lines, label+"："+repo.state.readErr.Error())
		}
		if repo.state.loadErr != nil {
			lines = append(lines, label+"："+repo.state.loadErr.Error())
		}
		if repo.assessment.missingBase && lockedHasBlockCandidates(repo.state.reg) {
			lines = append(lines, fmt.Sprintf("%s：委托记录没有基线提交，无法比对 block 定案（不能证明守门文件没变，按被改处理）", label))
		}
		if repo.assessment.compareErr != nil {
			lines = append(lines, fmt.Sprintf("%s：定案守门检查没能完成：%v（不能证明守门文件没变，按被改处理）", label, repo.assessment.compareErr))
		}
		for _, item := range repo.assessment.decisions {
			if !item.guardModified {
				continue
			}
			id := orEmpty(item.touch.ID, "（无编号）")
			lines = append(lines, fmt.Sprintf(
				"%s：定案 %s「%s」（source：%s）的守门文件被改：%s；向用户确认后运行 `delegate lock-release --decision %s --user-said \"<原话>\"`，或改掉对该文件的改动后再合并",
				label, id, item.touch.Decision, orEmpty(item.source, "（空）"), strings.Join(item.touch.Files, "、"), id))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "合并前定案检查未通过，没有提交任何仓库：\n- " + strings.Join(lines, "\n- ")
}

// commitMessage adds the ADR 0018 trailers when a released decision is still
// actually touched at merge time. Ids are deduplicated and sorted; without
// such a touch the caller's message is returned byte for byte.
func (p lockedMergePrecheck) commitMessage(message, delegationID string) string {
	ids := map[string]bool{}
	for _, repo := range p.repos {
		for _, item := range repo.assessment.decisions {
			if item.touch.Unlocked && item.touch.ID != "" {
				if _, ok := p.releases[item.touch.ID]; ok {
					ids[item.touch.ID] = true
				}
			}
		}
	}
	if len(ids) == 0 {
		return message
	}
	ordered := make([]string, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)

	var out strings.Builder
	out.WriteString(strings.TrimSpace(message))
	out.WriteString("\n\n")
	for i, id := range ordered {
		if i > 0 {
			out.WriteByte('\n')
		}
		fmt.Fprintf(&out, "Decision-Unlocked: %s \"%s\"", id, lockedMergeUserSaid(p.releases[id].UserSaid))
	}
	fmt.Fprintf(&out, "\nDelegation: %s", delegationID)
	return out.String()
}

func lockedMergeUserSaid(text string) string {
	text = strings.ReplaceAll(text, "\r\n", " ")
	text = strings.ReplaceAll(text, "\n", " ")
	text = strings.ReplaceAll(text, "\r", " ")
	text = strings.ReplaceAll(text, "\"", "'")
	if utf8.RuneCountInString(text) <= 80 {
		return text
	}
	runes := []rune(text)
	return string(runes[:80]) + "…"
}
