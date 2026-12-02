package workspace

import (
	"context"
	"errors"
	"strings"
	"time"
)

// MaxVerifyTail is how much of the verify command's output is kept.
const MaxVerifyTail = 2048

// verifyTimeout bounds one run of the verify command. Tests shorten it.
var verifyTimeout = 15 * time.Minute

// Verification is how one run of the verify command ended.
type Verification struct {
	// ExitCode is the command's exit code; -1 when it did not exit on its
	// own (timed out, cancelled, could not start).
	ExitCode  int
	Output    string
	ElapsedMs int64
	// Problem says why the command did not exit on its own, "" when it did.
	Problem string
}

// RunVerify runs the verify command of a delegation in dir with env, bounded
// by 15 minutes and by ctx. A command that ran and failed is a result, not an
// error: its exit code says so.
func RunVerify(ctx context.Context, dir, command string, env []string) Verification {
	const label = "验证命令"
	started := time.Now()
	command = strings.TrimSpace(command)
	if command == "" || strings.ContainsAny(command, "\r\n") {
		return Verification{ExitCode: -1, Problem: label + "必须是非空的单行"}
	}
	output, code, err := runShell(ctx, dir, command, label, verifyTimeout, env, MaxVerifyTail)
	v := Verification{ExitCode: code, Output: output, ElapsedMs: time.Since(started).Milliseconds()}
	if err != nil && code < 0 {
		v.Problem = err.Error()
		if errors.Is(err, context.DeadlineExceeded) {
			v.Problem = label + "超时：" + err.Error()
		}
	}
	return v
}
