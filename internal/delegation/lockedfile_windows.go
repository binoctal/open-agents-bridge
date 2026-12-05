//go:build windows

package delegation

import "sync"

var pathLocks sync.Map // path -> *sync.Mutex

// lockPath guards path within this process only: flock is not available on
// Windows, so the cross-process guarantee of updateLockedFile degrades to a
// process-wide one there. The temp-file rename still keeps every reader from
// seeing half a file.
func lockPath(path string) (unlock func(), err error) {
	held, _ := pathLocks.LoadOrStore(path, &sync.Mutex{})
	mu := held.(*sync.Mutex)
	mu.Lock()
	return func() { mu.Unlock() }, nil
}
