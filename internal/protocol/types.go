package protocol

// MessageType represents the type of message
type MessageType string

const (
	MessageTypeContent      MessageType = "content"       // AI response text
	MessageTypeThought      MessageType = "thought"       // AI thinking process
	MessageTypeToolCall     MessageType = "tool_call"     // Tool invocation
	MessageTypePermission   MessageType = "permission"    // Permission request
	MessageTypeStatus       MessageType = "status"        // Agent status change
	MessageTypePlan         MessageType = "plan"          // Task plan
	MessageTypeError        MessageType = "error"         // Error message
	MessageTypeCancel       MessageType = "cancel"        // Cancel/interrupt operation
	MessageTypeUsage        MessageType = "usage"         // Token usage statistics
	MessageTypePing         MessageType = "ping"          // Ping message for connection verification
	MessageTypePong         MessageType = "pong"          // Pong response to ping
	MessageTypeAuthRequired MessageType = "auth_required" // Authentication required
)

// AgentStatus represents the current state of the agent
type AgentStatus string

const (
	StatusIdle              AgentStatus = "idle"
	StatusThinking          AgentStatus = "thinking"
	StatusStreaming         AgentStatus = "streaming"
	StatusToolExecuting     AgentStatus = "tool_executing"
	StatusPermissionPending AgentStatus = "permission_pending"
	StatusAuthRequired      AgentStatus = "auth_required"
)

// Message represents a unified message format across all protocols
type Message struct {
	Type    MessageType            `json:"type"`
	Content interface{}            `json:"content"`
	Meta    map[string]interface{} `json:"meta,omitempty"`
}

// PermissionOption is one answer the engine offers for a permission request.
type PermissionOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Kind is the engine's own classification: "allow_once", "allow_always",
	// "reject_once", "reject_always", or "switch_mode" for an answer that also
	// changes the session mode. Empty when the engine reported none.
	Kind string `json:"kind"`
}

// PermissionRequest represents a permission request
type PermissionRequest struct {
	ID          interface{}            `json:"id"` // Can be string or number (JSON-RPC 2.0)
	ToolName    string                 `json:"tool_name"`
	ToolInput   map[string]interface{} `json:"tool_input"`
	Description string                 `json:"description"`
	Risk        string                 `json:"risk"` // "low", "medium", "high"
	Options     []string               `json:"options"`
	// Kind is the engine's classification of the call: "edit", "read",
	// "execute", "search", "fetch", "think", "switch_mode", "other". Empty
	// when the engine reported none.
	Kind string `json:"kind,omitempty"`
	// Engine is the engine's own tool name as reported (for example "Bash" or
	// "Edit"). Empty when the engine reports only a title.
	Engine string `json:"engine,omitempty"`
	// OptionDetails keeps every offered answer with its kind, in the order of
	// Options.
	OptionDetails []PermissionOption `json:"option_details,omitempty"`
	// Locations are the paths the engine attributes to the call.
	Locations []string `json:"locations,omitempty"`
	// Diffs are the file changes the call would make, so an approval can
	// show them.
	Diffs []ToolDiff `json:"diffs,omitempty"`
}

// AllowOnceOption returns the id of the single-use approval the engine
// offered, or "" when it offered none. Anything that would outlive the call
// ("allow_always") or also change the session mode ("switch_mode") does not
// count.
func (r PermissionRequest) AllowOnceOption() string {
	for _, opt := range r.OptionDetails {
		if opt.Kind == "allow_once" {
			return opt.ID
		}
	}
	return ""
}

// RejectOption returns the id of the engine's single-use refusal, or ""
// when it offered none.
func (r PermissionRequest) RejectOption() string {
	for _, opt := range r.OptionDetails {
		if opt.Kind == "reject_once" || opt.Kind == "reject_always" {
			return opt.ID
		}
	}
	return ""
}

// PermissionResponse represents the user's response
type PermissionResponse struct {
	ID       interface{} `json:"id"`        // Can be string or number (JSON-RPC 2.0 requires same type as request)
	OptionID string      `json:"option_id"` // "allow_once", "allow_always", "reject_once", "reject_always"
	// Reason is the text a refusal hands to the engine. Only a gated terminal
	// command carries it (into the command output); other refusals reach the
	// engine as its own generic rejection.
	Reason string `json:"reason,omitempty"`
}

// ToolCall represents a tool invocation
type ToolCall struct {
	ID     string                 `json:"id"`
	Name   string                 `json:"name"`
	Input  map[string]interface{} `json:"input"`
	Status string                 `json:"status"` // "pending", "in_progress", "completed", "failed", "cancelled"
	Result interface{}            `json:"result,omitempty"`
	// Error carries the structured failure text so the web Error section can
	// render WHY a call failed; without it the failure reason only ever rides
	// inside Result (if at all).
	Error string `json:"error,omitempty"`
	// Kind is the engine's classification of the call (see PermissionRequest).
	Kind string `json:"kind,omitempty"`
	// Diffs are the file changes the engine attached to the call.
	Diffs []ToolDiff `json:"diffs,omitempty"`
}

// UsageStats represents token usage statistics
type UsageStats struct {
	InputTokens   int `json:"inputTokens"`
	OutputTokens  int `json:"outputTokens"`
	CacheCreation int `json:"cacheCreation"`
	CacheRead     int `json:"cacheRead"`
	ContextSize   int `json:"contextSize"`
	// ContextUsed is the occupied part of the context window (ACP
	// usage_update.used); it is not a token count of work done.
	ContextUsed int `json:"contextUsed,omitempty"`
	// ContextWindow is the context window's size as the engine reported it
	// (ACP usage_update.size); zero when it never said. Unlike ContextSize
	// it has no fallback, so the web never guesses a window.
	ContextWindow int `json:"contextWindow,omitempty"`
	// CostUSD is the agent's session-cumulative cost, when it reports one.
	CostUSD *float64 `json:"costUsd,omitempty"`
	// Source is "reported" or "estimated" (see UsageSource*); empty for
	// adapters that predate the distinction.
	Source string `json:"source,omitempty"`
}
