package localdelete

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/ostrash"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

type fakeRemovalServer struct {
	pending []branchdam.Removal
	acks    map[int64]string
	// pageSize caps one page below the requested limit (0: the limit).
	pageSize int
}

// ListRemovals pages like the server: the cursor is the id of the last item
// returned, acked removals leave the list.
func (f *fakeRemovalServer) ListRemovals(_ context.Context, cursor string, limit int) (branchdam.RemovalsResponse, error) {
	after := int64(0)
	if cursor != "" {
		after, _ = strconv.ParseInt(cursor, 10, 64)
	}
	if f.pageSize > 0 && f.pageSize < limit {
		limit = f.pageSize
	}
	var out branchdam.RemovalsResponse
	for _, r := range f.pending {
		if _, done := f.acks[r.ID]; done || r.ID <= after {
			continue
		}
		if len(out.Items) == limit {
			out.NextCursor = strconv.FormatInt(out.Items[len(out.Items)-1].ID, 10)
			break
		}
		out.Items = append(out.Items, r)
	}
	return out, nil
}

func (f *fakeRemovalServer) AckRemovals(_ context.Context, rs []branchdam.RemovalResult) error {
	if f.acks == nil {
		f.acks = map[int64]string{}
	}
	for _, r := range rs {
		f.acks[r.ID] = r.Result
	}
	return nil
}

// addCopy writes a file of content under root and a row recording its real
// size and mtime, with the given server uuid.
func addCopy(t *testing.T, f *fixture, name string) string {
	t.Helper()
	ctx := context.Background()
	p := filepath.Join(f.root, name)
	if err := os.WriteFile(p, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	uuid := "row-" + name
	if err := f.store.InsertPending(ctx, queue.NewRecord{
		NodeUUID: uuid, Kind: queue.KindMedia, SourcePath: "/card/" + name, LocalPath: p,
		ArchivePath: "/arch/" + name, FileName: name, SizeBytes: info.Size(), MtimeUnix: info.ModTime().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.MarkNodeCreatedSubmitted(ctx, uuid, "evt", time.Now()); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRemoveTrashedUnchangedEditedUnknown(t *testing.T) {
	f := newFixture(t)
	same := addCopy(t, f, "same.jpg")
	edited := addCopy(t, f, "edited.jpg")
	if err := os.WriteFile(edited, []byte("hello, edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := &fakeRemovalServer{pending: []branchdam.Removal{
		{ID: 1, NodeUUID: "row-same.jpg"},
		{ID: 2, NodeUUID: "row-edited.jpg"},
		{ID: 3, NodeUUID: "no-such-uuid"},
	}}
	var trashed []string
	res, err := RemoveTrashed(context.Background(), srv, f.store, f.root, func(p string) error {
		trashed = append(trashed, p)
		return os.Remove(p)
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[int64]string{1: "removed", 2: "kept_modified", 3: "not_found"}
	for id, w := range want {
		if srv.acks[id] != w {
			t.Errorf("ack[%d] = %q, want %q", id, srv.acks[id], w)
		}
	}
	if res.Removed != 1 || res.KeptModified != 1 || res.NotFound != 1 {
		t.Errorf("result = %+v", res)
	}
	if _, err := os.Lstat(same); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unchanged copy still present")
	}
	if _, err := os.Stat(edited); err != nil {
		t.Errorf("edited copy was removed: %v", err)
	}
	if len(trashed) != 1 {
		t.Errorf("trash calls = %v", trashed)
	}
	// The agent's own removal is never reported as the user's deletion.
	p := &fakePoster{}
	if _, err := Sweep(context.Background(), p, f.store, "a", f.root, branchdam.DeleteDefaultTrash); err != nil || len(p.sent) != 0 {
		t.Fatalf("sweep after removal sent %+v, %v", p.sent, err)
	}
}

func TestRemoveTrashedMatchesServerNodeUUID(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := filepath.Join(f.root, "up.jpg")
	if err := os.WriteFile(p, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(p)
	if err := f.store.InsertPending(ctx, queue.NewRecord{
		NodeUUID: "row-up", Kind: queue.KindMedia, Origin: queue.OriginUpload, SourcePath: "/card/up", LocalPath: p,
		FileName: "up.jpg", SizeBytes: info.Size(), MtimeUnix: info.ModTime().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.store.MarkUploadDone(ctx, "row-up", "server-uuid", "rel/up.jpg", p); err != nil || !ok {
		t.Fatalf("MarkUploadDone = %v, %v", ok, err)
	}
	srv := &fakeRemovalServer{pending: []branchdam.Removal{{ID: 1, NodeUUID: "server-uuid"}}}
	if _, err := RemoveTrashed(ctx, srv, f.store, f.root, os.Remove); err != nil {
		t.Fatal(err)
	}
	if srv.acks[1] != "removed" {
		t.Fatalf("ack = %q", srv.acks[1])
	}
	if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("copy not removed")
	}
}

func TestRemoveTrashedNeverTouchesOutsideRoot(t *testing.T) {
	f := newFixture(t)
	outside := t.TempDir()
	victim := filepath.Join(outside, "precious.jpg")
	if err := os.WriteFile(victim, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	vinfo, _ := os.Stat(victim)
	ctx := context.Background()

	// 1: a directory symlink inside the root pointing outside.
	link := filepath.Join(f.root, "linkdir")
	if err := os.Symlink(outside, link); err != nil {
		t.Skip("symlinks unavailable: " + err.Error())
	}
	// 2: a file symlink inside the root pointing outside.
	flink := filepath.Join(f.root, "flink.jpg")
	if err := os.Symlink(victim, flink); err != nil {
		t.Fatal(err)
	}
	for i, p := range []string{filepath.Join(link, "precious.jpg"), flink, victim} {
		uuid := []string{"u-dirlink", "u-filelink", "u-abs"}[i]
		if err := f.store.InsertPending(ctx, queue.NewRecord{
			NodeUUID: uuid, Kind: queue.KindMedia, SourcePath: "/card/" + uuid, LocalPath: p,
			ArchivePath: "/arch/" + uuid, FileName: uuid, SizeBytes: vinfo.Size(), MtimeUnix: vinfo.ModTime().Unix(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	srv := &fakeRemovalServer{pending: []branchdam.Removal{
		{ID: 1, NodeUUID: "u-dirlink"}, {ID: 2, NodeUUID: "u-filelink"}, {ID: 3, NodeUUID: "u-abs"},
	}}
	trash := func(p string) error {
		t.Errorf("trash called for %s", p)
		return os.Remove(p)
	}
	res, err := RemoveTrashed(ctx, srv, f.store, f.root, trash)
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != 0 || res.Declined != 3 {
		t.Fatalf("result = %+v, acks %v", res, srv.acks)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("file outside the edit root was removed: %v", err)
	}
	if _, err := os.Lstat(flink); err != nil {
		t.Fatalf("symlink was removed: %v", err)
	}
}

func TestRemoveTrashedUnavailableRootAcksNothing(t *testing.T) {
	f := newFixture(t)
	addCopy(t, f, "a.jpg")
	srv := &fakeRemovalServer{pending: []branchdam.Removal{{ID: 1, NodeUUID: "row-a.jpg"}}}
	_, err := RemoveTrashed(context.Background(), srv, f.store, filepath.Join(t.TempDir(), "gone"), os.Remove)
	if err == nil || len(srv.acks) != 0 {
		t.Fatalf("err = %v, acks = %v; want an error and no acks", err, srv.acks)
	}
}

func TestRemoveTrashedFallsBackToDelete(t *testing.T) {
	f := newFixture(t)
	p := addCopy(t, f, "a.jpg")
	srv := &fakeRemovalServer{pending: []branchdam.Removal{{ID: 1, NodeUUID: "row-a.jpg"}}}
	_, err := RemoveTrashed(context.Background(), srv, f.store, f.root, func(string) error { return ostrash.ErrUnavailable })
	if err != nil || srv.acks[1] != "removed" {
		t.Fatalf("err = %v, acks = %v", err, srv.acks)
	}
	if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("copy not deleted")
	}
}

func TestRemoveTrashedFollowsCursorAcrossPages(t *testing.T) {
	f := newFixture(t)
	var pending []branchdam.Removal
	for i, n := range []string{"a.jpg", "b.jpg", "c.jpg"} {
		addCopy(t, f, n)
		pending = append(pending, branchdam.Removal{ID: int64(i + 1), NodeUUID: "row-" + n})
	}
	srv := &fakeRemovalServer{pending: pending, pageSize: 2}
	res, err := RemoveTrashed(context.Background(), srv, f.store, f.root, os.Remove)
	if err != nil || res.Removed != 3 || len(srv.acks) != 3 {
		t.Fatalf("res = %+v, err = %v, acks = %v", res, err, srv.acks)
	}
}
