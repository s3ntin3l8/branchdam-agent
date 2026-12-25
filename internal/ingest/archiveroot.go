package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// ErrArchiveUnavailable is returned (wrapped) by DualWrite and CopyToArchive
// when the archive root can't be trusted to be the archive: it is missing, or
// it is empty although queue.db says copies were archived under it. Both are
// what an unmounted share looks like, so writing there would put the "archive"
// copy on the local disk, hidden again by the next mount. It is transient:
// Drain keeps the row PENDING.
var ErrArchiveUnavailable = errors.New("archive unavailable")

// archiveGuard is the root an archive destination must live under, and how to
// ask whether queue.db has archived anything there (nil: no queue to ask).
type archiveGuard struct {
	root        string
	hasArchived func(root string) (bool, error)
}

// withArchiveRoot makes DualWrite and CopyToArchive require root to be an
// available archive (see check) and create folders only below it.
func withArchiveRoot(root string, store *queue.Store) WriteOption {
	g := &archiveGuard{root: root}
	if store != nil {
		g.hasArchived = func(root string) (bool, error) {
			// Not the caller's ctx: a cancel must not turn into "no copies".
			return store.HasArchivedUnder(context.Background(), root)
		}
	}
	return func(o *writeOptions) { o.archive = g }
}

// check reports whether archivePath may be written: the root exists, is a
// directory, holds something if queue.db says it should, and contains
// archivePath. It creates nothing.
func (g *archiveGuard) check(archivePath string) error {
	if g.root == "" {
		return fmt.Errorf("%w: no ingest.archiveRoot is configured", ErrArchiveUnavailable)
	}
	if rel, err := filepath.Rel(g.root, archivePath); err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("%w: %s is outside ingest.archiveRoot %s (was the setting changed after it was queued?)",
			ErrArchiveUnavailable, archivePath, g.root)
	}
	dir, err := os.Open(g.root)
	if err != nil {
		return fmt.Errorf("%w: archive root: %w", ErrArchiveUnavailable, err)
	}
	defer func() { _ = dir.Close() }()
	// Fails with ENOTDIR for a root that is a file.
	_, err = dir.Readdirnames(1)
	if err == nil {
		return nil
	}
	if !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: read archive root %s: %w", ErrArchiveUnavailable, g.root, err)
	}
	if g.hasArchived == nil {
		return nil
	}
	archived, err := g.hasArchived(g.root)
	if err != nil {
		return fmt.Errorf("%w: archive root %s is empty and the queue could not be asked whether it should be: %w",
			ErrArchiveUnavailable, g.root, err)
	}
	if archived {
		return fmt.Errorf("%w: archive root %s is empty but files were archived there before -- is the share mounted?",
			ErrArchiveUnavailable, g.root)
	}
	return nil
}

// createExclusive is createExclusive for a path under the archive root: it
// makes the missing folders one level at a time with os.Mkdir, so the root
// itself is never created, even if it disappears after check.
func (g *archiveGuard) createExclusive(path string) (*os.File, error) {
	root := filepath.Clean(g.root)
	rel, err := filepath.Rel(root, filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	if rel != "." {
		dir := root
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			dir = filepath.Join(dir, part)
			if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				return nil, fmt.Errorf("mkdir %s: %w", dir, err)
			}
		}
	}
	return openExclusive(path)
}
