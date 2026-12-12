//go:build darwin || linux

package eject

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestIsMountPoint(t *testing.T) {
	dir := t.TempDir()
	if ok, err := IsMountPoint(dir); err != nil || ok {
		t.Errorf("IsMountPoint(temp dir) = %v, %v; want false, nil", ok, err)
	}
	if ok, err := IsMountPoint("/"); err != nil || !ok {
		t.Errorf("IsMountPoint(/) = %v, %v; want true, nil", ok, err)
	}
	if ok, err := IsMountPoint(filepath.Join(dir, "gone")); err == nil || ok {
		t.Errorf("IsMountPoint(missing) = %v, %v; want false and an error", ok, err)
	}
}

// TestIsMountPointAcrossDevices uses /dev, a mount of its own on linux and
// darwin, to exercise the device comparison: the mount itself counts, a
// symlink to it from another device does not.
func TestIsMountPointAcrossDevices(t *testing.T) {
	dir := t.TempDir()
	dev := func(p string) any {
		info, err := os.Stat(p)
		if err != nil {
			t.Skipf("stat %s: %v", p, err)
		}
		return info.Sys().(*syscall.Stat_t).Dev
	}
	if dev("/dev") == dev("/") || dev("/dev") == dev(dir) {
		t.Skip("/dev is not on a device of its own here")
	}
	if ok, err := IsMountPoint("/dev"); err != nil || !ok {
		t.Errorf("IsMountPoint(/dev) = %v, %v; want true, nil", ok, err)
	}
	link := filepath.Join(dir, "dev")
	if err := os.Symlink("/dev", link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if ok, err := IsMountPoint(link); err != nil || ok {
		t.Errorf("IsMountPoint(symlink to /dev) = %v, %v; want false, nil", ok, err)
	}
}
