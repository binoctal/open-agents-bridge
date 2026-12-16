package delegation

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// A problem is something the round ran into that the commander tells the
// user about: a wait, a refusal, a failure of the machine or the engine. The
// list is evidence, not a verdict; the status still says how the round ended.
// Every report the commander gives lists them (ADR 0012, C10).

// Problem kinds.
const (
	ProblemQuotaPaused      = "quota_paused"           // the engine's usage budget ran out
	ProblemQuotaWait        = "quota_wait"             // waited for another round's budget pause
	ProblemMachineFull      = "machine_full"           // queued because the machine ran its cap of rounds
	ProblemVerifyLockWait   = "verify_lock_wait"       // waited for the project's verify command
	ProblemEnvFailure       = "env_failure"            // the verify command failed on the machine, not the code
	ProblemEngineRead       = "engine_read_error"      // reading the engine's output failed
	ProblemOversizedLine    = "oversized_line_dropped" // an engine line over the cap was dropped
	ProblemCommandsDenied   = "commands_denied"        // the local policy refused commands
	ProblemToolErrors       = "tool_errors"            // tool calls that failed
	ProblemTimedOut         = "timed_out"              // the round hit its time limit
	ProblemStalled          = "stalled"                // the model stopped answering
	ProblemFailed           = "failed"                 // the round failed for another reason
	ProblemBridgeStopped    = "bridge_stopped"         // the bridge stopped during the round
	ProblemContextHigh      = "context_high"           // the round filled most of the context window
	ProblemRegistryTampered = "registry_tampered"      // the locked-decisions registry or its snapshot did not hold
	ProblemGuardModified    = "guard_modified"         // a block decision's guard changed
	ProblemLockedTouched    = "locked_touched"         // a locked decision was touched without a guard violation
)

// Problem is one entry of a round's problems.
type Problem struct {
	Kind string `json:"kind"`
	// Detail says it in one line, for the user.
	Detail string `json:"detail"`
	// Count is how many times it happened, when it can happen more than once.
	Count int `json:"count,omitempty"`
	// WaitedMs is how long the round waited, for a wait.
	WaitedMs int64 `json:"waitedMs,omitempty"`
}

// ContextHighPercent is the share of the window from which a round is
// reported as having filled it (ADR 0017).
const ContextHighPercent = 70

// problemWaitFloor is the shortest wait worth a report.
const problemWaitFloor = 2 * time.Second

// maxProblemSamples is how many examples a counted problem quotes.
const maxProblemSamples = 3

// maxProblemDetailRunes is the api stats parser's cap for one detail. Cut
// adds its mark past the cap it is given, so a detail that has to be cut is
// cut shorter here and the mark still fits the parser's cap.
const maxProblemDetailRunes = 1000

func problemDetail(detail string) string {
	line := oneLine(detail)
	if utf8.RuneCountInString(line) <= maxProblemDetailRunes {
		return line
	}
	return Cut(line, maxProblemDetailRunes-utf8.RuneCountInString(TruncatedMark))
}

// roundFacts is what a round came to, as far as its problems go.
type roundFacts struct {
	status, reason string
	pauses         []QuotaPause
	pausedFor      time.Duration
	peerWaited     time.Duration
	queueWaited    time.Duration
	machineFull    bool
	verifyWaited   time.Duration
	verify         *VerifyResult
	readError      string
	droppedLines   int
	denied         []DeniedCommand
	deniedCount    int
	failedTools    []string
	failedCount    int
	bridgeStopped  bool
	contextUsed    int
	contextSize    int
	// The locked-decisions evidence, already rendered for the user by the
	// round-end check; the counts are those of the decisions or files behind it.
	registryTampered      string
	registryTamperedCount int
	guardModified         string
	guardModifiedCount    int
	lockedTouched         string
	lockedTouchedCount    int
}

// problemsOf lists the problems of a round, in a fixed order: waits first,
// then what went wrong, then how the round ended. An empty list, not null,
// is what a caller reads.
func problemsOf(f roundFacts) []Problem {
	out := []Problem{}
	if f.machineFull && f.queueWaited >= problemWaitFloor {
		out = append(out, Problem{Kind: ProblemMachineFull, WaitedMs: f.queueWaited.Milliseconds(),
			Detail: "整机并发轮数已满，排队等了 " + minutesSeconds(f.queueWaited)})
	}
	if f.peerWaited >= problemWaitFloor {
		out = append(out, Problem{Kind: ProblemQuotaWait, WaitedMs: f.peerWaited.Milliseconds(),
			Detail: "同一引擎身份的另一轮在等额度，跟着等了 " + minutesSeconds(f.peerWaited)})
	}
	if own := f.pausedFor - f.peerWaited; len(f.pauses) > 0 || f.status == StatusQuotaPaused {
		detail := fmt.Sprintf("引擎额度用完，暂停 %d 次", max(len(f.pauses), 1))
		if own >= problemWaitFloor {
			detail += "，共等 " + minutesSeconds(own)
		}
		if n := len(f.pauses); n > 0 && f.pauses[n-1].ResumedAt == nil {
			detail += fmt.Sprintf("，预计 %s 恢复", clockOf(f.pauses[n-1].ResumeAt))
		}
		p := Problem{Kind: ProblemQuotaPaused, Count: max(len(f.pauses), 1), Detail: detail}
		if own > 0 {
			p.WaitedMs = own.Milliseconds()
		}
		out = append(out, p)
	}
	if f.verifyWaited >= problemWaitFloor {
		out = append(out, Problem{Kind: ProblemVerifyLockWait, WaitedMs: f.verifyWaited.Milliseconds(),
			Detail: "同项目另一轮的验证命令在跑，等了 " + minutesSeconds(f.verifyWaited)})
	}
	if f.verify != nil && f.verify.Environment != "" {
		out = append(out, Problem{Kind: ProblemEnvFailure,
			Detail: "验证命令因机器环境失败（不算代码的错）：" + f.verify.Environment})
	}
	if f.readError != "" {
		out = append(out, Problem{Kind: ProblemEngineRead, Detail: "读取引擎输出失败：" + f.readError})
	}
	if f.droppedLines > 0 {
		out = append(out, Problem{Kind: ProblemOversizedLine, Count: f.droppedLines,
			Detail: fmt.Sprintf("引擎有 %d 行输出超过上限被丢弃（多半是网页抓取之类的大结果），这一轮照常继续", f.droppedLines)})
	}
	if f.deniedCount > 0 {
		cmds := make([]string, 0, maxProblemSamples)
		for _, d := range f.denied {
			if len(cmds) == maxProblemSamples {
				break
			}
			cmds = append(cmds, Cut(oneLine(d.Command), 80))
		}
		out = append(out, Problem{Kind: ProblemCommandsDenied, Count: f.deniedCount,
			Detail: fmt.Sprintf("本地策略拒了 %d 条命令：%s", f.deniedCount, samplesOf(cmds, f.deniedCount))})
	}
	if f.failedCount > 0 {
		out = append(out, Problem{Kind: ProblemToolErrors, Count: f.failedCount,
			Detail: fmt.Sprintf("%d 次工具调用失败：%s", f.failedCount, samplesOf(f.failedTools, f.failedCount))})
	}
	if f.registryTampered != "" {
		out = append(out, Problem{Kind: ProblemRegistryTampered, Count: f.registryTamperedCount, Detail: f.registryTampered})
	}
	if f.guardModified != "" {
		out = append(out, Problem{Kind: ProblemGuardModified, Count: f.guardModifiedCount, Detail: f.guardModified})
	}
	if f.lockedTouched != "" {
		out = append(out, Problem{Kind: ProblemLockedTouched, Count: f.lockedTouchedCount, Detail: f.lockedTouched})
	}
	switch f.status {
	case StatusTimedOut:
		out = append(out, Problem{Kind: ProblemTimedOut, Detail: orEmpty(oneLine(f.reason), "这一轮到了时限")})
	case StatusStalled:
		out = append(out, Problem{Kind: ProblemStalled, Detail: orEmpty(oneLine(f.reason), "模型不再回应")})
	case StatusFailed:
		// A read error already says why.
		if f.readError == "" {
			out = append(out, Problem{Kind: ProblemFailed, Detail: orEmpty(oneLine(f.reason), "这一轮失败了")})
		}
	}
	if f.contextSize > 0 && f.contextUsed*100 >= f.contextSize*ContextHighPercent {
		out = append(out, Problem{Kind: ProblemContextHigh,
			Detail: fmt.Sprintf("上下文已用 %d%%（%dK/%dK）：下一轮用 fresh 开新会话，或把任务拆小、点名文件和函数", f.contextUsed*100/f.contextSize, f.contextUsed/1000, f.contextSize/1000)})
	}
	if f.bridgeStopped {
		out = append(out, Problem{Kind: ProblemBridgeStopped,
			Detail: "bridge 在这一轮中停止了；改动留在工作区，bridge 重启后重发这一轮"})
	}
	for i := range out {
		out[i].Detail = problemDetail(out[i].Detail)
	}
	return out
}

// samplesOf joins the examples of a counted problem, with an ellipsis when
// there were more.
func samplesOf(samples []string, count int) string {
	s := strings.Join(samples, "、")
	if count > len(samples) {
		s += " 等"
	}
	return s
}
