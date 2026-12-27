package cloudfile

import (
	"io/fs"
	"syscall"
)

// OnlineOnly reports whether info, from a stat on this machine, describes a
// file whose content is not stored locally.
func OnlineOnly(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && datalessFlags(st.Flags)
}
