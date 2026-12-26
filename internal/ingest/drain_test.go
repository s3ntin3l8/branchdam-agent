package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// fakeDrainClient is a scriptable drainClient: each method consults a
// caller-supplied function so a test can simulate any combination of
// success/transient-failure/fatal-failure across the three calls Drain
// makes.
type fakeDrainClient struct {
	handshakeFn func() (*branchdam.HandshakeResponse, error)
	nodeCreated func(payload branchdam.NodeCreatedPayload) (*branchdam.EventResponse, error)
	rebase      func(req branchdam.RebaseRequest) (*branchdam.RebaseResponse, error)

	nodeCreatedCalls     []branchdam.NodeCreatedPayload
	nodeCreatedUUIDCalls []string
	rebaseCalls          []branchdam.RebaseRequest
}

func (f *fakeDrainClient) Handshake(context.Context, branchdam.HandshakeRequest) (*branchdam.HandshakeResponse, error) {
	if f.handshakeFn != nil {
		return f.handshakeFn()
	}
	return &branchdam.HandshakeResponse{OK: true, ServerVersion: "test"}, nil
}

func (f *fakeDrainClient) PostNodeCreated(_ context.Context, _ string, payload branchdam.NodeCreatedPayload) (*branchdam.EventResponse, error) {
	f.nodeCreatedCalls = append(f.nodeCreatedCalls, payload)
	if f.nodeCreated != nil {
		return f.nodeCreated(payload)
	}
	return &branchdam.EventResponse{EventID: "evt-" + payload.NodeUUID}, nil
}

func (f *fakeDrainClient) PostNodeCreatedWithUUID(ctx context.Context, agentID string, payload branchdam.NodeCreatedPayload, eventUUID string) (*branchdam.EventResponse, error) {
	f.nodeCreatedUUIDCalls = append(f.nodeCreatedUUIDCalls, eventUUID)
	return f.PostNodeCreated(ctx, agentID, payload)
}

func (f *fakeDrainClient) Rebase(_ context.Context, req branchdam.RebaseRequest) (*branchdam.RebaseResponse, error) {
	f.rebaseCalls = append(f.rebaseCalls, req)
	if f.rebase != nil {
		return f.rebase(req)
	}
	return &branchdam.RebaseResponse{NodeUUID: req.NodeUUID, Status: "REBASED"}, nil
}

// seedMediaRow writes localContent to a fresh local file, inserts a MEDIA
// queue row pointing at it (and at a not-yet-existing archivePath), and
// returns the row's NodeUUID plus its full hash. Bypasses
// Engine.ingestFileOffline entirely so Drain's own behavior can be tested
// in isolation from the ingest-time code path.
func seedMediaRow(t *testing.T, store *queue.Store, dir, nodeUUID string, localContent []byte) (fullHash string) {
	t.Helper()
	localPath := filepath.Join(dir, "local", nodeUUID+".bin")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localPath, localContent, 0o644); err != nil {
		t.Fatal(err)
	}
	fullHash = blake3Hex(t, localPath)
	archivePath := filepath.Join(dir, "archive", nodeUUID+".bin")

	payload := branchdam.NodeCreatedPayload{
		NodeUUID: nodeUUID,
		FilePath: "/storage/staging/agent-1/" + nodeUUID + ".bin",
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}

	rec := queue.NewRecord{
		NodeUUID:               nodeUUID,
		Kind:                   queue.KindMedia,
		SourcePath:             "/card/" + nodeUUID + ".bin",
		LocalPath:              localPath,
		ArchivePath:            archivePath,
		ArchiveContainerPath:   "/storage/archive/" + nodeUUID + ".bin",
		Tier0ContainerPath:     payload.FilePath,
		FileName:               nodeUUID + ".bin",
		FileExt:                "bin",
		SizeBytes:              int64(len(localContent)),
		MtimeUnix:              1700000000,
		FullHash:               fullHash,
		FastHash:               "0123456789abcdef",
		NodeCreatedPayloadJSON: string(payloadJSON),
	}
	if err := store.InsertPending(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	return fullHash
}

func fixedNow(t time.Time) func() time.Time {
	return func() time.Time { return t }
}

func TestDrainSubmitsNodeCreatedAndCopiesArchiveButWithholdsRebaseUntilDwell(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	seedMediaRow(t, store, dir, "uuid-dwell", []byte("hello"))

	client := &fakeDrainClient{}
	t0 := time.Unix(1_800_000_000, 0)

	stats, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0))
	if err != nil {
		t.Fatal(err)
	}
	if stats.NodeCreatedSent != 1 {
		t.Errorf("NodeCreatedSent = %d, want 1", stats.NodeCreatedSent)
	}
	if stats.ArchiveCopiesDone != 1 {
		t.Errorf("ArchiveCopiesDone = %d, want 1", stats.ArchiveCopiesDone)
	}
	if stats.RebasesDone != 0 {
		t.Errorf("RebasesDone = %d, want 0 (dwell not yet elapsed)", stats.RebasesDone)
	}
	if len(client.rebaseCalls) != 0 {
		t.Errorf("expected zero Rebase calls before MinRebaseDwell elapses, got %d", len(client.rebaseCalls))
	}
	if stats.Remaining != 1 {
		t.Errorf("Remaining = %d, want 1", stats.Remaining)
	}

	// A second pass immediately after (dwell still not elapsed) must not
	// call Rebase, and must not resubmit an already-SUBMITTED node_created.
	stats2, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(time.Second)))
	if err != nil {
		t.Fatal(err)
	}
	if stats2.NodeCreatedSent != 0 {
		t.Errorf("second pass NodeCreatedSent = %d, want 0 (already SUBMITTED)", stats2.NodeCreatedSent)
	}
	if len(client.nodeCreatedCalls) != 1 {
		t.Errorf("expected exactly one PostNodeCreated call total, got %d", len(client.nodeCreatedCalls))
	}
	if len(client.rebaseCalls) != 0 {
		t.Errorf("still expected zero Rebase calls, got %d", len(client.rebaseCalls))
	}

	// A third pass after MinRebaseDwell has elapsed must call Rebase and
	// complete the row.
	stats3, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(MinRebaseDwell+time.Second)))
	if err != nil {
		t.Fatal(err)
	}
	if stats3.RebasesDone != 1 {
		t.Errorf("RebasesDone = %d, want 1", stats3.RebasesDone)
	}
	if stats3.Remaining != 0 {
		t.Errorf("Remaining = %d, want 0", stats3.Remaining)
	}
	if len(client.rebaseCalls) != 1 {
		t.Fatalf("expected exactly one Rebase call, got %d", len(client.rebaseCalls))
	}
	if client.rebaseCalls[0].TargetPath != "/storage/archive/uuid-dwell.bin" {
		t.Errorf("Rebase targetPath = %q, want the final Tier-3 container path", client.rebaseCalls[0].TargetPath)
	}
}

func TestDrainClassifiesFatalRebaseErrorAsTerminal(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	seedMediaRow(t, store, dir, "uuid-archived", []byte("hello"))

	client := &fakeDrainClient{
		rebase: func(branchdam.RebaseRequest) (*branchdam.RebaseResponse, error) {
			// handleAgentRebase's refusal for an ARCHIVED node: a Huma
			// problem document, 404 "asset not found".
			return nil, &branchdam.HTTPError{StatusCode: 404, Body: `{"title":"Not Found","status":404,"detail":"asset not found"}`}
		},
	}
	t0 := time.Unix(1_800_000_000, 0)

	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0)); err != nil {
		t.Fatal(err)
	}
	stats, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(MinRebaseDwell+time.Second)))
	if err != nil {
		t.Fatal(err)
	}
	if stats.RebasesFailed != 1 {
		t.Errorf("RebasesFailed = %d, want 1", stats.RebasesFailed)
	}

	rec, ok, err := store.ByNodeUUID(context.Background(), "uuid-archived")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if rec.RebaseStatus != queue.StatusFailed {
		t.Errorf("RebaseStatus = %q, want FAILED", rec.RebaseStatus)
	}

	// A further pass, well past the dwell, must not retry a FAILED row.
	rebaseCallsBefore := len(client.rebaseCalls)
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if len(client.rebaseCalls) != rebaseCallsBefore {
		t.Error("expected no further Rebase attempts on an already-FAILED row")
	}
}

func TestDrainRetriesTransientRebaseError(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	seedMediaRow(t, store, dir, "uuid-transient", []byte("hello"))

	attempt := 0
	client := &fakeDrainClient{
		rebase: func(branchdam.RebaseRequest) (*branchdam.RebaseResponse, error) {
			attempt++
			if attempt == 1 {
				return nil, &branchdam.HTTPError{StatusCode: 500, Body: "internal server error"}
			}
			return &branchdam.RebaseResponse{Status: "REBASED"}, nil
		},
	}
	t0 := time.Unix(1_800_000_000, 0)
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0)); err != nil {
		t.Fatal(err)
	}

	afterDwell := t0.Add(MinRebaseDwell + time.Second)
	stats, err := Drain(context.Background(), client, store, "agent-1", fixedNow(afterDwell))
	if err != nil {
		t.Fatal(err)
	}
	if stats.RebasesDone != 0 || stats.RebasesFailed != 0 {
		t.Errorf("expected transient failure to leave row retryable, got %+v", stats)
	}
	rec, _, err := store.ByNodeUUID(context.Background(), "uuid-transient")
	if err != nil {
		t.Fatal(err)
	}
	if rec.RebaseStatus != queue.StatusPending {
		t.Errorf("RebaseStatus = %q, want PENDING after a transient failure", rec.RebaseStatus)
	}
	if rec.RebaseAttempts != 1 {
		t.Errorf("RebaseAttempts = %d, want 1", rec.RebaseAttempts)
	}

	// Immediately retrying must respect the backoff and NOT call Rebase
	// again yet.
	callsBefore := len(client.rebaseCalls)
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(afterDwell.Add(time.Millisecond))); err != nil {
		t.Fatal(err)
	}
	if len(client.rebaseCalls) != callsBefore {
		t.Error("expected backoff to withhold the retry immediately after a transient failure")
	}

	// After the backoff window, the retry succeeds.
	stats2, err := Drain(context.Background(), client, store, "agent-1", fixedNow(afterDwell.Add(backoffCap)))
	if err != nil {
		t.Fatal(err)
	}
	if stats2.RebasesDone != 1 {
		t.Errorf("RebasesDone = %d, want 1 after backoff elapses", stats2.RebasesDone)
	}
}

// TestDrainAuthAndServerErrorsLeaveRebasePending: a rejected key, a server
// whose agent auth is misconfigured, a timeout or a rate limit says nothing
// permanent about the row. Each must leave the rebase PENDING with one
// recorded attempt and a backoff, never FAILED (which Drain never retries).
func TestDrainAuthAndServerErrorsLeaveRebasePending(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"401 invalid key", &branchdam.HTTPError{StatusCode: 401, Body: "invalid or missing X-API-Key"}},
		{"401 bad signature", &branchdam.HTTPError{StatusCode: 401, Body: "invalid or missing signature"}},
		{"403 forbidden", &branchdam.HTTPError{StatusCode: 403, Body: `{"title":"Forbidden","status":403,"detail":"agent machine principal required"}`}},
		{"503 auth not configured", &branchdam.HTTPError{StatusCode: 503, Body: "agent authentication is not configured"}},
		{"408 timeout", &branchdam.HTTPError{StatusCode: 408, Body: "request timeout"}},
		{"429 rate limited", &branchdam.HTTPError{StatusCode: 429, Body: "too many requests"}},
		{"404 route missing", &branchdam.HTTPError{StatusCode: 404, Body: "404 page not found"}},
		{"400 tier-3 file not visible yet", &branchdam.HTTPError{StatusCode: 400, Body: `{"title":"Bad Request","status":400,"detail":"rebase to read-only tier TIER3_MASTER_ARCHIVE refused for path \"/a\": no file exists there yet"}`}},
		{"transport error", fmt.Errorf("branchdam: request /api/v1/agent/rebase: %w", context.DeadlineExceeded)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := openStoreT(t)
			seedMediaRow(t, store, dir, "uuid-1", []byte("hello"))
			client := &fakeDrainClient{
				rebase: func(branchdam.RebaseRequest) (*branchdam.RebaseResponse, error) { return nil, tc.err },
			}
			t0 := time.Unix(1_800_000_000, 0)
			if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0)); err != nil {
				t.Fatal(err)
			}
			afterDwell := t0.Add(MinRebaseDwell + time.Second)
			stats, err := Drain(context.Background(), client, store, "agent-1", fixedNow(afterDwell))
			if err != nil {
				t.Fatal(err)
			}
			if len(client.rebaseCalls) != 1 {
				t.Fatalf("rebase calls = %d, want 1", len(client.rebaseCalls))
			}
			if stats.RebasesFailed != 0 {
				t.Errorf("RebasesFailed = %d, want 0", stats.RebasesFailed)
			}
			rec, _, err := store.ByNodeUUID(context.Background(), "uuid-1")
			if err != nil {
				t.Fatal(err)
			}
			if rec.RebaseStatus != queue.StatusPending {
				t.Errorf("RebaseStatus = %q, want PENDING", rec.RebaseStatus)
			}
			if rec.RebaseAttempts != 1 {
				t.Errorf("RebaseAttempts = %d, want 1", rec.RebaseAttempts)
			}
			if want := backoffFor(1, afterDwell).Unix(); rec.RebaseNextAttemptUnix != want {
				t.Errorf("RebaseNextAttemptUnix = %d, want %d (backoff)", rec.RebaseNextAttemptUnix, want)
			}
			if stats.Remaining != 1 {
				t.Errorf("Remaining = %d, want 1", stats.Remaining)
			}
		})
	}
}

// TestDrainPathRefusalFailsRebaseForGood: a target path the server will
// never accept is recorded FAILED on the first refusal and not sent again.
func TestDrainPathRefusalFailsRebaseForGood(t *testing.T) {
	cases := []struct {
		code   string
		status int
	}{
		{branchdam.CodePathReserved, 400},
		{branchdam.CodePathConflict, 409},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			dir := t.TempDir()
			store := openStoreT(t)
			seedMediaRow(t, store, dir, "uuid-path", []byte("hello"))
			client := &fakeDrainClient{
				rebase: func(branchdam.RebaseRequest) (*branchdam.RebaseResponse, error) {
					return nil, &branchdam.HTTPError{StatusCode: tc.status, Body: fmt.Sprintf(`{"status":%d,"code":%q}`, tc.status, tc.code)}
				},
			}
			t0 := time.Unix(1_800_000_000, 0)
			ctx := context.Background()
			if _, err := Drain(ctx, client, store, "agent-1", fixedNow(t0)); err != nil {
				t.Fatal(err)
			}
			stats, err := Drain(ctx, client, store, "agent-1", fixedNow(t0.Add(MinRebaseDwell+time.Second)))
			if err != nil {
				t.Fatal(err)
			}
			if stats.RebasesFailed != 1 || stats.Remaining != 0 {
				t.Errorf("stats = %+v, want one failed rebase and nothing remaining", stats)
			}
			rec, ok, err := store.ByNodeUUID(ctx, "uuid-path")
			if err != nil || !ok {
				t.Fatalf("ok=%v err=%v", ok, err)
			}
			if rec.RebaseStatus != queue.StatusFailed {
				t.Errorf("RebaseStatus = %q, want FAILED", rec.RebaseStatus)
			}
			if _, err := Drain(ctx, client, store, "agent-1", fixedNow(t0.Add(time.Hour))); err != nil {
				t.Fatal(err)
			}
			if len(client.rebaseCalls) != 1 {
				t.Errorf("rebase calls = %d, want 1", len(client.rebaseCalls))
			}
		})
	}
}

// TestDrainRetriesRebaseAfterResetFailed: a row FAILED by a fatal rebase
// error is picked up again once ResetFailed puts it back to PENDING, and
// completes when the server now accepts it.
func TestDrainRetriesRebaseAfterResetFailed(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	seedMediaRow(t, store, dir, "uuid-reset", []byte("hello"))

	refuse := true
	client := &fakeDrainClient{
		rebase: func(req branchdam.RebaseRequest) (*branchdam.RebaseResponse, error) {
			if refuse {
				return nil, &branchdam.HTTPError{StatusCode: 409, Body: `{"title":"Conflict","status":409,"detail":"node already has a different fullHash"}`}
			}
			return &branchdam.RebaseResponse{NodeUUID: req.NodeUUID, Status: "REBASED"}, nil
		},
	}
	t0 := time.Unix(1_800_000_000, 0)
	ctx := context.Background()
	if _, err := Drain(ctx, client, store, "agent-1", fixedNow(t0)); err != nil {
		t.Fatal(err)
	}
	if stats, err := Drain(ctx, client, store, "agent-1", fixedNow(t0.Add(MinRebaseDwell+time.Second))); err != nil || stats.RebasesFailed != 1 {
		t.Fatalf("stats=%+v err=%v, want one FAILED rebase", stats, err)
	}

	n, err := store.ResetFailed(ctx)
	if err != nil || n != (queue.ResetCounts{Rebases: 1}) {
		t.Fatalf("ResetFailed = %+v, %v; want 1 rebase, nil", n, err)
	}
	refuse = false
	stats, err := Drain(ctx, client, store, "agent-1", fixedNow(t0.Add(MinRebaseDwell+2*time.Second)))
	if err != nil {
		t.Fatal(err)
	}
	if stats.RebasesDone != 1 || stats.Remaining != 0 {
		t.Errorf("stats = %+v, want the reset row rebased", stats)
	}
}

// TestDrainRetriesArchiveCopyAfterResetFailed: an archive copy FAILED
// because a different file occupied the archive path is retried once
// ResetFailed puts it back to PENDING -- after the operator moved the
// conflicting file aside, the next pass copies, verifies and (past the
// dwell) rebases the row.
func TestDrainRetriesArchiveCopyAfterResetFailed(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	seedMediaRow(t, store, dir, "uuid-copy", []byte("hello"))
	archivePath := filepath.Join(dir, "archive", "uuid-copy.bin")
	if err := os.MkdirAll(filepath.Dir(archivePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archivePath, []byte("someone else's master"), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &fakeDrainClient{}
	t0 := time.Unix(1_800_000_000, 0)
	ctx := context.Background()
	stats, err := Drain(ctx, client, store, "agent-1", fixedNow(t0))
	if err != nil {
		t.Fatal(err)
	}
	if stats.ArchiveCopiesFailed != 1 {
		t.Fatalf("ArchiveCopiesFailed = %d, want 1 (conflicting file at the archive path)", stats.ArchiveCopiesFailed)
	}
	if rec, _, _ := store.ByNodeUUID(ctx, "uuid-copy"); rec.ArchiveCopyStatus != queue.StatusFailed {
		t.Fatalf("ArchiveCopyStatus = %q, want FAILED", rec.ArchiveCopyStatus)
	}

	// The operator moves the conflicting file aside, then resets.
	if err := os.Rename(archivePath, archivePath+".moved"); err != nil {
		t.Fatal(err)
	}
	n, err := store.ResetFailed(ctx)
	if err != nil || n != (queue.ResetCounts{ArchiveCopies: 1}) {
		t.Fatalf("ResetFailed = %+v, %v; want 1 archive copy, nil", n, err)
	}

	stats, err = Drain(ctx, client, store, "agent-1", fixedNow(t0.Add(time.Second)))
	if err != nil {
		t.Fatal(err)
	}
	if stats.ArchiveCopiesDone != 1 {
		t.Errorf("ArchiveCopiesDone = %d, want 1 after reset", stats.ArchiveCopiesDone)
	}
	if got, err := os.ReadFile(archivePath); err != nil || string(got) != "hello" {
		t.Errorf("archive file = %q, %v; want the row's own bytes", got, err)
	}
	stats, err = Drain(ctx, client, store, "agent-1", fixedNow(t0.Add(MinRebaseDwell+2*time.Second)))
	if err != nil {
		t.Fatal(err)
	}
	if stats.RebasesDone != 1 || stats.Remaining != 0 {
		t.Errorf("stats = %+v, want the row rebased and finished", stats)
	}
}

func TestDrainNodeCreatedTransientFailureRetriesWithBackoff(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	seedMediaRow(t, store, dir, "uuid-nc-retry", []byte("hello"))

	fail := true
	client := &fakeDrainClient{
		nodeCreated: func(branchdam.NodeCreatedPayload) (*branchdam.EventResponse, error) {
			if fail {
				return nil, fmt.Errorf("connection refused")
			}
			return &branchdam.EventResponse{EventID: "evt-later"}, nil
		},
	}
	t0 := time.Unix(1_800_000_000, 0)
	stats, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0))
	if err != nil {
		t.Fatal(err)
	}
	if stats.NodeCreatedSent != 0 {
		t.Errorf("NodeCreatedSent = %d, want 0", stats.NodeCreatedSent)
	}
	rec, _, err := store.ByNodeUUID(context.Background(), "uuid-nc-retry")
	if err != nil {
		t.Fatal(err)
	}
	if rec.NodeCreatedAttempts != 1 || rec.NodeCreatedStatus != queue.StatusPending {
		t.Errorf("unexpected state after a failed attempt: %+v", rec)
	}

	// Immediately retrying is withheld by backoff.
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(time.Millisecond))); err != nil {
		t.Fatal(err)
	}
	if len(client.nodeCreatedCalls) != 1 {
		t.Error("expected backoff to withhold an immediate retry")
	}

	fail = false
	stats2, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(backoffCap)))
	if err != nil {
		t.Fatal(err)
	}
	if stats2.NodeCreatedSent != 1 {
		t.Errorf("NodeCreatedSent = %d, want 1 once the backoff window elapses and the call succeeds", stats2.NodeCreatedSent)
	}
}

func TestDrainSidecarRowNeverReachesRebasePhase(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	ctx := context.Background()

	localPath := filepath.Join(dir, "local", "sidecar.xmp")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localPath, []byte("<xmp/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	fullHash := blake3Hex(t, localPath)

	rec := queue.NewRecord{
		NodeUUID:             "uuid-sidecar-drain",
		Kind:                 queue.KindSidecar,
		SourcePath:           "/card/sidecar.xmp",
		LocalPath:            localPath,
		ArchivePath:          filepath.Join(dir, "archive", "sidecar.xmp"),
		ArchiveContainerPath: "/storage/archive/sidecar.xmp",
		FileName:             "sidecar.xmp",
		FileExt:              "xmp",
		SizeBytes:            6,
		MtimeUnix:            1700000000,
		FullHash:             fullHash,
		FastHash:             "0123456789abcdef",
	}
	if err := store.InsertPending(ctx, rec); err != nil {
		t.Fatal(err)
	}

	client := &fakeDrainClient{}
	t0 := time.Unix(1_800_000_000, 0)
	stats, err := Drain(ctx, client, store, "agent-1", fixedNow(t0.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	if stats.ArchiveCopiesDone != 1 {
		t.Errorf("ArchiveCopiesDone = %d, want 1", stats.ArchiveCopiesDone)
	}
	if len(client.nodeCreatedCalls) != 0 || len(client.rebaseCalls) != 0 {
		t.Errorf("a SIDECAR row must never trigger node_created or rebase: nodeCreated=%d rebase=%d", len(client.nodeCreatedCalls), len(client.rebaseCalls))
	}
	if stats.Remaining != 0 {
		t.Errorf("Remaining = %d, want 0 (archive_copy DONE is sufficient for a SIDECAR row)", stats.Remaining)
	}
}

func TestDrainHandshakeFailureDoesNotAbortPass(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	seedMediaRow(t, store, dir, "uuid-hs", []byte("hello"))

	client := &fakeDrainClient{
		handshakeFn: func() (*branchdam.HandshakeResponse, error) {
			return nil, fmt.Errorf("connection refused")
		},
	}
	stats, err := Drain(context.Background(), client, store, "agent-1", fixedNow(time.Unix(1_800_000_000, 0)))
	if err != nil {
		t.Fatal(err)
	}
	if stats.HandshakeErr == nil {
		t.Error("expected HandshakeErr to be set")
	}
	if stats.NodeCreatedSent != 1 || stats.ArchiveCopiesDone != 1 {
		t.Errorf("expected the rest of the pass to proceed despite a handshake failure, got %+v", stats)
	}
}

// TestBackoffFor pins the exponential backoff curve directly: attempts < 1
// clamps to 1 (backoffBase), doubling each attempt thereafter, capped at
// backoffCap. Everything else in this file exercises backoffFor only
// indirectly through Drain's retry paths.
func TestBackoffFor(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cases := []struct {
		attempts int
		want     time.Duration
	}{
		{0, backoffBase}, // clamps to attempts=1
		{1, backoffBase}, // 2s
		{2, 4 * time.Second},
		{3, 8 * time.Second},
		{5, 32 * time.Second},
		{20, backoffCap}, // capped well before 20 doublings
	}
	for _, tc := range cases {
		got := backoffFor(tc.attempts, now)
		want := now.Add(tc.want)
		if !got.Equal(want) {
			t.Errorf("backoffFor(%d) = %v, want %v (delay %v)", tc.attempts, got, want, tc.want)
		}
	}
}

// --- F-28: backoff round-trip tests ---

// TestF28NodeCreatedBackoffRoundTrip proves the full cycle: a failed
// node_created attempt writes a next_attempt_unix into queue.db, and
// subsequent Drain passes skip the row until that timestamp elapses.
func TestF28NodeCreatedBackoffRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	seedMediaRow(t, store, dir, "uuid-nc-backoff", []byte("hello"))

	fail := true
	client := &fakeDrainClient{
		nodeCreated: func(branchdam.NodeCreatedPayload) (*branchdam.EventResponse, error) {
			if fail {
				return nil, fmt.Errorf("connection refused")
			}
			return &branchdam.EventResponse{EventID: "evt-ok"}, nil
		},
	}

	t0 := time.Unix(1_800_000_000, 0)

	// Pass 1: node_created fails, backoff written to the row.
	stats, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0))
	if err != nil {
		t.Fatal(err)
	}
	if stats.NodeCreatedSent != 0 {
		t.Errorf("NodeCreatedSent = %d, want 0 (first attempt failed)", stats.NodeCreatedSent)
	}

	// Pass 2 immediately after: backoff should withhold the retry.
	stats2, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(time.Millisecond)))
	if err != nil {
		t.Fatal(err)
	}
	if len(client.nodeCreatedCalls) != 1 {
		t.Errorf("expected backoff to withhold retry after 1 failed attempt, got %d PostNodeCreated calls", len(client.nodeCreatedCalls))
	}
	if stats2.NodeCreatedSent != 0 {
		t.Errorf("NodeCreatedSent = %d, want 0 (backoff active)", stats2.NodeCreatedSent)
	}

	// Pass 3 after backoffCap: retry should proceed.
	fail = false
	stats3, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(backoffCap)))
	if err != nil {
		t.Fatal(err)
	}
	if stats3.NodeCreatedSent != 1 {
		t.Errorf("NodeCreatedSent = %d, want 1 (backoff elapsed, retry succeeded)", stats3.NodeCreatedSent)
	}
}

// TestF28RebaseBackoffComparisonDirection verifies that the
// next_attempt_unix gate uses `> now()` (skip if in the future), not
// `<` (which would invert the logic). A rebase attempt with
// next_attempt_unix set 10s in the future is skipped; the same row
// with next_attempt_unix set 10s in the past is attempted.
func TestF28RebaseBackoffComparisonDirection(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	seedMediaRow(t, store, dir, "uuid-compare-dir", []byte("hello"))

	attempt := 0
	client := &fakeDrainClient{
		rebase: func(branchdam.RebaseRequest) (*branchdam.RebaseResponse, error) {
			attempt++
			if attempt == 1 {
				return nil, &branchdam.HTTPError{StatusCode: 500, Body: "transient"}
			}
			return &branchdam.RebaseResponse{Status: "REBASED"}, nil
		},
	}

	t0 := time.Unix(1_800_000_000, 0)

	// Submit node_created and complete archive_copy so rebase is eligible.
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(MinRebaseDwell+time.Second))); err != nil {
		t.Fatal(err)
	}
	if attempt != 1 {
		t.Fatalf("expected 1 rebase attempt, got %d", attempt)
	}

	// next_attempt_unix is 10s in the future: must be skipped.
	rebaseBefore := len(client.rebaseCalls)
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(MinRebaseDwell+2*time.Second))); err != nil {
		t.Fatal(err)
	}
	if len(client.rebaseCalls) != rebaseBefore {
		t.Error("rebase should be skipped when next_attempt_unix > now()")
	}

	// next_attempt_unix is 10s in the past: must be attempted.
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(MinRebaseDwell+20*time.Second))); err != nil {
		t.Fatal(err)
	}
	if len(client.rebaseCalls) != rebaseBefore+1 {
		t.Errorf("rebase should be attempted when next_attempt_unix < now(), got %d calls", len(client.rebaseCalls))
	}
}

// TestF28BackoffCapAllowsReEntry proves that after backoffCap elapses
// from the last failed attempt, the row re-enters the Drain pass and
// can succeed. This closes the round-trip: attempt → backoff → skip →
// cap elapses → retry → success.
func TestF28BackoffCapAllowsReEntry(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	seedMediaRow(t, store, dir, "uuid-cap-reentry", []byte("hello"))

	attempts := 0
	client := &fakeDrainClient{
		nodeCreated: func(branchdam.NodeCreatedPayload) (*branchdam.EventResponse, error) {
			attempts++
			if attempts <= 3 {
				return nil, fmt.Errorf("still down")
			}
			return &branchdam.EventResponse{EventID: "evt-ok"}, nil
		},
	}

	t0 := time.Unix(1_800_000_000, 0)

	// Pass 1 at t0: first failure → next_attempt = t0+2s (backoffBase).
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0)); err != nil {
		t.Fatal(err)
	}
	// Pass 2 at t0+2s: backoff elapsed, second failure → next_attempt = t0+6s.
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(2*time.Second))); err != nil {
		t.Fatal(err)
	}
	// Pass 3 at t0+6s: backoff elapsed, third failure → next_attempt = t0+14s.
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(6*time.Second))); err != nil {
		t.Fatal(err)
	}

	// Pass 4 immediately after: next_attempt=t0+14s > now=t0+6.001s → skipped.
	callsBefore := len(client.nodeCreatedCalls)
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(6*time.Second+time.Millisecond))); err != nil {
		t.Fatal(err)
	}
	if len(client.nodeCreatedCalls) != callsBefore {
		t.Error("expected backoff to withhold retry immediately after 3rd failure")
	}

	// Pass 5 at t0+backoffCap: next_attempt=t0+14s < t0+300s → proceeds, succeeds.
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(backoffCap))); err != nil {
		t.Fatal(err)
	}
	if attempts != 4 {
		t.Errorf("expected 4 attempts (3 failures + 1 success), got %d", attempts)
	}

	// Row should be submitted now (node_created done).
	stats, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(backoffCap+time.Minute)))
	if err != nil {
		t.Fatal(err)
	}
	if stats.Remaining != 0 {
		t.Errorf("Remaining = %d, want 0 (row should be submitted and archive-copy pending)", stats.Remaining)
	}
}

func TestDrainNodeCreatedIdempotentEventUUIDAcrossRetries(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)

	expectedEventUUID := "0191f618-502a-714e-b5f6-3475d6585141"
	localPath := filepath.Join(dir, "local", "n1.bin")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localPath, []byte("media-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	payload := branchdam.NodeCreatedPayload{
		NodeUUID: "n1",
		FilePath: "/storage/staging/agent-1/n1.bin",
	}
	payloadJSON, _ := json.Marshal(payload)

	rec := queue.NewRecord{
		NodeUUID:               "n1",
		Kind:                   queue.KindMedia,
		SourcePath:             "/card/n1.bin",
		LocalPath:              localPath,
		ArchivePath:            filepath.Join(dir, "archive", "n1.bin"),
		ArchiveContainerPath:   "/storage/archive/n1.bin",
		Tier0ContainerPath:     payload.FilePath,
		FileName:               "n1.bin",
		FileExt:                "bin",
		SizeBytes:              int64(len("media-bytes")),
		MtimeUnix:              1700000000,
		FullHash:               blake3Hex(t, localPath),
		FastHash:               "0123456789abcdef",
		NodeCreatedPayloadJSON: string(payloadJSON),
		NodeCreatedEventUUID:   expectedEventUUID,
	}
	if err := store.InsertPending(context.Background(), rec); err != nil {
		t.Fatal(err)
	}

	attempts := 0
	client := &fakeDrainClient{
		nodeCreated: func(p branchdam.NodeCreatedPayload) (*branchdam.EventResponse, error) {
			attempts++
			if attempts == 1 {
				return nil, fmt.Errorf("simulated network timeout")
			}
			return &branchdam.EventResponse{EventID: "evt-ok"}, nil
		},
	}

	t0 := time.Unix(1700000000, 0)
	// Pass 1: fails
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0)); err != nil {
		t.Fatal(err)
	}
	if len(client.nodeCreatedUUIDCalls) != 1 {
		t.Fatalf("expected 1 call on pass 1, got %d", len(client.nodeCreatedUUIDCalls))
	}

	// Pass 2: retries after backoff (t0+2s)
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(2*time.Second))); err != nil {
		t.Fatal(err)
	}
	if len(client.nodeCreatedUUIDCalls) != 2 {
		t.Fatalf("expected 2 calls after retry, got %d", len(client.nodeCreatedUUIDCalls))
	}

	// Assert that BOTH attempts re-sent the EXACT same client-minted EventUUID from the queue store
	if client.nodeCreatedUUIDCalls[0] != expectedEventUUID {
		t.Errorf("call 0 eventUUID = %q, want %q", client.nodeCreatedUUIDCalls[0], expectedEventUUID)
	}
	if client.nodeCreatedUUIDCalls[1] != expectedEventUUID {
		t.Errorf("call 1 eventUUID = %q, want %q", client.nodeCreatedUUIDCalls[1], expectedEventUUID)
	}
}

// TestDrainNeverReplacesExistingArchiveMaster is the regression test for
// the offline drain deleting a Tier-3 master: offline collision checks
// could only see the local edit root, so a queued file could be given an
// archive name another card's verified master already held, and
// CopyToArchive removed any non-matching file at the archive path and put
// the new one there. The master must survive byte-for-byte, the row must
// fail its archive copy terminally with an actionable error (no retry
// loop, no rebase), and it must show up as failed.
func TestDrainNeverReplacesExistingArchiveMaster(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	seedMediaRow(t, store, dir, "uuid-collide", []byte("new-card-bytes"))

	master := filepath.Join(dir, "archive", "uuid-collide.bin")
	if err := os.MkdirAll(filepath.Dir(master), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(master, []byte("someone-elses-verified-master"), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &fakeDrainClient{}
	t0 := time.Unix(1_800_000_000, 0)
	stats, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0))
	if err != nil {
		t.Fatal(err)
	}
	if stats.ArchiveCopiesDone != 0 || stats.ArchiveCopiesFailed != 1 {
		t.Errorf("stats = %+v, want 0 archive copies done and 1 failed", stats)
	}

	got, err := os.ReadFile(master)
	if err != nil {
		t.Fatalf("existing archive master is gone: %v", err)
	}
	if string(got) != "someone-elses-verified-master" {
		t.Fatalf("existing archive master was overwritten: %q", got)
	}
	if _, err := os.Stat(tempArchiveName(master)); !os.IsNotExist(err) {
		t.Errorf("archive temp file left behind: %v", err)
	}

	rec, ok, err := store.ByNodeUUID(context.Background(), "uuid-collide")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if rec.ArchiveCopyStatus != queue.StatusFailed {
		t.Errorf("ArchiveCopyStatus = %q, want FAILED", rec.ArchiveCopyStatus)
	}
	if !strings.Contains(rec.ArchiveCopyLastError, "exists with different content") || !strings.Contains(rec.ArchiveCopyLastError, master) {
		t.Errorf("ArchiveCopyLastError = %q, want an actionable message naming %s", rec.ArchiveCopyLastError, master)
	}

	// No retry loop: later passes leave the row alone and never rebase it.
	for i := 1; i <= 3; i++ {
		if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(t0.Add(time.Duration(i)*time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	rec2, _, _ := store.ByNodeUUID(context.Background(), "uuid-collide")
	if rec2.ArchiveCopyAttempts != rec.ArchiveCopyAttempts {
		t.Errorf("archive copy re-attempted after a terminal failure: attempts %d -> %d", rec.ArchiveCopyAttempts, rec2.ArchiveCopyAttempts)
	}
	if len(client.rebaseCalls) != 0 {
		t.Errorf("rebase called %d times for a row whose archive copy failed", len(client.rebaseCalls))
	}
	if got, _ := os.ReadFile(master); string(got) != "someone-elses-verified-master" {
		t.Errorf("master changed on a later pass: %q", got)
	}
	counts, err := store.Counts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if counts.Failed != 1 || counts.Pending() != 0 {
		t.Errorf("Counts() = %+v, want 1 failed and nothing pending", counts)
	}
}

// TestDrainFailsRowWhenLocalCopyWasEdited: a local copy that no longer
// matches its queued hash is never copied into the archive (not even
// transiently at the final name) and fails the row instead of looping.
func TestDrainFailsRowWhenLocalCopyWasEdited(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	seedMediaRow(t, store, dir, "uuid-edited", []byte("as-ingested"))
	local := filepath.Join(dir, "local", "uuid-edited.bin")
	if err := os.WriteFile(local, []byte("edited-in-place"), 0o644); err != nil {
		t.Fatal(err)
	}

	stats, err := Drain(context.Background(), &fakeDrainClient{}, store, "agent-1", fixedNow(time.Unix(1_800_000_000, 0)))
	if err != nil {
		t.Fatal(err)
	}
	if stats.ArchiveCopiesFailed != 1 {
		t.Errorf("ArchiveCopiesFailed = %d, want 1", stats.ArchiveCopiesFailed)
	}
	archive := filepath.Join(dir, "archive", "uuid-edited.bin")
	if _, err := os.Stat(archive); !os.IsNotExist(err) {
		t.Errorf("mismatching local copy reached the archive path: %v", err)
	}
	if _, err := os.Stat(tempArchiveName(archive)); !os.IsNotExist(err) {
		t.Errorf("archive temp left behind: %v", err)
	}
	rec, _, _ := store.ByNodeUUID(context.Background(), "uuid-edited")
	if rec.ArchiveCopyStatus != queue.StatusFailed {
		t.Errorf("ArchiveCopyStatus = %q, want FAILED", rec.ArchiveCopyStatus)
	}
}

func TestDrainReportsFailedEventsCount(t *testing.T) {
	client := &fakeDrainClient{
		handshakeFn: func() (*branchdam.HandshakeResponse, error) {
			return &branchdam.HandshakeResponse{OK: true, FailedEventsCount: 7}, nil
		},
	}
	stats, err := Drain(context.Background(), client, openStoreT(t), "agent-1", fixedNow(time.Unix(1_800_000_000, 0)))
	if err != nil {
		t.Fatal(err)
	}
	if stats.FailedEventsCount != 7 {
		t.Errorf("FailedEventsCount = %d, want 7", stats.FailedEventsCount)
	}
}
