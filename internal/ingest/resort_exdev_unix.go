//go:build !windows

package ingest

import (
	"errors"
	"syscall"
)

// isCrossDevice reports whether err is "source and target are on different
// volumes" (EXDEV).
func isCrossDevice(err error) bool { return errors.Is(err, syscall.EXDEV) }
