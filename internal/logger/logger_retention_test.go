package logger

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestOverLimit(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	lf := func(name string, age time.Duration, size int64, current bool) logFile {
		return logFile{
			name:    name,
			size:    size,
			modTime: now.Add(-age),
			current: current,
		}
	}

	tests := []struct {
		name     string
		files    []logFile
		maxAge   time.Duration
		maxTotal int64
		want     []string
	}{
		{
			name: "all within limits",
			files: []logFile{
				lf("a.log", time.Hour, 50, false),
				lf("b.log", 2*time.Hour, 50, false),
			},
			maxAge:   24 * time.Hour,
			maxTotal: 100,
			want:     nil,
		},
		{
			name: "age only",
			files: []logFile{
				lf("new.log", time.Hour, 1, false),
				lf("old.log", 25*time.Hour, 1, false),
			},
			maxAge:   24 * time.Hour,
			maxTotal: 100,
			want:     []string{"old.log"},
		},
		{
			name: "total size only",
			files: []logFile{
				lf("a-newest.log", time.Hour, 60, false),
				lf("c-oldest.log", 3*time.Hour, 10, false),
				lf("b-middle.log", 2*time.Hour, 50, false),
			},
			maxAge:   24 * time.Hour,
			maxTotal: 100,
			want:     []string{"b-middle.log", "c-oldest.log"},
		},
		{
			name: "union deduplicates overlapping files",
			files: []logFile{
				lf("newest.log", time.Hour, 80, false),
				lf("z-middle.log", 2*time.Hour, 30, false),
				lf("a-overlap.log", 10*time.Hour, 1, false),
			},
			maxAge:   5 * time.Hour,
			maxTotal: 100,
			want:     []string{"a-overlap.log", "z-middle.log"},
		},
		{
			name: "current file never appears",
			files: []logFile{
				lf("current.log", 10*time.Hour, 1000, true),
			},
			maxAge:   5 * time.Hour,
			maxTotal: 100,
			want:     nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := overLimit(tt.files, now, tt.maxAge, tt.maxTotal)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("overLimit() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNewLogRetentionWarning(t *testing.T) {
	preserveGlobalLogger(t)
	logDir := prepareRetentionTestLogDir(t)
	for _, name := range retentionTestFileNames() {
		writeOldBridgeLog(t, logDir, name)
	}

	l, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer l.Close()

	content, err := os.ReadFile(l.Path())
	if err != nil {
		t.Fatalf("failed to read current log: %v", err)
	}

	retentionLines := 0
	for _, line := range strings.Split(string(content), "\n") {
		if strings.Contains(line, "log retention") {
			retentionLines++
		}
	}
	if retentionLines != 1 {
		t.Fatalf("expected exactly one log retention line, got %d; content:\n%s", retentionLines, content)
	}
	text := string(content)
	if !strings.Contains(text, "[bridge] log retention: 3 files over limit") {
		t.Errorf("retention warning missing count or prefix: %s", text)
	}
	if !strings.Contains(text, "nothing deleted, remove manually or raise the limit") {
		t.Errorf("retention warning missing no-delete instruction: %s", text)
	}
}

func TestNewLogRetentionDoesNotDeleteFiles(t *testing.T) {
	preserveGlobalLogger(t)
	logDir := prepareRetentionTestLogDir(t)
	for _, name := range retentionTestFileNames() {
		writeOldBridgeLog(t, logDir, name)
	}

	before, err := os.ReadDir(logDir)
	if err != nil {
		t.Fatalf("failed to read log dir before New(): %v", err)
	}

	l, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer l.Close()

	for _, entry := range before {
		if _, err := os.Stat(filepath.Join(logDir, entry.Name())); err != nil {
			t.Errorf("pre-existing log file %s is missing after New(): %v", entry.Name(), err)
		}
	}

	after, err := os.ReadDir(logDir)
	if err != nil {
		t.Fatalf("failed to read log dir after New(): %v", err)
	}
	if len(after) != len(before)+1 {
		t.Errorf("expected New() to add only the current log file: before %d files, after %d files", len(before), len(after))
	}
}

func TestNewLogRetentionNoWarningWithinLimit(t *testing.T) {
	preserveGlobalLogger(t)
	prepareRetentionTestLogDir(t)

	l, err := New()
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer l.Close()

	content, err := os.ReadFile(l.Path())
	if err != nil {
		t.Fatalf("failed to read current log: %v", err)
	}
	if strings.Contains(string(content), "log retention") {
		t.Errorf("unexpected retention warning within limits: %s", content)
	}
}

func prepareRetentionTestLogDir(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))

	logDir := getLogDir()
	if err := os.MkdirAll(logDir, 0755); err != nil {
		t.Fatalf("failed to create log dir: %v", err)
	}
	return logDir
}

func retentionTestFileNames() []string {
	return []string{
		"bridge-2020-01-01.log",
		"bridge-2020-01-02.log",
		"bridge-2020-01-03.log",
	}
}

func writeOldBridgeLog(t *testing.T, logDir, name string) {
	t.Helper()
	path := filepath.Join(logDir, name)
	if err := os.WriteFile(path, []byte("old log\n"), 0644); err != nil {
		t.Fatalf("failed to write old log %s: %v", name, err)
	}
	oldTime := time.Now().Add(-40 * 24 * time.Hour)
	if err := os.Chtimes(path, oldTime, oldTime); err != nil {
		t.Fatalf("failed to age old log %s: %v", name, err)
	}
}

func preserveGlobalLogger(t *testing.T) {
	t.Helper()
	old := globalLogger
	t.Cleanup(func() {
		globalLogger = old
	})
}
