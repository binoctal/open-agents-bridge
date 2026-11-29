//go:build windows

package protocol

import (
	"os/exec"
)

func setProcessGroup(cmd *exec.Cmd) {
	// Windows doesn't support Setpgid; rely on cmd.Process.Kill()
}

func killProcessGroup(cmd *exec.Cmd) {
	cmd.Process.Kill()
}

// Delegated sessions exist on the bridge's Unix daemon socket alone, so a
// session's command group is never started here; the type keeps the adapter
// the same on every platform.
type commandGroup struct{}

func startCommandGroup() (*commandGroup, error) {
	return nil, errNoCommandGroup
}

func (g *commandGroup) over() bool { return false }

func (g *commandGroup) join(*exec.Cmd) {}

func (g *commandGroup) end() {}
