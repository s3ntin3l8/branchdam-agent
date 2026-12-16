//go:build !windows

package bundledexiftool

import (
	"errors"
	"os"
	"syscall"
)

// lockHandle takes an exclusive flock on f without blocking.
func lockHandle(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrLocked
	}
	return err
}
