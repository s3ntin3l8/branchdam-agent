package applephotos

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

// countOpens counts, per path, the files opened for hashing.
func countOpens(t *testing.T) map[string]int {
	t.Helper()
	opens := make(map[string]int)
	orig := openFile
	openFile = func(path string) (*os.File, error) {
		opens[path]++
		return orig(path)
	}
	t.Cleanup(func() { openFile = orig })
	return opens
}

func inState(uuid, state string) branchdam.ContentCheckResult {
	return branchdam.ContentCheckResult{Found: true, NodeUUID: uuid, LifecycleState: state}
}

func TestSyncResolvesOnlyLiveNodes(t *testing.T) {
	for state, isLive := range map[string]bool{
		"": true, "ACTIVE": true, "HIDDEN": true, "active": true,
		"MISSING": false, "ARCHIVED": false, "TRASHED": false,
	} {
		t.Run("state "+state, func(t *testing.T) {
			// Each end of each pair in turn holds the state under test.
			for _, end := range []string{"original", "render"} {
				lib, c := resolvedLibrary(t)
				want := Stats{EditedAssets: 1}
				if end == "original" {
					c.results[hashOf(t, originalPath(lib, edited))] = inState(origNode, state)
					want.OriginalUnresolved = 1
				} else {
					c.results[hashOf(t, renderPath(lib, edited, "jpeg"))] = inState(renderNode, state)
					want.RenderUnresolved = 1
				}
				if isLive {
					want = Stats{EditedAssets: 1, Emitted: 1}
				}
				att := &fakeAttacher{}
				if got := runSync(t, lib, c, att, false); got != want || len(att.payloads) != want.Emitted {
					t.Errorf("%s: stats = %+v with %d edge(s), want %+v", end, got, len(att.payloads), want)
				}
			}
			for _, end := range []string{"still", "video"} {
				lib, c := resolvedLiveLibrary(t)
				want := Stats{LivePhotos: 1}
				if end == "still" {
					c.results[hashOf(t, originalPath(lib, live))] = inState(stillNode, state)
					want.LiveStillUnresolved = 1
				} else {
					c.results[hashOf(t, videoPath(lib, live))] = inState(videoNode, state)
					want.LiveVideoUnresolved = 1
				}
				if isLive {
					want = Stats{LivePhotos: 1, LiveEmitted: 1}
				}
				att := &fakeAttacher{}
				if got := runLiveSync(t, lib, c, att, false); got != want || len(att.payloads) != want.LiveEmitted {
					t.Errorf("%s: stats = %+v with %d edge(s), want %+v", end, got, len(att.payloads), want)
				}
			}
		})
	}
}

// Unchanged files are read once over several passes, but the server is asked
// each time, so a node that stops being live stops resolving.
func TestSyncReusesHashesOfUnchangedFiles(t *testing.T) {
	lib, checker := resolvedLibrary(t)
	origHash := hashOf(t, originalPath(lib, edited))
	opens := countOpens(t)
	s := &Syncer{
		Library: mustOpen(t, lib), Checker: checker, AgentID: "agent-1",
		DryRun: true, Logger: quietLogger(), Hashes: &nodeindex.HashCache{},
	}
	for pass := 1; pass <= 2; pass++ {
		if got, err := s.Sync(context.Background()); err != nil || got.Emitted != 1 {
			t.Fatalf("pass %d: stats = %+v, err = %v; want one edge", pass, got, err)
		}
	}
	for _, path := range []string{originalPath(lib, edited), renderPath(lib, edited, "jpeg")} {
		if opens[path] != 1 {
			t.Errorf("%s opened %d times over two passes, want 1", path, opens[path])
		}
	}
	if checker.calls != 4 {
		t.Errorf("check-content calls = %d, want 4 (both ends on each pass)", checker.calls)
	}

	checker.results[origHash] = inState(origNode, "TRASHED")
	if got, err := s.Sync(context.Background()); err != nil || got.OriginalUnresolved != 1 {
		t.Errorf("after the node was trashed: stats = %+v, err = %v; want it unresolved", got, err)
	}
}

// A changed size or a changed mtime, each on its own, drops the cached hash.
func TestDigestFollowsSizeAndMtime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "render.jpeg")
	t0 := time.Unix(1_700_000_000, 0)
	s := &Syncer{Hashes: &nodeindex.HashCache{}}
	for _, step := range []struct {
		name, content string
		mtime         time.Time
	}{
		{"first", "aaaa", t0},
		{"same size, mtime 1µs later", "bbbb", t0.Add(time.Microsecond)},
		{"same size, older mtime", "cccc", t0.Add(-time.Hour)},
		{"same mtime, other size", "ddddd", t0.Add(-time.Hour)},
	} {
		writeFile(t, path, step.content)
		if err := os.Chtimes(path, step.mtime, step.mtime); err != nil {
			t.Fatal(err)
		}
		got, err := s.digest(context.Background(), path)
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if want := hashOf(t, path); got != want {
			t.Errorf("%s: digest = %s, want the current content's %s", step.name, got, want)
		}
	}
}

func TestSyncListsEachRenderDirectoryOnce(t *testing.T) {
	second := edited
	second.pk, second.uuid = 2, edited.uuid[:len(edited.uuid)-1]+"2"
	otherShard := edited
	otherShard.pk, otherShard.uuid = 3, "B0000000-0000-4000-8000-000000000003"
	// Two assets of a shard without a render directory: the failure is kept too.
	noDir1, noDir2 := edited, edited
	noDir1.pk, noDir1.uuid = 4, "C0000000-0000-4000-8000-000000000004"
	noDir2.pk, noDir2.uuid = 5, "C0000000-0000-4000-8000-000000000005"

	lib := newLibrary(t, "", edited, second, otherShard, noDir1, noDir2)
	checker := &fakeChecker{results: map[string]branchdam.ContentCheckResult{}}
	for _, a := range []asset{edited, second, otherShard, noDir1, noDir2} {
		writeFile(t, originalPath(lib, a), "orig "+a.uuid)
	}
	for _, a := range []asset{edited, second, otherShard} {
		writeFile(t, renderPath(lib, a, "jpeg"), "render "+a.uuid)
		checker.results[hashOf(t, originalPath(lib, a))] = found("orig-" + a.uuid)
		checker.results[hashOf(t, renderPath(lib, a, "jpeg"))] = found("render-" + a.uuid)
	}

	reads := make(map[string]int)
	orig := readDir
	readDir = func(dir string) ([]os.DirEntry, error) {
		reads[filepath.Base(dir)]++
		return orig(dir)
	}
	t.Cleanup(func() { readDir = orig })

	s := &Syncer{Library: mustOpen(t, lib), Checker: checker, DryRun: true, Logger: quietLogger()}
	want := Stats{EditedAssets: 5, Emitted: 3, RenderMissing: 2}
	for pass := 1; pass <= 2; pass++ {
		got, err := s.Sync(context.Background())
		if err != nil || got != want {
			t.Fatalf("pass %d: stats = %+v, err = %v; want %+v", pass, got, err, want)
		}
		// Listings do not outlive a pass, or new renders would never show up.
		for _, dir := range []string{"A", "B", "C"} {
			if reads[dir] != pass {
				t.Errorf("after pass %d: render directory %s read %d times, want %d", pass, dir, reads[dir], pass)
			}
		}
	}
}

// A render removed after its directory was listed is missing, not an error.
func TestSyncRenderRemovedAfterListing(t *testing.T) {
	lib, checker := resolvedLibrary(t)
	orig := readDir
	readDir = func(dir string) ([]os.DirEntry, error) {
		entries, err := orig(dir)
		if rmErr := os.Remove(renderPath(lib, edited, "jpeg")); rmErr != nil {
			t.Error(rmErr)
		}
		return entries, err
	}
	t.Cleanup(func() { readDir = orig })
	want := Stats{EditedAssets: 1, RenderMissing: 1}
	if got := runSync(t, lib, checker, nil, true); got != want {
		t.Errorf("stats = %+v, want %+v", got, want)
	}
}

// cancelAfter is a context that reports cancellation from its n-th Err call
// on, so a read is cut off partway without depending on timing.
type cancelAfter struct {
	context.Context
	n     int
	calls int
}

func (c *cancelAfter) Err() error {
	c.calls++
	if c.calls >= c.n {
		return context.Canceled
	}
	return nil
}

func TestFileBLAKE3StopsOnCancel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.mov")
	writeFile(t, path, string(make([]byte, 4<<20)))

	ctx := &cancelAfter{Context: context.Background(), n: 3}
	hash, info, err := fileBLAKE3(ctx, path)
	if !errors.Is(err, context.Canceled) || hash != "" || info != nil {
		t.Errorf("fileBLAKE3 = %q, %v, %v; want context.Canceled and no hash", hash, info, err)
	}
	if ctx.calls != 3 {
		t.Errorf("read on after cancellation: %d ctx checks, want 3", ctx.calls)
	}
}

// A file written to while it is read must not leave a digest in the cache.
func TestFileBLAKE3ChangedDuringReadIsNotCacheable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "render.jpeg")
	writeFile(t, path, "before")
	ctx := &onErr{Context: context.Background(), do: func() {
		writeFile(t, path, "after, and longer")
	}}
	if _, info, err := fileBLAKE3(ctx, path); err != nil || info != nil {
		t.Errorf("fileBLAKE3 info = %v, err = %v; want nil, nil", info, err)
	}
}

// onErr runs do on the first Err call, which is just before the first read.
type onErr struct {
	context.Context
	do func()
}

func (c *onErr) Err() error {
	if c.do != nil {
		c.do()
		c.do = nil
	}
	return nil
}
