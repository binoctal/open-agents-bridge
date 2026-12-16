package delegation

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// clock is the time of a scripted round.
type clock struct{ at time.Time }

func (c *clock) after(d time.Duration) { c.at = c.at.Add(d) }

func newTestStream(role, workspace string) (*eventStream, *clock, func() []Event) {
	start := time.Date(2026, 11, 29, 12, 0, 0, 0, time.Local)
	c := &clock{at: start}
	var events []Event
	stream := newEventStream(role, workspace, start, func(ev Event) { events = append(events, ev) })
	stream.now = func() time.Time { return c.at }
	return stream, c, func() []Event { return events }
}

const testWorkspace = "/home/nobody/delegate-open-agents"

func call(id, kind, status, command, path string) protocol.ToolCall {
	input := map[string]interface{}{}
	if command != "" {
		input["command"] = command
	}
	if path != "" {
		input["file_path"] = path
	}
	return protocol.ToolCall{ID: id, Name: kind, Kind: kind, Status: status, Input: input}
}

func lines(events []Event) []string {
	var out []string
	for _, ev := range events {
		if ev.Line != "" {
			out = append(out, ev.Line)
		}
	}
	return out
}

func TestEventLinesHaveTheDocumentedShape(t *testing.T) {
	stream, c, events := newTestStream(RoleImplementer, testWorkspace)
	stream.Header("dl-a1b2c3", 1, "glm-5.4", 30*time.Minute)
	role := RoleName(RoleImplementer)

	c.after(181 * time.Second) // 03:01
	stream.Text("先看一下现有路由的结构\n\n我先读一下现有的文件。")
	stream.ToolCall(call("t1", "read", "pending", "", testWorkspace+"/src/routes/machines.ts"))
	stream.ToolCall(call("t1", "read", "completed", "", ""))
	c.after(time.Second) // 03:02
	stream.ToolCall(call("t2", "edit", "pending", "", testWorkspace+"/src/lib/delegation-gate.ts"))
	stream.ToolCall(call("t2", "edit", "completed", "", ""))
	c.after(time.Second) // 03:03
	stream.ToolCall(call("t3", "execute", "pending", "npm run test -- delegation-gate", ""))
	stream.ToolCall(call("t3", "execute", "completed", "", ""))
	c.after(time.Second) // 03:04
	stream.ToolCall(call("t4", "execute", "pending", `git commit -m "feat: gate"`, ""))
	stream.Denied(protocol.PermissionRequest{ToolName: "Bash", Engine: "Bash", Kind: "execute",
		ToolInput: map[string]interface{}{"command": `git commit -m "feat: gate"`}}, "提交由主会话负责")
	stream.ToolCall(call("t4", "execute", "failed", "", ""))
	c.after(time.Second) // 03:05
	stream.Text("改动完成，测试全绿。\n")
	c.after(545 * time.Second) // 12:10
	stream.Foot(1, StatusCompleted)

	want := []string{
		"委托 dl-a1b2c3  第 1 轮  " + role + " glm-5.4    时限 30 分钟",
		"03:01 " + role + "  先看一下现有路由的结构",
		"03:01 读      src/routes/machines.ts",
		"03:02 改      src/lib/delegation-gate.ts",
		"03:03 跑      npm run test -- delegation-gate   通过",
		`03:04 被拒    git commit -m "feat: gate"   提交由主会话负责`,
		"03:05 " + role + "  改动完成，测试全绿。",
		"第 1 轮结束：完成，用时 12 分 10 秒",
	}
	got := lines(events())
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// The elapsed time counts from the start of the round.
	if off := events()[1].OffsetMs; off != 181_000 {
		t.Errorf("the second line is at %d ms, want 181000", off)
	}
	if recent := stream.Recent(); len(recent) != 8 || recent[0] != want[0] {
		t.Errorf("Recent: %v", recent)
	}
}

func TestOneLineFoldsEveryLineBreak(t *testing.T) {
	cases := []struct {
		text, want string
	}{
		{"甲\n乙", "甲\\n乙"},
		{"甲\r\n乙", "甲\\n乙"},
		{"甲\r乙", "甲\\n乙"},
	}
	for _, tc := range cases {
		if got := oneLine(tc.text); got != tc.want {
			t.Errorf("oneLine(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

func TestEventLinesPadTheTypeToEightColumns(t *testing.T) {
	for _, typ := range []string{EventRead, EventEdit, EventRun, EventDeny, RoleName(RoleImplementer), RoleName(RoleReviewer), RoleName(RoleAcceptor)} {
		if width := displayWidth(padType(typ)); width != typeColumns {
			t.Errorf("type %q takes %d columns, want %d", typ, width, typeColumns)
		}
	}
	for _, role := range DelegatedRoles {
		stream, _, events := newTestStream(role, testWorkspace)
		stream.Header("dl-a1b2c3", 1, "m", 5*time.Minute)
		if head := lines(events())[0]; !strings.HasPrefix(head, "委托 dl-a1b2c3  第 1 轮  "+RoleName(role)+" m ") {
			t.Errorf("header of the %s: %q", role, head)
		}
		stream.Foot(1, StatusRefused)
		if foot := lines(events())[1]; foot != "第 1 轮结束：已拒绝，用时 0 分 0 秒" {
			t.Errorf("footer: %q", foot)
		}
	}
	if HeartbeatLine("03:01 读      a.ts") != "仍在进行，最近：读      a.ts" || HeartbeatLine("第 1 轮结束") != "仍在进行，最近：第 1 轮结束" {
		t.Error("a heartbeat must repeat the last line without its own time")
	}
}

func TestAnswerLinesWaitTheirTurn(t *testing.T) {
	stream, c, events := newTestStream(RoleImplementer, testWorkspace)
	stream.Header("dl-a1b2c3", 1, "m", 5*time.Minute)
	c.after(10 * time.Second)
	stream.Text("第一段")
	stream.ToolCall(call("t1", "read", "completed", "", testWorkspace+"/a.ts")) // ends the block
	c.after(100 * time.Millisecond)
	stream.Text("第二段")
	stream.ToolCall(call("t2", "read", "completed", "", testWorkspace+"/b.ts"))
	if got := lines(events()); len(got) != 4 { // header, one answer line, two reads
		t.Fatalf("two answer lines went out within a second:\n%s", strings.Join(got, "\n"))
	}
	c.after(900 * time.Millisecond)
	stream.Tick()
	got := lines(events())
	if len(got) != 5 || !strings.Contains(got[4], "第二段") {
		t.Fatalf("the waiting line did not go out when its turn came:\n%s", strings.Join(got, "\n"))
	}
	if got[4] != "00:11 "+RoleName(RoleImplementer)+"  第二段" {
		t.Errorf("the waiting line: %q", got[4])
	}
	// A round's last answer is never dropped, however many lines queue up.
	stream.Text("末段")
	stream.Foot(1, StatusCompleted)
	if all := lines(events()); !strings.Contains(all[len(all)-2], "末段") {
		t.Errorf("the last answer was dropped:\n%s", strings.Join(all, "\n"))
	}
}

func TestAnswerLineIsCutToAHundredColumns(t *testing.T) {
	stream, _, events := newTestStream(RoleImplementer, testWorkspace)
	stream.Header("dl-a1b2c3", 1, "m", 5*time.Minute)
	stream.Text(strings.Repeat("长", 80) + "\n第二行不会被显示")
	stream.Foot(1, StatusCompleted)
	got := lines(events())
	last := got[len(got)-2]
	if !strings.HasSuffix(last, "…") {
		t.Fatalf("a long line is not marked: %q", last)
	}
	if width := displayWidth(strings.TrimSuffix(strings.TrimPrefix(last, "00:00 "), "…")) - typeColumns; width != MaxTextLineColumns {
		t.Errorf("the answer takes %d columns, want %d", width, MaxTextLineColumns)
	}
	ev := events()[1]
	if ev.Text != strings.Repeat("长", 80) {
		t.Errorf("the record keeps the first line of the block: %q", ev.Text)
	}
	if ev.Type != RoleName(RoleImplementer) {
		t.Errorf("the event type is %q, want the role's name", ev.Type)
	}
}

func TestEventLinesRepeatTheLastWhenNothingComes(t *testing.T) {
	old := HeartbeatAfter
	HeartbeatAfter = time.Second
	t.Cleanup(func() { HeartbeatAfter = old })
	stream, c, events := newTestStream(RoleReviewer, testWorkspace)
	stream.Header("dl-a1b2c3", 2, "m", 5*time.Minute)
	c.after(time.Second)
	stream.ToolCall(call("t1", "read", "completed", "", testWorkspace+"/a.ts"))
	if wait := stream.Tick(); wait != HeartbeatAfter {
		t.Fatalf("the next tick is in %v, want %v", wait, HeartbeatAfter)
	}
	c.after(500 * time.Millisecond)
	stream.Tick()
	if got := lines(events()); len(got) != 2 {
		t.Fatalf("a heartbeat came too early:\n%s", strings.Join(got, "\n"))
	}
	c.after(500 * time.Millisecond)
	stream.Tick()
	got := lines(events())
	if len(got) != 3 || got[2] != "00:02 仍在进行，最近：读      a.ts" {
		t.Fatalf("no heartbeat after the quiet spell:\n%s", strings.Join(got, "\n"))
	}
	c.after(2 * time.Second)
	stream.Tick()
	if got := lines(events()); len(got) != 4 || !strings.HasSuffix(got[3], "最近：读      a.ts") {
		t.Fatalf("the heartbeat repeats the last real event, not itself:\n%s", strings.Join(got, "\n"))
	}
	// A line that goes out restarts the quiet spell.
	stream.ToolCall(call("t2", "edit", "completed", "", testWorkspace+"/b.ts"))
	c.after(900 * time.Millisecond)
	stream.Tick()
	if got := lines(events()); len(got) != 5 {
		t.Fatalf("a heartbeat came right after a line:\n%s", strings.Join(got, "\n"))
	}
}

func TestALongCommandShowsBeforeItEnds(t *testing.T) {
	stream, c, events := newTestStream(RoleImplementer, testWorkspace)
	stream.Header("dl-a1b2c3", 1, "m", 30*time.Minute)
	stream.ToolCall(call("t1", "execute", "pending", "npm install", ""))
	if wait := stream.Tick(); wait != CommandGrace {
		t.Fatalf("the next tick is in %v, want the command grace %v", wait, CommandGrace)
	}
	c.after(CommandGrace - time.Millisecond)
	stream.Tick()
	if got := lines(events()); len(got) != 1 {
		t.Fatalf("the command line came before the grace:\n%s", strings.Join(got, "\n"))
	}
	c.after(time.Millisecond)
	stream.Tick()
	c.after(600 * time.Second)
	// The arguments of a streamed call can arrive with a later update.
	stream.ToolCall(protocol.ToolCall{ID: "t1", Kind: "execute", Status: "in_progress",
		Input: map[string]interface{}{"command": "npm install --no-audit"}})
	stream.ToolCall(call("t1", "execute", "failed", "", ""))
	want := []string{
		"00:02 跑      npm install",
		"10:02 跑      npm install --no-audit   失败",
	}
	got := lines(events())[1:]
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if last := events()[len(events())-1]; last.Command != "npm install --no-audit" || last.Outcome != outcomeFail {
		t.Errorf("the record of the command: %+v", last)
	}
}

func TestEachKindOfCallHasItsLine(t *testing.T) {
	workspace := testWorkspace
	cases := []struct {
		name  string
		calls []protocol.ToolCall
		want  []string
	}{
		{"读：读文件、搜索、抓取", []protocol.ToolCall{
			call("a", "read", "pending", "", workspace+"/src/a.ts"),
			call("a", "read", "completed", "", ""),
			{ID: "b", Kind: "search", Status: "completed", Name: "Grep: todo", Input: map[string]interface{}{"pattern": "TODO", "path": workspace + "/src"}},
			{ID: "c", Kind: "fetch", Status: "completed", Name: "WebFetch", Input: map[string]interface{}{"url": "https://example.invalid"}},
		}, []string{"00:00 读      src/a.ts", "00:00 读      src", "00:00 读      WebFetch"}},
		{"改：改成功只有一行，改失败再报一行", []protocol.ToolCall{
			call("a", "edit", "pending", "", workspace+"/src/a.ts"),
			call("a", "edit", "completed", "", ""),
			call("b", "edit", "pending", "", workspace+"/src/b.ts"),
			call("b", "edit", "failed", "", ""),
		}, []string{"00:00 改      src/a.ts", "00:00 改      src/b.ts", "00:00 改      src/b.ts   失败"}},
		{"工作区之外的路径保持原样", []protocol.ToolCall{
			call("a", "edit", "completed", "", "/etc/hosts"),
			call("b", "edit", "completed", "", workspace+"-other/c.ts"),
			call("c", "read", "completed", "", "relative/d.ts"),
		}, []string{"00:00 改      /etc/hosts", "00:00 改      " + workspace + "-other/c.ts", "00:00 读      relative/d.ts"}},
		{"没有分类的调用不出行", []protocol.ToolCall{
			{ID: "a", Kind: "think", Status: "completed", Name: "Thinking"},
			{ID: "b", Kind: "other", Status: "completed", Name: "Skill: delegate-task"},
			{ID: "c", Status: "completed", Name: "Something"},
		}, nil},
		{"多行命令折成一行", []protocol.ToolCall{
			call("a", "execute", "completed", "cat <<EOF\nhello\nEOF", ""),
		}, []string{`00:00 跑      cat <<EOF\nhello\nEOF   通过`}},
		{"一条消息就结束的命令按开始时间记", []protocol.ToolCall{
			call("a", "execute", "failed", "false", ""),
		}, []string{"00:00 跑      false   失败"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream, _, events := newTestStream(RoleImplementer, workspace)
			stream.Header("dl-a1b2c3", 1, "m", 5*time.Minute)
			for _, tc := range tc.calls {
				stream.ToolCall(tc)
			}
			stream.Foot(1, StatusCompleted)
			all := lines(events())
			if len(all) > 0 {
				all = all[1 : len(all)-1]
			}
			if strings.Join(all, "\n") != strings.Join(tc.want, "\n") {
				t.Fatalf("lines:\n%s\nwant:\n%s", strings.Join(all, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

func TestASymlinkedWorkspaceStillGivesRelativePaths(t *testing.T) {
	real := t.TempDir()
	if err := os.MkdirAll(filepath.Join(real, "src"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symbolic links are not available here: %v", err)
	}
	if got := relativeTo(link, filepath.Join(real, "src", "a.ts")); got != filepath.Join("src", "a.ts") {
		t.Errorf("path through the real directory: %q", got)
	}
}

func TestRecordsKeepTheSummaryOfACallAndNeverItsOutput(t *testing.T) {
	stream, _, events := newTestStream(RoleImplementer, testWorkspace)
	stream.Header("dl-a1b2c3", 1, "m", 5*time.Minute)
	stream.ToolCall(protocol.ToolCall{ID: "a", Kind: "execute", Status: "completed", Name: "Bash: npm test",
		Input:  map[string]interface{}{"command": "npm test", "description": "run the tests"},
		Result: "THIS IS THE OUTPUT OF THE COMMAND", Error: ""})
	allowed := protocol.PermissionRequest{Engine: "Bash", ToolName: "Bash: rm -rf dist", Kind: "execute",
		ToolInput: map[string]interface{}{"command": "rm -rf dist", "timeout": 120000}}
	stream.Allowed(allowed, "删除工作区里的构建产物")
	stream.Denied(protocol.PermissionRequest{Engine: "Edit", ToolName: "Edit /etc/hosts", Kind: "edit",
		ToolInput: map[string]interface{}{"file_path": "/etc/hosts", "new_string": "x"}}, "在工作区之外")
	all := events()
	for _, ev := range all {
		if strings.Contains(ev.Input, "THIS IS THE OUTPUT") {
			t.Errorf("the record holds a tool output: %+v", ev)
		}
	}
	first := all[1]
	if first.Tool != "Bash: npm test" || first.Command != "npm test" || first.Input != `command="npm test" description="run the tests"` || first.Outcome != outcomePass {
		t.Errorf("the summary of the call: %+v", first)
	}
	decision := all[2]
	if decision.Type != TypeDecision || decision.Line != "" || decision.Decision != DecisionAllow ||
		decision.Command != "rm -rf dist" || decision.Reason != "删除工作区里的构建产物" {
		t.Errorf("an allowed request is recorded without a line: %+v", decision)
	}
	denied := all[3]
	if denied.Type != EventDeny || denied.Decision != DecisionDeny || denied.Path != "/etc/hosts" ||
		denied.Line != "00:00 被拒    /etc/hosts   在工作区之外" || denied.Input != `file_path="/etc/hosts" new_string="x"` {
		t.Errorf("a refused request: %+v", denied)
	}
}

func TestARefusedCommandIsNotReportedTwice(t *testing.T) {
	stream, _, events := newTestStream(RoleImplementer, testWorkspace)
	req := protocol.PermissionRequest{Engine: "Bash", Kind: "execute", ToolInput: map[string]interface{}{"command": "git push"}}
	stream.ToolCall(call("a", "execute", "pending", "git push", ""))
	stream.Denied(req, "推送由主会话负责")
	// The engine then closes the call it never ran.
	stream.ToolCall(call("a", "execute", "failed", "", ""))
	// A different call that fails still says so.
	stream.ToolCall(call("b", "execute", "failed", "npm test", ""))
	want := []string{
		"00:00 被拒    git push   推送由主会话负责",
		"00:00 跑      npm test   失败",
	}
	if got := lines(events()); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
