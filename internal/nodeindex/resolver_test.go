package nodeindex

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
	"github.com/s3ntin3l8/branchdam-agent/internal/testutil/denyread"
)

func openTestQueue(t *testing.T) *queue.Store {
	t.Helper()
	s, err := queue.Open(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatalf("queue.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestQueueResolverLocalAndSourceAndBadRows(t *testing.T) {
	ctx := context.Background()
	store := openTestQueue(t)

	// 1. Offline row: node_created SUBMITTED, archive_copy DONE -> resolves by both local_path and source_path.
	if err := store.InsertPending(ctx, queue.NewRecord{
		NodeUUID:             "node-offline-ok",
		Kind:                 queue.KindMedia,
		SourcePath:           filepath.FromSlash("/card/DCIM/IMG_0001.RAW"),
		LocalPath:            filepath.FromSlash("/scratch/2026/IMG_0001.RAW"),
		ArchivePath:          "/archive/2026/IMG_0001.RAW",
		ArchiveContainerPath: "/storage/2026/IMG_0001.RAW",
	}); err != nil {
		t.Fatalf("InsertPending offline: %v", err)
	}
	if err := store.MarkNodeCreatedSubmitted(ctx, "node-offline-ok", "evt-1", time.Now()); err != nil {
		t.Fatalf("MarkNodeCreatedSubmitted: %v", err)
	}
	if err := store.MarkArchiveCopyDone(ctx, "node-offline-ok"); err != nil {
		t.Fatalf("MarkArchiveCopyDone: %v", err)
	}

	// 2. Upload row: DONE -> returns ServerNodeUUID (not client NodeUUID).
	if err := store.InsertPending(ctx, queue.NewRecord{
		Origin:     queue.OriginUpload,
		NodeUUID:   "client-upload-ok",
		Kind:       queue.KindMedia,
		SourcePath: filepath.FromSlash("/card/DCIM/IMG_0002.JPG"),
		LocalPath:  filepath.FromSlash("/scratch/2026/IMG_0002.JPG"),
		UploadName: "IMG_0002.JPG",
	}); err != nil {
		t.Fatalf("InsertPending upload ok: %v", err)
	}
	if _, err := store.MarkUploadDone(ctx, "client-upload-ok", "server-upload-ok", "2026/IMG_0002.JPG", filepath.FromSlash("/scratch/2026/IMG_0002.JPG")); err != nil {
		t.Fatalf("MarkUploadDone: %v", err)
	}

	// 3. Bad row: Upload FAILED -> must not resolve.
	if err := store.InsertPending(ctx, queue.NewRecord{
		Origin:     queue.OriginUpload,
		NodeUUID:   "client-upload-failed",
		Kind:       queue.KindMedia,
		SourcePath: filepath.FromSlash("/card/DCIM/IMG_0003.JPG"),
		LocalPath:  filepath.FromSlash("/scratch/2026/IMG_0003.JPG"),
		UploadName: "IMG_0003.JPG",
	}); err != nil {
		t.Fatalf("InsertPending upload failed: %v", err)
	}
	if err := store.MarkUploadFailed(ctx, "client-upload-failed", "permanent error"); err != nil {
		t.Fatalf("MarkUploadFailed: %v", err)
	}

	// 4. Pending row: node_created still PENDING -> must not resolve.
	if err := store.InsertPending(ctx, queue.NewRecord{
		NodeUUID:   "node-pending",
		Kind:       queue.KindMedia,
		SourcePath: filepath.FromSlash("/card/DCIM/IMG_0004.RAW"),
		LocalPath:  filepath.FromSlash("/scratch/2026/IMG_0004.RAW"),
	}); err != nil {
		t.Fatalf("InsertPending pending: %v", err)
	}

	// 5. Failed archive copy even after node_created SUBMITTED -> must not resolve.
	if err := store.InsertPending(ctx, queue.NewRecord{
		NodeUUID:   "node-archive-failed",
		Kind:       queue.KindMedia,
		SourcePath: filepath.FromSlash("/card/DCIM/IMG_0005.RAW"),
		LocalPath:  filepath.FromSlash("/scratch/2026/IMG_0005.RAW"),
	}); err != nil {
		t.Fatalf("InsertPending archive failed: %v", err)
	}
	if err := store.MarkNodeCreatedSubmitted(ctx, "node-archive-failed", "evt-5", time.Now()); err != nil {
		t.Fatalf("MarkNodeCreatedSubmitted: %v", err)
	}
	if err := store.MarkArchiveCopyFailed(ctx, "node-archive-failed", "conflict"); err != nil {
		t.Fatalf("MarkArchiveCopyFailed: %v", err)
	}

	res := NewQueueResolver(ctx, store)

	for _, tc := range []struct {
		name     string
		path     string
		wantUUID string
		wantOK   bool
	}{
		{"by local_path", filepath.FromSlash("/scratch/2026/IMG_0001.RAW"), "node-offline-ok", true},
		{"by normalized local_path", "/scratch/2026//IMG_0001.RAW", "node-offline-ok", true},
		{"by source_path", filepath.FromSlash("/card/DCIM/IMG_0001.RAW"), "node-offline-ok", true},
		{"upload done returns server uuid", filepath.FromSlash("/scratch/2026/IMG_0002.JPG"), "server-upload-ok", true},
		{"upload failed not used", filepath.FromSlash("/scratch/2026/IMG_0003.JPG"), "", false},
		{"pending node_created not used", filepath.FromSlash("/scratch/2026/IMG_0004.RAW"), "", false},
		{"failed archive copy not used", filepath.FromSlash("/scratch/2026/IMG_0005.RAW"), "", false},
		{"unknown path", filepath.FromSlash("/scratch/2026/unknown.RAW"), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uuid, ok, err := res.Resolve(tc.path)
			if err != nil {
				t.Fatalf("Resolve(%q): %v", tc.path, err)
			}
			if ok != tc.wantOK || uuid != tc.wantUUID {
				t.Errorf("Resolve(%q) = (%q, %v), want (%q, %v)", tc.path, uuid, ok, tc.wantUUID, tc.wantOK)
			}
		})
	}
}

func TestContentHashResolverCachesAndRespectsBudget(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "a.jpg")
	f2 := filepath.Join(dir, "b.jpg")
	f3 := filepath.Join(dir, "c.jpg")
	if err := os.WriteFile(f1, make([]byte, 60), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, make([]byte, 60), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f3, make([]byte, 20), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "link.jpg")
	if err := os.Symlink(f1, linkPath); err != nil {
		t.Fatal(err)
	}

	// Compute expected BLAKE3 of 60 zero bytes.
	// Use a permissive checker that matches any fullHash to a live node.
	checker := &fakeCheckerWithDefault{uuid: "node-live-1"}
	// Budget = 100 bytes: f1 (60B) fits, f2 (60B) exceeds remaining 40B so it
	// is skipped without spending the budget, and f3 (20B) still resolves.
	res := NewContentHashResolver(context.Background(), checker, WithHashBudget(100))

	// Symlink must be ignored (Lstat, no follow).
	if _, ok, err := res.Resolve(linkPath); err != nil || ok {
		t.Fatalf("symlink Resolve = (%v, %v), want (false, nil)", ok, err)
	}
	if checker.calls.Load() != 0 {
		t.Fatalf("symlink triggered CheckContent")
	}

	// First lookup hashes f1 once.
	uuid, ok, err := res.Resolve(f1)
	if err != nil || !ok || uuid != "node-live-1" {
		t.Fatalf("first f1 Resolve = (%q, %v, %v), want (node-live-1, true, nil)", uuid, ok, err)
	}
	// Repeated lookup hits cache: still 1 CheckContent call.
	uuid, ok, err = res.Resolve(f1)
	if err != nil || !ok || uuid != "node-live-1" {
		t.Fatalf("cached f1 Resolve = (%q, %v, %v), want (node-live-1, true, nil)", uuid, ok, err)
	}
	if got := checker.calls.Load(); got != 1 {
		t.Fatalf("CheckContent calls = %d, want 1 (cached)", got)
	}

	// f2 exceeds remaining budget (60 + 60 > 100): unresolved, no CheckContent call.
	if _, ok, err := res.Resolve(f2); err != nil || ok {
		t.Fatalf("over-budget f2 Resolve = (%v, %v), want (false, nil)", ok, err)
	}
	// f3 still fits in remaining budget (60 + 20 <= 100): resolves.
	if uuid, ok, err := res.Resolve(f3); err != nil || !ok || uuid != "node-live-1" {
		t.Fatalf("within-remaining-budget f3 Resolve = (%q, %v, %v), want (node-live-1, true, nil)", uuid, ok, err)
	}
	if got := checker.calls.Load(); got != 2 {
		t.Fatalf("CheckContent calls = %d, want 2", got)
	}

	// Cached f1 still resolves even after budget is spent.
	if uuid, ok, err := res.Resolve(f1); err != nil || !ok || uuid != "node-live-1" {
		t.Fatalf("cached f1 after budget spent = (%q, %v, %v)", uuid, ok, err)
	}
}

type fakeCheckerWithDefault struct {
	calls atomic.Int32
	uuid  string
}

func (f *fakeCheckerWithDefault) CheckContent(_ context.Context, _ branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
	f.calls.Add(1)
	return branchdam.ContentCheckResult{Found: true, NodeUUID: f.uuid, LifecycleState: "ACTIVE"}, nil
}

func TestChainFallsBackToLegacyJSON(t *testing.T) {
	ctx := context.Background()
	store := openTestQueue(t)
	dir := t.TempDir()
	idxPath := writeIndexFile(t, dir, `{"/legacy/path.dng": "legacy-uuid"}`)
	fileIdx, err := Load(idxPath)
	if err != nil {
		t.Fatal(err)
	}

	chain := Chain{
		NewQueueResolver(ctx, store),
		fileIdx,
		nil,
	}

	uuid, ok, err := chain.Resolve("/legacy/path.dng")
	if err != nil || !ok || uuid != "legacy-uuid" {
		t.Fatalf("Chain.Resolve legacy = (%q, %v, %v), want (legacy-uuid, true, nil)", uuid, ok, err)
	}
}

func TestContentHashResolverFirstFileExceedsBudget(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.mov")
	small := filepath.Join(dir, "small.mov")
	if err := os.WriteFile(big, make([]byte, 200), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(small, make([]byte, 20), 0o600); err != nil {
		t.Fatal(err)
	}

	checker := &fakeCheckerWithDefault{uuid: "node-live"}
	res := NewContentHashResolver(context.Background(), checker, WithHashBudget(100))

	if uuid, ok, err := res.Resolve(big); err != nil || ok || uuid != "" {
		t.Fatalf("first over-budget file Resolve = (%q, %v, %v), want (\"\", false, nil)", uuid, ok, err)
	}
	if uuid, ok, err := res.Resolve(small); err != nil || !ok || uuid != "node-live" {
		t.Fatalf("within-budget file after skipped oversized file Resolve = (%q, %v, %v), want (\"node-live\", true, nil)", uuid, ok, err)
	}
	if got := checker.calls.Load(); got != 1 {
		t.Fatalf("CheckContent calls = %d, want 1", got)
	}
}

type failingChecker struct {
	calls atomic.Int32
}

func (f *failingChecker) CheckContent(_ context.Context, _ branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
	f.calls.Add(1)
	return branchdam.ContentCheckResult{}, errors.New("server 500")
}

func TestContentHashResolverFailsOpenOnCheckContentError(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "clip.mov")
	if err := os.WriteFile(p, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	checker := &failingChecker{}
	res := NewContentHashResolver(context.Background(), checker)

	if uuid, ok, err := res.Resolve(p); err != nil || ok || uuid != "" {
		t.Fatalf("first Resolve on CheckContent error = (%q, %v, %v), want (\"\", false, nil)", uuid, ok, err)
	}
	if uuid, ok, err := res.Resolve(p); err != nil || ok || uuid != "" {
		t.Fatalf("second Resolve on cached error = (%q, %v, %v), want (\"\", false, nil)", uuid, ok, err)
	}
	if got := checker.calls.Load(); got != 1 {
		t.Fatalf("CheckContent calls = %d, want 1 (negative entry cached)", got)
	}
}

func TestContentHashResolverRespectsCanceledContext(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "clip.mov")
	if err := os.WriteFile(p, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	checker := &fakeCheckerWithDefault{uuid: "node-live"}
	res := NewContentHashResolver(ctx, checker)

	if _, ok, err := res.Resolve(p); err == nil || ok {
		t.Fatalf("Resolve with canceled ctx = (%v, %v), want (false, err)", ok, err)
	}
	if got := checker.calls.Load(); got != 0 {
		t.Fatalf("CheckContent calls = %d, want 0", got)
	}
}

func TestQueueResolverSourcePathSizeCheck(t *testing.T) {
	ctx := context.Background()
	store := openTestQueue(t)
	dir := t.TempDir()
	cardFile := filepath.Join(dir, "IMG_0001.CR3")
	if err := os.WriteFile(cardFile, []byte("new-card-different-size"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := store.InsertPending(ctx, queue.NewRecord{
		NodeUUID:   "node-old",
		Kind:       queue.KindMedia,
		SourcePath: cardFile,
		LocalPath:  filepath.Join(dir, "missing-local.CR3"),
		SizeBytes:  5,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkNodeCreatedSubmitted(ctx, "node-old", "evt-1", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkArchiveCopyDone(ctx, "node-old"); err != nil {
		t.Fatal(err)
	}

	res := NewQueueResolver(ctx, store)
	if uuid, ok, err := res.Resolve(cardFile); err != nil || ok || uuid != "" {
		t.Fatalf("Resolve with mismatched source_path size = (%q, %v, %v), want (\"\", false, nil)", uuid, ok, err)
	}

	// Now write a file with matching size (5 bytes) and verify it resolves.
	if err := os.WriteFile(cardFile, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	if uuid, ok, err := res.Resolve(cardFile); err != nil || !ok || uuid != "node-old" {
		t.Fatalf("Resolve with matching source_path size = (%q, %v, %v), want (node-old, true, nil)", uuid, ok, err)
	}

	// Symlinked source_path with matching target size must also resolve.
	linkCardFile := filepath.Join(dir, "IMG_0002_LINK.CR3")
	if err := os.Symlink(cardFile, linkCardFile); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertPending(ctx, queue.NewRecord{
		NodeUUID:   "node-old-link",
		Kind:       queue.KindMedia,
		SourcePath: linkCardFile,
		LocalPath:  filepath.Join(dir, "missing-local-link.CR3"),
		SizeBytes:  5,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkNodeCreatedSubmitted(ctx, "node-old-link", "evt-2", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkArchiveCopyDone(ctx, "node-old-link"); err != nil {
		t.Fatal(err)
	}
	if uuid, ok, err := res.Resolve(linkCardFile); err != nil || !ok || uuid != "node-old-link" {
		t.Fatalf("Resolve with symlinked source_path = (%q, %v, %v), want (node-old-link, true, nil)", uuid, ok, err)
	}
}

func TestContentHashResolverTreatsUnreadableFileAsUnresolved(t *testing.T) {
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked.mov")
	good := filepath.Join(dir, "good.mov")
	for _, p := range []string{locked, good} {
		if err := os.WriteFile(p, []byte("hello"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	denyread.File(t, locked)

	checker := &fakeCheckerWithDefault{uuid: "node-live"}
	res := NewContentHashResolver(context.Background(), checker)

	if uuid, ok, err := res.Resolve(locked); err != nil || ok || uuid != "" {
		t.Fatalf("unreadable Resolve = (%q, %v, %v), want (\"\", false, nil)", uuid, ok, err)
	}
	if uuid, ok, err := res.Resolve(good); err != nil || !ok || uuid != "node-live" {
		t.Fatalf("readable Resolve = (%q, %v, %v), want (node-live, true, nil)", uuid, ok, err)
	}
	if got := checker.calls.Load(); got != 1 {
		t.Fatalf("CheckContent calls = %d, want 1", got)
	}
}

// A file that opens but fails part way through (a bad sector) is unresolved too.
func TestContentHashResolverTreatsReadErrorAsUnresolved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.mov")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	orig := fullHash
	t.Cleanup(func() { fullHash = orig })
	reads := 0
	fullHash = func(r io.Reader) (string, error) {
		reads++
		return orig(io.MultiReader(io.LimitReader(r, 2), iotest.ErrReader(errors.New("input/output error"))))
	}

	checker := &fakeCheckerWithDefault{uuid: "node-live"}
	res := NewContentHashResolver(context.Background(), checker)

	for range 2 {
		if uuid, ok, err := res.Resolve(path); err != nil || ok || uuid != "" {
			t.Fatalf("Resolve = (%q, %v, %v), want (\"\", false, nil)", uuid, ok, err)
		}
	}
	if reads != 1 {
		t.Fatalf("hash attempts = %d, want 1 (cached for the pass)", reads)
	}
	if got := checker.calls.Load(); got != 0 {
		t.Fatalf("CheckContent calls = %d, want 0", got)
	}
}
