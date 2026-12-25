package tray

import (
	"context"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

func TestRedirectHoldWording(t *testing.T) {
	queued := queuedClause(IngestSummary{Queued: 3, QueuedRedirected: 2, QueuedUnreachable: 1})
	if want := "1 queued — server unreachable, uploads automatically, 2 queued — server redirects, correct server.baseUrl to upload"; queued != want {
		t.Errorf("queuedClause = %q, want %q", queued, want)
	}
	s := IngestSummary{Deferred: 2, DeferredRedirected: 2}
	if got := deferredNotice(s, "CARD"); !strings.HasPrefix(got, "2 file(s) from CARD could not be uploaded (server redirects -- correct server.baseUrl) --") {
		t.Errorf("deferredNotice = %q", got)
	}
	if got := ingestHeldClause(s); got != " · 2 held (server redirects, correct server.baseUrl) — import again" {
		t.Errorf("ingestHeldClause = %q", got)
	}
	s.InPlace = true
	if got := deferredNotice(s, "DIR"); !strings.Contains(got, "because of a server redirect (correct server.baseUrl)") {
		t.Errorf("in-place notice = %q", got)
	}

	st := Status{ServerProbe: &ProbeResult{Redirected: true}}
	st.QueueStatus.Counts.AwaitingUpload = 1
	if got := TrayTooltip(st); !strings.HasSuffix(got, " — upload paused (server redirects, correct server.baseUrl)") {
		t.Errorf("TrayTooltip = %q", got)
	}
}

// The card-insert probe's reason is the hold the engine is asked for.
func TestTriggerIngestPassesTheProbeHoldReason(t *testing.T) {
	ing := &holdRecorder{}
	r := NewRunner(ing, []string{"/card"}, "")
	r.SetArchiveProber(func(context.Context, string) (bool, ingest.HoldReason) { return false, ingest.HoldRedirected })
	r.SetUploadMode(true)
	if sum := r.TriggerIngest(context.Background(), "/card"); sum.Err != nil {
		t.Fatalf("Err = %v", sum.Err)
	}
	if ing.hold != ingest.HoldRedirected {
		t.Errorf("hold = %q, want redirected", ing.hold)
	}
}

type holdRecorder struct {
	noOfflineIngester
	hold ingest.HoldReason
}

func (h *holdRecorder) IngestCard(ctx context.Context, _ string) (ingest.CardResult, error) {
	h.hold = ingest.UploadHoldOf(ctx)
	return ingest.CardResult{}, nil
}
