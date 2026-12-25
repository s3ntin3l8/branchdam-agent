package ingest

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

// TestUploadRedirectHoldsAndQueuesAsRedirected: a server that answers uploads
// with a redirect. The first file and every later one are queued as
// redirected (not unreachable) after a single request, and Drain sends them
// once the URL answers properly.
func TestUploadRedirectHoldsAndQueuesAsRedirected(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "first bytes", time.Time{})
	writeUploadCardFile(t, card, "IMG_0001.xmp", "<xmp/>", time.Time{})
	writeUploadCardFile(t, card, "IMG_0002.JPG", "second bytes", time.Time{})

	srv := &flakyUploadServer{failStatus: http.StatusMovedPermanently}
	client := startFlakyServer(t, srv)
	store, _ := openUploadQueue(t)
	e := newUploadEngine(client, localRoot)
	e.Queue = store

	files := ingestOne(t, e, card)
	if got := srv.count(); got != 1 {
		t.Fatalf("upload requests = %d, want 1 (then the latch)", got)
	}
	for _, fr := range files {
		if fr.Err != nil || !fr.Queued || fr.HoldReason != HoldRedirected {
			t.Errorf("%s = {Err:%v Queued:%v Hold:%q}, want queued as redirected", fr.SourcePath, fr.Err, fr.Queued, fr.HoldReason)
		}
		if fr.SkipReason != "server redirects -- queued, correct server.baseUrl to upload" {
			t.Errorf("%s SkipReason = %q", fr.SourcePath, fr.SkipReason)
		}
	}

	// server.baseUrl is corrected.
	srv.set(func(s *flakyUploadServer) { s.accept = 1 << 20 })
	stats, err := Drain(context.Background(), client, store, "agent-1", nil)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if stats.UploadsDone != 3 || stats.UploadsFailed != 0 {
		t.Fatalf("stats = %+v, want 3 uploads done", stats)
	}
}
