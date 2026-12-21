package ingest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

func TestCopyToArchiveResumesAfterPartialTemp(t *testing.T) {
	dir := t.TempDir()
	localPath := filepath.Join(dir, "local.bin")
	if err := os.WriteFile(localPath, []byte("payload-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(dir, "archive", "final.bin")
	if err := os.MkdirAll(filepath.Dir(archivePath), 0o755); err != nil {
		t.Fatal(err)
	}

	// Leave a stale temp file behind, as a killed CopyToArchive would.
	tmp := tempArchiveName(archivePath)
	if err := os.WriteFile(tmp, []byte("stale-incomplete-garbage"), 0o644); err != nil {
		t.Fatal(err)
	}

	wantHash := blake3Hex(t, localPath)

	if err := CopyToArchive(localPath, archivePath, wantHash); err != nil {
		t.Fatalf("CopyToArchive: %v", err)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Error("expected the stale temp file to be gone")
	}
	got, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "payload-bytes" {
		t.Errorf("archive content = %q", got)
	}
}

func TestCopyToArchiveIsIdempotentOnAlreadyVerifiedFile(t *testing.T) {
	dir := t.TempDir()
	localPath := filepath.Join(dir, "local.bin")
	if err := os.WriteFile(localPath, []byte("payload-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(dir, "archive", "final.bin")

	wantHash := blake3Hex(t, localPath)

	if err := CopyToArchive(localPath, archivePath, wantHash); err != nil {
		t.Fatalf("first CopyToArchive: %v", err)
	}
	modBefore, err := os.Stat(archivePath)
	if err != nil {
		t.Fatal(err)
	}

	// A second call (simulating a drain pass that re-attempts a row whose
	// status update didn't get recorded before a crash) must recognize the
	// existing, verified file and succeed without rewriting it.
	if err := CopyToArchive(localPath, archivePath, wantHash); err != nil {
		t.Fatalf("second CopyToArchive: %v", err)
	}
	modAfter, err := os.Stat(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if !modBefore.ModTime().Equal(modAfter.ModTime()) {
		t.Error("expected the second call to leave the already-verified file untouched")
	}
}

func TestIngestFileOfflineDedupTimeout(t *testing.T) {
	t.Run("per-file dedup pre-flight times out and falls open to normal offline ingest", func(t *testing.T) {
		buf := captureSlog(t)
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		if err := os.MkdirAll(cardRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cardRoot, "IMG_TIMEOUT.jpg"), []byte("offline-timeout-content"), 0o644); err != nil {
			t.Fatal(err)
		}

		store := openStoreT(t)
		client := &timeoutCheckClient{}
		archiveRoot := filepath.Join(dir, "archive")
		localRoot := filepath.Join(dir, "local")
		e := newOfflineTestEngine(t, client, archiveRoot, localRoot, "/storage/staging/agent-1", store)
		// Set PreflightTimeoutSecs = 1 to test the per-request HTTP deadline
		e.Ingest.PreflightTimeoutSecs = 1

		start := time.Now()
		res, err := e.IngestCardOffline(context.Background(), cardRoot)
		elapsed := time.Since(start)

		if err != nil {
			t.Fatalf("IngestCardOffline: %v", err)
		}
		if len(res.Files) != 1 {
			t.Fatalf("got %d files, want 1", len(res.Files))
		}
		fr := res.Files[0]
		if fr.Err != nil {
			t.Fatalf("unexpected file error: %v", fr.Err)
		}
		if fr.Skipped {
			t.Errorf("expected file to NOT be skipped on timeout, got Skipped=true")
		}
		if !fr.Queued {
			t.Errorf("expected file to be Queued=true after fail-open offline write")
		}
		if !fr.LocalVerify.Verified {
			t.Errorf("expected local copy to verify")
		}
		if _, err := os.Stat(fr.LocalPath); err != nil {
			t.Errorf("local copy missing: %v", err)
		}
		if elapsed > 10*time.Second {
			t.Errorf("offline ingest took too long (%v), timeout should have bounded it", elapsed)
		}

		// Verify that the per-file timeout warning was logged
		logStr := buf.String()
		if !strings.Contains(logStr, "content check pre-flight failed (fail-open)") {
			t.Errorf("expected per-file timeout warning in logs, got:\n%s", logStr)
		}
	})

	t.Run("duplicate skips local write and queues nothing", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		if err := os.MkdirAll(cardRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cardRoot, "IMG_DUP.jpg"), []byte("offline-duplicate-content"), 0o644); err != nil {
			t.Fatal(err)
		}

		store := openStoreT(t)
		client := &duplicateCheckClient{
			nodeUUID: "0190f1a2-offline-dup-uuid",
			filePath: "/storage/archive/2026/IMG_DUP.jpg",
		}
		archiveRoot := filepath.Join(dir, "archive")
		localRoot := filepath.Join(dir, "local")
		e := newOfflineTestEngine(t, client, archiveRoot, localRoot, "/storage/staging/agent-1", store)

		res, err := e.IngestCardOffline(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCardOffline: %v", err)
		}
		if len(res.Files) != 1 {
			t.Fatalf("got %d files, want 1", len(res.Files))
		}
		fr := res.Files[0]
		if fr.Err != nil {
			t.Fatalf("unexpected file error: %v", fr.Err)
		}
		if !fr.Skipped {
			t.Errorf("expected Skipped=true for duplicate, got false")
		}
		if fr.ExistingNodeUUID != "0190f1a2-offline-dup-uuid" {
			t.Errorf("ExistingNodeUUID = %q, want 0190f1a2-offline-dup-uuid", fr.ExistingNodeUUID)
		}
		wantReason := "duplicate: already in library as node 0190f1a2-offline-dup-uuid at /storage/archive/2026/IMG_DUP.jpg"
		if fr.SkipReason != wantReason {
			t.Errorf("SkipReason = %q, want %q", fr.SkipReason, wantReason)
		}
		if fr.Queued {
			t.Errorf("expected Queued=false for duplicate")
		}
		// Neither the final local copy nor the agent's temp copy remains,
		// and no queue row claims the file.
		if _, err := os.Stat(fr.LocalPath); !os.IsNotExist(err) {
			t.Errorf("local file should not exist, err=%v", err)
		}
		if _, err := os.Stat(localTempName(fr.LocalPath)); !os.IsNotExist(err) {
			t.Errorf("temp copy of a duplicate should be removed, err=%v", err)
		}
		if _, found, err := store.BySourcePath(context.Background(), fr.SourcePath); err != nil || found {
			t.Errorf("BySourcePath: found=%v err=%v, want no queue row for a duplicate", found, err)
		}
	})

	t.Run("HIDDEN duplicate is skipped", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		writeCard(t, cardRoot, map[string]string{"IMG_HIDDEN.jpg": "offline-hidden-content"})

		store := openStoreT(t)
		client := &duplicateCheckClient{
			nodeUUID:       "0190f1a2-offline-hidden-uuid",
			filePath:       "/storage/archive/2026/IMG_HIDDEN.jpg",
			lifecycleState: "HIDDEN",
		}
		e := newOfflineTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"), "/storage/staging/agent-1", store)

		res, err := e.IngestCardOffline(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCardOffline: %v", err)
		}
		fr := res.Files[0]
		if !fr.Skipped || fr.Queued || fr.ExistingNodeUUID != "0190f1a2-offline-hidden-uuid" {
			t.Errorf("Skipped=%v Queued=%v ExistingNodeUUID=%q, want a duplicate skip", fr.Skipped, fr.Queued, fr.ExistingNodeUUID)
		}
	})

	t.Run("no empty-hash probe; every request carries a hash", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		writeCard(t, cardRoot, map[string]string{"IMG_1.jpg": "file1", "IMG_2.jpg": "file2"})

		store := openStoreT(t)
		client := &fakeCheckContentClient{checkFunc: prescreenServer(false, branchdam.ContentCheckResult{})}
		e := newOfflineTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"), "/storage/staging/agent-1", store)
		n := 0
		e.NewNodeUUID = func() (string, error) { n++; return fmt.Sprintf("0000000-fake-uuid-%d", n), nil }

		res, err := e.IngestCardOffline(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCardOffline: %v", err)
		}
		for _, fr := range res.Files {
			if !fr.Queued || fr.Err != nil {
				t.Errorf("%s: Queued=%v Err=%v, want queued", fr.SourcePath, fr.Queued, fr.Err)
			}
		}
		if len(client.checkCalls) != 2 {
			t.Fatalf("expected one pre-screen per file (2), got %d: %+v", len(client.checkCalls), client.checkCalls)
		}
		for _, q := range client.checkCalls {
			if q.FastHash == "" || q.SizeBytes <= 0 || q.FullHash != "" {
				t.Errorf("query %+v, want a fast pre-screen with fastHash and sizeBytes", q)
			}
		}
	})

	t.Run("older server's 400 falls back to the full-hash lookup", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		writeCard(t, cardRoot, map[string]string{"IMG_1.jpg": "file1", "IMG_2.jpg": "file2"})

		store := openStoreT(t)
		client := &fakeCheckContentClient{checkFunc: oldServer(liveDuplicate("ACTIVE"))}
		e := newOfflineTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"), "/storage/staging/agent-1", store)

		res, err := e.IngestCardOffline(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCardOffline: %v", err)
		}
		for _, fr := range res.Files {
			if !fr.Skipped || fr.Queued || fr.Err != nil {
				t.Errorf("%s: Skipped=%v Queued=%v Err=%v, want a duplicate skip", fr.SourcePath, fr.Skipped, fr.Queued, fr.Err)
			}
		}
		if len(client.checkCalls) != 3 {
			t.Errorf("expected 3 check calls (1 rejected pre-screen + 2 full-hash lookups), got %d: %+v", len(client.checkCalls), client.checkCalls)
		}
	})

	t.Run("duplicate with non-live lifecycle state proceeds with local write", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		if err := os.MkdirAll(cardRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cardRoot, "IMG_ARCHIVED.jpg"), []byte("offline-archived-content"), 0o644); err != nil {
			t.Fatal(err)
		}

		store := openStoreT(t)
		client := &duplicateCheckClient{
			nodeUUID:       "0190f1a2-offline-archived-uuid",
			filePath:       "/storage/archive/2026/IMG_ARCHIVED.jpg",
			lifecycleState: "ARCHIVED",
		}
		archiveRoot := filepath.Join(dir, "archive")
		localRoot := filepath.Join(dir, "local")
		e := newOfflineTestEngine(t, client, archiveRoot, localRoot, "/storage/staging/agent-1", store)

		res, err := e.IngestCardOffline(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCardOffline: %v", err)
		}
		if len(res.Files) != 1 {
			t.Fatalf("got %d files, want 1", len(res.Files))
		}
		fr := res.Files[0]
		if fr.Skipped {
			t.Errorf("expected non-live (ARCHIVED) duplicate to NOT be skipped")
		}
		if !fr.Queued {
			t.Errorf("expected file to be Queued=true")
		}
	})

	t.Run("HTTPError per-file error does not latch dedupUnavailable", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		if err := os.MkdirAll(cardRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cardRoot, "IMG_1.jpg"), []byte("file1"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cardRoot, "IMG_2.jpg"), []byte("file2"), 0o644); err != nil {
			t.Fatal(err)
		}

		store := openStoreT(t)
		callCount := 0
		client := &fakeCheckContentClient{
			checkFunc: func(context.Context, branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
				callCount++
				// Return 500 HTTPError (server reachable, per-request error)
				return branchdam.ContentCheckResult{}, &branchdam.HTTPError{StatusCode: http.StatusInternalServerError, Body: "internal error"}
			},
		}
		archiveRoot := filepath.Join(dir, "archive")
		localRoot := filepath.Join(dir, "local")
		e := newOfflineTestEngine(t, client, archiveRoot, localRoot, "/storage/staging/agent-1", store)

		res, err := e.IngestCardOffline(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCardOffline: %v", err)
		}
		if len(res.Files) != 2 {
			t.Fatalf("got %d files, want 2", len(res.Files))
		}
		// Since HTTPError (500) is per-request and does not latch, both files should attempt preflight check
		if callCount != 2 {
			t.Errorf("expected 2 preflight attempts (not latched on 500), got %d", callCount)
		}
	})

	t.Run("AlreadyIngested destination match skips pre-flight check", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		dir1 := filepath.Join(cardRoot, "DCIM", "100MSDCF")
		dir2 := filepath.Join(cardRoot, "DCIM", "101MSDCF")
		if err := os.MkdirAll(dir1, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dir2, 0o755); err != nil {
			t.Fatal(err)
		}
		content := []byte("already-existing-content")
		if err := os.WriteFile(filepath.Join(dir1, "IMG_DUP.jpg"), content, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir2, "IMG_DUP.jpg"), content, 0o644); err != nil {
			t.Fatal(err)
		}

		store := openStoreT(t)
		callCount := 0
		client := &fakeCheckContentClient{
			checkFunc: func(context.Context, branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
				callCount++
				return branchdam.ContentCheckResult{}, nil
			},
		}
		archiveRoot := filepath.Join(dir, "archive")
		localRoot := filepath.Join(dir, "local")
		e := newOfflineTestEngine(t, client, archiveRoot, localRoot, "/storage/staging/agent-1", store)
		e.Ingest.PathTemplate = "{original_name}"

		res, err := e.IngestCardOffline(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCardOffline: %v", err)
		}
		if len(res.Files) != 2 {
			t.Fatalf("got %d files, want 2", len(res.Files))
		}

		var queued, skipped int
		for _, f := range res.Files {
			if f.Err != nil {
				t.Fatalf("unexpected error: %v", f.Err)
			}
			if f.Skipped {
				skipped++
				if f.SkipReason != "already ingested (identical file exists at destination)" {
					t.Errorf("SkipReason = %q, want 'already ingested (identical file exists at destination)'", f.SkipReason)
				}
			} else if f.Queued {
				queued++
			}
		}
		if queued != 1 || skipped != 1 {
			t.Fatalf("got queued=%d skipped=%d, want 1 and 1", queued, skipped)
		}
		// First file called pre-flight (callCount=1); second file was AlreadyIngested so it skipped pre-flight check (callCount stays 1)
		if callCount != 1 {
			t.Errorf("expected exactly 1 CheckContent call (second file skipped pre-flight via AlreadyIngested), got %d", callCount)
		}
	})
}

func TestOfflineFileResultOutcome(t *testing.T) {
	cases := []struct {
		name string
		fr   OfflineFileResult
		want OfflineOutcome
	}{
		{"error wins", OfflineFileResult{Err: errors.New("boom"), Queued: true, AlreadyQueued: true}, OfflineOutcomeFailed},
		{"fresh queue", OfflineFileResult{Queued: true}, OfflineOutcomeQueued},
		{"resume", OfflineFileResult{Queued: true, AlreadyQueued: true}, OfflineOutcomeResumed},
		{"resumed sidecar", OfflineFileResult{Queued: true, AlreadyQueued: true, Skipped: true, IsSidecar: true}, OfflineOutcomeResumed},
		{"fresh sidecar", OfflineFileResult{Queued: true, Skipped: true, IsSidecar: true}, OfflineOutcomeSkipped},
		{"deliberate skip", OfflineFileResult{Skipped: true, SkipReason: "OS metadata"}, OfflineOutcomeSkipped},
		{"neither written nor resumed", OfflineFileResult{SourcePath: "a.jpg"}, OfflineOutcomeFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.fr.Outcome(); got != tc.want {
				t.Errorf("Outcome() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestCopyToArchiveKeepsPlacedCopyOnVerifyReadError: when the post-rename
// re-read fails (transport/read error, not a hash mismatch), the copy that
// was just placed must stay -- its bytes were hash-checked on the way in --
// and the error must be transient (not a conflict), so the next attempt
// re-verifies the file in place and succeeds.
func TestCopyToArchiveKeepsPlacedCopyOnVerifyReadError(t *testing.T) {
	dir := t.TempDir()
	localPath := filepath.Join(dir, "local.bin")
	if err := os.WriteFile(localPath, []byte("payload-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(dir, "archive", "final.bin")
	wantHash := blake3Hex(t, localPath)

	orig := archiveVerifyFn
	t.Cleanup(func() { archiveVerifyFn = orig })
	archiveVerifyFn = func(path, want string, opts ...WriteOption) (VerifyResult, error) {
		return VerifyResult{}, errors.New("simulated NAS read failure")
	}

	err := CopyToArchive(localPath, archivePath, wantHash)
	if err == nil {
		t.Fatal("expected an error when the post-rename verify cannot read the file")
	}
	if errors.Is(err, ErrArchiveConflict) || errors.Is(err, ErrLocalCopyMismatch) {
		t.Fatalf("a read error must be transient, got terminal %v", err)
	}
	if got, rerr := os.ReadFile(archivePath); rerr != nil || string(got) != "payload-bytes" {
		t.Fatalf("placed archive copy was removed on a verify read error: %q, %v", got, rerr)
	}

	// Next attempt, mount healthy again: the file in place verifies.
	archiveVerifyFn = orig
	if err := CopyToArchive(localPath, archivePath, wantHash); err != nil {
		t.Fatalf("retry after a verify read error: %v", err)
	}
}

// TestCopyToArchiveRemovesOwnCopyOnGenuineMismatch pins the other half: a
// file this call just placed that reads back with the wrong hash is the
// agent's own bad copy and is removed.
func TestCopyToArchiveRemovesOwnCopyOnGenuineMismatch(t *testing.T) {
	dir := t.TempDir()
	localPath := filepath.Join(dir, "local.bin")
	if err := os.WriteFile(localPath, []byte("payload-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(dir, "archive", "final.bin")
	orig := archiveVerifyFn
	t.Cleanup(func() { archiveVerifyFn = orig })
	archiveVerifyFn = func(path, want string, opts ...WriteOption) (VerifyResult, error) {
		return VerifyResult{Path: path, Hash: "bitrot", Verified: false}, nil
	}
	if err := CopyToArchive(localPath, archivePath, blake3Hex(t, localPath)); err == nil {
		t.Fatal("expected an error on a mismatching read-back")
	}
	if _, err := os.Stat(archivePath); !os.IsNotExist(err) {
		t.Errorf("own mismatching copy should have been removed: %v", err)
	}
}

// TestCopyToArchiveSymlinkAtArchivePathIsConflict: a symlink at the final
// archive name is never followed, even when its target is byte-identical.
// Following symlinks there is a deliberate future opt-in.
func TestCopyToArchiveSymlinkAtArchivePathIsConflict(t *testing.T) {
	dir := t.TempDir()
	localPath := filepath.Join(dir, "local.bin")
	if err := os.WriteFile(localPath, []byte("payload-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "elsewhere.bin")
	if err := os.WriteFile(target, []byte("payload-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(dir, "archive", "final.bin")
	if err := os.MkdirAll(filepath.Dir(archivePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, archivePath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	err := CopyToArchive(localPath, archivePath, blake3Hex(t, localPath))
	if !errors.Is(err, ErrArchiveConflict) {
		t.Fatalf("err = %v, want ErrArchiveConflict for a symlink at the archive path", err)
	}
	if info, lerr := os.Lstat(archivePath); lerr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("symlink at the archive path was replaced: %v", lerr)
	}
}

// TestOfflineSlotUsableUnknownArchiveStatIsUsable: an archive Lstat error
// other than "not there" means "unknown" -- the slot is usable for the
// local write (CopyToArchive guards the archive at drain time) and no
// content comparison is attempted.
func TestOfflineSlotUsableUnknownArchiveStatIsUsable(t *testing.T) {
	t.Run("ENOTDIR: archive root is a file", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "a.jpg")
		if err := os.WriteFile(src, []byte("real-data"), 0o644); err != nil {
			t.Fatal(err)
		}
		archiveRoot := filepath.Join(dir, "archive-is-a-file")
		if err := os.WriteFile(archiveRoot, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		e := newOfflineTestEngine(t, failingClient{}, archiveRoot, filepath.Join(dir, "local"), "/storage/staging/agent-1", openStoreT(t))
		ok, err := e.offlineSlotUsable(context.Background(), DestinationResolution{RelPath: "a.jpg"}, src, true)
		if err != nil || !ok {
			t.Fatalf("offlineSlotUsable = %v, %v; want usable for an unknown archive state", ok, err)
		}
	})
	t.Run("EACCES: unreadable archive dir", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("permission bits are not enforced on Windows or for root")
		}
		dir := t.TempDir()
		src := filepath.Join(dir, "a.jpg")
		if err := os.WriteFile(src, []byte("real-data"), 0o644); err != nil {
			t.Fatal(err)
		}
		archiveRoot := filepath.Join(dir, "archive")
		locked := filepath.Join(archiveRoot, "locked")
		if err := os.MkdirAll(locked, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(locked, "a.jpg"), []byte("different"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		e := newOfflineTestEngine(t, failingClient{}, archiveRoot, filepath.Join(dir, "local"), "/storage/staging/agent-1", openStoreT(t))
		ok, err := e.offlineSlotUsable(context.Background(), DestinationResolution{RelPath: filepath.Join("locked", "a.jpg")}, src, true)
		if err != nil || !ok {
			t.Fatalf("offlineSlotUsable = %v, %v; want usable for an unreadable archive dir", ok, err)
		}
	})
	t.Run("non-regular entry at the archive name is not usable", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "a.jpg")
		if err := os.WriteFile(src, []byte("real-data"), 0o644); err != nil {
			t.Fatal(err)
		}
		archiveRoot := filepath.Join(dir, "archive")
		if err := os.MkdirAll(filepath.Join(archiveRoot, "a.jpg"), 0o755); err != nil {
			t.Fatal(err)
		}
		e := newOfflineTestEngine(t, failingClient{}, archiveRoot, filepath.Join(dir, "local"), "/storage/staging/agent-1", openStoreT(t))
		ok, err := e.offlineSlotUsable(context.Background(), DestinationResolution{RelPath: "a.jpg"}, src, true)
		if err != nil || ok {
			t.Fatalf("offlineSlotUsable = %v, %v; want not usable for a directory at the archive name", ok, err)
		}
	})
}
