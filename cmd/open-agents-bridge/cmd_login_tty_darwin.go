//go:build darwin

package main

import (
	"os"
	"syscall"
	"unsafe"
)

// stdinIsTerminal asks the terminal driver itself: the TIOCGETA ioctl
// succeeds only on a real tty. /dev/null is also a character device, so the
// os.ModeCharDevice test alone would count it as a terminal and ask the start
// question of a redirected standard input.
func stdinIsTerminal(f *os.File) bool {
	var termios syscall.Termios
	_, _, errno := syscall.Syscall6(
		syscall.SYS_IOCTL,
		f.Fd(),
		uintptr(syscall.TIOCGETA),
		uintptr(unsafe.Pointer(&termios)),
		0, 0, 0,
	)
	return errno == 0
}
