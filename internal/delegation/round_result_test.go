package delegation

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// What a round leaves behind for the main session: the result it gets back
// and the record this machine keeps (spec: 每一轮给出结果并记在本机).

// rrBodies are the lines of a record without the clocks that open them.
func rrBodies(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		out = append(out, utBody(line))
	}
	return out
}

// A round that ran to its end comes back with everything the main session
// needs to know, and keeps the same on this machine.
func TestRoundResultCarriesEverythingTheMainSessionNeeds(t *testing.T) {
	r := newRig(t)
	r.proc(RoleImplementer, "auth=api_key")
	r.decider.deny("git push", "仓库策略：不许推送")
	r.plan(RoleImplementer, script("做登录",
		"tool edit src/a.ts",
		"perm execute - git push",
		"edit src/a.ts a",
		"text 做完了：登录加上了",
		"usage 120 900"))

	res := r.wait(r.submit(RoleImplementer, "做登录"))

	// Status, role, the model that really ran, the identity kind the session
	// reported, and the last answer.
	assertStatus(t, res, StatusCompleted)
	if res.Run != 1 || res.Role != RoleImplementer || res.DelegationID != r.id {
		t.Fatalf("result names the wrong round: %+v", res)
	}
	if res.Session != "fresh" || res.Reason != "" {
		t.Errorf("session = %q, reason = %q; want fresh and none", res.Session, res.Reason)
	}
	if res.Model == nil || *res.Model != "glm-x" {
		t.Errorf("model = %v, want the configured glm-x", res.Model)
	}
	if res.AuthKind == nil || *res.AuthKind != "api_key" {
		t.Errorf("authKind = %v, want the kind the session reported", res.AuthKind)
	}
	if res.FinalMessage != "做完了：登录加上了" || res.FinalMessageTruncated {
		t.Errorf("finalMessage = %q", res.FinalMessage)
	}
	// What an implementer's round changed, and what was refused.
	if !sameList(res.FilesChanged, "src/a.ts") || res.FilesChangedCount != 1 || res.FilesChangedTruncated {
		t.Errorf("filesChanged = %q (count %d, truncated %v)", res.FilesChanged, res.FilesChangedCount, res.FilesChangedTruncated)
	}
	want := []DeniedCommand{{Command: "git push", Reason: "仓库策略：不许推送"}}
	if !sameDenied(res.CommandsDenied, want...) || res.CommandsDeniedCount != 1 || res.CommandsDeniedTruncated {
		t.Errorf("commandsDenied = %+v (count %d)", res.CommandsDenied, res.CommandsDeniedCount)
	}
	// usage_update.used is context occupancy, never output tokens.
	if res.Usage == nil || res.Usage.ContextUsed != 120 || res.Usage.ContextSize != 900 || res.Usage.OutputTokens == 120 {
		t.Errorf("usage = %+v", res.Usage)
	}
	if res.Verdict != nil {
		t.Errorf("an implementer's round has no verdict, got %v", *res.Verdict)
	}
	if res.Record != r.store.RunPath(r.id, 1, RoleImplementer) {
		t.Errorf("record = %q", res.Record)
	}
	if res.ElapsedMs <= 0 {
		t.Errorf("elapsedMs = %d", res.ElapsedMs)
	}

	// The record says the same and adds the full paths.
	run := r.run(1)
	if !run.Finished || run.Status != StatusCompleted || run.RequestID != "req-1" || run.Number != 1 || run.Role != RoleImplementer {
		t.Errorf("record = %+v", run)
	}
	if !reflect.DeepEqual(run.FilesChanged, []string{"src/a.ts"}) {
		t.Errorf("the record's changed files = %q, want the relative path", run.FilesChanged)
	}
	if full := []string{filepath.Join(r.tree.Path, "src/a.ts")}; !reflect.DeepEqual(run.FilesChangedAbsolute, full) {
		t.Errorf("the record's full paths = %q, want %q", run.FilesChangedAbsolute, full)
	}
	if !reflect.DeepEqual(run.CommandsDenied, want) || run.AuthKind == nil || *run.AuthKind != "api_key" || run.Model != "glm-x" {
		t.Errorf("record lists and identity = %+v", run)
	}
	if file, err := r.store.ReadFinal(r.id, 1); err != nil || file != "做完了：登录加上了" {
		t.Errorf("the file with the whole answer = %q, %v", file, err)
	}

	// The lines that went out open with the head of the round and close with
	// its foot, and name the edit and the refusal.
	lines := r.lines(1)
	bodies := rrBodies(lines)
	if len(bodies) < 2 {
		t.Fatalf("the record holds %d lines, want the head and the foot of the round", len(bodies))
	}
	if bodies[0] != HeadLine(r.id, 1, RoleImplementer, "glm-x", 30*200*time.Millisecond) {
		t.Errorf("the first line = %q, want the head of the round; all lines:\n%s", bodies[0], strings.Join(lines, "\n"))
	}
	if !strings.HasPrefix(bodies[len(bodies)-1], "第 1 轮结束：完成，用时 ") {
		t.Errorf("the last line = %q, want the foot of the round", bodies[len(bodies)-1])
	}
	for _, want := range []string{"改      src/a.ts", "被拒    git push   仓库策略：不许推送"} {
		if !anyLineHas(bodies, want) {
			t.Errorf("no line %q in:\n%s", want, strings.Join(bodies, "\n"))
		}
	}
	// Paths go out relative to the delegation workspace; the workspace itself
	// is not named in the progress or in the result.
	for name, text := range map[string]string{"lines": strings.Join(lines, "\n"), "result": toJSON(t, res)} {
		if strings.Contains(text, r.tree.Path) {
			t.Errorf("the %s name the workspace by its full path: %s", name, text)
		}
	}

	// No credential value in anything a caller or this machine reads.
	snap, err := r.m.Snapshot(r.id)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	assertNoSecret(t, toJSON(t, res), toJSON(t, snap), r.recordFiles(r.id))
}

// The acceptor's json block reaches the result and the record as criteria,
// and a PASS that contradicts a NOT_MET is turned into FAIL by the bridge.
func TestRoundAcceptorCriteriaComeFromTheJSONBlock(t *testing.T) {
	r := newRig(t)
	r.plan(RoleAcceptor, script("验收",
		"text C1 MET：跑过 npm test\\nC2 NOT_MET：README 没写\\n```json\\n{\"criteria\":[{\"id\":\"C1\",\"status\":\"MET\"},{\"id\":\"C2\",\"status\":\"NOT_MET\"}]}\\n```\\nVERDICT: PASS"))
	res := r.wait(r.submit(RoleAcceptor, "验收"))
	assertStatus(t, res, StatusCompleted)
	if res.Verdict == nil || *res.Verdict != VerdictFail {
		t.Errorf("verdict = %v, want FAIL: C2 is NOT_MET", res.Verdict)
	}
	want := []Criterion{{"C1", CriterionMet}, {"C2", CriterionNotMet}}
	if len(res.Criteria) != 2 || res.Criteria[0] != want[0] || res.Criteria[1] != want[1] {
		t.Errorf("criteria = %+v, want %+v", res.Criteria, want)
	}
	if !strings.Contains(res.VerdictNote, "C2") {
		t.Errorf("verdictNote = %q, want it to name C2", res.VerdictNote)
	}
	run := r.runOf(r.id, 1)
	if len(run.Criteria) != 2 || run.VerdictNote != res.VerdictNote {
		t.Errorf("the record keeps criteria %+v and note %q", run.Criteria, run.VerdictNote)
	}
}

// The reviewer's suggestions reach the round's result and record, and the
// status snapshot shows them as the latest review's one-line suggestions.
func TestRoundReviewerSuggestionsComeFromTheJSONBlock(t *testing.T) {
	r := newRig(t)
	r.plan(RoleReviewer, script("评审",
		"text 评审完了\\n```json\\n{\"suggestions\":[{\"id\":\"S1\",\"text\":\"把长函数拆开\"},{\"id\":\"S2\",\"text\":\"补上边界测试\"}]}\\n```"))
	res := r.wait(r.submit(RoleReviewer, "评审"))
	assertStatus(t, res, StatusCompleted)
	want := []Suggestion{{ID: "S1", Text: "把长函数拆开"}, {ID: "S2", Text: "补上边界测试"}}
	if len(res.Suggestions) != len(want) {
		t.Fatalf("suggestions = %+v, want %+v", res.Suggestions, want)
	}
	for i := range want {
		if res.Suggestions[i] != want[i] {
			t.Errorf("suggestions[%d] = %+v, want %+v", i, res.Suggestions[i], want[i])
		}
	}
	run := r.runOf(r.id, res.Run)
	if len(run.Suggestions) != len(want) || run.Suggestions[0] != want[0] || run.Suggestions[1] != want[1] {
		t.Errorf("the record keeps suggestions %+v", run.Suggestions)
	}
	snap, err := r.m.Snapshot(r.id)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.ReviewSuggestions) != len(want) || snap.ReviewSuggestions[0] != want[0] || snap.ReviewSuggestions[1] != want[1] {
		t.Errorf("status reviewSuggestions = %+v", snap.ReviewSuggestions)
	}
}

// The verdict of an acceptor's round is the conclusion its answer spells out;
// the last one wins; an answer without one leaves the verdict unknown and the
// whole answer with it.
func TestRoundAcceptorVerdictComesFromTheConclusionLine(t *testing.T) {
	r := newRig(t)
	r.plan(RoleAcceptor, plans(
		script("验收甲", "text 对照验收标准逐条看过了。\\nVERDICT: PASS"),
		script("验收乙", "text 先记下 VERDICT: PASS\\n再看一遍，结论是 verdict: fail"),
		script("验收丙", "text 我没法判断，登录页我打不开"),
		script("验收丁", "sleep 60000"),
	))

	passed := r.wait(r.submit(RoleAcceptor, "验收甲"))
	assertStatus(t, passed, StatusCompleted)
	if passed.Run != 1 || passed.Role != RoleAcceptor {
		t.Fatalf("result names the wrong round: %+v", passed)
	}
	if passed.Verdict == nil || *passed.Verdict != VerdictPass {
		t.Errorf("verdict = %v, want PASS", passed.Verdict)
	}
	if passed.FinalMessage != "对照验收标准逐条看过了。\nVERDICT: PASS" {
		t.Errorf("finalMessage = %q", passed.FinalMessage)
	}
	// A review or an acceptance changes nothing by itself.
	if passed.FilesChanged == nil || len(passed.FilesChanged) != 0 || passed.CommandsDenied == nil || len(passed.CommandsDenied) != 0 {
		t.Errorf("an acceptor's round lists changes: %q %+v", passed.FilesChanged, passed.CommandsDenied)
	}

	failed := r.wait(r.submit(RoleAcceptor, "验收乙"))
	assertStatus(t, failed, StatusCompleted)
	if failed.Verdict == nil || *failed.Verdict != VerdictFail {
		t.Errorf("verdict = %v, want FAIL: the last conclusion line wins", failed.Verdict)
	}

	unknown := r.wait(r.submit(RoleAcceptor, "验收丙"))
	assertStatus(t, unknown, StatusCompleted)
	if unknown.Verdict == nil || *unknown.Verdict != VerdictUnknown {
		t.Errorf("verdict = %v, want %q", unknown.Verdict, VerdictUnknown)
	}
	if unknown.FinalMessage != "我没法判断，登录页我打不开" || unknown.FinalMessageTruncated {
		t.Errorf("an unknown verdict must carry the whole answer, got %q", unknown.FinalMessage)
	}

	// A round that did not run to its end has no verdict to give.
	stopped := r.submit(RoleAcceptor, "验收丁")
	r.waitPrompt(RoleAcceptor, 4)
	stopped.Release(false, LeaveCause{})
	cancelled := r.wait(stopped)
	assertStatus(t, cancelled, StatusCancelled)
	if cancelled.Verdict != nil {
		t.Errorf("a cancelled round carries a verdict: %v", *cancelled.Verdict)
	}

	// An implementer's round never has one.
	if got := r.wait(r.submit(RoleImplementer, "实现登录")); got.Verdict != nil {
		t.Errorf("an implementer's round carries a verdict: %v", *got.Verdict)
	}

	want := []string{VerdictPass, VerdictFail, VerdictUnknown, "", ""}
	for n, verdict := range want {
		run := r.runOf(r.id, n+1)
		if run.Role != RoleAcceptor && n < 4 {
			t.Errorf("round %d is a %s round", n+1, run.Role)
		}
		switch {
		case verdict == "" && run.Verdict != nil:
			t.Errorf("round %d records the verdict %q, want none", n+1, *run.Verdict)
		case verdict != "" && (run.Verdict == nil || *run.Verdict != verdict):
			t.Errorf("round %d records the verdict %v, want %q", n+1, run.Verdict, verdict)
		}
	}
	// The history of a status carries the same verdicts.
	snap, err := r.m.Snapshot(r.id)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.Rounds) != len(want) {
		t.Fatalf("the history has %d rows, want %d", len(snap.Rounds), len(want))
	}
	if blob := toJSON(t, snap); strings.Count(blob, `"verdict":"`+VerdictPass+`"`) != 1 || strings.Count(blob, `"verdict":"`+VerdictFail+`"`) != 1 {
		t.Errorf("the history does not carry one PASS and one FAIL: %s", blob)
	}
	if row := snap.Rounds[2]; row.Verdict == nil || *row.Verdict != VerdictUnknown {
		t.Errorf("row 3 = %+v, want the verdict %q", row, VerdictUnknown)
	}
	for _, n := range []int{3, 4} {
		if row := snap.Rounds[n]; row.Verdict != nil {
			t.Errorf("row %d carries a verdict: %q", n+1, *row.Verdict)
		}
	}
}

// A credential the platform replaced stays closed: the round under the new
// configuration can still hear the old value, from a session that was started
// with it or from the work it left in the workspace.
func TestReplacedCredentialStaysOutOfRecordsAndResults(t *testing.T) {
	r := newRig(t)
	oldKey := "rr-made-up-replaced-value-00000"
	newKey := "rr-made-up-replacing-value-1111"
	first := r.copyConfig()
	first.Profiles[RoleImplementer].Env[fakeAPIKey] = oldKey
	r.setConfig(first)
	r.plan(RoleImplementer, plans(
		script("probe", "text OK"),
		script("old key", "text 上次用的钥匙是 "+oldKey)))
	second := r.copyConfig()
	second.Profiles[RoleImplementer].Env[fakeAPIKey] = newKey
	r.plan(RoleReviewer, script("both keys", "text 旧钥匙 "+oldKey+" 新钥匙 "+newKey+"\\nVERDICT: PASS"))

	res := r.wait(r.submit(RoleImplementer, "old key"))
	assertStatus(t, res, StatusCompleted)
	r.setConfig(second)
	verdict := r.wait(r.submit(RoleReviewer, "both keys"))
	assertStatus(t, verdict, StatusCompleted)

	if want := "上次用的钥匙是 " + HiddenMark; res.FinalMessage != want {
		t.Errorf("first finalMessage = %q, want %q", res.FinalMessage, want)
	}
	want := "旧钥匙 " + HiddenMark + " 新钥匙 " + HiddenMark + "\nVERDICT: PASS"
	if verdict.FinalMessage != want {
		t.Errorf("second finalMessage = %q, want %q", verdict.FinalMessage, want)
	}
	snap, err := r.m.Snapshot(r.id)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	texts := []string{toJSON(t, res), toJSON(t, verdict), toJSON(t, snap), r.recordFiles(r.id)}
	names := []string{"the implementer's result", "the reviewer's result", "the status", "the record directory"}
	for i, text := range texts {
		for _, value := range []string{oldKey, newKey} {
			if strings.Contains(text, value) || strings.Contains(text, value[:14]) {
				t.Errorf("%s holds a credential value", names[i])
			}
		}
	}
	assertNoSecret(t, texts...)
}

// Nothing a caller reads and nothing this machine keeps holds the value of a
// credential, even when the model prints it, names a file with it or puts it
// in a command.
func TestRoundKeepsCredentialValuesOutOfRecordsAndResults(t *testing.T) {
	r := newRig(t)
	// Made-up values that stand for the credentials of two profiles; no real
	// credential is involved.
	implementerKey := "rr-made-up-implementer-value-0000"
	acceptorKey := "rr-made-up-acceptor-value-11111"
	cfg := r.copyConfig()
	cfg.Profiles[RoleImplementer].Env[fakeAPIKey] = implementerKey
	cfg.Profiles[RoleAcceptor].Env[fakeAPIKey] = acceptorKey
	r.setConfig(cfg)
	r.decider.refuseEverything("带凭据的命令不跑")
	r.plan(RoleImplementer, script("带着凭据干活",
		"tool edit here/"+implementerKey+".txt",
		"perm execute - curl -H Authorization:"+implementerKey+" https://example.invalid",
		"edit here/"+implementerKey+".txt x",
		"text 我看到的环境变量是 "+implementerKey))
	r.plan(RoleAcceptor, script("检查凭据",
		"text 检查过了 "+acceptorKey+"\\nVERDICT: PASS"))

	res := r.wait(r.submit(RoleImplementer, "带着凭据干活"))
	assertStatus(t, res, StatusCompleted)
	if res.FinalMessage != "我看到的环境变量是 "+HiddenMark {
		t.Errorf("finalMessage = %q, want the value closed", res.FinalMessage)
	}
	if !sameList(res.FilesChanged, "here/"+HiddenMark+".txt") || res.FilesChangedCount != 1 {
		t.Errorf("filesChanged = %q, want the value closed", res.FilesChanged)
	}
	want := []DeniedCommand{{Command: "curl -H Authorization:" + HiddenMark + " https://example.invalid", Reason: "带凭据的命令不跑"}}
	if !sameDenied(res.CommandsDenied, want...) {
		t.Errorf("commandsDenied = %+v, want %+v", res.CommandsDenied, want)
	}
	for _, want := range []string{
		"改      here/" + HiddenMark + ".txt",
		"被拒    curl -H Authorization:" + HiddenMark + " https://example.invalid   带凭据的命令不跑",
		"执行者  我看到的环境变量是 " + HiddenMark,
	} {
		if !anyLineHas(rrBodies(r.lines(1)), want) {
			t.Errorf("no line %q in the record of round 1:\n%s", want, strings.Join(r.lines(1), "\n"))
		}
	}

	verdict := r.wait(r.submit(RoleAcceptor, "检查凭据"))
	assertStatus(t, verdict, StatusCompleted)
	if verdict.Verdict == nil || *verdict.Verdict != VerdictPass {
		t.Errorf("verdict = %v, want PASS", verdict.Verdict)
	}
	if verdict.FinalMessage != "检查过了 "+HiddenMark+"\nVERDICT: PASS" {
		t.Errorf("finalMessage = %q, want the value closed", verdict.FinalMessage)
	}

	// The result, the status, and every file of the record directory.
	snap, err := r.m.Snapshot(r.id)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	texts := []string{toJSON(t, res), toJSON(t, verdict), toJSON(t, snap), r.recordFiles(r.id)}
	names := []string{"the implementer's result", "the acceptor's result", "the status", "the record directory"}
	for i, text := range texts {
		for _, value := range []string{implementerKey, acceptorKey} {
			if strings.Contains(text, value) {
				t.Errorf("%s holds a credential value", names[i])
			}
			if strings.Contains(text, value[:14]) {
				t.Errorf("%s holds the start of a credential value", names[i])
			}
		}
	}
	assertNoSecret(t, texts...)
}

// What is too large is cut and marked, and the whole of it stays in the record
// (design D7).
func TestRoundTruncatesWhatIsTooLarge(t *testing.T) {
	t.Run("a long answer", func(t *testing.T) {
		r := newRig(t)
		answer := strings.Repeat("答", MaxFinalMessageChars+500)
		r.plan(RoleImplementer, script("长答复", "text "+answer))

		res := r.wait(r.submit(RoleImplementer, "长答复"))

		assertStatus(t, res, StatusCompleted)
		if res.FinalMessage != Cut(answer, MaxFinalMessageChars) || !res.FinalMessageTruncated {
			t.Errorf("the answer in the result is %d characters (truncated %v), want %d and a mark",
				utRunes(res.FinalMessage), res.FinalMessageTruncated, MaxFinalMessageChars)
		}
		// The result points at the record, and the whole answer lies beside it.
		if full, err := r.store.ReadFinal(r.id, 1); err != nil || full != answer {
			t.Errorf("the file with the whole answer is %d characters, want %d (%v)", utRunes(full), utRunes(answer), err)
		}
		if path := r.runFile(1, RoleImplementer, ".final.md"); !fileExists(path) || path != strings.TrimSuffix(res.Record, ".json")+".final.md" {
			t.Errorf("the whole answer is not beside the record: %s", path)
		}
		if run := r.run(1); run.FinalMessage != Cut(answer, MaxFinalMessageChars) || run.FinalMessageLen != utRunes(answer) {
			t.Errorf("the record's answer is %d characters of %d", utRunes(run.FinalMessage), run.FinalMessageLen)
		}
	})

	t.Run("too many files", func(t *testing.T) {
		r := newRig(t)
		lines := []string{"改一批文件"}
		for i := 0; i < MaxFilesChanged+5; i++ {
			lines = append(lines, fmt.Sprintf("edit here/file-%03d.txt x", i))
		}
		r.plan(RoleImplementer, script(lines...))

		res := r.wait(r.submit(RoleImplementer, "改一批文件"))

		assertStatus(t, res, StatusCompleted)
		if !res.FilesChangedTruncated || len(res.FilesChanged) != MaxFilesChanged || res.FilesChangedCount != MaxFilesChanged+5 {
			t.Errorf("filesChanged has %d entries of %d (truncated %v)", len(res.FilesChanged), res.FilesChangedCount, res.FilesChangedTruncated)
		}
		want := make([]string, MaxFilesChanged)
		for i := range want {
			want[i] = fmt.Sprintf("here/file-%03d.txt", i)
		}
		if !reflect.DeepEqual(res.FilesChanged, want) {
			t.Errorf("the files in the result are not the first %d by name: %q … %q", MaxFilesChanged, res.FilesChanged[0], res.FilesChanged[len(res.FilesChanged)-1])
		}
		// The record marks its cut list the same way and keeps every file by
		// its full path.
		run := r.run(1)
		if len(run.FilesChanged) != MaxFilesChanged || !run.FilesChangedTruncated || run.FilesChangedCount != MaxFilesChanged+5 ||
			len(run.FilesChangedAbsolute) != MaxFilesChanged+5 ||
			run.FilesChangedAbsolute[0] != filepath.Join(r.tree.Path, "here/file-000.txt") ||
			run.FilesChangedAbsolute[MaxFilesChanged+4] != filepath.Join(r.tree.Path, "here/file-204.txt") {
			t.Errorf("the record keeps %d paths and %d full ones (count %d, cut %v), want the cut list marked and all %d full ones",
				len(run.FilesChanged), len(run.FilesChangedAbsolute), run.FilesChangedCount, run.FilesChangedTruncated, MaxFilesChanged+5)
		}
	})

	t.Run("too many refused commands", func(t *testing.T) {
		r := newRig(t)
		r.decider.refuseEverything("这一批命令都不跑")
		lines := []string{"被拒一批命令"}
		for i := 0; i < MaxDeniedCommands+5; i++ {
			lines = append(lines, fmt.Sprintf("perm execute - echo cmd-%03d", i))
		}
		r.plan(RoleImplementer, script(lines...))

		res := r.wait(r.submit(RoleImplementer, "被拒一批命令"))

		assertStatus(t, res, StatusCompleted)
		if !res.CommandsDeniedTruncated || len(res.CommandsDenied) != MaxDeniedCommands || res.CommandsDeniedCount != MaxDeniedCommands+5 {
			t.Errorf("commandsDenied has %d entries of %d (truncated %v)", len(res.CommandsDenied), res.CommandsDeniedCount, res.CommandsDeniedTruncated)
		}
		want := make([]DeniedCommand, MaxDeniedCommands)
		for i := range want {
			want[i] = DeniedCommand{Command: fmt.Sprintf("echo cmd-%03d", i), Reason: "这一批命令都不跑"}
		}
		if !reflect.DeepEqual(res.CommandsDenied, want) {
			t.Errorf("the commands in the result are not the first %d: %+v", MaxDeniedCommands, res.CommandsDenied[:2])
		}
		// The record marks its cut list the same way; every refusal is still a
		// line of the event stream, which is where the whole of it is kept.
		run := r.run(1)
		if len(run.CommandsDenied) != MaxDeniedCommands || run.CommandsDeniedCount != MaxDeniedCommands+5 {
			t.Errorf("the record keeps %d of %d commands, want the cut list and the true count", len(run.CommandsDenied), run.CommandsDeniedCount)
		}
		wantLines := make([]string, MaxDeniedCommands+5)
		for i := range wantLines {
			wantLines[i] = fmt.Sprintf("被拒    echo cmd-%03d   这一批命令都不跑", i)
		}
		var gotLines []string
		for _, ev := range counted(r.events(1), EventDeny) {
			gotLines = append(gotLines, utBody(ev.Line))
		}
		if !reflect.DeepEqual(gotLines, wantLines) {
			t.Errorf("the record has %d lines of a refusal, want every one of the %d", len(gotLines), len(wantLines))
		}
	})

	t.Run("a result too large as a whole", func(t *testing.T) {
		r := newRig(t)
		r.decider.refuseEverything(strings.Repeat("因", 900))
		lines := []string{"整体过大", "text 做完了"}
		for i := 0; i < 5; i++ {
			lines = append(lines, fmt.Sprintf("edit here/dir-%d/deeply/nested/path/with/a/long/name/file-%d.txt x", i, i))
		}
		for i := 0; i < 40; i++ {
			lines = append(lines, fmt.Sprintf("perm execute - echo cmd-%03d", i))
		}
		r.plan(RoleImplementer, script(lines...))

		res := r.wait(r.submit(RoleImplementer, "整体过大"))

		// The round ends, and what the caller reads stays within the cap.
		assertStatus(t, res, StatusCompleted)
		if size := len(toJSON(t, res)); size > MaxResultBytes {
			t.Errorf("the result is %d bytes, want at most %d", size, MaxResultBytes)
		}
		if res.FilesChangedCount != 5 || res.CommandsDeniedCount != 40 {
			t.Errorf("counts = %d files and %d commands, want the true 5 and 40", res.FilesChangedCount, res.CommandsDeniedCount)
		}
		if !res.FilesChangedTruncated && !res.CommandsDeniedTruncated {
			t.Error("nothing is marked as cut")
		}
		if len(res.FilesChanged) < 5 && !res.FilesChangedTruncated {
			t.Error("the files were cut without a mark")
		}
		if len(res.CommandsDenied) < 40 && !res.CommandsDeniedTruncated {
			t.Error("the commands were cut without a mark")
		}
		if res.FinalMessage != "做完了" && !res.FinalMessageTruncated {
			t.Errorf("the answer changed without a mark: %q", res.FinalMessage)
		}
		// The record keeps the whole of it.
		run := r.run(1)
		if !reflect.DeepEqual(run.FilesChanged, []string{
			"here/dir-0/deeply/nested/path/with/a/long/name/file-0.txt",
			"here/dir-1/deeply/nested/path/with/a/long/name/file-1.txt",
			"here/dir-2/deeply/nested/path/with/a/long/name/file-2.txt",
			"here/dir-3/deeply/nested/path/with/a/long/name/file-3.txt",
			"here/dir-4/deeply/nested/path/with/a/long/name/file-4.txt",
		}) || len(run.FilesChangedAbsolute) != 5 || run.FilesChangedTruncated {
			t.Errorf("the record's files = %q", run.FilesChanged)
		}
		if len(run.CommandsDenied) != 40 || run.FinalMessage != "做完了" || run.FinalMessageLen != utRunes("做完了") {
			t.Errorf("the record keeps %d commands and the answer %q", len(run.CommandsDenied), run.FinalMessage)
		}
		if res.Record != r.store.RunPath(r.id, 1, RoleImplementer) {
			t.Errorf("the result does not name the record: %q", res.Record)
		}
	})
}

// A round that puts out more lines than a record keeps ends all the same:
// the record says where it stopped, and keeps the lines that close the round.
func TestRoundStopsRecordingEventsPastTheCap(t *testing.T) {
	r := newRig(t)
	r.setTimeout(120) // 24 seconds: room for a round that puts out five thousand lines
	lines := []string{"读一批文件"}
	for i := 0; i < MaxEventsPerRound+100; i++ {
		lines = append(lines, fmt.Sprintf("tool read src/file-%05d.ts", i))
	}
	lines = append(lines, "text 做完了")
	r.plan(RoleImplementer, script(lines...))

	res := r.wait(r.submit(RoleImplementer, "读一批文件"))

	assertStatus(t, res, StatusCompleted)
	if res.FinalMessage != "做完了" {
		t.Errorf("finalMessage = %q: the answer was lost with the lines", res.FinalMessage)
	}
	events := r.events(1)
	// The cap, one note that says the cap was reached, and the foot.
	if len(events) != MaxEventsPerRound+2 {
		t.Fatalf("the record holds %d events, want %d", len(events), MaxEventsPerRound+2)
	}
	if len(r.lines(1)) != len(events) {
		t.Errorf("the record holds %d lines for %d events", len(r.lines(1)), len(events))
	}
	if events[0].Type != TypeHead {
		t.Errorf("the first event is a %s, want the head of the round", events[0].Type)
	}
	note := events[MaxEventsPerRound]
	if note.Type != TypeNote || !strings.Contains(note.Line, "事件超过") || !strings.Contains(note.Reason, "完整答复与改动清单仍会写入结果") {
		t.Errorf("the event at the cap is not the note that says so: %+v", note)
	}
	// So many reads without an edit also raise the no-edit loop signal.
	if got, loops := counted(events, TypeNote), loopNotes(events); len(got)-len(loops) != 1 || len(loops) != 1 {
		t.Errorf("%d notes are recorded (%d loop signals), want the cap's one and one loop signal", len(got), len(loops))
	}
	if last := events[len(events)-1]; last.Type != TypeFoot || !strings.HasPrefix(utBody(last.Line), "第 1 轮结束：完成，用时 ") {
		t.Errorf("the last event is %+v, want the foot of the round", last)
	}
	// Between them lie only what the round did, the probe included; nothing
	// after the cap but the foot.
	for i, ev := range events[1 : MaxEventsPerRound+1] {
		if ev.Type == EventRead || ev.Type == EventProbe || ev.Type == TypeHeartbeat || ev.Type == TypeNote {
			continue
		}
		t.Errorf("event %d is a %s: %+v", i+1, ev.Type, ev)
	}
	if got := len(counted(events, EventRead)); got > MaxEventsPerRound-2 || got == 0 {
		t.Errorf("%d reads are recorded, want at most %d and not none", got, MaxEventsPerRound-2)
	}
}
