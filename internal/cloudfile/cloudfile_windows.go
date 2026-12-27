package cloudfile

import (
	"io/fs"
	"syscall"
)

// OnlineOnly reports whether info, from a stat on this machine, describes a
// file whose content is not stored locally.
func OnlineOnly(info fs.FileInfo) bool {
	d, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && recallAttributes(d.FileAttributes)
}
