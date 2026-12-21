package tray

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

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

func TestStatusInFlightPruneFalseWhenIdle(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	st := r.Status(UpdateStatus{})
	if st.InFlightPrune {
		t.Error("expected InFlightPrune=false when nothing is running")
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
