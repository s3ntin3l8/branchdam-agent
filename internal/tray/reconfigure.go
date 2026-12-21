package tray

import (
	"context"
	"errors"
	"slices"

	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

// ReconfigureDetector stops any currently running Detector.Watch goroutine,
// waits for it to exit, and if roots is non-empty, starts a new Detector.Watch
// goroutine polling roots (issue #78). If ctx is non-nil, it becomes the parent context
// for the new detector goroutine (and future ReconfigureDetector calls);
// if ctx is nil, the previously registered parent context (or context.Background())
// is used.
func (r *Runner) ReconfigureDetector(ctx context.Context, roots []string) {
	r.detectorMu.Lock()
	defer r.detectorMu.Unlock()

	if ctx != nil {
		r.detectorBaseCtx = ctx
	}
	baseCtx := r.detectorBaseCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}

	if r.detectorCancel != nil {
		r.detectorCancel()
		if r.detectorDone != nil {
			<-r.detectorDone
		}
		r.detectorCancel = nil
		r.detectorDone = nil
	}

	r.mu.Lock()
	r.watchDirs = append([]string(nil), roots...)
	interval := r.detectorInterval
	if interval <= 0 {
		interval = ingest.DefaultPollInterval
	}
	r.mu.Unlock()

	// No roots stops the detector -- except where removable drives are
	// detected on their own (Windows), which needs no cardRoots at all.
	if len(roots) == 0 && !removableDriveDetection {
		return
	}

	// Same volume selection as IngestNowVolumes: a disk holding the archive
	// or local edit root is never offered as a card, whichever path asks.
	requireDCIM := r.detectorRequireDCIM
	settleWait := r.detectorSettle
	listFn := r.detectorListFn

	dctx, cancel := context.WithCancel(baseCtx)
	r.detectorCancel = cancel
	r.detectorRunningInterval = interval
	r.detectorRunningRequireDCIM = requireDCIM
	r.detectorRunningSettle = settleWait
	done := make(chan struct{})
	r.detectorDone = done
	detectorRoots := append([]string(nil), roots...)
	r.mu.Lock()
	known := make([]string, 0, len(r.detectedVolumes))
	for v := range r.detectedVolumes {
		known = append(known, v)
	}
	r.mu.Unlock()
	if listFn == nil {
		listFn = func() ([]string, error) {
			r.mu.Lock()
			destRoots := []string{r.archiveRoot, r.scratchDir}
			r.mu.Unlock()
			kept, _ := selectCardVolumes(detectorRoots, requireDCIM, destRoots...)
			return kept, nil
		}
	}
	offerDetected := func(paths []string) {
		for i, path := range paths {
			r.TriggerDetectedIngest(WithCardPosition(dctx, i+1, len(paths)), path)
			r.mu.Lock()
			cb := r.onCardIngested
			r.mu.Unlock()
			if cb != nil {
				cb()
			}
		}
	}
	detector := &ingest.Detector{
		Known:    known,
		List:     listFn,
		Interval: interval,
		OnTick: func() {
			ready := r.collectSettled(settleWait, r.now())
			if len(ready) == 0 {
				return
			}
			if r.holdPausedInserts(ingest.Diff{Inserted: ready}) {
				return
			}
			offerDetected(ready)
		},
	}
	go func() {
		defer close(done)
		err := detector.Watch(dctx, func(diff ingest.Diff) {
			r.recordDetected(diff)
			if len(diff.Removed) > 0 {
				r.mu.Lock()
				for _, path := range diff.Removed {
					r.removeSettling(path)
					delete(r.skipped, path)
				}
				r.mu.Unlock()
			}
			if r.holdPausedInserts(diff) {
				return
			}
			if len(diff.Inserted) == 0 {
				return
			}
			offerDetected(r.partitionForSettle(diff.Inserted, settleWait))
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			r.mu.Lock()
			handler := r.detectorErrHandler
			r.mu.Unlock()
			if handler != nil {
				handler(err)
			}
		}
	}()
}

// detectorStale reports whether a detector is running with a poll
// interval, DCIM requirement, or settle wait other than the one
// SetDetectorInterval / SetDetectorRequireDCIM / SetDetectorSettle last
// set.
func (r *Runner) detectorStale() bool {
	r.detectorMu.Lock()
	defer r.detectorMu.Unlock()
	want := r.detectorInterval
	if want <= 0 {
		want = ingest.DefaultPollInterval
	}
	return r.detectorCancel != nil &&
		(r.detectorRunningInterval != want ||
			r.detectorRunningRequireDCIM != r.detectorRequireDCIM ||
			r.detectorRunningSettle != r.detectorSettle)
}

// StopDetector cancels any running Detector.Watch goroutine and waits for it
// to exit.
func (r *Runner) StopDetector() {
	r.detectorMu.Lock()
	defer r.detectorMu.Unlock()

	if r.detectorCancel != nil {
		r.detectorCancel()
		if r.detectorDone != nil {
			<-r.detectorDone
		}
		r.detectorCancel = nil
		r.detectorDone = nil
	}
}

// Reconfigure swaps in a freshly built Ingester plus the watch/scratch
// description it should report going forward -- the guarded-rebuild
// mechanism issue #31's settings menu applies every hot-reloadable config
// change through, rather than giving each individual field (server URL,
// API key, archive/local roots, naming template, requireUnbuffered) its
// own bespoke hot-patch path. The swap happens under TriggerIngest's own
// gate, so a config reload can never race a card mid-copy.
//
// Reconfigure never waits for that gate. When it is free the swap happens
// before Reconfigure returns (applied == true). When an ingest (or a
// self-update) holds it, the call is recorded and applied by a background
// goroutine the moment the gate frees up, and Reconfigure returns false
// at once: a settings save during a long card copy must not hang the
// caller -- the Settings window's request would time out and report the
// agent as not running, though the change was saved. Only the newest
// pending call is applied; an older one it superseded never is, and its
// Ingester is Closed as soon as it is superseded (it was never installed,
// so no ingest can be using it). ReconfigurePending reports whether one
// is still waiting.
//
// The replaced Ingester is Closed (when it implements Close) right after
// the swap, still under the gate, so the old engine's exiftool pool
// doesn't outlive it -- no ingest can be using it at that point.
//
// When watchDirs differs from the current roots, or the running detector
// polls at an interval or DCIM requirement other than SetDetectorInterval's
// / SetDetectorRequireDCIM's latest (a reload that changed
// ingest.pollIntervalSecs or ingest.requireDCIM), the detector is
// restarted (ReconfigureDetector, issue #78) AFTER releasing gate, so
// waiting on the previous detector goroutine to exit cannot deadlock
// against an in-flight TriggerIngest call. Because the restart rides the
// applied Reconfigure, it never happens while an ingest holds the gate:
// restarting cancels the detector's context, which a detection-triggered
// ingest runs on.
//
// One field is deliberately NOT reconfigurable this way and is the
// caller's responsibility to treat as restart-required instead:
// tray.statusAddr (the embedded HTTP server's Listen() call already
// happened and is this tray's single-instance guard -- there's nothing to
// swap it into).
//
// Reconfigure carries no archive-mode flags: it leaves whatever the last
// applied ReconfigureWithModes set. Any caller rebuilding the engine from
// a new config must use ReconfigureWithModes so the flags and the engine
// stay paired.
func (r *Runner) Reconfigure(ingester Ingester, watchDirs []string, scratchDir string) (applied bool) {
	return r.reconfigure(ingester, watchDirs, scratchDir, nil)
}

// ReconfigureWithModes is Reconfigure that also carries the archive-mode
// flags: they are applied under the gate in the same step as the engine,
// never ahead of it, so an ingest cannot pair one config's flags with
// another's engine. A newer pending call supersedes an older one whole.
func (r *Runner) ReconfigureWithModes(ingester Ingester, watchDirs []string, scratchDir string, modes ArchiveModes) (applied bool) {
	return r.reconfigure(ingester, watchDirs, scratchDir, &modes)
}

func (r *Runner) reconfigure(ingester Ingester, watchDirs []string, scratchDir string, modes *ArchiveModes) (applied bool) {
	r.reconfigMu.Lock()
	displaced := r.reconfigPending
	r.reconfigPending = &pendingReconfig{
		ingester:   ingester,
		watchDirs:  append([]string(nil), watchDirs...),
		scratchDir: scratchDir,
		modes:      modes,
	}
	r.reconfigMu.Unlock()
	if displaced != nil {
		r.closeDisplacedIngester(displaced.ingester, ingester)
	}

	if r.gate.TryLock() {
		r.gateHeld.Store(true)
		r.applyPendingReconfigAndUnlock()
		return true
	}

	r.reconfigMu.Lock()
	startWaiter := !r.reconfigWaiting
	r.reconfigWaiting = true
	r.reconfigMu.Unlock()
	if startWaiter {
		go func() {
			r.lockGate()
			// Cleared before taking the pending call: a Reconfigure that
			// lands after this point either is taken below or, seeing no
			// waiter, starts its own.
			r.reconfigMu.Lock()
			r.reconfigWaiting = false
			r.reconfigMu.Unlock()
			r.applyPendingReconfigAndUnlock()
		}()
	}
	return false
}

// ReconfigurePending reports whether a Reconfigure call is still waiting
// for an in-flight ingest (or self-update) to release the gate.
func (r *Runner) ReconfigurePending() bool {
	r.reconfigMu.Lock()
	defer r.reconfigMu.Unlock()
	return r.reconfigPending != nil || r.reconfigApplying
}

// applyPendingReconfigAndUnlock applies the newest pending Reconfigure
// call, if any. Called with gate held; releases it before restarting the
// detector.
func (r *Runner) applyPendingReconfigAndUnlock() {
	r.reconfigMu.Lock()
	p := r.reconfigPending
	r.reconfigPending = nil
	if p != nil {
		r.reconfigApplying = true
	}
	r.reconfigMu.Unlock()
	if p == nil {
		r.unlockGate()
		return
	}

	r.mu.Lock()
	old := r.ingester
	rootsChanged := !slices.Equal(r.watchDirs, p.watchDirs)
	r.ingester = p.ingester
	r.wireProgress(p.ingester, CardPosition{Index: 1, Count: 1})
	r.scratchDir = p.scratchDir
	if m := p.modes; m != nil {
		r.archiveRoot = m.Root
		r.archiveProber = m.Prober
		r.uploadMode = m.UploadMode
		r.offlineFallbackOff = !m.OfflineFallback
	}
	if rootsChanged {
		r.watchDirs = p.watchDirs
	}
	r.mu.Unlock()

	if c, ok := old.(ingesterCloser); ok && old != p.ingester {
		c.Close()
	}
	r.unlockGate()

	r.reconfigMu.Lock()
	r.reconfigApplying = false
	r.reconfigMu.Unlock()

	if rootsChanged || r.detectorStale() {
		r.ReconfigureDetector(r.BaseContext(), p.watchDirs)
	}
}

// closeDisplacedIngester Closes the Ingester of a pending Reconfigure call
// that a newer one superseded before it was applied. Never installed, so
// nothing can be ingesting with it -- unless it is the one now current
// or the one replacing it (the same engine passed twice), which are left
// open.
func (r *Runner) closeDisplacedIngester(displaced, replacement Ingester) {
	if displaced == nil || displaced == replacement {
		return
	}
	r.mu.Lock()
	current := r.ingester
	r.mu.Unlock()
	if displaced == current {
		return
	}
	if c, ok := displaced.(ingesterCloser); ok {
		c.Close()
	}
}

// CloseIngester releases the current Ingester's resources (see
// ingesterCloser) -- for process shutdown. It does not wait for the gate:
// shutdown must not hang behind a card copy, and an ingest still running
// when its engine's exiftool pool closes falls back to one-shot exiftool
// forks (internal/exiftool.Pool.Execute) rather than failing.
func (r *Runner) CloseIngester() {
	r.mu.Lock()
	ing := r.ingester
	r.mu.Unlock()
	if c, ok := ing.(ingesterCloser); ok {
		c.Close()
	}
}

// wireProgress connects the Runner's progress callbacks to the underlying
// Engine if ingester is an *ingest.Engine.
func (r *Runner) wireProgress(ingester Ingester, pos CardPosition) {
	if eng, ok := ingester.(*ingest.Engine); ok && eng != nil {
		eng.Progress = func(e ingest.ProgressEvent) {
			ev := e
			r.lastProgress.Store(&ev)
			if rep := r.activeImportReporter(); rep != nil {
				rep.UpdateProgress(&ev)
			}
		}
		eng.RunProgress = func(p ingest.RunProgress) {
			rp := RunProgress{
				RunProgress: p,
				CardIndex:   pos.Index,
				CardCount:   pos.Count,
			}
			r.lastRunProgress.Store(&rp)
			if rep := r.activeImportReporter(); rep != nil {
				rep.UpdateRunProgress(&rp)
			}
		}
		eng.UploadPaused = func() bool { return r.paused.Load() }
	}
}
