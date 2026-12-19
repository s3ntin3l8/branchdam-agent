package queue

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

const testResumeURL = "https://dam.example/api/v1/agent/uploads/tus/abc123"

// TestMigrateV4ToV5AddsUploadResumeURL: a v4 database holding an UPLOAD row
// migrates to v5, and the row reads back with no resume URL and every other
// column as it was.
func TestMigrateV4ToV5AddsUploadResumeURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v4_queue.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:4] {
		if _, err := db.Exec(m.sql); err != nil {
			t.Fatalf("apply v%d migration: %v", m.fromVersion, err)
		}
	}
	if _, err := db.Exec(`PRAGMA user_version = 4`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO queue_nodes (
		node_uuid, kind, source_path, local_path, archive_path, archive_container_path,
		file_name, file_ext, size_bytes, mtime_unix, full_hash, fast_hash, created_at_unix, origin,
		node_created_status, archive_copy_status, rebase_status,
		upload_status, upload_attempts, upload_last_error, upload_name, camera_model, capture_timestamp,
		source_path_hash, local_edit_root
	) VALUES ('v4-up', 'MEDIA', 'card/a.jpg', '/tmp/a.jpg', '', '', 'a.jpg', 'jpg', 42, 100, 'fh', 'fast', 100, 'UPLOAD',
		'SKIPPED', 'SKIPPED', 'SKIPPED',
		'PENDING', 2, 'reset', 'a.jpg', 'Canon', 1700000000, 'sph', '/local')`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != currentSchemaVersion {
		t.Fatalf("user_version = %d, err = %v, want %d", version, err, currentSchemaVersion)
	}
	r, ok, err := s.ByNodeUUID(context.Background(), "v4-up")
	if err != nil || !ok {
		t.Fatalf("ByNodeUUID: ok=%v err=%v", ok, err)
	}
	want := Record{
		ID: r.ID, NodeUUID: "v4-up", Kind: "MEDIA", SourcePath: "card/a.jpg", LocalPath: "/tmp/a.jpg",
		FileName: "a.jpg", FileExt: "jpg", SizeBytes: 42, MtimeUnix: 100, FullHash: "fh", FastHash: "fast",
		NodeCreatedStatus: StatusSkipped, ArchiveCopyStatus: StatusSkipped, RebaseStatus: StatusSkipped,
		CreatedAtUnix: 100, Origin: OriginUpload,
		UploadStatus: StatusPending, UploadAttempts: 2, UploadLastError: "reset", UploadName: "a.jpg",
		CameraModel: "Canon", CaptureTimestamp: 1700000000, SourcePathHash: "sph", LocalEditRoot: "/local",
		UploadResumeURL: "",
	}
	if r != want {
		t.Errorf("migrated row =\n%+v\nwant\n%+v", r, want)
	}
}

// TestOlderBinaryOpensNewerDatabase simulates a self-update rollback: the
// migrate logic of a v4 binary (migrations up to v4, currentSchemaVersion 4)
// opens a newer queue.db without error, leaves it at currentSchemaVersion, and its
// MarkUploadDone (which does not know the new column) still applies.
func TestOlderBinaryOpensNewerDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.InsertPending(ctx, uploadRecord("up-1", "a.jpg")); err != nil {
		t.Fatal(err)
	}
	if err := s.SetUploadResumeURL(ctx, "up-1", testResumeURL); err != nil {
		t.Fatal(err)
	}
	if err := s.migrateTo(migrations[:4], 4); err != nil {
		t.Fatalf("v4 migrate logic on a newer database: %v", err)
	}
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != currentSchemaVersion {
		t.Fatalf("user_version = %d, err = %v, want it left at %d", version, err, currentSchemaVersion)
	}
	// The older binary's MarkUploadDone (no upload_resume_url in its SET)
	// still applies; the URL stays on the DONE row, which nothing reads.
	if _, err := s.db.ExecContext(ctx,
		`UPDATE queue_nodes SET upload_status = ?, server_node_uuid = ?, server_relative_path = ?, local_path = ?, upload_last_error = ''
WHERE node_uuid = ? AND upload_status IN (?, ?)`,
		StatusDone, "srv", "2026/a.jpg", "/local/2026/a.jpg", "up-1", StatusPending, StatusFailed); err != nil {
		t.Fatalf("v4 MarkUploadDone on a newer database: %v", err)
	}
	var status string
	if err := s.db.QueryRow(`SELECT upload_status FROM queue_nodes WHERE node_uuid = 'up-1'`).Scan(&status); err != nil || status != StatusDone {
		t.Fatalf("upload_status = %q, err = %v, want DONE", status, err)
	}
	_ = s.Close()
}

func uploadResumeURLOf(t *testing.T, s *Store, nodeUUID string) string {
	t.Helper()
	r, ok, err := s.ByNodeUUID(context.Background(), nodeUUID)
	if err != nil || !ok {
		t.Fatalf("ByNodeUUID(%s): ok=%v err=%v", nodeUUID, ok, err)
	}
	return r.UploadResumeURL
}

func TestSetUploadResumeURLPersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.InsertPending(ctx, uploadRecord("up-1", "a.jpg")); err != nil {
		t.Fatal(err)
	}
	if got := uploadResumeURLOf(t, s, "up-1"); got != "" {
		t.Fatalf("new row UploadResumeURL = %q, want empty", got)
	}
	if err := s.SetUploadResumeURL(ctx, "up-1", testResumeURL); err != nil {
		t.Fatalf("SetUploadResumeURL: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if got := uploadResumeURLOf(t, s, "up-1"); got != testResumeURL {
		t.Errorf("after reopen UploadResumeURL = %q, want %q", got, testResumeURL)
	}
	// It also comes back through the multi-row path Drain reads.
	pending, err := s.Pending(ctx)
	if err != nil || len(pending) != 1 || pending[0].UploadResumeURL != testResumeURL {
		t.Errorf("Pending = %+v, err = %v, want the row with its URL", pending, err)
	}
}

func TestSetUploadResumeURLRefusesNonPendingAndUnknownRows(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	for _, id := range []string{"done", "failed"} {
		if err := s.InsertPending(ctx, uploadRecord(id, id+".jpg")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.MarkUploadDone(ctx, "done", "srv", "2026/done.jpg", "/local/done.jpg"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUploadFailed(ctx, "failed", "boom"); err != nil {
		t.Fatal(err)
	}
	before := map[string]Record{}
	for _, id := range []string{"done", "failed"} {
		r, _, _ := s.ByNodeUUID(ctx, id)
		before[id] = r
	}

	for _, id := range []string{"done", "failed", "unknown"} {
		if err := s.SetUploadResumeURL(ctx, id, testResumeURL); err == nil {
			t.Errorf("SetUploadResumeURL(%s) succeeded, want an error", id)
		}
	}
	for _, id := range []string{"done", "failed"} {
		r, _, _ := s.ByNodeUUID(ctx, id)
		if r != before[id] {
			t.Errorf("%s row changed:\n%+v\nwas\n%+v", id, r, before[id])
		}
	}
	if _, ok, _ := s.ByNodeUUID(ctx, "unknown"); ok {
		t.Error("SetUploadResumeURL created a row")
	}
}

func TestMarkUploadDoneAndFailedClearUploadResumeURL(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	for _, id := range []string{"done", "failed"} {
		if err := s.InsertPending(ctx, uploadRecord(id, id+".jpg")); err != nil {
			t.Fatal(err)
		}
		if err := s.SetUploadResumeURL(ctx, id, testResumeURL); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := s.MarkUploadDone(ctx, "done", "srv", "2026/done.jpg", "/local/done.jpg"); err != nil || !ok {
		t.Fatalf("MarkUploadDone: ok=%v err=%v", ok, err)
	}
	if err := s.MarkUploadFailed(ctx, "failed", "boom"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"done", "failed"} {
		if got := uploadResumeURLOf(t, s, id); got != "" {
			t.Errorf("%s: UploadResumeURL = %q, want empty", id, got)
		}
	}
}

func TestClearUploadResumeURLIsIdempotent(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.InsertPending(ctx, uploadRecord("up-1", "a.jpg")); err != nil {
		t.Fatal(err)
	}
	if err := s.SetUploadResumeURL(ctx, "up-1", testResumeURL); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := s.ClearUploadResumeURL(ctx, "up-1"); err != nil {
			t.Fatalf("ClearUploadResumeURL #%d: %v", i+1, err)
		}
		if got := uploadResumeURLOf(t, s, "up-1"); got != "" {
			t.Errorf("after clear #%d UploadResumeURL = %q, want empty", i+1, got)
		}
	}
	if err := s.ClearUploadResumeURL(ctx, "unknown"); err != nil {
		t.Errorf("ClearUploadResumeURL on an unknown row: %v", err)
	}
	r, _, _ := s.ByNodeUUID(ctx, "up-1")
	if r.UploadStatus != StatusPending {
		t.Errorf("ClearUploadResumeURL changed upload_status to %s", r.UploadStatus)
	}
}

// TestResetFailedClearsUploadResumeURL: a FAILED row can still carry a URL
// when an older binary (a self-update rollback) failed it with its own
// MarkUploadFailed, which has no such SET. ResetFailed must not re-queue
// that row to PENDING -- the one state Drain reads the URL in -- with a
// URL whose partial the server may already have reclaimed.
func TestResetFailedClearsUploadResumeURL(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	for _, id := range []string{"all", "node"} {
		if err := s.InsertPending(ctx, uploadRecord(id, id+".jpg")); err != nil {
			t.Fatal(err)
		}
		// What an older binary leaves behind: FAILED, URL still set.
		if _, err := s.db.ExecContext(ctx,
			`UPDATE queue_nodes SET upload_status = ?, upload_resume_url = ? WHERE node_uuid = ?`,
			StatusFailed, testResumeURL, id); err != nil {
			t.Fatal(err)
		}
	}
	if c, err := s.ResetFailedNode(ctx, "node"); err != nil || c.Uploads != 1 {
		t.Fatalf("ResetFailedNode: counts=%+v err=%v", c, err)
	}
	if c, err := s.ResetFailed(ctx); err != nil || c.Uploads != 1 {
		t.Fatalf("ResetFailed: counts=%+v err=%v", c, err)
	}
	for _, id := range []string{"all", "node"} {
		r, _, _ := s.ByNodeUUID(ctx, id)
		if r.UploadStatus != StatusPending {
			t.Errorf("%s: upload_status = %s, want PENDING", id, r.UploadStatus)
		}
		if r.UploadResumeURL != "" {
			t.Errorf("%s: UploadResumeURL = %q, want empty", id, r.UploadResumeURL)
		}
	}
}

// TestMigrateV5ToV6AddsStorageLocationID: a v5 queue.db gains
// storage_location_id; its existing UPLOAD rows read 0 (server default),
// and a new row stores and returns its target.
func TestMigrateV5ToV6AddsStorageLocationID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v5_queue.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:5] {
		if _, err := db.Exec(m.sql); err != nil {
			t.Fatalf("apply v%d migration: %v", m.fromVersion, err)
		}
	}
	if _, err := db.Exec(`PRAGMA user_version = 5`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO queue_nodes (
		node_uuid, kind, source_path, local_path, archive_path, archive_container_path,
		file_name, file_ext, size_bytes, mtime_unix, full_hash, fast_hash, created_at_unix, origin,
		node_created_status, archive_copy_status, rebase_status, upload_status, upload_name
	) VALUES ('v5-up', 'MEDIA', 'card/a.jpg', '/tmp/a.jpg', '', '', 'a.jpg', 'jpg', 42, 100, 'fh', 'fast', 100, 'UPLOAD',
		'SKIPPED', 'SKIPPED', 'SKIPPED', 'PENDING', 'a.jpg')`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != currentSchemaVersion {
		t.Fatalf("user_version = %d, err = %v, want %d", version, err, currentSchemaVersion)
	}
	ctx := context.Background()
	r, ok, err := s.ByNodeUUID(ctx, "v5-up")
	if err != nil || !ok || r.StorageLocationID != 0 || r.UploadStatus != StatusPending {
		t.Fatalf("migrated row: ok=%v err=%v %+v", ok, err, r)
	}
	rec := uploadRecord("up-7", "b.jpg")
	rec.StorageLocationID = 7
	if err := s.InsertPending(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := s.ByNodeUUID(ctx, "up-7"); err != nil || !ok || got.StorageLocationID != 7 {
		t.Fatalf("stored target: ok=%v err=%v %+v", ok, err, got)
	}
}

func TestMigrateV6ToV7BackfillsLocalCopyStateAgentRemoved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v6_queue.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:6] {
		if _, err := db.Exec(m.sql); err != nil {
			t.Fatalf("apply v%d migration: %v", m.fromVersion, err)
		}
	}
	if _, err := db.Exec(`PRAGMA user_version = 6`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO queue_nodes (
		node_uuid, kind, source_path, local_path, archive_path, archive_container_path,
		file_name, file_ext, size_bytes, mtime_unix, full_hash, fast_hash, created_at_unix, origin,
		node_created_status, archive_copy_status, rebase_status, upload_status, upload_name
	) VALUES ('v6-old', 'MEDIA', 'card/a.jpg', '/tmp/a.jpg', '', '', 'a.jpg', 'jpg', 42, 100, 'fh', 'fast', 100, 'OFFLINE',
		'SUBMITTED', 'DONE', 'SKIPPED', 'SKIPPED', '')`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	cands, err := s.LocalCopyCandidates(context.Background())
	if err != nil || len(cands) != 0 {
		t.Fatalf("candidates = %v, %v; a pre-upgrade row must never be reportable", cands, err)
	}
	var state string
	if err := s.db.QueryRow(`SELECT local_copy_state FROM queue_nodes WHERE node_uuid = 'v6-old'`).Scan(&state); err != nil || state != LocalCopyAgentRemoved {
		t.Fatalf("state = %q, err %v; want AGENT_REMOVED", state, err)
	}
}
