package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

func resortHashOf(content string) string {
	h := blake3.New()
	_, _ = h.Write([]byte(content))
	return fmt.Sprintf("%x", h.Sum(nil))
}

// resortServer answers check-content from answers (keyed by content); a
// failStatus > 0 makes every call fail with it.
func resortServer(t *testing.T, answers map[string]branchdam.ContentCheckResult, failStatus int) *httptest.Server {
	t.Helper()
	byHash := map[string]branchdam.ContentCheckResult{}
	for content, r := range answers {
		byHash[resortHashOf(content)] = r
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failStatus > 0 {
			http.Error(w, "nope", failStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(byHash[r.URL.Query().Get("fullHash")])
	}))
	t.Cleanup(srv.Close)
	return srv
}

type resortEnv struct {
	configPath string
	configDir  string
	editRoot   string
	queuePath  string
}

func newResortEnv(t *testing.T, srv *httptest.Server) resortEnv {
	t.Helper()
	dir := t.TempDir()
	e := resortEnv{configDir: dir, configPath: filepath.Join(dir, "config.yaml"), editRoot: filepath.Join(dir, "edit"), queuePath: filepath.Join(dir, "queue.db")}
	if err := os.MkdirAll(e.editRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	yaml := fmt.Sprintf("server:\n  baseUrl: %s\n  apiKey: test-key\ningest:\n  localEditRoot: %q\noffline:\n  queueDbPath: %q\n", srv.URL, e.editRoot, e.queuePath)
	if err := os.WriteFile(e.configPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e resortEnv) write(t *testing.T, rel, content string) string {
	t.Helper()
	p := filepath.Join(e.editRoot, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func (e resortEnv) plans(t *testing.T) []string {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(e.configDir, "resort-plan-*.json"))
	return m
}

func live(rel string) branchdam.ContentCheckResult {
	return branchdam.ContentCheckResult{Found: true, LifecycleState: "ACTIVE", RelativePath: rel}
}

func TestResortCmdPlanThenApply(t *testing.T) {
	srv := resortServer(t, map[string]branchdam.ContentCheckResult{
		"AAAA": live("2025/a.jpg"), "BBBB": live("2025/b.jpg"), "CCCC": live("2025/c.jpg"),
		"TTTT": {Trashed: true},
	}, 0)
	e := newResortEnv(t, srv)
	e.write(t, "old/a.jpg", "AAAA")
	e.write(t, "old/b.jpg", "BBBB")
	e.write(t, "old/c.jpg", "CCCC")
	e.write(t, "old/unknown.jpg", "UUUU")
	e.write(t, "old/trashed.jpg", "TTTT")

	if code := runResortCmd([]string{"-config", e.configPath, "-root", e.editRoot}); code != 0 {
		t.Fatalf("plan exit = %d", code)
	}
	plans := e.plans(t)
	if len(plans) != 1 {
		t.Fatalf("plans = %v", plans)
	}
	plan, err := ingest.ReadResortPlan(plans[0])
	if err != nil {
		t.Fatal(err)
	}
	if plan.Counts[ingest.ResortMove] != 3 || plan.Counts[ingest.ResortNotOnServer] != 1 || plan.Counts[ingest.ResortTrashedOnServer] != 1 {
		t.Fatalf("counts = %v", plan.Counts)
	}

	if code := runResortCmd([]string{"-config", e.configPath, "-apply", plans[0]}); code != 0 {
		t.Fatalf("apply exit = %d", code)
	}
	for rel, content := range map[string]string{"2025/a.jpg": "AAAA", "2025/b.jpg": "BBBB", "2025/c.jpg": "CCCC", "old/unknown.jpg": "UUUU", "old/trashed.jpg": "TTTT"} {
		if b, err := os.ReadFile(filepath.Join(e.editRoot, filepath.FromSlash(rel))); err != nil || string(b) != content {
			t.Errorf("%s = %q, %v", rel, b, err)
		}
	}
	for _, gone := range []string{"old/a.jpg", "old/b.jpg", "old/c.jpg"} {
		if _, err := os.Lstat(filepath.Join(e.editRoot, gone)); err == nil {
			t.Errorf("%s still exists", gone)
		}
	}
	if m, _ := filepath.Glob(filepath.Join(e.configDir, "resort-result-*.json")); len(m) != 1 {
		t.Errorf("result files = %v", m)
	}
}

func TestResortCmdRefusesRootOutsideEditRoot(t *testing.T) {
	srv := resortServer(t, nil, 0)
	e := newResortEnv(t, srv)
	outside := t.TempDir()
	if code := runResortCmd([]string{"-config", e.configPath, "-root", outside}); code != 2 {
		t.Errorf("outside: exit = %d, want 2", code)
	}
	if err := os.Symlink(outside, filepath.Join(e.editRoot, "escape")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks unavailable")
		}
		t.Fatal(err)
	}
	if code := runResortCmd([]string{"-config", e.configPath, "-root", filepath.Join(e.editRoot, "escape")}); code != 2 {
		t.Errorf("symlink: exit = %d, want 2", code)
	}
	if len(e.plans(t)) != 0 {
		t.Error("a plan was written for a refused root")
	}
}

func TestResortCmdUsage(t *testing.T) {
	srv := resortServer(t, nil, 0)
	e := newResortEnv(t, srv)
	if code := runResortCmd([]string{"-config", e.configPath}); code != 2 {
		t.Errorf("no mode: exit = %d, want 2", code)
	}
	if code := runResortCmd([]string{"-config", e.configPath, "-root", e.editRoot, "-apply", "x.json"}); code != 2 {
		t.Errorf("both modes: exit = %d, want 2", code)
	}
}

func TestResortCmdSkipsPendingUploadRows(t *testing.T) {
	srv := resortServer(t, map[string]branchdam.ContentCheckResult{"AAAA": live("2025/a.jpg"), "BBBB": live("2025/b.jpg")}, 0)
	e := newResortEnv(t, srv)
	held := e.write(t, "old/held.jpg", "AAAA")
	e.write(t, "old/free.jpg", "BBBB")

	store, err := openQueueDB(e.queuePath)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(held)
	if err := store.InsertPending(context.Background(), queue.NewRecord{
		NodeUUID: "up-1", Kind: queue.KindMedia, Origin: queue.OriginUpload,
		SourcePath: "/card/held.jpg", LocalPath: held, FileName: "held.jpg", FileExt: "jpg",
		SizeBytes: info.Size(), MtimeUnix: info.ModTime().Unix(), FullHash: resortHashOf("AAAA"), FastHash: "fast",
		UploadName: "held.jpg", CaptureTimestamp: 1700000000, SourcePathHash: "h", LocalEditRoot: e.editRoot,
	}); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	var out bytes.Buffer
	cfg, _ := config.Load(e.configPath)
	if code := runResortPlan(context.Background(), &out, cfg, e.configDir, e.editRoot); code != 0 {
		t.Fatalf("plan exit = %d", code)
	}
	plan, err := ingest.ReadResortPlan(e.plans(t)[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 1 || !strings.HasSuffix(plan.Items[0].From, "free.jpg") {
		t.Errorf("items = %+v; the held upload must not be in the plan", plan.Items)
	}
}

func TestResortCmdServerErrorWritesNoPlan(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusNotFound, http.StatusTooManyRequests, http.StatusInternalServerError} {
		srv := resortServer(t, nil, status)
		e := newResortEnv(t, srv)
		e.write(t, "old/a.jpg", "AAAA")
		if code := runResortCmd([]string{"-config", e.configPath, "-root", e.editRoot}); code != 1 {
			t.Errorf("status %d: exit = %d, want 1", status, code)
		}
		if len(e.plans(t)) != 0 {
			t.Errorf("status %d: a plan file was written", status)
		}
	}
	// A dead server (transport error) too.
	srv := resortServer(t, nil, 0)
	e := newResortEnv(t, srv)
	e.write(t, "old/a.jpg", "AAAA")
	srv.Close()
	if code := runResortCmd([]string{"-config", e.configPath, "-root", e.editRoot}); code != 1 || len(e.plans(t)) != 0 {
		t.Errorf("transport error: exit = %d, plans = %v", code, e.plans(t))
	}
}

func TestResortApplyRelocatesQueueRows(t *testing.T) {
	srv := resortServer(t, map[string]branchdam.ContentCheckResult{"AAAA": live("2025/a.jpg")}, 0)
	e := newResortEnv(t, srv)
	old := e.write(t, "old/a.jpg", "AAAA")
	store, err := openQueueDB(e.queuePath)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(old)
	if err := store.InsertPending(context.Background(), queue.NewRecord{
		NodeUUID: "n-1", Kind: queue.KindMedia, Origin: queue.OriginOffline,
		SourcePath: "/card/a.jpg", LocalPath: old, FileName: "a.jpg", FileExt: "jpg",
		SizeBytes: info.Size(), MtimeUnix: info.ModTime().Unix(), FullHash: resortHashOf("AAAA"), FastHash: "fast",
		CaptureTimestamp: 1700000000, SourcePathHash: "h", LocalEditRoot: e.editRoot,
	}); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	if code := runResortCmd([]string{"-config", e.configPath, "-root", e.editRoot}); code != 0 {
		t.Fatalf("plan exit = %d", code)
	}
	if code := runResortCmd([]string{"-config", e.configPath, "-apply", e.plans(t)[0]}); code != 0 {
		t.Fatalf("apply exit = %d", code)
	}
	store, err = openQueueDB(e.queuePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	resolved, _ := filepath.EvalSymlinks(e.editRoot)
	// The row was inserted under the configured (unresolved) path, so it is
	// relocated under that form; the resolved form is relocated too.
	rec, ok, err := store.ByLocalPath(context.Background(), filepath.Join(e.editRoot, "2025", "a.jpg"))
	if !ok {
		rec, ok, err = store.ByLocalPath(context.Background(), filepath.Join(resolved, "2025", "a.jpg"))
	}
	if err != nil || !ok || rec.NodeUUID != "n-1" {
		t.Errorf("queue row not relocated: %+v ok=%v err=%v", rec, ok, err)
	}
}
