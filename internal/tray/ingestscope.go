package tray

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// This file limits which folders POST /api/actions/ingest-start imports
// for a caller that has not marked the folder as picked in the settings
// window (ingestStartRequest.PickedInWindow). The MCP server never sends
// the marker, so an assistant can start an import of a detected card or of
// a folder the operator listed in ingest.autoImportPaths, and nothing
// else.
//
// This guards against a misled assistant, not against local code: the
// window and the MCP server hold the same session token, so any process
// that has it can send the marker.
//
// ingest.cardRoots is deliberately not an import folder here: it names the
// parents volumes mount under, which hold every other mounted disk too.
// Volumes below it count only when the tray detects them as cards.

// scopedIngestPath returns the folder to import for an unmarked request
// naming path: the detected volume it is, or its symlink-resolved form
// when that lies at or below a configured import folder.
func (s *StatusServer) scopedIngestPath(path string) (string, error) {
	cards := s.Actions.IngestNowVolumes()
	folders := s.importFolders()
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		for _, card := range cards {
			if sameDir(resolved, card) {
				return card, nil
			}
		}
		for _, folder := range folders {
			if atOrBelow(resolved, folder) {
				return resolved, nil
			}
		}
	}
	return "", fmt.Errorf("%s is not a folder that can be imported from here -- allowed: a detected card (%s), "+
		"or a folder at or below a configured import folder, ingest.autoImportPaths (%s). "+
		"To import anything else, use \"Import from folder…\" in the branchDAM Agent window "+
		"(if this came from the window, quit and reopen it)",
		path, listOrNone(cards), listOrNone(folders))
}

// importFolders are the ingest.autoImportPaths entries that name a folder.
// The other entries are volume labels, which only ever match a detected
// card.
func (s *StatusServer) importFolders() []string {
	if s.Settings == nil {
		return nil
	}
	var out []string
	for _, p := range s.Settings.Snapshot().AutoImportPaths {
		if filepath.IsAbs(p) {
			out = append(out, filepath.Clean(p))
		}
	}
	return out
}

// sameDir reports whether a and b are the same directory on disk, which
// follows the file system's own rules for case and name normalization.
func sameDir(a, b string) bool {
	ai, errA := os.Stat(a)
	bi, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ai, bi)
}

// atOrBelow reports whether path, already symlink-resolved, is folder or
// lies beneath it. It compares one path component at a time, by file
// identity, so neither a shared name prefix nor letter case decides it.
// A link met below folder ends the walk: after EvalSymlinks that is a
// Windows junction, which can lead anywhere.
func atOrBelow(path, folder string) bool {
	for p := path; ; {
		if sameDir(p, folder) {
			return true
		}
		if _, err := os.Readlink(p); err == nil {
			return false
		}
		parent := filepath.Dir(p)
		if parent == p {
			return false
		}
		p = parent
	}
}

func listOrNone(paths []string) string {
	if len(paths) == 0 {
		return "none"
	}
	return strings.Join(paths, ", ")
}
