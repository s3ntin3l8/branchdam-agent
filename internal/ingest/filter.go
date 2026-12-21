package ingest

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// appCacheFileReasons are editing-app cache files the walk skips
// unconditionally, beside the OS-metadata rules. branchDAM reads nothing
// in them: the camera metadata is on the masters. Edit sidecars the agent
// does use (.xmp, .dop, .pp3, .cos) are deliberately absent.
//
// Keys are extensions with the leading dot, compared case-insensitively.
var appCacheFileReasons = map[string]string{
	".on1": "app cache: ON1 Photo RAW sidecar",
}

// appCacheDirReasons are editing-app cache directories the walk does not
// descend. name is an exact lower-case base name; suffix is a lower-case
// ending including its dot. A directory whose name starts with "." is
// already skipped as a dot-directory, which covers a hidden ON1 data folder.
var appCacheDirReasons = []struct {
	name   string
	suffix string
	reason string
}{
	{suffix: ".on1", reason: "app cache: ON1 Photo RAW data"},
	{suffix: ".lrdata", reason: "app cache: Lightroom catalog data"},
	{name: "captureone", reason: "app cache: Capture One cache"},
}

func appCacheFileReason(base string) string {
	return appCacheFileReasons[strings.ToLower(filepath.Ext(base))]
}

func appCacheDirReason(base string) string {
	lower := strings.ToLower(base)
	for _, d := range appCacheDirReasons {
		nameMatch := d.name != "" && lower == d.name
		suffixMatch := d.suffix != "" && strings.HasSuffix(lower, d.suffix)
		if nameMatch || suffixMatch {
			return d.reason
		}
	}
	return ""
}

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
// Editing-app caches are a second unconditional category, listed in
// appCacheFileReasons: an ON1 Photo RAW ".on1" sidecar. Its reason is
// "app cache: …". Edit sidecars branchDAM does read (.xmp, .dop, .pp3,
// .cos) are not in that list.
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
	if reason := appCacheFileReason(base); reason != "" {
		return true, reason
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
//   - "$RECYCLE.BIN" (Windows per-volume recycle bin);
//   - editing-app cache directories (appCacheDirReasons): a visible ON1
//     "*.on1" data folder, Lightroom "*.lrdata" folders (Previews.lrdata,
//     Smart Previews.lrdata) and a Capture One "CaptureOne" folder.
//     The reason is "app cache: …". A hidden ON1 data folder is already
//     covered by the dot-directory rule.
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
	if reason := appCacheDirReason(base); reason != "" {
		return true, reason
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

// readSourceSiblingsFn lets tests simulate a listing failure during sibling lookup.
var readSourceSiblingsFn = os.ReadDir

// walkCard reads each directory once in lexical order. The listing also
// supplies the companion matches, so a sidecar or paired AAC can follow
// its master even if it sorts earlier. Attached files receive the master's
// ingest result and the kind of match from the listing.
// report records a skipped or unreadable entry without ingesting it.
func walkCard(ctx context.Context, root string, allowed []string, ingest func(path string, master *cardMaster, byName, duplicate bool) *cardMaster, report func(path, skipReason string, err error, duplicate bool)) error {
	if err := stopRequested(ctx); err != nil {
		return err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	type orphan struct {
		path      string
		duplicate bool
	}
	var orphans []orphan
	var ingestGroup func(string, *cardMaster, bool, map[string][]cardMatch, map[string]bool) error
	ingestGroup = func(path string, master *cardMaster, byName bool, matches map[string][]cardMatch, names map[string]bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// An operator stop lets the current file's sidecars finish. A
		// paired AAC starts a new media file and has its own boundary.
		if !isSidecarExt(cardFileExt(path)) {
			if err := operatorStopRequested(ctx); err != nil {
				return err
			}
		}
		self := ingest(path, master, byName, isDuplicateCardName(path, names))
		for _, match := range matches[filepath.Base(path)] {
			if err := ingestGroup(filepath.Join(filepath.Dir(path), match.name), self, match.byName, matches, names); err != nil {
				return err
			}
		}
		return nil
	}
	var visit func(string, bool, map[string][]cardMatch, map[string]bool) error
	visit = func(path string, isDir bool, matches map[string][]cardMatch, names map[string]bool) error {
		if err := stopRequested(ctx); err != nil {
			return err
		}
		if isDir {
			if skip, reason := shouldSkipDir(root, path); skip {
				report(path, reason, nil, false)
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
				report(path, "", entryErr, false)
			}
			byMaster, attached := matchCardCompanions(entries, allowed)
			names := cardFileNames(entries)
			for _, entry := range entries {
				if attached[entry.Name()] {
					continue // handled with its master
				}
				if err := visit(filepath.Join(path, entry.Name()), entry.IsDir(), byMaster, names); err != nil {
					return err
				}
			}
			return nil
		}

		if reason := cardFileSkipReason(path, allowed); reason != "" {
			report(path, reason, nil, isDuplicateCardName(path, names))
			return nil
		}
		if isSidecarExt(cardFileExt(path)) {
			orphans = append(orphans, orphan{path, isDuplicateCardName(path, names)})
			return nil
		}
		return ingestGroup(path, nil, false, matches, names)
	}
	var names map[string]bool
	if !info.IsDir() {
		entries, err := readSourceSiblingsFn(filepath.Dir(root))
		if err != nil {
			// The filesystem error can contain the source path.
			slog.Warn("ingest: cannot list source directory for duplicate detection")
		}
		names = cardFileNames(entries)
	}
	if err := visit(root, info.IsDir(), nil, names); err != nil {
		return err
	}
	for _, file := range orphans {
		if err := stopRequested(ctx); err != nil {
			return err
		}
		ingest(file.path, nil, false, file.duplicate)
	}
	// Report an operator stop even on the last group so callers never
	// auto-eject a card the operator asked to stop.
	return operatorStopRequested(ctx)
}

func cardFileNames(entries []os.DirEntry) map[string]bool {
	names := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			names[strings.ToLower(entry.Name())] = true
		}
	}
	return names
}

func isDuplicateCardName(path string, names map[string]bool) bool {
	name, mangled := logicalCardName(path)
	if mangled {
		return true
	}
	stem, ext := splitBase(name)
	original, _, ok := splitCopySuffix(stem)
	return ok && isKnownExt(strings.ToLower(ext)) && names[strings.ToLower(original+"."+ext)]
}

// findCardSidecar looks up a same-directory, same-logical-stem sidecar and
// returns its real path. Prefer the usual exact names when they exist.
func findCardSidecar(path, extension string, variants ...string) (string, bool) {
	name, _ := logicalCardName(path)
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	dir := filepath.Dir(path)
	for _, ext := range append([]string{extension}, variants...) {
		candidate := filepath.Join(dir, stem+ext)
		info, err := os.Lstat(candidate)
		if err == nil && info.Mode().IsRegular() {
			return candidate, true
		}
	}
	if _, _, ok := splitCopySuffix(stem); !ok {
		return "", false
	}
	entries, err := readSourceSiblingsFn(dir)
	if err != nil {
		// The filesystem error can contain the source path.
		slog.Warn("ingest: cannot list source directory for sidecar lookup")
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		logical, mangled := logicalCardName(entry.Name())
		ext := filepath.Ext(logical)
		if mangled && strings.TrimSuffix(logical, ext) == stem && strings.EqualFold(ext, extension) {
			return filepath.Join(dir, entry.Name()), true
		}
	}
	return "", false
}

func cardFileSkipReason(path string, allowed []string) string {
	if skip, reason := shouldSkipByName(path); skip {
		return reason
	}
	if ext := cardFileExt(path); shouldSkipByExtension(allowed, ext) {
		return fmt.Sprintf("extension %q not in allowedExtensions", ext)
	}
	return ""
}

type cardCounts struct {
	files  int
	bytes  int64
	sizes  map[string]int64
	photos int
	videos int
	oldest time.Time
	newest time.Time
}

// ImportableCounts describes what an ingest of a card would pick up.
type ImportableCounts struct {
	// Files and Bytes cover every non-skipped file, sidecars included.
	Files int
	Bytes int64
	// Photos and Videos count the files with a known image or video extension.
	Photos int
	Videos int
	// Oldest and Newest are the range of the counted files' mtimes; both are
	// zero when Files is 0.
	Oldest time.Time
	Newest time.Time
}

// CountImportable counts what an ingest of root would pick up under the
// allowed extension list, using the same filters as the card walk. It reads
// directory metadata only, never file content. Unreadable entries below root
// are left out of the counts; an unreadable root is an error. ctx is checked
// between entries only, so a caller that must not block on a stalled device
// has to stop waiting on its own.
func CountImportable(ctx context.Context, root string, allowed []string) (ImportableCounts, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return ImportableCounts{}, fmt.Errorf("count card: %w", err)
	}
	// countCard ignores read errors, which would report an unreadable card
	// as an empty one.
	if info.IsDir() {
		if _, err := os.ReadDir(root); err != nil {
			return ImportableCounts{}, fmt.Errorf("count card: %w", err)
		}
	}
	c, err := countCard(ctx, root, allowed)
	if err != nil {
		return ImportableCounts{}, fmt.Errorf("count card: %w", err)
	}
	return ImportableCounts{
		Files:  c.files,
		Bytes:  c.bytes,
		Photos: c.photos,
		Videos: c.videos,
		Oldest: c.oldest,
		Newest: c.newest,
	}, nil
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
		switch ext := cardFileExt(path); {
		case isImageExt(ext):
			counts.photos++
		case isVideoExt(ext):
			counts.videos++
		}
		mtime := fi.ModTime()
		if counts.oldest.IsZero() || mtime.Before(counts.oldest) {
			counts.oldest = mtime
		}
		if mtime.After(counts.newest) {
			counts.newest = mtime
		}
		return nil
	}
	if err := visit(root, info.IsDir(), nil); err != nil {
		return counts, err
	}
	return counts, nil
}

type cardMatch struct {
	name   string
	byName bool
}

// matchCardCompanions uses the sorted directory entries to pick one master
// per companion. A sidecar prefers a full filename over a stem match. AAC
// only matches a video by stem. Proxies are fallback candidates by stem.
func matchCardCompanions(entries []os.DirEntry, allowed []string) (byMaster map[string][]cardMatch, attached map[string]bool) {
	byName := make(map[string]string)
	byStem := make(map[string]string)
	videoByStem := make(map[string]string)
	var sidecars []string
	var aacFiles []string
	for _, entry := range entries {
		raw := entry.Name()
		if entry.IsDir() || cardFileSkipReason(raw, allowed) != "" {
			continue
		}
		name, _ := logicalCardName(raw)
		ext := extNoDot(name)
		if isSidecarExt(ext) {
			sidecars = append(sidecars, raw)
			continue
		}
		if byName[name] == "" {
			byName[name] = raw
		}
		stem, _ := splitBase(name)
		first := byStem[stem]
		if first == "" || cardFileExt(first) == "lrf" && ext != "lrf" {
			byStem[stem] = raw
		}
		if ext == "aac" {
			aacFiles = append(aacFiles, raw)
		}
		if isVideoExt(ext) {
			first := videoByStem[stem]
			if first == "" || cardFileExt(first) == "lrf" && ext != "lrf" {
				videoByStem[stem] = raw
			}
		}
	}
	byMaster = make(map[string][]cardMatch)
	attached = make(map[string]bool)
	for _, raw := range sidecars {
		name, _ := logicalCardName(raw)
		stem, _ := splitBase(name)
		master := byName[stem]
		matchedByName := master != ""
		if !matchedByName {
			master = byStem[stem]
		}
		if master != "" {
			byMaster[master] = append(byMaster[master], cardMatch{name: raw, byName: matchedByName})
			attached[raw] = true
		}
	}
	for _, raw := range aacFiles {
		name, _ := logicalCardName(raw)
		stem, _ := splitBase(name)
		if master := videoByStem[stem]; master != "" {
			byMaster[master] = append(byMaster[master], cardMatch{name: raw})
			attached[raw] = true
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
