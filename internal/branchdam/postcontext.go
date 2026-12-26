package branchdam

import (
	"context"
	"errors"
	"time"
)

// DetachDeadline returns a context bounded by timeout that outlives ctx's
// deadline but is still cancelled when ctx is cancelled. A sync pass uses it
// for the work that must finish after its timeout: a partial snapshot is still
// posted, while pausing or shutting down still aborts it.
//
// The abort only works for a cancel that arrives before ctx's deadline. Once
// that has expired, ctx.Err stays DeadlineExceeded, so a later cancel cannot
// be told apart from it and the returned context is bounded only by timeout.
func DetachDeadline(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	out, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	propagate := func() {
		if errors.Is(ctx.Err(), context.Canceled) {
			cancel()
		}
	}
	if ctx.Err() != nil {
		propagate()
		return out, cancel
	}
	stop := context.AfterFunc(ctx, propagate)
	return out, func() {
		stop()
		cancel()
	}
}
