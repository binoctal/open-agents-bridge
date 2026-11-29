//go:build linux

package protocol

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// descendantSweep bounds how long sweepMarked keeps looking: a process that
// was starting while the one before it ended can appear after the first pass.
const descendantSweep = 2 * time.Second

// markedPids lists the processes whose environment carries the entry mark
// ("NAME=value"). This process is left out, and so is every process whose
// environment cannot be read: another user's, or one that already exited.
func markedPids(mark string) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	self := os.Getpid()
	want := []byte(mark)
	var pids []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", e.Name(), "environ"))
		if err != nil {
			continue
		}
		for _, entry := range bytes.Split(data, []byte{0}) {
			if bytes.Equal(entry, want) {
				pids = append(pids, pid)
				break
			}
		}
	}
	return pids
}

// sweepMarked ends every process whose environment carries the entry mark
// and waits until none is left, for at most descendantSweep. It returns how
// many it signalled. A process counts as left once its environment can no
// longer be read, which is also true of one that exited and waits to be
// reaped.
func sweepMarked(mark string) int {
	var signalled int
	for deadline := time.Now().Add(descendantSweep); ; {
		found := false
		for _, pid := range markedPids(mark) {
			found = true
			if syscall.Kill(pid, syscall.SIGKILL) == nil {
				signalled++
			}
		}
		if !found || time.Now().After(deadline) {
			return signalled
		}
		time.Sleep(50 * time.Millisecond)
	}
}
