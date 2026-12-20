// Package prune implements the logic behind `branchdam-agent prune`
// (branchdam#230-adjacent -- see internal/config.PruneConfig's doc comment
// for exactly what this does and does not cover; it is NOT real Tier-1
// LOCAL_SCRATCH/NLE-cache pruning, which stays architecturally blocked).
// Extracted from cmd/branchdam-agent/prune.go as a pure move (no behavior
// change) -- cmd/branchdam-agent/prune.go keeps only flag parsing and the
// config/queue/client wiring `prune`'s CLI surface needs.
package prune

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// defaultMinAgeHours is applied when Prune.Enabled is true and
// Prune.MinAgeHours is left at its zero value -- config.Load applies no
// defaulting of its own (see IngestConfig.PollIntervalSecs' identical
// pattern), so this lives at the point of use.
const defaultMinAgeHours = 24

// EffectiveMinAgeHours resolves a configured prune.minAgeHours to the
// grace period Pass actually applies: the value itself, or
// defaultMinAgeHours when it is <= 0. The Settings window states this
// resolved value in its "turn prune on" confirmation.
func EffectiveMinAgeHours(configured int) int {
	if configured <= 0 {
		return defaultMinAgeHours
	}
	return configured
}

// nodeStatusBatchSize chunks NodeUUID lookups to stay under the server's
// own per-request cap (branchDAM's agentNodeStatusMaxUUIDs: 400 now, 200
// on older servers, so 200 works against both).
const nodeStatusBatchSize = 200

// Stats is one pass's accounting -- printed in full (PrintReport) so a
// skip is always visible and attributable, never silently dropped.
type Stats struct {
	Evaluated           int
	Pruned              int
	FreedBytes          int64
	SkippedSidecar      int
	SkippedOnlineIngest int
	// SkippedUploadIngest counts queued upload-mode rows (queue.OriginUpload):
	// their local copy is waiting for -- or just went through -- Drain's
	// upload and was never an offline ingest's to prune.
	SkippedUploadIngest int
	SkippedAlreadyGone  int
	SkippedTooYoung     int
	SkippedNotVerified  int
	// SkippedNoServerHash: node-status reported the node verified but sent
	// neither fullHash nor ingestFullHash (a branchDAM server older than #538), so the local copy's
	// hash can't be compared and it is kept.
	SkippedNoServerHash int
	// SkippedHashMismatch: node-status's fullHash differs from the hash
	// queue.db recorded for the file at ingest. The archived master is not
	// provably this file, so it is kept.
	SkippedHashMismatch int
	// SkippedNoLocalHash: queue.db recorded no hash for the file at
	// ingest, so there is nothing to compare the server's with and it is
	// kept. A local ledger gap, not something a server upgrade fixes.
	SkippedNoLocalHash       int
	SkippedFileChanged       int
	SkippedOutsideRoot       int
	SkippedUnexpectedSymlink int
	Errors                   int
}

// Pass implements one prune pass end to end. Deliberately narrow in scope:
// only offline-ingested queue.db rows are ever considered. Online `ingest`
// also records a row per file (queue.OriginOnline, so a failed
// registration is retried), but its local edit copies have never been
// prune's to delete, and still aren't. A file is deleted only when
// node-status reports its node found, live (ACTIVE/HIDDEN), a
// TIER3_MASTER_ARCHIVE and verified, AND the fullHash it returns (or its
// ingestFullHash, once the server rewrote the file in place) equals
// the BLAKE3 hash queue.db recorded for this file at ingest: "verified"
// alone only says the server holds *a* 64-hex hash for the node, not that
// it is this file's. The comparison proves only that the server's record
// for the node still matches this agent's ledger (it catches a reused
// UUID or a node whose hash diverged). It does not prove the archived
// bytes: for an offline-ingested node the server's full_hash is the one
// this agent sent in EVENT_NODE_CREATED. That half rests on "verified",
// which on branchDAM with full_hash provenance (#505) requires the server
// to have hashed the master itself. A server that omits both fullHash and ingestFullHash (older than branchDAM
// #538) gets nothing deleted; those files are counted
// (SkippedNoServerHash) and reported. Two further local safety checks
// then run before any deletion, neither of which trusts the server
// response:
//
//  1. A containment check (filepath.EvalSymlinks on both LocalEditRoot and
//     the candidate path) refuses to touch anything that doesn't resolve
//     under LocalEditRoot -- this agent has no storage.Guard equivalent, so
//     this check *is* that safety net, hand-rolled.
//  2. A TOCTOU re-stat compares the file's current size/mtime against what
//     was recorded at ingest time (Record.SizeBytes/MtimeUnix), mirroring
//     branchDAM's own ErrFileChangedSincePlan. This depends on
//     ingestFileOffline's os.Chtimes call making the local copy's mtime
//     equal to the source's mtime at ingest time -- if that call is ever
//     removed, this check silently stops catching anything.
func Pass(ctx context.Context, w io.Writer, client *branchdam.Client, store *queue.Store, cfg config.Config, now time.Time, dryRun bool) (Stats, error) {
	var stats Stats

	minAgeHours := EffectiveMinAgeHours(cfg.Prune.MinAgeHours)
	minAgeSecs := int64(minAgeHours) * 3600

	resolvedRoot, err := filepath.EvalSymlinks(cfg.Ingest.LocalEditRoot)
	if err != nil {
		return stats, fmt.Errorf("resolve ingest.localEditRoot %q: %w", cfg.Ingest.LocalEditRoot, err)
	}

	rows, err := store.All(ctx)
	if err != nil {
		return stats, fmt.Errorf("list queue rows: %w", err)
	}

	type candidate struct {
		rec queue.Record
	}
	var candidates []candidate

	for _, r := range rows {
		// Only OFFLINE rows are ever prunable (an allowlist, so a future
		// origin is kept until someone decides otherwise). An UPLOAD row's
		// local copy is the only copy off the card until its upload is
		// confirmed, and it is never an offline ingest's to delete after.
		if r.Origin == queue.OriginUpload {
			stats.SkippedUploadIngest++
			continue
		}
		// Done() is also true for a row whose archive copy FAILED
		// terminally -- that local file may be the only copy outside the
		// card, so only a row whose archive copy actually completed is
		// ever a candidate (node-status is checked on top of this).
		if !r.Done() || r.ArchiveCopyStatus != queue.StatusDone {
			continue
		}
		// Sidecars (.xmp/.srt) never get their own EVENT_NODE_CREATED (see
		// ingestFileOffline's doc comment) -- their NodeUUID never
		// corresponds to a media_nodes row, so node-status would report
		// Found=false forever. Skip them rather than waste a lookup that
		// can never succeed.
		if r.Kind != queue.KindMedia {
			stats.SkippedSidecar++
			continue
		}
		if r.Origin != queue.OriginOffline {
			if r.Origin == queue.OriginOnline {
				stats.SkippedOnlineIngest++
			}
			continue
		}
		stats.Evaluated++

		info, err := os.Lstat(r.LocalPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				stats.SkippedAlreadyGone++
				continue
			}
			stats.Errors++
			_, _ = fmt.Fprintf(w, "[ERROR] stat %s: %v\n", r.LocalPath, err)
			continue
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			stats.SkippedUnexpectedSymlink++
			_, _ = fmt.Fprintf(w, "[SKIP] %s: unexpected symlink at a normal ingest path, refusing to touch\n", r.LocalPath)
			continue
		}
		if now.Unix()-r.MtimeUnix < minAgeSecs {
			stats.SkippedTooYoung++
			continue
		}
		candidates = append(candidates, candidate{rec: r})
	}

	// Batch NodeUUID lookups, chunked to the server's cap.
	statusByUUID := make(map[string]branchdam.NodeStatusEntry, len(candidates))
	for start := 0; start < len(candidates); start += nodeStatusBatchSize {
		end := start + nodeStatusBatchSize
		if end > len(candidates) {
			end = len(candidates)
		}
		uuids := make([]string, 0, end-start)
		for _, c := range candidates[start:end] {
			uuids = append(uuids, c.rec.NodeUUID)
		}
		resp, err := client.NodeStatus(ctx, branchdam.NodeStatusRequest{NodeUUIDs: uuids})
		if err != nil {
			return stats, fmt.Errorf("node-status batch [%d:%d]: %w", start, end, err)
		}
		for _, s := range resp.Statuses {
			statusByUUID[s.NodeUUID] = s
		}
	}

	for _, c := range candidates {
		s, ok := statusByUUID[c.rec.NodeUUID]
		eligible := ok && s.Found && s.Verified && s.Tier == "TIER3_MASTER_ARCHIVE" &&
			(s.LifecycleState == "ACTIVE" || s.LifecycleState == "HIDDEN")
		if !eligible {
			stats.SkippedNotVerified++
			continue
		}
		if s.FullHash == "" && s.IngestFullHash == "" {
			stats.SkippedNoServerHash++
			_, _ = fmt.Fprintf(w, "[SKIP] %s: server returned neither fullHash nor ingestFullHash for the archived master (branchDAM older than #538?), cannot compare hashes, keeping it\n", c.rec.LocalPath)
			continue
		}
		if c.rec.FullHash == "" {
			stats.SkippedNoLocalHash++
			_, _ = fmt.Fprintf(w, "[SKIP] %s: queue.db recorded no hash for this file at ingest, cannot compare it with the archived master's, keeping it\n", c.rec.LocalPath)
			continue
		}
		// Either server hash qualifies: fullHash is the node's current hash,
		// ingestFullHash the bytes as ingested (the only one left to match
		// once the server rewrote the file in place).
		if !strings.EqualFold(s.FullHash, c.rec.FullHash) && !strings.EqualFold(s.IngestFullHash, c.rec.FullHash) {
			stats.SkippedHashMismatch++
			_, _ = fmt.Fprintf(w, "[SKIP] %s: archived master's fullHash %q (ingestFullHash %q) does not match the hash recorded at ingest %q, keeping it\n", c.rec.LocalPath, s.FullHash, s.IngestFullHash, c.rec.FullHash)
			continue
		}

		within, err := withinRoot(resolvedRoot, c.rec.LocalPath)
		if err != nil || !within {
			stats.SkippedOutsideRoot++
			_, _ = fmt.Fprintf(w, "[SKIP] %s: does not resolve under ingest.localEditRoot %q, refusing to delete\n", c.rec.LocalPath, cfg.Ingest.LocalEditRoot)
			continue
		}

		// TOCTOU re-check: re-stat immediately before deleting, since the
		// node-status round trip took real time.
		fresh, err := os.Lstat(c.rec.LocalPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				stats.SkippedAlreadyGone++
				continue
			}
			stats.Errors++
			_, _ = fmt.Fprintf(w, "[ERROR] re-stat %s: %v\n", c.rec.LocalPath, err)
			continue
		}
		if fresh.Size() != c.rec.SizeBytes || fresh.ModTime().Unix() != c.rec.MtimeUnix {
			stats.SkippedFileChanged++
			_, _ = fmt.Fprintf(w, "[SKIP] %s: changed since it was queued (size/mtime mismatch), refusing to delete\n", c.rec.LocalPath)
			continue
		}

		if dryRun {
			stats.Pruned++
			stats.FreedBytes += c.rec.SizeBytes
			_, _ = fmt.Fprintf(w, "[DRY-RUN] would prune %s (%d bytes)\n", c.rec.LocalPath, c.rec.SizeBytes)
			continue
		}
		// Mark the copy as the agent's own removal BEFORE deleting it, so
		// the local-deletion sweep never reports it to the server as the
		// user's. If the mark fails the file stays.
		if err := store.MarkLocalCopyAgentRemoved(ctx, c.rec.NodeUUID); err != nil {
			stats.Errors++
			_, _ = fmt.Fprintf(w, "[ERROR] mark %s as agent-removed: %v\n", c.rec.LocalPath, err)
			continue
		}
		if err := os.Remove(c.rec.LocalPath); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				_ = store.ClearLocalCopyAgentRemoved(ctx, c.rec.NodeUUID)
			}
			stats.Errors++
			_, _ = fmt.Fprintf(w, "[ERROR] remove %s: %v\n", c.rec.LocalPath, err)
			continue
		}
		stats.Pruned++
		stats.FreedBytes += c.rec.SizeBytes
		_, _ = fmt.Fprintf(w, "[PRUNED] %s (%d bytes)\n", c.rec.LocalPath, c.rec.SizeBytes)
	}

	// The tray discards w, so the hash skips are also logged: a pass that
	// silently frees nothing (old server), finds a master that is not this
	// file (mismatch) or has no hash of its own to compare must be visible
	// in agent.log too.
	if stats.SkippedNoServerHash > 0 {
		slog.Warn("prune: server returned neither fullHash nor ingestFullHash in node-status (branchDAM older than #538?); kept files whose hash could not be compared",
			"count", stats.SkippedNoServerHash)
	}
	if stats.SkippedHashMismatch > 0 {
		slog.Warn("prune: archived master's fullHash differs from the hash recorded at ingest; kept those files",
			"count", stats.SkippedHashMismatch)
	}
	if stats.SkippedNoLocalHash > 0 {
		slog.Warn("prune: queue.db recorded no hash at ingest for some files; kept them, nothing to compare",
			"count", stats.SkippedNoLocalHash)
	}

	return stats, nil
}

// withinRoot reports whether path resolves (after following symlinks) to
// somewhere under resolvedRoot (already itself resolved by the caller).
// Deliberately not a lexical filepath.Rel/HasPrefix check on the raw
// strings -- that would miss a symlink inside LocalEditRoot pointing
// outside it, which is exactly why storage.Guard.CheckWrite canonicalizes
// first on the server side (and internal/ingest/naming_test.go's own
// TestRenderPathTraversalSequenceNotStripped documents that a rendered path
// segment can carry an unstripped ".." through to here).
func withinRoot(resolvedRoot, path string) (bool, error) {
	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false, err
	}
	rel, err := filepath.Rel(resolvedRoot, resolvedPath)
	if err != nil {
		return false, err
	}
	if rel == "." {
		return false, nil // the root itself is never a prunable file
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false, nil
	}
	return true, nil
}

// PrintReport writes s to w in the same fixed, readable format `prune` has
// always used.
func PrintReport(w io.Writer, s Stats, dryRun bool) {
	if dryRun {
		_, _ = fmt.Fprintln(w, "branchdam-agent prune (DRY RUN -- nothing deleted)")
	} else {
		_, _ = fmt.Fprintln(w, "branchdam-agent prune")
	}
	_, _ = fmt.Fprintf(w, "  evaluated: %d, pruned: %d, freed: %d bytes\n", s.Evaluated, s.Pruned, s.FreedBytes)
	_, _ = fmt.Fprintf(w, "  skipped: sidecar=%d online-ingest=%d upload-ingest=%d already-gone=%d too-young=%d not-verified=%d no-server-hash=%d hash-mismatch=%d no-local-hash=%d file-changed=%d outside-root=%d unexpected-symlink=%d\n",
		s.SkippedSidecar, s.SkippedOnlineIngest, s.SkippedUploadIngest, s.SkippedAlreadyGone, s.SkippedTooYoung, s.SkippedNotVerified, s.SkippedNoServerHash, s.SkippedHashMismatch, s.SkippedNoLocalHash, s.SkippedFileChanged, s.SkippedOutsideRoot, s.SkippedUnexpectedSymlink)
	if s.SkippedNoServerHash > 0 {
		_, _ = fmt.Fprintln(w, "  note: the server returned neither fullHash nor ingestFullHash in node-status, so nothing it reported could be hash-checked; upgrade branchDAM to prune these files")
	}
	if s.SkippedHashMismatch > 0 {
		_, _ = fmt.Fprintln(w, "  note: hash-mismatch files differ from the archived master their node points at; check that node in branchDAM before removing them by hand")
	}
	if s.SkippedNoLocalHash > 0 {
		_, _ = fmt.Fprintln(w, "  note: no-local-hash files have no hash in queue.db from ingest, so prune cannot vouch for them; a server upgrade does not change that")
	}
	if s.Errors > 0 {
		_, _ = fmt.Fprintf(w, "  errors: %d -- see [ERROR] lines above\n", s.Errors)
	}
}
