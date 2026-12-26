package localdelete

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

type fakePoster struct {
	sent []branchdam.NodeDeletedPayload
	err  error
}

func (f *fakePoster) PostNodeDeleted(_ context.Context, _ string, p branchdam.NodeDeletedPayload) (*branchdam.EventResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.sent = append(f.sent, p)
	return &branchdam.EventResponse{EventID: "e"}, nil
}

// fixture is a store plus an edit root holding one registered copy per name.
type fixture struct {
	store *queue.Store
	root  string
}

func newFixture(t *testing.T, names ...string) *fixture {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "edit")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := queue.Open(filepath.Join(dir, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f := &fixture{store: store, root: root}
	for _, n := range names {
		f.add(t, n)
	}
	return f
}

// add writes a file under the root and a registered offline row for it
// (node_created submitted, archive copy done), node uuid "uuid-<name>".
func (f *fixture) add(t *testing.T, name string) {
	t.Helper()
	ctx := context.Background()
	p := filepath.Join(f.root, name)
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	uuid := "uuid-" + name
	if err := f.store.InsertPending(ctx, queue.NewRecord{
		NodeUUID: uuid, Kind: queue.KindMedia, SourcePath: "/card/" + name, LocalPath: p,
		ArchivePath: "/arch/" + name, FileName: name, SizeBytes: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.MarkNodeCreatedSubmitted(ctx, uuid, "evt", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.store.MarkArchiveCopyDone(ctx, uuid); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) del(t *testing.T, name string) {
	t.Helper()
	if err := os.Remove(filepath.Join(f.root, name)); err != nil {
		t.Fatal(err)
	}
}

// keepRootPopulated leaves an untracked file in root, so that deleting every
// tracked copy does not read as an unmounted volume.
func keepRootPopulated(t *testing.T, root string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, ".keep"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSweepTrashSendsEverywhereOnce(t *testing.T) {
	f := newFixture(t, "a.jpg", "b.jpg")
	f.del(t, "a.jpg")
	p := &fakePoster{}
	ctx := context.Background()

	res, err := Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultTrash)
	if err != nil || res.Sent != 1 {
		t.Fatalf("Sweep = %+v, %v; want 1 sent", res, err)
	}
	if len(p.sent) != 1 || p.sent[0] != (branchdam.NodeDeletedPayload{NodeUUID: "uuid-a.jpg", Scope: "everywhere"}) {
		t.Fatalf("sent = %+v", p.sent)
	}
	// Second pass: reported once, never again.
	if res, err = Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultTrash); err != nil || res.Sent != 0 || len(p.sent) != 1 {
		t.Fatalf("second Sweep = %+v, %v, sent %d; want nothing new", res, err, len(p.sent))
	}
}

func TestSweepIgnoreSendsHere(t *testing.T) {
	f := newFixture(t, "a.jpg")
	keepRootPopulated(t, f.root)
	f.del(t, "a.jpg")
	p := &fakePoster{}
	if _, err := Sweep(context.Background(), p, f.store, "agent", f.root, branchdam.DeleteDefaultIgnore); err != nil {
		t.Fatal(err)
	}
	if len(p.sent) != 1 || p.sent[0].Scope != "here" {
		t.Fatalf("sent = %+v, want one scope=here", p.sent)
	}
}

func TestSweepAskSendsNothingUntilAnswered(t *testing.T) {
	f := newFixture(t, "a.jpg", "b.jpg")
	keepRootPopulated(t, f.root)
	f.del(t, "a.jpg")
	f.del(t, "b.jpg")
	p := &fakePoster{}
	ctx := context.Background()

	res, err := Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultAsk)
	if err != nil || len(p.sent) != 0 || len(res.Awaiting) != 2 {
		t.Fatalf("ask Sweep = %+v, %v, sent %d; want 2 awaiting, none sent", res, err, len(p.sent))
	}
	// Still listed on the next pass.
	if res, _ = Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultAsk); len(res.Awaiting) != 2 || len(p.sent) != 0 {
		t.Fatalf("second ask Sweep = %+v, sent %d", res, len(p.sent))
	}
	n, err := Answer(ctx, p, f.store, "agent", f.root, pendingIDs(t, f.store), branchdam.DeleteScopeEverywhere)
	if err != nil || n != 2 {
		t.Fatalf("Answer = %d, %v", n, err)
	}
	for _, s := range p.sent {
		if s.Scope != "everywhere" {
			t.Fatalf("answer trash sent %+v", s)
		}
	}
	if pend, _ := Pending(ctx, f.store); len(pend) != 0 {
		t.Fatalf("pending after answer = %+v", pend)
	}
}

func TestAnswerKeepSendsHere(t *testing.T) {
	f := newFixture(t, "a.jpg")
	keepRootPopulated(t, f.root)
	f.del(t, "a.jpg")
	p := &fakePoster{}
	ctx := context.Background()
	if _, err := Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultAsk); err != nil {
		t.Fatal(err)
	}
	if _, err := Answer(ctx, p, f.store, "agent", f.root, pendingIDs(t, f.store), branchdam.DeleteScopeHere); err != nil {
		t.Fatal(err)
	}
	if len(p.sent) != 1 || p.sent[0].Scope != "here" {
		t.Fatalf("sent = %+v", p.sent)
	}
}

func TestSweepNoDefaultSendsNothing(t *testing.T) {
	f := newFixture(t, "a.jpg")
	keepRootPopulated(t, f.root)
	f.del(t, "a.jpg")
	p := &fakePoster{}
	if res, err := Sweep(context.Background(), p, f.store, "agent", f.root, ""); err != nil || len(p.sent) != 0 || res.Sent != 0 {
		t.Fatalf("Sweep = %+v, %v, sent %d", res, err, len(p.sent))
	}
}

func TestAgentRemovedCopyIsNeverReported(t *testing.T) {
	f := newFixture(t, "pruned.jpg", "asked.jpg", "user.jpg")
	keepRootPopulated(t, f.root)
	ctx := context.Background()
	// prune and a server-requested removal both mark before deleting.
	for _, n := range []string{"pruned.jpg", "asked.jpg"} {
		if err := f.store.MarkLocalCopyAgentRemoved(ctx, "uuid-"+n); err != nil {
			t.Fatal(err)
		}
		f.del(t, n)
	}
	f.del(t, "user.jpg")
	p := &fakePoster{}
	if _, err := Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultTrash); err != nil {
		t.Fatal(err)
	}
	if len(p.sent) != 1 || p.sent[0].NodeUUID != "uuid-user.jpg" {
		t.Fatalf("sent = %+v, want only the user's deletion", p.sent)
	}
}

func TestFailedSendIsRetried(t *testing.T) {
	f := newFixture(t, "a.jpg")
	keepRootPopulated(t, f.root)
	f.del(t, "a.jpg")
	p := &fakePoster{err: errors.New("down")}
	ctx := context.Background()
	res, err := Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultTrash)
	if err == nil || len(res.Awaiting) != 1 {
		t.Fatalf("Sweep = %+v, %v; want error and 1 awaiting", res, err)
	}
	p.err = nil
	if res, err = Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultTrash); err != nil || res.Sent != 1 {
		t.Fatalf("retry Sweep = %+v, %v", res, err)
	}
}

func TestMissingRootReportsNothing(t *testing.T) {
	f := newFixture(t, "a.jpg")
	p := &fakePoster{}
	gone := filepath.Join(t.TempDir(), "unmounted")
	if _, err := Sweep(context.Background(), p, f.store, "agent", gone, branchdam.DeleteDefaultTrash); err != nil {
		t.Fatal(err)
	}
	if len(p.sent) != 0 {
		t.Fatalf("an unavailable edit root reported %+v", p.sent)
	}
}

func TestUploadRowReportsServerNodeUUID(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "edit")
	_ = os.MkdirAll(root, 0o755)
	store, err := queue.Open(filepath.Join(dir, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	lp := filepath.Join(root, "u.jpg")
	if err := os.WriteFile(lp, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertPending(ctx, queue.NewRecord{NodeUUID: "client-key", Kind: queue.KindMedia, Origin: queue.OriginUpload, SourcePath: "/c/u.jpg", LocalPath: lp, FileName: "u.jpg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkUploadDone(ctx, "client-key", "server-uuid", "2025/u.jpg", lp); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(lp)
	keepRootPopulated(t, root)
	p := &fakePoster{}
	if _, err := Sweep(ctx, p, store, "agent", root, branchdam.DeleteDefaultTrash); err != nil {
		t.Fatal(err)
	}
	if len(p.sent) != 1 || p.sent[0].NodeUUID != "server-uuid" {
		t.Fatalf("sent = %+v, want server-uuid", p.sent)
	}
}

func TestSweepNoDefaultSkipsAndLetsGCCollect(t *testing.T) {
	f := newFixture(t, "a.jpg")
	keepRootPopulated(t, f.root)
	f.del(t, "a.jpg")
	ctx := context.Background()
	p := &fakePoster{}
	if _, err := Sweep(ctx, p, f.store, "agent", f.root, ""); err != nil {
		t.Fatal(err)
	}
	if pend, err := Pending(ctx, f.store); err != nil || len(pend) != 0 {
		t.Fatalf("Pending = %v, %v; want none (marked skipped)", pend, err)
	}
	// An older server later gaining a default must not report it either.
	if _, err := Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultTrash); err != nil || len(p.sent) != 0 {
		t.Fatalf("sent = %+v, err %v; want nothing", p.sent, err)
	}
	if err := f.store.MarkRebaseDone(ctx, "uuid-a.jpg"); err != nil {
		t.Fatal(err)
	}
	n, err := f.store.CollectGarbage(ctx, time.Now().Add(200*24*time.Hour), queue.GCRetention)
	if err != nil || n != 1 {
		t.Fatalf("CollectGarbage = %d, %v; want the skipped row collected", n, err)
	}
}

func TestSweepUnknownDefaultKeepsDeletionsPending(t *testing.T) {
	f := newFixture(t, "a.jpg")
	keepRootPopulated(t, f.root)
	f.del(t, "a.jpg")
	ctx := context.Background()
	p := &fakePoster{}
	res, err := Sweep(ctx, p, f.store, "agent", f.root, "future-policy")
	if err != nil || len(p.sent) != 0 || len(res.Awaiting) != 1 {
		t.Fatalf("Sweep = %+v, %v, sent %d; want 1 awaiting, nothing sent", res, err, len(p.sent))
	}
	if pend, err := Pending(ctx, f.store); err != nil || len(pend) != 1 {
		t.Fatalf("Pending = %v, %v; want the deletion kept", pend, err)
	}
	if res, err = Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultTrash); err != nil || res.Sent != 1 {
		t.Fatalf("later Sweep = %+v, %v; want it reported", res, err)
	}
}

func TestOutOfRootGoneCopyIsNeverReportedButCollectable(t *testing.T) {
	f := newFixture(t, "a.jpg")
	f.del(t, "a.jpg")
	ctx := context.Background()
	newRoot := filepath.Join(filepath.Dir(f.root), "new-edit")
	if err := os.MkdirAll(newRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	p := &fakePoster{}
	if _, err := Sweep(ctx, p, f.store, "agent", newRoot, branchdam.DeleteDefaultTrash); err != nil {
		t.Fatal(err)
	}
	if len(p.sent) != 0 {
		t.Fatalf("sent = %+v, want nothing for a copy outside the root", p.sent)
	}
	if err := f.store.MarkRebaseDone(ctx, "uuid-a.jpg"); err != nil {
		t.Fatal(err)
	}
	n, err := f.store.CollectGarbage(ctx, time.Now().Add(200*24*time.Hour), queue.GCRetention)
	if err != nil || n != 1 {
		t.Fatalf("CollectGarbage = %d, %v; want the out-of-root row collected", n, err)
	}
}

func pendingIDs(t *testing.T, store *queue.Store) []string {
	t.Helper()
	items, err := Pending(context.Background(), store)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.RowID)
	}
	return ids
}

func TestAnswerSendsOnlyTheListedRows(t *testing.T) {
	f := newFixture(t, "a.jpg", "b.jpg")
	keepRootPopulated(t, f.root)
	f.del(t, "a.jpg")
	p := &fakePoster{}
	ctx := context.Background()
	if _, err := Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultAsk); err != nil {
		t.Fatal(err)
	}
	shown := pendingIDs(t, f.store)
	// b goes after the operator was shown the list.
	f.del(t, "b.jpg")
	if _, err := Detect(ctx, f.store, f.root); err != nil {
		t.Fatal(err)
	}
	n, err := Answer(ctx, p, f.store, "agent", f.root, shown, branchdam.DeleteScopeEverywhere)
	if err != nil || n != 1 || len(p.sent) != 1 || p.sent[0].NodeUUID != "uuid-a.jpg" {
		t.Fatalf("Answer = %d, %v, sent %+v; want only a", n, err, p.sent)
	}
	if pend, _ := Pending(ctx, f.store); len(pend) != 1 || pend[0].RowID != "uuid-b.jpg" {
		t.Fatalf("pending = %+v, want b still awaiting", pend)
	}
}

// An item loaded before a release claimed its row is not reported.
func TestSendSkipsARowClaimedSinceItWasLoaded(t *testing.T) {
	f := newFixture(t, "a.jpg", "b.jpg")
	f.del(t, "a.jpg")
	ctx := context.Background()
	p := &fakePoster{}
	if _, err := Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultAsk); err != nil {
		t.Fatal(err)
	}
	items, err := Pending(ctx, f.store)
	if err != nil || len(items) != 1 {
		t.Fatalf("Pending = %v, %v", items, err)
	}
	if ok, _, err := f.store.ClaimLocalCopyRemoval(ctx, items[0].RowID); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	n, left, err := send(ctx, p, f.store, "agent", branchdam.DeleteScopeEverywhere, items)
	if err != nil || n != 0 || len(left) != 0 || len(p.sent) != 0 {
		t.Fatalf("send = %d, %v, %v, sent %+v; want nothing", n, left, err, p.sent)
	}
}
