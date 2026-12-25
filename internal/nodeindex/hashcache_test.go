package nodeindex

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

func writeSized(t *testing.T, dir, name string, size int) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// countHashes counts the files read and hashed from here to the test's end.
func countHashes(t *testing.T) *int {
	t.Helper()
	orig := fullHash
	t.Cleanup(func() { fullHash = orig })
	n := new(int)
	fullHash = func(r io.Reader) (string, error) {
		*n++
		return orig(r)
	}
	return n
}

func TestHashCacheResolvesEveryFileOverSeveralPasses(t *testing.T) {
	dir := t.TempDir()
	paths := []string{
		writeSized(t, dir, "a.mov", 60),
		writeSized(t, dir, "b.mov", 60),
		writeSized(t, dir, "big.mov", 200),
		writeSized(t, dir, "c.mov", 60),
	}
	hashes := countHashes(t)
	checker := &fakeCheckerWithDefault{uuid: "node-live"}
	cache := &HashCache{}

	var resolved int
	passes := 0
	for resolved < len(paths) {
		if passes++; passes > len(paths) {
			t.Fatalf("still %d of %d resolved after %d passes", resolved, len(paths), passes-1)
		}
		res := NewContentHashResolver(context.Background(), checker, WithHashBudget(100), WithHashCache(cache))
		resolved = 0
		for _, p := range paths {
			_, ok, err := res.Resolve(p)
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				resolved++
			}
		}
	}
	if *hashes != len(paths) {
		t.Fatalf("files hashed = %d, want %d (none read twice)", *hashes, len(paths))
	}
}

func TestHashCacheAsksTheServerAgainEachPass(t *testing.T) {
	p := writeSized(t, t.TempDir(), "a.mov", 10)
	hashes := countHashes(t)
	cache := &HashCache{}
	answer := &switchableChecker{}
	resolve := func() bool {
		t.Helper()
		res := NewContentHashResolver(context.Background(), answer, WithHashCache(cache))
		_, ok, err := res.Resolve(p)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	if resolve() {
		t.Fatal("resolved before the file was uploaded")
	}
	answer.found = true
	if !resolve() {
		t.Fatal("a later upload was not found")
	}
	answer.found = false
	if resolve() {
		t.Fatal("a removed node still resolved")
	}
	if *hashes != 1 {
		t.Fatalf("files hashed = %d, want 1", *hashes)
	}

	// A changed file is hashed again.
	mtime := time.Now().Add(-time.Hour)
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	resolve()
	if *hashes != 2 {
		t.Fatalf("files hashed after mtime change = %d, want 2", *hashes)
	}
}

func TestHashCacheLeavesAFileThatOutlastsTheDeadline(t *testing.T) {
	dir := t.TempDir()
	big := writeSized(t, dir, "big.mov", 200)
	small := writeSized(t, dir, "small.mov", 20)
	cache := &HashCache{}
	checker := &fakeCheckerWithDefault{uuid: "node-live"}

	orig := fullHash
	t.Cleanup(func() { fullHash = orig })
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	fullHash = func(io.Reader) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	res := NewContentHashResolver(ctx, checker, WithHashBudget(100), WithHashCache(cache))
	if _, _, err := res.Resolve(big); err == nil {
		t.Fatal("Resolve past the deadline = nil error")
	}

	fullHash = orig
	hashes := countHashes(t)
	res = NewContentHashResolver(context.Background(), checker, WithHashBudget(100), WithHashCache(cache))
	if _, ok, err := res.Resolve(big); err != nil || ok {
		t.Fatalf("too-slow file = (%v, %v), want (false, nil)", ok, err)
	}
	if _, ok, err := res.Resolve(small); err != nil || !ok {
		t.Fatalf("file after the too-slow one = (%v, %v), want (true, nil)", ok, err)
	}
	if *hashes != 1 {
		t.Fatalf("files hashed = %d, want 1", *hashes)
	}
}

type switchableChecker struct{ found bool }

func (c *switchableChecker) CheckContent(context.Context, branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
	return branchdam.ContentCheckResult{Found: c.found, NodeUUID: "node", LifecycleState: "ACTIVE"}, nil
}
