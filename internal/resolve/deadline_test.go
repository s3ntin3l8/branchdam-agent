package resolve

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/nodeindex"
)

// stallsOnSecond answers the first content check and holds every later one
// until the context ends, like hashing that outlasts the pass timeout.
type stallsOnSecond struct{ calls int }

func (c *stallsOnSecond) CheckContent(ctx context.Context, _ branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
	c.calls++
	if c.calls > 1 {
		<-ctx.Done()
		return branchdam.ContentCheckResult{}, ctx.Err()
	}
	return branchdam.ContentCheckResult{Found: true, NodeUUID: "018f0000-0000-7000-8000-000000000101"}, nil
}

type ctxCheckingSubmitter struct{ fakeSnapshotSubmitter }

func (f *ctxCheckingSubmitter) PostResolveSnapshot(ctx context.Context, s branchdam.ResolveSnapshot) (*branchdam.ResolveSnapshotResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f.fakeSnapshotSubmitter.PostResolveSnapshot(ctx, s)
}

// ctxIndex fails like the queue.db resolver once the pass context ends.
type ctxIndex struct{ ctx context.Context }

func (i ctxIndex) Resolve(string) (string, bool, error) { return "", false, i.ctx.Err() }

func TestSnapshotPostsWhenDeadlineExpiresWhileResolving(t *testing.T) {
	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "a.mov"), filepath.Join(dir, "b.mov"), filepath.Join(dir, "c.mov")}
	for _, p := range paths {
		if err := os.WriteFile(p, []byte(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db := openTestDBForSyncWithClips(t, []struct {
		timelineID, timelineName, seqID, trackID, itemID, name, mediaPath, inPoint, start, duration string
	}{
		{"tl1", "Master", "seq1", "track1", "item-1", "a", paths[0], "0", "0", "10"},
		{"tl1", "Master", "seq1", "track1", "item-2", "b", paths[1], "0", "10", "10"},
		{"tl1", "Master", "seq1", "track1", "item-3", "c", paths[2], "0", "20", "10"},
	})
	defer func() { _ = db.Close() }()

	// Long enough to read the database, far shorter than the stalled check.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	client := &ctxCheckingSubmitter{}
	s := &Syncer{
		DB: db, AgentID: "agent-a", DatabaseURL: "file:/tmp/resolve.db",
		UseSnapshot: true, SnapshotClient: client,
		Index:        ctxIndex{ctx: ctx},
		ContentIndex: nodeindex.NewContentHashResolver(ctx, &stallsOnSecond{}),
	}
	if _, err := s.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("deadline did not expire")
	}
	if len(client.calls) != 1 {
		t.Fatalf("posts = %d, want 1", len(client.calls))
	}
	got := map[string]bool{}
	for _, m := range client.calls[0].Memberships {
		got[m.MediaFilePath] = m.SourceNodeUUID != ""
	}
	if len(got) != 3 || !got[paths[0]] || got[paths[1]] || got[paths[2]] {
		t.Fatalf("memberships resolved = %v, want all 3 present and only %q resolved", got, paths[0])
	}
}
