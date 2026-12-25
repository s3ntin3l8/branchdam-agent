package ingest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// queueDeferredUpload records a held upload (metered connection or
// unreachable server, FileResult.HoldReason) in queue.db as an OriginUpload
// row, so Drain uploads the verified local copy once the link allows it -- without the card, and across a restart. This is invariant 3
// applied to upload mode: the intent is persisted before any network call
// (the upload itself is the only call, and it happens later, from the row).
//
// On success the file is Queued, not Deferred: nothing depends on the card
// any more, matching offline ingest. Without a queue, or when the insert
// fails (logged), the result is left Deferred exactly as before, so the
// card stays the only copy and the "re-insert it" notice still holds.
//
// Idempotent: a copy a pending row already claims (the same card file
// re-ingested while metered) reports Queued without a second row. A copy
// that is already in place with no row (a deferral from before this stage
// existed, or a finished row whose move was blocked) is hashed from the
// local edit copy -- never the card -- to build one.
func (e *Engine) queueDeferredUpload(ctx context.Context, fr FileResult, it uploadItem, resumeURL string) FileResult {
	// The row is the durable record: it is written even if the ingest is
	// being cancelled, like registerNode's insert.
	durable := context.WithoutCancel(ctx)
	// resumeURL is a tus upload an interrupted online attempt left on the
	// server. Unless a row takes it (attached), it is DELETEd on the way out,
	// so a URL is never left on the server with nothing pointing at it.
	attached := resumeURL == ""
	defer func() {
		if !attached {
			tusAbandon(durable, e.Uploader, resumeURL)
		}
	}()
	if e.Queue == nil || it.noQueue {
		return fr
	}

	if rec, found, err := e.Queue.PendingUploadByLocalPath(durable, fr.LocalPath); err != nil {
		slog.Warn("upload: could not look up a queued upload; leaving the file deferred", "path", fr.LocalPath, "err", err)
		return fr
	} else if found {
		attached = e.attachResumeURL(durable, rec, resumeURL)
		return markUploadQueued(fr, rec.NodeUUID)
	}

	// Another row (an offline or online ingest) may own this copy, and a
	// drained upload would move it out from under that row. Fail closed: a
	// lookup error leaves the file deferred, like the lookup above.
	if other, found, err := e.Queue.ByLocalPath(durable, fr.LocalPath); err != nil {
		slog.Warn("upload: could not check whether another queue row owns the local copy; leaving the file deferred", "path", fr.LocalPath, "err", err)
		return fr
	} else if found && other.Origin != queue.OriginUpload {
		slog.Warn("upload: the local copy belongs to another queue row; leaving the file deferred", "path", fr.LocalPath, "node", other.NodeUUID)
		return fr
	}

	info, err := os.Stat(fr.LocalPath)
	if err != nil {
		slog.Warn("upload: could not stat the local copy to queue its upload; leaving the file deferred", "path", fr.LocalPath, "err", err)
		return fr
	}

	// A row the server answered as trashed already owns this copy, and its
	// answer stands: queueing the copy again would offer it again. It counts
	// only while the copy still matches the size and mtime recorded for it,
	// so the recorded BLAKE3 still describes these bytes.
	if trashed, found, err := e.Queue.TrashedUploadByLocalPath(durable, fr.LocalPath); err != nil {
		slog.Warn("upload: could not look up a trashed-on-server upload for this copy; leaving the file deferred", "path", fr.LocalPath, "err", err)
		return fr
	} else if found && info.Size() == trashed.SizeBytes && info.ModTime().Unix() == trashed.MtimeUnix {
		slog.Info("upload: the server holds this file only in the trash; not queueing it again", "path", fr.LocalPath, "node", trashed.NodeUUID)
		fr.Deferred = false
		fr.Skipped = true
		fr.SkipReason = trashedOnServerReason
		fr.ExistingNodeUUID = trashed.ServerNodeUUID
		fr.TrashedOnServer = true
		return fr
	}

	// A row Drain gave up on (FAILED) already owns this copy: queueing a
	// second row on the same path would leave the stale one in the failed
	// list for good, and once the new row's upload moves the copy the old
	// one's Retry could only fail again. Reuse it -- but only while the copy
	// still matches the size and mtime recorded for it, so the recorded
	// BLAKE3 still describes these bytes; otherwise the file stays Deferred.
	if failed, found, err := e.Queue.UnfinishedUploadByLocalPath(durable, fr.LocalPath); err != nil {
		slog.Warn("upload: could not look up a failed upload for this copy; leaving the file deferred", "path", fr.LocalPath, "err", err)
		return fr
	} else if found && failed.UploadStatus == queue.StatusTrashedOnServer {
		// Only reachable when the copy no longer matches the size/mtime
		// recorded for the trashed answer: that answer no longer describes
		// these bytes, and Drain never visits the row, so leave it deferred.
		slog.Warn("upload: a trashed-on-server row owns this copy but its size or mtime no longer matches; leaving the file deferred", "path", fr.LocalPath, "node", failed.NodeUUID)
		return fr
	} else if found { // PENDING returned above, so this one is FAILED
		if info.Size() != failed.SizeBytes || info.ModTime().Unix() != failed.MtimeUnix {
			slog.Warn("upload: a failed upload row owns this copy but its size or mtime no longer matches; leaving the file deferred", "path", fr.LocalPath, "node", failed.NodeUUID)
			return fr
		}
		if _, err := e.Queue.ResetFailedNode(durable, failed.NodeUUID); err != nil {
			slog.Warn("upload: could not re-queue the failed upload for this copy; leaving the file deferred", "path", fr.LocalPath, "node", failed.NodeUUID, "err", err)
			return fr
		}
		slog.Info("upload: re-queued the failed upload for this copy", "path", fr.LocalPath, "node", failed.NodeUUID)
		if resumeURL != "" {
			failed.UploadResumeURL = "" // the reset row's own URL, if any, is not trusted
			attached = e.attachResumeURL(durable, failed, resumeURL)
		}
		return markUploadQueued(fr, failed.NodeUUID)
	}

	fullHash, fastHash := fr.Write.FullHash, fr.Write.FastHash
	if fullHash == "" {
		// The copy was already in place, so nothing was staged and read
		// this call: hash the local edit copy (cache-defeating, like the
		// already-present path of dual-write ingest).
		vr, verr := Verify(fr.LocalPath, "", e.progressOpts(ctx, fr.LocalPath, ProgressPhaseVerifying, info.Size())...)
		if verr != nil {
			slog.Warn("upload: could not hash the local copy to queue its upload; leaving the file deferred", "path", fr.LocalPath, "err", verr)
			return fr
		}
		fullHash = vr.Hash
		fastHash, err = fastHashFile(fr.LocalPath, info.Size())
		if err != nil {
			slog.Warn("upload: could not fast-hash the local copy to queue its upload; leaving the file deferred", "path", fr.LocalPath, "err", err)
			return fr
		}
	}

	nodeUUID, err := e.NewNodeUUID()
	if err != nil {
		slog.Warn("upload: could not mint a queue key for the deferred upload; leaving the file deferred", "path", fr.LocalPath, "err", err)
		return fr
	}
	kind := queue.KindMedia
	if it.isSidecar {
		kind = queue.KindSidecar
	}
	rec := queue.NewRecord{
		NodeUUID:          nodeUUID,
		Kind:              kind,
		Origin:            queue.OriginUpload,
		SourcePath:        it.srcPath,
		LocalPath:         fr.LocalPath,
		FileName:          filepath.Base(fr.LocalPath),
		FileExt:           extNoDot(fr.LocalPath),
		SizeBytes:         info.Size(),
		MtimeUnix:         info.ModTime().Unix(),
		FullHash:          fullHash,
		FastHash:          fastHash,
		UploadName:        it.uploadName,
		CameraModel:       it.cameraModel,
		CaptureTimestamp:  it.captureTimestamp,
		SourcePathHash:    sourcePathHash(it.srcPath),
		StorageLocationID: e.Ingest.UploadTargetLocationID,
		MasterNodeUUID:    it.masterQueueID,
		SidecarTail:       it.sidecarTail,
		SidecarByName:     it.sidecarByName,
		LocalEditRoot:     e.Ingest.LocalEditRoot,
		UploadResumeURL:   resumeURL,
	}
	if err := e.Queue.InsertPending(durable, rec); err != nil {
		slog.Warn("upload: could not queue the deferred upload; leaving the file deferred", "path", fr.LocalPath, "err", err)
		return fr
	}
	attached = true
	slog.Info("upload: deferred upload queued for the drain", "path", fr.LocalPath)
	return markUploadQueued(fr, nodeUUID)
}

// attachResumeURL records url on an existing pending row that now owns the
// interrupted upload, reporting whether the row holds it. A row already
// pointing at its own upload keeps that one (url is then not attached and
// the caller DELETEs it); empty url is trivially attached.
func (e *Engine) attachResumeURL(ctx context.Context, rec queue.Record, url string) bool {
	if url == "" {
		return true
	}
	if rec.UploadResumeURL != "" {
		return rec.UploadResumeURL == url
	}
	if err := e.Queue.SetUploadResumeURL(ctx, rec.NodeUUID, url); err != nil {
		slog.Warn("upload: could not record the interrupted tus upload on its queue row; abandoning it", "node", rec.NodeUUID, "err", err)
		return false
	}
	return true
}

// markUploadQueued turns a Deferred copy result into the Queued one. The
// hold reason stays on the result (HoldReason and SkipReason's text) so a
// summary can say why the file is waiting.
func markUploadQueued(fr FileResult, queueID string) FileResult {
	fr.Deferred = false
	fr.Skipped = false
	fr.SkipReason = queuedReason(fr.HoldReason)
	fr.Queued = true
	fr.UploadQueueID = queueID
	return fr
}

// reconcileQueuedUpload closes the queue row of a deferral that a card
// re-insert just made redundant by uploading the file itself: without it
// Drain would upload the same bytes again. The row is found by the card file
// and its hash (the earlier deferred copy may or may not have been moved).
// movedFrom, when set, is the path an earlier deferred copy was moved from
// to finalLocal: the row that claims that path is the one to close (a card
// that came back under another mount point, or different card with the same
// bytes, would not match by source) and records finalLocal; otherwise the
// row keeps the deferred copy's own path.
// Best-effort: the upload already landed, so a failure here only costs Drain
// a redundant (server-deduplicated) upload.
func (e *Engine) reconcileQueuedUpload(ctx context.Context, it uploadItem, w WriteResult, resp *branchdam.UploadResponse, finalLocal, movedFrom string) {
	if e.Queue == nil {
		return
	}
	durable := context.WithoutCancel(ctx)
	var (
		rec   queue.Record
		found bool
		err   error
	)
	if movedFrom != "" {
		rec, found, err = e.Queue.UnfinishedUploadByLocalPath(durable, movedFrom)
	}
	if err == nil && !found {
		rec, found, err = e.Queue.UnfinishedUploadBySource(durable, it.srcPath, w.FullHash)
	}
	if err != nil {
		slog.Warn("upload: could not look up the queued upload this re-insert finished", "path", it.srcPath, "err", err)
		return
	}
	if !found {
		return
	}
	if rec.UploadResumeURL != "" && e.Uploader != nil {
		// The row's own tus upload, from an earlier Drain pass, is moot now:
		// free its slot rather than leave it to the server's expiry.
		tusAbandon(durable, e.Uploader, rec.UploadResumeURL)
	}
	localPath := rec.LocalPath
	if movedFrom != "" && rec.LocalPath == movedFrom {
		localPath = finalLocal
	}
	if _, err := e.Queue.MarkUploadDone(durable, rec.NodeUUID, resp.NodeUUID, resp.RelativePath, localPath); err != nil {
		slog.Warn("upload: could not close the queued upload this re-insert finished", "path", it.srcPath, "node", rec.NodeUUID, "err", err)
	}
}

// reconcileTrashedUpload closes the queue row of an earlier deferral whose
// file a card re-insert just offered and the server answered as trashed:
// without it Drain would offer the same bytes again. Best-effort, like
// reconcileQueuedUpload.
func (e *Engine) reconcileTrashedUpload(ctx context.Context, it uploadItem, w WriteResult, resp *branchdam.UploadResponse) {
	if e.Queue == nil {
		return
	}
	durable := context.WithoutCancel(ctx)
	rec, found, err := e.Queue.UnfinishedUploadBySource(durable, it.srcPath, w.FullHash)
	if err != nil {
		slog.Warn("upload: could not look up the queued upload the server answered as trashed", "path", it.srcPath, "err", err)
		return
	}
	if !found {
		return
	}
	if rec.UploadResumeURL != "" && e.Uploader != nil {
		tusAbandon(durable, e.Uploader, rec.UploadResumeURL)
	}
	if _, err := e.Queue.MarkUploadTrashedOnServer(durable, rec.NodeUUID, resp.NodeUUID); err != nil {
		slog.Warn("upload: could not mark the queued upload trashed on the server", "path", it.srcPath, "node", rec.NodeUUID, "err", err)
	}
}

// uploadDrainer is what Drain's upload phase needs from the client: the
// same Upload and tus calls the engine's upload mode makes. Drain discovers it with a
// type assertion (like NewEngine) so a client without it -- a test fake --
// simply has no upload phase.
type uploadDrainer = uploader

// drainUploads is Drain's upload phase: it streams the verified local copy of
// every OriginUpload row still PENDING to the server, the way an upload-mode
// ingest would have if the link had allowed it, then moves the copy to the
// server's relativePath as a card re-insert does.
//
// It runs for both MEDIA and SIDECAR rows. A sidecar linked to a master
// (MasterNodeUUID) waits for the master's upload and is named after the
// master's server-assigned name (the same rule as uploadSidecar); if
// the master FAILED it fails too. Rows are visited oldest first, so a master
// normally goes before its sidecars within one pass, but the link -- not the
// order -- is what holds a sidecar back while its master is backing off.
//
// A row is only uploaded if the local copy still has the size and mtime
// recorded when it was queued (the same baseline prune re-checks): an edited
// or missing copy fails the row rather than uploading bytes the recorded
// BLAKE3 no longer describes.
//
// A row of at least the resumable threshold (WithResumableUploadMinBytes)
// goes over tus, its upload URL recorded on the row before the first byte
// (drainTusUpload) so the next pass resumes it from the server's offset.
// A row with no saved URL is first pre-screened with check-content
// (tusPreScreen, bounded by WithPreflightTimeoutSecs): a file the server
// already holds is finished as DEDUPLICATED without sending it.
//
// uploadCtx bounds the streaming itself and is deliberately not the pass's
// context: the tray's pass deadline is minutes, a video upload can be longer.
// The marks after an upload use a context that outlives cancellation, so a
// finished upload is always recorded.
func drainUploads(ctx context.Context, up uploadDrainer, store *queue.Store, rows []queue.Record, nowT time.Time, o drainOptions, stats *DrainStats) {
	uctx := o.uploadCtx
	if uctx == nil {
		uctx = ctx
	}
	// One tus state per pass: the "server has no tus" latch must not
	// outlive it (a server upgraded meanwhile gets tus on the next pass).
	ts := &drainTusState{
		minBytes:  o.resumableMinBytes,
		preflight: preflightTimeout(o.preflightTimeoutSecs, config.DefaultOfflinePreflightTimeoutSecs),
	}
	ts.checker, _ = up.(contentChecker)
	for _, r := range rows {
		if r.UploadStatus != queue.StatusPending || r.UploadNextAttemptUnix > nowT.Unix() {
			continue
		}
		if uctx.Err() != nil {
			return
		}
		if o.holdFull && (r.StorageLocationID == 0 || r.StorageLocationID == o.holdFullLocationID) {
			continue
		}
		if o.uploadGate != nil {
			// Fail closed, per row: the link can turn metered mid-pass.
			if metered, err := o.uploadGate(); metered || err != nil {
				slog.Info("drain: uploads held back on a metered connection", "err", err)
				return
			}
		}
		if unreachable := drainUploadOne(uctx, up, store, r, nowT, o, ts, stats); unreachable {
			// The server is not answering: this row counted its attempt
			// and backs off; the rest wait for the next pass rather than
			// each wait out its own timeout against a server that is down.
			if !stats.StorageFull && !stats.AccountDisabled {
				slog.Info("drain: the server is unreachable; leaving the remaining queued uploads for the next pass", "node", r.NodeUUID)
			}
			return
		}
	}
}

// drainTusState is one Drain pass's tus routing: the threshold, the
// check-content client that resolves a committed upload with no result
// and pre-screens a new one (tusPreScreen), the pre-screen's timeout and
// per-pass latch, and the latch set once the server answered a create
// with "not supported".
type drainTusState struct {
	minBytes  int64
	checker   contentChecker
	preflight time.Duration
	dedup     dedupState
	off       bool
}

func (ts *drainTusState) use(size int64) bool {
	return ts != nil && !ts.off && tusThreshold(ts.minBytes, size)
}

// drainUploadOne uploads one queued row. It reports unreachable when the
// upload failed with a transport-class error (branchdam.IsTransportError):
// the row has counted an attempt, and drainUploads stops the pass.
func drainUploadOne(uctx context.Context, up uploadDrainer, store *queue.Store, r queue.Record, nowT time.Time, o drainOptions, ts *drainTusState, stats *DrainStats) (unreachable bool) {
	durable := context.WithoutCancel(uctx)
	fail := func(msg string) {
		if err := store.MarkUploadFailed(durable, r.NodeUUID, msg); err == nil {
			stats.UploadsFailed++
		}
	}
	attempt := func(msg string) {
		_ = store.MarkUploadAttempt(durable, r.NodeUUID, msg, backoffFor(r.UploadAttempts+1, nowT))
	}
	// failStale fails a row whose local copy can no longer be sent. A tus
	// upload in progress for it is abandoned first: its bytes no longer
	// describe the copy, and the partial holds one of the server's slots.
	failStale := func(msg string) {
		if r.UploadResumeURL != "" {
			tusAbandon(uctx, up, r.UploadResumeURL)
			if err := store.ClearUploadResumeURL(durable, r.NodeUUID); err != nil {
				slog.Warn("drain: could not clear an abandoned tus upload URL", "node", r.NodeUUID, "err", err)
			}
		}
		fail(msg)
	}

	name := r.UploadName
	if r.MasterNodeUUID != "" {
		master, found, err := store.ByNodeUUID(durable, r.MasterNodeUUID)
		switch {
		case err != nil:
			return // transient: try again next pass, no attempt counted
		case !found:
			// The master's row was collected (only possible long after it
			// finished): the sidecar keeps the name it was queued with.
			slog.Warn("drain: a queued sidecar's master row is gone; uploading it under its queued name", "node", r.NodeUUID, "master", r.MasterNodeUUID)
		case master.UploadStatus == queue.StatusPending:
			return // the master is still to upload (or backing off)
		case master.UploadStatus == queue.StatusFailed:
			fail("master upload failed: " + master.UploadLastError)
			return
		case master.UploadStatus == queue.StatusTrashedOnServer:
			// The master is only in the server's trash: a sidecar uploaded
			// alone would create a live node detached from it. Hold it too.
			finishTrashedUpload(durable, store, r, &branchdam.UploadResponse{NodeUUID: master.ServerNodeUUID}, stats)
			return
		case master.UploadStatus == queue.StatusDone:
			name = sidecarNameFromMaster(master.ServerRelativePath, r.SidecarTail, r.SidecarByName, name)
		}
	}

	// The baseline is the size and mtime recorded at enqueue, in whole
	// seconds: a cheap tripwire for an edited or replaced copy, not the
	// integrity guarantee. A same-size rewrite inside one second slips past
	// it and is caught by the server's check of the BLAKE3 the upload sends
	// -- or, where no byte is checked (a tus pre-screen hit, a tus upload
	// resolved by hash, a DEDUPLICATED answer), by re-hashing the copy with
	// Verify first.
	info, err := os.Stat(r.LocalPath)
	if err != nil {
		failStale(fmt.Sprintf("local copy unavailable: %v", err))
		return
	}
	if !info.Mode().IsRegular() || info.Size() != r.SizeBytes || info.ModTime().Unix() != r.MtimeUnix {
		failStale("local copy changed since it was queued")
		return
	}

	opts := branchdam.UploadOptions{
		Filename:         name,
		CameraModel:      r.CameraModel,
		CaptureTimestamp: r.CaptureTimestamp,
		Blake3Hash:       r.FullHash,
		SourcePathHash:   r.SourcePathHash,
		SourceFolder:     sourceFolderName(r.SourcePath),
		SizeBytes:        r.SizeBytes,
		// The target recorded at ingest, not the current setting.
		StorageLocationID: r.StorageLocationID,
	}
	var onBytes, onVerify func(int64)
	if o.progress != nil {
		onBytes = func(n int64) {
			o.progress(ProgressEvent{Path: r.LocalPath, Phase: ProgressPhaseUploading, BytesDone: n, TotalBytes: r.SizeBytes})
		}
		onVerify = func(n int64) {
			o.progress(ProgressEvent{Path: r.LocalPath, Phase: ProgressPhaseVerifying, BytesDone: n, TotalBytes: r.SizeBytes})
		}
	}

	if ts.use(r.SizeBytes) {
		// Before creating an upload, ask whether the server already holds
		// the file: tus dedups only at completion. A row with a saved URL
		// resumes instead -- the server already has part of it.
		if r.UploadResumeURL == "" {
			if hit := tusPreScreen(uctx, ts.checker, ts.preflight, &ts.dedup, r.LocalPath, r.FullHash); hit != nil {
				if hit.TrashedOnServer() {
					finishTrashedUpload(durable, store, r, hit, stats)
					return
				}
				// A hit sends no bytes, so the server's check of the
				// BLAKE3 never runs, and the size/mtime tripwire above
				// misses a same-size rewrite. Re-hash the copy before
				// accepting the hit. A mismatch means the copy can never
				// verify, so the row fails here rather than after a
				// full tus upload the server would reject; a read error
				// falls through to tus, whose hash check decides.
				vr, verr := rehashQueuedCopy(uctx, r, onVerify)
				switch {
				case verr == nil && vr.Verified:
					finishDrainedUpload(durable, store, r, hit, stats, fail)
					return
				case verr == nil:
					slog.Warn("drain: the server already holds this file, but the local copy no longer matches its recorded BLAKE3", "node", r.NodeUUID, "path", r.LocalPath, "want", r.FullHash, "got", vr.Hash)
					failStale("local copy changed since it was queued")
					return
				case uctx.Err() != nil:
					return // shutting down: not a failed attempt
				default:
					slog.Warn("drain: the server already holds this file, but the local copy could not be re-hashed; uploading over tus", "node", r.NodeUUID, "path", r.LocalPath, "err", verr)
				}
			}
		}
		resp, err := drainTusUpload(uctx, up, store, r, opts, ts, onBytes, onVerify)
		switch {
		case err == nil:
			if resp.TrashedOnServer() {
				finishTrashedUpload(durable, store, r, resp, stats)
				return false
			}
			if strings.EqualFold(resp.Status, "DEDUPLICATED") && !verifyDeduplicatedQueuedCopy(uctx, durable, store, r, onVerify, fail, attempt) {
				return false
			}
			finishDrainedUpload(durable, store, r, resp, stats, fail)
			return false
		case errors.Is(err, branchdam.ErrTusUnsupported):
			slog.Info("drain: the server does not support resumable uploads; using single-request uploads for the rest of this pass", "err", err)
			ts.off = true
			// Nothing was sent: fall through to the single-request upload.
		case uctx.Err() != nil:
			return // shutting down: not a failed attempt; the URL is kept
		case errors.Is(err, errTusNotPersisted):
			slog.Warn("drain: could not record the tus upload URL; the upload was abandoned before any byte was sent", "node", r.NodeUUID, "err", err)
			return
		case errors.Is(err, branchdam.ErrTusUploadRejected), errors.Is(err, errTusBadOffset):
			fail(withServerReason(err).Error()) // already DELETEd and forgotten
			return
		case errors.Is(err, errTusLocalChanged):
			// Resolved by hash with no byte sent, but the copy no longer
			// matches: never placed at the server's path (URL forgotten).
			fail("local copy changed since it was queued")
			return
		case errors.Is(err, branchdam.ErrAccountDisabled):
			stats.AccountDisabled = true
			return true // no attempt counted; the URL is kept
		case errors.Is(err, branchdam.ErrTusUploadGone),
			errors.Is(err, branchdam.ErrTusOffsetMismatch),
			errors.Is(err, errTusUnresolved):
			attempt(err.Error()) // the URL (if any) is kept for the next pass
			// A down server can surface here too (errTusUnresolved wraps a
			// failed check-content): stop the pass like any transport error.
			return branchdam.IsTransportError(err)
		default:
			return handleDrainUploadErr(err, fail, attempt, stats)
		}
	}

	if r.UploadResumeURL != "" {
		// A tus upload from an earlier pass that this one sends as a single
		// request (the threshold was raised, tus disabled, or the server no
		// longer has tus): free its slot. Already gone is fine.
		tusAbandon(uctx, up, r.UploadResumeURL)
		if cerr := store.ClearUploadResumeURL(durable, r.NodeUUID); cerr != nil {
			slog.Warn("drain: could not clear an abandoned tus upload URL", "node", r.NodeUUID, "err", cerr)
		}
	}

	f, err := os.Open(r.LocalPath) //nolint:gosec // r.LocalPath is the agent's own local edit copy
	if err != nil {
		attempt(fmt.Sprintf("open local copy: %v", err))
		return
	}
	defer func() { _ = f.Close() }()

	resp, err := up.Upload(uctx, &progressReader{r: localCopyReader{f}, onBytes: onBytes}, opts)
	// Closed before anything below can rename the file: Windows refuses to
	// rename a file that is still open. (The deferred Close above stays as
	// the safety net for the early returns; a second Close is harmless.)
	_ = f.Close()
	if err != nil {
		if uctx.Err() != nil {
			return // shutting down: not a failed attempt
		}
		return handleDrainUploadErr(err, fail, attempt, stats)
	}
	if resp.TrashedOnServer() {
		finishTrashedUpload(durable, store, r, resp, stats)
		return false
	}
	if strings.EqualFold(resp.Status, "DEDUPLICATED") && !verifyDeduplicatedQueuedCopy(uctx, durable, store, r, onVerify, fail, attempt) {
		return false
	}
	finishDrainedUpload(durable, store, r, resp, stats, fail)
	return false
}

// finishTrashedUpload ends a queued upload the server answered DEDUPLICATED
// with lifecycleState TRASHED: the row becomes the terminal
// trashed_on_server, keeping the trashed node's UUID. It is not retried, not
// a failure, and the local copy is neither verified against the answer (no
// node of ours was created) nor moved to a server path -- it stays where it
// is, and prune never touches an upload row's copy. A row a card re-insert
// closed meanwhile is left alone (the compare-and-set).
func finishTrashedUpload(durable context.Context, store *queue.Store, r queue.Record, resp *branchdam.UploadResponse, stats *DrainStats) {
	applied, err := store.MarkUploadTrashedOnServer(durable, r.NodeUUID, resp.NodeUUID)
	switch {
	case err != nil:
		slog.Warn("drain: the server holds this file only in the trash, but the row could not be marked; the next pass asks again", "node", r.NodeUUID, "err", err)
	case !applied:
		slog.Info("drain: a queued upload was closed by someone else while it was answered as trashed; leaving it", "node", r.NodeUUID)
	default:
		stats.UploadsTrashed++
		slog.Info("drain: the server holds this file only in the trash; not uploading it", "node", r.NodeUUID, "path", r.LocalPath, "serverNode", resp.NodeUUID)
	}
}

// verifyDeduplicatedQueuedCopy re-hashes r's local copy when the server
// answered DEDUPLICATED: the server matches a hash it already holds before
// reading the body, so no byte of this copy was checked against the BLAKE3,
// and the size/mtime tripwire misses a same-size rewrite. Returns true when
// finishDrainedUpload should proceed (the local copy verified), or false
// when the caller should return (the row was already finished by a card
// re-insert, failed, backed off, or uctx was canceled).
func verifyDeduplicatedQueuedCopy(uctx, durable context.Context, store *queue.Store, r queue.Record, onVerify func(int64), fail, attempt func(string)) bool {
	// A row a card re-insert finished meanwhile may have had its copy moved:
	// leave it, as finishDrainedUpload would, rather than fail to read it.
	if finishedByReinsert(durable, store, r) {
		return false
	}
	vr, verr := rehashQueuedCopy(uctx, r, onVerify)
	switch {
	case verr == nil && vr.Verified:
		return true
	case verr == nil:
		slog.Warn("drain: the server deduplicated this upload, but the local copy no longer matches its recorded BLAKE3", "node", r.NodeUUID, "path", r.LocalPath, "want", r.FullHash, "got", vr.Hash)
		fail("local copy changed since it was queued")
		return false
	case uctx.Err() != nil:
		return false // shutting down: not a failed attempt
	default:
		attempt(fmt.Sprintf("re-hash the local copy: %v", verr))
		return false
	}
}

// finishedByReinsert reports (and logs) whether a card re-insert finished
// r's row while its upload streamed: the copy was then already dealt with
// -- it may have been moved -- and must be left alone. A read error says
// no, and the compare-and-set marks settle the race.
func finishedByReinsert(ctx context.Context, store *queue.Store, r queue.Record) bool {
	cur, found, err := store.ByNodeUUID(ctx, r.NodeUUID)
	if err == nil && (!found || cur.UploadStatus != queue.StatusPending) {
		slog.Info("drain: a queued upload was finished by a card re-insert while it streamed", "node", r.NodeUUID)
		return true
	}
	return false
}

// rehashQueuedCopy re-hashes a queued row's local copy against the BLAKE3
// recorded at enqueue (cancellable, with verify progress via onVerify), for
// a result that sent no byte the server could check: a tus pre-screen hit
// or a DEDUPLICATED answer.
func rehashQueuedCopy(ctx context.Context, r queue.Record, onVerify func(int64)) (VerifyResult, error) {
	vopts := []WriteOption{WithContext(ctx)}
	if onVerify != nil {
		vopts = append(vopts, WithProgress(onVerify))
	}
	return Verify(r.LocalPath, r.FullHash, vopts...)
}

// handleDrainUploadErr is the queued upload's error policy for everything
// but a shutdown and the tus-specific outcomes: a hash mismatch or a fatal
// status fails the row, anything else (network, stall, 401/429/5xx) counts
// an attempt and backs off. A 507 STORAGE_FULL is neither: nothing is wrong
// with the row, so no attempt is counted and no backoff set (it is sent as
// soon as a handshake shows room), and stats.StorageFull stops the pass. A
// disabled account (branchdam.ErrAccountDisabled) is the same: no attempt, no
// backoff, stats.AccountDisabled stops the pass. It reports whether the pass
// should stop sending further rows: err was transport-class
// (branchdam.IsTransportError), the server is full or the account is
// disabled. A read
// error of the local copy (errLocalCopyRead) counts an attempt but is not
// transport-class: only this row is affected.
func handleDrainUploadErr(err error, fail, attempt func(string), stats *DrainStats) (unreachable bool) {
	if branchdam.IsStorageFull(err) {
		slog.Info("drain: the server's disk is full; leaving the remaining queued uploads for a pass whose handshake shows room")
		stats.StorageFull = true
		return true
	}
	if errors.Is(err, branchdam.ErrAccountDisabled) {
		stats.AccountDisabled = true
		return true
	}
	var httpErr *branchdam.HTTPError
	if errors.Is(err, branchdam.ErrUploadHashMismatch) || (errors.As(err, &httpErr) && httpErr.Classification() == branchdam.ClassificationFatal) {
		fail(withServerReason(err).Error())
		return false
	}
	attempt(err.Error())
	if errors.Is(err, errLocalCopyRead) {
		return false
	}
	return branchdam.IsTransportError(err)
}

// drainTusUpload runs a queued row's tus upload: it resumes the row's saved
// URL from the server's offset, or creates an upload and records its URL on
// the row before the first byte is sent (invariant 3), so a later pass --
// after a restart too -- resumes it. A URL the server no longer has, or one
// it rejected, is cleared from the row; on every other error it is kept.
func drainTusUpload(uctx context.Context, up uploadDrainer, store *queue.Store, r queue.Record, opts branchdam.UploadOptions, ts *drainTusState, onBytes, onVerify func(int64)) (*branchdam.UploadResponse, error) {
	durable := context.WithoutCancel(uctx)
	t := &tusRun{
		up:       up,
		checker:  ts.checker,
		path:     r.LocalPath,
		size:     r.SizeBytes,
		opts:     opts,
		fullHash: r.FullHash,
		onBytes:  onBytes,
		onVerify: onVerify,
		url:      r.UploadResumeURL,
		onCreated: func(url string) error {
			return store.SetUploadResumeURL(durable, r.NodeUUID, url)
		},
		onForget: func() {
			if err := store.ClearUploadResumeURL(durable, r.NodeUUID); err != nil {
				slog.Warn("drain: could not clear a tus upload URL", "node", r.NodeUUID, "err", err)
			}
		},
	}
	return t.run(uctx)
}

// finishDrainedUpload is the tail every completed queued upload goes
// through, single-request or tus (normal, deduplicated or resolved by
// check-content): the BLAKE3 check, the re-insert race check,
// MarkUploadDone (which also clears a tus URL), then the move to the
// server's relativePath. A row whose copy is to move is marked
// LocalCopyMoving by the same UPDATE and released once the move is settled.
func finishDrainedUpload(durable context.Context, store *queue.Store, r queue.Record, resp *branchdam.UploadResponse, stats *DrainStats, fail func(string)) {
	if !strings.EqualFold(resp.Status, "DEDUPLICATED") && resp.Blake3Hash != "" && !strings.EqualFold(resp.Blake3Hash, r.FullHash) {
		fail(fmt.Sprintf("server stored BLAKE3 %s for node %s at %s, local copy is %s -- the server copy differs and should be removed",
			resp.Blake3Hash, resp.NodeUUID, resp.RelativePath, r.FullHash))
		return
	}

	// A card re-insert may have uploaded this file and closed the row while
	// the stream above ran (Drain holds no ingest gate: a long upload must
	// not block card ingests). Then the copy was already dealt with -- it
	// may have been moved -- so leave it alone.
	if finishedByReinsert(durable, store, r) {
		return
	}

	// Record first, move second: the row then never points at a path the
	// file has not reached nor leaves a finished upload PENDING with a path
	// the move already vacated (a crash between the two would read as a
	// "missing local copy" failure on the next pass). The compare-and-set
	// also settles a race with a re-insert before this side touches the file.
	target := plannedUploadMove(r, resp.RelativePath)
	localPath := r.LocalPath
	if target != "" {
		localPath = target
	}
	var applied bool
	var err error
	if target == "" {
		applied, err = store.MarkUploadDone(durable, r.NodeUUID, resp.NodeUUID, resp.RelativePath, localPath)
	} else {
		applied, err = store.MarkUploadDoneMoving(durable, r.NodeUUID, resp.NodeUUID, resp.RelativePath, localPath, r.LocalPath)
	}
	switch {
	case err != nil:
		slog.Warn("drain: uploaded, but could not record it; the next pass re-uploads (the server deduplicates)", "node", r.NodeUUID, "err", err)
		return
	case !applied:
		slog.Warn("drain: a queued upload was closed by someone else while it streamed; leaving its copy alone", "node", r.NodeUUID)
		return
	}
	stats.UploadsDone++
	if target == "" {
		return
	}
	if err := moveNoClobber(r.LocalPath, target); err != nil {
		slog.Warn("drain: uploaded, but could not move the local copy", "local", r.LocalPath, "target", target, "err", err)
		// Release the row at the path holding the copy: the old one, or the
		// target when something else (a re-insert) already moved it. If the
		// old path cannot be checked, the row stays MOVING, so it is not
		// reported while it may name the wrong path; the next start
		// resolves it.
		switch _, statErr := os.Lstat(r.LocalPath); {
		case statErr == nil:
			finishLocalMove(durable, store, r.NodeUUID, r.LocalPath)
		case errors.Is(statErr, fs.ErrNotExist):
			finishLocalMove(durable, store, r.NodeUUID, target)
		}
		return
	}
	finishLocalMove(durable, store, r.NodeUUID, target)
	removeEmptyUploadDirs(r.LocalEditRoot, r.LocalPath, target)
}

func finishLocalMove(ctx context.Context, store *queue.Store, nodeUUID, localPath string) {
	if err := store.FinishLocalMove(ctx, nodeUUID, localPath); err != nil {
		slog.Warn("drain: could not record where the local copy is", "node", nodeUUID, "path", localPath, "err", err)
	}
}

// plannedUploadMove is where a drained upload's local copy should go:
// LocalEditRoot/<server relativePath>, one copy in the edit tree where the
// server says the node lives, like moveDeferredCopy does for a re-insert. It
// returns "" when the copy should stay where it is (no root recorded, an
// unsafe path, the same path, or something already there -- each logged where
// it is unexpected; the upload counts regardless and nothing is overwritten).
func plannedUploadMove(r queue.Record, relativePath string) string {
	if r.LocalEditRoot == "" {
		return ""
	}
	if relativePath == "" {
		// A server without branchdam#832 (no X-Relative-Path on a tus
		// completion, no relativePath from check-content).
		slog.Warn("drain: uploaded, but the server reported no relativePath; the local copy stays where it is", "local", r.LocalPath)
		return ""
	}
	rel, err := safeRelativePath(relativePath)
	if err != nil {
		slog.Warn("drain: uploaded, but the server's relativePath is unsafe; the local copy stays where it is", "local", r.LocalPath, "err", err)
		return ""
	}
	target := filepath.Join(r.LocalEditRoot, rel)
	if target == r.LocalPath {
		return ""
	}
	if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("drain: uploaded; something is already at the server's path, so the local copy stays where it is", "local", r.LocalPath, "target", target)
		return ""
	}
	return target
}

// moveNoClobber moves src to dst, creating dst's directory, never overwriting.
func moveNoClobber(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := renameNoClobber(src, dst); err != nil {
		return err
	}
	if dir := filepath.Dir(src); dir != filepath.Dir(dst) {
		if dirErr := syncParentDirFn(dir); dirErr != nil {
			slog.Warn("drain: dir fsync failed; entry may not be durable on power loss", "dir", dir, "err", dirErr)
		}
	}
	slog.Info("drain: moved the uploaded local copy to the server's path", "from", src, "to", dst)
	return nil
}

// sidecarNameFromMaster is uploadSidecar's naming rule applied to the
// master's resolved relativePath (server-assigned in upload mode, resolved
// locally in NAS and offline mode): the master's stem (or, for an
// "IMG_1.CR3.xmp" sidecar matched by full name, its whole base name) plus the
// sidecar's case-preserved tail. An empty relativePath keeps fallback.
func sidecarNameFromMaster(masterRelPath, tail string, byName bool, fallback string) string {
	if masterRelPath == "" {
		return fallback
	}
	base := path.Base(filepath.ToSlash(masterRelPath))
	if byName {
		return base + tail
	}
	stem, _ := splitBase(base)
	return stem + tail
}
