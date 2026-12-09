//go:build windows

package main

import (
	"os"
	"syscall"
	"unsafe"
)

var loginGetConsoleMode = syscall.NewLazyDLL("kernel32.dll").NewProc("GetConsoleMode")

// stdinIsTerminal asks the console driver itself: GetConsoleMode succeeds only
// on a real console. NUL is also a character device, so the os.ModeCharDevice
// test alone would count it as a terminal and ask the start question of a
// redirected standard input.
func stdinIsTerminal(f *os.File) bool {
	var mode uint32
	ret, _, _ := loginGetConsoleMode.Call(f.Fd(), uintptr(unsafe.Pointer(&mode)))
	return ret != 0
}
