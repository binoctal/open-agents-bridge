//go:build !windows

package protocol

import (
	"io"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killProcessGroup(cmd *exec.Cmd) {
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		cmd.Process.Kill()
	}
}

// commandGroup is the process group a delegated session runs its terminal
// commands in. Its leader is a holder started by the bridge that does
// nothing but wait on its standard input: when the bridge lets go of that
// input — the session ended, or the bridge itself went away — the holder
// takes the whole group down. Nothing a delegated session started through the
// shell outlives it, not even a command that put itself in the background.
//
// The holder also keeps the group's number taken for as long as the group
// is in use: a number that belongs to a live (or not yet collected) process
// cannot be handed to another process, so ending the group can only ever
// hit the processes of this session.
//
// A group is no sandbox: a program that starts its own session leaves it.
type commandGroup struct {
	pgid  int
	stdin io.WriteCloser
	// ended is closed once the holder was collected.
	ended chan struct{}
	once  sync.Once
}

// commandGroupHolder waits for the end of its input and then kills the
// process group it leads. `kill -KILL -<negative pid>` is understood by
// dash, bash and busybox ash alike.
const commandGroupHolder = "while read -r held; do :; done; kill -KILL -$$"

// startCommandGroup starts the holder of a new process group.
func startCommandGroup() (*commandGroup, error) {
	cmd := exec.Command("sh", "-c", commandGroupHolder)
	// The environment of the bridge process and nothing of the session's
	// profile: the holder runs no command of the session.
	setProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		stdin.Close()
		return nil, err
	}
	group := &commandGroup{pgid: cmd.Process.Pid, stdin: stdin, ended: make(chan struct{})}
	go func() {
		defer close(group.ended)
		_ = cmd.Wait()
	}()
	return group, nil
}

// over tells whether the holder is gone, so the group cannot be joined.
func (g *commandGroup) over() bool {
	select {
	case <-g.ended:
		return true
	default:
		return false
	}
}

// join makes cmd run in the group. Call it before the command starts.
func (g *commandGroup) join(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: g.pgid}
}

// end kills every process of the group and may be called more than once.
// It returns once the holder is gone: a group nobody belongs to cannot be
// joined, so no command starts in this one afterwards.
func (g *commandGroup) end() {
	g.once.Do(func() {
		g.stdin.Close()
		_ = syscall.Kill(-g.pgid, syscall.SIGKILL)
		select {
		case <-g.ended:
		case <-time.After(2 * time.Second):
		}
		// A process forking while the first kill swept the group may have
		// left a child behind: sweep again.
		_ = syscall.Kill(-g.pgid, syscall.SIGKILL)
	})
}
