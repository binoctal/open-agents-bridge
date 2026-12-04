package bridge

import (
	"strings"
	"testing"
)

// The hook command names this executable, the socket of the machine and the
// delegation; an id or role that is not one makes no command, so nothing
// unchecked reaches a shell line.
func TestToolHookCommand(t *testing.T) {
	if toolHookCommand(t.TempDir(), "") != nil {
		t.Error("no machine id still made a hook")
	}
	hook := toolHookCommand("/cfg/it's", "m-1")
	if hook == nil {
		t.Fatal("no hook")
	}
	got := hook("dl-abcdef", "implementer")
	for _, part := range []string{" delegate hook pretool --socket '", `it'\''s`, " --id dl-abcdef --role implementer"} {
		if !strings.Contains(got, part) {
			t.Errorf("command %q lacks %q", got, part)
		}
	}
	for _, bad := range [][2]string{{"dl-x; rm -rf /", "implementer"}, {"dl-abcdef", "commander"}, {"dl-abcdef", "implementer --x"}} {
		if c := hook(bad[0], bad[1]); c != "" {
			t.Errorf("hook(%q, %q) = %q, want none", bad[0], bad[1], c)
		}
	}
}
