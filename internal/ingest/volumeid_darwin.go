package ingest

import (
	"encoding/hex"
	"runtime"
	"syscall"
	"unsafe"
)

// volumeSerial returns the volume UUID of the file system at path
// (getattrlist's ATTR_VOL_UUID), or "". The device number alone is not
// enough: macOS may give the next card the one just freed.
func volumeSerial(path string, _ uint64) string {
	const (
		attrBitMapCount = 5
		attrVolInfo     = 0x80000000
		attrVolUUID     = 0x00040000
	)
	p, err := syscall.BytePtrFromString(path)
	if err != nil {
		return ""
	}
	list := struct {
		bitmapCount, reserved                      uint16
		common, volume, directory, file, forkAttrs uint32
	}{bitmapCount: attrBitMapCount, volume: attrVolInfo | attrVolUUID}
	var buf struct {
		length uint32
		uuid   [16]byte
	}
	_, _, errno := syscall.Syscall6(syscall.SYS_GETATTRLIST,
		uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&list)),
		uintptr(unsafe.Pointer(&buf)), unsafe.Sizeof(buf), 0, 0)
	runtime.KeepAlive(p)
	if errno != 0 || uintptr(buf.length) < unsafe.Sizeof(buf) || buf.uuid == ([16]byte{}) {
		return ""
	}
	return hex.EncodeToString(buf.uuid[:])
}
