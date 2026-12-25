package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/nodeindex"
)

type everyHashFound struct{}

func (everyHashFound) CheckContent(context.Context, branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
	return branchdam.ContentCheckResult{Found: true, NodeUUID: "uuid-live", LifecycleState: "ACTIVE"}, nil
}

// The syncers build a new resolver for every pass, so progress carries only if
// buildNodeResolver hands their HashCache on to it.
func TestBuildNodeResolverCarriesHashesBetweenPasses(t *testing.T) {
	dir := t.TempDir()
	var paths []string
	for _, name := range []string{"a.mov", "b.mov", "c.mov"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, make([]byte, 60), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}

	var cache nodeindex.HashCache
	for pass := 1; pass <= len(paths); pass++ {
		_, _, contentIdx, closeFn, err := buildNodeResolver(context.Background(), "", "", everyHashFound{},
			nodeindex.WithHashBudget(100), nodeindex.WithHashCache(&cache))
		if err != nil {
			t.Fatal(err)
		}
		resolved := 0
		for _, p := range paths {
			_, ok, err := contentIdx.Resolve(p)
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				resolved++
			}
		}
		closeFn()
		if resolved != pass {
			t.Fatalf("pass %d resolved %d files, want %d", pass, resolved, pass)
		}
	}
}
