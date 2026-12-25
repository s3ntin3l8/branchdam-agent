package ingest

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// assertTrashedSidecar fails unless fr is a sidecar reported as skipped
// because its master (node) is trashed on the server.
func assertTrashedSidecar(t *testing.T, fr FileResult, node string) {
	t.Helper()
	if fr.Err != nil || !fr.Skipped || !fr.TrashedOnServer || fr.SkipReason != trashedOnServerReason || fr.ExistingNodeUUID != node || fr.NodeUUID != "" {
		t.Errorf("sidecar result = %+v", fr)
	}
}

// A sidecar of a master the server answers as trashed is not uploaded, but
// its only copy off the card is kept beside the master's.
func TestIngestCardKeepsSidecarOfTrashedMaster(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "master bytes", time.Time{})
	mtime := time.Date(2025, 5, 4, 12, 0, 0, 0, time.UTC)
	writeUploadCardFile(t, card, "IMG_0001.xmp", "<xmp/>", mtime)

	up := &recordingUploader{status: "DEDUPLICATED", lifecycle: "TRASHED"}
	files := ingestOne(t, newUploadEngine(up, localRoot), card)
	if len(files) != 2 || len(up.calls) != 1 {
		t.Fatalf("files = %d uploads = %d, want 2 and 1 (the master only)", len(files), len(up.calls))
	}
	sidecar := files[1]
	assertTrashedSidecar(t, sidecar, "node-1")
	want := filepath.Join(localRoot, "2026", "IMG_0001.xmp")
	if sidecar.LocalPath != want {
		t.Errorf("local path = %q, want %q", sidecar.LocalPath, want)
	}
	if b, err := os.ReadFile(want); err != nil || string(b) != "<xmp/>" {
		t.Errorf("local sidecar copy = %q, %v", b, err)
	}
	if info, err := os.Stat(want); err != nil || !info.ModTime().Equal(mtime) {
		t.Errorf("local sidecar mtime not preserved: %v %v", info, err)
	}
	noAgentTemps(t, localRoot)
}

// A sidecar of a trashed master that cannot be staged is reported as failed,
// not as skipped, so the card is not taken for imported.
func TestIngestCardReportsUnstageableSidecarOfTrashedMaster(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "master bytes", time.Time{})
	writeUploadCardFile(t, card, "IMG_0001.xmp", "<xmp/>", time.Time{})
	final := filepath.Join(localRoot, "2026", "IMG_0001.xmp")
	// A non-empty directory at the sidecar's temp name cannot be cleared.
	blocker := agentTempName(final)
	if err := os.MkdirAll(filepath.Join(blocker, "keep"), 0o755); err != nil {
		t.Fatal(err)
	}

	up := &recordingUploader{status: "DEDUPLICATED", lifecycle: "TRASHED"}
	files := ingestOne(t, newUploadEngine(up, localRoot), card)
	if len(files) != 2 || len(up.calls) != 1 {
		t.Fatalf("files = %d uploads = %d, want 2 and 1 (the master only)", len(files), len(up.calls))
	}
	if sidecar := files[1]; sidecar.Err == nil || sidecar.Skipped || sidecar.LocalPath != "" {
		t.Errorf("sidecar result = %+v, want a failure", sidecar)
	}
	if _, err := os.Lstat(final); !os.IsNotExist(err) {
		t.Errorf("sidecar local copy: %v, want none", err)
	}
	if err := os.RemoveAll(blocker); err != nil {
		t.Fatal(err)
	}
	noAgentTemps(t, localRoot)
}

// A sidecar deferred on a metered pass is closed as trashed_on_server with
// its master when a re-insert learns the master is trashed.
func TestIngestCardClosesQueuedSidecarOfTrashedMaster(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "master bytes", time.Time{})
	writeUploadCardFile(t, card, "IMG_0001.xmp", "<xmp/>", time.Time{})
	store, _ := openUploadQueue(t)
	ingestOne(t, meteredQueueEngine(t, localRoot, store), card)

	up := &recordingUploader{status: "DEDUPLICATED", lifecycle: "TRASHED"}
	e := newUploadEngine(up, localRoot)
	e.Queue = store
	files := ingestOne(t, e, card)
	if len(files) != 2 || len(up.calls) != 1 {
		t.Fatalf("files = %d uploads = %d, want 2 and 1", len(files), len(up.calls))
	}
	assertTrashedSidecar(t, files[1], "node-1")
	rows := allRows(t, store)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	for _, r := range rows {
		if r.UploadStatus != queue.StatusTrashedOnServer {
			t.Errorf("row %s = %s, want trashed_on_server", r.LocalPath, r.UploadStatus)
		}
		if _, err := os.Stat(r.LocalPath); err != nil {
			t.Errorf("row's local copy: %v", err)
		}
	}
}

// An in-place import sends nothing for the sidecar of a trashed master and
// makes no copy.
func TestInPlaceSkipsSidecarOfTrashedMaster(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "shoot"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "master bytes", time.Time{})
	writeUploadCardFile(t, card, "IMG_0001.xmp", "<xmp/>", time.Time{})
	before := snapshotTree(t, card)

	up := &recordingUploader{status: "DEDUPLICATED", lifecycle: "TRASHED"}
	res, err := newUploadEngine(up, localRoot).IngestCard(WithInPlace(context.Background()), card)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 2 || len(up.calls) != 1 {
		t.Fatalf("files = %d uploads = %d, want 2 and 1", len(res.Files), len(up.calls))
	}
	assertTrashedSidecar(t, res.Files[1], "node-1")
	if got := entriesUnder(t, localRoot); len(got) != 0 {
		t.Errorf("local edit root = %v, want nothing", got)
	}
	assertTreeUnchanged(t, before, snapshotTree(t, card))
}

// When the drain has uploaded a deferred copy but cannot move it to the
// server's path, the row must still name the copy: a wrong local_path reads
// as "deleted by the user" to the local-copy sweep.
func TestDrainKeepsTrackOfTheCopyWhenTheMoveFails(t *testing.T) {
	// The move fails because a directory of the server's path is a dangling
	// symlink: nothing is at the target, yet it cannot be created.
	const serverRel = "blocked/IMG_0001.JPG"
	cases := []struct {
		name string
		// during runs while the upload is in flight.
		during func(t *testing.T, local string)
		// wantAtTarget: the row must name the server's path.
		wantAtTarget bool
		// wantMoving: the row must stay MOVING, hidden from the sweep.
		wantMoving bool
		unixOnly   bool
	}{
		{name: "copy still at the old path", during: func(*testing.T, string) {}},
		{
			name: "copy already gone from the old path",
			during: func(t *testing.T, local string) {
				if err := os.Remove(local); err != nil {
					t.Fatal(err)
				}
			},
			wantAtTarget: true,
			unixOnly:     true, // Windows cannot remove the file being uploaded
		},
		{
			name: "old path cannot be checked",
			during: func(t *testing.T, local string) {
				parent := filepath.Dir(local)
				if err := os.RemoveAll(parent); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(parent, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantAtTarget: true,
			wantMoving:   true,
			unixOnly:     true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unixOnly && runtime.GOOS == "windows" {
				t.Skip("needs POSIX file semantics")
			}
			dir := t.TempDir()
			card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
			writeUploadCardFile(t, card, "IMG_0001.JPG", "queued bytes", time.Time{})
			store, _ := openUploadQueue(t)
			node := ingestOne(t, meteredQueueEngine(t, localRoot, store), card)[0].UploadQueueID
			local := filepath.Join(localRoot, "2026", "IMG_0001.JPG")
			if err := os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(localRoot, "blocked")); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}

			client := &drainUploadClient{
				relPath:   func(branchdam.UploadOptions) string { return serverRel },
				uploadErr: func(int, branchdam.UploadOptions) error { tc.during(t, local); return nil },
			}
			stats, err := Drain(context.Background(), client, store, "agent-1", fixedNow(time.Now()))
			if err != nil {
				t.Fatal(err)
			}
			r := rowByNode(t, store, node)
			if stats.UploadsDone != 1 || r.UploadStatus != queue.StatusDone {
				t.Fatalf("stats = %+v row = %+v, want one DONE upload", stats, r)
			}
			want := local
			if tc.wantAtTarget {
				want = filepath.Join(localRoot, filepath.FromSlash(serverRel))
			}
			if r.LocalPath != want {
				t.Errorf("row local_path = %q, want %q", r.LocalPath, want)
			}
			moving, err := store.MovingLocalCopies(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case tc.wantMoving && (len(moving) != 1 || moving[0].FromPath != local):
				t.Errorf("moving = %+v, want the row held with its old path %q", moving, local)
			case !tc.wantMoving && len(moving) != 0:
				t.Errorf("moving = %+v, want the row released", moving)
			}
			if !tc.wantAtTarget {
				if b, err := os.ReadFile(local); err != nil || string(b) != "queued bytes" {
					t.Errorf("local copy = %q, %v", b, err)
				}
			}
		})
	}
}
