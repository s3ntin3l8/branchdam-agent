//go:build darwin || linux

package eject

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// IsMountPoint reports whether path is itself a mount point: its device
// differs from its parent directory's, or it is "/". A symlink is never a
// mount point (path is Lstat'ed), so a link under a cardRoots parent to a
// folder on another disk does not count as one.
func IsMountPoint(path string) (bool, error) {
	if path == "" {
		return false, fmt.Errorf("mount path is empty")
	}
	clean := filepath.Clean(path)
	if clean == string(filepath.Separator) {
		return true, nil
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return false, err
	}
	// Stat, not Lstat: a symlinked parent must be compared by the device of
	// the directory it points at, or every child of it would differ.
	parentInfo, err := os.Stat(filepath.Dir(clean))
	if err != nil {
		return false, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	parentSt, parentOK := parentInfo.Sys().(*syscall.Stat_t)
	if !ok || !parentOK {
		return false, fmt.Errorf("no device information for %q", clean)
	}
	return info.IsDir() && st.Dev != parentSt.Dev, nil
}
