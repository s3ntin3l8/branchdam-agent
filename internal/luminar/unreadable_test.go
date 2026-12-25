package luminar

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/nodeindex"
)

// hashChecker knows every file, under a UUID derived from its hash.
type hashChecker struct{}

func (hashChecker) CheckContent(_ context.Context, q branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
	return branchdam.ContentCheckResult{Found: true, NodeUUID: "uuid-" + q.FullHash}, nil
}

func TestSyncContinuesPastAnUnreadableFile(t *testing.T) {
	mount := t.TempDir()
	cat, catPath := annotatedCatalogMount(t, true, mount)
	images, err := cat.Images(context.Background(), DefaultCatalogQuery)
	if err != nil {
		t.Fatal(err)
	}
	for _, img := range images {
		p, ok := img.FullPath()
		if !ok {
			continue
		}
		p = filepath.FromSlash(p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The source of one pair, and an annotated image.
	locked := filepath.Join(mount, filepath.FromSlash(sourcePath))
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(locked); err == nil {
		_ = f.Close()
		t.Skip("cannot make a file unreadable here")
	}

	attacher := &fakeAttacher{}
	poster := &fakePoster{}
	s := &Syncer{
		Catalog: cat, Index: nodeindex.NewContentHashResolver(context.Background(), hashChecker{}),
		Client: struct {
			*fakeAttacher
			*fakePoster
		}{attacher, poster},
		AgentID: "a", CatalogPath: catPath,
	}
	stats, err := s.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.SourceUnresolved != 1 || stats.Emitted != 2 || len(attacher.calls) != 2 {
		t.Errorf("edges: stats = %+v, posted = %d; want 1 unresolved source and 2 edges", stats, len(attacher.calls))
	}
	if stats.SnapshotUnresolved != 1 || stats.SnapshotResolved == 0 {
		t.Errorf("snapshot: stats = %+v; want 1 unresolved and the rest resolved", stats)
	}
	if len(poster.snaps) != 1 || poster.snaps[0].Complete {
		t.Errorf("snapshots = %+v, want one incomplete snapshot", poster.snaps)
	}
}
