package tray

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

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
