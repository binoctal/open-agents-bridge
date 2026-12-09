//go:build !linux && !darwin && !windows

package main

import "os"

// stdinIsTerminal keeps the stdlib-only character-device test: on the
// remaining platforms the standard library offers no direct terminal ioctl,
// and the null device's identity is not comparable through os.FileInfo. An
// immediate EOF while reading the answer is treated as "no answer" by the
// caller rather than the default yes, so a redirected standard input still
// never starts a bridge by accident.
func stdinIsTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}
