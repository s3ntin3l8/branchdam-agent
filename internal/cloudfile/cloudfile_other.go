//go:build !darwin && !windows

package cloudfile

import "io/fs"

// OnlineOnly is always false: online-only files are detected on macOS and
// Windows only.
func OnlineOnly(fs.FileInfo) bool { return false }
