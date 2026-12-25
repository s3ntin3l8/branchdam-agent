//go:build !windows

package editinbox

import "io/fs"

// hiddenAttr is Windows-only; elsewhere a hidden file is a dot file.
func hiddenAttr(fs.DirEntry) bool { return false }
