package localdelete

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/ostrash"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// removalPageSize is how many pending removals one fetch asks for.
const removalPageSize = 100

// maxRemovalPages bounds one pass so a server that keeps returning pages
// cannot hold it in a loop.
const maxRemovalPages = 50

// RemovalClient is the slice of *branchdam.Client RemoveTrashed uses.
type RemovalClient interface {
	ListRemovals(ctx context.Context, cursor string, limit int) (branchdam.RemovalsResponse, error)
	AckRemovals(ctx context.Context, results []branchdam.RemovalResult) error
}

// RemovalResult tallies one RemoveTrashed pass.
type RemovalResult struct {
	Removed      int
	KeptModified int
	NotFound     int
	Declined     int
}

// Total is the number of removals handled (acked).
func (r RemovalResult) Total() int { return r.Removed + r.KeptModified + r.NotFound + r.Declined }

// Trasher moves a file to the OS trash; ostrash.Move in production.
type Trasher func(path string) error

// RemoveTrashed handles the removals the server queued after an
// "everywhere" trash. Scope is the agent's Tier-1 scratch only: a queue.db
// row's local copy under editRoot, never anything else.
//
//   - unchanged (size and mtime still equal the recorded ones) and proven to
//     exist elsewhere: moved to the OS trash (deleted if the trash is
//     unavailable), acked "removed";
//   - changed since ingest: kept, acked "kept_modified";
//   - unchanged, but not proven to exist elsewhere (see missingProof): kept
//     and not acked, so the removal stays queued for a later pass;
//   - no row, no file, or no editRoot configured: acked "not_found";
//   - not a regular file, or resolving (symlinks included) outside
//     editRoot: untouched, acked "declined".
//
// When editRoot is configured but unavailable (an unmounted SSD, including an
// empty mount point; see checkRoot) nothing is acked: the removals stay queued
// server-side for a later pass.
// trash may be nil (ostrash.Move).
func RemoveTrashed(ctx context.Context, client RemovalClient, store *queue.Store, editRoot string, trash Trasher) (RemovalResult, error) {
	if trash == nil {
		trash = ostrash.Move
	}
	var res RemovalResult
	resolvedRoot := ""
	if editRoot != "" {
		r, err := filepath.EvalSymlinks(editRoot)
		if err != nil {
			return res, fmt.Errorf("localdelete: edit root %q is not available, removals stay queued: %w", editRoot, err)
		}
		if err := checkRoot(ctx, store, editRoot); err != nil {
			return res, fmt.Errorf("removals stay queued: %w", err)
		}
		resolvedRoot = r
	}
	cursor := ""
	for pg := 0; pg < maxRemovalPages; pg++ {
		page, err := client.ListRemovals(ctx, cursor, removalPageSize)
		if err != nil {
			return res, fmt.Errorf("localdelete: list removals: %w", err)
		}
		items := page.Items
		if len(items) == 0 {
			return res, nil
		}
		var acks []branchdam.RemovalResult
		var got RemovalResult
		for _, it := range items {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			out, ok := removeOne(ctx, store, editRoot, resolvedRoot, it, trash)
			if !ok {
				continue // could not decide (error): left queued for the next pass
			}
			acks = append(acks, branchdam.RemovalResult{ID: it.ID, Result: out})
			switch out {
			case branchdam.RemovalRemoved:
				got.Removed++
			case branchdam.RemovalKeptModified:
				got.KeptModified++
			case branchdam.RemovalDeclined:
				got.Declined++
			default:
				got.NotFound++
			}
		}
		if len(acks) > 0 {
			if err := client.AckRemovals(ctx, acks); err != nil {
				// The files are gone already; the server re-lists these and the
				// next pass acks them not_found. Do not count them as acked.
				return res, fmt.Errorf("localdelete: ack removals: %w", err)
			}
			res.Removed += got.Removed
			res.KeptModified += got.KeptModified
			res.NotFound += got.NotFound
			res.Declined += got.Declined
		}
		// Undecided removals stay queued server-side; the cursor moves past
		// them so this pass does not refetch them.
		if page.NextCursor == "" || page.NextCursor == cursor {
			return res, nil
		}
		cursor = page.NextCursor
	}
	return res, nil
}

// heldLogged remembers which rows have had their held removal logged: every
// pass refetches a held removal, and one line per row and process is enough.
var heldLogged sync.Map // queue row node_uuid -> struct{}

// missingProof names what stops rec's local copy from being removed, or ""
// when the bytes are known to exist elsewhere: an offline or online row's
// archive copy is DONE, an upload row's upload is DONE. A row that never had
// that step (SKIPPED, or an origin this version does not know) has no proof
// either, so its copy is kept and its removal is never acked.
func missingProof(rec queue.Record) string {
	switch rec.Origin {
	case queue.OriginOffline, queue.OriginOnline:
		if rec.ArchiveCopyStatus != queue.StatusDone {
			return "archive copy is " + rec.ArchiveCopyStatus
		}
	case queue.OriginUpload:
		if rec.UploadStatus != queue.StatusDone {
			return "upload is " + rec.UploadStatus
		}
	default:
		return "unknown row origin " + rec.Origin
	}
	return ""
}

// removeOne decides one removal. ok is false when it could not be decided
// (nothing is acked and the copy is left as it was).
func removeOne(ctx context.Context, store *queue.Store, editRoot, resolvedRoot string, it branchdam.Removal, trash Trasher) (result string, ok bool) {
	if resolvedRoot == "" || it.NodeUUID == "" {
		return branchdam.RemovalNotFound, true
	}
	rec, found, err := store.ByServerKnownUUID(ctx, it.NodeUUID)
	if err != nil {
		slog.Warn("removals: queue lookup failed", "nodeUuid", it.NodeUUID, "err", err)
		return "", false
	}
	if !found || rec.LocalPath == "" {
		return branchdam.RemovalNotFound, true
	}
	path := rec.LocalPath
	// Lstat: a symlink at the path itself is never followed or removed.
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		// The volume may have gone since the pass started (see checkRoot).
		if cerr := checkRoot(ctx, store, editRoot); cerr != nil {
			slog.Warn("removals: stays queued", "nodeUuid", it.NodeUUID, "err", cerr)
			return "", false
		}
		// Already gone: the server has trashed the node, so the deletion
		// must not be reported back to it.
		if merr := store.MarkLocalCopyAgentRemoved(ctx, rec.NodeUUID); merr != nil {
			slog.Warn("removals: mark gone copy", "nodeUuid", it.NodeUUID, "err", merr)
		}
		return branchdam.RemovalNotFound, true
	}
	if err != nil {
		slog.Warn("removals: stat failed", "path", path, "err", err)
		return "", false
	}
	if !info.Mode().IsRegular() {
		return branchdam.RemovalDeclined, true
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		slog.Warn("removals: resolve failed", "path", path, "err", err)
		return "", false
	}
	if !strictlyUnder(resolvedRoot, resolved) {
		slog.Warn("removals: local copy resolves outside the edit root; not touching it", "path", path)
		return branchdam.RemovalDeclined, true
	}
	if info.Size() != rec.SizeBytes || info.ModTime().Unix() != rec.MtimeUnix {
		return branchdam.RemovalKeptModified, true
	}
	// The server's trash may not hold the bytes (it never received them), so
	// this can be the only copy. Not acked: the drain keeps working on the
	// row and a later pass removes the copy.
	if step := missingProof(rec); step != "" {
		if _, logged := heldLogged.LoadOrStore(rec.NodeUUID, struct{}{}); !logged {
			slog.Warn("removals: keeping the local copy, it may be the only one; the removal stays queued", "path", path, "nodeUuid", it.NodeUUID, "pending", step)
		}
		return "", false
	}
	// Mark first so the deleted-copy sweep never reports this as the user's.
	if err := store.MarkLocalCopyAgentRemoved(ctx, rec.NodeUUID); err != nil {
		slog.Warn("removals: mark copy agent-removed", "nodeUuid", it.NodeUUID, "err", err)
		return "", false
	}
	if err := trash(resolved); err != nil {
		slog.Info("removals: OS trash failed, deleting the copy instead", "path", path, "err", err)
		if err := os.Remove(resolved); err != nil && !errors.Is(err, fs.ErrNotExist) {
			_ = store.ClearLocalCopyAgentRemoved(ctx, rec.NodeUUID)
			slog.Warn("removals: delete failed", "path", path, "err", err)
			return "", false
		}
	}
	return branchdam.RemovalRemoved, true
}

// strictlyUnder reports whether path (already symlink-resolved) lies inside
// root (also resolved), and is not root itself.
func strictlyUnder(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
