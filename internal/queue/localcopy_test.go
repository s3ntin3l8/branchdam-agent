package queue

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func registeredRow(t *testing.T, s *Store, uuid string) {
	t.Helper()
	ctx := context.Background()
	if err := s.InsertPending(ctx, NewRecord{NodeUUID: uuid, Kind: KindMedia, SourcePath: "/c/" + uuid, LocalPath: "/l/" + uuid, FileName: uuid}); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkNodeCreatedSubmitted(ctx, uuid, "e", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkArchiveCopyDone(ctx, uuid); err != nil {
		t.Fatal(err)
	}
}

func TestLocalCopyStateTransitions(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "q.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	registeredRow(t, s, "a")
	registeredRow(t, s, "b")

	if c, _ := s.LocalCopyCandidates(ctx); len(c) != 2 {
		t.Fatalf("candidates = %d, want 2", len(c))
	}
	if err := s.MarkLocalCopyAgentRemoved(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.MarkLocalCopyDeleted(ctx, "a"); ok {
		t.Fatal("an agent-removed copy must not become DELETED")
	}
	if ok, _ := s.MarkLocalCopyDeleted(ctx, "b"); !ok {
		t.Fatal("b should be marked DELETED")
	}
	if d, _ := s.DeletedLocalCopies(ctx); len(d) != 1 || d[0].NodeUUID != "b" {
		t.Fatalf("deleted = %+v", d)
	}
	if err := s.MarkLocalCopyReported(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.DeletedLocalCopies(ctx); len(d) != 0 {
		t.Fatalf("reported row still listed: %+v", d)
	}
	if c, _ := s.LocalCopyCandidates(ctx); len(c) != 0 {
		t.Fatalf("candidates after = %d, want 0", len(c))
	}
	// A failed removal gives the copy back to detection.
	if err := s.ClearLocalCopyAgentRemoved(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.LocalCopyCandidates(ctx); len(c) != 1 {
		t.Fatalf("candidates after clear = %d, want 1", len(c))
	}
}

func TestUnregisteredRowIsNotACandidate(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "q.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.InsertPending(context.Background(), NewRecord{NodeUUID: "p", Kind: KindMedia, SourcePath: "/c/p", LocalPath: "/l/p", FileName: "p"}); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.LocalCopyCandidates(context.Background()); len(c) != 0 {
		t.Fatalf("a row the server has not seen is a candidate: %+v", c)
	}
}

func TestArchivePendingRegisteredRowIsACandidate(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "q.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	if err := s.InsertPending(ctx, NewRecord{NodeUUID: "p", Kind: KindMedia, SourcePath: "/c/p", LocalPath: "/l/p", FileName: "p.jpg"}); err != nil {
		t.Fatal(err)
	}
	// Node registered, archive copy still PENDING (NAS unreachable).
	if err := s.MarkNodeCreatedSubmitted(ctx, "p", "e", time.Now()); err != nil {
		t.Fatal(err)
	}
	c, err := s.LocalCopyCandidates(ctx)
	if err != nil || len(c) != 1 {
		t.Fatalf("candidates = %+v, %v; want the archive-pending row", c, err)
	}
	if c[0].NodeUUID != "p" || c[0].LocalPath != "/l/p" || c[0].FileName != "p.jpg" {
		t.Fatalf("candidate columns not filled: %+v", c[0])
	}
}

func TestCollectGarbageKeepsAnUnreportedDeletion(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "q.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	gcFixture(t, s, "undetected", "done", 100*24*time.Hour, false)
	gcFixture(t, s, "reported", "done", 100*24*time.Hour, false) // settled by the fixture
	if _, err := s.db.ExecContext(ctx, `UPDATE queue_nodes SET local_copy_state = '' WHERE node_uuid = 'undetected'`); err != nil {
		t.Fatal(err)
	}
	n, err := s.CollectGarbage(ctx, time.Now(), GCRetention)
	if err != nil || n != 1 {
		t.Fatalf("collected %d, %v; want only the reported row", n, err)
	}
	if _, found, err := s.ByNodeUUID(ctx, "undetected"); err != nil || !found {
		t.Fatalf("undetected deletion was collected: found=%v err=%v", found, err)
	}
}

// settleCopyState sets local_copy_state for rows whose copy absence a GC
// test treats as already dealt with (reported), since GC keeps an
// unreported deletion.
func settleCopyState(t *testing.T, s *Store, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := s.db.ExecContext(context.Background(), `UPDATE queue_nodes SET local_copy_state = ? WHERE node_uuid = ?`, LocalCopyReported, id); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHoldLocalCopyHidesRowFromSweep(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "q.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	registeredRow(t, s, "a")
	if err := s.HoldLocalCopy(ctx, "/l/a"); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.LocalCopyCandidates(ctx); len(c) != 0 {
		t.Fatalf("held row is still a candidate: %+v", c)
	}
	if ok, _ := s.MarkLocalCopyDeleted(ctx, "a"); ok {
		t.Fatal("a held row must not become DELETED")
	}
	if err := s.ReleaseLocalCopy(ctx, "/l/a"); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.LocalCopyCandidates(ctx); len(c) != 1 {
		t.Fatalf("released row candidates = %d, want 1", len(c))
	}
}
