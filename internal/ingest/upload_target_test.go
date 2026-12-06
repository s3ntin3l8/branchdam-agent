package ingest

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// TestUploadTargetIsSentOnlineOverBothTransports: ingest.uploadTargetLocationId
// reaches the server as X-Storage-Location-Id on the single-request upload
// and as storageLocationId in the tus Upload-Metadata; 0 sends neither.
func TestUploadTargetIsSentOnlineOverBothTransports(t *testing.T) {
	for _, tc := range []struct {
		name     string
		target   int64
		minBytes int64 // 1 = tus for every file, -1 = single request
		want     string
	}{
		{"single, target 7", 7, -1, "7"},
		{"single, default", 0, -1, ""},
		{"tus, target 7", 7, 1, "7"},
		{"tus, default", 0, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTusFake(t)
			e := tusEngine(f, filepath.Join(t.TempDir(), "local"), tc.minBytes)
			e.Ingest.UploadTargetLocationID = tc.target
			for _, fr := range ingestTusCard(t, e, "IMG_0001.JPG") {
				if fr.Err != nil {
					t.Fatalf("%s: %v", fr.SourcePath, fr.Err)
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if tc.minBytes < 0 {
				if len(f.uploadLocs) != 1 || f.uploadLocs[0] != tc.want || len(f.createLocs) != 0 {
					t.Errorf("upload targets = %q, create targets = %q, want one upload with %q", f.uploadLocs, f.createLocs, tc.want)
				}
				return
			}
			if len(f.createLocs) != 1 || f.createLocs[0] != tc.want || len(f.uploadLocs) != 0 {
				t.Errorf("create targets = %q, upload targets = %q, want one create with %q", f.createLocs, f.uploadLocs, tc.want)
			}
		})
	}
}

// TestUploadTargetRefusedFailsTheFileWithoutRetryingTheDefault: a 4xx naming
// the location fails the file with that message; the upload is never
// repeated without the target.
func TestUploadTargetRefusedFailsTheFileWithoutRetryingTheDefault(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "bytes", time.Time{})
	u := &recordingUploader{err: &branchdam.HTTPError{StatusCode: 400, Body: `{"detail":"storage location 7 is read-only"}`}}
	e := newUploadEngine(u, localRoot)
	e.Ingest.UploadTargetLocationID = 7
	files := ingestOne(t, e, card)
	if len(files) != 1 || files[0].Err == nil {
		t.Fatalf("files = %+v, want one failure", files)
	}
	var he *branchdam.HTTPError
	if !errors.As(files[0].Err, &he) || he.StatusCode != 400 {
		t.Errorf("err = %v, want the server's 400", files[0].Err)
	}
	if !strings.Contains(files[0].Err.Error(), "storage location 7 is read-only") {
		t.Errorf("err = %q, want the server's reason naming location 7", files[0].Err)
	}
	if len(u.calls) != 1 || u.calls[0].StorageLocationID != 7 {
		t.Errorf("uploads = %+v, want exactly one, against target 7", u.calls)
	}
}

// TestDeferredUploadKeepsItsTargetWhenTheSettingChanges: a file deferred with
// target 7 drains with target 7 after the setting moved to 9; a row queued
// with no target drains with none.
func TestDeferredUploadKeepsItsTargetWhenTheSettingChanges(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "with target", time.Time{})
	store, _ := openUploadQueue(t)
	e := meteredQueueEngine(t, localRoot, store)
	e.Ingest.UploadTargetLocationID = 7
	node := ingestOne(t, e, card)[0].UploadQueueID
	if got := rowByNode(t, store, node).StorageLocationID; got != 7 {
		t.Fatalf("queued target = %d, want 7", got)
	}

	card2 := filepath.Join(dir, "card2")
	writeUploadCardFile(t, card2, "IMG_0002.JPG", "no target", time.Time{})
	e.Ingest.UploadTargetLocationID = 0
	node2 := ingestOne(t, e, card2)[0].UploadQueueID

	e.Ingest.UploadTargetLocationID = 9 // changed before the drain
	client := &drainUploadClient{}
	if _, err := Drain(context.Background(), client, store, "agent-1", nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	got := map[string]int64{}
	for _, o := range client.uploads {
		got[o.Filename] = o.StorageLocationID
	}
	if len(got) != 2 || got["IMG_0001.JPG"] != 7 || got["IMG_0002.JPG"] != 0 {
		t.Errorf("drained targets = %v (rows %s, %s), want IMG_0001=7 and IMG_0002=0", got, node, node2)
	}
}

// TestDrainTusSendsTheQueuedTarget: a queued tus upload creates with the
// row's target, not the current setting.
func TestDrainTusSendsTheQueuedTarget(t *testing.T) {
	dir := t.TempDir()
	f := newTusFake(t)
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", tusPayload, time.Time{})
	store, _ := openUploadQueue(t)
	e := tusEngine(f, localRoot, 1)
	e.IsMetered = func() (bool, error) { return true, nil }
	e.Ingest.PauseUploadOnMetered = true
	e.Ingest.UploadTargetLocationID = 7
	e.Queue = store
	node := ingestOne(t, e, card)[0].UploadQueueID
	if rowByNode(t, store, node).StorageLocationID != 7 {
		t.Fatalf("row = %+v", rowByNode(t, store, node))
	}
	if _, err := Drain(context.Background(), f.client(), store, "agent-1", nil, WithResumableUploadMinBytes(1)); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.createLocs) != 1 || f.createLocs[0] != "7" {
		t.Errorf("create targets = %q, want [7]", f.createLocs)
	}
}

// TestDrainTusRefusedTargetNamesTheLocation: a queued tus upload whose create
// the server refuses fails the row with the server's reason (naming the
// location), once, with no retry against the default.
func TestDrainTusRefusedTargetNamesTheLocation(t *testing.T) {
	dir := t.TempDir()
	f := newTusFake(t)
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", tusPayload, time.Time{})
	store, _ := openUploadQueue(t)
	e := tusEngine(f, localRoot, 1)
	e.IsMetered = func() (bool, error) { return true, nil }
	e.Ingest.PauseUploadOnMetered = true
	e.Ingest.UploadTargetLocationID = 7
	e.Queue = store
	node := ingestOne(t, e, card)[0].UploadQueueID
	f.set(func(f *tusFake) { f.createRefuse = "storage location 7 is read-only" })
	if _, err := Drain(context.Background(), f.client(), store, "agent-1", nil, WithResumableUploadMinBytes(1)); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	row := rowByNode(t, store, node)
	if !row.Failed() || !strings.Contains(row.UploadLastError, "storage location 7 is read-only") {
		t.Errorf("row failed=%v upload_last_error = %q, want the server's reason naming location 7", row.Failed(), row.UploadLastError)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.createLocs) != 1 || len(f.uploadLocs) != 0 {
		t.Errorf("creates = %q, single uploads = %q, want one create and no fallback", f.createLocs, f.uploadLocs)
	}
}
