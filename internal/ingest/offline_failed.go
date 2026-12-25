package ingest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// resumeRow finishes resuming the card file rec was queued from, according to
// the state of the row's steps. A row with a FAILED step is never a clean
// resume, since the card may hold the only good copy: it sets fr.Err, except
// for a local copy that changed before it was archived, which is replaced
// from the card.
func (e *Engine) resumeRow(ctx context.Context, srcPath string, srcInfo os.FileInfo, rec queue.Record, fr *OfflineFileResult) {
	switch {
	// Drain stores the error text only, so the cause is matched on it.
	case rec.ArchiveCopyStatus == queue.StatusFailed && strings.Contains(rec.ArchiveCopyLastError, ErrLocalCopyMismatch.Error()):
		path, vr, err := e.replaceLocalCopy(ctx, srcPath, srcInfo, rec)
		if err != nil {
			fr.Err = fmt.Errorf("resume: replace changed local copy %s: %w", rec.LocalPath, err)
			return
		}
		fr.LocalPath, fr.LocalVerify = path, vr
	case rec.Failed():
		fr.Err = fmt.Errorf("resume: %w", failedStepError(rec))
	default:
		if err := e.completeResumedLocalCopy(ctx, srcPath, srcInfo, rec); err != nil {
			fr.Err = fmt.Errorf("resume: restore local copy %s: %w", rec.LocalPath, err)
		}
	}
}

// failedStepError names rec's FAILED step and the error recorded for it.
func failedStepError(rec queue.Record) error {
	step, reason := "upload", rec.UploadLastError
	switch {
	case rec.ArchiveCopyStatus == queue.StatusFailed:
		step, reason = "archive copy", rec.ArchiveCopyLastError
	case rec.RebaseStatus == queue.StatusFailed:
		step, reason = "rebase", rec.RebaseLastError
	}
	return fmt.Errorf("the queued %s for this file FAILED: %s", step, reason)
}

// claimFailed returns an error when the row claiming localPath has a FAILED
// step. It covers a card that comes back under another source path, where the
// identical local copy would otherwise pass for "already ingested".
func (e *Engine) claimFailed(ctx context.Context, localPath string) error {
	rec, claimed, err := e.Queue.ByLocalPath(ctx, localPath)
	if err != nil {
		return fmt.Errorf("queue lookup by local path: %w", err)
	}
	if claimed && rec.Failed() {
		return failedStepError(rec)
	}
	return nil
}

// replaceLocalCopy copies the card file again under a free name beside
// rec.LocalPath, leaving whatever is there now untouched, and re-queues the
// row's archive copy from it. Unlike a first ingest, the file is put in place
// before the row is pointed at it: the row is already registered, so the
// deleted-copy sweep would report a path with nothing at it as a deletion. A
// crash in between leaves an unclaimed copy and the row still FAILED.
func (e *Engine) replaceLocalCopy(ctx context.Context, srcPath string, srcInfo os.FileInfo, rec queue.Record) (string, VerifyResult, error) {
	localPath, err := e.freeLocalName(ctx, rec.LocalPath)
	if err != nil {
		return "", VerifyResult{}, err
	}
	tmp := localTempName(localPath)
	_ = os.Remove(tmp) // the agent's own leftover from an interrupted attempt

	vr, err := e.recopyFromCard(ctx, srcPath, srcInfo, rec, localPath)
	if err != nil {
		return "", VerifyResult{}, err
	}
	if err := renameNoClobber(tmp, localPath); err != nil {
		_ = os.Remove(tmp)
		return "", VerifyResult{}, err
	}
	requeued, err := e.Queue.RequeueArchiveCopy(ctx, rec.NodeUUID, localPath)
	if err == nil && !requeued {
		err = errors.New("the queue row changed while the file was being copied; ingest the card again")
	}
	if err != nil {
		_ = os.Remove(localPath) // the copy made just above, which no row claims
		return "", VerifyResult{}, err
	}
	return localPath, vr, nil
}

// freeLocalName returns the first suffixed variant of localPath that nothing
// occupies and no queue row claims.
func (e *Engine) freeLocalName(ctx context.Context, localPath string) (string, error) {
	dir, base := filepath.Split(localPath)
	for counter := 2; counter <= maxCollisionSuffix; counter++ {
		candidate := filepath.Join(dir, SuffixedFilename(base, fmt.Sprintf("_%d", counter)))
		if _, err := os.Lstat(candidate); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("stat local destination candidate: %w", err)
		}
		_, claimed, err := e.Queue.ByLocalPath(ctx, candidate)
		if err != nil {
			return "", fmt.Errorf("queue lookup by local path: %w", err)
		}
		if !claimed {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("no free local name beside %s", localPath)
}
