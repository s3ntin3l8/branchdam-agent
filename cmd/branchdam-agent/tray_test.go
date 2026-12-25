package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/agentlog"
	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

var stubTrayRunCalls atomic.Int32

func TestWriteStartOnLoginWarningEscapesLineBreaks(t *testing.T) {
	var stderr bytes.Buffer
	writeStartOnLoginWarning(&stderr, errors.New("registration failed\r\nforged entry"))

	got := stderr.String()
	if strings.Count(got, "\n") != 1 {
		t.Errorf("stderr has %d physical lines, want 1: %q", strings.Count(got, "\n"), got)
	}
	if !strings.Contains(got, `"registration failed\r\nforged entry"`) {
		t.Errorf("stderr did not quote line breaks visibly: %q", got)
	}
}

// stubTrayDialog overrides trayDialogSetup for the duration of a test, so
// runTrayCmd's startup-error notification never re-execs the actual `go test` binary as
// `dialog ...` -- see trayDialogSetup's own doc comment for why that would
// be a problem. run defaults to one that fails every call (matching
// "no display available," the common CI case) when nil.
//
// Also redirects every env var agentlog.Path consults (XDG_STATE_HOME,
// HOME, LOCALAPPDATA) into this test's own t.TempDir(), since runTrayCmd
// now calls the real agentlog.Setup() unconditionally -- without this, a
// bare `go test ./...` would write real files under the actual
// developer's or CI runner's home/state directory, on whatever OS branch
// runtime.GOOS actually resolves to at test time.
func stubTrayDialog(t *testing.T, run dialogRunner) {
	t.Helper()
	if run == nil {
		run = func(_ context.Context, args ...string) (string, int, error) { return "", dialogExitFailed, nil }
	}
	orig := trayDialogSetup
	trayDialogSetup = func() (dialogRunner, string, error) {
		return run, "/fake/self/exe", nil
	}
	t.Cleanup(func() { trayDialogSetup = orig })

	origTrayRun := trayRun
	stubTrayRunCalls.Store(0)
	trayRun = func(
		context.Context,
		*tray.Runner,
		tray.SelfUpdater,
		tray.Settings,
		func(context.Context, string, string) bool,
		bool,
		func(context.Context, string) (string, error),
		func(context.Context, string, string),
	) (tray.Outcome, error) {
		stubTrayRunCalls.Add(1)
		return tray.Outcome{}, tray.ErrUnsupported
	}
	t.Cleanup(func() { trayRun = origTrayRun })

	logDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(logDir, "xdg-state"))
	t.Setenv("HOME", filepath.Join(logDir, "home"))
	t.Setenv("LOCALAPPDATA", filepath.Join(logDir, "localappdata"))
}

// TestRunTrayCommandWiringCrossPlatform exercises the full wiring path (config
// load, branchdam.New, ingest.Engine, tray.NewRunner, the status server
// starting) against a fixture config on every native CI platform. trayRun is
// stubbed to return tray.ErrUnsupported before the process-global GUI loop,
// so this also proves runTrayCmd doesn't hang or leak the status server's
// goroutine waiting for it. selfUpdate.enabled is
// explicitly false: selfUpdate.enabled now defaults to true (see
// internal/config.defaultConfig), and newSelfUpdateAgent's Run goroutine
// is fire-and-forget (joined via ctx cancellation, not a WaitGroup) -- a
// fixture that left it enabled would make this unit test perform a real
// network call to GitHub on every run.
func TestRunTrayCommandWiringCrossPlatform(t *testing.T) {
	stubTrayDialog(t, nil)

	dir := t.TempDir()
	archiveRoot := filepath.Join(dir, "archive")
	localRoot := filepath.Join(dir, "local")

	cfgPath := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"http://127.0.0.1:1\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + strconv.Quote(archiveRoot) + "\n" +
		"  localEditRoot: " + strconv.Quote(localRoot) + "\n" +
		"pathMappings:\n" +
		"  - workstationPath: " + strconv.Quote(archiveRoot) + "\n" +
		"    containerPath: \"/storage/archive\"\n" +
		"tray:\n" +
		"  statusAddr: \"127.0.0.1:0\"\n" +
		"selfUpdate:\n" +
		"  enabled: false\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	got := run([]string{"tray", "-config", cfgPath})
	if got != 1 {
		t.Errorf("run([tray]) = %d, want 1 (tray.ErrUnsupported on this platform)", got)
	}
	if stubTrayRunCalls.Load() != 1 {
		t.Fatalf("trayRun calls = %d, want 1; startup failed before reaching tray wiring", stubTrayRunCalls.Load())
	}
}

// TestRunTrayLogsAfterInit confirms that after runTrayCmd completes its
// full startup path, slog.Info writes land in the configured agent.log.
func TestRunTrayLogsAfterInit(t *testing.T) {
	origDefault := slog.Default()
	t.Cleanup(func() { slog.SetDefault(origDefault) })

	stubTrayDialog(t, nil)
	const marker = "post-init tray logger check"
	origTrayRun := trayRun
	trayRun = func(
		context.Context,
		*tray.Runner,
		tray.SelfUpdater,
		tray.Settings,
		func(context.Context, string, string) bool,
		bool,
		func(context.Context, string) (string, error),
		func(context.Context, string, string),
	) (tray.Outcome, error) {
		slog.Info(marker)
		return tray.Outcome{}, tray.ErrUnsupported
	}
	t.Cleanup(func() { trayRun = origTrayRun })

	dir := t.TempDir()
	archiveRoot := filepath.Join(dir, "archive")
	localRoot := filepath.Join(dir, "local")
	cfgPath := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"http://127.0.0.1:1\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + strconv.Quote(archiveRoot) + "\n" +
		"  localEditRoot: " + strconv.Quote(localRoot) + "\n" +
		"pathMappings:\n" +
		"  - workstationPath: " + strconv.Quote(archiveRoot) + "\n" +
		"    containerPath: \"/storage/archive\"\n" +
		"tray:\n" +
		"  statusAddr: \"127.0.0.1:0\"\n" +
		"selfUpdate:\n" +
		"  enabled: false\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	_ = run([]string{"tray", "-config", cfgPath})

	logPath, err := agentlog.Path()
	if err != nil {
		t.Fatalf("agentlog.Path: %v", err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log file %q: %v", logPath, err)
	}
	if !strings.Contains(string(data), "tray started") {
		t.Errorf("log file missing startup line; got:\n%s", data)
	}
	if !strings.Contains(string(data), marker) {
		t.Errorf("log file missing post-init marker %q; got:\n%s", marker, data)
	}
}

func TestRunTrayMissingAPIKey(t *testing.T) {
	stubTrayDialog(t, nil)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("agentId: test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := run([]string{"tray", "-config", cfgPath}); got != 1 {
		t.Errorf("run([tray]) with empty apiKey = %d, want 1", got)
	}
}

func TestRunTrayMissingIngestRoots(t *testing.T) {
	stubTrayDialog(t, nil)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := "server:\n  apiKey: \"0123456789abcdef0123456789abcdef\"\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := run([]string{"tray", "-config", cfgPath}); got != 1 {
		t.Errorf("run([tray]) with no ingest roots = %d, want 1", got)
	}
}

// TestRunTrayMissingPathMappings pins the gap Hermes review caught on this
// PR: ingest.archiveRoot/localEditRoot alone being non-empty isn't enough
// -- a tray with no pathMappings entry launches fine but fails the first
// real card with a confusing ErrNoPathMapping (internal/ingest/pathmap.go)
// deep inside ingest, not at startup. Must fail fast instead.
func TestRunTrayMissingPathMappings(t *testing.T) {
	stubTrayDialog(t, nil)

	dir := t.TempDir()
	archiveRoot := filepath.Join(dir, "archive")
	localRoot := filepath.Join(dir, "local")
	cfgPath := filepath.Join(dir, "config.yaml")
	content := "server:\n  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"ingest:\n  archiveRoot: " + strconv.Quote(archiveRoot) + "\n  localEditRoot: " + strconv.Quote(localRoot) + "\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := run([]string{"tray", "-config", cfgPath}); got != 1 {
		t.Errorf("run([tray]) with no pathMappings = %d, want 1", got)
	}
}

// TestRunTrayValidatePlaceholderIsFatal pins the same footgun preflight
// already guards against (PR1): an unset ${VAR} left as a literal
// placeholder in server.apiKey must fail the tray outright, not proceed to
// a confusing downstream auth failure.
func TestRunTrayValidatePlaceholderIsFatal(t *testing.T) {
	stubTrayDialog(t, nil)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := "server:\n  apiKey: \"${TEST_UNSET_VAR_XYZ}\"\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := run([]string{"tray", "-config", cfgPath}); got != 1 {
		t.Errorf("run([tray]) with an unexpanded placeholder = %d, want 1", got)
	}
}

// TestRunTrayMissingConfigFileWritesStarterConfig exercises the first-run
// path: when no config file exists, a starter config must land on disk
// and the tray must start in "not configured" mode (exit code 0 on
// supported platforms, or ErrUnsupported on Linux CI).
func TestRunTrayMissingConfigFileWritesStarterConfig(t *testing.T) {
	stubTrayDialog(t, nil)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	got := run([]string{"tray", "-config", cfgPath})
	// On Linux CI, tray returns ErrUnsupported (exit 1). On Windows/macOS,
	// it starts in "not configured" mode (exit 0). Both are acceptable.
	if got != 0 && got != 1 {
		t.Errorf("run([tray]) with missing config = %d, want 0 or 1", got)
	}

	if _, err := os.Stat(cfgPath); err != nil {
		t.Errorf("expected a starter config to be written to %s: %v", cfgPath, err)
	}
}

// TestRunTrayFirstRunWritesStarterConfig verifies that when no config file
// exists, a starter config is written with default/empty fields. The old
// bootstrap wizard (5 dialog prompts) has been replaced by an installer-driven
// flow: the installer writes a starter config, then the tray starts in
// "not configured" mode and the user configures through the Settings menu.
func TestRunTrayFirstRunWritesStarterConfig(t *testing.T) {
	stubTrayDialog(t, nil)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	// Exit 1 is expected here: on Linux, tray.Run hits ErrUnsupported.
	// What this test pins is that a starter config was written with
	// empty fields -- checked below, not the final exit code.
	_ = run([]string{"tray", "-config", cfgPath})

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load starter config: %v", err)
	}
	if cfg.Server.BaseURL != "" {
		t.Errorf("server.baseUrl = %q, want empty (configured via tray Settings)", cfg.Server.BaseURL)
	}
	if cfg.Server.APIKey != "" {
		t.Errorf("server.apiKey = %q, want empty (configured via tray Settings)", cfg.Server.APIKey)
	}
	if cfg.Ingest.ArchiveRoot != "" {
		t.Errorf("ingest.archiveRoot = %q, want empty (configured via tray Settings)", cfg.Ingest.ArchiveRoot)
	}
	if len(cfg.PathMappings) != 0 {
		t.Errorf("pathMappings = %+v, want empty (configured via tray Settings)", cfg.PathMappings)
	}
}

func TestRunTraySyncsNamingTemplateAtStartup(t *testing.T) {
	stubTrayDialog(t, nil)

	var handshakeCalled int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/agent/handshake" {
			atomic.AddInt32(&handshakeCalled, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"ok": true,
				"serverVersion": "0.12.0",
				"serverTimeUnix": 1756470000,
				"namingTemplate": "{yyyy}/{camera_model}/{original_name}"
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	dir := t.TempDir()
	archiveRoot := filepath.Join(dir, "archive")
	localRoot := filepath.Join(dir, "local")

	cfgPath := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"" + srv.URL + "\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + strconv.Quote(archiveRoot) + "\n" +
		"  localEditRoot: " + strconv.Quote(localRoot) + "\n" +
		"  pathTemplate: \"{original_name}\"\n" +
		"pathMappings:\n" +
		"  - workstationPath: " + strconv.Quote(archiveRoot) + "\n" +
		"    containerPath: \"/storage/archive\"\n" +
		"tray:\n" +
		"  statusAddr: \"127.0.0.1:0\"\n" +
		"selfUpdate:\n" +
		"  enabled: false\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	got := run([]string{"tray", "-config", cfgPath})
	if got != 1 {
		t.Errorf("run([tray]) = %d, want 1 (tray.ErrUnsupported on this platform)", got)
	}
	if atomic.LoadInt32(&handshakeCalled) != 1 {
		t.Errorf("handshakeCalled = %d, want 1", handshakeCalled)
	}
}

// TestRunTrayHandshakesAtFreshInstallStartupDespiteIncompleteConfig pins
// the chicken-and-egg deadlock a /code-review pass found on this PR: the
// config here has server.baseUrl/apiKey/ingest roots set but an empty
// pathMappings -- exactly the shape the NSIS installer's starter config
// writes on a fresh install. Before the fix, missingFields (including a
// pathMappings check) was computed BEFORE the handshake ran, which set
// configIncomplete=true and skipped the handshake entirely (gated on
// !configIncomplete). This asserts the handshake still runs on a fresh
// install despite the incomplete config -- pathMappings itself is never
// server-populated (issue #234: HandshakeResponse has no such field,
// since the server never sends one) and so must remain whatever
// config.yaml already had.
func TestRunTrayHandshakesAtFreshInstallStartupDespiteIncompleteConfig(t *testing.T) {
	stubTrayDialog(t, nil)

	var handshakeCalled int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/agent/handshake" {
			atomic.AddInt32(&handshakeCalled, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"ok": true,
				"serverVersion": "0.12.0",
				"serverTimeUnix": 1756470000,
				"namingTemplate": "{yyyy}/{camera_model}/{original_name}"
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	dir := t.TempDir()
	archiveRoot := filepath.Join(dir, "archive")
	localRoot := filepath.Join(dir, "local")

	cfgPath := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"" + srv.URL + "\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"pathMappings: []\n" +
		"ingest:\n" +
		"  archiveRoot: " + strconv.Quote(archiveRoot) + "\n" +
		"  localEditRoot: " + strconv.Quote(localRoot) + "\n" +
		"tray:\n" +
		"  statusAddr: \"127.0.0.1:0\"\n" +
		"selfUpdate:\n" +
		"  enabled: false\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	_ = run([]string{"tray", "-config", cfgPath})

	if atomic.LoadInt32(&handshakeCalled) != 1 {
		t.Fatalf("handshakeCalled = %d, want 1 -- the handshake must run on a fresh install even though pathMappings starts empty", handshakeCalled)
	}

	onDisk, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(onDisk.PathMappings) != 0 {
		t.Errorf("expected pathMappings to remain empty -- the server never populates it, got %+v", onDisk.PathMappings)
	}
}

func TestRunTrayHandshakeUnreachableContinuesStartup(t *testing.T) {
	stubTrayDialog(t, nil)

	dir := t.TempDir()
	archiveRoot := filepath.Join(dir, "archive")
	localRoot := filepath.Join(dir, "local")

	cfgPath := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"http://127.0.0.1:1\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + strconv.Quote(archiveRoot) + "\n" +
		"  localEditRoot: " + strconv.Quote(localRoot) + "\n" +
		"  pathTemplate: \"{original_name}\"\n" +
		"pathMappings:\n" +
		"  - workstationPath: " + strconv.Quote(archiveRoot) + "\n" +
		"    containerPath: \"/storage/archive\"\n" +
		"tray:\n" +
		"  statusAddr: \"127.0.0.1:0\"\n" +
		"selfUpdate:\n" +
		"  enabled: false\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	got := run([]string{"tray", "-config", cfgPath})
	if got != 1 {
		t.Errorf("run([tray]) = %d, want 1 (tray.ErrUnsupported on this platform)", got)
	}
}

func TestRunTrayMissingOfflineTier0ContainerRoot(t *testing.T) {
	var messages []string
	stubTrayDialog(t, func(_ context.Context, args ...string) (string, int, error) {
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "-message" {
				messages = append(messages, args[i+1])
			}
		}
		return "", dialogExitFailed, nil
	})

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: test-agent\n" +
		"ingest:\n" +
		"  archiveRoot: " + strconv.Quote(filepath.Join(dir, "archive")) + "\n" +
		"  localEditRoot: " + strconv.Quote(filepath.Join(dir, "local")) + "\n" +
		"  cardRoots: [\"/media/card\"]\n" +
		"offline:\n" +
		"  queueDbPath: " + strconv.Quote(filepath.Join(dir, "queue.db")) + "\n" +
		"pathMappings:\n" +
		"  - workstationPath: " + strconv.Quote(filepath.Join(dir, "archive")) + "\n" +
		"    containerPath: /storage/archive\n" +
		"tray:\n" +
		"  statusAddr: \"127.0.0.1:0\"\n" +
		"selfUpdate:\n" +
		"  enabled: false\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := run([]string{"tray", "-config", cfgPath}); got != 1 {
		t.Fatalf("run([tray]) = %d, want 1", got)
	}
	found := false
	for _, message := range messages {
		if strings.Contains(message, "offline.tier0ContainerRoot must be set") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("startup dialog messages = %v, want missing tier0 container root", messages)
	}
}

// TestRunTrayUploadModeDefaultQueueWithoutTier0Starts: upload mode with no
// offline section at all gets the default queue (<config dir>/queue.db,
// created on start) and needs no tier0ContainerRoot.
func TestRunTrayUploadModeDefaultQueueWithoutTier0Starts(t *testing.T) {
	var messages []string
	stubTrayDialog(t, func(_ context.Context, args ...string) (string, int, error) {
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "-message" {
				messages = append(messages, args[i+1])
			}
		}
		return "", dialogExitFailed, nil
	})
	defaultQueue, err := config.DefaultQueueDBPath()
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(defaultQueue)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"http://127.0.0.1:1\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: test-agent\n" +
		"ingest:\n" +
		"  uploadStream: true\n" +
		"  localEditRoot: " + strconv.Quote(filepath.Join(dir, "local")) + "\n" +
		"tray:\n" +
		"  statusAddr: \"127.0.0.1:0\"\n" +
		"selfUpdate:\n" +
		"  enabled: false\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	_ = run([]string{"tray", "-config", cfgPath})
	for _, message := range messages {
		if strings.Contains(message, "tier0ContainerRoot") {
			t.Fatalf("startup refused: %q", message)
		}
	}
	if _, err := os.Stat(defaultQueue); err != nil {
		t.Errorf("default queue %s not opened: %v", defaultQueue, err)
	}
}

func TestProbeArchiveLocal(t *testing.T) {
	dir := t.TempDir()
	archiveDir := filepath.Join(dir, "archive")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if ok, _ := probeArchive(context.Background(), archiveDir, nil, false); !ok {
		t.Errorf("probeArchive(%q) = false, want true for existing directory", archiveDir)
	}

	missingDir := filepath.Join(dir, "nonexistent")
	if ok, _ := probeArchive(context.Background(), missingDir, nil, false); ok {
		t.Errorf("probeArchive(%q) = true, want false for missing directory", missingDir)
	}

	if ok, _ := probeArchive(context.Background(), "", nil, false); ok {
		t.Error("probeArchive(\"\") = true, want false for empty archiveRoot")
	}
}

func TestProbeArchiveUploadStream(t *testing.T) {
	srvOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/agent/hello" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"version":"test"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srvOK.Close()
	if ok, _ := probeArchive(context.Background(), "", branchdam.New(srvOK.URL, "0123456789abcdef0123456789abcdef"), true); !ok {
		t.Errorf("probeArchive with authenticated hello 200 returned false, want true")
	}

	srvErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srvErr.Close()
	if ok, _ := probeArchive(context.Background(), "", branchdam.New(srvErr.URL, "0123456789abcdef0123456789abcdef"), true); ok {
		t.Errorf("probeArchive with hello 500 returned true, want false")
	}

	srv401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid or missing X-API-Key", http.StatusUnauthorized)
	}))
	defer srv401.Close()
	if ok, _ := probeArchive(context.Background(), "", branchdam.New(srv401.URL, "0123456789abcdef0123456789abcdef"), true); !ok { // pragma: allowlist secret
		t.Errorf("probeArchive with hello 401 returned false, want true (a refusal is not an unreachable server)")
	}

	if ok, _ := probeArchive(context.Background(), "", nil, true); ok {
		t.Error("probeArchive with nil client returned true, want false")
	}

	srvClosed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := srvClosed.URL
	srvClosed.Close()
	if ok, _ := probeArchive(context.Background(), "", branchdam.New(closedURL, "0123456789abcdef0123456789abcdef"), true); ok {
		t.Error("probeArchive with closed server returned true, want false")
	}

	srvMoved := httptest.NewServer(http.RedirectHandler("https://moved.example/", http.StatusMovedPermanently))
	defer srvMoved.Close()
	moved := branchdam.New(srvMoved.URL, "0123456789abcdef0123456789abcdef") // pragma: allowlist secret
	if ok, hold := probeArchive(context.Background(), "", moved, true); ok || hold != ingest.HoldRedirected {
		t.Errorf("probeArchive with a redirect = (%v, %q), want (false, redirected)", ok, hold)
	}
	if _, err := (&helloProbe{client: moved}).Probe(context.Background()); !errors.Is(err, tray.ErrProbeRedirected) {
		t.Errorf("Probe err = %v, want tray.ErrProbeRedirected", err)
	}
}

func TestEnsureCardRootsDefaultFor(t *testing.T) {
	tests := []struct {
		name       string
		goos       string
		yaml       string
		wantChange bool
		wantRoots  []string
		wantMarker bool
	}{
		{
			name:       "darwin empty list",
			goos:       "darwin",
			yaml:       "agentId: test\ningest:\n  cardRoots: []\n",
			wantChange: true,
			wantRoots:  []string{"/Volumes"},
			wantMarker: true,
		},
		{
			name:       "darwin absent key",
			goos:       "darwin",
			yaml:       "agentId: test\ningest:\n  localEditRoot: /tmp/edit\n",
			wantChange: true,
			wantRoots:  []string{"/Volumes"},
			wantMarker: true,
		},
		{
			name:       "darwin absent ingest section",
			goos:       "darwin",
			yaml:       "agentId: test\n",
			wantChange: true,
			wantRoots:  []string{"/Volumes"},
			wantMarker: true,
		},
		{
			name:       "darwin non-empty list untouched",
			goos:       "darwin",
			yaml:       "agentId: test\ningest:\n  cardRoots:\n    - /Users/alice/Cards\n",
			wantChange: false,
			wantRoots:  []string{"/Users/alice/Cards"},
			wantMarker: true,
		},
		{
			name:       "windows empty list untouched",
			goos:       "windows",
			yaml:       "agentId: test\ningest:\n  cardRoots: []\n",
			wantChange: false,
			wantRoots:  nil,
			wantMarker: false,
		},
		{
			name:       "windows absent key untouched",
			goos:       "windows",
			yaml:       "agentId: test\n",
			wantChange: false,
			wantRoots:  nil,
			wantMarker: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(cfgPath, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}

			gotChange := ensureCardRootsDefaultFor(cfgPath, tc.goos)
			if gotChange != tc.wantChange {
				t.Errorf("ensureCardRootsDefaultFor() = %v, want %v", gotChange, tc.wantChange)
			}

			cfg, err := config.LoadUnexpanded(cfgPath)
			if err != nil {
				t.Fatalf("LoadUnexpanded: %v", err)
			}
			if !slices.Equal(cfg.Ingest.CardRoots, tc.wantRoots) {
				t.Errorf("cardRoots = %q, want %q", cfg.Ingest.CardRoots, tc.wantRoots)
			}

			markerPath := filepath.Join(dir, cardRootsBackfillMarker)
			_, statErr := os.Stat(markerPath)
			if tc.wantMarker && statErr != nil {
				t.Errorf("expected marker file at %s: %v", markerPath, statErr)
			}
			if !tc.wantMarker && !os.IsNotExist(statErr) {
				t.Errorf("expected no marker file at %s, stat err = %v", markerPath, statErr)
			}
		})
	}
}

func TestEnsureCardRootsDefaultMarkerPreventsRefill(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("agentId: test\ningest:\n  cardRoots: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if !ensureCardRootsDefaultFor(cfgPath, "darwin") {
		t.Fatal("first backfill did not report change")
	}

	// Simulate the user later clearing cardRoots in Settings.
	if err := config.Patch(cfgPath, map[string]any{"ingest.cardRoots": []string{}}); err != nil {
		t.Fatalf("Patch empty cardRoots: %v", err)
	}

	if ensureCardRootsDefaultFor(cfgPath, "darwin") {
		t.Fatal("second run should not report change once marker exists")
	}

	cfg, err := config.LoadUnexpanded(cfgPath)
	if err != nil {
		t.Fatalf("LoadUnexpanded: %v", err)
	}
	if len(cfg.Ingest.CardRoots) != 0 {
		t.Errorf("cardRoots = %q, want empty after marker exists", cfg.Ingest.CardRoots)
	}
}

func TestEnsureCardRootsDefaultPreservesCommentsAndKeys(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	const initial = "# Top-level config comment\n" +
		"agentId: my-mac # inline agent comment\n" +
		"server:\n" +
		"  baseUrl: https://dam.example.com\n" +
		"  apiKey: ${BRANCHDAM_API_KEY}\n" +
		"ingest:\n" +
		"  # Existing cardRoots comment\n" +
		"  cardRoots: []\n" +
		"  localEditRoot: /Users/alice/Edit\n"
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	if !ensureCardRootsDefaultFor(cfgPath, "darwin") {
		t.Fatal("expected backfill to modify config")
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	for _, wantSubstr := range []string{
		"# Top-level config comment",
		"# inline agent comment",
		"# Existing cardRoots comment",
		"${BRANCHDAM_API_KEY}",
		"baseUrl: https://dam.example.com",
		"localEditRoot: /Users/alice/Edit",
	} {
		if !strings.Contains(got, wantSubstr) {
			t.Errorf("patched config missing %q:\n%s", wantSubstr, got)
		}
	}

	cfg, err := config.LoadUnexpanded(cfgPath)
	if err != nil {
		t.Fatalf("LoadUnexpanded: %v", err)
	}
	if !slices.Equal(cfg.Ingest.CardRoots, []string{"/Volumes"}) {
		t.Errorf("cardRoots = %q, want [/Volumes]", cfg.Ingest.CardRoots)
	}
}

func TestRunTrayCardRootsBackfillNotifiesAndIgnoresErrors(t *testing.T) {
	writeBaseConfig := func(t *testing.T, dir string) string {
		t.Helper()
		archiveRoot := filepath.Join(dir, "archive")
		localRoot := filepath.Join(dir, "local")
		cfgPath := filepath.Join(dir, "config.yaml")
		content := "" +
			"server:\n" +
			"  baseUrl: \"http://127.0.0.1:1\"\n" +
			"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
			"agentId: \"test-agent\"\n" +
			"ingest:\n" +
			"  cardRoots: []\n" +
			"  archiveRoot: " + strconv.Quote(archiveRoot) + "\n" +
			"  localEditRoot: " + strconv.Quote(localRoot) + "\n" +
			"pathMappings:\n" +
			"  - workstationPath: " + strconv.Quote(archiveRoot) + "\n" +
			"    containerPath: \"/storage/archive\"\n" +
			"tray:\n" +
			"  statusAddr: \"127.0.0.1:0\"\n" +
			"selfUpdate:\n" +
			"  enabled: false\n"
		if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return cfgPath
	}

	t.Run("darwin backfills and notifies", func(t *testing.T) {
		notified := make(chan struct{})
		var notifyOnce sync.Once
		var notifyTitle, notifyMsg string
		stubTrayDialog(t, func(_ context.Context, args ...string) (string, int, error) {
			if slices.Contains(args, "notify") {
				for i := 0; i+1 < len(args); i++ {
					if args[i] == "-title" {
						notifyTitle = args[i+1]
					}
					if args[i] == "-message" {
						notifyMsg = args[i+1]
					}
				}
				notifyOnce.Do(func() { close(notified) })
			}
			return "", dialogExitOK, nil
		})
		origGOOS := trayGOOS
		trayGOOS = "darwin"
		t.Cleanup(func() { trayGOOS = origGOOS })

		dir := t.TempDir()
		cfgPath := writeBaseConfig(t, dir)

		_ = run([]string{"tray", "-config", cfgPath})
		if stubTrayRunCalls.Load() != 1 {
			t.Fatalf("trayRun calls = %d, want 1", stubTrayRunCalls.Load())
		}

		select {
		case <-notified:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for backfill notification")
		}

		cfg, err := config.LoadUnexpanded(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(cfg.Ingest.CardRoots, []string{"/Volumes"}) {
			t.Errorf("cardRoots = %q, want [/Volumes]", cfg.Ingest.CardRoots)
		}
		if _, err := os.Stat(filepath.Join(dir, cardRootsBackfillMarker)); err != nil {
			t.Errorf("expected marker file: %v", err)
		}
		if notifyTitle == "" || !strings.Contains(notifyMsg, "/Volumes") || !strings.Contains(notifyMsg, "Card mount folders") {
			t.Errorf("unexpected notification: title=%q msg=%q", notifyTitle, notifyMsg)
		}
	})

	t.Run("failed patch does not stop tray from starting", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0555 does not prevent file creation on Windows or as root")
		}
		var notifyCalls atomic.Int32
		stubTrayDialog(t, func(_ context.Context, args ...string) (string, int, error) {
			if slices.Contains(args, "notify") {
				notifyCalls.Add(1)
			}
			return "", dialogExitOK, nil
		})
		origGOOS := trayGOOS
		trayGOOS = "darwin"
		t.Cleanup(func() { trayGOOS = origGOOS })

		dir := t.TempDir()
		cfgPath := writeBaseConfig(t, dir)
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

		_ = run([]string{"tray", "-config", cfgPath})
		if stubTrayRunCalls.Load() != 1 {
			t.Fatalf("trayRun calls = %d, want 1; failed patch blocked tray startup", stubTrayRunCalls.Load())
		}
		if notifyCalls.Load() != 0 {
			t.Errorf("notifyCalls = %d, want 0 when patch failed", notifyCalls.Load())
		}
	})

	t.Run("failed marker write does not stop tray from starting", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0555 does not prevent file creation on Windows or as root")
		}
		notified := make(chan struct{})
		var notifyOnce sync.Once
		var notifyCalls atomic.Int32
		stubTrayDialog(t, func(_ context.Context, args ...string) (string, int, error) {
			if slices.Contains(args, "notify") {
				notifyCalls.Add(1)
				notifyOnce.Do(func() { close(notified) })
			}
			return "", dialogExitOK, nil
		})
		origGOOS := trayGOOS
		trayGOOS = "darwin"
		t.Cleanup(func() { trayGOOS = origGOOS })

		targetDir := t.TempDir()
		targetCfg := writeBaseConfig(t, targetDir)

		linkDir := t.TempDir()
		linkCfg := filepath.Join(linkDir, "config.yaml")
		if err := os.Symlink(targetCfg, linkCfg); err != nil {
			t.Fatal(err)
		}
		// Make linkDir read-only so config.Patch succeeds on targetDir/config.yaml
		// while writing the marker in linkDir fails.
		if err := os.Chmod(linkDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(linkDir, 0o755) })

		_ = run([]string{"tray", "-config", linkCfg})
		if stubTrayRunCalls.Load() != 1 {
			t.Fatalf("trayRun calls = %d, want 1; failed marker write blocked tray startup", stubTrayRunCalls.Load())
		}
		select {
		case <-notified:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for backfill notification")
		}
		cfg, err := config.LoadUnexpanded(targetCfg)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(cfg.Ingest.CardRoots, []string{"/Volumes"}) {
			t.Errorf("cardRoots = %q, want [/Volumes]", cfg.Ingest.CardRoots)
		}
		if notifyCalls.Load() != 1 {
			t.Errorf("notifyCalls = %d, want 1 when patch succeeded", notifyCalls.Load())
		}
	})
}
