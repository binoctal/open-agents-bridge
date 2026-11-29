package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// defaultInstallCommand runs when the delegation settings name none.
const defaultInstallCommand = "npm install"

// maxInstallTail is how much of the install command's output is kept.
const maxInstallTail = 4096

// installTimeout bounds one run of the install command. Tests shorten it.
var installTimeout = 15 * time.Minute

// installWaitDelay is how long a command that exited well may keep its output
// pipe open through something it left running. Tests shorten it.
var installWaitDelay = 3 * time.Second

// InstallDeps runs installCommand inside the workspace with a 15 minute
// limit. It is the configured command and nothing else that runs, through
// sh, in the workspace, with the process environment inherited because the
// toolchain needs PATH. The tail of the output comes back in the success and
// in the error case; an error names the exit status, the timeout or the
// reason the command could not start.
func InstallDeps(ctx context.Context, tree *Tree, installCommand string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// installLabel is what the errors below call the command that runs.
	const installLabel = "装依赖命令"
	if tree == nil || tree.Path == "" {
		return "", errors.New("没有委托工作区，依赖没处装")
	}
	installCommand = strings.TrimSpace(installCommand)
	if installCommand == "" {
		installCommand = defaultInstallCommand
	}
	if strings.ContainsAny(installCommand, "\r\n") {
		return "", errors.New(installLabel + "必须是单行")
	}
	if info, err := os.Stat(tree.Path); err != nil || !info.IsDir() {
		return "", fmt.Errorf("委托工作区「%s」不存在了", tree.Path)
	}

	ctx, cancel := context.WithTimeout(ctx, installTimeout)
	defer cancel()
	// Checked here, not left to exec: a context that is done already must
	// not let the command start at all.
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("%s %q 没有启动：%w", installLabel, installCommand, err)
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", installCommand)
	cmd.Dir = tree.Path
	cmd.Env = os.Environ()
	// The timeout has to take the whole tool chain down, not only the shell.
	setProcessGroup(cmd)
	cmd.Cancel = func() error {
		killProcessGroup(cmd)
		return nil
	}
	// Something the command leaves running must not hold the result back.
	cmd.WaitDelay = installWaitDelay
	tail := &tailWriter{limit: maxInstallTail}
	// One writer for both: the lines keep the order the command wrote them.
	cmd.Stdout = tail
	cmd.Stderr = tail

	started := time.Now()
	err := cmd.Run()
	output := tail.tail()
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		// The caller's context may be shorter than the limit: say how long it
		// really took. Under a second is shown in milliseconds.
		elapsed := time.Since(started).Round(time.Second)
		if elapsed == 0 {
			elapsed = time.Since(started).Round(time.Millisecond)
		}
		return output, fmt.Errorf("%s %q 在 %s 内没有跑完：%w",
			installLabel, installCommand, elapsed, context.DeadlineExceeded)
	case ctx.Err() != nil:
		return output, fmt.Errorf("%s %q 被取消了：%w", installLabel, installCommand, ctx.Err())
	case err == nil:
		return output, nil
	case cmd.ProcessState != nil && cmd.ProcessState.Success():
		// The command finished well; only something it left behind kept its
		// output pipe open past WaitDelay.
		return output, nil
	default:
		return output, fmt.Errorf("%s %q 失败了（%s）", installLabel, installCommand, endStatus(cmd, err))
	}
}

// endStatus names how a command ended: its exit status ("exit status 1"),
// the signal that killed it, or why it could not start.
func endStatus(cmd *exec.Cmd, err error) string {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.String()
	}
	return "启动不了：" + err.Error()
}

// tailWriter keeps the last limit bytes written to it and counts the rest.
type tailWriter struct {
	mu      sync.Mutex
	kept    []byte
	dropped int
	limit   int
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.kept = append(w.kept, p...)
	if over := len(w.kept) - w.limit; over > 0 {
		w.dropped += over
		copy(w.kept, w.kept[over:])
		w.kept = w.kept[:len(w.kept)-over]
	}
	return len(p), nil
}

// tail returns what was kept. When something was dropped, the first kept
// line is usually cut in half: the cut is moved to the next line break (or
// past an incomplete character) and a first line says how much is missing.
func (w *tailWriter) tail() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	kept := w.kept
	if w.dropped == 0 {
		return string(kept)
	}
	dropped := w.dropped
	if i := bytes.IndexByte(kept[:min(len(kept), 1024)], '\n'); i >= 0 {
		dropped += i + 1
		kept = kept[i+1:]
	} else {
		_, size := utf8.DecodeRune(kept)
		kept = kept[size:]
	}
	return fmt.Sprintf("[前面还有 %d 字节的输出已省略]\n%s", dropped, kept)
}
