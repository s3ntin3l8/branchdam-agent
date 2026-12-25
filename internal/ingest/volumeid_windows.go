package ingest

import (
	"strconv"

	"golang.org/x/sys/windows"
)

// ReadVolumeID identifies the volume in the drive whose root is path, by its
// volume serial number. It is zero for anything but a drive root.
func ReadVolumeID(path string) VolumeID {
	root := driveRoot(path)
	if root == "" {
		return VolumeID{}
	}
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return VolumeID{}
	}
	var serial uint32
	if err := windows.GetVolumeInformation(p, nil, 0, &serial, nil, nil, nil, 0); err != nil || serial == 0 {
		return VolumeID{}
	}
	return VolumeID{Serial: strconv.FormatUint(uint64(serial), 16)}
}
