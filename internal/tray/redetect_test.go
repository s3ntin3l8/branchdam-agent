package tray

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// blockingGate leaves the first prompt for block open until its context is
// cancelled, then fails like a killed dialog. Every other prompt is
// declined, even on a cancelled context: the gate may report a
// cancellation as (false, nil).
type blockingGate struct {
	recordingGate
	block string
	once  sync.Once
}

func (g *blockingGate) Confirm(ctx context.Context, path, name string) (bool, error) {
	_, _ = g.recordingGate.Confirm(ctx, path, name)
	blocked := false
	if path == g.block {
		g.once.Do(func() { blocked = true })
	}
	if blocked {
		<-ctx.Done()
		return false, ctx.Err()
	}
	return false, nil
}

// TestReconfigureReoffersCardWithInterruptedPrompt: a settings save that
// restarts the detector kills the open prompt. That card, and the ones
// queued behind it in the same batch, must be offered again; one already
// declined must not.
func TestReconfigureReoffersCardWithInterruptedPrompt(t *testing.T) {
	root, extra := t.TempDir(), t.TempDir()
	declined := filepath.Join(root, "A")
	open := filepath.Join(root, "B")
	queued := filepath.Join(root, "C")
	for _, d := range []string{declined, open, queued} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gate := &blockingGate{block: open}
	ing := &recordingIngester{}
	r := NewRunner(ing, []string{root}, "")
	r.SetDetectorInterval(10 * time.Millisecond)
	r.SetMountPointFunc(mountPoint)
	r.SetIngestGate(gate)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.ReconfigureDetector(ctx, []string{root})
	defer r.StopDetector()
	if !waitFor(t, func() bool { return gate.count(open) == 1 }) {
		t.Fatal("card was never offered")
	}

	// The queued card is then asked twice: by the cancelled batch, which
	// this gate answers (false, nil), and by the restarted detector.
	if !r.Reconfigure(ing, []string{root, extra}, "") {
		t.Fatal("Reconfigure was deferred; the gate should be free during a prompt")
	}
	if !waitFor(t, func() bool { return gate.count(open) == 2 && gate.count(queued) == 2 }) {
		t.Fatalf("interrupted cards not offered again (asked=%d/%d)", gate.count(open), gate.count(queued))
	}
	time.Sleep(50 * time.Millisecond)
	if n := gate.count(declined); n != 1 {
		t.Errorf("declined card offered %d times, want 1", n)
	}
}

// TestCancelledDetectionIsForgottenNotIngested: a detection whose context is
// already cancelled when it gets the gate (no prompt, or one that answered
// without looking at the context) starts no ingest and is offered again.
func TestCancelledDetectionIsForgottenNotIngested(t *testing.T) {
	ing := &recordingIngester{}
	r := NewRunner(ing, nil, "")
	r.detectedVolumes = map[string]bool{"/r/A": true}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	r.TriggerDetectedIngest(ctx, "/r/A")

	if n := ing.callsFor("/r/A"); n != 0 {
		t.Errorf("ingest ran %d times on a cancelled context, want 0", n)
	}
	if r.detectedVolumes["/r/A"] {
		t.Error("card still marked detected; the next detector would not offer it")
	}
}
