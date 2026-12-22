# OpenAgents Bridge

[English](README.en.md)

> [!IMPORTANT]
> **由 [ModelSite](https://modelsite.ai) 赞助** —— 一个 key 用 DeepSeek、Claude、GPT 等 79+ 模型。

本地 Bridge CLI，连接 AI 编程工具与 OpenAgents 云平台——在浏览器中编排 Claude Code、Codex、Gemini CLI，详见 [openagents.top](https://openagents.top)。

## 功能

- 连接 AI CLI：Claude Code、Gemini CLI、Goose、Cline、Codex
- WebSocket 实时通信
- 端到端加密
- 权限请求转发
- 多会话管理
- **多电脑支持** — 一台电脑可运行多个 bridge 实例
- **I/O 日志** — 记录用户输入和 AI 响应用于调试和审计
- **委托** — 本机的 Claude Code 会话把活交给别的模型；配置来自云端，工作留在本机
- 跨平台：Windows、Linux、macOS

## 安装

```bash
npm i -g @binoctal/open-agents-bridge
```

### 从源码构建

```bash
make build
```

### 安装到系统

```bash
make install
```

## 模型服务：ModelSite（赞助方，推荐，可选）

[ModelSite](https://modelsite.ai) 提供 Anthropic 兼容端点，Claude Code 可以直接接：

```bash
export ANTHROPIC_BASE_URL=https://api.modelsite.ai
export ANTHROPIC_AUTH_TOKEN=sk-ms-...       # 到 https://modelsite.ai 领取
export ANTHROPIC_DEFAULT_HAIKU_MODEL=glm-5.3-flash    # 模型 ID 见 https://modelsite.ai/en/models
export ANTHROPIC_DEFAULT_SONNET_MODEL=glm-5.3-flash
export ANTHROPIC_DEFAULT_OPUS_MODEL=glm-5.3-flash
```

接入细节见 [ModelSite 文档](https://docs.modelsite.ai/docs/integrations/claude-code)。用不用 ModelSite 完全可选，任何兼容服务都可以。

## 快速开始

### 配对电脑

```bash
# 交互式配对
open-agents-bridge pair

# 指定电脑名称
open-agents-bridge pair --name work-pc
```

### 启动 Bridge

```bash
# 启动电脑
open-agents-bridge start --machine work-pc

# 指定日志级别
open-agents-bridge start --machine work-pc --log-level debug
```

### 管理电脑

```bash
# 列出所有电脑
open-agents-bridge machines

# 查看电脑详情
open-agents-bridge machine work-pc
```

### 安装为系统服务

```bash
open-agents-bridge service install   # 安装服务
open-agents-bridge service start     # 启动服务
open-agents-bridge service stop      # 停止服务
open-agents-bridge service uninstall # 卸载服务
```

### 委托：把活交给别的模型

`open-agents-bridge delegate …` 让本机的 Claude Code 主会话把任务交给另一个模型——一个执行，其余评审和验收。谁做什么（每个角色的引擎、身份档案和模型）保存在云端；提示词、答复、事件和记录都留在本机：委托会话没有通往云端的连接。

这些命令找的是已经在运行的 bridge，从不代为启动。`start` 和 `send` 要等一轮结束才返回，主会话把它们放在后台运行。

| 命令 | 作用 |
|------|------|
| `delegate init [--repo <path>] [--name <name>] [--id <id>] [--verify-cmd <cmd> \| --no-verify-cmd] [--only <names>]` | 建委托工作区——一个 worktree，在自己的分支 `delegate/<name>-<timestamp>` 上，在里面跑保存的安装命令、装上主会话的 skill——先打印 `delegation_id=<id>`。新委托必须给 `--verify-cmd`：执行者每轮完成后 bridge 在工作区里跑它，退出码和输出尾部以 `verify` 字段附在结果里（验证失败不改变这一轮的状态）；确实没有时用 `--no-verify-cmd`。带 `--id` 时不新建：在该工作区里再跑一次安装命令和 skill，带验证参数时同时替换保存的验证命令。项目包含仓库本身、全部子模块和在委托页加入的兄弟仓库：每个各开一个工作树、在同名分支上、布局与原项目一致（结果里的 `root` 与 `repos`）；`--only <名字,...>` 只开其中几个。每个兄弟仓库也装依赖：用委托页给它单独填的命令，没填就按它的锁文件识别（结果里的 `repoInstalls`；没有锁文件的只在 notices 里说明）。 |
| `delegate start --id <id> --message <file>` | 开始第一轮：任务交给执行者。 |
| `delegate send --id <id> --role <role> --message <file>` | 给 `implementer`（执行者）、`reviewer`（评审者）或 `acceptor`（验收者）一个任务。`--fresh` 从新的执行者会话开始，不接着上一个。`--explore`（仅执行者，`start` 也可用）是调研轮：执行者只读代码、交回报告，用单独的会话；工作区有改动则这一轮判失败。 |
| `delegate status [--id <id>]` | 查看一个委托；不带 `--id` 时查看这台电脑现在能不能开始委托。 |
| `delegate log --id <id> [--run <n>]` | 查看一轮的记录。`--follow` 一直显示到这一轮结束。 |
| `delegate criteria --id <id> [--json]` | 只读：打印第一轮实现时冻结的完成标准原文（作废的也在），已是【完成标准】一段，原样贴进下一条带完成标准的任务书。冻结标准的原文被改了，任务书会被拒，拒绝说明给出冻结时原文和差别。 |
| `delegate cancel --id <id>` | 取消正在跑或排队等待的一轮。 |
| `delegate merge --id <id> --commit-message <text>` | 合回：把各仓库的改动分别提交到各自的委托分支——先子模块、再兄弟仓库、最后主仓库（带上子模块的新指针）。不动原检出；结果列出各仓库的提交和合进原仓库的命令。有轮次在跑或排队时拒绝。仅限本机。 |
| `delegate archive --id <id> [--force]` | 归档：删掉这个委托的工作树，分支和记录保留，之后不再接新的轮次。工作树里有没提交的改动、或分支没被原仓库别的分支包含时拒绝，`--force` 强制；有轮次在跑或排队时一律拒绝。 |
| `delegate prune [--yes]` | 列出所有未归档的委托和能不能安全归档；`--yes` 归档其中安全的那些。 |
| `delegate open [--id <id>] [-- <argument>...]` | 按指挥者的身份和模型启动 Claude Code 主会话；这个进程成为那个会话。可选：手动启动也一样，其余命令的行为不变。 |

任务从一个文件读，文件写 `-` 时从标准输入读。每条命令都接受 `-d/--machine`：由哪台电脑的 bridge 来跑（默认取 `OPEN_AGENTS_MACHINE`；云端会话的容器里取会话环境里的电脑编号）。`start` 和 `send` 另有 `--keep-running`：这条命令先退出时，让这一轮跑到结束。

**输出约定。** 进度走标准错误，一个事件一行。结果是一行 JSON：标准输出的最后一行，命令被拒时也一样。里面的文字和事件行一样是中文：

```
委托 dl-a1b2c3  第 1 轮  执行者 glm-5.4    时限 45 分钟
00:03 探活    执行者 glm-5.4   通过
00:05 读      src/app.ts
00:41 改      src/app.ts
01:02 跑      npm test   通过
01:40 执行者   解析器不再越过缓冲区末尾读取…
45:00 原因    到了 45 分钟 的时限，这一轮被停下；已经改动的文件留在工作区
第 1 轮结束：超时，用时 45 分 0 秒
```

一行是已用时间加一个类型：`读` 读取，`改` 修改，`跑` 命令，`被拒` 被本机策略拒绝的请求，`探活` 某类角色首次使用时的检查，`原因` 这一轮为何这样结束（没有完成时才有），角色名（`执行者` / `评审者` / `验收者`）是答复一段的首行。静默两分钟后重复最后一行：`仍在进行，最近：…`。

一轮的结果带 `delegationId`、`run`、`role`、`status`、`model`、`authKind`（会话自己报的身份）、`session`（`fresh` 或 `continued`）、`finalMessage` 与 `finalMessageTruncated`、`filesChanged`（相对工作区，最多 200 条）与 `filesChangedCount`、`filesChangedTruncated`、`commandsDenied`（`command`、`reason`）与 `commandsDeniedCount`、`commandsDeniedTruncated`、`usage`、`verdict`（`PASS`、`FAIL` 或 `unknown`，仅验收轮次）、`explore`（调研轮为 true）、`reason`（没有完成时：怎么结束的）、`record`（这一轮的记录文件）和 `elapsedMs`。状态取值：`queued`、`running`、`completed`、`refused`、`failed`、`cancelled`、`timed_out`、`stalled`、`interrupted`。

`delegate status --id <id>` 打印一份快照：`delegationId`、`workspace`、`branch`、`recordDir`、`current`（`run`、`role`、`status`、`elapsedMs`、`limitMs`；没有轮次在跑时为 `null`）、`recentEvents`（最近十行）、`filesChanged` 与 `filesChangedCount`、`filesChangedTruncated`、`commandsDenied`、`lastAssistantText`、`rounds`（`run`、`role`、`status`、`elapsedMs`、`verdict`、`filesChangedCount`、`deniedCount`）。不带 `--id` 时打印一份就绪检查：`ready`、`checks`（`bridge`、`cloud`、`config`、`processEnv`、`managedConfig`、`toolchain`）、`problems`（`check`、`message`、`hint`）、`notices`、`commander`、每个角色的 `models`、`delegations` 和 `next`。

**退出码。**

| 码 | 含义 |
|----|------|
| 0 | 这一轮完成（其余命令：做到了要做的事） |
| 1 | 这一轮以别的方式结束，或命令被拒 |
| 2 | 命令行写错了 |
| 3 | bridge 没有在运行，或版本不一致 |

**MCP。** `open-agents-bridge mcp` 在标准输入输出上提供一个 MCP 服务，把同样的命令作为工具交给主会话：`delegate_list`、`delegate_status`、`delegate_init`、`delegate_start`、`delegate_send`、`delegate_wait`、`delegate_criteria`、`delegate_cancel`、`delegate_merge`、`delegate_archive`、`delegate_decide`。每个工具跑同名命令，检查完全相同；答复是命令打印的内容、非 0 时的退出码和最后 40 行进度。`delegate_start` 与 `delegate_send` 交出这一轮就返回 `{"command","delegationId","run","role","status":"queued"|"running"}`；`delegate_wait` 跟到这一轮结束（Claude Code 会把超过两分钟的调用转到后台，结束时通知会话）。和命令一样，这些工具不会代为启动 bridge。接到 Claude Code：`claude mcp add open-agents -- open-agents-bridge mcp`。比这些工具旧的 bridge 收到 `delegate_start` 会一直跟到这一轮结束，而不是立即返回。

**已知取舍。**

- 同一个项目同一时刻只跑一轮，每个项目最多八轮排队等待；不同项目的轮次并行。
- 装进工作区的 skill 靠仓库共享的 `info/exclude` 里的一条规则不进 `git status`。worktree 共用这个文件，所以这条规则对主检出同样生效。规则前有一行注释说明是谁加的；这个文件只追加。
- 某类角色的会话启动前，引擎自己的设置若能让它绕过本机策略，bridge 拒绝这一轮：bridge 私有 `settings.json` 里的 `permissions` 或 `hooks` 项、其 `.claude.json` 里工作区的信任记录、工作区 `.claude/settings.local.json` 里的这些项、工作区已提交的 `.claude/settings.json` 里的 `hooks.PreToolUse`。会话存活期间同一检查每 500 毫秒跑一次，有变化就停下这一轮。这是守卫，不是沙箱。
- 委托会话起的进程在会话结束时被结束。bridge 自己起的跑在独立的进程组里；引擎自己起的靠环境里的 `OPEN_AGENTS_SESSION_MARK` 找到。只在 Linux 上生效；去掉这个变量的进程找不到，bridge 被 SIGKILL 时什么也不清。

## 配置文件

配置文件存储在 `~/.open-agents-bridge/`：

```
~/.open-agents-bridge/
├── config.json           # 全局配置
├── machines/              # 电脑配置
│   ├── work-pc.json
│   └── laptop.json
├── logs/                 # 日志文件
├── sessions/             # 会话数据
├── local/                # 运行中的 bridge 的套接字（delegate 命令）
├── delegations/          # 委托记录；不发往任何地方
└── worktrees/            # 委托工作区
```

### 全局配置示例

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

## 支持的 CLI 工具

| CLI | 状态 |
|-----|------|
| Claude Code | 支持 |
| Gemini CLI | 支持 |
| Goose | 支持 |
| Cline | 支持 |
| Codex | 支持 |

## 开发

```bash
make deps      # 下载依赖
make build     # 构建
make test      # 运行测试
make build-all # 构建所有平台
```

## 许可证

GNU Affero General Public License v3.0 (AGPL-3.0)。详见 [LICENSE](LICENSE)。

## 商标与贡献

Open Agents 的名称与 logo 受[商标政策](TRADEMARK.md)约束。贡献须同意 [CONTRIBUTING.md](CONTRIBUTING.md) 中的 CLA。发布物签名见 [docs/release-signing.md](docs/release-signing.md)。
