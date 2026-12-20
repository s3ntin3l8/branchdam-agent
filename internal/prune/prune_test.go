package prune

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

func openTestStore(t *testing.T) *queue.Store {
	t.Helper()
	dir := t.TempDir()
	store, err := queue.Open(filepath.Join(dir, "queue.db"))
	if err != nil {
		t.Fatalf("queue.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// nodeStatusServer answers POST /api/v1/agent/node-status from a fixed
// map of NodeUUID -> entry, and records every UUID it was ever asked about
// (so a test can assert a UUID was -- or, for the sidecar-skip case, was
// not -- looked up at all).
func nodeStatusServer(t *testing.T, byUUID map[string]branchdam.NodeStatusEntry) (*httptest.Server, *[]string) {
	t.Helper()
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req branchdam.NodeStatusRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		asked = append(asked, req.NodeUUIDs...)
		resp := branchdam.NodeStatusResponse{}
		for _, u := range req.NodeUUIDs {
			if e, ok := byUUID[u]; ok {
				resp.Statuses = append(resp.Statuses, e)
			} else {
				resp.Statuses = append(resp.Statuses, branchdam.NodeStatusEntry{NodeUUID: u, Found: false})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv, &asked
}

// pruneTestFixture bundles the config, store, and LocalEditRoot a prune test
// needs, following openTestStore's t.TempDir()-per-test convention.
func pruneTestFixture(t *testing.T) (config.Config, *queue.Store, string) {
	t.Helper()
	dir := t.TempDir()
	localRoot := filepath.Join(dir, "local")
	if err := os.MkdirAll(localRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	store := openTestStore(t)
	cfg := config.Config{
		Ingest: config.IngestConfig{LocalEditRoot: localRoot},
	}
	return cfg, store, localRoot
}

// insertDoneRow writes a queue.db row and immediately marks its
// archive_copy and rebase steps DONE (i.e. Record.Done() == true), the
// precondition every prune candidate must satisfy before it's even looked
// at. Also writes a real file at localPath with the given content, and sets
// the row's SizeBytes/MtimeUnix to match that file's actual on-disk stat
// (mirroring ingestFileOffline's own os.Chtimes-then-record-mtime
// contract) unless overridden by ageHours.
func insertDoneRow(t *testing.T, store *queue.Store, nodeUUID, localPath, content string, ageHours int, kind string) {
	t.Helper()
	insertDoneRowWithHash(t, store, nodeUUID, localPath, content, ageHours, kind, testFullHash)
}

// insertDoneRowWithHash is insertDoneRow with the full hash recorded at
// ingest given explicitly ("" for a row that recorded none).
func insertDoneRowWithHash(t *testing.T, store *queue.Store, nodeUUID, localPath, content string, ageHours int, kind, fullHash string) {
	t.Helper()
	if err := os.WriteFile(localPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	mtime := time.Now().Add(-time.Duration(ageHours) * time.Hour)
	if err := os.Chtimes(localPath, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(localPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.InsertPending(context.Background(), queue.NewRecord{
		NodeUUID:             nodeUUID,
		Kind:                 kind,
		SourcePath:           "/Volumes/CARD/" + filepath.Base(localPath),
		LocalPath:            localPath,
		ArchivePath:          "/tmp/archive/" + filepath.Base(localPath),
		ArchiveContainerPath: "/storage/archive/" + filepath.Base(localPath),
		Tier0ContainerPath:   "/storage/staging/agent-01/" + filepath.Base(localPath),
		FileName:             filepath.Base(localPath),
		FileExt:              filepath.Ext(localPath),
		SizeBytes:            info.Size(),
		MtimeUnix:            info.ModTime().Unix(),
		FullHash:             fullHash,
		FastHash:             "abc",
	}); err != nil {
		t.Fatalf("InsertPending: %v", err)
	}
	if kind == queue.KindMedia {
		if err := store.MarkNodeCreatedSubmitted(context.Background(), nodeUUID, "evt-1", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.MarkArchiveCopyDone(context.Background(), nodeUUID); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkRebaseDone(context.Background(), nodeUUID); err != nil {
		t.Fatal(err)
	}
}

// testFullHash is the BLAKE3 hash insertDoneRow records for every row.
var testFullHash = strings.Repeat("ab", 32)

// verifiedEntry is a node-status answer that authorises a prune: a live,
// verified Tier-3 master whose fullHash equals the hash queue.db recorded.
func verifiedEntry(uuid string) branchdam.NodeStatusEntry {
	return branchdam.NodeStatusEntry{
		NodeUUID: uuid, Found: true, LifecycleState: "ACTIVE", Tier: "TIER3_MASTER_ARCHIVE", Verified: true,
		FullHash: testFullHash,
	}
}

// runPass runs one non-dry-run Pass against a node-status server answering
// from byUUID and returns its stats and the per-file output.
func runPass(t *testing.T, cfg config.Config, store *queue.Store, byUUID map[string]branchdam.NodeStatusEntry) (Stats, string) {
	t.Helper()
	srv, _ := nodeStatusServer(t, byUUID)
	client := branchdam.New(srv.URL, "test-key")
	var buf bytes.Buffer
	stats, err := Pass(context.Background(), &buf, client, store, cfg, time.Now(), false)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	return stats, buf.String()
}

// TestPassKeepsFileWhenServerOmitsFullHash: a server older than branchDAM
// #538 reports verified=true but no fullHash. The agent can't tell whether
// the archived master is this file, so it keeps the local copy and reports
// why, in the per-file output and the summary.
func TestPassKeepsFileWhenServerOmitsFullHash(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
	uuid := "0190f1a2-0000-7000-8000-0000000000b1"
	path := filepath.Join(root, "old-server.mov")
	insertDoneRow(t, store, uuid, path, "old-server-content", 48, queue.KindMedia)

	entry := verifiedEntry(uuid)
	entry.FullHash = ""
	stats, out := runPass(t, cfg, store, map[string]branchdam.NodeStatusEntry{uuid: entry})

	if stats.Pruned != 0 || stats.SkippedNoServerHash != 1 {
		t.Errorf("stats = %+v, want Pruned=0 SkippedNoServerHash=1", stats)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("local copy must be kept when the server sends no fullHash: %v", err)
	}
	if !strings.Contains(out, "[SKIP] "+path) || !strings.Contains(out, "fullHash") {
		t.Errorf("output = %q, want a [SKIP] line naming the file and the missing fullHash", out)
	}
	var report bytes.Buffer
	PrintReport(&report, stats, false)
	if !strings.Contains(report.String(), "no-server-hash=1") || !strings.Contains(report.String(), "upgrade branchDAM") {
		t.Errorf("report = %q, want the no-server-hash count and the upgrade note", report.String())
	}
}

// TestPassKeepsFileOnHashMismatch: verified=true says the server holds some
// 64-hex hash for the node, not that it is this file's. A fullHash that
// differs from the one recorded at ingest keeps the local copy.
func TestPassKeepsFileOnHashMismatch(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
	uuid := "0190f1a2-0000-7000-8000-0000000000b2"
	path := filepath.Join(root, "mismatch.mov")
	insertDoneRow(t, store, uuid, path, "mismatch-content", 48, queue.KindMedia)

	entry := verifiedEntry(uuid)
	entry.FullHash = strings.Repeat("cd", 32)
	stats, out := runPass(t, cfg, store, map[string]branchdam.NodeStatusEntry{uuid: entry})

	if stats.Pruned != 0 || stats.SkippedHashMismatch != 1 {
		t.Errorf("stats = %+v, want Pruned=0 SkippedHashMismatch=1", stats)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("local copy must be kept on a hash mismatch: %v", err)
	}
	if !strings.Contains(out, "[SKIP] "+path) || !strings.Contains(out, "does not match") {
		t.Errorf("output = %q, want a [SKIP] line for the mismatch", out)
	}
}

// TestPassKeepsFileWithNoRecordedHash: a row that recorded no hash at
// ingest has nothing to compare the server's hash with, so it is kept.
func TestPassKeepsFileWithNoRecordedHash(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
	uuid := "0190f1a2-0000-7000-8000-0000000000b4"
	path := filepath.Join(root, "nohash.mov")
	insertDoneRowWithHash(t, store, uuid, path, "nohash-content", 48, queue.KindMedia, "")

	stats, out := runPass(t, cfg, store, map[string]branchdam.NodeStatusEntry{uuid: verifiedEntry(uuid)})

	if stats.Pruned != 0 || stats.SkippedNoLocalHash != 1 || stats.SkippedHashMismatch != 0 {
		t.Errorf("stats = %+v, want Pruned=0 SkippedNoLocalHash=1 SkippedHashMismatch=0", stats)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("local copy must be kept when no hash was recorded: %v", err)
	}
	if !strings.Contains(out, "[SKIP] "+path) {
		t.Errorf("output = %q, want a [SKIP] line", out)
	}
}

// TestPassHashCompareIgnoresHexCase: hex case is not content; an
// upper-case server hash equal to the recorded one still prunes.
func TestPassHashCompareIgnoresHexCase(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
	uuid := "0190f1a2-0000-7000-8000-0000000000b3"
	path := filepath.Join(root, "upper.mov")
	insertDoneRow(t, store, uuid, path, "upper-content", 48, queue.KindMedia)

	entry := verifiedEntry(uuid)
	entry.FullHash = strings.ToUpper(testFullHash)
	stats, _ := runPass(t, cfg, store, map[string]branchdam.NodeStatusEntry{uuid: entry})

	if stats.Pruned != 1 {
		t.Errorf("stats = %+v, want Pruned=1", stats)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("expected %s to be deleted, stat err = %v", path, err)
	}
}

func TestPassDeletesVerifiedAgedFile(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
	uuid := "0190f1a2-0000-7000-8000-000000000001"
	path := filepath.Join(root, "clip.mov")
	insertDoneRow(t, store, uuid, path, "verified-content", 48, queue.KindMedia)

	srv, asked := nodeStatusServer(t, map[string]branchdam.NodeStatusEntry{uuid: verifiedEntry(uuid)})
	_ = srv
	client := branchdam.New(srv.URL, "test-key")

	var buf bytes.Buffer
	stats, err := Pass(context.Background(), &buf, client, store, cfg, time.Now(), false)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if stats.Pruned != 1 {
		t.Errorf("Pruned = %d, want 1 (%+v)", stats.Pruned, stats)
	}
	if len(*asked) != 1 || (*asked)[0] != uuid {
		t.Errorf("asked = %v, want exactly [%s]", *asked, uuid)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("expected %s to be deleted, stat err = %v", path, err)
	}
}

func TestPassSkipsNotYetDone(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
	uuid := "0190f1a2-0000-7000-8000-000000000002"
	path := filepath.Join(root, "pending.mov")
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	mtime := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(path, mtime, mtime)
	if err := store.InsertPending(context.Background(), queue.NewRecord{
		NodeUUID: uuid, Kind: queue.KindMedia, SourcePath: "/c/pending.mov", LocalPath: path,
		ArchivePath: "/tmp/a/pending.mov", ArchiveContainerPath: "/storage/archive/pending.mov",
		FileName: "pending.mov", FileExt: ".mov", SizeBytes: 1, MtimeUnix: mtime.Unix(),
		FullHash: strings.Repeat("cd", 32), FastHash: "abc",
	}); err != nil {
		t.Fatal(err)
	}
	// Deliberately NOT marking archive_copy/rebase done -- Record.Done() is false.

	srv, asked := nodeStatusServer(t, map[string]branchdam.NodeStatusEntry{uuid: verifiedEntry(uuid)})
	_ = srv
	client := branchdam.New(srv.URL, "test-key")

	var buf bytes.Buffer
	stats, err := Pass(context.Background(), &buf, client, store, cfg, time.Now(), false)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if stats.Evaluated != 0 || stats.Pruned != 0 {
		t.Errorf("stats = %+v, want a not-Done() row never evaluated", stats)
	}
	if len(*asked) != 0 {
		t.Errorf("asked = %v, want no node-status call for a not-Done() row", *asked)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("expected %s untouched: %v", path, err)
	}
}

func TestPassSkipsTooYoung(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
	uuid := "0190f1a2-0000-7000-8000-000000000003"
	path := filepath.Join(root, "fresh.mov")
	insertDoneRow(t, store, uuid, path, "fresh-content", 1, queue.KindMedia) // only 1h old, under the 24h floor

	srv, asked := nodeStatusServer(t, map[string]branchdam.NodeStatusEntry{uuid: verifiedEntry(uuid)})
	_ = srv
	client := branchdam.New(srv.URL, "test-key")

	var buf bytes.Buffer
	stats, err := Pass(context.Background(), &buf, client, store, cfg, time.Now(), false)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if stats.SkippedTooYoung != 1 || stats.Pruned != 0 {
		t.Errorf("stats = %+v, want SkippedTooYoung=1 Pruned=0", stats)
	}
	if len(*asked) != 0 {
		t.Errorf("asked = %v, want no node-status call for a too-young row", *asked)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("expected %s untouched: %v", path, err)
	}
}

func TestPassSkipsAlreadyGone(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
	uuid := "0190f1a2-0000-7000-8000-000000000004"
	path := filepath.Join(root, "gone.mov")
	insertDoneRow(t, store, uuid, path, "will-be-removed", 48, queue.KindMedia)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	srv, asked := nodeStatusServer(t, map[string]branchdam.NodeStatusEntry{uuid: verifiedEntry(uuid)})
	_ = srv
	client := branchdam.New(srv.URL, "test-key")

	var buf bytes.Buffer
	stats, err := Pass(context.Background(), &buf, client, store, cfg, time.Now(), false)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if stats.SkippedAlreadyGone != 1 || stats.Errors != 0 {
		t.Errorf("stats = %+v, want SkippedAlreadyGone=1 Errors=0 (a vanished file is not an error)", stats)
	}
	if len(*asked) != 0 {
		t.Errorf("asked = %v, want no node-status call once the file's already gone", *asked)
	}
}

func TestPassSkipsFileChangedSinceQueued(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
	uuid := "0190f1a2-0000-7000-8000-000000000005"
	path := filepath.Join(root, "changed.mov")
	insertDoneRow(t, store, uuid, path, "original-content", 48, queue.KindMedia)

	// Mutate the file after it was queued -- size and mtime both drift from
	// what the row recorded.
	mtime := time.Now().Add(-48 * time.Hour)
	if err := os.WriteFile(path, []byte("this-content-is-longer-than-the-original"), 0o644); err != nil {
		t.Fatal(err)
	}
	newMtime := mtime.Add(time.Hour)
	if err := os.Chtimes(path, newMtime, newMtime); err != nil {
		t.Fatal(err)
	}

	srv, _ := nodeStatusServer(t, map[string]branchdam.NodeStatusEntry{uuid: verifiedEntry(uuid)})
	_ = srv
	client := branchdam.New(srv.URL, "test-key")

	var buf bytes.Buffer
	stats, err := Pass(context.Background(), &buf, client, store, cfg, time.Now(), false)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if stats.SkippedFileChanged != 1 || stats.Pruned != 0 {
		t.Errorf("stats = %+v, want SkippedFileChanged=1 Pruned=0", stats)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("expected the changed file untouched: %v", err)
	}
}

func TestPassRefusesFileOutsideLocalEditRoot(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}

	// A fabricated row whose LocalPath escapes LocalEditRoot entirely --
	// normal ingest never produces this, but the containment check must
	// refuse it regardless of what the server says.
	outsideDir := filepath.Join(filepath.Dir(root), "outside")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	uuid := "0190f1a2-0000-7000-8000-000000000006"
	path := filepath.Join(outsideDir, "escaped.mov")
	insertDoneRow(t, store, uuid, path, "should-never-be-touched", 48, queue.KindMedia)

	srv, _ := nodeStatusServer(t, map[string]branchdam.NodeStatusEntry{uuid: verifiedEntry(uuid)})
	_ = srv
	client := branchdam.New(srv.URL, "test-key")

	var buf bytes.Buffer
	stats, err := Pass(context.Background(), &buf, client, store, cfg, time.Now(), false)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if stats.SkippedOutsideRoot != 1 || stats.Pruned != 0 {
		t.Errorf("stats = %+v, want SkippedOutsideRoot=1 Pruned=0", stats)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("expected the outside-root file untouched: %v", err)
	}
}

func TestPassDryRunDoesNotDelete(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
	uuid := "0190f1a2-0000-7000-8000-000000000007"
	path := filepath.Join(root, "dryrun.mov")
	insertDoneRow(t, store, uuid, path, "would-be-pruned", 48, queue.KindMedia)

	srv, _ := nodeStatusServer(t, map[string]branchdam.NodeStatusEntry{uuid: verifiedEntry(uuid)})
	_ = srv
	client := branchdam.New(srv.URL, "test-key")

	var buf bytes.Buffer
	stats, err := Pass(context.Background(), &buf, client, store, cfg, time.Now(), true /* dryRun */)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if stats.Pruned != 1 {
		t.Errorf("Pruned = %d, want 1 (dry-run still counts what it WOULD prune)", stats.Pruned)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("dry-run must never delete: %v", err)
	}
	if !strings.Contains(buf.String(), "DRY-RUN") {
		t.Errorf("expected a DRY-RUN marker in output: %q", buf.String())
	}
}

func TestPassSkipsSidecarNeverAskedServer(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
	uuid := "0190f1a2-0000-7000-8000-000000000008"
	path := filepath.Join(root, "sidecar.xmp")
	insertDoneRow(t, store, uuid, path, "<xmp/>", 48, queue.KindSidecar)

	srv, asked := nodeStatusServer(t, map[string]branchdam.NodeStatusEntry{uuid: verifiedEntry(uuid)})
	_ = srv
	client := branchdam.New(srv.URL, "test-key")

	var buf bytes.Buffer
	stats, err := Pass(context.Background(), &buf, client, store, cfg, time.Now(), false)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if stats.SkippedSidecar != 1 || stats.Pruned != 0 {
		t.Errorf("stats = %+v, want SkippedSidecar=1 Pruned=0", stats)
	}
	if len(*asked) != 0 {
		t.Errorf("asked = %v, want a sidecar's NodeUUID never looked up (it never has a media_nodes row)", *asked)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("expected the sidecar file untouched: %v", err)
	}
}

func TestPassNotFoundOrUnverifiedNeverPruned(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}

	notFoundUUID := "0190f1a2-0000-7000-8000-000000000009"
	notFoundPath := filepath.Join(root, "not-found.mov")
	insertDoneRow(t, store, notFoundUUID, notFoundPath, "x", 48, queue.KindMedia)

	unverifiedUUID := "0190f1a2-0000-7000-8000-00000000000a"
	unverifiedPath := filepath.Join(root, "unverified.mov")
	insertDoneRow(t, store, unverifiedUUID, unverifiedPath, "y", 48, queue.KindMedia)

	srv, _ := nodeStatusServer(t, map[string]branchdam.NodeStatusEntry{
		// notFoundUUID deliberately absent from the map -> server reports Found=false.
		unverifiedUUID: {NodeUUID: unverifiedUUID, Found: true, LifecycleState: "ACTIVE", Tier: "TIER0_LOCAL_STAGING", Verified: false},
	})
	_ = srv
	client := branchdam.New(srv.URL, "test-key")

	var buf bytes.Buffer
	stats, err := Pass(context.Background(), &buf, client, store, cfg, time.Now(), false)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if stats.SkippedNotVerified != 2 || stats.Pruned != 0 {
		t.Errorf("stats = %+v, want SkippedNotVerified=2 Pruned=0", stats)
	}
	if _, err := os.Stat(notFoundPath); err != nil {
		t.Errorf("expected not-found file untouched: %v", err)
	}
	if _, err := os.Stat(unverifiedPath); err != nil {
		t.Errorf("expected unverified/wrong-tier file untouched: %v", err)
	}
}

// TestPassNeverPrunesAfterArchiveCopyFailed: a row whose archive copy
// FAILED terminally is Done() (Pending() stops returning it) but its local
// copy may be the only one outside the card -- even a node-status answer
// claiming a verified Tier-3 master must not get it deleted.
func TestPassNeverPrunesAfterArchiveCopyFailed(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
	uuid := "0190f1a2-0000-7000-8000-0000000000af"
	path := filepath.Join(root, "conflict.mov")
	if err := os.WriteFile(path, []byte("only-copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	mtime := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(path, mtime, mtime)
	if err := store.InsertPending(context.Background(), queue.NewRecord{
		NodeUUID: uuid, Kind: queue.KindMedia, SourcePath: "/c/conflict.mov", LocalPath: path,
		ArchivePath: "/tmp/a/conflict.mov", ArchiveContainerPath: "/storage/archive/conflict.mov",
		FileName: "conflict.mov", FileExt: ".mov", SizeBytes: int64(len("only-copy")), MtimeUnix: mtime.Unix(),
		FullHash: strings.Repeat("cd", 32), FastHash: "abc",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkArchiveCopyFailed(context.Background(), uuid, "archive destination exists with different content"); err != nil {
		t.Fatal(err)
	}

	srv, asked := nodeStatusServer(t, map[string]branchdam.NodeStatusEntry{uuid: verifiedEntry(uuid)})
	client := branchdam.New(srv.URL, "test-key")

	var buf bytes.Buffer
	stats, err := Pass(context.Background(), &buf, client, store, cfg, time.Now(), false)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if stats.Pruned != 0 || len(*asked) != 0 {
		t.Errorf("stats = %+v, asked = %v: an archive-copy-FAILED row must never be a prune candidate", stats, *asked)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("local copy of an archive-copy-FAILED row was removed: %v", err)
	}
}

// TestPassNeverPrunesOnlineIngestRows: online ingest records a queue row
// per file so a failed registration is retried, but its local edit copies
// are not prune's to delete -- even verified, aged and registered.
func TestPassNeverPrunesOnlineIngestRows(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
	uuid := "0190f1a2-0000-7000-8000-0000000000aa"
	path := filepath.Join(root, "online.jpg")
	if err := os.WriteFile(path, []byte("online-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := store.InsertPending(ctx, queue.NewRecord{
		NodeUUID: uuid, Kind: queue.KindMedia, Origin: queue.OriginOnline,
		SourcePath: "/Volumes/CARD/online.jpg", LocalPath: path,
		ArchivePath: "/tmp/archive/online.jpg", ArchiveContainerPath: "/storage/archive/online.jpg",
		Tier0ContainerPath: "/storage/archive/online.jpg", FileName: "online.jpg", FileExt: "jpg",
		SizeBytes: info.Size(), MtimeUnix: info.ModTime().Unix(), FullHash: strings.Repeat("ab", 32), FastHash: "abc",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkNodeCreatedSubmitted(ctx, uuid, "evt-1", time.Now()); err != nil {
		t.Fatal(err)
	}

	srv, asked := nodeStatusServer(t, map[string]branchdam.NodeStatusEntry{uuid: verifiedEntry(uuid)})
	client := branchdam.New(srv.URL, "test-key")
	var buf bytes.Buffer
	stats, err := Pass(ctx, &buf, client, store, cfg, time.Now(), false)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if stats.SkippedOnlineIngest != 1 || stats.Pruned != 0 || len(*asked) != 0 {
		t.Errorf("stats = %+v asked = %v, want the online row skipped without a lookup", stats, *asked)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("online-ingested local copy was deleted: %v", err)
	}
}

// TestPassNeverPrunesQueuedUploadRows: an upload-mode row's local copy is the
// only copy off the card until its upload is confirmed, and afterwards it is
// still not an offline ingest's to delete -- even when the server vouches for
// a node with the same UUID.
func TestPassNeverPrunesQueuedUploadRows(t *testing.T) {
	for _, mode := range []string{"pending upload", "finished upload", "trashed on server"} {
		finished, trashed := mode == "finished upload", mode == "trashed on server"
		t.Run(mode, func(t *testing.T) {
			cfg, store, root := pruneTestFixture(t)
			cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
			uuid := "0190f1a2-0000-7000-8000-0000000000bb"
			path := filepath.Join(root, "upload.jpg")
			if err := os.WriteFile(path, []byte("upload-content"), 0o644); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-48 * time.Hour)
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := store.InsertPending(ctx, queue.NewRecord{
				NodeUUID: uuid, Kind: queue.KindMedia, Origin: queue.OriginUpload,
				SourcePath: "/Volumes/CARD/upload.jpg", LocalPath: path, FileName: "upload.jpg", FileExt: "jpg",
				SizeBytes: info.Size(), MtimeUnix: info.ModTime().Unix(), FullHash: strings.Repeat("ab", 32), FastHash: "abc",
				UploadName: "upload.jpg", LocalEditRoot: root,
			}); err != nil {
				t.Fatal(err)
			}
			if finished {
				if _, err := store.MarkUploadDone(ctx, uuid, uuid, "2026/upload.jpg", path); err != nil {
					t.Fatal(err)
				}
			}
			if trashed {
				// The server's node-status never reports a trashed node as
				// verified, and an upload row is never pruned anyway: the
				// copy of a trashed_on_server row must stay.
				if ok, err := store.MarkUploadTrashedOnServer(ctx, uuid, "0190f1a2-0000-7000-8000-0000000000cc"); err != nil || !ok {
					t.Fatalf("MarkUploadTrashedOnServer: ok=%v err=%v", ok, err)
				}
			}

			srv, asked := nodeStatusServer(t, map[string]branchdam.NodeStatusEntry{uuid: verifiedEntry(uuid)})
			client := branchdam.New(srv.URL, "test-key")
			var buf bytes.Buffer
			stats, err := Pass(ctx, &buf, client, store, cfg, time.Now(), false)
			if err != nil {
				t.Fatalf("Pass: %v", err)
			}
			if stats.SkippedUploadIngest != 1 || stats.Pruned != 0 || stats.Evaluated != 0 || len(*asked) != 0 {
				t.Errorf("stats = %+v asked = %v, want the upload row skipped without a lookup", stats, *asked)
			}
			if _, err := os.Stat(path); err != nil {
				t.Errorf("an upload-mode local copy was deleted: %v", err)
			}
			var report bytes.Buffer
			PrintReport(&report, stats, false)
			if !strings.Contains(report.String(), "upload-ingest=1") {
				t.Errorf("report does not count the skip: %q", report.String())
			}
		})
	}
}

func TestPruneKeepsDeduplicatedUploadWithDifferentServerHash(t *testing.T) {
	cfg, store, localRoot := pruneTestFixture(t)
	cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
	cardRoot := filepath.Join(t.TempDir(), "card")
	if err := os.MkdirAll(cardRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	const content = "deduplicated upload bytes"
	if err := os.WriteFile(filepath.Join(cardRoot, "IMG_0001.JPG"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	eng := ingest.NewEngine(nil, "test-agent", config.IngestConfig{
		LocalEditRoot:        localRoot,
		UploadStream:         new(true),
		PauseUploadOnMetered: true,
		PathTemplate:         "2026/{original_name}",
	}, nil)
	eng.IsMetered = func() (bool, error) { return true, nil }
	eng.Queue = store
	t.Cleanup(eng.Close)

	res, err := eng.IngestCard(ctx, cardRoot)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	if len(res.Files) != 1 || res.Files[0].Err != nil || !res.Files[0].Queued {
		t.Fatalf("IngestCard files = %+v, want 1 queued file", res.Files)
	}

	const serverNodeUUID = "0190f1a2-0000-7000-8000-0000000000cc"
	differentHash := strings.Repeat("fe", 32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/handshake":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"agentVersion":"1.0.0"}`))
		case "/api/v1/agent/upload":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(branchdam.UploadResponse{
				NodeUUID:     serverNodeUUID,
				Status:       "DEDUPLICATED",
				Blake3Hash:   differentHash,
				RelativePath: "2025/EXISTING.JPG",
			})
		case "/api/v1/agent/node-status":
			entry := verifiedEntry(serverNodeUUID)
			entry.FullHash = differentHash
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(branchdam.NodeStatusResponse{
				Statuses: []branchdam.NodeStatusEntry{entry},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := branchdam.New(srv.URL, "test-key")
	drainStats, err := ingest.Drain(ctx, client, store, "test-agent", nil)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if drainStats.UploadsDone != 1 || drainStats.UploadsFailed != 0 {
		t.Fatalf("Drain stats = %+v, want UploadsDone=1 UploadsFailed=0", drainStats)
	}

	localPath := filepath.Join(localRoot, "2025", "EXISTING.JPG")
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(localPath, old, old); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	pruneStats, err := Pass(ctx, &buf, client, store, cfg, time.Now(), false)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if pruneStats.Pruned != 0 || pruneStats.SkippedUploadIngest != 1 {
		t.Errorf("pruneStats = %+v, want Pruned=0 SkippedUploadIngest=1", pruneStats)
	}
	if got, err := os.ReadFile(localPath); err != nil || string(got) != content {
		t.Errorf("local file = %q, %v; want %q", got, err, content)
	}
}

// TestPassIngestFullHash: after the server rewrote a file in place its
// fullHash no longer equals the hash recorded at ingest; node-status's
// ingestFullHash then carries it. Either hash matching qualifies, a mismatch
// of both keeps the file, and verified is always required.
func TestPassIngestFullHash(t *testing.T) {
	other := strings.Repeat("cd", 32)
	cases := []struct {
		name         string
		fullHash     string
		ingestHash   string
		verified     bool
		wantPruned   int
		wantMismatch int
		wantNoServer int
		wantNotVer   int
	}{
		{"cleared fullHash, ingest matches", "", testFullHash, true, 1, 0, 0, 0},
		{"replaced fullHash, ingest matches", other, strings.ToUpper(testFullHash), true, 1, 0, 0, 0},
		{"fullHash matches, ingest differs", testFullHash, other, true, 1, 0, 0, 0},
		{"both differ", other, other, true, 0, 1, 0, 0},
		{"only ingest, differs", "", other, true, 0, 1, 0, 0},
		{"ingest matches but not verified", "", testFullHash, false, 0, 0, 0, 1},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, store, root := pruneTestFixture(t)
			cfg.Prune = config.PruneConfig{Enabled: true, MinAgeHours: 24}
			uuid := fmt.Sprintf("0190f1a2-0000-7000-8000-0000000001%02d", i)
			path := filepath.Join(root, "rewritten.mov")
			insertDoneRow(t, store, uuid, path, "rewritten-content", 48, queue.KindMedia)

			entry := verifiedEntry(uuid)
			entry.FullHash, entry.IngestFullHash, entry.Verified = tc.fullHash, tc.ingestHash, tc.verified
			stats, _ := runPass(t, cfg, store, map[string]branchdam.NodeStatusEntry{uuid: entry})

			if stats.Pruned != tc.wantPruned || stats.SkippedHashMismatch != tc.wantMismatch ||
				stats.SkippedNoServerHash != tc.wantNoServer || stats.SkippedNotVerified != tc.wantNotVer {
				t.Errorf("stats = %+v", stats)
			}
			_, err := os.Stat(path)
			if gone := os.IsNotExist(err); gone != (tc.wantPruned == 1) {
				t.Errorf("file gone = %v, want %v", gone, tc.wantPruned == 1)
			}
		})
	}
}
