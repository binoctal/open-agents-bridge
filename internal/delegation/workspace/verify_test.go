package workspace

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestRunVerifyReportsExitCodeAndTail(t *testing.T) {
	dir := t.TempDir()
	pass := RunVerify(context.Background(), dir, "echo all good", os.Environ())
	if pass.ExitCode != 0 || pass.Problem != "" || !strings.Contains(pass.Output, "all good") {
		t.Errorf("pass = %+v", pass)
	}
	fail := RunVerify(context.Background(), dir, "echo broken >&2; exit 3", os.Environ())
	if fail.ExitCode != 3 || fail.Problem != "" || !strings.Contains(fail.Output, "broken") {
		t.Errorf("fail = %+v, want exit 3 with its output and no problem", fail)
	}
}

func TestRunVerifyRunsInTheGivenDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/marker", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	v := RunVerify(context.Background(), dir, "test -f marker", os.Environ())
	if v.ExitCode != 0 {
		t.Errorf("v = %+v, want the command run in the workspace", v)
	}
}

func TestRunVerifyKeepsOnlyTheTail(t *testing.T) {
	v := RunVerify(context.Background(), t.TempDir(), "yes line | head -n 5000; echo LAST", os.Environ())
	if len(v.Output) > MaxVerifyTail+100 || !strings.HasSuffix(strings.TrimSpace(v.Output), "LAST") {
		t.Errorf("output of %d bytes, ends %q", len(v.Output), v.Output[max(0, len(v.Output)-20):])
	}
}

func TestRunVerifyTimesOut(t *testing.T) {
	old := verifyTimeout
	verifyTimeout = 200 * time.Millisecond
	t.Cleanup(func() { verifyTimeout = old })
	v := RunVerify(context.Background(), t.TempDir(), "sleep 5", os.Environ())
	if v.ExitCode != -1 || !strings.Contains(v.Problem, "超时") {
		t.Errorf("v = %+v, want a timeout", v)
	}
}

func TestRunVerifyRefusesAnEmptyOrMultiLineCommand(t *testing.T) {
	for _, cmd := range []string{"", "  ", "a\nb"} {
		if v := RunVerify(context.Background(), t.TempDir(), cmd, os.Environ()); v.ExitCode != -1 || v.Problem == "" {
			t.Errorf("%q: v = %+v, want refused", cmd, v)
		}
	}
}
