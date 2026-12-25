package ingest

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestSerialInMatchesDeviceNumber uses /dev/null as a stand-in device: the
// match is on the number the entry resolves to.
func TestSerialInMatchesDeviceNumber(t *testing.T) {
	info, err := os.Stat("/dev/null")
	if err != nil {
		t.Fatal(err)
	}
	dev := uint64(info.Sys().(*syscall.Stat_t).Rdev) //nolint:unconvert // width differs by arch

	dir := t.TempDir()
	if err := os.Symlink("/dev/null", filepath.Join(dir, "1234-ABCD")); err != nil {
		t.Fatal(err)
	}
	if got := serialIn(dir, dev); got != "1234-ABCD" {
		t.Errorf("serialIn(matching device) = %q, want 1234-ABCD", got)
	}
	if got := serialIn(dir, dev+1); got != "" {
		t.Errorf("serialIn(other device) = %q, want empty", got)
	}
}
