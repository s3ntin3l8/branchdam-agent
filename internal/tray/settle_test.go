package tray

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

type recordingIngester struct {
	mu    sync.Mutex
	calls []string
}

func (f *recordingIngester) IngestCard(_ context.Context, cardRoot string) (ingest.CardResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, cardRoot)
	f.mu.Unlock()
	return ingest.CardResult{}, nil
}

func (f *recordingIngester) IngestCardOffline(_ context.Context, cardRoot string) (ingest.OfflineCardResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, cardRoot)
	f.mu.Unlock()
	return ingest.OfflineCardResult{}, nil
}

func (f *recordingIngester) callsFor(cardRoot string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == cardRoot {
			n++
		}
	}
	return n
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock { return &fakeClock{now: t} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func writeTestFile(t *testing.T, path string, data []byte, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func TestDetectorSettleWaitsForStableSnapshot(t *testing.T) {
	root := t.TempDir()
	card := filepath.Join(root, "A7IV_0412")
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)

	writeTestFile(t, filepath.Join(card, "DCIM", "100MSDCF", "DSC00001.ARW"), []byte("1234"), t0)
	if err := os.Chtimes(card, t0, t0); err != nil {
		t.Fatal(err)
	}

	fi := &recordingIngester{}
	r := NewRunner(fi, []string{root}, "")
	r.SetDetectorInterval(15 * time.Millisecond)
	r.SetDetectorSettle(10 * time.Second)
	r.SetMountPointFunc(func(string) (bool, error) { return false, nil })
	r.mu.Lock()
	r.nowFn = clk.Now
	r.mu.Unlock()
	r.detectorMu.Lock()
	r.detectorListFn = func() ([]string, error) { return []string{card}, nil }
	r.detectorMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.ReconfigureDetector(ctx, []string{root})
	defer r.StopDetector()

	// Detected immediately into SettlingVolumes, not yet ingested.
	waitForCondition(t, time.Second, "card to appear in SettlingVolumes", func() bool {
		return slices.Equal(r.Status(UpdateStatus{}).SettlingVolumes, []string{card})
	})
	if got := fi.callsFor(card); got != 0 {
		t.Fatalf("ingested immediately on first sight (%d calls), want 0", got)
	}

	// File grows before settle interval elapses -> next check sees changed snapshot.
	t1 := t0.Add(10 * time.Second)
	writeTestFile(t, filepath.Join(card, "DCIM", "100MSDCF", "DSC00002.ARW"), []byte("567890"), t1)
	if err := os.Chtimes(card, t1, t1); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(card, "DCIM", "100MSDCF"), t1, t1); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(card, "DCIM"), t1, t1); err != nil {
		t.Fatal(err)
	}
	clk.Advance(10 * time.Second)

	// Give several poll ticks: snapshot changed, so still not ingested.
	time.Sleep(60 * time.Millisecond)
	if got := fi.callsFor(card); got != 0 {
		t.Fatalf("ingested while folder snapshot was changing (%d calls), want 0", got)
	}
	if got := r.Status(UpdateStatus{}).SettlingVolumes; !slices.Equal(got, []string{card}) {
		t.Fatalf("SettlingVolumes = %v, want [%s]", got, card)
	}

	// Advance another 10s with no further changes: two equal snapshots 10s
	// apart and newest mtime (t1) is 10s old -> ingested.
	clk.Advance(10 * time.Second)
	waitForCondition(t, time.Second, "settled card to be ingested", func() bool {
		return fi.callsFor(card) == 1
	})
	if got := r.Status(UpdateStatus{}).SettlingVolumes; len(got) != 0 {
		t.Fatalf("SettlingVolumes after ingest = %v, want empty", got)
	}
}

func TestDetectorMountPointSkipsSettle(t *testing.T) {
	root := t.TempDir()
	card := filepath.Join(root, "EOS_DIGITAL")
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)

	fi := &recordingIngester{}
	r := NewRunner(fi, []string{root}, "")
	r.SetDetectorInterval(15 * time.Millisecond)
	r.SetDetectorSettle(10 * time.Second)
	r.SetMountPointFunc(func(p string) (bool, error) { return p == card, nil })
	r.mu.Lock()
	r.nowFn = clk.Now
	r.mu.Unlock()
	r.detectorMu.Lock()
	r.detectorListFn = func() ([]string, error) { return []string{card}, nil }
	r.detectorMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.ReconfigureDetector(ctx, []string{root})
	defer r.StopDetector()

	waitForCondition(t, time.Second, "mount-point card to be ingested on first sight", func() bool {
		return fi.callsFor(card) == 1
	})
	if got := r.Status(UpdateStatus{}).SettlingVolumes; len(got) != 0 {
		t.Fatalf("SettlingVolumes = %v, want empty", got)
	}
}

func TestDetectorSettleZeroIngestsImmediately(t *testing.T) {
	root := t.TempDir()
	card := filepath.Join(root, "A7IV_0412")
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)

	fi := &recordingIngester{}
	r := NewRunner(fi, []string{root}, "")
	r.SetDetectorInterval(15 * time.Millisecond)
	r.SetDetectorSettle(0)
	r.SetMountPointFunc(func(string) (bool, error) { return false, nil })
	r.mu.Lock()
	r.nowFn = clk.Now
	r.mu.Unlock()
	r.detectorMu.Lock()
	r.detectorListFn = func() ([]string, error) { return []string{card}, nil }
	r.detectorMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.ReconfigureDetector(ctx, []string{root})
	defer r.StopDetector()

	waitForCondition(t, time.Second, "card to be ingested immediately with settleSecs=0", func() bool {
		return fi.callsFor(card) == 1
	})
	if got := r.Status(UpdateStatus{}).SettlingVolumes; len(got) != 0 {
		t.Fatalf("SettlingVolumes = %v, want empty", got)
	}
}

func TestDetectorSettleForgetsRemovedFolder(t *testing.T) {
	root := t.TempDir()
	card := filepath.Join(root, "HALF_COPY")
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)

	writeTestFile(t, filepath.Join(card, "a.jpg"), []byte("x"), t0)
	if err := os.Chtimes(card, t0, t0); err != nil {
		t.Fatal(err)
	}

	var present atomic.Bool
	present.Store(true)

	fi := &recordingIngester{}
	r := NewRunner(fi, []string{root}, "")
	r.SetDetectorInterval(15 * time.Millisecond)
	r.SetDetectorSettle(10 * time.Second)
	r.SetMountPointFunc(func(string) (bool, error) { return false, nil })
	r.mu.Lock()
	r.nowFn = clk.Now
	r.mu.Unlock()
	r.detectorMu.Lock()
	r.detectorListFn = func() ([]string, error) {
		if present.Load() {
			return []string{card}, nil
		}
		return nil, nil
	}
	r.detectorMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.ReconfigureDetector(ctx, []string{root})
	defer r.StopDetector()

	waitForCondition(t, time.Second, "folder to enter SettlingVolumes", func() bool {
		return slices.Equal(r.Status(UpdateStatus{}).SettlingVolumes, []string{card})
	})

	present.Store(false)
	waitForCondition(t, time.Second, "removed folder to leave SettlingVolumes", func() bool {
		return len(r.Status(UpdateStatus{}).SettlingVolumes) == 0
	})

	clk.Advance(30 * time.Second)
	time.Sleep(50 * time.Millisecond)
	if got := fi.callsFor(card); got != 0 {
		t.Fatalf("removed folder was ingested (%d calls), want 0", got)
	}
}

func TestDetectorSettleFutureMtimeStillSettles(t *testing.T) {
	root := t.TempDir()
	card := filepath.Join(root, "FUTURE_CLOCK")
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	future := t0.Add(24 * time.Hour)
	clk := newFakeClock(t0)

	writeTestFile(t, filepath.Join(card, "DCIM", "100MSDCF", "DSC00001.ARW"), []byte("1234"), future)
	if err := os.Chtimes(card, future, future); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(card, "DCIM", "100MSDCF"), future, future); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(card, "DCIM"), future, future); err != nil {
		t.Fatal(err)
	}

	fi := &recordingIngester{}
	r := NewRunner(fi, []string{root}, "")
	r.SetDetectorInterval(15 * time.Millisecond)
	r.SetDetectorSettle(10 * time.Second)
	r.SetMountPointFunc(func(string) (bool, error) { return false, nil })
	r.mu.Lock()
	r.nowFn = clk.Now
	r.mu.Unlock()
	r.detectorMu.Lock()
	r.detectorListFn = func() ([]string, error) { return []string{card}, nil }
	r.detectorMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.ReconfigureDetector(ctx, []string{root})
	defer r.StopDetector()

	waitForCondition(t, time.Second, "future-mtime folder to enter SettlingVolumes", func() bool {
		return slices.Equal(r.Status(UpdateStatus{}).SettlingVolumes, []string{card})
	})

	// Before settleWait elapses, it must still wait even with a future mtime.
	time.Sleep(50 * time.Millisecond)
	if got := fi.callsFor(card); got != 0 {
		t.Fatalf("future-mtime folder ingested before settleWait (%d calls), want 0", got)
	}

	// Once settleWait elapses with an unchanged snapshot, it settles and is ingested.
	clk.Advance(10 * time.Second)
	waitForCondition(t, time.Second, "future-mtime folder to settle and ingest", func() bool {
		return fi.callsFor(card) == 1
	})
	if got := r.Status(UpdateStatus{}).SettlingVolumes; len(got) != 0 {
		t.Fatalf("SettlingVolumes after ingest = %v, want empty", got)
	}
}

func TestDetectorSettleWaitsAfterPauseResume(t *testing.T) {
	root := t.TempDir()
	card := filepath.Join(root, "A7IV_0412")
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)

	writeTestFile(t, filepath.Join(card, "DCIM", "100MSDCF", "DSC00001.ARW"), []byte("1234"), t0)
	if err := os.Chtimes(card, t0, t0); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(card, "DCIM", "100MSDCF"), t0, t0); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(card, "DCIM"), t0, t0); err != nil {
		t.Fatal(err)
	}

	fi := &recordingIngester{}
	r := NewRunner(fi, []string{root}, "")
	r.SetDetectorInterval(15 * time.Millisecond)
	r.SetDetectorSettle(10 * time.Second)
	r.SetMountPointFunc(func(string) (bool, error) { return false, nil })
	r.mu.Lock()
	r.nowFn = clk.Now
	r.mu.Unlock()
	r.detectorMu.Lock()
	r.detectorListFn = func() ([]string, error) { return []string{card}, nil }
	r.detectorMu.Unlock()

	r.SetPaused(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.ReconfigureDetector(ctx, []string{root})
	defer r.StopDetector()

	waitForCondition(t, time.Second, "folder to be held while paused", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.pausedInserts[card]
	})

	// Resuming with the clock frozen must place the non-mount-point folder
	// into SettlingVolumes instead of ingesting it immediately.
	r.SetPaused(false)
	waitForCondition(t, time.Second, "resumed folder to enter SettlingVolumes", func() bool {
		return slices.Equal(r.Status(UpdateStatus{}).SettlingVolumes, []string{card})
	})
	time.Sleep(50 * time.Millisecond)
	if got := fi.callsFor(card); got != 0 {
		t.Fatalf("resumed non-mount-point folder ingested without settle wait (%d calls), want 0", got)
	}

	// Advancing the clock by settleWait lets the detector release it.
	clk.Advance(10 * time.Second)
	waitForCondition(t, time.Second, "resumed folder to settle and ingest", func() bool {
		return fi.callsFor(card) == 1
	})
	if got := r.Status(UpdateStatus{}).SettlingVolumes; len(got) != 0 {
		t.Fatalf("SettlingVolumes after ingest = %v, want empty", got)
	}
}
