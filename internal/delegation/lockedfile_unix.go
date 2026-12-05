//go:build !windows

package delegation

import (
	"os"
	"syscall"
)

// lockPath takes an exclusive cross-process lock on the file at path (created
// when missing) and returns what releases it: BSD flock semantics, the lock
// held for the lifetime of the open file description.
func lockPath(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
