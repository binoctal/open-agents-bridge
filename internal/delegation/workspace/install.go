package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/binoctal/open-agents-bridge/internal/resgroup"
)

// retiredDefaultInstall is what the delegation page filled in by itself
// before v0.13.54, whatever the repository: a card that still says it was
// most likely never set by anyone, so it is read as unset.
const retiredDefaultInstall = "npm install"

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
		// The caller decides what runs (ResolveInstallCommand); nothing is
		// guessed here.
		return "", errors.New("没有" + installLabel)
	}
	if strings.ContainsAny(installCommand, "\r\n") {
		return "", errors.New(installLabel + "必须是单行")
	}
	if info, err := os.Stat(tree.Path); err != nil || !info.IsDir() {
		return "", fmt.Errorf("委托工作区「%s」不存在了", tree.Path)
	}

	output, _, err := runShell(ctx, tree.Path, installCommand, installLabel, installTimeout, os.Environ(), maxInstallTail)
	return output, err
}

// detectedInstalls is how a repository without an install command of its own
// gets its dependencies, by the first marker file found at its top: lock
// files before manifests, so the package manager the repository chose wins.
// A Python repository without a lock is left alone: pip would install into
// whatever environment the bridge runs in.
var detectedInstalls = []struct{ marker, command string }{
	{"pnpm-lock.yaml", "pnpm install --frozen-lockfile"},
	{"yarn.lock", "yarn install"},
	{"bun.lock", "bun install"},
	{"bun.lockb", "bun install"},
	{"package-lock.json", "npm install"},
	{"package.json", "npm install"},
	{"go.mod", "go mod download"},
	{"Cargo.toml", "cargo fetch"},
	{"uv.lock", "uv sync"},
	{"poetry.lock", "poetry install"},
	{"Gemfile.lock", "bundle install"},
}

// ResolveInstallCommand is the command that installs the dependencies of the
// repository at dir: the configured one, or — when none is configured, or the
// one configured is the retired default "npm install" — the one its marker
// files name (detected is then true). "" when nothing says how: the
// dependencies are left alone rather than installed by a guess.
func ResolveInstallCommand(dir, configured string) (command string, detected bool) {
	configured = strings.TrimSpace(configured)
	if configured != "" && configured != retiredDefaultInstall {
		return configured, false
	}
	command = DetectInstallCommand(dir)
	return command, command != ""
}

// DetectInstallCommand names the install command for the repository at dir
// from its marker files; "" when nothing there says how.
func DetectInstallCommand(dir string) string {
	for _, d := range detectedInstalls {
		if info, err := os.Stat(filepath.Join(dir, d.marker)); err == nil && !info.IsDir() {
			return d.command
		}
	}
	return ""
}

// runShellProcess is the layer that runs the wrapped process of runShell. It
// is a variable so a test can capture the command line it is handed — the
// systemd-run wrap of the resource group, or the nice fallback — and answer
// without starting anything.
var runShellProcess = func(cmd *exec.Cmd) error { return cmd.Run() }

// runShell runs one configured command line through sh in dir, bounded by
// limit and by ctx, with env as its environment. It keeps the last tail bytes
// of what the command printed and returns them with the exit code (-1 when
// the command did not exit on its own: it timed out, was cancelled or could
// not start). An error names the exit status, the timeout or the reason the
// command could not start; label is what it calls the command.
//
// The command runs inside the delegation resource group (ADR 0013), in the
// tailed form: a shell inside the scope tells, from inside, whether the
// memory cap ended the command (C4) — a scope is collected the moment its
// command exits, so nothing outside can read its memory.events afterwards.
// Once the command is over — however it ended — its scope is stopped, so
// nothing it left behind survives it.
func runShell(ctx context.Context, dir, command, label string, limit time.Duration, env []string, tail int) (string, int, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	// Checked here, not left to exec: a context that is done already must
	// not let the command start at all.
	if err := ctx.Err(); err != nil {
		return "", -1, fmt.Errorf("%s %q 没有启动：%w", label, command, err)
	}
	if env == nil {
		env = os.Environ()
	}
	name, args, extra, launch := resgroup.WrapTailed(resgroup.RunUnit(), "sh", []string{"-c", command}, env)
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(append([]string(nil), env...), extra...)
	// The timeout has to take the whole tool chain down, not only the shell.
	setProcessGroup(cmd)
	cmd.Cancel = func() error {
		killProcessGroup(cmd)
		return nil
	}
	// Something the command leaves running must not hold the result back.
	cmd.WaitDelay = installWaitDelay
	w := &tailWriter{limit: tail}
	// One writer for both: the lines keep the order the command wrote them.
	cmd.Stdout = w
	cmd.Stderr = w

	started := time.Now()
	err := runShellProcess(cmd)
	output := w.tail()
	launch.End()
	code := -1
	if cmd.ProcessState != nil && cmd.ProcessState.Exited() {
		code = cmd.ProcessState.ExitCode()
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		// The caller's context may be shorter than the limit: say how long it
		// really took. Under a second is shown in milliseconds.
		elapsed := time.Since(started).Round(time.Second)
		if elapsed == 0 {
			elapsed = time.Since(started).Round(time.Millisecond)
		}
		return output, -1, fmt.Errorf("%s %q 在 %s 内没有跑完：%w",
			label, command, elapsed, context.DeadlineExceeded)
	case ctx.Err() != nil:
		return output, -1, fmt.Errorf("%s %q 被取消了：%w", label, command, ctx.Err())
	case err == nil:
		return output, code, nil
	case cmd.ProcessState != nil && cmd.ProcessState.Success():
		// The command finished well; only something it left behind kept its
		// output pipe open past WaitDelay.
		return output, 0, nil
	default:
		return output, code, fmt.Errorf("%s %q 失败了（%s）", label, command, endStatus(cmd, err))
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
