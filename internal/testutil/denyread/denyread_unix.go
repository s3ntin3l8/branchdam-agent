//go:build !windows

package denyread

import (
	"os"
	"testing"
)

// File removes every mode bit from path, skipping the test where that does not
// stop a read (root).
func File(t testing.TB, path string) {
	t.Helper()
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(path); err == nil {
		_ = f.Close()
		t.Skip("cannot make a file unreadable here")
	}
}
