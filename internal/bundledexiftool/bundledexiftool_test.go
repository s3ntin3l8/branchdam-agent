package bundledexiftool

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func mkdir(t *testing.T, root string, names ...string) {
	t.Helper()
	for _, n := range names {
		if err := os.MkdirAll(filepath.Join(root, n), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func write(t *testing.T, root, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertExists(t *testing.T, path string, want bool) {
	t.Helper()
	_, err := os.Lstat(path)
	if got := err == nil; got != want {
		t.Errorf("%s exists = %v, want %v", path, got, want)
	}
}

func TestReadVersion(t *testing.T) {
	root := t.TempDir()
	write(t, root, CurrentFile, "13.68\r\n")
	if v, err := ReadVersion(root, CurrentFile); err != nil || v != "13.68" {
		t.Fatalf("got %q, %v", v, err)
	}
	for _, bad := range []string{"", `..\x`, `1.0\..\..`, `13.68\exiftool.exe`, "13.68/x", "13.68\n..", "13", "..", "13.68.1"} {
		write(t, root, CurrentFile, bad)
		if v, err := ReadVersion(root, CurrentFile); err == nil {
			t.Errorf("accepted %q as %q", bad, v)
		}
	}
}

func TestCleanup(t *testing.T) {
	root := filepath.Join(t.TempDir(), Dir)
	mkdir(t, root, "13.10", "13.20", "13.30", "13.40.partial", "13.20.old.partial", "exiftool_files", "notes.partial")
	write(t, root, CurrentFile, "13.30")
	write(t, root, PreviousFile, "13.20")
	write(t, root, "exiftool.exe", "flat")
	outside := filepath.Join(t.TempDir(), "outside")
	mkdir(t, outside, "keep")
	linked := os.Symlink(outside, filepath.Join(root, "12.00")) == nil

	if err := Cleanup(root); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{
		"13.10": false, "13.40.partial": false, "13.20.old.partial": false,
		"13.20": true, "13.30": true, "exiftool_files": true, "notes.partial": true, "exiftool.exe": true,
	} {
		assertExists(t, filepath.Join(root, name), want)
	}
	if linked {
		assertExists(t, filepath.Join(outside, "keep"), true)
	}
}

func TestCleanupWithoutValidCurrentKeepsEveryVersion(t *testing.T) {
	for _, current := range []string{"", `..\x`} {
		root := t.TempDir()
		mkdir(t, root, "13.10", "13.20.partial")
		if current != "" {
			write(t, root, CurrentFile, current)
		}
		if err := Cleanup(root); err != nil {
			t.Fatal(err)
		}
		assertExists(t, filepath.Join(root, "13.10"), true)
		assertExists(t, filepath.Join(root, "13.20.partial"), false)
	}
}

func TestCleanupMissingRoot(t *testing.T) {
	if err := Cleanup(filepath.Join(t.TempDir(), "nope")); err != nil {
		t.Fatal(err)
	}
}

func TestRestorePreviousRootIsAFile(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, Dir, "a binary")
	if ok, err := RestorePrevious(filepath.Join(dir, Dir)); ok || err != nil {
		t.Fatalf("got %v, %v, want nothing to restore", ok, err)
	}
}

func TestRestorePrevious(t *testing.T) {
	root := t.TempDir()
	mkdir(t, root, "13.10", "13.20")
	write(t, root, CurrentFile, "13.20")

	if ok, err := RestorePrevious(root); ok || err != nil {
		t.Fatalf("no previous: %v, %v", ok, err)
	}
	write(t, root, PreviousFile, "12.00") // folder gone
	if ok, err := RestorePrevious(root); ok || err != nil {
		t.Fatalf("missing folder: %v, %v", ok, err)
	}
	write(t, root, PreviousFile, "13.10")
	if ok, err := RestorePrevious(root); !ok || err != nil {
		t.Fatalf("restore: %v, %v", ok, err)
	}
	if v, _ := ReadVersion(root, CurrentFile); v != "13.10" {
		t.Errorf("CURRENT = %q, want 13.10", v)
	}
	assertExists(t, filepath.Join(root, PreviousFile), false)
}

func TestCleanupDeletesNothingWhileLocked(t *testing.T) {
	root := filepath.Join(t.TempDir(), Dir)
	mkdir(t, root, "13.10", "13.20", "13.40.partial")
	write(t, root, CurrentFile, "13.20")

	unlock, err := Lock(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := Cleanup(root); !errors.Is(err, ErrLocked) {
		t.Errorf("Cleanup = %v, want ErrLocked", err)
	}
	assertExists(t, filepath.Join(root, "13.10"), true)
	assertExists(t, filepath.Join(root, "13.40.partial"), true)

	unlock()
	if err := Cleanup(root); err != nil {
		t.Fatal(err)
	}
	assertExists(t, filepath.Join(root, "13.10"), false)
	assertExists(t, filepath.Join(root, "13.40.partial"), false)
}

func TestRestorePreviousWaitsForTheLock(t *testing.T) {
	old := lockWait
	lockWait = 0
	t.Cleanup(func() { lockWait = old })

	root := filepath.Join(t.TempDir(), Dir)
	mkdir(t, root, "13.10", "13.20")
	write(t, root, CurrentFile, "13.20")
	write(t, root, PreviousFile, "13.10")

	unlock, err := Lock(root)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if ok, err := RestorePrevious(root); ok || !errors.Is(err, ErrLocked) {
		t.Errorf("RestorePrevious = %v, %v, want false, ErrLocked", ok, err)
	}
	if v, err := ReadVersion(root, CurrentFile); v != "13.20" {
		t.Errorf("CURRENT = %q (%v), want 13.20", v, err)
	}
}

func TestRestorePreviousIgnoresLinkedRoot(t *testing.T) {
	outside := t.TempDir()
	mkdir(t, outside, "13.10")
	write(t, outside, CurrentFile, "13.20")
	write(t, outside, PreviousFile, "13.10")
	root := filepath.Join(t.TempDir(), Dir)
	if err := os.Symlink(outside, root); err != nil {
		t.Skipf("symlink: %v", err)
	}

	if ok, err := RestorePrevious(root); ok || err != nil {
		t.Errorf("RestorePrevious = %v, %v, want false, nil", ok, err)
	}
	if v, err := ReadVersion(outside, CurrentFile); v != "13.20" {
		t.Errorf("CURRENT = %q (%v), want 13.20", v, err)
	}
}
