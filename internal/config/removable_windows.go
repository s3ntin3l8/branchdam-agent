//go:build windows

package config

import "golang.org/x/sys/windows"

// removableDrive reports whether root (`E:\`) is a removable drive. It
// duplicates ingest.IsRemovableDriveRoot's test: config imports no engine
// package.
func removableDrive(root string) bool {
	p, err := windows.UTF16PtrFromString(root)
	return err == nil && windows.GetDriveType(p) == windows.DRIVE_REMOVABLE
}
