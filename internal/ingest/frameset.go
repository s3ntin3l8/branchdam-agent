package ingest

import (
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

// DJI cameras write each timelapse and panorama into its own NNN_NNNN folder
// and restart at frame 0001, so a frame keeps a folder naming its set. This
// mirrors branchDAM's internal/naming (FrameSet, RenderPath); the cases both
// must agree on are testdata/contract/frame_set_paths.json.

var frameSetFolderRe = regexp.MustCompile(`^[0-9]{3}_[0-9]{4}$`)

// frameSetLayouts is the one table of camera frame-set layouts.
var frameSetLayouts = []struct {
	kind string
	file *regexp.Regexp
}{
	{"timelapse", regexp.MustCompile(`(?i)^TIMELAPSE_[0-9]{4}\.[A-Za-z0-9]+$`)},
	{"panorama", regexp.MustCompile(`(?i)^PANO_[0-9]{4}\.[A-Za-z0-9]+$`)},
}

var frameStillExts = map[string]bool{
	"jpg": true, "jpeg": true, "dng": true,
}

// frameSetMediaType returns the frame-set media type for still frames
// (jpg/jpeg/dng, matching branchDAM's mediatype.Classify). Other extensions in
// a set folder fall through to extension-based classification.
func frameSetMediaType(sourceFolder, fileName string) (string, bool) {
	if !frameStillExts[extNoDot(fileName)] {
		return "", false
	}
	return frameSetKind(sourceFolder, fileName)
}

func frameSetKey(kind, folder string) string {
	return kind + "\x00" + folder
}

// frameSetKind reports whether fileName, found directly in the card folder
// sourceFolder (a name, never a path), is a timelapse or panorama frame.
func frameSetKind(sourceFolder, fileName string) (kind string, ok bool) {
	if !frameSetFolderRe.MatchString(sourceFolder) {
		return "", false
	}
	for _, l := range frameSetLayouts {
		if l.file.MatchString(fileName) {
			return l.kind, true
		}
	}
	return "", false
}

// templateHasMediaTypeFolder reports whether tpl's directory part contains
// {media_type} as a whole path segment.
func templateHasMediaTypeFolder(tpl string) bool {
	if tpl == "" {
		tpl = DefaultPathTemplate
	}
	slash := strings.LastIndex(tpl, "/")
	if slash < 0 {
		return false
	}
	for seg := range strings.SplitSeq(tpl[:slash], "/") {
		if seg == "{media_type}" {
			return true
		}
	}
	return false
}

// hasKindAncestor reports whether relDir's parent path has kind as a whole
// segment, matching an unprefixed set folder placed under {media_type}.
func hasKindAncestor(relDir, kind string) bool {
	parent := filepath.ToSlash(filepath.Dir(relDir))
	if parent == "." || parent == "" {
		return false
	}
	for seg := range strings.SplitSeq(parent, "/") {
		if seg == kind {
			return true
		}
	}
	return false
}

// frameSetFolder is the folder a frame goes into:
// "<camera model>_<source folder>" when tpl has {media_type} as a whole
// directory segment, "<kind>_<camera model>_<source folder>" otherwise,
// or ok=false for any other file.
func frameSetFolder(tpl string, vars TemplateVars) (string, bool) {
	kind, ok := frameSetKind(vars.SourceFolder, vars.OriginalName)
	if !ok {
		return "", false
	}
	cameraModel := vars.CameraModel
	if cameraModel == "" {
		cameraModel = "unknown_camera"
	}
	folder := sanitizeSegment(cameraModel) + "_" + vars.SourceFolder
	if !templateHasMediaTypeFolder(tpl) {
		folder = kind + "_" + folder
	}
	return folder, true
}

// sourceFolderName is the name of srcPath's immediate parent folder, what the
// upload sends as sourceFolder. It is "" at a volume root, and for a name with
// a control character, which would make the upload's header invalid.
func sourceFolderName(srcPath string) string {
	dir := filepath.Dir(srcPath)
	if base := filepath.Base(dir); base == "." || base == ".." {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return ""
		}
		dir = abs
	}
	name := filepath.Base(dir)
	if name == string(filepath.Separator) || strings.ContainsFunc(name, unicode.IsControl) {
		return ""
	}
	return name
}

// frameSets is one ingest pass's memory of where each set goes, keyed by
// kind and set folder name, so the date folders come from the set's first
// frame and a set never splits across a midnight or month boundary (nor
// collides across kinds when {media_type} omits the kind prefix).
type frameSets map[string]*frameSetDirs

// frameSetDirs are relative to the destination roots.
type frameSetDirs struct {
	// planned is the directory the first frame rendered to.
	planned string
	// dir is where later frames go: planned, unless the server put the set
	// somewhere else (upload mode).
	dir string
}

// pin sets vars.destinationDir to the set's directory when vars is a frame,
// choosing it from vars if this is the first one seen. It must see the
// unsuffixed name: a collision suffix no longer reads as a frame, and the
// pinned directory is what keeps the suffixed copy in its set. A file that
// already follows a master is left alone. Returns nil for any other file.
func (s frameSets) pin(tpl string, vars *TemplateVars) *frameSetDirs {
	folder, ok := frameSetFolder(tpl, *vars)
	if !ok || vars.destinationDir != "" {
		return nil
	}
	kind, _ := frameSetKind(vars.SourceFolder, vars.OriginalName)
	key := frameSetKey(kind, folder)
	set := s[key]
	if set == nil {
		dir := filepath.Dir(filepath.FromSlash(RenderPath(tpl, *vars)))
		set = &frameSetDirs{planned: dir, dir: dir}
		s[key] = set
	}
	vars.destinationDir = set.dir
	return set
}

// recall seeds the set of an already-copied frame (a resumed offline row) from
// where its copy is, relDir, without reading the card. A directory that is not
// a set folder of this frame's (a copy made before frames had one) is ignored.
func (s frameSets) recall(srcPath, relDir string) {
	sourceFolder := sourceFolderName(srcPath)
	name, _ := logicalCardName(srcPath)
	kind, ok := frameSetKind(sourceFolder, name)
	if !ok {
		return
	}
	folder := filepath.Base(relDir)
	for _, l := range frameSetLayouts {
		if l.kind != kind && strings.HasPrefix(folder, l.kind+"_") {
			return
		}
	}
	prefixed := strings.HasPrefix(folder, kind+"_")
	unprefixed := hasKindAncestor(relDir, kind) && len(folder) > len(sourceFolder)+1
	if (!prefixed && !unprefixed) || !strings.HasSuffix(folder, "_"+sourceFolder) {
		return
	}
	key := frameSetKey(kind, folder)
	if s[key] == nil {
		s[key] = &frameSetDirs{planned: relDir, dir: relDir}
	}
}

// follow records the directory a frame actually landed in, when that is a
// folder of the same set elsewhere (the server already had the set under
// another date), so a later frame held back joins it.
func (set *frameSetDirs) follow(relDir string) {
	if filepath.Base(relDir) == filepath.Base(set.planned) {
		set.dir = relDir
	}
}
