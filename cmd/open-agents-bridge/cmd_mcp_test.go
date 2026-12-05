package main

import (
	"bytes"
	"context"
	"net"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/delegation"
)

// A tool runs the command line's own client: its failure line and exit code
// come back to the tool as they are, and a cancelled call closes the
// connection to the bridge.
func TestRunMCPCallUsesTheDelegationClient(t *testing.T) {
	previous := newDelegateClient
	t.Cleanup(func() { newDelegateClient = previous })

	newDelegateClient = func() *delegation.Client {
		return &delegation.Client{
			ConfigDir: t.TempDir(),
			ResolveMachine: func(string) (string, error) {
				return "", &delegation.ExitError{Code: delegation.ExitNoBridge, Message: "bridge 没有在运行"}
			},
			Dial: func(string) (net.Conn, error) { t.Fatal("dialled"); return nil, nil },
		}
	}
	var out, errs bytes.Buffer
	code, reason := runMCPCall(context.Background(), delegation.Call{Command: delegation.CmdStatus}, "", &out, &errs)
	if code != delegation.ExitNoBridge || !strings.Contains(reason, "bridge 没有在运行") || !strings.Contains(out.String(), `"status":"failed"`) {
		t.Fatalf("code %d, reason %q, out %q", code, reason, out.String())
	}

	// A wait whose call is cancelled: the connection is closed under it.
	client, server := net.Pipe()
	t.Cleanup(func() { server.Close() })
	go func() {
		buf := make([]byte, 4096)
		_, _ = server.Read(buf)
	}()
	newDelegateClient = func() *delegation.Client {
		return &delegation.Client{
			ConfigDir:      t.TempDir(),
			ResolveMachine: func(string) (string, error) { return "m", nil },
			Dial:           func(string) (net.Conn, error) { return client, nil },
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		code, _ := runMCPCall(ctx, delegation.Call{Command: delegation.CmdWait, DelegationID: "dl-a1b2c3"}, "", &out, &errs)
		done <- code
	}()
	cancel()
	if code := <-done; code != delegation.ExitNoBridge {
		t.Fatalf("a cancelled wait ended with %d", code)
	}
}
