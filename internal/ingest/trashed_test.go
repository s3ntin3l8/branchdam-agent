package ingest

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

const trashedNode = "0190f1a2-3b4c-7d5e-8f6a-1b2c3d4e5f99"

// trashedCheck answers check-content like branchDAM does for content only a
// trashed node holds: the fast pre-screen says possibleMatch, the full-hash
// lookup says found=false, trashed=true with the node's UUID.
func trashedCheck(_ context.Context, q branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
	if q.FullHash == "" {
		return branchdam.ContentCheckResult{PossibleMatch: true}, nil
	}
	return branchdam.ContentCheckResult{Trashed: true, NodeUUID: trashedNode}, nil
}

// A trashed full-hash answer skips only the server-bound step: both copies
// stay, nothing is registered, and the file is reported as trashed on the
// server (not a duplicate, not a failure).
func TestIngestFileSkipsRegistrationForTrashedContent(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	writeCard(t, cardRoot, map[string]string{"DSC0001.JPG": "trashed-image-bytes"})
	client := &fakeCheckContentClient{checkFunc: trashedCheck}
	e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))

	res, err := e.IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	fr := res.Files[0]
	if fr.Err != nil {
		t.Fatalf("file error: %v", fr.Err)
	}
	if !fr.Skipped || !fr.TrashedOnServer || fr.SkipReason != "trashed on server" || fr.ExistingNodeUUID != trashedNode {
		t.Errorf("result = skipped %v trashed %v reason %q node %q", fr.Skipped, fr.TrashedOnServer, fr.SkipReason, fr.ExistingNodeUUID)
	}
	if len(client.calls) != 0 {
		t.Errorf("registered %d nodes, want none", len(client.calls))
	}
	for _, p := range []string{fr.ArchivePath, fr.LocalPath} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("copy kept for a trashed file is missing: %v", err)
		}
	}
}

// An older server never sends trashed, and a found live node still dedups
// as before: nothing changes without the new fields.
func TestIngestFileWithoutTheTrashedFieldIsUnchanged(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	writeCard(t, cardRoot, map[string]string{"DSC0001.JPG": "older-server-bytes"})
	client := &fakeCheckContentClient{checkFunc: prescreenServer(false, branchdam.ContentCheckResult{})}
	e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))
	res, err := e.IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatal(err)
	}
	if fr := res.Files[0]; fr.Skipped || fr.TrashedOnServer || fr.Err != nil || len(client.calls) != 1 {
		t.Errorf("result = %+v, calls %d; want a normal registration", fr, len(client.calls))
	}
}

func TestIngestCardOfflineChecksForTrashedContent(t *testing.T) {
	for _, tt := range []struct {
		name    string
		check   func(context.Context, branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error)
		trashed bool
	}{
		{"trashed", trashedCheck, true},
		{"older server", prescreenServer(true, branchdam.ContentCheckResult{}), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cardRoot := filepath.Join(dir, "card")
			const name, contents = "DSC0001.JPG", "image-bytes"
			writeCard(t, cardRoot, map[string]string{name: contents})
			client := &fakeCheckContentClient{checkFunc: tt.check}
			store := openStoreT(t)
			archiveRoot := filepath.Join(dir, "archive")
			e := newOfflineTestEngine(t, client, archiveRoot, filepath.Join(dir, "local"), "/storage/staging/agent-1", store)

			res, err := e.IngestCardOffline(context.Background(), cardRoot)
			if err != nil || len(res.Files) != 1 {
				t.Fatalf("IngestCardOffline returned %d files, err=%v", len(res.Files), err)
			}
			fr := res.Files[0]
			if fr.Err != nil || !fr.LocalVerify.Verified {
				t.Fatalf("expected a verified local copy: %+v", fr)
			}
			if data, err := os.ReadFile(fr.LocalPath); err != nil || string(data) != contents {
				t.Errorf("local copy = %q, err=%v", data, err)
			}
			if _, err := os.Stat(filepath.Join(archiveRoot, name)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("expected no archive copy, stat err=%v", err)
			}

			rows := allRows(t, store)
			if tt.trashed {
				if fr.Outcome() != OfflineOutcomeSkipped || !fr.TrashedOnServer || fr.SkipReason != "trashed on server" || fr.ExistingNodeUUID != trashedNode || fr.Queued || fr.SubmittedInline {
					t.Errorf("expected a local-only trashed skip: %+v", fr)
				}
				if len(rows) != 0 || len(client.calls) != 0 {
					t.Errorf("got %d queue rows and %d registration calls, want neither", len(rows), len(client.calls))
				}
			} else {
				if fr.Outcome() != OfflineOutcomeQueued || fr.TrashedOnServer || !fr.SubmittedInline {
					t.Errorf("expected normal offline ingest: %+v", fr)
				}
				if len(rows) != 1 || rows[0].ArchiveCopyStatus != queue.StatusPending || len(client.calls) != 1 {
					t.Errorf("expected one queued archive copy and one registration, got %d rows and %d calls", len(rows), len(client.calls))
				}
			}
		})
	}
}

// The drain ends a queued upload the server answered DEDUPLICATED/TRASHED as
// trashed_on_server: not retried, not failed, no verify of the copy, no move,
// and a second pass never offers it again.
func TestDrainTrashedAnswerEndsTheRowTerminal(t *testing.T) {
	const content = "queued bytes"
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", content, time.Time{})
	store, _ := openUploadQueue(t)
	node := ingestOne(t, meteredQueueEngine(t, localRoot, store), card)[0].UploadQueueID
	local := filepath.Join(localRoot, "2026", "IMG_0001.JPG")

	client := &drainUploadClient{
		status: "DEDUPLICATED", lifecycleState: "TRASHED",
		relPath: func(o branchdam.UploadOptions) string { return "2025/" + o.Filename },
	}
	now := time.Now()
	stats, err := Drain(context.Background(), client, store, "agent-1", fixedNow(now))
	if err != nil {
		t.Fatal(err)
	}
	r := rowByNode(t, store, node)
	if r.UploadStatus != queue.StatusTrashedOnServer || r.ServerNodeUUID != "srv-node-1" || r.LocalPath != local {
		t.Fatalf("row = %+v", r)
	}
	if stats.UploadsTrashed != 1 || stats.UploadsDone != 0 || stats.UploadsFailed != 0 {
		t.Errorf("stats = %+v", stats)
	}
	if _, err := os.Stat(local); err != nil {
		t.Errorf("the local copy must stay: %v", err)
	}
	if _, err := os.Stat(filepath.Join(localRoot, "2025", "IMG_0001.JPG")); !os.IsNotExist(err) {
		t.Errorf("nothing may be placed at a server path: %v", err)
	}

	// Status surface: counted apart from done and failed, and not pending.
	c, err := store.Counts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.TrashedOnServer != 1 || c.Done != 0 || c.Failed != 0 || c.Pending() != 0 {
		t.Errorf("counts = %+v", c)
	}

	// A second drain pass and a second (metered) ingest pass never offer it.
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(now.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	second := ingestOne(t, meteredQueueEngine(t, localRoot, store), card)[0]
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(now.Add(2*time.Hour))); err != nil {
		t.Fatal(err)
	}
	if len(client.uploads) != 1 {
		t.Errorf("uploads = %d, want 1: a trashed row was offered again", len(client.uploads))
	}
	if !second.TrashedOnServer || second.UploadQueueID != "" || len(allRows(t, store)) != 1 {
		t.Errorf("second ingest = %+v, rows = %d; want skipped as trashed with no new row", second, len(allRows(t, store)))
	}
}

// A DEDUPLICATED answer on a live node (ACTIVE/HIDDEN) or from an older
// server without lifecycleState is a normal done row.
func TestDrainDeduplicatedWithoutTrashedStateIsDone(t *testing.T) {
	for _, state := range []string{"", "ACTIVE", "HIDDEN"} {
		t.Run("lifecycleState="+state, func(t *testing.T) {
			dir := t.TempDir()
			card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
			writeUploadCardFile(t, card, "IMG_0001.JPG", "queued bytes", time.Time{})
			store, _ := openUploadQueue(t)
			node := ingestOne(t, meteredQueueEngine(t, localRoot, store), card)[0].UploadQueueID
			client := &drainUploadClient{status: "DEDUPLICATED", lifecycleState: state}
			stats, err := Drain(context.Background(), client, store, "agent-1", fixedNow(time.Now()))
			if err != nil {
				t.Fatal(err)
			}
			if r := rowByNode(t, store, node); r.UploadStatus != queue.StatusDone || stats.UploadsDone != 1 || stats.UploadsTrashed != 0 {
				t.Errorf("row = %+v stats = %+v, want DONE", r, stats)
			}
		})
	}
}

// An upload-mode ingest the server answers as trashed keeps the verified
// copy at the agent's own path, reports "trashed on server", and closes a
// queued deferral of the same file.
func TestUploadIngestKeepsACopyTheServerReportsTrashed(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "queued bytes", time.Time{})
	store, _ := openUploadQueue(t)
	node := ingestOne(t, meteredQueueEngine(t, localRoot, store), card)[0].UploadQueueID

	up := &recordingUploader{status: "DEDUPLICATED", lifecycle: "TRASHED"}
	e := newUploadEngine(up, localRoot)
	e.Queue = store
	fr := ingestOne(t, e, card)[0]
	if fr.Err != nil || !fr.Skipped || !fr.TrashedOnServer || fr.SkipReason != "trashed on server" || fr.ExistingNodeUUID != "node-1" {
		t.Fatalf("result = %+v", fr)
	}
	if _, err := os.Stat(filepath.Join(localRoot, "2026", "IMG_0001.JPG")); err != nil {
		t.Errorf("local copy: %v", err)
	}
	if r := rowByNode(t, store, node); r.UploadStatus != queue.StatusTrashedOnServer {
		t.Errorf("the queued deferral must end trashed_on_server: %+v", r)
	}
}

// A same-size rewrite fails a DEDUPLICATED answer's re-hash; a trashed answer
// skips that verify (no node of ours was created), so the row still ends
// trashed_on_server and the copy is left alone.
func TestDrainTrashedAnswerSkipsTheCopyVerify(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "queued bytes", time.Time{})
	store, _ := openUploadQueue(t)
	node := ingestOne(t, meteredQueueEngine(t, localRoot, store), card)[0].UploadQueueID
	rewriteSameStat(t, filepath.Join(localRoot, "2026", "IMG_0001.JPG"), []byte("edited bytes"))
	verifyOpensFrom(t, 1, func(string) (io.ReadCloser, VerifyMethod, error) {
		t.Error("a trashed answer must not re-hash the copy")
		return nil, "", errors.New("unexpected verify")
	})
	client := &drainUploadClient{status: "DEDUPLICATED", lifecycleState: "TRASHED"}
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(time.Now())); err != nil {
		t.Fatal(err)
	}
	if r := rowByNode(t, store, node); r.UploadStatus != queue.StatusTrashedOnServer {
		t.Errorf("row = %+v", r)
	}
}

// The tus pre-screen answers a trashed full-hash lookup as the server's own
// DEDUPLICATED/TRASHED upload answer, so nothing is sent; a found-but-trashed
// answer from an older server (no trashed field) still uploads as before.
func TestTusPreScreenTrashedAnswer(t *testing.T) {
	hash := strings.Repeat("a", 64)
	checker := func(res branchdam.ContentCheckResult) contentChecker {
		return &fakeCheckContentClient{checkFunc: func(context.Context, branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
			return res, nil
		}}
	}
	hit := tusPreScreen(context.Background(), checker(branchdam.ContentCheckResult{Trashed: true, NodeUUID: trashedNode}), time.Second, &dedupState{}, "/x", hash)
	if hit == nil || !hit.TrashedOnServer() || hit.NodeUUID != trashedNode {
		t.Fatalf("hit = %+v, want a trashed answer", hit)
	}
	older := branchdam.ContentCheckResult{Found: true, NodeUUID: trashedNode, LifecycleState: "TRASHED", RelativePath: "2026/a.jpg"}
	if hit := tusPreScreen(context.Background(), checker(older), time.Second, &dedupState{}, "/x", hash); hit != nil {
		t.Errorf("hit = %+v, an older server's trashed node must still upload", hit)
	}
}

// A second pass over the same card finds both copies already in place and
// asks the server again: a trashed answer must skip, not register a node.
func TestReingestOfTrashedContentStaysSkipped(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	writeCard(t, cardRoot, map[string]string{"DSC0001.JPG": "trashed-reingest-bytes"})
	client := &fakeCheckContentClient{checkFunc: trashedCheck}
	e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))
	for pass := 1; pass <= 2; pass++ {
		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		fr := res.Files[0]
		if fr.Err != nil || !fr.Skipped || !fr.TrashedOnServer || fr.SkipReason != "trashed on server" || fr.ExistingNodeUUID != trashedNode {
			t.Fatalf("pass %d result = %+v", pass, fr)
		}
	}
	if len(client.calls) != 0 {
		t.Errorf("registered %d nodes, want none", len(client.calls))
	}
}

func TestOfflineReingestOfTrashedContentStaysSkipped(t *testing.T) {
	const name, contents = "DSC0001.JPG", "trashed-reingest-bytes"
	for _, conflict := range []string{"none", "local", "archive"} {
		t.Run(conflict, func(t *testing.T) {
			dir := t.TempDir()
			cardRoot := filepath.Join(dir, "card")
			localRoot, archiveRoot := filepath.Join(dir, "local"), filepath.Join(dir, "archive")
			writeCard(t, cardRoot, map[string]string{name: contents})
			client := &fakeCheckContentClient{checkFunc: trashedCheck}
			store := openStoreT(t)
			e := newOfflineTestEngine(t, client, archiveRoot, localRoot, "/storage/staging/agent-1", store)

			keptName, localCount := name, 1
			switch conflict {
			case "local":
				writeCard(t, localRoot, map[string]string{name: strings.Repeat("x", len(contents))})
				keptName, localCount = "DSC0001_2.JPG", 2
			case "archive":
				writeCard(t, archiveRoot, map[string]string{name: "another master"})
				writeCard(t, localRoot, map[string]string{"DSC0001_2.JPG": strings.Repeat("x", len(contents))})
				keptName, localCount = "DSC0001_3.JPG", 2
			}
			keptPath := filepath.Join(localRoot, keptName)
			for pass := 1; pass <= 3; pass++ {
				res, err := e.IngestCardOffline(context.Background(), cardRoot)
				if err != nil || len(res.Files) != 1 {
					t.Fatalf("pass %d returned %d files, err=%v", pass, len(res.Files), err)
				}
				fr := res.Files[0]
				if fr.Outcome() != OfflineOutcomeSkipped || !fr.TrashedOnServer || fr.SkipReason != "trashed on server" || fr.ExistingNodeUUID != trashedNode || fr.Queued {
					t.Fatalf("pass %d result = %+v", pass, fr)
				}
				if fr.LocalPath != keptPath || fr.LocalVerify.Path != keptPath || !fr.LocalVerify.Verified {
					t.Fatalf("pass %d: want verified copy at %s, got %+v", pass, keptPath, fr)
				}
			}
			if entries, err := os.ReadDir(localRoot); err != nil || len(entries) != localCount {
				t.Errorf("local directory has %d entries, want %d, err=%v", len(entries), localCount, err)
			}
			if data, err := os.ReadFile(keptPath); err != nil || string(data) != contents {
				t.Errorf("kept copy = %q, err=%v", data, err)
			}
			if rows := allRows(t, store); len(rows) != 0 || len(client.calls) != 0 {
				t.Errorf("got %d queue rows and %d registration calls, want neither", len(rows), len(client.calls))
			}
		})
	}
}

// A queued sidecar of a master the server holds only in its trash is held
// back with it, never uploaded alone.
func TestDrainHoldsSidecarOfTrashedMaster(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "master bytes", time.Time{})
	writeUploadCardFile(t, card, "IMG_0001.xmp", "<xmp/>", time.Time{})
	store, _ := openUploadQueue(t)
	ingestOne(t, meteredQueueEngine(t, localRoot, store), card)

	client := &drainUploadClient{
		status: "DEDUPLICATED", lifecycleState: "TRASHED",
		relPath: func(o branchdam.UploadOptions) string { return "2025/" + o.Filename },
	}
	if _, err := Drain(context.Background(), client, store, "agent-1", fixedNow(time.Now())); err != nil {
		t.Fatal(err)
	}
	rows := allRows(t, store)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want master and sidecar", len(rows))
	}
	for _, r := range rows {
		if r.UploadStatus != queue.StatusTrashedOnServer {
			t.Errorf("row %s = %s, want trashed_on_server", r.LocalPath, r.UploadStatus)
		}
	}
	if len(client.uploads) != 1 {
		t.Errorf("uploads = %d, want 1 (the master only)", len(client.uploads))
	}
}
