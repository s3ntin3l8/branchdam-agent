package editinbox

import (
	"io/fs"
	"syscall"
)

// hiddenAttr reports the Windows "hidden" file attribute.
func hiddenAttr(d fs.DirEntry) bool {
	info, err := d.Info()
	if err != nil {
		return false
	}
	sys, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && sys.FileAttributes&syscall.FILE_ATTRIBUTE_HIDDEN != 0
}
