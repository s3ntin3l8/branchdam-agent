package localdelete

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

func sweepTrash(t *testing.T, f *fixture) *fakePoster {
	t.Helper()
	p := &fakePoster{}
	if _, err := Sweep(context.Background(), p, f.store, "agent", f.root, branchdam.DeleteDefaultTrash); err != nil {
		t.Fatal(err)
	}
	return p
}

// addUploadMoving adds an upload row stopped between MarkUploadDoneMoving
// and the move of its copy, and returns the copy's old path and target.
func addUploadMoving(t *testing.T, f *fixture) (from, to string) {
	t.Helper()
	ctx := context.Background()
	from, to = filepath.Join(f.root, "a.jpg"), filepath.Join(f.root, "server", "a.jpg")
	if err := os.WriteFile(from, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.store.InsertPending(ctx, queue.NewRecord{
		NodeUUID: "u1", Kind: queue.KindMedia, Origin: queue.OriginUpload, SourcePath: "/card/a.jpg",
		LocalPath: from, FileName: "a.jpg", SizeBytes: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.store.MarkUploadDoneMoving(ctx, "u1", "server-1", "server/a.jpg", to, from); err != nil || !ok {
		t.Fatalf("MarkUploadDoneMoving = %v, %v", ok, err)
	}
	return from, to
}

func interrupted(t *testing.T, f *fixture) []queue.MovingCopy {
	t.Helper()
	m, err := f.store.MovingLocalCopies(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestSweepUploadStoppedBetweenMarkAndMove(t *testing.T) {
	f := newFixture(t)
	from, _ := addUploadMoving(t, f)
	keepRootPopulated(t, f.root)
	if p := sweepTrash(t, f); len(p.sent) != 0 {
		t.Fatalf("sent %+v while the row is moving", p.sent)
	}

	if left := Reconcile(context.Background(), f.store, f.root, interrupted(t, f)); len(left) != 0 {
		t.Fatalf("left = %+v", left)
	}
	rec, _, _ := f.store.ByNodeUUID(context.Background(), "u1")
	if rec.LocalPath != from {
		t.Fatalf("LocalPath = %s, want %s", rec.LocalPath, from)
	}
	if p := sweepTrash(t, f); len(p.sent) != 0 {
		t.Fatalf("sent %+v with the copy on disk", p.sent)
	}
	// A real deletion is reported again.
	if err := os.Remove(from); err != nil {
		t.Fatal(err)
	}
	if p := sweepTrash(t, f); len(p.sent) != 1 || p.sent[0].NodeUUID != "server-1" {
		t.Fatalf("sent = %+v", p.sent)
	}
}

func TestReconcileReportsACopyGoneFromBothPaths(t *testing.T) {
	f := newFixture(t)
	from, _ := addUploadMoving(t, f)
	keepRootPopulated(t, f.root)
	stale := interrupted(t, f)
	if err := os.Remove(from); err != nil {
		t.Fatal(err)
	}
	// Edit volume unavailable: nothing is decided yet.
	stale = Reconcile(context.Background(), f.store, filepath.Join(f.root, "unmounted"), stale)
	if len(stale) != 1 {
		t.Fatalf("left = %+v, want the row kept", stale)
	}
	Reconcile(context.Background(), f.store, f.root, stale)
	if p := sweepTrash(t, f); len(p.sent) != 1 {
		t.Fatalf("sent = %+v", p.sent)
	}
}

// A re-sort on a volume without hard links points the row at the new path
// before it renames the file.
func TestReconcileResortStoppedBeforeRename(t *testing.T) {
	f := newFixture(t, "a.jpg")
	ctx := context.Background()
	from, to := filepath.Join(f.root, "a.jpg"), filepath.Join(f.root, "new", "a.jpg")
	if err := f.store.HoldLocalCopy(ctx, from); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.RelocateLocalPath(ctx, from, to); err != nil {
		t.Fatal(err)
	}
	Reconcile(ctx, f.store, f.root, interrupted(t, f))
	rec, _, _ := f.store.ByNodeUUID(ctx, "uuid-a.jpg")
	if rec.LocalPath != from {
		t.Fatalf("LocalPath = %s, want %s", rec.LocalPath, from)
	}
	if p := sweepTrash(t, f); len(p.sent) != 0 {
		t.Fatalf("sent %+v with the copy on disk", p.sent)
	}
}

func TestSweepOfflineStoppedBeforePlacement(t *testing.T) {
	for _, tc := range []struct {
		name, temp string
		placed     bool
	}{
		{"verified temp is placed", "x", true},
		{"bad temp is left", "y", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			final := filepath.Join(f.root, "a.jpg")
			tmp := filepath.Join(f.root, ".a.jpg.branchdam-agent-tmp.jpg")
			if err := os.WriteFile(tmp, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			vr, err := ingest.Verify(tmp, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(tmp, []byte(tc.temp), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := f.store.InsertPending(ctx, queue.NewRecord{
				NodeUUID: "o1", Kind: queue.KindMedia, SourcePath: "/card/a.jpg", LocalPath: final,
				ArchivePath: "/arch/a.jpg", FileName: "a.jpg", SizeBytes: 1, FullHash: vr.Hash,
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.store.MarkNodeCreatedSubmitted(ctx, "o1", "evt", time.Now()); err != nil {
				t.Fatal(err)
			}
			if p := sweepTrash(t, f); len(p.sent) != 0 {
				t.Fatalf("sent %+v with the bytes on disk", p.sent)
			}
			if _, err := os.Lstat(final); (err == nil) != tc.placed {
				t.Fatalf("placed = %v, want %v", err == nil, tc.placed)
			}
			if _, err := os.Lstat(tmp); (err == nil) == tc.placed {
				t.Fatalf("temp still there = %v", err == nil)
			}
		})
	}
}

// A crash-left MOVING row names a path the move may not have reached: GC
// must leave it for Reconcile, however old it is.
func TestGCKeepsAMovingRow(t *testing.T) {
	f := newFixture(t)
	from, _ := addUploadMoving(t, f)
	ctx := context.Background()
	n, err := f.store.CollectGarbage(ctx, time.Now().Add(100*24*time.Hour), queue.GCRetention)
	if err != nil || n != 0 {
		t.Fatalf("CollectGarbage = %d, %v, want the moving row kept", n, err)
	}
	Reconcile(ctx, f.store, f.root, interrupted(t, f))
	rec, ok, err := f.store.ByNodeUUID(ctx, "u1")
	if err != nil || !ok || rec.LocalPath != from {
		t.Fatalf("row = %+v, %v, %v", rec, ok, err)
	}
}
