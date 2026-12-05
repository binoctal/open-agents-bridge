// Package mcpserver is `open-agents-bridge mcp`: the delegation commands as
// tools of a Model Context Protocol server on the standard input and output,
// for the commander's main session (ADR 0010). Each tool is one delegation
// command, with the same checks and the same answer: nothing here judges,
// plans or decides — the commander does.
package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/binoctal/open-agents-bridge/internal/delegation"
)

// Runner runs one delegation command: what the command prints on its
// standard output goes to out, its progress to errw. message is the task of
// start and send. It answers the exit code and, when it is not 0, why.
type Runner func(ctx context.Context, call delegation.Call, message string, out, errw io.Writer) (code int, reason string)

// Server answers JSON-RPC requests, one per line.
type Server struct {
	Name    string
	Version string
	Run     Runner
	// Logf writes to the standard error; nil writes nothing. The standard
	// output carries the protocol only.
	Logf func(format string, args ...any)

	mu      sync.Mutex
	out     io.Writer
	calls   map[string]context.CancelFunc
	pending sync.WaitGroup
}

// The protocol versions this server speaks; it answers the client's own when
// it is one of them, else the latest.
var protocolVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// ProgressTail is how many lines of a command's progress a tool answer keeps:
// the last ones, where the round's end is.
const ProgressTail = 40

// maxProgressLine caps one progress line in a tool answer.
const maxProgressLine = 400

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// JSON-RPC error codes.
const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeNoMethod       = -32601
	codeInvalidParams  = -32602
)

// Serve reads requests from in until it ends, and answers on out. Tool calls
// run side by side; Serve returns once every one has answered. An input that
// ends leaves the calls under way to finish and answer; ctx done cancels them.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	s.out = out
	s.calls = map[string]context.CancelFunc{}
	defer s.pending.Wait()
	reader := bufio.NewReaderSize(in, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if text := strings.TrimSpace(string(line)); text != "" {
			s.handle(ctx, []byte(text))
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func (s *Server) handle(ctx context.Context, raw []byte) {
	var msg rpcMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		s.reply(json.RawMessage("null"), nil, &rpcError{Code: codeParse, Message: "not JSON: " + err.Error()})
		return
	}
	notification := len(msg.ID) == 0 || string(msg.ID) == "null"
	switch msg.Method {
	case "initialize":
		s.reply(msg.ID, s.initialize(msg.Params), nil)
	case "ping":
		s.reply(msg.ID, struct{}{}, nil)
	case "tools/list":
		s.reply(msg.ID, map[string]any{"tools": toolList()}, nil)
	case "tools/call":
		s.call(ctx, msg)
	case "notifications/cancelled":
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(msg.Params, &p) == nil {
			s.mu.Lock()
			cancel := s.calls[string(p.RequestID)]
			s.mu.Unlock()
			if cancel != nil {
				cancel()
			}
		}
	case "":
		if !notification {
			s.reply(msg.ID, nil, &rpcError{Code: codeInvalidRequest, Message: "no method"})
		}
	default:
		// Notifications this server has no use for (initialized and the like)
		// are dropped; a request it does not know is answered so.
		if !notification {
			s.reply(msg.ID, nil, &rpcError{Code: codeNoMethod, Message: "method not found: " + msg.Method})
		}
	}
}

func (s *Server) initialize(params json.RawMessage) any {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(params, &p)
	version := protocolVersions[0]
	for _, v := range protocolVersions {
		if v == p.ProtocolVersion {
			version = v
		}
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": s.Name, "version": s.Version},
		"instructions":    instructions,
	}
}

// call runs one tool in the background and answers when it ends.
func (s *Server) call(ctx context.Context, msg rpcMessage) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: codeInvalidParams, Message: "bad params: " + err.Error()})
		return
	}
	tool, ok := toolNamed(p.Name)
	if !ok {
		s.reply(msg.ID, nil, &rpcError{Code: codeInvalidParams, Message: "unknown tool: " + p.Name})
		return
	}
	var args Arguments
	if len(p.Arguments) > 0 && string(p.Arguments) != "null" {
		dec := json.NewDecoder(strings.NewReader(string(p.Arguments)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&args); err != nil {
			s.reply(msg.ID, toolText("参数读不懂："+err.Error(), true), nil)
			return
		}
	}
	call, message, problem := tool.call(args)
	if problem != "" {
		s.reply(msg.ID, toolText(problem, true), nil)
		return
	}
	callCtx, cancel := context.WithCancel(ctx)
	key := string(msg.ID)
	s.mu.Lock()
	s.calls[key] = cancel
	s.mu.Unlock()
	s.pending.Add(1)
	go func() {
		defer s.pending.Done()
		defer func() {
			s.mu.Lock()
			delete(s.calls, key)
			s.mu.Unlock()
			cancel()
		}()
		var out strings.Builder
		progress := &tailWriter{max: ProgressTail}
		code, reason := s.Run(callCtx, call, message, &out, progress)
		if callCtx.Err() != nil && ctx.Err() == nil {
			// Cancelled by the client: it reads no answer.
			return
		}
		s.reply(msg.ID, answer(out.String(), progress, code, reason), nil)
		if s.Logf != nil {
			s.Logf("mcp %s %s → exit %d", p.Name, call.DelegationID, code)
		}
	}()
}

// answer is a tool's answer: what the command printed, why it did not
// succeed, and the end of its progress. A paused round is not an error: it
// goes on by itself and wait follows it.
func answer(out string, progress *tailWriter, code int, reason string) map[string]any {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(out))
	if code != delegation.ExitOK {
		fmt.Fprintf(&b, "\n退出码 %d：%s", code, reason)
	}
	if lines := progress.lines(); len(lines) > 0 {
		b.WriteString("\n--- 进度")
		if progress.dropped > 0 {
			fmt.Fprintf(&b, "（前 %d 行略去）", progress.dropped)
		}
		b.WriteString(" ---\n")
		b.WriteString(strings.Join(lines, "\n"))
	}
	return toolText(strings.TrimSpace(b.String()), code != delegation.ExitOK && code != delegation.ExitQuotaPaused)
}

func toolText(text string, isError bool) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": isError,
	}
}

func (s *Server) reply(id json.RawMessage, result any, rerr *rpcError) {
	if len(id) == 0 {
		return
	}
	line, err := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: id, Result: result, Error: rerr})
	if err != nil {
		line, _ = json.Marshal(rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32603, Message: err.Error()}})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.out.Write(append(line, '\n'))
}

// tailWriter keeps the last lines written to it.
type tailWriter struct {
	max     int
	partial strings.Builder
	kept    []string
	dropped int
}

func (w *tailWriter) Write(p []byte) (int, error) {
	text := string(p)
	for {
		i := strings.IndexByte(text, '\n')
		if i < 0 {
			w.partial.WriteString(text)
			return len(p), nil
		}
		w.partial.WriteString(text[:i])
		w.push(w.partial.String())
		w.partial.Reset()
		text = text[i+1:]
	}
}

func (w *tailWriter) push(line string) {
	if r := []rune(line); len(r) > maxProgressLine {
		line = string(r[:maxProgressLine]) + "…"
	}
	w.kept = append(w.kept, line)
	if len(w.kept) > w.max {
		w.dropped += len(w.kept) - w.max
		w.kept = append(w.kept[:0:0], w.kept[len(w.kept)-w.max:]...)
	}
}

func (w *tailWriter) lines() []string {
	if w.partial.Len() > 0 {
		w.push(w.partial.String())
		w.partial.Reset()
	}
	return w.kept
}
