package ingest

import (
	"path/filepath"
	"strings"
)

// The video, image, and audio sets match branchDAM's extension sets for the
// {media_type} naming token. Ingest also uses these sets for metadata
// handling and to recognize Finder's duplicate names.
var videoExts = map[string]bool{
	"mp4": true, "mov": true, "m4v": true, "mkv": true, "avi": true,
	"webm": true, "wmv": true, "mts": true, "m2ts": true, "ts": true,
	"3gp": true, "flv": true, "mpg": true, "mpeg": true, "lrf": true,
	"braw": true, "r3d": true, "crm": true, "ari": true, "mxf": true,
}

var imageExts = map[string]bool{
	"jpg": true, "jpeg": true, "png": true, "gif": true, "webp": true,
	"tif": true, "tiff": true, "bmp": true, "heic": true, "heif": true,
	"arw": true, "cr2": true, "cr3": true, "nef": true, "dng": true,
	"raf": true, "rw2": true, "orf": true, "pef": true, "srw": true,
}

var audioExts = map[string]bool{
	"mp3": true, "wav": true, "flac": true, "m4a": true, "aac": true,
	"ogg": true, "oga": true, "opus": true, "wma": true, "aif": true,
	"aiff": true, "alac": true,
}

func isVideoExt(ext string) bool {
	return videoExts[strings.ToLower(strings.TrimPrefix(ext, "."))]
}

func isImageExt(ext string) bool {
	return imageExts[strings.ToLower(strings.TrimPrefix(ext, "."))]
}

func isAudioExt(ext string) bool {
	return audioExts[strings.ToLower(strings.TrimPrefix(ext, "."))]
}

// extNoDot mirrors branchDAM's own pipeline.scan.go convention for
// media_nodes.file_ext / NodeCreatedPayload.FileExt: lowercase, no leading
// dot.
func extNoDot(path string) string {
	return strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
}

// isSidecarExt reports whether ext (lowercase, no dot -- extNoDot's form)
// is a sidecar: an .xmp edit sidecar or a DJI .srt telemetry track. A
// sidecar never gets its own EVENT_NODE_CREATED in dual-write mode, and
// follows its master in uploadStream mode.
func isSidecarExt(ext string) bool {
	return ext == "xmp" || ext == "srt"
}

func isKnownExt(ext string) bool {
	return videoExts[ext] || imageExts[ext] || audioExts[ext] || isSidecarExt(ext)
}

// splitCopySuffix recognizes Finder's space followed by ASCII digits.
func splitCopySuffix(name string) (base, digits string, ok bool) {
	i := strings.LastIndexByte(name, ' ')
	if i < 0 || i == len(name)-1 {
		return name, "", false
	}
	base, digits = name[:i], name[i+1:]
	for _, digit := range digits {
		if digit < '0' || digit > '9' {
			return name, "", false
		}
	}
	return base, digits, true
}

// logicalCardName returns the basename used for ingest. Finder can put
// the copy number after the extension; move it before a known extension,
// preserving its case. The real path still identifies the source file.
func logicalCardName(path string) (name string, mangled bool) {
	name = filepath.Base(path)
	ext := filepath.Ext(name)
	if originalExt, digits, ok := splitCopySuffix(strings.TrimPrefix(ext, ".")); ok && isKnownExt(strings.ToLower(originalExt)) {
		return strings.TrimSuffix(name, ext) + " " + digits + "." + originalExt, true
	}
	return name, false
}

func cardFileExt(path string) string {
	name, _ := logicalCardName(path)
	return extNoDot(name)
}
