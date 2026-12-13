package delegation

import (
	"fmt"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
)

// LockedEvidence is the section the bridge puts after a message to the
// reviewer or acceptor: the locked decisions the latest implementation round
// touched. It is evidence only; who may approve overturning one stays with
// the user and the commander (ADR 0018).
func LockedEvidence(touches []LockedTouch) string {
	if len(touches) == 0 {
		return ""
	}
	ordered := append([]LockedTouch(nil), touches...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return lockedBlockUnresolved(ordered[i]) && !lockedBlockUnresolved(ordered[j])
	})

	var s strings.Builder
	s.WriteString("\n\n【" + SectionLockedTouched + "】\n")
	lines := len(ordered)
	if lines > lockedEvidenceMaxLines {
		lines = lockedEvidenceMaxLines
	}
	for _, touch := range ordered[:lines] {
		released := "未解除"
		if touch.Unlocked {
			released = "已解除"
		}
		fmt.Fprintf(&s, "%s「%s」（模式 %s，%s，涉及：%s）\n",
			touch.ID, touch.Decision, orEmpty(touch.Mode, "warn"), released, lockedFileList(touch.Files))
	}
	if len(ordered) > lines {
		fmt.Fprintf(&s, "另有 %d 条触及定案未逐条列出。\n", len(ordered)-lines)
	}
	s.WriteString("结论里对每个编号逐条写 `D1: 沿用` 或 `D1: 已批准`，缺了会标「未核对」。\n")
	return s.String()
}

func lockedBlockUnresolved(touch LockedTouch) bool {
	return touch.Mode == "block" && !touch.Unlocked
}

func lockedFileList(files []string) string {
	if len(files) == 0 {
		return "（无文件列表）"
	}
	if len(files) <= lockedFileListMax {
		return strings.Join(files, "、")
	}
	return strings.Join(files[:lockedFileListMax], "、") + fmt.Sprintf(" 等 %d 个", len(files))
}

const (
	lockedEvidenceMaxLines = 8
	lockedFileListMax      = 5
	lockedInjectMaxLines   = 5
	lockedIndexMax         = 10
	lockedIndexTitleRunes  = 20
)

type lockedBriefEntry struct {
	repo     lockedRepoState
	decision LockedDecision
}

func lockedBriefEntryKey(item lockedBriefEntry) string {
	return item.repo.repoKey + "\x00" + item.decision.ID
}

// LockedInjection is the section the bridge puts after an implementation
// brief: the active locked decisions whose paths or guards match a path the
// brief names. Registries that are absent or cannot be read contribute no
// entries and no error here; the round-end check reports those failures.
func LockedInjection(d Delegation, brief string) string {
	tokens := lockedBriefPathTokens(brief)
	repos := lockedReposOf(d)
	var active []lockedBriefEntry
	var selected []lockedBriefEntry
	for _, repo := range repos {
		readLockedRepo(&repo)
		if repo.readErr != nil || repo.loadErr != nil || repo.reg == nil {
			continue
		}
		for _, decision := range repo.reg.Decisions {
			if decision.Retired {
				continue
			}
			item := lockedBriefEntry{repo: repo, decision: decision}
			active = append(active, item)
			if lockedDecisionHitByBrief(decision, repo, tokens) {
				selected = append(selected, item)
			}
		}
	}
	if len(active) == 0 || len(tokens) == 0 {
		return ""
	}

	written := map[string]bool{}
	var s strings.Builder
	s.WriteString("\n\n【" + SectionLockedInject + "】\n")
	for i, item := range selected {
		if i == lockedInjectMaxLines {
			break
		}
		written[lockedBriefEntryKey(item)] = true
		d := item.decision
		fmt.Fprintf(&s, "%s「%s」（模式 %s；管辖：%s）\n",
			d.ID, clipRunesWithin(d.Decision, lockedDecisionMaxRunes), orEmpty(d.Mode, "warn"), lockedGovernedGlob(d))
	}

	var index []string
	for _, item := range active {
		if written[lockedBriefEntryKey(item)] {
			continue
		}
		index = append(index, item.decision.ID+" "+clipRunesWithin(item.decision.Decision, lockedIndexTitleRunes))
	}
	if len(index) > 0 {
		shown := index
		if len(shown) > lockedIndexMax {
			shown = shown[:lockedIndexMax]
		}
		s.WriteString("另有定案：" + strings.Join(shown, "；"))
		if len(index) > lockedIndexMax {
			fmt.Fprintf(&s, "；等 %d 条", len(index))
		}
		s.WriteString("\n")
	}
	return s.String()
}

func lockedGovernedGlob(d LockedDecision) string {
	if len(d.Paths) > 0 {
		return d.Paths[0]
	}
	if len(d.Guards) > 0 {
		return d.Guards[0]
	}
	return "（无 paths）"
}

// clipRunesWithin keeps the whole result within n runes, ellipsis included.
func clipRunesWithin(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	if n <= 1 {
		return string(r[:n])
	}
	return string(r[:n-1]) + "…"
}

func lockedDecisionHitByBrief(d LockedDecision, repo lockedRepoState, tokens []string) bool {
	if len(tokens) == 0 {
		return false
	}
	for _, token := range tokens {
		candidates := lockedTokenCandidates(token, repo)
		if matchesAny(d.Paths, candidates) || matchesAny(d.Guards, candidates) {
			return true
		}
	}
	return false
}

// lockedBriefPathTokens picks the path-looking words of a brief: a word with
// a slash, or one whose final name carries an extension. Markdown and prose
// punctuation at either end is not part of the path.
func lockedBriefPathTokens(brief string) []string {
	seen := map[string]bool{}
	var out []string
	for _, word := range strings.Fields(brief) {
		token := trimBriefToken(word)
		if token == "" || !looksLikeBriefPath(token) || seen[token] {
			continue
		}
		seen[token] = true
		out = append(out, token)
	}
	return out
}

func trimBriefToken(token string) string {
	const leftCut = "\"'`“”‘’()（）[]【】{}<>《》,，;；:：!！?？、|#*"
	const rightCut = "\"'`“”‘’()（）[]【】{}<>《》,，.。;；:：!！?？、|#*"
	return strings.TrimRight(strings.TrimLeft(strings.TrimSpace(token), leftCut), rightCut)
}

func looksLikeBriefPath(token string) bool {
	if strings.ContainsAny(token, `/\\`) {
		return true
	}
	base := pathpkg.Base(filepath.ToSlash(token))
	if strings.HasPrefix(base, ".") && len(base) > 1 {
		return true
	}
	ext := pathpkg.Ext(base)
	if len(ext) < 2 {
		return false
	}
	letter := false
	for _, r := range ext[1:] {
		switch {
		case unicode.IsLetter(r):
			letter = true
		case unicode.IsDigit(r) || r == '_' || r == '-':
		default:
			return false
		}
	}
	return letter
}

// lockedTokenCandidates reads a token as a path inside this repository. A
// relative token is matched as written and, for a submodule or sibling, also
// after the repository's place in the project layout is taken off. An
// absolute token only matches through the repository roots it sits under;
// left as one lowercased string it would make broad globs such as **/*.go hit
// paths of every other repository.
func lockedTokenCandidates(token string, repo lockedRepoState) []string {
	seen := map[string]bool{}
	var out []string
	add := func(path string) {
		path = normalizeGlobPath(path)
		if path == "." || path == "" || seen[path] {
			return
		}
		seen[path] = true
		out = append(out, path)
	}
	if filepath.IsAbs(token) {
		for _, root := range []string{repo.source, repo.worktree} {
			if rel, ok := lockedRelativeToRoot(token, root); ok {
				add(rel)
			}
		}
		return out
	}
	add(token)
	rel := normalizeGlobPath(repo.rel)
	if rel != "." {
		token = normalizeGlobPath(token)
		switch {
		case token == rel:
			add(".")
		case strings.HasPrefix(token, rel+"/"):
			add(strings.TrimPrefix(token, rel+"/"))
		}
	}
	return out
}

func lockedRelativeToRoot(token, root string) (string, bool) {
	if root == "" {
		return "", false
	}
	cleanToken := strings.ToLower(filepath.ToSlash(filepath.Clean(token)))
	cleanRoot := strings.ToLower(filepath.ToSlash(filepath.Clean(root)))
	if cleanToken == cleanRoot {
		return ".", true
	}
	prefix := strings.TrimSuffix(cleanRoot, "/") + "/"
	if strings.HasPrefix(cleanToken, prefix) {
		return strings.TrimPrefix(cleanToken, prefix), true
	}
	return "", false
}
