package delegation

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// listMaxStages bounds the stages one delegation shows in the text; the
// earlier ones are counted, not drawn.
const listMaxStages = 8

// listMaxPlanLines bounds the non-empty lines of the project plan drawn in
// the text; the JSON keeps the whole text.
const listMaxPlanLines = 12

// ListResult is the answer of `delegate list`.
type ListResult struct {
	Command string `json:"command"`
	Status  string `json:"status"`
	// Project is the project of the command's directory; empty when the
	// directory is in no repository.
	Project string `json:"project"`
	// Plan is the commander plan of the project, whole and unshortened.
	Plan        string          `json:"plan"`
	Delegations []ListedProject `json:"delegations"`
	// Groups are the totals of the delegations by their group, in the order
	// each group first appears.
	Groups []ListGroup `json:"groups"`
	// Hidden counts the archived delegations left out (shown with --all).
	Hidden int `json:"hidden"`
	// ChangeOverlaps are the display-only intersections of changed files
	// between running delegations in the same source repositories (ADR 0018).
	ChangeOverlaps []ChangeOverlap `json:"changeOverlaps,omitempty"`
	// Text is the stage view, for a person; Line is one line, for a status
	// bar — empty when the project has no delegation.
	Text string `json:"text"`
	Line string `json:"line"`
	// ConfigNotice warns when the repository's local delegation
	// configuration file exists but cannot be used (ADR 0019): list never
	// pulls the cloud, but a file that would refuse every round is said
	// here too.
	ConfigNotice string `json:"configNotice,omitempty"`
	Next         string `json:"next"`
	Reason       string `json:"reason,omitempty"`
}

// ListGroup is how the delegations of one group stand.
type ListGroup struct {
	Name      string `json:"name"`
	Total     int    `json:"total"`
	Merged    int    `json:"merged"`
	Running   int    `json:"running"`
	Cancelled int    `json:"cancelled"`
}

// ListedProject is one delegation of the project, as stages.
type ListedProject struct {
	DelegationID string     `json:"delegationId"`
	Title        string     `json:"title"`
	Group        string     `json:"group"`
	Name         string     `json:"name"`
	CreatedAt    time.Time  `json:"createdAt"`
	ArchivedAt   *time.Time `json:"archivedAt,omitempty"`
	MergedAt     *time.Time `json:"mergedAt,omitempty"`
	// State is active (a round runs, waits or is queued), idle, merged or
	// archived.
	State  string      `json:"state"`
	Stages []ListStage `json:"stages"`
	// Problems are those of the round under way, or else of the latest one.
	Problems []Problem `json:"problems"`
	// LockReleases are the locked decisions released for this delegation
	// (ADR 0018).
	LockReleases []LockRelease `json:"lockReleases,omitempty"`
	// LockedMergedWarning is the post-merge locked-decision mark (ADR 0018).
	LockedMergedWarning string `json:"lockedMergedWarning,omitempty"`
	// LockedMergedNote says when the post-merge evidence cannot be recomputed.
	LockedMergedNote string `json:"lockedMergedNote,omitempty"`
	// Note says what the round under way waits for, when it waits.
	Note string `json:"note,omitempty"`

	// lockedTouched, testsTouched and details are the latest implementation
	// round's presentation evidence. They are deliberately not part of the
	// list JSON contract: the human text folds everything except block
	// touches into counts.
	lockedTouched []LockedTouch
	testsTouched  []TestTouch
	details       *ResultDetails
}

// ListStage is one round of a delegation.
type ListStage struct {
	Run       int     `json:"run"`
	Role      string  `json:"role"`
	Kind      string  `json:"kind"`
	Status    string  `json:"status"`
	Verdict   *string `json:"verdict,omitempty"`
	ElapsedMs int64   `json:"elapsedMs"`
	// Live marks the round that has not ended.
	Live bool `json:"live,omitempty"`
	// ResumeAt is when a round paused for the usage budget goes on.
	ResumeAt *time.Time `json:"resumeAt,omitempty"`
}

// States of a listed delegation.
const (
	ListStateActive   = "active"
	ListStateIdle     = "idle"
	ListStateMerged   = "merged"
	ListStateArchived = "archived"
)

// list answers `delegate list`: the delegations of the command's project,
// newest first. It reads records only — no model, no cloud — and takes a
// snapshot only of the delegations with a round under way.
func (e *Entry) list(_ context.Context, req EntryRequest, out replyWriter) {
	res := ListResult{Command: CmdList, Status: "ok", Delegations: []ListedProject{}, Groups: []ListGroup{}}
	dir := req.Cwd
	all, err := e.opt.Records.List()
	if err != nil && len(all) == 0 {
		res.Status, res.Reason = StatusFailed, "委托记录读不出来："+err.Error()
		res.Next = "检查 bridge 的日志"
		_ = out.result(res)
		return
	}
	sort.Slice(all, func(i, j int) bool { return all[i].CreatedAt.After(all[j].CreatedAt) })
	res.Project = projectForCommandDir(all, dir)
	if res.Project != "" {
		plan, found, err := ProjectPlanOf(e.opt.ConfigDir, res.Project)
		if err != nil {
			res.Status, res.Reason = StatusFailed, "计划记录读不出来："+err.Error()
			res.Next = "检查 bridge 的日志，或先用 delegate plan --clear 清掉损坏的计划"
			_ = out.result(res)
			return
		}
		if found {
			res.Plan = plan.Text
		}
	}
	visible := make([]Delegation, 0, len(all))
	for _, d := range all {
		if !belongsTo(d, res.Project, dir) {
			continue
		}
		if d.ArchivedAt != nil && !req.All {
			res.Hidden++
			continue
		}
		visible = append(visible, d)
		res.Delegations = append(res.Delegations, e.listed(d))
	}
	res.ChangeOverlaps = computeChangeOverlaps(e.opt.Records, visible)
	res.Groups = summarizeGroups(res.Delegations)
	// No cloud pull here — but a local file that would refuse every round
	// of this repository is read cheaply and said.
	if root := repoRootOf(dir); root != "" {
		if _, err := ReadLocalFile(root); err != nil {
			res.ConfigNotice = "本地委托配置不能用：" + err.Error()
		}
	}
	res.Text = listText(res)
	if res.ConfigNotice != "" {
		res.Text = "⚠ " + res.ConfigNotice + "\n" + res.Text
	}
	res.Line = listLine(res)
	switch {
	case res.Project == "":
		res.Next = "到项目的仓库目录里再运行 open-agents-bridge delegate list"
	case len(res.Delegations) == 0:
		res.Next = "这个项目没有进行中的委托"
	default:
		res.Next = "看某一个的细节：open-agents-bridge delegate status --id <编号>；跟着当前一轮：delegate log --id <编号> --follow"
	}
	_ = out.result(res)
}

// projectForCommandDir is the project a directory-scoped command acts on:
// the project of dir's repository, except inside a delegation's workspace,
// where the delegation's recorded project is the one a worktree name cannot
// carry. This is the project rule of list, shared by plan.
func projectForCommandDir(all []Delegation, dir string) string {
	if dir == "" {
		return ""
	}
	project := projectOf(dir)
	for _, d := range all {
		if insideWorkspace(d, dir) {
			if p := delegationProject(d); p != "" {
				project = p
			}
			break
		}
	}
	return project
}

// belongsTo says whether a delegation belongs to the project of dir: the same
// project name, or dir inside one of its worktrees.
func belongsTo(d Delegation, project, dir string) bool {
	if dir == "" {
		return false
	}
	if insideWorkspace(d, dir) {
		return true
	}
	return project != "" && delegationProject(d) == project
}

// insideWorkspace says whether dir is in one of the delegation's worktrees.
func insideWorkspace(d Delegation, dir string) bool {
	for _, root := range []string{d.Workspace, d.Root} {
		if root != "" && within(dir, root) {
			return true
		}
	}
	return false
}

func within(dir, root string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(dir))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// listed is one delegation as stages: its recorded rounds and, when one has
// not ended, that round.
func (e *Entry) listed(d Delegation) ListedProject {
	lockedMark := postmergeLockedMarkOf(d, e.opt.Records)
	lp := ListedProject{
		DelegationID: d.ID, Title: d.Title, Group: d.Group, Name: d.Name, CreatedAt: d.CreatedAt,
		ArchivedAt: d.ArchivedAt, MergedAt: d.MergedAt, LockReleases: d.LockReleases,
		LockedMergedWarning: lockedMark.Warning, LockedMergedNote: lockedMark.Note,
		Stages: []ListStage{}, Problems: []Problem{},
	}
	runs, _ := e.opt.Records.Runs(d.ID)
	recorded := map[int]bool{}
	latestImplementation := 0
	for _, run := range runs {
		recorded[run.Number] = true
		lp.Stages = append(lp.Stages, ListStage{
			Run: run.Number, Role: run.Role, Kind: runKind(run.Role, run.Explore, run.Readback),
			Status: run.Status, Verdict: run.Verdict, ElapsedMs: run.ElapsedMs, ResumeAt: run.ResumeAt,
		})
		if run.Role == RoleImplementer && !run.Explore && !run.Readback && run.Number > latestImplementation {
			latestImplementation = run.Number
			lp.lockedTouched = run.LockedTouched
			lp.testsTouched = run.TestsTouched
			lp.details = run.Details
		}
	}
	if len(runs) > 0 {
		lp.Problems = orEmptyProblems(runs[len(runs)-1].Problems)
	}
	if tk := e.opt.Rounds.Current(d.ID); tk != nil {
		live := ListStage{Run: tk.Number(), Role: tk.Role(), Kind: tk.Role(), Status: StatusQueued, Live: true}
		if snap, err := e.opt.Rounds.Snapshot(d.ID); err == nil {
			if c := snap.Current; c != nil && c.Run == tk.Number() {
				live.Status, live.ElapsedMs, live.ResumeAt = c.Status, c.ElapsedMs, c.ResumeAt
				lp.Note = c.Note
			} else if snap.Queued != "" {
				lp.Note = snap.Queued
			}
		}
		// A live round may already have a record (a paused one does); the
		// live view takes its place.
		if recorded[live.Run] {
			for i := range lp.Stages {
				if lp.Stages[i].Run == live.Run {
					live.Kind = lp.Stages[i].Kind
					lp.Stages[i] = live
				}
			}
		} else {
			lp.Stages = append(lp.Stages, live)
		}
		lp.Problems = []Problem{}
		if live.Status == StatusQuotaPaused {
			detail := "引擎额度用完，这一轮暂停"
			if live.ResumeAt != nil {
				detail += "，预计 " + clockOf(*live.ResumeAt) + " 恢复"
			}
			lp.Problems = append(lp.Problems, Problem{Kind: ProblemQuotaPaused, Detail: detail, Count: 1})
		}
	}
	switch {
	case d.ArchivedAt != nil:
		lp.State = ListStateArchived
	case liveStage(lp.Stages) != nil:
		lp.State = ListStateActive
	case d.MergedAt != nil:
		lp.State = ListStateMerged
	default:
		lp.State = ListStateIdle
	}
	return lp
}

// runKind names what a round was: an explore or readback round of the
// implementer is not an implementation.
func runKind(role string, explore, readback bool) string {
	switch {
	case explore:
		return "explore"
	case readback:
		return "readback"
	}
	return role
}

func liveStage(stages []ListStage) *ListStage {
	for i := range stages {
		if stages[i].Live {
			return &stages[i]
		}
	}
	return nil
}

// kindLabel is what a stage is called on screen.
func kindLabel(kind string) string {
	switch kind {
	case RoleImplementer:
		return "实现"
	case RoleReviewer:
		return "评审"
	case RoleAcceptor:
		return "验收"
	case "explore":
		return "探索"
	case "readback":
		return "复述"
	}
	return kind
}

// stageMark is how a stage ended, or where it is.
func stageMark(s ListStage) string {
	switch s.Status {
	case StatusRunning:
		return "●"
	case StatusQueued:
		return "○"
	case StatusQuotaPaused:
		return "⏸"
	case StatusCompleted:
		if s.Verdict != nil && *s.Verdict == VerdictFail {
			return "✗"
		}
		return "✓"
	case StatusCancelled:
		return "⊘"
	}
	return "✗"
}

// circled numbers the stages; past twenty it is the plain number.
func circled(n int) string {
	if n >= 1 && n <= 20 {
		return string(rune('①' + n - 1))
	}
	return "(" + strconv.Itoa(n) + ")"
}

// shortDuration is a duration as few characters as it can be read in.
func shortDuration(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d < time.Minute:
		return strconv.Itoa(int(d/time.Second)) + "秒"
	case d < time.Hour:
		return strconv.Itoa(int(d/time.Minute)) + "分"
	}
	return fmt.Sprintf("%d时%d分", int(d/time.Hour), int(d/time.Minute)%60)
}

func stageText(s ListStage) string {
	text := circled(s.Run) + " " + kindLabel(s.Kind) + " " + stageMark(s)
	switch {
	case s.Status == StatusQuotaPaused && s.ResumeAt != nil:
		text += " 至 " + clockOf(*s.ResumeAt)
	case s.Live && s.Status == StatusRunning:
		text += " " + shortDuration(s.ElapsedMs)
	case s.Verdict != nil && s.Kind == RoleAcceptor && *s.Verdict != VerdictUnknown:
		text += " " + *s.Verdict
	}
	return text
}

// stagesText is the stages of one delegation on one line, with what comes
// after them.
func stagesText(lp ListedProject) string {
	stages := lp.Stages
	var parts []string
	if len(stages) > listMaxStages {
		parts = append(parts, fmt.Sprintf("…前 %d 轮", len(stages)-listMaxStages))
		stages = stages[len(stages)-listMaxStages:]
	}
	for _, s := range stages {
		parts = append(parts, stageText(s))
	}
	switch {
	case len(lp.Stages) == 0:
		parts = append(parts, "还没开始第一轮")
	case lp.State == ListStateMerged:
		parts = append(parts, "已提交到委托分支")
	case lp.State == ListStateArchived:
		parts = append(parts, "已归档")
	case lp.State == ListStateIdle:
		if last := lp.Stages[len(lp.Stages)-1]; last.Kind == RoleAcceptor && last.Verdict != nil && *last.Verdict == VerdictPass {
			parts = append(parts, "待合并")
		} else {
			parts = append(parts, "等指挥者下一步")
		}
	}
	return strings.Join(parts, " → ")
}

func listTitle(lp ListedProject) string {
	if lp.Title != "" {
		return lp.Title
	}
	return lp.Name
}

// listGroupName is the group a delegation is listed under; one without a
// group is under 未分组.
func listGroupName(group string) string {
	if group == "" {
		return "未分组"
	}
	return group
}

// listStatus is the state word of one delegation in the list.
func listStatus(lp ListedProject) string {
	switch {
	case lp.State == ListStateActive:
		return "在跑"
	case lp.MergedAt != nil:
		if lp.ArchivedAt == nil {
			return "已合并（待归档）"
		}
		return "已合并"
	case len(lp.Stages) > 0 && lp.Stages[len(lp.Stages)-1].Status == StatusCancelled:
		return "已取消"
	}
	return "等指挥者"
}

// summarizeGroups counts the delegations of each group. The groups are in
// the order their newest delegation first appears in the list.
func summarizeGroups(delegations []ListedProject) []ListGroup {
	groups := []ListGroup{}
	index := map[string]int{}
	for _, lp := range delegations {
		name := listGroupName(lp.Group)
		at, ok := index[name]
		if !ok {
			at = len(groups)
			index[name] = at
			groups = append(groups, ListGroup{Name: name})
		}
		g := &groups[at]
		g.Total++
		switch {
		case lp.State == ListStateActive:
			g.Running++
		case lp.MergedAt != nil:
			g.Merged++
		case len(lp.Stages) > 0 && lp.Stages[len(lp.Stages)-1].Status == StatusCancelled:
			g.Cancelled++
		}
	}
	return groups
}

// lockReleasesText is the one visible line of a delegation's releases. The
// user's words are shortened for the list; the record keeps them whole.
func lockReleasesText(releases []LockRelease) string {
	parts := make([]string, 0, len(releases))
	for _, release := range releases {
		parts = append(parts, release.ID+"「"+truncateRunes(release.UserSaid, 30)+"」")
	}
	return strings.Join(parts, "、")
}

// listCounts counts the listed delegations for the summary line. A queued
// round is under way; a round waiting for its usage budget is counted apart.
func listCounts(delegations []ListedProject) (running, waiting, paused int) {
	for _, lp := range delegations {
		if lp.State == ListStateActive {
			if live := liveStage(lp.Stages); live != nil && live.Status == StatusQuotaPaused {
				paused++
			} else {
				running++
			}
			continue
		}
		if lp.State == ListStateIdle && listStatus(lp) == "等指挥者" {
			waiting++
		}
	}
	return running, waiting, paused
}

// listText is the stage view of a project, for a person.
func listText(res ListResult) string {
	var b strings.Builder
	project := res.Project
	if project == "" {
		project = "（不在仓库里）"
	}
	active := 0
	for _, lp := range res.Delegations {
		if lp.State == ListStateActive {
			active++
		}
	}
	fmt.Fprintf(&b, "项目 %s：%d 个委托，%d 个在跑", project, len(res.Delegations), active)
	if res.Hidden > 0 {
		fmt.Fprintf(&b, "（另有 %d 个已归档，--all 显示）", res.Hidden)
	}
	b.WriteString("\n")
	if res.Plan != "" {
		var lines []string
		for _, line := range strings.Split(res.Plan, "\n") {
			if strings.TrimSpace(line) != "" {
				lines = append(lines, line)
			}
		}
		if len(lines) > 0 {
			b.WriteString("计划：\n")
			shown := lines
			if len(shown) > listMaxPlanLines {
				shown = shown[:listMaxPlanLines]
			}
			for _, line := range shown {
				fmt.Fprintf(&b, "  %s\n", line)
			}
			if len(lines) > listMaxPlanLines {
				fmt.Fprintf(&b, "  …共 %d 行\n", len(lines))
			}
		}
	}
	groups := res.Groups
	if len(groups) == 0 && len(res.Delegations) > 0 {
		groups = summarizeGroups(res.Delegations)
	}
	for _, group := range groups {
		fmt.Fprintf(&b, "\n归属：%s（%d 个，已合并 %d，在跑 %d）\n", group.Name, group.Total, group.Merged, group.Running)
		for _, lp := range res.Delegations {
			if listGroupName(lp.Group) != group.Name {
				continue
			}
			fmt.Fprintf(&b, "%s  %s  状态：%s\n  %s\n", lp.DelegationID, listTitle(lp), listStatus(lp), stagesText(lp))
			if lp.LockedMergedWarning != "" {
				fmt.Fprintf(&b, "  %s\n", lp.LockedMergedWarning)
			}
			if lp.LockedMergedNote != "" {
				fmt.Fprintf(&b, "  %s\n", lp.LockedMergedNote)
			}
			if len(lp.LockReleases) > 0 {
				fmt.Fprintf(&b, "  已解除定案：%s\n", lockReleasesText(lp.LockReleases))
			}
			for _, line := range evidencePresentationLines(lp.lockedTouched, lp.testsTouched, lp.details) {
				fmt.Fprintf(&b, "  %s\n", line)
			}
			if lp.Note != "" {
				fmt.Fprintf(&b, "  等待：%s\n", lp.Note)
			}
			if len(lp.Problems) > 0 {
				details := make([]string, 0, len(lp.Problems))
				for _, p := range lp.Problems {
					details = append(details, p.Detail)
				}
				fmt.Fprintf(&b, "  遇到的问题：%s\n", strings.Join(details, "；"))
			}
		}
	}
	if len(res.ChangeOverlaps) > 0 {
		b.WriteString("\n改动交集（只提示，不阻塞）：\n")
		for _, overlap := range res.ChangeOverlaps {
			fmt.Fprintf(&b, "  %s\n", overlap.Line())
		}
	}
	running, waiting, paused := listCounts(res.Delegations)
	fmt.Fprintf(&b, "\n在跑 %d · 等指挥者 %d · 额度暂停 %d\n", running, waiting, paused)
	return strings.TrimRight(b.String(), "\n")
}

// evidencePresentationLines is the graded presentation of ADR 0018: every
// block touch gets a line of its own, while the informational signals are
// folded into one count line. None of this is a Problem.
func evidencePresentationLines(locked []LockedTouch, tests []TestTouch, details *ResultDetails) []string {
	var lines []string
	otherLocked := 0
	for _, touch := range locked {
		if touch.Mode != "block" {
			otherLocked++
			continue
		}
		id := touch.ID
		if id == "" {
			id = "（无编号）"
		}
		lines = append(lines, fmt.Sprintf("定案 %s（block）触及：%s", id, lockedFileList(touch.Files)))
	}

	assertionLines := 0
	for _, test := range tests {
		assertionLines += len(test.AssertionsChanged)
	}
	overturnFiles, overturnNotes, registrationHints := 0, 0, 0
	if details != nil {
		overturnFiles = len(details.Overturns.Files)
		if details.Overturns.Note != "" {
			overturnNotes = 1
		}
		for _, file := range details.Overturns.Files {
			if file.RegisterHint != "" {
				registrationHints++
			}
		}
	}
	var counts []string
	if otherLocked > 0 {
		counts = append(counts, fmt.Sprintf("其他定案触及 %d 条", otherLocked))
	}
	if len(tests) > 0 {
		counts = append(counts, fmt.Sprintf("测试文件 %d 个", len(tests)))
	}
	if assertionLines > 0 {
		counts = append(counts, fmt.Sprintf("断言行改动 %d 条", assertionLines))
	}
	if overturnFiles > 0 {
		counts = append(counts, fmt.Sprintf("近期推翻 %d 个文件", overturnFiles))
	}
	if registrationHints > 0 {
		counts = append(counts, fmt.Sprintf("要不要登记成定案 %d 个文件", registrationHints))
	}
	if overturnNotes > 0 {
		counts = append(counts, "推翻证据说明 1 条")
	}
	if len(counts) > 0 {
		lines = append(lines, "其余信号："+strings.Join(counts, " · "))
	}
	return lines
}

// listLine is the project on one line, for a status bar: the delegations
// under way, or how many there are when none is.
func listLine(res ListResult) string {
	if len(res.Delegations) == 0 {
		return ""
	}
	var active, warnings []string
	for _, lp := range res.Delegations {
		if lp.LockedMergedWarning != "" {
			warnings = append(warnings, lp.LockedMergedWarning)
		}
		if lp.State != ListStateActive {
			continue
		}
		s := liveStage(lp.Stages)
		item := truncateRunes(listTitle(lp), 12) + " " + circled(s.Run) + kindLabel(s.Kind) + stageMark(*s)
		switch {
		case s.Status == StatusRunning:
			item += shortDuration(s.ElapsedMs)
		case s.Status == StatusQuotaPaused && s.ResumeAt != nil:
			item += "至" + clockOf(*s.ResumeAt)
		}
		active = append(active, item)
	}
	if len(active) == 0 {
		line := fmt.Sprintf("委托 %d 个，无在跑", len(res.Delegations))
		if len(warnings) > 0 {
			line += " | " + strings.Join(warnings, " | ")
		}
		return line
	}
	return "委托 " + strings.Join(append(active, warnings...), " | ")
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
