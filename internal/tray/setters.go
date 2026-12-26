package tray

import (
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/eject"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

// SetPaused updates the manual ingest pause state and invokes onPauseChange if registered.
// Resuming (true -> false) also offers every card volume that was inserted
// while paused and is still mounted, through the same IngestGate path a
// live detection takes -- see offerCardsHeldDuringPause.
func (r *Runner) SetPaused(v bool) {
	was := r.paused.Swap(v)
	r.mu.Lock()
	cb := r.onPauseChange
	rep := r.activeImport
	r.mu.Unlock()
	if rep != nil && was != v {
		rep.SetPaused(v)
	}
	if cb != nil {
		cb(v)
	}
	if was && !v {
		r.offerCardsHeldDuringPause()
	}
}

// SetOnPauseChange registers a callback invoked when the pause state changes.
func (r *Runner) SetOnPauseChange(fn func(paused bool)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onPauseChange = fn
}

// SetConfigIncomplete marks the tray as running with an incomplete config.
// The tray starts in "setup mode" — triggerIngest, drain, and prune are
// all gated, and the icon/menu show a "not configured" state until all
// required fields are set.
func (r *Runner) SetConfigIncomplete(incomplete bool, missing []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.configIncomplete = incomplete
	r.missingFields = append([]string(nil), missing...)
	r.configRevision++ // called on startup and on every settings reload
}

// SetConfirmDestructive updates the live confirmDestructive flag so the
// operator's Settings toggle takes effect without a tray restart.
func (r *Runner) SetConfirmDestructive(v bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.confirmDestructive = v
}

// SetArchiveRoot updates the archive destination directory (ingest.archiveRoot)
// probed before an online ingest.
func (r *Runner) SetArchiveRoot(root string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.archiveRoot = root
}

// SetArchiveProber sets a custom reachability prober called before IngestCard.
// If nil, no probe is performed and IngestCard is called directly.
func (r *Runner) SetArchiveProber(prober ArchiveProber) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.archiveProber = prober
}

// SetUploadMode records whether ingest.uploadStream is on. In upload mode
// a failed archive probe means the server is unreachable: TriggerIngest
// then runs IngestCard under ingest.WithUploadHold with the prober's reason
// (HoldUnreachable or HoldRedirected), so the
// card is read once into verified local copies whose uploads are queued,
// and IngestCardOffline is never called.
func (r *Runner) SetUploadMode(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uploadMode = on
}

// SetInPlaceChooser wires the question "Import from folder…" asks after the
// folder is picked. It is asked in upload mode only; nil (or NAS mode)
// never asks and always copies.
func (r *Runner) SetInPlaceChooser(fn InPlaceChooser) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inPlaceChooser = fn
}

// SetOfflineFallback says whether NAS mode may fall back to
// IngestCardOffline when the archive is unreachable (it also needs the
// queue, SetQueueDeps). On by default; the tray turns it off when no
// offline.tier0ContainerRoot is set, which offline ingest needs.
func (r *Runner) SetOfflineFallback(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.offlineFallbackOff = !on
}

// SetErrorNotifier sets a callback invoked when an ingest cannot proceed
// (e.g. archive unreachable and no offline queue configured).
func (r *Runner) SetErrorNotifier(fn func(title, message string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notifyError = fn
}

// SetQueueDeps wires the offline-queue status readout and the drain/prune
// timers' targets (issue #32). Any of reader/drainer/pruner may be nil --
// see the Runner field doc comment above for why that is a normal,
// honestly-reported configuration, not an error condition.
func (r *Runner) SetQueueDeps(reader QueueReader, drainer Drainer, pruner Pruner) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queueReader = reader
	r.drainer = drainer
	r.pruner = pruner
}

// SetServerProbe wires (or clears, with a nil probe) the on-demand
// server-reachability check TriggerServerProbe drives. Unlike
// SetQueueDeps, this is called again on every settings reload
// (cmd/branchdam-agent's configSettings.reload) -- see the Runner field
// doc comment above for why a stale client here is a real staleness
// hazard that SetQueueDeps' own drainer/pruner never have to worry about.
func (r *Runner) SetServerProbe(probe ServerProbe) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// The notice describes the server and key the old probe used, so a
	// reload that keeps both leaves it up. Otherwise the next probe or
	// drain pass raises it again if it still applies.
	if !sameServer(r.probe, probe) {
		r.accountDisabled.Store(false)
	}
	r.probe = probe
	if probe == nil {
		// A stale "reachable" (or "unreachable") result must not survive
		// the server fields going from configured to unconfigured --
		// TriggerServerProbe's own doc comment ("a stale reachable
		// surviving a real outage would be actively misleading") applies
		// here too. Without this, an operator who blanks server.baseUrl
		// in Settings still sees the Server card reporting "reachable"
		// from before they cleared it, since TriggerServerProbe's own
		// nil-probe guard returns before ever touching r.lastProbe.
		r.lastProbe = nil
	}
}

// sameServer reports that two probes name the same server and key. A probe
// that names none matches nothing.
func sameServer(a, b ServerProbe) bool {
	ai, aok := a.(interface{ ServerIdentity() string })
	bi, bok := b.(interface{ ServerIdentity() string })
	return aok && bok && ai.ServerIdentity() == bi.ServerIdentity()
}

// SetOnSuccessfulHandshake registers a callback invoked after every
// TriggerDrain pass whose HandshakeOK is true, with the
// just-stamped summary.LastHandshakeAt as its argument. The
// callback may return an error; the error is logged at WARN level
// but does NOT propagate to the drain pass's return value -- a
// failing runtime state save (disk full, permission revocation)
// must never block a drain pass, since the freshness signal the
// state file preserves is non-critical and the in-memory
// carry-forward is the primary correctness layer (issue #149 AC:
// "failing os.WriteFile to the runtime state file should not block
// the drain pass"). A panicking callback is also recovered, for
// the same reason.
//
// Wired by runTrayCmd to internal/runtime.Save; nil disables
// the persistence side of issue #149 (the in-memory carry-forward
// in PR #148 stays in effect regardless, so this is never a
// correctness regression -- only a loss of cross-restart
// persistence).
func (r *Runner) SetOnSuccessfulHandshake(cb func(t time.Time) error) {
	r.onSuccessfulHandshake.Store(&cb)
}

// SetOnSuccessfulSync registers a callback invoked after every
// TriggerSync pass that ran (ran == true) and returned no error, with the
// integration ID and just-stamped summary.At. Errors are logged at WARN
// level and recovered panics at ERROR level, never propagating to or
// failing the sync pass.
func (r *Runner) SetOnSuccessfulSync(cb func(id IntegrationID, t time.Time) error) {
	r.onSuccessfulSync.Store(&cb)
}

// SetPauseUploadOnMetered sets whether queue drain and streaming upload
// operations should be deferred when connected to a metered network.
func (r *Runner) SetPauseUploadOnMetered(v bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pauseUploadOnMetered = v
}

// SetIsMeteredFunc overrides the network meteredness probe function (useful for tests).
func (r *Runner) SetIsMeteredFunc(fn func() (bool, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.isMeteredFn = fn
}

// SetIntegrationSyncers swaps in the full set of registered integration
// syncers, built from the current config. Called from runTrayCmd at
// startup AND from configSettings.reload() on every settings change --
// unlike SetQueueDeps, this second call site is not optional: without it,
// rotating server.apiKey or changing server.baseUrl from the Settings menu
// would leave every integration syncer POSTing edges with a stale client
// indefinitely, the same staleness class of bug SetQueueDeps' own rebuild
// exists to fix for drain/prune. An absent map entry for a given ID is the
// honest "not configured" signal (see IntegrationStatus's own doc
// comment), never an error.
func (r *Runner) SetIntegrationSyncers(m map[IntegrationID]IntegrationSyncer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.syncers = m
}

// SetHookInstallers swaps in the full set of registered hook installers.
// Mirrors SetIntegrationSyncers' own contract exactly (issue #60): an
// absent map entry for a given ID is the honest "not configured" signal,
// never an error.
func (r *Runner) SetHookInstallers(m map[HookID]HookInstaller) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hookInstallers = m
}

// SetHookState seeds Runner's CACHED view of id's on-disk state -- called
// once from runTrayCmd at startup, right after a one-time
// resolvehook.Detect call. Deliberately never called from Status() or the
// menu-refresh tick: Detect is a filesystem stat plus a checksum read on
// (potentially) a networked scriptsDir, and computing it live on every 5s
// refresh -- or on every status-page request -- would reproduce the exact
// hazard statusQueueReadTimeout (see Status' own doc comment) was added to
// fix. TriggerHookInstall keeps this cache fresh after an install action
// completes; RefreshHookState keeps it fresh after a settings reload that
// changes a field the installer reads (issue #154); nothing else ever
// needs to call this again.
func (r *Runner) SetHookState(id HookID, st HookState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	stamped := st
	r.hookState[id] = &stamped
}

// SetIngestGate wires the gate used to confirm card imports before proceeding (issue #79).
// A nil gate (the default) means always proceed -- preserving existing test and headless
// behavior.
func (r *Runner) SetIngestGate(g IngestGate) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ingestGate = g
}

// SetNotifier registers a callback for emitting user-facing OS desktop notifications (issue #79).
func (r *Runner) SetNotifier(fn func(title, message string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notifier = fn
}

// SetAutoEject sets whether cards should be automatically unmounted/ejected
// after a successful verified ingest (issue #87).
func (r *Runner) SetAutoEject(v bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.autoEject = v
}

// SetEjectFunc overrides the eject implementation called when autoEject is enabled (used for tests).
func (r *Runner) SetEjectFunc(fn func(mountPath string) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if fn == nil {
		fn = eject.Eject
	}
	r.ejectFn = fn
}

// SetMountPointFunc overrides the check that a card path is itself a mount
// point before it is auto-ejected (used for tests).
func (r *Runner) SetMountPointFunc(fn func(path string) (bool, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if fn == nil {
		fn = eject.IsMountPoint
	}
	r.isMountPointFn = fn
}

// SetOnCardIngested registers a callback invoked when a card is detected
// and ingested by the Detector.Watch goroutine (run_supported.go uses this
// to trigger an immediate menu refresh).
func (r *Runner) SetOnCardIngested(fn func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onCardIngested = fn
}

// SetDetectorInterval sets the poll interval used when creating a new
// ingest.Detector. If d <= 0, ingest.DefaultPollInterval is used. It does
// not touch a running detector itself: the next Reconfigure that is
// applied restarts the detector when its interval differs (a settings
// reload sets the interval and then calls Reconfigure), so the change is
// applied under the same never-under-a-card-mid-copy rule as the engine.
func (r *Runner) SetDetectorInterval(d time.Duration) {
	r.detectorMu.Lock()
	defer r.detectorMu.Unlock()
	if d <= 0 {
		d = ingest.DefaultPollInterval
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.detectorInterval = d
}

// SetDetectorRequireDCIM sets whether a volume needs a DCIM/ subdirectory
// to count as a card. IngestNowVolumes and the resume offer use the new
// value at once. Like SetDetectorInterval, it does not touch a running
// detector itself: the next Reconfigure that is applied restarts the
// detector when its DCIM requirement differs (a settings reload sets it
// and then calls Reconfigure). Restarting it here would cancel a
// detection-triggered ingest, which runs on the detector's context.
func (r *Runner) SetDetectorRequireDCIM(v bool) {
	r.detectorMu.Lock()
	defer r.detectorMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.detectorRequireDCIM = v
}

// SetDetectorSettle sets how long a detected folder that is not a mount
// point must stop changing before it is offered for ingest. 0 disables the
// wait; a negative value falls back to DefaultSettleDuration. Like
// SetDetectorInterval, a running detector picks up the change on the next
// Reconfigure that is applied (never while an ingest holds the gate).
func (r *Runner) SetDetectorSettle(d time.Duration) {
	r.detectorMu.Lock()
	defer r.detectorMu.Unlock()
	if d < 0 {
		d = DefaultSettleDuration
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.detectorSettle = d
}

// SetDetectorErrorHandler registers a handler for non-cancellation errors
// returned by the Detector.Watch loop (run_supported.go forwards these to errCh).
func (r *Runner) SetDetectorErrorHandler(fn func(err error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.detectorErrHandler = fn
}

// SetProgress records an ingest progress event (used by tests and progress
// observers).
func (r *Runner) SetProgress(ev *ingest.ProgressEvent) {
	r.lastProgress.Store(ev)
	if rep := r.activeImportReporter(); rep != nil {
		rep.UpdateProgress(ev)
	}
}

// SetRunProgress records an overall-run ingest progress snapshot (used by
// tests and progress observers).
func (r *Runner) SetRunProgress(rp *RunProgress) {
	r.lastRunProgress.Store(rp)
	if rep := r.activeImportReporter(); rep != nil {
		rep.UpdateRunProgress(rp)
	}
}
