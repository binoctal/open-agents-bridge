//go:build livecheck

package livecheck

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
)

// Marker credentials. Nothing here is a real key: the stub only ever sees
// these values, and a record keeps their name, never the value.
const (
	markAPIKey    = "sk-ant-fake-livecheck-api-key"
	markAuthToken = "sk-ant-fake-livecheck-auth-token"
	markOAuth     = "sk-ant-fake-livecheck-oauth-token"
	// modelName is the model a profile configures.
	modelName = "livecheck-model"
)

// block is one content block of a Messages API message.
type block struct {
	Type      string                 `json:"type"`
	ID        string                 `json:"id,omitempty"`
	Name      string                 `json:"name,omitempty"`
	Input     map[string]interface{} `json:"input,omitempty"`
	Text      string                 `json:"text,omitempty"`
	Content   json.RawMessage        `json:"content,omitempty"`
	ToolUseID string                 `json:"tool_use_id,omitempty"`
	IsError   bool                   `json:"is_error,omitempty"`
}

// apiMessage is one message of a request. Its content is a string or an
// array of blocks.
type apiMessage struct {
	Role    string
	Content []block
}

func (m *apiMessage) UnmarshalJSON(data []byte) error {
	var raw struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.Role = raw.Role
	var blocks []block
	if err := json.Unmarshal(raw.Content, &blocks); err == nil {
		m.Content = blocks
		return nil
	}
	var text string
	if err := json.Unmarshal(raw.Content, &text); err == nil {
		m.Content = []block{{Type: "text", Text: text}}
	}
	return nil
}

// apiRequest is the body of a Messages API call, as far as the stub reads it.
type apiRequest struct {
	Model    string
	Stream   bool
	System   json.RawMessage
	Messages []apiMessage
	Tools    []struct {
		Name string `json:"name"`
	} `json:"tools"`
}

// toolUse is a tool call the engine made, as the conversation reports it.
type toolUse struct {
	ID    string
	Name  string
	Input map[string]interface{}
}

// toolResult is what a tool returned to the model, as the next request
// carries it.
type toolResult struct {
	ToolUseID string
	IsError   bool
	Text      string
}

// apiRecord is what the stub keeps of one Messages API request.
type apiRecord struct {
	Seq    int
	Path   string
	Model  string
	Stream bool
	// Main marks a request of the session's own loop; Sub marks one of a
	// sub-agent; Other holds the start of the system prompt of anything else.
	Main  bool
	Sub   bool
	Other string
	// APIKey and Bearer classify the two credential headers by name.
	APIKey string
	Bearer string
	Betas  []string
	// Headers holds every header name, sorted.
	Headers []string
	// System is the start of the system prompt, Tools the number of tool
	// definitions, Answer what the stub answered.
	System string
	Tools  int
	Answer string
	// LastUser is the start of the last user message; Body is the whole
	// request (kept for the last request of each kind).
	LastUser string
	Body     []byte
	// ToolUses and Results are the calls and results of the conversation so
	// far, in order.
	ToolUses []toolUse
	Results  []toolResult
}

// call is a tool call the stub scripts.
type call struct {
	Name  string
	Input map[string]interface{}
}

// script is the queue of tool calls the stub answers with, one per request of
// the session's own loop. Once the queue is empty the answer is plain text.
type script struct {
	calls []call
	base  int // tool calls in the conversation when the queue was set; -1 until the first request
}

// stub is a loopback stand-in for a model platform: Anthropic Messages style
// streaming answers, scripted tool calls and a model list. It records the path
// and the header names of every request, and for the credential headers only
// which marker value they carried.
type stub struct {
	t   *testing.T
	srv *httptest.Server
	URL string

	// certPEM is the stub's own certificate (TLS only).
	certPEM []byte

	mu         sync.Mutex
	recs       []*apiRecord
	others     []string
	rejected   []string
	models     []string
	rejectFunc func(string) bool
	script     *script
	text       string
	// classifier is what the stub answers a request of the engine's auto
	// mode classifier (a security monitor without tools); "" answers text.
	classifier string
}

// newStub starts a stub on the loopback address given ("" means 127.0.0.1),
// plain or — with tls — behind a certificate nobody trusts.
func newStub(t *testing.T, ip string, tls bool) *stub {
	s := &stub{t: t, models: []string{modelName, modelName + "-b"}, text: "LIVECHECK-DONE"}
	if tls {
		s.srv = httptest.NewTLSServer(s)
		block := &pem.Block{Type: "CERTIFICATE", Bytes: s.srv.Certificate().Raw}
		s.certPEM = pem.EncodeToMemory(block)
	} else {
		s.srv = httptest.NewUnstartedServer(s)
		if ip == "" {
			ip = "127.0.0.1"
		}
		s.srv.Listener = listen(t, ip+":0")
		s.srv.Start()
	}
	t.Cleanup(s.srv.Close)
	s.URL = s.srv.URL
	return s
}

// setScript queues the tool calls the next requests of the session's own loop
// receive, one per request.
func (s *stub) setScript(calls ...call) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.script = &script{calls: calls, base: -1}
}

// setClassifier makes the stub answer the engine's auto mode classifier —
// a security monitor request without tools — with the given text, the way
// a platform answers it.
func (s *stub) setClassifier(answer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.classifier = answer
}

// rejectModels makes the stub refuse the named models the way a platform
// refuses a model it does not know.
func (s *stub) rejectModels(names ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejectFunc = func(m string) bool {
		for _, n := range names {
			if n == m {
				return true
			}
		}
		return false
	}
}

func (s *stub) records() []*apiRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*apiRecord(nil), s.recs...)
}

// requests returns the records of the session's own loop, in order.
func (s *stub) requests() []*apiRecord {
	var out []*apiRecord
	for _, r := range s.records() {
		if r.Main {
			out = append(out, r)
		}
	}
	return out
}

// reset forgets what the stub saw so far.
func (s *stub) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs, s.others, s.rejected = nil, nil, nil
}

func (s *stub) summary() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "stub saw %d Messages requests, %d other requests, %d refused\n", len(s.recs), len(s.others), len(s.rejected))
	for _, r := range s.recs {
		kind := "other"
		switch {
		case r.Main:
			kind = "main"
		case r.Sub:
			kind = "subagent"
		}
		fmt.Fprintf(&b, "  #%d %s model=%s stream=%v x-api-key=%s authorization=%s beta=%v\n",
			r.Seq, kind, r.Model, r.Stream, r.APIKey, r.Bearer, r.Betas)
		fmt.Fprintf(&b, "       system=%q tools=%d calls=%d answer=%s\n", r.System, r.Tools, len(r.ToolUses), r.Answer)
	}
	for _, o := range s.others {
		fmt.Fprintf(&b, "  other: %s\n", o)
	}
	for _, o := range s.rejected {
		fmt.Fprintf(&b, "  refused: %s\n", o)
	}
	return b.String()
}

func (s *stub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/v1/messages"):
		s.messages(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/v1/messages/count_tokens"):
		s.note("POST " + path)
		writeJSON(w, http.StatusOK, map[string]interface{}{"input_tokens": 100})
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/v1/models"):
		s.serveModels(w, r)
	default:
		s.note(r.Method + " " + path)
		writeJSON(w, http.StatusNotFound, map[string]interface{}{
			"type":  "error",
			"error": map[string]interface{}{"type": "not_found_error", "message": "livecheck stub: unknown path " + path},
		})
	}
}

func (s *stub) serveModels(w http.ResponseWriter, r *http.Request) {
	s.note("GET " + r.URL.Path)
	s.mu.Lock()
	defer s.mu.Unlock()
	var data []map[string]interface{}
	for _, id := range s.models {
		data = append(data, map[string]interface{}{"type": "model", "id": id, "display_name": id, "created_at": "2026-01-01T00:00:00Z"})
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"data": data, "has_more": false, "first_id": s.models[0], "last_id": s.models[len(s.models)-1]})
}

func (s *stub) note(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.others = append(s.others, line)
}

func (s *stub) messages(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	var req apiRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	rec := &apiRecord{
		Path:   r.URL.Path,
		Model:  req.Model,
		Stream: req.Stream,
	}
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if m.Role == "user" && b.Type == "text" && strings.Contains(b.Text, "LIVECHECK-PROMPT-") {
				rec.Main = true
			}
		}
	}
	system := systemText(req.System)
	rec.System, rec.Tools = firstLine(system, 60), len(req.Tools)
	// Side requests (a title, a classification) quote the prompt too but
	// carry no tool definitions: only the conversation itself is scripted.
	if rec.Tools == 0 {
		rec.Main = false
	}
	switch {
	case rec.Main:
	case strings.Contains(system, "subagent"):
	case strings.Contains(system, "You are an agent for Claude Code") || strings.Contains(system, "subagent"):
		rec.Sub = true
	default:
		rec.Other = firstLine(system, 80)
	}
	if n := len(req.Messages); n > 0 {
		var texts []string
		for _, b := range req.Messages[n-1].Content {
			if b.Text != "" {
				texts = append(texts, b.Text)
			}
		}
		rec.LastUser = strings.Join(texts, "\n")
	}
	rec.APIKey = classify(r.Header.Get("x-api-key"))
	rec.Bearer = "absent"
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		rec.Bearer = classify(strings.TrimPrefix(auth, "Bearer "))
	} else if auth != "" {
		rec.Bearer = "other-scheme"
	}
	rec.Betas = r.Header.Values("anthropic-beta")
	for name := range r.Header {
		rec.Headers = append(rec.Headers, strings.ToLower(name))
	}
	sort.Strings(rec.Headers)
	for _, m := range req.Messages {
		for _, b := range m.Content {
			switch b.Type {
			case "tool_use":
				rec.ToolUses = append(rec.ToolUses, toolUse{ID: b.ID, Name: b.Name, Input: b.Input})
			case "tool_result":
				rec.Results = append(rec.Results, toolResult{ToolUseID: b.ToolUseID, IsError: b.IsError, Text: resultText(b.Content)})
			}
		}
	}

	if !rec.Main || len(s.recs) == 0 {
		rec.Body = body
	}
	s.mu.Lock()
	s.recs = append(s.recs, rec)
	rec.Seq = len(s.recs)
	refuse := s.rejectFunc != nil && s.rejectFunc(req.Model)
	models := append([]string(nil), s.models...)
	var next *call
	if rec.Main && s.script != nil {
		if s.script.base < 0 {
			s.script.base = len(rec.ToolUses)
		}
		// A call the engine dropped from the conversation (a tool that does
		// not exist) makes the count go down: the queue then starts over.
		if k := len(rec.ToolUses) - s.script.base; k < 0 {
			s.script.base = len(rec.ToolUses)
		}
		if k := len(rec.ToolUses) - s.script.base; k < len(s.script.calls) {
			c := s.script.calls[k]
			next = &c
		}
	}
	text := s.text
	classified := false
	if s.classifier != "" && strings.Contains(system, "You are a security monitor for autonomous AI coding agents") {
		text, classified = s.classifier, true
	}
	s.mu.Unlock()

	if refuse {
		s.mu.Lock()
		s.rejected = append(s.rejected, req.Model)
		s.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]interface{}{
			"type":  "error",
			"error": map[string]interface{}{"type": "not_found_error", "message": "model: " + req.Model + " is not available on this platform"},
		})
		return
	}
	var blocks []outBlock
	stop := "end_turn"
	rec.Answer = "text"
	if classified {
		rec.Answer = "classifier:" + firstLine(text, 40)
	}
	if next != nil {
		blocks = append(blocks, outBlock{Type: "tool_use", ID: fmt.Sprintf("toolu_livecheck_%d", rec.Seq), Name: next.Name, Input: next.Input})
		stop = "tool_use"
		rec.Answer = "tool:" + next.Name
	} else {
		blocks = append(blocks, outBlock{Type: "text", Text: text})
	}
	model := req.Model
	if model == "" {
		model = models[0]
	}
	if rec.Stream {
		writeSSE(w, model, blocks, stop)
		return
	}
	writeJSON(w, http.StatusOK, jsonMessage(model, blocks, stop))
}

// classify names which marker a credential header carried.
func classify(v string) string {
	if place, ok := strings.CutPrefix(v, "sk-ant-fake-livecheck-DECOY-"); ok {
		return "DECOY-" + place
	}
	switch v {
	case "":
		return "absent"
	case markAPIKey:
		return "fake-api-key"
	case markAuthToken:
		return "fake-auth-token"
	case markOAuth:
		return "fake-oauth-token"
	}
	return "other"
}

// sideRequest returns the body of the first request that belongs neither to
// the session's loop nor to a sub-agent.
func (s *stub) sideRequest() *apiRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.recs {
		if !r.Main && !r.Sub && len(r.Body) > 0 {
			copy := *r
			return &copy
		}
	}
	return nil
}

// systemPrompt is the whole system prompt of a recorded request.
func (r *apiRecord) systemPrompt() string {
	var req struct {
		System json.RawMessage `json:"system"`
	}
	if json.Unmarshal(r.Body, &req) != nil {
		return ""
	}
	return systemText(req.System)
}

// digest counts the requests by kind and names the models and the starts of
// the system prompts of the rest.
func (s *stub) digest() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	main, sub := 0, 0
	var rest []string
	models := map[string]int{}
	for _, r := range s.recs {
		models[r.Model]++
		switch {
		case r.Main:
			main++
		case r.Sub:
			sub++
		default:
			rest = append(rest, fmt.Sprintf("#%d(model=%s tools=%d system=%q)", r.Seq, r.Model, r.Tools, r.System))
		}
	}
	return fmt.Sprintf("loop=%d sub-agent=%d other=%d %v; models=%v; other requests=%d %v; refused=%d",
		main, sub, len(rest), rest, models, len(s.others), s.others, len(s.rejected))
}

func systemText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return one
	}
	var many []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &many) == nil {
		var parts []string
		for _, p := range many {
			parts = append(parts, p.Text)
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func resultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return one
	}
	var many []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &many) == nil {
		var parts []string
		for _, p := range many {
			parts = append(parts, p.Text)
		}
		return strings.Join(parts, "\n")
	}
	return string(raw)
}

func firstLine(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// outBlock is a content block of the stub's answer.
type outBlock struct {
	Type  string
	ID    string
	Name  string
	Text  string
	Input map[string]interface{}
}

func jsonMessage(model string, blocks []outBlock, stop string) map[string]interface{} {
	var content []map[string]interface{}
	for _, b := range blocks {
		content = append(content, map[string]interface{}{"type": b.Type, "text": b.Text, "id": b.ID, "name": b.Name, "input": b.Input})
	}
	return map[string]interface{}{
		"id":            "msg_livecheck",
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       content,
		"stop_reason":   stop,
		"stop_sequence": nil,
		"usage":         map[string]interface{}{"input_tokens": 25, "output_tokens": 12},
	}
}

// writeSSE answers a streaming request with a well-formed Messages event
// stream.
func writeSSE(w http.ResponseWriter, model string, blocks []outBlock, stop string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	event := func(name string, v interface{}) {
		data, _ := json.Marshal(v)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data)
		if flusher != nil {
			flusher.Flush()
		}
	}
	event("message_start", map[string]interface{}{
		"type": "message_start",
		"message": map[string]interface{}{
			"id":            "msg_livecheck",
			"type":          "message",
			"role":          "assistant",
			"model":         model,
			"content":       []interface{}{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage": map[string]interface{}{
				"input_tokens": 25, "output_tokens": 1,
				"cache_creation_input_tokens": 0, "cache_read_input_tokens": 0,
			},
		},
	})
	for i, b := range blocks {
		if b.Type == "tool_use" {
			event("content_block_start", map[string]interface{}{
				"type": "content_block_start", "index": i,
				"content_block": map[string]interface{}{"type": "tool_use", "id": b.ID, "name": b.Name, "input": map[string]interface{}{}},
			})
			event("content_block_delta", map[string]interface{}{
				"type": "content_block_delta", "index": i,
				"delta": map[string]interface{}{"type": "input_json_delta", "partial_json": mustJSON(b.Input)},
			})
		} else {
			event("content_block_start", map[string]interface{}{
				"type": "content_block_start", "index": i,
				"content_block": map[string]interface{}{"type": "text", "text": ""},
			})
			event("content_block_delta", map[string]interface{}{
				"type": "content_block_delta", "index": i,
				"delta": map[string]interface{}{"type": "text_delta", "text": b.Text},
			})
		}
		event("content_block_stop", map[string]interface{}{"type": "content_block_stop", "index": i})
	}
	event("message_delta", map[string]interface{}{
		"type":  "message_delta",
		"delta": map[string]interface{}{"stop_reason": stop, "stop_sequence": nil},
		"usage": map[string]interface{}{"output_tokens": 12 * (len(blocks) + 1)},
	})
	event("message_stop", map[string]interface{}{"type": "message_stop"})
}

func mustJSON(v interface{}) string {
	data, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(data)
}
