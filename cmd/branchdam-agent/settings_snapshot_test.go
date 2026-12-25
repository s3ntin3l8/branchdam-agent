package main

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

func TestConfigSettingsStartOnLoginErrorEscapesLogLineBreaks(t *testing.T) {
	originalEnable := enableStartOnLoginFunc
	originalDisable := disableStartOnLoginFunc
	enableStartOnLoginFunc = func(string) error { return errors.New("registration failed\r\nforged entry") }
	disableStartOnLoginFunc = func() error { return errors.New("registration failed\r\nforged entry") }
	t.Cleanup(func() {
		enableStartOnLoginFunc = originalEnable
		disableStartOnLoginFunc = originalDisable
	})

	for _, tt := range []struct {
		name    string
		enabled bool
		msg     string
	}{
		{name: "enabling", enabled: true, msg: "start-on-login registration change failed while enabling"},
		{name: "disabling", enabled: false, msg: "start-on-login registration change failed while disabling"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path, cfg, runner := settingsTestFixture(t)
			s := newConfigSettings(path, cfg, runner)

			var logs bytes.Buffer
			originalLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(originalLogger) })

			err := s.SetBool("tray.startOnLogin", tt.enabled)
			if err == nil || !strings.Contains(err.Error(), "registration failed") {
				t.Fatalf("SetBool = %v, want the registration error", err)
			}
			// The change is saved and applied even so.
			if got := s.Snapshot().StartOnLogin; got != tt.enabled {
				t.Errorf("StartOnLogin = %v, want %v", got, tt.enabled)
			}

			var startOnLoginLine string
			for _, line := range strings.Split(strings.TrimSuffix(logs.String(), "\n"), "\n") {
				if strings.Contains(line, "start-on-login registration change failed") {
					startOnLoginLine = line
					break
				}
			}
			if startOnLoginLine == "" {
				t.Fatalf("start-on-login warning was not logged: %q", logs.String())
			}
			if !strings.Contains(startOnLoginLine, `msg="`+tt.msg+`"`) {
				t.Errorf("log did not preserve the setting: %q", startOnLoginLine)
			}
			if !strings.Contains(startOnLoginLine, `err="registration failed\r\nforged entry"`) {
				t.Errorf("log did not quote line breaks visibly: %q", startOnLoginLine)
			}
		})
	}
}

func TestConfigSettingsSnapshot(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	sv := s.Snapshot()
	if sv.ConfigPath != path {
		t.Errorf("ConfigPath = %q, want %q", sv.ConfigPath, path)
	}
	if sv.ServerBaseURL != "http://localhost:8080" {
		t.Errorf("ServerBaseURL = %q", sv.ServerBaseURL)
	}
	if !sv.ServerAPIKeySet {
		t.Error("expected ServerAPIKeySet=true")
	}
	if sv.RestartRequired {
		t.Error("expected RestartRequired=false on a fresh snapshot")
	}
}

// TestConfigSettingsSnapshotExposesArchiveRootRequired guards issue #273:
// UploadStream/OfflineQueueConfigured/ArchiveRootRequired must reach the
// settings window, and ArchiveRootRequired specifically must be
// the exact same boolean missingRequiredFields uses -- never a second,
// independently-derived copy of that condition that could silently drift.
func TestConfigSettingsSnapshotExposesArchiveRootRequired(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)

	sv := newConfigSettings(path, cfg, runner).Snapshot()
	if sv.UploadStream {
		t.Error("expected UploadStream=false (fixture sets ingest.archiveRoot without ingest.uploadStream: NAS mode is kept)")
	}
	if !sv.OfflineQueueConfigured || !sv.OfflineQueueEnabled {
		t.Error("expected OfflineQueueConfigured/Enabled=true (no offline.queueDbPath: the default queue)")
	}
	if !sv.ArchiveRootRequired {
		t.Error("expected ArchiveRootRequired=true (dual-write mode)")
	}

	off := cfg
	f := false
	off.Offline.QueueEnabled = &f
	sv = newConfigSettings(path, off, runner).Snapshot()
	if sv.OfflineQueueConfigured || sv.OfflineQueueEnabled {
		t.Error("expected OfflineQueueConfigured/Enabled=false with offline.queueEnabled: false")
	}

	direct := cfg
	direct.Ingest.UploadStream = new(true)
	sv = newConfigSettings(path, direct, runner).Snapshot()
	if !sv.UploadStream {
		t.Error("expected UploadStream=true")
	}
	if sv.ArchiveRootRequired {
		t.Error("expected ArchiveRootRequired=false in direct-upload mode")
	}

	directWithQueue := direct
	directWithQueue.Offline.QueueDBPath = "/state/queue.db"
	sv = newConfigSettings(path, directWithQueue, runner).Snapshot()
	if !sv.OfflineQueueConfigured {
		t.Error("expected OfflineQueueConfigured=true")
	}
	if sv.ArchiveRootRequired {
		t.Error("expected ArchiveRootRequired=false in direct-upload mode with a queue: its outage path is the queued upload, not offline ingest")
	}
}

func TestConfigSettingsSetIntPersistsAndReloads(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetInt("selfUpdate.checkIntervalHours", -1); err != nil {
		t.Fatalf("SetInt: %v", err)
	}
	if got := s.Snapshot().SelfUpdateCheckIntervalHrs; got != -1 {
		t.Errorf("SelfUpdateCheckIntervalHrs = %d, want -1", got)
	}
}

func TestConfigSettingsSetIntRejectsUnknownKey(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetInt("integrations.luminar.bogusKey", 45); err == nil {
		t.Fatal("expected SetInt to reject an unrecognized key")
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Error("expected config.yaml to be byte-for-byte unchanged for an unrecognized SetInt key")
	}
}

// TestConfigSettingsSetIntTimeoutSecs verifies that the new timeoutSecs
// key round-trips through SetInt and persists to config.yaml.
func TestConfigSettingsSetIntTimeoutSecs(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetInt("integrations.luminar.timeoutSecs", 120); err != nil {
		t.Fatalf("SetInt timeoutSecs: %v", err)
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Integrations.Luminar.TimeoutSecs; got != 120 {
		t.Errorf("timeoutSecs = %d, want 120", got)
	}
}

// TestConfigSettingsSetIntResolveTimeoutSecs covers the Resolve builder.
func TestConfigSettingsSetIntResolveTimeoutSecs(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetInt("integrations.resolvedb.timeoutSecs", 600); err != nil {
		t.Fatalf("SetInt timeoutSecs: %v", err)
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Integrations.ResolveDB.TimeoutSecs; got != 600 {
		t.Errorf("timeoutSecs = %d, want 600", got)
	}
}

// TestConfigSettingsExistingKeysStillAccepted is a regression guard
// alongside the three tests above: adding the default: cases must not
// have narrowed the four keys that were already accepted before this PR.
func TestConfigSettingsExistingKeysStillAccepted(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetBool("tray.startOnLogin", true); err != nil {
		t.Errorf("tray.startOnLogin: %v", err)
	}
	if err := s.SetBool("selfUpdate.enabled", false); err != nil {
		t.Errorf("selfUpdate.enabled: %v", err)
	}
	if err := s.SetBool("ingest.requireUnbuffered", true); err != nil {
		t.Errorf("ingest.requireUnbuffered: %v", err)
	}
	if err := s.SetInt("selfUpdate.checkIntervalHours", 1); err != nil {
		t.Errorf("selfUpdate.checkIntervalHours: %v", err)
	}
	stringCases := map[string]string{
		"server.baseUrl":       "https://example.invalid",
		"server.apiKey":        "0123456789abcdef0123456789abcdef", // 32+ chars -- server.apiKey's own length check would otherwise reject a short value here
		"ingest.archiveRoot":   "/archive",
		"ingest.localEditRoot": "/local",
		"ingest.cardRoots":     "/media/a, /media/b",
		"ingest.pathTemplate":  "{yyyy}/{original_name}",
	}
	for key, value := range stringCases {
		if err := s.validateStringChange(key, value); err != nil {
			t.Errorf("%s: %v", key, err)
		}
	}
}

func TestConfigSettingsSnapshotIncludesIntegrations(t *testing.T) {
	path, _, runner := settingsTestFixture(t)
	editConfigFile(t, path, "tray:\n", "integrations:\n  nodeIndexPath: \"/data/node-index.json\"\n  luminar:\n    enabled: true\n    catalogPath: \"/data/catalog.db\"\n    dryRun: false\n    syncIntervalMinutes: 15\ntray:\n")
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s := newConfigSettings(path, reloaded, runner)

	sv := s.Snapshot()
	iv, ok := sv.Integration(tray.IntegrationLuminar)
	if !ok {
		t.Fatal("expected an IntegrationView for IntegrationLuminar")
	}
	if !iv.Enabled || iv.DryRun {
		t.Errorf("got Enabled=%v DryRun=%v, want Enabled=true DryRun=false", iv.Enabled, iv.DryRun)
	}
	if iv.CatalogPath != "/data/catalog.db" || !iv.CatalogPathSet {
		t.Errorf("CatalogPath = %q, CatalogPathSet = %v", iv.CatalogPath, iv.CatalogPathSet)
	}
	if iv.SyncIntervalMinutes != 15 {
		t.Errorf("SyncIntervalMinutes = %d, want 15", iv.SyncIntervalMinutes)
	}
	if iv.Title != "Luminar Neo" {
		t.Errorf("Title = %q, want %q", iv.Title, "Luminar Neo")
	}

	resolveIv, ok := sv.Integration(tray.IntegrationResolveDB)
	if !ok {
		t.Fatal("expected an IntegrationView for IntegrationResolveDB")
	}
	if resolveIv.Title != "DaVinci Resolve" {
		t.Errorf("Title = %q, want %q", resolveIv.Title, "DaVinci Resolve")
	}
}

func TestConfigSettingsSnapshotIntegrationsDefaultsUnconfigured(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	iv, ok := s.Snapshot().Integration(tray.IntegrationLuminar)
	if !ok {
		t.Fatal("expected an IntegrationView for IntegrationLuminar even when unconfigured -- one entry per registry entry, always")
	}
	if iv.Enabled || iv.CatalogPathSet {
		t.Errorf("expected a fresh config's Luminar entry to be disabled and unconfigured, got %+v", iv)
	}
	// Title is compile-time (IntegrationBuilder.Title), not read from
	// config -- it must be populated even for an integration that has
	// never been configured, so the Settings form never falls back to the
	// raw ID for a fresh install (issue #221).
	if iv.Title != "Luminar Neo" {
		t.Errorf("Title = %q, want %q even when unconfigured", iv.Title, "Luminar Neo")
	}
}

// TestConfigSettingsSnapshotExposesCardRoots confirms CardRoots is
// populated from cfg.Ingest.CardRoots -- SettingsView had no field for
// this at all before the structured watch-folders editor needed one to
// show the current value.
func TestConfigSettingsSnapshotExposesCardRoots(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	got := s.Snapshot().CardRoots
	if len(got) != 1 || !strings.HasSuffix(got[0], "cards") {
		t.Errorf("CardRoots = %v, want one entry ending in \"cards\" (from the fixture's cardRoots)", got)
	}
}

// TestConfigSettingsRejectsCardAsCardRoot covers both wire forms the status
// API's settings write uses for ingest.cardRoots (SetString and
// SetStringSlice): a folder holding DCIM/ is a card, not a mount folder.
func TestConfigSettingsRejectsCardAsCardRoot(t *testing.T) {
	mounts := t.TempDir()
	card := filepath.Join(mounts, "EOS_DIGITAL")
	if err := os.MkdirAll(filepath.Join(card, "DCIM"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CARD_MOUNTS", mounts)

	setters := map[string]func(*configSettings, string) error{
		"string": func(s *configSettings, v string) error { return s.SetString("ingest.cardRoots", v) },
		"slice": func(s *configSettings, v string) error {
			return s.SetStringSlice("ingest.cardRoots", []string{v})
		},
	}
	cases := []struct {
		name, value string
		wantParent  string // empty: accepted
	}{
		{"card", card, mounts},
		{"card with trailing separator", card + string(filepath.Separator), mounts},
		{"card via placeholder", "${CARD_MOUNTS}/EOS_DIGITAL", "${CARD_MOUNTS}"},
		{"mount folder", mounts, ""},
		{"nonexistent", filepath.Join(mounts, "not-there"), ""},
	}
	for form, set := range setters {
		for _, tc := range cases {
			t.Run(form+"/"+tc.name, func(t *testing.T) {
				path, cfg, runner := settingsTestFixture(t)
				s := newConfigSettings(path, cfg, runner)

				err := set(s, tc.value)
				reloaded, loadErr := config.Load(path)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				if tc.wantParent == "" {
					if err != nil {
						t.Fatalf("set %q: %v", tc.value, err)
					}
					if !slices.Equal(reloaded.Ingest.CardRoots, []string{tc.value}) {
						t.Errorf("persisted cardRoots = %v, want [%s]", reloaded.Ingest.CardRoots, tc.value)
					}
					return
				}
				want := "choose the folder it is mounted in (\"" + tc.wantParent + "\") instead"
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("set %q: error = %v, want it to contain %q", tc.value, err, want)
				}
				if !slices.Equal(reloaded.Ingest.CardRoots, cfg.Ingest.CardRoots) {
					t.Errorf("rejected value was persisted: cardRoots = %v", reloaded.Ingest.CardRoots)
				}
			})
		}
	}
}

func TestConfigSettingsPair(t *testing.T) {
	var helloCalled atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/agent/hello" {
			helloCalled.Store(true)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"server":"branchdam","version":"1.0.0"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	path, cfg, runner := settingsTestFixture(t)
	// settingsTestFixture creates the file with 0644. Chmod to 0600 for pairing test.
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	s := newConfigSettings(path, cfg, runner)

	// Successful pairing
	validKey := "0123456789abcdef0123456789abcdef" // pragma: allowlist secret
	err := s.Pair(srv.URL, validKey, "paired-agent")
	if err != nil {
		t.Fatalf("Pair unexpected error: %v", err)
	}
	if !helloCalled.Load() {
		t.Fatal("expected Hello() to be called on server during pairing")
	}

	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Server.BaseURL != srv.URL {
		t.Errorf("expected BaseURL %q, got %q", srv.URL, reloaded.Server.BaseURL)
	}
	if reloaded.Server.APIKey != validKey { // pragma: allowlist secret
		t.Errorf("expected APIKey to be updated, got %q", reloaded.Server.APIKey)
	}
	if reloaded.AgentID != "paired-agent" {
		t.Errorf("expected AgentID %q, got %q", "paired-agent", reloaded.AgentID)
	}
	if !runner.ConfigIncomplete() {
		t.Fatal("expected pairing reload to retain the incomplete storage setup state")
	}
	status := runner.Status(tray.UpdateStatus{})
	if slices.Contains(status.MissingFields, "agentId") ||
		slices.Contains(status.MissingFields, "server.apiKey") ||
		slices.Contains(status.MissingFields, "server.baseUrl") {
		t.Errorf("pairing reload left server identity fields missing: %v", status.MissingFields)
	}
	if !slices.Contains(status.MissingFields, "pathMappings") {
		t.Errorf("pairing reload must preserve the remaining storage setup requirement, missing=%v", status.MissingFields)
	}
	if err := s.SetPathMappings([]tray.PathMappingEntry{{WorkstationPath: "/edit", ContainerPath: "/archive"}}); err != nil {
		t.Fatalf("SetPathMappings: %v", err)
	}
	status = runner.Status(tray.UpdateStatus{})
	if runner.ConfigIncomplete() {
		t.Errorf("saving the final required field should clear setup incomplete state, missing=%v", status.MissingFields)
	}

	// Server rejects key
	err = s.Pair("http://127.0.0.1:1", validKey, "some-agent")
	if err == nil {
		t.Fatal("expected error when server rejects or is unreachable")
	}

	// Refuses leaky perms
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
		if err := s.Pair(srv.URL, validKey, "paired-agent"); err == nil {
			t.Fatal("expected error when config file has leaky perms")
		}
	}

}
