package ingest

import (
	"os"
	"path/filepath"
	"syscall"
)

// volumeSerial returns the file system UUID udev lists for the block device
// dev (a FAT or exFAT card's serial number), or "". The device number alone
// is not enough: a card reader slot keeps it across a swap.
func volumeSerial(_ string, dev uint64) string {
	return serialIn("/dev/disk/by-uuid", dev)
}

// serialIn returns the name of the entry in dir that resolves to the block
// device dev, or "".
func serialIn(dir string, dev uint64) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		info, err := os.Stat(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && uint64(st.Rdev) == dev { //nolint:unconvert // width differs by arch
			return e.Name()
		}
	}
	return ""
}
