package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// The handshake's deleteAction reaches the reporter through a drain pass: the
// dialog offers review, and that answer posts scope review for the listed rows.
func TestHideAndReviewAnswerThroughTheReporter(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var events []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/agent/events" {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			events = append(events, string(body))
			mu.Unlock()
			_, _ = w.Write([]byte(`{"eventId":"e"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"serverVersion":"0.5.0","serverTimeUnix":1,"pendingEventsCount":0,"deleteDefault":"ask","deleteAction":"ask"}`))
	}))
	defer srv.Close()

	store := openTestQueueStore(t)
	root := t.TempDir()
	// An untracked file, so an emptied root does not read as unmounted.
	if err := os.WriteFile(filepath.Join(root, ".keep"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// Neither file is written: both copies are already deleted.
	for _, id := range []string{"u1", "u2"} {
		if err := store.InsertPending(ctx, queue.NewRecord{
			NodeUUID: id, Kind: queue.KindMedia, SourcePath: "/card/" + id, LocalPath: filepath.Join(root, id),
			ArchivePath: "/arch/" + id, FileName: id, SizeBytes: 1,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.MarkNodeCreatedSubmitted(ctx, id, "evt", time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := store.MarkArchiveCopyDone(ctx, id); err != nil {
			t.Fatal(err)
		}
	}

	client := branchdam.New(srv.URL, "test-key")
	defaults := &deleteDefaultHolder{}
	d := &queueDrainer{client: client, store: store, agentID: "agent-01", deleteDefault: defaults}
	if _, err := d.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	r := &localDeleteReporter{client: client, store: store, agentID: "agent-01", defaults: defaults, editRoot: func() string { return root }}
	sweep, err := r.Sweep(ctx)
	if err != nil || !sweep.Ask || !sweep.Review || len(sweep.Awaiting) != 2 {
		t.Fatalf("Sweep = %+v, %v; want to ask about 2 copies and offer review", sweep, err)
	}

	listed := sweep.Awaiting[0]
	if n, err := r.Answer(ctx, []string{listed.RowID}, tray.LocalDeleteReview); err != nil || n != 1 {
		t.Fatalf("Answer = %d, %v; want 1", n, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 1 {
		t.Fatalf("events = %q, want 1", events)
	}
	var env struct {
		Payload string `json:"payload"`
	}
	if err := json.Unmarshal([]byte(events[0]), &env); err != nil {
		t.Fatal(err)
	}
	var got branchdam.NodeDeletedPayload
	if err := json.Unmarshal([]byte(env.Payload), &got); err != nil {
		t.Fatal(err)
	}
	if want := (branchdam.NodeDeletedPayload{NodeUUID: listed.NodeUUID, Scope: branchdam.DeleteScopeReview}); got != want {
		t.Errorf("payload = %+v, want %+v", got, want)
	}
}
