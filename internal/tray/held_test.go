package tray

import "testing"

func TestIngestHeldClause(t *testing.T) {
	if got := ingestHeldClause(IngestSummary{}); got != "" {
		t.Errorf("zero deferred = %q, want empty", got)
	}
	got := ingestHeldClause(IngestSummary{Submitted: 0, Skipped: 75, Failed: 0, Deferred: 2640, DeferredUnreachable: 2640})
	want := " · 2,640 held (server unreachable) — import again"
	if got != want {
		t.Errorf("held clause = %q, want %q", got, want)
	}
	if got := ingestHeldClause(IngestSummary{Deferred: 2, DeferredStorageFull: 2}); got != " · 2 held (server storage full) — import again" {
		t.Errorf("storage-full clause = %q", got)
	}
	if got := ingestHeldClause(IngestSummary{Deferred: 4}); got != " · 4 held (metered connection) — import again" {
		t.Errorf("metered clause = %q", got)
	}
}
