package tray

import (
	"context"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// TelemetrySender is the subset of *branchdam.Client the telemetry pass
// needs -- an interface, like Drainer/Pruner/ServerProbe, so tests can
// substitute a fake.
type TelemetrySender interface {
	SendTelemetry(ctx context.Context, in branchdam.AgentTelemetryInput) (*branchdam.AgentTelemetryOutput, error)
}

// TelemetryStatus is the outcome of the most recent TriggerTelemetry
// attempt (apart from one skipped because a pass was already in flight).
// Exposed in Status.Telemetry so an operator can see why telemetry has not
// reached the server without reading agent.log.
type TelemetryStatus struct {
	LastAttemptAt time.Time `json:"lastAttemptAt"`
	// Outcome is "sent", "skipped", or "failed".
	Outcome string `json:"outcome"`
	// Reason is set when Outcome is "skipped" ("paused",
	// "config incomplete", or "no server configured").
	Reason string `json:"reason,omitempty"`
	// Err is set when Outcome is "failed".
	Err string `json:"err,omitempty"`
}

// telemetryDeps is what SetTelemetry wires and TriggerTelemetry reads,
// behind its own mutex so a settings reload can re-register a sender
// (new server.apiKey/baseUrl) without touching Runner.mu's critical
// sections.
type telemetryDeps struct {
	mu            sync.Mutex
	sender        TelemetrySender
	agentID       string
	clientVersion string
	// inFlight serializes passes: a slow POST never stacks a second one.
	inFlight sync.Mutex
	// statusMu guards lastStatus and lastSkipReason independently of
	// inFlight so Status() never blocks on a slow POST.
	statusMu       sync.Mutex
	lastStatus     *TelemetryStatus
	lastSkipReason string
}

func (r *Runner) recordTelemetrySkip(reason string) {
	now := time.Now()
	r.telemetry.statusMu.Lock()
	shouldLog := r.telemetry.lastSkipReason != reason
	r.telemetry.lastSkipReason = reason
	r.telemetry.lastStatus = &TelemetryStatus{
		LastAttemptAt: now,
		Outcome:       "skipped",
		Reason:        reason,
	}
	r.telemetry.statusMu.Unlock()
	if shouldLog {
		slog.Info("telemetry skipped", "reason", reason)
	}
}

func (r *Runner) recordTelemetryResult(err error) {
	st := &TelemetryStatus{
		LastAttemptAt: time.Now(),
		Outcome:       "sent",
	}
	if err != nil {
		st.Outcome = "failed"
		st.Err = err.Error()
	}
	r.telemetry.statusMu.Lock()
	r.telemetry.lastSkipReason = ""
	r.telemetry.lastStatus = st
	r.telemetry.statusMu.Unlock()
}

func (r *Runner) telemetryStatus() *TelemetryStatus {
	r.telemetry.statusMu.Lock()
	defer r.telemetry.statusMu.Unlock()
	if r.telemetry.lastStatus == nil {
		return nil
	}
	cp := *r.telemetry.lastStatus
	return &cp
}

// SetTelemetry registers (or, with a nil sender, clears) the
// POST /api/v1/agent/telemetry client and the identity it reports as.
// Re-called on every settings reload, same as SetServerProbe, so a rotated
// API key or base URL never leaves this posting through a stale client.
func (r *Runner) SetTelemetry(sender TelemetrySender, agentID, clientVersion string) {
	r.telemetry.mu.Lock()
	defer r.telemetry.mu.Unlock()
	r.telemetry.sender = sender
	r.telemetry.agentID = agentID
	r.telemetry.clientVersion = clientVersion
}

// TriggerTelemetry sends one scratch-storage/prune snapshot to the server:
// ingest.localEditRoot's volume capacity (total/free/used) and, once a
// prune pass has run this session, that pass's reclaimed bytes, duration
// and pruned-mirror count. ran=false covers "no server configured" (no
// sender), "paused", "config incomplete" (missing server.apiKey,
// server.baseUrl, or agentId, or an unspecified missing-fields list), and
// "a pass already in flight". Ingest-side gaps such as an empty
// ingest.localEditRoot do not block telemetry: the snapshot is still sent
// with MountPath "" and zero capacity without calling scratchUsageSnapshot
// (the server treats zero capacity as "no verdict"). Skip reasons (apart
// from an already in-flight pass) are logged once per state change at INFO.
// Every non-in-flight attempt is recorded in Status().Telemetry. A send
// failure is returned (and logged by the caller's loop) but never retried
// here: the next tick sends a fresher snapshot anyway.
//
// Gated on the session pause (AGENTS.md invariant 15's paused gate): an
// operator who paused the tray mid-shoot gets no background network calls
// from it. Called from its own timer goroutine (cmd/branchdam-agent's
// telemetry loop), never from the menu loop -- the POST may block. The
// disk usage comes from the same cached reading Status() uses
// (scratchUsageSnapshot): statfs on an unreachable share can hang with no
// context to bound it, and a hung call here would stall every later tick.
// Before the first background reading lands the snapshot reports zero
// capacity, which the server treats as "no verdict", not "disk full";
// the startup pass waits for that reading first (WaitScratchUsage).
//
// The mirror/render-cache/proxy/prunable breakdown fields stay zero: the
// agent does not walk localEditRoot to size them, and a made-up number
// would be worse than an honest zero.
func (r *Runner) TriggerTelemetry(ctx context.Context) (ran bool, err error) {
	if r.paused.Load() {
		r.recordTelemetrySkip("paused")
		return false, nil
	}
	if r.serverConfigIncomplete() {
		r.recordTelemetrySkip("config incomplete")
		return false, nil
	}
	if !r.telemetry.inFlight.TryLock() {
		return false, nil
	}
	defer r.telemetry.inFlight.Unlock()

	r.telemetry.mu.Lock()
	sender := r.telemetry.sender
	agentID := r.telemetry.agentID
	clientVersion := r.telemetry.clientVersion
	r.telemetry.mu.Unlock()

	r.mu.Lock()
	scratchDir := r.scratchDir
	lastPrune := r.lastPrune
	r.mu.Unlock()

	if sender == nil {
		r.recordTelemetrySkip("no server configured")
		return false, nil
	}

	in := branchdam.AgentTelemetryInput{
		AgentID:        agentID,
		ClientVersion:  clientVersion,
		TimestampUnix:  time.Now().Unix(),
		ScratchStorage: branchdam.AgentScratchStorageDTO{MountPath: scratchDir},
	}
	if scratchDir != "" {
		if usage := r.scratchUsageSnapshot(scratchDir); usage.Err != "" {
			// Still send: the prune stats and the "agent is alive" timestamp
			// are useful on their own, and the dashboard shows zero capacity
			// rather than a stale reading.
			slog.Debug("telemetry: scratch disk usage unavailable", "path", scratchDir, "err", usage.Err)
		} else {
			in.ScratchStorage.TotalBytes = clampInt64(usage.TotalBytes)
			in.ScratchStorage.FreeBytes = clampInt64(usage.FreeBytes)
			if usage.TotalBytes >= usage.FreeBytes {
				in.ScratchStorage.UsedBytes = clampInt64(usage.TotalBytes - usage.FreeBytes)
			}
		}
	}
	if lastPrune != nil {
		in.PruneStats = &branchdam.AgentPruneStatsDTO{
			LastPruneTimestampUnix: lastPrune.At.Unix(),
			LastReclaimedBytes:     lastPrune.FreedBytes,
			LastPruneDurationMs:    lastPrune.Duration.Milliseconds(),
			PrunedItemCounts:       map[string]int{"mirrors": lastPrune.Pruned},
		}
	}

	if _, err := sender.SendTelemetry(ctx, in); err != nil {
		r.recordTelemetryResult(err)
		return true, err
	}
	r.recordTelemetryResult(nil)
	return true, nil
}

// serverConfigIncomplete reports whether ConfigIncomplete is set because
// of a missing server-side field (server.apiKey, server.baseUrl, or
// agentId) or with an unspecified missing-fields list. Telemetry only
// needs those fields to POST to the server; ingest-side gaps such as an
// empty ingest.localEditRoot still leave ConfigIncomplete true (gating
// ingest/drain/prune), but must not stop telemetry from reporting the
// workstation with zero scratch capacity.
func (r *Runner) serverConfigIncomplete() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.configIncomplete {
		return false
	}
	if len(r.missingFields) == 0 {
		return true
	}
	for _, f := range r.missingFields {
		switch f {
		case "server.apiKey", "server.baseUrl", "agentId":
			return true
		}
	}
	return false
}

// scratchUsagePollInterval is how often WaitScratchUsage looks for the
// background reading.
const scratchUsagePollInterval = 25 * time.Millisecond

// WaitScratchUsage kicks the background disk-usage refresh for the current
// localEditRoot and waits until a reading for that path has landed (a
// statfs answer, or its error), for at most timeout or until ctx is done.
// It reports whether a reading landed. The wait is always bounded: statfs
// on an unreachable share can hang with no context to cancel it, and the
// hung call is left to finish on its own goroutine. With no localEditRoot
// there is nothing to read and it returns false at once.
//
// The tray's startup telemetry pass calls it first, so the server (which
// keeps only the latest snapshot) gets capacity from the first pass
// rather than the cold cache's zeros whenever statfs answers promptly.
func (r *Runner) WaitScratchUsage(ctx context.Context, timeout time.Duration) bool {
	r.mu.Lock()
	dir := r.scratchDir
	r.mu.Unlock()
	if dir == "" {
		return false
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(scratchUsagePollInterval)
	defer tick.Stop()
	for {
		// scratchUsageSnapshot starts a refresh when none is in flight
		// for dir and the cached reading is missing or stale.
		r.scratchUsageSnapshot(dir)
		r.scratchUsageMu.Lock()
		landed := r.scratchUsageDir == dir && !r.scratchUsageAt.IsZero()
		r.scratchUsageMu.Unlock()
		if landed {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return false
		case <-tick.C:
		}
	}
}

func clampInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}
