package luminar

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// maxSnapshotItems is the per-request cap; a variable so a test can lower it.
var maxSnapshotItems = branchdam.MaxCatalogSnapshotItems

// SnapshotPoster is the part of *branchdam.Client a catalog snapshot needs.
// Syncer posts snapshots only when its Client also implements it, so a test
// fake that only attaches edges keeps working.
type SnapshotPoster interface {
	PostCatalogSnapshot(ctx context.Context, snapshot branchdam.CatalogSnapshot) (*branchdam.CatalogSnapshotResponse, error)
}

// CatalogKey is the stable catalog.key for a catalog file: the first 32 hex
// characters of the SHA-256 of its absolute, cleaned path. It identifies the
// catalog across runs without putting a path on the wire; moving the file
// starts a new catalog server-side.
func CatalogKey(catalogPath string) string {
	p := catalogPath
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	sum := sha256.Sum256([]byte(filepath.ToSlash(filepath.Clean(p))))
	return hex.EncodeToString(sum[:16])
}

// syncSnapshot reads every image's annotations, resolves each non-trashed
// image to a node UUID and posts one snapshot. Complete is true only when
// every non-trashed image resolved: a snapshot that missed an image must
// never make the server drop that image's annotation. Trashed images are not
// sent and do not count against completeness (their annotation is
// meaningless once trashed, and a complete snapshot removes it). An image
// with nothing set is resolved but not sent, so complete clears a stale one.
func (s *Syncer) syncSnapshot(ctx context.Context, poster SnapshotPoster, stats *Stats) error {
	anns, err := s.Catalog.Annotations(ctx)
	if err != nil {
		return err
	}

	complete := true
	seen := make(map[string]bool, len(anns))
	var items []branchdam.CatalogSnapshotItem
	for _, a := range anns {
		if err := ctx.Err(); err != nil {
			return err
		}
		if a.Trashed {
			continue
		}
		stats.SnapshotImages++
		p, ok := a.FullPath()
		if !ok {
			complete = false
			stats.SnapshotUnresolved++
			continue
		}
		uuid, found, err := s.Index.Resolve(p)
		if err != nil {
			return fmt.Errorf("luminar: resolve %q for the catalog snapshot: %w", p, err)
		}
		if !found {
			complete = false
			stats.SnapshotUnresolved++
			continue
		}
		if seen[uuid] || !a.HasAnnotation() {
			continue
		}
		seen[uuid] = true
		item := branchdam.CatalogSnapshotItem{
			NodeUUID:   uuid,
			Rating:     a.Rating,
			Pick:       a.Pick,
			ColorLabel: a.ColorLabel,
		}
		if a.EditedAt > 0 {
			item.Edit = &branchdam.CatalogSnapshotEdit{EditedAt: a.EditedAt}
		}
		items = append(items, item)
	}
	// The server caps one request; a catalog over the cap goes as
	// incomplete chunks, since a complete snapshot must be one request.
	chunked := len(items) > maxSnapshotItems
	if chunked {
		complete = false
	}
	stats.SnapshotItems = len(items)
	stats.SnapshotComplete = complete

	ref := branchdam.CatalogRef{App: branchdam.CatalogAppLuminarNeo, Key: CatalogKey(s.CatalogPath)}
	if !complete {
		s.logger().Info("luminar-sync: catalog snapshot is partial, nothing will be removed server-side",
			"images", stats.SnapshotImages, "unresolved", stats.SnapshotUnresolved)
	}
	if s.DryRun {
		s.logger().Info("luminar-sync: (dry run) would post catalog snapshot",
			"items", len(items), "complete", complete)
		return nil
	}

	chunks := [][]branchdam.CatalogSnapshotItem{items}
	if chunked {
		chunks = chunks[:0]
		for rest := items; len(rest) > 0; {
			n := min(len(rest), maxSnapshotItems)
			chunks = append(chunks, rest[:n])
			rest = rest[n:]
		}
	}
	for _, chunk := range chunks {
		resp, err := poster.PostCatalogSnapshot(ctx, branchdam.CatalogSnapshot{Catalog: ref, Complete: complete, Items: chunk})
		if err != nil {
			switch {
			case errors.Is(err, branchdam.ErrCatalogSnapshotUnsupported):
				// An older server: not an error of this pass.
				s.logger().Info("luminar-sync: server does not support catalog snapshots yet; skipped")
				return nil
			case errors.Is(err, branchdam.ErrCatalogSnapshotInvalid):
				s.logger().Error("luminar-sync: server refused the catalog snapshot as malformed (400); the server may not support this catalog.app", "err", err)
			case errors.Is(err, branchdam.ErrCatalogSnapshotTooLarge):
				s.logger().Error("luminar-sync: server refused the catalog snapshot as too large (413); nothing changed", "items", len(chunk), "err", err)
			default:
				s.logger().Error("luminar-sync: catalog snapshot failed", "err", err)
			}
			stats.Errors++
			return nil
		}
		stats.SnapshotApplied += resp.Applied
		stats.SnapshotSkippedUnknownNode += resp.SkippedUnknownNode
		stats.SnapshotSkippedInvalid += resp.SkippedInvalid
		stats.SnapshotRemoved += resp.Removed
	}
	s.logger().Info("luminar-sync: posted catalog snapshot",
		"complete", complete, "items", len(items), "applied", stats.SnapshotApplied,
		"skippedUnknownNode", stats.SnapshotSkippedUnknownNode,
		"skippedInvalid", stats.SnapshotSkippedInvalid, "removed", stats.SnapshotRemoved)
	return nil
}
