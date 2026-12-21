package bridge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/binoctal/open-agents-bridge/internal/api"
	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/delegation"
	delegationworkspace "github.com/binoctal/open-agents-bridge/internal/delegation/workspace"
)

type sessionReportCapture struct {
	server  *httptest.Server
	reports chan api.SessionReport
}

func newSessionReportCapture(t *testing.T) *sessionReportCapture {
	t.Helper()
	capture := &sessionReportCapture{reports: make(chan api.SessionReport, 20)}
	capture.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/bridge/sessions" {
			http.NotFound(w, r)
			return
		}
		var report api.SessionReport
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		capture.reports <- report
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(capture.server.Close)
	return capture
}

func newSessionReportBridge(t *testing.T, capture *sessionReportCapture) *Bridge {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OA_REPLAY_SHIM", os.Args[0])
	t.Setenv("OA_REPLAY_SHIM_ARGS", "-test.run=TestReplayAgentHelper")
	t.Setenv("OA_REPLAY_SCRIPT", fixtureScript(t, "success.script.jsonl"))
	b := newSendBridge(t)
	b.config.ServerURL = capture.server.URL
	b.config.MachineToken = "tok"
	b.apiClient = api.NewClient(b.config)
	return b
}

func startSessionReportSession(t *testing.T, b *Bridge, sessionID, workDir, initialCommand string) {
	t.Helper()
	payload := map[string]interface{}{
		"sessionId": sessionID,
		"cliType":   "replay",
		"workDir":   workDir,
	}
	if initialCommand != "" {
		payload["command"] = initialCommand
	}
	b.handleSessionStart(Message{
		Type:      "session:start",
		Payload:   payload,
		Timestamp: time.Now().UnixMilli(),
	})
	if b.sessions.Get(sessionID) == nil {
		t.Fatalf("session %s was not created", sessionID)
	}
}

func nextSessionReport(t *testing.T, capture *sessionReportCapture) api.SessionReport {
	t.Helper()
	select {
	case report := <-capture.reports:
		return report
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for a session report")
		return api.SessionReport{}
	}
}

func assertNoSessionReport(t *testing.T, capture *sessionReportCapture) {
	t.Helper()
	select {
	case report := <-capture.reports:
		t.Fatalf("unexpected extra session report: %+v", report)
	case <-time.After(250 * time.Millisecond):
	}
}

func sendSessionReportMessage(t *testing.T, b *Bridge, sessionID, content string) {
	t.Helper()
	b.handleSessionSend(Message{
		Type: "session:send",
		Payload: map[string]interface{}{
			"sessionId": sessionID,
			"content":   content,
		},
		Timestamp: time.Now().UnixMilli(),
	})
}

func TestSessionTitleReportedOnceForFirstMessage(t *testing.T) {
	capture := newSessionReportCapture(t)
	b := newSessionReportBridge(t, capture)
	dir := FixtureWorkspace(t)
	sessionID := "sess-title-first"

	startSessionReportSession(t, b, sessionID, dir, "")
	initial := nextSessionReport(t, capture)
	if initial.Project != filepath.Base(dir) {
		t.Errorf("initial project = %q, want %q", initial.Project, filepath.Base(dir))
	}
	if initial.Title != "" || initial.DelegationID != "" {
		t.Errorf("ordinary initial report title/delegationId = %q/%q, want empty", initial.Title, initial.DelegationID)
	}

	content := strings.Repeat("一二三四五", 7)
	sendSessionReportMessage(t, b, sessionID, content)
	titled := nextSessionReport(t, capture)
	wantTitle := strings.Repeat("一二三四五", 6)
	if titled.Title != wantTitle {
		t.Errorf("title = %q, want first 30 characters %q", titled.Title, wantTitle)
	}
	if got := len([]rune(titled.Title)); got != 30 {
		t.Errorf("title length = %d characters, want 30", got)
	}
	if !utf8.ValidString(titled.Title) {
		t.Errorf("title is not valid UTF-8: %q", titled.Title)
	}
	if titled.Project != filepath.Base(dir) {
		t.Errorf("title report project = %q, want %q", titled.Project, filepath.Base(dir))
	}

	sendSessionReportMessage(t, b, sessionID, "second message")
	assertNoSessionReport(t, capture)
	if err := b.sessions.Stop(sessionID); err != nil {
		t.Fatalf("stop: %v", err)
	}
}

func TestSessionTitleUsesInitialCommandOnlyOnce(t *testing.T) {
	capture := newSessionReportCapture(t)
	b := newSessionReportBridge(t, capture)
	dir := FixtureWorkspace(t)
	sessionID := "sess-title-initial"

	startSessionReportSession(t, b, sessionID, dir, "  hello\n\tworld  ")
	first := nextSessionReport(t, capture)
	second := nextSessionReport(t, capture)
	titles := 0
	for _, report := range []api.SessionReport{first, second} {
		if report.Title == "" {
			continue
		}
		titles++
		if report.Title != "hello world" {
			t.Errorf("initial-command title = %q, want %q", report.Title, "hello world")
		}
	}
	if titles != 1 {
		t.Fatalf("reports with a title = %d, want 1 (reports: %+v, %+v)", titles, first, second)
	}

	sendSessionReportMessage(t, b, sessionID, "another message")
	assertNoSessionReport(t, capture)
	if err := b.sessions.Stop(sessionID); err != nil {
		t.Fatalf("stop: %v", err)
	}
}

func TestInitialCommandSessionReportReturnsBeforeTitleReportStarts(t *testing.T) {
	initialStarted := make(chan struct{})
	titleStarted := make(chan struct{})
	releaseInitial := make(chan struct{})
	var initialOnce, titleOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseInitial) }) }

	var mu sync.Mutex
	var events []string
	initialReturned := false
	titleBeforeInitialReturn := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/bridge/sessions" {
			http.NotFound(w, r)
			return
		}
		var report api.SessionReport
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if report.Title != "" {
			titleOnce.Do(func() { close(titleStarted) })
			mu.Lock()
			events = append(events, "title-start")
			if !initialReturned {
				titleBeforeInitialReturn = true
			}
			mu.Unlock()
		} else {
			mu.Lock()
			events = append(events, "initial-start")
			mu.Unlock()
			initialOnce.Do(func() { close(initialStarted) })
			<-releaseInitial
			mu.Lock()
			events = append(events, "initial-end")
			initialReturned = true
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(func() {
		release()
		server.Close()
	})

	t.Setenv("HOME", t.TempDir())
	t.Setenv("OA_REPLAY_SHIM", os.Args[0])
	t.Setenv("OA_REPLAY_SHIM_ARGS", "-test.run=TestReplayAgentHelper")
	t.Setenv("OA_REPLAY_SCRIPT", fixtureScript(t, "success.script.jsonl"))
	b := newSendBridge(t)
	b.config.ServerURL = server.URL
	b.config.MachineToken = "tok"
	b.apiClient = api.NewClient(b.config)
	dir := FixtureWorkspace(t)
	sessionID := "sess-title-ordered"

	startSessionReportSession(t, b, sessionID, dir, "initial command")
	select {
	case <-initialStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the initial session report")
	}

	earlyTitle := false
	select {
	case <-titleStarted:
		earlyTitle = true
	case <-time.After(200 * time.Millisecond):
	}
	release()

	select {
	case <-titleStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the initial-command title report")
	}
	mu.Lock()
	violation := titleBeforeInitialReturn
	gotEvents := append([]string(nil), events...)
	mu.Unlock()
	if earlyTitle || violation {
		t.Errorf("the title report started before the initial session report returned (early=%v, overlap=%v)", earlyTitle, violation)
	}
	if len(gotEvents) != 3 || gotEvents[0] != "initial-start" || gotEvents[1] != "initial-end" || gotEvents[2] != "title-start" {
		t.Errorf("session report arrival order = %v, want [initial-start initial-end title-start]", gotEvents)
	}
	if err := b.sessions.Stop(sessionID); err != nil {
		t.Fatalf("stop: %v", err)
	}
}

func TestSessionTitleEmptyAfterFoldingIsNotReported(t *testing.T) {
	capture := newSessionReportCapture(t)
	b := newSessionReportBridge(t, capture)
	dir := FixtureWorkspace(t)
	sessionID := "sess-title-empty"

	startSessionReportSession(t, b, sessionID, dir, "")
	_ = nextSessionReport(t, capture)
	sendSessionReportMessage(t, b, sessionID, " \n\t ")
	assertNoSessionReport(t, capture)

	sendSessionReportMessage(t, b, sessionID, "  真正的\n第一条消息  ")
	titled := nextSessionReport(t, capture)
	if titled.Title != "真正的 第一条消息" {
		t.Errorf("title after a blank first message = %q, want %q", titled.Title, "真正的 第一条消息")
	}
	if err := b.sessions.Stop(sessionID); err != nil {
		t.Fatalf("stop: %v", err)
	}
}

func TestSessionTitleNotReportedAfterSessionStop(t *testing.T) {
	capture := newSessionReportCapture(t)
	b := newSessionReportBridge(t, capture)
	dir := FixtureWorkspace(t)
	sessionID := "sess-title-stopped"

	startSessionReportSession(t, b, sessionID, dir, "")
	_ = nextSessionReport(t, capture)
	if err := b.sessions.Stop(sessionID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	sendSessionReportMessage(t, b, sessionID, "too late")
	assertNoSessionReport(t, capture)
}

func TestReportSessionTitleDirectlyAfterSessionStopSendsNothing(t *testing.T) {
	capture := newSessionReportCapture(t)
	b := newSessionReportBridge(t, capture)
	dir := FixtureWorkspace(t)
	sessionID := "sess-title-direct-stopped"

	startSessionReportSession(t, b, sessionID, dir, "")
	_ = nextSessionReport(t, capture)
	b.handleSessionStop(Message{
		Type:      "session:stop",
		Payload:   map[string]interface{}{"sessionId": sessionID},
		Timestamp: time.Now().UnixMilli(),
	})

	b.reportSessionTitle(sessionID, "replay", dir, "acp", "too late")
	assertNoSessionReport(t, capture)
}

func TestSessionTitleReportedAgainWhenSameIDStartsAfterStop(t *testing.T) {
	capture := newSessionReportCapture(t)
	b := newSessionReportBridge(t, capture)
	dir := FixtureWorkspace(t)
	sessionID := "sess-title-restarted"

	startSessionReportSession(t, b, sessionID, dir, "")
	_ = nextSessionReport(t, capture)
	sendSessionReportMessage(t, b, sessionID, "first life")
	firstTitle := nextSessionReport(t, capture)
	if firstTitle.Title != "first life" {
		t.Fatalf("first-life title = %q, want first life", firstTitle.Title)
	}
	b.handleSessionStop(Message{
		Type:      "session:stop",
		Payload:   map[string]interface{}{"sessionId": sessionID},
		Timestamp: time.Now().UnixMilli(),
	})

	startSessionReportSession(t, b, sessionID, dir, "")
	secondInitial := nextSessionReport(t, capture)
	if secondInitial.Title != "" {
		t.Fatalf("restarted initial report title = %q, want empty", secondInitial.Title)
	}
	sendSessionReportMessage(t, b, sessionID, "second life")
	secondTitle := nextSessionReport(t, capture)
	if secondTitle.Title != "second life" {
		t.Fatalf("second-life title = %q, want second life", secondTitle.Title)
	}
	b.handleSessionStop(Message{
		Type:      "session:stop",
		Payload:   map[string]interface{}{"sessionId": sessionID},
		Timestamp: time.Now().UnixMilli(),
	})
}

func writeSessionReportDelegation(t *testing.T, store *delegation.Store, record delegation.Delegation) {
	t.Helper()
	if err := store.Create(record); err != nil {
		t.Fatalf("create delegation record: %v", err)
	}
}

func sessionReportDelegationFixture(t *testing.T, b *Bridge) (*delegation.Store, delegation.Delegation, string, string) {
	t.Helper()
	base := t.TempDir()
	workspaceRoot := filepath.Join(base, "a")
	nearMiss := filepath.Join(base, "ab")
	if err := os.MkdirAll(filepath.Join(workspaceRoot, "child"), 0o755); err != nil {
		t.Fatalf("mkdir workspace child: %v", err)
	}
	if err := os.MkdirAll(nearMiss, 0o755); err != nil {
		t.Fatalf("mkdir near miss: %v", err)
	}
	store := delegation.NewStore(config.ConfigDir())
	record := delegation.Delegation{
		ID:         "dl-abc123",
		Name:       "fallback-name",
		Title:      "委托标题",
		Project:    "acme/project",
		Workspace:  workspaceRoot,
		MaxRun:     1,
		CreatedAt:  time.Now(),
		SourceRepo: base,
	}
	b.delegation = &delegation.Manager{}
	return store, record, workspaceRoot, nearMiss
}

func TestDelegationSessionReportMetadata(t *testing.T) {
	capture := newSessionReportCapture(t)
	b := newSessionReportBridge(t, capture)
	store, record, workspaceRoot, nearMiss := sessionReportDelegationFixture(t, b)
	writeSessionReportDelegation(t, store, record)

	for _, tc := range []struct {
		name         string
		workDir      string
		delegationID string
		project      string
		title        string
	}{
		{"workspace root", workspaceRoot, "dl-abc123", "acme/project", "委托标题"},
		{"workspace child", filepath.Join(workspaceRoot, "child"), "dl-abc123", "acme/project", "委托标题"},
		{"unrelated prefix sibling", nearMiss, "", filepath.Base(nearMiss), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b.ReportSessionToAPI("sess-"+strings.ReplaceAll(tc.name, " ", "-"), "claude", tc.workDir, "active", "acp")
			report := nextSessionReport(t, capture)
			if report.DelegationID != tc.delegationID {
				t.Errorf("delegationId = %q, want %q", report.DelegationID, tc.delegationID)
			}
			if report.Project != tc.project {
				t.Errorf("project = %q, want %q", report.Project, tc.project)
			}
			if report.Title != tc.title {
				t.Errorf("title = %q, want %q", report.Title, tc.title)
			}
		})
	}

	fallbackRoot := t.TempDir()
	fallback := delegation.Delegation{
		ID:        "dl-def456",
		Name:      "任务名",
		Workspace: fallbackRoot,
		CreatedAt: time.Now(),
	}
	writeSessionReportDelegation(t, store, fallback)
	b.ReportSessionToAPI("sess-delegation-fallbacks", "claude", fallbackRoot, "active", "acp")
	report := nextSessionReport(t, capture)
	if report.DelegationID != "dl-def456" {
		t.Errorf("fallback delegationId = %q, want dl-def456", report.DelegationID)
	}
	if report.Project != filepath.Base(fallbackRoot) {
		t.Errorf("empty delegation project fallback = %q, want %q", report.Project, filepath.Base(fallbackRoot))
	}
	if report.Title != "任务名" {
		t.Errorf("empty delegation title fallback = %q, want 任务名", report.Title)
	}
}

func TestDelegationRecordContainsWorkspaceRootAndRepos(t *testing.T) {
	base := t.TempDir()
	workspacePath := filepath.Join(base, "workspace")
	rootPath := filepath.Join(base, "root")
	repoPath := filepath.Join(base, "repo")
	for _, path := range []string{workspacePath, rootPath, repoPath} {
		if err := os.MkdirAll(filepath.Join(path, "child"), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
	}
	record := delegation.Delegation{
		Workspace: workspacePath,
		Root:      rootPath,
		Repos:     []delegationworkspace.RepoTree{{Path: repoPath}},
	}
	for _, path := range []string{workspacePath, rootPath, repoPath} {
		if !delegationRecordContains(record, filepath.Join(path, "child")) {
			t.Errorf("%s child must count as inside the delegation", path)
		}
	}
	if delegationRecordContains(record, filepath.Join(base, "workspace-other")) {
		t.Error("a sibling sharing only a path prefix must not count as inside the delegation")
	}
}

func TestDelegationSessionHasNoFirstMessageTitleReport(t *testing.T) {
	capture := newSessionReportCapture(t)
	b := newSessionReportBridge(t, capture)
	store, record, workspaceRoot, _ := sessionReportDelegationFixture(t, b)
	writeSessionReportDelegation(t, store, record)
	sessionID := "sess-delegated-title"

	startSessionReportSession(t, b, sessionID, workspaceRoot, "")
	initial := nextSessionReport(t, capture)
	if initial.DelegationID != "dl-abc123" || initial.Project != "acme/project" || initial.Title != "委托标题" {
		t.Fatalf("initial delegated report = %+v, want delegationId dl-abc123, project acme/project, title 委托标题", initial)
	}

	sendSessionReportMessage(t, b, sessionID, "用户的第一条消息")
	assertNoSessionReport(t, capture)
	if err := b.sessions.Stop(sessionID); err != nil {
		t.Fatalf("stop: %v", err)
	}
}

func TestDelegationRecordIgnoredWhenDelegationManagerIsOff(t *testing.T) {
	capture := newSessionReportCapture(t)
	b := newSessionReportBridge(t, capture)
	workspaceRoot := t.TempDir()
	store := delegation.NewStore(config.ConfigDir())
	writeSessionReportDelegation(t, store, delegation.Delegation{
		ID:        "dl-abc123",
		Name:      "任务名",
		Title:     "委托标题",
		Project:   "acme/project",
		Workspace: workspaceRoot,
		CreatedAt: time.Now(),
	})

	b.ReportSessionToAPI("sess-delegation-off", "claude", workspaceRoot, "active", "acp")
	report := nextSessionReport(t, capture)
	if report.DelegationID != "" || report.Title != "" {
		t.Errorf("a bridge without delegation must not report delegation metadata: %+v", report)
	}
	if report.Project != filepath.Base(workspaceRoot) {
		t.Errorf("ordinary project = %q, want %q", report.Project, filepath.Base(workspaceRoot))
	}
}

func TestDelegationReadFailureFallsBackToOrdinarySessionReport(t *testing.T) {
	capture := newSessionReportCapture(t)
	b := newSessionReportBridge(t, capture)
	store, record, workspaceRoot, _ := sessionReportDelegationFixture(t, b)
	writeSessionReportDelegation(t, store, record)
	if err := os.WriteFile(filepath.Join(store.Dir(record.ID), "delegation.json"), []byte("{"), 0o644); err != nil {
		t.Fatalf("corrupt delegation record: %v", err)
	}

	b.ReportSessionToAPI("sess-corrupt-delegation", "claude", workspaceRoot, "active", "acp")
	report := nextSessionReport(t, capture)
	if report.DelegationID != "" || report.Title != "" {
		t.Errorf("corrupt delegation record produced delegation metadata: %+v", report)
	}
	if report.Project != filepath.Base(workspaceRoot) {
		t.Errorf("fallback project = %q, want %q", report.Project, filepath.Base(workspaceRoot))
	}
}

func TestSessionReportNewFieldsOmitEmpty(t *testing.T) {
	data, err := json.Marshal(api.SessionReport{SessionID: "s", CLIType: "claude", WorkDir: "/work", Status: "active"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var fields map[string]interface{}
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, field := range []string{"sessionId", "cliType", "workDir", "status"} {
		if _, ok := fields[field]; !ok {
			t.Errorf("existing field %s missing from %s", field, data)
		}
	}
	for _, field := range []string{"project", "title", "delegationId"} {
		if _, ok := fields[field]; ok {
			t.Errorf("empty new field %s must be omitted from %s", field, data)
		}
	}
}
