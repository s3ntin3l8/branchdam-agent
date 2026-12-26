//go:build !windows

package ostrash

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAvailable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	file := filepath.Join(dir, "a.jpg")
	if err := os.WriteFile(file, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !Available(file) {
		t.Error("a file on the trash's filesystem: want true")
	}
	if Available(filepath.Join(dir, "missing")) {
		t.Error("a missing file: want false")
	}
}
