package tray

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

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

func TestRunnerRealEngineRunProgressRecordedAndCleared(t *testing.T) {
	dir := t.TempDir()
	card := filepath.Join(dir, "CARD")
	archiveRoot := filepath.Join(dir, "archive")
	localRoot := filepath.Join(dir, "local")
	if err := os.MkdirAll(filepath.Join(card, "DCIM"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(archiveRoot, 0o755); err != nil {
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
	if want := "1 file from CARD was not imported -- keep the card"; notifMsg != want {
		t.Errorf("notification = %q, want %q", notifMsg, want)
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

func TestUpdateStatusNoteShowsExiftoolWarning(t *testing.T) {
	st := UpdateStatus{Enabled: true, Phase: UpdatePhaseRestarting, Applied: "1.14.1", Warning: "WARN: bundled ExifTool not updated"}
	if got := st.Note(); !strings.Contains(got, "1.14.1") || !strings.Contains(got, st.Warning) {
		t.Errorf("Note() = %q, want the version and the warning", got)
	}
}

func TestQuitWaitTitle(t *testing.T) {
	if got := quitWaitTitle(true); got != "Quitting after this import..." {
		t.Errorf("ingesting: %q", got)
	}
	if got := quitWaitTitle(false); got != "Quitting after this operation..." {
		t.Errorf("other gate holder: %q", got)
	}
}
