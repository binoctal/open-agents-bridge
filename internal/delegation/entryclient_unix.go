//go:build unix

package delegation

import (
	"os/exec"
	"syscall"
)

// ExecMainSession replaces this command line with the main session. It only
// returns when the session could not be started.
func ExecMainSession(program string, args, env []string) error {
	// The program is looked up in the PATH of this process: exec does not
	// search it by itself.
	path, err := exec.LookPath(program)
	if err != nil {
		return err
	}
	return syscall.Exec(path, append([]string{path}, args...), env)
}
