package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

func TestConfigSettingsSetBoolPersistsAndReloads(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetBool("ingest.requireUnbuffered", true); err != nil {
		t.Fatalf("SetBool: %v", err)
	}

	if !s.Snapshot().RequireUnbuffered {
		t.Error("expected Snapshot to reflect the change immediately")
	}

	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.Ingest.RequireUnbuffered {
		t.Error("expected the change to be persisted to disk")
	}
}

func TestConfigSettingsSetBoolPauseUploadOnMeteredPersistsAndReloads(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if s.Snapshot().PauseUploadOnMetered {
		t.Error("expected default PauseUploadOnMetered=false")
	}

	if err := s.SetBool("ingest.pauseUploadOnMetered", true); err != nil {
		t.Fatalf("SetBool: %v", err)
	}

	if !s.Snapshot().PauseUploadOnMetered {
		t.Error("expected Snapshot to reflect PauseUploadOnMetered=true immediately")
	}
	if !runner.PauseUploadOnMetered() {
		t.Error("expected runner to be updated with PauseUploadOnMetered=true")
	}

	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.Ingest.PauseUploadOnMetered {
		t.Error("expected PauseUploadOnMetered=true to be persisted to disk")
	}
}

// TestConfigSettingsSetBoolUploadStreamPersistsAndReloads: the archive
// method is editable from the Settings window (issue #405). SetBool writes
// ingest.uploadStream through config.Patch, the next snapshot reports the
// new mode, and an unrelated key is still rejected.
func TestConfigSettingsSetBoolUploadStreamPersistsAndReloads(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetBool("ingest.uploadStream", true); err != nil {
		t.Fatalf("SetBool(true): %v", err)
	}
	if sv := s.Snapshot(); !sv.UploadStream || sv.ArchiveRootRequired {
		t.Errorf("after SetBool(true): UploadStream=%v ArchiveRootRequired=%v, want true/false", sv.UploadStream, sv.ArchiveRootRequired)
	}
	if sv := s.Snapshot(); sv.RestartRequired {
		t.Errorf("ingest.uploadStream must not be a restart key, got RestartRequiredKeys=%v", sv.RestartRequiredKeys)
	}

	if err := s.SetBool("ingest.uploadStream", false); err != nil {
		t.Fatalf("SetBool(false): %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "uploadStream: false") {
		t.Errorf("config.yaml lacks uploadStream: false:\n%s", raw)
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Ingest.UploadStream == nil || *reloaded.Ingest.UploadStream {
		t.Errorf("reloaded ingest.uploadStream = %v, want explicit false", reloaded.Ingest.UploadStream)
	}
	if sv := s.Snapshot(); sv.UploadStream || !sv.ArchiveRootRequired {
		t.Errorf("after SetBool(false): UploadStream=%v ArchiveRootRequired=%v, want NAS mode (false/true)", sv.UploadStream, sv.ArchiveRootRequired)
	}

	if err := s.SetBool("ingest.uploadStreamMode", true); err == nil {
		t.Error("expected an unrelated bool key to be rejected")
	}
}

// TestConfigSettingsSetBoolUploadStreamFreshInstallToNAS: a fresh install
// (no ingest.uploadStream, no archiveRoot) runs in upload mode, where the
// Settings window hides the archive folder -- so switching it to NAS mode
// must be accepted with archiveRoot still empty, and then report the
// archive folder and path mappings as missing.
func TestConfigSettingsSetBoolUploadStreamFreshInstallToNAS(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"http://localhost:8080\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  localEditRoot: " + yamlQuote(filepath.Join(dir, "local")) + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	runner := tray.NewRunner(noopIngester{}, nil, cfg.Ingest.LocalEditRoot)
	s := newConfigSettings(path, cfg, runner)
	if sv := s.Snapshot(); !sv.UploadStream || sv.ArchiveRootRequired {
		t.Fatalf("fresh install: UploadStream=%v ArchiveRootRequired=%v, want upload mode", sv.UploadStream, sv.ArchiveRootRequired)
	}

	if err := s.SetBool("ingest.uploadStream", false); err != nil {
		t.Fatalf("SetBool(false) on a fresh install: %v", err)
	}
	if sv := s.Snapshot(); sv.UploadStream || !sv.ArchiveRootRequired {
		t.Errorf("after SetBool(false): UploadStream=%v ArchiveRootRequired=%v, want NAS mode", sv.UploadStream, sv.ArchiveRootRequired)
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := missingRequiredFields(reloaded), []string{"ingest.archiveRoot", "pathMappings"}; !slices.Equal(got, want) {
		t.Errorf("missingRequiredFields() = %v, want %v", got, want)
	}
}

// TestConfigSettingsSetBoolUploadStreamRefusedLeavesFileUntouched: with a
// hand-set offline.queueDbPath and no offline.tier0ContainerRoot, NAS mode
// fails tier0Problem, which reload() and the next tray start both refuse.
// SetBool must refuse it before config.Patch, so config.yaml keeps the
// upload mode the running tray still reports; once a Tier-0 root is set
// the same switch goes through.
func TestConfigSettingsSetBoolUploadStreamRefusedLeavesFileUntouched(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"http://localhost:8080\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  localEditRoot: " + yamlQuote(filepath.Join(dir, "local")) + "\n" +
		"offline:\n" +
		"  queueDbPath: " + yamlQuote(filepath.Join(dir, "queue.db")) + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	runner := tray.NewRunner(noopIngester{}, nil, cfg.Ingest.LocalEditRoot)
	s := newConfigSettings(path, cfg, runner)
	if sv := s.Snapshot(); !sv.UploadStream || !sv.OfflineQueuePathExplicit {
		t.Fatalf("fixture: UploadStream=%v OfflineQueuePathExplicit=%v, want both true", sv.UploadStream, sv.OfflineQueuePathExplicit)
	}

	err = s.SetBool("ingest.uploadStream", false)
	if err == nil || !strings.Contains(err.Error(), "offline.tier0ContainerRoot") {
		t.Fatalf("SetBool(false) without a Tier-0 root = %v, want the tier0ContainerRoot refusal", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != content {
		t.Errorf("a refused save changed config.yaml:\n%s", raw)
	}
	if !s.Snapshot().UploadStream {
		t.Error("a refused save must leave the snapshot in upload mode")
	}

	editConfigFile(t, path, "offline:\n", "offline:\n  tier0ContainerRoot: \"/data/staging\"\n")
	if err := s.Reload(); err != nil {
		t.Fatalf("Reload after setting tier0ContainerRoot: %v", err)
	}
	if err := s.SetBool("ingest.uploadStream", false); err != nil {
		t.Fatalf("SetBool(false) with a Tier-0 root: %v", err)
	}
	if s.Snapshot().UploadStream {
		t.Error("after SetBool(false) with a Tier-0 root: want NAS mode")
	}
}

func TestConfigSettingsSetBoolConfirmDestructivePersistsAndReloads(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if runner.ConfirmDestructive() {
		t.Error("expected default ConfirmDestructive=false")
	}

	if err := s.SetBool("tray.confirmDestructive", true); err != nil {
		t.Fatalf("SetBool: %v", err)
	}

	if !s.Snapshot().ConfirmDestructive {
		t.Error("expected Snapshot to reflect ConfirmDestructive=true immediately")
	}
	// Regression test for issue #211: this used to only happen via
	// settingsmenu.go's own dispatch calling SetConfirmDestructive directly
	// alongside the SetBool save -- a path the Wails Settings window (which
	// only ever calls SetBool) never had. reload() now re-seeds the live
	// Runner the same way every other live-tunable setting already does.
	if !runner.ConfirmDestructive() {
		t.Error("expected runner to be updated with ConfirmDestructive=true")
	}

	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.Tray.ConfirmDestructive {
		t.Error("expected ConfirmDestructive=true to be persisted to disk")
	}
}

// TestConfigSettingsSetBoolRejectsUnknownKey is the regression guard for
// issue #58: validateBoolChange used to have no default case, so an
// unrecognized key silently validated an UNCHANGED cfg (reporting no
// problem) and was then written to config.yaml by config.Patch with no
// validation at all. Asserts BOTH that SetBool returns an error AND that
// config.Patch was never reached (file stays byte-for-byte unchanged) --
// the second assertion is the one that actually pins the bug, since a
// caller could return an error from some other path while still having
// already written the file.
func TestConfigSettingsSetBoolRejectsUnknownKey(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetBool("integrations.lumnar.enabled", true); err == nil {
		t.Fatal("expected SetBool to reject an unrecognized key")
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Error("expected config.yaml to be byte-for-byte unchanged -- an unrecognized key must be rejected before config.Patch ever runs")
	}
}

// TestConfigSettingsValidateStringChangeRejectsUnknownKey exercises
// validateStringChange's default case directly -- SetString/
// SetIntegrationPath are the only current callers, and both only ever
// pass a known key, so there's no way to reach this through the public
// API today. The switch itself (config.Patch's entire allowlist) still
// deserves direct coverage independent of that.
// "integrations.lumnar.catalogPath" (note the typo) stands in for a stale
// key or a handler bug -- "integrations.luminar.catalogPath" (correctly
// spelled) is now a RECOGNIZED key as of this PR, via
// applyIntegrationStringChange.
func TestConfigSettingsValidateStringChangeRejectsUnknownKey(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.validateStringChange("integrations.lumnar.catalogPath", "/x.db"); err == nil {
		t.Fatal("expected validateStringChange to reject an unrecognized key")
	}
}

// TestConfigSettingsSetStringHappyPath drives SetString's non-interactive
// validate → patch → reload path directly, without a dialog.
func TestConfigSettingsSetStringHappyPath(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetString("agentId", "workstation-7"); err != nil {
		t.Fatalf("SetString: %v", err)
	}
	if got := s.Snapshot().AgentID; got != "workstation-7" {
		t.Errorf("AgentID = %q, want %q", got, "workstation-7")
	}
}

// TestConfigSettingsSetStringTrimsAgentID guards against a validate/patch
// divergence: validateStringChange trims agentId before validating, so the
// persisted value must be trimmed too, or a padded ID could validate as
// one thing and persist as another (Hermes review finding on this PR).
func TestConfigSettingsSetStringTrimsAgentID(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetString("agentId", "  box  "); err != nil {
		t.Fatalf("SetString: %v", err)
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.AgentID != "box" {
		t.Errorf("persisted AgentID = %q, want trimmed %q", reloaded.AgentID, "box")
	}
}

// TestConfigSettingsSetStringRejectsInvalid confirms SetString runs
// validateStringChange before persisting -- an empty agentId must be
// rejected without persisting.
func TestConfigSettingsSetStringRejectsInvalid(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetString("agentId", "   "); err == nil {
		t.Fatal("expected an error for a blank agentId")
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.AgentID != "test-agent" {
		t.Errorf("AgentID = %q, want unchanged %q", reloaded.AgentID, "test-agent")
	}
}

// TestConfigSettingsSetStringRejectsPathMappings confirms pathMappings has
// no string-key path at all: issue #236 retired the lossy comma/colon
// "workstationPath:containerPath, ..." format entirely, so SetString must
// reject the key (the same way it rejects any other unrecognized string
// key) rather than silently accepting and parsing it -- and, matching
// TestConfigSettingsSetStringRejectsInvalid's own convention, the
// rejection must happen before config.Patch ever touches disk.
func TestConfigSettingsSetStringRejectsPathMappings(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetString("pathMappings", "/mnt/nas:/storage/archive"); err == nil {
		t.Fatal("expected SetString(pathMappings) to be rejected, got nil error")
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.PathMappings) != 0 {
		t.Errorf("PathMappings = %+v, want unchanged (empty)", reloaded.PathMappings)
	}
}

// TestConfigSettingsSetPathMappingsRoundTripsCommaAndDriveLetterPaths is
// the whole point of the structured route: the retired comma/colon string
// format could not represent a container path containing a comma, but
// SetPathMappings takes the fields as separate struct members, so it must.
func TestConfigSettingsSetPathMappingsRoundTripsCommaAndDriveLetterPaths(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	entries := []tray.PathMappingEntry{
		{WorkstationPath: `C:\Video, B-roll\`, ContainerPath: "/storage/b,roll/"},
	}
	if err := s.SetPathMappings(entries); err != nil {
		t.Fatalf("SetPathMappings: %v", err)
	}

	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.PathMappings) != 1 ||
		reloaded.PathMappings[0].WorkstationPath != `C:\Video, B-roll\` ||
		reloaded.PathMappings[0].ContainerPath != "/storage/b,roll/" {
		t.Errorf("persisted pathMappings = %+v, want the comma-containing entry preserved verbatim", reloaded.PathMappings)
	}

	sv := s.Snapshot()
	if len(sv.PathMappingEntries) != 1 || sv.PathMappingEntries[0] != tray.PathMappingEntry(entries[0]) {
		t.Errorf("PathMappingEntries = %+v, want %+v", sv.PathMappingEntries, entries)
	}
}

// TestConfigSettingsSetPathMappingsEmptyWritesEmptySequence confirms
// clearing the list persists an empty YAML sequence ("[]"), not "null" --
// config.Patch's yaml.Node encoder distinguishes a nil slice from a
// non-nil empty one, and SetPathMappings must build the latter so a
// deliberate clear round-trips as "configured empty," not "unset."
func TestConfigSettingsSetPathMappingsEmptyWritesEmptySequence(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	// This fixture's ingest.uploadStream is false (the zero value), so
	// pathMappings is a required field -- SetPathMappings must still be
	// ALLOWED to write an empty list (config.Validate has no minimum-
	// length rule for it), even though the resulting configIncomplete
	// state is a separate, expected consequence checked elsewhere.
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetPathMappings(nil); err != nil {
		t.Fatalf("SetPathMappings(nil): %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "pathMappings: []") {
		t.Errorf("config.yaml does not contain \"pathMappings: []\":\n%s", raw)
	}
	if got := s.Snapshot().PathMappingEntries; len(got) != 0 {
		t.Errorf("PathMappingEntries = %v, want empty", got)
	}
}

// TestConfigSettingsSetPathMappingsRejectsEmptySide confirms an entry
// missing either side is rejected before ever reaching config.Patch.
func TestConfigSettingsSetPathMappingsRejectsEmptySide(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetPathMappings([]tray.PathMappingEntry{{WorkstationPath: "/a"}}); err == nil {
		t.Fatal("expected an error for a mapping with an empty containerPath")
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.PathMappings) != 0 {
		t.Errorf("pathMappings = %+v, want unchanged (empty)", reloaded.PathMappings)
	}
}

// TestConfigSettingsSetStringSliceRejectsExtensionWithoutLeadingDot
// confirms the array wire path (what the chip-list editor uses) enforces
// the same leading-dot rule the string path's splitCommaExtensions
// already does -- without this, a chip editor could persist "jpg" where
// the comma-string box would have rejected it.
func TestConfigSettingsSetStringSliceRejectsExtensionWithoutLeadingDot(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetStringSlice("ingest.allowedExtensions", []string{"jpg"}); err == nil {
		t.Fatal("expected an error for an extension without a leading dot")
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Ingest.AllowedExtensions) != 0 {
		t.Errorf("allowedExtensions = %v, want unchanged (empty)", reloaded.Ingest.AllowedExtensions)
	}
}

func TestConfigSettingsSetIntegrationPathHappyPath(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetIntegrationPath(tray.IntegrationLuminar, "/data/catalog.db"); err != nil {
		t.Fatalf("SetIntegrationPath: %v", err)
	}
	iv, _ := s.Snapshot().Integration(tray.IntegrationLuminar)
	if iv.CatalogPath != "/data/catalog.db" {
		t.Errorf("CatalogPath = %q", iv.CatalogPath)
	}
}

// TestConfigSettingsSetIntegrationPathResolveUsesDatabaseURLKey confirms
// SetIntegrationPath resolves the databaseUrl key (not catalogPath) for
// Resolve, the one integration where they differ, and that the Snapshot
// display value stays redacted -- ported from the deleted
// TestConfigSettingsPromptAndSetResolveDatabaseURLIsSecretSafe (issue
// #217): its dialog-argv assertions (no -default, no raw URL in argv)
// died with the dialog, but its redaction assertions guard
// databaseURLDisplay independently of any dialog and belong here.
func TestConfigSettingsSetIntegrationPathResolveUsesDatabaseURLKey(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	authValue := "fixture-value"
	databaseURL := "postgres://user:" + authValue + "@localhost:5432/resolve"
	if err := s.SetIntegrationPath(tray.IntegrationResolveDB, databaseURL); err != nil {
		t.Fatalf("SetIntegrationPath: %v", err)
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Integrations.ResolveDB.DatabaseURL; got != databaseURL {
		t.Errorf("databaseUrl = %q, want %q", got, databaseURL)
	}
	iv, _ := s.Snapshot().Integration(tray.IntegrationResolveDB)
	if strings.Contains(iv.CatalogPath, authValue) || iv.CatalogPath != "postgres:…" {
		t.Errorf("status display leaked or incorrectly rendered database URL: %q", iv.CatalogPath)
	}
}

func TestConfigSettingsSetIntegrationPathUnknownID(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetIntegrationPath("not-a-real-integration", "/x"); err == nil {
		t.Fatal("expected an error for an unknown integration ID")
	}
}

func TestConfigSettingsSetIntegrationRewritesHappyPath(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetIntegrationRewrites(tray.IntegrationResolveDB, `D:\Videos\:/storage/archive/videos/`); err != nil {
		t.Fatalf("SetIntegrationRewrites: %v", err)
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	got := reloaded.Integrations.ResolveDB.PathRewrites
	if len(got) != 1 || got[0].From != `D:\Videos\` || got[0].To != "/storage/archive/videos/" {
		t.Errorf("pathRewrites = %v, want [{D:\\Videos\\ /storage/archive/videos/}]", got)
	}
}

func TestConfigSettingsSetIntegrationRewritesInvalid(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetIntegrationRewrites(tray.IntegrationResolveDB, "/mnt/nas/videos"); err == nil {
		t.Fatal("expected error for invalid format")
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Integrations.ResolveDB.PathRewrites) != 0 {
		t.Errorf("pathRewrites = %v, want empty (should not persist on invalid input)", reloaded.Integrations.ResolveDB.PathRewrites)
	}
}

func TestConfigSettingsSetIntegrationRewritesUnsupported(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetIntegrationRewrites(tray.IntegrationLuminar, "a:b"); err == nil {
		t.Fatal("expected error for unsupported integration")
	}
}

// TestConfigSettingsSetStringCardRootsHappyPath is the non-interactive
// counterpart of the deleted TestConfigSettingsPromptAndSetCardRootsHappyPath
// (issue #217): its dialog-argv assertion died with the dialog, but the
// WatchDirs()/RestartRequired/persistence assertions guard SetString's
// own cardRoots handling and have no other coverage.
func TestConfigSettingsSetStringCardRootsHappyPath(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetString("ingest.cardRoots", "/media/new1, /media/new2"); err != nil {
		t.Fatalf("SetString(ingest.cardRoots): %v", err)
	}
	if s.Snapshot().RestartRequired {
		t.Error("expected RestartRequired=false after SetString(ingest.cardRoots)")
	}
	if got := runner.WatchDirs(); len(got) != 2 || got[0] != "/media/new1" || got[1] != "/media/new2" {
		t.Errorf("runner.WatchDirs() = %v, want [/media/new1 /media/new2]", got)
	}

	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Ingest.CardRoots) != 2 || reloaded.Ingest.CardRoots[0] != "/media/new1" || reloaded.Ingest.CardRoots[1] != "/media/new2" {
		t.Errorf("persisted cardRoots = %v, want [/media/new1 /media/new2]", reloaded.Ingest.CardRoots)
	}
}

// TestConfigSettingsSetStringCardRootsEmpty is the non-interactive
// counterpart of the deleted TestConfigSettingsPromptAndSetCardRootsEmpty
// (issue #217).
func TestConfigSettingsSetStringCardRootsEmpty(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetString("ingest.cardRoots", "  "); err != nil {
		t.Fatalf("SetString(ingest.cardRoots): %v", err)
	}
	if got := runner.WatchDirs(); len(got) != 0 {
		t.Errorf("expected empty WatchDirs(), got %v", got)
	}

	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Ingest.CardRoots) != 0 {
		t.Errorf("expected empty persisted cardRoots, got %v", reloaded.Ingest.CardRoots)
	}
}

func TestConfigSettingsValidateStringChangeCardRootsRejectsPlaceholder(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.validateStringChange("ingest.cardRoots", "/media/good, ${UNSET_VAR_XYZ}"); err == nil {
		t.Fatal("expected validateStringChange to reject unexpanded placeholder in cardRoots")
	}
}

// TestConfigSettingsSetStringRejectsInvalidValueBeforePersisting is a
// regression test for the second Hermes-flagged bug: config.Patch used to
// run before validation, so a rejected value was still written to disk --
// this process's in-memory config and config.yaml would then silently
// diverge. validateStringChange (called from SetString before
// config.Patch) must reject a too-short API key without ever touching the
// file. Ported from the deleted
// TestConfigSettingsPromptAndSetRejectsInvalidValueBeforePersisting (issue
// #217) -- the byte-for-byte-unchanged assertion guards
// validateAndPatchString's ordering directly and has no other coverage.
func TestConfigSettingsSetStringRejectsInvalidValueBeforePersisting(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetString("server.apiKey", "too-short"); err == nil {
		t.Fatal("expected SetString to reject an under-32-char API key")
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Error("expected config.yaml to be byte-for-byte unchanged when validation rejects the value before config.Patch ever runs")
	}
}

func TestConfigSettingsSetBoolRequireDCIM(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetBool("ingest.requireDCIM", true); err != nil {
		t.Fatalf("SetBool: %v", err)
	}

	if !s.Snapshot().RequireDCIM {
		t.Error("expected Snapshot to reflect RequireDCIM=true")
	}

	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.Ingest.RequireDCIM {
		t.Error("expected RequireDCIM=true to be persisted to disk")
	}
}

func TestConfigSettingsAllowedExtensionsValidation(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	// Valid cases
	if err := s.validateStringChange("ingest.allowedExtensions", ".arw, .cr3, .jpg"); err != nil {
		t.Errorf("expected valid extensions to pass, got %v", err)
	}
	if err := s.validateStringChange("ingest.allowedExtensions", ""); err != nil {
		t.Errorf("expected empty string to pass, got %v", err)
	}
	if err := s.validateStringChange("ingest.allowedExtensions", "  .arw ,  .dng  "); err != nil {
		t.Errorf("expected padded extensions to pass, got %v", err)
	}

	// Invalid cases (missing leading dot or bare dot)
	if err := s.validateStringChange("ingest.allowedExtensions", "arw"); err == nil {
		t.Error("expected error for extension without leading dot")
	}
	if err := s.validateStringChange("ingest.allowedExtensions", "."); err == nil {
		t.Error("expected error for bare dot extension")
	}
	if err := s.validateStringChange("ingest.allowedExtensions", ".arw, jpg"); err == nil {
		t.Error("expected error for mixed valid/invalid extensions")
	}
}

// TestConfigSettingsSetStringAllowedExtensions is the non-interactive
// counterpart of the deleted TestConfigSettingsPromptAndSetAllowedExtensions
// (issue #217): TestConfigSettingsAllowedExtensionsValidation only exercises
// validateStringChange directly, not the full SetString -> Snapshot ->
// persisted round trip with comma-separated parsing.
func TestConfigSettingsSetStringAllowedExtensions(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetString("ingest.allowedExtensions", ".arw, .cr3, .jpg"); err != nil {
		t.Fatalf("SetString(ingest.allowedExtensions): %v", err)
	}

	want := []string{".arw", ".cr3", ".jpg"}
	if !slices.Equal(s.Snapshot().AllowedExtensions, want) {
		t.Errorf("Snapshot AllowedExtensions = %v, want %v", s.Snapshot().AllowedExtensions, want)
	}

	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(reloaded.Ingest.AllowedExtensions, want) {
		t.Errorf("persisted AllowedExtensions = %v, want %v", reloaded.Ingest.AllowedExtensions, want)
	}
}

func TestConfigSettingsSetStringSliceAutoImportPaths(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	paths := []string{"/Volumes/CANON_R5", "/media/user/SONY_A7"}
	if err := s.SetStringSlice("ingest.autoImportPaths", paths); err != nil {
		t.Fatalf("SetStringSlice: %v", err)
	}

	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(reloaded.Ingest.AutoImportPaths, paths) {
		t.Errorf("persisted AutoImportPaths = %v, want %v", reloaded.Ingest.AutoImportPaths, paths)
	}

	// Invalid key should error
	if err := s.SetStringSlice("invalid.key", paths); err == nil {
		t.Error("expected error for invalid key")
	}
}

// The Settings window sends back the expanded list it was shown, plus the
// new entry; the entry the operator wrote as ${VAR} must stay that way.
func TestConfigSettingsSetStringSliceKeepsPlaceholder(t *testing.T) {
	path, _, runner := settingsTestFixture(t)
	roots := t.TempDir()
	t.Setenv("ZZ_CARD_ROOTS", roots)

	if err := config.Patch(path, map[string]any{"ingest.cardRoots": []string{"${ZZ_CARD_ROOTS}"}}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s := newConfigSettings(path, cfg, runner)

	added := t.TempDir()
	if err := s.SetStringSlice("ingest.cardRoots", append(slices.Clone(cfg.Ingest.CardRoots), added)); err != nil {
		t.Fatalf("SetStringSlice: %v", err)
	}

	raw, err := config.LoadUnexpanded(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"${ZZ_CARD_ROOTS}", added}; !slices.Equal(raw.Ingest.CardRoots, want) {
		t.Errorf("cardRoots on disk = %q, want %q", raw.Ingest.CardRoots, want)
	}
}

// TestConfigSettingsSetStringReSyncsNamingTemplate is the non-interactive
// counterpart of the deleted TestConfigSettingsPromptAndSetReSyncsNamingTemplate
// (issue #217): pins AGENTS.md invariant #17d -- a settings change re-runs
// the Handshake and re-syncs NamingTemplate.
func TestConfigSettingsSetStringReSyncsNamingTemplate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"ok": true,
			"serverVersion": "0.12.0",
			"serverTimeUnix": 1756470000,
			"namingTemplate": "{yyyy}/{mm}/{original_name}"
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

	if err := s.SetString("ingest.archiveRoot", filepath.Join(dir, "new-archive")); err != nil {
		t.Fatalf("SetString(ingest.archiveRoot): %v", err)
	}

	snap := s.Snapshot()
	if snap.ArchiveRoot != filepath.Join(dir, "new-archive") {
		t.Errorf("ArchiveRoot = %q, want %q", snap.ArchiveRoot, filepath.Join(dir, "new-archive"))
	}
	if snap.NamingTemplate != "{yyyy}/{mm}/{original_name}" {
		t.Errorf("NamingTemplate = %q, want {yyyy}/{mm}/{original_name}", snap.NamingTemplate)
	}
}

func TestConfigSettingsSetBoolAutoEject(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if err := s.SetBool("ingest.autoEject", true); err != nil {
		t.Fatalf("SetBool ingest.autoEject: %v", err)
	}

	if !s.Snapshot().AutoEject {
		t.Error("expected Snapshot to reflect AutoEject=true")
	}

	if !runner.AutoEject() {
		t.Error("expected runner.AutoEject() to be true after reload")
	}

	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.Ingest.AutoEject {
		t.Error("expected ingest.autoEject to be persisted to disk")
	}
}
