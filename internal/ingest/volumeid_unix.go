//go:build linux || darwin

package ingest

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// ReadVolumeID identifies the volume mounted at path. It is zero for a path
// that is not itself a mount point: an ordinary folder has no volume of its
// own.
func ReadVolumeID(path string) VolumeID {
	dev, ok := deviceOf(os.Lstat, path)
	parent, parentOK := deviceOf(os.Stat, filepath.Dir(filepath.Clean(path)))
	if !ok || !parentOK || dev == parent {
		return VolumeID{}
	}
	return VolumeID{Device: strconv.FormatUint(dev, 10), Serial: volumeSerial(path, dev)}
}

func deviceOf(stat func(string) (os.FileInfo, error), path string) (uint64, bool) {
	info, err := stat(path)
	if err != nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true //nolint:unconvert // Dev is int32 on darwin
}
