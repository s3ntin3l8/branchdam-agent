package ingest

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// hookArchiveVerify replaces the archive verify with one that runs before and
// then the real Verify, so a test can end a context while a copy is verifying.
func hookArchiveVerify(t *testing.T, before func()) {
	t.Helper()
	orig := archiveVerifyFn
	t.Cleanup(func() { archiveVerifyFn = orig })
	archiveVerifyFn = func(path, want string, opts ...WriteOption) (VerifyResult, error) {
		before()
		return Verify(path, want, opts...)
	}
}

// TestDrainArchiveCopyOutlivesThePassDeadline: copies that outlast the pass
// context are all recorded, and a queued upload in the same pass still goes
// out.
func TestDrainArchiveCopyOutlivesThePassDeadline(t *testing.T) {
	dir := t.TempDir()
	card := filepath.Join(dir, "card")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "queued bytes", time.Time{})
	store, _ := openUploadQueue(t)
	upload := ingestOne(t, meteredQueueEngine(t, filepath.Join(dir, "uploadlocal"), store), card)[0].UploadQueueID
	seedMediaRow(t, store, dir, "uuid-a", []byte("first"))
	seedMediaRow(t, store, dir, "uuid-b", []byte("second"))

	// The pass context ends while the first copy is verifying, not on a timer,
	// so the phases before it can never race the deadline on a loaded machine.
	pass, cancel := context.WithCancel(context.Background())
	defer cancel()
	hookArchiveVerify(t, cancel)

	client := &drainUploadClient{}
	stats, err := Drain(pass, client, store, "agent-1", nil, WithUploadContext(context.Background()))
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if stats.ArchiveCopiesDone != 2 || stats.UploadsDone != 1 {
		t.Fatalf("stats = %+v, want 2 copies and 1 upload", stats)
	}
	for _, node := range []string{"uuid-a", "uuid-b"} {
		if r := rowByNode(t, store, node); r.ArchiveCopyStatus != queue.StatusDone {
			t.Errorf("%s archive copy = %s, want DONE", node, r.ArchiveCopyStatus)
		}
	}
	if r := rowByNode(t, store, upload); r.UploadStatus != queue.StatusDone {
		t.Errorf("upload = %s, want DONE", r.UploadStatus)
	}
}

// TestDrainCancelledArchiveCopyIsNotAnAttempt: when the lifetime context ends
// mid-copy the row stays untouched and no later row is started.
func TestDrainCancelledArchiveCopyIsNotAnAttempt(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	seedMediaRow(t, store, dir, "uuid-a", []byte("first"))
	seedMediaRow(t, store, dir, "uuid-b", []byte("second"))

	life, stop := context.WithCancel(context.Background())
	defer stop()
	verifies := 0
	hookArchiveVerify(t, func() { verifies++; stop() })

	stats, err := Drain(context.Background(), &fakeDrainClient{}, store, "agent-1", nil, WithUploadContext(life))
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if verifies != 1 || stats.ArchiveCopiesDone != 0 {
		t.Fatalf("verifies = %d, stats = %+v, want one cancelled copy and no other", verifies, stats)
	}
	for _, node := range []string{"uuid-a", "uuid-b"} {
		r := rowByNode(t, store, node)
		if r.ArchiveCopyStatus != queue.StatusPending || r.ArchiveCopyAttempts != 0 || r.ArchiveCopyLastError != "" {
			t.Errorf("%s = %s/%d/%q, want an untouched PENDING row", node, r.ArchiveCopyStatus, r.ArchiveCopyAttempts, r.ArchiveCopyLastError)
		}
	}
}

// TestDrainCopiesARowWhoseBackoffExpiredDuringThePass: a row that is not yet
// due when the pass starts is still copied if an earlier copy outlasts its
// backoff.
func TestDrainCopiesARowWhoseBackoffExpiredDuringThePass(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	seedMediaRow(t, store, dir, "uuid-a", []byte("first"))
	seedMediaRow(t, store, dir, "uuid-b", []byte("second"))

	clock := time.Unix(1_800_000_000, 0)
	if err := store.MarkArchiveCopyAttempt(context.Background(), "uuid-b", "earlier failure", clock.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// The first copy takes longer than uuid-b's backoff.
	hookArchiveVerify(t, func() { clock = clock.Add(2 * time.Minute) })

	stats, err := Drain(context.Background(), &fakeDrainClient{}, store, "agent-1", func() time.Time { return clock })
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if stats.ArchiveCopiesDone != 2 {
		t.Fatalf("ArchiveCopiesDone = %d, want 2", stats.ArchiveCopiesDone)
	}
}
