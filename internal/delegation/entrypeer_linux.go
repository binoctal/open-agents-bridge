//go:build linux

package delegation

import (
	"errors"
	"net"
	"syscall"
)

// peerSupported tells that the kernel can say which system user is on the
// other end of a socket.
const peerSupported = true

// peerUser returns the uid the kernel saw when the connection was made. It is
// the kernel's word: nothing the client sends is involved.
func peerUser(conn net.Conn) (int, error) {
	unix, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, errors.New("不是 Unix 套接字")
	}
	raw, err := unix.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var ctlErr error
	if err := raw.Control(func(fd uintptr) {
		cred, ctlErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if ctlErr != nil {
		return 0, ctlErr
	}
	if cred == nil {
		return 0, errors.New("内核没有给出对方的身份")
	}
	return int(cred.Uid), nil
}

// staleSocketRefused tells that nothing listens on a socket file: the only
// answer a dead socket gives.
func staleSocketRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED)
}
