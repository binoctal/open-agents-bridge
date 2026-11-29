//go:build windows

package workspace

import "os/exec"

// Windows has no process groups to hand to a child: the timeout kills the
// shell itself, and whatever the shell started is left to end on its own.
func setProcessGroup(cmd *exec.Cmd) {}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
