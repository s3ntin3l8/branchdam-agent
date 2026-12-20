package tray

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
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

func TestTriggerIngestCountsOutcomes(t *testing.T) {
	fi := &fakeIngester{result: ingest.CardResult{Files: []ingest.FileResult{
		{SourcePath: "a 2.jpg", Duplicate: true},
		{SourcePath: "b.xmp 2", Skipped: true, Duplicate: true},
		{SourcePath: "c.jpg", Err: errors.New("boom")},
	}}}
	r := NewRunner(fi, []string{"/media/card"}, "/scratch")

	summary := r.TriggerIngest(context.Background(), "/media/card")

	if summary.Submitted != 1 || summary.Skipped != 1 || summary.Failed != 1 || summary.Duplicates != 2 {
		t.Fatalf("got %+v, want 1/1/1 with two duplicate names", summary)
	}
	if summary.OK() {
		t.Error("expected OK()=false when a file failed")
	}
	if len(fi.calls) != 1 || fi.calls[0] != "/media/card" {
		t.Errorf("expected IngestCard called once with the card path, got %v", fi.calls)
	}

	st := r.Status(UpdateStatus{})
	if st.LastIngest == nil || st.LastIngest.Failed != 1 || st.LastIngest.Duplicates != 2 {
		t.Fatalf("expected Status() to reflect the last TriggerIngest call, got %+v", st.LastIngest)
	}
	wire, err := json.Marshal(st.LastIngest)
	if err != nil || !strings.Contains(string(wire), `"duplicates":2`) {
		t.Errorf("last ingest JSON = %s, %v; want duplicates=2", wire, err)
	}
}

func TestTriggerIngestEngineError(t *testing.T) {
	fi := &fakeIngester{err: errors.New("walk failed")}
	r := NewRunner(fi, nil, "")

	summary := r.TriggerIngest(context.Background(), "/media/card")
	if summary.Err == nil {
		t.Fatal("expected an error to be recorded")
	}
	if summary.OK() {
		t.Error("expected OK()=false on engine error")
	}
}

func TestTriggerIngestOfflineFallbackWhenArchiveUnreachable(t *testing.T) {
	fi := &fakeIngester{
		offlineResult: ingest.OfflineCardResult{
			Files: []ingest.OfflineFileResult{
				{SourcePath: "a.jpg", LocalPath: "/scratch/a.jpg", Queued: true},
				{SourcePath: "b.xmp 2", Skipped: true, Duplicate: true},
			},
		},
	}
	r := NewRunner(fi, []string{"/media/card"}, "/scratch")
	r.SetArchiveRoot("/nas/archive")
	r.SetArchiveProber(func(ctx context.Context, archiveRoot string) bool {
		return false // simulate NAS unreachable
	})
	qr := &fakeQueueReader{counts: QueueCounts{AwaitingUpload: 2}}
	r.SetQueueDeps(qr, nil, nil)

	summary := r.TriggerIngest(context.Background(), "/media/card")

	if !summary.Offline {
		t.Error("expected summary.Offline=true when falling back to offline ingest")
	}
	if summary.Submitted != 1 || summary.Skipped != 1 || summary.Failed != 0 || summary.Duplicates != 1 {
		t.Fatalf("got summary %+v, want 1 submitted, 1 skipped, 0 failed, 1 duplicate name", summary)
	}
	if !summary.OK() {
		t.Error("expected summary.OK()=true when offline files queued cleanly")
	}
	if len(fi.calls) != 0 {
		t.Errorf("expected IngestCard NOT called, got %v", fi.calls)
	}
	if len(fi.offlineCalls) != 1 || fi.offlineCalls[0] != "/media/card" {
		t.Errorf("expected IngestCardOffline called once with /media/card, got %v", fi.offlineCalls)
	}

	st := r.Status(UpdateStatus{})
	if st.LastIngest == nil || !st.LastIngest.Offline {
		t.Error("expected st.LastIngest.Offline=true")
	}
	if st.QueueStatus.Counts.Pending() != 2 {
		t.Errorf("expected QueueStatus.Pending=2, got %d", st.QueueStatus.Counts.Pending())
	}
}

func TestTriggerIngestOfflineFallbackUnconfiguredShowsError(t *testing.T) {
	fi := &fakeIngester{}
	r := NewRunner(fi, []string{"/media/card"}, "/scratch")
	r.SetArchiveRoot("/nas/archive")
	r.SetArchiveProber(func(ctx context.Context, archiveRoot string) bool {
		return false // simulate NAS unreachable
	})
	// Queue is NOT configured (SetQueueDeps not called)

	var notifiedTitle, notifiedMsg string
	r.SetErrorNotifier(func(title, message string) {
		notifiedTitle = title
		notifiedMsg = message
	})

	summary := r.TriggerIngest(context.Background(), "/media/card")

	if summary.Err == nil {
		t.Fatal("expected summary.Err when NAS unreachable and queue not configured")
	}
	wantMsg := "NAS unreachable. Set offline.tier0ContainerRoot (with the offline queue on) to enable field ingest"
	if summary.Err.Error() != wantMsg {
		t.Errorf("got err %q, want %q", summary.Err.Error(), wantMsg)
	}
	if len(fi.calls) != 0 || len(fi.offlineCalls) != 0 {
		t.Errorf("expected neither IngestCard nor IngestCardOffline to be called")
	}
	if notifiedTitle != "branchDAM Ingest" {
		t.Errorf("expected notifyError title %q, got %q", "branchDAM Ingest", notifiedTitle)
	}
	if notifiedMsg != wantMsg {
		t.Errorf("expected notifyError called with message %q, got %q (title %q)", wantMsg, notifiedMsg, notifiedTitle)
	}
}

// TestTriggerIngestNoWaitGateHeldNotifiesOnce: the archive probe now runs
// only once the gate is held (#416), so with the gate busy a no-wait
// ingest reports the gate-busy reason, probes nothing, and the operator
// gets exactly that one notification.
func TestTriggerIngestNoWaitGateHeldNotifiesOnce(t *testing.T) {
	r := NewRunner(&fakeIngester{}, []string{"/media/card"}, "/scratch")
	r.SetArchiveRoot("/nas/archive")
	probed := false
	r.SetArchiveProber(func(context.Context, string) bool { probed = true; return false })
	var msgs []string
	r.SetErrorNotifier(func(_, message string) { msgs = append(msgs, message) })
	release, ok := r.TryLockIdle()
	if !ok {
		t.Fatal("TryLockIdle on an idle runner failed")
	}
	defer release()

	sum := r.TriggerIngestNoWait(context.Background(), "/media/card")
	if sum.Err == nil || !strings.Contains(sum.Err.Error(), "holds the gate") {
		t.Errorf("Err = %v, want the gate-busy reason", sum.Err)
	}
	if probed {
		t.Error("the archive probe ran without the gate")
	}
	if len(msgs) != 1 {
		t.Errorf("notifications = %q, want exactly one", msgs)
	}
}

func TestTriggerIngestProberTrueRunsOnline(t *testing.T) {
	fi := &fakeIngester{
		result: ingest.CardResult{
			Files: []ingest.FileResult{
				{SourcePath: "a.jpg"},
			},
		},
	}
	r := NewRunner(fi, []string{"/media/card"}, "/scratch")
	r.SetArchiveRoot("/nas/archive")
	r.SetArchiveProber(func(ctx context.Context, archiveRoot string) bool {
		return true // simulate NAS reachable
	})
	qr := &fakeQueueReader{counts: QueueCounts{AwaitingUpload: 1}}
	r.SetQueueDeps(qr, nil, nil)

	summary := r.TriggerIngest(context.Background(), "/media/card")

	if summary.Offline {
		t.Error("expected summary.Offline=false when prober returns true")
	}
	if len(fi.calls) != 1 || fi.calls[0] != "/media/card" {
		t.Errorf("expected IngestCard called once, got %v", fi.calls)
	}
	if len(fi.offlineCalls) != 0 {
		t.Errorf("expected IngestCardOffline NOT called, got %v", fi.offlineCalls)
	}

	st := r.Status(UpdateStatus{})
	if st.LastIngest == nil || st.LastIngest.Offline {
		t.Error("expected st.LastIngest.Offline=false")
	}
}

func TestTriggerIngestProberTrueButIngestFails(t *testing.T) {
	wantErr := errors.New("copy failed")
	fi := &fakeIngester{err: wantErr}
	r := NewRunner(fi, []string{"/media/card"}, "/scratch")
	r.SetArchiveRoot("/nas/archive")
	r.SetArchiveProber(func(ctx context.Context, archiveRoot string) bool {
		return true
	})
	r.SetQueueDeps(&fakeQueueReader{}, nil, nil)

	summary := r.TriggerIngest(context.Background(), "/media/card")

	if !errors.Is(summary.Err, wantErr) {
		t.Fatalf("summary.Err = %v, want %v", summary.Err, wantErr)
	}
	if summary.Offline {
		t.Error("expected prober=true to keep the ingest online even when IngestCard fails")
	}
	if len(fi.calls) != 1 {
		t.Errorf("expected one online ingest call, got %d", len(fi.calls))
	}
	if len(fi.offlineCalls) != 0 {
		t.Errorf("expected no offline fallback after a reachable probe, got %d calls", len(fi.offlineCalls))
	}
}

// TestTriggerIngestOfflineSummary pins the offline
// summary's bucketing: a resume of an earlier run is reported as Resumed,
// not as fresh work, and a result that is neither queued, resumed nor
// deliberately skipped counts as Failed -- so OK() is false and the card
// is never auto-ejected on its strength.
func TestTriggerIngestOfflineSummary(t *testing.T) {
	fi := &fakeIngester{
		offlineResult: ingest.OfflineCardResult{
			Files: []ingest.OfflineFileResult{
				{SourcePath: "a.jpg", Queued: true},
				{SourcePath: "b.jpg", Queued: true, AlreadyQueued: true},
				{SourcePath: "c.xmp", Queued: true, Skipped: true, IsSidecar: true},
				{SourcePath: "trashed.jpg", Skipped: true, TrashedOnServer: true},
			},
		},
	}
	r := NewRunner(fi, []string{"/media/card"}, "/scratch")
	r.SetArchiveProber(func(context.Context, string) bool { return false })
	r.SetQueueDeps(&fakeQueueReader{}, nil, nil)

	summary := r.TriggerIngest(context.Background(), "/media/card")
	if summary.Submitted != 1 || summary.Resumed != 1 || summary.Skipped != 1 || summary.TrashedOnServer != 1 || summary.Failed != 0 {
		t.Fatalf("got %+v, want 1 submitted, 1 resumed, 1 skipped, 1 trashed, 0 failed", summary)
	}
	if !summary.OK() {
		t.Error("expected OK()=true: every file was queued, resumed or deliberately skipped")
	}

	fi.offlineResult = ingest.OfflineCardResult{Files: []ingest.OfflineFileResult{
		{SourcePath: "a.jpg", Queued: true},
		{SourcePath: "d.jpg"}, // neither written nor resumed
	}}
	r.SetAutoEject(true)
	r.SetMountPointFunc(mountPoint)
	ejected := false
	r.SetEjectFunc(func(string) error { ejected = true; return nil })
	summary = r.TriggerIngest(context.Background(), "/media/card")
	if summary.Failed != 1 {
		t.Fatalf("got %+v, want the unqueued, unresumed file counted as failed", summary)
	}
	if summary.OK() {
		t.Error("expected OK()=false when a file was neither written nor resumed")
	}
	if ejected {
		t.Error("card must not be ejected when a file was neither written nor resumed")
	}
}

func TestTriggerIngestOfflineFallbackUsesOfflineNotification(t *testing.T) {
	fi := &fakeIngester{
		offlineResult: ingest.OfflineCardResult{
			Files: []ingest.OfflineFileResult{{SourcePath: "a.jpg", LocalPath: "/scratch/a.jpg", Queued: true}},
		},
	}
	r := NewRunner(fi, []string{"/media/card"}, "/scratch")
	r.SetArchiveProber(func(context.Context, string) bool { return false })
	r.SetQueueDeps(&fakeQueueReader{}, nil, nil)
	var notification string
	r.SetNotifier(func(_, message string) {
		notification = message
	})

	summary := r.TriggerIngest(context.Background(), "/media/card")

	if !summary.Offline {
		t.Fatal("expected offline summary")
	}
	if notification != "1 photo queued offline from card" {
		t.Fatalf("notification = %q, want offline wording", notification)
	}
}

func TestStatusQueueStatusNotConfiguredByDefault(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	st := r.Status(UpdateStatus{Enabled: true, Checked: true, CurrentVersion: "1.0.0"})
	if st.QueueStatus.Configured {
		t.Error("expected QueueStatus.Configured=false when SetQueueDeps was never called -- never a fabricated number")
	}
	if st.QueueStatus.Counts != (QueueCounts{}) {
		t.Errorf("expected a zero-value Counts when not configured, got %+v", st.QueueStatus.Counts)
	}
	if st.SelfUpdate.Note() != "up to date (1.0.0)" {
		t.Errorf("got %q", st.SelfUpdate.Note())
	}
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

func TestStatusReflectsQueueCounts(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetQueueDeps(&fakeQueueReader{counts: QueueCounts{AwaitingUpload: 3, Failed: 1}}, nil, nil)

	st := r.Status(UpdateStatus{})
	if !st.QueueStatus.Configured {
		t.Fatal("expected Configured=true once SetQueueDeps is called with a non-nil reader")
	}
	if st.QueueStatus.Counts.Pending() != 3 || st.QueueStatus.Counts.Failed != 1 {
		t.Errorf("got %+v", st.QueueStatus.Counts)
	}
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

func TestStatusBoundsQueueCountsRead(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fq := &fakeQueueReaderCapturesDeadline{}
	r.SetQueueDeps(fq, nil, nil)

	r.Status(UpdateStatus{})

	if !fq.gotDeadline {
		t.Error("expected Status() to pass a context with a deadline to QueueReader.Counts, not context.Background()")
	}
}

func TestStatusSurfacesQueueReadError(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	wantErr := errors.New("queue.db: disk I/O error")
	r.SetQueueDeps(&fakeQueueReader{err: wantErr}, nil, nil)

	st := r.Status(UpdateStatus{})
	if !st.QueueStatus.Configured {
		t.Fatal("expected Configured=true -- a read error is not the same as unconfigured")
	}
	if !errors.Is(st.QueueStatus.Err, wantErr) {
		t.Errorf("got Err=%v, want %v -- an unreadable queue.db must surface as an error, never a fabricated 0", st.QueueStatus.Err, wantErr)
	}
	if st.QueueStatus.Counts != (QueueCounts{}) {
		t.Error("expected zero Counts alongside a read error, not a stale or fabricated value")
	}
}

func TestTriggerDrainRunsAndRecordsLastDrain(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 2, RebasesDone: 1}}
	r.SetQueueDeps(nil, fd, nil)

	summary, ran := r.TriggerDrain(context.Background())
	if !ran {
		t.Fatal("expected TriggerDrain to run when a Drainer is configured and idle")
	}
	if summary.NodeCreatedSent != 2 || summary.RebasesDone != 1 {
		t.Errorf("got %+v", summary)
	}
	if summary.At.IsZero() {
		t.Error("expected TriggerDrain to stamp At, not leave it to the Drainer")
	}

	st := r.Status(UpdateStatus{})
	if st.QueueStatus.LastDrain == nil || st.QueueStatus.LastDrain.NodeCreatedSent != 2 {
		t.Errorf("expected Status to reflect the last drain, got %+v", st.QueueStatus.LastDrain)
	}
}

func TestTriggerDrainSkipsWhenNotConfigured(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	_, ran := r.TriggerDrain(context.Background())
	if ran {
		t.Error("expected TriggerDrain to report ran=false when no Drainer is wired")
	}
}

// TestTriggerDrainSkipsWhenConfigIncomplete verifies the gate added
// alongside triggerIngest's own ErrConfigIncomplete check: a Drainer can
// be fully wired and idle, but a drain pass must still no-op while
// required config fields are missing -- the dummy client used in that
// state (cmd/branchdam-agent's resolveServerConfig) must never be dialed
// by a timer tick or a menu click.
func TestTriggerDrainSkipsWhenConfigIncomplete(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 2}}
	r.SetQueueDeps(nil, fd, nil)
	r.SetConfigIncomplete(true, []string{"server.apiKey"})

	_, ran := r.TriggerDrain(context.Background())
	if ran {
		t.Error("expected TriggerDrain to report ran=false while config is incomplete")
	}
	if fd.calls != 0 {
		t.Errorf("expected Drain to never be called while config is incomplete, got %d calls", fd.calls)
	}
}

func TestTriggerDrainSkipsConcurrentPass(t *testing.T) {
	fd := &fakeDrainer{started: make(chan struct{}), release: make(chan struct{})}
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetQueueDeps(nil, fd, nil)

	done := make(chan struct{})
	go func() {
		r.TriggerDrain(context.Background())
		close(done)
	}()
	<-fd.started

	if _, ran := r.TriggerDrain(context.Background()); ran {
		t.Error("expected a second TriggerDrain to skip (ran=false) while a pass is already running, not queue behind it")
	}

	close(fd.release)
	<-done
	if fd.calls != 1 {
		t.Errorf("expected exactly 1 Drain call, got %d", fd.calls)
	}
}

func TestTriggerDrainNeverBlocksOnIngestGate(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fi := &blockingIngester{started: started, release: release}
	r := NewRunner(fi, nil, "")
	fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 1}}
	r.SetQueueDeps(nil, fd, nil)

	go r.TriggerIngest(context.Background(), "/media/a")
	<-started

	done := make(chan struct{})
	go func() {
		_, ran := r.TriggerDrain(context.Background())
		if !ran {
			t.Error("expected TriggerDrain to run even while an ingest holds Runner.gate -- drainMu is a separate lock")
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("TriggerDrain appears to be blocked on Runner.gate -- it must use its own drainMu")
	}

	close(release)
}

func TestTriggerPruneRunsAndRecordsLastPrune(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fp := &fakePruner{summary: PruneSummary{Pruned: 4, FreedBytes: 1024}}
	r.SetQueueDeps(nil, nil, fp)

	summary, ran := r.TriggerPrune(context.Background())
	if !ran {
		t.Fatal("expected TriggerPrune to run when a Pruner is configured and idle")
	}
	if summary.Pruned != 4 || summary.FreedBytes != 1024 {
		t.Errorf("got %+v", summary)
	}

	st := r.Status(UpdateStatus{})
	if !st.QueueStatus.PruneEnabled {
		t.Error("expected PruneEnabled=true once a Pruner is wired")
	}
	if st.QueueStatus.LastPrune == nil || st.QueueStatus.LastPrune.Pruned != 4 {
		t.Errorf("expected Status to reflect the last prune, got %+v", st.QueueStatus.LastPrune)
	}
}

func TestTriggerPruneSkipsWhenNotConfigured(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	_, ran := r.TriggerPrune(context.Background())
	if ran {
		t.Error("expected TriggerPrune to report ran=false when no Pruner is wired")
	}
	if r.Status(UpdateStatus{}).QueueStatus.PruneEnabled {
		t.Error("expected PruneEnabled=false when no Pruner is wired")
	}
}

// TestTriggerPruneSkipsWhenConfigIncomplete mirrors
// TestTriggerDrainSkipsWhenConfigIncomplete for TriggerPrune.
func TestTriggerPruneSkipsWhenConfigIncomplete(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fp := &fakePruner{summary: PruneSummary{Pruned: 4}}
	r.SetQueueDeps(nil, nil, fp)
	r.SetConfigIncomplete(true, []string{"ingest.archiveRoot"})

	_, ran := r.TriggerPrune(context.Background())
	if ran {
		t.Error("expected TriggerPrune to report ran=false while config is incomplete")
	}
	if fp.calls != 0 {
		t.Errorf("expected Prune to never be called while config is incomplete, got %d calls", fp.calls)
	}
}

func TestTriggerPruneSharesGateWithIngest(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fi := &blockingIngester{started: started, release: release}
	r := NewRunner(fi, nil, "")
	fp := &fakePruner{summary: PruneSummary{Pruned: 1}}
	r.SetQueueDeps(nil, nil, fp)

	go r.TriggerIngest(context.Background(), "/media/a")
	<-started

	if _, ran := r.TriggerPrune(context.Background()); ran {
		t.Error("expected TriggerPrune to skip (ran=false) while an ingest holds Runner.gate -- prune deletes from LocalEditRoot while ingest writes into it")
	}

	close(release)
}

func TestTriggerServerProbeRunsAndRecordsResult(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetServerProbe(&fakeServerProbe{version: "1.10.0"})

	result, ran := r.TriggerServerProbe(context.Background())
	if !ran {
		t.Fatal("expected TriggerServerProbe to run when a ServerProbe is configured")
	}
	if !result.OK || result.Version != "1.10.0" {
		t.Errorf("got %+v, want OK=true Version=1.10.0", result)
	}
	if result.At.IsZero() {
		t.Error("expected TriggerServerProbe to stamp At")
	}

	st := r.Status(UpdateStatus{})
	if st.ServerProbe == nil || !st.ServerProbe.OK || st.ServerProbe.Version != "1.10.0" {
		t.Errorf("expected Status to reflect the last probe, got %+v", st.ServerProbe)
	}
}

func TestTriggerServerProbeSkipsWhenNotConfigured(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	_, ran := r.TriggerServerProbe(context.Background())
	if ran {
		t.Error("expected TriggerServerProbe to report ran=false when no ServerProbe is wired")
	}
	if r.Status(UpdateStatus{}).ServerProbe != nil {
		t.Error("expected Status.ServerProbe to stay nil when no ServerProbe is wired")
	}
}

// TestSetServerProbeNilClearsStaleResult pins a real bug caught in review:
// SetServerProbe(nil) used to only clear r.probe, leaving r.lastProbe (and
// therefore Status().ServerProbe) reporting the last successful result
// forever. Concretely, blanking server.baseUrl in the Settings window
// reaches this exact path (registerServerProbe(..., false) ->
// SetServerProbe(nil)), and the Server card would keep showing "reachable"
// from before the operator cleared the field -- the same staleness
// TriggerServerProbe's own doc comment says this feature exists to avoid.
func TestSetServerProbeNilClearsStaleResult(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetServerProbe(&fakeServerProbe{version: "1.10.0"})
	if _, ran := r.TriggerServerProbe(context.Background()); !ran {
		t.Fatal("expected the initial probe to run")
	}
	if r.Status(UpdateStatus{}).ServerProbe == nil {
		t.Fatal("expected a non-nil ServerProbe result after a successful probe")
	}

	r.SetServerProbe(nil)

	if got := r.Status(UpdateStatus{}).ServerProbe; got != nil {
		t.Errorf("expected Status.ServerProbe to be nil after SetServerProbe(nil), got %+v (stale result)", got)
	}
}

// TestTriggerServerProbeIgnoresConfigIncompleteAndPaused pins the
// deliberate divergence from TriggerDrain/TriggerPrune documented on
// TriggerServerProbe: confirming server reachability is useful precisely
// while an operator is still filling in the storage half of setup, and
// pause (shoot-mode) only ever meant to suspend automatic detection/
// draining, never a manual "Test connection" click.
func TestTriggerServerProbeIgnoresConfigIncompleteAndPaused(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fp := &fakeServerProbe{version: "1.10.0"}
	r.SetServerProbe(fp)
	r.SetConfigIncomplete(true, []string{"ingest.localEditRoot"})
	r.SetPaused(true)

	_, ran := r.TriggerServerProbe(context.Background())
	if !ran {
		t.Error("expected TriggerServerProbe to run despite ConfigIncomplete and Paused")
	}
	if fp.calls != 1 {
		t.Errorf("expected exactly 1 Probe call, got %d", fp.calls)
	}
}

func TestTriggerServerProbeReportsErr(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetServerProbe(&fakeServerProbe{err: errors.New("dial tcp: connection refused")})

	result, ran := r.TriggerServerProbe(context.Background())
	if !ran {
		t.Fatal("expected TriggerServerProbe to run")
	}
	if result.OK {
		t.Error("expected OK=false on a probe error")
	}
	if result.Err == nil || result.Err.Error() != "dial tcp: connection refused" {
		t.Errorf("got Err=%v, want the probe's error preserved", result.Err)
	}
}

func TestTriggerServerProbeSkipsConcurrentPass(t *testing.T) {
	fp := &fakeServerProbe{started: make(chan struct{}), release: make(chan struct{})}
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetServerProbe(fp)

	done := make(chan struct{})
	go func() {
		r.TriggerServerProbe(context.Background())
		close(done)
	}()
	<-fp.started

	if _, ran := r.TriggerServerProbe(context.Background()); ran {
		t.Error("expected a second TriggerServerProbe to skip (ran=false) while a probe is already running")
	}

	close(fp.release)
	<-done
	if fp.calls != 1 {
		t.Errorf("expected exactly 1 Probe call, got %d", fp.calls)
	}
}

// TestServerProbeResultJSONRoundTripsErr pins the JSON-shape trap flagged
// during review: a bare `error`-typed field marshals to "{}" by default
// (see ProbeResult.MarshalJSON's own doc comment), which would silently
// empty out the "unreachable" branch of the status page's Server card
// while every other assertion here still passed.
func TestServerProbeResultJSONRoundTripsErr(t *testing.T) {
	want := ProbeResult{OK: false, At: time.Now(), Err: errors.New("server rejected the agent API key")}
	b, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		OK  bool   `json:"ok"`
		Err string `json:"err"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.OK {
		t.Error("expected ok=false")
	}
	if got.Err != "server rejected the agent API key" {
		t.Errorf("err = %q, want the original message preserved through JSON", got.Err)
	}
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

func TestTriggerSyncRunsAndRecordsLastSync(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fs := &fakeIntegrationSyncer{summary: SyncSummary{PairsFound: 2, Emitted: 2}}
	r.SetIntegrationSyncers(map[IntegrationID]IntegrationSyncer{IntegrationLuminar: fs})

	summary, ran := r.TriggerSync(context.Background(), IntegrationLuminar)
	if !ran {
		t.Fatal("expected TriggerSync to run when a syncer is configured and idle")
	}
	if summary.PairsFound != 2 || summary.Emitted != 2 {
		t.Errorf("got %+v", summary)
	}
	if summary.At.IsZero() {
		t.Error("expected TriggerSync to stamp At, not leave it to the syncer")
	}

	st := r.Status(UpdateStatus{})
	var got *IntegrationStatus
	for i := range st.Integrations {
		if st.Integrations[i].ID == IntegrationLuminar {
			got = &st.Integrations[i]
		}
	}
	if got == nil {
		t.Fatal("expected an IntegrationStatus entry for IntegrationLuminar")
		return
	}
	if !got.Registered {
		t.Error("expected Registered=true once a syncer is wired")
	}
	if got.LastSync == nil || got.LastSync.Emitted != 2 {
		t.Errorf("expected Status to reflect the last sync, got %+v", got.LastSync)
	}
}

func TestTriggerSyncSkipsWhenNotRegistered(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	_, ran := r.TriggerSync(context.Background(), IntegrationLuminar)
	if ran {
		t.Error("expected TriggerSync to report ran=false when no syncer is wired for this ID")
	}
	st := r.Status(UpdateStatus{})
	for _, is := range st.Integrations {
		if is.ID == IntegrationLuminar && is.Registered {
			t.Error("expected Registered=false when no syncer is wired")
		}
	}
}

func TestTriggerSyncSkipsConcurrentPassSameID(t *testing.T) {
	fs := &fakeIntegrationSyncer{started: make(chan struct{}), release: make(chan struct{})}
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetIntegrationSyncers(map[IntegrationID]IntegrationSyncer{IntegrationLuminar: fs})

	done := make(chan struct{})
	go func() {
		r.TriggerSync(context.Background(), IntegrationLuminar)
		close(done)
	}()
	<-fs.started

	if _, ran := r.TriggerSync(context.Background(), IntegrationLuminar); ran {
		t.Error("expected a second TriggerSync for the SAME id to skip (ran=false) while a pass is already running")
	}

	close(fs.release)
	<-done
	if fs.calls != 1 {
		t.Errorf("expected exactly 1 Sync call, got %d", fs.calls)
	}
}

// TestTriggerSyncDifferentIDsDontBlockEachOther pins the deliberate
// per-ID (not single shared mutex) locking design: a pass in flight for
// one integration must never make a concurrent pass for a DIFFERENT
// integration report skipped.
func TestTriggerSyncDifferentIDsDontBlockEachOther(t *testing.T) {
	const otherID IntegrationID = "other-for-test"

	blocked := &fakeIntegrationSyncer{started: make(chan struct{}), release: make(chan struct{})}
	other := &fakeIntegrationSyncer{summary: SyncSummary{Emitted: 1}}
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetIntegrationSyncers(map[IntegrationID]IntegrationSyncer{
		IntegrationLuminar: blocked,
		otherID:            other,
	})

	done := make(chan struct{})
	go func() {
		r.TriggerSync(context.Background(), IntegrationLuminar)
		close(done)
	}()
	<-blocked.started

	if _, ran := r.TriggerSync(context.Background(), otherID); !ran {
		t.Error("expected a concurrent sync for a DIFFERENT id to run, not be blocked by an in-flight pass for another id")
	}

	close(blocked.release)
	<-done
}

func TestTriggerSyncNeverBlocksOnIngestGate(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fi := &blockingIngester{started: started, release: release}
	r := NewRunner(fi, nil, "")
	fs := &fakeIntegrationSyncer{summary: SyncSummary{Emitted: 1}}
	r.SetIntegrationSyncers(map[IntegrationID]IntegrationSyncer{IntegrationLuminar: fs})

	go r.TriggerIngest(context.Background(), "/media/a")
	<-started

	done := make(chan struct{})
	go func() {
		_, ran := r.TriggerSync(context.Background(), IntegrationLuminar)
		if !ran {
			t.Error("expected TriggerSync to run even while an ingest holds Runner.gate -- a sync uses its own locking, never gate")
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("TriggerSync appears to be blocked on Runner.gate")
	}

	close(release)
}

// TestTriggerIngestNeverBlocksOnSyncInFlight is the reverse of the above:
// a held sync must never block an ingest either -- neither direction
// shares a lock.
func TestTriggerIngestNeverBlocksOnSyncInFlight(t *testing.T) {
	fs := &fakeIntegrationSyncer{started: make(chan struct{}), release: make(chan struct{})}
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetIntegrationSyncers(map[IntegrationID]IntegrationSyncer{IntegrationLuminar: fs})

	go r.TriggerSync(context.Background(), IntegrationLuminar)
	<-fs.started

	done := make(chan struct{})
	go func() {
		r.TriggerIngest(context.Background(), "/media/a")
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("TriggerIngest appears to be blocked by an in-flight sync")
	}

	close(fs.release)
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

func TestTriggerHookInstallRunsAndRecordsState(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fh := &fakeHookInstaller{state: HookState{Dir: "/scripts", Installed: true, UpToDate: true}}
	r.SetHookInstallers(map[HookID]HookInstaller{HookResolve: fh})

	state, ran := r.TriggerHookInstall(context.Background(), HookResolve)
	if !ran {
		t.Fatal("expected TriggerHookInstall to run when an installer is configured and idle")
	}
	if !state.Installed || !state.UpToDate {
		t.Errorf("got %+v", state)
	}
	if state.At.IsZero() {
		t.Error("expected TriggerHookInstall to stamp At, not leave it to the installer")
	}

	st := r.Status(UpdateStatus{})
	hs, ok := st.Hook(HookResolve)
	if !ok {
		t.Fatal("expected a HookStatus entry for HookResolve")
	}
	if !hs.Registered {
		t.Error("expected Registered=true once an installer is wired")
	}
	if hs.State == nil || !hs.State.Installed {
		t.Errorf("expected Status to reflect the install result, got %+v", hs.State)
	}
}

func TestTriggerHookInstallSkipsWhenNotRegistered(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	_, ran := r.TriggerHookInstall(context.Background(), HookResolve)
	if ran {
		t.Error("expected TriggerHookInstall to report ran=false when no installer is wired")
	}
}

func TestTriggerHookInstallSkipsConcurrentPass(t *testing.T) {
	fh := &fakeHookInstaller{started: make(chan struct{}), release: make(chan struct{})}
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetHookInstallers(map[HookID]HookInstaller{HookResolve: fh})

	done := make(chan struct{})
	go func() {
		r.TriggerHookInstall(context.Background(), HookResolve)
		close(done)
	}()
	<-fh.started

	if _, ran := r.TriggerHookInstall(context.Background(), HookResolve); ran {
		t.Error("expected a second TriggerHookInstall for the SAME id to skip (ran=false) while an install is already running")
	}

	close(fh.release)
	<-done
	if fh.calls != 1 {
		t.Errorf("expected exactly 1 Install call, got %d", fh.calls)
	}
}

// TestSetHookStateSeedsCacheWithoutCallingInstaller pins the
// cache-only, never-live-compute contract: SetHookState must be usable to
// seed the initial state (from a one-time startup resolvehook.Detect call)
// without ever touching a registered installer.
func TestSetHookStateSeedsCacheWithoutCallingInstaller(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fh := &fakeHookInstaller{}
	r.SetHookInstallers(map[HookID]HookInstaller{HookResolve: fh})

	r.SetHookState(HookResolve, HookState{Dir: "/scripts", Installed: false})

	st := r.Status(UpdateStatus{})
	hs, ok := st.Hook(HookResolve)
	if !ok || hs.State == nil {
		t.Fatal("expected SetHookState to be reflected in Status()")
	}
	if hs.State.Installed {
		t.Errorf("got %+v, want Installed=false as seeded", hs.State)
	}
	if fh.calls != 0 {
		t.Errorf("expected SetHookState to never call the installer, got %d calls", fh.calls)
	}
}

// TestRefreshHookStateOverwritesSeedAndDoesNotCallInstaller pins the
// settings-reload invalidation contract for issue #154: when the operator
// edits integrations.resolve.scriptsDir (or any other field the hook
// installer reads) and the cmd/branchdam-agent reload path re-runs
// resolvehook.Detect against the new config, the resulting snapshot must
// overwrite the prior cached state in Runner.hookState. RefreshHookState
// is a direct cache writer like SetHookState -- it MUST NOT call the
// registered installer (caller already did the Detect), and it MUST NOT
// race a concurrent in-flight TriggerHookInstall (so the install's own
// post-completion cache write wins, not a stale post-reload snapshot
// overwriting a fresh install result).
func TestRefreshHookStateOverwritesSeedAndDoesNotCallInstaller(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fh := &fakeHookInstaller{}
	r.SetHookInstallers(map[HookID]HookInstaller{HookResolve: fh})

	r.SetHookState(HookResolve, HookState{At: time.Now(), Dir: "/old/scripts", Installed: true, UpToDate: true})
	r.RefreshHookState(HookResolve, HookState{Dir: "/new/scripts", Installed: false})

	st := r.Status(UpdateStatus{})
	hs, ok := st.Hook(HookResolve)
	if !ok || hs.State == nil {
		t.Fatal("expected RefreshHookState to be reflected in Status()")
	}
	if hs.State.Dir != "/new/scripts" {
		t.Errorf("got Dir=%q, want %q -- RefreshHookState must overwrite the prior seeded state", hs.State.Dir, "/new/scripts")
	}
	if hs.State.Installed {
		t.Errorf("got Installed=true, want false from the refresh snapshot")
	}
	if fh.calls != 0 {
		t.Errorf("expected RefreshHookState to never call the installer, got %d calls", fh.calls)
	}
}

// TestRefreshHookStateAfterInstallWins pins the race the AC explicitly
// calls out: a TriggerHookInstall that completes AFTER a reload-path
// RefreshHookState (because the install's I/O was slower than the reload)
// must overwrite the refresh snapshot with its own post-install result.
// Otherwise a user who clicks "Install" right after editing a setting
// would see "not installed" until the next startup.
//
// This is a real concurrency test, not a sequential one: the install
// runs in its own goroutine, blocks on fakeHookInstaller's `started`/
// `release` channels, and the refresh call is timed to land in the
// correct order relative to the install's lock-release. With r.mu
// serializing both writes, the write that grabs the lock LAST is the
// one that survives -- so the assertion is exactly that, for this
// ordering, the install's post-Install write wins over the earlier
// refresh write.
func TestRefreshHookStateAfterInstallWins(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fh := &fakeHookInstaller{state: HookState{Dir: "/installed", Installed: true, UpToDate: true}, started: started, release: release}
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetHookInstallers(map[HookID]HookInstaller{HookResolve: fh})

	// Kick off the install in a goroutine. It will close `started` (to
	// signal it has entered Install and is blocked on `release`) and
	// then wait. The test holds the install open here and decides when
	// to release it, so the interleaving with RefreshHookState is
	// deterministic.
	installDone := make(chan struct{})
	go func() {
		defer close(installDone)
		_, ran := r.TriggerHookInstall(context.Background(), HookResolve)
		if !ran {
			t.Errorf("expected the install to run")
		}
	}()

	// Wait until the install is past its hookInFlight bookkeeping and
	// blocked inside Install (i.e. has released r.mu after the inflight
	// flag was set). After this, RefreshHookState issued by the test
	// goroutine is guaranteed to acquire r.mu before the install
	// completes, so the refresh write lands FIRST and the install's
	// own post-Install write (which re-takes r.mu) lands LAST and
	// wins.
	<-started

	r.RefreshHookState(HookResolve, HookState{Dir: "/new/scripts", Installed: false})
	close(release)
	<-installDone

	st := r.Status(UpdateStatus{})
	hs, ok := st.Hook(HookResolve)
	if !ok || hs.State == nil {
		t.Fatal("expected install result to be reflected in Status()")
	}
	if hs.State.Dir != "/installed" {
		t.Errorf("got Dir=%q, want %q -- a TriggerHookInstall that completes after RefreshHookState must overwrite the refresh snapshot (real concurrency, not sequential)", hs.State.Dir, "/installed")
	}
	if !hs.State.Installed || !hs.State.UpToDate {
		t.Errorf("got %+v, want Installed=true UpToDate=true from the install result", hs.State)
	}
}

// TestRefreshHookStateAfterCompletedInstallWins is the reverse-ordering
// pin: an install that has FULLY COMPLETED, then a reload-path
// RefreshHookState fires, then the operator's view should reflect the
// fresh reload snapshot, not the install's earlier result. The other
// direction (a refresh lands between the install's hookInFlight set and
// its post-Install write) is covered by TestRefreshHookStateAfterInstallWins
// above; this one pins the simpler "install returned, refresh races
// nothing, refresh's write is the last one" path -- a regression guard
// against a future refactor that accidentally reorders RefreshHookState
// to read-then-write without holding r.mu.
func TestRefreshHookStateAfterCompletedInstallWins(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fh := &fakeHookInstaller{state: HookState{Dir: "/installed", Installed: true, UpToDate: true}}
	r.SetHookInstallers(map[HookID]HookInstaller{HookResolve: fh})

	// Install completes synchronously (no started/release wiring).
	if _, ran := r.TriggerHookInstall(context.Background(), HookResolve); !ran {
		t.Fatal("expected the install to run")
	}

	// Sanity: the install's result is the current cache.
	if got := r.Status(UpdateStatus{}).Hooks[0].State.Dir; got != "/installed" {
		t.Fatalf("post-install Dir = %q, want %q", got, "/installed")
	}

	// Now the reload path fires its RefreshHookState -- the operator
	// just edited scriptsDir. The cache must surface the new snapshot.
	r.RefreshHookState(HookResolve, HookState{Dir: "/new", Installed: false})

	st := r.Status(UpdateStatus{})
	hs, ok := st.Hook(HookResolve)
	if !ok || hs.State == nil {
		t.Fatal("expected RefreshHookState to be reflected in Status()")
	}
	if hs.State.Dir != "/new" {
		t.Errorf("got Dir=%q, want %q -- a RefreshHookState that lands after a completed install must overwrite the install's result", hs.State.Dir, "/new")
	}
	if hs.State.Installed {
		t.Errorf("got Installed=true, want false from the refresh snapshot")
	}
}

func TestStatusHooksOrderedByRegistry(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	st := r.Status(UpdateStatus{})
	registry := Hooks()
	if len(st.Hooks) != len(registry) {
		t.Fatalf("got %d HookStatus entries, want %d (one per registry entry)", len(st.Hooks), len(registry))
	}
	for i, id := range registry {
		if st.Hooks[i].ID != id {
			t.Errorf("Hooks[%d].ID = %q, want %q (registry order)", i, st.Hooks[i].ID, id)
		}
		if st.Hooks[i].Registered {
			t.Errorf("Hooks[%d]: expected Registered=false with no installers wired", i)
		}
	}
}

func TestRevealHookCallsRegisteredInstaller(t *testing.T) {
	fh := &fakeHookInstaller{}
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetHookInstallers(map[HookID]HookInstaller{HookResolve: fh})

	if err := r.RevealHook(HookResolve); err != nil {
		t.Fatalf("RevealHook: %v", err)
	}
	if fh.revealCalls != 1 {
		t.Errorf("expected exactly 1 Reveal call, got %d", fh.revealCalls)
	}
}

func TestRevealHookReturnsInstallersError(t *testing.T) {
	fh := &fakeHookInstaller{revealErr: errors.New("xdg-open: not found")}
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetHookInstallers(map[HookID]HookInstaller{HookResolve: fh})

	if err := r.RevealHook(HookResolve); err == nil {
		t.Error("expected RevealHook to surface the installer's own error")
	}
}

func TestRevealHookErrorsWhenNotRegistered(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	if err := r.RevealHook(HookResolve); err == nil {
		t.Error("expected RevealHook to error when no installer is wired for this ID")
	}
}

// TestRevealHookNeverTouchesInstallInFlightOrCache pins RevealHook's own
// doc comment: Reveal must not participate in TriggerHookInstall's
// hookInFlight dedup (a concurrent Reveal must never be skipped) and must
// never write to the SetHookState cache (Status() must be unaffected).
func TestRevealHookNeverTouchesInstallInFlightOrCache(t *testing.T) {
	fh := &fakeHookInstaller{state: HookState{Dir: "/scripts", Installed: true, UpToDate: true}}
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetHookInstallers(map[HookID]HookInstaller{HookResolve: fh})
	r.SetHookState(HookResolve, HookState{Dir: "/seeded", Installed: false})

	if err := r.RevealHook(HookResolve); err != nil {
		t.Fatalf("RevealHook: %v", err)
	}
	if _, ran := r.TriggerHookInstall(context.Background(), HookResolve); !ran {
		t.Error("a prior RevealHook call must not block a subsequent TriggerHookInstall via hookInFlight")
	}

	st, ok := r.Status(UpdateStatus{}).Hook(HookResolve)
	if !ok || st.State == nil || st.State.Dir != "/scripts" {
		t.Errorf("expected TriggerHookInstall's own state to have overwritten the seeded state, got %+v -- RevealHook must never write the cache itself", st.State)
	}
}

func TestStatusIntegrationsOrderedByRegistry(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	st := r.Status(UpdateStatus{})
	registry := Integrations()
	if len(st.Integrations) != len(registry) {
		t.Fatalf("got %d IntegrationStatus entries, want %d (one per registry entry)", len(st.Integrations), len(registry))
	}
	for i, d := range registry {
		if st.Integrations[i].ID != d.ID {
			t.Errorf("Integrations[%d].ID = %q, want %q (registry order)", i, st.Integrations[i].ID, d.ID)
		}
		if st.Integrations[i].Registered {
			t.Errorf("Integrations[%d]: expected Registered=false with no syncers wired", i)
		}
	}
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

func TestStatusScratchUsage(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	if got := r.Status(UpdateStatus{}).ScratchUsage; got.Configured {
		t.Errorf("got %+v, want Configured=false for an empty ScratchDir", got)
	}

	r2 := NewRunner(&fakeIngester{}, nil, "/nonexistent/local/scratch")
	got := waitForScratchUsage(t, r2, "/nonexistent/local/scratch")
	if !got.Configured {
		t.Errorf("got %+v, want Configured=true for a set (if unreachable) ScratchDir", got)
	}
	if !strings.Contains(got.Err, "/nonexistent/local/scratch") {
		t.Errorf("Err = %q, want it to mention the unreachable path (never a fabricated usage number)", got.Err)
	}
	if got.FreeBytes != 0 || got.TotalBytes != 0 {
		t.Errorf("got %+v, want zero bytes alongside a stat error", got)
	}

	dir := t.TempDir()
	r3 := NewRunner(&fakeIngester{}, nil, dir)
	got = waitForScratchUsage(t, r3, dir)
	if !got.Configured || got.Err != "" {
		t.Fatalf("got %+v, want Configured=true with no error for a real directory", got)
	}
	if got.TotalBytes == 0 {
		t.Error("TotalBytes = 0, want a real filesystem size")
	}
}

// TestStatusScratchUsageJSONFieldCasing guards the exact bug an earlier
// revision of this type had: explicit lowercase `json:"configured"`-style
// tags on ScratchUsage's own fields, which silently broke from
// QueueStatus's (this same file's sibling nested status type) established
// untagged/PascalCase convention -- encoding/json emitted "configured"
// while app.js's renderOverview kept reading "Configured", so the
// Overview panel's "Working copy" tile could never see real data in the
// shipped app. No Go-side test caught it (ScratchUsage's own Go fields
// were read correctly throughout this file), only a JSON round-trip
// checked against the actual wire keys would have -- which is what this
// test is.
func TestStatusScratchUsageJSONFieldCasing(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, t.TempDir())
	st := waitForScratchUsage(t, r, r.scratchDir)
	if !st.Configured || st.TotalBytes == 0 {
		t.Fatalf("scratch usage never settled: %+v", st)
	}

	raw, err := json.Marshal(Status{ScratchUsage: st})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	var usage map[string]json.RawMessage
	if err := json.Unmarshal(decoded["scratchUsage"], &usage); err != nil {
		t.Fatalf("json.Unmarshal scratchUsage: %v", err)
	}
	// PascalCase keys -- matching app.js's su.Configured/su.FreeBytes/
	// su.TotalBytes reads, NOT lowercase "configured"/"freeBytes"/
	// "totalBytes".
	for _, key := range []string{"Configured", "FreeBytes", "TotalBytes"} {
		if _, ok := usage[key]; !ok {
			t.Errorf("scratchUsage JSON is missing key %q (got keys: %v) -- app.js's renderOverview reads this exact casing", key, usageKeys(usage))
		}
	}
}

func usageKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// TestScratchUsageSnapshotDoesNotLeakThePreviousPath guards the
// scratchUsageDir mismatch check in scratchUsageSnapshot: a Reconfigure (or
// any other change of scratchDir) must never relabel the OLD path's
// free/total bytes as belonging to the new one, even transiently within
// scratchUsageTTL.
func TestScratchUsageSnapshotDoesNotLeakThePreviousPath(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	dirA := t.TempDir()
	settledA := waitForScratchUsage(t, r, dirA)
	if !settledA.Configured || settledA.TotalBytes == 0 {
		t.Fatalf("dirA never settled: %+v", settledA)
	}

	dirB := t.TempDir()
	immediate := r.scratchUsageSnapshot(dirB)
	if !immediate.Configured {
		t.Error("expected Configured=true immediately for dirB (a probe is in flight)")
	}
	if immediate.FreeBytes != 0 || immediate.TotalBytes != 0 || immediate.Err != "" {
		t.Errorf("got %+v for dirB's FIRST read, want zero/empty -- dirA's numbers must never leak across a path change", immediate)
	}

	settledB := waitForScratchUsage(t, r, dirB)
	if !settledB.Configured || settledB.TotalBytes == 0 {
		t.Fatalf("dirB never settled: %+v", settledB)
	}
}

// TestScratchUsageHangOnAbandonedDirDoesNotBlockNewDir guards the exact
// scenario scratchUsageInFlightDir's own doc comment describes: a stat
// hung on an OLD (e.g. unmounted network share) path must never block --
// or, worse, later clobber -- a NEW path's own reading once a Reconfigure
// has moved past the hung one. An earlier revision keyed the in-flight
// guard on a single shared bool rather than the directory itself, which
// let precisely this happen (review finding on this PR).
func TestScratchUsageHangOnAbandonedDirDoesNotBlockNewDir(t *testing.T) {
	orig := loadDiskUsageFunc()
	hangRelease := make(chan struct{})
	// hungCallStarted closes the instant the hung goroutine has entered
	// the stub below, so the refresh is known to be in flight (and
	// blocked) before the healthy dir is asked for.
	hungCallStarted := make(chan struct{})
	t.Cleanup(func() { close(hangRelease) }) // let the hung goroutine finish (and get discarded) before the test exits

	const hungDir = "/hung-dir-simulating-an-unmounted-network-share"
	t.Cleanup(setDiskUsageFunc(func(dir string) (uint64, uint64, error) {
		if dir == hungDir {
			close(hungCallStarted)
			<-hangRelease // blocks here until this test's cleanup releases it
			return 0, 0, errors.New("late arrival after abandonment -- must never be written")
		}
		return orig(dir)
	}))

	r := NewRunner(&fakeIngester{}, nil, "")

	// Kick a refresh for the "hung" dir -- it blocks inside the stub
	// until hangRelease closes.
	first := r.scratchUsageSnapshot(hungDir)
	if !first.Configured {
		t.Fatal("expected Configured=true immediately (a probe is in flight)")
	}
	<-hungCallStarted

	// A real, healthy dir must still settle promptly even while the hung
	// dir's own goroutine is still blocked -- this is the bug the fix
	// guards: a single shared in-flight flag used to make this
	// impossible until the hung dir's stat eventually returned (which,
	// per the whole reason this async design exists, may never happen).
	dir := t.TempDir()
	settled := waitForScratchUsage(t, r, dir)
	if !settled.Configured || settled.TotalBytes == 0 {
		t.Fatalf("healthy dir never settled while another dir was hung: %+v", settled)
	}
}

// TestScratchUsageClearingScratchDirDoesNotResurrectStalePath guards the
// empty-dir branch of scratchUsageSnapshot: clearing ingest.localEditRoot
// while a refresh for the OLD (now-abandoned) path is still in flight
// must not let that refresh's late-arriving result write the old path's
// free/total bytes back into the cache after the dir was cleared (Hermes
// review finding on this PR -- the dir-mismatch guard scratchUsageSnapshot
// already had for a Reconfigure to a NEW path didn't extend to the
// "Reconfigure to no path at all" case).
func TestScratchUsageClearingScratchDirDoesNotResurrectStalePath(t *testing.T) {
	orig := loadDiskUsageFunc()
	hangRelease := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(hangRelease) }) }
	hungCallStarted := make(chan struct{})
	t.Cleanup(release) // let the hung goroutine finish (and get discarded) even if the test fails before its own explicit release() below

	const hungDir = "/hung-dir-simulating-an-unmounted-network-share"
	t.Cleanup(setDiskUsageFunc(func(dir string) (uint64, uint64, error) {
		if dir == hungDir {
			close(hungCallStarted)
			<-hangRelease
			return 123, 456, nil // a fabricated reading that must never be written
		}
		return orig(dir)
	}))

	r := NewRunner(&fakeIngester{}, nil, "")

	first := r.scratchUsageSnapshot(hungDir)
	if !first.Configured {
		t.Fatal("expected Configured=true immediately (a probe is in flight)")
	}
	<-hungCallStarted

	// Clear the scratch dir (as a Reconfigure to an empty localEditRoot
	// would) BEFORE the hung goroutine has had a chance to return.
	cleared := r.scratchUsageSnapshot("")
	if cleared.Configured {
		t.Fatalf("got %+v, want Configured=false immediately after clearing", cleared)
	}

	// Release the hung goroutine and give it time to (attempt to) write
	// its now-stale result.
	release()
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		r.scratchUsageMu.Lock()
		inFlightCleared := r.scratchUsageInFlightDir == ""
		r.scratchUsageMu.Unlock()
		if inFlightCleared {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// Read the cache's raw fields directly, NOT via another
	// scratchUsageSnapshot("") call -- that method's own empty-dir branch
	// unconditionally re-clears the cache on every call regardless of
	// whether the bug this test guards is present, which would make this
	// assertion pass either way (confirmed: an earlier version of this
	// test using scratchUsageSnapshot("") here passed against the
	// unfixed code too, a false negative).
	r.scratchUsageMu.Lock()
	gotDir := r.scratchUsageDir
	got := r.scratchUsage
	r.scratchUsageMu.Unlock()
	if gotDir != "" || got.Configured || got.FreeBytes != 0 || got.TotalBytes != 0 {
		t.Errorf("cache = {dir:%q usage:%+v} after the abandoned hung dir's late write, want dir=\"\" and a zero ScratchUsage -- the stale /hung-dir reading (123/456) must never resurface", gotDir, got)
	}
}

func TestStatusWatchDirsIsACopy(t *testing.T) {
	dirs := []string{"/media/a"}
	r := NewRunner(&fakeIngester{}, dirs, "")
	st := r.Status(UpdateStatus{})
	st.WatchDirs[0] = "mutated"
	if got := r.WatchDirs(); got[0] != "/media/a" {
		t.Error("Status() must return a copy of WatchDirs, not the live slice")
	}
}

func TestStatusSurfacesBusySince(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fi := &blockingIngester{started: started, release: release}
	r := NewRunner(fi, nil, "")

	go r.TriggerIngest(context.Background(), "/media/a")
	<-started

	st := r.Status(UpdateStatus{})
	if !st.Busy {
		t.Fatal("expected Busy=true during ingest")
	}
	if st.BusySince.IsZero() {
		t.Error("expected BusySince to be set during ingest")
	}

	close(release)
}

func TestStatusSurfacesHandshakeOK(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 1, HandshakeOK: true}}
	r.SetQueueDeps(nil, fd, nil)

	r.TriggerDrain(context.Background())

	st := r.Status(UpdateStatus{})
	if !st.HandshakeOK {
		t.Error("expected HandshakeOK=true when last drain succeeded with handshake")
	}
}

func TestStatusSurfacesHandshakeNOTOK(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 0, HandshakeOK: false}}
	r.SetQueueDeps(nil, fd, nil)

	r.TriggerDrain(context.Background())

	st := r.Status(UpdateStatus{})
	if st.HandshakeOK {
		t.Error("expected HandshakeOK=false when last drain had failed handshake")
	}
}

func TestStatusHandshakeOKFalseWithNoDrains(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	st := r.Status(UpdateStatus{})
	if st.HandshakeOK {
		t.Error("expected HandshakeOK=false when no drains have run yet")
	}
}

func TestStatusSurfacesInFlightDrain(t *testing.T) {
	fd := &fakeDrainer{started: make(chan struct{}), release: make(chan struct{})}
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetQueueDeps(nil, fd, nil)

	done := make(chan struct{})
	go func() {
		r.TriggerDrain(context.Background())
		close(done)
	}()
	<-fd.started

	st := r.Status(UpdateStatus{})
	if !st.InFlightDrain {
		t.Error("expected InFlightDrain=true while a drain pass is running")
	}

	close(fd.release)
	<-done

	st = r.Status(UpdateStatus{})
	if st.InFlightDrain {
		t.Error("expected InFlightDrain=false once drain pass completes")
	}
}

// TestTriggerDrainInFlightDrainStaysFalseWhenNotConfigured is the
// regression test for the Hermes review on #123: the periodic drain
// timer (cmd/branchdam-agent/tray.go:214) runs unconditionally, so on
// an unconfigured queue (no drainer wired) a TriggerDrain tick must
// leave Status().InFlightDrain strictly false. The earlier
// implementation set the flag before the nil-drainer guard and
// reset it via defer, briefly flashing "drain in progress..." to a
// concurrent Status() call on every tick.
func TestTriggerDrainInFlightDrainStaysFalseWhenNotConfigured(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	// Deliberately do NOT call SetQueueDeps with a drainer: this
	// mirrors the "unconfigured offline queue" case.

	for i := 0; i < 5; i++ {
		_, ran := r.TriggerDrain(context.Background())
		if ran {
			t.Fatalf("tick %d: expected ran=false on a Runner with no drainer wired", i)
		}
		st := r.Status(UpdateStatus{})
		if st.InFlightDrain {
			t.Fatalf("tick %d: InFlightDrain must stay false on a no-drainer Runner, got true (status=%+v)", i, st)
		}
	}
}

// TestTriggerPruneInFlightPruneStaysFalseWhenNotConfigured is the
// prune-side mirror of TestTriggerDrainInFlightDrainStaysFalseWhenNotConfigured:
// a menu-click TriggerPrune on an unconfigured pruner must leave
// Status().InFlightPrune strictly false. TriggerPrune is invoked
// from the tray's "Prune now" menu item (run_supported.go) and would
// otherwise briefly flash "prune in progress..." on a Runner with no
// pruner wired.
func TestTriggerPruneInFlightPruneStaysFalseWhenNotConfigured(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	// Deliberately do NOT call SetQueueDeps with a pruner: this
	// mirrors the "unconfigured pruner" case (prune.enabled=false).

	for i := 0; i < 5; i++ {
		_, ran := r.TriggerPrune(context.Background())
		if ran {
			t.Fatalf("tick %d: expected ran=false on a Runner with no pruner wired", i)
		}
		st := r.Status(UpdateStatus{})
		if st.InFlightPrune {
			t.Fatalf("tick %d: InFlightPrune must stay false on a no-pruner Runner, got true (status=%+v)", i, st)
		}
	}
}

func TestStatusInFlightPruneFalseWhenIdle(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	st := r.Status(UpdateStatus{})
	if st.InFlightPrune {
		t.Error("expected InFlightPrune=false when nothing is running")
	}
}

// TestTriggerIngestProbeRunsUnderGate: the archive probe and the mode
// flags are read with the gate held, so a Reconfigure cannot swap the
// engine between the probe and the ingest (#416).
func TestTriggerIngestProbeRunsUnderGate(t *testing.T) {
	started := make(chan struct{})
	releaseProbe := make(chan struct{})
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetArchiveProber(func(context.Context, string) bool {
		close(started)
		<-releaseProbe
		return true
	})

	done := make(chan IngestSummary, 1)
	go func() {
		done <- r.TriggerIngest(context.Background(), "/media/card")
	}()
	<-started

	if releaseGate, ok := r.TryLockIdle(); ok {
		releaseGate()
		close(releaseProbe)
		<-done
		t.Fatal("reachability probe ran without holding Runner.gate")
	}
	close(releaseProbe)
	<-done
	if r.GateHeld() {
		t.Fatal("GateHeld() = true after the ingest finished")
	}
}

func TestTriggerIngestStartsClockAfterGate(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	releaseGate, ok := r.TryLockIdle()
	if !ok {
		t.Fatal("expected to acquire idle gate")
	}
	if !r.GateHeld() {
		t.Fatal("GateHeld() = false while idle reservation is held")
	}

	done := make(chan IngestSummary, 1)
	go func() {
		done <- r.TriggerIngest(context.Background(), "/media/card")
	}()
	time.Sleep(100 * time.Millisecond)
	releaseGate()

	summary := <-done
	if summary.Elapsed >= 50*time.Millisecond {
		t.Fatalf("ingest elapsed time %s includes gate-wait time", summary.Elapsed)
	}
}

func TestTriggerIngestSerializesConcurrentCalls(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fi := &blockingIngester{started: started, release: release}
	r := NewRunner(fi, nil, "")

	go r.TriggerIngest(context.Background(), "/media/a")
	<-started

	if _, _, busy := r.Busy(); !busy {
		t.Fatal("expected Busy() to report true while an ingest is in flight")
	}
	if _, ok := r.TryLockIdle(); ok {
		t.Fatal("expected TryLockIdle to fail while an ingest is in flight")
	}

	done := make(chan struct{})
	go func() {
		r.TriggerIngest(context.Background(), "/media/b")
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("second TriggerIngest returned before the first released -- calls are not serialized")
	case <-time.After(20 * time.Millisecond):
	}

	close(release)
	<-done

	if _, _, busy := r.Busy(); busy {
		t.Error("expected Busy() to report false once both ingests finished")
	}
	if release, ok := r.TryLockIdle(); !ok {
		t.Error("expected TryLockIdle to succeed once idle")
	} else {
		release()
	}
}

func TestReconfigureSwapsIngesterWatchDirsAndScratch(t *testing.T) {
	r := NewRunner(&fakeIngester{}, []string{"/old"}, "/old-scratch")

	newIngester := &fakeIngester{}
	r.Reconfigure(newIngester, []string{"/new-a", "/new-b"}, "/new-scratch")

	if got := r.WatchDirs(); len(got) != 2 || got[0] != "/new-a" || got[1] != "/new-b" {
		t.Errorf("WatchDirs() after Reconfigure = %v, want [/new-a /new-b]", got)
	}
	waitForScratchUsage(t, r, "/new-scratch")
	st := r.Status(UpdateStatus{})
	if !st.ScratchUsage.Configured || !strings.Contains(st.ScratchUsage.Err, "/new-scratch") {
		t.Errorf("ScratchUsage after Reconfigure = %+v, want Configured=true and Err mentioning /new-scratch", st.ScratchUsage)
	}

	r.TriggerIngest(context.Background(), "/new-a")
	if len(newIngester.calls) != 1 || newIngester.calls[0] != "/new-a" {
		t.Errorf("expected TriggerIngest to call the reconfigured ingester, got calls=%v", newIngester.calls)
	}
}

// TestReconfigureDefersDuringInFlightIngest: Reconfigure never waits for
// an in-flight ingest (a Settings save would hang behind a card copy and
// the window would report the agent as not running), but it never swaps
// the engine under that ingest either -- the newest call is applied the
// moment the gate frees up, and an older one it superseded never is.
func TestReconfigureDefersDuringInFlightIngest(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fi := &blockingIngester{started: started, release: release}
	r := NewRunner(fi, []string{"/old"}, "")

	ingestDone := make(chan struct{})
	go func() {
		r.TriggerIngest(context.Background(), "/old")
		close(ingestDone)
	}()
	<-started

	superseded := &closeCountingIngester{}
	newest := &closeCountingIngester{}
	for _, ing := range []*closeCountingIngester{superseded, newest} {
		done := make(chan bool)
		dirs := []string{"/superseded"}
		if ing == newest {
			dirs = []string{"/new"}
		}
		go func() { done <- r.Reconfigure(ing, dirs, "") }()
		select {
		case applied := <-done:
			if applied {
				t.Fatal("Reconfigure reported applied while an ingest held the gate")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Reconfigure blocked behind an in-flight ingest")
		}
	}
	if !r.ReconfigurePending() {
		t.Error("ReconfigurePending = false while the ingest still runs")
	}
	if got := r.WatchDirs(); len(got) != 1 || got[0] != "/old" {
		t.Errorf("WatchDirs() mid-ingest = %v, want [/old] (nothing swapped under the card)", got)
	}

	close(release)
	<-ingestDone
	deadline := time.Now().Add(2 * time.Second)
	for r.ReconfigurePending() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if r.ReconfigurePending() {
		t.Fatal("pending Reconfigure never applied after the ingest finished")
	}
	if got := r.WatchDirs(); len(got) != 1 || got[0] != "/new" {
		t.Errorf("WatchDirs() after the ingest = %v, want [/new]", got)
	}
	r.TriggerIngest(context.Background(), "/new")
	if newest.calls != 1 || superseded.calls != 0 {
		t.Errorf("ingest went to newest=%d superseded=%d, want 1 and 0", newest.calls, superseded.calls)
	}
	// The superseded engine was never installed: it is closed when the
	// newer call displaces it, not leaked; the installed one stays open.
	if superseded.closeCount() != 1 || newest.closeCount() != 0 {
		t.Errorf("closes: superseded=%d newest=%d, want 1 and 0", superseded.closeCount(), newest.closeCount())
	}
	r.StopDetector()
}

// TestReconfigureSupersededPendingKeepsSharedIngester: a pending call
// displaced by a newer one carrying the same engine, or one displaced
// while it is still the current engine, must not close it.
func TestReconfigureSupersededPendingKeepsSharedIngester(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	r := NewRunner(&blockingIngester{started: started, release: release}, nil, "")
	ingestDone := make(chan struct{})
	go func() {
		r.TriggerIngest(context.Background(), "/card")
		close(ingestDone)
	}()
	<-started

	shared := &closeCountingIngester{}
	r.Reconfigure(shared, []string{"/a"}, "")
	r.Reconfigure(shared, []string{"/b"}, "")
	if shared.closeCount() != 0 {
		t.Errorf("an engine re-sent by the newer pending call was closed %d times", shared.closeCount())
	}

	close(release)
	<-ingestDone
	deadline := time.Now().Add(2 * time.Second)
	for r.ReconfigurePending() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := r.WatchDirs(); len(got) != 1 || got[0] != "/b" {
		t.Errorf("WatchDirs() = %v, want [/b]", got)
	}
	if shared.closeCount() != 0 {
		t.Errorf("the installed engine was closed %d times", shared.closeCount())
	}
	r.StopDetector()
}

// detectorRunningIntervalFor returns the running detector's interval and
// its done channel (nil when no detector runs).
func detectorRunningIntervalFor(r *Runner) (time.Duration, chan struct{}) {
	r.detectorMu.Lock()
	defer r.detectorMu.Unlock()
	return r.detectorRunningInterval, r.detectorDone
}

// TestReconfigureAppliesPollIntervalChange: a reload that changes only
// ingest.pollIntervalSecs (SetDetectorInterval, then Reconfigure with the
// same roots) restarts the detector at the new interval -- it used to be
// reported as restart-only, though a simultaneous roots change applied it.
func TestReconfigureAppliesPollIntervalChange(t *testing.T) {
	fi := &fakeIngester{}
	dir := t.TempDir()
	r := NewRunner(fi, []string{dir}, "")
	r.SetDetectorInterval(10 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.ReconfigureDetector(ctx, []string{dir})
	defer r.StopDetector()

	got, firstDone := detectorRunningIntervalFor(r)
	if got != 10*time.Millisecond {
		t.Fatalf("running interval = %v, want 10ms", got)
	}

	// Same interval: the running detector is kept.
	r.SetDetectorInterval(10 * time.Millisecond)
	r.Reconfigure(fi, []string{dir}, "")
	if _, done := detectorRunningIntervalFor(r); done != firstDone {
		t.Error("Reconfigure with an unchanged interval and roots restarted the detector")
	}

	r.SetDetectorInterval(20 * time.Millisecond)
	if !r.Reconfigure(fi, []string{dir}, "") {
		t.Fatal("Reconfigure on an idle runner did not apply")
	}
	got, done := detectorRunningIntervalFor(r)
	if got != 20*time.Millisecond || done == firstDone || done == nil {
		t.Errorf("after an interval change: running interval = %v, restarted = %v; want 20ms and a new detector", got, done != firstDone)
	}
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("the detector polling at the old interval did not exit")
	}
}

// TestReconfigurePollIntervalWaitsForIngest: the interval change rides
// the deferred Reconfigure -- the detector is not restarted (which would
// cancel a detection-triggered ingest's context) until the gate frees.
func TestReconfigurePollIntervalWaitsForIngest(t *testing.T) {
	dir := t.TempDir()
	started := make(chan struct{})
	release := make(chan struct{})
	fi := &blockingIngester{started: started, release: release}
	r := NewRunner(fi, []string{dir}, "")
	r.SetDetectorInterval(10 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.ReconfigureDetector(ctx, []string{dir})
	defer r.StopDetector()
	_, firstDone := detectorRunningIntervalFor(r)

	ingestDone := make(chan struct{})
	go func() {
		r.TriggerIngest(context.Background(), "/card")
		close(ingestDone)
	}()
	<-started

	r.SetDetectorInterval(30 * time.Millisecond)
	if r.Reconfigure(fi, []string{dir}, "") {
		t.Fatal("Reconfigure reported applied while an ingest held the gate")
	}
	if got, done := detectorRunningIntervalFor(r); got != 10*time.Millisecond || done != firstDone {
		t.Errorf("detector restarted mid-ingest (interval %v)", got)
	}

	close(release)
	<-ingestDone
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got, _ := detectorRunningIntervalFor(r); got == 30*time.Millisecond {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	got, _ := detectorRunningIntervalFor(r)
	t.Fatalf("running interval after the ingest = %v, want 30ms", got)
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

// TestRequireDCIMChangeWaitsForDetectedIngest: a detection-triggered
// ingest runs on the detector's own context, so restarting the detector
// cancels it. A settings reload that toggles ingest.requireDCIM during
// that ingest must leave it running and restart the detector only once
// the gate frees -- the same deferred path a pollIntervalSecs change takes.
func TestRequireDCIMChangeWaitsForDetectedIngest(t *testing.T) {
	root := t.TempDir()
	card := filepath.Join(root, "CARD1")
	if err := os.MkdirAll(filepath.Join(card, "DCIM"), 0o755); err != nil {
		t.Fatal(err)
	}
	fi := &ctxBlockingIngester{
		started:  make(chan struct{}),
		release:  make(chan struct{}),
		canceled: make(chan error, 1),
	}
	r := NewRunner(fi, []string{root}, "")
	r.SetDetectorInterval(10 * time.Millisecond)
	r.SetMountPointFunc(mountPoint)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.ReconfigureDetector(ctx, []string{root})
	defer r.StopDetector()
	_, firstDone := detectorRunningIntervalFor(r)

	select {
	case <-fi.started:
	case <-time.After(2 * time.Second):
		t.Fatal("the detector never started an ingest of the inserted card")
	}

	// What settings.go's reload does: set the detector options, then
	// Reconfigure with the (unchanged) roots.
	r.SetDetectorRequireDCIM(true)
	select {
	case err := <-fi.canceled:
		t.Fatalf("toggling requireDCIM cancelled the detection-triggered ingest: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if r.Reconfigure(fi, []string{root}, "") {
		t.Fatal("Reconfigure reported applied while an ingest held the gate")
	}
	if _, done := detectorRunningIntervalFor(r); done != firstDone {
		t.Error("detector restarted while the detection-triggered ingest held the gate")
	}

	close(fi.release)
	select {
	case <-firstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the detector was not restarted once the ingest finished")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if dcim, done := detectorRunningRequireDCIMFor(r); dcim && done != nil && done != firstDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no detector requiring DCIM started after the deferred restart")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// detectorRunningRequireDCIMFor returns whether the running detector
// requires DCIM/, and its done channel (nil when no detector runs).
func detectorRunningRequireDCIMFor(r *Runner) (bool, chan struct{}) {
	r.detectorMu.Lock()
	defer r.detectorMu.Unlock()
	return r.detectorRunningRequireDCIM, r.detectorDone
}

// TestReconfigureAppliesRequireDCIMChange: with no ingest running, a
// reload that changes only ingest.requireDCIM restarts the detector as
// soon as its Reconfigure applies; one that leaves it alone keeps the
// running detector.
func TestReconfigureAppliesRequireDCIMChange(t *testing.T) {
	fi := &fakeIngester{}
	dir := t.TempDir()
	r := NewRunner(fi, []string{dir}, "")
	r.SetDetectorInterval(10 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.ReconfigureDetector(ctx, []string{dir})
	defer r.StopDetector()
	_, firstDone := detectorRunningRequireDCIMFor(r)

	r.SetDetectorRequireDCIM(false)
	r.Reconfigure(fi, []string{dir}, "")
	if _, done := detectorRunningRequireDCIMFor(r); done != firstDone {
		t.Error("Reconfigure with an unchanged requireDCIM and roots restarted the detector")
	}

	r.SetDetectorRequireDCIM(true)
	if _, done := detectorRunningRequireDCIMFor(r); done != firstDone {
		t.Error("SetDetectorRequireDCIM restarted the detector itself, outside Reconfigure")
	}
	if !r.Reconfigure(fi, []string{dir}, "") {
		t.Fatal("Reconfigure on an idle runner did not apply")
	}
	dcim, done := detectorRunningRequireDCIMFor(r)
	if !dcim || done == firstDone || done == nil {
		t.Errorf("after a requireDCIM change: running requireDCIM = %v, restarted = %v; want true and a new detector", dcim, done != firstDone)
	}
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("the detector built without requireDCIM did not exit")
	}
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

// TestReconfigureClosesReplacedIngester pins the exiftool pool leak: each
// reload built a new engine (and pool) and nothing closed the old one.
func TestReconfigureClosesReplacedIngester(t *testing.T) {
	first := &closeCountingIngester{}
	r := NewRunner(first, nil, "")
	second := &closeCountingIngester{}

	if !r.Reconfigure(second, nil, "") {
		t.Fatal("Reconfigure on an idle runner did not apply")
	}
	if first.closeCount() != 1 || second.closeCount() != 0 {
		t.Errorf("closes: replaced=%d current=%d, want 1 and 0", first.closeCount(), second.closeCount())
	}
	// Re-applying the same ingester must not close it.
	r.Reconfigure(second, nil, "")
	if second.closeCount() != 0 {
		t.Errorf("current ingester closed by a Reconfigure that kept it")
	}
	r.CloseIngester()
	if second.closeCount() != 1 {
		t.Errorf("CloseIngester closed the current ingester %d times, want 1", second.closeCount())
	}
}

func TestReconfigureDetectorStartsAndStops(t *testing.T) {
	withoutRemovableDetection(t) // on Windows, empty roots keeps watching drives
	fi := &fakeIngester{}
	r := NewRunner(fi, nil, "")
	r.SetDetectorInterval(10 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r.ReconfigureDetector(ctx, []string{t.TempDir()})

	r.detectorMu.Lock()
	cancelFn := r.detectorCancel
	doneCh := r.detectorDone
	r.detectorMu.Unlock()

	if cancelFn == nil || doneCh == nil {
		t.Fatal("expected detectorCancel and detectorDone to be non-nil when roots are configured")
	}

	// Reconfigure with empty roots stops the detector
	r.ReconfigureDetector(context.Background(), nil)

	select {
	case <-doneCh:
		// success: old goroutine exited
	case <-time.After(500 * time.Millisecond):
		t.Fatal("old detector goroutine did not exit after ReconfigureDetector(context.Background(), nil)")
	}

	r.detectorMu.Lock()
	cancelFn = r.detectorCancel
	doneCh = r.detectorDone
	r.detectorMu.Unlock()

	if cancelFn != nil || doneCh != nil {
		t.Error("expected detectorCancel and detectorDone to be nil after clearing roots")
	}
}

func TestReconfigureDetectorWaitsForPreviousGoroutine(t *testing.T) {
	fi := &fakeIngester{}
	r := NewRunner(fi, nil, "")
	r.SetDetectorInterval(10 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r.ReconfigureDetector(ctx, []string{t.TempDir()})

	r.detectorMu.Lock()
	firstDoneCh := r.detectorDone
	r.detectorMu.Unlock()

	// Reconfigure with new roots replaces the detector and waits for previous one
	r.ReconfigureDetector(ctx, []string{t.TempDir()})

	select {
	case <-firstDoneCh:
		// success
	case <-time.After(500 * time.Millisecond):
		t.Fatal("first detector goroutine did not exit when replaced")
	}

	r.StopDetector()
}

func TestReconfigureTriggersReconfigureDetectorOnRootsChange(t *testing.T) {
	fi := &fakeIngester{}
	r := NewRunner(fi, []string{"/old"}, "")
	r.SetDetectorInterval(10 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r.ReconfigureDetector(ctx, []string{"/old"})

	r.detectorMu.Lock()
	firstDoneCh := r.detectorDone
	r.detectorMu.Unlock()

	// Reconfigure with changed roots
	r.Reconfigure(fi, []string{"/new"}, "")

	select {
	case <-firstDoneCh:
		// success: old goroutine exited
	case <-time.After(500 * time.Millisecond):
		t.Fatal("old detector goroutine did not exit when Reconfigure changed watchDirs")
	}

	if got := r.WatchDirs(); len(got) != 1 || got[0] != "/new" {
		t.Errorf("WatchDirs() = %v, want [/new]", got)
	}

	r.StopDetector()
}

func TestReconfigureNoDeadlockWithInFlightIngest(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fi := &blockingIngester{started: started, release: release}
	r := NewRunner(fi, []string{"/old"}, "")
	r.SetDetectorInterval(10 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r.ReconfigureDetector(ctx, []string{"/old"})

	// Start an ingest that holds gate
	go r.TriggerIngest(context.Background(), "/old/card")
	<-started

	// Reconfigure with changed roots while ingest is in flight
	done := make(chan struct{})
	go func() {
		r.Reconfigure(fi, []string{"/new"}, "")
		close(done)
	}()

	// Release the in-flight ingest
	close(release)

	select {
	case <-done:
		// success: Reconfigure completed without deadlock
	case <-time.After(2 * time.Second):
		t.Fatal("Reconfigure deadlocked with in-flight ingest")
	}

	r.StopDetector()
}

func TestSetDetectorIntervalAndBaseContext(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetDetectorInterval(0)
	if r.detectorInterval != ingest.DefaultPollInterval {
		t.Errorf("detectorInterval = %v, want default %v", r.detectorInterval, ingest.DefaultPollInterval)
	}

	r.SetDetectorInterval(-5 * time.Second)
	if r.detectorInterval != ingest.DefaultPollInterval {
		t.Errorf("detectorInterval = %v, want default %v", r.detectorInterval, ingest.DefaultPollInterval)
	}

	r.SetDetectorInterval(500 * time.Millisecond)
	if r.detectorInterval != 500*time.Millisecond {
		t.Errorf("detectorInterval = %v, want 500ms", r.detectorInterval)
	}

	if r.BaseContext() != context.Background() {
		t.Errorf("BaseContext() when unset = %v, want context.Background()", r.BaseContext())
	}

	customCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.detectorBaseCtx = customCtx
	if r.BaseContext() != customCtx {
		t.Errorf("BaseContext() = %v, want customCtx", r.BaseContext())
	}
}

func TestReconfigureDetectorInvokesOnCardIngested(t *testing.T) {
	fi := &fakeIngester{}
	dir := t.TempDir()
	r := NewRunner(fi, nil, "")
	r.SetDetectorInterval(10 * time.Millisecond)

	var hit int32
	r.SetOnCardIngested(func() {
		atomic.AddInt32(&hit, 1)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r.SetMountPointFunc(mountPoint)
	r.ReconfigureDetector(ctx, []string{dir})

	// Create a subdirectory to trigger detector
	cardDir := filepath.Join(dir, "CARD1")
	if err := os.Mkdir(cardDir, 0o755); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 50; i++ {
		if atomic.LoadInt32(&hit) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if atomic.LoadInt32(&hit) == 0 {
		t.Error("expected onCardIngested callback to be invoked after card detection")
	}

	r.StopDetector()
}

func TestReconfigureSameRootsDoesNotRestartDetector(t *testing.T) {
	fi := &fakeIngester{}
	r := NewRunner(fi, []string{"/same"}, "")
	r.SetDetectorInterval(10 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r.ReconfigureDetector(ctx, []string{"/same"})

	r.detectorMu.Lock()
	firstDoneCh := r.detectorDone
	r.detectorMu.Unlock()

	// Reconfigure with identical roots
	r.Reconfigure(fi, []string{"/same"}, "/new-scratch")

	r.detectorMu.Lock()
	secondDoneCh := r.detectorDone
	r.detectorMu.Unlock()

	if firstDoneCh != secondDoneCh {
		t.Error("expected Reconfigure with same roots to preserve running detector goroutine")
	}

	r.StopDetector()
}

func TestReconfigureDetectorErrorHandler(t *testing.T) {
	fi := &fakeIngester{}
	r := NewRunner(fi, nil, "")

	var gotErr error
	r.SetDetectorErrorHandler(func(err error) {
		gotErr = err
	})

	testErr := errors.New("detector test error")
	r.mu.Lock()
	handler := r.detectorErrHandler
	r.mu.Unlock()

	if handler == nil {
		t.Fatal("expected detectorErrHandler to be set")
	}
	handler(testErr)
	if gotErr != testErr {
		t.Errorf("gotErr = %v, want %v", gotErr, testErr)
	}

	r.SetDetectorErrorHandler(nil)
	r.mu.Lock()
	handler = r.detectorErrHandler
	r.mu.Unlock()
	if handler != nil {
		t.Error("expected detectorErrHandler to be nil after clearing")
	}
}

// fakeSelfUpdater is a no-op SelfUpdater shared by tests across build
// tags (run_unsupported_test.go's Linux stub test and, eventually,
// run_supported_test.go's windows/darwin ones).
type fakeSelfUpdater struct{}

func (fakeSelfUpdater) Status() UpdateStatus                          { return UpdateStatus{} }
func (fakeSelfUpdater) ApplyLatest(_ context.Context) (string, error) { return "", nil }
func (fakeSelfUpdater) RollbackAvailable() (string, bool)             { return "", false }
func (fakeSelfUpdater) Rollback(_ context.Context) (string, error)    { return "", nil }

func TestWindowApplyRestartOutcome(t *testing.T) {
	status := UpdateStatus{Phase: UpdatePhaseRestarting, Applied: "1.14.1"}

	got, ok := windowApplyRestartOutcome(status, false, false)
	if !ok {
		t.Fatal("ok = false, want true for a completed window apply")
	}
	if !got.RestartRequested || got.AppliedVersion != status.Applied || got.RolledBack {
		t.Fatalf("outcome = %+v, want a forward-update restart for %q", got, status.Applied)
	}

	// A window-started rollback reports itself as one, so the restart is
	// logged "rolled back to" rather than "updated to".
	rb, ok := windowApplyRestartOutcome(UpdateStatus{Phase: UpdatePhaseRestarting, Applied: "1.14.0", RolledBack: true}, false, false)
	if !ok || !rb.RolledBack || rb.AppliedVersion != "1.14.0" {
		t.Fatalf("rollback outcome = %+v, %v; want RolledBack restart to 1.14.0", rb, ok)
	}

	for _, tc := range []struct {
		name         string
		trayApplying bool
		rollingBack  bool
	}{
		{name: "tray apply", trayApplying: true},
		{name: "rollback", rollingBack: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := windowApplyRestartOutcome(status, tc.trayApplying, tc.rollingBack); ok {
				t.Fatal("ok = true, want false while another tray operation owns restart")
			}
		})
	}
}

func TestUpdatePhaseOwnsBinary(t *testing.T) {
	for _, phase := range []string{UpdatePhaseDownloading, UpdatePhaseVerifying, UpdatePhaseRestarting, UpdatePhaseRollingBack} {
		if !updatePhaseOwnsBinary(phase) {
			t.Errorf("updatePhaseOwnsBinary(%q) = false, want true", phase)
		}
	}
	for _, phase := range []string{"", UpdatePhaseIdle, UpdatePhaseAvailable, UpdatePhaseChecking, UpdatePhaseFailed} {
		if updatePhaseOwnsBinary(phase) {
			t.Errorf("updatePhaseOwnsBinary(%q) = true, want false", phase)
		}
	}
}

func TestTrayQuitBlocked(t *testing.T) {
	if !trayQuitBlocked(UpdateStatus{Phase: UpdatePhaseDownloading}, false, false, false) {
		t.Fatal("window apply should block tray quit")
	}
	if !trayQuitBlocked(UpdateStatus{Phase: UpdatePhaseIdle}, true, false, false) {
		t.Fatal("tray apply should block tray quit")
	}
	if !trayQuitBlocked(UpdateStatus{Phase: UpdatePhaseIdle}, false, true, false) {
		t.Fatal("rollback should block tray quit")
	}
	if trayQuitBlocked(UpdateStatus{Phase: UpdatePhaseChecking}, false, false, false) {
		t.Fatal("read-only check should not block tray quit")
	}
	if !trayQuitBlocked(UpdateStatus{Phase: UpdatePhaseIdle}, false, false, true) {
		t.Fatal("a gate reservation should block tray quit before phase publication")
	}
}

func TestUpdateStatusNoteAppliedRestarting(t *testing.T) {
	status := UpdateStatus{
		Enabled: true,
		Phase:   UpdatePhaseRestarting,
		Applied: "1.14.1",
	}
	if got := status.Note(); got != "updated to 1.14.1 -- restarting" {
		t.Fatalf("Note() = %q, want applied-version restart message", got)
	}
}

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

func TestSetDetectorRequireDCIM(t *testing.T) {
	fi := &fakeIngester{}
	r := NewRunner(fi, nil, "")
	r.SetDetectorRequireDCIM(true)
	if !r.detectorRequireDCIM {
		t.Error("expected detectorRequireDCIM to be true")
	}
	r.SetDetectorRequireDCIM(false)
	if r.detectorRequireDCIM {
		t.Error("expected detectorRequireDCIM to be false")
	}
}

func TestReconfigureDetectorWithRequireDCIM(t *testing.T) {
	fi := &fakeIngester{}
	dir := t.TempDir()
	r := NewRunner(fi, nil, "")
	r.SetDetectorInterval(10 * time.Millisecond)
	r.SetDetectorRequireDCIM(true)

	var hit int32
	r.SetOnCardIngested(func() {
		atomic.AddInt32(&hit, 1)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r.SetMountPointFunc(mountPoint)
	r.ReconfigureDetector(ctx, []string{dir})

	// Create a subdirectory without DCIM -> should not trigger ingest
	usbDir := filepath.Join(dir, "USB_STICK")
	if err := os.Mkdir(usbDir, 0o755); err != nil {
		t.Fatal(err)
	}

	time.Sleep(50 * time.Millisecond)
	if atomic.LoadInt32(&hit) > 0 {
		t.Error("expected USB stick without DCIM not to trigger ingest when requireDCIM=true")
	}

	// Create DCIM directory -> should trigger ingest
	if err := os.Mkdir(filepath.Join(usbDir, "DCIM"), 0o755); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 50; i++ {
		if atomic.LoadInt32(&hit) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if atomic.LoadInt32(&hit) == 0 {
		t.Error("expected camera card with DCIM to trigger ingest when requireDCIM=true")
	}

	r.StopDetector()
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

func TestTriggerIngestWithGate(t *testing.T) {
	fi := &fakeIngester{
		result: ingest.CardResult{
			Files: []ingest.FileResult{
				{SourcePath: "IMG_0001.JPG"},
			},
		},
	}
	r := NewRunner(fi, nil, "")

	// 1. Nil gate -> proceeds unconditionally
	summary := r.TriggerDetectedIngest(context.Background(), "/media/card1")
	if !summary.OK() || summary.Submitted != 1 {
		t.Fatalf("expected submitted=1, got summary=%+v", summary)
	}

	// 2. Gate returning error (transient failure, e.g. render failed)
	gate := &fakeIngestGate{proceed: false, err: errors.New("zenity failed")}
	r.SetIngestGate(gate)

	summary = r.TriggerDetectedIngest(context.Background(), "/media/card2")
	if summary.Err == nil {
		t.Fatal("expected summary.Err to be non-nil on gate error")
	}
	if summary.Submitted != 0 {
		t.Fatalf("expected 0 submitted on error, got %+v", summary)
	}
	if r.IsSkipped("/media/card2") {
		t.Fatal("expected /media/card2 NOT to be in skipped set on error")
	}

	// Manual TriggerIngest bypasses gate and proceeds unconditionally
	manualSummary := r.TriggerIngest(context.Background(), "/media/card2")
	if !manualSummary.OK() || manualSummary.Submitted != 1 {
		t.Fatalf("expected manual TriggerIngest to proceed unconditionally, got %+v", manualSummary)
	}
	if len(gate.calls) != 1 {
		t.Fatalf("expected manual TriggerIngest NOT to call gate, calls=%v", gate.calls)
	}

	// Next detection call on same path triggers gate again because it was not added to skipped set
	gate.err = nil
	gate.proceed = false
	gate.calls = nil

	// 3. Gate returning false (explicit "Skip this time")
	summary = r.TriggerDetectedIngest(context.Background(), "/media/card2")
	if summary.Err != nil {
		t.Fatalf("unexpected summary.Err: %v", summary.Err)
	}
	if summary.Submitted != 0 {
		t.Fatalf("expected ingest skipped, got %+v", summary)
	}
	if len(gate.calls) != 1 || gate.calls[0] != "/media/card2" {
		t.Fatalf("expected gate called for /media/card2, got %v", gate.calls)
	}
	if !r.IsSkipped("/media/card2") {
		t.Fatal("expected /media/card2 in skipped set")
	}

	// 4. Second detection call on the same path suppresses dialog (session-scoped skip)
	summary = r.TriggerDetectedIngest(context.Background(), "/media/card2")
	if summary.Submitted != 0 {
		t.Fatalf("expected ingest skipped, got %+v", summary)
	}
	if len(gate.calls) != 1 {
		t.Fatalf("expected gate NOT called again for skipped path, got calls=%v", gate.calls)
	}

	// Manual TriggerIngest still proceeds even when path is in skipped set
	manualSummary = r.TriggerIngest(context.Background(), "/media/card2")
	if !manualSummary.OK() || manualSummary.Submitted != 1 {
		t.Fatalf("expected manual TriggerIngest to proceed even when path is in skipped set, got %+v", manualSummary)
	}

	// 5. ForgetSkipped clears skip set
	r.ForgetSkipped("/media/card2")
	if r.IsSkipped("/media/card2") {
		t.Fatal("expected /media/card2 removed from skipped set")
	}

	// 6. Next detection call triggers gate again
	gate.proceed = true
	summary = r.TriggerDetectedIngest(context.Background(), "/media/card2")
	if !summary.OK() || summary.Submitted != 1 {
		t.Fatalf("expected submitted=1 after un-skipping, got summary=%+v", summary)
	}
	if len(gate.calls) != 2 {
		t.Fatalf("expected gate called again after un-skipping, got calls=%v", gate.calls)
	}
}

// TestTriggerIngestQueuedCounts: a metered-deferred upload recorded in
// queue.db (UploadQueueID) counts as Queued, apart from Submitted; a file
// whose event POST merely wasn't accepted (Queued, no UploadQueueID) stays
// Submitted; a held-back upload on the card is Deferred.
func TestTriggerIngestQueuedCounts(t *testing.T) {
	fi := &fakeIngester{result: ingest.CardResult{Files: []ingest.FileResult{
		{SourcePath: "/c/1.JPG"},
		{SourcePath: "/c/2.JPG", Queued: true, UploadQueueID: "up-1"},
		{SourcePath: "/c/3.JPG", Queued: true},
		{SourcePath: "/c/4.JPG", Skipped: true, Deferred: true},
	}}}
	r := NewRunner(fi, nil, "")
	sum := r.TriggerIngest(context.Background(), "/Volumes/CARD")
	if sum.Submitted != 2 || sum.Queued != 1 || sum.Deferred != 1 {
		t.Errorf("Submitted/Queued/Deferred = %d/%d/%d, want 2/1/1", sum.Submitted, sum.Queued, sum.Deferred)
	}
}

// TestTriggerIngestNotificationQueued: the success notice names queued
// uploads, and a card made up only of them still gets one.
func TestTriggerIngestNotificationQueued(t *testing.T) {
	fi := &fakeIngester{}
	r := NewRunner(fi, nil, "")
	var msgs []string
	r.SetNotifier(func(_, m string) { msgs = append(msgs, m) })

	fi.result = ingest.CardResult{Files: []ingest.FileResult{
		{SourcePath: "/c/1.JPG"},
		{SourcePath: "/c/2.JPG", Queued: true, UploadQueueID: "up-1"},
	}}
	r.TriggerIngest(context.Background(), "/Volumes/CARD")
	want := "1 photo imported from CARD, 1 queued for upload on an unmetered connection"
	if len(msgs) != 1 || msgs[0] != want {
		t.Errorf("notifications = %q, want [%q]", msgs, want)
	}

	msgs = nil
	fi.result = ingest.CardResult{Files: []ingest.FileResult{
		{SourcePath: "/c/2.JPG", Queued: true, UploadQueueID: "up-1"},
		{SourcePath: "/c/3.JPG", Queued: true, UploadQueueID: "up-2"},
	}}
	r.TriggerIngest(context.Background(), "/Volumes/CARD")
	want = "2 queued for upload on an unmetered connection from CARD"
	if len(msgs) != 1 || msgs[0] != want {
		t.Errorf("notifications = %q, want [%q]", msgs, want)
	}
}

func TestTriggerIngestNotification(t *testing.T) {
	fi := &fakeIngester{}
	r := NewRunner(fi, nil, "")

	var notifications []struct{ title, message string }
	r.SetNotifier(func(title, message string) {
		notifications = append(notifications, struct{ title, message string }{title, message})
	})

	// Plural: 8 photos
	fi.result = ingest.CardResult{
		Files: make([]ingest.FileResult, 8),
	}
	r.TriggerIngest(context.Background(), "/Volumes/CANON R5")
	if len(notifications) != 1 {
		t.Fatalf("expected 1 notification, got %d", len(notifications))
	}
	if notifications[0].message != "8 photos imported from CANON R5" {
		t.Errorf("got msg %q, want %q", notifications[0].message, "8 photos imported from CANON R5")
	}

	// Singular: 1 photo
	notifications = nil
	fi.result = ingest.CardResult{
		Files: make([]ingest.FileResult, 1),
	}
	r.TriggerIngest(context.Background(), "/Volumes/CANON R5")
	if len(notifications) != 1 {
		t.Fatalf("expected 1 notification, got %d", len(notifications))
	}
	if notifications[0].message != "1 photo imported from CANON R5" {
		t.Errorf("got msg %q, want %q", notifications[0].message, "1 photo imported from CANON R5")
	}

	// Error: no notification
	notifications = nil
	fi.err = errors.New("read failed")
	r.TriggerIngest(context.Background(), "/Volumes/CANON R5")
	if len(notifications) != 0 {
		t.Errorf("expected no notification on error, got %v", notifications)
	}
}

func TestDetectorWatchForgetsSkippedOnRemoval(t *testing.T) {
	fi := &fakeIngester{
		result: ingest.CardResult{
			Files: []ingest.FileResult{{SourcePath: "IMG_0001.JPG"}},
		},
	}
	dir := t.TempDir()
	r := NewRunner(fi, nil, "")
	r.SetDetectorInterval(10 * time.Millisecond)
	r.SetMountPointFunc(mountPoint)

	gate := &fakeIngestGate{proceed: false}
	r.SetIngestGate(gate)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r.ReconfigureDetector(ctx, []string{dir})

	cardDir := filepath.Join(dir, "CARD1")
	if err := os.Mkdir(cardDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Wait for card to be detected and skipped
	for i := 0; i < 50; i++ {
		if r.IsSkipped(cardDir) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !r.IsSkipped(cardDir) {
		t.Fatal("expected cardDir in skipped set")
	}

	// Remove volume directory
	if err := os.Remove(cardDir); err != nil {
		t.Fatal(err)
	}

	// Wait for detector to observe removal and call ForgetSkipped
	for i := 0; i < 50; i++ {
		if !r.IsSkipped(cardDir) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if r.IsSkipped(cardDir) {
		t.Fatal("expected cardDir removed from skipped set after unmount")
	}

	r.StopDetector()
}

func TestRunnerPauseDefaultsToFalse(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	if r.Paused() {
		t.Error("expected Paused() to default to false")
	}
	st := r.Status(UpdateStatus{})
	if st.Paused {
		t.Error("expected Status().Paused to default to false")
	}
}

func TestRunnerSetPausedAndCallback(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	var gotState bool
	var called int
	r.SetOnPauseChange(func(paused bool) {
		gotState = paused
		called++
	})

	r.SetPaused(true)
	if !r.Paused() {
		t.Error("expected Paused() to be true after SetPaused(true)")
	}
	if called != 1 || !gotState {
		t.Errorf("callback called=%d, gotState=%v, want 1, true", called, gotState)
	}

	r.SetPaused(false)
	if r.Paused() {
		t.Error("expected Paused() to be false after SetPaused(false)")
	}
	if called != 2 || gotState {
		t.Errorf("callback called=%d, gotState=%v, want 2, false", called, gotState)
	}
}

func TestTriggerIngestSkipsWhenPaused(t *testing.T) {
	fi := &fakeIngester{result: ingest.CardResult{Files: []ingest.FileResult{{SourcePath: "a.jpg"}}}}
	r := NewRunner(fi, nil, "")
	r.SetPaused(true)

	summary := r.TriggerIngest(context.Background(), "/media/card")
	if summary.CardPath != "/media/card" {
		t.Errorf("summary.CardPath = %q, want /media/card", summary.CardPath)
	}
	if len(fi.calls) != 0 {
		t.Errorf("expected 0 IngestCard calls when paused, got %d", len(fi.calls))
	}
	if summary.Submitted != 0 || summary.Failed != 0 {
		t.Errorf("got %+v, expected 0 submitted/failed", summary)
	}

	st := r.Status(UpdateStatus{})
	if st.LastIngest != nil {
		t.Errorf("expected LastIngest to be nil after skipped TriggerIngest, got %+v", st.LastIngest)
	}
}

func TestTriggerIngestPausedSanitizesCardPathInLog(t *testing.T) {
	logs := captureLogs(t)
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetPaused(true)

	r.TriggerIngest(context.Background(), "/media/card\nforged entry")

	got := logs.String()
	if strings.Count(got, "\n") != 1 {
		t.Errorf("paused-ingest log has %d physical lines, want 1: %q", strings.Count(got, "\n"), got)
	}
	if !strings.Contains(got, `path="/media/card\\nforged entry"`) {
		t.Errorf("paused-ingest log did not visibly escape path newline: %q", got)
	}
}

func TestTriggerIngestIncompleteConfigSanitizesCardPathInLog(t *testing.T) {
	logs := captureLogs(t)
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetConfigIncomplete(true, []string{"ingest.localEditRoot"})

	r.TriggerIngest(context.Background(), "/media/card\r\nforged entry")

	got := logs.String()
	if strings.Count(got, "\n") != 1 {
		t.Errorf("incomplete-config log has %d physical lines, want 1: %q", strings.Count(got, "\n"), got)
	}
	if !strings.Contains(got, `path="/media/card\\r\\nforged entry"`) {
		t.Errorf("incomplete-config log did not visibly escape path line breaks: %q", got)
	}
}

func TestTriggerDrainSkipsWhenPaused(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 2}}
	r.SetQueueDeps(nil, fd, nil)

	r.SetPaused(true)
	summary, ran := r.TriggerDrain(context.Background())
	if ran {
		t.Error("expected TriggerDrain to return ran=false when paused")
	}
	if summary != (DrainSummary{}) {
		t.Errorf("expected empty DrainSummary when paused, got %+v", summary)
	}
	if fd.calls != 0 {
		t.Errorf("expected 0 Drain calls when paused, got %d", fd.calls)
	}

	// When resumed, TriggerDrain works normally
	r.SetPaused(false)
	summary, ran = r.TriggerDrain(context.Background())
	if !ran || summary.NodeCreatedSent != 2 {
		t.Errorf("expected TriggerDrain to run after resume, got ran=%v, summary=%+v", ran, summary)
	}
	if fd.calls != 1 {
		t.Errorf("expected 1 Drain call, got %d", fd.calls)
	}
}

func TestTriggerDrainPauseOnMetered(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 2}}
	r.SetQueueDeps(nil, fd, nil)

	// Case 1: PauseUploadOnMetered=true and isMetered=true -> drain skipped
	r.SetPauseUploadOnMetered(true)
	r.SetIsMeteredFunc(func() (bool, error) { return true, nil })

	summary, ran := r.TriggerDrain(context.Background())
	if ran {
		t.Error("expected TriggerDrain to return ran=false on metered network when PauseUploadOnMetered is true")
	}
	if summary.NodeCreatedSent != 0 {
		t.Errorf("expected zero summary, got %+v", summary)
	}
	if fd.calls != 0 {
		t.Errorf("expected 0 Drain calls, got %d", fd.calls)
	}

	// Case 2: PauseUploadOnMetered=true and isMetered=false (unmetered) -> drain proceeds
	r.SetIsMeteredFunc(func() (bool, error) { return false, nil })
	summary, ran = r.TriggerDrain(context.Background())
	if !ran {
		t.Error("expected TriggerDrain to return ran=true on unmetered network")
	}
	if summary.NodeCreatedSent != 2 {
		t.Errorf("expected NodeCreatedSent=2, got %+v", summary)
	}
	if fd.calls != 1 {
		t.Errorf("expected 1 Drain call, got %d", fd.calls)
	}
}

func TestTriggerPruneSkipsWhenPaused(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fp := &fakePruner{summary: PruneSummary{Pruned: 3}}
	r.SetQueueDeps(nil, nil, fp)

	r.SetPaused(true)
	summary, ran := r.TriggerPrune(context.Background())
	if ran {
		t.Error("expected TriggerPrune to return ran=false when paused")
	}
	if summary != (PruneSummary{}) {
		t.Errorf("expected empty PruneSummary when paused, got %+v", summary)
	}
	if fp.calls != 0 {
		t.Errorf("expected 0 Prune calls when paused, got %d", fp.calls)
	}

	// When resumed, TriggerPrune works normally
	r.SetPaused(false)
	summary, ran = r.TriggerPrune(context.Background())
	if !ran || summary.Pruned != 3 {
		t.Errorf("expected TriggerPrune to run after resume, got ran=%v, summary=%+v", ran, summary)
	}
	if fp.calls != 1 {
		t.Errorf("expected 1 Prune call, got %d", fp.calls)
	}
}

func TestReconfigureDetectorDropsEventsWhenPaused(t *testing.T) {
	fi := &fakeIngester{}
	dir := t.TempDir()
	r := NewRunner(fi, nil, "")
	r.SetDetectorInterval(10 * time.Millisecond)
	r.SetMountPointFunc(mountPoint)
	r.SetPaused(true)

	var hit int32
	r.SetOnCardIngested(func() {
		atomic.AddInt32(&hit, 1)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r.ReconfigureDetector(ctx, []string{dir})

	cardDir1 := filepath.Join(dir, "CARD1")
	if err := os.Mkdir(cardDir1, 0o755); err != nil {
		t.Fatal(err)
	}

	time.Sleep(50 * time.Millisecond)
	if atomic.LoadInt32(&hit) > 0 || len(fi.calls) > 0 {
		t.Errorf("expected no ingest while paused, got hit=%d, calls=%d", hit, len(fi.calls))
	}

	// Resume ingest
	r.SetPaused(false)

	cardDir2 := filepath.Join(dir, "CARD2")
	if err := os.Mkdir(cardDir2, 0o755); err != nil {
		t.Fatal(err)
	}

	// Resuming offers CARD1 (inserted while paused, still present) and the
	// detector picks up CARD2 -- two ingests. Wait on the atomic counter
	// alone: each onCardIngested call follows its ingest, so once both
	// have fired fi.calls is safe to read.
	for i := 0; i < 200; i++ {
		if atomic.LoadInt32(&hit) >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	r.StopDetector()
	if got := atomic.LoadInt32(&hit); got != 2 {
		t.Fatalf("expected 2 ingests after unpausing (CARD1 held from the pause, CARD2 new), got hit=%d", got)
	}
	got := map[string]bool{}
	for _, c := range fi.calls {
		got[c] = true
	}
	if !got[cardDir1] || !got[cardDir2] || len(fi.calls) != 2 {
		t.Errorf("ingested %v, want exactly %s and %s", fi.calls, cardDir1, cardDir2)
	}
}

func TestTriggerDrainPauseOnMeteredCase3(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 2}}
	r.SetQueueDeps(nil, fd, nil)

	// Case 3: PauseUploadOnMetered=false and isMetered=true -> no behavior change, drain proceeds
	r.SetPauseUploadOnMetered(false)
	r.SetIsMeteredFunc(func() (bool, error) { return true, nil })
	_, ran := r.TriggerDrain(context.Background())
	if !ran {
		t.Error("expected TriggerDrain to return ran=true when PauseUploadOnMetered is false")
	}
	if fd.calls != 1 {
		t.Errorf("expected 1 Drain call, got %d", fd.calls)
	}
}

func TestRunnerIngestProgressRecordedAndCleared(t *testing.T) {
	fi := &fakeIngester{result: ingest.CardResult{Files: []ingest.FileResult{{SourcePath: "a.jpg"}}}}
	r := NewRunner(fi, nil, "")

	st := r.Status(UpdateStatus{})
	if st.IngestProgress != nil {
		t.Errorf("expected IngestProgress=nil when idle, got %+v", st.IngestProgress)
	}
	if st.RunProgress != nil {
		t.Errorf("expected RunProgress=nil when idle, got %+v", st.RunProgress)
	}

	// Set progress and check busy status
	r.setBusy(true, "/media/CANON R5")
	ev := ingest.ProgressEvent{
		Path:       "/local/DSC_0042.ARW",
		Phase:      ingest.ProgressPhaseCopying,
		BytesDone:  2469606195,
		TotalBytes: 8697308774,
	}
	rp := RunProgress{
		RunProgress: ingest.RunProgress{
			FilesDone:   2,
			FilesTotal:  5,
			BytesDone:   2469606195,
			BytesTotal:  8697308774,
			BytesWorked: 2469606195,
			StartedAt:   time.Now().Add(-5 * time.Second),
		},
		CardIndex: 1,
		CardCount: 1,
	}
	r.SetProgress(&ev)
	r.SetRunProgress(&rp)

	st = r.Status(UpdateStatus{})
	if st.IngestProgress == nil {
		t.Fatal("expected IngestProgress non-nil while busy with progress set")
	}
	if st.IngestProgress.Path != "/local/DSC_0042.ARW" || st.IngestProgress.BytesDone != 2469606195 {
		t.Errorf("unexpected IngestProgress: %+v", st.IngestProgress)
	}
	if st.RunProgress == nil || st.RunProgress.FilesDone != 2 || st.RunProgress.FilesTotal != 5 {
		t.Errorf("unexpected RunProgress: %+v", st.RunProgress)
	}

	// Clearing busy clears both progress snapshots
	r.setBusy(false, "")
	st = r.Status(UpdateStatus{})
	if st.IngestProgress != nil {
		t.Errorf("expected IngestProgress cleared after setBusy(false), got %+v", st.IngestProgress)
	}
	if st.RunProgress != nil {
		t.Errorf("expected RunProgress cleared after setBusy(false), got %+v", st.RunProgress)
	}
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

func TestRunnerRealEngineRunProgressRecordedAndCleared(t *testing.T) {
	dir := t.TempDir()
	card := filepath.Join(dir, "CARD")
	archiveRoot := filepath.Join(dir, "archive")
	localRoot := filepath.Join(dir, "local")
	if err := os.MkdirAll(filepath.Join(card, "DCIM"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(card, "DCIM", "IMG_0001.JPG"), []byte("payload-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	nc := &blockingNodeCreator{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	eng := ingest.NewEngine(nc, "agent-1", config.IngestConfig{
		ArchiveRoot:   archiveRoot,
		LocalEditRoot: localRoot,
		PathTemplate:  "{{.OriginalName}}",
	}, []config.PathMapping{{WorkstationPath: archiveRoot, ContainerPath: "/archive"}})
	eng.Exiftool = nil

	r := NewRunner(eng, nil, "")

	done := make(chan IngestSummary, 1)
	go func() {
		done <- r.TriggerIngest(context.Background(), card)
	}()

	<-nc.entered
	st := r.Status(UpdateStatus{})
	if st.RunProgress == nil {
		close(nc.release)
		<-done
		t.Fatal("expected Status().RunProgress non-nil during real engine ingest")
	}
	if st.RunProgress.FilesTotal != 1 || st.RunProgress.BytesTotal != int64(len("payload-bytes")) || st.RunProgress.CardIndex != 1 || st.RunProgress.CardCount != 1 {
		t.Errorf("unexpected in-flight RunProgress: %+v", st.RunProgress)
	}

	close(nc.release)
	sum := <-done
	if sum.Err != nil {
		t.Fatalf("TriggerIngest: %v", sum.Err)
	}

	st = r.Status(UpdateStatus{})
	if st.RunProgress != nil {
		t.Errorf("expected Status().RunProgress nil after run, got %+v", st.RunProgress)
	}
}

func TestFormatTooltipIdle(t *testing.T) {
	st := Status{Busy: false}
	if got := FormatTooltip(st); got != "branchDAM agent" {
		t.Errorf("FormatTooltip(idle) = %q, want %q", got, "branchDAM agent")
	}
}

func TestFormatTooltipBusyWithoutProgress(t *testing.T) {
	st := Status{Busy: true, BusyCard: "/Volumes/CANON R5"}
	if got := FormatTooltip(st); got != "Ingesting CANON R5..." {
		t.Errorf("FormatTooltip(busy, no progress) = %q, want %q", got, "Ingesting CANON R5...")
	}
}

func TestFormatTooltipBusyWithProgress(t *testing.T) {
	startedAt := time.Now().Add(-10 * time.Second)
	ev := ingest.ProgressEvent{
		Path:       "/local/DSC_0042.ARW",
		Phase:      ingest.ProgressPhaseCopying,
		BytesDone:  50 * 1024 * 1024,
		TotalBytes: 100 * 1024 * 1024,
	}
	rp := RunProgress{
		RunProgress: ingest.RunProgress{
			FilesDone:   3,
			FilesTotal:  10,
			BytesDone:   500 * 1024 * 1024,  // 500 MB (several files in)
			BytesTotal:  1000 * 1024 * 1024, // 1000 MB
			BytesWorked: 500 * 1024 * 1024,  // 500 MB in 10s -> ~50 MB/s, ETA ~10s
			StartedAt:   startedAt,
		},
	}
	st := Status{
		Busy:           true,
		BusyCard:       "/Volumes/CANON R5",
		BusySince:      startedAt,
		IngestProgress: &ev,
		RunProgress:    &rp,
	}

	got := FormatTooltip(st)
	// Overall stats must come before the filename so OS truncation preserves them.
	if !strings.HasPrefix(got, "Ingesting CANON R5: 3/10 files — 500.0 MB / 1000.0 MB (50%") {
		t.Errorf("FormatTooltip got %q, want prefix with overall files/bytes/pct", got)
	}
	if !strings.Contains(got, "MB/s") || !strings.Contains(got, "~") {
		t.Errorf("FormatTooltip got %q, want speed and ETA from RunProgress", got)
	}
	fileIdx := strings.Index(got, "DSC_0042.ARW")
	pctIdx := strings.Index(got, "50%")
	if fileIdx < 0 || pctIdx < 0 || fileIdx < pctIdx {
		t.Errorf("FormatTooltip got %q: expected overall progress before filename", got)
	}

	// BytesWorked == 0 -> no speed or ETA.
	rpZeroWork := rp
	rpZeroWork.BytesWorked = 0
	stZero := st
	stZero.RunProgress = &rpZeroWork
	gotZero := FormatTooltip(stZero)
	if strings.Contains(gotZero, "/s") || strings.Contains(gotZero, "~") {
		t.Errorf("FormatTooltip with BytesWorked=0 got %q, want no speed or ETA", gotZero)
	}

	// No RunProgress -> no speed or ETA.
	stNoRun := st
	stNoRun.RunProgress = nil
	gotNoRun := FormatTooltip(stNoRun)
	if strings.Contains(gotNoRun, "/s") || strings.Contains(gotNoRun, "~") {
		t.Errorf("FormatTooltip with RunProgress=nil got %q, want no speed or ETA", gotNoRun)
	}

	// BytesDone == BytesTotal and BytesTotal == 0 -> no negative ETA, exact rendering, and 100% when all zero-byte files are done.
	rpDone := RunProgress{RunProgress: ingest.RunProgress{FilesDone: 1, FilesTotal: 1, BytesDone: 100, BytesTotal: 100, BytesWorked: 0, StartedAt: startedAt}}
	if gotDone, wantDone := FormatTooltip(Status{Busy: true, BusyCard: "/Volumes/CANON R5", RunProgress: &rpDone}), "Ingesting CANON R5: 1/1 files \u2014 100 B / 100 B (100%)"; gotDone != wantDone {
		t.Errorf("FormatTooltip when done = %q, want %q", gotDone, wantDone)
	}
	rpDoneWorked := RunProgress{RunProgress: ingest.RunProgress{FilesDone: 1, FilesTotal: 1, BytesDone: 100, BytesTotal: 100, BytesWorked: 100, StartedAt: startedAt}}
	gotDoneWorked := FormatTooltip(Status{Busy: true, BusyCard: "/Volumes/CANON R5", RunProgress: &rpDoneWorked})
	if !strings.HasPrefix(gotDoneWorked, "Ingesting CANON R5: 1/1 files \u2014 100 B / 100 B (100%, ") || !strings.HasSuffix(gotDoneWorked, " B/s)") || strings.Contains(gotDoneWorked, "~") {
		t.Errorf("FormatTooltip when done with speed = %q, want 100%% with speed and no ETA", gotDoneWorked)
	}
	rpZeroBytesDone := RunProgress{RunProgress: ingest.RunProgress{FilesDone: 10, FilesTotal: 10, BytesDone: 0, BytesTotal: 0, BytesWorked: 0, StartedAt: startedAt}}
	if gotZeroBytesDone, wantZeroBytesDone := FormatTooltip(Status{Busy: true, BusyCard: "/Volumes/CANON R5", RunProgress: &rpZeroBytesDone}), "Ingesting CANON R5: 10/10 files \u2014 0 B / 0 B (100%)"; gotZeroBytesDone != wantZeroBytesDone {
		t.Errorf("FormatTooltip when zero-byte card done = %q, want %q", gotZeroBytesDone, wantZeroBytesDone)
	}
	rpEmpty := RunProgress{RunProgress: ingest.RunProgress{FilesDone: 0, FilesTotal: 0, BytesDone: 0, BytesTotal: 0, BytesWorked: 0, StartedAt: startedAt}}
	if gotEmpty, wantEmpty := FormatTooltip(Status{Busy: true, BusyCard: "/Volumes/CANON R5", RunProgress: &rpEmpty}), "Ingesting CANON R5: 0/0 files \u2014 0 B / 0 B (0%)"; gotEmpty != wantEmpty {
		t.Errorf("FormatTooltip when empty = %q, want %q", gotEmpty, wantEmpty)
	}
}

func TestFormatTooltipBusyWithProgressAndOfflineQueue(t *testing.T) {
	busySince := time.Now().Add(-5 * time.Second)
	ev := ingest.ProgressEvent{
		Path:       "/local/DSC_0042.ARW",
		Phase:      ingest.ProgressPhaseCopying,
		BytesDone:  2469606195,
		TotalBytes: 8697308774,
	}
	st := Status{
		Busy:           true,
		BusyCard:       "/Volumes/CANON R5",
		BusySince:      busySince,
		IngestProgress: &ev,
		QueueStatus: QueueStatus{
			Configured: true,
			Counts:     QueueCounts{AwaitingUpload: 1},
		},
	}

	if got := FormatTooltip(st); !strings.Contains(got, "(1 file queued offline)") {
		t.Errorf("FormatTooltip = %q, want queued-offline suffix", got)
	}
}

func TestFormatBytes(t *testing.T) {
	cases := []struct {
		bytes int64
		want  string
	}{
		{0, "0 B"},
		{500, "500 B"},
		{1024, "1.0 KB"},
		{1536, "1.5 KB"},
		{1024 * 1024, "1.0 MB"},
		{450 * 1024 * 1024, "450.0 MB"},
		{2469606195, "2.3 GB"},
		{8697308774, "8.1 GB"},
	}
	for _, tc := range cases {
		if got := formatBytes(tc.bytes); got != tc.want {
			t.Errorf("formatBytes(%d) = %q, want %q", tc.bytes, got, tc.want)
		}
	}
}

func TestFormatSpeed(t *testing.T) {
	cases := []struct {
		rate float64
		want string
	}{
		{500, "500 B/s"},
		{1500, "1 KB/s"},
		{450 * 1024 * 1024, "450 MB/s"},
		{2.5 * 1024 * 1024 * 1024, "2.5 GB/s"},
	}
	for _, tc := range cases {
		if got := formatSpeed(tc.rate); got != tc.want {
			t.Errorf("formatSpeed(%v) = %q, want %q", tc.rate, got, tc.want)
		}
	}
}

func TestFormatETA(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{30 * time.Second, "~30s"},
		{14 * time.Minute, "~14 min"},
		{2 * time.Hour, "~2 hr"},
	}
	for _, tc := range cases {
		if got := formatETA(tc.d); got != tc.want {
			t.Errorf("formatETA(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestPauseDoesNotInterruptInProgressIngest(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fi := &blockingIngester{started: started, release: release}
	r := NewRunner(fi, nil, "")

	done := make(chan IngestSummary, 1)
	go func() {
		done <- r.TriggerIngest(context.Background(), "/media/card")
	}()
	<-started

	// Set paused while ingest is in-flight
	r.SetPaused(true)

	// Ingest should still be marked busy
	if _, _, busy := r.Busy(); !busy {
		t.Error("expected in-flight ingest to remain busy")
	}

	// Release the in-flight ingest
	close(release)
	summary := <-done

	if summary.CardPath != "/media/card" {
		t.Errorf("got summary.CardPath = %q, want /media/card", summary.CardPath)
	}
	st := r.Status(UpdateStatus{})
	if st.LastIngest == nil {
		t.Error("expected LastIngest to be recorded for the in-progress ingest")
	}
	if !st.Paused {
		t.Error("expected Status().Paused to be true")
	}
}

// TestStatusSurfacesLastHandshakeAt pins the F-13 follow-up: a drain
// pass that stamps LastHandshakeAt must propagate that timestamp
// through to Status().LastHandshakeAt so the status page can render
// a freshness signal (issue #109 / PR #123 follow-up; the original PR
// shipped HandshakeOK as a bool, which collapses "5 minutes ago" and
// "3 weeks ago" into the same true).
func TestStatusSurfacesLastHandshakeAt(t *testing.T) {
	when := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	r := NewRunner(&fakeIngester{}, nil, "")
	fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 1, HandshakeOK: true, LastHandshakeAt: when}}
	r.SetQueueDeps(nil, fd, nil)

	r.TriggerDrain(context.Background())

	st := r.Status(UpdateStatus{})
	if !st.LastHandshakeAt.Equal(when) {
		t.Errorf("Status().LastHandshakeAt = %v, want %v", st.LastHandshakeAt, when)
	}
}

// TestStatusLastHandshakeAtZeroWhenNoDrains pins the zero-value
// sentinel: a never-drained install must surface
// LastHandshakeAt == time.Time{} so the template's
// {{ if not .Status.LastHandshakeAt.IsZero }} guard suppresses the
// "last handshake" line.
func TestStatusLastHandshakeAtZeroWhenNoDrains(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	st := r.Status(UpdateStatus{})
	if !st.LastHandshakeAt.IsZero() {
		t.Errorf("Status().LastHandshakeAt = %v, want zero time.Time{}", st.LastHandshakeAt)
	}
}

// TestStatusBusySinceResetsAfterIngest pins the B-17 follow-up:
// setBusy(false, ...) must reset r.busySince to time.Time{} so
// Status().BusySince does not return a stale timestamp from the
// last completed ingest. Before this fix, the status page's
// "Running… since HH:MM:SS" indicator kept showing the timestamp
// of the last ingest long after the tray went idle.
func TestStatusBusySinceResetsAfterIngest(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fi := &blockingIngester{started: started, release: release}
	r := NewRunner(fi, nil, "")

	go r.TriggerIngest(context.Background(), "/media/a")
	<-started

	st := r.Status(UpdateStatus{})
	if !st.Busy {
		t.Fatalf("after ingest start: Busy=%v (should be true)", st.Busy)
	}
	if st.BusySince.IsZero() {
		t.Error("after ingest start: BusySince should be non-zero")
	}

	close(release)

	// Wait for the goroutine's post-IngestCard defer to run setBusy(false).
	// Polling with a deadline is race-safe and avoids depending on
	// blockingIngester's internal sync, which only signals start.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, since, busy := r.Busy(); !busy {
			if !since.IsZero() {
				t.Errorf("after ingest completion: BusySince = %v, want time.Time{} (zero)", since)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	_, since, busy := r.Busy()
	t.Errorf("timed out waiting for ingest to complete: busy=%v since=%v", busy, since)
}

// TestStatusPreservesLastHandshakeAtAcrossFailedPass is the regression
// guard for the TriggerDrain carry-forward logic: when a drain pass
// with a failed handshake follows one that succeeded, the previous
// successful LastHandshakeAt must be preserved on the Status surface
// (issue #109 / audit F-13 follow-up; the "5s blip must not erase
// 'successful 4h ago'" invariant that the carry-forward logic
// exists to defend). The test pins two properties:
//
//  1. A single failure after a success preserves the prior stamp.
//  2. CONSECUTIVE failures after a success also preserve the prior
//     stamp (Hermes review on PR #148: keying the carry-forward off
//     r.lastDrain.HandshakeOK only survives ONE failure, because
//     after the carry-forward the prior summary's HandshakeOK is
//     false, so a second failure would drop the stamp -- a 10s+
//     outage at a 5s drain cadence would otherwise wipe the
//     freshness signal the field exists to defend).
//  3. An initial failure (no prior successful stamp) stays at the
//     zero sentinel so the template's "never completed a successful
//     handshake" line stays correct.
func TestStatusPreservesLastHandshakeAtAcrossFailedPass(t *testing.T) {
	when := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)

	t.Run("single_failure_after_success_preserves_stamp", func(t *testing.T) {
		r := NewRunner(&fakeIngester{}, nil, "")

		fdSuccess := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 1, HandshakeOK: true, LastHandshakeAt: when}}
		r.SetQueueDeps(nil, fdSuccess, nil)
		r.TriggerDrain(context.Background())

		st := r.Status(UpdateStatus{})
		if !st.LastHandshakeAt.Equal(when) {
			t.Fatalf("after successful pass: LastHandshakeAt = %v, want %v", st.LastHandshakeAt, when)
		}

		fdFail := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 0, HandshakeOK: false}}
		r.SetQueueDeps(nil, fdFail, nil)
		r.TriggerDrain(context.Background())

		st = r.Status(UpdateStatus{})
		if !st.LastHandshakeAt.Equal(when) {
			t.Errorf("after single failed pass: LastHandshakeAt = %v, want %v (carry-forward of prior success)",
				st.LastHandshakeAt, when)
		}
	})

	t.Run("consecutive_failures_after_success_preserve_stamp", func(t *testing.T) {
		r := NewRunner(&fakeIngester{}, nil, "")

		fdSuccess := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 1, HandshakeOK: true, LastHandshakeAt: when}}
		r.SetQueueDeps(nil, fdSuccess, nil)
		r.TriggerDrain(context.Background())

		fdFail := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 0, HandshakeOK: false}}
		r.SetQueueDeps(nil, fdFail, nil)
		r.TriggerDrain(context.Background())
		r.TriggerDrain(context.Background())
		r.TriggerDrain(context.Background())

		st := r.Status(UpdateStatus{})
		if !st.LastHandshakeAt.Equal(when) {
			t.Errorf("after three consecutive failed passes: LastHandshakeAt = %v, want %v (carry-forward must chain across multiple failures)",
				st.LastHandshakeAt, when)
		}
	})

	t.Run("initial_failure_stays_at_zero", func(t *testing.T) {
		r := NewRunner(&fakeIngester{}, nil, "")

		fdFail := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 0, HandshakeOK: false}}
		r.SetQueueDeps(nil, fdFail, nil)
		r.TriggerDrain(context.Background())

		st := r.Status(UpdateStatus{})
		if !st.LastHandshakeAt.IsZero() {
			t.Errorf("after initial failed pass with no prior success: LastHandshakeAt = %v, want time.Time{} (never completed a successful handshake)",
				st.LastHandshakeAt)
		}
	})
}

// TestRunnerSeedLastHandshakeAtReflectsInStatus pins the cross-restart
// signal: a SeedLastHandshakeAt call on a fresh Runner must surface
// through to Status().LastHandshakeAt so a tray that loaded a
// persisted runtime.json at startup can render "last handshake: <since>
// ago" before the first in-session drain pass runs. This is the
// Status() half of issue #149's AC: the Load happens in runTrayCmd,
// this test pins the half that the tray internal itself owns.
func TestRunnerSeedLastHandshakeAtReflectsInStatus(t *testing.T) {
	when := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	r := NewRunner(&fakeIngester{}, nil, "")

	r.SeedLastHandshakeAt(when)

	st := r.Status(UpdateStatus{})
	if !st.LastHandshakeAt.Equal(when) {
		t.Errorf("Status().LastHandshakeAt = %v, want %v", st.LastHandshakeAt, when)
	}
	// Seed must also set HasDrained: the "have we ever heard from the
	// server?" signal the status page renders alongside the freshness
	// line should reflect a successful prior handshake, not "no drain
	// run yet."
	if !st.HasDrained {
		t.Error("expected Status().HasDrained=true after SeedLastHandshakeAt")
	}
	// Seed must NOT set HandshakeOK: that signal is the
	// current-session "last drain: handshake OK" line, and
	// no drain has run *in this session* yet. The status
	// page renders the prior-session stamp via
	// LastHandshakeAt separately from HandshakeOK. A
	// HandshakeOK=true from a seed would briefly say
	// "handshake OK" when the very first post-restart
	// drain hasn't completed -- misleading during the
	// 0-5s window before the drain timer's first tick.
	if st.HandshakeOK {
		t.Error("expected Status().HandshakeOK=false after SeedLastHandshakeAt (the current-session handshake-OK signal must come from a real drain, not a persisted seed)")
	}
}

// TestRunnerSeedLastHandshakeAtDoesNotConflateSeedWithDrained stamps
// the load-bearing case behind TestRunnerSeedLastHandshakeAtReflectsInStatus's
// HandshakeOK=false assertion: after a seed, a subsequent
// *successful* drain must reset HandshakeOK to true (a real
// in-session successful handshake now exists), and a subsequent
// *failed* drain must keep HandshakeOK false (a real failed
// handshake is the honest current-session signal). The test pins
// both transitions, since each is a separate code path on the
// happy/failed drain branches of TriggerDrain.
func TestRunnerSeedLastHandshakeAtDoesNotConflateSeedWithDrained(t *testing.T) {
	when := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)

	t.Run("failed_drain_after_seed_keeps_handshake_ok_false", func(t *testing.T) {
		r := NewRunner(&fakeIngester{}, nil, "")
		r.SeedLastHandshakeAt(when)
		fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 0, HandshakeOK: false}}
		r.SetQueueDeps(nil, fd, nil)
		r.TriggerDrain(context.Background())

		st := r.Status(UpdateStatus{})
		if st.HandshakeOK {
			t.Error("after failed drain following a seed: HandshakeOK=true, want false (the failed drain's HandshakeOK is the current-session truth)")
		}
		if !st.LastHandshakeAt.Equal(when) {
			t.Errorf("after failed drain following a seed: LastHandshakeAt = %v, want %v (carry-forward preserves the seeded stamp)", st.LastHandshakeAt, when)
		}
	})

	t.Run("successful_drain_after_seed_sets_handshake_ok_true", func(t *testing.T) {
		r := NewRunner(&fakeIngester{}, nil, "")
		r.SeedLastHandshakeAt(when)
		fresh := time.Date(2026, 9, 3, 13, 0, 0, 0, time.UTC)
		fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 1, HandshakeOK: true, LastHandshakeAt: fresh}}
		r.SetQueueDeps(nil, fd, nil)
		r.TriggerDrain(context.Background())

		st := r.Status(UpdateStatus{})
		if !st.HandshakeOK {
			t.Error("after successful drain following a seed: HandshakeOK=false, want true (the real drain's HandshakeOK supersedes the seeded false)")
		}
		if !st.LastHandshakeAt.Equal(fresh) {
			t.Errorf("after successful drain following a seed: LastHandshakeAt = %v, want %v (the real drain's stamp supersedes the seed)", st.LastHandshakeAt, fresh)
		}
	})
}

// TestRunnerSeedLastHandshakeAtIgnoredWhenAlreadyDrained pins the
// "fresh signal beats persisted" invariant: if a real drain pass ran
// before the tray finished loading the runtime.json (e.g. the drain
// timer fired between NewRunner and SeedLastHandshakeAt), the real
// pass's stamp must win. Without this guard, a slower-loaded persisted
// stamp could overwrite a fresher in-memory one and the status page
// would briefly regress to an older "successful Nh ago" line.
func TestRunnerSeedLastHandshakeAtIgnoredWhenAlreadyDrained(t *testing.T) {
	fresh := time.Date(2026, 9, 3, 13, 0, 0, 0, time.UTC)
	persisted := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)

	r := NewRunner(&fakeIngester{}, nil, "")
	fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 1, HandshakeOK: true, LastHandshakeAt: fresh}}
	r.SetQueueDeps(nil, fd, nil)
	r.TriggerDrain(context.Background())

	r.SeedLastHandshakeAt(persisted)

	st := r.Status(UpdateStatus{})
	if !st.LastHandshakeAt.Equal(fresh) {
		t.Errorf("Status().LastHandshakeAt = %v, want %v (real drain must beat persisted seed)", st.LastHandshakeAt, fresh)
	}
}

// TestRunnerSeedLastHandshakeAtWinsOverFailedDrain pins the guard
// fix for the reviewer's Critical #1: the seed must win when the
// in-memory state has a drain pass that *failed* (lastDrain non-nil
// with a zero LastHandshakeAt). A 5s drain cadence on an offline
// server has a high probability of hitting this race on a fresh
// install: NewRunner, then SetQueueDeps + go startPeriodic, then
// the wiring code that calls Seed. Without this guard, the seed
// is silently dropped when a single 5s blip precedes the load, and
// the cross-restart signal this whole PR exists to defend is lost
// for the entire session.
//
// The guard is the same expression as the in-memory carry-forward
// (Key Invariant 11: "r.lastDrain != nil &&
// !r.lastDrain.LastHandshakeAt.IsZero()"), so the seed wins
// whenever the in-memory state does not already have a successful
// stamp -- the same condition that the carry-forward would
// preserve a fresh pass's stamp into.
func TestRunnerSeedLastHandshakeAtWinsOverFailedDrain(t *testing.T) {
	persisted := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)

	r := NewRunner(&fakeIngester{}, nil, "")
	// Failed drain pass: leaves r.lastDrain non-nil with
	// LastHandshakeAt zero.
	fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 0, HandshakeOK: false}}
	r.SetQueueDeps(nil, fd, nil)
	r.TriggerDrain(context.Background())

	r.SeedLastHandshakeAt(persisted)

	st := r.Status(UpdateStatus{})
	if !st.LastHandshakeAt.Equal(persisted) {
		t.Errorf("after failed drain then seed: LastHandshakeAt = %v, want %v (seed must win when the in-memory state has no successful stamp yet)", st.LastHandshakeAt, persisted)
	}
}

// TestRunnerSeedLastHandshakeAtIgnoresZeroValue pins the "never
// completed a successful handshake" sentinel: a zero time.Time passed
// to SeedLastHandshakeAt must not pre-populate lastDrain, so a never-
// connected install never accidentally surfaces a spurious "successful
// 0001-01-01" line via the status page's
// {{ if not .Status.LastHandshakeAt.IsZero }} template guard.
func TestRunnerSeedLastHandshakeAtIgnoresZeroValue(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")

	r.SeedLastHandshakeAt(time.Time{})

	st := r.Status(UpdateStatus{})
	if !st.LastHandshakeAt.IsZero() {
		t.Errorf("Status().LastHandshakeAt = %v, want zero time.Time{} (zero seed must be a no-op)", st.LastHandshakeAt)
	}
	if st.HasDrained {
		t.Error("expected Status().HasDrained=false after zero-value SeedLastHandshakeAt")
	}
}

// TestTriggerDrainSuccessfulPassInvokesOnSuccessfulHandshake pins the
// happy path for issue #149's "write-back on every successful
// handshake" contract: when HandshakeOK is true, the Runner's
// registered callback fires with summary.LastHandshakeAt, which
// runTrayCmd wires to runtime.Save.
func TestTriggerDrainSuccessfulPassInvokesOnSuccessfulHandshake(t *testing.T) {
	when := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	r := NewRunner(&fakeIngester{}, nil, "")

	var got time.Time
	var calls int
	r.SetOnSuccessfulHandshake(func(t time.Time) error {
		got = t
		calls++
		return nil
	})

	fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 1, HandshakeOK: true, LastHandshakeAt: when}}
	r.SetQueueDeps(nil, fd, nil)
	r.TriggerDrain(context.Background())

	if calls != 1 {
		t.Fatalf("onSuccessfulHandshake calls = %d, want 1", calls)
	}
	if !got.Equal(when) {
		t.Errorf("callback t = %v, want %v", got, when)
	}
}

// TestTriggerDrainFailedPassDoesNotInvokeOnSuccessfulHandshake pins
// the "successful only" cadence: a failed handshake must NOT write
// runtime.json. Writing on failure would defeat the in-memory
// carry-forward (PR #148) by re-stamping a stale zero back to disk.
// A failed pass leaves the prior successful stamp in memory AND on
// disk unchanged.
func TestTriggerDrainFailedPassDoesNotInvokeOnSuccessfulHandshake(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")

	var calls int
	r.SetOnSuccessfulHandshake(func(time.Time) error { calls++; return nil })

	fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 0, HandshakeOK: false}}
	r.SetQueueDeps(nil, fd, nil)
	r.TriggerDrain(context.Background())

	if calls != 0 {
		t.Errorf("onSuccessfulHandshake calls = %d, want 0 (failed pass must not write runtime state)", calls)
	}
}

// TestTriggerDrainWriteFailureDoesNotBreakDrain pins the "failing
// WriteFile must not block the drain" contract from issue #149's
// acceptance criteria. The callback is allowed to return an error
// (e.g. disk full, permission revocation) but the drain pass itself
// must still complete and surface HandshakeOK=true.
func TestTriggerDrainWriteFailureDoesNotBreakDrain(t *testing.T) {
	when := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	r := NewRunner(&fakeIngester{}, nil, "")

	r.SetOnSuccessfulHandshake(func(time.Time) error {
		return errors.New("disk full")
	})

	fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 1, HandshakeOK: true, LastHandshakeAt: when}}
	r.SetQueueDeps(nil, fd, nil)
	summary, ran := r.TriggerDrain(context.Background())

	if !ran {
		t.Fatal("expected TriggerDrain to return ran=true")
	}
	if !summary.HandshakeOK {
		t.Error("expected HandshakeOK=true even when the save callback returns an error")
	}
	if !summary.LastHandshakeAt.Equal(when) {
		t.Errorf("summary.LastHandshakeAt = %v, want %v", summary.LastHandshakeAt, when)
	}
}

// TestTriggerDrainCallbackPanicDoesNotBreakDrain is the panic-half
// counterpart of TestTriggerDrainWriteFailureDoesNotBreakDrain: a
// misbehaving callback that panics must not corrupt the drain
// pass's state. The recover is in production code, the test pins
// it from the outside.
func TestTriggerDrainCallbackPanicDoesNotBreakDrain(t *testing.T) {
	when := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	r := NewRunner(&fakeIngester{}, nil, "")

	r.SetOnSuccessfulHandshake(func(time.Time) error {
		panic("test-induced panic in save callback")
	})

	fd := &fakeDrainer{summary: DrainSummary{NodeCreatedSent: 1, HandshakeOK: true, LastHandshakeAt: when}}
	r.SetQueueDeps(nil, fd, nil)
	summary, ran := r.TriggerDrain(context.Background())

	if !ran {
		t.Fatal("expected TriggerDrain to return ran=true even after a panicking callback")
	}
	if !summary.HandshakeOK {
		t.Error("expected HandshakeOK=true after a panicking callback (drain must not be corrupted)")
	}
}

// TestCrossRestartLastHandshakeAtSurvivesViaRuntimeFile is the
// end-to-end test the issue specifically calls for: write a runtime
// state file (simulating a prior tray session's last successful
// drain), construct a fresh Runner, seed from the file, and assert
// Status().LastHandshakeAt reflects the persisted timestamp before
// any drain pass has run. This is the "Add a test that exercises the
// cross-restart path" AC.
func TestCrossRestartLastHandshakeAtSurvivesViaRuntimeFile(t *testing.T) {
	// Prior session's last successful handshake -- 4 hours before
	// "now" to make the human-readable freshness check obvious.
	prior := time.Now().Add(-4 * time.Hour).UTC().Truncate(time.Second)

	dir := t.TempDir()
	rtPath := filepath.Join(dir, "runtime.json")
	if err := osWriteJSON(rtPath, prior); err != nil {
		t.Fatal(err)
	}

	// Fresh session: new Runner, load the runtime state from disk.
	r := NewRunner(&fakeIngester{}, nil, "")

	// This is the wiring runTrayCmd does between NewRunner and the
	// drain timer start; the test is pinning exactly that sequence.
	loaded, err := loadRuntimeStateForTest(rtPath)
	if err != nil {
		t.Fatal(err)
	}
	r.SeedLastHandshakeAt(loaded)

	// No drain has run yet (the timer hasn't fired, the callback
	// hasn't been invoked). The persisted stamp must already be
	// visible on the status page, but HandshakeOK must remain
	// false: that signal is the current-session "last drain:
	// handshake OK" line, and a pre-restart successful handshake
	// is not the same as a post-restart one. See
	// TestRunnerSeedLastHandshakeAtReflectsInStatus for the
	// load-bearing assertion and the longer rationale.
	st := r.Status(UpdateStatus{})
	if !st.LastHandshakeAt.Equal(prior) {
		t.Errorf("after cross-restart seed: Status().LastHandshakeAt = %v, want %v (persisted)", st.LastHandshakeAt, prior)
	}
	if !st.HasDrained {
		t.Error("expected HasDrained=true after cross-restart seed")
	}
	if st.HandshakeOK {
		t.Error("expected HandshakeOK=false after cross-restart seed (current-session signal must come from a real drain, not a persisted stamp)")
	}
}

func TestAutoEjectOnSuccessfulIngest(t *testing.T) {
	fi := &fakeIngester{result: ingest.CardResult{Files: []ingest.FileResult{
		{SourcePath: "/media/CANON R5/DCIM/100CANON/IMG_0001.JPG"},
	}}}
	r := NewRunner(fi, []string{"/media"}, "/scratch")
	r.SetAutoEject(true)
	r.SetMountPointFunc(mountPoint)

	var ejectedPath string
	r.SetEjectFunc(func(mountPath string) error {
		ejectedPath = mountPath
		return nil
	})

	var notifTitle, notifMsg string
	r.SetNotifier(func(title, message string) {
		notifTitle = title
		notifMsg = message
	})

	summary := r.TriggerDetectedIngest(context.Background(), "/media/CANON R5")
	if !summary.OK() {
		t.Fatalf("expected summary.OK()=true, got %+v", summary)
	}

	if ejectedPath != "/media/CANON R5" {
		t.Errorf("expected ejectedPath = %q, got %q", "/media/CANON R5", ejectedPath)
	}
	if notifTitle != "branchDAM Agent" {
		t.Errorf("expected notifTitle = %q, got %q", "branchDAM Agent", notifTitle)
	}
	if notifMsg != "CANON R5 ejected — safe to remove" {
		t.Errorf("expected notifMsg = %q, got %q", "CANON R5 ejected — safe to remove", notifMsg)
	}
}

func TestAutoEjectFailureNotification(t *testing.T) {
	fi := &fakeIngester{result: ingest.CardResult{Files: []ingest.FileResult{
		{SourcePath: "/media/SONY/DCIM/100MSDCF/DSC0001.ARW"},
	}}}
	r := NewRunner(fi, []string{"/media"}, "/scratch")
	r.SetAutoEject(true)
	r.SetMountPointFunc(mountPoint)

	r.SetEjectFunc(func(mountPath string) error {
		return errors.New("device busy")
	})

	var notifTitle, notifMsg string
	r.SetNotifier(func(title, message string) {
		notifTitle = title
		notifMsg = message
	})

	summary := r.TriggerDetectedIngest(context.Background(), "/media/SONY")
	if !summary.OK() {
		t.Fatalf("expected summary.OK()=true, got %+v", summary)
	}

	if notifTitle != "branchDAM Agent" {
		t.Errorf("expected notifTitle = %q, got %q", "branchDAM Agent", notifTitle)
	}
	if notifMsg != "Eject failed — please eject manually" {
		t.Errorf("expected notifMsg = %q, got %q", "Eject failed — please eject manually", notifMsg)
	}
}

func TestAutoEjectFailureSanitizesLogAttributes(t *testing.T) {
	logs := captureLogs(t)
	fi := &fakeIngester{result: ingest.CardResult{Files: []ingest.FileResult{{SourcePath: "photo.jpg"}}}}
	r := NewRunner(fi, []string{"/media"}, "/scratch")
	r.SetAutoEject(true)
	r.SetMountPointFunc(mountPoint)
	r.SetEjectFunc(func(string) error { return errors.New("device busy\nforged entry") })

	r.TriggerDetectedIngest(context.Background(), "/media/card\r\nforged entry")

	got := logs.String()
	if strings.Count(got, "\n") != 1 {
		t.Errorf("eject-failure log has %d physical lines, want 1: %q", strings.Count(got, "\n"), got)
	}
	for _, want := range []string{`card="/media/card\\r\\nforged entry"`, `err="device busy\\nforged entry"`} {
		if !strings.Contains(got, want) {
			t.Errorf("eject-failure log missing escaped attribute %q: %q", want, got)
		}
	}
}

func TestAutoEjectSkippedOnIngestErrors(t *testing.T) {
	fi := &fakeIngester{result: ingest.CardResult{Files: []ingest.FileResult{
		{SourcePath: "/media/CARD/IMG_0001.JPG", Err: errors.New("hash mismatch")},
	}}}
	r := NewRunner(fi, []string{"/media"}, "/scratch")
	r.SetAutoEject(true)

	r.SetMountPointFunc(mountPoint)
	ejected := false
	r.SetEjectFunc(func(mountPath string) error {
		ejected = true
		return nil
	})

	var notifMsg string
	r.SetNotifier(func(title, message string) {
		notifMsg = message
	})

	summary := r.TriggerIngest(context.Background(), "/media/CARD")
	if summary.OK() {
		t.Fatal("expected summary.OK()=false on ingest error")
	}

	if ejected {
		t.Error("expected card NOT to be ejected when ingest has errors")
	}
	if notifMsg != "" {
		t.Errorf("expected no notification on failed ingest, got %q", notifMsg)
	}
}

func TestAutoEjectDisabledByDefault(t *testing.T) {
	fi := &fakeIngester{result: ingest.CardResult{Files: []ingest.FileResult{
		{SourcePath: "/media/CARD/IMG_0001.JPG"},
	}}}
	r := NewRunner(fi, []string{"/media"}, "/scratch")
	if r.AutoEject() {
		t.Error("expected AutoEject()=false by default")
	}

	r.SetMountPointFunc(mountPoint)
	ejected := false
	r.SetEjectFunc(func(mountPath string) error {
		ejected = true
		return nil
	})

	var notifMsg string
	r.SetNotifier(func(title, message string) {
		notifMsg = message
	})

	summary := r.TriggerIngest(context.Background(), "/media/CARD")
	if !summary.OK() {
		t.Fatalf("expected summary.OK()=true, got %+v", summary)
	}

	if ejected {
		t.Error("expected card NOT to be ejected when autoEject is false")
	}
	if notifMsg != "1 photo imported from CARD" {
		t.Errorf("expected standard import notification, got %q", notifMsg)
	}
}

// TestConfigIncompleteConcurrentAccess exercises SetConfigIncomplete
// racing against TriggerIngest and Status on separate goroutines --
// exactly the shape the settings-reload goroutine (cmd/branchdam-agent's
// configSettings.reload, invoked from a menu click) produces against the
// tray's own detector/menu-refresh goroutines calling TriggerIngest/
// Status concurrently. Before ConfigIncomplete() existed, triggerIngest
// read r.configIncomplete without r.mu, which `go test -race` had nothing
// to catch because no test exercised the two together; this test gives
// -race a genuine concurrent read/write pair to verify against.
func TestConfigIncompleteConcurrentAccess(t *testing.T) {
	fi := &fakeIngester{result: ingest.CardResult{}}
	r := NewRunner(fi, nil, "")

	var wg sync.WaitGroup
	stop := make(chan struct{})

	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				r.SetConfigIncomplete(i%2 == 0, []string{"server.apiKey"})
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				r.TriggerIngest(context.Background(), "/media/CARD")
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = r.Status(UpdateStatus{})
			}
		}
	}()

	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// ConfigRevision lets the window notice a config change made outside it (a
// deep-link pair, a hand edit + reload): it must advance on every reload
// (SetConfigIncomplete is called by startup and each configSettings.reload).
func TestStatusConfigRevisionAdvancesOnEveryConfigApply(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetConfigIncomplete(true, []string{"server.apiKey"})
	first := r.Status(UpdateStatus{}).ConfigRevision
	r.SetConfigIncomplete(false, nil)
	second := r.Status(UpdateStatus{}).ConfigRevision
	if second <= first {
		t.Errorf("ConfigRevision %d -> %d, want it to increase on a config apply", first, second)
	}
	if again := r.Status(UpdateStatus{}).ConfigRevision; again != second {
		t.Errorf("ConfigRevision changed without a config apply: %d -> %d", second, again)
	}
}

func TestWithCardPositionDefaultsAndBounds(t *testing.T) {
	if got := cardPositionFrom(context.Background()); got != (CardPosition{Index: 1, Count: 1}) {
		t.Errorf("unset cardPositionFrom = %+v, want {1 1}", got)
	}
	for _, tc := range []struct {
		index, count int
	}{
		{0, 2},
		{1, 0},
		{-1, 2},
		{3, 2},
	} {
		ctx := WithCardPosition(context.Background(), tc.index, tc.count)
		if got := cardPositionFrom(ctx); got != (CardPosition{Index: 1, Count: 1}) {
			t.Errorf("WithCardPosition(%d, %d) -> %+v, want {1 1}", tc.index, tc.count, got)
		}
	}
	ctx := WithCardPosition(context.Background(), 2, 3)
	if got := cardPositionFrom(ctx); got != (CardPosition{Index: 2, Count: 3}) {
		t.Errorf("WithCardPosition(2, 3) -> %+v, want {2 3}", got)
	}
}

func TestDetectedTwoVolumesReportsCardPosition(t *testing.T) {
	client := &batchGatedNodeClient{
		inFlight: []chan struct{}{make(chan struct{}), make(chan struct{})},
		release:  []chan struct{}{make(chan struct{}), make(chan struct{})},
	}
	engine, cardRoot, local := newBatchTestEngine(t, client, 2, false)
	r := NewRunner(engine, []string{cardRoot}, local)
	r.SetDetectorInterval(200 * time.Millisecond)
	r.SetMountPointFunc(mountPoint)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.ReconfigureDetector(ctx, []string{cardRoot})
	defer r.StopDetector()
	// Let Watch take its initial empty snapshot before creating both cards
	// inside the 200ms poll window so both land in one Diff.Inserted batch.
	time.Sleep(20 * time.Millisecond)

	for _, name := range []string{"card1", "card2"} {
		card := filepath.Join(cardRoot, name)
		if err := os.MkdirAll(card, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(card, "IMG_0001.jpg"), []byte("photo-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	assertBatchCardPositions(t, r, client)
}

func TestResumedTwoVolumesReportsCardPosition(t *testing.T) {
	client := &batchGatedNodeClient{
		inFlight: []chan struct{}{make(chan struct{}), make(chan struct{})},
		release:  []chan struct{}{make(chan struct{}), make(chan struct{})},
	}
	engine, cardRoot, local := newBatchTestEngine(t, client, 2, true)
	r := NewRunner(engine, []string{cardRoot}, local)
	r.SetMountPointFunc(mountPoint)
	r.SetPaused(true)
	r.holdPausedInserts(ingest.Diff{
		Inserted: []string{
			filepath.Join(cardRoot, "card1"),
			filepath.Join(cardRoot, "card2"),
		},
	})

	r.SetPaused(false)
	assertBatchCardPositions(t, r, client)
}

func TestIngestNowTwoVolumesReportsCardPosition(t *testing.T) {
	client := &batchGatedNodeClient{
		inFlight: []chan struct{}{make(chan struct{}), make(chan struct{})},
		release:  []chan struct{}{make(chan struct{}), make(chan struct{})},
	}
	engine, cardRoot, local := newBatchTestEngine(t, client, 2, true)
	r := NewRunner(engine, []string{cardRoot}, local)
	vols := r.IngestNowVolumes()
	if len(vols) != 2 {
		t.Fatalf("IngestNowVolumes() = %v, want 2 volumes", vols)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.ingestNowVolumes(context.Background(), vols)
	}()
	assertBatchCardPositions(t, r, client)
	<-done
}

func TestTriggerSyncOnSuccessfulSyncCallback(t *testing.T) {
	t.Run("invokes callback on successful pass", func(t *testing.T) {
		r := NewRunner(&fakeIngester{}, nil, "")
		fs := &fakeIntegrationSyncer{summary: SyncSummary{Emitted: 1}}
		r.SetIntegrationSyncers(map[IntegrationID]IntegrationSyncer{IntegrationLuminar: fs})

		var gotID IntegrationID
		var gotAt time.Time
		var calls int
		r.SetOnSuccessfulSync(func(id IntegrationID, at time.Time) error {
			calls++
			gotID = id
			gotAt = at
			return nil
		})

		summary, ran := r.TriggerSync(context.Background(), IntegrationLuminar)
		if !ran || summary.Err != nil {
			t.Fatalf("TriggerSync = (%+v, %v), want ran=true, err=nil", summary, ran)
		}
		if calls != 1 || gotID != IntegrationLuminar || !gotAt.Equal(summary.At) {
			t.Errorf("callback got (%q, %v) x%d, want (%q, %v) x1", gotID, gotAt, calls, IntegrationLuminar, summary.At)
		}
	})

	t.Run("skips callback on failed pass and ran=false", func(t *testing.T) {
		r := NewRunner(&fakeIngester{}, nil, "")
		fs := &fakeIntegrationSyncer{err: errors.New("boom")}
		r.SetIntegrationSyncers(map[IntegrationID]IntegrationSyncer{IntegrationLuminar: fs})

		var calls int
		r.SetOnSuccessfulSync(func(IntegrationID, time.Time) error {
			calls++
			return nil
		})

		if summary, ran := r.TriggerSync(context.Background(), IntegrationLuminar); !ran || summary.Err == nil {
			t.Fatalf("expected ran=true with error, got (%+v, %v)", summary, ran)
		}
		if _, ran := r.TriggerSync(context.Background(), IntegrationApplePhotos); ran {
			t.Fatal("expected ran=false for unregistered integration")
		}
		if calls != 0 {
			t.Errorf("callback calls = %d, want 0", calls)
		}
	})

	t.Run("skips callback when ctx is canceled even if syncer returns nil", func(t *testing.T) {
		r := NewRunner(&fakeIngester{}, nil, "")
		fs := &fakeIntegrationSyncer{summary: SyncSummary{Emitted: 1}}
		r.SetIntegrationSyncers(map[IntegrationID]IntegrationSyncer{IntegrationLuminar: fs})

		var calls int
		r.SetOnSuccessfulSync(func(IntegrationID, time.Time) error {
			calls++
			return nil
		})

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		summary, ran := r.TriggerSync(ctx, IntegrationLuminar)
		if !ran {
			t.Fatal("expected ran=true")
		}
		if summary.Err != nil {
			t.Fatalf("unexpected summary.Err: %v", summary.Err)
		}
		if calls != 0 {
			t.Errorf("callback calls = %d, want 0 when ctx is canceled", calls)
		}
	})

	t.Run("callback error and panic do not fail pass", func(t *testing.T) {
		r := NewRunner(&fakeIngester{}, nil, "")
		fs := &fakeIntegrationSyncer{summary: SyncSummary{Emitted: 1}}
		r.SetIntegrationSyncers(map[IntegrationID]IntegrationSyncer{IntegrationLuminar: fs})

		r.SetOnSuccessfulSync(func(IntegrationID, time.Time) error {
			return errors.New("disk full")
		})
		if summary, ran := r.TriggerSync(context.Background(), IntegrationLuminar); !ran || summary.Err != nil {
			t.Fatalf("error callback broke pass: (%+v, %v)", summary, ran)
		}

		r.SetOnSuccessfulSync(func(IntegrationID, time.Time) error {
			panic("boom")
		})
		if summary, ran := r.TriggerSync(context.Background(), IntegrationLuminar); !ran || summary.Err != nil {
			t.Fatalf("panicking callback broke pass: (%+v, %v)", summary, ran)
		}
	})
}

func TestUpdateStatusNoteShowsExiftoolWarning(t *testing.T) {
	st := UpdateStatus{Enabled: true, Phase: UpdatePhaseRestarting, Applied: "1.14.1", Warning: "WARN: bundled ExifTool not updated"}
	if got := st.Note(); !strings.Contains(got, "1.14.1") || !strings.Contains(got, st.Warning) {
		t.Errorf("Note() = %q, want the version and the warning", got)
	}
}
