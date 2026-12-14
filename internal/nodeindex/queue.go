package nodeindex

import (
	"context"
	"os"
	"path/filepath"

	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// QueueLookup is the subset of *queue.Store that QueueResolver needs.
type QueueLookup interface {
	ByLocalPath(ctx context.Context, localPath string) (queue.Record, bool, error)
	BySourcePath(ctx context.Context, sourcePath string) (queue.Record, bool, error)
}

// QueueResolver resolves workstation paths from queue.db, checking local_path
// first and falling back to source_path. Only rows whose node creation or
// upload succeeded (and that have not failed) yield a nodeUUID.
type QueueResolver struct {
	ctx   context.Context
	store QueueLookup
}

// NewQueueResolver constructs a QueueResolver bound to ctx for the duration of
// a sync pass.
func NewQueueResolver(ctx context.Context, store QueueLookup) *QueueResolver {
	if ctx == nil {
		ctx = context.Background()
	}
	return &QueueResolver{ctx: ctx, store: store}
}

// Resolve looks up path by local_path first, then source_path.
// If the verbatim path misses, it retries with filepath.Clean(filepath.FromSlash(path))
// so forward-slash-joined catalog paths (e.g. Luminar on Windows) match native
// paths stored in queue.db.
func (q *QueueResolver) Resolve(path string) (string, bool, error) {
	if q == nil || q.store == nil || path == "" {
		return "", false, nil
	}
	candidates := []string{path}
	if norm := filepath.Clean(filepath.FromSlash(path)); norm != path {
		candidates = append(candidates, norm)
		if slash := filepath.ToSlash(norm); slash != path && slash != norm {
			candidates = append(candidates, slash)
		}
	}
	for _, p := range candidates {
		rec, ok, err := q.store.ByLocalPath(q.ctx, p)
		if err != nil {
			return "", false, err
		}
		if ok {
			if uuid, valid := resolvedNodeUUID(rec); valid {
				return uuid, true, nil
			}
		}
	}
	for _, p := range candidates {
		rec, ok, err := q.store.BySourcePath(q.ctx, p)
		if err != nil {
			return "", false, err
		}
		if ok {
			if uuid, valid := resolvedNodeUUID(rec); valid {
				// source_path is not unique (a reformatted card reuses DCIM
				// filenames); if the file is present locally with a different
				// size, skip this row so we don't link the wrong node.
				if rec.SizeBytes > 0 {
					if info, statErr := os.Lstat(p); statErr == nil && (!info.Mode().IsRegular() || info.Size() != rec.SizeBytes) {
						continue
					}
				}
				return uuid, true, nil
			}
		}
	}
	return "", false, nil
}

func resolvedNodeUUID(rec queue.Record) (string, bool) {
	if rec.Failed() {
		return "", false
	}
	if rec.Origin == queue.OriginUpload {
		if rec.UploadStatus == queue.StatusDone && rec.ServerNodeUUID != "" {
			return rec.ServerNodeUUID, true
		}
		return "", false
	}
	if rec.NodeCreatedStatus == queue.StatusSubmitted && rec.NodeUUID != "" {
		return rec.NodeUUID, true
	}
	return "", false
}
