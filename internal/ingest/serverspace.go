package ingest

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// ServerSpaceMargin is the free space an upload run leaves untouched on the
// server's ingest disk: branchDAM itself refuses a write that would leave
// less than this (1 GiB), so a run that fits only inside the margin would
// still be answered 507 STORAGE_FULL.
const ServerSpaceMargin int64 = 1 << 30

// serverSpaceTimeout bounds the handshake that reads the server's free
// space before an import run; a slow server must not hold the card back.
const serverSpaceTimeout = 10 * time.Second

// ServerSpaceFits reports whether need bytes fit in the free space of the
// server's ingest disk once ServerSpaceMargin is kept back.
func ServerSpaceFits(t branchdam.IngestTarget, need int64) bool {
	return need <= t.FreeBytes-ServerSpaceMargin
}

// ServerSpaceFull reports whether the server's ingest disk has no room for
// even the smallest upload: its free space is within the margin.
func ServerSpaceFull(t branchdam.IngestTarget) bool {
	return t.FreeBytes <= ServerSpaceMargin
}

// InsufficientServerSpaceError is IngestCard's refusal to start an upload
// run that cannot fit on the server's ingest disk. Nothing was read from the
// card or sent.
type InsufficientServerSpaceError struct {
	NeedBytes int64
	FreeBytes int64
}

func (e *InsufficientServerSpaceError) Error() string {
	return fmt.Sprintf("server storage full: this import needs %s but the server has only %s free (keeping a %s margin); free space on the server, then import again",
		formatBytes(e.NeedBytes), formatBytes(e.FreeBytes), formatBytes(ServerSpaceMargin))
}

// formatBytes renders n with a binary unit, one decimal place.
func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}

// handshaker is the optional part of Engine.Client that reads the handshake:
// the server's free space (ingestTarget) before an upload run, and its
// storage locations for content dedup (serverHeld).
type handshaker interface {
	Handshake(ctx context.Context, req branchdam.HandshakeRequest) (*branchdam.HandshakeResponse, error)
}

// Found by type assertion on Engine.Client, which would otherwise fail
// silently and turn content dedup off.
var _ handshaker = (*branchdam.Client)(nil)

// checkServerSpace refuses an upload run of totalBytes that does not fit on
// the server's ingest disk. It fails open: no handshake client, a failed
// handshake or a server that reports no ingestTarget ("unknown", not
// "full") lets the run go ahead, and a 507 mid-run still holds it.
func (e *Engine) checkServerSpace(ctx context.Context, totalBytes int64) error {
	h, ok := e.Client.(handshaker)
	if !ok || totalBytes <= 0 {
		return nil
	}
	hctx, cancel := context.WithTimeout(ctx, serverSpaceTimeout)
	defer cancel()
	hs, err := h.Handshake(hctx, branchdam.HandshakeRequest{AgentID: e.AgentID})
	if err != nil || hs == nil || hs.IngestTarget == nil {
		if err != nil {
			slog.Debug("upload: could not read the server's free space; not checking the run's size", "err", err)
		}
		return nil
	}
	// ingestTarget describes only the disk an upload naming no target lands
	// on. A configured target location other than that one has free space
	// the handshake does not report: unknown, so fail open and let a 507
	// hold the run.
	if loc := e.Ingest.UploadTargetLocationID; loc != 0 && loc != hs.IngestTarget.StorageLocationID {
		return nil
	}
	if ServerSpaceFits(*hs.IngestTarget, totalBytes) {
		return nil
	}
	return &InsufficientServerSpaceError{NeedBytes: totalBytes, FreeBytes: hs.IngestTarget.FreeBytes}
}
