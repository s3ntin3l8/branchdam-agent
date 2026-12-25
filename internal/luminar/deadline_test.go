package luminar

import (
	"context"
	"testing"
	"time"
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
