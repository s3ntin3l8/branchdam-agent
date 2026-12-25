//go:build darwin

package ostrash

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// HOME points at a temp folder, so the user's real ~/.Trash is never touched.
func TestMoveMacTrash(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	for _, content := range []string{"first", "second"} {
		p := filepath.Join(dir, "a b.jpg")
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := Move(p); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("file still present: %v", err)
		}
	}
	// The second file of the same name must not overwrite the first.
	for name, want := range map[string]string{"a b.jpg": "first", "a b 2.jpg": "second"} {
		b, err := os.ReadFile(filepath.Join(home, ".Trash", name))
		if err != nil || string(b) != want {
			t.Fatalf("trashed %q = %q, %v; want %q", name, b, err, want)
		}
	}
}
