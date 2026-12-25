package ingest

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s: want it absent, Lstat = %v", path, err)
	}
}

// drainOnce runs a pass with the archive root set and returns the row.
func drainOnce(t *testing.T, client drainClient, store *queue.Store, root, uuid string, now time.Time) queue.Record {
	t.Helper()
	ctx := context.Background()
	if _, err := Drain(ctx, client, store, "agent-1", fixedNow(now), WithArchiveRoot(root)); err != nil {
		t.Fatal(err)
	}
	rec, _, err := store.ByNodeUUID(ctx, uuid)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestDrainMissingArchiveRootIsNotCreated(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	seedMediaRow(t, store, dir, "uuid-1", []byte("hello"))
	root := filepath.Join(dir, "archive")
	now := time.Unix(1_800_000_000, 0)

	rec := drainOnce(t, &fakeDrainClient{}, store, root, "uuid-1", now)
	if rec.ArchiveCopyStatus != queue.StatusPending || rec.ArchiveCopyAttempts != 1 {
		t.Fatalf("status = %q, attempts = %d, want PENDING after 1", rec.ArchiveCopyStatus, rec.ArchiveCopyAttempts)
	}
	assertAbsent(t, root)

	// Mounted: a new, empty archive with nothing archived before takes it.
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	rec = drainOnce(t, &fakeDrainClient{}, store, root, "uuid-1", now.Add(backoffCap))
	if rec.ArchiveCopyStatus != queue.StatusDone {
		t.Fatalf("status = %q, want DONE (last error %q)", rec.ArchiveCopyStatus, rec.ArchiveCopyLastError)
	}
}

// An empty mount-point folder, after copies were archived under it.
func TestDrainEmptyArchiveRootWithArchivedRowsIsUnavailable(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	root := filepath.Join(dir, "archive")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	seedMediaRow(t, store, dir, "uuid-done", []byte("first"))
	drainOnce(t, &fakeDrainClient{}, store, root, "uuid-done", now)
	if err := os.Remove(filepath.Join(root, "uuid-done.bin")); err != nil {
		t.Fatal(err)
	}

	seedMediaRow(t, store, dir, "uuid-2", []byte("second"))
	rec := drainOnce(t, &fakeDrainClient{}, store, root, "uuid-2", now.Add(time.Second))
	if rec.ArchiveCopyStatus != queue.StatusPending {
		t.Fatalf("status = %q, want PENDING", rec.ArchiveCopyStatus)
	}
	assertAbsent(t, filepath.Join(root, "uuid-2.bin"))
}

func TestDrainRequeuesVanishedArchiveCopy(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	root := filepath.Join(dir, "archive")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	// Something else on the share, so it doesn't look unmounted.
	if err := os.WriteFile(filepath.Join(root, "other"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	seedMediaRow(t, store, dir, "uuid-1", []byte("hello"))
	archivePath := filepath.Join(root, "uuid-1.bin")

	client := &fakeDrainClient{rebase: func(req branchdam.RebaseRequest) (*branchdam.RebaseResponse, error) {
		if _, err := os.Stat(archivePath); err != nil {
			return nil, &branchdam.HTTPError{StatusCode: 400, Body: `{"title":"Bad Request","status":400,"detail":"rebase to read-only tier TIER3_MASTER_ARCHIVE refused for path \"/a\": no file exists there yet"}`}
		}
		return &branchdam.RebaseResponse{NodeUUID: req.NodeUUID}, nil
	}}
	now := time.Unix(1_800_000_000, 0)
	drainOnce(t, client, store, root, "uuid-1", now)
	if err := os.Remove(archivePath); err != nil {
		t.Fatal(err)
	}

	// The share is gone too: nothing can be concluded, so the row stays DONE.
	rec := drainOnce(t, client, store, filepath.Join(dir, "unmounted"), "uuid-1", now.Add(MinRebaseDwell))
	if rec.ArchiveCopyStatus != queue.StatusDone {
		t.Fatalf("status with the archive unavailable = %q, want DONE", rec.ArchiveCopyStatus)
	}

	rec = drainOnce(t, client, store, root, "uuid-1", now.Add(backoffCap))
	if rec.ArchiveCopyStatus != queue.StatusPending || rec.RebaseStatus != queue.StatusPending {
		t.Fatalf("archive = %q, rebase = %q, want both PENDING", rec.ArchiveCopyStatus, rec.RebaseStatus)
	}
	rec = drainOnce(t, client, store, root, "uuid-1", now.Add(3*backoffCap))
	if rec.ArchiveCopyStatus != queue.StatusDone || rec.RebaseStatus != queue.StatusDone {
		t.Fatalf("archive = %q, rebase = %q, want both DONE", rec.ArchiveCopyStatus, rec.RebaseStatus)
	}
	if _, err := os.Stat(archivePath); err != nil {
		t.Fatalf("archive copy was not restored: %v", err)
	}
}

func TestDualWriteArchiveRoot(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "archive")
	archivePath := filepath.Join(root, "2026", "01", "a.bin")
	localPath := filepath.Join(dir, "local", "a.bin")

	_, err := DualWrite(src, archivePath, localPath, withArchiveRoot(root, nil))
	if !errors.Is(err, ErrArchiveUnavailable) {
		t.Fatalf("err = %v, want ErrArchiveUnavailable", err)
	}
	assertAbsent(t, root)
	assertAbsent(t, localPath)

	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := DualWrite(src, archivePath, localPath, withArchiveRoot(root, nil)); err != nil {
		t.Fatal(err)
	}
}
