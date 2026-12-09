//go:build !unix

package main

import "os/exec"

// loginEngineProcessGroup is a no-op where process groups are not available
// this way: the engine itself is still killed by exec.CommandContext, and
// cmd.WaitDelay bounds how long the check waits on the output pipes
// afterwards.
func loginEngineProcessGroup(cmd *exec.Cmd) {}
