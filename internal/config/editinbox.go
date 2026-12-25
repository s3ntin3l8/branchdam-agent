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
// not contain a card mount folder, and may not sit on a volume under one
// that has a DCIM folder.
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
		if st, err := os.Stat(filepath.Join(volume, "DCIM")); err == nil && st.IsDir() {
			return "must not be on a camera card"
		}
	}
	return ""
}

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
