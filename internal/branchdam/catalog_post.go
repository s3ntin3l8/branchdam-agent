package branchdam

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// CatalogSnapshotPoster is the part of *Client a catalog snapshot needs.
type CatalogSnapshotPoster interface {
	PostCatalogSnapshot(ctx context.Context, snapshot CatalogSnapshot) (*CatalogSnapshotResponse, error)
}

// CatalogKeyFor turns the string identifying a catalog on this device into a
// catalog.key: the first 32 hex characters of its SHA-256, so no path goes on
// the wire.
func CatalogKeyFor(identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:16])
}

// ChunkCatalogSnapshot splits items into requests of at most max. A catalog
// over the cap goes as incomplete batches, since a complete snapshot must be
// one request. No items is one empty chunk.
func ChunkCatalogSnapshot(items []CatalogSnapshotItem, max int, complete bool) ([][]CatalogSnapshotItem, bool) {
	if len(items) <= max {
		return [][]CatalogSnapshotItem{items}, complete
	}
	var chunks [][]CatalogSnapshotItem
	for rest := items; len(rest) > 0; {
		n := min(len(rest), max)
		chunks = append(chunks, rest[:n])
		rest = rest[n:]
	}
	return chunks, false
}

// PostCatalogChunks posts the chunks in order and adds up the counts. Each
// post gets its own timeout, detached from ctx's deadline (see
// DetachDeadline). It stops at the first failure, returning the size of the
// refused chunk and the counts of those already applied.
func PostCatalogChunks(ctx context.Context, poster CatalogSnapshotPoster, ref CatalogRef, chunks [][]CatalogSnapshotItem, complete bool, timeout time.Duration) (total CatalogSnapshotResponse, failedItems int, err error) {
	for _, chunk := range chunks {
		postCtx, cancel := DetachDeadline(ctx, timeout)
		resp, err := poster.PostCatalogSnapshot(postCtx, CatalogSnapshot{Catalog: ref, Complete: complete, Items: chunk})
		cancel()
		if err != nil {
			return total, len(chunk), err
		}
		total.Applied += resp.Applied
		total.SkippedUnknownNode += resp.SkippedUnknownNode
		total.SkippedInvalid += resp.SkippedInvalid
		total.Removed += resp.Removed
	}
	return total, 0, nil
}
