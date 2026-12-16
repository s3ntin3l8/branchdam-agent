// Package bundledexiftool manages the versioned ExifTool folders of a
// Windows install: <install dir>\exiftool\<ver>\, plus the CURRENT file
// naming the version in use and CURRENT.previous naming the one a rollback
// restores. The installer and self-update write this layout; the agent
// reads it. Every function takes the exiftool folder itself ("root").
// Whoever changes CURRENT or deletes folders holds the folder's lock, so a
// starting tray and an updating CLI cannot interleave.
package bundledexiftool

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// Dir is the exiftool folder's name inside the install directory.
	Dir = "exiftool"
	// CurrentFile names the version in use, PreviousFile the one before it.
	CurrentFile  = "CURRENT"
	PreviousFile = "CURRENT.previous"
	// PartialSuffix marks a folder that is not (or no longer) a complete
	// version; Cleanup deletes it.
	PartialSuffix = ".partial"
)

var versionRE = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)

// ErrInvalidVersion reports a version that is not <digits>.<digits>, the
// only form accepted so that it can never name a path outside root.
var ErrInvalidVersion = errors.New("bundledexiftool: invalid ExifTool version")

// ValidVersion reports whether v is usable as a version folder name.
func ValidVersion(v string) bool { return versionRE.MatchString(v) }

// ReadVersion reads CurrentFile or PreviousFile under root. A missing file
// satisfies errors.Is(err, os.ErrNotExist).
func ReadVersion(root, name string) (string, error) {
	f, err := os.Open(filepath.Join(root, name))
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(data))
	if !ValidVersion(v) {
		return "", fmt.Errorf("%w in %s: %q", ErrInvalidVersion, name, v)
	}
	return v, nil
}

// WriteVersion atomically replaces CurrentFile or PreviousFile under root
// (write <name>.tmp, then rename over it).
func WriteVersion(root, name, v string) error {
	if !ValidVersion(v) {
		return fmt.Errorf("%w: %q", ErrInvalidVersion, v)
	}
	path := filepath.Join(root, name)
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(v + "\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// RestorePrevious puts PreviousFile back as CurrentFile when it exists and
// names a version folder that still exists, and reports whether it did. A
// root that is a link is left alone.
func RestorePrevious(root string) (bool, error) {
	// No folder at all is nothing to restore. That includes a plain file of
	// that name, such as an exiftool binary next to the agent on Linux.
	if info, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
		return false, nil
	}
	unlock, err := Lock(root)
	if err != nil {
		return false, err
	}
	defer unlock()
	v, err := ReadVersion(root, PreviousFile)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	info, err := os.Stat(filepath.Join(root, v))
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := WriteVersion(root, CurrentFile, v); err != nil {
		return false, err
	}
	// Consumed; a leftover only names the version now current.
	_ = os.Remove(filepath.Join(root, PreviousFile))
	return true, nil
}

// Cleanup deletes the version folders under root that neither CurrentFile
// nor PreviousFile names, and leftover partial folders. Without a readable,
// valid CurrentFile only partial folders are deleted. Anything else under
// root (including a flat layout's exiftool_files) is left alone, and so is
// root itself when it is a link. While another process holds the lock
// nothing is deleted and ErrLocked is returned. That and other failures (a
// file still open) are returned for logging; the next call tries again.
func Cleanup(root string) error {
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}
	// Held across reading the CURRENT files and every deletion.
	unlock, err := tryLock(root)
	if err != nil {
		return err
	}
	defer unlock()
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	current, currentErr := ReadVersion(root, CurrentFile)
	previous, previousErr := ReadVersion(root, PreviousFile)
	// A file that exists but cannot be read may name a folder: keep all
	// version folders rather than guess.
	keepVersions := currentErr != nil ||
		(previousErr != nil && !errors.Is(previousErr, os.ErrNotExist) && !errors.Is(previousErr, ErrInvalidVersion))

	var errs []error
	for _, e := range entries {
		// A symlink or junction is not reported as a directory.
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		switch {
		case isPartial(name):
		case ValidVersion(name) && !keepVersions && name != current && name != previous:
		default:
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, name)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// isPartial matches <ver>.partial and <ver>.old.partial.
func isPartial(name string) bool {
	v, ok := strings.CutSuffix(name, PartialSuffix)
	return ok && ValidVersion(strings.TrimSuffix(v, ".old"))
}
