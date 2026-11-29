//go:build !linux

package delegation

import "net"

// peerSupported is false where the kernel cannot vouch for who is on the
// other end of a socket file: the bridge listens nowhere, and every
// delegation command says so.
const peerSupported = false

// peerUser is never called where peerSupported is false.
func peerUser(conn net.Conn) (int, error) {
	return 0, ErrUnsupportedSystem
}

// staleSocketRefused is never called where peerSupported is false.
func staleSocketRefused(err error) bool {
	return false
}
