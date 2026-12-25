package luminar

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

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

// snapshotPostTimeout bounds reading the annotations, and posting a snapshot,
// after the pass deadline already expired (the partial snapshot still goes out,
// as complete=false).
const snapshotPostTimeout = 30 * time.Second

// ResolvedCache remembers, across passes, which file already resolved to which
// node UUID, so a pass cut short by the content-hash budget or the pass
// timeout resumes on the next pass with the images it has not resolved yet
// instead of hashing the same files again. Entries are keyed on path, size and
// mtime, so a changed file is looked up afresh. Only successful resolutions
// are kept: a miss may just mean the budget ran out. Safe for concurrent use;
// the zero value is ready.
type ResolvedCache struct {
	mu      sync.Mutex
	entries map[string]string
}

func resolvedKey(p string) (string, bool) {
	info, err := os.Lstat(p)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	return fmt.Sprintf("%s|%d|%d", p, info.Size(), info.ModTime().UnixNano()), true
}

func (c *ResolvedCache) get(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	uuid, ok := c.entries[key]
	return uuid, ok
}

func (c *ResolvedCache) replace(entries map[string]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = entries
}

// syncSnapshot reads every image's annotations, resolves each candidate to a
// node UUID and posts the snapshot. A candidate is a non-trashed image with
// something to say: a rating, a pick or reject, a colour label, or an edit
// (see readEdit; an edit date alone does not make one). Images with nothing
// set are neither resolved (no hashing spent on them) nor sent, and a trashed
// image is neither (its annotation is meaningless once trashed, and a complete
// snapshot removes it).
//
// Complete is true only when every candidate was resolved, so a pass cut short
// by the hash budget, a failed lookup or the pass timeout never makes the
// server drop the annotation of an image it did not look at. The images that
// did resolve are remembered in s.Resolved for the next pass.
func (s *Syncer) syncSnapshot(ctx context.Context, poster SnapshotPoster, stats *Stats) error {
	// The pass deadline may already have expired during the edge pairs, so
	// the catalog read gets its own bound.
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	readCtx, cancelRead := context.WithTimeout(context.WithoutCancel(ctx), snapshotPostTimeout)
	defer cancelRead()
	anns, err := s.Catalog.Annotations(readCtx)
	if err != nil {
		return err
	}

	complete := true
	seen := make(map[string]bool, len(anns))
	kept := map[string]string{}
	var items []branchdam.CatalogSnapshotItem
	for _, a := range anns {
		if a.Trashed || !a.HasAnnotation() {
			continue
		}
		// After the deadline the loop goes on: images resolved by an
		// earlier pass still go out, and the rest count as unresolved.
		if err := ctx.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		// An edit date alone is not an edit: a history row can be a no-op
		// or a plain rotation. A photo with nothing else to say is left
		// out, so a complete snapshot removes what was reported before.
		var edit *branchdam.CatalogSnapshotEdit
		if a.EditedAt > 0 {
			if kind, tools := readEdit(s.CatalogPath, a.HistoryGUID); kind != editNone {
				edit = &branchdam.CatalogSnapshotEdit{EditedAt: a.EditedAt, Tools: tools}
			}
		}
		if a.Rating == 0 && a.Pick == "" && a.ColorLabel == "" && edit == nil {
			continue
		}
		stats.SnapshotImages++
		if a.Rating > 0 {
			stats.SnapshotRated++
		}
		switch a.Pick {
		case "pick":
			stats.SnapshotPicks++
		case "reject":
			stats.SnapshotRejects++
		}
		if edit != nil {
			stats.SnapshotEdited++
		}
		if a.ColorLabel != "" {
			stats.SnapshotLabelled++
		}
		p, ok := a.FullPath()
		if !ok {
			complete = false
			stats.SnapshotUnresolved++
			continue
		}
		var uuid string
		key, keyOK := resolvedKey(p)
		if keyOK && s.Resolved != nil {
			uuid, ok = s.Resolved.get(key)
		} else {
			ok = false
		}
		if !ok {
			var rerr error
			uuid, ok, rerr = s.Index.Resolve(p)
			if rerr != nil {
				if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return fmt.Errorf("luminar: resolve %q for the catalog snapshot: %w", p, rerr)
				}
				// The pass timeout cut the lookup short.
				ok = false
			}
		}
		if !ok {
			complete = false
			stats.SnapshotUnresolved++
			continue
		}
		stats.SnapshotResolved++
		if keyOK {
			kept[key] = uuid
		}
		if seen[uuid] {
			continue
		}
		seen[uuid] = true
		item := branchdam.CatalogSnapshotItem{
			NodeUUID:   uuid,
			Rating:     a.Rating,
			Pick:       a.Pick,
			ColorLabel: a.ColorLabel,
			Edit:       edit,
		}
		items = append(items, item)
	}
	if s.Resolved != nil {
		s.Resolved.replace(kept)
	}
	truncated := errors.Is(ctx.Err(), context.DeadlineExceeded)
	if truncated {
		complete = false
		s.logger().Warn("luminar-sync: pass timeout reached while resolving catalog images; sending a partial snapshot, the rest resumes on the next pass",
			"resolved", stats.SnapshotResolved, "unresolved", stats.SnapshotUnresolved)
	}
	// The server caps one request; a catalog over the cap goes as
	// incomplete batches, since a complete snapshot must be one request.
	chunked := len(items) > maxSnapshotItems
	if chunked {
		complete = false
		s.logger().Info("luminar-sync: catalog snapshot exceeds the per-request cap; sending incomplete batches, removals are skipped for this catalog",
			"items", len(items), "cap", maxSnapshotItems)
	}
	stats.SnapshotItems = len(items)
	stats.SnapshotComplete = complete

	// The pass context may have expired; the partial snapshot is still
	// worth one bounded post.
	if truncated {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), snapshotPostTimeout)
		defer cancel()
	}

	ref := branchdam.CatalogRef{App: branchdam.CatalogAppLuminarNeo, Key: CatalogKey(s.CatalogPath)}
	if !complete {
		s.logger().Info("luminar-sync: catalog snapshot is partial, nothing will be removed server-side",
			"images", stats.SnapshotImages, "unresolved", stats.SnapshotUnresolved)
	}
	if s.DryRun {
		s.logger().Info("luminar-sync: (dry run) would post catalog snapshot",
			"images", stats.SnapshotImages, "rated", stats.SnapshotRated, "picks", stats.SnapshotPicks,
			"rejects", stats.SnapshotRejects, "edited", stats.SnapshotEdited, "labelled", stats.SnapshotLabelled,
			"resolved", stats.SnapshotResolved, "unresolved", stats.SnapshotUnresolved,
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
