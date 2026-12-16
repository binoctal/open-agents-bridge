//go:build windows

package delegation

import (
	"os"
	"syscall"
	"unsafe"
)

const lockfileExclusiveLock = 0x00000002

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
)

// lockPath takes an exclusive cross-process lock on the first byte range of
// the file at path (created when missing) and returns what releases it. The
// byte need not exist: LockFileEx locks the range of the handle for every
// process using this same protocol, which is all updateLockedFile needs.
func lockPath(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	var overlapped syscall.Overlapped
	r1, _, callErr := procLockFileEx.Call(
		f.Fd(), lockfileExclusiveLock, 0, 1, 0,
		uintptr(unsafe.Pointer(&overlapped)),
	)
	if r1 == 0 {
		f.Close()
		return nil, callErr
	}
	return func() {
		var overlapped syscall.Overlapped
		_, _, _ = procUnlockFileEx.Call(
			f.Fd(), 0, 1, 0,
			uintptr(unsafe.Pointer(&overlapped)),
		)
		_ = f.Close()
	}, nil
}
