package session

import (
	"os"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/logger"
)

func TestGetMissingSessionDoesNotWarn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", home)

	log, err := logger.New()
	if err != nil {
		t.Fatalf("logger.New() failed: %v", err)
	}
	defer log.Close()

	logger.SetGlobalLevel("warn")
	m := NewManager()
	if got := m.Get("missing-at-warn"); got != nil {
		t.Fatalf("Get() = %v, want nil", got)
	}

	content, err := os.ReadFile(log.Path())
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	if strings.Contains(string(content), "Session not found") {
		t.Fatalf("warn-level log must not contain Session not found, got:\n%s", content)
	}

	logger.SetGlobalLevel("debug")
	m.Get("missing-at-debug")
	content, err = os.ReadFile(log.Path())
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	if !strings.Contains(string(content), "Session not found: missing-at-debug (active sessions: 0)") {
		t.Fatalf("debug log must contain the session id and active count, got:\n%s", content)
	}
	if strings.Contains(string(content), "Active sessions:") {
		t.Fatalf("debug log must not contain the active session list, got:\n%s", content)
	}
}
