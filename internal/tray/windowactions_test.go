package tray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

// gatedNodeClient blocks the first registration until release is closed,
// so a test can act while an ingest is provably mid-card.
type gatedNodeClient struct {
	mu       sync.Mutex
	calls    int
	inFlight chan struct{}
	release  chan struct{}
}

func (c *gatedNodeClient) PostNodeCreatedWithUUID(_ context.Context, _ string, p branchdam.NodeCreatedPayload, _ string) (*branchdam.EventResponse, error) {
	c.mu.Lock()
	c.calls++
	first := c.calls == 1
	c.mu.Unlock()
	if first {
		close(c.inFlight)
		<-c.release
	}
	return &branchdam.EventResponse{EventID: "evt-" + p.NodeUUID}, nil
}

func newCancelTestEngine(t *testing.T, client *gatedNodeClient) (*ingest.Engine, string) {
	t.Helper()
	dir := t.TempDir()
	card := filepath.Join(dir, "card")
	if err := os.MkdirAll(card, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		if err := os.WriteFile(filepath.Join(card, fmt.Sprintf("IMG_%04d.jpg", i)), []byte(fmt.Sprintf("photo-%d", i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	archive := filepath.Join(dir, "archive")
	if err := os.Mkdir(archive, 0o755); err != nil {
		t.Fatal(err)
	}
	n := 0
	return &ingest.Engine{
		Client:  client,
		AgentID: "test-agent",
		Ingest: config.IngestConfig{
			ArchiveRoot:   archive,
			LocalEditRoot: filepath.Join(dir, "local"),
			PathTemplate:  "{original_name}",
		},
		Mappings: []config.PathMapping{{WorkstationPath: archive, ContainerPath: "/storage/archive"}},
		Exiftool: &ingest.Exiftool{},
		Now:      time.Now,
		NewNodeUUID: func() (string, error) {
			n++
			return fmt.Sprintf("uuid-%d", n), nil
		},
	}, card
}

// TestCancelIngestStopsAtFileBoundary drives a real ingest.Engine through
// Runner.TriggerIngest and cancels it while the first file is in flight:
// that file still completes, nothing after it is ingested, the summary
// reports Canceled (so OK() is false and the card is never auto-ejected),
// and Status() shows the pending stop while the file finishes.
func TestCancelIngestStopsAtFileBoundary(t *testing.T) {
	client := &gatedNodeClient{inFlight: make(chan struct{}), release: make(chan struct{})}
	engine, card := newCancelTestEngine(t, client)
	r := NewRunner(engine, nil, "")

	if r.CancelIngest() {
		t.Fatal("CancelIngest() = true with no ingest running, want false")
	}

	done := make(chan IngestSummary, 1)
	go func() { done <- r.TriggerIngest(context.Background(), card) }()
	<-client.inFlight

	if !r.CancelIngest() {
		t.Fatal("CancelIngest() = false while an ingest is in flight, want true")
	}
	if st := r.Status(UpdateStatus{}); !st.IngestCancelRequested || !st.Busy {
		t.Errorf("Status() Busy=%v IngestCancelRequested=%v mid-stop, want both true", st.Busy, st.IngestCancelRequested)
	}
	close(client.release)
	summary := <-done

	if !summary.Canceled || !errors.Is(summary.Err, ingest.ErrCanceled) {
		t.Fatalf("summary = %+v, want Canceled with an ErrCanceled error", summary)
	}
	if summary.Submitted != 1 {
		t.Errorf("Submitted = %d, want 1 (the file in flight finishes)", summary.Submitted)
	}
	if summary.OK() {
		t.Error("a canceled ingest reported OK(); it must never count as a finished card")
	}
	if client.calls != 1 {
		t.Errorf("registrations = %d, want 1 -- nothing after the stop", client.calls)
	}
	if r.CancelIngest() {
		t.Error("CancelIngest() = true after the ingest returned, want false")
	}
	if st := r.Status(UpdateStatus{}); st.IngestCancelRequested || st.Busy {
		t.Errorf("Status() after the stop: Busy=%v IngestCancelRequested=%v, want both false", st.Busy, st.IngestCancelRequested)
	}
	if st := r.Status(UpdateStatus{}); st.LastIngest == nil || !st.LastIngest.Canceled {
		t.Errorf("LastIngest = %+v, want it to record the cancel", st.LastIngest)
	}
}

// failureQueueReader is a QueueReader that also implements
// QueueFailureManager.
type failureQueueReader struct {
	fakeQueueReader
	rows      []FailedQueueRow
	retried   []string
	hadCtxDDL bool
}

func (f *failureQueueReader) FailedRows(ctx context.Context, limit int) ([]FailedQueueRow, error) {
	_, f.hadCtxDDL = ctx.Deadline()
	if limit > 0 && limit < len(f.rows) {
		return f.rows[:limit], nil
	}
	return f.rows, nil
}

func (f *failureQueueReader) RetryFailed(_ context.Context, nodeUUID string) (QueueRetryCounts, error) {
	f.retried = append(f.retried, nodeUUID)
	return QueueRetryCounts{Rebases: 1}, nil
}

func TestRunnerFailedQueueRows(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	if _, err := r.FailedQueueRows(context.Background(), 0); !errors.Is(err, ErrQueueNotConfigured) {
		t.Errorf("no queue: err = %v, want ErrQueueNotConfigured", err)
	}
	if _, err := r.RetryFailedQueueRows(context.Background(), "x"); !errors.Is(err, ErrQueueNotConfigured) {
		t.Errorf("no queue: retry err = %v, want ErrQueueNotConfigured", err)
	}

	r.SetQueueDeps(&fakeQueueReader{}, nil, nil)
	if _, err := r.FailedQueueRows(context.Background(), 0); !errors.Is(err, ErrQueueRetryUnsupported) {
		t.Errorf("counts-only reader: err = %v, want ErrQueueRetryUnsupported", err)
	}

	q := &failureQueueReader{rows: []FailedQueueRow{{NodeUUID: "a"}, {NodeUUID: "b"}}}
	r.SetQueueDeps(q, nil, nil)
	rows, err := r.FailedQueueRows(context.Background(), 1)
	if err != nil || len(rows) != 1 || rows[0].NodeUUID != "a" {
		t.Errorf("FailedQueueRows(1) = %+v, %v; want [a]", rows, err)
	}
	if !q.hadCtxDDL {
		t.Error("FailedQueueRows passed an unbounded ctx; a wedged queue.db must not hang the handler")
	}
	if c, err := r.RetryFailedQueueRows(context.Background(), "b"); err != nil || c.Rebases != 1 {
		t.Errorf("RetryFailedQueueRows = %+v, %v", c, err)
	}
	if len(q.retried) != 1 || q.retried[0] != "b" {
		t.Errorf("retried = %v, want [b]", q.retried)
	}
}

func newWindowActionServer(a *spyActions) *http.ServeMux {
	return newWindowActionStatusServer(a).mux
}

type windowActionServer struct {
	s   *StatusServer
	mux *http.ServeMux
}

// newWindowActionStatusServer is newWindowActionServer that also returns
// the StatusServer, for tests that watch its batch state.
func newWindowActionStatusServer(a *spyActions) windowActionServer {
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: a}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)
	return windowActionServer{s: s, mux: mux}
}

func postIngestStart(t *testing.T, mux *http.ServeMux, cardPath string) (int, ingestStartResult) {
	t.Helper()
	body, _ := json.Marshal(ingestStartRequest{CardPath: cardPath, PickedInWindow: cardPath != ""})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/ingest-start", body))
	var got ingestStartResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return rec.Code, got
}

func receivePaths(t *testing.T, ch chan string, n int) []string {
	t.Helper()
	var got []string
	for i := 0; i < n; i++ {
		select {
		case p := <-ch:
			got = append(got, p)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out after %d of %d ingests", len(got), n)
		}
	}
	return got
}

// TestIngestStartIngestsEveryDetectedVolume: an empty cardPath is the
// window's "Ingest now" -- every IngestNowVolumes entry, each through
// TriggerIngest, answered with 202 before the batch finishes.
func TestIngestStartIngestsEveryDetectedVolume(t *testing.T) {
	a := &spyActions{nowVolumes: []string{"/Volumes/A", "/Volumes/B"}, ingested: make(chan string, 2)}
	code, got := postIngestStart(t, newWindowActionServer(a), "")
	if code != http.StatusAccepted || !got.Started {
		t.Fatalf("ingest-start = %d %+v, want 202 started", code, got)
	}
	if paths := receivePaths(t, a.ingested, 2); paths[0] != "/Volumes/A" || paths[1] != "/Volumes/B" {
		t.Errorf("ingested %v, want [/Volumes/A /Volumes/B] in order", paths)
	}
}

// TestIngestStartStopsBatchOnCancel: one cancel stops the whole batch, not
// only the volume it landed on.
func TestIngestStartStopsBatchOnCancel(t *testing.T) {
	a := &spyActions{
		nowVolumes:    []string{"/Volumes/A", "/Volumes/B"},
		ingested:      make(chan string, 2),
		ingestSummary: IngestSummary{Canceled: true},
	}
	mux := newWindowActionServer(a)
	if code, got := postIngestStart(t, mux, ""); code != http.StatusAccepted || !got.Started {
		t.Fatalf("ingest-start = %d %+v", code, got)
	}
	receivePaths(t, a.ingested, 1)
	select {
	case p := <-a.ingested:
		t.Errorf("batch kept going after a canceled volume: ingested %s", p)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestIngestStartImportsPickedFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Card..2024")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := &spyActions{ingested: make(chan string, 1)}
	code, got := postIngestStart(t, newWindowActionServer(a), dir)
	if code != http.StatusAccepted || !got.Started {
		t.Fatalf("ingest-start(folder) = %d %+v, want 202 started", code, got)
	}
	if p := receivePaths(t, a.ingested, 1); p[0] != dir {
		t.Errorf("ingested %v, want [%s]", p, dir)
	}
}

// TestIngestStartStopsWhenGateTakenAfterAcceptance: a prune or update that
// takes the gate between ingest-start's acceptance and the batch reaching
// TriggerIngest ends the batch instead of leaving it blocked on the gate.
func TestIngestStartStopsWhenGateTakenAfterAcceptance(t *testing.T) {
	var calls atomic.Int32
	a := &spyActions{
		nowVolumes: []string{"/Volumes/A", "/Volumes/B"},
		ingested:   make(chan string, 2),
		// Free at acceptance, held from then on.
		gateHeldFn: func() bool { return calls.Add(1) > 1 },
	}
	srv := newWindowActionStatusServer(a)
	if code, got := postIngestStart(t, srv.mux, ""); code != http.StatusAccepted || !got.Started {
		t.Fatalf("ingest-start = %d %+v, want 202 started", code, got)
	}
	deadline := time.Now().Add(5 * time.Second)
	for srv.s.ingestBatch.Load() {
		if time.Now().After(deadline) {
			t.Fatal("batch still marked running after the gate was taken")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case p := <-a.ingested:
		t.Errorf("batch ingested %s while another holder had the gate", p)
	default:
	}
}

// gateFreeAtAcceptance is a real *Runner whose GateHeld reports the gate
// free, as it was when ingest-start accepted the request; the gate itself
// is held, as by a prune or update that took it right after.
type gateFreeAtAcceptance struct{ *Runner }

func (gateFreeAtAcceptance) GateHeld() bool { return false }

// TestIngestStartStopsOnRealRunnerGate is the pair of the two tests above
// with no spy in between: ingest-start's batch on a real Runner whose gate
// is held ends without ingesting, never blocks, and tells the operator.
func TestIngestStartStopsOnRealRunnerGate(t *testing.T) {
	ing := &fakeIngester{}
	r := NewRunner(ing, nil, "")
	var notes atomic.Int32
	r.SetErrorNotifier(func(_, _ string) { notes.Add(1) })
	release, ok := r.TryLockIdle()
	if !ok {
		t.Fatal("TryLockIdle on an idle runner failed")
	}
	defer release()

	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: gateFreeAtAcceptance{r}}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)
	if code, got := postIngestStart(t, mux, t.TempDir()); code != http.StatusAccepted || !got.Started {
		t.Fatalf("ingest-start = %d %+v, want 202 started", code, got)
	}
	deadline := time.Now().Add(5 * time.Second)
	for s.ingestBatch.Load() {
		if time.Now().After(deadline) {
			t.Fatal("batch blocked behind the held gate")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(ing.calls) != 0 || len(ing.offlineCalls) != 0 {
		t.Errorf("ingested %v %v while the gate was held", ing.calls, ing.offlineCalls)
	}
	if notes.Load() != 1 {
		t.Errorf("notifications = %d, want 1 telling the operator the card was not ingested", notes.Load())
	}
}

// TestIngestStartRefusals: every refusal is a 200 with started=false and a
// reason, and none of them reaches TriggerIngest.
func TestIngestStartRefusals(t *testing.T) {
	watched := t.TempDir()
	for _, tc := range []struct {
		name     string
		actions  *spyActions
		cardPath string
	}{
		{"paused", &spyActions{paused: true, nowVolumes: []string{"/Volumes/A"}}, ""},
		{"config incomplete", &spyActions{configIncomplete: true, nowVolumes: []string{"/Volumes/A"}}, ""},
		{"already busy", &spyActions{busy: true, nowVolumes: []string{"/Volumes/A"}}, ""},
		{"update holds the gate", &spyActions{gateHeld: true, nowVolumes: []string{"/Volumes/A"}}, ""},
		{"relative folder", &spyActions{}, "DCIM"},
		{"folder with ..", &spyActions{}, watched + string(filepath.Separator) + ".." + string(filepath.Separator) + filepath.Base(watched)},
		{"no card found", &spyActions{watchDirs: []string{"/Volumes"}}, ""},
		{"watched parent folder", &spyActions{watchDirs: []string{watched}}, watched},
		{"missing folder", &spyActions{}, filepath.Join(watched, "nope")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.actions.ingested = make(chan string, 1)
			code, got := postIngestStart(t, newWindowActionServer(tc.actions), tc.cardPath)
			if code != http.StatusOK || got.Started || got.Err == "" {
				t.Errorf("ingest-start = %d %+v, want 200 started=false with a reason", code, got)
			}
			select {
			case p := <-tc.actions.ingested:
				t.Errorf("a refused start still ingested %s", p)
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}

func TestHandleActionCancelIngest(t *testing.T) {
	a := &spyActions{cancelResult: true}
	rec := httptest.NewRecorder()
	newWindowActionServer(a).ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/cancel-ingest", nil))
	var got cancelIngestActionResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || !got.Canceled || a.cancelCalls != 1 {
		t.Errorf("cancel-ingest = %d %+v (calls %d), want 200 canceled once", rec.Code, got, a.cancelCalls)
	}
}

func TestHandleQueueFailed(t *testing.T) {
	a := &spyActions{failedRows: []FailedQueueRow{{NodeUUID: "n1", Step: FailedStepRebase, LastError: "node is archived"}}}
	mux := newWindowActionServer(a)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodGet, "/api/queue/failed", nil))
	var got queueFailedResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || !got.Configured || len(got.Rows) != 1 || got.Rows[0].LastError != "node is archived" {
		t.Errorf("GET /api/queue/failed = %d %+v", rec.Code, got)
	}
	if a.failedLimit != failedRowsDefaultLimit {
		t.Errorf("limit = %d, want the default %d", a.failedLimit, failedRowsDefaultLimit)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodGet, "/api/queue/failed?limit=5", nil))
	if rec.Code != http.StatusOK || a.failedLimit != 5 {
		t.Errorf("?limit=5 = %d, limit %d", rec.Code, a.failedLimit)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodGet, "/api/queue/failed?limit=0", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("?limit=0 = %d, want 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodGet, fmt.Sprintf("/api/queue/failed?limit=%d", failedRowsMaxLimit+1), nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("?limit=%d = %d, want 400", failedRowsMaxLimit+1, rec.Code)
	}

	a.failedErr = ErrQueueNotConfigured
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodGet, "/api/queue/failed", nil))
	got = queueFailedResult{}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != http.StatusOK || got.Configured || got.Rows == nil {
		t.Errorf("unconfigured queue = %d %+v, want 200 configured=false rows=[]", rec.Code, got)
	}
}

func TestHandleActionQueueRetry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		wantCode int
		wantNode *string
	}{
		{"one row", `{"nodeUuid":"n1"}`, http.StatusOK, ptr("n1")},
		{"all rows", `{"all":true}`, http.StatusOK, ptr("")},
		{"empty body is not all", `{}`, http.StatusBadRequest, nil},
		{"both is ambiguous", `{"nodeUuid":"n1","all":true}`, http.StatusBadRequest, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &spyActions{retryCounts: QueueRetryCounts{Rebases: 1}}
			rec := httptest.NewRecorder()
			newWindowActionServer(a).ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/queue-retry", []byte(tc.body)))
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d (%s), want %d", rec.Code, rec.Body.String(), tc.wantCode)
			}
			switch {
			case tc.wantNode == nil && a.retryNodeUUID != nil:
				t.Errorf("a rejected request reached RetryFailedQueueRows(%q)", *a.retryNodeUUID)
			case tc.wantNode != nil && (a.retryNodeUUID == nil || *a.retryNodeUUID != *tc.wantNode):
				t.Errorf("RetryFailedQueueRows got %v, want %q", a.retryNodeUUID, *tc.wantNode)
			}
		})
	}

	a := &spyActions{retryErr: ErrQueueNotConfigured}
	rec := httptest.NewRecorder()
	newWindowActionServer(a).ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/queue-retry", []byte(`{"all":true}`)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("unconfigured queue retry = %d, want 503", rec.Code)
	}
}

func TestHandleActionDeletedCopiesAnswer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		wantCode int
		want     LocalDeleteAnswer
	}{
		{"trash", `{"trash":true,"rowIds":["r1"]}`, http.StatusOK, LocalDeleteTrash},
		{"keep", `{"trash":false,"rowIds":["r1"]}`, http.StatusOK, LocalDeleteKeep},
		{"review", `{"trash":false,"review":true,"rowIds":["r1"]}`, http.StatusOK, LocalDeleteReview},
		{"trash and review", `{"trash":true,"review":true,"rowIds":["r1"]}`, http.StatusBadRequest, LocalDeleteLater},
		{"missing is not keep", `{"rowIds":["r1"]}`, http.StatusBadRequest, LocalDeleteLater},
		{"no rows", `{"trash":true}`, http.StatusBadRequest, LocalDeleteLater},
		{"empty rows", `{"trash":true,"rowIds":[]}`, http.StatusBadRequest, LocalDeleteLater},
		{"bad json", `x`, http.StatusBadRequest, LocalDeleteLater},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &spyActions{answerSent: 2}
			rec := httptest.NewRecorder()
			newWindowActionServer(a).ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/deleted-copies-answer", []byte(tc.body)))
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d (%s), want %d", rec.Code, rec.Body.String(), tc.wantCode)
			}
			switch {
			case tc.want == LocalDeleteLater && a.answer != nil:
				t.Errorf("a rejected request reached AnswerDeletedCopies(%v)", *a.answer)
			case tc.want != LocalDeleteLater && (a.answer == nil || *a.answer != tc.want):
				t.Errorf("AnswerDeletedCopies got %v, want %v", a.answer, tc.want)
			}
			if tc.want != LocalDeleteLater {
				var got deletedCopiesAnswerResult
				_ = json.Unmarshal(rec.Body.Bytes(), &got)
				if !slices.Equal(a.answerRows, []string{"r1"}) {
					t.Errorf("rowIds = %v, want [r1]", a.answerRows)
				}
				if got.Sent != 2 || got.Err != "" {
					t.Errorf("result = %+v, want sent 2", got)
				}
			}
		})
	}

	a := &spyActions{answerErr: errors.New("server down")}
	rec := httptest.NewRecorder()
	newWindowActionServer(a).ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/deleted-copies-answer", []byte(`{"trash":true,"rowIds":["r1"]}`)))
	var got deletedCopiesAnswerResult
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != http.StatusOK || got.Err != "server down" {
		t.Errorf("failed answer = %d %+v, want 200 with err", rec.Code, got)
	}
}

func ptr(s string) *string { return &s }

type fakeRollbacker struct {
	started bool
	calls   int
}

func (f *fakeRollbacker) StartRollback() (UpdateStatus, bool) {
	f.calls++
	return UpdateStatus{Phase: UpdatePhaseRollingBack, RollbackVersion: "1.0.0"}, f.started
}

func TestHandleActionRollbackUpdate(t *testing.T) {
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok"}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/rollback-update", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no rollbacker = %d, want 503", rec.Code)
	}

	rb := &fakeRollbacker{started: true}
	s = &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", UpdateRollback: rb}
	mux = http.NewServeMux()
	s.registerAPIRoutes(mux)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/rollback-update", nil))
	var got rollbackUpdateActionResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || !got.Started || got.Status.Phase != UpdatePhaseRollingBack || rb.calls != 1 {
		t.Errorf("rollback-update = %d %+v (calls %d)", rec.Code, got, rb.calls)
	}
}

// deadlineDrainActions records whether the drain/prune handlers bounded
// the pass they started.
type deadlineDrainActions struct {
	spyActions
	drainDeadline, pruneDeadline bool
}

func (a *deadlineDrainActions) TriggerDrain(ctx context.Context) (DrainSummary, bool) {
	_, a.drainDeadline = ctx.Deadline()
	return DrainSummary{}, true
}

func (a *deadlineDrainActions) TriggerPrune(ctx context.Context) (PruneSummary, bool) {
	_, a.pruneDeadline = ctx.Deadline()
	return PruneSummary{}, true
}

// TestDrainPruneHandlersAreBounded: the window's "Drain now"/"Prune now"
// detach from the request, so the handler itself must bound the pass the
// way the tray menu's click does (drainPruneClickTimeout).
func TestDrainPruneHandlersAreBounded(t *testing.T) {
	a := &deadlineDrainActions{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: a}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)
	for _, path := range []string{"/api/actions/drain", "/api/actions/prune"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d", path, rec.Code)
		}
	}
	if !a.drainDeadline || !a.pruneDeadline {
		t.Errorf("deadline set: drain=%v prune=%v, want both bounded", a.drainDeadline, a.pruneDeadline)
	}
}

// TestTriggerIngestNoWaitNeverBlocksOnTheGate: with the gate held (a prune
// or self-update's TryLockIdle), TriggerIngestNoWait returns ErrGateBusy at
// once and ingests nothing; once the gate is free it ingests as usual.
func TestTriggerIngestNoWaitNeverBlocksOnTheGate(t *testing.T) {
	ing := &fakeIngester{}
	r := NewRunner(ing, nil, "")
	release, ok := r.TryLockIdle()
	if !ok {
		t.Fatal("TryLockIdle on an idle runner failed")
	}

	done := make(chan IngestSummary, 1)
	go func() { done <- r.TriggerIngestNoWait(context.Background(), "/media/CARD") }()
	select {
	case sum := <-done:
		if !errors.Is(sum.Err, ErrGateBusy) {
			t.Errorf("Err = %v, want ErrGateBusy", sum.Err)
		}
	case <-time.After(2 * time.Second):
		release()
		t.Fatal("TriggerIngestNoWait blocked on a held gate")
	}
	if len(ing.calls) != 0 {
		t.Errorf("ingested %v while the gate was held", ing.calls)
	}

	release()
	if sum := r.TriggerIngestNoWait(context.Background(), "/media/CARD"); sum.Err != nil {
		t.Errorf("with the gate free: Err = %v", sum.Err)
	}
	if len(ing.calls) != 1 {
		t.Errorf("calls = %v, want one ingest once the gate is free", ing.calls)
	}
}

// batchGatedNodeClient blocks each card's registration until its release
// channel is closed, so tests can inspect Status().RunProgress mid-card for
// every card in a multi-card batch.
type batchGatedNodeClient struct {
	mu       sync.Mutex
	calls    int
	inFlight []chan struct{}
	release  []chan struct{}
}

func (c *batchGatedNodeClient) PostNodeCreatedWithUUID(_ context.Context, _ string, p branchdam.NodeCreatedPayload, _ string) (*branchdam.EventResponse, error) {
	c.mu.Lock()
	idx := c.calls
	c.calls++
	c.mu.Unlock()
	if idx < len(c.inFlight) {
		close(c.inFlight[idx])
		<-c.release[idx]
	}
	return &branchdam.EventResponse{EventID: "evt-" + p.NodeUUID}, nil
}

func newBatchTestEngine(t *testing.T, client *batchGatedNodeClient, cardCount int, createCards bool) (*ingest.Engine, string, string) {
	t.Helper()
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "cards")
	if err := os.MkdirAll(cardRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if createCards {
		for i := 1; i <= cardCount; i++ {
			card := filepath.Join(cardRoot, fmt.Sprintf("card%d", i))
			if err := os.MkdirAll(card, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(card, fmt.Sprintf("IMG_%04d.jpg", i)), []byte(fmt.Sprintf("photo-%d", i)), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	archive := filepath.Join(dir, "archive")
	if err := os.Mkdir(archive, 0o755); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(dir, "local")
	var n atomic.Int64
	return &ingest.Engine{
		Client:  client,
		AgentID: "test-agent",
		Ingest: config.IngestConfig{
			ArchiveRoot:   archive,
			LocalEditRoot: local,
			PathTemplate:  "{original_name}",
		},
		Mappings: []config.PathMapping{{WorkstationPath: archive, ContainerPath: "/storage/archive"}},
		Exiftool: &ingest.Exiftool{},
		Now:      time.Now,
		NewNodeUUID: func() (string, error) {
			return fmt.Sprintf("uuid-%d", n.Add(1)), nil
		},
	}, cardRoot, local
}

func assertBatchCardPositions(t *testing.T, r *Runner, client *batchGatedNodeClient) {
	t.Helper()
	for idx := range client.inFlight {
		select {
		case <-client.inFlight[idx]:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for card %d of %d", idx+1, len(client.inFlight))
		}
		st := r.Status(UpdateStatus{})
		if st.RunProgress == nil {
			close(client.release[idx])
			t.Fatalf("card %d: Status().RunProgress = nil, want non-nil", idx+1)
		}
		if st.RunProgress.CardIndex != idx+1 || st.RunProgress.CardCount != len(client.inFlight) {
			close(client.release[idx])
			t.Fatalf("card %d: RunProgress position = %d of %d, want %d of %d",
				idx+1, st.RunProgress.CardIndex, st.RunProgress.CardCount, idx+1, len(client.inFlight))
		}
		close(client.release[idx])
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := r.Status(UpdateStatus{})
		if !st.Busy && st.RunProgress == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("runner remained busy after batch finished")
}

// TestIngestStartTwoVolumesReportsCardPosition verifies that a two-volume
// ingest-start batch reports card 1 of 2 and then 2 of 2 in Status().RunProgress.
func TestIngestStartTwoVolumesReportsCardPosition(t *testing.T) {
	client := &batchGatedNodeClient{
		inFlight: []chan struct{}{make(chan struct{}), make(chan struct{})},
		release:  []chan struct{}{make(chan struct{}), make(chan struct{})},
	}
	engine, cardRoot, local := newBatchTestEngine(t, client, 2, true)
	r := NewRunner(engine, []string{cardRoot}, local)
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: r}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	code, got := postIngestStart(t, mux, "")
	if code != http.StatusAccepted || !got.Started || len(got.CardPaths) != 2 {
		t.Fatalf("ingest-start = %d %+v, want 202 started with 2 paths", code, got)
	}
	assertBatchCardPositions(t, r, client)
}

func TestIngestStartInPlace(t *testing.T) {
	dir := t.TempDir()
	post := func(a *spyActions, req ingestStartRequest) (int, ingestStartResult) {
		req.PickedInWindow = req.CardPath != "" // the window's call
		body, _ := json.Marshal(req)
		rec := httptest.NewRecorder()
		newWindowActionServer(a).ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/ingest-start", body))
		var got ingestStartResult
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		return rec.Code, got
	}

	a := &spyActions{uploadMode: true, ingested: make(chan string, 1)}
	if code, got := post(a, ingestStartRequest{CardPath: dir, InPlace: true}); code != http.StatusAccepted || !got.Started {
		t.Fatalf("in place = %d %+v", code, got)
	}
	receivePaths(t, a.ingested, 1)
	if !a.lastInPlace {
		t.Error("the ingest did not carry in place")
	}

	a = &spyActions{uploadMode: false}
	if code, got := post(a, ingestStartRequest{CardPath: dir, InPlace: true}); code != http.StatusOK || got.Started || got.Err == "" {
		t.Errorf("NAS mode = %d %+v, want a refusal", code, got)
	}
	a = &spyActions{uploadMode: true, nowVolumes: []string{"/Volumes/A"}}
	if code, got := post(a, ingestStartRequest{InPlace: true}); got.Started || got.Err == "" {
		t.Errorf("ingest now in place = %d %+v, want a refusal", code, got)
	}
}
