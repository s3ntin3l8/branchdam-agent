package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
	"github.com/s3ntin3l8/branchdam-agent/internal/luminar"
)

// createTestCatalog builds a minimal catalog on Luminar Neo's real schema
// (see internal/luminar.DefaultCatalogQuery / docs/luminar-catalog.md), with
// exactly one image pair: a source and its _upscale derivative.
func createTestCatalog(t *testing.T, dir string) string {
	t.Helper()
	return createTestCatalogAt(t, dir, "/masters")
}

// createTestCatalogAt is createTestCatalog with the volume's mount point
// chosen by the caller, so a test can point catalog paths at real files.
func createTestCatalogAt(t *testing.T, dir, mount string) string {
	t.Helper()
	mountJSON, err := json.Marshal(map[string]string{"kMountPointSerializationKey": mount})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "catalog.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	defer func() { _ = db.Close() }()

	stmts := []string{
		`CREATE TABLE volumes (_id_int_64 INTEGER PRIMARY KEY, marked_to_delete_bool INTEGER NOT NULL DEFAULT 0, guid_wide_ch TEXT NOT NULL DEFAULT '', info_wide_ch TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE paths (_id_int_64 INTEGER PRIMARY KEY, marked_to_delete_bool INTEGER NOT NULL DEFAULT 0, volume_id_int_64 INTEGER NOT NULL, path_wide_ch TEXT NOT NULL)`,
		`CREATE TABLE images (_id_int_64 INTEGER PRIMARY KEY, guid_wide_ch TEXT NOT NULL UNIQUE, path_wide_ch TEXT NOT NULL, creation_date_int_64 INTEGER NOT NULL DEFAULT 0, marked_to_delete_bool INTEGER NOT NULL DEFAULT 0, deleted_at_int_64 INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE paths_images (_key_id_int_64 INTEGER NOT NULL, _val_id_int_64 INTEGER NOT NULL, PRIMARY KEY (_key_id_int_64, _val_id_int_64))`,
		`CREATE TABLE image_user_attributes (_id_int_64 INTEGER PRIMARY KEY, _out_id_int_64 INTEGER NOT NULL UNIQUE, trash_bool INTEGER NOT NULL DEFAULT 0, marker INTEGER NOT NULL DEFAULT 0, color INTEGER NOT NULL DEFAULT 0, rating INTEGER NOT NULL DEFAULT 0, edit_date_int_64 INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE img_history_states (_id_int_64 INTEGER PRIMARY KEY, guid_wide_ch TEXT NOT NULL)`,
		`CREATE TABLE image_history_state_proxy (_id_int_64 INTEGER PRIMARY KEY, _image_id_int_64 INTEGER, _state_id_int_64 INTEGER, current INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE image_exiv_attributes (_id_int_64 INTEGER PRIMARY KEY, _out_id_int_64 INTEGER NOT NULL UNIQUE, camera_model_wide_ch TEXT, date_time_int_64 INTEGER NOT NULL DEFAULT 0)`,

		`INSERT INTO volumes (_id_int_64, guid_wide_ch, info_wide_ch) VALUES (1, 'v1', '` + strings.ReplaceAll(string(mountJSON), "'", "''") + `')`,
		`INSERT INTO paths (_id_int_64, volume_id_int_64, path_wide_ch) VALUES (10, 1, '')`,
		`INSERT INTO images (_id_int_64, guid_wide_ch, path_wide_ch) VALUES (1, 'g1', 'DSC_0001.NEF')`,
		`INSERT INTO images (_id_int_64, guid_wide_ch, path_wide_ch) VALUES (2, 'g2', 'DSC_0001_upscale.jpg')`,
		`INSERT INTO paths_images (_key_id_int_64, _val_id_int_64) VALUES (10, 1)`,
		`INSERT INTO paths_images (_key_id_int_64, _val_id_int_64) VALUES (10, 2)`,
		// A second pair using a suffix ("_hdr") NOT in the built-in default
		// list -- exists purely so a -derivative-suffixes test can prove the
		// flag actually ADDS a non-default suffix through the CLI, not just
		// that it can narrow the default list.
		`INSERT INTO images (_id_int_64, guid_wide_ch, path_wide_ch) VALUES (3, 'g3', 'DSC_0002.NEF')`,
		`INSERT INTO images (_id_int_64, guid_wide_ch, path_wide_ch) VALUES (4, 'g4', 'DSC_0002_hdr.jpg')`,
		`INSERT INTO paths_images (_key_id_int_64, _val_id_int_64) VALUES (10, 3)`,
		`INSERT INTO paths_images (_key_id_int_64, _val_id_int_64) VALUES (10, 4)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
	return path
}

func writeNodeIndexFile(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "node-index.json")
	content := `{
		"/masters/DSC_0001.NEF": "0198f2c1-2e3a-7c9e-8b1a-000000000001",
		"/masters/DSC_0001_upscale.jpg": "0198f2c1-2e3a-7c9e-8b1a-000000000002"
	}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write node index: %v", err)
	}
	return path
}

func TestRunLuminarSyncMissingCatalogFlag(t *testing.T) {
	if got := run([]string{"luminar-sync"}); got != 2 {
		t.Errorf("run([luminar-sync]) with no -catalog = %d, want 2", got)
	}
}

func TestRunLuminarSyncDumpSchema(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)

	got := run([]string{"luminar-sync", "-catalog", catalogPath, "-dump-schema"})
	if got != 0 {
		t.Errorf("run([luminar-sync -dump-schema]) = %d, want 0", got)
	}
}

func TestRunLuminarSyncDryRun(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)
	nodeIndexPath := writeNodeIndexFile(t, dir)

	got := run([]string{
		"luminar-sync",
		"-catalog", catalogPath,
		"-node-index", nodeIndexPath,
		"-dry-run",
	})
	if got != 0 {
		t.Errorf("run([luminar-sync -dry-run]) = %d, want 0", got)
	}
}

// A dry run prints the snapshot counts; -no-annotations drops the line.
func TestRunLuminarSyncDryRunSnapshotCountsAndNoAnnotations(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)
	nodeIndexPath := writeNodeIndexFile(t, dir)
	args := []string{"luminar-sync", "-catalog", catalogPath, "-node-index", nodeIndexPath, "-dry-run"}

	var code int
	out := captureStdout(t, func() { code = run(args) })
	if code != 0 || !strings.Contains(out, "catalog snapshot: 0 image(s) with annotations (0 rated, 0 picked, 0 rejected, 0 edited, 0 labelled)") {
		t.Errorf("code = %d, output = %q", code, out)
	}
	out = captureStdout(t, func() { code = run(append(args, "-no-annotations")) })
	if code != 0 || strings.Contains(out, "catalog snapshot") {
		t.Errorf("-no-annotations: code = %d, output = %q", code, out)
	}
}

// TestRunLuminarSyncAgainstRealHTTPServer exercises the full stack end to
// end -- catalog read, derivative pairing, node-index resolution, JSON
// marshalling, and the real branchdam.Client.PostEdgeAttached over HTTP --
// against a fake /api/v1/agent/events handler that decodes the
// double-encoded payload and asserts tier/confidence/relationshipType/
// resolver exactly as branchDAM's applyEdgeAttached would read them.
func TestRunLuminarSyncAgainstRealHTTPServer(t *testing.T) {
	var gotEnvelope branchdam.EventEnvelope
	var gotPayload branchdam.EdgeAttachedPayload

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/events", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if got := r.Header.Get("X-API-Key"); got != "0123456789abcdef0123456789abcdef" {
			t.Errorf("X-API-Key = %q, want the configured key", got)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotEnvelope); err != nil {
			t.Errorf("decode envelope: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if gotEnvelope.EventType != branchdam.EventEdgeAttached {
			t.Errorf("eventType = %q, want %q", gotEnvelope.EventType, branchdam.EventEdgeAttached)
		}
		// Payload must be a JSON *string* (double-encoded), not an object.
		if err := json.Unmarshal([]byte(gotEnvelope.Payload), &gotPayload); err != nil {
			t.Errorf("unmarshal double-encoded payload: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"eventId":"evt-test"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)
	nodeIndexPath := writeNodeIndexFile(t, dir)

	cfgPath := filepath.Join(dir, "config.yaml")
	cfgContent := "server:\n  baseUrl: \"" + srv.URL + "\"\n  apiKey: \"0123456789abcdef0123456789abcdef\"\nagentId: \"test-agent\"\n"
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o644); err != nil {
		t.Fatal(err)
	}

	got := run([]string{
		"luminar-sync",
		"-config", cfgPath,
		"-catalog", catalogPath,
		"-node-index", nodeIndexPath,
	})
	if got != 0 {
		t.Fatalf("run([luminar-sync]) = %d, want 0", got)
	}

	if gotEnvelope.AgentID != "test-agent" {
		t.Errorf("envelope.AgentID = %q, want test-agent", gotEnvelope.AgentID)
	}
	if gotPayload.SourceNodeUUID != "0198f2c1-2e3a-7c9e-8b1a-000000000001" {
		t.Errorf("SourceNodeUUID = %q, want the master's uuid", gotPayload.SourceNodeUUID)
	}
	if gotPayload.TargetNodeUUID != "0198f2c1-2e3a-7c9e-8b1a-000000000002" {
		t.Errorf("TargetNodeUUID = %q, want the edit's uuid", gotPayload.TargetNodeUUID)
	}
	if gotPayload.RelationshipType != branchdam.RelationshipDerivedFrom {
		t.Errorf("RelationshipType = %q, want %q", gotPayload.RelationshipType, branchdam.RelationshipDerivedFrom)
	}
	if gotPayload.Tier != 2 {
		t.Errorf("Tier = %d, want 2", gotPayload.Tier)
	}
	if gotPayload.Confidence != 0.89 {
		t.Errorf("Confidence = %v, want 0.89", gotPayload.Confidence)
	}
	if gotPayload.Resolver != "luminar_catalog" {
		t.Errorf("Resolver = %q, want luminar_catalog", gotPayload.Resolver)
	}
}

// TestRunLuminarSyncCatalogAndNodeIndexFallBackToConfig proves both
// -catalog and -node-index fall back to integrations.luminar.catalogPath /
// integrations.nodeIndexPath when the flags aren't passed at all -- neither
// flag is passed here, only -config and -dry-run (so no real server needs
// to be up).
func TestRunLuminarSyncCatalogAndNodeIndexFallBackToConfig(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)
	nodeIndexPath := writeNodeIndexFile(t, dir)

	cfgPath := filepath.Join(dir, "config.yaml")
	cfgContent := "integrations:\n" +
		"  nodeIndexPath: " + yamlQuote(nodeIndexPath) + "\n" +
		"  luminar:\n" +
		"    catalogPath: " + yamlQuote(catalogPath) + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o644); err != nil {
		t.Fatal(err)
	}

	got := run([]string{"luminar-sync", "-config", cfgPath, "-dry-run"})
	if got != 0 {
		t.Fatalf("run([luminar-sync -config ... -dry-run]) with no -catalog/-node-index = %d, want 0 (both should fall back to config)", got)
	}
}

// TestRunLuminarSyncExplicitCatalogFlagWinsOverConfig proves an explicitly
// passed -catalog overrides integrations.luminar.catalogPath in config,
// rather than the fallback silently taking priority. The config's
// nodeIndexPath is ALSO set to a bogus value here (symmetric with
// catalogPath) precisely so the explicit -node-index flag has something to
// actually override too -- a Hermes review finding on this PR caught that
// an earlier version of this test passed -node-index with config setting
// no nodeIndexPath at all, so nothing was being overridden on that side.
func TestRunLuminarSyncExplicitCatalogFlagWinsOverConfig(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)
	nodeIndexPath := writeNodeIndexFile(t, dir)

	cfgPath := filepath.Join(dir, "config.yaml")
	cfgContent := "integrations:\n" +
		"  nodeIndexPath: \"/does/not/exist.json\"\n" +
		"  luminar:\n" +
		"    catalogPath: \"/does/not/exist.db\"\n"
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o644); err != nil {
		t.Fatal(err)
	}

	got := run([]string{
		"luminar-sync",
		"-config", cfgPath,
		"-catalog", catalogPath, // explicit flag must win over the bogus config path
		"-node-index", nodeIndexPath, // ditto
		"-dry-run",
	})
	if got != 0 {
		t.Fatalf("run(...) with explicit -catalog/-node-index overriding bogus config paths = %d, want 0", got)
	}
}

// TestRunLuminarSyncDryRunFlagHasNoConfigFallback pins the deliberate
// asymmetry with -catalog/-node-index above: omitting -dry-run must still
// mean "live" even when config sets integrations.luminar.dryRun: true (the
// config default, present even with no integrations: block at all) --
// otherwise every already-scripted `luminar-sync -catalog X -node-index Y`
// invocation would silently become a permanent no-op the moment an
// operator's config.yaml (or a fresh one with no integrations: section at
// all) sets/defaults dryRun to true. Proven here by actually reaching a
// real HTTP server without -dry-run, from a config that has
// integrations.luminar.dryRun: true set (not merely defaulted).
func TestRunLuminarSyncDryRunFlagHasNoConfigFallback(t *testing.T) {
	posted := false
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/events", func(w http.ResponseWriter, r *http.Request) {
		posted = true
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"eventId":"evt-no-fallback"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)
	nodeIndexPath := writeNodeIndexFile(t, dir)

	cfgPath := filepath.Join(dir, "config.yaml")
	cfgContent := "server:\n  baseUrl: \"" + srv.URL + "\"\n  apiKey: \"0123456789abcdef0123456789abcdef\"\nagentId: \"test-agent\"\n" +
		"integrations:\n  luminar:\n    dryRun: true\n"
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o644); err != nil {
		t.Fatal(err)
	}

	got := run([]string{
		"luminar-sync",
		"-config", cfgPath,
		"-catalog", catalogPath,
		"-node-index", nodeIndexPath,
		// No -dry-run passed at all.
	})
	if got != 0 {
		t.Fatalf("run(...) with no -dry-run flag = %d, want 0", got)
	}
	if !posted {
		t.Error("expected the server to receive a POST -- omitting -dry-run must mean live even when config sets integrations.luminar.dryRun: true, since config.Load cannot distinguish that from an unconfigured default")
	}
}

// TestRunLuminarSyncQueryFileOverride proves -query-file actually threads
// through runLuminarSyncCmd into the syncer, not just Syncer.Query in
// isolation (sync_test.go covers that half already). The override query
// below intentionally ignores the fixture catalog's real rows and returns a
// different, hardcoded row with different column aliases -- if the flag
// weren't wired up, DefaultCatalogQuery's real row would be read instead and
// this assertion would catch it.
func TestRunLuminarSyncQueryFileOverride(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)

	queryFilePath := filepath.Join(dir, "override.sql")
	overrideQuery := `
SELECT '10' AS whatever_id, '/override' AS whatever_mount, 'dir' AS whatever_dir, 'OVERRIDE.NEF' AS whatever_file, 0 AS whatever_trash, '' AS whatever_cam, 0 AS whatever_time
UNION ALL
SELECT '11', '/override', 'dir', 'OVERRIDE_upscale.jpg', 0, '', 0
`
	if err := os.WriteFile(queryFilePath, []byte(overrideQuery), 0o600); err != nil {
		t.Fatal(err)
	}

	nodeIndexPath := filepath.Join(dir, "node-index.json")
	nodeIndexContent := `{
		"/override/dir/OVERRIDE.NEF": "0198f2c1-2e3a-7c9e-8b1a-0000000000aa",
		"/override/dir/OVERRIDE_upscale.jpg": "0198f2c1-2e3a-7c9e-8b1a-0000000000bb"
	}`
	if err := os.WriteFile(nodeIndexPath, []byte(nodeIndexContent), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotPayload branchdam.EdgeAttachedPayload
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/events", func(w http.ResponseWriter, r *http.Request) {
		var env branchdam.EventEnvelope
		if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
			t.Errorf("decode envelope: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal([]byte(env.Payload), &gotPayload); err != nil {
			t.Errorf("unmarshal payload: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"eventId":"evt-override"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfgPath := filepath.Join(dir, "config.yaml")
	cfgContent := "server:\n  baseUrl: \"" + srv.URL + "\"\n  apiKey: \"0123456789abcdef0123456789abcdef\"\nagentId: \"test-agent\"\n"
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o644); err != nil {
		t.Fatal(err)
	}

	got := run([]string{
		"luminar-sync",
		"-config", cfgPath,
		"-catalog", catalogPath,
		"-node-index", nodeIndexPath,
		"-query-file", queryFilePath,
	})
	if got != 0 {
		t.Fatalf("run([luminar-sync -query-file]) = %d, want 0", got)
	}

	if gotPayload.SourceNodeUUID != "0198f2c1-2e3a-7c9e-8b1a-0000000000aa" {
		t.Errorf("SourceNodeUUID = %q, want the override query's uuid -- -query-file did not take effect", gotPayload.SourceNodeUUID)
	}
	if gotPayload.TargetNodeUUID != "0198f2c1-2e3a-7c9e-8b1a-0000000000bb" {
		t.Errorf("TargetNodeUUID = %q, want the override query's uuid -- -query-file did not take effect", gotPayload.TargetNodeUUID)
	}
}

// TestRunLuminarSyncDerivativeSuffixesNarrowsDefault proves
// -derivative-suffixes threads through into the syncer in the "remove a
// default" direction: the fixture's DSC_0001 pair uses "_upscale", the
// built-in default, so overriding with a list that excludes it must find 0
// pairs. This alone wouldn't catch a broken flag (a no-op override falls
// back to DefaultDerivativeSuffixes, which still includes "_upscale" and
// would also produce >0 pairs) -- paired with
// TestRunLuminarSyncDerivativeSuffixesAddsSuffix below, which proves the
// opposite direction, a broken split/threading path fails at least one.
func TestRunLuminarSyncDerivativeSuffixesNarrowsDefault(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)
	nodeIndexPath := writeNodeIndexFile(t, dir)

	var got int
	stdout := captureStdout(t, func() {
		got = run([]string{
			"luminar-sync",
			"-catalog", catalogPath,
			"-node-index", nodeIndexPath,
			"-derivative-suffixes", "_panorama",
			"-dry-run",
		})
	})
	if got != 0 {
		t.Fatalf("run([luminar-sync -derivative-suffixes]) = %d, want 0", got)
	}

	if !strings.Contains(stdout, "0 pair(s) found") {
		t.Errorf("stdout = %q, want it to report 0 pairs found (the fixture's DSC_0001 pair uses _upscale, not in the override list)", stdout)
	}
}

// TestRunLuminarSyncDerivativeSuffixesAddsSuffix proves the flag can ADD a
// suffix the built-in default list does NOT contain -- the actual
// justification for the flag existing. Uses the fixture's DSC_0002/_hdr
// pair, which no default-suffix run would ever find.
func TestRunLuminarSyncDerivativeSuffixesAddsSuffix(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)

	nodeIndexPath := filepath.Join(dir, "node-index.json")
	nodeIndexContent := `{
		"/masters/DSC_0002.NEF": "0198f2c1-2e3a-7c9e-8b1a-000000000003",
		"/masters/DSC_0002_hdr.jpg": "0198f2c1-2e3a-7c9e-8b1a-000000000004"
	}`
	if err := os.WriteFile(nodeIndexPath, []byte(nodeIndexContent), 0o600); err != nil {
		t.Fatal(err)
	}

	var got int
	stdout := captureStdout(t, func() {
		got = run([]string{
			"luminar-sync",
			"-catalog", catalogPath,
			"-node-index", nodeIndexPath,
			"-derivative-suffixes", "_hdr",
			"-dry-run",
		})
	})
	if got != 0 {
		t.Fatalf("run([luminar-sync -derivative-suffixes]) = %d, want 0", got)
	}

	if !strings.Contains(stdout, "1 pair(s) found") || !strings.Contains(stdout, "1 edge(s) posted") {
		t.Errorf("stdout = %q, want 1 pair found and 1 edge(s) posted -- -derivative-suffixes did not add _hdr", stdout)
	}
}

// -node-index is optional now: a dry run with no node index and no server
// config resolves through whatever is available (here nothing, so the
// pairs are simply skipped as unresolved) and still exits 0.
func TestRunLuminarSyncDryRunWithoutNodeIndexOrServer(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgContent := "offline:\n  queueDbPath: " + yamlQuote(filepath.Join(dir, "absent-queue.db")) + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}

	oldStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	got := run([]string{"luminar-sync", "-config", cfgPath, "-catalog", catalogPath, "-dry-run"})
	os.Stderr = oldStderr
	_ = w.Close()
	out, _ := io.ReadAll(r)
	_ = r.Close()
	if got != 0 {
		t.Errorf("run([luminar-sync -dry-run]) with no -node-index = %d, want 0", got)
	}
	if !strings.Contains(string(out), "content-hash lookup skipped") {
		t.Errorf("stderr missing the skipped-content-hash note: %q", out)
	}
}

// A configured server.baseUrl that fails ValidateServerURL (cleartext http to
// a non-loopback host) must not panic the dry run (the checker is skipped) and
// makes a live run exit 2.
func TestRunLuminarSyncDryRunInvalidServerURL(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgContent := "server:\n  baseUrl: http://192.168.1.5:8080\n  apiKey: " + strings.Repeat("ab", 16) + "\n" +
		"offline:\n  queueDbPath: " + yamlQuote(filepath.Join(dir, "absent-queue.db")) + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	got := run([]string{"luminar-sync", "-config", cfgPath, "-catalog", catalogPath, "-dry-run"})
	os.Stderr = oldStderr
	_ = w.Close()
	out, _ := io.ReadAll(r)
	_ = r.Close()
	if got != 0 {
		t.Errorf("run = %d, want 0", got)
	}
	if !strings.Contains(string(out), "content-hash lookup skipped") {
		t.Errorf("stderr missing the skipped-content-hash note: %q", out)
	}

	// Live mode must refuse rather than run with a nil EdgeAttacher.
	if got := run([]string{"luminar-sync", "-config", cfgPath, "-catalog", catalogPath}); got != 2 {
		t.Errorf("live run with invalid server URL = %d, want 2", got)
	}
}

// failingWriter always errors, for covering runDumpSchema's write-error
// branch (e.g. stdout closed by the caller mid-write).
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, fmt.Errorf("simulated write failure")
}

func TestRunDumpSchemaCatalogError(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)

	cat, err := luminar.Open(context.Background(), catalogPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Closing the catalog before DumpSchema forces its query to fail,
	// covering runDumpSchema's error branch directly rather than only its
	// happy path (already covered by TestRunLuminarSyncDumpSchema).
	if err := cat.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var buf bytes.Buffer
	got := runDumpSchema(context.Background(), &buf, cat)
	if got != 1 {
		t.Errorf("runDumpSchema against a closed catalog = %d, want 1", got)
	}
}

func TestRunDumpSchemaWriteError(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)

	cat, err := luminar.Open(context.Background(), catalogPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = cat.Close() }()

	got := runDumpSchema(context.Background(), failingWriter{}, cat)
	if got != 1 {
		t.Errorf("runDumpSchema with a failing writer = %d, want 1", got)
	}
}

// TestRunLuminarSyncResolvesWithoutNodeIndex proves the CLI needs no
// node-index file: with neither -node-index nor integrations.nodeIndexPath,
// both ends of the pair resolve by BLAKE3 content hash through a fake
// check-content endpoint, and the edge is emitted.
func TestRunLuminarSyncResolvesWithoutNodeIndex(t *testing.T) {
	dir := t.TempDir()
	masters := filepath.Join(dir, "masters")
	if err := os.MkdirAll(masters, 0o755); err != nil {
		t.Fatal(err)
	}
	const srcUUID = "0198f2c1-2e3a-7c9e-8b1a-0000000000a1"
	const editUUID = "0198f2c1-2e3a-7c9e-8b1a-0000000000a2"
	byHash := map[string]string{}
	for name, c := range map[string]struct{ body, uuid string }{
		"DSC_0001.NEF":         {"original bytes", srcUUID},
		"DSC_0001_upscale.jpg": {"edited bytes", editUUID},
	} {
		if err := os.WriteFile(filepath.Join(masters, name), []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		h, err := hashing.FullHash(strings.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}
		byHash[h] = c.uuid
	}
	catalogPath := createTestCatalogAt(t, dir, masters)

	var gotPayload branchdam.EdgeAttachedPayload
	emitted := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/check-content", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if u, ok := byHash[r.URL.Query().Get("fullHash")]; ok {
			_ = json.NewEncoder(w).Encode(branchdam.ContentCheckResult{Found: true, PossibleMatch: true, NodeUUID: u})
			return
		}
		_ = json.NewEncoder(w).Encode(branchdam.ContentCheckResult{})
	})
	mux.HandleFunc("/api/v1/agent/events", func(w http.ResponseWriter, r *http.Request) {
		var env branchdam.EventEnvelope
		if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal([]byte(env.Payload), &gotPayload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		emitted++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"eventId":"evt-test"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfgPath := filepath.Join(dir, "config.yaml")
	cfgContent := "server:\n  baseUrl: " + yamlQuote(srv.URL) + "\n  apiKey: \"0123456789abcdef0123456789abcdef\"\nagentId: \"test-agent\"\n" +
		"offline:\n  queueDbPath: " + yamlQuote(filepath.Join(dir, "absent-queue.db")) + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}

	got := run([]string{"luminar-sync", "-config", cfgPath, "-catalog", catalogPath})
	if got != 0 {
		t.Fatalf("run([luminar-sync]) with no node index = %d, want 0", got)
	}
	if emitted != 1 {
		t.Fatalf("emitted %d edge(s), want 1", emitted)
	}
	if gotPayload.SourceNodeUUID != srcUUID || gotPayload.TargetNodeUUID != editUUID {
		t.Errorf("edge = %q -> %q, want %q -> %q", gotPayload.SourceNodeUUID, gotPayload.TargetNodeUUID, srcUUID, editUUID)
	}
}
