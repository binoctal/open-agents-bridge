package delegation

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// Every gate hook runs as its own process, so the read-modify-write of the
// files more than one of them touches (the gate's counts, the self-decisions)
// must be guarded across processes, and a reader must never see half a file.
// updateLockedFile does both: an exclusive lock on a lock file next to the
// target (flock on Unix; see lockedfile_unix.go and lockedfile_windows.go),
// then the update over the file's current bytes, then the result put in place
// whole — written to a temp file beside the target and renamed over it.

// updateLockedFile runs update under an exclusive lock on <path>.lock, with
// the file's current bytes (nil when there is no file yet), and puts what it
// returns in place of path whole. The lock file stays: an unlinked lock file
// would let two processes each hold a lock of their own.
func updateLockedFile(path string, update func(current []byte) ([]byte, error)) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	unlock, err := lockPath(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	current, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	next, err := update(current)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, next)
}

// writeFileAtomic puts data in place of path whole: it is written to a temp
// file beside the target, flushed, and renamed over it, so a reader sees
// either the old file or the new one, and a crash leaves one of the two.
// A file that is already there keeps its permissions; a new one is 0600.
func writeFileAtomic(path string, data []byte) error {
	perm := fs.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		perm = info.Mode().Perm()
	}
	tmp := path + ".tmp-" + NewID()
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Sync()
	}
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(tmp)
		return werr
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
