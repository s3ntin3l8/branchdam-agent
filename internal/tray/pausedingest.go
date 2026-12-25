package tray

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/s3ntin3l8/branchdam-agent/internal/agentlog"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

// ErrPaused is a manual ingest's answer while the tray is paused: nothing
// was read from the card or folder, and it is not retried on resume.
var ErrPaused = errors.New("ingest is paused -- resume it first")

// ErrQuitting is a manual ingest's answer once Quit was requested: nothing
// was read from the card or folder.
var ErrQuitting = errors.New("the agent is quitting -- start it again to import")

// SetQuitting records that Quit was requested. No new ingest starts after
// it; one already copying finishes. There is no way back.
func (r *Runner) SetQuitting() { r.quitting.Store(true) }

// Quitting reports whether SetQuitting was called.
func (r *Runner) Quitting() bool { return r.quitting.Load() }

// quittingNotice is the notification for an import that Quit refused.
func quittingNotice(cardPath string) string {
	return fmt.Sprintf("%s was not imported: the agent is quitting. Start it again, then import.", volumeName(cardPath))
}

// skipPaused is triggerIngest's pause gate (invariant 15), checked on entry,
// after the detection prompt and again once the gate is taken, because a
// Pause can land during either wait. It never affects an ingest that is
// already copying.
//
// A detection is held for the next resume (holdPausedInserts) rather than
// dropped: the detector won't report an unchanged volume again. If the tray
// resumed in between, nothing is held and the ingest goes ahead. A manual
// call returns ErrPaused; a noWait one has nobody reading its summary, so it
// also notifies, as gateBusy does.
//
// It is also the quit gate, at the same three points: once Quit is requested
// nothing new starts, and a detection is dropped rather than held, as there
// is no resume to offer it on.
func (r *Runner) skipPaused(cardPath string, isDetection, noWait bool) (IngestSummary, bool) {
	if r.quitting.Load() {
		slog.Info("tray: quitting, skipping ingest", "path", agentlog.Sanitize(cardPath))
		sum := IngestSummary{CardPath: cardPath}
		if !isDetection {
			sum.Err = ErrQuitting
			if noWait {
				r.mu.Lock()
				notify := r.notifyError
				r.mu.Unlock()
				if notify != nil {
					notify("branchDAM Ingest", quittingNotice(cardPath))
				}
			}
		}
		return sum, true
	}
	if !r.paused.Load() || (isDetection && !r.holdPausedInserts(ingest.Diff{Inserted: []string{cardPath}})) {
		return IngestSummary{}, false
	}
	slog.Info("tray: ingest paused, skipping", "path", agentlog.Sanitize(cardPath))
	sum := IngestSummary{CardPath: cardPath}
	if !isDetection {
		sum.Err = ErrPaused
		if noWait {
			r.mu.Lock()
			notify := r.notifyError
			r.mu.Unlock()
			if notify != nil {
				notify("branchDAM Ingest", pausedNotice(cardPath))
			}
		}
	}
	return sum, true
}

// pausedNotice is the notification for a manual import that Pause refused.
func pausedNotice(cardPath string) string {
	return fmt.Sprintf("%s was not imported: ingest is paused. Resume it, then start the import again.", volumeName(cardPath))
}

// ingestNowVolumes ingests each volume in vols in order, tagging each with
// its 1-based batch position and stopping if an ingest is canceled, Quit is
// requested, or one is refused because the tray is paused.
func (r *Runner) ingestNowVolumes(ctx context.Context, vols []string) {
	for i, vol := range vols {
		// A cancel (the window's "Cancel ingest") stops the whole batch, not
		// just the volume it landed on.
		sum := r.TriggerIngest(WithCardPosition(ctx, i+1, len(vols)), vol)
		var notice string
		switch {
		case errors.Is(sum.Err, ErrPaused):
			notice = pausedNotice(vol)
		case errors.Is(sum.Err, ErrQuitting):
			notice = quittingNotice(vol)
		}
		if notice != "" {
			r.mu.Lock()
			notify := r.notifyError
			r.mu.Unlock()
			if notify != nil {
				notify("branchDAM Ingest", notice)
			}
			return
		}
		if sum.Canceled {
			return
		}
	}
}
