package delegation

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/binoctal/open-agents-bridge/internal/logger"
)

func newBridgeLog(t *testing.T) string {
	t.Helper()
	l, err := logger.New()
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	l.SetConsoleLevel("error")
	t.Cleanup(func() { _ = l.Close() })
	return l.Path()
}

func bridgeLogContents(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read bridge log: %v", err)
	}
	return string(data)
}

func roundLogLines(content, needle string) []string {
	var out []string
	for _, line := range strings.Split(content, "\n") {
		if strings.Contains(line, needle) {
			out = append(out, line)
		}
	}
	return out
}

func TestDelegationLogsRoundStartAndCompletedEnd(t *testing.T) {
	r := newRig(t)
	logPath := newBridgeLog(t)
	r.plan(RoleImplementer, script("日志完成", "text 做完了"))

	res := r.wait(r.submit(RoleImplementer, "日志完成"))
	assertStatus(t, res, StatusCompleted)

	content := bridgeLogContents(t, logPath)
	start := fmt.Sprintf("[delegation] round start id=%s run=%d role=%s", r.id, res.Run, res.Role)
	if !strings.Contains(content, "[INFO] "+start) {
		t.Fatalf("bridge log does not contain the INFO start line %q:\n%s", start, content)
	}

	end := fmt.Sprintf("[delegation] round end id=%s run=%d role=%s status=%s", r.id, res.Run, res.Role, StatusCompleted)
	lines := roundLogLines(content, "[delegation] round end")
	if len(lines) != 1 {
		t.Fatalf("%d round-end lines, want exactly 1:\n%s", len(lines), content)
	}
	if !strings.Contains(lines[0], "[INFO] "+end) {
		t.Errorf("completed round end is not INFO: %s", lines[0])
	}
	if !strings.Contains(lines[0], "elapsedMs=") || !strings.Contains(lines[0], "reason=") {
		t.Errorf("completed round end misses elapsedMs or reason: %s", lines[0])
	}
}

func TestDelegationLogsCancelledRoundEnd(t *testing.T) {
	r := newRig(t)
	logPath := newBridgeLog(t)
	r.plan(RoleImplementer, script("日志取消", "sleep 60000"))

	tk := r.submit(RoleImplementer, "日志取消")
	r.waitPrompt(RoleImplementer, 1)
	if got := r.m.Cancel(r.id); len(got) != 1 {
		t.Fatalf("Cancel returned %v, want the one round", got)
	}
	res := r.wait(tk)
	assertStatus(t, res, StatusCancelled)

	content := bridgeLogContents(t, logPath)
	end := fmt.Sprintf("[delegation] round end id=%s run=%d role=%s status=%s", r.id, res.Run, res.Role, StatusCancelled)
	lines := roundLogLines(content, "[delegation] round end")
	if len(lines) != 1 {
		t.Fatalf("%d round-end lines, want exactly 1:\n%s", len(lines), content)
	}
	if !strings.Contains(lines[0], "[WARN] "+end) {
		t.Errorf("cancelled round end is not WARN: %s", lines[0])
	}
	if !strings.Contains(lines[0], "elapsedMs=") || !strings.Contains(lines[0], "reason=") {
		t.Errorf("cancelled round end misses elapsedMs or reason: %s", lines[0])
	}
}

func TestRoundEndLogReason(t *testing.T) {
	exactASCII := strings.Repeat("a", 120)
	exactChinese := strings.Repeat("界", 120)
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "empty", input: "", want: ""},
		{name: "unchanged", input: "plain reason", want: "plain reason"},
		{name: "newlines become spaces", input: "one\ntwo\r\nthree\rfour", want: "one two three four"},
		{name: "exactly 120 ASCII characters unchanged", input: exactASCII, want: exactASCII},
		{name: "ASCII cut at 120 characters", input: exactASCII + "x", want: exactASCII},
		{name: "exactly 120 Chinese characters unchanged", input: exactChinese, want: exactChinese},
		{name: "Chinese cut at 120 characters", input: exactChinese + "界", want: exactChinese},
		{name: "mixed text cut by character", input: strings.Repeat("界", 119) + "abc", want: strings.Repeat("界", 119) + "a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := roundEndLogReason(tt.input)
			if got != tt.want {
				t.Errorf("roundEndLogReason() = %q, want %q", got, tt.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("roundEndLogReason() is not valid UTF-8: %q", got)
			}
			if n := utf8.RuneCountInString(got); n > 120 {
				t.Errorf("roundEndLogReason() has %d characters, want at most 120", n)
			}
		})
	}
}
