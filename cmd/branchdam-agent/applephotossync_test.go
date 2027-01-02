package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/s3ntin3l8/branchdam-agent/internal/applephotos"
	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

const testPhotoUUID = "A0000000-0000-4000-8000-000000000001"

// createTestPhotosLibrary builds a Photos library bundle holding one edited
// photo with its original and full-size render on disk. Columns come from
// applephotos.RequiredColumns, the subset the real query reads.
func createTestPhotosLibrary(t *testing.T) string {
	t.Helper()
	lib := filepath.Join(t.TempDir(), "Photos Library.photoslibrary")
	if err := os.MkdirAll(filepath.Join(lib, "database"), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", applephotos.DatabasePath(lib))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	var stmts []string
	for _, tc := range applephotos.RequiredColumns {
		stmts = append(stmts, fmt.Sprintf("CREATE TABLE %s (%s)", tc.Table, strings.Join(tc.Columns, ", ")))
	}
	stmts = append(stmts,
		`INSERT INTO ZASSET (Z_PK, ZUUID, ZDIRECTORY, ZFILENAME, ZKIND, ZDATECREATED, ZADJUSTMENTSSTATE, ZTRASHEDSTATE, ZHIDDEN, ZBUNDLESCOPE)
			VALUES (1, '`+testPhotoUUID+`', 'A', '`+testPhotoUUID+`.jpeg', 0, 786000000, 2, 0, 0, 0)`,
		`INSERT INTO ZADDITIONALASSETATTRIBUTES (ZASSET, ZORIGINALFILENAME, ZEDITORBUNDLEID) VALUES (1, 'IMG_0001.JPG', 'com.apple.Photos')`,
		`INSERT INTO ZINTERNALRESOURCE (ZASSET, ZRESOURCETYPE, ZDATASTORESUBTYPE, ZVERSION, ZRECIPEID, ZLOCALAVAILABILITY, ZDATALENGTH) VALUES (1, 0, 1, 0, 0, 1, 8)`,
		`INSERT INTO ZINTERNALRESOURCE (ZASSET, ZRESOURCETYPE, ZDATASTORESUBTYPE, ZVERSION, ZRECIPEID, ZLOCALAVAILABILITY, ZDATALENGTH) VALUES (1, 0, 2, 2, 65938, 1, 6)`,
	)
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
	for path, content := range map[string]string{
		filepath.Join(lib, "originals", "A", testPhotoUUID+".jpeg"):                    "original",
		filepath.Join(lib, "resources", "renders", "A", testPhotoUUID+"_1_201_a.jpeg"): "render",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return lib
}

// fakePhotosServer answers check-content with a found node for every hash
// and records every request, so a test can assert nothing was POSTed.
type fakePhotosServer struct {
	mu        sync.Mutex
	checks    int
	posts     int
	edgeTypes []string
}

func (f *fakePhotosServer) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/check-content", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.checks++
		n := f.checks
		f.mu.Unlock()
		hash := r.URL.Query().Get("fullHash")
		if len(hash) != 64 {
			t.Errorf("check-content fullHash = %q, want 64 hex chars", hash)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(branchdam.ContentCheckResult{
			Found:    true,
			NodeUUID: fmt.Sprintf("0198f2c1-2e3a-7c9e-8b1a-00000000000%d", n),
		})
	})
	mux.HandleFunc("/api/v1/agent/events", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.posts++
		f.mu.Unlock()
		var env branchdam.EventEnvelope
		_ = json.NewDecoder(r.Body).Decode(&env)
		f.mu.Lock()
		f.edgeTypes = append(f.edgeTypes, env.EventType)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"eventId":"evt-test"}`))
	})
	return mux
}

// counts returns the check-content and events request counts.
func (f *fakePhotosServer) counts() (checks, posts int, edgeTypes []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.checks, f.posts, append([]string(nil), f.edgeTypes...)
}

func writeApplePhotosConfig(t *testing.T, baseURL string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := "server:\n  baseUrl: \"" + baseURL + "\"\n  apiKey: \"0123456789abcdef0123456789abcdef\"\nagentId: \"test-agent\"\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunApplePhotosSyncDryRun(t *testing.T) {
	fake := &fakePhotosServer{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()
	lib := createTestPhotosLibrary(t)
	cfg := writeApplePhotosConfig(t, srv.URL)

	var out bytes.Buffer
	got := runApplePhotosSync([]string{"-config", cfg, "-library", lib, "-dry-run"}, &out)
	if got != 0 {
		t.Fatalf("applephotos-sync -dry-run = %d, want 0 (output %q)", got, out.String())
	}
	checks, posts, _ := fake.counts()
	if posts != 0 {
		t.Errorf("dry run POSTed %d event(s), want none", posts)
	}
	if checks != 2 {
		t.Errorf("dry run made %d check-content call(s), want 2", checks)
	}
	want := "applephotos-sync (dry run): 1 edited asset(s): 1 emitted, 0 original missing or not local, 0 render missing, 0 render ambiguous, 0 original unresolved, 0 render unresolved, 0 error(s)"
	if !strings.Contains(out.String(), want) {
		t.Errorf("summary = %q, want it to contain %q", out.String(), want)
	}

	// The same through the subcommand switch.
	if got := run([]string{"applephotos-sync", "-config", cfg, "-library", lib, "-dry-run"}); got != 0 {
		t.Errorf("run([applephotos-sync -dry-run]) = %d, want 0", got)
	}
	if _, posts, _ := fake.counts(); posts != 0 {
		t.Errorf("dry run via run() POSTed %d event(s), want none", posts)
	}
}

func TestRunApplePhotosSyncEmits(t *testing.T) {
	fake := &fakePhotosServer{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()
	lib := createTestPhotosLibrary(t)
	cfg := writeApplePhotosConfig(t, srv.URL)

	var out bytes.Buffer
	if got := runApplePhotosSync([]string{"-config", cfg, "-library", lib}, &out); got != 0 {
		t.Fatalf("applephotos-sync = %d, want 0 (output %q)", got, out.String())
	}
	_, posts, types := fake.counts()
	if posts != 1 || len(types) != 1 || types[0] != branchdam.EventEdgeAttached {
		t.Errorf("posts = %d, event types = %v; want one %s", posts, types, branchdam.EventEdgeAttached)
	}
}

func TestRunApplePhotosSyncDumpSchema(t *testing.T) {
	lib := createTestPhotosLibrary(t)
	var out bytes.Buffer
	if got := runApplePhotosSync([]string{"-library", lib, "-dump-schema"}, &out); got != 0 {
		t.Fatalf("applephotos-sync -dump-schema = %d, want 0", got)
	}
	if !strings.Contains(out.String(), "ZASSET.ZADJUSTMENTSSTATE\tpresent") ||
		!strings.Contains(out.String(), "0 of ") {
		t.Errorf("dump = %q", out.String())
	}
}

func TestRunApplePhotosSyncMissingAPIKey(t *testing.T) {
	lib := createTestPhotosLibrary(t)
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("agentId: \"x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if got := runApplePhotosSync([]string{"-config", cfg, "-library", lib, "-dry-run"}, &out); got != 2 {
		t.Errorf("applephotos-sync without server.apiKey = %d, want 2", got)
	}
}

func TestRunApplePhotosSyncMissingLibrary(t *testing.T) {
	var out bytes.Buffer
	if got := runApplePhotosSync([]string{"-library", filepath.Join(t.TempDir(), "none.photoslibrary")}, &out); got != 1 {
		t.Errorf("applephotos-sync against a missing library = %d, want 1", got)
	}
}

const testLivePhotoUUID = "B0000000-0000-4000-8000-000000000002"

// createTestLivePhotosLibrary extends createTestPhotosLibrary with one
// unedited Live Photo (ZKINDSUBTYPE=2) whose still and _3.mov video half
// are both on disk, as verified in docs/apple-photos-library.md.
func createTestLivePhotosLibrary(t *testing.T) string {
	t.Helper()
	lib := createTestPhotosLibrary(t)
	db, err := sql.Open("sqlite", applephotos.DatabasePath(lib))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, s := range []string{
		`INSERT INTO ZASSET (Z_PK, ZUUID, ZDIRECTORY, ZFILENAME, ZKIND, ZKINDSUBTYPE, ZMEDIAGROUPUUID, ZDATECREATED, ZADJUSTMENTSSTATE, ZTRASHEDSTATE, ZHIDDEN, ZBUNDLESCOPE)
			VALUES (2, '` + testLivePhotoUUID + `', 'B', '` + testLivePhotoUUID + `.heic', 0, 2, 'M0000000-0000-4000-8000-0000000000aa', 786000000, 0, 0, 0, 0)`,
		`INSERT INTO ZADDITIONALASSETATTRIBUTES (ZASSET, ZORIGINALFILENAME, ZEDITORBUNDLEID) VALUES (2, 'IMG_0002.HEIC', NULL)`,
		`INSERT INTO ZINTERNALRESOURCE (ZASSET, ZRESOURCETYPE, ZDATASTORESUBTYPE, ZVERSION, ZRECIPEID, ZLOCALAVAILABILITY, ZDATALENGTH) VALUES (2, 0, 1, 0, 0, 1, 5)`,
		`INSERT INTO ZINTERNALRESOURCE (ZASSET, ZRESOURCETYPE, ZDATASTORESUBTYPE, ZVERSION, ZRECIPEID, ZLOCALAVAILABILITY, ZDATALENGTH) VALUES (2, 3, 18, 0, 0, 1, 5)`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
	for path, content := range map[string]string{
		filepath.Join(lib, "originals", "B", testLivePhotoUUID+".heic"):  "still",
		filepath.Join(lib, "originals", "B", testLivePhotoUUID+"_3.mov"): "video",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return lib
}

func TestRunApplePhotosSyncLivePhotosDryRun(t *testing.T) {
	lib := createTestLivePhotosLibrary(t)
	for _, tc := range []struct {
		name   string
		invoke func(cfg string) (int, string)
	}{
		{"runApplePhotosSync", func(cfg string) (int, string) {
			var out bytes.Buffer
			code := runApplePhotosSync([]string{"-config", cfg, "-library", lib, "-dry-run"}, &out)
			return code, out.String()
		}},
		{"run (subcommand switch)", func(cfg string) (int, string) {
			return run([]string{"applephotos-sync", "-config", cfg, "-library", lib, "-dry-run"}), ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A fresh server per run: its node UUIDs come from a per-server
			// call counter.
			fake := &fakePhotosServer{}
			srv := httptest.NewServer(fake.handler(t))
			defer srv.Close()
			code, out := tc.invoke(writeApplePhotosConfig(t, srv.URL))
			if code != 0 {
				t.Fatalf("applephotos-sync -dry-run = %d, want 0 (output %q)", code, out)
			}
			checks, posts, _ := fake.counts()
			if posts != 0 {
				t.Errorf("dry run POSTed %d event(s), want none", posts)
			}
			if checks != 4 {
				t.Errorf("dry run made %d check-content call(s), want 4 (both halves of the edit and of the Live Photo)", checks)
			}
			if out == "" {
				return // run() writes to os.Stdout
			}
			for _, want := range []string{
				"applephotos-sync (dry run): 1 edited asset(s): 1 emitted, 0 original missing or not local, 0 render missing, 0 render ambiguous, 0 original unresolved, 0 render unresolved, 0 error(s)",
				"applephotos-sync (dry run): 1 live photo(s): 1 emitted, 0 still missing or not local, 0 video missing or not local, 0 video row not exactly one, 0 still unresolved, 0 video unresolved, 0 error(s)",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("summary = %q, want it to contain %q", out, want)
				}
			}
		})
	}
}

func TestRunApplePhotosSyncLivePhotosEmits(t *testing.T) {
	fake := &fakePhotosServer{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()
	lib := createTestLivePhotosLibrary(t)
	cfg := writeApplePhotosConfig(t, srv.URL)

	var out bytes.Buffer
	if got := runApplePhotosSync([]string{"-config", cfg, "-library", lib}, &out); got != 0 {
		t.Fatalf("applephotos-sync = %d, want 0 (output %q)", got, out.String())
	}
	_, posts, types := fake.counts()
	if posts != 2 || len(types) != 2 || types[0] != branchdam.EventEdgeAttached || types[1] != branchdam.EventEdgeAttached {
		t.Errorf("posts = %d, event types = %v; want two %s (edit + Live Photo)", posts, types, branchdam.EventEdgeAttached)
	}
}

func TestRunApplePhotosSyncLivePhotosDisabled(t *testing.T) {
	fake := &fakePhotosServer{}
	srv := httptest.NewServer(fake.handler(t))
	defer srv.Close()
	lib := createTestLivePhotosLibrary(t)
	cfg := writeApplePhotosConfig(t, srv.URL)

	var out bytes.Buffer
	if got := runApplePhotosSync([]string{"-config", cfg, "-library", lib, "-dry-run", "-live-photos=false"}, &out); got != 0 {
		t.Fatalf("applephotos-sync -live-photos=false = %d, want 0 (output %q)", got, out.String())
	}
	if checks, posts, _ := fake.counts(); checks != 2 || posts != 0 {
		t.Errorf("checks = %d, posts = %d; want only the edit's 2 check-content calls and no POST", checks, posts)
	}
	if strings.Contains(out.String(), "live photo(s)") {
		t.Errorf("summary = %q, want no Live Photo counts with -live-photos=false", out.String())
	}
	if !strings.Contains(out.String(), "live photo pairing skipped (-live-photos=false)") {
		t.Errorf("summary = %q, want it to say the pairing was skipped", out.String())
	}

	// Without -dry-run, -live-photos=false posts only the edit edge.
	fake2 := &fakePhotosServer{}
	srv2 := httptest.NewServer(fake2.handler(t))
	defer srv2.Close()
	out.Reset()
	if got := runApplePhotosSync([]string{"-config", writeApplePhotosConfig(t, srv2.URL), "-library", lib, "-live-photos=false"}, &out); got != 0 {
		t.Fatalf("applephotos-sync -live-photos=false = %d, want 0 (output %q)", got, out.String())
	}
	if _, posts, _ := fake2.counts(); posts != 1 {
		t.Errorf("posts = %d, want only the edit edge", posts)
	}
}

// The tray builds a new applephotos.Syncer per pass, so the digests have to
// live on applePhotosSyncer. Content swapped behind an unchanged size and
// mtime shows whether the second pass read the files again.
func TestApplePhotosSyncerKeepsHashesBetweenPasses(t *testing.T) {
	var mu sync.Mutex
	var hashes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hash := r.URL.Query().Get("fullHash")
		mu.Lock()
		hashes = append(hashes, hash)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(branchdam.ContentCheckResult{Found: true, NodeUUID: "node-" + hash})
	}))
	defer srv.Close()
	lib := createTestPhotosLibrary(t)
	s := &applePhotosSyncer{
		client:      branchdam.New(srv.URL, "0123456789abcdef0123456789abcdef"),
		libraryPath: lib,
		dryRun:      true,
		timeout:     time.Minute,
	}
	for pass := 1; pass <= 2; pass++ {
		if sum, err := s.Sync(context.Background()); err != nil || sum.Emitted != 1 {
			t.Fatalf("pass %d: summary = %+v, err = %v; want one edge", pass, sum, err)
		}
		original := filepath.Join(lib, "originals", "A", testPhotoUUID+".jpeg")
		info, err := os.Stat(original)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(original, []byte("ORIGINAL"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(original, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hashes) != 4 || hashes[2] != hashes[0] || hashes[3] != hashes[1] {
		t.Errorf("fullHash queries = %v, want the second pass to repeat the first", hashes)
	}
}
