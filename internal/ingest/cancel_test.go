package ingest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// stopOnFirstSubmitClient requests an operator stop from inside the first
// file's registration call -- i.e. while that file is in flight -- and
// records whether the ctx that call ran under was already canceled.
type stopOnFirstSubmitClient struct {
	fakeClient
	stop          context.CancelFunc
	ctxErrAtFirst error
}

func (c *stopOnFirstSubmitClient) PostNodeCreated(ctx context.Context, agentID string, payload branchdam.NodeCreatedPayload) (*branchdam.EventResponse, error) {
	if len(c.calls) == 0 {
		c.stop()
		c.ctxErrAtFirst = ctx.Err()
	}
	return c.fakeClient.PostNodeCreated(ctx, agentID, payload)
}

func (c *stopOnFirstSubmitClient) PostNodeCreatedWithUUID(ctx context.Context, agentID string, payload branchdam.NodeCreatedPayload, eventUUID string) (*branchdam.EventResponse, error) {
	if len(c.calls) == 0 {
		c.stop()
		c.ctxErrAtFirst = ctx.Err()
	}
	return c.fakeClient.PostNodeCreatedWithUUID(ctx, agentID, payload, eventUUID)
}

// writeNumberedCard creates cardRoot with n small JPEGs, IMG_0001.jpg onward.
func writeNumberedCard(t *testing.T, cardRoot string, n int) {
	t.Helper()
	if err := os.MkdirAll(cardRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		name := filepath.Join(cardRoot, fmt.Sprintf("IMG_%04d.jpg", i))
		if err := os.WriteFile(name, []byte(fmt.Sprintf("photo-%d", i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestIngestCardStopsAtFileBoundary pins the operator-stop contract: the
// master in flight is copied and registered under a live ctx, its sidecar
// is copied, and the result stops there with an error wrapping ErrCanceled.
func TestIngestCardStopsAtFileBoundary(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	writeUploadCardFile(t, cardRoot, "A.MP4", "video A", time.Time{})
	writeUploadCardFile(t, cardRoot, "A.MP4.xmp", "metadata A", time.Time{})
	writeUploadCardFile(t, cardRoot, "A.AAC", "audio A", time.Time{})
	writeUploadCardFile(t, cardRoot, "B.MP4", "video B", time.Time{})

	ctx, stop := WithFileBoundaryCancel(context.Background())
	defer stop()
	client := &stopOnFirstSubmitClient{stop: stop}
	e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))

	res, err := e.IngestCard(ctx, cardRoot)
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("IngestCard err = %v, want it to wrap ErrCanceled", err)
	}
	if client.ctxErrAtFirst != nil {
		t.Errorf("in-flight file's registration ran under a canceled ctx (%v); an operator stop must let it finish", client.ctxErrAtFirst)
	}
	if len(res.Files) != 2 {
		t.Fatalf("partial result has %d files, want the in-flight master and its sidecar", len(res.Files))
	}
	if res.Files[0].Err != nil || res.Files[0].EventID == "" {
		t.Errorf("in-flight file = %+v, want it registered without error", res.Files[0])
	}
	if sidecar := res.Files[1]; filepath.Base(sidecar.SourcePath) != "A.MP4.xmp" || sidecar.Err != nil {
		t.Errorf("second file = %+v, want A.MP4.xmp copied", sidecar)
	}
	for _, root := range []string{"local", "archive"} {
		if got, err := os.ReadFile(filepath.Join(dir, root, "A.MP4.xmp")); string(got) != "metadata A" || err != nil {
			t.Errorf("%s A.MP4.xmp = %q, %v", root, got, err)
		}
	}
	if len(client.calls) != 1 {
		t.Errorf("got %d registrations, want 1 -- no file after the stop may be processed", len(client.calls))
	}
	for _, name := range []string{"A.AAC", "B.MP4"} {
		if _, statErr := os.Stat(filepath.Join(dir, "local", name)); !os.IsNotExist(statErr) {
			t.Errorf("%s was copied after the stop (stat err %v)", name, statErr)
		}
	}
}

// TestIngestCardWithoutStopIngestsEverything guards the default: the stop
// value is inert until its cancel func is called.
func TestIngestCardWithoutStopIngestsEverything(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	writeNumberedCard(t, cardRoot, 3)

	ctx, stop := WithFileBoundaryCancel(context.Background())
	defer stop()
	client := &fakeClient{}
	e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))
	res, err := e.IngestCard(ctx, cardRoot)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	if len(res.Files) != 3 || len(client.calls) != 3 {
		t.Fatalf("got %d files / %d registrations, want 3 / 3", len(res.Files), len(client.calls))
	}
}

// TestIngestCardParentCancelStopsWalk covers a shutdown: a canceled parent
// ctx ends the walk before the first entry and still returns a (here
// empty) partial result with an error wrapping context.Canceled, rather
// than a hard walk failure.
func TestIngestCardParentCancelStopsWalk(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	writeNumberedCard(t, cardRoot, 2)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := &fakeClient{}
	e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))
	res, err := e.IngestCard(ctx, cardRoot)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want it to wrap context.Canceled", err)
	}
	if errors.Is(err, ErrCanceled) {
		t.Errorf("a shutdown must not be reported as an operator stop: %v", err)
	}
	if len(res.Files) != 0 || len(client.calls) != 0 {
		t.Errorf("got %d files / %d registrations after a pre-canceled ctx, want none", len(res.Files), len(client.calls))
	}
}

// TestIngestCardOfflineStopsAtFileBoundary is the offline twin of
// TestIngestCardStopsAtFileBoundary: the walk queues the in-flight master
// and its sidecar before stopping.
func TestIngestCardOfflineStopsAtFileBoundary(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	writeUploadCardFile(t, cardRoot, "A.MP4", "video A", time.Time{})
	sidecarPath := writeUploadCardFile(t, cardRoot, "A.SRT", "telemetry A", time.Time{})
	writeUploadCardFile(t, cardRoot, "B.MP4", "video B", time.Time{})

	store := openStoreT(t)
	ctx, stop := WithFileBoundaryCancel(context.Background())
	defer stop()
	e := newOfflineTestEngine(t, failingClient{}, filepath.Join(dir, "archive-unreachable"), filepath.Join(dir, "local"), "/tier0", store)
	var nodeID int
	e.NewNodeUUID = func() (string, error) {
		nodeID++
		return fmt.Sprintf("0000000-fake-uuid-%d", nodeID), nil
	}
	var seen int
	e.Progress = func(ev ProgressEvent) {
		if seen == 0 {
			stop()
		}
		seen++
	}

	res, err := e.IngestCardOffline(ctx, cardRoot)
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("IngestCardOffline err = %v, want it to wrap ErrCanceled", err)
	}
	if len(res.Files) != 2 {
		t.Fatalf("partial result has %d files, want the in-flight master and its sidecar", len(res.Files))
	}
	for _, fr := range res.Files {
		if fr.Err != nil {
			t.Errorf("%s failed: %v", fr.SourcePath, fr.Err)
		}
	}
	rows, err := store.All(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || filepath.Base(rows[0].SourcePath) != "A.MP4" || rows[1].SourcePath != sidecarPath || rows[1].Kind != queue.KindSidecar {
		t.Errorf("queue has %+v, want A.MP4 followed by its A.SRT sidecar", rows)
	}
}
