package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/spf13/cobra"
)

var rootCmd = &cobra.Command{
	Use:   "open-agents-bridge",
	Short: "Open Agents Bridge - Connect AI CLI tools to the cloud",
	Long: `Open Agents Bridge is a local daemon that connects your AI CLI tools
(Claude, Cline, Codex, Gemini) to the Open Agents cloud platform.

It enables remote monitoring, permission management, and real-time
collaboration across multiple machines.`,
}

func main() {
	os.Exit(run())
}

// run performs the command line and says how a failed one ended.
func run() int {
	cmd, err := rootCmd.ExecuteC()
	if err != nil {
		return exitCode(cmd, err)
	}
	return 0
}

// exitCode is the code a failed command line ends with, after its reason is
// said on the standard error.
//
// A delegation command chooses its own code (design D7 of
// add-local-delegation), and its usage is said as well when the code is 2.
// What the command line library complains about on a delegation command — a
// flag that does not exist, a word too many — is a wrong command line in the
// same way. Every other error is said as before and ends the process with 1.
func exitCode(cmd *cobra.Command, err error) int {
	var ended interface{ ExitCode() int }
	if errors.As(err, &ended) {
		cmd.PrintErrln("Error:", err.Error())
		if ended.ExitCode() == delegation.ExitUsage {
			cmd.PrintErrln(cmd.UsageString())
		}
		return ended.ExitCode()
	}
	if !underDelegate(cmd) {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cmd.PrintErrln("Error:", err.Error())
	cmd.PrintErrln(cmd.UsageString())
	return delegation.ExitUsage
}

// underDelegate says whether a command is `delegate` or one of its commands.
func underDelegate(cmd *cobra.Command) bool {
	for c := cmd; c != nil; c = c.Parent() {
		if c == delegateCmd {
			return true
		}
	}
	return false
}

func init() {
	rootCmd.AddCommand(startCmd)
	rootCmd.AddCommand(delegateCmd)
	rootCmd.AddCommand(experimentReportCmd)
	rootCmd.AddCommand(pairCmd)
	rootCmd.AddCommand(loginCmd)
	rootCmd.AddCommand(machinesCmd)
	rootCmd.AddCommand(statusCmd)
	rootCmd.AddCommand(serviceCmd)
	rootCmd.AddCommand(logsCmd)
	rootCmd.AddCommand(cleanCmd)
	rootCmd.AddCommand(updateCmd)
	rootCmd.AddCommand(versionCmd)
	rootCmd.AddCommand(nodeCmd)
}
