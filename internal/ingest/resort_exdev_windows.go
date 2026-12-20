//go:build windows

package ingest

import (
	"errors"
	"syscall"
)

// errorNotSameDevice is Windows' ERROR_NOT_SAME_DEVICE.
const errorNotSameDevice syscall.Errno = 17

// isCrossDevice reports whether err is "source and target are on different
// volumes".
func isCrossDevice(err error) bool {
	return errors.Is(err, errorNotSameDevice) || errors.Is(err, syscall.EXDEV)
}
