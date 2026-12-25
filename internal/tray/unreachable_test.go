package tray

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// noOfflineIngester is a real upload-mode engine whose IngestCardOffline
// must never run.
type noOfflineIngester struct {
	*ingest.Engine
	offline int
}

func (n *noOfflineIngester) IngestCardOffline(context.Context, string) (ingest.OfflineCardResult, error) {
	n.offline++
	return ingest.OfflineCardResult{}, nil
}

// TestTriggerIngestUploadModeServerUnreachableQueuesEveryFile: upload mode,
// a failing server probe (Hello), a queue and no Tier-0 root. The card is
// ingested through IngestCard with an unreachable hold: every file ends
// Queued with an UPLOAD row and a verified local copy, nothing is uploaded
// (the engine has no uploader), IngestCardOffline never runs, and the
// summary is OK -- the card may be ejected.
func TestTriggerIngestUploadModeServerUnreachableQueuesEveryFile(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	for name, body := range map[string]string{"IMG_0001.JPG": "one", "IMG_0002.JPG": "two", "IMG_0002.xmp": "<xmp/>"} {
		if err := os.MkdirAll(card, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(card, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	store, err := queue.Open(filepath.Join(dir, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	e := ingest.NewEngine(nil, "agent-1", config.IngestConfig{
		LocalEditRoot: localRoot,
		UploadStream:  new(true),
		PathTemplate:  "2026/{original_name}",
	}, nil)
	e.Exiftool = &ingest.Exiftool{}
	e.Uploader = nil // any upload attempt would fail the file
	e.Queue = store
	ing := &noOfflineIngester{Engine: e}

	r := NewRunner(ing, []string{dir}, localRoot)
	r.SetArchiveProber(func(context.Context, string) (bool, ingest.HoldReason) { return false, "" })
	r.SetUploadMode(true)
	r.SetOfflineFallback(false)
	r.SetQueueDeps(&fakeQueueReader{}, nil, nil)
	var notes []string
	r.SetNotifier(func(_, msg string) { notes = append(notes, msg) })

	sum := r.TriggerIngest(context.Background(), card)
	if sum.Err != nil {
		t.Fatalf("Err = %v", sum.Err)
	}
	if ing.offline != 0 {
		t.Fatalf("IngestCardOffline ran %d time(s)", ing.offline)
	}
	if sum.Queued != 3 || sum.QueuedUnreachable != 3 || sum.Failed != 0 || sum.Deferred != 0 || sum.Offline {
		t.Fatalf("summary = %+v, want 3 queued as unreachable", sum)
	}
	if !sum.OK() {
		t.Error("OK() = false, want the card ejectable")
	}
	rows, err := store.All(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	for _, row := range rows {
		if row.Origin != queue.OriginUpload || row.UploadStatus != queue.StatusPending {
			t.Errorf("row = %+v, want a pending UPLOAD row", row)
		}
		if _, err := os.Stat(row.LocalPath); err != nil {
			t.Errorf("local copy %s: %v", row.LocalPath, err)
		}
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "3 queued — server unreachable, uploads automatically") {
		t.Errorf("notifications = %q", notes)
	}
}

func TestQueuedClausePerReason(t *testing.T) {
	got := queuedClause(IngestSummary{Queued: 5, QueuedUnreachable: 3})
	want := "3 queued — server unreachable, uploads automatically, 2 queued for upload on an unmetered connection"
	if got != want {
		t.Errorf("queuedClause = %q, want %q", got, want)
	}
	if got := queuedClause(IngestSummary{Queued: 2}); got != "2 queued for upload on an unmetered connection" {
		t.Errorf("metered-only queuedClause = %q", got)
	}
}

func TestTrayTooltipServerUnreachableSuffix(t *testing.T) {
	st := Status{ServerProbe: &ProbeResult{OK: false}}
	st.QueueStatus.Counts.AwaitingUpload = 2
	if got := TrayTooltip(st); !strings.HasSuffix(got, " — upload paused (server unreachable)") {
		t.Errorf("TrayTooltip = %q", got)
	}
	st.ServerProbe.OK = true
	if got := TrayTooltip(st); strings.Contains(got, "server unreachable") {
		t.Errorf("TrayTooltip = %q with a reachable server", got)
	}
}
