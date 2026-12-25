package nodeindex

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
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

// stallOn makes hashing a file of size bytes block until ctx ends, and hashes
// every other file normally.
func stallOn(t *testing.T, ctx context.Context, size int) {
	t.Helper()
	orig := fullHash
	t.Cleanup(func() { fullHash = orig })
	fullHash = func(r io.Reader) (string, error) {
		b, err := io.ReadAll(r)
		if err != nil {
			return "", err
		}
		if len(b) == size {
			<-ctx.Done()
			return "", ctx.Err()
		}
		return hashing.FullHash(bytes.NewReader(b))
	}
}

// passOver runs one pass over paths, with the given timeout after spent already
// went on other work, and reports which paths resolved.
func passOver(t *testing.T, cache *HashCache, timeout, spent time.Duration, stallSize int, paths ...string) []bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	stallOn(t, ctx, stallSize)
	res := NewContentHashResolver(ctx, &fakeCheckerWithDefault{uuid: "node-live"}, WithHashCache(cache))
	res.start = res.start.Add(-spent) // backdated, so no test has to sleep
	ok := make([]bool, len(paths))
	for i, p := range paths {
		// The error past the deadline is the caller's to handle.
		_, ok[i], _ = res.Resolve(p)
	}
	return ok
}

func TestHashCacheParksAWithinBudgetFileThatOutlastsAPass(t *testing.T) {
	dir := t.TempDir()
	slow := writeSized(t, dir, "slow.mov", 30)
	after := writeSized(t, dir, "after.mov", 20)
	cache := &HashCache{}

	passOver(t, cache, 200*time.Millisecond, 0, 30, slow, after)
	// A short timeout: if the slow file were hashed again, it would stall here.
	got := passOver(t, cache, 2*time.Second, 0, 30, slow, after)
	if !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("second pass resolved = %v, want the slow file skipped and the next one resolved", got)
	}
}

func TestHashCacheDoesNotParkAFileCutOffAfterOtherHashes(t *testing.T) {
	dir := t.TempDir()
	first := writeSized(t, dir, "first.mov", 20)
	second := writeSized(t, dir, "second.mov", 30)
	cache := &HashCache{}

	if got := passOver(t, cache, 200*time.Millisecond, 0, 30, first, second); !slices.Equal(got, []bool{true, false}) {
		t.Fatalf("first pass resolved = %v", got)
	}
	if got := passOver(t, cache, time.Minute, 0, -1, first, second); !slices.Equal(got, []bool{true, true}) {
		t.Fatalf("second pass resolved = %v, want both", got)
	}
}

func TestHashCacheParksAFileWithAShortShareOnlyWhenCutOffTwice(t *testing.T) {
	p := writeSized(t, t.TempDir(), "slow.mov", 30)
	cache := &HashCache{}
	// Other work takes most of the pass before the file is reached.
	cutShort := func() { passOver(t, cache, 200*time.Millisecond, time.Minute, 30, p) }

	cutShort()
	if got := passOver(t, cache, time.Minute, 0, -1, p); !got[0] {
		t.Fatal("parked after getting only the tail of one pass")
	}

	mtime := time.Now().Add(-time.Hour)
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	cutShort()
	cutShort()
	if got := passOver(t, cache, time.Minute, 0, -1, p); got[0] {
		t.Fatal("not parked after being cut off twice")
	}
}
