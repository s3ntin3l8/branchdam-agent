package ingest

import (
	"context"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// TestDrainNodeNotFoundIsCapped: NODE_NOT_FOUND is retried (the create event
// may not be applied yet) and ends the rebase only after maxNodeNotFound
// answers in a row. Another failure restarts the count, and so does a retry
// of the failed row.
func TestDrainNodeNotFoundIsCapped(t *testing.T) {
	ctx := context.Background()
	store := openStoreT(t)
	seedMediaRow(t, store, t.TempDir(), "uuid-1", []byte("hello"))

	notFound := &branchdam.HTTPError{StatusCode: 404, Body: `{"title":"Not Found","status":404,"detail":"asset not found","code":"NODE_NOT_FOUND"}`}
	var answer error = notFound
	client := &fakeDrainClient{
		rebase: func(branchdam.RebaseRequest) (*branchdam.RebaseResponse, error) { return nil, answer },
	}

	now := time.Unix(1_800_000_000, 0)
	drain := func() queue.Record {
		t.Helper()
		now = now.Add(backoffCap + time.Second)
		if _, err := Drain(ctx, client, store, "agent-1", fixedNow(now)); err != nil {
			t.Fatal(err)
		}
		rec, _, err := store.ByNodeUUID(ctx, "uuid-1")
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	expectPending := func(passes int) {
		t.Helper()
		for i := range passes {
			if rec := drain(); rec.RebaseStatus != queue.StatusPending {
				t.Fatalf("pass %d: RebaseStatus = %q, want PENDING", i+1, rec.RebaseStatus)
			}
		}
	}

	drain() // submits EVENT_NODE_CREATED; the dwell holds the rebase back
	expectPending(maxNodeNotFound - 1)
	answer = &branchdam.HTTPError{StatusCode: 503}
	expectPending(1)
	answer = notFound
	expectPending(maxNodeNotFound - 1)
	if rec := drain(); rec.RebaseStatus != queue.StatusFailed {
		t.Fatalf("RebaseStatus = %q, want FAILED (last error %q)", rec.RebaseStatus, rec.RebaseLastError)
	}

	if _, err := store.ResetFailed(ctx); err != nil {
		t.Fatal(err)
	}
	expectPending(1)
}
