package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// A settings reload builds a new reporter; the crash-left MOVING rows read at
// startup must still be reconciled by it.
func TestLocalDeleteReporterRebuildKeepsInterruptedMoves(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := queue.Open(filepath.Join(dir, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	root := filepath.Join(dir, "edit")
	from, to := filepath.Join(root, "a.jpg"), filepath.Join(root, "server", "a.jpg")
	if err := store.InsertPending(ctx, queue.NewRecord{
		NodeUUID: "u1", Kind: queue.KindMedia, Origin: queue.OriginUpload, SourcePath: "/card/a.jpg",
		LocalPath: from, FileName: "a.jpg", SizeBytes: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.MarkUploadDoneMoving(ctx, "u1", "server-1", "server/a.jpg", to, from); err != nil || !ok {
		t.Fatalf("MarkUploadDoneMoving = %v, %v", ok, err)
	}
	moving, err := store.MovingLocalCopies(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defaults := &deleteDefaultHolder{}
	defaults.setInterrupted(moving)
	sweep := func() {
		t.Helper()
		r := &localDeleteReporter{store: store, defaults: defaults, editRoot: func() string { return root }}
		if _, err := r.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
	}

	sweep() // the edit volume is not mounted yet
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(from, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	sweep() // a rebuilt reporter
	rec, _, err := store.ByNodeUUID(ctx, "u1")
	if err != nil || rec.LocalPath != from {
		t.Fatalf("LocalPath = %s, %v, want %s", rec.LocalPath, err, from)
	}
	if left, err := store.MovingLocalCopies(ctx); err != nil || len(left) != 0 {
		t.Fatalf("MovingLocalCopies = %+v, %v", left, err)
	}
}
