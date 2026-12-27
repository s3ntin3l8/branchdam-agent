package tray

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// RunStartupServerProbe probes the server at once and, while it cannot be
// reached, again after each of delays. It blocks until the sequence ends, so
// the caller runs it in its own goroutine.
//
// A transport failure with a retry left is not stored, so Status().ServerProbe
// stays nil ("not checked yet") rather than reporting a server that is only
// not reachable for the first moments of a new process. The first success, any
// answer from the server, and the last attempt's failure are stored. The
// sequence also ends when ctx does, when no probe is configured, or when
// another probe has stored a success.
func (r *Runner) RunStartupServerProbe(ctx context.Context, delays []time.Duration) {
	for attempt := 1; r.startupProbeAttempt(ctx, attempt, attempt <= len(delays)); attempt++ {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delays[attempt-1]):
		}
	}
}

// startupProbeAttempt makes one attempt of RunStartupServerProbe and reports
// whether to try again. It holds probeMu for the attempt only, and waits for
// a probe already running rather than skipping, so that probe's success is
// seen here and never overwritten.
func (r *Runner) startupProbeAttempt(ctx context.Context, attempt int, retriesLeft bool) (retry bool) {
	r.probeMu.Lock()
	defer r.probeMu.Unlock()

	r.mu.Lock()
	probe, succeeded := r.probe, r.probeSucceeded
	r.mu.Unlock()
	if probe == nil || succeeded || ctx.Err() != nil {
		return false
	}

	result := r.runProbe(ctx, probe)
	if ctx.Err() != nil {
		return false // shutting down: the failure says nothing about the server
	}
	if result.OK {
		if attempt > 1 {
			slog.Info("tray: server reached on retry", "attempt", attempt)
		}
		r.storeProbe(result)
		return false
	}
	slog.Warn("tray: startup server probe failed", "attempt", attempt, "err", result.Err)
	if retriesLeft && unreachable(result.Err) {
		return true
	}
	r.storeProbe(result)
	return false
}

// unreachable reports that err means no answer came from the server. A
// redirect is transport-class to branchdam.IsTransportError but is an answer
// that retrying will not change.
func unreachable(err error) bool {
	var redirect *branchdam.RedirectError
	if errors.Is(err, ErrProbeRedirected) || errors.As(err, &redirect) {
		return false
	}
	return branchdam.IsTransportError(err)
}
