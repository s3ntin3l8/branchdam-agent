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
func (r *Runner) skipPaused(cardPath string, isDetection, noWait bool) (IngestSummary, bool) {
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
// its 1-based batch position and stopping if an ingest is canceled or
// refused because the tray is paused.
func (r *Runner) ingestNowVolumes(ctx context.Context, vols []string) {
	for i, vol := range vols {
		// A cancel (the window's "Cancel ingest") stops the whole batch, not
		// just the volume it landed on.
		sum := r.TriggerIngest(WithCardPosition(ctx, i+1, len(vols)), vol)
		if errors.Is(sum.Err, ErrPaused) {
			r.mu.Lock()
			notify := r.notifyError
			r.mu.Unlock()
			if notify != nil {
				notify("branchDAM Ingest", pausedNotice(vol))
			}
			return
		}
		if sum.Canceled {
			return
		}
	}
}
