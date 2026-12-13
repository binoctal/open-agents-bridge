package delegation

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	return NewStore(filepath.Join(t.TempDir(), "config"))
}

func testDelegation(id string) Delegation {
	now := time.Now()
	return Delegation{
		ID:         id,
		Name:       "open-agents",
		RepoKey:    "binoctal/open-agents",
		SourceRepo: "/home/nobody/code/open-agents",
		Workspace:  "/home/nobody/.open-agents-bridge/worktrees/binoctal__open-agents/delegate-open-agents-1790000000",
		Branch:     "delegate/open-agents-1790000000",
		BaseCommit: "0123456789abcdef",
		MaxRun:     1,
		CreatedAt:  now,
	}
}

func testRun(id string, n int, role, status string) Run {
	return Run{DelegationID: id, Number: n, Role: role, Status: status, RequestID: "req-" + role,
		Session: "s-" + role, Model: "glm-x", ConfiguredModel: "glm-x", Finished: status != StatusQueued && status != StatusRunning}
}

// everyFile lists the directories and files under root.
func everyFile(t *testing.T, root string) (dirs []string, files []string) {
	t.Helper()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		if info.IsDir() {
			dirs = append(dirs, path)
		} else {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return dirs, files
}

func TestStoreKeepsEveryRecordPrivate(t *testing.T) {
	s := newTestStore(t)
	d := testDelegation("dl-a1b2c3")
	if err := s.Create(d); err != nil {
		t.Fatalf("Create: %v", err)
	}
	run := testRun(d.ID, 1, RoleImplementer, StatusRunning)
	if err := s.SaveRun(run); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	if err := s.AppendEvent(d.ID, 1, Event{Type: EventRead, Line: "00:01 读      a.ts"}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	if err := s.WritePrompt(d.ID, 1, RoleImplementer, "任务：{{message}}"); err != nil {
		t.Fatalf("WritePrompt: %v", err)
	}
	if err := s.WriteFinal(d.ID, 1, RoleImplementer, "改动完成"); err != nil {
		t.Fatalf("WriteFinal: %v", err)
	}
	root := s.Root()
	info, err := os.Stat(root)
	if err != nil {
		t.Fatalf("stat root: %v", err)
	}
	dirs, files := everyFile(t, root)
	dirs = append([]string{root}, dirs...)
	if len(files) != 5 {
		t.Fatalf("want 5 files (record, round, events, prompt, answer), got %d: %v", len(files), files)
	}
	for _, dir := range dirs {
		mode, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat %s: %v", dir, err)
		}
		if perm := mode.Mode().Perm(); perm != 0o700 {
			t.Errorf("directory %s is %o, want 700", dir, perm)
		}
	}
	for _, file := range files {
		mode, err := os.Stat(file)
		if err != nil {
			t.Fatalf("stat %s: %v", file, err)
		}
		perm := mode.Mode().Perm()
		if perm != 0o600 {
			t.Errorf("file %s is %o, want 600", file, perm)
		}
		if strings.Contains(filepath.Base(file), ".tmp-") {
			t.Errorf("a temporary file was left behind: %s", file)
		}
	}
	_ = info
}

func TestStoreRoundTripsRecords(t *testing.T) {
	s := newTestStore(t)
	d := testDelegation("dl-a1b2c3")
	if err := s.Create(d); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.Create(d); err != ErrExists {
		t.Fatalf("creating twice: got %v, want ErrExists", err)
	}
	d.MaxRun = 3
	if err := s.Save(d); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := s.Load(d.ID)
	if err != nil || got.MaxRun != 3 || got.Schema != Schema {
		t.Fatalf("Load: %+v, %v", got, err)
	}
	other := testDelegation("dl-z9y8x7")
	other.CreatedAt = d.CreatedAt.Add(-time.Hour)
	if err := s.Create(other); err != nil {
		t.Fatalf("Create other: %v", err)
	}
	list, err := s.List()
	if err != nil || len(list) != 2 || list[0].ID != other.ID || list[1].ID != d.ID {
		t.Fatalf("List: %d records, %v (oldest first)", len(list), err)
	}
	// The rounds are written out of order on purpose.
	if err := s.SaveRun(testRun(d.ID, 2, RoleReviewer, StatusCompleted)); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	if err := s.SaveRun(testRun(d.ID, 1, RoleImplementer, StatusCompleted)); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	if err := s.SaveRun(testRun(d.ID, 11, RoleAcceptor, StatusCompleted)); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	runs, err := s.Runs(d.ID)
	if err != nil || len(runs) != 3 {
		t.Fatalf("Runs: %d, %v", len(runs), err)
	}
	for i, want := range []int{1, 2, 11} {
		if runs[i].Number != want {
			t.Errorf("round %d is number %d, want %d", i, runs[i].Number, want)
		}
	}
	// Round 1 must not be confused with round 11.
	one, err := s.LoadRun(d.ID, 1)
	if err != nil || one.Role != RoleImplementer {
		t.Fatalf("LoadRun(1): %+v, %v", one, err)
	}
	if _, err := s.LoadRun(d.ID, 3); err != ErrNotFound {
		t.Fatalf("LoadRun(3): got %v, want ErrNotFound", err)
	}
	if _, err := s.LoadRun("../escape", 1); err != ErrBadID {
		t.Fatalf("an id outside the pattern: got %v, want ErrBadID", err)
	}
	hit, err := s.FindRequest(d.ID, "req-acceptor")
	if err != nil || hit.Number != 11 {
		t.Fatalf("FindRequest: %+v, %v", hit, err)
	}
	if _, err := s.FindRequest(d.ID, "req-nobody"); err != ErrNotFound {
		t.Fatalf("FindRequest of a caller that never asked: got %v, want ErrNotFound", err)
	}
	if _, err := s.FindRequest(d.ID, ""); err != ErrNotFound {
		t.Fatalf("FindRequest without an id: got %v, want ErrNotFound", err)
	}
}

func TestStoreReadsARecordMadeBeforeGroups(t *testing.T) {
	s := newTestStore(t)
	id := "dl-a1b2c3"
	if err := os.MkdirAll(s.Dir(id), 0o700); err != nil {
		t.Fatal(err)
	}
	old := `{"schema":1,"delegationId":"dl-a1b2c3","name":"open-agents","repoKey":"binoctal/open-agents","sourceRepo":"/home/nobody/code/open-agents","workspace":"/home/nobody/.open-agents-bridge/worktrees/binoctal__open-agents/delegate-open-agents-1790000000","branch":"delegate/open-agents-1790000000","baseCommit":"0123456789abcdef","maxRun":0,"createdAt":"2026-01-01T00:00:00Z"}`
	if err := os.WriteFile(filepath.Join(s.Dir(id), "delegation.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := s.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if d.Group != "" {
		t.Fatalf("Group = %q, want empty for a record made before groups", d.Group)
	}
}

func TestStoreDropsWhatArrivesAfterTheRoundIsOver(t *testing.T) {
	s := newTestStore(t)
	run := testRun("dl-a1b2c3", 1, RoleImplementer, StatusRunning)
	if err := s.Create(testDelegation(run.DelegationID)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.SaveRun(run); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	if err := s.AppendEvent(run.DelegationID, 1, Event{Type: EventRead, Line: "00:01 读      a.ts"}); err != nil {
		t.Fatalf("AppendEvent while running: %v", err)
	}
	run.Status = StatusCompleted
	run.Finished = true
	if err := s.SaveRun(run); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	late := s.AppendEvent(run.DelegationID, 1, Event{Type: EventRead, Line: "00:09 读      late.ts"})
	if late != ErrRunOver {
		t.Fatalf("an event after the end: got %v, want ErrRunOver", late)
	}
	events, err := s.ReadEvents(run.DelegationID, 1)
	if err != nil || len(events) != 1 {
		t.Fatalf("ReadEvents: %d events, %v", len(events), err)
	}
}

func TestSweepMarksWhatARestartInterrupted(t *testing.T) {
	s := newTestStore(t)
	id := "dl-a1b2c3"
	if err := s.Create(testDelegation(id)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	started := time.Now().Add(-40 * time.Minute)
	running := testRun(id, 1, RoleImplementer, StatusRunning)
	running.StartedAt = &started
	queued := testRun(id, 2, RoleReviewer, StatusQueued)
	done := testRun(id, 3, RoleAcceptor, StatusCompleted)
	refused := testRun(id, 4, RoleReviewer, StatusRefused)
	for _, run := range []Run{running, queued, done, refused} {
		run.RequestID = "r" + run.Role + string(rune('0'+run.Number))
		if err := s.SaveRun(run); err != nil {
			t.Fatalf("SaveRun: %v", err)
		}
	}
	// The bridge comes back: a new store over the same directory.
	restarted := NewStore(filepath.Dir(s.Root()))
	now := time.Now()
	changed, err := restarted.SweepInterrupted(now)
	if err != nil {
		t.Fatalf("SweepInterrupted: %v", err)
	}
	if len(changed) != 2 {
		t.Fatalf("sweep changed %d rounds, want the running and the queued one", len(changed))
	}
	runs, err := restarted.Runs(id)
	if err != nil {
		t.Fatalf("Runs: %v", err)
	}
	want := []string{StatusInterrupted, StatusInterrupted, StatusCompleted, StatusRefused}
	for i, run := range runs {
		if run.Status != want[i] {
			t.Errorf("round %d is %s, want %s", run.Number, run.Status, want[i])
		}
		if run.Status == StatusInterrupted {
			if !run.Finished || run.EndedAt == nil || !strings.Contains(run.Reason, "不会自动重跑") {
				t.Errorf("round %d: finished=%v endedAt=%v reason=%q", run.Number, run.Finished, run.EndedAt, run.Reason)
			}
		}
	}
	if elapsed := runs[0].ElapsedMs; elapsed < 39*time.Minute.Milliseconds() {
		t.Errorf("the interrupted running round keeps no duration: %d ms", elapsed)
	}
	if again, err := restarted.SweepInterrupted(now); err != nil || len(again) != 0 {
		t.Fatalf("a second sweep: %d changed, %v", len(again), err)
	}
}

func TestRecordsAreCutAtTheirCaps(t *testing.T) {
	s := newTestStore(t)
	id := "dl-a1b2c3"
	if err := s.Create(testDelegation(id)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.SaveRun(testRun(id, 1, RoleImplementer, StatusRunning)); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	long := strings.Repeat("改", MaxEventTextChars*3)
	if err := s.AppendEvent(id, 1, Event{Type: EventEdit, Line: "00:01 改      a.ts", Input: long, Command: long, Reason: long}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	events, err := s.ReadEvents(id, 1)
	if err != nil || len(events) != 1 {
		t.Fatalf("ReadEvents: %d, %v", len(events), err)
	}
	for name, field := range map[string]string{"input": events[0].Input, "command": events[0].Command, "reason": events[0].Reason} {
		if size := len([]rune(field)); size != MaxEventTextChars+len([]rune(TruncatedMark)) {
			t.Errorf("%s keeps %d characters, want %d", name, size, MaxEventTextChars+len([]rune(TruncatedMark)))
		}
		if !strings.HasSuffix(field, TruncatedMark) {
			t.Errorf("%s is cut but not marked", name)
		}
	}
	answer := strings.Repeat("答", MaxFinalFileChars+500)
	if err := s.WriteFinal(id, 1, RoleImplementer, answer); err != nil {
		t.Fatalf("WriteFinal: %v", err)
	}
	kept, err := s.ReadFinal(id, 1)
	if err != nil {
		t.Fatalf("ReadFinal: %v", err)
	}
	if size := len([]rune(kept)); size != MaxFinalFileChars+len([]rune(TruncatedMark)) {
		t.Errorf("the answer keeps %d characters, want %d", size, MaxFinalFileChars+len([]rune(TruncatedMark)))
	}
	if !strings.HasSuffix(kept, TruncatedMark) {
		t.Error("the answer is cut but not marked")
	}
	if err := s.WriteFinal(id, 1, RoleCommander, answer); err == nil {
		t.Error("a role that does not run rounds wrote an answer")
	}
}

func TestNoCredentialValueReachesARecord(t *testing.T) {
	s := newTestStore(t)
	cfg := validConfig()
	var values []string
	for _, role := range append([]string{RoleCommander}, DelegatedRoles...) {
		for _, v := range cfg.Profiles[role].Env {
			values = append(values, v)
		}
	}
	s.SetRedactor(NewRedactor(values))
	id := "dl-a1b2c3"
	if err := s.Create(testDelegation(id)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.SaveRun(testRun(id, 1, RoleImplementer, StatusRunning)); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	// A model that prints what it was given: the command, the tool input and
	// its own text all carry the executor's credential.
	leak := "curl -H " + secretValues[0] + " https://example.invalid"
	if err := s.AppendEvent(id, 1, Event{Type: EventRun, Line: "00:01 跑      " + leak, Command: leak, Input: leak, Text: leak}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	if err := s.WritePrompt(id, 1, RoleImplementer, "任务：用 "+secretValues[1]+" 跑一遍"); err != nil {
		t.Fatalf("WritePrompt: %v", err)
	}
	if err := s.WriteFinal(id, 1, RoleImplementer, "完成。令牌是 "+secretValues[2]); err != nil {
		t.Fatalf("WriteFinal: %v", err)
	}
	if err := s.SaveRun(Run{DelegationID: id, Number: 2, Role: RoleReviewer, Status: StatusRefused, Reason: "档案 " + secretValues[3] + " 不可用", Finished: true}); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	_, files := everyFile(t, s.Root())
	if len(files) == 0 {
		t.Fatal("nothing was written")
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		text := string(data)
		for _, v := range secretValues {
			if strings.Contains(text, v) {
				t.Errorf("%s holds a credential value", filepath.Base(file))
			}
		}
	}
	events, err := s.ReadEvents(id, 1)
	if err != nil || len(events) != 1 {
		t.Fatalf("ReadEvents: %d, %v", len(events), err)
	}
	// The event keeps what the call was about, with the value closed.
	if !strings.Contains(events[0].Command, "curl -H "+HiddenMark) {
		t.Errorf("the command lost its shape: %q", events[0].Command)
	}
}

func TestReadEventsLeavesOutATornLastLine(t *testing.T) {
	s := newTestStore(t)
	id := "dl-a1b2c3"
	if err := s.Create(testDelegation(id)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.SaveRun(testRun(id, 1, RoleImplementer, StatusRunning)); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	if err := s.AppendEvent(id, 1, Event{Type: EventRead, Line: "00:01 读      a.ts"}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	// The bridge went down halfway through the next line.
	f, err := os.OpenFile(s.file(id, "runs", "1-implementer.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := f.WriteString(`{"at":"2026-11-29T00:00:00Z","type":"read","li`); err != nil {
		t.Fatalf("write: %v", err)
	}
	f.Close()
	events, err := s.ReadEvents(id, 1)
	if err != nil || len(events) != 1 || events[0].Line != "00:01 读      a.ts" {
		t.Fatalf("ReadEvents: %+v, %v", events, err)
	}
	if err := s.SaveRun(testRun(id, 2, RoleReviewer, StatusQueued)); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	if empty, err := s.ReadEvents(id, 2); err != nil || empty != nil {
		t.Fatalf("ReadEvents of a round without events: %v, %v", empty, err)
	}
}

func TestNewIDHasTheDocumentedShape(t *testing.T) {
	shape := regexp.MustCompile(`^dl-[a-z0-9]{6}$`)
	seen := map[string]bool{}
	for i := 0; i < 300; i++ {
		id := NewID()
		if !shape.MatchString(id) || !ValidID(id) {
			t.Fatalf("id %q is not dl- plus six lower-case letters and digits", id)
		}
		seen[id] = true
	}
	if len(seen) != 300 {
		t.Fatalf("%d of 300 ids are distinct", len(seen))
	}
	s := newTestStore(t)
	if err := s.Create(testDelegation("dl-a1b2c3")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	for i := 0; i < 50; i++ {
		id, err := s.MintID()
		if err != nil || id == "dl-a1b2c3" {
			t.Fatalf("MintID gave %q, %v", id, err)
		}
	}
}

func TestCutMarksWhatItTakes(t *testing.T) {
	if got := Cut("短文本", 10); got != "短文本" {
		t.Errorf("a short text changed: %q", got)
	}
	if got := Cut("一二三四五", 5); got != "一二三四五" {
		t.Errorf("a text exactly at the cap changed: %q", got)
	}
	if got := Cut("一二三四五", 2); got != "一二"+TruncatedMark {
		t.Errorf("a cut text: %q", got)
	}
}

func TestRedactorLeavesOrdinaryTextAlone(t *testing.T) {
	r := NewRedactor([]string{"secret-long-key", "key", "", "abc"})
	text := "the monkey sees a keyboard"
	if got := r.Text(text); got != text {
		t.Errorf("short values must not be replaced: %q", got)
	}
	var none *Redactor
	if got := none.Text(text); got != text {
		t.Errorf("a nil redactor changed the text: %q", got)
	}
	if none.Knows() || NewRedactor(nil).Knows() {
		t.Error("an empty redactor claims to know values")
	}
	nested := NewRedactor([]string{"sk-abcdef", "sk-abcdef-extra"})
	if got := nested.Text("key sk-abcdef-extra end"); strings.Count(got, HiddenMark) != 1 {
		t.Errorf("a value inside another was not replaced whole: %q", got)
	}
}
