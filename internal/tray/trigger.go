package tray

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/agentlog"
	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/eject"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

// TriggerIngest runs one IngestCard pass over cardPath through the same
// Engine the headless `ingest` subcommand uses, records the outcome, and
// returns it. Safe to call from a menu-click handler or from the
// card-detection watch loop -- both paths in run_supported.go go through
// this single method, and it now also serializes them: a call blocks
// until any other in-flight ingest (from either path) has finished, via
// gate. Manual triggers bypass the confirmation dialog and session skip set.
// While paused (issue #83) nothing new starts: a manual call returns
// Err = ErrPaused and a detection-driven one is held for the next resume.
// See skipPaused.
//
// If the archive destination is probed and found unreachable:
//   - In upload mode (SetUploadMode), it runs IngestCard with an unreachable
//     upload hold: every file is read once into a verified local copy and
//     its upload queued (or Deferred without a queue). Never
//     IngestCardOffline.
//   - In NAS mode with offline queueing available (queueReader != nil and
//     SetOfflineFallback not off), it transparently falls back to
//     IngestCardOffline.
//   - Otherwise it records an error and invokes the registered error
//     notification handler.
func (r *Runner) TriggerIngest(ctx context.Context, cardPath string) IngestSummary {
	return r.triggerIngest(ctx, cardPath, false, false)
}

// TriggerIngestNoWait is TriggerIngest that never waits for Runner.gate: if
// the gate is held it returns at once with Err = ErrGateBusy and ingests
// nothing. The window's ingest-start batch uses it so a prune or update
// that takes the gate between two volumes ends the batch instead of
// leaving it blocked behind the gate, where CancelIngest cannot reach it.
func (r *Runner) TriggerIngestNoWait(ctx context.Context, cardPath string) IngestSummary {
	return r.triggerIngest(ctx, cardPath, false, true)
}

// TriggerDetectedIngest runs one IngestCard pass for a newly detected card
// path. If an IngestGate is configured, it prompts the operator for
// confirmation (or checks the allow-list) before proceeding. Explicitly
// skipped volumes are added to the session skip set and ignored until removed.
func (r *Runner) TriggerDetectedIngest(ctx context.Context, cardPath string) IngestSummary {
	return r.triggerIngest(ctx, cardPath, true, false)
}

// gateBusy is TriggerIngestNoWait's answer when the gate is held. The
// window shows only the last completed ingest, so the operator is told
// with a notification that the card was not ingested.
func (*Runner) gateBusy(cardPath string, notifyErr func(title, msg string)) IngestSummary {
	if notifyErr != nil {
		notifyErr("branchDAM Ingest", fmt.Sprintf("%s was not ingested: another ingest, a prune or an update is running. Start it again once that finishes.", volumeName(cardPath)))
	}
	return IngestSummary{CardPath: cardPath, Err: ErrGateBusy}
}

func (r *Runner) triggerIngest(ctx context.Context, cardPath string, isDetection, noWait bool) IngestSummary {
	acquireGate := func() bool { r.lockGate(); return true }
	if noWait {
		acquireGate = r.tryLockGate
	}
	if sum, skip := r.skipPaused(cardPath, isDetection, noWait); skip {
		return sum
	}
	if r.ConfigIncomplete() {
		slog.Info("tray: config incomplete, skipping ingest", "path", agentlog.Sanitize(cardPath))
		return IngestSummary{CardPath: cardPath, Err: ErrConfigIncomplete}
	}
	// A detection is for the volume that was reported. If that one has gone,
	// or goes while the prompt is open or the gate is busy, neither the
	// answer nor the eject applies to what takes its place, which the
	// detector offers itself.
	removals := r.offeredRemovals(ctx, cardPath)
	if isDetection && r.removalCount(cardPath) != removals {
		return IngestSummary{CardPath: cardPath}
	}
	if isDetection {
		r.mu.Lock()
		if r.skipped != nil && r.skipped[cardPath] {
			r.mu.Unlock()
			return IngestSummary{CardPath: cardPath}
		}
		gate := r.ingestGate
		r.mu.Unlock()

		if gate != nil {
			proceed, err := gate.Confirm(ctx, cardPath, volumeName(cardPath))
			// A detector restart killed the prompt, whether the gate
			// reports that as an error or a decline: no answer.
			if ctx.Err() != nil && (err != nil || !proceed) {
				r.forgetDetected(cardPath)
				return IngestSummary{CardPath: cardPath, Err: ctx.Err()}
			}
			// The prompt failed or timed out: the card is not offered
			// again until it is re-inserted, so say it was not imported.
			if err != nil {
				r.mu.Lock()
				notifier := r.notifier
				r.mu.Unlock()
				if notifier != nil {
					notifier("branchDAM Agent", promptUnansweredNotice(volumeName(cardPath)))
				}
				return IngestSummary{CardPath: cardPath, Err: err}
			}
			if r.removalCount(cardPath) != removals {
				return IngestSummary{CardPath: cardPath}
			}
			if !proceed {
				r.mu.Lock()
				if r.removals[cardPath] != removals {
					r.mu.Unlock()
					return IngestSummary{CardPath: cardPath}
				}
				if r.skipped == nil {
					r.skipped = make(map[string]bool)
				}
				r.skipped[cardPath] = true
				r.mu.Unlock()
				return IngestSummary{CardPath: cardPath}
			}
		}
		// Paused while the prompt was open. A cancelled ctx is left to the
		// check below the gate, so the card is offered again instead.
		if ctx.Err() == nil {
			if sum, skip := r.skipPaused(cardPath, isDetection, noWait); skip {
				return sum
			}
		}
	}

	// The gate is taken before the mode flags are read and the archive
	// probe runs: Reconfigure applies the flags together with the engine
	// under this same gate, so one ingest always sees one config.
	if !acquireGate() {
		r.mu.Lock()
		notifyErr := r.notifyError
		r.mu.Unlock()
		return r.gateBusy(cardPath, notifyErr)
	}
	defer r.unlockGate()

	// The detector was restarted before this detection's ingest began (a
	// queued card of the same batch, or a wait for the gate): nothing was
	// read, so the next detector must offer the card again.
	if isDetection && ctx.Err() != nil {
		r.forgetDetected(cardPath)
		return IngestSummary{CardPath: cardPath, Err: ctx.Err()}
	}
	if isDetection && r.removalCount(cardPath) != removals {
		slog.Info("tray: detected volume was removed before its import began", "path", agentlog.Sanitize(cardPath))
		return IngestSummary{CardPath: cardPath}
	}
	// Paused while this ingest waited for the gate behind another one.
	if sum, skip := r.skipPaused(cardPath, isDetection, noWait); skip {
		return sum
	}

	r.mu.Lock()
	prober := r.archiveProber
	archiveRoot := r.archiveRoot
	hasQueue := r.queueReader != nil && !r.offlineFallbackOff
	uploadMode := r.uploadMode
	notifyErr := r.notifyError
	r.mu.Unlock()

	// In place is upload mode only: in NAS mode the request is dropped,
	// so the engine never sees it.
	inPlace := ingest.InPlaceOf(ctx)
	if inPlace && !uploadMode {
		slog.Warn("tray: in-place import requested in NAS mode; copying as usual", "path", agentlog.Sanitize(cardPath))
		ctx = ingest.WithoutInPlace(ctx)
		inPlace = false
	}

	summary := IngestSummary{CardPath: cardPath, InPlace: inPlace}
	reachable, probeHold := true, ingest.HoldReason("")
	if prober != nil {
		reachable, probeHold = prober(ctx, archiveRoot)
	}
	if !reachable && !uploadMode && !hasQueue {
		summary.StartedAt = time.Now()
		summary.Elapsed = 0
		msg := "NAS unreachable. Set offline.tier0ContainerRoot (with the offline queue on) to enable field ingest"
		summary.Err = errors.New(msg)
		if notifyErr != nil {
			notifyErr("branchDAM Ingest", msg)
		}
		r.mu.Lock()
		r.last = &summary
		r.mu.Unlock()
		return summary
	}
	if !reachable && !uploadMode {
		summary.Offline = true
	}
	summary.StartedAt = time.Now()

	var rep *importReporter
	r.mu.Lock()
	importClient := r.importClient
	reportInterval := r.importReportInterval
	reportTimeout := r.importReportTimeout
	r.mu.Unlock()
	if reachable && importClient != nil {
		rep = newImportReporter(importClient, cardPath, summary.StartedAt, reportInterval, reportTimeout)
		r.mu.Lock()
		r.activeImport = rep
		r.mu.Unlock()
		defer func() {
			r.mu.Lock()
			if r.activeImport == rep {
				r.activeImport = nil
			}
			r.mu.Unlock()
			rep.Finish(summary)
		}()
	}

	r.lastProgress.Store(nil)
	r.lastRunProgress.Store(nil)
	r.setBusy(true, cardPath)
	defer func() {
		r.lastProgress.Store(nil)
		r.lastRunProgress.Store(nil)
		r.setBusy(false, "")
	}()

	// CancelIngest signals the walk to stop after the in-flight file and
	// its sidecars finish (ingest.WithFileBoundaryCancel). Those files
	// finish copying, verifying and registering or queueing.
	ingestCtx, stop := ingest.WithFileBoundaryCancel(ctx)
	r.mu.Lock()
	ingester := r.ingester
	r.ingestStop = stop
	r.ingestStopRequested = false
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.ingestStop = nil
		r.ingestStopRequested = false
		r.mu.Unlock()
		stop()
	}()
	r.wireProgress(ingester, cardPositionFrom(ctx))

	// A stopped walk returns its partial result alongside the error, so
	// the files are counted whether or not err is set (every other error
	// comes back with an empty result).
	if reachable || uploadMode {
		cardCtx := ingestCtx
		if !reachable {
			// Upload mode with the server unreachable: hold every upload
			// back from the start rather than let each one time out.
			if probeHold == "" {
				probeHold = ingest.HoldUnreachable
			}
			slog.Info("tray: server unusable, ingesting with uploads queued", "reason", string(probeHold), "path", agentlog.Sanitize(cardPath))
			cardCtx = ingest.WithUploadHold(ingestCtx, probeHold)
		}
		result, err := ingester.IngestCard(cardCtx, cardPath)
		summary.Elapsed = time.Since(summary.StartedAt)
		if err != nil {
			summary.Err = err
			summary.Canceled = errors.Is(err, ingest.ErrCanceled)
			// The run was refused before a byte was read: say why, plainly.
			var noRoom *ingest.InsufficientServerSpaceError
			if errors.As(err, &noRoom) && notifyErr != nil {
				notifyErr("branchDAM Ingest", fmt.Sprintf("%s was not imported: %s", volumeName(cardPath), noRoom.Error()))
			}
		}
		for _, f := range result.Files {
			if f.Duplicate {
				summary.Duplicates++
			}
			switch {
			case f.Err != nil:
				summary.Failed++
			case f.UploadQueueID != "" && !f.Deferred:
				summary.Queued++
				switch f.HoldReason {
				case ingest.HoldUnreachable:
					summary.QueuedUnreachable++
				case ingest.HoldRedirected:
					summary.QueuedRedirected++
				case ingest.HoldStorageFull:
					summary.QueuedStorageFull++
					summary.StorageFull = true
				}
			case f.Deferred:
				summary.Deferred++
				switch f.HoldReason {
				case ingest.HoldUnreachable:
					summary.DeferredUnreachable++
				case ingest.HoldRedirected:
					summary.DeferredRedirected++
				case ingest.HoldStorageFull:
					summary.DeferredStorageFull++
					summary.StorageFull = true
				}
			case f.TrashedOnServer:
				summary.TrashedOnServer++
			case f.Skipped:
				summary.Skipped++
			default:
				summary.Submitted++
			}
		}
	} else {
		result, err := ingester.IngestCardOffline(ingestCtx, cardPath)
		summary.Elapsed = time.Since(summary.StartedAt)
		if err != nil {
			summary.Err = err
			summary.Canceled = errors.Is(err, ingest.ErrCanceled)
		}
		// No Deferred arm: offline ingest never uploads (the archive copy
		// and registration wait in queue.db for the drain), so a metered
		// connection cannot hold anything back here and OfflineFileResult
		// has no Deferred flag.
		for _, f := range result.Files {
			if f.Duplicate {
				summary.Duplicates++
			}
			switch f.Outcome() {
			case ingest.OfflineOutcomeFailed:
				summary.Failed++
			case ingest.OfflineOutcomeResumed:
				summary.Resumed++
			case ingest.OfflineOutcomeSkipped:
				if f.TrashedOnServer {
					summary.TrashedOnServer++
				} else {
					summary.Skipped++
				}
			case ingest.OfflineOutcomeQueued:
				summary.Submitted++
			}
		}
	}

	r.mu.Lock()
	r.last = &summary
	notifier := r.notifier
	autoEject := r.autoEject
	ejectFn := r.ejectFn
	isMountPointFn := r.isMountPointFn
	cardRoots := append([]string(nil), r.watchDirs...)
	destRoots := []string{r.archiveRoot, r.scratchDir, r.inbox.dir}
	r.mu.Unlock()

	volName := volumeName(cardPath)
	if isMountPointFn == nil {
		isMountPointFn = eject.IsMountPoint
	}

	// A user cancel or a shutdown (ctx) is not a failure to report. A
	// full server was already reported above, when the run was refused.
	var noRoom *ingest.InsufficientServerSpaceError
	failed := summary.Err != nil || summary.Failed > 0
	if failed && !summary.Canceled && ctx.Err() == nil && !errors.As(summary.Err, &noRoom) && notifier != nil {
		keepCard := !summary.InPlace && (isDetection || isOnCardVolume(cardPath, cardRoots, destRoots...))
		notifier("branchDAM Agent", failedNotice(summary, volName, keepCard))
	}

	if summary.Deferred > 0 && notifier != nil {
		notifier("branchDAM Agent", deferredNotice(summary, volName))
	}

	if r.removalCount(cardPath) == removals && shouldAutoEject(autoEject, isDetection, cardPath, cardRoots, destRoots, summary, isMountPointFn) {
		if ejectFn == nil {
			ejectFn = eject.Eject
		}
		if err := r.ejectHoldingPath(cardPath, ejectFn); err != nil {
			slog.Error("failed to eject card", "card", agentlog.Sanitize(cardPath), "err", agentlog.Sanitize(err.Error()))
			if notifier != nil {
				notifier("branchDAM Agent", "Eject failed — please eject manually")
			}
		} else {
			if notifier != nil {
				msg := fmt.Sprintf("%s ejected — safe to remove", volName)
				if summary.Queued > 0 {
					msg += "; " + queuedClause(summary)
				}
				notifier("branchDAM Agent", msg)
			}
		}
	} else if notifier != nil && summary.OK() && summary.Submitted+summary.Queued > 0 {
		action := "imported"
		if summary.Offline {
			action = "queued offline"
		}
		var msg string
		switch summary.Submitted {
		case 0:
			// Only queued uploads: nothing has reached the server yet.
		case 1:
			msg = fmt.Sprintf("1 photo %s from %s", action, volName)
		default:
			msg = fmt.Sprintf("%d photos %s from %s", summary.Submitted, action, volName)
		}
		if summary.Queued > 0 {
			q := queuedClause(summary)
			if msg == "" {
				msg = fmt.Sprintf("%s from %s", q, volName)
			} else {
				msg += ", " + q
			}
		}
		notifier("branchDAM Agent", msg)
	}

	return summary
}

// promptUnansweredNotice is the notification for a detected card whose
// import prompt ended without an answer.
func promptUnansweredNotice(volName string) string {
	return fmt.Sprintf("%s was not imported: the import prompt closed without an answer -- use Ingest now", volName)
}

// failedNotice is the notification for a run that failed, wholly or for some
// of its files. keepCard is false for an import that has no card behind it.
func failedNotice(s IngestSummary, volName string, keepCard bool) string {
	advice := "run the import again"
	if keepCard {
		advice = "keep the card"
	}
	switch s.Failed {
	case 0:
		return fmt.Sprintf("Import of %s failed -- %s", volName, advice)
	case 1:
		return fmt.Sprintf("1 file from %s was not imported -- %s", volName, advice)
	default:
		return fmt.Sprintf("%d files from %s were not imported -- %s", s.Failed, volName, advice)
	}
}

// queuedClause is the notification wording for uploads recorded in queue.db
// that Drain sends later, one part per hold reason: once the connection is
// unmetered, or once the server is reachable again.
func queuedClause(s IngestSummary) string {
	var parts []string
	if n := s.QueuedUnreachable; n > 0 {
		parts = append(parts, fmt.Sprintf("%d queued — server unreachable, uploads automatically", n))
	}
	if n := s.QueuedRedirected; n > 0 {
		parts = append(parts, fmt.Sprintf("%d queued — server redirects, correct server.baseUrl to upload", n))
	}
	if n := s.QueuedStorageFull; n > 0 {
		parts = append(parts, fmt.Sprintf("%d queued — server storage full, uploads automatically once there is room", n))
	}
	if n := s.Queued - s.QueuedUnreachable - s.QueuedRedirected - s.QueuedStorageFull; n > 0 {
		parts = append(parts, fmt.Sprintf("%d queued for upload on an unmetered connection", n))
	}
	return strings.Join(parts, ", ")
}

// deferredNotice is the notification for files whose upload was held back
// with no queue row: the card is the only other copy, so it is not ejected.
func deferredNotice(s IngestSummary, volName string) string {
	if s.InPlace {
		return inPlaceDeferredNotice(s, volName)
	}
	var parts []string
	if n := s.DeferredUnreachable; n > 0 {
		parts = append(parts, fmt.Sprintf("%d file(s) from %s could not be uploaded (server unreachable)", n, volName))
	}
	if n := s.DeferredRedirected; n > 0 {
		parts = append(parts, fmt.Sprintf("%d file(s) from %s could not be uploaded (server redirects -- correct server.baseUrl)", n, volName))
	}
	if n := s.DeferredStorageFull; n > 0 {
		parts = append(parts, fmt.Sprintf("%d file(s) from %s could not be uploaded (server storage full)", n, volName))
	}
	if n := s.Deferred - s.DeferredUnreachable - s.DeferredRedirected - s.DeferredStorageFull; n > 0 {
		parts = append(parts, fmt.Sprintf("%d file(s) from %s are waiting for an unmetered connection", n, volName))
	}
	return strings.Join(parts, "; ") + " -- card not ejected; re-insert it to finish"
}

// inPlaceDeferredNotice is the notification for in-place files that were
// not uploaded. Nothing was queued and nothing was copied, so the only retry
// is another import of the same folder, which uploads just the files the
// server does not hold yet.
func inPlaceDeferredNotice(s IngestSummary, volName string) string {
	why := "a metered connection"
	switch {
	case s.DeferredUnreachable == s.Deferred:
		why = "the server being unreachable"
	case s.DeferredRedirected == s.Deferred:
		why = "a server redirect (correct server.baseUrl)"
	case s.DeferredStorageFull == s.Deferred:
		why = "the server being full"
	case s.DeferredRedirected > 0:
		why = "the connection or a server redirect (correct server.baseUrl)"
	case s.DeferredUnreachable+s.DeferredStorageFull > 0:
		why = "the connection or the server"
	}
	return fmt.Sprintf("%d file(s) from %s were not uploaded because of %s -- nothing was queued; run the import again later", s.Deferred, volName, why)
}

// TriggerDrain runs one internal/ingest.Drain pass via the configured
// Drainer, if one is wired and no other drain pass is currently running.
// drainMu is a DEDICATED mutex, deliberately never Runner.gate: gate is
// held for an ingest's or a self-update apply's entire duration, and a 5s
// drain timer sharing it would drop every tick during the exact window
// the queue is filling (an ingest in progress), while a drain pass holding
// gate across a slow NAS archive copy would block an inserted card from
// ingesting for minutes. Drain is stateless across calls (per-row
// next-attempt timestamps in queue.db are the real backoff), so skipping a
// tick outright when a previous pass is still running -- rather than
// queuing behind it -- is always safe and is what keeps concurrent passes
// from ever piling up. ran=false covers "not configured", "already
// running", "ingest paused", and "config incomplete" (the dummy client
// used while required fields are missing -- see ConfigIncomplete); the
// caller (a timer tick or a menu click) treats all four the same way:
// nothing to show beyond what Status() already reports.
func (r *Runner) TriggerDrain(ctx context.Context) (summary DrainSummary, ran bool) {
	if r.paused.Load() {
		return DrainSummary{}, false
	}
	if r.ConfigIncomplete() {
		return DrainSummary{}, false
	}
	if !r.drainMu.TryLock() {
		return DrainSummary{}, false
	}
	defer r.drainMu.Unlock()

	r.mu.Lock()
	drainer := r.drainer
	r.mu.Unlock()

	if drainer == nil {
		return DrainSummary{}, false
	}

	if metered, mErr := r.UploadGate(); metered {
		if mErr != nil {
			slog.Debug("metered probe failed, treating as metered (fail-closed)", "err", mErr)
		}
		slog.Info("upload skipped on metered connection")
		return DrainSummary{}, false
	}

	// Set inFlightDrain AFTER the nil-drainer guard. A periodic timer
	// tick on an unconfigured drainer must not flash "drain in
	// progress" to a concurrent Status() call; setting the flag here
	// ensures the flag is true only when an actual drain is running.
	r.mu.Lock()
	r.inFlightDrain = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.inFlightDrain = false
		r.mu.Unlock()
	}()

	summary, err := drainer.Drain(ctx)
	summary.At = time.Now()
	if err != nil {
		summary.Err = err
	}

	r.mu.Lock()
	// Preserve the prior successful LastHandshakeAt across failed
	// drain passes: the Drainer leaves summary.LastHandshakeAt zero
	// when HandshakeOK is false, but overwriting r.lastDrain with
	// that zero would erase "successful 4h ago" the moment a 5s
	// tick's handshake blip happens, which is exactly the freshness
	// signal the status page's "last handshake" line is meant to
	// preserve. Key off the preserved stamp's non-zero state, not
	// the prior pass's HandshakeOK: at a 5s drain cadence any outage
	// >~10s would otherwise wipe the signal after a single recovery
	// blip already preserved it once (Hermes review on PR #148:
	// keying on r.lastDrain.HandshakeOK only survives ONE
	// consecutive failure, because after the carry-forward the prior
	// summary's HandshakeOK is false, so a second failure drops the
	// stamp). Initial failures (no prior successful stamp) stay at
	// zero -- the "never completed a successful handshake" sentinel
	// per DrainSummary.LastHandshakeAt's doc.
	if summary.LastHandshakeAt.IsZero() && r.lastDrain != nil && !r.lastDrain.LastHandshakeAt.IsZero() {
		summary.LastHandshakeAt = r.lastDrain.LastHandshakeAt
	}
	r.lastDrain = &summary
	r.mu.Unlock()
	r.noteAccountState(summary.AccountDisabled, summary.HandshakeOK)

	// Cross-session persistence hook (issue #149): on every
	// successful drain pass, ask the registered callback to write
	// the just-stamped LastHandshakeAt to the runtime state file.
	// The callback is allowed to fail (logged via slog from the
	// call site) and panic (recovered here): a misbehaving save
	// must not corrupt the drain pass's own return value, which
	// is the trigger timer's only signal that the pass completed.
	// We deliberately do this AFTER r.mu.Unlock() so a slow save
	// (e.g. a slow SMB share holding runtime.json) does not block
	// the next drain pass from acquiring the mutex.
	//
	// The callback is read via an atomic.Pointer (not
	// r.onSuccessfulHandshake under r.mu) so a future
	// SetOnSuccessfulHandshake swap from a settings-reload hook
	// does not race the read here: at worst, a swap that lands
	// between the Load and the call uses the *old* callback for
	// this one drain pass and the *new* one from the next pass
	// onward -- the freshness signal lands at one of the two
	// configured destinations, never lost, which is the only
	// invariant the persistence hook actually owns.
	cbPtr := r.onSuccessfulHandshake.Load()
	if summary.HandshakeOK && cbPtr != nil {
		cb := *cbPtr
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					slog.Error("onSuccessfulHandshake callback panicked; runtime state will not be persisted this pass", "panic", rec)
				}
			}()
			if err := cb(summary.LastHandshakeAt); err != nil {
				slog.Warn("runtime state save failed; the last-handshake signal will not survive the next restart", "err", err)
			}
		}()
	}

	return summary, true
}

// TriggerPrune runs one internal/prune.Pass pass via the configured
// Pruner, if one is wired and TryLockIdle succeeds. Unlike TriggerDrain,
// this DOES share Runner.gate (via TryLockIdle) with ingest and
// self-update: prune deletes from ingest.LocalEditRoot while an ingest
// writes into it, the real hazard a shared process introduces that
// `prune -watch` running standalone never had to guard against. Skipping
// a busy tick is safe at prune's own (much longer) cadence.
func (r *Runner) TriggerPrune(ctx context.Context) (summary PruneSummary, ran bool) {
	if r.paused.Load() {
		return PruneSummary{}, false
	}
	if r.ConfigIncomplete() {
		return PruneSummary{}, false
	}
	release, ok := r.TryLockIdle()
	if !ok {
		return PruneSummary{}, false
	}
	defer release()

	r.mu.Lock()
	pruner := r.pruner
	r.mu.Unlock()

	if pruner == nil {
		return PruneSummary{}, false
	}

	// Set inFlightPrune AFTER the nil-pruner guard. A menu-click
	// TriggerPrune on an unconfigured pruner must not briefly report
	// prune-in-flight to a concurrent Status() call; setting the flag
	// here ensures the flag is true only when an actual prune is running.
	r.mu.Lock()
	r.inFlightPrune = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.inFlightPrune = false
		r.mu.Unlock()
	}()

	pruneStart := time.Now()
	summary, err := pruner.Prune(ctx)
	summary.At = time.Now()
	summary.Duration = summary.At.Sub(pruneStart)
	if err != nil {
		summary.Err = err
	}

	r.mu.Lock()
	r.lastPrune = &summary
	r.mu.Unlock()

	return summary, true
}

// TriggerServerProbe runs one ServerProbe.Probe call, if one is wired and
// no other probe is already running. Deliberately mirrors TriggerPrune's
// shape (its own dedicated probeMu, not Runner.gate -- a connectivity
// check has nothing to do with an in-flight ingest or self-update) with
// two differences:
//
//  1. NOT gated on r.paused.Load() or r.ConfigIncomplete(). Pause exists to
//     suspend automatic card detection and queue draining (shoot-mode,
//     issue #83) -- it says nothing about whether an operator should be
//     able to click "Test connection" mid-shoot. ConfigIncomplete is set
//     the moment ingest.localEditRoot/archiveRoot/pathMappings are
//     missing, but confirming the server half (baseUrl/apiKey/agentId)
//     already works is exactly the diagnostic an operator needs *while*
//     still filling in the storage half -- gating this the same way
//     TriggerDrain/TriggerPrune are would reproduce this very bug for a
//     second, unrelated pill.
//  2. No carry-forward of a prior result on failure (unlike TriggerDrain's
//     LastHandshakeAt preservation): a probe is a point-in-time check,
//     and a stale "reachable" surviving a real outage would be actively
//     misleading for what this exists to answer.
func (r *Runner) TriggerServerProbe(ctx context.Context) (result ProbeResult, ran bool) {
	if !r.probeMu.TryLock() {
		return ProbeResult{}, false
	}
	defer r.probeMu.Unlock()

	r.mu.Lock()
	probe := r.probe
	r.mu.Unlock()

	if probe == nil {
		return ProbeResult{}, false
	}

	r.mu.Lock()
	r.inFlightProbe = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.inFlightProbe = false
		r.mu.Unlock()
	}()

	version, err := probe.Probe(ctx)
	disabled := errors.Is(err, branchdam.ErrAccountDisabled)
	r.noteAccountState(disabled, err == nil)
	if disabled {
		err = accountDisabledError{}
	}
	result = ProbeResult{At: time.Now(), Version: version, Err: err, OK: err == nil, Redirected: errors.Is(err, ErrProbeRedirected)}

	r.mu.Lock()
	r.lastProbe = &result
	r.mu.Unlock()

	return result, true
}

// TriggerSync runs one Sync pass for id via the registered
// IntegrationSyncer, if one is wired and no other pass for the SAME id is
// currently running. ran=false covers both "not registered" (mirrors a nil
// Drainer/Pruner) and "already running" (mirrors TriggerDrain's own
// skip-don't-queue contract) -- a caller (a timer tick or a menu click)
// treats both identically: nothing new to show beyond what Status()
// already reports.
//
// Deliberately per-ID, not one shared mutex like drainMu: a Luminar sync in
// flight must never make a concurrent pass for a different integration
// (e.g. a future lrcat, issue #47) report skipped -- unrelated
// integrations must not block each other, only concurrent passes for the
// SAME id.
//
// Deliberately never shares Runner.gate either (unlike TriggerPrune): a
// sync only opens a third-party catalog read-only and POSTs edges -- it
// never touches ingest.ArchiveRoot or ingest.LocalEditRoot, so it has none
// of the hazard that makes TriggerPrune share gate with an ingest (prune
// deletes from LocalEditRoot while ingest writes into it). Sharing would
// instead cost twice: a scheduled sync tick dropped whenever a card
// happens to be mid-copy, and a slow catalog read blocking an inserted
// card from ingesting for its duration.
func (r *Runner) TriggerSync(ctx context.Context, id IntegrationID) (summary SyncSummary, ran bool) {
	r.mu.Lock()
	syncer := r.syncers[id]
	if syncer == nil {
		r.mu.Unlock()
		return SyncSummary{}, false
	}
	if r.syncInFlight[id] {
		r.mu.Unlock()
		return SyncSummary{}, false
	}
	r.syncInFlight[id] = true
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		delete(r.syncInFlight, id)
		r.mu.Unlock()
	}()

	summary, err := syncer.Sync(ctx)
	summary.At = time.Now()
	if err != nil {
		summary.Err = err
	}

	r.mu.Lock()
	stamped := summary
	r.lastSync[id] = &stamped
	r.mu.Unlock()

	cbPtr := r.onSuccessfulSync.Load()
	if err == nil && ctx.Err() == nil && summary.Err == nil && cbPtr != nil {
		if cb := *cbPtr; cb != nil {
			func() {
				defer func() {
					if rec := recover(); rec != nil {
						slog.Error("onSuccessfulSync callback panicked; runtime state will not be persisted this pass", "integration", agentlog.Sanitize(string(id)), "panic", rec)
					}
				}()
				if saveErr := cb(id, summary.At); saveErr != nil {
					slog.Warn("runtime state save failed; the last-sync signal will not survive the next restart", "integration", agentlog.Sanitize(string(id)), "err", saveErr)
				}
			}()
		}
	}

	// Resolve's confirmed scope is saved inside the syncer after the
	// server transaction succeeds. The runner stores only this summary;
	// it never guesses membership state from a tray-level callback.

	return summary, true
}

// TriggerHookInstall installs id's script hook via the registered
// HookInstaller, if one is wired and no other install for the SAME id is
// currently running -- ran=false covers both cases, mirroring TriggerSync's
// own contract exactly. On success (or failure), the result is cached via
// the same map SetHookState seeds, so Status() (and a later PR's menu)
// reflect the fresh state without ever calling Detect live.
func (r *Runner) TriggerHookInstall(ctx context.Context, id HookID) (state HookState, ran bool) {
	r.mu.Lock()
	installer := r.hookInstallers[id]
	if installer == nil {
		r.mu.Unlock()
		return HookState{}, false
	}
	if r.hookInFlight[id] {
		r.mu.Unlock()
		return HookState{}, false
	}
	r.hookInFlight[id] = true
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		delete(r.hookInFlight, id)
		r.mu.Unlock()
	}()

	state, err := installer.Install(ctx)
	state.At = time.Now()
	if err != nil {
		state.Err = err
	}

	r.mu.Lock()
	stamped := state
	r.hookState[id] = &stamped
	r.mu.Unlock()

	return state, true
}
