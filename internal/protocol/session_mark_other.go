//go:build !linux

package protocol

// sweepMarked finds nothing where another process's environment cannot be
// read (macOS and Windows offer no file for it): a process a session left
// behind then outlives it there.
func sweepMarked(mark string) int {
	return 0
}
