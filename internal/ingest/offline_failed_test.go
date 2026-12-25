package ingest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// queuedOfflineFile ingests a one-file card offline and returns the engine,
// card root and the file's queue row.
func queuedOfflineFile(t *testing.T) (*Engine, string, queue.Record) {
	t.Helper()
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	if err := os.MkdirAll(cardRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(cardRoot, "IMG_0001.jpg")
	if err := os.WriteFile(src, []byte("original-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := openStoreT(t)
	e := newOfflineTestEngine(t, failingClient{}, filepath.Join(dir, "archive"), filepath.Join(dir, "local"), "/storage/staging/agent-1", store)
	if _, err := e.IngestCardOffline(context.Background(), cardRoot); err != nil {
		t.Fatal(err)
	}
	rec, found, err := store.BySourcePath(context.Background(), src)
	if err != nil || !found {
		t.Fatalf("BySourcePath: found=%v err=%v", found, err)
	}
	return e, cardRoot, rec
}

func reingestOne(t *testing.T, e *Engine, cardRoot string) OfflineFileResult {
	t.Helper()
	res, err := e.IngestCardOffline(context.Background(), cardRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 1 {
		t.Fatalf("files = %d, want 1", len(res.Files))
	}
	return res.Files[0]
}

// failArchiveCopy runs the real archive copy and records its error the way
// Drain does.
func failArchiveCopy(t *testing.T, e *Engine, rec queue.Record) {
	t.Helper()
	err := CopyToArchive(rec.LocalPath, rec.ArchivePath, rec.FullHash)
	if err == nil {
		t.Fatal("CopyToArchive succeeded, want a failure")
	}
	if err := e.Queue.MarkArchiveCopyFailed(context.Background(), rec.NodeUUID, err.Error()); err != nil {
		t.Fatal(err)
	}
}

func TestIngestCardOfflineReplacesEditedLocalCopy(t *testing.T) {
	ctx := context.Background()
	e, cardRoot, rec := queuedOfflineFile(t)
	if err := os.WriteFile(rec.LocalPath, []byte("edited-bytes!!"), 0o644); err != nil {
		t.Fatal(err)
	}
	failArchiveCopy(t, e, rec)
	// A file already at the first suffixed name must be left alone too.
	taken := filepath.Join(filepath.Dir(rec.LocalPath), SuffixedFilename(filepath.Base(rec.LocalPath), "_2"))
	if err := os.WriteFile(taken, []byte("someone else"), 0o644); err != nil {
		t.Fatal(err)
	}

	fr := reingestOne(t, e, cardRoot)
	if fr.Err != nil || fr.Outcome() != OfflineOutcomeResumed || !fr.LocalVerify.Verified {
		t.Fatalf("outcome = %v err = %v verify = %+v", fr.Outcome(), fr.Err, fr.LocalVerify)
	}
	row, _, err := e.Queue.ByNodeUUID(ctx, rec.NodeUUID)
	if err != nil {
		t.Fatal(err)
	}
	if row.ArchiveCopyStatus != queue.StatusPending || row.LocalPath != fr.LocalPath || row.LocalPath == rec.LocalPath || row.LocalPath == taken {
		t.Fatalf("row status = %s local = %s (result %s)", row.ArchiveCopyStatus, row.LocalPath, fr.LocalPath)
	}
	for path, want := range map[string]string{rec.LocalPath: "edited-bytes!!", taken: "someone else", row.LocalPath: "original-bytes"} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Errorf("%s = %q (err %v), want %q", path, got, err, want)
		}
	}
	if err := CopyToArchive(row.LocalPath, row.ArchivePath, row.FullHash); err != nil {
		t.Fatalf("archive copy from the replacement: %v", err)
	}
}

// A failed step that a new local copy cannot fix must fail the file, so the
// card is not reported safe to eject.
func TestIngestCardOfflineFailedStepIsNotResumed(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		fail func(t *testing.T, e *Engine, rec queue.Record) string // returns the reason
	}{
		{"archive conflict", func(t *testing.T, e *Engine, rec queue.Record) string {
			if err := os.MkdirAll(filepath.Dir(rec.ArchivePath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(rec.ArchivePath, []byte("another card's master"), 0o644); err != nil {
				t.Fatal(err)
			}
			failArchiveCopy(t, e, rec)
			return ErrArchiveConflict.Error()
		}},
		{"rebase", func(t *testing.T, e *Engine, rec queue.Record) string {
			if err := e.Queue.MarkRebaseFailed(ctx, rec.NodeUUID, "node is archived"); err != nil {
				t.Fatal(err)
			}
			return "node is archived"
		}},
		{"upload", func(t *testing.T, e *Engine, rec queue.Record) string {
			// A newer UPLOAD row for the same card file wins BySourcePath.
			if err := e.Queue.InsertPending(ctx, queue.NewRecord{
				NodeUUID: "upload-row", Kind: queue.KindMedia, Origin: queue.OriginUpload,
				SourcePath: rec.SourcePath, LocalPath: rec.LocalPath,
				SizeBytes: rec.SizeBytes, MtimeUnix: rec.MtimeUnix, FullHash: rec.FullHash,
			}); err != nil {
				t.Fatal(err)
			}
			if err := e.Queue.MarkUploadFailed(ctx, "upload-row", "hash refused"); err != nil {
				t.Fatal(err)
			}
			return "hash refused"
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e, cardRoot, rec := queuedOfflineFile(t)
			reason := tc.fail(t, e, rec)

			fr := reingestOne(t, e, cardRoot)
			if fr.Outcome() != OfflineOutcomeFailed || fr.Err == nil || !strings.Contains(fr.Err.Error(), reason) {
				t.Fatalf("outcome = %v err = %v, want a failure naming %q", fr.Outcome(), fr.Err, reason)
			}
			entries, err := os.ReadDir(filepath.Dir(rec.LocalPath))
			if err != nil || len(entries) != 1 {
				t.Errorf("local dir = %v (err %v), want only the first copy", entries, err)
			}
		})
	}
}

// A card that comes back under another path has no row for its source, but
// its identical local copy is still claimed by the failed one.
func TestIngestCardOfflineFailedStepAtAnotherMountPath(t *testing.T) {
	e, cardRoot, rec := queuedOfflineFile(t)
	if err := e.Queue.MarkRebaseFailed(context.Background(), rec.NodeUUID, "node is archived"); err != nil {
		t.Fatal(err)
	}
	moved := cardRoot + "-remounted"
	if err := os.Rename(cardRoot, moved); err != nil {
		t.Fatal(err)
	}

	fr := reingestOne(t, e, moved)
	if fr.Outcome() != OfflineOutcomeFailed || fr.Err == nil || !strings.Contains(fr.Err.Error(), "node is archived") {
		t.Fatalf("outcome = %v err = %v", fr.Outcome(), fr.Err)
	}
}

// A name that is free on disk but claimed by another row is not free: the
// replacement must not take over that row's path.
func TestIngestCardOfflineReplacementSkipsClaimedName(t *testing.T) {
	ctx := context.Background()
	e, cardRoot, rec := queuedOfflineFile(t)
	if err := os.WriteFile(rec.LocalPath, []byte("edited-bytes!!"), 0o644); err != nil {
		t.Fatal(err)
	}
	failArchiveCopy(t, e, rec)
	dir, base := filepath.Split(rec.LocalPath)
	claimed := filepath.Join(dir, SuffixedFilename(base, "_2"))
	if err := e.Queue.InsertPending(ctx, queue.NewRecord{
		NodeUUID: "other-row", Kind: queue.KindMedia, Origin: queue.OriginUpload,
		SourcePath: "other-source", LocalPath: claimed,
	}); err != nil {
		t.Fatal(err)
	}

	fr := reingestOne(t, e, cardRoot)
	if want := filepath.Join(dir, SuffixedFilename(base, "_3")); fr.Err != nil || fr.LocalPath != want {
		t.Fatalf("local = %s err = %v, want %s", fr.LocalPath, fr.Err, want)
	}
	other, found, err := e.Queue.ByLocalPath(ctx, claimed)
	if err != nil || !found || other.NodeUUID != "other-row" {
		t.Errorf("claim on %s = %q (found %v, err %v), want other-row", claimed, other.NodeUUID, found, err)
	}
}

// A row that left FAILED after it was read (here it is still PENDING against a
// stale record) is not re-pointed, and the fresh copy is removed.
func TestReplaceLocalCopyRowNoLongerFailed(t *testing.T) {
	ctx := context.Background()
	e, _, rec := queuedOfflineFile(t)
	info, err := os.Stat(rec.SourcePath)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := e.replaceLocalCopy(ctx, rec.SourcePath, info, rec); err == nil || !strings.Contains(err.Error(), "row changed") {
		t.Fatalf("err = %v, want the row-changed error", err)
	}
	row, _, err := e.Queue.ByNodeUUID(ctx, rec.NodeUUID)
	if err != nil {
		t.Fatal(err)
	}
	if row.LocalPath != rec.LocalPath {
		t.Errorf("row local = %s, want %s", row.LocalPath, rec.LocalPath)
	}
	entries, err := os.ReadDir(filepath.Dir(rec.LocalPath))
	if err != nil || len(entries) != 1 {
		t.Errorf("local dir = %v (err %v), want only the first copy", entries, err)
	}
}
