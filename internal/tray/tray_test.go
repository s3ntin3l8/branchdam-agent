package tray

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

// fakeIngester substitutes internal/ingest.Engine for tests, matching the
// pattern internal/ingest.Engine's own nodeCreator interface and
// cmd/branchdam-agent/preflight.go's helloCaller use.
type fakeIngester struct {
	result        ingest.CardResult
	offlineResult ingest.OfflineCardResult
	err           error
	offlineErr    error
	calls         []string
	offlineCalls  []string
	inPlace       []bool // per IngestCard call: whether ctx asked for in place
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(original) })
	return &buf
}

func (f *fakeIngester) IngestCard(ctx context.Context, cardRoot string) (ingest.CardResult, error) {
	f.calls = append(f.calls, cardRoot)
	f.inPlace = append(f.inPlace, ingest.InPlaceOf(ctx))
	return f.result, f.err
}

func (f *fakeIngester) IngestCardOffline(_ context.Context, cardRoot string) (ingest.OfflineCardResult, error) {
	f.offlineCalls = append(f.offlineCalls, cardRoot)
	return f.offlineResult, f.offlineErr
}

// fakeQueueReader/fakeDrainer/fakePruner substitute the real internal/queue
// and internal/prune wiring for Runner tests -- same pattern as
// fakeIngester.
type fakeQueueReader struct {
	counts QueueCounts
	err    error
}

func (f *fakeQueueReader) Counts(_ context.Context) (QueueCounts, error) {
	return f.counts, f.err
}

type fakeDrainer struct {
	summary DrainSummary
	err     error
	started chan struct{}
	release chan struct{}
	calls   int
}

func (f *fakeDrainer) Drain(_ context.Context) (DrainSummary, error) {
	f.calls++
	if f.started != nil {
		close(f.started)
		<-f.release
	}
	return f.summary, f.err
}

type fakePruner struct {
	summary PruneSummary
	err     error
	calls   int
}

func (f *fakePruner) Prune(_ context.Context) (PruneSummary, error) {
	f.calls++
	return f.summary, f.err
}

type fakeServerProbe struct {
	version string
	err     error
	started chan struct{}
	release chan struct{}
	calls   int
}

func (f *fakeServerProbe) Probe(_ context.Context) (string, error) {
	f.calls++
	if f.started != nil {
		close(f.started)
		<-f.release
	}
	return f.version, f.err
}

// fakeQueueReaderCapturesDeadline is a regression fixture for a Hermes
// review finding: Status() used to call Counts(context.Background()), an
// unbounded read on the 5s menu-refresh/status-page hot path that could
// hang the whole tray on a wedged or NAS-backed queue.db. It doesn't
// actually block (that would make this test slow); it just records
// whether the context it was handed carries a deadline.
type fakeQueueReaderCapturesDeadline struct {
	gotDeadline bool
}

func (f *fakeQueueReaderCapturesDeadline) Counts(ctx context.Context) (QueueCounts, error) {
	_, f.gotDeadline = ctx.Deadline()
	return QueueCounts{}, nil
}

// fakeIntegrationSyncer substitutes a real internal/luminar-backed syncer
// for Runner tests -- same pattern as fakeDrainer/fakePruner. started/
// release, when non-nil, block Sync until the test closes release, letting
// a test observe an in-flight pass.
type fakeIntegrationSyncer struct {
	summary SyncSummary
	err     error
	started chan struct{}
	release chan struct{}
	calls   int
}

func (f *fakeIntegrationSyncer) Sync(_ context.Context) (SyncSummary, error) {
	f.calls++
	if f.started != nil {
		close(f.started)
		<-f.release
	}
	return f.summary, f.err
}

// fakeHookInstaller substitutes a real internal/resolvehook-backed
// installer for Runner tests -- same pattern as fakeIntegrationSyncer.
type fakeHookInstaller struct {
	state   HookState
	err     error
	started chan struct{}
	release chan struct{}
	calls   int

	revealCalls int
	revealErr   error
}

func (f *fakeHookInstaller) Install(_ context.Context) (HookState, error) {
	f.calls++
	if f.started != nil {
		close(f.started)
		<-f.release
	}
	return f.state, f.err
}

func (f *fakeHookInstaller) Reveal() error {
	f.revealCalls++
	return f.revealErr
}

// waitForScratchUsage polls scratchUsageSnapshot until it reflects dir (the
// background refresh scratchUsageSnapshot itself kicks off has had time to
// complete), or fails the test after a generous deadline -- the whole point
// of the async design is that Status() never blocks for this, so a test
// that wants the SETTLED reading has to poll for it instead.
func waitForScratchUsage(t *testing.T, r *Runner, dir string) ScratchUsage {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		// scratchUsageSnapshot's return value is deliberately NOT used
		// here -- only its side effect (kicking a background refresh
		// when one is needed) matters on this call. The settled check
		// and the value returned below must come from the SAME lock
		// acquisition: reading scratchUsageSnapshot's return value and
		// THEN separately re-locking to check "settled" leaves a gap a
		// background refresh can complete inside, making an
		// already-captured stale `usage` look settled (a real,
		// reproducible flake this exact split used to have -- confirmed
		// with `go test -race -count=200`, a review finding on this PR).
		r.scratchUsageSnapshot(dir)

		r.scratchUsageMu.Lock()
		settled := r.scratchUsageDir == dir && r.scratchUsageInFlightDir != dir
		usage := r.scratchUsage
		r.scratchUsageMu.Unlock()
		if settled {
			return usage
		}
		if time.Now().After(deadline) {
			t.Fatalf("scratch usage for %q never settled within the test deadline", dir)
		}
		time.Sleep(time.Millisecond)
	}
}

func usageKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// detectorRunningIntervalFor returns the running detector's interval and
// its done channel (nil when no detector runs).
func detectorRunningIntervalFor(r *Runner) (time.Duration, chan struct{}) {
	r.detectorMu.Lock()
	defer r.detectorMu.Unlock()
	return r.detectorRunningInterval, r.detectorDone
}

// ctxBlockingIngester blocks its first IngestCard until release closes or
// the ingest's ctx is cancelled, and reports which on canceled.
type ctxBlockingIngester struct {
	started  chan struct{}
	release  chan struct{}
	canceled chan error
	once     sync.Once
}

func (b *ctxBlockingIngester) IngestCard(ctx context.Context, _ string) (ingest.CardResult, error) {
	var err error
	b.once.Do(func() {
		close(b.started)
		select {
		case <-b.release:
		case <-ctx.Done():
			err = ctx.Err()
			b.canceled <- err
		}
	})
	return ingest.CardResult{}, err
}

func (b *ctxBlockingIngester) IngestCardOffline(_ context.Context, _ string) (ingest.OfflineCardResult, error) {
	return ingest.OfflineCardResult{}, nil
}

// detectorRunningRequireDCIMFor returns whether the running detector
// requires DCIM/, and its done channel (nil when no detector runs).
func detectorRunningRequireDCIMFor(r *Runner) (bool, chan struct{}) {
	r.detectorMu.Lock()
	defer r.detectorMu.Unlock()
	return r.detectorRunningRequireDCIM, r.detectorDone
}

// closeCountingIngester counts IngestCard and Close calls.
type closeCountingIngester struct {
	mu     sync.Mutex
	calls  int
	closes int
}

func (c *closeCountingIngester) IngestCard(_ context.Context, _ string) (ingest.CardResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return ingest.CardResult{}, nil
}

func (c *closeCountingIngester) IngestCardOffline(_ context.Context, _ string) (ingest.OfflineCardResult, error) {
	return ingest.OfflineCardResult{}, nil
}

func (c *closeCountingIngester) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closes++
}

func (c *closeCountingIngester) closeCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closes
}

// fakeSelfUpdater is a no-op SelfUpdater shared by tests across build
// tags (run_unsupported_test.go's Linux stub test and, eventually,
// run_supported_test.go's windows/darwin ones).
type fakeSelfUpdater struct{}

func (fakeSelfUpdater) Status() UpdateStatus                          { return UpdateStatus{} }
func (fakeSelfUpdater) ApplyLatest(_ context.Context) (string, error) { return "", nil }
func (fakeSelfUpdater) RollbackAvailable() (string, bool)             { return "", false }
func (fakeSelfUpdater) Rollback(_ context.Context) (string, error)    { return "", nil }

// fakeSettings is a no-op Settings shared by tests across build tags, the
// same way fakeSelfUpdater is.
type fakeSettings struct{}

func (fakeSettings) Snapshot() SettingsView                                 { return SettingsView{} }
func (fakeSettings) SetBool(_ string, _ bool) error                         { return nil }
func (fakeSettings) SetInt(_ string, _ int) error                           { return nil }
func (fakeSettings) SetStringSlice(_ string, _ []string) error              { return nil }
func (fakeSettings) SetString(_, _ string) error                            { return nil }
func (fakeSettings) SetIntegrationPath(_ IntegrationID, _ string) error     { return nil }
func (fakeSettings) SetIntegrationRewrites(_ IntegrationID, _ string) error { return nil }
func (fakeSettings) SetPathMappings(_ []PathMappingEntry) error             { return nil }
func (fakeSettings) SetArchiveMapping(_ string, _ int64) error              { return nil }
func (fakeSettings) SetTier0Location(_ int64) error                         { return nil }
func (fakeSettings) Pair(_, _, _ string) error                              { return nil }
func (fakeSettings) Reload() error                                          { return nil }
func (fakeSettings) OpenConfigFile() error                                  { return nil }
func (fakeSettings) RevealConfigFolder() error                              { return nil }

type blockingIngester struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingIngester) IngestCard(_ context.Context, _ string) (ingest.CardResult, error) {
	b.once.Do(func() {
		close(b.started)
		<-b.release
	})
	return ingest.CardResult{}, nil
}

func (b *blockingIngester) IngestCardOffline(_ context.Context, _ string) (ingest.OfflineCardResult, error) {
	return ingest.OfflineCardResult{}, nil
}

type fakeIngestGate struct {
	calls   []string
	proceed bool
	err     error
}

func (f *fakeIngestGate) Confirm(_ context.Context, volumePath, volumeName string) (bool, error) {
	f.calls = append(f.calls, volumePath)
	return f.proceed, f.err
}

type blockingNodeCreator struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingNodeCreator) PostNodeCreatedWithUUID(ctx context.Context, _ string, payload branchdam.NodeCreatedPayload, _ string) (*branchdam.EventResponse, error) {
	b.once.Do(func() { close(b.entered) })
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &branchdam.EventResponse{EventID: "evt-1"}, nil
}
