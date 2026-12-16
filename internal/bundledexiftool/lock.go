package bundledexiftool

import (
	"errors"
	"os"
	"path/filepath"
	"time"
)

// lockFile is the file whose OS lock guards root. It is never deleted: two
// processes must lock the same file. The OS drops the lock of a process
// that dies, so there is no stale state to expire.
const lockFile = ".lock"

// ErrLocked reports that another process is changing the exiftool folder.
var ErrLocked = errors.New("bundledexiftool: ExifTool folder is locked by another process")

// Test seam: how long Lock waits for the holder to finish.
var lockWait = 30 * time.Second

// Lock takes root's lock, waiting a bounded time for another holder, and
// returns the function releasing it. root must be an existing plain
// directory.
func Lock(root string) (unlock func(), err error) {
	deadline := time.Now().Add(lockWait)
	for {
		unlock, err = tryLock(root)
		if !errors.Is(err, ErrLocked) || time.Now().After(deadline) {
			return unlock, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// tryLock is Lock without the wait.
func tryLock(root string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(root, lockFile), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := lockHandle(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	// Closing the file releases the lock.
	return func() { _ = f.Close() }, nil
}
