package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/selfupdate"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// selfUpdateAgent is the tray's tray.SelfUpdater: an initial check at
// startup plus a periodic re-check (selfUpdate.checkIntervalHours),
// storing the structured selfupdate.CheckResult rather than collapsing it
// to a string the way this file's predecessor (startSelfUpdateCheck) did.
type selfUpdateAgent struct {
	enabled  bool
	version  string
	interval time.Duration

	up *selfupdate.Updater // nil when disabled or construction failed

	mu sync.Mutex
	st tray.UpdateStatus

	// checkMu serializes check() calls -- Run's own interval ticker and a
	// manual CheckNow (the Settings window's "Check for updates" button)
	// can both fire around the same time, and both ultimately hit the
	// same GitHub API; checkOnce's TryLock makes a concurrent call a
	// harmless no-op (ran=false) rather than two overlapping requests.
	checkMu sync.Mutex
	applyMu sync.Mutex
}

// trayUpdateApplier is the status API's asynchronous adapter. The tray menu
// already owns the Runner idle gate for its apply path; the window needs the
// same gate so a window click cannot update files while an ingest is writing.
type trayUpdateApplier struct {
	runner  *tray.Runner
	updater *selfUpdateAgent

	// rollbackAvailable/rollback default to updater.RollbackAvailable/
	// updater.Rollback; tests replace them, since both resolve the real
	// os.Executable() and can't be pointed at a fabricated install.
	rollbackAvailable func() (string, bool)
	rollback          func(ctx context.Context) (string, error)
}

// StartRollback implements tray.UpdateRollbacker: the window's "Roll back"
// button. It takes the same two locks in the same order as StartApply
// (Runner.gate via TryLockIdle, then applyMu) -- the gate is what the tray
// menu's own rollback holds, so a rollback never swaps binaries under an
// in-flight ingest (AGENTS.md invariant 9), and applyMu keeps an update
// check or apply from overwriting the phase mid-swap. It returns once both
// are reserved; the swap runs in the background and ends in Phase
// restarting with RolledBack set (the tray's ticker then restarts, the same
// path a window apply takes) or Phase failed with Err.
func (a *trayUpdateApplier) StartRollback() (tray.UpdateStatus, bool) {
	available := a.rollbackAvailable
	if available == nil {
		available = a.updater.RollbackAvailable
	}
	doRollback := a.rollback
	if doRollback == nil {
		doRollback = a.updater.Rollback
	}

	status := a.updater.Status()
	rbVersion, ok := available()
	status.RollbackVersion = rbVersion
	if !ok {
		status.Err = errors.New("self-update: no previous version to roll back to")
		return status, false
	}
	switch status.Phase {
	case updatePhaseChecking, updatePhaseDownloading, updatePhaseVerifying, updatePhaseRestarting, tray.UpdatePhaseRollingBack:
		status.Err = fmt.Errorf("self-update: check/apply is already %s", status.Phase)
		return status, false
	}
	release, ok := a.runner.TryLockIdle()
	if !ok {
		status.Err = errors.New("self-update: an ingest or update is already in progress")
		return status, false
	}
	if !a.updater.applyMu.TryLock() {
		release()
		status.Err = errors.New("self-update: an update or check is already in progress")
		return status, false
	}
	a.updater.mu.Lock()
	a.updater.st.Phase = tray.UpdatePhaseRollingBack
	a.updater.st.StartedAt = time.Now()
	a.updater.st.Err = nil
	started := a.updater.st
	a.updater.mu.Unlock()
	started.RollbackVersion = rbVersion
	go func() {
		defer release()
		defer a.updater.applyMu.Unlock()
		// Detached from any request, like StartApply's worker: a closed
		// window must not interrupt a sibling-pair swap half way.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		version, err := doRollback(ctx)
		a.updater.mu.Lock()
		defer a.updater.mu.Unlock()
		if err != nil {
			a.updater.st.Phase = updatePhaseFailed
			a.updater.st.Err = fmt.Errorf("self-update: roll back: %w", err)
			slog.Error("self-update rollback failed", "err", err)
			return
		}
		a.updater.st.Applied = version
		a.updater.st.RolledBack = true
		a.updater.st.Phase = updatePhaseRestarting
		a.updater.st.Err = nil
	}()
	return started, true
}

func (a *trayUpdateApplier) StartApply() (tray.UpdateStatus, bool) {
	status := a.updater.Status()
	if !status.Enabled || !status.UpdateFound {
		status.Err = errors.New("self-update: no update is currently available")
		return status, false
	}
	switch status.Phase {
	case updatePhaseChecking, updatePhaseDownloading, updatePhaseVerifying, updatePhaseRestarting, tray.UpdatePhaseRollingBack:
		status.Err = fmt.Errorf("self-update: check/apply is already %s", status.Phase)
		return status, false
	}
	release, ok := a.runner.TryLockIdle()
	if !ok {
		status = a.updater.Status()
		status.Err = errors.New("self-update: an ingest or update is already in progress")
		return status, false
	}
	// Keep the same lock order as the tray menu's synchronous apply path:
	// Runner.gate first, then applyMu. Reversing these two acquisitions would
	// let a window apply deadlock with a tray click that already owns the gate.
	if !a.updater.applyMu.TryLock() {
		release()
		status = a.updater.Status()
		status.Err = errors.New("self-update: an update or check is already in progress")
		return status, false
	}
	a.updater.mu.Lock()
	a.updater.st.Phase = updatePhaseDownloading
	a.updater.st.StartedAt = time.Now()
	a.updater.st.Err = nil
	// Snapshot before the worker starts: a worker that fails at once
	// (e.g. no release found) must not let this call report "failed"
	// for the apply it just started.
	started := a.updater.st
	a.updater.mu.Unlock()
	go func() {
		defer release()
		defer a.updater.applyMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		_, _ = a.updater.applyLatestLocked(ctx)
	}()
	return started, true
}

const (
	updatePhaseIdle        = tray.UpdatePhaseIdle
	updatePhaseChecking    = tray.UpdatePhaseChecking
	updatePhaseAvailable   = tray.UpdatePhaseAvailable
	updatePhaseDownloading = tray.UpdatePhaseDownloading
	updatePhaseVerifying   = tray.UpdatePhaseVerifying
	updatePhaseRestarting  = tray.UpdatePhaseRestarting
	updatePhaseFailed      = tray.UpdatePhaseFailed
)

// newSelfUpdateAgent builds an agent from cfg -- Run and ApplyLatest are
// no-ops when cfg.SelfUpdate.Enabled is false, so the tray/status page
// still have something truthful to show ("disabled") without ever
// contacting GitHub.
func newSelfUpdateAgent(cfg config.Config, version string) *selfUpdateAgent {
	a := &selfUpdateAgent{
		enabled:  cfg.SelfUpdate.Enabled,
		version:  version,
		interval: time.Duration(cfg.SelfUpdate.CheckIntervalHoursOrDefault()) * time.Hour,
		st:       tray.UpdateStatus{Enabled: cfg.SelfUpdate.Enabled, Phase: updatePhaseIdle},
	}
	if !a.enabled {
		return a
	}

	up, err := selfupdate.NewUpdater(cfg.SelfUpdate.RepoOrDefault())
	if err != nil {
		a.st.Err = err
		return a
	}
	a.up = up
	return a
}

// Status returns the current snapshot for the tray menu and status page.
func (a *selfUpdateAgent) Status() tray.UpdateStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.st
}

// StatusWithRollback is Status plus RollbackVersion, for the status API
// the window polls: its "Roll back" button needs to know whether (and to
// which version) a rollback is possible. A cheap local stat and sidecar
// read (RollbackAvailable's own doc comment), which is why the tray
// menu's refresh, which asks RollbackAvailable separately, keeps calling
// plain Status.
func (a *selfUpdateAgent) StatusWithRollback() tray.UpdateStatus {
	st := a.Status()
	st.RollbackVersion, _ = a.RollbackAvailable()
	return st
}

// Run performs the initial check and, unless CheckIntervalHours disables
// it, re-checks on a ticker until ctx is cancelled. Blocks; callers run it
// in its own goroutine and join it via ctx cancellation, not a
// WaitGroup -- there is nothing to clean up on exit.
func (a *selfUpdateAgent) Run(ctx context.Context) {
	if !a.enabled || a.up == nil {
		return
	}

	if unavailable, _ := a.checkOnce(ctx); unavailable {
		return
	}
	if a.interval <= 0 {
		return
	}

	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if unavailable, _ := a.checkOnce(ctx); unavailable {
				return
			}
		}
	}
}

// checkOnce runs check under checkMu, so Run's own ticker and a manual
// CheckNow (below) can never run check concurrently against the same
// GitHub API. ran is false when another check is already in flight --
// callers must treat that as "nothing happened," not as unavailable or an
// error; TryLock failing has nothing to do with the running build being
// non-semver.
func (a *selfUpdateAgent) checkOnce(ctx context.Context) (unavailable, ran bool) {
	// An apply owns this lock for its entire download/verify/swap. A check
	// must not reset the status of an apply already in progress.
	if !a.applyMu.TryLock() {
		return false, false
	}
	defer a.applyMu.Unlock()
	if !a.checkMu.TryLock() {
		return false, false
	}
	defer a.checkMu.Unlock()
	return a.check(ctx), true
}

// check runs one Check call and stores the result. Returns true when the
// running version is not semver (ErrVersionNotSemver) -- re-checking can
// never succeed for such a build, so the caller stops ticking rather than
// hitting GitHub on every interval forever. Callers other than checkOnce
// must not call this directly -- it does not itself guard against
// concurrent use of a.up.
func (a *selfUpdateAgent) check(ctx context.Context) (unavailable bool) {
	a.mu.Lock()
	a.st.Phase = updatePhaseChecking
	a.st.StartedAt = time.Time{}
	a.st.Err = nil
	a.mu.Unlock()
	result, err := a.up.Check(ctx, a.version)

	a.mu.Lock()
	defer a.mu.Unlock()
	a.st.Checked = true
	a.st.CheckedAt = time.Now()
	if err != nil {
		if errors.Is(err, selfupdate.ErrVersionNotSemver) {
			a.st.Unavailable = true
			// A locally built/dev binary is not an apply failure. Keep the
			// lifecycle idle so Note and the native window render the more
			// useful "unavailable" state rather than "failed".
			a.st.Phase = updatePhaseIdle
			return true
		}
		a.st.Err = err
		a.st.Phase = updatePhaseFailed
		return false
	}
	a.st.Err = nil
	a.st.CurrentVersion = result.CurrentVersion
	a.st.LatestVersion = result.LatestVersion
	a.st.UpdateFound = result.UpdateFound
	if result.UpdateFound {
		a.st.Phase = updatePhaseAvailable
	} else {
		a.st.Phase = updatePhaseIdle
	}
	return false
}

// CheckNow implements tray.UpdateChecker for the Settings window's
// on-demand "Check for updates" button. The !a.enabled || a.up == nil
// guard runs BEFORE ever reaching checkOnce/check: check() dereferences
// a.up with no nil check of its own (Run's own callers above already
// guard that before ever calling checkOnce), so skipping this guard would
// let a disabled agent's -- or a construction-failure's -- manual check
// panic inside an HTTP handler goroutine. ran=false covers three non-error
// outcomes a caller must not surface as a failure: disabled, a non-semver
// build, and a check already in flight (Run's ticker firing at the same
// moment).
func (a *selfUpdateAgent) CheckNow(ctx context.Context) (tray.UpdateStatus, bool) {
	if !a.enabled || a.up == nil {
		return a.Status(), false
	}
	unavailable, ran := a.checkOnce(ctx)
	if !ran || unavailable {
		// unavailable (non-semver build) is folded into ran=false here,
		// matching this method's own doc comment -- without this, a click
		// in the seconds before the startup check first lands would
		// report ran=true with Status().Unavailable=true, which the
		// frontend's own contract ("ran=false means nothing changed")
		// never anticipates (Hermes review finding on this PR). Latent in
		// practice: the button is already disabled once su.Unavailable is
		// known, but that's the frontend's belt, not this method's own
		// correctness.
		return a.Status(), false
	}
	return a.Status(), true
}

// RollbackAvailable reports whether a previously applied version can be
// restored right now -- a cheap local filesystem check
// (selfupdate.RollbackInfo, one combined call so a hot menu-refresh tick
// never stats the backup and reads the version sidecar twice), never a
// network call. Deliberately NOT gated on a.enabled: Rollback itself
// never contacts GitHub (it restores from the ".previous" backup a prior
// Apply left on disk), so disabling self-update checking shouldn't also
// hide an operator's ability to undo an update they already applied
// while it was enabled.
func (a *selfUpdateAgent) RollbackAvailable() (string, bool) {
	execPath, err := os.Executable()
	if err != nil {
		return "", false
	}
	layout, err := selfupdate.DetectLayout(execPath)
	if err != nil {
		return "", false
	}
	return selfupdate.RollbackInfo(layout)
}

// Rollback restores the previously applied version via
// selfupdate.Rollback and records it in Status() on success, the same
// way ApplyLatest does for a forward update. See RollbackAvailable's doc
// comment for why this isn't gated on a.enabled.
func (a *selfUpdateAgent) Rollback(_ context.Context) (string, error) {
	execPath, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("self-update: resolve own executable: %w", err)
	}
	layout, err := selfupdate.DetectLayout(execPath)
	if err != nil {
		return "", err
	}

	version, err := selfupdate.Rollback(layout)
	if err != nil {
		return "", err
	}

	a.mu.Lock()
	a.st.Applied = version
	a.mu.Unlock()
	return version, nil
}

// ApplyLatest downloads and applies the latest release to this
// installation's InstallLayout (see internal/selfupdate.DetectLayout) and
// records the applied version in Status() on success.
func (a *selfUpdateAgent) ApplyLatest(ctx context.Context) (string, error) {
	if !a.enabled || a.up == nil {
		return "", errors.New("self-update: not enabled")
	}
	if !a.applyMu.TryLock() {
		return "", errors.New("self-update: an update is already in progress")
	}
	defer a.applyMu.Unlock()
	return a.applyLatestLocked(ctx)
}

// applyLatestLocked is the shared apply implementation for the tray menu and
// the asynchronous native-window action. Callers must hold applyMu for the
// complete operation; this lets StartApply reserve the lock before returning
// started=true, so a concurrent check cannot win the race before the worker
// begins.
func (a *selfUpdateAgent) applyLatestLocked(ctx context.Context) (string, error) {
	if !a.enabled || a.up == nil {
		err := errors.New("self-update: not enabled")
		a.recordApplyError(err)
		return "", err
	}
	a.mu.Lock()
	a.st.Phase = updatePhaseDownloading
	a.st.StartedAt = time.Now()
	a.st.Err = nil
	a.mu.Unlock()

	execPath, err := os.Executable()
	if err != nil {
		a.recordApplyError(err)
		return "", fmt.Errorf("self-update: resolve own executable: %w", err)
	}
	layout, err := selfupdate.DetectLayout(execPath)
	if err != nil {
		a.recordApplyError(err)
		return "", err
	}

	a.mu.Lock()
	a.st.Phase = updatePhaseVerifying
	a.mu.Unlock()
	applied, err := a.up.Apply(ctx, a.version, layout)
	if err != nil {
		a.recordApplyError(err)
		return "", err
	}
	appliedVersion := applied.Version

	a.mu.Lock()
	a.st.Applied = appliedVersion
	a.st.Warning = applied.Warning
	a.st.Phase = updatePhaseRestarting
	a.st.Err = nil
	a.mu.Unlock()
	return appliedVersion, nil
}

func (a *selfUpdateAgent) recordApplyError(err error) {
	a.mu.Lock()
	a.st.Phase = updatePhaseFailed
	a.st.Err = err
	a.mu.Unlock()
	slog.Error("self-update apply failed", "err", err)
}
