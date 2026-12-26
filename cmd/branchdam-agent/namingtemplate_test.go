package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// templateServer answers handshakes with template while up, else 503.
func templateServer(t *testing.T, up *atomic.Bool, template string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !up.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"namingTemplate":"`+template+`"}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDrainHandshakeAppliesTemplateAndReloadKeepsIt(t *testing.T) {
	const tpl = "{yyyy}/server/{original_name}"
	var up atomic.Bool
	srv := templateServer(t, &up, tpl)

	path, _, runner := settingsTestFixture(t)
	editConfigFile(t, path, "http://localhost:8080", srv.URL)
	dir := filepath.Dir(path)
	archive, local, card := filepath.Join(dir, "archive"), filepath.Join(dir, "local"), t.TempDir()
	for _, d := range []string{archive, local} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(card, "IMG_0001.JPG"), []byte("frame"), 0o644); err != nil {
		t.Fatal(err)
	}
	editConfigFile(t, path, "tray:\n", "pathMappings:\n  - workstationPath: "+yamlQuote(archive)+"\n    containerPath: /storage/archive\ntray:\n")
	s := newConfigSettings(path, loadTestConfig(t, path), runner)

	// Started with the server down: the built-in default.
	if err := s.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if got := s.currentConfig().Ingest.PathTemplate; got != "" {
		t.Fatalf("PathTemplate = %q before any handshake, want empty", got)
	}

	store, err := queue.Open(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	d := &queueDrainer{
		client: branchdam.New(srv.URL, "test-key"), store: store, agentID: "test-agent",
		onNamingTemplate: s.templateSink(srv.URL),
	}
	up.Store(true)
	if _, err := d.Drain(context.Background()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if got := s.currentConfig().Ingest.PathTemplate; got != tpl {
		t.Fatalf("PathTemplate = %q after drain, want %q", got, tpl)
	}

	if sum := runner.TriggerIngest(context.Background(), card); sum.Err != nil {
		t.Fatalf("ingest: %v", sum.Err)
	}
	year := time.Now().Format("2006")
	if _, err := os.Stat(filepath.Join(local, year, "server", "IMG_0001.JPG")); err != nil {
		t.Errorf("ingest after drain did not use the server's template: %v", err)
	}

	up.Store(false)
	if err := s.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if got := s.currentConfig().Ingest.PathTemplate; got != tpl {
		t.Errorf("PathTemplate = %q after a reload with the server down, want %q", got, tpl)
	}
}

func TestStoredNamingTemplateIsBoundToItsServer(t *testing.T) {
	rememberNamingTemplate("http://one.example/", "{yyyy}/{original_name}")
	if got := storedNamingTemplate("http://one.example"); got != "{yyyy}/{original_name}" {
		t.Errorf("same server: %q", got)
	}
	if got := storedNamingTemplate("http://two.example"); got != "" {
		t.Errorf("other server: %q, want empty", got)
	}
	rememberNamingTemplate("http://one.example", "")
	if got := storedNamingTemplate("http://one.example"); got != "" {
		t.Errorf("after the server sent none: %q, want empty", got)
	}
}

func loadTestConfig(t *testing.T, path string) config.Config {
	t.Helper()
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestRunIngestKeepsTheServersNamingTemplate: a headless ingest records the
// template its handshake got and uses it again when the handshake fails.
func TestRunIngestKeepsTheServersNamingTemplate(t *testing.T) {
	const tpl = "{yyyy}/headless/{original_name}"
	var up atomic.Bool
	up.Store(true)
	srv := templateServer(t, &up, tpl)

	dir := t.TempDir()
	local, archive := filepath.Join(dir, "local"), filepath.Join(dir, "archive")
	if err := os.MkdirAll(archive, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := "agentId: test-agent\nserver:\n  baseUrl: " + srv.URL + "\n  apiKey: test-key\n" +
		"ingest:\n  uploadStream: false\n  localEditRoot: " + yamlQuote(local) + "\n  archiveRoot: " + yamlQuote(archive) + "\n" +
		"pathMappings:\n  - workstationPath: " + yamlQuote(archive) + "\n    containerPath: /storage/archive\n" +
		"offline:\n  queueDbPath: " + yamlQuote(filepath.Join(dir, "queue.db")) + "\n  tier0ContainerRoot: /storage/staging\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	// An empty card: only the handshake matters for what is stored.
	if code := runIngestCmd([]string{"-config", cfgPath, "-card", t.TempDir()}); code != 0 {
		t.Fatalf("ingest exit code %d", code)
	}
	if got := storedNamingTemplate(srv.URL); got != tpl {
		t.Fatalf("stored template = %q, want %q", got, tpl)
	}

	up.Store(false)
	card := t.TempDir()
	if err := os.WriteFile(filepath.Join(card, "IMG_0001.JPG"), []byte("frame"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Offline ingest: the handshake is the only call that needs the server.
	if code := runIngestCmd([]string{"-config", cfgPath, "-card", card, "-offline"}); code != 0 {
		t.Fatalf("offline ingest exit code %d", code)
	}
	year := time.Now().Format("2006")
	if _, err := os.Stat(filepath.Join(local, year, "headless", "IMG_0001.JPG")); err != nil {
		t.Errorf("ingest with the handshake failing did not use the stored template: %v", err)
	}
}

func TestQueueDrainCmdRecordsNamingTemplate(t *testing.T) {
	const tpl = "{yyyy}/drained/{original_name}"
	var up atomic.Bool
	up.Store(true)
	srv := templateServer(t, &up, tpl)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	writeFile(t, cfgPath, "server:\n  baseUrl: "+yamlQuote(srv.URL)+"\n  apiKey: test-key\nagentId: agent-01\noffline:\n  queueDbPath: "+yamlQuote(filepath.Join(dir, "queue.db"))+"\n")
	if code := runQueueDrainCmd([]string{"-config", cfgPath, "-timeout", "5s"}); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if got := storedNamingTemplate(srv.URL); got != tpl {
		t.Errorf("stored template = %q, want %q", got, tpl)
	}
}
