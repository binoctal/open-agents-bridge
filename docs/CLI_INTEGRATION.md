# CLI Integration

How `open-agents-bridge` talks to a coding CLI. There are two transports and
nothing else: ACP (Agent Client Protocol, JSON-RPC over the child's
stdin/stdout) and a pseudo-terminal (PTY).

The code is the source of truth for this page:

- command table: `getCLICommand` in `internal/session/manager.go`
- transport choice: `Manager.Connect` in `internal/protocol/manager.go`
- adapters: `internal/protocol/acp.go`, `internal/protocol/pty.go`

## Transports

| | ACP | PTY |
|---|---|---|
| Wire | JSON-RPC 2.0 on stdin/stdout | raw terminal output |
| What the bridge sees | replies, thoughts, tool calls, plans, permission requests, usage | text output only |
| Permission requests | the agent asks (`session/request_permission`) | none |
| Terminal commands | the bridge runs them (`terminal/*`) | typed into the terminal |

Bridge-side message types (`protocol.MessageType`): ACP emits `content`,
`thought`, `tool_call`, `plan`, `permission`, `status`, `error`, `cancel`,
`usage`; PTY emits `content`, `status`, `error`.

## How a CLI type picks its transport

`getCLICommand(cliType)` returns a declaration: an ACP command, a PTY
command, or both.

| Declaration | Behaviour |
|---|---|
| ACP only | ACP. When the handshake fails the session fails loudly — no PTY respawn of the same ACP server (driving a JSON-RPC server with keystrokes looks connected and answers every message with a parse error). |
| PTY only | PTY; ACP is not tried. |
| both (unknown or custom names) | ACP first, PTY as the fallback — the command may well be an interactive REPL. |

The handshake budget is 60 seconds, from one constant
(`defaultACPHandshakeTimeout`) so that a cold start of the agent is not
mistaken for a CLI that cannot speak ACP.

### Built-in declarations

The table is the command table rendered — `TestCLIDeclarationTableMatchesDoc`
in `internal/session` fails when the two disagree and prints the block to
paste. `claude` uses the provisioned install when there is one (see
Provisioning); the command in its row is the fallback the declaration names.

<!-- cli-table-start -->
| CLI type | ACP command | PTY command |
|---|---|---|
| `claude` | `npx --yes @agentclientprotocol/claude-agent-acp@0.101.0` | — |
| `claude-pty` | — | `claude` |
| `qwen` | `qwen-code --experimental-acp` | — |
| `goose` | `goose acp` | — |
| `gemini` | `gemini-cli --acp` | — |
| `devin` | `devin acp` | — |
| `opencode` | `opencode acp` | — |
| `dsh` | `dsh --profile acp` | — |
| `cline` | `cline` | — |
| `codex` | `codex` | — |
| `aider` | — | `aider --no-auto-commits --pretty` |
| `replay` (tests only) | `$OA_REPLAY_SHIM` with `$OA_REPLAY_SHIM_ARGS` | — |
| anything else | `<name>` | `<name>` |
<!-- cli-table-end -->

### Provisioning (`claude`)

`internal/agents` installs `@agentclientprotocol/claude-agent-acp` at one
exact version (`ClaudeAgentVersion` in `internal/agents/expected.go`) into
`<config dir>/agents/claude/`. The install is guarded by a file lock, runs in
the background at bridge start (`ProvisionAll`) and once more, synchronously,
before a session that finds the install missing or stale. When it cannot be
used, the session falls back to `npx --yes <package>@<version>`.

The adapter needs the Node.js version its own manifest declares
(`engines.node`; `>=22` for 0.101.0).

## ACP methods the bridge uses

Client to agent: `initialize`, `session/new`, `session/prompt`,
`session/cancel`, `session/set_mode`, `session/close`, `fs/read_text_file`,
`fs/write_text_file`, `terminal/create`, `terminal/output`,
`terminal/wait_for_exit`, `terminal/release`.

Agent to client: `session/update` (notifications), `session/request_permission`.

## Hooks

The bridge does not integrate a CLI through its hooks, and it writes no hook
configuration.

- `internal/hook` is an HTTP receiver for hook events that no command starts;
  only its own test uses it.
- `internal/permission/hook.go` is started with the bridge: a Unix socket
  (`/tmp/open-agents-bridge.sock`, or `$OPEN_AGENTS_SOCKET_DIR/`) that answers
  one JSON request per connection with `{"approved": true|false}` — the
  bridge's permission decision for one tool call.

## Configuration

There is no per-CLI configuration file. A session names its CLI type when it
is created. The bridge's own config directory is `~/.open-agents-bridge`
(`%APPDATA%\open-agents-bridge` on Windows).

## Adding a CLI type

1. Add a row to the `known` table in `getCLICommand`. Declare ACP only when
   the tool is an ACP server, PTY only when it is a terminal REPL, and both
   only when you cannot tell.
2. Leave `expectedSpecs()` alone unless a pinned npm package should be
   provisioned for the type.
3. Extend the table tests in `internal/session/manager_npx_yes_test.go` and
   `TestManager_getCLICommand` in `internal/session/manager_test.go`.

## Testing

```bash
# command table, protocol selection, adapters
go test ./internal/session/ ./internal/protocol/ ./internal/agents/

# replay suite: recorded agent conversations drive a whole bridge
go test ./internal/bridge/ -run 'TestReplayAgentHelper|TestReplay'
```

Scripts for the replay suite live in `test/fixtures/replay/`.
`TestEnsureInstalledRealNpm` in `internal/agents` runs a real `npm install`
and only runs when `OA_REAL_NPM=1` is set.
