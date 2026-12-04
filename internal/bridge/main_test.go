package bridge

import (
	"fmt"
	"os"
	"testing"
)

// TestMain points Claude Code's configuration directory at a throwaway one:
// a started delegation side keeps the delegate-entry skill in place, and a
// test must never write into the Claude Code of whoever runs it.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "bridge-test-claude-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("CLAUDE_CONFIG_DIR", dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
