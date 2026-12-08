package ingest

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// shouldSkipByName reports whether path's basename matches an
// OS-metadata entry the walk unconditionally excludes (issue #100):
//
//   - "Thumbs.db" / "thumbs.db" (case-insensitive): Windows thumbnail
//     cache, written by Explorer into every folder it touches.
//   - "System Volume Information" / lowercase: Windows NTFS metadata
//     folder; not a regular file, but recorded as a walk entry some
//     platforms (and the path-equality test in this package) need to
//     explicitly exclude.
//   - any basename starting with ".": ".DS_Store" (macOS Finder),
//     "._IMG_0001.ARW" (macOS AppleDouble sidecar), ".Trashes" (macOS),
//     and every other dotfile that has no business in a card's media
//     tree.
//
// The boolean return is paired with a non-empty reason whenever true;
// both fields are no-op zero values on false. Order in this function is
// "name first" (cheap, allocation-free), per the issue's "skip by-name
// first, then extension filter" guidance.
func shouldSkipByName(path string) (bool, string) {
	base := filepath.Base(path)
	lower := strings.ToLower(base)

	switch {
	case lower == "thumbs.db":
		return true, "OS metadata: Thumbs.db (Windows thumbnail cache)"
	case lower == "system volume information":
		return true, "OS metadata: System Volume Information (Windows NTFS metadata)"
	case strings.HasPrefix(base, "."):
		return true, "OS metadata: dotfile " + base
	}
	return false, ""
}

// shouldSkipDir reports whether the card walk must not descend into the
// directory at path: OS-maintained metadata directories whose files are
// never camera media, and which IngestCard/IngestCardOffline used to walk
// and ingest file by file (shouldSkipByName only ever saw the files inside,
// e.g. ".Trashes/501/IMG_0001.JPG", whose basename passes):
//
//   - any directory whose name starts with ".", the directory form of
//     shouldSkipByName's dotfile rule: ".Trashes" (macOS per-volume
//     trash, which holds real-looking deleted photos), ".Spotlight-V100",
//     ".fseventsd", ".TemporaryItems", ".DocumentRevisions-V100";
//   - "System Volume Information" (Windows NTFS/exFAT metadata, e.g.
//     WPSettings.dat, IndexerVolumeGuid);
//   - "$RECYCLE.BIN" (Windows per-volume recycle bin).
//
// Names compare case-insensitively. root itself is never skipped, whatever
// it is called -- the operator chose it.
func shouldSkipDir(root, path string) (bool, string) {
	if path == root {
		return false, ""
	}
	base := filepath.Base(path)
	switch lower := strings.ToLower(base); {
	case lower == "system volume information":
		return true, "OS metadata directory: System Volume Information (Windows volume metadata)"
	case lower == "$recycle.bin":
		return true, "OS metadata directory: $RECYCLE.BIN (Windows recycle bin)"
	case strings.HasPrefix(base, "."):
		return true, "hidden dot-directory: " + base
	}
	return false, ""
}

// walkEntryError handles a directory traversal error on a card rooted at
// root. An error on root itself (missing or unreadable) is returned as
// fatal: there is no card to ingest. Any entry
// below it -- typically a subdirectory that cannot be read -- is logged and
// returned as entryErr for the caller to record as a failed entry, and the
// walk continues: the files already ingested and the rest of the card are
// still worth a result, and the failed entry keeps the summary from
// reading OK (so auto-eject is withheld and the CLI exits non-zero).
func walkEntryError(root, path string, err error) (entryErr, fatal error) {
	if path == root {
		return nil, err
	}
	slog.Warn("ingest: cannot read card entry, continuing with the rest of the card", "path", path, "err", err)
	return fmt.Errorf("walk card: %w", err), nil
}

// walkCard reads each directory once in lexical order. The listing also
// supplies the sidecar matches, so a sidecar can follow its master even if
// it sorts earlier or the operator requests a stop during the master.
// ingest returns what a master hands its sidecars, if anything. Attached
// sidecars receive that and the kind of match from the listing.
// report records a skipped or unreadable entry without ingesting it.
func walkCard(ctx context.Context, root string, allowed []string, ingest func(path string, master *cardMaster, byName bool) *cardMaster, report func(path, skipReason string, err error)) error {
	if err := stopRequested(ctx); err != nil {
		return err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	var orphans []string
	var visit func(string, bool, []sidecarMatch) error
	visit = func(path string, isDir bool, sidecars []sidecarMatch) error {
		if err := stopRequested(ctx); err != nil {
			return err
		}
		if isDir {
			if skip, reason := shouldSkipDir(root, path); skip {
				report(path, reason, nil)
				return nil
			}
			entries, err := os.ReadDir(path)
			if err != nil {
				if stop := stopRequested(ctx); stop != nil {
					return stop
				}
				entryErr, fatal := walkEntryError(root, path, err)
				if fatal != nil {
					return fatal
				}
				report(path, "", entryErr)
			}
			byMaster, attached := matchSidecars(entries, allowed)
			for _, entry := range entries {
				if attached[entry.Name()] {
					continue // handled with its master
				}
				if err := visit(filepath.Join(path, entry.Name()), entry.IsDir(), byMaster[entry.Name()]); err != nil {
					return err
				}
			}
			return nil
		}

		if reason := cardFileSkipReason(path, allowed); reason != "" {
			report(path, reason, nil)
			return nil
		}
		if isSidecarExt(extNoDot(path)) {
			orphans = append(orphans, path)
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		master := ingest(path, nil, false)
		for _, sidecar := range sidecars {
			if err := ctx.Err(); err != nil {
				return err
			}
			ingest(filepath.Join(filepath.Dir(path), sidecar.name), master, sidecar.byName)
		}
		return nil
	}
	if err := visit(root, info.IsDir(), nil); err != nil {
		return err
	}
	for _, path := range orphans {
		if err := stopRequested(ctx); err != nil {
			return err
		}
		ingest(path, nil, false)
	}
	// Report an operator stop even on the last group so callers never
	// auto-eject a card the operator asked to stop.
	return operatorStopRequested(ctx)
}

func cardFileSkipReason(path string, allowed []string) string {
	if skip, reason := shouldSkipByName(path); skip {
		return reason
	}
	if ext := extNoDot(path); shouldSkipByExtension(allowed, ext) {
		return fmt.Sprintf("extension %q not in allowedExtensions", ext)
	}
	return ""
}

type cardCounts struct {
	files int
	bytes int64
	sizes map[string]int64
}

// countCard pre-walks root using the same directory and file filters as
// walkCard (shouldSkipDir, cardFileSkipReason), counting non-skipped files
// (including sidecars) and their source sizes without opening any file.
// Honours stopRequested; unreadable entries are ignored so the real walk
// can report them.
func countCard(ctx context.Context, root string, allowed []string) (cardCounts, error) {
	counts := cardCounts{sizes: make(map[string]int64)}
	if err := stopRequested(ctx); err != nil {
		return counts, err
	}
	info, err := os.Lstat(root)
	if err != nil {
		if stop := stopRequested(ctx); stop != nil {
			return counts, stop
		}
		return counts, nil
	}
	var visit func(path string, isDir bool, entry os.DirEntry) error
	visit = func(path string, isDir bool, entry os.DirEntry) error {
		if err := stopRequested(ctx); err != nil {
			return err
		}
		if isDir {
			if skip, _ := shouldSkipDir(root, path); skip {
				return nil
			}
			entries, err := os.ReadDir(path)
			if err != nil {
				if stop := stopRequested(ctx); stop != nil {
					return stop
				}
				return nil
			}
			for _, e := range entries {
				if err := visit(filepath.Join(path, e.Name()), e.IsDir(), e); err != nil {
					return err
				}
			}
			return nil
		}
		if cardFileSkipReason(path, allowed) != "" {
			return nil
		}
		var fi os.FileInfo
		if entry != nil && entry.Type()&os.ModeSymlink == 0 {
			fi, err = entry.Info()
		} else {
			fi, err = os.Stat(path)
		}
		if err != nil {
			return nil
		}
		sz := fi.Size()
		if sz < 0 {
			sz = 0
		}
		counts.files++
		counts.bytes += sz
		counts.sizes[path] = sz
		return nil
	}
	if err := visit(root, info.IsDir(), nil); err != nil {
		return counts, err
	}
	return counts, nil
}

type sidecarMatch struct {
	name   string
	byName bool
}

// matchSidecars uses the sorted directory entries to pick one master per
// sidecar. A full filename wins over a stem match, and proxies are only
// fallback candidates for stem matches.
func matchSidecars(entries []os.DirEntry, allowed []string) (byMaster map[string][]sidecarMatch, attached map[string]bool) {
	byName := make(map[string]bool)
	byStem := make(map[string]string)
	var sidecars []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || cardFileSkipReason(name, allowed) != "" {
			continue
		}
		ext := extNoDot(name)
		if isSidecarExt(ext) {
			sidecars = append(sidecars, name)
			continue
		}
		byName[name] = true
		stem, _ := splitBase(name)
		first := byStem[stem]
		if first == "" || extNoDot(first) == "lrf" && ext != "lrf" {
			byStem[stem] = name
		}
	}
	byMaster = make(map[string][]sidecarMatch)
	attached = make(map[string]bool)
	for _, name := range sidecars {
		stem, _ := splitBase(name)
		master := stem
		matchedByName := byName[master]
		if !matchedByName {
			master = byStem[stem]
		}
		if master != "" {
			byMaster[master] = append(byMaster[master], sidecarMatch{name: name, byName: matchedByName})
			attached[name] = true
		}
	}
	return byMaster, attached
}

// shouldSkipByExtension reports whether ext should be skipped under the
// given AllowedExtensions allowlist. ext is the file's extension
// WITHOUT a leading dot (matching extNoDot's convention, so a
// comparison-ready value is already in hand at the call site). allowed
// is treated as a case-insensitive set, normalized to lowercase
// comparison and stripped of any leading dots -- an operator can write
// "JPG", "jpg", or ".JPG" in YAML and all three resolve to the same
// match against a file's "jpg" extension.
//
// An empty ext (a file with no extension, e.g. "LICENSE", "README",
// or a media file the camera wrote without one) is NOT skipped by an
// allowlist: the allowlist only filters KNOWN-EXTENSION files whose
// extension isn't on the list. The intent of the allowlist is
// "ingest only media types the operator enumerated", and the
// unstated corollary is "files that have no extension at all
// haven't been positively identified as a media type yet, so
// surfacing them via ingestFile (which will run isImageExt/
// isVideoExt and produce a real FileResult) is the safer default
// than silently dropping them". Returns false when allowed is
// nil/empty (the "accept all" default -- callers can short-circuit
// on len(allowed) == 0, but this function also behaves correctly if
// called directly, so unit tests don't have to mirror that
// optimization).
func shouldSkipByExtension(allowed []string, ext string) bool {
	if len(allowed) == 0 {
		return false
	}
	if ext == "" {
		return false
	}
	lowerExt := strings.ToLower(ext)
	for _, a := range allowed {
		if strings.ToLower(strings.TrimPrefix(a, ".")) == lowerExt {
			return false
		}
	}
	return true
}
