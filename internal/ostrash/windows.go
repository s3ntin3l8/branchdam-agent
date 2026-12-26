//go:build windows

package ostrash

import (
	"fmt"
	"path/filepath"
	"syscall"
	"unsafe"
)

const (
	foDelete         = 0x0003
	fofSilent        = 0x0004
	fofNoConfirm     = 0x0010
	fofAllowUndo     = 0x0040
	fofNoErrorUI     = 0x0400
	fofNoConfirmMkdr = 0x0200
)

// shFileOpStruct is SHFILEOPSTRUCTW.
type shFileOpStruct struct {
	hwnd                  uintptr
	wFunc                 uint32
	pFrom                 *uint16
	pTo                   *uint16
	fFlags                uint16
	fAnyOperationsAborted int32
	hNameMappings         uintptr
	lpszProgressTitle     *uint16
}

var procSHFileOperation = syscall.NewLazyDLL("shell32.dll").NewProc("SHFileOperationW")

// move sends path to the Recycle Bin with SHFileOperationW (FOF_ALLOWUNDO).
func move(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	from, err := syscall.UTF16FromString(abs)
	if err != nil {
		return err
	}
	from = append(from, 0) // pFrom is a double-NUL-terminated list
	op := shFileOpStruct{
		wFunc:  foDelete,
		pFrom:  &from[0],
		fFlags: fofAllowUndo | fofNoConfirm | fofSilent | fofNoErrorUI | fofNoConfirmMkdr,
	}
	r, _, _ := procSHFileOperation.Call(uintptr(unsafe.Pointer(&op)))
	if r != 0 || op.fAnyOperationsAborted != 0 {
		return fmt.Errorf("%w: SHFileOperation returned %#x", ErrUnavailable, r)
	}
	return nil
}

var procGetDriveType = syscall.NewLazyDLL("kernel32.dll").NewProc("GetDriveTypeW")

// driveFixed is DRIVE_FIXED. Network shares and removable drives have no
// Recycle Bin, and SHFileOperation then deletes for good without asking.
const driveFixed = 3

func available(path string) bool {
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	root, err := syscall.UTF16PtrFromString(filepath.VolumeName(abs) + `\`)
	if err != nil {
		return false
	}
	t, _, _ := procGetDriveType.Call(uintptr(unsafe.Pointer(root)))
	return t == driveFixed
}
