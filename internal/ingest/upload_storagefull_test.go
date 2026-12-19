package ingest

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

const storageFullBody = `{"code":"STORAGE_FULL","title":"Insufficient Storage","status":507,"detail":"the server is out of disk space"}`

// TestUploadStorageFullQueuesRestWithoutRetries: a server answering 507
// STORAGE_FULL to the first upload. That file's verified copy is queued as
// an UPLOAD row with no attempt counted, the pass latches (no further
// request), and the rest of the card is queued -- nothing fails.
func TestUploadStorageFullQueuesRestWithoutRetries(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "first bytes", time.Time{})
	writeUploadCardFile(t, card, "IMG_0002.JPG", "second bytes", time.Time{})
	writeUploadCardFile(t, card, "IMG_0002.xmp", "<xmp/>", time.Time{})

	srv := &flakyUploadServer{failStatus: http.StatusInsufficientStorage, failBody: storageFullBody}
	client := startFlakyServer(t, srv)
	store, _ := openUploadQueue(t)
	e := newUploadEngine(client, localRoot)
	e.Queue = store

	files := ingestOne(t, e, card)
	if got := srv.count(); got != 1 {
		t.Fatalf("upload requests = %d, want 1 (the 507 latches the pass)", got)
	}
	for _, name := range []string{"IMG_0001.JPG", "IMG_0002.JPG", "IMG_0002.xmp"} {
		fr := resultByName(t, files, name)
		if fr.Err != nil || !fr.Queued || fr.Deferred || fr.UploadQueueID == "" || fr.HoldReason != HoldStorageFull {
			t.Fatalf("%s = {Err:%v Queued:%v Deferred:%v QueueID:%q Hold:%q}, want queued as storage-full", name, fr.Err, fr.Queued, fr.Deferred, fr.UploadQueueID, fr.HoldReason)
		}
		if !strings.Contains(fr.SkipReason, "server storage full") {
			t.Errorf("%s SkipReason = %q", name, fr.SkipReason)
		}
	}
	rows := allRows(t, store)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	for _, r := range rows {
		if r.Origin != queue.OriginUpload || r.UploadStatus != queue.StatusPending || r.UploadAttempts != 0 {
			t.Errorf("row %+v, want a pending UPLOAD row with no attempts", r)
		}
	}
}

// TestIsStorageFull: the problem code, and a tus route's plain-text 507
// body, are STORAGE_FULL; any other failure is not.
func TestIsStorageFull(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"problem code", &branchdam.HTTPError{StatusCode: 507, Body: storageFullBody}, true},
		{"tus plain text", &branchdam.HTTPError{StatusCode: 507, Body: "STORAGE_FULL: no room for 5 GiB"}, true},
		{"wrapped", errors.Join(errors.New("x"), &branchdam.HTTPError{StatusCode: 507, Body: storageFullBody}), true},
		{"bare 507", &branchdam.HTTPError{StatusCode: 507, Body: "Insufficient Storage"}, false},
		{"other 5xx", &branchdam.HTTPError{StatusCode: 500, Body: "boom"}, false},
		{"nil", nil, false},
	} {
		if got := branchdam.IsStorageFull(tc.err); got != tc.want {
			t.Errorf("%s: IsStorageFull = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestDrainStorageFullKeepsRowsPending: a queued upload answered 507 counts
// no attempt and sets no backoff, stops the pass, and reports StorageFull;
// a later pass whose server has room sends it.
func TestDrainStorageFullKeepsRowsPending(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "first bytes", time.Time{})
	writeUploadCardFile(t, card, "IMG_0002.JPG", "second bytes", time.Time{})

	srv := &flakyUploadServer{down: true} // down at ingest: both rows queued
	client := startFlakyServer(t, srv)
	store, _ := openUploadQueue(t)
	e := newUploadEngine(client, localRoot)
	e.Queue = store
	ingestOne(t, e, card)

	srv.set(func(s *flakyUploadServer) {
		s.down, s.failStatus, s.failBody = false, http.StatusInsufficientStorage, storageFullBody
	})
	before := srv.count()
	for pass := 0; pass < 3; pass++ {
		stats, err := Drain(context.Background(), client, store, "agent-1", nil)
		if err != nil {
			t.Fatalf("Drain: %v", err)
		}
		if !stats.StorageFull || stats.UploadsDone != 0 || stats.UploadsFailed != 0 {
			t.Fatalf("pass %d stats = %+v, want StorageFull and nothing done or failed", pass, stats)
		}
	}
	if got := srv.count() - before; got != 3 {
		t.Errorf("upload requests over 3 passes = %d, want 3 (one each: the 507 stops the pass)", got)
	}
	for _, r := range allRows(t, store) {
		if r.UploadStatus != queue.StatusPending || r.UploadAttempts != 0 || r.UploadNextAttemptUnix != 0 {
			t.Errorf("row %+v, want pending with no attempt and no backoff", r)
		}
	}

	srv.set(func(s *flakyUploadServer) { s.accept = 1 << 20 })
	stats, err := Drain(context.Background(), client, store, "agent-1", nil)
	if err != nil || stats.StorageFull || stats.UploadsDone != 2 {
		t.Fatalf("after space is freed: stats = %+v, err = %v, want 2 uploads done", stats, err)
	}
}

// spaceClient answers the handshake with a fixed ingestTarget (or none).
type spaceClient struct {
	nodeCreator
	target *branchdam.IngestTarget
	err    error
	calls  int
}

func (c *spaceClient) Handshake(context.Context, branchdam.HandshakeRequest) (*branchdam.HandshakeResponse, error) {
	c.calls++
	if c.err != nil {
		return nil, c.err
	}
	return &branchdam.HandshakeResponse{OK: true, IngestTarget: c.target}, nil
}

// TestIngestCardRefusedWhenItDoesNotFitTheServer: a card larger than the
// server's free space (less the margin) is refused before any upload and
// before any local copy; one that fits, or an unknown free space, goes on.
func TestIngestCardRefusedWhenItDoesNotFitTheServer(t *testing.T) {
	const content = "0123456789"
	run := func(t *testing.T, sc *spaceClient) (CardResult, *flakyUploadServer, string, error) {
		t.Helper()
		dir := t.TempDir()
		card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
		writeUploadCardFile(t, card, "IMG_0001.JPG", content, time.Time{})
		writeUploadCardFile(t, card, "IMG_0002.JPG", content, time.Time{})
		srv := &flakyUploadServer{accept: 1 << 20}
		e := newUploadEngine(startFlakyServer(t, srv), localRoot)
		e.Client = sc
		res, err := e.IngestCard(context.Background(), card)
		return res, srv, localRoot, err
	}

	t.Run("does not fit", func(t *testing.T) {
		sc := &spaceClient{target: &branchdam.IngestTarget{FreeBytes: ServerSpaceMargin + 19, TotalBytes: 1 << 40}}
		res, srv, localRoot, err := run(t, sc)
		var noRoom *InsufficientServerSpaceError
		if !errors.As(err, &noRoom) || noRoom.NeedBytes != 20 || noRoom.FreeBytes != ServerSpaceMargin+19 {
			t.Fatalf("err = %v, want an InsufficientServerSpaceError for 20 bytes", err)
		}
		if !strings.Contains(err.Error(), "server storage full") {
			t.Errorf("message %q does not say why", err)
		}
		if len(res.Files) != 0 || srv.count() != 0 {
			t.Errorf("files = %d, uploads = %d, want nothing done", len(res.Files), srv.count())
		}
		noAgentTemps(t, localRoot)
	})
	t.Run("fits exactly", func(t *testing.T) {
		sc := &spaceClient{target: &branchdam.IngestTarget{FreeBytes: ServerSpaceMargin + 20, TotalBytes: 1 << 40}}
		res, srv, _, err := run(t, sc)
		if err != nil || len(res.Files) != 2 || srv.count() != 2 {
			t.Fatalf("err = %v, files = %d, uploads = %d, want both uploaded", err, len(res.Files), srv.count())
		}
	})
	t.Run("another target location fails open", func(t *testing.T) {
		// ingestTarget describes the default disk only; a configured
		// target elsewhere has unknown free space.
		dir := t.TempDir()
		card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
		writeUploadCardFile(t, card, "IMG_0001.JPG", content, time.Time{})
		srv := &flakyUploadServer{accept: 1 << 20}
		e := newUploadEngine(startFlakyServer(t, srv), localRoot)
		e.Client = &spaceClient{target: &branchdam.IngestTarget{StorageLocationID: 3, FreeBytes: ServerSpaceMargin, TotalBytes: 1 << 40}}
		e.Ingest.UploadTargetLocationID = 7
		if _, err := e.IngestCard(context.Background(), card); err != nil || srv.count() != 1 {
			t.Fatalf("err = %v, uploads = %d, want the run to go ahead", err, srv.count())
		}
	})
	t.Run("unknown free space fails open", func(t *testing.T) {
		for _, sc := range []*spaceClient{{}, {err: errors.New("handshake: connection refused")}} {
			_, srv, _, err := run(t, sc)
			if err != nil || srv.count() != 2 {
				t.Fatalf("err = %v, uploads = %d, want the run to go ahead", err, srv.count())
			}
		}
	})
}

// TestDrainHoldsUploadsWhileTheHandshakeShowsNoRoom: with the handshake's
// free space inside the margin the upload phase is skipped altogether (no
// request, no attempt); once it shows room the rows go.
func TestDrainHoldsUploadsWhileTheHandshakeShowsNoRoom(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "first bytes", time.Time{})
	srv := &flakyUploadServer{down: true}
	client := startFlakyServer(t, srv)
	store, _ := openUploadQueue(t)
	e := newUploadEngine(client, localRoot)
	e.Queue = store
	ingestOne(t, e, card)
	srv.set(func(s *flakyUploadServer) { s.down, s.accept = false, 1<<20 })
	before := srv.count()

	full := &drainHandshake{Client: client, target: &branchdam.IngestTarget{FreeBytes: ServerSpaceMargin, TotalBytes: 1 << 40}}
	stats, err := Drain(context.Background(), full, store, "agent-1", nil)
	if err != nil || !stats.StorageFull || !stats.ServerSpaceKnown || stats.ServerFreeBytes != ServerSpaceMargin || stats.UploadsDone != 0 {
		t.Fatalf("full: stats = %+v, err = %v", stats, err)
	}
	if srv.count() != before {
		t.Errorf("an upload was attempted while the server was full")
	}

	room := &drainHandshake{Client: client, target: &branchdam.IngestTarget{FreeBytes: 100 * ServerSpaceMargin, TotalBytes: 1 << 40}}
	stats, err = Drain(context.Background(), room, store, "agent-1", nil)
	if err != nil || stats.StorageFull || stats.UploadsDone != 1 {
		t.Fatalf("with room: stats = %+v, err = %v, want the upload done", stats, err)
	}
}

// drainHandshake wraps the real client but answers the handshake itself.
type drainHandshake struct {
	*branchdam.Client
	target *branchdam.IngestTarget
}

func (d *drainHandshake) Handshake(context.Context, branchdam.HandshakeRequest) (*branchdam.HandshakeResponse, error) {
	return &branchdam.HandshakeResponse{OK: true, IngestTarget: d.target}, nil
}

// TestDrainFullDefaultDiskStillSendsRowsForAnotherLocation: the handshake's
// ingestTarget is the default disk; a queued row naming another location is
// not held by it.
func TestDrainFullDefaultDiskStillSendsRowsForAnotherLocation(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "first bytes", time.Time{})
	srv := &flakyUploadServer{down: true}
	client := startFlakyServer(t, srv)
	store, _ := openUploadQueue(t)
	e := newUploadEngine(client, localRoot)
	e.Queue = store
	e.Ingest.UploadTargetLocationID = 7
	ingestOne(t, e, card)
	srv.set(func(s *flakyUploadServer) { s.down, s.accept = false, 1<<20 })

	full := &drainHandshake{Client: client, target: &branchdam.IngestTarget{StorageLocationID: 3, FreeBytes: ServerSpaceMargin, TotalBytes: 1 << 40}}
	stats, err := Drain(context.Background(), full, store, "agent-1", nil)
	if err != nil || stats.UploadsDone != 1 {
		t.Fatalf("stats = %+v, err = %v, want the row for location 7 uploaded", stats, err)
	}
}

// TestDrainFullDefaultDiskHoldsRowsNamingThatLocation: a queued row whose
// location equals the handshake's ingestTarget location is held like a
// default-target row.
func TestDrainFullDefaultDiskHoldsRowsNamingThatLocation(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "first bytes", time.Time{})
	srv := &flakyUploadServer{down: true}
	client := startFlakyServer(t, srv)
	store, _ := openUploadQueue(t)
	e := newUploadEngine(client, localRoot)
	e.Queue = store
	e.Ingest.UploadTargetLocationID = 3
	ingestOne(t, e, card)
	srv.set(func(s *flakyUploadServer) { s.down, s.accept = false, 1<<20 })
	before := srv.count()

	full := &drainHandshake{Client: client, target: &branchdam.IngestTarget{StorageLocationID: 3, FreeBytes: ServerSpaceMargin, TotalBytes: 1 << 40}}
	stats, err := Drain(context.Background(), full, store, "agent-1", nil)
	if err != nil || !stats.StorageFull || stats.UploadsDone != 0 {
		t.Fatalf("stats = %+v, err = %v, want the row held", stats, err)
	}
	if srv.count() != before {
		t.Errorf("an upload was attempted for a row on the full location")
	}
	if rows, err := store.Pending(context.Background()); err != nil || len(rows) != 1 {
		t.Fatalf("pending = %d, err = %v, want the row still pending", len(rows), err)
	}
}
