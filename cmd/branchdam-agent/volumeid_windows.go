//go:build windows

package main

import (
	"context"

	"golang.org/x/sys/windows"
)

// windowsVolumeInfo returns the label and serial number of the volume at
// root, or empty strings if it cannot be read before ctx ends. The call
// cannot be interrupted, so a stalled reader is left behind in its goroutine.
func windowsVolumeInfo(ctx context.Context, root string) (label, id string) {
	type info struct{ label, id string }
	done := make(chan info, 1)
	go func() {
		rootPtr, err := windows.UTF16PtrFromString(root)
		if err != nil {
			done <- info{}
			return
		}
		var name [windows.MAX_PATH + 1]uint16
		var serial uint32
		if err := windows.GetVolumeInformation(rootPtr, &name[0], uint32(len(name)), &serial, nil, nil, nil, 0); err != nil {
			done <- info{}
			return
		}
		done <- info{windows.UTF16ToString(name[:]), formatVolumeSerial(serial)}
	}()
	select {
	case r := <-done:
		return r.label, r.id
	case <-ctx.Done():
		return "", ""
	}
}
