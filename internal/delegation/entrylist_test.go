package delegation

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func askList(t *testing.T, er *entryRig, cwd string, all bool) ListResult {
	t.Helper()
	req := request(CmdList, "list-"+time.Now().Format("150405.000000000"), "")
	req.Cwd, req.All = cwd, all
	var res ListResult
	if err := json.Unmarshal(dialEntry(t, er.entry).ask(req), &res); err != nil {
		t.Fatal(err)
	}
	return res
}

// The stages of a delegation read in order, with what comes next.
func TestStagesText(t *testing.T) {
	pass, fail := VerdictPass, VerdictFail
	lp := ListedProject{State: ListStateIdle, Stages: []ListStage{
		{Run: 1, Kind: RoleImplementer, Status: StatusCompleted},
		{Run: 2, Kind: RoleReviewer, Status: StatusCompleted},
		{Run: 3, Kind: RoleAcceptor, Status: StatusCompleted, Verdict: &fail},
		{Run: 4, Kind: RoleImplementer, Status: StatusTimedOut},
		{Run: 5, Kind: RoleAcceptor, Status: StatusCompleted, Verdict: &pass},
	}}
	want := "① 实现 ✓ → ② 评审 ✓ → ③ 验收 ✗ FAIL → ④ 实现 ✗ → ⑤ 验收 ✓ PASS → 待合并"
	if got := stagesText(lp); got != want {
		t.Errorf("stages = %q\nwant     %q", got, want)
	}

	resume := time.Now().Add(time.Hour)
	lp = ListedProject{State: ListStateActive, Stages: []ListStage{
		{Run: 1, Kind: "readback", Status: StatusCompleted},
		{Run: 2, Kind: RoleImplementer, Status: StatusRunning, ElapsedMs: 185000, Live: true},
	}}
	if got := stagesText(lp); got != "① 复述 ✓ → ② 实现 ● 3分" {
		t.Errorf("active = %q", got)
	}
	lp.Stages[1] = ListStage{Run: 2, Kind: RoleImplementer, Status: StatusQuotaPaused, ResumeAt: &resume, Live: true}
	if got := stagesText(lp); got != "① 复述 ✓ → ② 实现 ⏸ 至 "+clockOf(resume) {
		t.Errorf("paused = %q", got)
	}

	if got := stagesText(ListedProject{State: ListStateIdle, Stages: []ListStage{}}); got != "还没开始第一轮" {
		t.Errorf("no rounds = %q", got)
	}

	// Past the cap the earlier stages are counted, not drawn.
	many := ListedProject{State: ListStateIdle}
	for i := 1; i <= listMaxStages+3; i++ {
		many.Stages = append(many.Stages, ListStage{Run: i, Kind: RoleImplementer, Status: StatusCompleted})
	}
	got := stagesText(many)
	if !strings.HasPrefix(got, "…前 3 轮 → ④ 实现") || strings.Count(got, "实现") != listMaxStages {
		t.Errorf("many = %q", got)
	}
}

// The status-bar line names the rounds under way, says how many delegations
// there are when none runs, and is empty for a project without any.
func TestListLine(t *testing.T) {
	if got := listLine(ListResult{}); got != "" {
		t.Errorf("no delegation = %q", got)
	}
	idle := ListedProject{Title: "空闲的", State: ListStateIdle}
	if got := listLine(ListResult{Delegations: []ListedProject{idle, idle}}); got != "委托 2 个，无在跑" {
		t.Errorf("none running = %q", got)
	}
	active := ListedProject{Title: "一个很长很长很长很长的标题啊", State: ListStateActive, Stages: []ListStage{
		{Run: 1, Kind: RoleImplementer, Status: StatusCompleted},
		{Run: 2, Kind: RoleReviewer, Status: StatusRunning, ElapsedMs: 61000, Live: true},
	}}
	queued := ListedProject{Name: "fix-login", State: ListStateActive, Stages: []ListStage{
		{Run: 1, Kind: RoleImplementer, Status: StatusQueued, Live: true},
	}}
	got := listLine(ListResult{Delegations: []ListedProject{active, idle, queued}})
	if got != "委托 一个很长很长很长很长的标… ②评审●1分 | fix-login ①实现○" {
		t.Errorf("line = %q", got)
	}
}

// list finds the delegations of the command's project without an id: from the
// source repository, from inside a workspace, and none from elsewhere.
// Archived ones show with --all only.
func TestListShowsTheProjectsDelegations(t *testing.T) {
	er := newEntryRig(t)
	er.plan(RoleImplementer, script("做完", "text 做完了"))
	assertStatus(t, er.wait(er.submit(RoleImplementer, "干活")), StatusCompleted)
	other := er.delegation("other")

	res := askList(t, er, er.repo, false)
	if res.Status != "ok" || res.Project == "" || len(res.Delegations) != 2 {
		t.Fatalf("from the source repository: %+v", res)
	}
	// Newest first: the one made last.
	if res.Delegations[0].DelegationID != other || res.Delegations[1].DelegationID != er.id {
		t.Errorf("order = %s, %s", res.Delegations[0].DelegationID, res.Delegations[1].DelegationID)
	}
	done := res.Delegations[1]
	if done.State != ListStateIdle || len(done.Stages) != 1 || done.Stages[0].Status != StatusCompleted ||
		done.Problems == nil || len(done.Problems) != 0 {
		t.Errorf("the finished one: %+v", done)
	}
	if !strings.Contains(res.Text, "① 实现 ✓ → 等指挥者下一步") || !strings.Contains(res.Text, "还没开始第一轮") {
		t.Errorf("text:\n%s", res.Text)
	}
	if res.Line != "委托 2 个，无在跑" {
		t.Errorf("line = %q", res.Line)
	}

	if inside := askList(t, er, er.tree.Path, false); len(inside.Delegations) != 2 {
		t.Errorf("from inside a workspace: %d delegations", len(inside.Delegations))
	}
	elsewhere := askList(t, er, t.TempDir(), false)
	if len(elsewhere.Delegations) != 0 || elsewhere.Line != "" {
		t.Errorf("from elsewhere: %+v", elsewhere)
	}

	d, err := er.store.Load(other)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	d.ArchivedAt = &now
	if err := er.store.Save(d); err != nil {
		t.Fatal(err)
	}
	if res := askList(t, er, er.repo, false); len(res.Delegations) != 1 || res.Hidden != 1 || !strings.Contains(res.Text, "1 个已归档") {
		t.Errorf("without --all: %d shown, %d hidden", len(res.Delegations), res.Hidden)
	}
	if res := askList(t, er, er.repo, true); len(res.Delegations) != 2 || res.Delegations[0].State != ListStateArchived {
		t.Errorf("with --all: %+v", res.Delegations)
	}
}

// list groups the delegations by what they belong to: the JSON carries the
// totals of every group, and the text has one section a group with a state
// word on every delegation.
func TestListGroupsDelegationsByTheirGroup(t *testing.T) {
	er := newEntryRig(t)
	now := time.Now()
	setRecord := func(id, title, group string, merged bool) {
		t.Helper()
		d, err := er.store.Load(id)
		if err != nil {
			t.Fatal(err)
		}
		d.Title, d.Group = title, group
		if merged {
			d.MergedAt = &now
		}
		if err := er.store.Save(d); err != nil {
			t.Fatal(err)
		}
	}
	mergedOne := er.id
	mergedTwo := er.delegation("merged-two")
	cancelledID := er.delegation("cancelled-one")
	runningID := er.delegation("running-one")
	setRecord(mergedOne, "合并一", "日志改进", true)
	setRecord(mergedTwo, "合并二", "日志改进", true)
	setRecord(cancelledID, "取消的", "修复登录", false)
	setRecord(runningID, "在跑的", "", false)
	if err := er.store.SaveRun(testRun(cancelledID, 1, RoleImplementer, StatusCancelled)); err != nil {
		t.Fatal(err)
	}

	er.plan(RoleImplementer, script("慢", "sleep 60000"))
	tk := er.submit(RoleImplementer, "慢 干活", func(req *Request) { req.DelegationID = runningID })
	er.waitFor("the round runs", func() bool { return er.m.Running(runningID) != 0 })
	defer func() {
		er.m.Cancel(runningID)
		er.wait(tk)
	}()

	res := askList(t, er, er.repo, false)
	if len(res.Delegations) != 4 {
		t.Fatalf("delegations = %+v, want 4", res.Delegations)
	}
	groups := map[string]ListGroup{}
	for _, group := range res.Groups {
		groups[group.Name] = group
	}
	for name, want := range map[string]ListGroup{
		"日志改进": {Name: "日志改进", Total: 2, Merged: 2},
		"修复登录": {Name: "修复登录", Total: 1, Cancelled: 1},
		"未分组":  {Name: "未分组", Total: 1, Running: 1},
	} {
		if got := groups[name]; got != want {
			t.Errorf("group %s = %+v, want %+v", name, got, want)
		}
	}
	byID := map[string]ListedProject{}
	for _, lp := range res.Delegations {
		byID[lp.DelegationID] = lp
	}
	for id, want := range map[string]string{mergedOne: "日志改进", mergedTwo: "日志改进", cancelledID: "修复登录", runningID: ""} {
		if got := byID[id].Group; got != want {
			t.Errorf("%s group = %q, want %q", id, got, want)
		}
	}
	for _, want := range []string{
		"归属：日志改进（2 个，已合并 2，在跑 0）",
		"归属：修复登录（1 个，已合并 0，在跑 0）",
		"归属：未分组（1 个，已合并 0，在跑 1）",
		mergedOne + "  合并一  状态：已合并（待归档）",
		mergedTwo + "  合并二  状态：已合并（待归档）",
		cancelledID + "  取消的  状态：已取消",
		runningID + "  在跑的  状态：在跑",
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("the text lacks %q:\n%s", want, res.Text)
		}
	}
}

// A delegation with released decisions shows them in the list, in the JSON
// whole and in the text shortened to one visible line.
func TestListShowsLockReleases(t *testing.T) {
	er := newEntryRig(t)
	d, err := er.store.Load(er.id)
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Repeat("原", 31) + "话"
	at := time.Now()
	d.LockReleases = []LockRelease{{ID: "D1", UserSaid: words, At: at}}
	if err := er.store.Save(d); err != nil {
		t.Fatal(err)
	}

	res := askList(t, er, er.repo, false)
	if len(res.Delegations) != 1 {
		t.Fatalf("delegations = %+v", res.Delegations)
	}
	lp := res.Delegations[0]
	if len(lp.LockReleases) != 1 || lp.LockReleases[0].ID != "D1" || lp.LockReleases[0].UserSaid != words {
		t.Fatalf("json lockReleases = %+v", lp.LockReleases)
	}
	short := strings.Repeat("原", 30) + "…"
	if !strings.Contains(res.Text, "  已解除定案：D1「"+short+"」") || strings.Contains(res.Text, words) {
		t.Fatalf("text does not show the shortened release:\n%s", res.Text)
	}
}

func TestListTextEndsWithTheStateCounts(t *testing.T) {
	queued := ListedProject{DelegationID: "dl-queued", Title: "排队的", State: ListStateActive, Stages: []ListStage{
		{Run: 1, Kind: RoleImplementer, Status: StatusQueued, Live: true},
	}}
	waiting := ListedProject{DelegationID: "dl-waiting", Title: "等待的", State: ListStateIdle, Stages: []ListStage{
		{Run: 1, Kind: RoleImplementer, Status: StatusCompleted},
	}}
	paused := ListedProject{DelegationID: "dl-paused", Title: "暂停的", State: ListStateActive, Stages: []ListStage{
		{Run: 1, Kind: RoleImplementer, Status: StatusQuotaPaused, Live: true},
	}}
	now := time.Now()
	merged := ListedProject{DelegationID: "dl-merged", Title: "合并的", State: ListStateMerged, MergedAt: &now}
	cancelled := ListedProject{DelegationID: "dl-cancelled", Title: "取消的", State: ListStateIdle, Stages: []ListStage{
		{Run: 1, Kind: RoleImplementer, Status: StatusCancelled},
	}}
	archived := ListedProject{DelegationID: "dl-archived", Title: "归档的", State: ListStateArchived, ArchivedAt: &now}
	text := listText(ListResult{Project: "acme/app", Delegations: []ListedProject{queued, waiting, paused, merged, cancelled, archived}})
	want := "在跑 1 · 等指挥者 1 · 额度暂停 1"
	if !strings.HasSuffix(text, want) {
		t.Errorf("the text does not end with %q:\n%s", want, text)
	}
}

func TestListStatusWords(t *testing.T) {
	now := time.Now()
	merged := ListedProject{MergedAt: &now}
	if got := listStatus(merged); got != "已合并（待归档）" {
		t.Errorf("merged unarchived = %q", got)
	}
	merged.ArchivedAt = &now
	if got := listStatus(merged); got != "已合并" {
		t.Errorf("merged archived = %q", got)
	}
	waiting := ListedProject{State: ListStateIdle, Stages: []ListStage{{Run: 1, Status: StatusCompleted}}}
	if got := listStatus(waiting); got != "等指挥者" {
		t.Errorf("waiting = %q", got)
	}
}

// The round under way is the live stage, with its time, and makes the
// delegation active in the line.
func TestListShowsTheRoundUnderWay(t *testing.T) {
	er := newEntryRig(t)
	er.plan(RoleImplementer, script("慢", "text 开始了", "sleep 60000"))
	tk := er.submit(RoleImplementer, "慢慢干")
	er.waitFor("the round runs", func() bool { return er.m.Running(er.id) != 0 })

	res := askList(t, er, er.repo, false)
	if len(res.Delegations) != 1 {
		t.Fatalf("delegations: %+v", res.Delegations)
	}
	lp := res.Delegations[0]
	live := liveStage(lp.Stages)
	if lp.State != ListStateActive || live == nil || live.Run != 1 || live.Status != StatusRunning {
		t.Fatalf("the round under way: %+v", lp)
	}
	if !strings.Contains(res.Text, "① 实现 ●") || !strings.Contains(res.Line, "①实现●") {
		t.Errorf("text %q, line %q", res.Text, res.Line)
	}
	er.m.Cancel(er.id)
	er.wait(tk)
}

// A relative cwd is refused as a wrong command line.
func TestListRefusesARelativeCwd(t *testing.T) {
	req := request(CmdList, "r1", "")
	req.Cwd = "relative/dir"
	if code, _ := req.problem(); code != ErrCodeBadRequest {
		t.Errorf("code = %q", code)
	}
	req.Cwd = ""
	if code, _ := req.problem(); code != "" {
		t.Errorf("no cwd: code = %q", code)
	}
}

// The command line prints the text by default, the JSON with --json, and the
// status-bar line with --line.
func TestListThroughTheCommandLine(t *testing.T) {
	er := newEntryRig(t)
	er.plan(RoleImplementer, script("做完", "text 做完了"))
	assertStatus(t, er.wait(er.submit(RoleImplementer, "干活")), StatusCompleted)

	cc := newClient(t, er)
	cc.Dir = er.repo
	if err := cc.Run(Call{Command: CmdList}); err != nil {
		t.Fatalf("text: %v (%s)", err, cc.errs.String())
	}
	if text := cc.out.String(); !strings.Contains(text, "① 实现 ✓") || strings.HasPrefix(strings.TrimSpace(text), "{") {
		t.Errorf("text:\n%s", text)
	}

	cc = newClient(t, er)
	cc.Dir = er.repo
	if err := cc.Run(Call{Command: CmdList, View: ViewJSON}); err != nil {
		t.Fatalf("json: %v", err)
	}
	var res ListResult
	if err := json.Unmarshal(cc.out.Bytes(), &res); err != nil || len(res.Delegations) != 1 {
		t.Errorf("json: %v %s", err, cc.out.String())
	}

	cc = newClient(t, er)
	cc.Dir = er.repo
	if err := cc.Run(Call{Command: CmdList, View: ViewLine}); err != nil {
		t.Fatalf("line: %v", err)
	}
	if got := strings.TrimSpace(cc.out.String()); got != "委托 1 个，无在跑" {
		t.Errorf("line = %q", got)
	}

	// Nothing to show from elsewhere: the line prints nothing at all.
	cc = newClient(t, er)
	if err := cc.Run(Call{Command: CmdList, View: ViewLine}); err != nil {
		t.Fatalf("line elsewhere: %v", err)
	}
	if cc.out.Len() != 0 {
		t.Errorf("line elsewhere = %q", cc.out.String())
	}
}

// The project plan follows the project line: short enough in full, past
// twelve non-empty lines shortened with a count, while the JSON keeps the
// original text whole.
func TestListShowsTheProjectPlan(t *testing.T) {
	er := newEntryRig(t)
	project := projectOf(er.repo)
	short := "先做计划命令\n再做授权记录"
	if _, err := SetProjectPlan(er.cfgDir, project, short); err != nil {
		t.Fatal(err)
	}
	res := askList(t, er, er.repo, false)
	if res.Plan != short {
		t.Fatalf("json plan = %q, want %q", res.Plan, short)
	}
	projectLine := strings.Index(res.Text, "项目 "+project+"：")
	planAt := strings.Index(res.Text, "计划：\n  先做计划命令\n  再做授权记录\n")
	groupAt := strings.Index(res.Text, "归属：")
	if projectLine < 0 || planAt < 0 || groupAt < 0 || !(projectLine < planAt && planAt < groupAt) {
		t.Fatalf("the short plan is not after the project line:\n%s", res.Text)
	}

	var lines []string
	for i := 1; i <= listMaxPlanLines+2; i++ {
		lines = append(lines, "第 "+strconv.Itoa(i)+" 行")
		if i == 2 {
			lines = append(lines, "", "   ")
		}
	}
	long := strings.Join(lines, "\n")
	if _, err := SetProjectPlan(er.cfgDir, project, long); err != nil {
		t.Fatal(err)
	}
	res = askList(t, er, er.repo, false)
	if res.Plan != long {
		t.Fatalf("the json plan was shortened or rewritten:\n%q", res.Plan)
	}
	if !strings.Contains(res.Text, "  第 12 行\n  …共 14 行\n") || strings.Contains(res.Text, "第 13 行") || strings.Contains(res.Text, "第 14 行") {
		t.Fatalf("the long plan is not shortened as counted:\n%s", res.Text)
	}
}

// A damaged plan is loud: list fails instead of silently leaving the plan
// block out.
func TestListFailsLoudlyWhenThePlanIsDamaged(t *testing.T) {
	er := newEntryRig(t)
	project := projectOf(er.repo)
	path := projectPlanPath(er.cfgDir, project)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := askList(t, er, er.repo, false)
	if res.Status != StatusFailed || !strings.Contains(res.Reason, "计划记录读不出来") {
		t.Fatalf("a damaged plan: %+v", res)
	}
}
