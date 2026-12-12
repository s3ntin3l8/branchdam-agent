//go:build windows

package eject

import (
	"os"
	"testing"
)

func TestIsMountPointWindows(t *testing.T) {
	root := os.Getenv("SystemDrive") + `\`
	if ok, err := IsMountPoint(root); err != nil || !ok {
		t.Errorf("IsMountPoint(%s) = %v, %v; want true, nil", root, ok, err)
	}
	dir := t.TempDir()
	if ok, err := IsMountPoint(dir); err != nil || ok {
		t.Errorf("IsMountPoint(%s) = %v, %v; want false, nil", dir, ok, err)
	}
}
