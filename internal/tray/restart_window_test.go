package tray

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

// heldPrompt confirms every card once answer is closed, ignoring the
// context, so a test decides when a detection goes for the gate.
type heldPrompt struct {
	asked  chan struct{}
	answer chan struct{}
	once   sync.Once
}

func (p *heldPrompt) Confirm(context.Context, string, string) (bool, error) {
	p.once.Do(func() { close(p.asked) })
	<-p.answer
	return true, nil
}

// ctxRecordingIngester hands each call's context to the test and copies
// until released or cancelled.
type ctxRecordingIngester struct {
	started chan context.Context
	release chan struct{}
}

func (c *ctxRecordingIngester) IngestCard(ctx context.Context, _ string) (ingest.CardResult, error) {
	c.started <- ctx
	select {
	case <-c.release:
		return ingest.CardResult{}, nil
	case <-ctx.Done():
		return ingest.CardResult{}, ctx.Err()
	}
}

func (*ctxRecordingIngester) IngestCardOffline(context.Context, string) (ingest.OfflineCardResult, error) {
	return ingest.OfflineCardResult{}, nil
}

// TestReconfigureCannotCancelADetectedImportThatStarted: a detection that
// takes the gate between Reconfigure releasing it and the detector being
// restarted must not start a copy the restart then cancels. Holding
// detectorMu keeps that window open.
func TestReconfigureCannotCancelADetectedImportThatStarted(t *testing.T) {
	root, extra := t.TempDir(), t.TempDir()
	card := filepath.Join(root, "A")
	if err := os.Mkdir(card, 0o755); err != nil {
		t.Fatal(err)
	}
	prompt := &heldPrompt{asked: make(chan struct{}), answer: make(chan struct{})}
	ing := &ctxRecordingIngester{started: make(chan context.Context, 4), release: make(chan struct{})}
	r := NewRunner(ing, []string{root}, "")
	r.SetDetectorInterval(10 * time.Millisecond)
	r.SetMountPointFunc(mountPoint)
	r.SetIngestGate(prompt)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.ReconfigureDetector(ctx, []string{root})
	defer r.StopDetector()

	select {
	case <-prompt.asked:
	case <-time.After(2 * time.Second):
		t.Fatal("card was never offered")
	}

	r.detectorMu.Lock()
	unlock := sync.OnceFunc(r.detectorMu.Unlock)
	defer unlock()
	applied := make(chan bool, 1)
	go func() { applied <- r.Reconfigure(ing, []string{root, extra}, "") }()
	if !waitFor(t, func() bool { return len(r.WatchDirs()) == 2 && !r.ReconfigurePending() }) {
		t.Fatal("Reconfigure did not release the gate")
	}

	// The queued detection now takes the gate inside the window.
	close(prompt.answer)
	var first context.Context
	if !waitFor(t, func() bool {
		select {
		case first = <-ing.started:
			return true
		default:
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		return !r.detectedVolumes[card]
	}) {
		t.Fatal("the queued detection neither started nor was forgotten")
	}
	unlock()

	select {
	case ok := <-applied:
		if !ok {
			t.Fatal("Reconfigure on an idle runner did not apply")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Reconfigure did not return")
	}
	if first == nil {
		select {
		case first = <-ing.started:
		case <-time.After(2 * time.Second):
			t.Fatal("the new detector did not offer the card again")
		}
	}
	if err := first.Err(); err != nil {
		t.Errorf("the detected import's context was cancelled by the restart: %v", err)
	}
	close(ing.release)
}
