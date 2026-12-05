package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"

	"github.com/binoctal/open-agents-bridge/internal/delegation"
	"github.com/binoctal/open-agents-bridge/internal/mcpserver"
	"github.com/binoctal/open-agents-bridge/internal/updater"
	"github.com/spf13/cobra"
)

// `open-agents-bridge mcp`: the delegation commands as the tools of an MCP
// server on the standard input and output, for the commander's main session
// (ADR 0010). Like the delegation commands it talks to the bridge that is
// already running and never starts one.

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Serve the delegation commands as MCP tools on stdio",
	Long: `Serves the delegation commands as the tools of a Model Context
Protocol server on the standard input and output, for the main session of
a delegation. Each tool is one delegation command with the same checks
and the same answer: delegate_list, delegate_status, delegate_init,
delegate_start, delegate_send, delegate_wait, delegate_criteria,
delegate_cancel, delegate_merge, delegate_archive and delegate_decide. start and send hand the round over
and answer at once; wait follows it to its end.

The tools talk to the bridge that is already running on this machine and
never start one.

Add it to Claude Code:
  claude mcp add open-agents -- open-agents-bridge mcp`,
	Args:          cobra.NoArgs,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		server := &mcpserver.Server{
			Name:    "open-agents",
			Version: updater.Version,
			Run:     runMCPCall,
			Logf: func(format string, args ...any) {
				fmt.Fprintf(os.Stderr, format+"\n", args...)
			},
		}
		return server.Serve(cmd.Context(), os.Stdin, os.Stdout)
	},
}

func init() {
	rootCmd.AddCommand(mcpCmd)
}

// runMCPCall runs one delegation command for a tool: the command line's
// client, with the tool's buffers for its output and the task as its
// standard input. A tool call the client cancels closes the connection to
// the bridge, which is what killing the command does.
func runMCPCall(ctx context.Context, call delegation.Call, message string, out, errw io.Writer) (int, string) {
	client := newDelegateClient()
	client.Out, client.Err = out, errw
	client.Stdin = strings.NewReader(message)
	// No tool starts a main session.
	client.Exec = nil
	dial := client.Dial
	client.Dial = func(path string) (net.Conn, error) {
		raw, err := dial(path)
		if err != nil {
			return raw, err
		}
		// The hook closes the raw connection: it may run at once, on a
		// context already cancelled, while the wrapper is being built.
		stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
		return &stopOnClose{Conn: raw, stop: stop}, nil
	}
	err := client.Run(call)
	if err == nil {
		return delegation.ExitOK, ""
	}
	var exit *delegation.ExitError
	if errors.As(err, &exit) {
		return exit.Code, exit.Message
	}
	return delegation.ExitFailed, err.Error()
}

// stopOnClose drops the cancel hook of a connection once it is closed.
type stopOnClose struct {
	net.Conn
	stop func() bool
}

func (c *stopOnClose) Close() error {
	c.stop()
	return c.Conn.Close()
}
