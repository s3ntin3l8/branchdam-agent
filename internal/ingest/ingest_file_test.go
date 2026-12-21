package ingest

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
)

func TestIngestFileDedupPreFlight(t *testing.T) {
	t.Run("possibleMatch then live full-hash match skips and removes both copies", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		writeCard(t, cardRoot, map[string]string{"DSC0001.JPG": "duplicate-image-bytes"})
		srcPath := filepath.Join(cardRoot, "DSC0001.JPG")
		wantFast, wantFull := wantHashes(t, srcPath)

		client := &fakeCheckContentClient{checkFunc: prescreenServer(true, liveDuplicate("ACTIVE"))}
		e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))

		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		if len(res.Files) != 1 {
			t.Fatalf("got %d files, want 1", len(res.Files))
		}
		fr := res.Files[0]
		if fr.Err != nil {
			t.Fatalf("unexpected file error: %v", fr.Err)
		}
		if !fr.Skipped {
			t.Errorf("expected Skipped=true, got false")
		}
		if fr.ExistingNodeUUID != "0190f1a2-3b4c-7d5e-8f6a-1b2c3d4e5f60" {
			t.Errorf("ExistingNodeUUID = %q", fr.ExistingNodeUUID)
		}
		wantReason := "duplicate: already in library as node 0190f1a2-3b4c-7d5e-8f6a-1b2c3d4e5f60 at /storage/archive/2026/2026-07-15_ILCE-7M4/DSC0001.JPG"
		if fr.SkipReason != wantReason {
			t.Errorf("SkipReason = %q, want %q", fr.SkipReason, wantReason)
		}
		if _, err := os.Stat(fr.ArchivePath); !os.IsNotExist(err) {
			t.Errorf("archive copy of a duplicate must be removed, err=%v", err)
		}
		if _, err := os.Stat(fr.LocalPath); !os.IsNotExist(err) {
			t.Errorf("local copy of a duplicate must be removed, err=%v", err)
		}
		if len(client.calls) != 0 {
			t.Errorf("expected 0 PostNodeCreated calls, got %d", len(client.calls))
		}
		if len(client.checkCalls) != 2 {
			t.Fatalf("expected 2 CheckContent calls (pre-screen then confirm), got %d", len(client.checkCalls))
		}
		pre, confirm := client.checkCalls[0], client.checkCalls[1]
		if pre.FastHash != wantFast || pre.SizeBytes != int64(len("duplicate-image-bytes")) || pre.FullHash != "" {
			t.Errorf("pre-screen query = %+v, want fastHash=%s sizeBytes=%d and no fullHash", pre, wantFast, len("duplicate-image-bytes"))
		}
		if confirm.FullHash != wantFull {
			t.Errorf("confirm fullHash = %q, want %q", confirm.FullHash, wantFull)
		}
	})

	t.Run("dedup uses the in-flight hashes and never re-reads the card", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		writeCard(t, cardRoot, map[string]string{"DSC0001.JPG": "read-once-bytes"})
		srcPath := filepath.Join(cardRoot, "DSC0001.JPG")
		_, wantFull := wantHashes(t, srcPath)

		archiveRoot := filepath.Join(dir, "archive")
		localRoot := filepath.Join(dir, "local")
		var copiesExistedAtCheck bool
		client := &fakeCheckContentClient{}
		client.checkFunc = func(ctx context.Context, q branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
			if q.FullHash == "" {
				// The check runs after the single copy: both copies exist.
				// Pull the card file away; any later read of it for
				// hashing would fail.
				_, aErr := os.Stat(filepath.Join(archiveRoot, "DSC0001.JPG"))
				_, lErr := os.Stat(filepath.Join(localRoot, "DSC0001.JPG"))
				copiesExistedAtCheck = aErr == nil && lErr == nil
				if err := os.Remove(srcPath); err != nil {
					t.Fatal(err)
				}
			}
			return prescreenServer(true, liveDuplicate("ACTIVE"))(ctx, q)
		}
		e := newTestEngine(t, client, archiveRoot, localRoot)

		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		if !copiesExistedAtCheck {
			t.Error("content check ran before the copy: the card would be read more than once")
		}
		if len(client.checkCalls) != 2 || client.checkCalls[1].FullHash != wantFull {
			t.Fatalf("check calls = %+v, want a confirm carrying fullHash %s", client.checkCalls, wantFull)
		}
		if fr := res.Files[0]; !fr.Skipped || fr.Err != nil {
			t.Errorf("Skipped=%v Err=%v, want a duplicate skip", fr.Skipped, fr.Err)
		}
	})

	t.Run("HIDDEN node counts as live and is skipped", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		writeCard(t, cardRoot, map[string]string{"DSC0001.JPG": "hidden-node-bytes"})

		client := &fakeCheckContentClient{checkFunc: prescreenServer(true, liveDuplicate("HIDDEN"))}
		e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))

		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		fr := res.Files[0]
		if !fr.Skipped {
			t.Errorf("a HIDDEN duplicate must be skipped, got Skipped=false")
		}
		if len(client.calls) != 0 {
			t.Errorf("expected 0 PostNodeCreated calls, got %d", len(client.calls))
		}
	})

	t.Run("full-hash match on a non-live node proceeds", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		writeCard(t, cardRoot, map[string]string{"DSC0004.JPG": "archived-node-content"})

		client := &fakeCheckContentClient{checkFunc: prescreenServer(true, liveDuplicate("ARCHIVED"))}
		e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))

		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		fr := res.Files[0]
		if fr.Skipped || fr.Err != nil {
			t.Errorf("ARCHIVED duplicate: Skipped=%v Err=%v, want ingested", fr.Skipped, fr.Err)
		}
		if len(client.calls) != 1 {
			t.Errorf("expected 1 PostNodeCreated call, got %d", len(client.calls))
		}
		if _, err := os.Stat(fr.ArchivePath); err != nil {
			t.Errorf("archive copy missing: %v", err)
		}
	})

	t.Run("a match on this file's own archive path is not a duplicate", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		writeCard(t, cardRoot, map[string]string{"DSC0009.JPG": "self-indexed-bytes"})
		archiveRoot := filepath.Join(dir, "archive")

		client := &fakeCheckContentClient{}
		client.checkFunc = func(ctx context.Context, q branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
			// The server already indexed the copy this run just wrote:
			// the match is at this file's own archive container path
			// (newTestEngine maps archiveRoot to /storage/archive).
			if _, err := os.Stat(filepath.Join(archiveRoot, "DSC0009.JPG")); err != nil {
				t.Fatalf("archive copy not found at check time: %v", err)
			}
			self := liveDuplicate("ACTIVE")
			self.FilePath = "/storage/archive/DSC0009.JPG"
			return prescreenServer(true, self)(ctx, q)
		}
		e := newTestEngine(t, client, archiveRoot, filepath.Join(dir, "local"))

		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		fr := res.Files[0]
		if fr.Skipped || fr.Err != nil {
			t.Fatalf("Skipped=%v Err=%v, want ingested", fr.Skipped, fr.Err)
		}
		if _, err := os.Stat(fr.ArchivePath); err != nil {
			t.Errorf("own archive copy must not be removed: %v", err)
		}
	})

	t.Run("possibleMatch with a full-hash miss proceeds", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		writeCard(t, cardRoot, map[string]string{"DSC0002.JPG": "unique-image-bytes"})

		client := &fakeCheckContentClient{checkFunc: prescreenServer(true, branchdam.ContentCheckResult{Found: false})}
		e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))

		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		fr := res.Files[0]
		if fr.Err != nil {
			t.Fatalf("unexpected file error: %v", fr.Err)
		}
		if fr.Skipped {
			t.Errorf("expected file to NOT be skipped on a fast-hash false positive")
		}
		if len(client.checkCalls) != 2 {
			t.Errorf("expected 2 check calls, got %d", len(client.checkCalls))
		}
		if len(client.calls) != 1 {
			t.Errorf("expected 1 PostNodeCreated call, got %d", len(client.calls))
		}
		if _, err := os.Stat(fr.ArchivePath); err != nil {
			t.Errorf("archive file missing: %v", err)
		}
		if _, err := os.Stat(fr.LocalPath); err != nil {
			t.Errorf("local file missing: %v", err)
		}
	})

	t.Run("no possibleMatch never sends the full hash", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		writeCard(t, cardRoot, map[string]string{"DSC0003.JPG": "new-image-bytes"})

		client := &fakeCheckContentClient{checkFunc: prescreenServer(false, branchdam.ContentCheckResult{})}
		e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))

		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		fr := res.Files[0]
		if fr.Skipped || fr.Err != nil {
			t.Errorf("Skipped=%v Err=%v, want ingested", fr.Skipped, fr.Err)
		}
		if len(client.checkCalls) != 1 || client.checkCalls[0].FullHash != "" {
			t.Errorf("check calls = %+v, want only the fast pre-screen", client.checkCalls)
		}
		if len(client.calls) != 1 {
			t.Errorf("expected 1 PostNodeCreated call, got %d", len(client.calls))
		}
	})

	t.Run("older server's 400 falls back to the full-hash lookup without latching", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		writeCard(t, cardRoot, map[string]string{
			"DSC0001.JPG": "file1",
			"DSC0002.JPG": "file2",
			"DSC0003.JPG": "file3",
		})

		client := &fakeCheckContentClient{checkFunc: oldServer(liveDuplicate("ACTIVE"))}
		e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))

		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		if len(res.Files) != 3 {
			t.Fatalf("got %d files, want 3", len(res.Files))
		}
		for _, fr := range res.Files {
			if fr.Err != nil || !fr.Skipped || fr.ExistingNodeUUID == "" {
				t.Errorf("%s: Skipped=%v Err=%v, want a duplicate skip via the full-hash lookup", fr.SourcePath, fr.Skipped, fr.Err)
			}
		}
		// One rejected pre-screen, then a full-hash lookup per file: the
		// 400 switches the pass to full-hash lookups, it doesn't disable
		// dedup.
		if len(client.checkCalls) != 4 {
			t.Fatalf("expected 4 check calls (1 rejected pre-screen + 3 full-hash lookups), got %d: %+v", len(client.checkCalls), client.checkCalls)
		}
		if client.checkCalls[0].FullHash != "" {
			t.Errorf("first call should be the fast pre-screen, got %+v", client.checkCalls[0])
		}
		for i, q := range client.checkCalls[1:] {
			if q.FullHash == "" {
				t.Errorf("call %d after the 400 has no fullHash: %+v", i+1, q)
			}
		}
		if len(client.calls) != 0 {
			t.Errorf("expected 0 PostNodeCreated calls, got %d", len(client.calls))
		}
	})

	t.Run("400 on the full-hash confirm fails open without latching", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		writeCard(t, cardRoot, map[string]string{"DSC0001.JPG": "file1", "DSC0002.JPG": "file2"})

		client := &fakeCheckContentClient{checkFunc: func(_ context.Context, q branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
			if q.FullHash == "" {
				return branchdam.ContentCheckResult{PossibleMatch: true}, nil
			}
			return branchdam.ContentCheckResult{}, &branchdam.HTTPError{StatusCode: http.StatusBadRequest, Body: "bad request"}
		}}
		e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))

		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		for _, fr := range res.Files {
			if fr.Skipped || fr.Err != nil {
				t.Errorf("%s: Skipped=%v Err=%v, want ingested", fr.SourcePath, fr.Skipped, fr.Err)
			}
		}
		if len(client.checkCalls) != 4 {
			t.Errorf("expected 4 check calls (both files fully checked), got %d", len(client.checkCalls))
		}
	})

	t.Run("server 404 latches and skips the check for remaining files", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		writeCard(t, cardRoot, map[string]string{
			"DSC0001.JPG": "file1",
			"DSC0002.JPG": "file2",
			"DSC0003.JPG": "file3",
		})

		client := &fakeCheckContentClient{checkFunc: func(context.Context, branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
			return branchdam.ContentCheckResult{}, &branchdam.HTTPError{StatusCode: http.StatusNotFound, Body: "404 page not found"}
		}}
		e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))

		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		if len(res.Files) != 3 {
			t.Fatalf("got %d files, want 3", len(res.Files))
		}
		for _, fr := range res.Files {
			if fr.Skipped {
				t.Errorf("file %s was skipped", fr.SourcePath)
			}
		}
		if len(client.checkCalls) != 1 {
			t.Errorf("expected exactly 1 check call before latching, got %d", len(client.checkCalls))
		}
		if len(client.calls) != 3 {
			t.Errorf("expected 3 PostNodeCreated calls, got %d", len(client.calls))
		}
	})

	t.Run("server network failure fails open and proceeds", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		writeCard(t, cardRoot, map[string]string{"DSC0004.JPG": "failopen-image-bytes"})

		client := &fakeCheckContentClient{checkFunc: func(context.Context, branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
			return branchdam.ContentCheckResult{}, fmt.Errorf("connection refused")
		}}
		e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))

		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		fr := res.Files[0]
		if fr.Err != nil {
			t.Fatalf("unexpected error: %v", fr.Err)
		}
		if fr.Skipped {
			t.Errorf("expected file to NOT be skipped on network failure")
		}
		if len(client.calls) != 1 {
			t.Errorf("expected 1 PostNodeCreated call, got %d", len(client.calls))
		}
	})

	t.Run("disabled preflight skips CheckContent entirely", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		writeCard(t, cardRoot, map[string]string{"DSC0005.JPG": "disabled-preflight-bytes"})

		client := &fakeCheckContentClient{}
		e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))
		e.Ingest.PreflightTimeoutSecs = -1

		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		fr := res.Files[0]
		if fr.Skipped {
			t.Errorf("expected file to NOT be skipped, got Skipped=true")
		}
		if len(client.checkCalls) != 0 {
			t.Errorf("expected 0 CheckContent calls when disabled, got %d", len(client.checkCalls))
		}
	})

	t.Run("AlreadyIngested copies the server does not know are registered, not skipped", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		if err := os.MkdirAll(cardRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		content := []byte("already-ingested-image-bytes")
		srcPath := filepath.Join(cardRoot, "DSC0006.JPG")
		if err := os.WriteFile(srcPath, content, 0o644); err != nil {
			t.Fatal(err)
		}
		srcInfo, err := os.Stat(srcPath)
		if err != nil {
			t.Fatal(err)
		}

		client := &fakeCheckContentClient{
			checkFunc: prescreenServer(false, branchdam.ContentCheckResult{}),
		}
		archiveRoot := filepath.Join(dir, "archive")
		localRoot := filepath.Join(dir, "local")
		e := newTestEngine(t, client, archiveRoot, localRoot)

		vars := TemplateVars{
			OriginalName: "DSC0006.JPG",
			CapturedAt:   srcInfo.ModTime(),
		}
		destArchive := filepath.Join(archiveRoot, RenderPath(e.Ingest.PathTemplate, vars))
		destLocal := filepath.Join(localRoot, RenderPath(e.Ingest.PathTemplate, vars))
		if err := os.MkdirAll(filepath.Dir(destArchive), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(destLocal), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(destArchive, content, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(destLocal, content, 0o644); err != nil {
			t.Fatal(err)
		}

		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		if len(res.Files) != 1 {
			t.Fatalf("got %d files, want 1", len(res.Files))
		}
		// Copies at the destination prove nothing about registration:
		// with no queue row and the server not knowing the content, the
		// file is registered (from its existing copies), not skipped.
		fr := res.Files[0]
		if fr.Err != nil {
			t.Fatalf("unexpected file error: %v", fr.Err)
		}
		if fr.Skipped {
			t.Errorf("expected the unregistered copies to be registered, got Skipped (%q)", fr.SkipReason)
		}
		if len(client.checkCalls) != 1 || client.checkCalls[0].FullHash != blake3Hex(t, destLocal) {
			t.Errorf("CheckContent calls = %+v, want one with the copies' full hash", client.checkCalls)
		}
		if len(client.calls) != 1 || client.calls[0].FilePath != "/storage/archive/DSC0006.JPG" {
			t.Errorf("EVENT_NODE_CREATED posts = %+v, want one for /storage/archive/DSC0006.JPG", client.calls)
		}
	})

	t.Run("UploadStream mode bypasses pre-flight CheckContent", func(t *testing.T) {
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		if err := os.MkdirAll(cardRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cardRoot, "DSC0007.JPG"), []byte("upload-stream-data"), 0o644); err != nil {
			t.Fatal(err)
		}

		uploader := &fakeUploaderClient{}
		e := NewEngine(uploader, "test-agent", config.IngestConfig{
			LocalEditRoot:        filepath.Join(dir, "local"),
			UploadStream:         new(true),
			PreflightTimeoutSecs: 5,
		}, nil)

		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		if len(res.Files) != 1 {
			t.Fatalf("got %d files, want 1", len(res.Files))
		}
		if len(uploader.uploadCalls) != 1 {
			t.Errorf("expected 1 upload call, got %d", len(uploader.uploadCalls))
		}
	})
}

func TestCopyFinderSidecarAndGPS(t *testing.T) {
	for _, mode := range []string{"online", "offline"} {
		t.Run(mode, func(t *testing.T) {
			card, local, archive := t.TempDir(), t.TempDir(), t.TempDir()
			capture := time.Date(2026, 8, 11, 0, 0, 0, 0, time.UTC)
			master := writeUploadCardFile(t, card, "X 2.MP4", "video bytes", capture)
			sidecar := writeUploadCardFile(t, card, "X.SRT 2", sampleSRTWithFix, capture.AddDate(0, 0, 1))
			client := &fakeClient{}
			e := newTestEngine(t, client, archive, local)
			e.Ingest.PathTemplate = DefaultPathTemplate
			wantDir := filepath.Join("2026", "2026-08-11_unknown_camera")

			if mode == "online" {
				res, err := e.IngestCard(t.Context(), card)
				if err != nil || len(res.Files) != 2 {
					t.Fatalf("IngestCard: %+v, %v", res, err)
				}
				video, srt := res.Files[0], res.Files[1]
				if video.Err != nil || video.SourcePath != master || video.GPSSource != "srt" || video.Duplicate {
					t.Errorf("video result: %+v", video)
				}
				if srt.Err != nil || srt.SourcePath != sidecar || !srt.IsSidecar || !srt.Duplicate {
					t.Errorf("sidecar result: %+v", srt)
				}
				assertFinderFile(t, filepath.Join(archive, wantDir, "X 2.MP4"), "video bytes")
				assertFinderFile(t, filepath.Join(archive, wantDir, "X 2.SRT"), sampleSRTWithFix)
			} else {
				e.Queue = openStoreT(t)
				e.Tier0ContainerRoot = "/storage/staging/agent-1"
				n := 0
				e.NewNodeUUID = func() (string, error) { n++; return fmt.Sprintf("node-%d", n), nil }

				for _, resumed := range []bool{false, true} {
					res, err := e.IngestCardOffline(t.Context(), card)
					if err != nil || len(res.Files) != 2 {
						t.Fatalf("IngestCardOffline: %+v, %v", res, err)
					}
					video, srt := res.Files[0], res.Files[1]
					if video.Err != nil || video.SourcePath != master || !video.Queued || video.Duplicate || video.AlreadyQueued != resumed {
						t.Errorf("video result: %+v", video)
					}
					if srt.Err != nil || srt.SourcePath != sidecar || !srt.Queued || !srt.IsSidecar || !srt.Duplicate || srt.AlreadyQueued != resumed {
						t.Errorf("sidecar result: %+v", srt)
					}
					row, found, err := e.Queue.BySourcePath(t.Context(), sidecar)
					if err != nil || !found || row.FileExt != "srt" || row.LocalPath != filepath.Join(local, wantDir, "X 2.SRT") {
						t.Errorf("sidecar queue row: %+v, %t, %v", row, found, err)
					}
					assertFinderCardFiles(t, card, map[string]string{"X 2.MP4": "video bytes", "X.SRT 2": sampleSRTWithFix})
				}
			}

			if len(client.calls) != 1 {
				t.Fatalf("registered %d files, want only the video", len(client.calls))
			}
			payload := client.calls[0]
			if payload.GPSLatitude == nil || *payload.GPSLatitude != 30.335120 || payload.GPSLongitude == nil || *payload.GPSLongitude != -81.655480 {
				t.Errorf("expected the video to get GPS from its sidecar, got %+v", payload)
			}
			if payload.FileExt != "mp4" || payload.SourcePathHash == nil || *payload.SourcePathHash != sourcePathHash(master) {
				t.Errorf("video payload has the wrong extension or source hash: %+v", payload)
			}
			assertFinderFile(t, filepath.Join(local, wantDir, "X 2.MP4"), "video bytes")
			assertFinderFile(t, filepath.Join(local, wantDir, "X 2.SRT"), sampleSRTWithFix)
			assertFinderCardFiles(t, card, map[string]string{"X 2.MP4": "video bytes", "X.SRT 2": sampleSRTWithFix})
		})
	}
}
