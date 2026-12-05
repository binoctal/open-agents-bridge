package protocol

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 2026-12-05 prod: the GLM webReader tool answered with a single 1,485,447-byte
// JSON-RPC line on stdout. readMessages used a bufio.Scanner with a 1MB cap;
// "token too long" fell out of the loop, the EOF path reported a healthy
// engine as dead with a made-up exit code 1, and the engine ran on ~20s more
// while nothing was reading its output.

// agentReading takes a script body run after the two handshake reads, and
// returns the full agent script: it answers initialize and session/new, then
// does whatever the body does.
func agentReading(body string) string {
	return `read l; echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentInfo":{"name":"long","version":"1"}}}'
read l; echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s1"}}'
` + body
}

// chunkFrame is a session/update frame carrying a text chunk.
func chunkFrame(text string) string {
	return `{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` +
		text + `"}}}}`
}

func collectMessages(a *ACPAdapter) chan Message {
	msgs := make(chan Message, 64)
	a.Subscribe(func(m Message) { msgs <- m })
	return msgs
}

// waitForText returns when a content message carrying want arrives, or fails
// the test at the deadline. It skips over status and error noise.
func waitForText(t *testing.T, msgs <-chan Message, want string) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case m := <-msgs:
			if content, _ := m.Content.(string); m.Type == MessageTypeContent && strings.Contains(content, want) {
				return
			}
		case <-deadline:
			t.Fatalf("no content message carried %q", want)
		}
	}
}

// A line past a megabyte — bigger than the old 1MB Scanner cap — is read,
// parsed and delivered, and the messages after it still arrive: the
// connection never noticed.
func TestACPReadMessagesHandlesMegabyteLines(t *testing.T) {
	dir := t.TempDir()
	payload := filepath.Join(dir, "big.json")
	big := chunkFrame(strings.Repeat("x", 2<<20)) // 2MB of text inside one frame
	if err := os.WriteFile(payload, []byte(big+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	agent := agentReading("cat " + payload + "\n" +
		`echo '` + chunkFrame("after the long line") + `'` + "\nsleep 2")

	a := NewACPAdapter()
	defer a.Disconnect()
	msgs := collectMessages(a)
	if err := a.Connect(AdapterConfig{Command: "sh", Args: []string{"-c", agent}, WorkDir: dir}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	waitForText(t, msgs, "after the long line")
	if !a.IsConnected() {
		t.Fatal("the connection died on a long line")
	}
	// No status carrying an exit code: the engine did not die.
	for done := false; !done; {
		select {
		case m := <-msgs:
			if m.Type == MessageTypeStatus {
				if _, ok := m.Meta["exit_code"]; ok {
					t.Fatalf("a status with an exit code was sent: %+v", m)
				}
			}
		default:
			done = true
		}
	}
}

// A line over the cap is dropped with a local log line, and reading goes on:
// the next messages are delivered and the connection stays up.
func TestACPReadMessagesDropsLinesOverTheCapAndReadsOn(t *testing.T) {
	old := maxStdoutLine
	maxStdoutLine = 1024
	t.Cleanup(func() { maxStdoutLine = old })

	over := chunkFrame(strings.Repeat("y", 64<<10)) // way past the shortened cap
	agent := agentReading("printf '%s\\n' '" + over + "'\n" +
		`echo '` + chunkFrame("after the dropped line") + `'` + "\nsleep 2")

	a := NewACPAdapter()
	defer a.Disconnect()
	msgs := collectMessages(a)
	if err := a.Connect(AdapterConfig{Command: "sh", Args: []string{"-c", agent}, WorkDir: t.TempDir()}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	waitForText(t, msgs, "after the dropped line")
	if !a.IsConnected() {
		t.Fatal("the connection died on the dropped line")
	}
	// The dropped frame never reached the session.
	for done := false; !done; {
		select {
		case m := <-msgs:
			if content, _ := m.Content.(string); strings.Contains(content, "yyyy") {
				t.Fatal("the over-cap line was delivered")
			}
		default:
			done = true
		}
	}
}

// stderr keeps flowing whatever the engine prints: a line past the cap is
// truncated, and the error after it is still forwarded.
func TestACPReadErrorsTruncatesLongLinesAndReadsOn(t *testing.T) {
	dir := t.TempDir()
	payload := filepath.Join(dir, "long.txt")
	if err := os.WriteFile(payload, []byte(strings.Repeat("e", 200<<10)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	agent := agentReading("cat " + payload + " >&2\n" +
		"echo 'fatal: the engine broke for real' >&2\n" +
		"read l\nsleep 2")

	a := NewACPAdapter()
	defer a.Disconnect()
	msgs := collectMessages(a)
	if err := a.Connect(AdapterConfig{Command: "sh", Args: []string{"-c", agent}, WorkDir: dir}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	deadline := time.After(15 * time.Second)
	for {
		select {
		case m := <-msgs:
			if m.Type != MessageTypeError {
				continue
			}
			content, _ := m.Content.(string)
			if strings.Contains(content, "fatal: the engine broke for real") {
				if strings.Contains(content, "eeee") {
					t.Fatalf("the long stderr line was forwarded whole: %d bytes", len(content))
				}
				return // the later error arrived: reading never stopped
			}
		case <-deadline:
			t.Fatal("the error after the long stderr line was never forwarded")
		}
	}
}

// A stdout read error is a broken pipe, not the engine's death: the report
// names the failure, no exit-code status is invented, and the engine is torn
// down.
func TestACPStdoutReadErrorReportsTheRealReason(t *testing.T) {
	a := NewACPAdapter()
	defer a.Disconnect()
	msgs := collectMessages(a)
	a.stdout = failingReader{err: errors.New("read tcp 127.0.0.1:1->2: connection reset by peer")}
	a.procExited = make(chan struct{})
	a.connected.Store(true)

	done := make(chan struct{})
	go func() { a.readMessages(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("readMessages did not return")
	}

	var reason string
	var exitCodeSeen bool
	for drained := false; !drained; {
		select {
		case m := <-msgs:
			if content, _ := m.Content.(string); m.Type == MessageTypeError {
				reason = content
			}
			if m.Type == MessageTypeStatus {
				if _, ok := m.Meta["exit_code"]; ok {
					exitCodeSeen = true
				}
			}
		default:
			drained = true
		}
	}
	if !strings.Contains(reason, "读取引擎输出失败") || !strings.Contains(reason, "connection reset") {
		t.Fatalf("the report = %q, want the real read failure under its own name", reason)
	}
	if exitCodeSeen {
		t.Fatal("a read error was reported as an engine exit code")
	}
	// The teardown runs in Disconnect, started by stdoutReadFailed on its own
	// goroutine: wait for the flag it clears instead of racing it.
	for deadline := time.Now().Add(10 * time.Second); a.IsConnected() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if a.IsConnected() {
		t.Fatal("the adapter stayed connected after stdout failed")
	}
}

// failingReader hands out one error and nothing else.
type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

func (f failingReader) Close() error { return nil }

// A stdout read error must not leave the engine running as an orphan: the
// teardown the old bug skipped — connected was cleared before Disconnect
// could see it, so killProcessGroup and the rest never ran — ends the
// process group. A `sleep 60` engine is gone within seconds of the break,
// not when its sleep runs out; and the break is still never reported as an
// exit code.
func TestACPStdoutReadErrorEndsTheEngineProcess(t *testing.T) {
	agent := agentReading("sleep 60")
	a := NewACPAdapter()
	defer a.Disconnect()
	msgs := collectMessages(a)
	if err := a.Connect(AdapterConfig{Command: "sh", Args: []string{"-c", agent}, WorkDir: t.TempDir()}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	pid := a.cmd.Process.Pid

	// Break the pipe the reader is on: closing it makes the next read fail
	// with "file already closed" — a real read error, not EOF.
	if err := a.stdout.Close(); err != nil {
		t.Fatal(err)
	}

	select {
	case <-a.procExited:
	case <-time.After(10 * time.Second):
		t.Fatalf("the engine (pid %d, sleeping 60s) survived the stdout read error", pid)
	}
	if a.IsConnected() {
		t.Fatal("the adapter stayed connected after stdout failed")
	}
	for drained := false; !drained; {
		select {
		case m := <-msgs:
			if m.Type == MessageTypeStatus {
				if _, ok := m.Meta["exit_code"]; ok {
					t.Fatalf("a read error was reported as an exit code: %+v", m)
				}
			}
		default:
			drained = true
		}
	}
}
