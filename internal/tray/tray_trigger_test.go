package tray

import (
	"context"
	"errors"
	"testing"
	"time"
)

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
