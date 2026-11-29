package bridge

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/binoctal/open-agents-bridge/internal/config"
	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/gorilla/websocket"
)

// This file is the G17 replay suite's message sink: a local httptest.Server
// that stands in for the orchestrator. It hosts the WS route the bridge
// dials (/ws/<UserID>) and the HTTP callback route the CallbackManager
// posts to (/api/missions/internal/orchestrator/event). Everything the
// bridge reports — WS uplink and callbacks — is collected into one merged,
// arrival-ordered sequence the assertions run against.
//
// No keys, no network: the shim is this test binary itself (helper-process
// pattern), the "agent" is a committed script fixture, and the sink is
// loopback-only. The suite therefore runs unconditionally in CI — there is
// nothing to skip on and no claude binary to depend on.

// Sink channels, mirroring replay.ChannelWS / replay.ChannelCallback.
const (
	sinkChannelWS       = "ws"
	sinkChannelCallback = "callback"
)

// sinkEvent is one entry of the merged uplink sequence.
type sinkEvent struct {
	Seq     int    // arrival order at the sink
	Channel string // "ws" | "callback"
	Type    string
	Payload json.RawMessage
	// Raw is the frame exactly as it arrived: the whole WS message for the
	// ws channel, the request body for the callback channel. A leak can sit
	// in a field no assertion decodes, so the delegation tests search this.
	Raw json.RawMessage
}

// httpRecord is one HTTP request the bridge sent to the sink: its method,
// its path with the query, and its body.
type httpRecord struct {
	Method string
	Path   string
	Body   string
}

// replaySink records everything the bridge sends: WS messages from the
// server side of the dial, and HTTP callback events.
type replaySink struct {
	t   *testing.T
	srv *httptest.Server
	url string // ws://127.0.0.1:port — what goes into config.ServerURL

	mu      sync.Mutex
	events  []sinkEvent
	notify  chan struct{} // closed+replaced whenever an event arrives
	wsConn  *websocket.Conn
	writeMu sync.Mutex // serializes server-side WS writes
	wsReady chan struct{}

	// httpLog is every HTTP request outside the WS route. It is kept apart
	// from events: the replay golden tests compare event sequences and must
	// not see the bridge's own background traffic.
	httpLog []httpRecord
	// delegationConfig is what /api/bridge/delegation-config answers.
	delegationConfig []byte
	// refuseUpgrades makes the WS route answer 503 while set: the cloud is
	// down and the bridge cannot get its uplink back.
	refuseUpgrades atomic.Bool
	refused        atomic.Int32
	upgrades       atomic.Int32
	wsReadyOnce    sync.Once
}

// maxSinkBody bounds what the sink reads from one HTTP request.
const maxSinkBody = 1 << 20

func newReplaySink(t *testing.T) *replaySink {
	t.Helper()
	s := &replaySink{
		t:       t,
		notify:  make(chan struct{}),
		wsReady: make(chan struct{}),
	}

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	mux := http.NewServeMux()
	// The WS route: the bridge dials /ws/<UserID> with bridge auth query
	// params. The sink accepts any dial — the replay suite tests the bridge
	// side of the link, not the server's auth.
	mux.HandleFunc("/ws/", func(w http.ResponseWriter, r *http.Request) {
		if s.refuseUpgrades.Load() {
			s.refused.Add(1)
			http.Error(w, "cloud is down", http.StatusServiceUnavailable)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.wsConn != nil {
			s.mu.Unlock()
			conn.Close()
			return
		}
		s.wsConn = conn
		s.mu.Unlock()
		s.upgrades.Add(1)
		s.wsReadyOnce.Do(func() { close(s.wsReady) })
		s.readWS(conn)
	})
	// The orchestrator callback route (workflows/callback.go posts here).
	mux.HandleFunc("/api/missions/internal/orchestrator/event", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxSinkBody))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.logHTTP(r, body)
		var ev struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(body, &ev); err != nil || ev.Type == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.record(sinkChannelCallback, ev.Type, ev.Payload, body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	// The delegation config pull. The route exists so the pull is answered
	// like the real cloud would (200 + config JSON); the delegation tests
	// decide what it holds.
	mux.HandleFunc(delegation.ConfigPath, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, maxSinkBody))
		s.logHTTP(r, body)
		s.mu.Lock()
		cfg := s.delegationConfig
		s.mu.Unlock()
		if len(cfg) == 0 {
			cfg = []byte(`{}`)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(cfg)
	})
	// Everything else (rule-sync GETs and friends) gets an empty 200 so the
	// startup syncs succeed and their retries never add noise.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, maxSinkBody))
		s.logHTTP(r, body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	})

	s.srv = httptest.NewServer(mux)
	s.url = "ws://" + s.srv.Listener.Addr().String()
	t.Cleanup(s.srv.Close)
	t.Cleanup(func() {
		s.mu.Lock()
		conn := s.wsConn
		s.mu.Unlock()
		if conn != nil {
			conn.Close()
		}
	})
	return s
}

// readWS drains the bridge's WS uplink into the merged sequence.
func (s *replaySink) readWS(conn *websocket.Conn) {
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var msg struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(data, &msg); err != nil || msg.Type == "" {
			continue
		}
		s.record(sinkChannelWS, msg.Type, msg.Payload, data)
	}
}

// logHTTP records one HTTP request of the bridge, body included: a report
// cannot hide in a body no assertion looks at.
func (s *replaySink) logHTTP(r *http.Request, body []byte) {
	s.mu.Lock()
	s.httpLog = append(s.httpLog, httpRecord{
		Method: r.Method,
		Path:   r.URL.RequestURI(),
		Body:   string(body),
	})
	s.mu.Unlock()
}

func (s *replaySink) record(channel, typ string, payload, raw json.RawMessage) {
	s.mu.Lock()
	// Payloads of live-decoded maps carry no raw bytes — remarshal for a
	// stable comparison basis.
	if payload == nil {
		payload = json.RawMessage("null")
	}
	s.events = append(s.events, sinkEvent{
		Seq:     len(s.events),
		Channel: channel,
		Type:    typ,
		Payload: payload,
		Raw:     raw,
	})
	close(s.notify)
	s.notify = make(chan struct{})
	s.mu.Unlock()
}

// sendTaskAssign dispatches a workflow:task_assign from the orchestrator
// side, exactly as the real server would. attempt is the dispatch generation
// (G19) the real server mints per claim; the suite passes it explicitly so
// fixtures can exercise non-consecutive generations (a self-counting bridge
// would emit 0,1,... and get caught).
func (s *replaySink) sendTaskAssign(jobID, taskID, agent string, attempt int) {
	s.t.Helper()
	msg := Message{
		Type: "workflow:task_assign",
		Payload: map[string]interface{}{
			"jobId":       jobID,
			"taskId":      taskID,
			"agent":       agent,
			"title":       "Replay fixture task " + taskID,
			"description": "Deterministic fixture task for the replay suite.",
			"attempt":     attempt,
		},
		Timestamp: time.Now().UnixMilli(),
	}
	data, err := json.Marshal(msg)
	if err != nil {
		s.t.Fatalf("marshal task_assign: %v", err)
	}
	s.mu.Lock()
	conn := s.wsConn
	s.mu.Unlock()
	if conn == nil {
		s.t.Fatal("sendTaskAssign: bridge WS not connected yet")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
		s.t.Fatalf("write task_assign: %v", err)
	}
}

// sendTaskAnswer delivers the user's answer to a pending [QUESTION], exactly
// as the orchestrator would after POST /tasks/:taskId/answer.
func (s *replaySink) sendTaskAnswer(taskID, answer string) {
	s.t.Helper()
	msg := Message{
		Type: "workflow:task_answer",
		Payload: map[string]interface{}{
			"taskId": taskID,
			"answer": answer,
		},
		Timestamp: time.Now().UnixMilli(),
	}
	data, err := json.Marshal(msg)
	if err != nil {
		s.t.Fatalf("marshal task_answer: %v", err)
	}
	s.mu.Lock()
	conn := s.wsConn
	s.mu.Unlock()
	if conn == nil {
		s.t.Fatal("sendTaskAnswer: bridge WS not connected yet")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
		s.t.Fatalf("write task_answer: %v", err)
	}
}

// sendPermissionResponse delivers the web client's approval, exactly as the
// room would forward it after a user click (or a rule firing).
func (s *replaySink) sendPermissionResponse(id interface{}, optionID string, approved bool) {
	s.t.Helper()
	msg := Message{
		Type: "permission:response",
		Payload: map[string]interface{}{
			"id":        id,
			"machineId": "machine-replay",
			"approved":  approved,
			"optionId":  optionID,
		},
		Timestamp: time.Now().UnixMilli(),
	}
	data, err := json.Marshal(msg)
	if err != nil {
		s.t.Fatalf("marshal permission:response: %v", err)
	}
	s.mu.Lock()
	conn := s.wsConn
	s.mu.Unlock()
	if conn == nil {
		s.t.Fatal("sendPermissionResponse: bridge WS not connected yet")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
		s.t.Fatalf("write permission:response: %v", err)
	}
}

// sendHandshakeMismatch delivers the server's pairing verdict over the WS,
// exactly as the real room would after evaluating a capability report.
func (s *replaySink) sendHandshakeMismatch() {
	s.t.Helper()
	msg := Message{
		Type: "handshake:mismatch",
		Payload: map[string]interface{}{
			"mismatches": []map[string]interface{}{
				{"reason": "callback_unreachable", "detail": "replay sink synthetic verdict"},
			},
		},
		Timestamp: time.Now().UnixMilli(),
	}
	data, err := json.Marshal(msg)
	if err != nil {
		s.t.Fatalf("marshal handshake:mismatch: %v", err)
	}
	s.mu.Lock()
	conn := s.wsConn
	s.mu.Unlock()
	if conn == nil {
		s.t.Fatal("sendHandshakeMismatch: bridge WS not connected yet")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
		s.t.Fatalf("write handshake:mismatch: %v", err)
	}
}

// snapshot returns the merged sequence observed so far.
func (s *replaySink) snapshot() []sinkEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]sinkEvent, len(s.events))
	copy(out, s.events)
	return out
}

// waitFor blocks until an event matching pred arrives, or the timeout
// fires. The timeout error lists everything that DID arrive, so a failure
// reads as "event X missing — here is what the bridge actually sent"
// instead of a bare deadline.
func (s *replaySink) waitFor(timeout time.Duration, desc string, pred func(sinkEvent) bool) sinkEvent {
	deadline := time.Now().Add(timeout)
	for {
		s.mu.Lock()
		for _, ev := range s.events {
			if pred(ev) {
				s.mu.Unlock()
				return ev
			}
		}
		notify := s.notify
		s.mu.Unlock()

		timeUntilDeadline := time.Until(deadline)
		if timeUntilDeadline <= 0 {
			var seen []string
			for _, ev := range s.snapshot() {
				seen = append(seen, fmt.Sprintf("%s %s", ev.Channel, ev.Type))
			}
			s.t.Fatalf("timed out after %v waiting for %s; events seen so far: %v",
				timeout, desc, seen)
		}
		select {
		case <-notify:
		case <-time.After(minDuration(timeUntilDeadline, 100*time.Millisecond)):
			// Safety poll: catches events recorded before we grabbed notify.
		}
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

// --- add-local-delegation ---------------------------------------------------
//
// The delegation tests need four things the replay suite did not: the WS cut
// from the cloud side, the reconnect held, every HTTP request, and a way to
// send a message the suite has no typed sender for.

// dropWS cuts the WebSocket from the cloud side, as a network outage would.
// The next dial of the bridge is accepted again.
func (s *replaySink) dropWS() {
	s.mu.Lock()
	conn := s.wsConn
	s.wsConn = nil
	s.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

// refuseReconnects makes the WS route answer 503 while on.
func (s *replaySink) refuseReconnects(on bool) { s.refuseUpgrades.Store(on) }

func (s *replaySink) setDelegationConfig(body []byte) {
	s.mu.Lock()
	s.delegationConfig = body
	s.mu.Unlock()
}

// mark returns watermarks over the event sequence and the HTTP log.
func (s *replaySink) mark() (events, http int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events), len(s.httpLog)
}

func (s *replaySink) httpSnapshot() []httpRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]httpRecord, len(s.httpLog))
	copy(out, s.httpLog)
	return out
}

// waitUpgrades blocks until the sink has accepted n dials of the bridge.
func (s *replaySink) waitUpgrades(t *testing.T, n int32) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for s.upgrades.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("the bridge dialed the sink %d times, expected at least %d",
				s.upgrades.Load(), n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitRefused blocks until the sink has turned at least n dials away.
func (s *replaySink) waitRefused(t *testing.T, n int32) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for s.refused.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("the sink turned %d dials away, expected at least %d", s.refused.Load(), n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// send delivers one message from the cloud side over the WS.
func (s *replaySink) send(t *testing.T, typ string, payload any) {
	t.Helper()
	data, err := json.Marshal(Message{Type: typ, Payload: payload, Timestamp: time.Now().UnixMilli()})
	if err != nil {
		t.Fatalf("marshal %s: %v", typ, err)
	}
	s.mu.Lock()
	conn := s.wsConn
	s.mu.Unlock()
	if conn == nil {
		t.Fatalf("send %s: the bridge WS is not connected", typ)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
		t.Fatalf("write %s: %v", typ, err)
	}
}

// payloadString digs a nested string field out of a JSON payload.
func payloadString(t *testing.T, ev sinkEvent, fields ...string) string {
	t.Helper()
	var cur any
	if err := json.Unmarshal(ev.Payload, &cur); err != nil {
		t.Fatalf("event %s %s: payload is not JSON: %s", ev.Channel, ev.Type, ev.Payload)
	}
	for _, f := range fields {
		m, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("event %s %s: payload is not an object at field %q", ev.Channel, ev.Type, f)
		}
		cur, ok = m[f]
		if !ok {
			t.Fatalf("event %s %s: no field %q in payload %s", ev.Channel, ev.Type, f, ev.Payload)
		}
	}
	str, ok := cur.(string)
	if !ok {
		t.Fatalf("event %s %s: field %q is not a string", ev.Channel, ev.Type, fields[len(fields)-1])
	}
	return str
}

// payloadInt digs a nested numeric field out of a JSON payload.
func payloadInt(t *testing.T, ev sinkEvent, fields ...string) int {
	t.Helper()
	var cur any
	if err := json.Unmarshal(ev.Payload, &cur); err != nil {
		t.Fatalf("event %s %s: payload is not JSON: %s", ev.Channel, ev.Type, ev.Payload)
	}
	for _, f := range fields {
		m, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("event %s %s: payload is not an object at field %q", ev.Channel, ev.Type, f)
		}
		cur, ok = m[f]
		if !ok {
			t.Fatalf("event %s %s: no field %q in payload %s", ev.Channel, ev.Type, f, ev.Payload)
		}
	}
	n, ok := cur.(float64)
	if !ok {
		t.Fatalf("event %s %s: field %q is not a number", ev.Channel, ev.Type, fields[len(fields)-1])
	}
	return int(n)
}

// startReplayBridge boots a real Bridge against the sink with the replay
// cliType wired through the environment (design D4): the shim is this test
// binary, the script is scriptPath. maxConcurrent sets the process pool
// size. The bridge is torn down via Stop() in t.Cleanup.
func startReplayBridge(t *testing.T, sink *replaySink, scriptPath string, maxConcurrent int) *Bridge {
	t.Helper()
	return startReplayBridgeWith(t, sink, scriptPath, maxConcurrent, nil)
}

// startReplayBridgeWith is startReplayBridge with one step more: prepare
// runs once HOME is isolated and before the bridge is built, with the path
// of the isolated home.
func startReplayBridgeWith(t *testing.T, sink *replaySink, scriptPath string, maxConcurrent int, prepare func(home string)) *Bridge {
	t.Helper()

	// HOME isolation keeps the session store and config dir out of the real
	// home; the socket dir keeps the permission unix socket collision-free.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("OPEN_AGENTS_SOCKET_DIR", filepath.Join(home, "sock"))
	t.Setenv("OA_REPLAY_SHIM", os.Args[0])
	t.Setenv("OA_REPLAY_SHIM_ARGS", "-test.run=TestReplayAgentHelper")
	t.Setenv("OA_REPLAY_SCRIPT", scriptPath)
	// The bridge provisions the pinned ACP agent in the background when it
	// starts. In a home of the test's own it would find nothing installed and
	// run a real npm install — against the registry, and outliving the test
	// when the bridge is torn down first. What the installer looks for is
	// written here, so it has nothing to do.
	satisfyClaudeAgentInstall(t, home)
	if prepare != nil {
		prepare(home)
	}

	cfg := &config.Config{
		UserID:       "user-replay",
		MachineID:    "machine-replay",
		MachineToken: "token-replay",
		ServerURL:    sink.url,
		// No E2EE keys: uplink stays plaintext, which is what the sink parses.
	}

	// The task_result callback embeds `git status --porcelain` truth from the
	// session workDir ("." = this process's cwd). Chdir into an isolated
	// plain temp dir (no .git anywhere up the chain, so nothing is collected)
	// — otherwise the developer's dirty bridge checkout leaks into the
	// payload and the golden replay is nondeterministic. The shim script path
	// was absolutized above; sessions spawn with cwd "." from here on.
	prevWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatalf("chdir to isolated workdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(prevWd) })

	b, err := New(cfg)
	if err != nil {
		t.Fatalf("bridge.New: %v", err)
	}
	b.sessions.SetMaxConcurrent(maxConcurrent)

	t.Cleanup(b.Stop)

	done := make(chan error, 1)
	go func() { done <- b.Start() }()

	select {
	case <-sink.wsReady:
	case err := <-done:
		t.Fatalf("bridge exited during startup: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("bridge never dialed the sink WS")
	}

	// Surface a late Start() failure (e.g. connect error after a reconnect)
	// instead of letting the assertions time out with no clue.
	go func() {
		if err := <-done; err != nil {
			t.Errorf("bridge.Start returned error: %v", err)
		}
	}()
	return b
}

// fixtureScript returns the absolute path of a committed replay fixture,
// anchored to this source file (not the process cwd — startReplayBridge
// chdirs into an isolated dir for deterministic changedFiles collection).
func fixtureScript(t *testing.T, name string) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed for fixture path anchor")
	}
	return filepath.Join(filepath.Dir(thisFile), "..", "..", "test", "fixtures", "replay", name)
}
