//go:build linux

package ostrash

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMoveFreedesktopTrash(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	dir := t.TempDir() // same filesystem family as data (both under TMPDIR)
	for i := 0; i < 2; i++ {
		p := filepath.Join(dir, "a b.jpg")
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := Move(p); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("file still present: %v", err)
		}
	}
	for _, n := range []string{"a b.jpg", "a b 2.jpg"} {
		if _, err := os.Stat(filepath.Join(data, "Trash", "files", n)); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(filepath.Join(data, "Trash", "info", "a b.jpg.trashinfo"))
	if err != nil || !strings.Contains(string(b), "Path=") || !strings.Contains(string(b), "a%20b.jpg") {
		t.Fatalf("trashinfo = %q, %v", b, err)
	}
}
