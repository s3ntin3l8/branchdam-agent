package tray

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

type recordedImportCall struct {
	runID string
	raw   map[string]any
	snap  branchdam.ImportSnapshot
}

type importCaptureServer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	calls   []recordedImportCall
	status  int
	blockCh chan struct{}
	notify  chan recordedImportCall
}

func newImportCaptureServer(t *testing.T, status int) *importCaptureServer {
	t.Helper()
	cs := &importCaptureServer{
		status: status,
		notify: make(chan recordedImportCall, 64),
	}
	cs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cs.mu.Lock()
		block := cs.blockCh
		respStatus := cs.status
		cs.mu.Unlock()

		if block != nil {
			select {
			case <-block:
			case <-r.Context().Done():
				return
			}
		}

		if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/api/v1/agent/imports/") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		runID := strings.TrimPrefix(r.URL.Path, "/api/v1/agent/imports/")

		var raw map[string]any
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		b, _ := json.Marshal(raw)
		var snap branchdam.ImportSnapshot
		_ = json.Unmarshal(b, &snap)

		rec := recordedImportCall{runID: runID, raw: raw, snap: snap}
		cs.mu.Lock()
		cs.calls = append(cs.calls, rec)
		cs.mu.Unlock()
		select {
		case cs.notify <- rec:
		default:
		}
		w.WriteHeader(respStatus)
	}))
	t.Cleanup(cs.srv.Close)
	return cs
}

func (cs *importCaptureServer) waitForState(t *testing.T, want branchdam.ImportState) recordedImportCall {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case rec := <-cs.notify:
			if rec.snap.State == want {
				return rec
			}
		case <-deadline:
			t.Fatalf("timed out waiting for import snapshot with state %q", want)
			return recordedImportCall{}
		}
	}
}

func (cs *importCaptureServer) snapshotCalls() []recordedImportCall {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	out := make([]recordedImportCall, len(cs.calls))
	copy(out, cs.calls)
	return out
}

type scriptedIngester struct {
	run func(ctx context.Context, r *Runner, cardPath string) (ingest.CardResult, error)
	r   *Runner
}

func (s *scriptedIngester) IngestCard(ctx context.Context, cardPath string) (ingest.CardResult, error) {
	return s.run(ctx, s.r, cardPath)
}

func (s *scriptedIngester) IngestCardOffline(context.Context, string) (ingest.OfflineCardResult, error) {
	return ingest.OfflineCardResult{}, nil
}

func TestImportReporterStartThrottledProgressAndFinished(t *testing.T) {
	cs := newImportCaptureServer(t, http.StatusNoContent)
	client := branchdam.New(cs.srv.URL, "test-api-key-0123456789abcdef")

	ing := &scriptedIngester{
		run: func(_ context.Context, r *Runner, _ string) (ingest.CardResult, error) {
			// Wait for initial start snapshot to land so throttling starts cleanly.
			cs.waitForState(t, branchdam.ImportStateRunning)

			for i := 1; i <= 10; i++ {
				r.SetRunProgress(&RunProgress{
					RunProgress: ingest.RunProgress{
						FilesDone:  i,
						FilesTotal: 10,
						BytesDone:  int64(i) * 1000,
						BytesTotal: 10000,
					},
					CardIndex: 1,
					CardCount: 1,
				})
				r.SetProgress(&ingest.ProgressEvent{
					Path:       "/tmp/dest/DJI_20260808074156_0259_D.MP4",
					Phase:      ingest.ProgressPhaseUploading,
					BytesDone:  int64(i) * 500,
					TotalBytes: 5000,
				})
				time.Sleep(15 * time.Millisecond)
			}
			time.Sleep(120 * time.Millisecond)
			return ingest.CardResult{
				Files: []ingest.FileResult{
					{UploadQueueID: "q-1"},
					{Err: errors.New("copy failed")},
					{},
				},
			}, nil
		},
	}

	r := NewRunner(ing, []string{"/media"}, "/tmp/local")
	ing.r = r
	r.SetImportReporter(client)
	r.setImportReportTiming(100*time.Millisecond, 2*time.Second)

	sum := r.TriggerIngest(context.Background(), "/Users/me/Videos/card-01")
	if sum.Failed != 1 || sum.Queued != 1 {
		t.Fatalf("summary = %+v, want Failed=1 Queued=1", sum)
	}

	fin := cs.waitForState(t, branchdam.ImportStateFinished)
	calls := cs.snapshotCalls()
	if len(calls) < 3 {
		t.Fatalf("got %d calls, want start + throttled progress + final (>=3)", len(calls))
	}
	if len(calls) > 6 {
		t.Fatalf("got %d calls, expected throttling to suppress rapid updates", len(calls))
	}

	runID := calls[0].runID
	for i, c := range calls {
		if c.runID != runID {
			t.Errorf("call[%d].runID = %q, want %q", i, c.runID, runID)
		}
		if c.snap.Source != "/Users/me/Videos/card-01" {
			t.Errorf("call[%d].Source = %q", i, c.snap.Source)
		}
		if c.snap.StartedAt.IsZero() {
			t.Errorf("call[%d].StartedAt is zero", i)
		}
	}

	// Verify JSON shape on the intermediate progress snapshot.
	mid := calls[1]
	wantKeys := []string{
		"source", "state", "startedAt",
		"filesDone", "filesTotal", "filesFailed", "filesQueued",
		"bytesDone", "bytesTotal",
		"currentFile", "currentPhase", "currentBytesDone", "currentBytesTotal",
	}
	for _, k := range wantKeys {
		if _, ok := mid.raw[k]; !ok {
			t.Errorf("missing JSON key %q in body: %v", k, mid.raw)
		}
	}
	if mid.snap.CurrentFile != "DJI_20260808074156_0259_D.MP4" {
		t.Errorf("mid.CurrentFile = %q, want DJI_20260808074156_0259_D.MP4", mid.snap.CurrentFile)
	}
	if mid.snap.CurrentPhase != "uploading" {
		t.Errorf("mid.CurrentPhase = %q, want uploading", mid.snap.CurrentPhase)
	}

	// Final snapshot carries Failed/Queued counters and clears current file.
	if fin.snap.FilesFailed != 1 || fin.snap.FilesQueued != 1 {
		t.Errorf("final Failed=%d Queued=%d, want 1/1", fin.snap.FilesFailed, fin.snap.FilesQueued)
	}
	if fin.snap.CurrentFile != "" || fin.snap.CurrentPhase != "" {
		t.Errorf("final CurrentFile=%q CurrentPhase=%q, want empty", fin.snap.CurrentFile, fin.snap.CurrentPhase)
	}
}

func TestImportReporterPauseResumeCancelAndMultiCardRunIDs(t *testing.T) {
	cs := newImportCaptureServer(t, http.StatusNoContent)
	client := branchdam.New(cs.srv.URL, "test-api-key-0123456789abcdef")

	ing := &scriptedIngester{
		run: func(_ context.Context, r *Runner, card string) (ingest.CardResult, error) {
			cs.waitForState(t, branchdam.ImportStateRunning)
			if strings.HasSuffix(card, "card-1") {
				r.SetPaused(true)
				cs.waitForState(t, branchdam.ImportStatePaused)
				r.SetPaused(false)
				cs.waitForState(t, branchdam.ImportStateRunning)
				return ingest.CardResult{}, nil
			}
			return ingest.CardResult{}, ingest.ErrCanceled
		},
	}

	r := NewRunner(ing, []string{"/media"}, "/tmp/local")
	ing.r = r
	r.SetImportReporter(client)
	r.setImportReportTiming(2*time.Second, 2*time.Second)

	r.TriggerIngest(context.Background(), "/media/card-1")
	cs.waitForState(t, branchdam.ImportStateFinished)

	r.TriggerIngest(context.Background(), "/media/card-2")
	cs.waitForState(t, branchdam.ImportStateCancelled)

	calls := cs.snapshotCalls()
	runIDs := map[string]bool{}
	for _, c := range calls {
		runIDs[c.runID] = true
	}
	if len(runIDs) != 2 {
		t.Fatalf("distinct runIDs = %d, want 2 (%v)", len(runIDs), runIDs)
	}
}

func TestImportReporter404StopsRun(t *testing.T) {
	cs := newImportCaptureServer(t, http.StatusNotFound)
	client := branchdam.New(cs.srv.URL, "test-api-key-0123456789abcdef")

	ing := &scriptedIngester{
		run: func(_ context.Context, r *Runner, _ string) (ingest.CardResult, error) {
			// Wait for the initial 404 response.
			cs.waitForState(t, branchdam.ImportStateRunning)
			r.SetRunProgress(&RunProgress{RunProgress: ingest.RunProgress{FilesDone: 1, FilesTotal: 2}})
			r.SetPaused(true)
			time.Sleep(50 * time.Millisecond)
			r.SetPaused(false)
			return ingest.CardResult{}, nil
		},
	}

	r := NewRunner(ing, []string{"/media"}, "/tmp/local")
	ing.r = r
	r.SetImportReporter(client)
	r.setImportReportTiming(10*time.Millisecond, 2*time.Second)

	r.TriggerIngest(context.Background(), "/media/card-404")
	// Give the goroutine a moment to process Finish() if it hadn't stopped.
	time.Sleep(50 * time.Millisecond)

	if got := len(cs.snapshotCalls()); got != 1 {
		t.Fatalf("server received %d calls after 404, want 1", got)
	}
}

func TestImportReporterOfflineModeSendsNothing(t *testing.T) {
	cs := newImportCaptureServer(t, http.StatusNoContent)
	client := branchdam.New(cs.srv.URL, "test-api-key-0123456789abcdef")

	ing := &scriptedIngester{}
	r := NewRunner(ing, []string{"/media"}, "/tmp/local")
	ing.r = r
	r.SetImportReporter(client)
	r.SetArchiveProber(func(context.Context, string) (bool, ingest.HoldReason) { return false, "" })
	r.SetQueueDeps(&fakeQueueReader{}, nil, nil)

	sum := r.TriggerIngest(context.Background(), "/media/card-offline")
	if !sum.Offline {
		t.Fatalf("sum.Offline = false, want true")
	}
	time.Sleep(30 * time.Millisecond)
	if got := len(cs.snapshotCalls()); got != 0 {
		t.Fatalf("offline mode sent %d calls, want 0", got)
	}
}

func TestImportReporterHangingServerDoesNotDelayIngest(t *testing.T) {
	cs := newImportCaptureServer(t, http.StatusNoContent)
	cs.mu.Lock()
	cs.blockCh = make(chan struct{})
	cs.mu.Unlock()
	defer func() {
		close(cs.blockCh)
	}()

	client := branchdam.New(cs.srv.URL, "test-api-key-0123456789abcdef")
	ing := &scriptedIngester{
		run: func(_ context.Context, r *Runner, _ string) (ingest.CardResult, error) {
			r.SetRunProgress(&RunProgress{RunProgress: ingest.RunProgress{FilesDone: 1, FilesTotal: 1}})
			return ingest.CardResult{}, nil
		},
	}

	r := NewRunner(ing, []string{"/media"}, "/tmp/local")
	ing.r = r
	r.SetImportReporter(client)
	r.setImportReportTiming(2*time.Second, 50*time.Millisecond)

	start := time.Now()
	sum := r.TriggerIngest(context.Background(), "/media/card-hang")
	elapsed := time.Since(start)

	if sum.Err != nil {
		t.Fatalf("sum.Err = %v, want nil", sum.Err)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("ingest took %v with hanging report server, want < 200ms", elapsed)
	}
}

func TestImportReporterTruncatesLongSourceAndFile(t *testing.T) {
	cs := newImportCaptureServer(t, http.StatusNoContent)
	client := branchdam.New(cs.srv.URL, "test-api-key-0123456789abcdef")

	longSource := "/media/" + strings.Repeat("s", 1200)
	longFile := strings.Repeat("f", 1200) + ".MP4"

	ing := &scriptedIngester{
		run: func(_ context.Context, r *Runner, _ string) (ingest.CardResult, error) {
			cs.waitForState(t, branchdam.ImportStateRunning)
			r.SetProgress(&ingest.ProgressEvent{
				Path:       "/dest/" + longFile,
				Phase:      ingest.ProgressPhaseCopying,
				BytesDone:  10,
				TotalBytes: 100,
			})
			// Finishing the ingest clears CurrentFile, so wait for the progress snapshot first.
			progress := cs.waitForState(t, branchdam.ImportStateRunning)
			if got := utf8.RuneCountInString(progress.snap.CurrentFile); got != 1024 {
				t.Errorf("CurrentFile len = %d, want 1024", got)
			}
			return ingest.CardResult{}, nil
		},
	}

	r := NewRunner(ing, []string{"/media"}, "/tmp/local")
	ing.r = r
	r.SetImportReporter(client)
	r.setImportReportTiming(10*time.Millisecond, 2*time.Second)

	r.TriggerIngest(context.Background(), longSource)
	fin := cs.waitForState(t, branchdam.ImportStateFinished)

	if utf8.RuneCountInString(fin.snap.Source) != 1024 {
		t.Errorf("Source len = %d, want 1024", utf8.RuneCountInString(fin.snap.Source))
	}
}

type noopNodeClient struct{}

func (noopNodeClient) PostNodeCreatedWithUUID(_ context.Context, _ string, p branchdam.NodeCreatedPayload, _ string) (*branchdam.EventResponse, error) {
	return &branchdam.EventResponse{EventID: "evt-" + p.NodeUUID}, nil
}

func TestImportReporterRealEngineEndToEnd(t *testing.T) {
	cs := newImportCaptureServer(t, http.StatusNoContent)
	client := branchdam.New(cs.srv.URL, "test-api-key-0123456789abcdef")

	dir := t.TempDir()
	card := filepath.Join(dir, "card-01")
	localRoot := filepath.Join(dir, "local")
	archiveRoot := filepath.Join(dir, "archive")
	for _, d := range []string{card, localRoot, archiveRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(card, "IMG_0001.JPG"), []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}

	e := ingest.NewEngine(noopNodeClient{}, "agent-1", config.IngestConfig{
		LocalEditRoot: localRoot,
		ArchiveRoot:   archiveRoot,
		PathTemplate:  "2026/{original_name}",
	}, []config.PathMapping{{WorkstationPath: archiveRoot, ContainerPath: "/storage/archive"}})
	e.Exiftool = &ingest.Exiftool{}

	r := NewRunner(e, []string{dir}, localRoot)
	r.SetImportReporter(client)
	r.SetArchiveProber(func(context.Context, string) (bool, ingest.HoldReason) { return true, "" })
	r.setImportReportTiming(10*time.Millisecond, 2*time.Second)

	sum := r.TriggerIngest(context.Background(), card)
	if sum.Err != nil || sum.Submitted != 1 {
		t.Fatalf("sum = %+v, want Submitted=1 Err=nil", sum)
	}

	fin := cs.waitForState(t, branchdam.ImportStateFinished)
	if fin.snap.FilesDone != 1 || fin.snap.FilesTotal != 1 {
		t.Errorf("final FilesDone=%d FilesTotal=%d, want 1/1", fin.snap.FilesDone, fin.snap.FilesTotal)
	}
	if fin.snap.BytesDone != 11 || fin.snap.BytesTotal != 11 {
		t.Errorf("final BytesDone=%d BytesTotal=%d, want 11/11", fin.snap.BytesDone, fin.snap.BytesTotal)
	}
}

func TestImportReporterUnreachableUploadModeSendsNothing(t *testing.T) {
	cs := newImportCaptureServer(t, http.StatusNoContent)
	client := branchdam.New(cs.srv.URL, "test-api-key-0123456789abcdef")

	ing := &scriptedIngester{
		run: func(context.Context, *Runner, string) (ingest.CardResult, error) {
			return ingest.CardResult{}, nil
		},
	}
	r := NewRunner(ing, []string{"/media"}, "/tmp/local")
	ing.r = r
	r.SetImportReporter(client)
	r.SetArchiveProber(func(context.Context, string) (bool, ingest.HoldReason) { return false, "" })
	r.SetUploadMode(true)

	r.TriggerIngest(context.Background(), "/media/card-unreachable")
	time.Sleep(30 * time.Millisecond)
	if got := len(cs.snapshotCalls()); got != 0 {
		t.Fatalf("unreachable upload mode sent %d calls, want 0", got)
	}
}

func TestImportReporterRunErrorMarksFailed(t *testing.T) {
	cs := newImportCaptureServer(t, http.StatusNoContent)
	client := branchdam.New(cs.srv.URL, "test-api-key-0123456789abcdef")

	ing := &scriptedIngester{
		run: func(context.Context, *Runner, string) (ingest.CardResult, error) {
			return ingest.CardResult{}, errors.New("card unreadable")
		},
	}
	r := NewRunner(ing, []string{"/media"}, "/tmp/local")
	ing.r = r
	r.SetImportReporter(client)
	r.setImportReportTiming(10*time.Millisecond, 2*time.Second)

	sum := r.TriggerIngest(context.Background(), "/media/card-err")
	if sum.Err == nil {
		t.Fatal("expected sum.Err != nil")
	}
	cs.waitForState(t, branchdam.ImportStateFailed)
}

// TestImportReporterStorageFullMarksRunPaused: a run whose files were all
// held back by the server's 507 STORAGE_FULL ends as a paused import with
// the reason in currentPhase, not as finished, and the summary says why.
func TestImportReporterStorageFullMarksRunPaused(t *testing.T) {
	cs := newImportCaptureServer(t, http.StatusNoContent)
	client := branchdam.New(cs.srv.URL, "test-api-key-0123456789abcdef")

	ing := &scriptedIngester{
		run: func(context.Context, *Runner, string) (ingest.CardResult, error) {
			return ingest.CardResult{Files: []ingest.FileResult{
				{SourcePath: "/media/card/a.jpg", Queued: true, UploadQueueID: "q1", HoldReason: ingest.HoldStorageFull},
				{SourcePath: "/media/card/b.jpg", Queued: true, UploadQueueID: "q2", HoldReason: ingest.HoldStorageFull},
			}}, nil
		},
	}
	r := NewRunner(ing, []string{"/media"}, "/tmp/local")
	ing.r = r
	r.SetImportReporter(client)
	r.setImportReportTiming(10*time.Millisecond, 2*time.Second)

	sum := r.TriggerIngest(context.Background(), "/media/card")
	if sum.Err != nil || !sum.StorageFull || sum.Queued != 2 || sum.QueuedStorageFull != 2 || sum.Failed != 0 {
		t.Fatalf("sum = %+v, want 2 queued for a full server, no failures", sum)
	}
	paused := cs.waitForState(t, branchdam.ImportStatePaused)
	if paused.snap.CurrentPhase != "paused: server storage full" {
		t.Errorf("paused snapshot phase = %q", paused.snap.CurrentPhase)
	}
	for _, c := range cs.snapshotCalls() {
		if c.snap.State == branchdam.ImportStateFinished {
			t.Errorf("a storage-full run was reported finished")
		}
	}
	if got := queuedClause(sum); !strings.Contains(got, "server storage full") {
		t.Errorf("queuedClause = %q, want it to say the server is full", got)
	}
}

// TestIngestRefusedWhenServerHasNoRoomNotifiesAndFails: IngestCard's refusal
// (the run does not fit on the server) reaches the operator as a
// notification and a failed report, with no file counted.
func TestIngestRefusedWhenServerHasNoRoomNotifiesAndFails(t *testing.T) {
	cs := newImportCaptureServer(t, http.StatusNoContent)
	client := branchdam.New(cs.srv.URL, "test-api-key-0123456789abcdef")

	refusal := &ingest.InsufficientServerSpaceError{NeedBytes: 5 << 30, FreeBytes: 2 << 30}
	ing := &scriptedIngester{
		run: func(context.Context, *Runner, string) (ingest.CardResult, error) {
			return ingest.CardResult{}, refusal
		},
	}
	r := NewRunner(ing, []string{"/media"}, "/tmp/local")
	ing.r = r
	r.SetImportReporter(client)
	r.setImportReportTiming(10*time.Millisecond, 2*time.Second)
	var notified []string
	r.SetErrorNotifier(func(_, msg string) { notified = append(notified, msg) })

	sum := r.TriggerIngest(context.Background(), "/media/card")
	if !errors.Is(sum.Err, refusal) || sum.Submitted+sum.Queued+sum.Failed != 0 {
		t.Fatalf("sum = %+v, want the refusal and no files", sum)
	}
	if len(notified) != 1 || !strings.Contains(notified[0], "server storage full") || !strings.Contains(notified[0], "5.0 GiB") {
		t.Errorf("notifications = %q, want one naming the shortfall", notified)
	}
	cs.waitForState(t, branchdam.ImportStateFailed)
}

func TestServerStorageOf(t *testing.T) {
	if got := serverStorageOf(nil); got != (ServerStorage{}) {
		t.Errorf("no drain: %+v, want unknown", got)
	}
	ok := &DrainSummary{HandshakeOK: true, ServerSpaceKnown: true, ServerFreeBytes: 7, ServerTotalBytes: 10, ServerLowSpace: true}
	if got := serverStorageOf(ok); got != (ServerStorage{Known: true, FreeBytes: 7, TotalBytes: 10, LowSpace: true}) {
		t.Errorf("known: %+v", got)
	}
	old := &DrainSummary{HandshakeOK: true} // a server with no ingestTarget
	if got := serverStorageOf(old); got.Known || got.Full {
		t.Errorf("older server: %+v, want unknown, not full", got)
	}
	full := &DrainSummary{HandshakeOK: true, ServerSpaceKnown: true, ServerFreeBytes: 1, ServerTotalBytes: 10, StorageFull: true}
	if got := serverStorageOf(full); !got.Known || !got.Full {
		t.Errorf("full: %+v", got)
	}
	failed := &DrainSummary{HandshakeOK: false, ServerSpaceKnown: true, ServerFreeBytes: 7}
	if got := serverStorageOf(failed); got.Known {
		t.Errorf("failed handshake: %+v, want unknown", got)
	}
}
