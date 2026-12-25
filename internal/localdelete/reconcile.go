package localdelete

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"

	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// Reconcile ends the MOVING mark on rows a crash left mid-move, so a later
// deletion of those copies is reported again. stale must have been read
// (queue.Store.MovingLocalCopies) before this process started moving files.
// A row whose copy is at its local_path, or back at the path it was moving
// from, is released pointing there; one with the copy at neither is released
// for Detect to report. It returns the rows to try again later: those whose
// paths could not be checked, including while root is unavailable. A row
// with no recorded from-path and no file stays MOVING for good.
func Reconcile(ctx context.Context, store *queue.Store, root string, stale []queue.MovingCopy) []queue.MovingCopy {
	var left []queue.MovingCopy
	for _, m := range stale {
		at, ok := movedCopyAt(root, m)
		if !ok {
			if m.FromPath != "" {
				left = append(left, m)
			}
			continue
		}
		if err := store.FinishLocalMove(ctx, m.NodeUUID, at); err != nil {
			slog.Warn("local deletions: could not release an interrupted move", "node", m.NodeUUID, "err", err)
			left = append(left, m)
		}
	}
	return left
}

// movedCopyAt is the path a stale row should name; ok is false when that
// cannot be decided now.
func movedCopyAt(root string, m queue.MovingCopy) (string, bool) {
	_, err := os.Lstat(m.LocalPath)
	if err == nil {
		return m.LocalPath, true
	}
	if !errors.Is(err, fs.ErrNotExist) || m.FromPath == "" {
		return "", false
	}
	_, err = os.Lstat(m.FromPath)
	if err == nil {
		return m.FromPath, true
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	// Both gone: only a deletion if the edit volume is there at all.
	if info, err := os.Stat(root); root == "" || err != nil || !info.IsDir() {
		return "", false
	}
	return m.LocalPath, true
}
