//go:build linux

package delegation

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// deadSocket leaves a socket file at path that nobody answers, as a bridge
// that was killed leaves its own.
func deadSocket(t *testing.T, path string) {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Listen(fd, 1); err != nil {
		t.Fatal(err)
	}
}

// The socket file of a bridge that is gone is taken over: the entry listens
// there again and answers on it.
func TestEntryTakesOverItsOwnDeadSocket(t *testing.T) {
	er := newEntryRig(t)
	path := SocketPath(er.cfgDir, "dead")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	deadSocket(t, path)
	e := er.listen(t, "dead")
	if e.Path() != path {
		t.Fatalf("the entry moved to %q", e.Path())
	}
	if info, err := os.Stat(path); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("the socket is %v, %v", info, err)
	}
	// It is the new entry that answers.
	c := dialEntry(t, e)
	var ready Readiness
	decode(t, c.ask(request(CmdStatus, "req-1", "")), &ready)
	if ready.Command != CmdStatus {
		t.Fatalf("status answered %q", ready.Command)
	}
}
