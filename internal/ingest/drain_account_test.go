package ingest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// A disabled account costs one request per pass and leaves every row as it
// was; the first pass the server accepts again drains as usual.
func TestDrainHoldsTheQueueWhileTheAccountIsDisabled(t *testing.T) {
	var disabled atomic.Bool
	var requests, events atomic.Int64
	disabled.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if disabled.Load() {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"title":"Forbidden","status":403,"code":"ACCOUNT_DISABLED"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/agent/events" {
			events.Add(1)
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"eventId":"evt-1"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	store, err := queue.Open(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	const uuid = "a"
	seedMediaRow(t, store, t.TempDir(), uuid, []byte("bytes"))
	client := branchdam.New(srv.URL, "key")
	now := time.Now()

	for range 3 {
		stats, err := Drain(context.Background(), client, store, "agent", func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
		if !stats.AccountDisabled || stats.HandshakeOK || stats.Remaining != 1 {
			t.Fatalf("stats = %+v, want AccountDisabled with one row remaining", stats)
		}
	}
	if got := requests.Load(); got != 3 {
		t.Errorf("requests = %d, want 3 (one handshake per pass)", got)
	}
	row, found, err := store.ByNodeUUID(context.Background(), uuid)
	if err != nil || !found {
		t.Fatalf("found = %v, err = %v", found, err)
	}
	if row.NodeCreatedAttempts != 0 || row.ArchiveCopyAttempts != 0 || row.ArchiveCopyStatus != queue.StatusPending {
		t.Errorf("row = %+v, want untouched", row)
	}

	disabled.Store(false)
	stats, err := Drain(context.Background(), client, store, "agent", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if stats.AccountDisabled || stats.NodeCreatedSent != 1 || events.Load() != 1 {
		t.Errorf("stats = %+v, events = %d, want the row sent", stats, events.Load())
	}
}

// Disabled between the handshake and a later request: the pass stops without
// counting an attempt.
func TestDrainStopsWhenDisabledMidPass(t *testing.T) {
	store, err := queue.Open(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	dir := t.TempDir()
	const uuid = "a"
	seedMediaRow(t, store, dir, uuid, []byte("one"))
	seedMediaRow(t, store, dir, "b", []byte("two"))
	client := &fakeDrainClient{nodeCreated: func(branchdam.NodeCreatedPayload) (*branchdam.EventResponse, error) {
		return nil, &branchdam.HTTPError{StatusCode: http.StatusForbidden, Body: `{"code":"ACCOUNT_DISABLED"}`}
	}}

	stats, err := Drain(context.Background(), client, store, "agent", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !stats.AccountDisabled || len(client.nodeCreatedCalls) != 1 || stats.ArchiveCopiesDone != 0 {
		t.Fatalf("stats = %+v, calls = %d, want the pass stopped after one", stats, len(client.nodeCreatedCalls))
	}
	row, _, err := store.ByNodeUUID(context.Background(), uuid)
	if err != nil {
		t.Fatal(err)
	}
	if row.NodeCreatedAttempts != 0 {
		t.Errorf("NodeCreatedAttempts = %d, want 0", row.NodeCreatedAttempts)
	}
}

func TestDrainUploadErrorHoldsADisabledAccountRow(t *testing.T) {
	var stats DrainStats
	noMark := func(msg string) { t.Errorf("row marked: %s", msg) }
	err := &branchdam.HTTPError{StatusCode: http.StatusForbidden, Body: `{"code":"ACCOUNT_DISABLED"}`}
	if !handleDrainUploadErr(err, noMark, noMark, &stats) || !stats.AccountDisabled {
		t.Errorf("stats = %+v, want the pass stopped with AccountDisabled", stats)
	}
}
