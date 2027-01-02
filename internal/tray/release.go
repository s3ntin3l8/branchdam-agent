package tray

import (
	"context"
	"errors"
	"strconv"
	"sync"

	"github.com/s3ntin3l8/branchdam-agent/internal/release"
)

// Release local copies (the window's "Free up space"): plan, show, then
// apply. The logic is internal/release's; this is the Runner-side driver.
// Apply shares Runner.gate with ingest, prune, re-sort and self-update.

// Releaser is the tray's view of internal/release.
type Releaser interface {
	Plan(ctx context.Context, paths []string) (*release.Report, error)
	Apply(ctx context.Context, plan *release.Report) (*release.Report, error)
}

var (
	errReleaseNotConfigured = errors.New("releasing local copies is not available")
	errReleaseRunning       = errors.New("a release is already running")
	errReleaseStale         = errors.New("that list is out of date -- choose the folder again")
)

type releaseState struct {
	mu       sync.Mutex
	releaser Releaser
	running  bool
	cancel   context.CancelFunc // of the run in progress (CancelIngest)
	// plan is the last plan shown, and planID what an apply must name.
	plan   *release.Report
	planID string
	serial int
}

// SetReleaser wires the release of local copies.
func (r *Runner) SetReleaser(rs Releaser) {
	r.release.mu.Lock()
	defer r.release.mu.Unlock()
	r.release.releaser = rs
}

// startRelease claims the release slot; done gives it back.
func (r *Runner) startRelease(ctx context.Context) (rs Releaser, runCtx context.Context, done func(), err error) {
	switch {
	case r.Quitting():
		return nil, nil, nil, ErrQuitting
	case r.paused.Load():
		return nil, nil, nil, ErrPaused
	case r.ConfigIncomplete():
		return nil, nil, nil, ErrConfigIncomplete
	}
	st := &r.release
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.releaser == nil {
		return nil, nil, nil, errReleaseNotConfigured
	}
	if st.running {
		return nil, nil, nil, errReleaseRunning
	}
	st.running = true
	runCtx, st.cancel = context.WithCancel(ctx)
	return st.releaser, runCtx, func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		st.cancel()
		st.running, st.cancel = false, nil
	}, nil
}

// PlanRelease reports what releasing paths would do, under an id that
// ApplyRelease takes. It changes nothing and does not take the gate: Apply
// checks every file again.
func (r *Runner) PlanRelease(ctx context.Context, paths []string) (string, *release.Report, error) {
	rs, ctx, done, err := r.startRelease(ctx)
	if err != nil {
		return "", nil, err
	}
	defer done()
	plan, err := rs.Plan(ctx, paths)
	if err != nil {
		return "", nil, err
	}
	st := &r.release
	st.mu.Lock()
	defer st.mu.Unlock()
	st.serial++
	st.plan, st.planID = plan, strconv.Itoa(st.serial)
	return st.planID, plan, nil
}

// ApplyRelease releases the files of the plan planID, once. The report is
// returned with an error too: it says what went before the run stopped.
func (r *Runner) ApplyRelease(ctx context.Context, planID string) (*release.Report, error) {
	rs, ctx, done, err := r.startRelease(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	unlock, ok := r.TryLockIdle()
	if !ok {
		return nil, ErrGateBusy
	}
	defer unlock()

	st := &r.release
	st.mu.Lock()
	plan := st.plan
	if plan == nil || st.planID != planID {
		st.mu.Unlock()
		return nil, errReleaseStale
	}
	st.plan = nil
	st.mu.Unlock()

	// Busy is what the window's Cancel button keys on.
	r.setBusy(true, busyRelease)
	defer r.setBusy(false, "")
	return rs.Apply(ctx, plan)
}

// cancelRelease stops a release in progress and reports whether there was one.
func (r *Runner) cancelRelease() bool {
	r.release.mu.Lock()
	defer r.release.mu.Unlock()
	if r.release.cancel == nil {
		return false
	}
	r.release.cancel()
	return true
}
