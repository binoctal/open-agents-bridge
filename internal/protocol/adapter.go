package protocol

// Adapter defines the interface that all protocol adapters must implement
type Adapter interface {
	// Protocol information
	Name() string
	Version() string

	// Lifecycle
	Connect(config AdapterConfig) error
	Disconnect() error
	IsConnected() bool

	// Message handling
	SendMessage(msg Message) error
	ReceiveMessage() (Message, error)
	Subscribe(callback func(Message))

	// Capabilities
	Capabilities() []string
	SupportsPermissions() bool
	SupportsFileOps() bool
	SupportsToolCalls() bool

	// Terminal
	Resize(cols, rows int) error
}

// AdapterConfig contains configuration for protocol adapters
type AdapterConfig struct {
	WorkDir       string
	Command       string
	Args          []string
	Env           map[string]string
	Cols          int
	Rows          int
	CustomArgs    []string
	CustomEnv     map[string]string
	ForceProtocol string // "pty" to force PTY, empty for auto-detect
	// PTYFallbackAllowed reports whether this CLI type has a PTY-equivalent
	// command. Known ACP-only servers (claude via npm wrapper, qwen/goose/
	// gemini/opencode/dsh/cline/codex) MUST leave it false: driving a
	// JSON-RPC server with keystrokes makes it answer every user message with
	// a -32700 parse error — a session that looks connected but can never
	// work (2026-11-07 incident). Only unknown/custom commands keep the
	// auto-detect fallback, where PTY is a legitimate guess.
	PTYFallbackAllowed bool
	// PermissionMode is the session's bridge-level permission mode
	// ("default", "accept-edits", "accept-all", "plan"). The ACP adapter
	// gates terminal commands on user approval for every mode that does not
	// explicitly auto-approve (see acp.go handleTerminalCreate).
	PermissionMode string
	// ACPModeID, when set, is applied via ACP session/set_mode before the
	// session is exposed (claude: the shared config dir carries no defaultMode).
	ACPModeID string
	// TerminalEnv is the base environment for commands the engine runs through
	// terminal/create. Nil means the bridge process environment.
	TerminalEnv []string
	// Delegated marks a local-only session whose every permission decision is
	// made by local policy: terminal commands are always gated whatever the
	// permission mode, file writes through the client are refused, file reads
	// through the client stay inside the work directory, and a mode switch away
	// from ACPModeID is reported as a failure.
	Delegated bool
	// NativeTools, on a delegated session, advertises no client capabilities
	// (no fs, no terminal) at initialize: the engine edits files and runs
	// commands with its own tools inside the work directory, under its own
	// pinned permission mode, and asks the client only for what falls outside.
	NativeTools bool
	// StartupSettings, when set, is sent with session/new as the engine's
	// startup settings layer (_meta.claudeCode.options.settings), which
	// outranks the settings files the engine reads. It never carries a
	// credential: it travels on the engine's command line.
	StartupSettings map[string]any
}
