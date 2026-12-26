package tray

import (
	"context"
	"log/slog"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/agentlog"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

// loadDiskUsageFunc returns the current disk-usage implementation.
func loadDiskUsageFunc() func(dir string) (free, total uint64, err error) {
	if fn := diskUsageFn.Load(); fn != nil {
		return *fn
	}
	return diskUsage
}

// setDiskUsageFunc installs fn as the disk-usage implementation and
// returns a func that restores the previous one -- for tests, as
// t.Cleanup(setDiskUsageFunc(stub)).
func setDiskUsageFunc(fn func(dir string) (free, total uint64, err error)) (restore func()) {
	prev := diskUsageFn.Swap(&fn)
	return func() { diskUsageFn.Store(prev) }
}

// serverStorageOf derives the ServerStorage view from a drain pass.
func serverStorageOf(d *DrainSummary) ServerStorage {
	if d == nil || !d.HandshakeOK || !d.ServerSpaceKnown {
		return ServerStorage{Full: d != nil && d.StorageFull}
	}
	return ServerStorage{Known: true, FreeBytes: d.ServerFreeBytes, TotalBytes: d.ServerTotalBytes, LowSpace: d.ServerLowSpace, Full: d.StorageFull}
}

// scratchUsageSnapshot returns the current cached disk-usage reading for
// dir, kicking off a background refresh when the cache is missing, stale,
// or for a different path than dir -- see scratchUsageMu's own doc comment
// on Runner for why this must never block on the OS-level stat itself.
func (r *Runner) scratchUsageSnapshot(dir string) ScratchUsage {
	if dir == "" {
		r.scratchUsageMu.Lock()
		r.scratchUsageDir = ""
		r.scratchUsage = ScratchUsage{}
		r.scratchUsageAt = time.Time{}
		// Also abandon any refresh still in flight for whatever the OLD
		// (non-empty) scratchDir was -- without this, that goroutine's
		// eventual completion still finds scratchUsageInFlightDir naming
		// its own dir (this branch never touched it) and writes the OLD
		// path's free/total bytes back into the cache one Status() cycle
		// after localEditRoot was cleared, resurrecting exactly the
		// stale reading the dir-mismatch check below exists to prevent
		// (Hermes review finding on this PR).
		r.scratchUsageInFlightDir = ""
		r.scratchUsageMu.Unlock()
		return ScratchUsage{}
	}

	r.scratchUsageMu.Lock()
	sameDir := r.scratchUsageDir == dir
	fresh := sameDir && time.Since(r.scratchUsageAt) < scratchUsageTTL
	current := r.scratchUsage
	// Keyed by dir (scratchUsageInFlightDir), not a bare bool: see that
	// field's own doc comment above for why a refresh hung on some OTHER
	// path must never block one for THIS path. Only one read of
	// r.scratchUsageInFlightDir -- the assignment below doesn't need a
	// second one, since nothing else can change it while this lock is
	// held.
	needRefresh := !fresh && r.scratchUsageInFlightDir != dir
	if needRefresh {
		r.scratchUsageInFlightDir = dir
	}
	r.scratchUsageMu.Unlock()

	if needRefresh {
		go r.refreshScratchUsage(dir)
	}
	if !sameDir {
		// Never show a stale reading for a path this isn't anymore: a
		// Reconfigure to a new localEditRoot must not relabel the OLD
		// path's free/total bytes as the new one's, even within the TTL
		// window above. Configured stays true (a probe is in flight) with
		// no numbers yet, rather than falling back to "not configured".
		return ScratchUsage{Configured: true}
	}
	return current
}

// refreshScratchUsage performs the actual OS-level stat call for dir and
// stores the result -- always called in its own goroutine
// (scratchUsageSnapshot is the only caller). A hung statfs/
// GetDiskFreeSpaceEx blocks nothing but this one goroutine; if the runner
// moves on to a different dir (a Reconfigure) before this call returns,
// the eventual result is discarded rather than clobbering whatever the
// NEW dir's own refresh already wrote -- see the scratchUsageInFlightDir
// check below.
func (r *Runner) refreshScratchUsage(dir string) {
	free, total, err := loadDiskUsageFunc()(dir)
	usage := ScratchUsage{Configured: true}
	if err != nil {
		usage.Err = err.Error()
	} else {
		usage.FreeBytes = free
		usage.TotalBytes = total
	}

	r.scratchUsageMu.Lock()
	defer r.scratchUsageMu.Unlock()
	if r.scratchUsageInFlightDir != dir {
		// Abandoned: something else (another Reconfigure, possibly more
		// than one) took over the in-flight slot while this call --
		// potentially hung for a long time on an unreachable dir -- was
		// still running. This result is stale and no longer relevant;
		// writing it now would clobber the CURRENT dir's own cached
		// reading with data for a path nothing points at anymore.
		return
	}
	r.scratchUsageDir = dir
	r.scratchUsage = usage
	r.scratchUsageAt = time.Now()
	r.scratchUsageInFlightDir = ""
}

// Status returns a snapshot of the current state for the status page and
// the tray tooltip. selfUpdate is passed in rather than computed here --
// self-update's own check is async and gated by config the caller already
// has, so Runner stays a pure ingest-facing type rather than reaching
// into an unrelated subsystem.
func (r *Runner) Status(selfUpdate UpdateStatus) Status {
	r.mu.Lock()
	last := r.last
	busy := r.busy
	busyCard := r.busyCard
	busySince := r.busySince
	watchDirs := append([]string(nil), r.watchDirs...)
	scratchDir := r.scratchDir
	uploadMode := r.uploadMode
	queueReader := r.queueReader
	pruneEnabled := r.pruner != nil
	lastDrain := r.lastDrain
	lastPrune := r.lastPrune
	inFlightDrain := r.inFlightDrain
	inFlightPrune := r.inFlightPrune
	configIncomplete := r.configIncomplete
	missingFields := append([]string(nil), r.missingFields...)
	configRevision := r.configRevision
	lastProbe := r.lastProbe
	inFlightProbe := r.inFlightProbe
	pauseUploadOnMetered := r.pauseUploadOnMetered
	cancelRequested := r.ingestStopRequested
	settlingVolumes := r.settlingVolumesLocked()

	// Built entirely under r.mu, not after unlocking: r.syncers/r.lastSync
	// are read map entries here, not copied whole-map references, so a
	// concurrent TriggerSync write (a single map-key assignment, not a
	// map replace) could otherwise race this read -- see TriggerSync's
	// own r.lastSync[id] = &stamped assignment.
	integrations := make([]IntegrationStatus, 0, len(Integrations()))
	for _, d := range Integrations() {
		st := IntegrationStatus{ID: d.ID, Title: d.Title, Registered: r.syncers[d.ID] != nil}
		if ls, ok := r.lastSync[d.ID]; ok {
			st.LastSync = ls
		}
		integrations = append(integrations, st)
	}

	// Built under the same lock, same reasoning as integrations above:
	// r.hookState is read map entries here, not a copied whole-map
	// reference, so a concurrent TriggerHookInstall write could otherwise
	// race this read. Ranges over HookDescriptors() rather than Hooks()
	// (which the menu-building code used to prefer, back when the ID was
	// all a tray menu item needed) so Title is available to populate
	// HookStatus.Title -- same ID set and order, just with titles attached.
	hooks := make([]HookStatus, 0, len(HookDescriptors()))
	for _, d := range HookDescriptors() {
		id := d.ID
		hs := HookStatus{ID: id, Title: d.Title, Registered: r.hookInstallers[id] != nil}
		if s, ok := r.hookState[id]; ok {
			hs.State = s
		}
		hooks = append(hooks, hs)
	}
	r.mu.Unlock()

	var prog *ingest.ProgressEvent
	var runProg *RunProgress
	if busy {
		prog = r.lastProgress.Load()
		runProg = r.lastRunProgress.Load()
	}

	scratchUsage := r.scratchUsageSnapshot(scratchDir)
	inbox := r.EditInboxStatus()

	qs := QueueStatus{PruneEnabled: pruneEnabled, LastDrain: lastDrain, LastPrune: lastPrune}
	if queueReader != nil {
		qs.Configured = true
		// Status() is called from run_supported.go's 5s menu-refresh tick
		// and from every status-page request -- unlike TriggerDrain/
		// TriggerPrune's own periodicPassTimeout-bounded passes, an
		// unbounded read here would hang the whole tray menu (including
		// Quit) on a wedged or NAS-backed queue.db, not just show a stale
		// number. statusQueueReadTimeout matches queue.Store's own
		// busy_timeout=5000 pragma (Hermes review finding on this PR).
		ctx, cancel := context.WithTimeout(context.Background(), statusQueueReadTimeout)
		counts, err := queueReader.Counts(ctx)
		cancel()
		if err != nil {
			qs.Err = err
		} else {
			qs.Counts = counts
		}
	}

	var lastHandshakeAt time.Time
	if lastDrain != nil {
		lastHandshakeAt = lastDrain.LastHandshakeAt
	}

	detectedDrives := []ingest.RemovableDrive{}
	if removableDriveDetection {
		drives, err := listRemovableDrives()
		if err != nil {
			slog.Debug("tray: listing removable drives for status failed", "err", agentlog.Sanitize(err.Error()))
		} else if len(drives) > 0 {
			detectedDrives = drives
		}
	}

	return Status{
		WatchDirs:               watchDirs,
		RemovableDriveDetection: removableDriveDetection,
		DetectedRemovableDrives: detectedDrives,
		DeletedCopies:           r.DeletedCopies(),
		DeletedCopiesReview:     r.DeletedCopiesReview(),
		LastRemoval:             r.LastRemoval(),
		ScratchUsage:            scratchUsage,
		ServerStorage:           serverStorageOf(lastDrain),
		QueueStatus:             qs,
		EditInbox:               inbox,
		LastIngest:              last,
		SelfUpdate:              selfUpdate,
		Paused:                  r.paused.Load(),
		Busy:                    busy,
		BusyCard:                busyCard,
		BusySince:               busySince,
		IngestProgress:          prog,
		RunProgress:             runProg,
		HandshakeOK:             lastDrain != nil && lastDrain.HandshakeOK,
		LastHandshakeAt:         lastHandshakeAt,
		HasDrained:              lastDrain != nil,
		AccountNotice:           r.accountNotice(),
		UpdateRequired:          r.updateRequiredNotice(),
		InFlightDrain:           inFlightDrain,
		InFlightPrune:           inFlightPrune,
		Integrations:            integrations,
		Hooks:                   hooks,
		ConfigIncomplete:        configIncomplete,
		UploadMode:              uploadMode,
		MissingFields:           missingFields,
		ConfigRevision:          configRevision,
		ServerProbe:             lastProbe,
		InFlightProbe:           inFlightProbe,

		UploadPausedMetered:   r.meteredUploadPaused(pauseUploadOnMetered),
		IngestCancelRequested: busy && cancelRequested,
		SettlingVolumes:       settlingVolumes,
		Telemetry:             r.telemetryStatus(),
	}
}
