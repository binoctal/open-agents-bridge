# OpenAgents Bridge

[中文](README.md)

> [!IMPORTANT]
> **Sponsored by [ModelSite](https://modelsite.ai)** — one key for 79+ models, including DeepSeek, Claude and GPT.

Local Bridge CLI that connects AI coding tools with the OpenAgents cloud platform — orchestrate Claude Code, Codex and Gemini CLI from your browser at [openagents.top](https://openagents.top).

## Features

- Connect AI CLIs: Claude Code, Gemini CLI, Goose, Cline, Codex
- Real-time WebSocket communication
- End-to-end encryption
- Permission request forwarding
- Multi-session management
- **Multi-machine support** — run multiple bridge instances on one machine
- **I/O logging** — record user input and AI responses for debugging
- **Delegation** — a local Claude Code session hands work to other models; the settings come from the cloud, the work stays on the machine
- Cross-platform: Windows, Linux, macOS

## Install

```bash
npm i -g @binoctal/open-agents-bridge
```

### Build from source

```bash
make build
```

### Install to system

```bash
make install
```

## Models: ModelSite (sponsor, recommended, optional)

[ModelSite](https://modelsite.ai) serves an Anthropic-compatible endpoint that Claude Code can use directly:

```bash
export ANTHROPIC_BASE_URL=https://api.modelsite.ai
export ANTHROPIC_AUTH_TOKEN=sk-ms-...       # get one at https://modelsite.ai
export ANTHROPIC_DEFAULT_HAIKU_MODEL=glm-5.3-flash    # model IDs: https://modelsite.ai/en/models
export ANTHROPIC_DEFAULT_SONNET_MODEL=glm-5.3-flash
export ANTHROPIC_DEFAULT_OPUS_MODEL=glm-5.3-flash
```

See the [ModelSite docs](https://docs.modelsite.ai/docs/integrations/claude-code) for details. ModelSite is optional; any compatible service works.

## Quick Start

### Pair a machine

```bash
# Interactive pairing
open-agents-bridge pair

# With machine name
open-agents-bridge pair --name work-pc
```

### Start the bridge

```bash
# Start a machine
open-agents-bridge start --machine work-pc

# With debug logging
open-agents-bridge start --machine work-pc --log-level debug
```

### Manage machines

```bash
# List all machines
open-agents-bridge machines

# View machine details
open-agents-bridge machine work-pc
```

### System service

```bash
open-agents-bridge service install   # Install as system service
open-agents-bridge service start     # Start service
open-agents-bridge service stop      # Stop service
open-agents-bridge service uninstall # Uninstall service
```

### Delegate: hand work to other models

`open-agents-bridge delegate …` lets a Claude Code main session on this machine give a task to another model — one implements, others review and accept. Who does what (the engine, the identity profile and the model of each role) is saved in the cloud. Prompts, answers, events and records stay on this machine: a delegated session has no connection to the cloud. Only the numbers and labels of ended rounds go up (see **Stats** below).

The commands talk to the bridge that is already running and never start one. A main session runs `start` and `send` as a background command of its shell tool, since they return when the round ends.

| Command | Does |
|---------|------|
| `delegate init [--repo <path>] [--name <name>] [--id <id>] [--verify-cmd <cmd> \| --no-verify-cmd] [--only <names>]` | Makes the workspace of a delegation — a worktree on its own branch `delegate/<name>-<timestamp>`, with the saved install command run in it and the skill of the main session installed — and prints `delegation_id=<id>` first. A new delegation needs `--verify-cmd`: the command the bridge runs in the workspace after every completed implementer round, its exit code and output tail going into the result as `verify` (a failing verify does not change the round's status); `--no-verify-cmd` makes one without. With `--id` nothing is made: the install command and the skill run again in that workspace, and a verify flag replaces the saved command. The project spans the repository, all its submodules and the sibling repositories added on the delegation page: each gets a worktree on the same branch, laid out as in the source (`root` and `repos` in the result); `--only <name,...>` keeps some of them. Each sibling installs its dependencies too, with the command set for it on the delegation page or else the one its lock file names (`repoInstalls` in the result; one without a lock file is a notice). |
| `delegate start --id <id> --message <file>` | Starts the first round: the task goes to the implementer. |
| `delegate send --id <id> --role <role> --message <file>` | Gives a task to the `implementer`, a `reviewer` or the `acceptor`. `--fresh` starts from a new implementer session instead of its last one. `--explore` (implementer only, also on `start`) makes it an explore round: the implementer reads the code and reports back read-only, on a session of its own; the round fails if the workspace changed. |
| `delegate status [--id <id>]` | Shows a delegation, or — without `--id` — whether this machine can start a delegation at all. |
| `delegate log --id <id> [--run <n>]` | Shows what was recorded of a round. `--follow` keeps showing its lines until it ends. |
| `delegate criteria --id <id> [--json]` | Prints the completion criteria frozen at the first implementation round, withdrawn ones included, as the 【完成标准】 section to paste into the next message that carries criteria. Read-only. A message whose frozen criterion differs is refused with the frozen text and what differs. |
| `delegate cancel --id <id>` | Cancels the round that is running, or waiting to run. |
| `delegate merge --id <id> --commit-message <text>` | Commits what the rounds changed in each repository of the delegation on its own delegation branch — submodules first, then siblings, then the main repository, whose commit records the submodules' new pointers. The source checkouts are not touched; the result lists the commits and how to merge each branch. Refused while a round runs or waits. Local only. |
| `delegate archive --id <id> [--force]` | Archives a delegation: its worktrees are removed, its branch and records stay, and it takes no more rounds. Refused when a worktree holds uncommitted changes or a branch that no other branch of the source repository contains, unless `--force`; always refused while a round runs or waits. |
| `delegate prune [--yes]` | Lists every unarchived delegation and whether it can be archived without losing work; `--yes` archives the safe ones. |
| `delegate decide --self --reason-kind <kind> --reason "<text>"` | Records that this session will do this piece of work itself (ADR 0011). `--reason-kind` is one of `small`, `discussion`, `user_asked`, `delegation_infra`, `other`; `--reason` is one line of at most 500 characters that stays on this machine — only the kind ever leaves it, and only when the platform asks (ADR 0016). The decision holds for this session (read from the environment the engine sets) in `--repo` (default: the repository of this directory). |
| `delegate open [--id <id>] [-- <argument>...]` | Starts a Claude Code main session with the commander's identity and model; the process becomes that session. Optional: started by hand, every other command behaves the same. |

A task is read from a file, or from the standard input when the file is `-`. Every command takes `-d/--machine`: the machine whose bridge runs it (default: `OPEN_AGENTS_MACHINE`). `start` and `send` take `--keep-running`: the round runs to its end when the command goes away before it.

**Output.** Progress goes to standard error, one line per event. The result is one line of JSON: the last line of the standard output, also when the command was refused. The messages inside are Chinese, like the event lines:

```
委托 dl-a1b2c3  第 1 轮  执行者 glm-5.4    时限 45 分钟
00:03 探活    执行者 glm-5.4   通过
00:05 读      src/app.ts
00:41 改      src/app.ts
01:02 跑      npm test   通过
01:40 执行者   The parser no longer reads past the end of the buffer…
45:00 原因    到了 45 分钟 的时限，这一轮被停下；已经改动的文件留在工作区
第 1 轮结束：超时，用时 45 分 0 秒
```

A line is the elapsed time and a type: `读` a read, `改` an edit, `跑` a command, `被拒` a request the local policy refused, `探活` the first-use check of a role, `原因` why the round ended as it did (only when it did not complete), the role's name (`执行者` / `评审者` / `验收者`) the first line of a block of the answer. After two minutes of silence the last line is repeated as `仍在进行，最近：…`.

A round's result carries `delegationId`, `run`, `role`, `status`, `model`, `authKind` (what the session reported of its own identity), `session` (`fresh` or `continued`), `finalMessage` and `finalMessageTruncated`, `filesChanged` (relative to the workspace, cut at 200) with `filesChangedCount` and `filesChangedTruncated`, `commandsDenied` (`command`, `reason`) with `commandsDeniedCount` and `commandsDeniedTruncated`, `usage`, `verdict` (`PASS`, `FAIL` or `unknown`; acceptance rounds only), `explore` (true on an explore round), `reason` (how the round ended whenever it did not complete), `record` (the round's record file) and `elapsedMs`. Statuses are `queued`, `running`, `completed`, `refused`, `failed`, `cancelled`, `timed_out`, `stalled` and `interrupted`.

`delegate status --id <id>` prints a snapshot: `delegationId`, `workspace`, `branch`, `recordDir`, `current` (`run`, `role`, `status`, `elapsedMs`, `limitMs` — or `null` when no round is running), `recentEvents` (the last ten lines), `filesChanged` with `filesChangedCount` and `filesChangedTruncated`, `commandsDenied`, `lastAssistantText`, and `rounds` (`run`, `role`, `status`, `elapsedMs`, `verdict`, `filesChangedCount`, `deniedCount`). Without `--id` it prints a readiness check: `ready`, `checks` (`bridge`, `cloud`, `config`, `processEnv`, `managedConfig`, `toolchain`), `problems` (`check`, `message`, `hint`), `notices`, `commander`, `models` per role, `delegations` and `next`.

**Exit codes.**

| Code | Meaning |
|------|---------|
| 0 | The round completed (for the other commands: they did what was asked) |
| 1 | The round ended another way, or the command was refused |
| 2 | The command line is wrong |
| 3 | The bridge is not running, or is of another version |

**MCP.** `open-agents-bridge mcp` serves the same commands as tools of an MCP server on stdio, for the main session: `delegate_list`, `delegate_status`, `delegate_init`, `delegate_start`, `delegate_send`, `delegate_wait`, `delegate_criteria`, `delegate_cancel`, `delegate_merge`, `delegate_archive` and `delegate_decide`. Each runs the command of the same name, with the same checks; its answer is what the command printed, its exit code when not 0, and the last 40 progress lines. `delegate_start` and `delegate_send` hand the round over and answer at once with `{"command","delegationId","run","role","status":"queued"|"running"}`; `delegate_wait` follows the round to its end (Claude Code moves a call that runs past two minutes to the background and tells the session when it ends). Like the commands, the tools never start a bridge. Add it to Claude Code with `claude mcp add open-agents -- open-agents-bridge mcp`. A bridge older than the tools follows the round on `delegate_start` instead of answering at once.

**The delegate-or-self gate.** `open-agents-bridge delegate setup` also writes a marked `PreToolUse` hook (matcher `Edit|Write|MultiEdit|NotebookEdit`) into the user-level Claude Code settings (`$CLAUDE_CONFIG_DIR/settings.json`, else `~/.claude/settings.json`): before a session edits the code of a repository that can delegate, it must have said how — delegated the work (`delegate init`, or `delegate_init`) or recorded a self-decision (`delegate decide --self`, or the `delegate_decide` tool). The hook runs the hidden command `open-agents-bridge delegate gate-check`, which reads the hook input from its standard input and answers locally: exit code 2 refuses the edit with the two ways out on stderr. Always passing: markdown files, the Claude configuration directory, files inside a delegation workspace, a repository without the delegate-entry skill, a session that made a delegation or recorded a self-decision, and any check that itself fails. The gate's on/off switch is on the cloud (the Delegation page of the web app, `settings.gateEnabled`; off by nothing — the default is on): the bridge caches the setting for the hook, which never waits on a network — the cache is refreshed when the bridge starts, at every `init`, and at the start of every round. While the gate is off, undeclared edits are counted per (date, project) on this machine and answered with the spans. `delegate setup --off` takes exactly the marked hook entry out again; nothing else in the settings file is touched, and a file that is not valid JSON is refused, never overwritten.

**Stats.** The bridge does not upload the numbers of its rounds — it answers when the page asks (ADR 0016, [docs/adr/0016-bridge-answers-when-asked-no-proactive-upload.md](../docs/adr/0016-bridge-answers-when-asked-no-proactive-upload.md) in the main repository): a `delegation:query` over the WebSocket works out, on this machine, the rounds that ended and the ones under way — the project (the source repository's origin as `owner/repo`, or its directory name), role, model, status, token counts (input, output, cache read, cache write — from the engine's own per-turn counts; `estimated` where none came), elapsed time, how many files changed and commands were refused, and the acceptance verdict. Never a prompt, an answer, a reason, a file name or a command; the API relays the answer to the web without storing it. `open-agents-bridge experiment-report --file <json> [-d <machine>]` is a command run by hand that uploads the results of a delegation-vs-baseline experiment (at most 100 per file); the web shows both under Delegations → Stats & experiments.

**Commander spans.** What a delegation saved — or a self-done piece cost — is measured from the commander's own Claude Code session records (ADR 0011), and answered the same way as the stats: asked for over the WebSocket, never pushed to the cloud (ADR 0016). The entry commands note the session they run in; a delegation's span runs from its init to its merge or archive, a self-decision's from its record to the session's next word on how work is done or to its session's end, and both add up the usage of the assistant replies inside (input, output, cache read, cache write), the person's turns, the files edited and the model. A span whose record cannot be found says `missing` with zeros — never an estimate — and an open stretch waits: it is answered once, complete, after it closes. A `delegation:query` about spans answers with the closed spans and the gate's (date, project) counts; nothing free-text — no reason, no file name, no path — is ever in it.

**Known trade-offs.**

- One round runs at a time per project; up to eight per project wait in the queue. Rounds of different projects run side by side.
- The skill installed in a workspace is kept out of `git status` by one entry in the repository's shared `info/exclude`. Worktrees share that file, so the rule holds for the main checkout too. The entry carries a comment naming what added it, and the file is only appended to.
- Before a role's session starts, the bridge refuses the round when the engine's own settings could let it bypass the local policy: `permissions` or `hooks` keys in the bridge's private `settings.json`, a workspace trust record in its `.claude.json`, those keys in the workspace's `.claude/settings.local.json`, or a `hooks.PreToolUse` in the workspace's committed `.claude/settings.json`. While a session is live the same check runs every 500 ms and a change stops the round. It is a guard, not a sandbox.
- Processes a delegated session starts are ended when the session ends. Those the bridge starts itself run in a process group of their own; those the engine starts are found by `OPEN_AGENTS_SESSION_MARK` in their environment. That works on Linux only; a process that drops the variable escapes, and a bridge killed with SIGKILL sweeps nothing.

## Configuration

Config files are stored in `~/.open-agents-bridge/`:

```
~/.open-agents-bridge/
├── config.json           # Global config
├── machines/              # Machine configs
│   ├── work-pc.json
│   └── laptop.json
├── logs/                 # Log files
├── sessions/             # Session data
├── local/                # Socket of the running bridge (delegate commands)
├── delegations/          # Delegation records; never sent anywhere
└── worktrees/            # Delegation workspaces
```

### Global config example

```json
{
  "serverUrl": "wss://api.openagents.top",
  "logLevel": "info",
  "cliEnabled": {
    "claude": true,
    "cline": true,
    "codex": true,
    "gemini": true,
  }
}
```

## Supported CLI Tools

| CLI | Status |
|-----|--------|
| Claude Code | Supported |
| Gemini CLI | Supported |
| Goose | Supported |
| Cline | Supported |
| Codex | Supported |

## Development

```bash
make deps      # Download dependencies
make build     # Build binary
make test      # Run tests
make build-all # Build for all platforms
```

## License

GNU Affero General Public License v3.0 (AGPL-3.0). See [LICENSE](LICENSE).

## Trademark and contributing

The Open Agents name and logo are covered by the [Trademark Policy](TRADEMARK.md). Contributions require agreeing to the CLA described in [CONTRIBUTING.md](CONTRIBUTING.md). Release signing is described in [docs/release-signing.md](docs/release-signing.md).
