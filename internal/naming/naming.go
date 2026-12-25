// Package naming is a byte-for-byte port of branchDAM's own
// internal/naming/naming.go (pinned to branchDAM commit dbff3de2). Nothing
// under branchdam's internal/ is importable cross-module, so this is a copy
// of the stem/suffix algorithm, not the file verbatim (comments
// trimmed/adapted for this repo). The server's splitBase
// helper stays inline in Analyze, and SpaceIndexedBase/HasSpaceIndex serve
// the server's edge resolver and are deliberately not ported here. Only Stem
// is exported for M0's conformance contract; Analyze and Kind are carried
// along because Stem is defined in terms of Analyze in the original and
// splitting them would risk drift between the two copies.
package naming

import (
	"regexp"
	"strings"
)

// SuffixKind classifies the suffix Analyze stripped off a filename, if any.
type SuffixKind int

const (
	// SuffixNone means fileName's stem is the filename itself (after
	// extension/case/whitespace normalization) -- nothing was stripped.
	SuffixNone SuffixKind = iota
	// SuffixIndex means the stripped suffix was a "-N", "(N)", or " N"
	// duplicate index (OS auto-rename, including macOS Finder's space-number
	// suffix, or an unpadded camera/human counter).
	SuffixIndex
	// SuffixRole means the stripped suffix was a derivation-role marker:
	// "_edit", "_edit_N", "-edit", "_proxy", "_vN", " copy", an editor's
	// "_panorama"/"_pano"/"-pano", "_upscale"/"_upscaled", "_hdr"/"-hdr", or
	// Lightroom's "-enhanced", "-enhanced-nr", "-enhanced-sr", "-enhanced-rd".
	SuffixRole
)

// indexSuffixRe matches a single trailing duplicate-index marker: "-N" or
// " N" (each bounded to 1-2 digits -- an unbounded -\d+ or " \d+" also
// strips a camera's own hyphen-numbered default names or 4-digit years and
// counters, e.g. Sony's DSC-0001.JPG down to "dsc" or "Photo 2026.jpg") or
// "(N)" (any digit count).
var indexSuffixRe = regexp.MustCompile(`(?i)(-\d{1,2}|\(\d+\)| \d{1,2})$`)

// roleSuffixRe matches a single trailing derivation-role marker: "_edit",
// "_edit_N", "-edit", "_proxy", "_vN", " copy", plus the names editors give a
// new file made from a source (Luminar Neo "_panorama"/"_upscale", Lightroom
// "-Pano"/"-HDR"/"-Enhanced-NR"/"-Enhanced-SR"/"-Enhanced-RD", "_pano",
// "_hdr", "_upscaled"). Stacked markers ("-HDR-Pano") are stripped one at a
// time by Analyze. A marker is only a marker after other characters, so a
// bare "pano.jpg" or "hdr.jpg" keeps its name.
var roleSuffixRe = regexp.MustCompile(`(?i)(_edit(_\d+)?|-edit|_proxy|_v\d+| copy|_panorama|[_-]pano|_upscaled?|[_-]hdr|-enhanced(-(nr|sr|rd))?)$`)

// pixelRawBurstRe matches the marker a Google Pixel appends to a RAW+JPEG
// pair: ".RAW-NN", optionally followed by ".COVER", ".ORIGINAL", ".MP" or
// ".MP.COVER" ("PXL_x.RAW-01.COVER.jpg", "PXL_x.RAW-02.ORIGINAL.dng"). The
// bare ".RAW-01" is what an uploaded copy is left with.
var pixelRawBurstRe = regexp.MustCompile(`(?i)\.raw-\d{2}(\.(cover|original|mp(\.cover)?))?$`)

// pixelPrefix is the name every Pixel capture starts with.
const pixelPrefix = "pxl_"

// pixelRawBurstStart returns the index where a Pixel RAW-burst marker starts
// in base, or -1 when base is not a Pixel capture name carrying one.
func pixelRawBurstStart(base string) int {
	if len(base) < len(pixelPrefix) || !strings.EqualFold(base[:len(pixelPrefix)], pixelPrefix) {
		return -1
	}
	match := pixelRawBurstRe.FindStringIndex(base)
	if match == nil {
		return -1
	}
	return match[0]
}

// Analyze normalizes fileName (strip the extension at the last '.', trim
// whitespace, drop a Pixel RAW-burst marker, lowercase) and repeatedly
// strips one trailing index-or-role marker at a time. When a filename strips markers of both
// kinds ("photo-2_edit.jpg"), the returned SuffixKind is SuffixIndex: index
// ambiguity dominates over role ambiguity, since index is the one that
// changes resolver behavior in branchDAM's internal/graph.
func Analyze(fileName string) (string, SuffixKind) {
	stem := fileName
	if i := strings.LastIndex(stem, "."); i > 0 {
		stem = stem[:i]
	}
	stem = strings.TrimSpace(stem)
	// A Pixel's ".RAW-NN" marker names the file's role in a pair, not a
	// duplicate index, so it is dropped without changing the suffix kind.
	if i := pixelRawBurstStart(stem); i >= 0 {
		stem = stem[:i]
	}
	stem = strings.ToLower(stem)

	kind := SuffixNone
	for {
		if stripped := indexSuffixRe.ReplaceAllString(stem, ""); stripped != stem {
			stem = stripped
			kind = SuffixIndex
			continue
		}
		// A marker is only a marker after other characters: a name that is
		// nothing but "_edit" or "-pano" keeps it (match start > 0).
		if match := roleSuffixRe.FindStringIndex(stem); match != nil && match[0] > 0 {
			stem = stem[:match[0]]
			if kind == SuffixNone {
				kind = SuffixRole
			}
			continue
		}
		break
	}
	return stem, kind
}

// Stem returns fileName's normalized filename stem, byte-identical to
// branchDAM's own naming.Stem -- this is what backs
// media_nodes.filename_stem and the payload field of the same name in
// NodeCreatedPayload.
func Stem(fileName string) string {
	stem, _ := Analyze(fileName)
	return stem
}

// Kind returns the SuffixKind Analyze classified fileName's stripped suffix
// as (SuffixNone if nothing was stripped).
func Kind(fileName string) SuffixKind {
	_, kind := Analyze(fileName)
	return kind
}
