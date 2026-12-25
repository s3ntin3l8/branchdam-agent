package localdelete

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// A sweep that newly finds more than massDeleteMinMissing copies gone, and
// more than massDeleteMinPercent of all tracked copies, is never sent
// automatically: it looks as much like a lost volume as like a real deletion,
// so the operator is asked.
const (
	massDeleteMinMissing = 20
	massDeleteMinPercent = 50
)

// errRootUnavailable reports an edit root whose missing files prove nothing:
// it is gone, unreadable, or empty while queue.db still has copies under it
// (an unmounted volume that leaves its mount-point directory behind), including
// copies already marked deleted and not yet reported.
var errRootUnavailable = errors.New("localdelete: edit root is not available")

func isMassDeletion(missing, tracked int) bool {
	return missing > massDeleteMinMissing && missing*100 > tracked*massDeleteMinPercent
}

// checkRoot returns an error wrapping errRootUnavailable when root cannot be
// trusted to say which copies are gone.
func checkRoot(ctx context.Context, store *queue.Store, root string) error {
	info, err := os.Stat(root)
	if err != nil {
		return fmt.Errorf("%w: %q: %w", errRootUnavailable, root, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %q is not a directory", errRootUnavailable, root)
	}
	empty, err := isEmptyDir(root)
	if err != nil {
		return fmt.Errorf("%w: %q: %w", errRootUnavailable, root, err)
	}
	if !empty {
		return nil
	}
	paths, err := store.TrackedLocalPaths(ctx)
	if err != nil {
		// Without the rows an empty root cannot be trusted.
		return fmt.Errorf("%w: %q is empty: %w", errRootUnavailable, root, err)
	}
	cleanRoot := filepath.Clean(root)
	for _, p := range paths {
		if underRoot(cleanRoot, p) {
			return fmt.Errorf("%w: %q is empty but queue.db has local copies under it", errRootUnavailable, root)
		}
	}
	return nil
}

func isEmptyDir(dir string) (bool, error) {
	f, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Readdirnames(1); errors.Is(err, io.EOF) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	return false, nil
}

// dropReturned re-checks each item's path and returns those still gone. An
// item whose file is back has its deleted mark cleared; one whose path cannot
// be checked keeps its mark but is left out.
func dropReturned(ctx context.Context, store *queue.Store, items []Item) (gone, unknown []Item, err error) {
	for _, it := range items {
		switch _, serr := os.Lstat(it.LocalPath); {
		case serr == nil:
			if err := store.ClearLocalCopyDeleted(ctx, it.rowUUID); err != nil {
				return nil, nil, err
			}
		case errors.Is(serr, fs.ErrNotExist):
			gone = append(gone, it)
		default:
			unknown = append(unknown, it)
		}
	}
	return gone, unknown, nil
}
