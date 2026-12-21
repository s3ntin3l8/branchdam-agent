package tray

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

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
