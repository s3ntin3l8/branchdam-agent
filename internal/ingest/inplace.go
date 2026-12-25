package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"strings"

	"github.com/zeebo/blake3"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
)

// In-place upload (ingest.WithInPlace) is upload mode for a folder that
// already lives where its owner wants it: each file is hashed where it
// sits, looked up with check-content, and -- when the server does not hold
// it -- uploaded from its own path. Nothing is copied, so nothing is
// created, renamed or removed under LocalEditRoot, and the source file is
// only ever opened for reading.
//
// Because the source is not a verified copy the agent owns, a file that
// cannot be sent now (metered link, unreachable or full server) is not
// queued: it is reported Deferred with a "run the import again" reason, and
// a re-run uploads only what the server does not hold yet (check-content).
// The upload is only trusted if the source's size and mtime are the same
// after it as when it was hashed.

type inPlaceKey struct{}

// ErrInPlaceNeedsUploadMode is IngestCard's refusal of an in-place run when
// ingest.uploadStream is off: in place is upload mode only.
var ErrInPlaceNeedsUploadMode = errors.New("ingest: in-place import needs upload mode (ingest.uploadStream: true)")

// WithInPlace returns a ctx under which an upload-mode IngestCard uploads
// the files from where they are, without a local copy.
func WithInPlace(ctx context.Context) context.Context {
	return context.WithValue(ctx, inPlaceKey{}, true)
}

// WithoutInPlace returns a ctx that overrides an earlier WithInPlace.
func WithoutInPlace(ctx context.Context) context.Context {
	return context.WithValue(ctx, inPlaceKey{}, false)
}

// InPlaceOf reports whether ctx asks for an in-place import -- for the
// tray, and for a fake Ingester to observe what was asked for.
func InPlaceOf(ctx context.Context) bool {
	v, _ := ctx.Value(inPlaceKey{}).(bool)
	return v
}

// inPlaceHeldReason is the SkipReason of an in-place file whose upload was
// held back. It is never queued, so the only retry is another import.
func inPlaceHeldReason(r HoldReason) string {
	switch r {
	case HoldStorageFull:
		return "not uploaded: server storage full -- run the import again later"
	case HoldUnreachable:
		return "not uploaded: server unreachable -- run the import again later"
	case HoldRedirected:
		return "not uploaded: server redirects -- correct server.baseUrl, then run the import again"
	}
	return "not uploaded: metered connection -- run the import again later"
}

// inPlaceDedupReason is the SkipReason of an in-place file the server
// already holds.
const inPlaceDedupReason = "deduplicated: the server already holds this file"

// sourceStamp is what must not change between hashing a source file and
// the end of its upload.
// It follows a symlink, like the rest of the engine, so the size matches
// the bytes the open-and-read of the target returns.
func sourceStamp(path string) (os.FileInfo, error) {
	return os.Stat(path)
}

func sameStamp(a, b os.FileInfo) bool {
	return a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// hashSource reads srcPath once, read-only, computing BLAKE3 and FastHash
// without writing anything. want is the size the file had when stamped; a
// different byte count means it changed while being read.
func hashSource(srcPath string, want int64, opts ...WriteOption) (WriteResult, error) {
	src, err := os.Open(srcPath) //nolint:gosec // srcPath is operator-supplied (the imported folder)
	if err != nil {
		return WriteResult{}, fmt.Errorf("ingest: open source %s: %w", srcPath, err)
	}
	defer func() { _ = src.Close() }()

	full := blake3.New()
	fast := hashing.NewStreamingFastHasher(want)
	writers := []io.Writer{full, fast}
	o := applyWriteOptions(opts)
	if o.onBytes != nil {
		writers = append(writers, &progressWriter{onBytes: o.onBytes})
	}
	n, err := io.Copy(io.MultiWriter(writers...), o.wrapReader(src))
	if err != nil {
		return WriteResult{}, fmt.Errorf("ingest: read %s: %w", srcPath, err)
	}
	if n != want {
		return WriteResult{}, fmt.Errorf("ingest: read %s: %d bytes, stat reported %d (source changed while being read)", srcPath, n, want)
	}
	return WriteResult{SizeBytes: n, FullHash: fmt.Sprintf("%x", full.Sum(nil)), FastHash: fast.Sum()}, nil
}

// holdInPlace reports an in-place file as not uploaded. No queue row and no
// copy: the source is all there is.
func (e *Engine) holdInPlace(fr FileResult, it uploadItem, reason HoldReason) FileResult {
	slog.Info("in-place upload held back", "reason", string(reason), "path", it.srcPath)
	fr.Skipped = true
	fr.Deferred = true
	fr.HoldReason = reason
	fr.SkipReason = inPlaceHeldReason(reason)
	return fr
}

// skipInPlaceKnown reports a file the server already holds (or holds only
// in the trash) as skipped, with nothing sent.
func skipInPlaceKnown(fr FileResult, resp *branchdam.UploadResponse) FileResult {
	fr.Skipped = true
	fr.ExistingNodeUUID = resp.NodeUUID
	if resp.TrashedOnServer() {
		fr.TrashedOnServer = true
		fr.SkipReason = trashedOnServerReason
		return fr
	}
	fr.NodeUUID = resp.NodeUUID
	fr.ArchivePath = resp.RelativePath
	fr.SkipReason = inPlaceDedupReason
	return fr
}

// keepTrashedSidecarInPlace is keepTrashedSidecar without a copy: the
// sidecar of a master the server holds only in the trash is not sent alone.
func keepTrashedSidecarInPlace(fr FileResult, it uploadItem) FileResult {
	return skipInPlaceKnown(fr, &branchdam.UploadResponse{NodeUUID: it.trashedMaster, Status: "DEDUPLICATED", LifecycleState: "TRASHED"})
}

// streamUploadInPlace hashes the source where it sits, skips it if the
// server already holds it, and otherwise uploads the source itself.
func (e *Engine) streamUploadInPlace(ctx context.Context, fr FileResult, it uploadItem) FileResult {
	before, err := sourceStamp(it.srcPath)
	if err != nil {
		fr.Err = fmt.Errorf("stat source: %w", err)
		return fr
	}
	// Reading the source takes the place of the copy pass (phase 0).
	w, err := hashSource(it.srcPath, before.Size(), e.progressOptsPass(ctx, it.srcPath, ProgressPhaseCopying, before.Size(), it.rt, 0)...)
	if err != nil {
		fr.Err = err
		return fr
	}
	fr.Write = w
	if mid, err := sourceStamp(it.srcPath); err != nil || !sameStamp(before, mid) {
		fr.Err = fmt.Errorf("%s changed while it was being read -- run the import again", it.srcPath)
		return fr
	}

	if hit := tusPreScreen(ctx, e.contentChecker(), preflightTimeout(e.Ingest.PreflightTimeoutSecs, config.DefaultPreflightTimeoutSecs), &it.pass.dedup, it.srcPath, w.FullHash); hit != nil {
		return skipInPlaceKnown(fr, hit)
	}

	it.preScreened = true
	resp, err, stop := e.uploadLocalCopyRetry(ctx, it.srcPath, w, it)
	if stop != nil {
		if it.pass != nil {
			it.pass.stopped = stop
		}
		// No queue row will take an interrupted tus upload's URL.
		tusAbandon(context.WithoutCancel(ctx), e.Uploader, tusInterruptedURL(err))
		return e.holdInPlace(fr, it, holdReasonAfterUploadError(err))
	}
	if heldAfterUploadError(err) {
		reason := holdReasonAfterUploadError(err)
		if it.pass.hold == "" {
			slog.Warn("upload: the server cannot take uploads; holding back the rest of this import", "reason", string(reason), "path", it.srcPath, "err", err)
			it.pass.hold = reason
		}
		// No queue row will take an interrupted tus upload's URL.
		tusAbandon(context.WithoutCancel(ctx), e.Uploader, tusInterruptedURL(err))
		return e.holdInPlace(fr, it, reason)
	}
	if err != nil {
		fr.Err = fmt.Errorf("upload %s: %w", it.srcPath, err)
		return fr
	}
	// The hash sent is the hash of the bytes read earlier: a source that
	// moved on since is not what the server now holds.
	if after, err := sourceStamp(it.srcPath); err != nil || !sameStamp(before, after) {
		fr.Err = fmt.Errorf("%s changed during its upload (node %s) -- run the import again", it.srcPath, resp.NodeUUID)
		return fr
	}
	if resp.TrashedOnServer() || strings.EqualFold(resp.Status, "DEDUPLICATED") {
		return skipInPlaceKnown(fr, resp)
	}
	fr.NodeUUID = resp.NodeUUID
	fr.ArchivePath = resp.RelativePath
	return fr
}

// inPlaceFinalName is the name the server gave an in-place master, which
// its sidecars take their stem from.
func inPlaceFinalName(fr FileResult) string {
	if fr.ArchivePath == "" {
		return ""
	}
	return path.Base(fr.ArchivePath)
}
