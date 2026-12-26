package tray

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// countingImportClient counts ReportImport calls on the way to the real client.
type countingImportClient struct {
	client *branchdam.Client
	calls  atomic.Int64
}

func (c *countingImportClient) ReportImport(ctx context.Context, runID string, snap branchdam.ImportSnapshot) error {
	c.calls.Add(1)
	return c.client.ReportImport(ctx, runID, snap)
}

func TestImportReporterCapabilityGate(t *testing.T) {
	cases := []struct {
		name      string
		handshake string // "" means no handshake
		wantSent  bool
	}{
		{"before any handshake", "", true},
		{"no capabilities field", `{"ok":true}`, true},
		{"empty list", `{"ok":true,"capabilities":[]}`, true},
		{"listed", `{"ok":true,"capabilities":["upload","imports"]}`, true},
		{"not listed", `{"ok":true,"capabilities":["upload","rebase"]}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var puts atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/agent/imports/") {
					puts.Add(1)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				_, _ = io.WriteString(w, tc.handshake)
			}))
			defer srv.Close()

			client := branchdam.New(srv.URL, "test-api-key-0123456789abcdef")
			if tc.handshake != "" {
				if _, err := client.Handshake(context.Background(), branchdam.HandshakeRequest{AgentID: "a"}); err != nil {
					t.Fatal(err)
				}
			}
			err := client.ReportImport(context.Background(), "run-1", branchdam.ImportSnapshot{State: branchdam.ImportStateRunning})
			if got := errors.Is(err, branchdam.ErrImportsUnsupported); got == tc.wantSent {
				t.Fatalf("ReportImport error = %v, wantSent %v", err, tc.wantSent)
			}
			if got := puts.Load() == 1; got != tc.wantSent {
				t.Fatalf("PUTs = %d, wantSent %v", puts.Load(), tc.wantSent)
			}
			puts.Store(0)

			// One whole run: the start snapshot, then the final one.
			counting := &countingImportClient{client: client}
			rep := newImportReporter(counting, "/media/card", time.Now(), time.Millisecond, 2*time.Second)
			if !waitFor(t, func() bool { return counting.calls.Load() == 1 }) {
				t.Fatal("start snapshot never reported")
			}
			rep.Finish(IngestSummary{})

			want := int64(1)
			if tc.wantSent {
				want = 2
				if !waitFor(t, func() bool { return puts.Load() == want }) {
					t.Fatalf("PUTs = %d, want %d", puts.Load(), want)
				}
			} else {
				// A stopped reporter has nothing to wait on; give a
				// wrongly sent final snapshot time to show up.
				time.Sleep(100 * time.Millisecond)
				if n := puts.Load(); n != 0 {
					t.Fatalf("PUTs = %d, want none", n)
				}
			}
			if n := counting.calls.Load(); n != want {
				t.Fatalf("ReportImport calls = %d, want %d", n, want)
			}
		})
	}
}
