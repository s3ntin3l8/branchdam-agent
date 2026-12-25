package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// flakyUploadServer is a branchDAM stand-in for POST /api/v1/agent/upload:
// it accepts the first `accept` uploads, then either drops the connection
// without an answer (down) or answers every upload with failStatus/failBody.
// Every other route is a 404 (the drain's handshake is log-only).
type flakyUploadServer struct {
	mu         sync.Mutex
	accept     int
	down       bool
	failStatus int
	failBody   string
	uploads    int // upload requests received, answered or not
	relPrefix  string
}

func (s *flakyUploadServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/v1/agent/upload" {
		http.NotFound(w, r)
		return
	}
	s.mu.Lock()
	s.uploads++
	n, accept, down, status, body, prefix := s.uploads, s.accept, s.down, s.failStatus, s.failBody, s.relPrefix
	s.mu.Unlock()
	data, _ := io.ReadAll(r.Body)
	if n > accept {
		if down {
			hj, ok := w.(http.Hijacker)
			if !ok {
				panic("no hijacker")
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
		return
	}
	if prefix == "" {
		prefix = "2026/"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(branchdam.UploadResponse{
		NodeUUID:     "srv-" + r.Header.Get("X-Filename"),
		Status:       "UPLOADED",
		BytesWritten: int64(len(data)),
		Blake3Hash:   blake3Bytes(data),
		RelativePath: prefix + r.Header.Get("X-Filename"),
	})
}

func (s *flakyUploadServer) set(f func(s *flakyUploadServer)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

func (s *flakyUploadServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.uploads
}

func startFlakyServer(t *testing.T, s *flakyUploadServer) *branchdam.Client {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return branchdam.New(srv.URL, "0123456789abcdef0123456789abcdef") // pragma: allowlist secret
}

func resultByName(t *testing.T, files []FileResult, name string) FileResult {
	t.Helper()
	for _, f := range files {
		if filepath.Base(f.SourcePath) == name {
			return f
		}
	}
	t.Fatalf("no result for %s", name)
	return FileResult{}
}

// TestUploadMidCardTransportErrorQueuesRest: a server that accepts the first
// file and then drops every connection. The first file is uploaded; the
// second's upload fails transport-class, so its verified copy is kept and
// queued and the pass latches -- the third file and its sidecar are queued
// without another request. Once the server is back, Drain uploads every row
// and moves each copy to the server's relativePath.
func TestUploadMidCardTransportErrorQueuesRest(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "first bytes", time.Time{})
	writeUploadCardFile(t, card, "IMG_0002.JPG", "second bytes", time.Time{})
	writeUploadCardFile(t, card, "IMG_0003.JPG", "third bytes", time.Time{})
	writeUploadCardFile(t, card, "IMG_0003.xmp", "<xmp/>", time.Time{})

	srv := &flakyUploadServer{accept: 1, down: true}
	client := startFlakyServer(t, srv)
	store, _ := openUploadQueue(t)
	e := newUploadEngine(client, localRoot)
	e.Queue = store
	var progressEvents []RunProgress
	e.RunProgress = func(rp RunProgress) {
		progressEvents = append(progressEvents, rp)
	}

	files := ingestOne(t, e, card)
	if len(progressEvents) == 0 {
		t.Fatal("expected RunProgress events during upload-mode ingest")
	}
	if last := progressEvents[len(progressEvents)-1]; last.FilesDone != 4 || last.FilesQueued != 3 || last.FilesFailed != 0 {
		t.Fatalf("last RunProgress = %+v, want FilesDone=4 FilesQueued=3 FilesFailed=0", last)
	}
	if got := srv.count(); got != 2 {
		t.Fatalf("upload requests = %d, want 2 (one accepted, one failed, then the latch)", got)
	}
	first := resultByName(t, files, "IMG_0001.JPG")
	if first.Err != nil || first.Queued || first.NodeUUID != "srv-IMG_0001.JPG" {
		t.Fatalf("first file = %+v, want uploaded", first)
	}
	queued := map[string]FileResult{}
	for _, name := range []string{"IMG_0002.JPG", "IMG_0003.JPG", "IMG_0003.xmp"} {
		fr := resultByName(t, files, name)
		if fr.Err != nil || !fr.Queued || fr.Deferred || fr.UploadQueueID == "" || fr.HoldReason != HoldUnreachable {
			t.Fatalf("%s = {Err:%v Queued:%v Deferred:%v QueueID:%q Hold:%q}, want queued as unreachable", name, fr.Err, fr.Queued, fr.Deferred, fr.UploadQueueID, fr.HoldReason)
		}
		if fr.SkipReason != "server unreachable -- queued, uploads automatically" {
			t.Errorf("%s SkipReason = %q", name, fr.SkipReason)
		}
		if _, err := os.Stat(fr.LocalPath); err != nil {
			t.Errorf("%s: verified local copy missing: %v", name, err)
		}
		queued[name] = fr
	}
	noAgentTemps(t, localRoot)

	rows := allRows(t, store)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	for _, r := range rows {
		if r.Origin != queue.OriginUpload || r.UploadStatus != queue.StatusPending {
			t.Errorf("row %+v, want a pending UPLOAD row", r)
		}
	}
	side := rowByNode(t, store, queued["IMG_0003.xmp"].UploadQueueID)
	if side.MasterNodeUUID != queued["IMG_0003.JPG"].UploadQueueID || side.Kind != queue.KindSidecar {
		t.Errorf("sidecar row master = %q kind = %s, want linked to IMG_0003.JPG's row", side.MasterNodeUUID, side.Kind)
	}

	// The server is back.
	srv.set(func(s *flakyUploadServer) { s.accept, s.relPrefix = 1<<20, "2026/2026-08-29/" })
	stats, err := Drain(context.Background(), client, store, "agent-1", nil)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if stats.UploadsDone != 3 || stats.UploadsFailed != 0 {
		t.Fatalf("stats = %+v, want 3 uploads done", stats)
	}
	for name, content := range map[string]string{"IMG_0002.JPG": "second bytes", "IMG_0003.JPG": "third bytes", "IMG_0003.xmp": "<xmp/>"} {
		want := filepath.Join(localRoot, "2026", "2026-08-29", name)
		if b, err := os.ReadFile(want); err != nil || string(b) != content {
			t.Errorf("%s at the server's path: %q, %v", name, b, err)
		}
		if _, err := os.Stat(queued[name].LocalPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still at its queued path: %v", name, err)
		}
	}
}

// TestUploadRefusalsStillFailTheFile: a server that answers -- with a
// CHECKSUM_MISMATCH or another 400 problem -- fails the file as before:
// nothing is queued, no copy kept, and the pass does not latch.
func TestUploadRefusalsStillFailTheFile(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"checksum mismatch", `{"code":"CHECKSUM_MISMATCH","title":"Bad Request","status":400,"detail":"hash differs"}`},
		{"400 problem", `{"title":"Bad Request","status":400,"detail":"invalid filename"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
			writeUploadCardFile(t, card, "IMG_0001.JPG", "first bytes", time.Time{})
			writeUploadCardFile(t, card, "IMG_0002.JPG", "second bytes", time.Time{})

			srv := &flakyUploadServer{failStatus: http.StatusBadRequest, failBody: tc.body}
			store, _ := openUploadQueue(t)
			e := newUploadEngine(startFlakyServer(t, srv), localRoot)
			e.Queue = store

			files := ingestOne(t, e, card)
			for _, fr := range files {
				if fr.Err == nil || fr.Queued || fr.Deferred || fr.HoldReason != "" {
					t.Errorf("%s = {Err:%v Queued:%v Deferred:%v Hold:%q}, want a failure", fr.SourcePath, fr.Err, fr.Queued, fr.Deferred, fr.HoldReason)
				}
			}
			if got := srv.count(); got != 2 {
				t.Errorf("upload requests = %d, want 2 (no latch on a refusal)", got)
			}
			if rows := allRows(t, store); len(rows) != 0 {
				t.Errorf("rows = %d, want none", len(rows))
			}
			_ = filepath.WalkDir(localRoot, func(p string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					t.Errorf("left %s behind", p)
				}
				return nil
			})
		})
	}
}

// TestUploadHoldFromContextQueuesWithoutUploading: the tray's "server
// unreachable at card insert" path -- WithUploadHold -- reads the card into
// verified copies and queues every upload without calling the server.
func TestUploadHoldFromContextQueuesWithoutUploading(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "first bytes", time.Time{})
	writeUploadCardFile(t, card, "IMG_0001.xmp", "<xmp/>", time.Time{})

	u := &recordingUploader{}
	store, _ := openUploadQueue(t)
	e := newUploadEngine(u, localRoot)
	e.Queue = store
	res, err := e.IngestCard(WithUploadHold(context.Background(), HoldUnreachable), card)
	if err != nil {
		t.Fatal(err)
	}
	if len(u.calls) != 0 {
		t.Fatalf("uploads = %d, want none", len(u.calls))
	}
	for _, fr := range res.Files {
		if fr.Err != nil || !fr.Queued || fr.HoldReason != HoldUnreachable {
			t.Errorf("%s = {Err:%v Queued:%v Hold:%q}", fr.SourcePath, fr.Err, fr.Queued, fr.HoldReason)
		}
	}
	if rows := allRows(t, store); len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}

	// Without a queue the same hold leaves the files Deferred, with the
	// unreachable re-insert text.
	e2 := newUploadEngine(u, filepath.Join(dir, "local2"))
	res, err = e2.IngestCard(WithUploadHold(context.Background(), HoldUnreachable), card)
	if err != nil {
		t.Fatal(err)
	}
	for _, fr := range res.Files {
		if !fr.Deferred || fr.HoldReason != HoldUnreachable || !strings.Contains(fr.SkipReason, "server unreachable") {
			t.Errorf("%s = {Deferred:%v Hold:%q SkipReason:%q}", fr.SourcePath, fr.Deferred, fr.HoldReason, fr.SkipReason)
		}
	}
}

// TestDrainStopsAfterATransportError: the first queued upload of a pass
// fails transport-class, so the pass sends no further rows. That row counts
// one attempt with backoff; the others are untouched until the next pass.
func TestDrainStopsAfterATransportError(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	for _, n := range []string{"IMG_0001.JPG", "IMG_0002.JPG", "IMG_0003.JPG"} {
		writeUploadCardFile(t, card, n, n+" bytes", time.Time{})
	}
	store, _ := openUploadQueue(t)
	ingestOne(t, meteredQueueEngine(t, localRoot, store), card)

	refused := &url.Error{Op: "Post", URL: "http://srv/api/v1/agent/upload", Err: syscall.ECONNREFUSED}
	client := &drainUploadClient{uploadErr: func(int, branchdam.UploadOptions) error { return refused }}
	now := time.Now()
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(now)); err != nil {
		t.Fatal(err)
	}
	if len(client.uploads) != 1 {
		t.Fatalf("uploads = %d, want 1 (the pass stops after a transport error)", len(client.uploads))
	}
	attempted := 0
	for _, r := range allRows(t, store) {
		if r.UploadStatus != queue.StatusPending {
			t.Errorf("row %s status = %s, want pending", r.NodeUUID, r.UploadStatus)
		}
		switch r.UploadAttempts {
		case 1:
			attempted++
			if r.UploadNextAttemptUnix <= now.Unix() {
				t.Errorf("attempt without backoff: %+v", r)
			}
		case 0:
		default:
			t.Errorf("row %s attempts = %d", r.NodeUUID, r.UploadAttempts)
		}
	}
	if attempted != 1 {
		t.Errorf("rows with an attempt = %d, want 1", attempted)
	}

	// A refusal (not transport-class) does not stop the pass.
	client2 := &drainUploadClient{uploadErr: func(int, branchdam.UploadOptions) error { return &branchdam.HTTPError{StatusCode: 429} }}
	if _, err := Drain(context.Background(), client2, store, "agent-1", fixedNow(now)); err != nil {
		t.Fatal(err)
	}
	if len(client2.uploads) != 2 {
		t.Errorf("uploads = %d, want the 2 rows not backing off", len(client2.uploads))
	}
}

// TestDrainContinuesAfterALocalReadError: a queued row whose local copy
// cannot be read counts an attempt with backoff, but the error is not an
// unreachable server: the pass goes on to the rows behind it.
func TestDrainContinuesAfterALocalReadError(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	for _, n := range []string{"IMG_0001.JPG", "IMG_0002.JPG", "IMG_0003.JPG"} {
		writeUploadCardFile(t, card, n, n+" bytes", time.Time{})
	}
	store, _ := openUploadQueue(t)
	ingestOne(t, meteredQueueEngine(t, localRoot, store), card)

	client := &unreadableFirstUploadClient{}
	now := time.Now()
	stats, err := Drain(context.Background(), client, store, "agent-1", fixedNow(now))
	if err != nil {
		t.Fatal(err)
	}
	if len(client.uploads) != 2 || stats.UploadsDone != 2 {
		t.Errorf("uploads = %d, done = %d, want the 2 readable rows sent", len(client.uploads), stats.UploadsDone)
	}
	backedOff := 0
	for _, r := range allRows(t, store) {
		if r.UploadStatus != queue.StatusPending {
			continue
		}
		backedOff++
		if r.UploadAttempts != 1 || r.UploadNextAttemptUnix <= now.Unix() {
			t.Errorf("unreadable row = %+v, want one attempt with backoff", r)
		}
	}
	if backedOff != 1 {
		t.Errorf("pending rows = %d, want 1", backedOff)
	}
}

// unreadableFirstUploadClient fails the first upload's local read with EIO,
// reported inside a *url.Error as the HTTP client does.
type unreadableFirstUploadClient struct {
	drainUploadClient
	calls int
}

func (u *unreadableFirstUploadClient) Upload(ctx context.Context, r io.Reader, opts branchdam.UploadOptions) (*branchdam.UploadResponse, error) {
	u.calls++
	if u.calls > 1 {
		return u.drainUploadClient.Upload(ctx, r, opts)
	}
	// Swap the file under Drain's own wrappers, so the error is marked (or
	// not) by exactly what Drain passed in.
	breakLocalRead(r)
	_, err := io.ReadAll(r)
	return nil, &url.Error{Op: "Post", URL: "http://srv/api/v1/agent/upload", Err: err}
}

// breakLocalRead makes the file under Drain's own body wrappers fail to
// read with EIO, keeping whichever wrappers Drain put around it.
func breakLocalRead(r io.Reader) {
	pr, ok := r.(*progressReader)
	if !ok {
		return
	}
	if lr, ok := pr.r.(localCopyReader); ok {
		lr.r = errReader{syscall.EIO}
		pr.r = lr
		return
	}
	pr.r = errReader{syscall.EIO}
}

// TestDrainContinuesAfterALocalReadErrorOverTus: the same over tus, through
// the real client's PATCH pipeline, which must keep the marker visible to
// errors.Is so the pass goes on to the rows behind.
func TestDrainContinuesAfterALocalReadErrorOverTus(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	for _, n := range []string{"IMG_0001.JPG", "IMG_0002.JPG", "IMG_0003.JPG"} {
		writeUploadCardFile(t, card, n, n+" bytes", time.Time{})
	}
	store, _ := openUploadQueue(t)
	ingestOne(t, meteredQueueEngine(t, localRoot, store), card)

	f := newTusFake(t)
	client := &unreadableFirstPatchClient{Client: f.client()}
	now := time.Now()
	stats, err := Drain(context.Background(), client, store, "agent-1", fixedNow(now), WithResumableUploadMinBytes(1))
	if err != nil {
		t.Fatal(err)
	}
	if client.patches != 3 || stats.UploadsDone != 2 || f.count("UPLOAD") != 0 {
		t.Errorf("patches = %d, done = %d, single uploads = %d, want 3, 2, 0", client.patches, stats.UploadsDone, f.count("UPLOAD"))
	}
	backedOff := 0
	for _, r := range allRows(t, store) {
		if r.UploadStatus != queue.StatusPending {
			continue
		}
		backedOff++
		if r.UploadAttempts != 1 || r.UploadNextAttemptUnix <= now.Unix() || r.UploadResumeURL == "" ||
			!strings.Contains(r.UploadLastError, errLocalCopyRead.Error()) {
			t.Errorf("unreadable row = %+v, want one local-read attempt with backoff and its URL kept", r)
		}
	}
	if backedOff != 1 {
		t.Errorf("pending rows = %d, want 1", backedOff)
	}
}

// unreadableFirstPatchClient is the real client, except that the local read
// fails under its first PATCH.
type unreadableFirstPatchClient struct {
	*branchdam.Client
	patches int
}

func (u *unreadableFirstPatchClient) TusPatch(ctx context.Context, uploadURL string, body io.Reader, offset, sizeBytes int64, opts branchdam.UploadOptions) (*branchdam.UploadResponse, error) {
	u.patches++
	if u.patches == 1 {
		breakLocalRead(body)
	}
	return u.Client.TusPatch(ctx, uploadURL, body, offset, sizeBytes, opts)
}

// TestUploadLocalReadErrorFailsTheFile: a read error of the agent's own
// local copy while it streams arrives inside a *url.Error, which on its own
// would read as transport-class. It must fail the file -- not queue a copy
// that could not be read and let the card eject.
func TestUploadLocalReadErrorFailsTheFile(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "first bytes", time.Time{})

	readErr := &url.Error{Op: "Post", URL: "http://srv/api/v1/agent/upload", Err: localCopyReader{r: errReader{syscall.EIO}}.mustErr()}
	u := &recordingUploader{err: readErr}
	store, _ := openUploadQueue(t)
	e := newUploadEngine(u, localRoot)
	e.Queue = store
	fr := ingestOne(t, e, card)[0]
	if fr.Err == nil || fr.Queued || fr.Deferred {
		t.Fatalf("result = {Err:%v Queued:%v Deferred:%v}, want a failure", fr.Err, fr.Queued, fr.Deferred)
	}
	if rows := allRows(t, store); len(rows) != 0 {
		t.Errorf("rows = %d, want none", len(rows))
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func (l localCopyReader) mustErr() error {
	_, err := l.Read(make([]byte, 1))
	return err
}
