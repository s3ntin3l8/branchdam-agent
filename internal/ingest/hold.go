package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// HoldReason is why upload mode held a file's upload back instead of
// sending it: the verified local copy is kept and, with a queue, recorded
// as an OriginUpload row Drain sends later (FileResult.Queued), else left
// Deferred.
type HoldReason string

const (
	// HoldMetered: ingest.pauseUploadOnMetered and a metered (or
	// unprobeable) connection.
	HoldMetered HoldReason = "metered"
	// HoldUnreachable: the server could not be reached -- the tray's probe
	// failed at card insert (WithUploadHold), or a transport-class error
	// (branchdam.IsTransportError) used up the pass's retry budget, which
	// latches the rest of the pass. Cancel or pause during a wait does not.
	HoldUnreachable HoldReason = "unreachable"
	// HoldRedirected: the server answered with a redirect
	// (*branchdam.RedirectError), at the tray's card-insert probe or on an
	// upload, which latches the rest of the pass. Waiting does not clear
	// it: the queued uploads go once server.baseUrl is corrected.
	HoldRedirected HoldReason = "redirected"
	// HoldStorageFull: the server answered an upload with 507 STORAGE_FULL.
	// The verified local copy is kept and queued without counting a retry,
	// and the pass latches so the rest of the card is held at once.
	HoldStorageFull HoldReason = "storage-full"
)

// deferredReason is the SkipReason of a held file that stayed Deferred (no
// queue row): re-inserting the card is the only retry. The metered text is
// unchanged from before hold reasons existed.
func deferredReason(r HoldReason) string {
	if r == HoldStorageFull {
		return "upload skipped: server storage full -- re-insert card to retry"
	}
	if r == HoldUnreachable {
		return "upload skipped: server unreachable -- re-insert card to retry"
	}
	if r == HoldRedirected {
		return "upload skipped: server redirects -- correct server.baseUrl, then re-insert card to retry"
	}
	return "upload skipped on metered connection -- re-insert card to retry"
}

// queuedReason is the SkipReason of a held file recorded in queue.db: Drain
// sends it without the card.
func queuedReason(r HoldReason) string {
	if r == HoldStorageFull {
		return "server storage full -- queued, uploads automatically once there is room"
	}
	if r == HoldUnreachable {
		return "server unreachable -- queued, uploads automatically"
	}
	if r == HoldRedirected {
		return "server redirects -- queued, correct server.baseUrl to upload"
	}
	return "metered connection -- queued, uploads automatically on an unmetered connection"
}

type uploadHoldKey struct{}

// WithUploadHold returns a ctx under which an upload-mode IngestCard holds
// every upload back for reason, as the metered gate does: the tray passes
// HoldUnreachable, or HoldRedirected, when its server probe failed at card insert, so the card
// is read once into verified local copies that are queued instead of each
// upload waiting for a timeout. It has no effect outside upload mode.
func WithUploadHold(ctx context.Context, reason HoldReason) context.Context {
	return context.WithValue(ctx, uploadHoldKey{}, reason)
}

// uploadHoldFrom is WithUploadHold's reason, or "" for none.
func uploadHoldFrom(ctx context.Context) HoldReason {
	r, _ := ctx.Value(uploadHoldKey{}).(HoldReason)
	return r
}

// UploadHoldOf is the hold WithUploadHold put on ctx, or "" for none --
// for a fake Ingester to observe what the tray asked for.
func UploadHoldOf(ctx context.Context) HoldReason {
	return uploadHoldFrom(ctx)
}

// errLocalCopyRead marks a read error of the agent's own local copy while
// an upload streams it. The HTTP client reports such an error inside a
// *url.Error, which branchdam.IsTransportError counts as transport-class;
// it is not -- the server may be fine and the local copy is what failed --
// so streamUpload checks for this first and fails the file instead of
// queueing a copy it could not read (and letting the card eject).
var errLocalCopyRead = errors.New("ingest: reading the local copy failed")

// localCopyReader marks every read error of r except io.EOF with
// errLocalCopyRead.
type localCopyReader struct{ r io.Reader }

func (l localCopyReader) Read(b []byte) (int, error) {
	n, err := l.r.Read(b)
	if err != nil && !errors.Is(err, io.EOF) {
		err = fmt.Errorf("%w: %w", errLocalCopyRead, err)
	}
	return n, err
}

// heldAfterUploadError reports whether a failed upload of a verified local
// copy means the server is unreachable or full (the copy is kept and
// queued), not that the file failed.
func heldAfterUploadError(err error) bool {
	if err == nil || errors.Is(err, errLocalCopyRead) {
		return false
	}
	return branchdam.IsStorageFull(err) || branchdam.IsTransportError(err)
}

// holdReasonAfterUploadError is the HoldReason of an upload for which
// heldAfterUploadError is true.
func holdReasonAfterUploadError(err error) HoldReason {
	if branchdam.IsStorageFull(err) {
		return HoldStorageFull
	}
	var redirect *branchdam.RedirectError
	if errors.As(err, &redirect) {
		return HoldRedirected
	}
	return HoldUnreachable
}
