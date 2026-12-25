package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
)

// Resumable uploads over tus (branchDAM docs/agent-api.md §4.1). A file of
// at least the configured threshold (config.IngestConfig.
// ResumableUploadMinBytes) is sent with TusCreate/TusPatch instead of one
// Upload, so a dropped connection or a stalled mount resumes from the
// server's offset instead of starting over:
//
//   - online (uploadLocalCopy) the URL lives only for the pass: one in-pass
//     resume after a transient error, then the partial is DELETEd;
//   - queued (drainUploadOne) the URL is persisted on the row
//     (queue.Store.SetUploadResumeURL) before the first byte is sent, so the
//     next pass -- after a restart too -- resumes from the server's offset.
//
// Both paths run the same state machine (tusRun.run), the one
// branchdam-mobile's engine runs, so both clients behave alike.

// errTusNotPersisted: the upload was created but its URL could not be
// recorded on the queue row. The upload has been DELETEd (best effort) and
// no byte was sent; the row is retried next pass without counting an
// attempt.
var errTusNotPersisted = errors.New("ingest: could not record the tus upload URL")

// errTusUnresolved: the server holds every byte (a final PATCH whose result
// was lost, or an offset equal to the size) but check-content did not (yet)
// report the node. The upload is not abandoned: the next attempt asks again.
var errTusUnresolved = errors.New("ingest: the tus upload holds every byte, but the server has not reported its node yet")

// errTusLocalChanged: the server holds every byte of the upload and
// check-content reports its node, but the local copy no longer hashes to the
// BLAKE3 the upload was sent under. No byte went out on that path, so the
// server's hash check never covered the copy: the result is not accepted
// and the copy is not placed at the server's path. Definitive: the copy can
// never verify, so a queued row fails.
var errTusLocalChanged = errors.New("ingest: the local copy no longer matches the BLAKE3 the tus upload was sent under")

// errTusBadOffset: the server reports holding more bytes than the file has.
// The upload can never complete; it is abandoned and the row fails.
var errTusBadOffset = errors.New("ingest: tus server reports an offset beyond the file's size")

// tusDeleteTimeout bounds a best-effort DELETE of an abandoned upload. It
// runs detached from the caller's context, so a cancelled ingest still
// frees its partial (the server holds at most 8 per device).
const tusDeleteTimeout = 30 * time.Second

// tusThreshold reports whether a file of size bytes goes through tus under
// the ResumableUploadMinBytes value minBytes.
func tusThreshold(minBytes, size int64) bool {
	threshold, enabled := config.ResumableUploadThreshold(minBytes)
	return enabled && size >= threshold
}

// tusPreScreen asks check-content whether the server already holds a file
// it is about to send over tus. A single-request upload is deduplicated by
// the server before it reads the body, but a tus upload only at completion,
// after every byte -- so a large file the server already has would be sent
// again in full. The full BLAKE3 is already known (computed in flight,
// invariant 1), so the lookup sends it alone, with no fast-hash pre-screen.
//
// A trashed answer (trashed=true, found=false, with the trashed node's UUID)
// is a hit too, returned as DEDUPLICATED with lifecycleState TRASHED: the
// caller records it as trashed on the server instead of sending the file.
//
// Otherwise a hit is a definitive Found with a node, in a live lifecycle state, whose
// relativePath is safe to place the local copy under; it comes back as the
// DEDUPLICATED response a single-request upload would have had, for the
// same placement and queue bookkeeping as a tus completion. PossibleMatch
// alone is never a hit. Anything else -- no checker, the pre-flight
// disabled (timeout < 0), the pass's dedupState latched, an error, not
// found, a trashed node, no or an unsafe relativePath (a server before
// branchdam#832) -- returns nil and the caller uploads as usual (fail
// open). A failed request may latch dedup.unavailable for the rest of the
// pass, as checkContentDedup's do.
//
// Callers run it only before creating an upload: a saved resume URL means
// the server already holds part of the file, and resuming is cheaper.
func tusPreScreen(ctx context.Context, checker contentChecker, timeout time.Duration, dedup *dedupState, path, fullHash string) *branchdam.UploadResponse {
	if checker == nil || timeout < 0 || dedup == nil || dedup.unavailable || fullHash == "" {
		return nil
	}
	cCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := checker.CheckContent(cCtx, branchdam.ContentCheckQuery{FullHash: fullHash})
	if err != nil {
		if ctx.Err() != nil {
			return nil // shutting down: says nothing about the server
		}
		// Log before noteError, as checkContentDedup does: the failure
		// that latches is the one logged at Warn.
		slog.Warn("upload: check-content pre-screen failed; uploading over tus (fail-open)", "path", path, "err", err)
		dedup.noteError(err)
		return nil
	}
	if res.Trashed && !res.Found && res.NodeUUID != "" {
		// Only a trashed node holds these bytes: answer as the server's own
		// DEDUPLICATED/TRASHED upload answer would, so nothing is sent and
		// nothing is placed under the server's path.
		slog.Info("upload: the server holds this file only in the trash; not sending it", "path", path, "node", res.NodeUUID)
		return &branchdam.UploadResponse{
			NodeUUID:       res.NodeUUID,
			Status:         "DEDUPLICATED",
			Blake3Hash:     fullHash,
			LifecycleState: "TRASHED",
		}
	}
	if !res.Found || res.NodeUUID == "" {
		return nil
	}
	if !isLiveLifecycleState(res.LifecycleState) {
		slog.Info("upload: the server holds this file in a node that is not live; uploading over tus", "path", path, "node", res.NodeUUID, "lifecycleState", res.LifecycleState)
		return nil
	}
	if _, err := safeRelativePath(res.RelativePath); err != nil {
		slog.Info("upload: the server already holds this file but reported no usable relativePath; uploading over tus", "path", path, "node", res.NodeUUID, "err", err)
		return nil
	}
	slog.Info("upload: the server already holds this file; skipping the tus upload", "path", path, "node", res.NodeUUID, "relativePath", res.RelativePath)
	return &branchdam.UploadResponse{
		NodeUUID:     res.NodeUUID,
		Status:       "DEDUPLICATED",
		Blake3Hash:   fullHash,
		RelativePath: res.RelativePath,
	}
}

// preflightTimeout is the per-request bound for a check-content pre-flight:
// cfgSecs (IngestConfig.PreflightTimeoutSecs) when positive, defaultSecs
// when 0, and negative (disabled) when cfgSecs is negative.
func preflightTimeout(cfgSecs, defaultSecs int) time.Duration {
	switch {
	case cfgSecs < 0:
		return -1
	case cfgSecs > 0:
		return time.Duration(cfgSecs) * time.Second
	}
	return time.Duration(defaultSecs) * time.Second
}

// tusRun is one attempt at one file's tus upload.
type tusRun struct {
	up uploader
	// checker resolves a committed upload whose result is unknown by its
	// BLAKE3; nil leaves such an upload unresolved.
	checker contentChecker
	// path is the verified local copy. It is opened afresh for every PATCH
	// and read from the offset: never the card (invariant 1), and never a
	// handle an abandoned (stalled) PATCH may still be reading.
	path     string
	size     int64
	opts     branchdam.UploadOptions
	fullHash string
	// onBytes, when set, gets absolute progress (offset + bytes sent).
	onBytes func(done int64)
	// onVerify, when set, gets progress of resolve's re-hash of path.
	onVerify func(done int64)

	// url is the upload being sent: on entry a saved URL to resume ("" for
	// none); after run, the URL still in play ("" once forgotten).
	url string
	// onCreated records a freshly created URL before any byte is sent; an
	// error abandons the upload (errTusNotPersisted). nil records nothing.
	onCreated func(url string) error
	// onForget drops a URL that is gone or rejected. nil does nothing.
	onForget func()
	// resumeTransient re-reads the offset and PATCHes once more after a
	// transient error (the online path). The queued path keeps the URL for
	// the next pass instead.
	resumeTransient bool
}

// run drives the state machine:
//
//   - a saved URL is resumed from the server's offset (HEAD); none, or one
//     the server no longer has, creates a fresh upload -- at most once per
//     attempt;
//   - an offset mismatch re-reads the offset and PATCHes once more;
//   - an offset equal to the size, or a final PATCH with no result, is
//     resolved by check-content on the BLAKE3, never by another PATCH;
//   - a rejected upload is DELETEd and forgotten;
//   - anything else is returned with the URL kept (t.url).
func (t *tusRun) run(ctx context.Context) (*branchdam.UploadResponse, error) {
	var (
		offset           int64
		created          bool
		mismatchRetried  bool
		transientResumed bool
	)
	needHead := t.url != ""
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch {
		case t.url == "":
			if err := t.create(ctx); err != nil {
				return nil, err
			}
			created, offset, needHead = true, 0, false
		case needHead:
			off, err := t.up.TusOffset(ctx, t.url)
			if err != nil {
				switch {
				case errors.Is(err, branchdam.ErrTusUploadGone):
					t.forget()
					if !created {
						continue // expired or unknown: start a fresh upload
					}
				case tusTerminal(err):
					t.drop(ctx)
				}
				return nil, err
			}
			offset, needHead = off, false
		}

		switch {
		case offset == t.size:
			// Every byte is already committed: a PATCH would only 409.
			return t.resolve(ctx)
		case offset > t.size:
			t.drop(ctx)
			return nil, fmt.Errorf("%w: %d of %d bytes", errTusBadOffset, offset, t.size)
		}

		resp, err := t.patch(ctx, offset)
		switch {
		case err == nil:
			return resp, nil
		case errors.Is(err, branchdam.ErrTusResultUnknown):
			return t.resolve(ctx)
		case errors.Is(err, branchdam.ErrTusOffsetMismatch):
			if mismatchRetried {
				return nil, err
			}
			mismatchRetried, needHead = true, true
		case errors.Is(err, branchdam.ErrTusUploadGone):
			t.forget()
			if created {
				return nil, err
			}
		case errors.Is(err, branchdam.ErrTusChecksumMismatch):
			// This upload is dead but the file is not: free its slot, and
			// the next attempt sends it in a new one.
			t.drop(ctx)
			return nil, err
		case tusTerminal(err):
			// Rejected (400/403/413) or another fatal status: the upload
			// can never complete, so free its slot.
			t.drop(ctx)
			return nil, err
		case t.resumeTransient && !transientResumed && tusResumable(ctx, err):
			slog.Info("upload: resuming an interrupted tus upload", "path", t.path, "err", err)
			transientResumed, needHead = true, true
		default:
			return nil, err
		}
	}
}

// create starts a fresh upload and records its URL before any byte is sent
// (invariant 3: the intent is durable before the network carries data).
func (t *tusRun) create(ctx context.Context) error {
	u, err := t.up.TusCreate(ctx, t.size, t.opts)
	if err != nil {
		return err
	}
	if t.onCreated != nil {
		if perr := t.onCreated(u); perr != nil {
			t.abandon(ctx, u)
			return fmt.Errorf("%w: %w", errTusNotPersisted, perr)
		}
	}
	t.url = u
	return nil
}

// patch sends the rest of the file from offset, on a fresh handle.
func (t *tusRun) patch(ctx context.Context, offset int64) (*branchdam.UploadResponse, error) {
	f, err := os.Open(t.path) //nolint:gosec // t.path is the agent's own verified local copy
	if err != nil {
		return nil, fmt.Errorf("open local copy: %w", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seek local copy to %d: %w", offset, err)
	}
	body := &progressReader{r: localCopyReader{f}, total: offset, onBytes: t.onBytes}
	return t.up.TusPatch(ctx, t.url, body, offset, t.size, t.opts)
}

// resolve looks a committed upload up by its BLAKE3. Only a definitive
// full-hash match with a live node completes it -- a PossibleMatch never
// does -- and only once the local copy re-hashes to that BLAKE3: a copy
// that no longer does is errTusLocalChanged, a re-hash that fails to read
// leaves the upload unresolved (errTusUnresolved) for a later attempt.
func (t *tusRun) resolve(ctx context.Context) (*branchdam.UploadResponse, error) {
	if t.checker == nil {
		return nil, fmt.Errorf("%w (no check-content client)", errTusUnresolved)
	}
	res, err := t.checker.CheckContent(ctx, branchdam.ContentCheckQuery{FullHash: t.fullHash})
	if err != nil {
		return nil, fmt.Errorf("%w: check-content: %w", errTusUnresolved, err)
	}
	if !res.Found || res.NodeUUID == "" || !isLiveLifecycleState(res.LifecycleState) {
		// A trashed node with these bytes is not this upload's result.
		return nil, errTusUnresolved
	}
	// No byte was sent on this path, so the server's check of the BLAKE3
	// never covered the local copy, and the caller's size/mtime tripwire
	// misses a same-size rewrite. Re-hash the copy before accepting the
	// result, as the queued tus pre-screen hit does (the online one skips
	// it: stageLocalCopy has just verified that temp copy).
	vopts := []WriteOption{WithContext(ctx)}
	if t.onVerify != nil {
		vopts = append(vopts, WithProgress(t.onVerify))
	}
	vr, err := Verify(t.path, t.fullHash, vopts...)
	switch {
	case err != nil:
		if cerr := ctx.Err(); cerr != nil {
			// Still unresolved: the server holds every byte, so the
			// online path must not DELETE it (errors.Is still sees ctx).
			return nil, fmt.Errorf("%w: %w", errTusUnresolved, cerr)
		}
		// A read error says nothing about the bytes: ask again next time.
		return nil, fmt.Errorf("%w: re-hash the local copy: %w", errTusUnresolved, err)
	case !vr.Verified:
		slog.Warn("upload: the server holds this tus upload, but the local copy no longer matches its BLAKE3", "path", t.path, "node", res.NodeUUID, "want", t.fullHash, "got", vr.Hash)
		// The upload is complete on the server (a DELETE would not free
		// a slot), and its URL can never finish this copy: forget it.
		t.forget()
		return nil, errTusLocalChanged
	}
	slog.Info("upload: resolved a completed tus upload by its hash", "path", t.path, "node", res.NodeUUID)
	return &branchdam.UploadResponse{
		NodeUUID:     res.NodeUUID,
		Status:       "UPLOADED",
		Blake3Hash:   t.fullHash,
		RelativePath: res.RelativePath,
	}, nil
}

// drop abandons the upload in play and forgets its URL.
func (t *tusRun) drop(ctx context.Context) {
	t.abandon(ctx, t.url)
	t.forget()
}

func (t *tusRun) forget() {
	t.url = ""
	if t.onForget != nil {
		t.onForget()
	}
}

// abandon DELETEs an upload, best effort, on a context detached from ctx's
// cancellation, so the partial stops holding one of the server's slots.
func (t *tusRun) abandon(ctx context.Context, url string) {
	tusAbandon(ctx, t.up, url)
}

func tusAbandon(ctx context.Context, up uploader, url string) {
	if url == "" {
		return
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tusDeleteTimeout)
	defer cancel()
	if err := up.TusDelete(dctx, url); err != nil {
		slog.Warn("upload: could not delete an abandoned tus upload; the server expires it after 24 h idle", "err", err)
	}
}

// tusTerminal reports whether a HEAD or PATCH error ends the upload for
// good: a rejection (400/403/413), or any other status the classifier calls
// fatal. Not a hash mismatch: the server then holds every byte, and the
// node is reported for removal rather than the upload deleted.
func tusTerminal(err error) bool {
	if errors.Is(err, branchdam.ErrTusUploadRejected) {
		return true
	}
	if errors.Is(err, branchdam.ErrUploadHashMismatch) ||
		errors.Is(err, branchdam.ErrTusUploadGone) ||
		errors.Is(err, branchdam.ErrTusOffsetMismatch) {
		return false
	}
	var httpErr *branchdam.HTTPError
	return errors.As(err, &httpErr) && httpErr.Classification() == branchdam.ClassificationFatal
}

// tusResumable reports whether err is one a resume can get past: a network
// error, a stall, or a transient status (401, 429, 5xx). Not a shutdown, a
// hash mismatch, an unsupported server, a fatal status, or an upload whose
// URL could not be recorded.
func tusResumable(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	switch {
	case errors.Is(err, branchdam.ErrUploadHashMismatch),
		errors.Is(err, branchdam.ErrTusUnsupported),
		errors.Is(err, branchdam.ErrTusUploadRejected),
		errors.Is(err, branchdam.ErrTusChecksumMismatch),
		errors.Is(err, branchdam.ErrAccountDisabled),
		errors.Is(err, errTusNotPersisted),
		errors.Is(err, errTusUnresolved),
		errors.Is(err, errTusLocalChanged):
		return false
	}
	if branchdam.IsStorageFull(err) {
		return false // a resume meets the same full disk
	}
	var redirect *branchdam.RedirectError
	if errors.As(err, &redirect) {
		return false // a resume meets the same redirect
	}
	var httpErr *branchdam.HTTPError
	return !errors.As(err, &httpErr) || httpErr.Classification() != branchdam.ClassificationFatal
}
