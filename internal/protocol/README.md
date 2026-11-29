# Protocol System

Open Agents Bridge 的多协议通信系统。

## 架构

```
Protocol Manager
├── ACP Adapter (优先)
│   ├── JSON-RPC 2.0
│   ├── stdio 通信
│   └── 支持: Claude Code, Qwen Code, Goose, Gemini CLI, OpenCode, DSH, Cline, Codex
└── PTY Adapter (兜底)
    ├── 伪终端
    ├── 原始输出
    └── 支持: claude-pty、aider，以及声明了两种命令的未知类型
```

每个 CLI 类型用哪种传输，由命令表决定（`internal/session/manager.go` 的 `getCLICommand`）；完整的对照表与接入步骤见 `docs/CLI_INTEGRATION.md`。

## 使用方法

### 基本用法

```go
import "github.com/binoctal/open-agents-bridge/internal/protocol"

// 创建管理器
manager := protocol.NewManager()

// 订阅消息
manager.Subscribe(func(msg protocol.Message) {
    switch msg.Type {
    case protocol.MessageTypeContent:
        fmt.Println("Content:", msg.Content)
    case protocol.MessageTypePermission:
        // 处理权限请求
    }
})

// 连接。Command 与 Args 取自该 CLI 类型在命令表里的声明，
// PTYFallbackAllowed 表示这个类型有没有 PTY 等价命令。
config := protocol.AdapterConfig{
    WorkDir:            ".",
    Command:            "<命令表里该类型的 ACP 命令>",
    Args:               nil,
    PTYFallbackAllowed: false,
}
manager.Connect(config)

// 发送消息
manager.SendMessage(protocol.Message{
    Type:    protocol.MessageTypeContent,
    Content: "Hello!",
})
```

### 协议检测

Manager 按配置选择传输：

1. `ForceProtocol` 为 `pty` 时直接用 **PTY**。
2. 否则先试 **ACP**——发送 `initialize` 请求，最多等 60 秒（`defaultACPHandshakeTimeout` 是唯一出处；给引擎冷启动留足时间）。
3. ACP 失败且 `PTYFallbackAllowed` 为真时回退到 **PTY**；为假时直接失败（对 ACP 服务端做 PTY 回退会得到一个看着在线、每条消息都报解析错误的会话）。

### 消息类型

| 类型 | 说明 | ACP | PTY |
|------|------|-----|-----|
| `content` | AI 回复文本 | ✅ | ✅ |
| `thought` | AI 思考过程 | ✅ | ❌ |
| `tool_call` | 工具调用 | ✅ | ❌ |
| `permission` | 权限请求 | ✅ | ❌ |
| `status` | 状态变化 | ✅ | ✅ |
| `error` | 错误消息 | ✅ | ❌ |

### 支持的 CLI 工具

#### 只用 ACP（握手失败直接失败，不回退）

- Claude Code: `@agentclientprotocol/claude-agent-acp`，固定版本，装在 `<配置目录>/agents/claude/`（装不上时回退到 `npx --yes`）
- Qwen Code: `qwen-code --experimental-acp`
- Goose: `goose acp`
- Gemini CLI: `gemini-cli --acp`
- OpenCode: `opencode acp`
- DSH: `dsh --profile acp`
- Cline: `cline`
- Codex: `codex`

#### 只用 PTY

- `claude-pty`: `claude`
- Aider: `aider --no-auto-commits --pretty`

#### 先 ACP 后 PTY

- 命令表里没有的名字（未知的自定义命令）

## 开发

### 运行测试

```bash
# 单元测试
go test ./internal/protocol/

# 集成测试
go test -v ./internal/protocol/
```

### 运行演示

```bash
cd bridge
go run cmd/demo/protocol_demo.go
```

## 扩展

### 添加新协议

1. 实现 `protocol.Adapter` 接口
2. 在 `Manager.Connect()` 中添加检测逻辑
3. 添加测试

示例：

```go
type MyAdapter struct {
    // ...
}

func (a *MyAdapter) Name() string { return "my-protocol" }
func (a *MyAdapter) Connect(config AdapterConfig) error { /* ... */ }
// ... 实现其他方法
```

## 参考

- [接入 CLI 的方式与命令表](../../docs/CLI_INTEGRATION.md)
