package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/hooks/resolve"
	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
	"github.com/s3ntin3l8/branchdam-agent/internal/resolvehook"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

func TestConfigSettingsReloadDetectsRestartRequiredStatusAddr(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	// Hand-edit statusAddr directly (bypassing SetBool/SetInt/SetString
	// entirely -- there is no menu path for this field on purpose, see
	// Runner.Reconfigure's doc comment) and reload.
	editConfigFile(t, path, "127.0.0.1:38080", "127.0.0.1:9999")

	if err := s.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if !s.Snapshot().RestartRequired {
		t.Error("expected RestartRequired=true after tray.statusAddr changed via hand-edit")
	}
}

func TestConfigSettingsReloadRejectsMissingOfflineTier0ContainerRoot(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	editConfigFile(t, path, "tray:\n", "offline:\n  queueDbPath: "+yamlQuote(filepath.Join(t.TempDir(), "queue.db"))+"\n  tier0ContainerRoot: /storage\ntray:\n")
	editConfigFile(t, path, "  tier0ContainerRoot: /storage", "  tier0ContainerRoot: ")
	s := newConfigSettings(path, cfg, runner)

	if err := s.Reload(); err == nil {
		t.Fatal("expected Reload to reject an offline queue with an empty tier0ContainerRoot")
	}
}

// TestConfigSettingsReloadUploadModeQueueNeedsNoTier0: Tier-0 is NAS
// mode's offline-ingest prerequisite; upload mode with a queue reloads
// without it.
func TestConfigSettingsReloadUploadModeQueueNeedsNoTier0(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	editConfigFile(t, path, "ingest:\n", "ingest:\n  uploadStream: true\n")
	editConfigFile(t, path, "tray:\n", "offline:\n  queueDbPath: "+yamlQuote(filepath.Join(t.TempDir(), "queue.db"))+"\ntray:\n")
	s := newConfigSettings(path, cfg, runner)

	if err := s.Reload(); err != nil {
		t.Fatalf("Reload: %v, want upload mode with a queue and no tier0ContainerRoot accepted", err)
	}
}

func TestConfigSettingsReloadCardRootsDoesNotRequireRestart(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	editConfigFile(t, path, "cardRoots:\n    - "+yamlQuote(cfg.Ingest.CardRoots[0]), "cardRoots:\n    - \"/a-different-path\"")

	if err := s.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if s.Snapshot().RestartRequired {
		t.Error("expected RestartRequired=false after ingest.cardRoots changed -- cardRoots is hot-reconfigurable")
	}
	if got := runner.WatchDirs(); len(got) != 1 || got[0] != "/a-different-path" {
		t.Errorf("runner.WatchDirs() = %v, want [/a-different-path]", got)
	}
}

func TestConfigSettingsReloadRefusesUnexpandedAPIKeyPlaceholder(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	editConfigFile(t, path, "0123456789abcdef0123456789abcdef", "${TEST_UNSET_VAR_XYZ}")

	if err := s.Reload(); err == nil {
		t.Fatal("expected Reload to refuse an unexpanded ${VAR} placeholder in server.apiKey")
	}
}

// TestConfigSettingsReloadRefusesNonServerPlaceholder is a regression test
// for the first Hermes-flagged bug on this PR: reload() used to only treat
// a server.*-prefixed Validate() problem as fatal (mirroring runTrayCmd's
// startup gate), silently hot-applying everything else -- including
// ingest.archiveRoot, a field this very menu edits via a folder-picker
// dialog. A hand-edit (or a dialog mistake bypassing validateStringChange
// some other way) leaving an unexpanded ${VAR} there must be rejected too.
func TestConfigSettingsReloadRefusesNonServerPlaceholder(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	editConfigFile(t, path, yamlQuote(cfg.Ingest.ArchiveRoot), yamlQuote("${TEST_UNSET_ARCHIVE_ROOT}"))

	if err := s.Reload(); err == nil {
		t.Fatal("expected Reload to refuse an unexpanded ${VAR} placeholder in ingest.archiveRoot, a non-server.* field")
	}
	if s.Snapshot().ArchiveRoot != cfg.Ingest.ArchiveRoot {
		t.Error("expected the in-memory config to keep its last-good value after a rejected reload")
	}
}

// TestConfigSettingsRestartRequiredClearsWhenReverted is a regression test
// for the second half of the restart-required diffing bug: RestartRequired
// must be re-derived from the fixed applied (startup config)
// baseline on every reload, not OR-accreted against the mutable previous
// snapshot -- otherwise once true it can never go back to false, even after
// an operator reverts a hand-edit back to the value this process actually
// has bound.
func TestConfigSettingsRestartRequiredClearsWhenReverted(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	editConfigFile(t, path, "127.0.0.1:38080", "127.0.0.1:9999")
	if err := s.Reload(); err != nil {
		t.Fatalf("Reload (changed): %v", err)
	}
	if !s.Snapshot().RestartRequired {
		t.Fatal("expected RestartRequired=true after tray.statusAddr changed via hand-edit")
	}

	editConfigFile(t, path, "127.0.0.1:9999", "127.0.0.1:38080")
	if err := s.Reload(); err != nil {
		t.Fatalf("Reload (reverted): %v", err)
	}
	if s.Snapshot().RestartRequired {
		t.Error("expected RestartRequired=false once tray.statusAddr is reverted back to what this process actually bound")
	}
}

// TestConfigSettingsReloadRebuildsQueueDrainerAfterServerURLChange is a
// regression test for a Hermes review finding: queueDrainer/queuePruner
// captured *branchdam.Client by value at construction, so a
// server.baseUrl (or apiKey) change applied through the Settings menu
// left the tray's drain/prune timers silently talking to the OLD server
// forever, even though the ingest engine itself picked up the new one via
// Runner.Reconfigure. reload() must rebuild the Drainer/Pruner too,
// whenever SetQueueStore has wired a queue.db handle.
func TestConfigSettingsReloadRebuildsQueueDrainerAfterServerURLChange(t *testing.T) {
	var hitOld, hitNew int32
	handshakeOK := func(hits *int32, version string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(hits, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"serverVersion":"` + version + `","serverTimeUnix":1,"pendingEventsCount":0}`))
		}
	}
	oldSrv := httptest.NewServer(handshakeOK(&hitOld, "old"))
	defer oldSrv.Close()
	newSrv := httptest.NewServer(handshakeOK(&hitNew, "new"))
	defer newSrv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	// pathMappings is required here (not just server/ingest roots) -- this
	// test is about the drainer rebuilding its client after a
	// server.baseUrl change (issue #57), and would otherwise trip the
	// finding-3 ConfigIncomplete gate on TriggerDrain added for the
	// installer's "not configured" mode.
	content := "" +
		"server:\n" +
		"  baseUrl: \"" + oldSrv.URL + "\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"pathMappings:\n" +
		"  - workstationPath: " + yamlQuote(filepath.Join(dir, "local")) + "\n" +
		"    containerPath: \"/container/local\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + yamlQuote(filepath.Join(dir, "archive")) + "\n" +
		"  localEditRoot: " + yamlQuote(filepath.Join(dir, "local")) + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	runner := tray.NewRunner(noopIngester{}, nil, cfg.Ingest.LocalEditRoot)
	queueStore := openTestQueueStore(t)

	s := newConfigSettings(path, cfg, runner)
	s.SetQueueStore(queueStore)
	runner.SetQueueDeps(
		&queueCountsReader{store: queueStore},
		&queueDrainer{client: branchdam.New(cfg.Server.BaseURL, cfg.Server.APIKey), store: queueStore, agentID: cfg.AgentID},
		nil,
	)

	if _, ran := runner.TriggerDrain(context.Background()); !ran {
		t.Fatal("expected the initial TriggerDrain to run")
	}
	if atomic.LoadInt32(&hitOld) != 1 {
		t.Fatalf("expected the initial drainer to hit the old server, hitOld=%d", hitOld)
	}

	if err := s.SetString("server.baseUrl", newSrv.URL); err != nil {
		t.Fatalf("SetString(server.baseUrl): %v", err)
	}
	// reload() itself performs a handshake against the new server to sync NamingTemplate (issue #86)
	if got := atomic.LoadInt32(&hitNew); got != 1 {
		t.Fatalf("expected 1 handshake to new server during reload, got %d", got)
	}

	if _, ran := runner.TriggerDrain(context.Background()); !ran {
		t.Fatal("expected the post-reload TriggerDrain to run")
	}
	if atomic.LoadInt32(&hitNew) != 2 {
		t.Errorf("expected the rebuilt drainer to hit the new server after a server.baseUrl change, hitNew=%d -- stale-client regression", atomic.LoadInt32(&hitNew))
	}
	if atomic.LoadInt32(&hitOld) != 1 {
		t.Errorf("expected old server not to be hit again, hitOld=%d", atomic.LoadInt32(&hitOld))
	}
}

func TestConfigSettingsReloadSyncsNamingTemplateFromServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"ok": true,
			"serverVersion": "0.12.0",
			"serverTimeUnix": 1756470000,
			"namingTemplate": "{yyyy}/{camera_model}/{original_name}"
		}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"" + srv.URL + "\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + yamlQuote(filepath.Join(dir, "archive")) + "\n" +
		"  localEditRoot: " + yamlQuote(filepath.Join(dir, "local")) + "\n" +
		"  pathTemplate: \"{original_name}\"\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	runner := tray.NewRunner(noopIngester{}, nil, cfg.Ingest.LocalEditRoot)
	s := newConfigSettings(path, cfg, runner)

	// Before reload, Snapshot reflects the initial config
	if s.Snapshot().NamingTemplate != "{original_name}" {
		t.Fatalf("initial NamingTemplate = %q, want {original_name}", s.Snapshot().NamingTemplate)
	}

	if err := s.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	// After reload, Snapshot reflects the server-synced template in memory
	want := "{yyyy}/{camera_model}/{original_name}"
	if got := s.Snapshot().NamingTemplate; got != want {
		t.Errorf("Snapshot NamingTemplate = %q, want %q", got, want)
	}

	// On disk, the config file is not modified
	onDisk, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if onDisk.Ingest.PathTemplate != "{original_name}" {
		t.Errorf("onDisk PathTemplate = %q, want {original_name}", onDisk.Ingest.PathTemplate)
	}
}

// TestConfigSettingsReloadIgnoresPathMappingsInHandshakeResponse pins
// issue #234's fix: the server's handshake response has no pathMappings
// concept (HandshakeResponse no longer declares the field), so a Reload()
// against a config with an empty pathMappings list must leave it empty and
// keep ConfigIncomplete true -- unlike NamingTemplate, pathMappings is
// never server-populated and must be set locally (config.yaml or the
// Settings window's structured editor).
func TestConfigSettingsReloadIgnoresPathMappingsInHandshakeResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"ok": true,
			"serverVersion": "0.12.0",
			"serverTimeUnix": 1756470000
		}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"" + srv.URL + "\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"pathMappings: []\n" +
		"ingest:\n" +
		"  archiveRoot: " + yamlQuote(filepath.Join(dir, "archive")) + "\n" +
		"  localEditRoot: " + yamlQuote(filepath.Join(dir, "local")) + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.PathMappings) != 0 {
		t.Fatalf("expected empty pathMappings before reload, got %v", cfg.PathMappings)
	}

	runner := tray.NewRunner(noopIngester{}, nil, cfg.Ingest.LocalEditRoot)
	s := newConfigSettings(path, cfg, runner)
	if err := s.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	if !runner.ConfigIncomplete() {
		t.Errorf("expected ConfigIncomplete=true since pathMappings is never server-populated, missing=%v", runner.Status(tray.UpdateStatus{}).MissingFields)
	}

	onDisk, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(onDisk.PathMappings) != 0 {
		t.Errorf("expected pathMappings to remain empty on disk, got %+v", onDisk.PathMappings)
	}
}

func TestConfigSettingsReloadHandshakeUnreachablePreservesConfigTemplate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"http://127.0.0.1:1\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + yamlQuote(filepath.Join(dir, "archive")) + "\n" +
		"  localEditRoot: " + yamlQuote(filepath.Join(dir, "local")) + "\n" +
		"  pathTemplate: \"{original_name}\"\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	runner := tray.NewRunner(noopIngester{}, nil, cfg.Ingest.LocalEditRoot)
	s := newConfigSettings(path, cfg, runner)

	if err := s.Reload(); err != nil {
		t.Fatalf("Reload should not fail when server is unreachable, got: %v", err)
	}

	if got := s.Snapshot().NamingTemplate; got != "{original_name}" {
		t.Errorf("Snapshot NamingTemplate = %q, want {original_name}", got)
	}
}

// TestConfigSettingsReloadRefreshesHookStateOnScriptsDirChange pins
// issue #154 / audit F-17: when the operator edits
// integrations.resolve.scriptsDir from the Settings menu, the cached
// HookState in Runner.hookState must be re-Detected against the new
// dir before the next /status render, so the "installed and up to date"
// line reflects ground truth rather than the prior periodic-poll
// snapshot. Also: the resolveHookInstaller's own scriptsDir must be
// updated, so a subsequent TriggerHookInstall targets the new dir
// rather than the startup-captured one.
//
// Setup: pre-seed Runner.hookState with the "/old" install, hand-edit
// config.yaml to point scriptsDir at "/new" (which has no install),
// Reload, then assert Status() reports the "/new" view (Dir="",
// Installed=false).
func TestConfigSettingsReloadRefreshesHookStateOnScriptsDirChange(t *testing.T) {
	dir := t.TempDir()
	oldDir := filepath.Join(dir, "old-scripts")
	newDir := filepath.Join(dir, "new-scripts")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Hand-write the real hook file at /old so resolvehook.Detect against
	// /old reports Installed=true. The file body must match
	// resolve.SourceSHA256 for UpToDate=true; any body yields
	// Installed=true and UpToDate=false, which is also fine for this
	// test -- only the Installed/UpToDate path matters.
	if err := os.WriteFile(filepath.Join(oldDir, "branchdam_render_hook.py"), []byte("# placeholder\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"http://localhost:8080\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + yamlQuote(filepath.Join(dir, "archive")) + "\n" +
		"  localEditRoot: " + yamlQuote(filepath.Join(dir, "local")) + "\n" +
		"integrations:\n" +
		"  resolve:\n" +
		"    scriptsDir: " + yamlQuote(oldDir) + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	runner := tray.NewRunner(noopIngester{}, nil, cfg.Ingest.LocalEditRoot)

	// Seed Runner.hookState the same way runTrayCmd does at startup --
	// against the OLD scriptsDir, with the real Detect result.
	resolveInstaller := &resolveHookInstaller{scriptsDir: cfg.Integrations.Resolve.ScriptsDir}
	runner.SetHookInstallers(map[tray.HookID]tray.HookInstaller{tray.HookResolve: resolveInstaller})
	oldDetect := resolvehook.Detect(resolveHookCandidateDirs(cfg.Integrations.Resolve.ScriptsDir), resolve.FileName, resolve.SourceSHA256)
	runner.SetHookState(tray.HookResolve, tray.HookState{
		At:        time.Now(),
		Dir:       oldDetect.Dir,
		Path:      oldDetect.Path,
		Installed: oldDetect.Installed,
		UpToDate:  oldDetect.UpToDate,
	})

	s := newConfigSettings(path, cfg, runner)
	s.SetResolveInstaller(resolveInstaller)

	// Sanity: the seeded state reflects /old, with Installed=true.
	preStatus := runner.Status(tray.UpdateStatus{})
	preHook, ok := preStatus.Hook(tray.HookResolve)
	if !ok || preHook.State == nil {
		t.Fatal("expected initial hook state to be seeded in Status()")
	}
	if preHook.State.Dir != oldDir {
		t.Fatalf("initial Dir = %q, want %q", preHook.State.Dir, oldDir)
	}
	if !preHook.State.Installed {
		t.Fatalf("initial Installed = false, want true (we wrote the file at %s)", oldDir)
	}

	// Hand-edit the config file to point scriptsDir at /new.
	editConfigFile(t, path, "scriptsDir: "+yamlQuote(oldDir), "scriptsDir: "+yamlQuote(newDir))

	if err := s.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	// Post-reload: the installer's scriptsDir must be /new, so a later
	// TriggerHookInstall would target the right directory.
	if got := resolveInstaller.scriptsDir; got != newDir {
		t.Errorf("installer.scriptsDir = %q, want %q (reload() must update the installer on a settings change)", got, newDir)
	}
	// Post-reload: the installer's candidateDirs() must reflect /new as
	// the single override entry -- pins the single-source-of-truth
	// refactor (PR #158 re-review, cosmetic suggestion): reload() reads
	// candidateDirs() off the installer after SetScriptsDir rather than
	// computing it in parallel. A future change that adds a normalization
	// step to scriptsDir handling must land in one place, not two.
	if got := resolveInstaller.candidateDirs(); !slices.Equal(got, []string{newDir}) {
		t.Errorf("installer.candidateDirs() = %v, want [%q] (the installer's getter is the single source of truth after SetScriptsDir)", got, newDir)
	}

	// Post-reload: Runner.hookState must reflect a fresh Detect against
	// /new. /new has no install, so we expect Installed=false. Without
	// the issue #154 fix, this would still report the /old install.
	postStatus := runner.Status(tray.UpdateStatus{})
	postHook, ok := postStatus.Hook(tray.HookResolve)
	if !ok || postHook.State == nil {
		t.Fatal("expected Runner.hookState to be set after reload")
	}
	if postHook.State.Dir != "" {
		t.Errorf("post-reload Dir = %q, want \"\" -- reload() must re-Detect against %q, not surface the prior %q cached snapshot", postHook.State.Dir, newDir, oldDir)
	}
	if postHook.State.Installed {
		t.Errorf("post-reload Installed = true, want false -- the file at %s is gone from the cache's view of the world", newDir)
	}
}

// TestConfigSettingsReloadKeepsLocalDeleteWiring pins reload()'s re-wiring of
// the deleted-copy reporter: after a server.baseUrl change a sweep must post
// to the NEW server with the delete default already known, and the rebuilt
// drainer must keep feeding later handshake defaults into the same holder.
func TestConfigSettingsReloadKeepsLocalDeleteWiring(t *testing.T) {
	var mu sync.Mutex
	var oldEvents int
	var newEvents []string
	hs := func(def string) string {
		return `{"ok":true,"serverVersion":"v","serverTimeUnix":1,"pendingEventsCount":0,"deleteDefault":"` + def + `"}`
	}
	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/events") {
			mu.Lock()
			oldEvents++
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(hs("ignore")))
	}))
	defer oldSrv.Close()
	newSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/events") {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			newEvents = append(newEvents, string(b))
			mu.Unlock()
			_, _ = w.Write([]byte(`{"eventId":"e"}`))
			return
		}
		_, _ = w.Write([]byte(hs("trash")))
	}))
	defer newSrv.Close()

	dir := t.TempDir()
	localRoot := filepath.Join(dir, "local")
	if err := os.MkdirAll(localRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	// An untracked file, so the edit root does not read as unmounted.
	if err := os.WriteFile(filepath.Join(localRoot, ".keep"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"" + oldSrv.URL + "\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"pathMappings:\n" +
		"  - workstationPath: " + yamlQuote(localRoot) + "\n" +
		"    containerPath: \"/container/local\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + yamlQuote(filepath.Join(dir, "archive")) + "\n" +
		"  localEditRoot: " + yamlQuote(localRoot) + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	runner := tray.NewRunner(noopIngester{}, nil, cfg.Ingest.LocalEditRoot)
	queueStore := openTestQueueStore(t)
	s := newConfigSettings(path, cfg, runner)
	s.SetQueueStore(queueStore)
	holder := &deleteDefaultHolder{}
	holder.set("", "ignore")
	prompt := func(context.Context, int, bool) tray.LocalDeleteAnswer { return tray.LocalDeleteLater }
	s.SetLocalDeleteWiring(holder, prompt)

	addGone := func(name string) {
		t.Helper()
		ctx := context.Background()
		if err := queueStore.InsertPending(ctx, queue.NewRecord{
			NodeUUID: "uuid-" + name, Kind: queue.KindMedia, SourcePath: "/card/" + name,
			LocalPath: filepath.Join(localRoot, name), ArchivePath: "/arch/" + name, FileName: name, SizeBytes: 1,
		}); err != nil {
			t.Fatal(err)
		}
		if err := queueStore.MarkNodeCreatedSubmitted(ctx, "uuid-"+name, "evt", time.Now()); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.SetString("server.baseUrl", newSrv.URL); err != nil {
		t.Fatalf("SetString(server.baseUrl): %v", err)
	}
	addGone("a.jpg") // never written: its copy is gone
	runner.TriggerLocalDeleteSweep(context.Background())
	mu.Lock()
	if oldEvents != 0 || len(newEvents) != 1 || !strings.Contains(newEvents[0], "here") {
		t.Fatalf("first sweep: oldEvents=%d newEvents=%v; want one 'here' event on the new server", oldEvents, newEvents)
	}
	mu.Unlock()

	if _, ran := runner.TriggerDrain(context.Background()); !ran {
		t.Fatal("expected the drain to run")
	}
	if got, _ := holder.get(); got != "trash" {
		t.Fatalf("holder default = %q after the rebuilt drainer's handshake, want trash", got)
	}
	addGone("b.jpg")
	runner.TriggerLocalDeleteSweep(context.Background())
	mu.Lock()
	defer mu.Unlock()
	if len(newEvents) != 2 || !strings.Contains(newEvents[1], "everywhere") {
		t.Fatalf("second sweep: newEvents=%v; want an 'everywhere' event", newEvents)
	}
}
