package delegation

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// The parts a round is built from, each on its own: the lines a person reads,
// what the store hides and cuts, the result that has to fit, and the small
// helpers of a round and of a job.

// utRunes is the length of a text in characters.
func utRunes(text string) int { return utf8.RuneCountInString(text) }

// utBody is a line without the clock that opens it.
func utBody(line string) string {
	if len(line) > 6 && line[2] == ':' && line[5] == ' ' {
		return line[6:]
	}
	return line
}

// utBodies are the lines of events without their clocks.
func utBodies(events []Event) []string {
	out := make([]string, 0, len(events))
	for _, ev := range events {
		if ev.Line != "" {
			out = append(out, utBody(ev.Line))
		}
	}
	return out
}

// utTexts are the free-text fields of an event, by name.
func utTexts(ev Event) map[string]string {
	return map[string]string{
		"command": ev.Command,
		"input":   ev.Input,
		"text":    ev.Text,
		"reason":  ev.Reason,
	}
}

// The lines a person reads on the command line are fixed text (design D20).
func TestUnitLinesHaveTheDocumentedShape(t *testing.T) {
	cases := []struct{ name, got, want string }{
		{"a probe that passed", ProbeLine(RoleImplementer, "glm-x", true), "探活    执行者 glm-x   通过"},
		{"a probe that failed", ProbeLine(RoleReviewer, "opus", false), "探活    评审者 opus   失败"},
		{"a reason on one line", ReasonLine("第一行\n第二行"), "原因    第一行\\n第二行"},
		{"the head of a round", HeadLine("dl-a1b2c3", 1, RoleImplementer, "glm-5.4", 30*time.Minute),
			"委托 dl-a1b2c3  第 1 轮  执行者 glm-5.4    时限 30 分钟"},
		{"the foot of a round", FootLine(1, StatusCompleted, 12*time.Minute+10*time.Second),
			"第 1 轮结束：完成，用时 12 分 10 秒"},
		{"the foot of a round that never ran", FootLine(2, StatusInterrupted, 0),
			"第 2 轮结束：中断，用时 0 分 0 秒"},
		{"a heartbeat with nothing to repeat", HeartbeatLine(""), "仍在进行"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, c.got, c.want)
		}
	}
}

// A round that ended before its configuration was read has no limit to show,
// and no model either.
func TestUnitHeadLineSaysWhenTheLimitIsUnknown(t *testing.T) {
	want := "委托 dl-a1b2c3  第 2 轮  评审者 " + unknownModel + "    时限未知"
	for _, timeout := range []time.Duration{0, -time.Minute} {
		if got := HeadLine("dl-a1b2c3", 2, RoleReviewer, unknownModel, timeout); got != want {
			t.Errorf("HeadLine(…, %v) = %q, want %q", timeout, got, want)
		}
	}
}

// A credential is closed wherever it shows up in an event, and free text is
// cut at its cap. The closing comes first: a value that the cap cuts through
// would otherwise leave its start in the record (spec: 记录与命令输出里 MUST NOT
// 出现任何凭据的值).
func TestUnitHideClosesCredentialsAndCutsFreeText(t *testing.T) {
	s := newTestStore(t)
	// A made-up value for the test; no real credential is involved.
	key := "ut-made-up-value-" + strings.Repeat("k", 30)
	s.SetRedactor(NewRedactor([]string{key}))
	long := strings.Repeat("字", MaxEventTextChars+50)

	got := s.Hide(Event{
		Type:     EventDeny,
		Tool:     "Bash",
		Path:     "here/" + key + ".env",
		Command:  "curl -H token=" + key + " " + long,
		Input:    long + " " + key,
		Text:     key + long,
		Outcome:  outcomeDeny,
		Reason:   "策略不允许：" + key + " " + long,
		Line:     "被拒    curl    策略不允许",
		Decision: DecisionDeny,
	})
	if got.Path != "here/"+HiddenMark+".env" {
		t.Errorf("path = %q, want the credential closed", got.Path)
	}
	if got.Tool != "Bash" || got.Outcome != outcomeDeny || got.Decision != DecisionDeny || got.Line != "被拒    curl    策略不允许" {
		t.Errorf("fields without the credential and under the cap were changed: %+v", got)
	}
	if !strings.HasPrefix(got.Command, "curl -H token="+HiddenMark) {
		t.Errorf("command = %q, want the credential closed where it stands", got.Command)
	}
	if !strings.HasPrefix(got.Text, HiddenMark) || !strings.HasPrefix(got.Reason, "策略不允许："+HiddenMark) {
		t.Errorf("text = %q, reason = %q; want the credential closed where it stands", got.Text, got.Reason)
	}
	if strings.Contains(got.Input, HiddenMark) {
		t.Errorf("input = %q; the credential lay beyond the cap and must simply be gone", got.Input)
	}
	for name, text := range utTexts(got) {
		if strings.Contains(text, key) {
			t.Errorf("%s keeps the credential", name)
		}
		if n := utRunes(text); n > MaxEventTextChars+utRunes(TruncatedMark) {
			t.Errorf("%s is %d characters, want at most %d", name, n, MaxEventTextChars+utRunes(TruncatedMark))
		}
	}

	// The cap falls inside the value: what lies before the cap must not stay.
	straddle := strings.Repeat("a", MaxEventTextChars-20) + key
	got = s.Hide(Event{
		Type:    RoleImplementer,
		Command: straddle + strings.Repeat("b", 100),
		Input:   straddle,
		Text:    straddle,
		Reason:  straddle,
	})
	for name, text := range utTexts(got) {
		if strings.Contains(text, key[:12]) {
			t.Errorf("%s keeps the start of a credential that the cap cut through: …%s", name, tail(text, 40))
		}
		if n := utRunes(text); n > MaxEventTextChars+utRunes(TruncatedMark) {
			t.Errorf("%s is %d characters, want at most %d", name, n, MaxEventTextChars+utRunes(TruncatedMark))
		}
	}
}

// What a result or a snapshot carries is closed as a whole, and its empty
// lists stay lists: a caller reads `[]`, never `null`.
func TestUnitHiddenClosesEveryTextOfAResultAndKeepsEmptyLists(t *testing.T) {
	// A made-up value for the test; no real credential is involved.
	key := "ut-made-up-value-" + strings.Repeat("z", 30)
	s := newTestStore(t)
	s.SetRedactor(NewRedactor([]string{key}))

	res := Result{
		DelegationID: "dl-a1b2c3", Run: 1, Role: RoleImplementer, Status: StatusFailed, Session: "fresh",
		FinalMessage: "做完了 " + key, FinalMessageTruncated: true,
		FilesChanged: []string{}, FilesChangedCount: 0,
		CommandsDenied: []DeniedCommand{{Command: "curl " + key, Reason: "策略：" + key}}, CommandsDeniedCount: 1,
		Reason:    "模型进程退出了（退出码 1）：" + key,
		Record:    "/records/" + key + "/runs/1-implementer.json",
		ElapsedMs: 1210,
	}
	got := Hidden(s, res)
	if blob := toJSON(t, got); strings.Contains(blob, key) {
		t.Errorf("the result keeps the credential: %s", blob)
	}
	if got.FinalMessage != "做完了 "+HiddenMark {
		t.Errorf("finalMessage = %q", got.FinalMessage)
	}
	if want := []DeniedCommand{{Command: "curl " + HiddenMark, Reason: "策略：" + HiddenMark}}; !reflect.DeepEqual(got.CommandsDenied, want) {
		t.Errorf("commandsDenied = %+v, want %+v", got.CommandsDenied, want)
	}
	if got.Reason != "模型进程退出了（退出码 1）："+HiddenMark || got.Record != "/records/"+HiddenMark+"/runs/1-implementer.json" {
		t.Errorf("reason = %q, record = %q", got.Reason, got.Record)
	}
	if got.FilesChanged == nil || len(got.FilesChanged) != 0 {
		t.Errorf("filesChanged = %#v, want an empty list", got.FilesChanged)
	}
	if got.Model != nil || got.AuthKind != nil || got.Usage != nil || got.Verdict != nil {
		t.Errorf("what was null came back as a value: %+v", got)
	}
	if got.Run != 1 || got.Role != RoleImplementer || got.Status != StatusFailed || got.FilesChangedCount != 0 ||
		got.CommandsDeniedCount != 1 || !got.FinalMessageTruncated || got.ElapsedMs != 1210 {
		t.Errorf("the rest of the result changed: %s", toJSON(t, got))
	}

	verdict := "PASS " + key
	snap := Snapshot{
		DelegationID: "dl-a1b2c3", Workspace: "/worktrees/" + key, Branch: "delegate/demo", RecordDir: "/records/dl-a1b2c3",
		Current:           &CurrentRound{Run: 1, Role: RoleImplementer, Status: StatusRunning, ElapsedMs: 40, LimitMs: 6000},
		RecentEvents:      []string{},
		FilesChanged:      []string{},
		FilesChangedCount: 0,
		CommandsDenied:    []DeniedCommand{{Command: key, Reason: key}},
		Rounds:            []RoundRow{{Run: 1, Role: RoleAcceptor, Status: StatusCompleted, Verdict: &verdict}},
	}
	gotSnap := Hidden(s, snap)
	if blob := toJSON(t, gotSnap); strings.Contains(blob, key) {
		t.Errorf("the snapshot keeps the credential: %s", blob)
	}
	if gotSnap.Workspace != "/worktrees/"+HiddenMark {
		t.Errorf("workspace = %q", gotSnap.Workspace)
	}
	if want := []DeniedCommand{{Command: HiddenMark, Reason: HiddenMark}}; !reflect.DeepEqual(gotSnap.CommandsDenied, want) {
		t.Errorf("commandsDenied = %+v, want %+v", gotSnap.CommandsDenied, want)
	}
	if gotSnap.Rounds[0].Verdict == nil || *gotSnap.Rounds[0].Verdict != "PASS "+HiddenMark {
		t.Errorf("verdict = %v, want the credential closed", gotSnap.Rounds[0].Verdict)
	}
	if gotSnap.Current == nil || gotSnap.Current.Run != 1 || gotSnap.Current.LimitMs != 6000 {
		t.Errorf("current = %+v", gotSnap.Current)
	}
	if gotSnap.RecentEvents == nil || len(gotSnap.RecentEvents) != 0 || gotSnap.FilesChanged == nil || len(gotSnap.FilesChanged) != 0 {
		t.Errorf("an empty list became null: recentEvents %#v, filesChanged %#v", gotSnap.RecentEvents, gotSnap.FilesChanged)
	}

	run := Hidden(s, Run{
		DelegationID: "dl-a1b2c3", Number: 2, Role: RoleReviewer, Status: StatusQueued, RequestID: key,
		FilesChanged: []string{}, CommandsDenied: []DeniedCommand{},
	})
	if run.RequestID != HiddenMark {
		t.Errorf("requestId = %q", run.RequestID)
	}
	if run.AuthKind != nil || run.StartedAt != nil || run.EndedAt != nil || run.Usage != nil || run.Verdict != nil {
		t.Errorf("what was null came back as a value: %+v", run)
	}
	if run.FilesChanged == nil || len(run.FilesChanged) != 0 || run.CommandsDenied == nil || len(run.CommandsDenied) != 0 {
		t.Errorf("an empty list became null: filesChanged %#v, commandsDenied %#v", run.FilesChanged, run.CommandsDenied)
	}

	// Without credentials to hide a result comes back exactly as it went in.
	if same := Hidden(newTestStore(t), res); !reflect.DeepEqual(same, res) {
		t.Errorf("a result without a redactor came back changed:\n got %s\nwant %s", toJSON(t, same), toJSON(t, res))
	}
}

// utPaths is a list of changed files whose paths take real room.
func utPaths(n int) []string {
	files := make([]string, n)
	for i := range files {
		files[i] = fmt.Sprintf("packages/service-%03d/src/components/deeply/nested/directory/feature/and-another-level/VeryLongFeatureNameNumber%03d.tsx", i, i)
	}
	return files
}

// utDenied is a list of refused commands, each with a reason of the length.
func utDenied(n, reasonRunes int) []DeniedCommand {
	out := make([]DeniedCommand, n)
	for i := range out {
		out[i] = DeniedCommand{Command: fmt.Sprintf("cmd-%03d", i), Reason: strings.Repeat("因", reasonRunes)}
	}
	return out
}

// utFit runs fitResult and fails the test when it does not return: a result
// that cannot be made to fit must still come back, or its round never ends.
func utFit(t *testing.T, res Result) Result {
	t.Helper()
	before := len(toJSON(t, res))
	done := make(chan Result, 1)
	go func() { done <- fitResult(res) }()
	select {
	case got := <-done:
		return got
	case <-time.After(5 * time.Second):
		t.Fatalf("fitResult did not return within 5s for a result of %d bytes", before)
		return Result{}
	}
}

// utSize is the size of a result as a caller reads it.
func utSize(t *testing.T, res Result) int {
	t.Helper()
	return len(toJSON(t, res))
}

// A result stays within MaxResultBytes (design D7), whatever went into it:
// what was cut is marked and the true counts stay.
func TestUnitFitResultKeepsAResultWithinTheCap(t *testing.T) {
	small := Result{
		DelegationID: "dl-a1b2c3", Run: 1, Role: RoleImplementer, Status: StatusCompleted, Session: "fresh",
		FinalMessage: "做完了", FilesChanged: []string{"src/a.ts"}, FilesChangedCount: 1,
		CommandsDenied: []DeniedCommand{}, Record: "/records/dl-a1b2c3/runs/1-implementer.json", ElapsedMs: 1210,
	}
	if got := utFit(t, small); !reflect.DeepEqual(got, small) {
		t.Errorf("a result that fits was changed:\n got %s\nwant %s", toJSON(t, got), toJSON(t, small))
	}

	t.Run("a long answer beside a file list", func(t *testing.T) {
		res := small
		res.FinalMessage = strings.Repeat("答", MaxFinalMessageChars)
		res.FilesChanged, res.FilesChangedCount = utPaths(60), 60
		if utSize(t, res) <= MaxResultBytes {
			t.Fatalf("the fixture is %d bytes, want more than %d", utSize(t, res), MaxResultBytes)
		}
		got := utFit(t, res)
		if utSize(t, got) > MaxResultBytes {
			t.Errorf("the result is %d bytes, want at most %d", utSize(t, got), MaxResultBytes)
		}
		if !got.FinalMessageTruncated || utRunes(got.FinalMessage) >= MaxFinalMessageChars {
			t.Errorf("the answer was not cut and marked: %d characters, truncated %v", utRunes(got.FinalMessage), got.FinalMessageTruncated)
		}
		if got.FinalMessageTruncated && !strings.HasSuffix(got.FinalMessage, TruncatedMark) && got.FinalMessage != "" {
			t.Errorf("a cut answer does not say so: …%s", tail(got.FinalMessage, 20))
		}
		if got.FilesChangedTruncated || !reflect.DeepEqual(got.FilesChanged, res.FilesChanged) || got.FilesChangedCount != 60 {
			t.Errorf("the files were cut although cutting the answer was enough: %d of %d, truncated %v",
				len(got.FilesChanged), got.FilesChangedCount, got.FilesChangedTruncated)
		}
	})

	t.Run("too many files", func(t *testing.T) {
		res := small
		res.FinalMessage = ""
		res.FilesChanged, res.FilesChangedCount = utPaths(MaxFilesChanged), MaxFilesChanged
		if utSize(t, res) <= MaxResultBytes {
			t.Fatalf("the fixture is %d bytes, want more than %d", utSize(t, res), MaxResultBytes)
		}
		got := utFit(t, res)
		if utSize(t, got) > MaxResultBytes {
			t.Errorf("the result is %d bytes, want at most %d", utSize(t, got), MaxResultBytes)
		}
		if !got.FilesChangedTruncated || len(got.FilesChanged) >= MaxFilesChanged {
			t.Errorf("filesChanged has %d of %d entries, truncated %v", len(got.FilesChanged), MaxFilesChanged, got.FilesChangedTruncated)
		}
		if got.FilesChangedCount != MaxFilesChanged {
			t.Errorf("filesChangedCount = %d, want the true count %d", got.FilesChangedCount, MaxFilesChanged)
		}
		if !reflect.DeepEqual(got.FilesChanged, res.FilesChanged[:len(got.FilesChanged)]) {
			t.Error("what stays of the files is not the start of the list")
		}
	})

	t.Run("too many refused commands", func(t *testing.T) {
		res := small
		res.FinalMessage = ""
		res.CommandsDenied, res.CommandsDeniedCount = utDenied(MaxDeniedCommands, 900), MaxDeniedCommands
		if utSize(t, res) <= MaxResultBytes {
			t.Fatalf("the fixture is %d bytes, want more than %d", utSize(t, res), MaxResultBytes)
		}
		got := utFit(t, res)
		if utSize(t, got) > MaxResultBytes {
			t.Errorf("the result is %d bytes, want at most %d", utSize(t, got), MaxResultBytes)
		}
		if !got.CommandsDeniedTruncated || len(got.CommandsDenied) >= MaxDeniedCommands {
			t.Errorf("commandsDenied has %d of %d entries, truncated %v", len(got.CommandsDenied), MaxDeniedCommands, got.CommandsDeniedTruncated)
		}
		if got.CommandsDeniedCount != MaxDeniedCommands {
			t.Errorf("commandsDeniedCount = %d, want the true count %d", got.CommandsDeniedCount, MaxDeniedCommands)
		}
		if !reflect.DeepEqual(got.CommandsDenied, res.CommandsDenied[:len(got.CommandsDenied)]) {
			t.Error("what stays of the commands is not the start of the list")
		}
	})

	t.Run("an answer beside lists that are too large", func(t *testing.T) {
		// A short answer cannot be halved down to nothing: the lists have to
		// give, and the call has to return.
		res := small
		res.FilesChanged, res.FilesChangedCount = utPaths(5), 5
		res.CommandsDenied, res.CommandsDeniedCount = utDenied(MaxDeniedCommands, 900), MaxDeniedCommands
		if utSize(t, res) <= MaxResultBytes {
			t.Fatalf("the fixture is %d bytes, want more than %d", utSize(t, res), MaxResultBytes)
		}
		got := utFit(t, res)
		if utSize(t, got) > MaxResultBytes {
			t.Errorf("the result is %d bytes, want at most %d", utSize(t, got), MaxResultBytes)
		}
		if got.FilesChangedCount != 5 || got.CommandsDeniedCount != MaxDeniedCommands {
			t.Errorf("counts = %d and %d, want 5 and %d", got.FilesChangedCount, got.CommandsDeniedCount, MaxDeniedCommands)
		}
		if !got.CommandsDeniedTruncated || len(got.CommandsDenied) >= MaxDeniedCommands {
			t.Errorf("commandsDenied has %d of %d entries, truncated %v", len(got.CommandsDenied), MaxDeniedCommands, got.CommandsDeniedTruncated)
		}
		if got.FinalMessage != res.FinalMessage && !got.FinalMessageTruncated {
			t.Errorf("the answer changed without a mark: %q", got.FinalMessage)
		}
	})

	t.Run("a reason beside lists that are too large", func(t *testing.T) {
		res := small
		res.FinalMessage = ""
		res.Reason = timeoutReason(4 * time.Second)
		res.FilesChanged, res.FilesChangedCount = []string{strings.Repeat("p", MaxResultBytes+200)}, 1
		if utSize(t, res) <= MaxResultBytes {
			t.Fatalf("the fixture is %d bytes, want more than %d", utSize(t, res), MaxResultBytes)
		}
		got := utFit(t, res)
		if got.FilesChangedCount != 1 {
			t.Errorf("filesChangedCount = %d, want 1", got.FilesChangedCount)
		}
		if got.Reason == res.Reason {
			t.Error("the reason was left whole beside an entry that cannot fit")
		}
	})
}

// How long a round took is written for a person.
func TestUnitMinutesSecondsWritesADurationForAPerson(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{0, "0 秒"},
		{4 * time.Second, "4 秒"},
		{30 * time.Second, "30 秒"},
		{1500 * time.Millisecond, "2 秒"},
		{61 * time.Second, "1 分 1 秒"},
		{90 * time.Second, "1 分 30 秒"},
		{2 * time.Minute, "2 分钟"},
		{12*time.Minute + 10*time.Second, "12 分 10 秒"},
		{90 * time.Minute, "90 分钟"},
	}
	for _, c := range cases {
		if got := minutesSeconds(c.d); got != c.want {
			t.Errorf("minutesSeconds(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

// The answer log keeps the end of a long answer — where its conclusion is —
// and stays bounded.
func TestUnitAnswerLogFoldsDownToItsEnd(t *testing.T) {
	var l answerLog
	l.add("")
	if l.text() != "" || l.size != 0 {
		t.Fatalf("an empty piece changed the log: %q", l.text())
	}
	for _, piece := range []string{strings.Repeat("a", 150000), strings.Repeat("b", 150000)} {
		l.add(piece)
	}
	if l.size != 300000 {
		t.Fatalf("size = %d before the fold, want 300000", l.size)
	}
	l.add(strings.Repeat("c", 150000))
	want := strings.Repeat("b", MaxFinalFileChars-150000) + strings.Repeat("c", 150000)
	if got := l.text(); got != want {
		t.Fatalf("after the fold the log is %d bytes, want the last %d characters of the answer (%d bytes)",
			len(got), MaxFinalFileChars, len(want))
	}
	if l.size != MaxFinalFileChars {
		t.Errorf("size = %d after the fold, want %d", l.size, MaxFinalFileChars)
	}
	// What comes after the fold follows the end.
	l.add("结论：通过")
	if !strings.HasSuffix(l.text(), strings.Repeat("c", 150000)+"结论：通过") {
		t.Error("a piece added after the fold did not follow the end of the answer")
	}
}

// Empty lists are lists, and a copy does not share its backing array.
func TestUnitOrEmptyListsAreListsThatStandAlone(t *testing.T) {
	if got := orEmptyList(nil); got == nil || len(got) != 0 {
		t.Errorf("orEmptyList(nil) = %#v, want an empty list", got)
	}
	if got := orEmptyDenied(nil); got == nil || len(got) != 0 {
		t.Errorf("orEmptyDenied(nil) = %#v, want an empty list", got)
	}
	files := []string{"src/a.ts"}
	denied := []DeniedCommand{{Command: "git push", Reason: "no"}}
	more, moreDenied := orEmptyList(files), orEmptyDenied(denied)
	if len(more) != 1 || len(moreDenied) != 1 {
		t.Fatalf("a list of one came back as %d and %d", len(more), len(moreDenied))
	}
	more[0], moreDenied[0] = "changed", DeniedCommand{}
	if files[0] != "src/a.ts" || denied[0].Command != "git push" {
		t.Error("a copy shares its entries with the original")
	}
}

// A full inbox drops what the model said or did — never what decides the
// round — and the oldest of it first.
func TestUnitInboxGivesWayOnlyToWhatTheModelSaid(t *testing.T) {
	for _, typ := range []protocol.MessageType{protocol.MessageTypeContent, protocol.MessageTypeThought, protocol.MessageTypeToolCall, protocol.MessageTypeUsage} {
		if !canGiveWay(protocol.Message{Type: typ}) {
			t.Errorf("a %s must be able to give way", typ)
		}
	}
	for _, typ := range []protocol.MessageType{protocol.MessageTypeStatus, protocol.MessageTypeError, protocol.MessageTypePermission, protocol.MessageTypeCancel} {
		if canGiveWay(protocol.Message{Type: typ}) {
			t.Errorf("a %s decides the round and must never give way", typ)
		}
	}

	status := protocol.Message{Type: protocol.MessageTypeStatus, Content: "idle"}
	fault := protocol.Message{Type: protocol.MessageTypeError, Content: "boom"}
	ask := protocol.Message{Type: protocol.MessageTypePermission, Content: "may I"}
	said := protocol.Message{Type: protocol.MessageTypeContent, Content: "one"}
	did := protocol.Message{Type: protocol.MessageTypeThought, Content: "two"}

	j := &job{inbox: []inboxItem{{sid: "s", msg: status}, {sid: "s", msg: said}, {sid: "s", msg: did}}}
	if !j.makeRoom(ask) {
		t.Fatal("a decisive message could not get into a box that holds something givable")
	}
	if len(j.inbox) != 2 || j.inbox[0].msg.Content != "idle" || j.inbox[1].msg.Content != "two" {
		t.Errorf("the oldest givable item was not the one dropped: %v", utInbox(j))
	}

	j = &job{inbox: []inboxItem{{sid: "s", msg: status}, {sid: "s", msg: fault}}}
	if j.makeRoom(said) {
		t.Error("a givable message made room for itself in a box of decisive items")
	}
	if len(j.inbox) != 2 {
		t.Errorf("a refused message changed the box: %v", utInbox(j))
	}

	j = &job{inbox: []inboxItem{{sid: "s", msg: status}, {sid: "s", msg: fault}}}
	if !j.makeRoom(ask) {
		t.Fatal("a decisive message could not get into a box of decisive items")
	}
	if len(j.inbox) != 1 || j.inbox[0].msg.Content != "boom" {
		t.Errorf("the oldest item was not the one dropped: %v", utInbox(j))
	}
}

// utInbox is what a box holds, for a message of a failed test.
func utInbox(j *job) []string {
	out := make([]string, 0, len(j.inbox))
	for _, item := range j.inbox {
		out = append(out, fmt.Sprint(item.msg.Content))
	}
	return out
}

// After two minutes without a line the stream says so and repeats its last
// line; a heartbeat never repeats an earlier heartbeat, and it is not one of
// the recent lines a snapshot shows.
func TestUnitHeartbeatRepeatsTheLastLineWithoutNestingIt(t *testing.T) {
	stream, c, events := newTestStream(RoleImplementer, testWorkspace)
	stream.Header("dl-a1b2c3", 1, "glm-x", 30*time.Minute)
	c.after(5 * time.Second) // 00:05
	stream.ToolCall(call("t1", "read", "pending", "", testWorkspace+"/src/a.ts"))
	stream.ToolCall(call("t1", "read", "completed", "", ""))

	c.after(HeartbeatAfter)
	stream.Tick()
	c.after(HeartbeatAfter)
	stream.Tick()

	want := []string{
		HeadLine("dl-a1b2c3", 1, RoleImplementer, "glm-x", 30*time.Minute),
		"00:05 读      src/a.ts",
		elapsedClock(5*time.Second+HeartbeatAfter) + " 仍在进行，最近：读      src/a.ts",
		elapsedClock(5*time.Second+2*HeartbeatAfter) + " 仍在进行，最近：读      src/a.ts",
	}
	if got := lines(events()); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if heartbeats := counted(events(), TypeHeartbeat); len(heartbeats) != 2 {
		t.Errorf("%d events are heartbeats, want 2", len(heartbeats))
	}
	if recent := stream.Recent(); strings.Join(recent, "\n") != strings.Join(want[:2], "\n") {
		t.Errorf("the recent lines hold a heartbeat:\n%s", strings.Join(recent, "\n"))
	}
}

// The file that keeps the whole answer gets the treatment of an event: closed
// first, then cut at its cap.
func TestUnitFinalAnswerFileClosesACredentialTheCapCutsThrough(t *testing.T) {
	s := newTestStore(t)
	// A made-up value for the test; no real credential is involved.
	key := "ut-made-up-value-" + strings.Repeat("m", 30)
	s.SetRedactor(NewRedactor([]string{key}))
	const id = "dl-a1b2c3"
	if err := s.Create(testDelegation(id)); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRun(testRun(id, 1, RoleImplementer, StatusCompleted)); err != nil {
		t.Fatal(err)
	}
	answer := strings.Repeat("a", MaxFinalFileChars-20) + key + strings.Repeat("b", 100)
	if err := s.WriteFinal(id, 1, RoleImplementer, answer); err != nil {
		t.Fatal(err)
	}
	kept, err := s.ReadFinal(id, 1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(kept, key[:12]) {
		t.Errorf("the answer file keeps the start of a credential that the cap cut through: …%s", tail(kept, 40))
	}
	if n := utRunes(kept); n > MaxFinalFileChars+utRunes(TruncatedMark) {
		t.Errorf("the answer file is %d characters, want at most %d", n, MaxFinalFileChars+utRunes(TruncatedMark))
	}
	if !strings.HasSuffix(kept, TruncatedMark) {
		t.Error("a cut answer does not say so")
	}
}
