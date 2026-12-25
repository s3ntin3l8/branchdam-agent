package ingest

// VolumeID tells two cards mounted at the same path apart. A field the
// platform cannot read is "" and never counts as a difference.
type VolumeID struct {
	// Device is the mounted device's number (Linux and macOS).
	Device string
	// Serial is the file system's serial number or UUID.
	Serial string
}

// replacedBy reports whether cur names another volume than id.
func (id VolumeID) replacedBy(cur VolumeID) bool {
	differs := func(a, b string) bool { return a != "" && b != "" && a != b }
	return differs(id.Device, cur.Device) || differs(id.Serial, cur.Serial)
}

// updatedWith returns cur, keeping id's value for every field cur could not
// read: a failed read, or a bare mount folder between two cards, must not
// forget which volume was last there.
func (id VolumeID) updatedWith(cur VolumeID) VolumeID {
	if cur.Device == "" {
		cur.Device = id.Device
	}
	if cur.Serial == "" {
		cur.Serial = id.Serial
	}
	return cur
}
