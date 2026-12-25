//go:build !linux && !darwin && !windows

package ingest

// ReadVolumeID is not implemented on this platform.
func ReadVolumeID(string) VolumeID { return VolumeID{} }
