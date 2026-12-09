//go:build unix

package main

import (
	"errors"
	"os/exec"
	"syscall"
)

// loginEngineProcessGroup prepares the readiness-check engine's command for a
// timeout that really ends it: the engine runs as the leader of a process
// group of its own, and the context's cancel kills that whole group. Killing
// only the engine would leave the check waiting on the output pipes held by
// the engine's children (an update check, a plugin it spawned), because
// Stdout/Stderr stay open until every inheritor exits.
func loginEngineProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// The negative pid addresses the group: the engine and everything it
		// started. ESRCH just means the group is already gone.
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
}
