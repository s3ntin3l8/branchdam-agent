package tray

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/s3ntin3l8/branchdam-agent/internal/agentlog"
	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

const (
	defaultImportReportInterval = 2 * time.Second
	defaultImportReportTimeout  = 5 * time.Second
)

// ImportPauseStorageFull is the currentPhase of a paused import snapshot
// (the report has no reason field) when the run stopped on the server's
// full disk.
const ImportPauseStorageFull = "paused: server storage full"

// ImportProgressClient is the subset of *branchdam.Client needed to report
// live import progress snapshots to the server.
type ImportProgressClient interface {
	ReportImport(ctx context.Context, runID string, snap branchdam.ImportSnapshot) error
}

// SetImportReporter registers (or, with a nil client, clears) the
// PUT /api/v1/agent/imports/{runId} client. Re-called on every settings
// reload so a rotated API key or base URL takes effect without a restart.
func (r *Runner) SetImportReporter(client ImportProgressClient) {
	r.mu.Lock()
	r.importClient = client
	r.mu.Unlock()
}

// setImportReportTiming overrides the throttle interval and per-request
// timeout in tests. Zero values keep the defaults (2s / 5s).
func (r *Runner) setImportReportTiming(interval, timeout time.Duration) {
	r.mu.Lock()
	r.importReportInterval = interval
	r.importReportTimeout = timeout
	r.mu.Unlock()
}

func (r *Runner) activeImportReporter() *importReporter {
	r.mu.Lock()
	rep := r.activeImport
	r.mu.Unlock()
	return rep
}

func newImportRunID() string {
	if id, err := uuid.NewV7(); err == nil {
		return id.String()
	}
	return uuid.NewString()
}

// importReporter asynchronously ships throttled ImportSnapshot updates for
// one triggerIngest run on its own goroutine so network latency or errors
// never block, slow, or fail the ingest.
type importReporter struct {
	client      ImportProgressClient
	runID       string
	source      string
	startedAt   time.Time
	minInterval time.Duration
	timeout     time.Duration

	mu          sync.Mutex
	state       branchdam.ImportState
	runProg     *RunProgress
	fileProg    *ingest.ProgressEvent
	filesFailed int
	filesQueued int
	pauseReason string
	dirty       bool
	immediate   bool
	closed      bool

	notifyCh chan struct{}
}

func newImportReporter(client ImportProgressClient, source string, startedAt time.Time, minInterval, timeout time.Duration) *importReporter {
	if minInterval <= 0 {
		minInterval = defaultImportReportInterval
	}
	if timeout <= 0 {
		timeout = defaultImportReportTimeout
	}
	rep := &importReporter{
		client:      client,
		runID:       newImportRunID(),
		source:      source,
		startedAt:   startedAt,
		minInterval: minInterval,
		timeout:     timeout,
		state:       branchdam.ImportStateRunning,
		dirty:       true,
		immediate:   true,
		notifyCh:    make(chan struct{}, 1),
	}
	go rep.loop()
	rep.signal()
	return rep
}

func (r *importReporter) signal() {
	select {
	case r.notifyCh <- struct{}{}:
	default:
	}
}

func (r *importReporter) UpdateProgress(ev *ingest.ProgressEvent) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	if ev != nil {
		cp := *ev
		r.fileProg = &cp
	} else {
		r.fileProg = nil
	}
	r.dirty = true
	r.mu.Unlock()
	r.signal()
}

func (r *importReporter) UpdateRunProgress(rp *RunProgress) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	if rp != nil {
		cp := *rp
		r.runProg = &cp
	} else {
		r.runProg = nil
	}
	r.dirty = true
	r.mu.Unlock()
	r.signal()
}

func (r *importReporter) SetPaused(paused bool) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	next := branchdam.ImportStateRunning
	if paused {
		next = branchdam.ImportStatePaused
	}
	if r.state == next {
		r.mu.Unlock()
		return
	}
	r.state = next
	r.dirty = true
	r.immediate = true
	r.mu.Unlock()
	r.signal()
}

func (r *importReporter) Finish(summary IngestSummary) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	switch {
	case summary.Canceled:
		r.state = branchdam.ImportStateCancelled
	case summary.Err == nil && summary.StorageFull:
		// The server's disk is full: the files are safe in queue.db and
		// go once a handshake shows room, so the run is paused, not done.
		r.state = branchdam.ImportStatePaused
		r.pauseReason = ImportPauseStorageFull
	case summary.Err != nil:
		r.state = branchdam.ImportStateFailed
	default:
		r.state = branchdam.ImportStateFinished
	}
	r.filesFailed = summary.Failed
	r.filesQueued = summary.Queued
	r.fileProg = nil
	r.dirty = true
	r.immediate = true
	r.closed = true
	r.mu.Unlock()
	r.signal()
}

func (r *importReporter) buildSnapshotLocked() branchdam.ImportSnapshot {
	snap := branchdam.ImportSnapshot{
		Source:      r.source,
		State:       r.state,
		StartedAt:   r.startedAt,
		FilesFailed: r.filesFailed,
		FilesQueued: r.filesQueued,
	}
	if r.runProg != nil {
		snap.FilesDone = r.runProg.FilesDone
		snap.FilesTotal = r.runProg.FilesTotal
		snap.BytesDone = r.runProg.BytesDone
		snap.BytesTotal = r.runProg.BytesTotal
	}
	if r.pauseReason != "" {
		snap.CurrentPhase = r.pauseReason
	}
	if r.fileProg != nil {
		name := filepath.Base(r.fileProg.Path)
		if name == "" || name == "." {
			name = r.fileProg.Path
		}
		snap.CurrentFile = name
		snap.CurrentPhase = string(r.fileProg.Phase)
		snap.CurrentBytesDone = r.fileProg.BytesDone
		snap.CurrentBytesTotal = r.fileProg.TotalBytes
	}
	return snap
}

func (r *importReporter) loop() {
	var lastSent time.Time
	var stopped bool
	timer := time.NewTimer(0)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()
	timerArmed := false

	for {
		r.mu.Lock()
		dirty := r.dirty
		immediate := r.immediate
		closed := r.closed
		r.mu.Unlock()

		if stopped {
			if closed {
				return
			}
			<-r.notifyCh
			continue
		}

		if dirty {
			now := time.Now()
			due := immediate || lastSent.IsZero() || now.Sub(lastSent) >= r.minInterval
			if due {
				if timerArmed {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timerArmed = false
				}

				r.mu.Lock()
				snap := r.buildSnapshotLocked()
				r.dirty = false
				r.immediate = false
				r.mu.Unlock()

				if r.send(snap) {
					stopped = true
				}
				lastSent = time.Now()

				r.mu.Lock()
				done := r.closed && !r.dirty
				r.mu.Unlock()
				if done {
					return
				}
				continue
			}

			if !timerArmed {
				wait := r.minInterval - now.Sub(lastSent)
				if wait < 0 {
					wait = 0
				}
				timer.Reset(wait)
				timerArmed = true
			}
		} else if closed {
			return
		}

		select {
		case <-r.notifyCh:
		case <-timer.C:
			timerArmed = false
		}
	}
}

// send dispatches one snapshot with a short timeout and returns true when
// reporting should stop for this run: the server's capabilities omit imports,
// or it answered 404 or 405 (older server).
func (r *importReporter) send(snap branchdam.ImportSnapshot) (stopRun bool) {
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	defer cancel()

	err := r.client.ReportImport(ctx, r.runID, snap)
	if err == nil {
		return false
	}

	if errors.Is(err, branchdam.ErrImportsUnsupported) {
		slog.Info("tray: import progress endpoint unsupported by server, stopping for run",
			"runId", r.runID)
		return true
	}

	var httpErr *branchdam.HTTPError
	if errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusMethodNotAllowed) {
		slog.Info("tray: import progress endpoint unsupported by server, stopping for run",
			"status", httpErr.StatusCode, "runId", r.runID)
		return true
	}

	slog.Debug("tray: import progress report failed",
		"runId", r.runID, "err", agentlog.Sanitize(err.Error()))
	return false
}
