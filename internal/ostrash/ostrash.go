// Package ostrash moves a file to the operating system's trash (Windows
// Recycle Bin, macOS Trash, freedesktop Trash on Linux) so a removal can be
// undone by the user.
package ostrash

import "errors"

// ErrUnavailable means the OS trash cannot take the file here (no trash
// directory, the file is on another filesystem, no desktop support). The
// file is untouched; the caller decides whether to delete it instead.
var ErrUnavailable = errors.New("ostrash: OS trash unavailable")

// Move sends the file at path to the OS trash.
func Move(path string) error { return move(path) }

// Available reports whether Move can be expected to put the file at path in
// the trash. When it is false, the only way to remove the file is for good.
func Available(path string) bool { return available(path) }
