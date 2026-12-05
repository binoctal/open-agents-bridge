---
name: delegate-progress
description: 用户问委托进度、“委托做到哪了”“现在在跑什么”“执行者卡住了吗”“有几个委托”时使用。不用知道编号：在当前仓库运行 open-agents-bridge delegate list，把它给的进度原样贴给用户。
---
<!-- open-agents-bridge delegate setup: generated; run it again to update this file. -->

# 委托进度

用户想知道当前项目的委托做到哪了，不用问编号，也不用逐个 `status`。

1. 在当前仓库（或任一委托工作区里）运行 `open-agents-bridge delegate list`。要连已归档的一起看，加 `--all`。退出码 3 表示 bridge 没在跑：请用户在另一个终端运行 `open-agents-bridge start`；不要自己启动它。
2. 把它打印的内容原样贴给用户，不要改写、不要只挑几行。每个委托一段：标题、编号，再是一串阶段，例如 `① 实现 ✓ → ② 评审 ● 3分`。
   - `●` 在跑，`○` 排队，`⏸` 额度用完、到点自动续跑，`✓` 做完，`✗` 失败或验收不通过，`⊘` 取消。
   - 末尾是下一步：待合并、等指挥者下一步、已提交到委托分支、已归档。
   - 有“遇到的问题”（例如 5 小时额度用完、工具反复失败）的，贴完再用一句话告诉用户需不需要用户来处理。
3. 用户接着问某一个委托的细节，再用 `open-agents-bridge delegate status --id <编号>`。
4. `delegate list` 在标准错误多打一行「提示：Claude Code 状态栏…」时，说明用户的状态栏还没显示委托进度。本次会话里第一次遇到时，把这行转告用户一次：运行 `open-agents-bridge delegate statusline --install` 后重开会话，状态栏就会一直显示当前项目的委托。不要替用户运行它，状态栏怎么配由用户决定；之后不再重复提。

用 MCP 工具时，`delegate_list` 给的 `text` 就是同一份内容，同样原样贴出。
