package ingest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// TestRedirectingServerKeepsRowsPending: with server.baseUrl answering a
// redirect, an upload-mode card is queued rather than failed, and a drain
// leaves every row pending without a request reaching the redirect target.
func TestRedirectingServerKeepsRowsPending(t *testing.T) {
	var followed atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		followed.Add(1)
		_, _ = w.Write([]byte(`{"ok":true,"nodeUuid":"n","eventId":1}`))
	}))
	t.Cleanup(target.Close)

	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", strings.Replace(target.URL, "127.0.0.1", "localhost", 1)+r.URL.Path)
				w.WriteHeader(status)
			}))
			t.Cleanup(srv.Close)
			client := branchdam.New(srv.URL, "0123456789abcdef0123456789abcdef") // pragma: allowlist secret

			card, localRoot := t.TempDir(), t.TempDir()
			writeUploadCardFile(t, card, "IMG_0001.JPG", "first bytes", time.Time{})
			store, _ := openUploadQueue(t)
			e := newUploadEngine(client, localRoot)
			e.Queue = store
			e.After = func(time.Duration) <-chan time.Time {
				t.Error("a redirect was waited out; it only clears with a config change")
				c := make(chan time.Time, 1)
				c <- time.Time{}
				return c
			}

			fr := resultByName(t, ingestOne(t, e, card), "IMG_0001.JPG")
			if fr.Err != nil || !fr.Queued {
				t.Fatalf("file = %+v, want queued", fr)
			}

			stats, err := Drain(context.Background(), client, store, "agent-1", nil)
			if err != nil {
				t.Fatalf("Drain: %v", err)
			}
			if stats.HandshakeErr == nil || stats.UploadsDone != 0 || stats.UploadsFailed != 0 {
				t.Errorf("stats = %+v, want a failed handshake and no upload done or failed", stats)
			}
			rows := allRows(t, store)
			if len(rows) != 1 || rows[0].UploadStatus != queue.StatusPending {
				t.Fatalf("rows = %+v, want one pending row", rows)
			}
			if n := followed.Load(); n != 0 {
				t.Errorf("redirect target received %d requests, want 0", n)
			}
		})
	}
}
