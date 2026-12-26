package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// MinRebaseDwell is the minimum time Drain waits after EVENT_NODE_CREATED
// was accepted (202) before it will attempt POST /api/v1/agent/rebase for
// that same node. This closes a race that has nothing to do with the
// archive bytes: EVENT_NODE_CREATED is queued and applied asynchronously by
// branchDAM's own drainer (internal/agent.Drainer, polling every
// internal/agent.DefaultDrainInterval = 2s server-side, not importable
// cross-module hence the literal here), while /rebase is synchronous. If
// /rebase reaches the server before the Tier-0 create has been applied,
// handleAgentRebase's unknown-NodeUUID branch takes over: it inserts a
// brand new media_nodes row directly at the Tier-3 path with only the
// fields the rebase request body carries (fastHash, size, mtime -- no
// fullHash, no pHash, no promoted EXIF columns). The Tier-0 event then
// arrives, applyNodeCreated's own idempotency check finds the NodeUUID
// already exists, and returns a silent no-op -- discarding every promoted
// column permanently, with no read endpoint to even notice it happened.
// There is no agent-reachable way to ask "has the Tier-0 create been
// applied yet" (plan contract gap 5: no lookup-by-path/uuid for agents), so
// this dwell is a heuristic, not a proof -- twice the server's poll
// interval, chosen to make the race astronomically unlikely in practice
// without depending on anything the server promises. See docs/offline-queue.md.
const MinRebaseDwell = 4 * time.Second

// backoffBase/backoffCap bound the exponential backoff Drain applies to a
// step's own next-attempt time after a failure: backoffBase * 2^(attempts-1),
// capped at backoffCap. attempts=1 -> 2s, attempts=5 -> 32s, attempts=10+ ->
// capped at 5 minutes -- fast enough to recover quickly from a brief blip,
// bounded enough not to hammer a server or NAS mount that's genuinely down
// for hours.
const (
	backoffBase = 2 * time.Second
	backoffCap  = 5 * time.Minute
)

func backoffFor(attempts int, now time.Time) time.Time {
	if attempts < 1 {
		attempts = 1
	}
	delay := backoffBase
	for i := 1; i < attempts && delay < backoffCap; i++ {
		delay *= 2
	}
	if delay > backoffCap {
		delay = backoffCap
	}
	return now.Add(delay)
}

// drainClient is the subset of *branchdam.Client Drain needs -- Handshake
// (log-only, per the plan's contract gap 2) plus the two calls that
// actually change server state, so tests can substitute a fake.
type drainClient interface {
	Handshake(ctx context.Context, req branchdam.HandshakeRequest) (*branchdam.HandshakeResponse, error)
	PostNodeCreatedWithUUID(ctx context.Context, agentID string, payload branchdam.NodeCreatedPayload, eventUUID string) (*branchdam.EventResponse, error)
	Rebase(ctx context.Context, req branchdam.RebaseRequest) (*branchdam.RebaseResponse, error)
}

// DrainStats summarizes one Drain pass.
type DrainStats struct {
	HandshakeOK   bool
	ServerVersion string
	// DeleteDefault and DeleteAction are the handshake's per-device delete
	// settings, "" from a server that predates them; localdelete.Action
	// picks between them.
	DeleteDefault string
	DeleteAction  string
	// PendingRemovals is the handshake's pendingRemovalsCount: removals the
	// server queued for this device.
	PendingRemovals int
	// FailedEventsCount is the handshake's failedEventsCount: events from
	// this device the server marked permanently FAILED.
	FailedEventsCount int64
	HandshakeErr      error
	NodeCreatedSent   int
	ArchiveCopiesDone int
	// RegistrationsFailed counts rows whose node_created was marked
	// permanently FAILED this pass (EVENT_UUID_CONFLICT).
	RegistrationsFailed int
	// ArchiveCopiesFailed counts rows whose archive copy was marked
	// permanently FAILED this pass (ErrArchiveConflict /
	// ErrLocalCopyMismatch): retrying can't fix them, an operator has to.
	ArchiveCopiesFailed int
	RebasesDone         int
	RebasesFailed       int
	// UploadsDone counts queued metered-deferred uploads (OriginUpload rows)
	// the server accepted this pass; UploadsFailed those marked permanently
	// FAILED (a local copy that changed or vanished, a refused hash, a fatal
	// server answer).
	UploadsDone   int
	UploadsFailed int
	// UploadsTrashed counts queued uploads the server answered DEDUPLICATED
	// with lifecycleState TRASHED this pass: terminal (trashed_on_server),
	// never retried, not a failure.
	UploadsTrashed int
	Remaining      int // rows still not Done() after this pass
	// RowsCollected counts finished rows deleted by this pass's queue GC
	// sweep (queue.Store.CollectGarbageIfDue) -- 0 on most passes.
	RowsCollected int
	// ServerSpaceKnown is set when the handshake carried an ingestTarget;
	// ServerFreeBytes, ServerTotalBytes and ServerLowSpace are then its
	// figures.
	ServerSpaceKnown bool
	ServerFreeBytes  int64
	ServerTotalBytes int64
	ServerLowSpace   bool
	// StorageFull is set when the server's ingest disk has no room: the
	// handshake showed free space within ServerSpaceMargin (queued rows
	// aimed at that default disk were skipped), or an upload was answered 507 STORAGE_FULL (the
	// phase stopped). Neither counts a retry against any row; the next pass
	// whose handshake shows room sends them.
	StorageFull bool
	// AccountDisabled is set when the server refused the device because its
	// owner's account is disabled (branchdam.ErrAccountDisabled). The pass
	// stops there: no attempt is counted and no backoff set against any row,
	// and the next pass whose handshake is accepted drains as usual.
	AccountDisabled bool
}

// archiveCopyVanished reports whether r's archive copy is provably gone: the
// archive is available and nothing is at the archive path. With the archive
// unavailable that can't be told apart from an unmounted share, so the answer
// is no and the row waits.
func archiveCopyVanished(r queue.Record, store *queue.Store, o drainOptions) bool {
	if o.archiveRoot != nil {
		w := applyWriteOptions([]WriteOption{withArchiveRoot(*o.archiveRoot, store)})
		if w.archive.check(r.ArchivePath) != nil {
			return false
		}
	}
	_, err := os.Lstat(r.ArchivePath)
	return errors.Is(err, fs.ErrNotExist)
}

// Drain runs exactly one pass over store's pending rows: an opportunistic
// handshake (log-only -- see HandshakeErr, never fatal to the rest of the
// pass), then node_created submission, then archive-copy attempts, then
// rebase attempts gated by MinRebaseDwell, and last the upload phase for
// queued metered-deferred uploads (see drainUploads) -- last, so a
// multi-minute upload never holds back the quick phases or runs them on a
// spent context. A caller wanting continuous
// draining (the tray, or `queue-drain -watch`) calls Drain repeatedly; the
// per-row next-attempt timestamps Store persists are what makes repeated
// calls implement backoff rather than a tight retry loop -- Drain itself is
// stateless across calls.
//
// Every row's three steps are attempted independently and a failure on one
// row never aborts the pass for the others -- matching the same "log and
// continue" spirit as branchDAM's own scan pipeline and this repo's
// IngestCard.
func Drain(ctx context.Context, client drainClient, store *queue.Store, agentID string, now func() time.Time, opts ...DrainOption) (DrainStats, error) {
	if now == nil {
		now = time.Now
	}
	drainOpts := applyDrainOptions(opts)
	var stats DrainStats

	// stopDisabled ends a pass the server refuses for a disabled account.
	stopDisabled := func() (DrainStats, error) {
		stats.AccountDisabled = true
		left, err := store.Pending(ctx)
		if err != nil {
			return stats, fmt.Errorf("ingest: drain: pending count: %w", err)
		}
		stats.Remaining = len(left)
		return stats, nil
	}

	if hs, err := client.Handshake(ctx, branchdam.HandshakeRequest{AgentID: agentID}); err != nil {
		stats.HandshakeErr = err
		if errors.Is(err, branchdam.ErrAccountDisabled) {
			return stopDisabled()
		}
	} else {
		stats.HandshakeOK = hs.OK
		stats.ServerVersion = hs.ServerVersion
		if drainOpts.onNamingTemplate != nil {
			drainOpts.onNamingTemplate(hs.NamingTemplate)
		}
		if t := hs.IngestTarget; t != nil {
			stats.ServerSpaceKnown = true
			stats.ServerFreeBytes = t.FreeBytes
			stats.ServerTotalBytes = t.TotalBytes
			stats.ServerLowSpace = t.LowSpace
			stats.StorageFull = ServerSpaceFull(*t)
			// The target describes only the default (untargeted) disk;
			// rows naming another location are not held by it.
			drainOpts.holdFull = stats.StorageFull
			drainOpts.holdFullLocationID = t.StorageLocationID
		}
		stats.DeleteDefault = hs.DeleteDefault
		stats.DeleteAction = hs.DeleteAction
		stats.PendingRemovals = hs.PendingRemovalsCount
		stats.FailedEventsCount = hs.FailedEventsCount
	}

	rows, err := store.Pending(ctx)
	if err != nil {
		return stats, fmt.Errorf("ingest: drain: list pending: %w", err)
	}

	nowT := now()

	// Phase 1: node_created submissions.
	for _, r := range rows {
		if r.Kind != queue.KindMedia || r.NodeCreatedStatus != queue.StatusPending {
			continue
		}
		if r.NodeCreatedNextAttemptUnix > nowT.Unix() {
			continue
		}
		var payload branchdam.NodeCreatedPayload
		if err := json.Unmarshal([]byte(r.NodeCreatedPayloadJSON), &payload); err != nil {
			// A malformed stored payload can never succeed -- but the
			// FAILED state for node_created is only for a refused event
			// UUID; record the error and let it keep retrying
			// (harmlessly, always failing the same way). A malformed payload
			// here would be this package's own bug (it wrote the JSON), not
			// a transient server condition.
			_ = store.MarkNodeCreatedAttempt(ctx, r.NodeUUID, fmt.Sprintf("decode stored payload: %v", err), backoffFor(r.NodeCreatedAttempts+1, nowT))
			continue
		}
		// NodeCreatedEventUUID is populated for all rows under schema v2 (and backfilled from
		// node_uuid on upgrade); fallback to NodeUUID only defends against unexpected empty values.
		eventUUID := r.NodeCreatedEventUUID
		if eventUUID == "" {
			eventUUID = r.NodeUUID
		}
		resp, err := client.PostNodeCreatedWithUUID(ctx, agentID, payload, eventUUID)
		if errors.Is(err, branchdam.ErrAccountDisabled) {
			return stopDisabled()
		}
		if err != nil {
			var httpErr *branchdam.HTTPError
			if errors.As(err, &httpErr) && httpErr.Code() == branchdam.CodeEventUUIDConflict {
				reason := withServerReason(err).Error() + " (" + branchdam.CodeEventUUIDConflict + ")"
				slog.Warn("ingest: drain: the server refused the event UUID; not retrying", "node", r.NodeUUID, "reason", reason)
				if markErr := store.MarkNodeCreatedFailed(ctx, r.NodeUUID, reason); markErr != nil {
					slog.Warn("ingest: drain: could not mark the registration failed", "node", r.NodeUUID, "err", markErr)
				} else {
					stats.RegistrationsFailed++
				}
				continue
			}
			_ = store.MarkNodeCreatedAttempt(ctx, r.NodeUUID, err.Error(), backoffFor(r.NodeCreatedAttempts+1, nowT))
			continue
		}
		if err := store.MarkNodeCreatedSubmitted(ctx, r.NodeUUID, resp.EventID, nowT); err != nil {
			continue
		}
		stats.NodeCreatedSent++
	}

	// Phase 2: archive copies -- independent of node_created's status. A large
	// copy and its two verifies can outlast the pass deadline, so they run on
	// the same lifetime context as uploads (WithUploadContext), and what they
	// did is recorded on a context that outlives it.
	copyCtx := ctx
	if drainOpts.uploadCtx != nil {
		copyCtx = drainOpts.uploadCtx
	}
	durable := context.WithoutCancel(copyCtx)
	for _, r := range rows {
		if copyCtx.Err() != nil {
			break
		}
		if r.ArchiveCopyStatus != queue.StatusPending {
			continue
		}
		// now(), not nowT: a backoff can expire while earlier copies run.
		if r.ArchiveCopyNextAttemptUnix > now().Unix() {
			continue
		}
		copyOpts := []WriteOption{WithContext(copyCtx)}
		if drainOpts.archiveRoot != nil {
			copyOpts = append(copyOpts, withArchiveRoot(*drainOpts.archiveRoot, store))
		}
		if drainOpts.progress != nil {
			copyOpts = append(copyOpts, WithProgress(func(n int64) {
				drainOpts.progress(ProgressEvent{Path: r.ArchivePath, Phase: ProgressPhaseCopying, BytesDone: n, TotalBytes: r.SizeBytes})
			}))
		}
		if err := CopyToArchive(r.LocalPath, r.ArchivePath, r.FullHash, copyOpts...); err != nil {
			// A cancelled copy says nothing about the row: no attempt, no
			// backoff, and no further rows.
			if cerr := copyCtx.Err(); cerr != nil && errors.Is(err, cerr) {
				break
			}
			// A conflicting file at the archive path, or a local copy that
			// no longer matches its queued hash, can't clear by retrying --
			// and CopyToArchive will never resolve either by deleting
			// something. Fail the step so it stops cycling and shows up
			// in Counts().Failed with the reason in archive_copy_last_error.
			//
			// A placed copy that read back wrong is retried once; a second
			// consecutive ErrArchiveVerifyMismatch (the previous attempt's
			// recorded error says so) fails the row too, so a NAS that
			// doesn't store the bytes it's given can't keep the row
			// copying forever. The attempt counter gates it as well:
			// ResetFailed zeroes the counter but keeps last_error, and a
			// row an operator just reset gets its grace retry again.
			repeatMismatch := errors.Is(err, ErrArchiveVerifyMismatch) &&
				r.ArchiveCopyAttempts > 0 &&
				strings.Contains(r.ArchiveCopyLastError, ErrArchiveVerifyMismatch.Error())
			if errors.Is(err, ErrArchiveConflict) || errors.Is(err, ErrLocalCopyMismatch) || repeatMismatch {
				if markErr := store.MarkArchiveCopyFailed(durable, r.NodeUUID, err.Error()); markErr == nil {
					stats.ArchiveCopiesFailed++
				}
				continue
			}
			// now(), not nowT: the copies before this one can take longer
			// than the backoff itself.
			_ = store.MarkArchiveCopyAttempt(durable, r.NodeUUID, err.Error(), backoffFor(r.ArchiveCopyAttempts+1, now()))
			continue
		}
		if err := store.MarkArchiveCopyDone(durable, r.NodeUUID); err != nil {
			continue
		}
		stats.ArchiveCopiesDone++
	}

	// Phase 3: rebase -- MEDIA rows only (SIDECAR's rebase_status is
	// SKIPPED at insert and never becomes PENDING), gated on archive_copy
	// being DONE, node_created having been SUBMITTED, and MinRebaseDwell
	// having elapsed since submission. Re-read Pending() rather than reuse
	// the rows slice above: phases 1 and 2 may have just flipped a row's
	// status to something phase 3 needs to see (e.g. archive_copy DONE
	// moments ago in phase 2 of THIS pass -- still correctly deferred to a
	// later pass by the dwell check on node_created's submission time, not
	// by staleness of this slice).
	// A pass whose deadline the copies (or a slow server) used up leaves the
	// rebases to the next one; the uploads below have their own context.
	rows = nil
	if ctx.Err() == nil {
		rows, err = store.Pending(ctx)
		if err != nil {
			return stats, fmt.Errorf("ingest: drain: re-list pending before rebase phase: %w", err)
		}
	}
	for _, r := range rows {
		if r.Kind != queue.KindMedia || r.RebaseStatus != queue.StatusPending {
			continue
		}
		if r.ArchiveCopyStatus != queue.StatusDone || r.NodeCreatedStatus != queue.StatusSubmitted {
			continue
		}
		if r.RebaseNextAttemptUnix > nowT.Unix() {
			continue
		}
		submittedAt := time.Unix(r.NodeCreatedSubmittedAtUnix, 0)
		if nowT.Sub(submittedAt) < MinRebaseDwell {
			continue
		}

		fastHash := r.FastHash
		fullHash := r.FullHash
		_, err := client.Rebase(ctx, branchdam.RebaseRequest{
			NodeUUID:   r.NodeUUID,
			TargetPath: r.ArchiveContainerPath,
			MtimeUnix:  r.MtimeUnix,
			FileName:   r.FileName,
			FileExt:    r.FileExt,
			SizeBytes:  r.SizeBytes,
			FastHash:   &fastHash,
			FullHash:   &fullHash,
		})
		if errors.Is(err, branchdam.ErrAccountDisabled) {
			return stopDisabled()
		}
		if err != nil {
			var httpErr *branchdam.HTTPError
			if errors.As(err, &httpErr) && httpErr.Classification() == branchdam.ClassificationFatal {
				_ = store.MarkRebaseFailed(ctx, r.NodeUUID, err.Error())
				stats.RebasesFailed++
				if code := httpErr.Code(); code == branchdam.CodePathReserved || code == branchdam.CodePathConflict {
					slog.Warn("ingest: drain: server refused the rebase target path; not retrying", "code", code, "targetPath", r.ArchiveContainerPath)
				}
				continue
			}
			msg := err.Error()
			if httpErr != nil && httpErr.IsArchiveFileAbsent() && archiveCopyVanished(r, store, drainOpts) {
				slog.Warn("ingest: drain: the archive copy is gone; copying it again", "archivePath", r.ArchivePath)
				if reqErr := store.RequeueArchiveCopy(ctx, r.NodeUUID, "archive copy vanished before rebase; copying it again"); reqErr != nil {
					slog.Warn("ingest: drain: could not requeue the archive copy", "err", reqErr)
				}
			}
			if httpErr != nil && httpErr.Code() == branchdam.CodeNodeNotFound {
				var giveUp bool
				if msg, giveUp = countNodeNotFound(r, msg); giveUp {
					_ = store.MarkRebaseFailed(ctx, r.NodeUUID, msg)
					stats.RebasesFailed++
					continue
				}
			}
			_ = store.MarkRebaseAttempt(ctx, r.NodeUUID, msg, backoffFor(r.RebaseAttempts+1, nowT))
			continue
		}
		if err := store.MarkRebaseDone(ctx, r.NodeUUID); err != nil {
			continue
		}
		stats.RebasesDone++
	}

	// Phase 4: queued uploads. Only a client that can upload has this phase
	// (the real *branchdam.Client does); rows are re-read so a row phases
	// 1-3 just touched is current.
	if up, ok := client.(uploadDrainer); ok {
		if drainOpts.holdFull {
			slog.Info("drain: the server's default ingest disk is full; holding queued uploads that target it until a handshake shows room", "freeBytes", stats.ServerFreeBytes)
		}
		// With a separate upload context the pass deadline may already be
		// spent by a slow phase 1-3; listing the rows must not be what stops
		// the uploads it exists to allow.
		listCtx := ctx
		if drainOpts.uploadCtx != nil {
			var cancelList context.CancelFunc
			listCtx, cancelList = context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancelList()
		}
		rows, err = store.Pending(listCtx)
		if err != nil {
			return stats, fmt.Errorf("ingest: drain: re-list pending before upload phase: %w", err)
		}
		drainUploads(ctx, up, store, rows, nowT, drainOpts, &stats)
	}

	// The copy and upload phases may have outlived the pass's deadline, which
	// is then spent: the closing bookkeeping gets a fresh, bounded one.
	bookkeeping, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()

	final, err := store.Pending(bookkeeping)
	if err != nil {
		return stats, fmt.Errorf("ingest: drain: final pending count: %w", err)
	}
	stats.Remaining = len(final)

	// Row GC piggybacks on the drain timer, throttled inside the store to
	// one sweep per queue.GCInterval. Best-effort: a failure never fails
	// the pass.
	if n, gcErr := store.CollectGarbageIfDue(bookkeeping, nowT); gcErr != nil {
		slog.Warn("ingest: drain: queue row GC failed", "err", gcErr)
	} else {
		stats.RowsCollected = n
	}

	return stats, nil
}
