package xmpsync

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// errRootUnavailable reports a root whose missing sidecars prove nothing: it
// is gone, not a folder, or empty (an unmounted volume leaves its mount-point
// directory behind).
var errRootUnavailable = errors.New("xmpsync: local edit folder is not available")

type sidecar struct {
	path  string
	rel   string // slash-separated, relative to the root
	size  int64
	mtime int64  // unix nanoseconds
	media string // the file it describes, or "" when that cannot be told
}

// mediaRank orders the files a "stem.xmp" sidecar may belong to: a RAW before
// a still before a video before a camera's low-res proxy (.lrf). The sets
// cover internal/ingest's imageExts and videoExts. Anything else (.srt,
// .aae, ...) never does.
var mediaRank = func() map[string]int {
	m := map[string]int{}
	for rank, exts := range []string{
		"3fr arw cr2 cr3 dng iiq nef nrw orf pef raf raw rw2 srw",
		"avif bmp gif heic heif jpeg jpg png tif tiff webp",
		"3gp ari avi braw crm flv insv m2ts m4v mkv mov mp4 mpeg mpg mts mxf r3d ts webm wmv",
		"lrf",
	} {
		for _, e := range strings.Fields(exts) {
			m["."+e] = rank + 1
		}
	}
	return m
}()

// scan lists the sidecars under root. complete is false when part of the tree
// could not be read. Hidden entries and links are ignored.
func scan(root string) (found []sidecar, complete bool, err error) {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil, false, errRootUnavailable
	}
	complete = true
	visible := false
	// files maps a directory to the names of its regular files.
	files := map[string][]string{}
	// The trailing separator makes WalkDir follow a root that is a link.
	// Paths below it stay under the configured root, as queue.db has them.
	walkRoot := root
	if !strings.HasSuffix(walkRoot, string(filepath.Separator)) {
		walkRoot += string(filepath.Separator)
	}
	err = filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, err error) error {
		if path == walkRoot {
			return err
		}
		if err != nil {
			complete = false
			return nil
		}
		if skipName(d.Name()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		visible = true
		if d.Type().IsRegular() {
			dir := filepath.Dir(path)
			files[dir] = append(files[dir], d.Name())
		}
		return nil
	})
	if err != nil {
		return nil, false, errRootUnavailable
	}
	if !visible {
		return nil, false, errRootUnavailable
	}
	for dir, names := range files {
		for _, name := range names {
			if !strings.EqualFold(filepath.Ext(name), ".xmp") {
				continue
			}
			path := filepath.Join(dir, name)
			st, err := os.Lstat(path)
			if err != nil {
				complete = false
				continue
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return nil, false, err
			}
			found = append(found, sidecar{
				path:  path,
				rel:   filepath.ToSlash(rel),
				size:  st.Size(),
				mtime: st.ModTime().UnixNano(),
				media: mediaFor(dir, name, names),
			})
		}
	}
	return found, complete, nil
}

// skipName reports hidden entries and the Windows system folders a drive
// root holds, which cannot be listed.
func skipName(name string) bool {
	return strings.HasPrefix(name, ".") ||
		strings.EqualFold(name, "$RECYCLE.BIN") || strings.EqualFold(name, "System Volume Information")
}

// mediaFor finds the file a sidecar describes: "IMG.ARW.xmp" names it, even
// when it is gone (pruned copies keep their sidecar); "IMG.xmp" takes the one
// best-ranked sibling with that stem.
func mediaFor(dir, name string, siblings []string) string {
	base := strings.TrimSuffix(name, filepath.Ext(name))
	if mediaRank[strings.ToLower(filepath.Ext(base))] != 0 {
		return filepath.Join(dir, base)
	}
	best, bestRank, ties := "", 0, 0
	for _, s := range siblings {
		ext := filepath.Ext(s)
		rank := mediaRank[strings.ToLower(ext)]
		if rank == 0 || !strings.EqualFold(strings.TrimSuffix(s, ext), base) {
			continue
		}
		switch {
		case bestRank == 0 || rank < bestRank:
			best, bestRank, ties = s, rank, 1
		case rank == bestRank:
			ties++
		}
	}
	if ties != 1 {
		return ""
	}
	return filepath.Join(dir, best)
}
