package ingest

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
)

// placeLocalTemp renames the offline temp copy tmp to final. It succeeds
// when someone else (FinishPlacement, or a resumed ingest) already did.
func placeLocalTemp(tmp, final string) error {
	err := renameNoClobber(tmp, final)
	if err == nil {
		return nil
	}
	if _, terr := os.Lstat(tmp); errors.Is(terr, fs.ErrNotExist) {
		if _, ferr := os.Lstat(final); ferr == nil {
			return nil
		}
	}
	return err
}

// FinishPlacement is called for a queued offline copy found missing at
// localPath, and reports whether it is nevertheless not a deletion: its temp
// copy is still there (it is renamed into place when it verifies against the
// queued size and BLAKE3, and left alone otherwise), or it was placed
// meanwhile.
func FinishPlacement(ctx context.Context, localPath, fullHash string, size int64) bool {
	tmp := localTempName(localPath)
	info, err := os.Lstat(tmp)
	if errors.Is(err, fs.ErrNotExist) {
		// No temp copy: look again, in case it was renamed just now.
		_, err = os.Lstat(localPath)
		return !errors.Is(err, fs.ErrNotExist)
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		slog.Warn("ingest: a queued local copy is still under its temp name and cannot be placed", "path", localPath, "temp", tmp, "err", err)
		return true
	}
	vr, err := Verify(tmp, fullHash, WithContext(ctx))
	if err != nil || !vr.Verified {
		slog.Warn("ingest: a queued local copy's temp file does not verify; leaving it", "path", localPath, "temp", tmp, "err", err)
		return true
	}
	if err := placeLocalTemp(tmp, localPath); err != nil {
		slog.Warn("ingest: could not finish placing a queued local copy", "path", localPath, "temp", tmp, "err", err)
		return true
	}
	slog.Info("ingest: finished placing a local copy an interrupted run left under its temp name", "path", localPath)
	return true
}
