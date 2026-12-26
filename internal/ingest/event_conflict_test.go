package ingest

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// An EVENT_UUID_CONFLICT fails the registration and the rebase behind it;
// it is not sent again until a retry, which mints a new event UUID.
func TestDrainFailsARegistrationOnEventUUIDConflict(t *testing.T) {
	var events atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/api/v1/agent/events" {
			events.Add(1)
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"status":409,"code":"EVENT_UUID_CONFLICT","detail":"eventUuid already used by another device"}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	ctx := context.Background()
	store, err := queue.Open(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	const id = "a"
	seedMediaRow(t, store, t.TempDir(), id, []byte("bytes"))
	client := branchdam.New(srv.URL, "key")
	now := time.Now()

	for i := range 2 {
		stats, err := Drain(ctx, client, store, "agent", func() time.Time { return now.Add(time.Duration(i) * time.Hour) })
		if err != nil {
			t.Fatal(err)
		}
		// Only the pass that failed it counts it.
		if want := 1 - i; stats.RegistrationsFailed != want {
			t.Errorf("pass %d: RegistrationsFailed = %d, want %d", i, stats.RegistrationsFailed, want)
		}
	}
	if events.Load() != 1 {
		t.Errorf("events sent = %d, want 1", events.Load())
	}
	row := rowByNode(t, store, id)
	if row.NodeCreatedStatus != queue.StatusFailed || row.RebaseStatus != queue.StatusFailed || !row.Failed() {
		t.Fatalf("row = %+v, want a failed registration and rebase", row)
	}
	if !strings.Contains(row.NodeCreatedLastError, "another device") {
		t.Errorf("reason = %q", row.NodeCreatedLastError)
	}
	// The archive copy is still made.
	if row.ArchiveCopyStatus != queue.StatusDone || !row.Done() {
		t.Errorf("archive copy = %s, done = %v", row.ArchiveCopyStatus, row.Done())
	}
	counts, err := store.Counts(ctx)
	if err != nil || counts.Failed != 1 || counts.Done != 0 {
		t.Errorf("counts = %+v, err = %v", counts, err)
	}

	oldUUID := row.NodeCreatedEventUUID
	n, err := store.ResetFailed(ctx)
	if err != nil || n.Registrations != 1 || n.Rebases != 1 {
		t.Fatalf("reset = %+v, err = %v", n, err)
	}
	row = rowByNode(t, store, id)
	if row.NodeCreatedStatus != queue.StatusPending || row.NodeCreatedEventUUID == oldUUID || row.Failed() {
		t.Errorf("row after retry = %+v", row)
	}
}

// ERR_CHECKSUM_MISMATCH drops the dead upload but keeps the row for another
// attempt, which sends the file in a new one.
func TestDrainTusChecksumMismatchRetries(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	node, _ := queuedTusRow(t, store, localRoot)
	f := newTusFake(t)
	var bad atomic.Bool
	bad.Store(true)
	f.set(func(f *tusFake) {
		f.patchStatus = func(*tusFakeUpload) int {
			if bad.Load() {
				return http.StatusBadRequest
			}
			return 0
		}
		f.patchBody = "ERR_CHECKSUM_MISMATCH: checksum mismatch"
	})
	now := time.Now()
	drainTus(t, f, store, now, 1)
	r := rowByNode(t, store, node)
	if r.UploadStatus != queue.StatusPending || r.UploadResumeURL != "" || r.UploadAttempts != 1 {
		t.Fatalf("row = %+v, want PENDING without a URL and one attempt", r)
	}
	if f.count("DELETE up1") != 1 || f.count("HEAD") != 0 {
		t.Errorf("requests = %v, want a DELETE and no HEAD", f.log)
	}

	bad.Store(false)
	drainTus(t, f, store, now.Add(time.Hour), 1)
	if r := rowByNode(t, store, node); r.UploadStatus != queue.StatusDone || r.ServerNodeUUID != "srv-tus-up2" {
		t.Fatalf("row = %+v", r)
	}
}
