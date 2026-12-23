package ingest

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// How long an upload pass waits out a transport-class failure (a restart,
// a proxy 503) before it latches HoldUnreachable and holds the rest of the
// run. The first wait is uploadRetryInitial; each later wait doubles, and
// none is longer than uploadRetryMaxWait. The waits add up to
// uploadRetryBudget.
const (
	uploadRetryInitial = 5 * time.Second
	uploadRetryMaxWait = 60 * time.Second
	uploadRetryBudget  = 10 * time.Minute
)

// errUploadPaused ends an upload-retry wait because the operator paused.
// It does not latch the pass: the file in hand is held, and the rest of
// the run is not marked unreachable.
var errUploadPaused = errors.New("ingest: upload paused during retry")

// helloer is the reachability check upload retries use when no ServerProbe
// is set: *branchdam.Client.Hello.
type helloer interface {
	Hello(ctx context.Context) (*branchdam.HelloResponse, error)
}

func (e *Engine) after(d time.Duration) <-chan time.Time {
	if e != nil && e.After != nil {
		return e.After(d)
	}
	return time.After(d)
}

// retryableTransport reports whether err is a transport-class upload
// failure worth waiting out. A local-copy read, a full disk and a redirect
// (only a config change clears it) are not.
func retryableTransport(err error) bool {
	if err == nil || errors.Is(err, errLocalCopyRead) || branchdam.IsStorageFull(err) {
		return false
	}
	var redirect *branchdam.RedirectError
	if errors.As(err, &redirect) {
		return false
	}
	return branchdam.IsTransportError(err)
}

// retryStop is why a wait must end before the budget: the caller's ctx,
// an operator cancel, or pause. nil means keep waiting.
func (e *Engine) retryStop(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := operatorStopRequested(ctx); err != nil {
		return err
	}
	if e != nil && e.UploadPaused != nil && e.UploadPaused() {
		return errUploadPaused
	}
	return nil
}

func operatorStopContext(ctx context.Context) context.Context {
	stop, _ := ctx.Value(fileBoundaryKey{}).(context.Context)
	return stop
}

// sleepUploadRetry waits d, or returns as soon as the run is cancelled or
// paused. The timer is Engine.After so tests do not sleep.
func (e *Engine) sleepUploadRetry(ctx context.Context, d time.Duration) error {
	if err := e.retryStop(ctx); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	timer := e.after(d)
	var stopC <-chan struct{}
	if stop := operatorStopContext(ctx); stop != nil {
		stopC = stop.Done()
	}
	var tick <-chan time.Time
	if e != nil && e.UploadPaused != nil {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		tick = ticker.C
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-stopC:
			return ErrCanceled
		case <-tick:
			if e.UploadPaused != nil && e.UploadPaused() {
				return errUploadPaused
			}
		case <-timer:
			return e.retryStop(ctx)
		}
	}
}

// serverReady reports whether the server is answering again. A nil error
// means the same file may be retried. ServerProbe wins; otherwise Hello.
func (e *Engine) serverReady(ctx context.Context) error {
	if e != nil && e.ServerProbe != nil {
		return e.ServerProbe(ctx)
	}
	if e != nil {
		if h, ok := e.Uploader.(helloer); ok {
			_, err := h.Hello(ctx)
			return err
		}
		if h, ok := e.Client.(helloer); ok {
			_, err := h.Hello(ctx)
			return err
		}
	}
	return errors.New("ingest: no server probe")
}

// waitToResumeUpload waits, probing between waits, until the server answers
// or the budget runs out. waited and backoff are the sequence so far: they
// bound every retry of this file, not just one wait. resume is false when
// the budget ran out (the caller latches). A non-nil error means cancel or
// pause: the caller holds this file and does not latch the pass.
func (e *Engine) waitToResumeUpload(ctx context.Context, path string, waited, backoff time.Duration) (bool, time.Duration, time.Duration, error) {
	if backoff <= 0 {
		backoff = uploadRetryInitial
	}
	slog.Info("server unavailable, waiting to resume upload", "path", path)
	for {
		if err := e.retryStop(ctx); err != nil {
			return false, waited, backoff, err
		}
		if waited >= uploadRetryBudget {
			return false, waited, backoff, nil
		}
		step := backoff
		if step > uploadRetryMaxWait {
			step = uploadRetryMaxWait
		}
		if remain := uploadRetryBudget - waited; step > remain {
			step = remain
		}
		if err := e.sleepUploadRetry(ctx, step); err != nil {
			return false, waited, backoff, err
		}
		waited += step
		if backoff < uploadRetryMaxWait {
			backoff *= 2
			if backoff > uploadRetryMaxWait {
				backoff = uploadRetryMaxWait
			}
		}
		if err := e.serverReady(ctx); err != nil {
			continue
		}
		slog.Info("server available, resuming upload", "path", path)
		return true, waited, backoff, nil
	}
}

// uploadLocalCopyRetry uploads p, and on a transport-class error waits for
// the server and retries the same file until the budget runs out. The budget
// covers the whole sequence, including retries whose probe succeeded but
// whose upload failed again. stop is set when cancel or pause ended the
// wait: err is then the transport error (its tus URL still valid) and the
// caller must not latch the pass.
func (e *Engine) uploadLocalCopyRetry(ctx context.Context, p string, w WriteResult, it uploadItem) (resp *branchdam.UploadResponse, err error, stop error) {
	var waited time.Duration
	backoff := uploadRetryInitial
	for {
		resp, err = e.uploadLocalCopy(ctx, p, w, it)
		if !retryableTransport(err) {
			return resp, err, nil
		}
		if it.pass != nil && it.pass.hold != "" {
			return nil, err, nil
		}
		var resume bool
		var waitErr error
		resume, waited, backoff, waitErr = e.waitToResumeUpload(ctx, it.srcPath, waited, backoff)
		if waitErr != nil {
			return nil, err, waitErr
		}
		if !resume {
			return nil, err, nil
		}
		// The interrupted tus upload will not be resumed: drop it before
		// the next create. A give-up keeps the URL for the queue row.
		tusAbandon(context.WithoutCancel(ctx), e.Uploader, tusInterruptedURL(err))
	}
}
