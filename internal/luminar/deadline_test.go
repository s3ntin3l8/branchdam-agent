package luminar

import (
	"context"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// A deadline that expires during the edge pairs must still reach the snapshot.
func TestSyncDeadlineDuringEdgesStillPostsPartialSnapshot(t *testing.T) {
	cat := annotatedCatalog(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	poster := &fakePoster{}
	s := &Syncer{Catalog: cat, Index: stalledIndex{ctx: ctx}, Client: poster, CatalogPath: "/c"}
	stats, err := s.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.PairsFound == 0 || stats.SourceUnresolved != stats.PairsFound {
		t.Errorf("pairs = %d, source unresolved = %d; want all pairs unresolved", stats.PairsFound, stats.SourceUnresolved)
	}
	if len(poster.snaps) != 1 || poster.snaps[0].Complete || stats.SnapshotUnresolved != stats.SnapshotImages {
		t.Errorf("snaps = %+v, stats = %+v", poster.snaps, stats)
	}
}

// stalledIndex holds every lookup until the context ends.
type stalledIndex struct{ ctx context.Context }

func (s stalledIndex) Resolve(string) (string, bool, error) {
	<-s.ctx.Done()
	return "", false, s.ctx.Err()
}

// slowPoster takes longer than what is left of the pass, then honours its own
// context.
type slowPoster struct {
	fakePoster
	pass context.Context
}

func (p *slowPoster) PostCatalogSnapshot(ctx context.Context, s branchdam.CatalogSnapshot) (*branchdam.CatalogSnapshotResponse, error) {
	<-p.pass.Done()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return p.fakePoster.PostCatalogSnapshot(ctx, s)
}

// A deadline that expires while the snapshot is in flight must not cut it off,
// for any of its chunks.
func TestSyncDeadlineDuringSnapshotPostStillPostsEveryChunk(t *testing.T) {
	old := maxSnapshotItems
	maxSnapshotItems = 1
	t.Cleanup(func() { maxSnapshotItems = old })

	cat := annotatedCatalog(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	poster := &slowPoster{pass: ctx}
	s := &Syncer{Catalog: cat, Index: everyPathIndex{}, Client: poster, CatalogPath: "/c"}
	stats, err := s.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Errors != 0 || stats.SnapshotItems < 2 || len(poster.snaps) != stats.SnapshotItems {
		t.Errorf("posts = %d, stats = %+v", len(poster.snaps), stats)
	}
}

// everyPathIndex resolves each path to its own node, at once.
type everyPathIndex struct{}

func (everyPathIndex) Resolve(p string) (string, bool, error) { return p, true, nil }
