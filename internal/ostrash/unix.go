//go:build !windows

package ostrash

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// trashDir is the user's trash directory: ~/.Trash on
// macOS, $XDG_DATA_HOME/Trash (default ~/.local/share/Trash) elsewhere.
func trashDir() (string, error) {
	home, err := os.UserHomeDir()
	if runtime.GOOS == "darwin" {
		if err != nil {
			return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		return filepath.Join(home, ".Trash"), nil
	}
	if x := os.Getenv("XDG_DATA_HOME"); x != "" && filepath.IsAbs(x) {
		return filepath.Join(x, "Trash"), nil
	}
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return filepath.Join(home, ".local", "share", "Trash"), nil
}

// move renames path into the home trash. It is a rename, so a file on
// another filesystem than the trash reports ErrUnavailable and is left
// alone (the freedesktop spec's per-volume trash dirs are not implemented).
func move(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	dir, err := trashDir()
	if err != nil {
		return err
	}
	filesDir := dir
	if runtime.GOOS != "darwin" {
		filesDir = filepath.Join(dir, "files")
		if err := os.MkdirAll(filepath.Join(dir, "info"), 0o700); err != nil {
			return fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
	}
	if err := os.MkdirAll(filesDir, 0o700); err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	base := filepath.Base(abs)
	for i := 0; i < 100; i++ {
		name := base
		if i > 0 {
			ext := filepath.Ext(base)
			name = fmt.Sprintf("%s %d%s", strings.TrimSuffix(base, ext), i+1, ext)
		}
		dst := filepath.Join(filesDir, name)
		if _, err := os.Lstat(dst); err == nil {
			continue
		}
		var infoPath string
		if runtime.GOOS != "darwin" {
			infoPath = filepath.Join(dir, "info", name+".trashinfo")
			info := "[Trash Info]\nPath=" + (&url.URL{Path: abs}).EscapedPath() +
				"\nDeletionDate=" + time.Now().Format("2006-01-02T15:04:05") + "\n"
			f, err := os.OpenFile(infoPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				if errors.Is(err, os.ErrExist) {
					continue
				}
				return fmt.Errorf("%w: %v", ErrUnavailable, err)
			}
			_, werr := f.WriteString(info)
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			if werr != nil {
				_ = os.Remove(infoPath)
				return fmt.Errorf("%w: %v", ErrUnavailable, werr)
			}
		}
		if err := os.Rename(abs, dst); err != nil {
			if infoPath != "" {
				_ = os.Remove(infoPath)
			}
			return fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		return nil
	}
	return fmt.Errorf("%w: no free name in the trash for %s", ErrUnavailable, base)
}
