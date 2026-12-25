package tray

import (
	"context"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

// modesNAS is fixed NAS-mode flags (archive root set, no upload mode, no
// offline fallback) with the caller's archive prober.
func modesNAS(prober ArchiveProber) ArchiveModes {
	return ArchiveModes{Root: "/nas", Prober: prober, UploadMode: false, OfflineFallback: false}
}

func modesUpload(prober ArchiveProber) ArchiveModes {
	return ArchiveModes{Root: "", Prober: prober, UploadMode: true, OfflineFallback: true}
}

func applyModesNow(r *Runner, m ArchiveModes) {
	r.SetArchiveRoot(m.Root)
	r.SetArchiveProber(m.Prober)
	r.SetUploadMode(m.UploadMode)
	r.SetOfflineFallback(m.OfflineFallback)
}

// A mode save that lands while an ingest holds the gate applies the flags
// together with the engine once it finishes: the next ingest runs the new
// engine in upload mode, never the old engine with new flags (or the
// reverse).
func TestReconfigureWithModesAppliesFlagsAndEngineTogether(t *testing.T) {
	unreachable := func(context.Context, string) (bool, ingest.HoldReason) { return false, "" }
	started := make(chan struct{})
	release := make(chan struct{})
	old := &blockingIngester{started: started, release: release}
	r := NewRunner(old, []string{"/card"}, "")
	applyModesNow(r, modesNAS(func(context.Context, string) (bool, ingest.HoldReason) { return true, "" }))

	done := make(chan struct{})
	go func() {
		r.TriggerIngest(context.Background(), "/card")
		close(done)
	}()
	<-started

	newEngine := &fakeIngester{}
	if r.ReconfigureWithModes(newEngine, []string{"/card"}, "", modesUpload(unreachable)) {
		t.Fatal("ReconfigureWithModes applied while an ingest held the gate")
	}
	// Nothing leaked ahead of the engine swap.
	r.mu.Lock()
	if r.uploadMode || r.archiveRoot != "/nas" {
		t.Error("mode flags were applied before the engine swap")
	}
	r.mu.Unlock()

	close(release)
	<-done
	deadline := time.Now().Add(5 * time.Second)
	for r.ReconfigurePending() {
		if time.Now().After(deadline) {
			t.Fatal("pending reconfigure was never applied")
		}
		time.Sleep(time.Millisecond)
	}

	summary := r.TriggerIngest(context.Background(), "/card")
	if summary.Err != nil || summary.Offline {
		t.Fatalf("summary = %+v, want an online upload-mode ingest", summary)
	}
	if len(newEngine.calls) != 1 || len(newEngine.offlineCalls) != 0 {
		t.Errorf("new engine calls = %v / offline %v, want one IngestCard", newEngine.calls, newEngine.offlineCalls)
	}
}

// A mode save that lands while the archive probe runs does not split the
// ingest across two configs: the probe runs under the gate, so the swap
// waits and this ingest keeps the old flags and the old engine.
func TestModeSaveDuringProbeKeepsOneConfig(t *testing.T) {
	probing := make(chan struct{})
	releaseProbe := make(chan struct{})
	old := &fakeIngester{}
	r := NewRunner(old, []string{"/card"}, "")
	applyModesNow(r, modesNAS(func(context.Context, string) (bool, ingest.HoldReason) {
		close(probing)
		<-releaseProbe
		return true, ""
	}))

	done := make(chan IngestSummary)
	go func() { done <- r.TriggerIngest(context.Background(), "/card") }()
	<-probing

	newEngine := &fakeIngester{}
	if r.ReconfigureWithModes(newEngine, []string{"/card"}, "", modesUpload(func(context.Context, string) (bool, ingest.HoldReason) { return true, "" })) {
		t.Fatal("engine swapped while the probe held the gate")
	}
	close(releaseProbe)
	summary := <-done
	if summary.Err != nil {
		t.Fatalf("summary.Err = %v", summary.Err)
	}
	if len(old.calls) != 1 || len(newEngine.calls) != 0 {
		t.Errorf("old calls = %v, new calls = %v; want the whole ingest on the old config", old.calls, newEngine.calls)
	}

	deadline := time.Now().Add(5 * time.Second)
	for r.ReconfigurePending() {
		if time.Now().After(deadline) {
			t.Fatal("pending reconfigure was never applied")
		}
		time.Sleep(time.Millisecond)
	}
	r.TriggerIngest(context.Background(), "/card")
	if len(newEngine.calls) != 1 {
		t.Errorf("new engine calls = %v, want the next ingest on the new config", newEngine.calls)
	}
}

// A newer pending ReconfigureWithModes supersedes an older one whole: the
// displaced call's engine and flags are never applied, so the next ingest
// runs the newest engine with the newest flags.
func TestNewerPendingModesSupersedeOlderWhole(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	old := &blockingIngester{started: started, release: release}
	r := NewRunner(old, []string{"/card"}, "")
	applyModesNow(r, modesNAS(func(context.Context, string) (bool, ingest.HoldReason) { return true, "" }))

	done := make(chan struct{})
	go func() {
		r.TriggerIngest(context.Background(), "/card")
		close(done)
	}()
	<-started

	engineA := &fakeIngester{}
	engineB := &fakeIngester{}
	unreachable := func(context.Context, string) (bool, ingest.HoldReason) { return false, "" }
	// A is upload mode with an unreachable server: its flags would send the
	// ingest down the offline path.
	r.ReconfigureWithModes(engineA, []string{"/card"}, "", modesUpload(unreachable))
	r.ReconfigureWithModes(engineB, []string{"/card"}, "", modesNAS(func(context.Context, string) (bool, ingest.HoldReason) { return true, "" }))

	close(release)
	<-done
	deadline := time.Now().Add(5 * time.Second)
	for r.ReconfigurePending() {
		if time.Now().After(deadline) {
			t.Fatal("pending reconfigure was never applied")
		}
		time.Sleep(time.Millisecond)
	}

	summary := r.TriggerIngest(context.Background(), "/card")
	if summary.Err != nil || summary.Offline {
		t.Fatalf("summary = %+v, want an online NAS-mode ingest", summary)
	}
	if len(engineB.calls) != 1 || len(engineA.calls) != 0 || len(engineA.offlineCalls) != 0 {
		t.Errorf("engine B calls = %v; engine A calls = %v / offline %v; want only B, online",
			engineB.calls, engineA.calls, engineA.offlineCalls)
	}
}
