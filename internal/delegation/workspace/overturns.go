package workspace

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// DefaultOverturnTimeout is the total budget of one round's overturn
// evidence. A timeout never blocks the round; it becomes a note instead.
const DefaultOverturnTimeout = 10 * time.Second

// Bounds of the informational overturn evidence. They keep a large diff
// inside the result's byte budget; the evidence is a prompt to look, not a
// complete replacement for the diff.
const (
	MaxOverturnFiles         = 10
	MaxOverturnRangesPerFile = 5
	overturnRecentWindow     = 30 * 24 * time.Hour
)

// The exclusion tables of overturn evidence. They are deliberately data, so
// another generated file family is one row here rather than a change in the
// parser. "*.min.*" is a rule of its own because the extension is the last
// suffix while "min" sits in the middle of the name. The generated tables are
// intentionally broader than the two examples of ADR 0018: suffixes such as
// ".pb.go" and root output directories such as "out" and "coverage" are
// generated-file families too, not accidental additions.
var (
	overturnLockFileNames = []string{
		"package-lock.json",
		"pnpm-lock.yaml",
		"yarn.lock",
		"go.sum",
	}
	overturnGeneratedDirs = []string{
		"dist",
		"build",
		"out",
		"coverage",
	}
	overturnGeneratedSuffixes = []string{
		".pb.go",
		".gen.go",
		".generated.go",
		".generated.ts",
		".generated.tsx",
		".g.dart",
	}
)

// OverturnsEvidence is the third-batch overturn signal of ADR 0018. Files
// holds only deleted or changed lines whose blame at the delegation's base
// commit lands inside the recent window; Note holds why collection was
// incomplete or impossible. Neither is a problem and neither fails a round.
type OverturnsEvidence struct {
	Files     []OverturnFile `json:"files,omitempty"`
	Note      string         `json:"note,omitempty"`
	Truncated bool           `json:"truncated,omitempty"`
}

// OverturnFile is one file with recent overturned lines. Path is relative
// to the delegation's main worktree. RepoRel and RepoPath identify the
// repository and its own relative path for registry coverage; neither is
// part of the result JSON.
type OverturnFile struct {
	Path            string          `json:"path"`
	Ranges          []OverturnRange `json:"ranges"`
	RangesTruncated bool            `json:"rangesTruncated,omitempty"`
	RegisterHint    string          `json:"registerHint,omitempty"`
	RepoRel         string          `json:"-"`
	RepoPath        string          `json:"-"`
}

// OverturnRegisterHint is the exact prompt attached to an overturned file
// no active locked decision covers.
const OverturnRegisterHint = "要不要登记成定案？"

// OverturnRange is a run of adjacent lines that blame attributes to one
// recent source commit. Commit is abbreviated for display; Date is the
// author date in the commit's own timezone.
type OverturnRange struct {
	Start  int    `json:"start"`
	End    int    `json:"end"`
	Commit string `json:"commit"`
	Date   string `json:"date"`
}

type overturnRepoWork struct {
	rel  string
	dir  string
	base string
}

type overturnDeletedLine struct {
	path string
	line int
	text string
}

type overturnHunk struct {
	path  string
	minus []overturnDeletedLine
	plus  []string
}

type overturnBlameInfo struct {
	commit string
	when   time.Time
}

var overturnHunkHeader = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@`)

// ProjectOverturns collects overturn evidence over the main worktree and the
// other repositories of a project. The same context bounds the whole job;
// errors and timeouts are reported in Note and never returned as round errors.
func ProjectOverturns(main, base string, repos []RepoTree, timeout time.Duration) OverturnsEvidence {
	if timeout <= 0 {
		timeout = DefaultOverturnTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	work := []overturnRepoWork{{rel: ".", dir: main, base: base}}
	for _, repo := range repos {
		work = append(work, overturnRepoWork{rel: repo.Rel, dir: repo.Path, base: repo.BaseCommit})
	}
	var notes []string
	var all []OverturnFile
	for _, item := range work {
		if ctx.Err() != nil {
			break
		}
		files, err := overturnsInRepo(ctx, item.dir, item.base)
		for _, file := range files {
			file.RepoRel = item.rel
			file.RepoPath = file.Path
			file.Path = joinRel(item.rel, file.Path)
			all = append(all, file)
		}
		if err != nil && ctx.Err() == nil {
			where := item.rel
			if where == "." {
				where = "主仓库"
			}
			notes = append(notes, fmt.Sprintf("overturns 证据收集失败：%s：%v", where, err))
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Path < all[j].Path })
	out := OverturnsEvidence{}
	if len(all) > MaxOverturnFiles {
		out.Files = append([]OverturnFile(nil), all[:MaxOverturnFiles]...)
		out.Truncated = true
	} else {
		out.Files = all
	}
	if ctx.Err() != nil {
		notes = append(notes, fmt.Sprintf("overturns 证据收集超过 %d 秒总超时，结果可能不完整", int(timeout/time.Second)))
	}
	if out.Truncated {
		notes = append(notes, fmt.Sprintf("overturns 证据按上限截断，仅保留前 %d 个文件", MaxOverturnFiles))
	}
	out.Note = strings.Join(notes, "；")
	return out
}

// overturnsInRepo reads the base-to-worktree diff of one repository, blames
// its removed lines at the base commit, and keeps the recent ones. A blame
// failure of one file does not discard the evidence already collected.
func overturnsInRepo(ctx context.Context, dir, base string) ([]OverturnFile, error) {
	if strings.TrimSpace(base) == "" {
		return nil, nil
	}
	diff, err := gitRunContext(ctx, dir, "diff", "--no-ext-diff", "--no-color", "--no-renames", "--ignore-submodules", "--text", "-U0", base, "--")
	if err != nil {
		return nil, err
	}
	deleted := parseOverturnDiff(diff)
	paths := make([]string, 0, len(deleted))
	for path := range deleted {
		if !overturnExcluded(path) {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)

	var files []OverturnFile
	var firstErr error
	cutoff := time.Now().Add(-overturnRecentWindow)
	for _, path := range paths {
		if ctx.Err() != nil {
			return files, ctx.Err()
		}
		lines := uniqueSortedLines(deleted[path])
		if len(lines) == 0 {
			continue
		}
		var blamed []overturnSourceLine
		for _, span := range contiguousSpans(lines) {
			info, err := blameOverturnRange(ctx, dir, base, path, span[0], span[1])
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("%s：%w", path, err)
				}
				continue
			}
			for line, one := range info {
				if !one.when.Before(cutoff) {
					blamed = append(blamed, overturnSourceLine{line: line, commit: one.commit, date: one.when.Format("2006-01-02")})
				}
			}
		}
		ranges := mergeOverturnRanges(blamed)
		rangesTruncated := len(ranges) > MaxOverturnRangesPerFile
		if rangesTruncated {
			ranges = ranges[:MaxOverturnRangesPerFile]
		}
		if len(ranges) > 0 {
			files = append(files, OverturnFile{Path: filepath.ToSlash(path), Ranges: ranges, RangesTruncated: rangesTruncated})
		}
	}
	return files, firstErr
}

type overturnSourceLine struct {
	line   int
	commit string
	date   string
}

// parseOverturnDiff reads a -U0 diff and returns the deleted or replaced
// lines worth blaming. A removed line paired in the same hunk with an added
// line identical after removing all whitespace is formatting-only, as is a
// removed whitespace-only line; uncertain cases stay out of the evidence.
func parseOverturnDiff(diff string) map[string][]overturnDeletedLine {
	out := map[string][]overturnDeletedLine{}
	var path string
	var hunk *overturnHunk
	oldLine := 0
	flush := func() {
		if hunk == nil {
			return
		}
		plusCount := map[string]int{}
		for _, line := range hunk.plus {
			plusCount[withoutWhitespace(line)]++
		}
		for _, line := range hunk.minus {
			compact := withoutWhitespace(line.text)
			if compact == "" {
				continue
			}
			if plusCount[compact] > 0 {
				plusCount[compact]--
				continue
			}
			out[line.path] = append(out[line.path], line)
		}
		hunk = nil
	}
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			flush()
			path = diffPath(line)
		case strings.HasPrefix(line, "@@ "):
			flush()
			m := overturnHunkHeader.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			start, err := strconv.Atoi(m[1])
			if err != nil {
				continue
			}
			oldLine = start
			hunk = &overturnHunk{path: path}
		case hunk == nil:
		case strings.HasPrefix(line, "-"):
			hunk.minus = append(hunk.minus, overturnDeletedLine{path: hunk.path, line: oldLine, text: line[1:]})
			oldLine++
		case strings.HasPrefix(line, "+"):
			hunk.plus = append(hunk.plus, line[1:])
		case strings.HasPrefix(line, `\`):
		default:
			// -U0 should not carry context lines. If one appears anyway, it
			// still advances the base line number so later deletions keep
			// their blame positions.
			if line != "" {
				oldLine++
			}
		}
	}
	flush()
	return out
}

func withoutWhitespace(s string) string {
	var b strings.Builder
	for _, r := range s {
		if !unicode.IsSpace(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func uniqueSortedLines(lines []overturnDeletedLine) []int {
	seen := map[int]bool{}
	out := make([]int, 0, len(lines))
	for _, line := range lines {
		if line.line > 0 && !seen[line.line] {
			seen[line.line] = true
			out = append(out, line.line)
		}
	}
	sort.Ints(out)
	return out
}

func contiguousSpans(lines []int) [][2]int {
	var out [][2]int
	for _, line := range lines {
		if len(out) == 0 || line != out[len(out)-1][1]+1 {
			out = append(out, [2]int{line, line})
		} else {
			out[len(out)-1][1] = line
		}
	}
	return out
}

// blameOverturnRange blames one contiguous range at the base commit. The
// result is keyed by the line number in that base revision.
func blameOverturnRange(ctx context.Context, dir, base, path string, start, end int) (map[int]overturnBlameInfo, error) {
	out, err := gitRunContext(ctx, dir, "blame", "--no-progress", "--line-porcelain", "-L", fmt.Sprintf("%d,%d", start, end), base, "--", filepath.FromSlash(path))
	if err != nil {
		return nil, err
	}
	infos := map[int]overturnBlameInfo{}
	commit := ""
	lineNo := 0
	authorTime := int64(0)
	authorTZ := ""
	store := func() {
		if lineNo == 0 || commit == "" || authorTime == 0 {
			return
		}
		when := time.Unix(authorTime, 0).In(blameLocation(authorTZ))
		infos[lineNo] = overturnBlameInfo{commit: short(commit), when: when}
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && isHexCommit(strings.TrimPrefix(fields[0], "^")) {
			store()
			commit = strings.TrimPrefix(fields[0], "^")
			lineNo, _ = strconv.Atoi(fields[2])
			authorTime, authorTZ = 0, ""
			continue
		}
		if value, ok := strings.CutPrefix(line, "author-time "); ok {
			authorTime, _ = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			continue
		}
		if value, ok := strings.CutPrefix(line, "author-tz "); ok {
			authorTZ = strings.TrimSpace(value)
		}
	}
	store()
	return infos, nil
}

func isHexCommit(s string) bool {
	if len(s) < 40 {
		return false
	}
	for _, c := range s {
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' {
			continue
		}
		return false
	}
	return true
}

// blameLocation reads a timezone of the form +0800. An unreadable timezone
// falls back to UTC; the date remains stable and machine-readable.
func blameLocation(tz string) *time.Location {
	if len(tz) != 5 || tz[0] != '+' && tz[0] != '-' {
		return time.UTC
	}
	hours, err1 := strconv.Atoi(tz[1:3])
	minutes, err2 := strconv.Atoi(tz[3:5])
	if err1 != nil || err2 != nil || hours > 23 || minutes > 59 {
		return time.UTC
	}
	offset := hours*3600 + minutes*60
	if tz[0] == '-' {
		offset = -offset
	}
	return time.FixedZone(tz, offset)
}

func mergeOverturnRanges(lines []overturnSourceLine) []OverturnRange {
	sort.Slice(lines, func(i, j int) bool { return lines[i].line < lines[j].line })
	var out []OverturnRange
	for _, line := range lines {
		if len(out) == 0 || line.line != out[len(out)-1].End+1 || line.commit != out[len(out)-1].Commit || line.date != out[len(out)-1].Date {
			out = append(out, OverturnRange{Start: line.line, End: line.line, Commit: line.commit, Date: line.date})
		} else {
			out[len(out)-1].End = line.line
		}
	}
	return out
}

// overturnExcluded implements the generated-file and lock-file exclusion
// tables. Matching is case-insensitive on slash-separated repository paths.
func overturnExcluded(path string) bool {
	normalized := strings.ToLower(filepath.ToSlash(path))
	base := pathpkg.Base(normalized)
	for _, name := range overturnLockFileNames {
		if base == name {
			return true
		}
	}
	if strings.Contains(base, ".min.") {
		return true
	}
	for _, suffix := range overturnGeneratedSuffixes {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	dirPart := pathpkg.Dir(normalized)
	for _, generated := range overturnGeneratedDirs {
		if dirPart == generated || strings.HasPrefix(dirPart, generated+"/") {
			return true
		}
	}
	return false
}

// gitRunContext is gitRun with the caller's shared timeout.
func gitRunContext(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", dir}, args...)...)
	cmd.Env = append(gitEnv(), "GIT_OPTIONAL_LOCKS=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("git %s 失败：%s：%w", strings.Join(args, " "), strings.TrimSpace(stderr.String()), err)
	}
	return stdout.String(), nil
}
