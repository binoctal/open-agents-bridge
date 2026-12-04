---
name: delegate-entry
description: 用户要把编码工作委托给别的模型时使用（“委托”“交给便宜模型/执行者去做”“让 GLM 写”之类）。说明怎么用 open-agents-bridge 在当前仓库建一个委托，然后照委托工作区里的 delegate-task 指挥。
---
<!-- open-agents-bridge delegate setup: generated; run it again to update this file. -->

# 委托入口

这台电脑装了 open-agents-bridge，可以把写代码交给别的模型：你是指挥者，执行者、评审者、验收者由 bridge 启动。这一篇只讲怎么开始，怎么指挥在委托工作区里的 `delegate-task` 技能。

1. 运行 `open-agents-bridge delegate status`。退出码 3 表示 bridge 没在跑：请用户在另一个终端运行 `open-agents-bridge start`，好了再继续；不要自己启动它。就绪为假或有告知项，原样转告用户。
2. 在当前仓库运行 `open-agents-bridge delegate init`，按需加 `--name <短名>`、`--verify-cmd "<最贴近这次改动的测试命令>"`（不带时 bridge 按仓库自动识别）。标准输出最后一行 JSON 里记下 `delegationId`、`workspace`、`branch`。未提交的改动不会带进委托，有的话先告诉用户。
3. 读 `<workspace>/.claude/skills/delegate-task/SKILL.md` 全文，照它指挥。你可以留在当前目录：每条命令都带 `--id <delegationId>`，读改动用工作区下的绝对路径。
4. 告诉用户：改动在委托分支 `<branch>` 的独立工作区里，不动当前检出；验收通过、用户同意后用 `merge` 提交。

用户只是问问题、或要你自己改代码时，不要用这一篇。
