package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// EditInboxProblem says why ingest.editInboxFolder cannot be used, or ""
// when it can (or is unset). The folder must be absolute and must not
// overlap the local edit root, the archive root or a camera card: it may
// not contain a card mount folder, may not sit on a volume under one that
// has a DCIM folder, and (on Windows) may not sit on a removable drive that
// has one. It reads the disk, so the answer changes as cards come and go.
func (c Config) EditInboxProblem() string {
	dir := c.Ingest.EditInboxFolder
	if dir == "" {
		return ""
	}
	if !filepath.IsAbs(dir) {
		return "must be an absolute path"
	}
	for _, o := range []struct{ name, path string }{
		{"ingest.localEditRoot", c.Ingest.LocalEditRoot},
		{"ingest.archiveRoot", c.Ingest.ArchiveRoot},
	} {
		if o.path != "" && (pathWithin(dir, o.path) || pathWithin(o.path, dir)) {
			return "must not overlap " + o.name
		}
	}
	for _, root := range c.Ingest.CardRoots {
		if root == "" {
			continue
		}
		if pathWithin(root, dir) {
			return "must not contain a card mount folder (ingest.cardRoots)"
		}
		if !pathWithin(dir, root) {
			continue
		}
		rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(dir))
		if err != nil {
			continue
		}
		volume := filepath.Join(root, strings.Split(rel, string(filepath.Separator))[0])
		if holdsDCIM(volume) {
			return "must not be on a camera card"
		}
	}
	// On Windows a card mounts as its own drive, under no cardRoots folder.
	for _, form := range resolvedForms(dir) {
		root := driveRoot(form)
		if isRemovableDrive(root) && holdsDCIM(root) {
			return "must not be on a camera card"
		}
	}
	return ""
}

// holdsDCIM reports whether volume has a DCIM folder, the mark of a camera
// card. A path containing ".." is not looked up and counts as a card: it
// comes from the settings, and the check fails closed.
func holdsDCIM(volume string) bool {
	dcim := filepath.Join(volume, "DCIM")
	if strings.Contains(dcim, "..") {
		return true
	}
	st, err := os.Stat(dcim)
	return err == nil && st.IsDir()
}

// driveRoot and isRemovableDrive are indirected so a test can script a
// removable drive on any OS.
var (
	driveRoot = func(p string) string {
		return filepath.VolumeName(p) + string(filepath.Separator)
	}
	isRemovableDrive = removableDrive
)

// pathWithin reports whether child is parent or lies beneath it, comparing
// symlink-resolved forms where they resolve.
func pathWithin(child, parent string) bool {
	for _, c := range resolvedForms(child) {
		for _, p := range resolvedForms(parent) {
			if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
				c, p = strings.ToLower(c), strings.ToLower(p)
			}
			rel, err := filepath.Rel(p, c)
			if err == nil && (rel == "." || filepath.IsLocal(rel)) {
				return true
			}
		}
	}
	return false
}

func resolvedForms(p string) []string {
	clean := filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(clean); err == nil && r != clean {
		return []string{clean, r}
	}
	return []string{clean}
}
