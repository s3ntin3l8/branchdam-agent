package main

import (
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// A Windows drive letter names a slot, not a volume: the next card or stick
// can mount there. "Always auto-import" therefore stores the volume's serial
// number for a drive root, as "volume:1A2B-3C4D (LABEL)". Only the serial
// is matched; the label is there for the person reading the list.

const volumeIDPrefix = "volume:"

var driveRootPattern = regexp.MustCompile(`^[A-Za-z]:[\\/]*$`)

// isDriveRoot reports whether path is a bare Windows drive root such as E:\.
func isDriveRoot(path string) bool { return driveRootPattern.MatchString(path) }

// formatVolumeSerial renders a serial the way Windows' `vol` command does.
// Zero means the volume reported none.
func formatVolumeSerial(serial uint32) string {
	if serial == 0 {
		return ""
	}
	return fmt.Sprintf("%04X-%04X", serial>>16, serial&0xFFFF)
}

// volumeIDEntry is the autoImportPaths entry for the volume with serial id.
// "$" is dropped from the label so it is never read as a ${VAR} placeholder.
func volumeIDEntry(id, label string) string {
	entry := volumeIDPrefix + id
	if label = strings.TrimSpace(strings.ReplaceAll(label, "$", "")); label != "" && !isDriveRoot(label) && label != `\` {
		entry += " (" + label + ")"
	}
	return entry
}

// matchesAutoImportPath reports whether an entry names the volume by where
// it is mounted.
func matchesAutoImportPath(entries []string, volumePath, volumeName string) bool {
	cleanPath := filepath.Clean(volumePath)
	baseName := filepath.Base(volumePath)
	return slices.ContainsFunc(entries, func(p string) bool {
		return p == volumePath || filepath.Clean(p) == cleanPath || p == volumeName || p == baseName
	})
}

// sameLabel follows internal/tray's caseInsensitivePaths rule.
func sameLabel(a, b string) bool {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// matchesAutoImportVolume reports whether an entry names the volume itself:
// by its serial (id) or by the label looked up for it. Either may be empty.
// Labels compare without case on Windows and macOS, as their filesystems do.
func matchesAutoImportVolume(entries []string, label, id string) bool {
	return slices.ContainsFunc(entries, func(p string) bool {
		if rest, ok := strings.CutPrefix(p, volumeIDPrefix); ok {
			serial, _, _ := strings.Cut(rest, " ")
			return id != "" && strings.EqualFold(serial, id)
		}
		return label != "" && sameLabel(p, label) && !filepath.IsAbs(p)
	})
}
