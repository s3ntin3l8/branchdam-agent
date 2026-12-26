package localdelete

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

func TestSweepEmptiedRootReportsNothing(t *testing.T) {
	for _, def := range []string{branchdam.DeleteDefaultTrash, branchdam.DeleteDefaultIgnore, branchdam.DeleteDefaultAsk, "", "future-policy"} {
		t.Run("default="+def, func(t *testing.T) {
			f := newFixture(t, "a.jpg", "b.jpg", "c.jpg")
			for _, n := range []string{"a.jpg", "b.jpg", "c.jpg"} {
				f.del(t, n)
			}
			ctx := context.Background()
			p := &fakePoster{}
			res, err := Sweep(ctx, p, f.store, "agent", f.root, def)
			if err != nil || res.Detected != 0 || res.Sent != 0 || res.Ask || len(p.sent) != 0 {
				t.Fatalf("Sweep = %+v, %v, sent %+v; want nothing", res, err, p.sent)
			}
			if pend, err := Pending(ctx, f.store); err != nil || len(pend) != 0 {
				t.Fatalf("Pending = %v, %v; want nothing marked", pend, err)
			}
		})
	}
}

// A deletion marked before the volume went is neither sent nor answered
// while the root is emptied: whether the file is back cannot be checked.
func TestUnavailableRootHoldsEarlierDeletions(t *testing.T) {
	f := newFixture(t, "a.jpg", "b.jpg")
	f.del(t, "a.jpg")
	ctx := context.Background()
	p := &fakePoster{}
	if _, err := Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultAsk); err != nil {
		t.Fatal(err)
	}
	f.del(t, "b.jpg")
	res, err := Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultTrash)
	if err != nil || len(res.Awaiting) != 1 || res.Ask {
		t.Fatalf("Sweep = %+v, %v; want the earlier deletion kept, not sent", res, err)
	}
	if n, err := Answer(ctx, p, f.store, "agent", f.root, pendingIDs(t, f.store), branchdam.DeleteScopeEverywhere); !errors.Is(err, errRootUnavailable) || n != 0 {
		t.Fatalf("Answer = %d, %v; want errRootUnavailable", n, err)
	}
	if len(p.sent) != 0 {
		t.Fatalf("sent = %+v, want nothing", p.sent)
	}
}

// Rows already marked deleted still count as copies under the root: once the
// root is emptied they are neither sent, answered nor acked.
func TestEmptiedRootAfterDetectionSendsNothing(t *testing.T) {
	for _, tc := range []struct {
		name        string
		total, gone int
	}{
		{name: "deleted", total: 1, gone: 1},
		{name: "held", total: 25, gone: 25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names := numbered(tc.total)
			f := newFixture(t, names...)
			keepRootPopulated(t, f.root)
			for _, n := range names[:tc.gone] {
				f.del(t, n)
			}
			ctx := context.Background()
			p := &fakePoster{}
			res, err := Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultAsk)
			if err != nil || len(res.Awaiting) != tc.gone {
				t.Fatalf("Sweep = %+v, %v; want %d awaiting", res, err, tc.gone)
			}
			f.del(t, ".keep")
			for _, def := range []string{branchdam.DeleteDefaultTrash, branchdam.DeleteDefaultIgnore} {
				res, err = Sweep(ctx, p, f.store, "agent", f.root, def)
				if err != nil || res.Sent != 0 || len(res.Awaiting) != tc.gone {
					t.Fatalf("Sweep(%s) = %+v, %v; want nothing sent", def, res, err)
				}
			}
			if n, err := Answer(ctx, p, f.store, "agent", f.root, pendingIDs(t, f.store), branchdam.DeleteScopeEverywhere); !errors.Is(err, errRootUnavailable) || n != 0 {
				t.Fatalf("Answer = %d, %v; want errRootUnavailable", n, err)
			}
			srv := &fakeRemovalServer{pending: []branchdam.Removal{{ID: 1, NodeUUID: "uuid-" + names[0]}}}
			if _, err := RemoveTrashed(ctx, srv, f.store, f.root, os.Remove); !errors.Is(err, errRootUnavailable) || len(srv.acks) != 0 {
				t.Fatalf("RemoveTrashed err = %v, acks = %v; want the removal left queued", err, srv.acks)
			}
			if len(p.sent) != 0 {
				t.Fatalf("sent = %+v, want nothing", p.sent)
			}
		})
	}
}

func TestAnswerSkipsReturnedFile(t *testing.T) {
	f := newFixture(t, "a.jpg", "b.jpg", "c.jpg")
	f.del(t, "a.jpg")
	f.del(t, "b.jpg")
	ctx := context.Background()
	p := &fakePoster{}
	if _, err := Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultAsk); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, "a.jpg"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	n, err := Answer(ctx, p, f.store, "agent", f.root, pendingIDs(t, f.store), branchdam.DeleteScopeEverywhere)
	if err != nil || n != 1 || len(p.sent) != 1 || p.sent[0].NodeUUID != "uuid-b.jpg" {
		t.Fatalf("Answer = %d, %v, sent %+v; want only b", n, err, p.sent)
	}
	// The mark is cleared, so deleting it again is detected again.
	f.del(t, "a.jpg")
	if d, err := Detect(ctx, f.store, f.root); err != nil || d != 1 {
		t.Fatalf("Detect = %d, %v; want a detected again", d, err)
	}
}

// restorePoster puts a file back while the previous one is being posted.
type restorePoster struct {
	fakePoster
	restore string
}

func (r *restorePoster) PostNodeDeleted(ctx context.Context, agent string, p branchdam.NodeDeletedPayload) (*branchdam.EventResponse, error) {
	if err := os.WriteFile(r.restore, []byte("x"), 0o644); err != nil {
		return nil, err
	}
	return r.fakePoster.PostNodeDeleted(ctx, agent, p)
}

func TestSendRechecksEachPath(t *testing.T) {
	f := newFixture(t, "a.jpg", "b.jpg", "c.jpg")
	f.del(t, "a.jpg")
	f.del(t, "b.jpg")
	ctx := context.Background()
	p := &restorePoster{restore: filepath.Join(f.root, "b.jpg")}
	res, err := Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultTrash)
	if err != nil || res.Sent != 1 || len(p.sent) != 1 || p.sent[0].NodeUUID != "uuid-a.jpg" {
		t.Fatalf("Sweep = %+v, %v, sent %+v; want only a", res, err, p.sent)
	}
	if pend, err := Pending(ctx, f.store); err != nil || len(pend) != 0 {
		t.Fatalf("Pending = %v, %v; want none", pend, err)
	}
}

func numbered(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("%02d.jpg", i)
	}
	return names
}

func TestSweepThresholds(t *testing.T) {
	for _, tc := range []struct {
		total, gone int
		held        bool
	}{
		{total: 30, gone: 20, held: false}, // not more than 20
		{total: 30, gone: 21, held: true},
		{total: 42, gone: 21, held: false}, // not more than half
	} {
		t.Run(fmt.Sprintf("%d_of_%d", tc.gone, tc.total), func(t *testing.T) {
			names := numbered(tc.total)
			f := newFixture(t, names...)
			for _, n := range names[:tc.gone] {
				f.del(t, n)
			}
			p := &fakePoster{}
			res, err := Sweep(context.Background(), p, f.store, "agent", f.root, branchdam.DeleteDefaultTrash)
			if err != nil {
				t.Fatal(err)
			}
			wantSent := tc.gone
			if tc.held {
				wantSent = 0
			}
			if len(p.sent) != wantSent || res.Ask != tc.held {
				t.Fatalf("sent %d, Ask %v; want %d, %v", len(p.sent), res.Ask, wantSent, tc.held)
			}
		})
	}
}

func TestMassDeletionStaysHeldUntilAnswered(t *testing.T) {
	names := numbered(25)
	f := newFixture(t, names...)
	keepRootPopulated(t, f.root)
	for _, n := range names[:24] {
		f.del(t, n)
	}
	ctx := context.Background()
	p := &fakePoster{}
	for _, def := range []string{branchdam.DeleteDefaultTrash, branchdam.DeleteDefaultTrash, branchdam.DeleteDefaultIgnore} {
		res, err := Sweep(ctx, p, f.store, "agent", f.root, def)
		if err != nil || !res.Ask || len(res.Awaiting) != 24 || len(p.sent) != 0 {
			t.Fatalf("Sweep(%s) = Ask %v, awaiting %d, %v, sent %d; want all held", def, res.Ask, len(res.Awaiting), err, len(p.sent))
		}
	}
	// A later, ordinary deletion is still sent; the held ones are not.
	f.del(t, names[24])
	res, err := Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultTrash)
	if err != nil || res.Sent != 1 || !res.Ask || len(res.Awaiting) != 24 {
		t.Fatalf("Sweep = sent %d, Ask %v, awaiting %d, %v", res.Sent, res.Ask, len(res.Awaiting), err)
	}
	// One held file comes back and stops being listed.
	if err := os.WriteFile(filepath.Join(f.root, names[0]), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, err = Sweep(ctx, p, f.store, "agent", f.root, branchdam.DeleteDefaultTrash); err != nil || len(res.Awaiting) != 23 {
		t.Fatalf("awaiting = %d, %v; want 23", len(res.Awaiting), err)
	}
	// Held rows are not collectable.
	if n, err := f.store.CollectGarbage(ctx, time.Now().Add(200*24*time.Hour), queue.GCRetention); err != nil || n != 0 {
		t.Fatalf("CollectGarbage = %d, %v; want 0", n, err)
	}
	if n, err := Answer(ctx, p, f.store, "agent", f.root, pendingIDs(t, f.store), branchdam.DeleteScopeEverywhere); err != nil || n != 23 {
		t.Fatalf("Answer = %d, %v; want 23", n, err)
	}
}

func TestRemoveTrashedEmptiedRootAcksNothing(t *testing.T) {
	f := newFixture(t)
	path := addCopy(t, f, "a.jpg")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	srv := &fakeRemovalServer{pending: []branchdam.Removal{{ID: 1, NodeUUID: "row-a.jpg"}}}
	_, err := RemoveTrashed(context.Background(), srv, f.store, f.root, os.Remove)
	if !errors.Is(err, errRootUnavailable) || len(srv.acks) != 0 {
		t.Fatalf("err = %v, acks = %v; want the removal left queued", err, srv.acks)
	}
}

// unmountingServer empties the edit root while the removals are being listed.
type unmountingServer struct {
	fakeRemovalServer
	unmount func()
}

func (s *unmountingServer) ListRemovals(ctx context.Context, cursor string, limit int) (branchdam.RemovalsResponse, error) {
	s.unmount()
	return s.fakeRemovalServer.ListRemovals(ctx, cursor, limit)
}

func TestRemoveTrashedRootEmptiedMidPassAcksNothing(t *testing.T) {
	f := newFixture(t)
	path := addCopy(t, f, "a.jpg")
	srv := &unmountingServer{
		fakeRemovalServer: fakeRemovalServer{pending: []branchdam.Removal{{ID: 1, NodeUUID: "row-a.jpg"}}},
		unmount:           func() { _ = os.Remove(path) },
	}
	res, err := RemoveTrashed(context.Background(), srv, f.store, f.root, os.Remove)
	if err != nil || res.Total() != 0 || len(srv.acks) != 0 {
		t.Fatalf("RemoveTrashed = %+v, %v, acks = %v; want the removal left queued", res, err, srv.acks)
	}
}
