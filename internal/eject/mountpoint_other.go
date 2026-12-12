//go:build !darwin && !linux && !windows

package eject

// IsMountPoint returns ErrUnsupported on platforms other than darwin, linux, or windows.
func IsMountPoint(path string) (bool, error) {
	return false, ErrUnsupported
}
