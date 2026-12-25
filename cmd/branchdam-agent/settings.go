package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/hooks/resolve"
	"github.com/s3ntin3l8/branchdam-agent/internal/autostart"
	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/editinbox"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	"github.com/s3ntin3l8/branchdam-agent/internal/prune"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
	"github.com/s3ntin3l8/branchdam-agent/internal/resolvehook"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// configSettings implements tray.Settings over config.Patch/config.Load --
// the concrete wiring cmd/branchdam-agent owns (internal/tray itself never
// imports internal/config, matching Ingester/SelfUpdater's existing
// pattern of interfaces defined where they're consumed, not where they're
// implemented).
type configSettings struct {
	path   string
	runner *tray.Runner

	// lifetime is the tray process's own context (nil in tests): the drainer
	// reload() builds bounds queued uploads with it, not with a pass
	// deadline.
	lifetime context.Context //nolint:containedctx // the process lifetime, handed to the drainer

	// resolveInstaller is the DaVinci Resolve render-hook installer
	// (issue #60) registered on Runner at startup. reload() calls
	// SetScriptsDir on it when integrations.resolve.scriptsDir changes
	// and refreshes Runner.hookState via Runner.RefreshHookState -- the
	// settings-reload invalidation seam for issue #154 / audit F-17. Nil
	// in tests that don't register a hook installer; reload() short-
	// circuits on a nil installer so those tests don't need to wire one.
	resolveInstaller *resolveHookInstaller

	// applied is the whole config this process started with -- the
	// baseline restartRequiredKeys diffs against for every key that,
	// like tray.statusAddr (the address this process actually bound), is
	// only read at startup. Fixed for the whole process lifetime, unlike
	// s.cfg below (which reload() overwrites on every call):
	// RestartRequired is derived by diffing the current config against
	// this, not against the previous s.cfg snapshot -- a Hermes review
	// finding caught that diffing against the mutable snapshot made the
	// flag latch permanently after the first reload, even if an operator
	// reverted a hand-edit back to the original value on a second reload
	// (the "previous" snapshot by then was already the changed one, so
	// the diff against it saw nothing).
	applied config.Config

	// saveMu serialises every settings mutation end to end -- validate
	// against the current config, config.Patch, reload -- so two saves
	// arriving together (the Settings window and the tray menu, or two
	// window fields) can't validate against the same stale snapshot or
	// interleave their reloads. config.Patch serialises its own
	// read-modify-write too; this covers the steps around it. Never
	// taken by Snapshot, which stays readable while a save runs.
	saveMu sync.Mutex

	mu              sync.Mutex
	cfg             config.Config
	restartRequired bool
	// restartKeys lists the restart-only keys whose saved value differs
	// from the one this process applied at startup (restartRequiredKeys).
	restartKeys []string
	// queueStore is set once via SetQueueStore, right after runTrayCmd
	// opens queue.db (nil when offline.queueDbPath isn't configured).
	// reload() uses it to rebuild queueDrainer/queuePruner against the
	// freshly reloaded client/config on every settings change -- without
	// this, changing server.baseUrl or rotating server.apiKey from the
	// Settings menu would leave the drain/prune timers silently using the
	// stale client indefinitely (a Hermes review finding on this PR: the
	// queue.db *path* genuinely can't be hot-reloaded, per
	// Runner.SetQueueDeps' own doc comment, but the client/config the
	// Drainer/Pruner built from it captured at startup very much can go
	// stale).
	queueStore *queue.Store
	// client is the server client the current engine was built with.
	client *branchdam.Client
	// deleteDefaults and deletePrompt are set once via SetLocalDeleteWiring.
	// reload() hands the same holder to the rebuilt queueDrainer (so later
	// handshakes keep updating it) and re-wires the deleted-copy reporter
	// onto the fresh client and agent id.
	deleteDefaults *deleteDefaultHolder
	deletePrompt   tray.LocalDeletePrompt
	// editInbox is set once, before the tray serves; nil in tests.
	editInbox *editinbox.Watcher
	// serverLocations is the storage-location list of the last successful
	// handshake (issue #407): Snapshot's ServerLocations, and the allowlist
	// SetArchiveMapping/SetTier0Location resolve a location id against --
	// a container path is never taken from the caller. Seeded once from
	// runTrayCmd's startup handshake (SetServerLocations); reload()
	// replaces it after each successful handshake, keeps it when the
	// handshake fails, and clears it when no server is configured.
	serverLocations []branchdam.StorageLocation
	// serverLocationsFrom is the server.baseUrl serverLocations came from.
	// A reload whose handshake fails keeps the list only while the config
	// still names that server -- after a re-pair or a baseUrl edit, the old
	// server's locations would generate mappings the new one doesn't have.
	serverLocationsFrom string
}

// enableStartOnLoginFunc is a test seam for the registration performed when
// the start-on-login setting changes.
var enableStartOnLoginFunc = enableStartOnLogin

// disableStartOnLoginFunc is the corresponding test seam for removing a
// start-on-login registration when the setting changes.
var disableStartOnLoginFunc = autostart.Disable

// newConfigSettings builds a configSettings over the already-loaded cfg
// (runTrayCmd's own startup load -- avoids reading config.yaml twice
// before anything has changed).
func newConfigSettings(path string, cfg config.Config, runner *tray.Runner) *configSettings {
	return &configSettings{
		path:    path,
		cfg:     cfg,
		runner:  runner,
		applied: cfg,
	}
}

// restartRequiredKeys returns the config keys whose value in cfg differs
// from applied (the config this process started with) and that nothing
// re-applies until the process restarts: the status server's listen
// address, the queue.db the tray opened, the drain/prune timers (started
// once), and the self-update agent (built once). Enabling prune counts;
// disabling it does not, since reload drops the pruner and the timer then
// has nothing to run. ingest.pollIntervalSecs and ingest.requireDCIM are
// not here: reload sets the detector interval and DCIM requirement, and
// the Reconfigure it then calls restarts the detector with them once no
// ingest holds the gate (Runner.Reconfigure).
func restartRequiredKeys(applied, cfg config.Config) []string {
	var keys []string
	add := func(key string, changed bool) {
		if changed {
			keys = append(keys, key)
		}
	}
	add("tray.statusAddr", applied.Tray.StatusAddrOrDefault() != cfg.Tray.StatusAddrOrDefault())
	add("offline.queueEnabled", applied.Offline.QueueOn() != cfg.Offline.QueueOn())
	add("offline.queueDbPath", applied.Offline.QueueOn() && cfg.Offline.QueueOn() && applied.QueueDBPath() != cfg.QueueDBPath())
	add("offline.drainIntervalSecs", applied.Offline.DrainIntervalSecsOrDefault() != cfg.Offline.DrainIntervalSecsOrDefault())
	add("prune.enabled", !applied.Prune.Enabled && cfg.Prune.Enabled)
	add("prune.intervalMinutes", applied.Prune.IntervalMinutesOrDefault() != cfg.Prune.IntervalMinutesOrDefault())
	add("selfUpdate.enabled", applied.SelfUpdate.Enabled != cfg.SelfUpdate.Enabled)
	add("selfUpdate.checkIntervalHours", applied.SelfUpdate.CheckIntervalHoursOrDefault() != cfg.SelfUpdate.CheckIntervalHoursOrDefault())
	add("selfUpdate.repo", applied.SelfUpdate.RepoOrDefault() != cfg.SelfUpdate.RepoOrDefault())
	return keys
}

// SetResolveInstaller wires the DaVinci Resolve render-hook installer
// registered on Runner at startup. reload() uses it to update the
// installer's scriptsDir override and re-Detect against the new dir on
// every settings change -- the seam for issue #154 / audit F-17 (hook
// state cache refresh after settings change). Called once from
// runTrayCmd, after the installer has been created. Left nil in tests
// that don't register a hook installer; reload() short-circuits.
func (s *configSettings) SetResolveInstaller(installer *resolveHookInstaller) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resolveInstaller = installer
}

// SetQueueStore wires the queue.db handle reload() needs to rebuild
// queueDrainer/queuePruner against a fresh client/config on every settings
// change. Called once from runTrayCmd, after queue.Open succeeds -- left
// nil (the zero value) when offline.queueDbPath isn't configured, in
// which case reload() leaves Runner's queue deps alone, same as today.
func (s *configSettings) SetQueueStore(store *queue.Store) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queueStore = store
}

// SetLocalDeleteWiring wires the delete-default holder and the "ask"
// prompt reload() needs to rebuild the deleted-copy reporter. Called once
// from runTrayCmd when the queue is on.
func (s *configSettings) SetLocalDeleteWiring(defaults *deleteDefaultHolder, prompt tray.LocalDeletePrompt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteDefaults = defaults
	s.deletePrompt = prompt
}

// SetServerLocations seeds the storage-location list from runTrayCmd's
// startup handshake, which runs before configSettings exists. A locs that
// isn't known (the handshake failed) leaves the list empty.
func (s *configSettings) SetServerLocations(locs handshakeLocations) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyServerLocationsLocked(locs, s.cfg.Server.BaseURL)
}

// applyServerLocationsLocked records what a handshake against baseURL
// learned: a known list replaces the stored one; an unknown one (the
// handshake failed) keeps it only if it came from the same server.
// Callers hold s.mu.
func (s *configSettings) applyServerLocationsLocked(locs handshakeLocations, baseURL string) {
	switch {
	case locs.known:
		s.serverLocations = locs.list
		s.serverLocationsFrom = baseURL
	case strings.TrimSpace(baseURL) != strings.TrimSpace(s.serverLocationsFrom):
		s.serverLocations = nil
		s.serverLocationsFrom = ""
	}
}

// currentConfig returns the most recently loaded config -- the live source
// runTrayCmd's per-integration startPeriodicVar scheduler goroutines read
// their own interval from on every check, so a config change (from a hand
// edit + "Reload config", or a later PR's Settings menu) takes effect
// without a tray restart. Cheap: a mutex lock plus a struct copy, safe to
// call on every scheduler tick (default every 30s, see
// integrationSyncCheckInterval).
func (s *configSettings) currentConfig() config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

func (s *configSettings) Snapshot() tray.SettingsView {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.cfg

	// Built from integrationBuilders (not tray.Integrations()) since this
	// is cmd/branchdam-agent, the package that owns config.Config -- one
	// entry per builder, in registry order, matching
	// TestRegistryCompleteness's bijection guarantee against
	// tray.Integrations().
	integrations := make([]tray.IntegrationView, 0, len(integrationBuilders))
	for _, b := range integrationBuilders {
		c := b.Current(cfg)
		displayPath := c.CatalogPath
		if b.DatabaseURL && displayPath != "" {
			displayPath = databaseURLDisplay(displayPath)
		}
		var pathRewrites string
		pathRewritesSet := b.CurrentRewrites != nil
		if pathRewritesSet {
			pathRewrites = b.CurrentRewrites(cfg)
			pathRewritesSet = pathRewrites != ""
		}
		integrations = append(integrations, tray.IntegrationView{
			ID:                  b.ID,
			Title:               b.Title,
			Enabled:             c.Enabled,
			DryRun:              c.DryRun,
			CatalogPath:         displayPath,
			CatalogPathSet:      c.CatalogPath != "",
			SyncIntervalMinutes: c.SyncIntervalMinutes,
			TimeoutSecs:         c.TimeoutSecs,
			PathRewrites:        pathRewrites,
			PathRewritesSet:     pathRewritesSet,
			Unsupported:         b.Unsupported != nil && b.Unsupported(),
		})
	}

	return tray.SettingsView{
		ConfigPath:                 s.path,
		StartOnLogin:               cfg.Tray.StartOnLogin,
		ConfirmDestructive:         cfg.Tray.ConfirmDestructive,
		SelfUpdateEnabled:          cfg.SelfUpdate.Enabled,
		SelfUpdateCheckIntervalHrs: cfg.SelfUpdate.CheckIntervalHours,
		RequireUnbuffered:          cfg.Ingest.RequireUnbuffered,
		RequireDCIM:                cfg.Ingest.RequireDCIM,
		PauseUploadOnMetered:       cfg.Ingest.PauseUploadOnMetered,
		AutoEject:                  cfg.Ingest.AutoEject,
		ServerBaseURL:              cfg.Server.BaseURL,
		ServerAPIKeySet:            cfg.Server.APIKey != "",
		AgentID:                    cfg.AgentID,
		ArchiveRoot:                cfg.Ingest.ArchiveRoot,
		LocalEditRoot:              cfg.Ingest.LocalEditRoot,
		EditInboxFolder:            cfg.Ingest.EditInboxFolder,
		NamingTemplate:             cfg.Ingest.PathTemplate,
		PathMappingEntries:         toPathMappingEntries(cfg.PathMappings),
		AllowedExtensions:          cfg.Ingest.AllowedExtensions,
		CardRoots:                  cfg.Ingest.CardRoots,
		Platform:                   runtime.GOOS,
		RestartRequired:            s.restartRequired,
		RestartRequiredKeys:        append([]string(nil), s.restartKeys...),
		ApplyPending:               s.runner != nil && s.runner.ReconfigurePending(),
		UploadStream:               cfg.Ingest.EffectiveUploadStream(),
		OfflineQueueConfigured:     cfg.QueueDBPath() != "",
		OfflineQueuePathExplicit:   cfg.QueueDBPathExplicit(),
		OfflineQueueEnabled:        cfg.Offline.QueueOn(),
		ArchiveRootRequired:        archiveRootRequired(cfg),
		ServerLocations:            toServerLocations(s.serverLocations),
		Tier0ContainerRoot:         cfg.Offline.Tier0ContainerRoot,
		Integrations:               integrations,

		PollIntervalSecs:          cfg.Ingest.PollIntervalSecs,
		SettleSecs:                cfg.Ingest.EffectiveSettleSecs(),
		PreflightTimeoutSecs:      cfg.Ingest.PreflightTimeoutSecs,
		ResumableUploadMinBytes:   cfg.Ingest.ResumableUploadMinBytes,
		UploadTargetLocationID:    cfg.Ingest.UploadTargetLocationID,
		ExiftoolPath:              cfg.Ingest.ExiftoolPath,
		ResolveScriptsDir:         cfg.Integrations.Resolve.ScriptsDir,
		AutoImportPaths:           cfg.Ingest.AutoImportPaths,
		StrictConfigPermissions:   cfg.StrictConfigPermissions,
		QueueDBPath:               cfg.Offline.QueueDBPath,
		Tier0ContainerRootSet:     cfg.Offline.Tier0ContainerRoot != "",
		DrainIntervalSecs:         cfg.Offline.DrainIntervalSecs,
		PruneEnabled:              cfg.Prune.Enabled,
		PruneMinAgeHours:          cfg.Prune.MinAgeHours,
		PruneMinAgeHoursEffective: prune.EffectiveMinAgeHours(cfg.Prune.MinAgeHours),
		PruneIntervalMinutes:      cfg.Prune.IntervalMinutes,
		SelfUpdateRepo:            cfg.SelfUpdate.Repo,
		StatusAddr:                cfg.Tray.StatusAddr,
	}
}

// toServerLocations converts the handshake's storage locations into the
// tray-local shape SettingsView carries.
func toServerLocations(locs []branchdam.StorageLocation) []tray.ServerLocation {
	if len(locs) == 0 {
		return nil
	}
	out := make([]tray.ServerLocation, len(locs))
	for i, l := range locs {
		out[i] = tray.ServerLocation{ID: l.ID, Name: l.Name, Tier: l.Tier, RootPath: l.RootPath, ReadOnly: l.ReadOnly}
	}
	return out
}

// databaseURLDisplay never exposes userinfo, hosts, database names, or query
// parameters on the loopback status page. The full URL remains only in the
// mode-0600 config file and the in-memory syncer.
func databaseURLDisplay(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return "configured (details hidden)"
	}
	return u.Scheme + ":…"
}

func (s *configSettings) SetBool(key string, v bool) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	if err := s.validateBoolChange(key, v); err != nil {
		return err
	}
	if err := config.Patch(s.path, map[string]any{key: v}); err != nil {
		return fmt.Errorf("save %s: %w", key, err)
	}
	var registrationErr error
	if key == "tray.startOnLogin" {
		// A failure doesn't roll back the config change, which has already
		// been saved -- config.yaml reflects the operator's stated intent,
		// and the next tray start registers again if it is on. It is still
		// returned, so the window doesn't report a plain "Saved".
		msg := "start-on-login registration change failed while disabling"
		var err error
		if v {
			err = enableStartOnLoginFunc(s.path)
			msg = "start-on-login registration change failed while enabling"
		} else {
			err = disableStartOnLoginFunc()
		}
		if err != nil {
			slog.Warn(msg, "err", err)
			registrationErr = fmt.Errorf("saved %s, but %s: %w", key, msg, err)
		}
	}
	return errors.Join(registrationErr, s.reload())
}

func (s *configSettings) SetInt(key string, v int) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	if err := s.validateIntChange(key, v); err != nil {
		return err
	}
	if err := config.Patch(s.path, map[string]any{key: v}); err != nil {
		return fmt.Errorf("save %s: %w", key, err)
	}
	return s.reload()
}

func (s *configSettings) SetStringSlice(key string, v []string) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	if err := s.validateStringSliceChange(key, v); err != nil {
		return err
	}
	if err := config.Patch(s.path, map[string]any{key: v}); err != nil {
		return fmt.Errorf("save %s: %w", key, err)
	}
	return s.reload()
}

// validateBoolChange/validateIntChange/validateStringChange each build a
// copy of the current config with one field hypothetically changed and
// run Validate() against it -- entirely in memory, before config.Patch
// ever touches disk. Without this, a bad value (an unexpanded ${VAR}
// placeholder typed into a dialog, a too-short API key) would be
// persisted to config.yaml by Patch and only THEN rejected by reload(),
// leaving the file and the running tray's in-memory config permanently
// diverged -- a Hermes review finding on this PR. Validating the
// hypothetical change first means an invalid value never reaches disk at
// all.
func (s *configSettings) validateBoolChange(key string, v bool) error {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	switch key {
	case "tray.startOnLogin":
		cfg.Tray.StartOnLogin = v
	case "tray.confirmDestructive":
		cfg.Tray.ConfirmDestructive = v
	case "selfUpdate.enabled":
		cfg.SelfUpdate.Enabled = v
	case "ingest.requireUnbuffered":
		cfg.Ingest.RequireUnbuffered = v
	case "ingest.requireDCIM":
		cfg.Ingest.RequireDCIM = v
	case "ingest.pauseUploadOnMetered":
		cfg.Ingest.PauseUploadOnMetered = v
	case "ingest.autoEject":
		cfg.Ingest.AutoEject = v
	case "strictConfigPermissions":
		cfg.StrictConfigPermissions = v
	case "offline.queueEnabled":
		// Restart-only (RestartRequiredKeys). Written as an explicit
		// true/false, which reads the same as unset when true.
		cfg.Offline.QueueEnabled = &v
	case "prune.enabled":
		// No confirmation here, deliberately: like the tray's other
		// destructive actions, the confirmation is the caller's (the
		// Settings window asks before turning prune on), so the setter
		// stays scriptable over the loopback API.
		cfg.Prune.Enabled = v
	case "ingest.uploadStream":
		// Not a restart key: reload() rebuilds the engine with the new
		// mode, and Runner.Reconfigure defers that swap until an in-flight
		// ingest has finished (SettingsView.ApplyPending), so a copy never
		// changes engine mid-card. The runner's mode flags travel with the
		// engine (Runner.ReconfigureWithModes), so the whole mode applies
		// together once that ingest finishes.
		cfg.Ingest.UploadStream = new(v)
	default:
		// config.Patch does no schema validation of its own -- these three
		// switches (this one plus validateIntChange/validateStringChange
		// below) ARE the entire allowlist. Without a rejection here, an
		// unrecognized key (a typo in a menu handler, a stale key after a
		// rename) would silently validate an UNCHANGED cfg, report no
		// problem, and be written to config.yaml by config.Patch with no
		// validation at all -- the latent bug issue #58 fixed. Every
		// integrations.<id>.enabled / .dryRun key is handled generically
		// via applyIntegrationBoolChange (integrations.go), covering every
		// entry in integrationBuilders without a per-integration case
		// here that could independently drift as lrcat (#47)/applephotos
		// (#46) land.
		if !applyIntegrationBoolChange(&cfg, key, v) {
			return fmt.Errorf("settings: %q is not a settable bool key: %w", key, errNotSettableKey)
		}
	}
	return firstValidateProblem(cfg)
}

func (s *configSettings) validateIntChange(key string, v int) error {
	s.mu.Lock()
	cfg := s.cfg
	locs := s.serverLocations
	s.mu.Unlock()
	switch key {
	case "ingest.uploadTargetLocationId":
		// 0 is the server default. Any other id must be a writable Tier-3
		// location of the last handshake -- unless that handshake listed
		// none (an older server, or no handshake yet), when there is
		// nothing to check it against and a hand-edited id stays possible.
		if v < 0 {
			return fmt.Errorf("ingest.uploadTargetLocationId must be 0 (server default) or a storage location id")
		}
		if v != 0 {
			if err := checkUploadTarget(int64(v), locs); err != nil {
				return err
			}
		}
		cfg.Ingest.UploadTargetLocationID = int64(v)
	case "selfUpdate.checkIntervalHours":
		cfg.SelfUpdate.CheckIntervalHours = v
	case "ingest.pollIntervalSecs":
		cfg.Ingest.PollIntervalSecs = v
	case "ingest.settleSecs":
		cfg.Ingest.SettleSecs = &v
	case "ingest.preflightTimeoutSecs":
		// -1 is documented: it disables the content dedup check.
		if v < -1 {
			return fmt.Errorf("ingest.preflightTimeoutSecs must be -1 (disabled), 0 (default) or a positive number of seconds")
		}
		cfg.Ingest.PreflightTimeoutSecs = v
	case "ingest.resumableUploadMinBytes":
		// -1 is documented: it disables tus resumable uploads.
		if v < -1 {
			return fmt.Errorf("ingest.resumableUploadMinBytes must be -1 (disabled), 0 (default) or a positive number of bytes")
		}
		cfg.Ingest.ResumableUploadMinBytes = int64(v)
	case "offline.drainIntervalSecs":
		cfg.Offline.DrainIntervalSecs = v
	case "prune.minAgeHours":
		cfg.Prune.MinAgeHours = v
	case "prune.intervalMinutes":
		cfg.Prune.IntervalMinutes = v
	default:
		// See validateBoolChange's default case for why this exists.
		// integrations.<id>.syncIntervalMinutes is handled generically
		// via applyIntegrationIntChange, same reasoning.
		if !applyIntegrationIntChange(&cfg, key, v) {
			return fmt.Errorf("settings: %q is not a settable int key: %w", key, errNotSettableKey)
		}
	}
	return firstValidateProblem(cfg)
}

// checkUploadTarget refuses an upload target that the last handshake's
// Tier-3 locations do not offer, or that is read-only. With no Tier-3
// location known it accepts any id.
func checkUploadTarget(id int64, locs []branchdam.StorageLocation) error {
	known := false
	for _, l := range locs {
		if l.Tier != branchdam.TierMasterArchive {
			continue
		}
		known = true
		if l.ID != id {
			continue
		}
		if l.ReadOnly {
			return fmt.Errorf("ingest.uploadTargetLocationId: storage location %d (%s) is read-only", id, l.Name)
		}
		return nil
	}
	if !known {
		return nil
	}
	return fmt.Errorf("ingest.uploadTargetLocationId: %d is not a Tier-3 storage location the server listed", id)
}

func (s *configSettings) validateStringChange(key, v string) error {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	switch key {
	case "server.baseUrl":
		cfg.Server.BaseURL = v
	case "server.apiKey":
		cfg.Server.APIKey = v
	case "agentId":
		v = strings.TrimSpace(v)
		if v == "" {
			return fmt.Errorf("agentId must not be empty")
		}
		cfg.AgentID = v
	case "ingest.archiveRoot":
		cfg.Ingest.ArchiveRoot = v
	case "ingest.localEditRoot":
		cfg.Ingest.LocalEditRoot = v
	case "ingest.editInboxFolder":
		cfg.Ingest.EditInboxFolder = v
	case "ingest.cardRoots":
		cfg.Ingest.CardRoots = splitCommaPaths(v)
		if err := rejectCardAsCardRoot(cfg.Ingest.CardRoots); err != nil {
			return err
		}
	case "ingest.allowedExtensions":
		exts, err := splitCommaExtensions(v)
		if err != nil {
			return err
		}
		cfg.Ingest.AllowedExtensions = exts
	case "ingest.pathTemplate":
		cfg.Ingest.PathTemplate = v
	case "ingest.exiftoolPath":
		if err := validateExiftoolPath(v); err != nil {
			return err
		}
		cfg.Ingest.ExiftoolPath = v
	case "offline.queueDbPath":
		// reload() refuses a queueDbPath without a tier0ContainerRoot in
		// NAS mode (tier0Problem) -- apply the same rule here, before
		// config.Patch, so the file never holds a value the running tray
		// then fails to load.
		cfg.Offline.QueueDBPath = v
		if err := tier0Problem(cfg); err != nil {
			return err
		}
	case "integrations.resolve.scriptsDir":
		// Empty means auto-detect (resolvehook.CandidateDirs). Otherwise
		// it must be an existing directory: the installer writes into it
		// and does not create it.
		if v != "" {
			// Only an absolute path with no ".." substring reaches the
			// filesystem. Do not drop this as redundant with the stat
			// below: it is the sanitizer that closed CodeQL go/path-injection
			// alert #23 on that os.Stat. It is deliberately stricter than a
			// segment check, so a real folder named "Resolve..backup" is
			// refused too. The value is operator-typed (or picked in the
			// Browse dialog) and is stat'ed, never joined onto another root,
			// so a traversal segment has no legitimate use.
			if !filepath.IsAbs(v) || strings.Contains(v, "..") {
				return fmt.Errorf("integrations.resolve.scriptsDir %q must be an absolute path without \"..\"", v)
			}
			v = filepath.Clean(v)
			fi, err := os.Stat(v)
			if err != nil {
				return fmt.Errorf("integrations.resolve.scriptsDir %q: %w", v, err)
			}
			if !fi.IsDir() {
				return fmt.Errorf("integrations.resolve.scriptsDir %q is not a directory", v)
			}
			// The installer writes into it: refuse a folder the agent cannot
			// write (e.g. the macOS system-wide Resolve folder) now, not at
			// the next "Install / update render hook".
			probe, err := os.CreateTemp(v, ".branchdam-write-check-*")
			if err != nil {
				return fmt.Errorf("integrations.resolve.scriptsDir %q must be writable by the agent: %w", v, err)
			}
			_ = probe.Close()
			_ = os.Remove(probe.Name())
		}
		cfg.Integrations.Resolve.ScriptsDir = v
	case "selfUpdate.repo":
		if v != "" && !selfUpdateRepoRe.MatchString(v) {
			return fmt.Errorf("selfUpdate.repo %q must be a GitHub \"owner/name\" slug", v)
		}
		cfg.SelfUpdate.Repo = v
	case "tray.statusAddr":
		if err := validateStatusAddr(v); err != nil {
			return err
		}
		// The tray binds this address only at its next start, and a bind
		// failure there is fatal (runTrayCmd) -- so a new address must be
		// bindable now, or saving it would leave an agent that won't start
		// until config.yaml is fixed by hand. The address this process
		// already holds is not probed (it is in use by us).
		next := config.TrayConfig{StatusAddr: v}.StatusAddrOrDefault()
		if next != s.applied.Tray.StatusAddrOrDefault() {
			if err := statusAddrProbe(next); err != nil {
				return fmt.Errorf("tray.statusAddr %q can't be used: %w", next, err)
			}
		}
		cfg.Tray.StatusAddr = v
	default:
		// See validateBoolChange's default case for why this exists.
		// integrations.<id>.catalogPath is handled generically via
		// applyIntegrationStringChange, same reasoning.
		if !applyIntegrationStringChange(&cfg, key, v) {
			return fmt.Errorf("settings: %q is not a settable string key: %w", key, errNotSettableKey)
		}
	}
	return firstValidateProblem(cfg)
}

func (s *configSettings) validateStringSliceChange(key string, v []string) error {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	switch key {
	case "ingest.autoImportPaths":
		cfg.Ingest.AutoImportPaths = append([]string(nil), v...)
	case "ingest.cardRoots":
		cfg.Ingest.CardRoots = append([]string(nil), v...)
		if err := rejectCardAsCardRoot(cfg.Ingest.CardRoots); err != nil {
			return err
		}
	case "ingest.allowedExtensions":
		// The string form of this same key (validateStringChange, via
		// splitCommaExtensions) requires a leading dot on every non-empty
		// extension -- enforce the same rule here so the array wire path
		// (SetStringSlice, what the chip-list editor uses) can't silently
		// persist a value ("jpg") the string path would have rejected.
		for _, ext := range v {
			if !strings.HasPrefix(ext, ".") || len(ext) == 1 {
				return fmt.Errorf("extension %q must start with a leading dot (e.g. %q)", ext, "."+strings.TrimPrefix(ext, "."))
			}
		}
		cfg.Ingest.AllowedExtensions = append([]string(nil), v...)
	default:
		return fmt.Errorf("settings: %q is not a settable string slice key: %w", key, errNotSettableKey)
	}
	return firstValidateProblem(cfg)
}

// errNotSettableKey is wrapped by every validate*Change rejection of a key
// its switch does not handle -- the drift guard
// (TestEveryConfigKeyIsSettable) tells "this setter doesn't know the key"
// apart from "the key is known but this value is invalid" with errors.Is.
var errNotSettableKey = errors.New("not a settable key")

// selfUpdateRepoRe is the "owner/name" GitHub slug selfUpdate.repo must
// match when set from the Settings window. Empty is accepted separately: it
// means the default repo (config.DefaultSelfUpdateRepo).
var selfUpdateRepoRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// validateExiftoolPath accepts an empty value (resolve "exiftool" through
// PATH) or anything exec.LookPath resolves to an executable file: an
// absolute or relative path to one, or a bare command name on PATH -- the
// same resolution internal/ingest.NewExiftoolAt and preflight use, so a
// value accepted here is one ingest can actually run. A missing file, a
// directory, or a name not on PATH is rejected.
func validateExiftoolPath(v string) error {
	if v == "" {
		return nil
	}
	if _, err := exec.LookPath(v); err != nil {
		return fmt.Errorf("ingest.exiftoolPath %q is not an executable file: %w", v, err)
	}
	return nil
}

// validateStatusAddr accepts an empty value (config.DefaultStatusAddr) or a
// host:port whose host is a loopback address (127.0.0.0/8, ::1) or
// "localhost", with a port in 1-65535. Anything else would expose the
// status page -- and, once bound, would also switch off the /api/* routes
// this window itself uses (statusapi.go registers them only on loopback).
func validateStatusAddr(v string) error {
	if v == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(v)
	if err != nil {
		return fmt.Errorf("tray.statusAddr %q must be host:port, e.g. %q: %w", v, config.DefaultStatusAddr, err)
	}
	loopback := strings.EqualFold(host, "localhost")
	if ip := net.ParseIP(host); ip != nil {
		loopback = ip.IsLoopback()
	}
	if !loopback {
		return fmt.Errorf("tray.statusAddr host %q must be a loopback address (127.0.0.1, ::1 or localhost)", host)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("tray.statusAddr port %q must be a number from 1 to 65535", port)
	}
	return nil
}

// statusAddrProbe checks that addr can be bound right now by listening on
// it and closing the listener at once. A test seam, so tests don't depend
// on which loopback aliases or ports the host has free.
var statusAddrProbe = func(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return ln.Close()
}

// toPathMappingEntries converts a PathMapping slice into the tray-local
// PathMappingEntry shape the settings API and the Settings window's
// structured editor both consume -- SettingsView.PathMappingEntries' sole,
// canonical form (issue #236 retired the legacy formatted string
// alongside it).
func toPathMappingEntries(mappings []config.PathMapping) []tray.PathMappingEntry {
	if len(mappings) == 0 {
		return nil
	}
	out := make([]tray.PathMappingEntry, len(mappings))
	for i, m := range mappings {
		out[i] = tray.PathMappingEntry{WorkstationPath: m.WorkstationPath, ContainerPath: m.ContainerPath}
	}
	return out
}

// SetPathMappings replaces the whole pathMappings list -- see
// tray.Settings.SetPathMappings's own doc comment for why this is the only
// way to set path mappings; the "workstationPath:containerPath, ..."
// string format was retired (issue #236) because it was lossy for a path
// containing a comma. Trims each field and rejects an entry with either
// side empty.
func (s *configSettings) SetPathMappings(entries []tray.PathMappingEntry) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	mappings := make([]config.PathMapping, 0, len(entries))
	for _, e := range entries {
		ws := strings.TrimSpace(e.WorkstationPath)
		cp := strings.TrimSpace(e.ContainerPath)
		if ws == "" || cp == "" {
			return fmt.Errorf("path mapping %q must be in format workstationPath:containerPath", ws+":"+cp)
		}
		mappings = append(mappings, config.PathMapping{WorkstationPath: ws, ContainerPath: cp})
	}

	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	cfg.PathMappings = mappings
	if err := firstValidateProblem(cfg); err != nil {
		return err
	}

	// mappings is built via make/append above, so it is never nil (even
	// when entries is empty) -- config.Patch's yaml.Node encoder writes an
	// empty slice as "[]", not "null", only when it isn't nil. A clear
	// therefore round-trips on disk as "configured empty," a more honest
	// representation of "the operator deliberately emptied this" than
	// "null" (unset).
	if err := config.Patch(s.path, map[string]any{"pathMappings": mappings}); err != nil {
		return fmt.Errorf("save pathMappings: %w", err)
	}
	return s.reload()
}

// serverLocation returns the handshake's storage location with id, if
// the last successful handshake listed one.
func (s *configSettings) serverLocation(id int64) (branchdam.StorageLocation, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.serverLocations {
		if l.ID == id {
			return l, true
		}
	}
	return branchdam.StorageLocation{}, false
}

// sameWorkstationPath compares two workstation paths the way
// ingest.ToContainerPath matches a mapping's workstationPath: slash
// separators, no trailing slash.
func sameWorkstationPath(a, b string) bool {
	norm := func(p string) string { return strings.TrimRight(filepath.ToSlash(strings.TrimSpace(p)), "/") }
	return norm(a) == norm(b)
}

// SetArchiveMapping writes ingest.archiveRoot and the pathMappings entry
// that maps it onto a writable Tier-3 server location, in one
// config.Patch -- see tray.Settings.SetArchiveMapping.
func (s *configSettings) SetArchiveMapping(localPath string, locationID int64) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	localPath = strings.TrimSpace(localPath)
	if localPath == "" {
		return fmt.Errorf("archive folder must not be empty")
	}
	// The engine joins archive paths with filepath.Join, which cleans
	// them; the generated mapping must use the same form or
	// ToContainerPath never matches it ("/mnt/nas//archive").
	localPath = filepath.Clean(localPath)
	loc, ok := s.serverLocation(locationID)
	if !ok {
		return fmt.Errorf("storage location %d is not one the server listed", locationID)
	}
	if loc.Tier != branchdam.TierMasterArchive {
		return fmt.Errorf("storage location %d (%s) is not a Tier-3 archive", locationID, loc.Name)
	}
	if loc.ReadOnly {
		return fmt.Errorf("storage location %d (%s) is read-only", locationID, loc.Name)
	}
	if strings.TrimSpace(loc.RootPath) == "" {
		return fmt.Errorf("storage location %d (%s) has no root path", locationID, loc.Name)
	}

	// Read the file twice: expanded to decide which entries to drop, and
	// as written to put the kept ones back unchanged -- pathMappings is
	// patched as a whole list, and an entry written from the expanded
	// form would lose its ${VAR} placeholders.
	cfg, err := config.Load(s.path)
	if err != nil {
		return fmt.Errorf("read config %q: %w", s.path, err)
	}
	raw, err := config.LoadUnexpanded(s.path)
	if err != nil {
		return fmt.Errorf("read config %q: %w", s.path, err)
	}
	if len(raw.PathMappings) != len(cfg.PathMappings) {
		return fmt.Errorf("read config %q: pathMappings changed while reading", s.path)
	}

	// Drop the mapping generated for the previous archive folder, and any
	// existing entry for the new one, so a change of folder or location
	// replaces the generated entry instead of adding a second one.
	oldRoot := cfg.Ingest.ArchiveRoot
	expanded := make([]config.PathMapping, 0, len(cfg.PathMappings)+1)
	mappings := make([]config.PathMapping, 0, len(cfg.PathMappings)+1)
	for i, m := range cfg.PathMappings {
		if (strings.TrimSpace(oldRoot) != "" && sameWorkstationPath(m.WorkstationPath, oldRoot)) ||
			sameWorkstationPath(m.WorkstationPath, localPath) {
			continue
		}
		expanded = append(expanded, m)
		mappings = append(mappings, raw.PathMappings[i])
	}
	generated := config.PathMapping{WorkstationPath: localPath, ContainerPath: loc.RootPath}
	expanded = append(expanded, generated)

	changes := map[string]any{}
	if sameWorkstationPath(oldRoot, localPath) {
		// An unchanged folder is not rewritten, and the generated entry
		// takes the folder as the file writes it, so a ${VAR} in it
		// survives a change of location alone.
		generated.WorkstationPath = raw.Ingest.ArchiveRoot
	} else {
		changes["ingest.archiveRoot"] = localPath
	}
	mappings = append(mappings, generated)
	changes["pathMappings"] = mappings
	cfg.Ingest.ArchiveRoot = localPath
	cfg.PathMappings = expanded
	if err := firstValidateProblem(cfg); err != nil {
		return err
	}
	if err := config.Patch(s.path, changes); err != nil {
		return fmt.Errorf("save archive folder and mapping: %w", err)
	}
	return s.reload()
}

// SetTier0Location writes offline.tier0ContainerRoot from a Tier-0 server
// location -- see tray.Settings.SetTier0Location.
func (s *configSettings) SetTier0Location(locationID int64) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	loc, ok := s.serverLocation(locationID)
	if !ok {
		return fmt.Errorf("storage location %d is not one the server listed", locationID)
	}
	if loc.Tier != branchdam.TierLocalStaging {
		return fmt.Errorf("storage location %d (%s) is not a Tier-0 staging location", locationID, loc.Name)
	}
	// loc.ReadOnly is deliberately not checked: Tier-0 is a registration
	// namespace that receives no bytes, and the server flags every virtual
	// location (Tier-0 included) read-only.
	if strings.TrimSpace(loc.RootPath) == "" {
		return fmt.Errorf("storage location %d (%s) has no root path", locationID, loc.Name)
	}

	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	cfg.Offline.Tier0ContainerRoot = loc.RootPath
	if err := firstValidateProblem(cfg); err != nil {
		return err
	}
	if err := config.Patch(s.path, map[string]any{"offline.tier0ContainerRoot": loc.RootPath}); err != nil {
		return fmt.Errorf("save offline.tier0ContainerRoot: %w", err)
	}
	return s.reload()
}

func firstValidateProblem(cfg config.Config) error {
	if problem := firstBlockingProblem(cfg); problem != nil {
		return fmt.Errorf("config problem: %s", problem)
	}
	// reload() also refuses a config tier0Problem rejects (a cross-field
	// rule Validate() does not carry), and every setter patches the file
	// before reloading. Checking it here too keeps a change reload would
	// refuse -- e.g. switching ingest.uploadStream to NAS mode with an
	// explicit offline.queueDbPath and no offline.tier0ContainerRoot --
	// out of config.yaml, instead of leaving a file the running tray
	// rejected and the next start refuses (#405 review).
	return tier0Problem(cfg)
}

// firstBlockingProblem returns the first Validate() Problem that should
// block a settings-driven config mutation or reload -- i.e. a structural
// failure, not a Problem marked Advisory(). Used by firstValidateProblem
// (SetBool/SetInt/SetString path) and reload (Reload config / Restart
// Required path), so they share one definition of "blocking" instead of
// each diverging independently (Hermes review finding on the PR that
// introduced SeverityWarning, issue #96).
//
// Returns nil when every Problem is advisory or when Validate() found
// nothing at all.
func firstBlockingProblem(cfg config.Config) *config.Problem {
	for _, p := range cfg.Validate() {
		if !p.Advisory() {
			return &p
		}
	}
	return nil
}

// archiveRootRequired reports whether this config's ingest.archiveRoot and
// pathMappings are required at all -- filesystem dual-write needs both;
// direct HTTP upload does not, with or without a queue (see below).
// Extracted out of missingRequiredFields (not
// duplicated) so configSettings.Snapshot can expose the SAME boolean the
// settings window's Storage panel needs to render its archiveRoot/
// pathMappings required-marker live instead of as static prose (issue
// #273) -- missingRequiredFields and Snapshot must never be able to
// silently disagree about which fields are actually required for a given
// install.
//
// An upload-mode queue (on by default) does not make them required: in
// upload mode the outage fallback is the queued upload (an UPLOAD row for
// the verified local copy), never the archive-backed offline ingest.
func archiveRootRequired(cfg config.Config) bool {
	return !cfg.Ingest.EffectiveUploadStream()
}

// missingRequiredFields returns the list of required config fields that
// are empty. Used by both runTrayCmd and reload to compute the
// configIncomplete flag consistently, AFTER the server handshake (if any)
// has had a chance to run -- see resolveServerConfig.
func missingRequiredFields(cfg config.Config) []string {
	var missing []string
	if strings.TrimSpace(cfg.Server.APIKey) == "" {
		missing = append(missing, "server.apiKey")
	}
	if strings.TrimSpace(cfg.Server.BaseURL) == "" {
		missing = append(missing, "server.baseUrl")
	}
	if strings.TrimSpace(cfg.AgentID) == "" {
		missing = append(missing, "agentId")
	}
	if strings.TrimSpace(cfg.Ingest.LocalEditRoot) == "" {
		missing = append(missing, "ingest.localEditRoot")
	}
	if archiveRootRequired(cfg) {
		if strings.TrimSpace(cfg.Ingest.ArchiveRoot) == "" {
			missing = append(missing, "ingest.archiveRoot")
		}
		if len(cfg.PathMappings) == 0 {
			missing = append(missing, "pathMappings")
		}
	}
	return missing
}

// serverConfigured reports whether cfg has enough server-side information
// to attempt a real handshake. URL, API key, and agent ID are all required;
// sending a blank workstation identity would make the handshake ambiguous
// even if authentication succeeds (resolved thread PRRT_kwDOUALcu86h3ibx:
// a missing API key must route to the dummy client even when baseUrl is
// set, rather than attempting -- and silently failing -- a real dial).
func serverConfigured(cfg config.Config) bool {
	return strings.TrimSpace(cfg.Server.BaseURL) != "" &&
		strings.TrimSpace(cfg.Server.APIKey) != "" &&
		strings.TrimSpace(cfg.AgentID) != ""
}

// resolveServerConfig is the single source of truth for the
// "construct a client, maybe handshake, compute what's still missing"
// sequence shared by runTrayCmd (startup) and reload() (Settings menu).
// The handshake runs whenever serverConfigured -- it is never gated on
// missingFields/configIncomplete, so a fresh install with an incomplete
// config (e.g. empty pathMappings) still handshakes and still picks up a
// server-supplied naming template. Nothing missingRequiredFields checks
// is fed by the handshake response, so the two steps' relative order
// does not otherwise matter; issue #234 removed the one field
// (pathMappings) that used to make it matter.
//
// hsTimeout bounds the handshake call; warnPrefix distinguishes the
// startup vs. reload log lines without duplicating the surrounding code.
// configPath is the file cfg was loaded from: a rotated API key delivered
// on this or any later handshake is stored there (newServerClient).
func resolveServerConfig(ctx context.Context, cfg *config.Config, configPath string, hsTimeout time.Duration, warnPrefix string) (client *branchdam.Client, missingFields []string, locations handshakeLocations) {
	if serverConfigured(*cfg) {
		client = newServerClient(*cfg, configPath)

		hsCtx, hsCancel := context.WithTimeout(ctx, hsTimeout)
		if hs, err := client.Handshake(hsCtx, branchdam.HandshakeRequest{AgentID: cfg.AgentID}); err != nil {
			slog.Warn("could not sync naming template from server handshake"+warnPrefix+"; using the server's last template, or the config value", "err", err)
			if stored := storedNamingTemplate(cfg.Server.BaseURL); stored != "" {
				cfg.Ingest.PathTemplate = stored
			}
		} else {
			rememberNamingTemplate(cfg.Server.BaseURL, hs.NamingTemplate)
			if hs.NamingTemplate != "" {
				cfg.Ingest.PathTemplate = hs.NamingTemplate
			}
			locations = handshakeLocations{known: true, list: hs.StorageLocations}
		}
		hsCancel()
	} else {
		// Dummy client -- the tray starts (or continues) in "not
		// configured" mode and ingest/drain/prune are blocked via
		// missingFields below. No server means no locations to offer.
		client = branchdam.New("http://localhost:1", "")
		locations = handshakeLocations{known: true}
	}

	return client, missingRequiredFields(*cfg), locations
}

// handshakeLocations is the storage-location list resolveServerConfig
// learned. known is false when the handshake failed: the caller keeps
// the list it already had rather than offering none.
type handshakeLocations struct {
	known bool
	list  []branchdam.StorageLocation
}

// patchValueForStringKey converts a raw string value into the shape
// config.Patch expects for the keys validateStringChange treats specially
// (comma-separated lists) -- every other key patches the string value
// verbatim. pathMappings is not among these: it has no string-key path at
// all (issue #236 retired the lossy comma/colon format) -- SetPathMappings
// is the only way to set it.
func patchValueForStringKey(key, value string) (any, error) {
	switch key {
	case "ingest.cardRoots":
		return splitCommaPaths(value), nil
	case "ingest.allowedExtensions":
		return splitCommaExtensions(value)
	case "agentId":
		// validateStringChange trims agentId before validating (a
		// surrounding-whitespace-only value must not read as "set"); patch
		// the same trimmed form here so a validated value and a persisted
		// value can never differ (Hermes review finding on this PR).
		return strings.TrimSpace(value), nil
	case "integrations.resolve.scriptsDir":
		// validateStringChange stats the cleaned path; persist that same
		// form so "/x/Utility/" never lands in config.yaml as typed.
		if value == "" {
			return value, nil
		}
		return filepath.Clean(value), nil
	default:
		return value, nil
	}
}

// validateAndPatchString runs validateStringChange then patches key's
// on-disk value, without reloading -- SetString calls s.reload() itself
// exactly once after this succeeds.
func (s *configSettings) validateAndPatchString(key, value string) error {
	if err := s.validateStringChange(key, value); err != nil {
		return err
	}
	patchVal, err := patchValueForStringKey(key, value)
	if err != nil {
		return err
	}
	if err := config.Patch(s.path, map[string]any{key: patchVal}); err != nil {
		return fmt.Errorf("save %s: %w", key, err)
	}
	return nil
}

// SetString persists one dotted config key -- see tray.Settings.SetString's
// own doc comment.
func (s *configSettings) SetString(key, value string) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	return s.setStringLocked(key, value)
}

// setStringLocked is SetString for a caller already holding saveMu.
func (s *configSettings) setStringLocked(key, value string) error {
	if err := s.validateAndPatchString(key, value); err != nil {
		return err
	}
	return s.reload()
}

// SetIntegrationPath sets a per-integration catalog path -- same
// catalogPath/databaseUrl key resolution for every integration, no dialog.
func (s *configSettings) SetIntegrationPath(id tray.IntegrationID, value string) error {
	b, ok := builderFor(id)
	if !ok {
		return fmt.Errorf("settings: unknown integration %q", id)
	}
	pathKey := "catalogPath"
	if b.ID == tray.IntegrationResolveDB {
		pathKey = "databaseUrl"
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	return s.setStringLocked(b.ConfigKey(pathKey), value)
}

// parseAndValidateRewrites parses value into path rewrite rules and
// validates the result against cfg's own copy (applying the parsed rules
// to Integrations.ResolveDB.PathRewrites before running
// firstBlockingProblem, so validation sees the post-change state, not the
// stale snapshot) -- used by SetIntegrationRewrites.
func parseAndValidateRewrites(cfg config.Config, value string) ([]config.ResolvePathRewrite, error) {
	rewrites, err := parseResolvePathRewrites(value)
	if err != nil {
		return nil, err
	}
	cfgForValidation := cfg
	cfgForValidation.Integrations.ResolveDB.PathRewrites = rewrites
	if problem := firstBlockingProblem(cfgForValidation); problem != nil {
		return nil, fmt.Errorf("config problem: %s", problem)
	}
	return rewrites, nil
}

// SetIntegrationRewrites sets path rewrite rules for the given
// integration. Path rewrites are not reachable through
// SetString/validateStringChange at all (applyIntegrationStringChange only
// handles catalogPath/databaseUrl), so this uses parseAndValidateRewrites
// directly instead.
func (s *configSettings) SetIntegrationRewrites(id tray.IntegrationID, value string) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	b, ok := builderFor(id)
	if !ok || b.ApplyRewrites == nil {
		return fmt.Errorf("settings: integration %q does not support path rewrites", id)
	}

	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	rewrites, err := parseAndValidateRewrites(cfg, value)
	if err != nil {
		return err
	}

	key := b.ConfigKey("pathRewrites")
	if err := config.Patch(s.path, map[string]any{key: rewrites}); err != nil {
		return fmt.Errorf("save %s: %w", key, err)
	}
	return s.reload()
}

// reload re-reads config.yaml, rebuilds the branchdam.Client and
// ingest.Engine it feeds, applies them via Runner.Reconfigure, and --
// when SetQueueStore wired a queue.db handle -- also rebuilds
// queueDrainer/queuePruner against the same fresh client/config and
// re-applies them via Runner.SetQueueDeps. Without this second half, a
// server.baseUrl/server.apiKey change from the Settings menu would leave
// the tray's drain/prune timers using the stale client indefinitely (a
// Hermes review finding on this PR) -- TriggerDrain/TriggerPrune read
// Runner's drainer/pruner fields fresh on every call, so the very next
// timer tick picks up the rebuilt ones automatically.
//
// Rejects on ANY Validate() problem, not just a server.*-prefixed one:
// unlike runTrayCmd's own startup gate (which only treats server.* as
// fatal, since non-server fields are advisory-only there, matching
// preflight's WARN treatment), every field this menu can edit via dialog
// (ingest.archiveRoot/localEditRoot/pathTemplate included) is something a
// typo could hit, and this is a live config-mutation path specifically
// trying to keep bad values out -- a Hermes review finding on this PR.
// This is really a backstop for a hand-edited config.yaml reaching
// "Reload config": SetBool/SetInt/SetString already validate their
// specific change before ever calling config.Patch, so a menu-driven
// change should never reach this rejection in practice.
//
// RestartRequired (and RestartRequiredKeys) is re-derived by diffing
// against applied (fixed at construction -- what THIS PROCESS actually
// started with), not against the mutable previous s.cfg snapshot -- see
// applied's doc comment for why that distinction matters.
//
// Callers hold saveMu (every exported setter and Reload take it).
func (s *configSettings) reload() error {
	newCfg, err := config.Load(s.path)
	if err != nil {
		return fmt.Errorf("reload config %q: %w", s.path, err)
	}
	if problem := firstBlockingProblem(newCfg); problem != nil {
		return fmt.Errorf("config problem: %s", problem)
	}
	if err := tier0Problem(newCfg); err != nil {
		return err
	}

	// Create the client and handshake if the server side is configured
	// (issue #86); see resolveServerConfig's doc comment for why the
	// handshake always runs, even with an incomplete config. Handshake
	// failure must not block settings reload -- continue with
	// config-file values.
	client, missingFields, locations := resolveServerConfig(context.Background(), &newCfg, s.path, 5*time.Second, " on reload")
	configIncomplete := len(missingFields) > 0

	engine := ingest.NewEngine(client, newCfg.AgentID, newCfg.Ingest, newCfg.PathMappings)

	s.mu.Lock()
	oldResolveScriptsDir := s.cfg.Integrations.Resolve.ScriptsDir
	s.cfg = newCfg
	s.client = client
	s.applyServerLocationsLocked(locations, newCfg.Server.BaseURL)
	s.restartKeys = restartRequiredKeys(s.applied, newCfg)
	s.restartRequired = len(s.restartKeys) > 0
	queueStore := s.queueStore
	deleteDefaults, deletePrompt := s.deleteDefaults, s.deletePrompt
	resolveInstaller := s.resolveInstaller
	s.mu.Unlock()

	if queueStore != nil {
		engine.Queue = queueStore
		engine.Tier0ContainerRoot = newCfg.Offline.Tier0ContainerRoot
	}

	// Rebuild the server probe against the freshly reloaded client, same
	// reasoning as the integration syncers below (issue #57): rotating
	// server.apiKey or server.baseUrl from the Settings window must not
	// leave "Test connection" probing a stale client indefinitely.
	registerServerProbe(s.runner, client, serverConfigured(newCfg))
	registerTelemetry(s.runner, client, newCfg)
	registerImportReporter(s.runner, client, newCfg)
	registerVersionCheck(s.runner, client, newCfg)
	registerEditInbox(s.runner, s.editInbox, client, newCfg, queueStore)
	s.runner.SetDetectorInterval(time.Duration(newCfg.Ingest.PollIntervalSecs) * time.Second)
	s.runner.SetDetectorSettle(time.Duration(newCfg.Ingest.EffectiveSettleSecs()) * time.Second)
	s.runner.SetDetectorRequireDCIM(newCfg.Ingest.RequireDCIM)
	s.runner.SetPauseUploadOnMetered(newCfg.Ingest.PauseUploadOnMetered)
	s.runner.SetAutoEject(newCfg.Ingest.AutoEject)
	// Closes a pre-existing gap surfaced while removing this menu item's own
	// tray duplicate (issue #211): tray.confirmDestructive previously only
	// ever reached the live Runner via settingsmenu.go's dispatch calling
	// SetConfirmDestructive directly, alongside the SetBool save -- a path
	// the Wails Settings window (Track 3d, PR #210) never had, since it
	// only ever calls the generic SetBool/reload path below. Toggling this
	// checkbox from the window persisted to config.yaml correctly but never
	// took live effect until the next tray restart. Now reload() re-seeds
	// it the same way every other live-tunable already does.
	s.runner.SetConfirmDestructive(newCfg.Tray.ConfirmDestructive)
	s.runner.SetConfigIncomplete(configIncomplete, missingFields)
	// Never blocks: during an ingest the new engine/roots are applied
	// when the card finishes (Runner.Reconfigure), so the save returns
	// at once and Snapshot reports ApplyPending until then. The engine
	// this replaces is closed once it is swapped out.
	// The archive-mode flags travel with the engine so an ingest never
	// pairs one config's flags with the other's engine (#416).
	modes := archiveModes(newCfg, client)
	if !s.runner.ReconfigureWithModes(engine, newCfg.Ingest.CardRoots, newCfg.Ingest.LocalEditRoot, modes) {
		slog.Info("settings saved; ingest settings apply when the current ingest finishes")
	}

	// Rebuild every integration syncer against the freshly reloaded
	// client/config, for the exact reason the queueDrainer/queuePruner
	// rebuild below exists (issue #57): TriggerSync reads Runner's
	// syncers map fresh on every call, so without this, rotating
	// server.apiKey or changing server.baseUrl from the menu would leave
	// every enabled integration POSTing edges with the stale client
	// indefinitely -- silently, since a 401 on an EVENT_EDGE_ATTACHED
	// surfaces only as SyncSummary.Errors, not a visible failure.
	syncers, resolveSyncer := buildIntegrationDeps(newCfg, client)
	s.runner.SetIntegrationSyncers(syncers)
	if resolveSyncer != nil {
		// Re-wire the freshly-built resolve syncer against the runtime
		// state file. Without this, a settings reload (e.g. apiKey or
		// baseUrl rotation) would install a fresh resolveDBSyncer
		// with nil prevMemberships/onSaveMemberships: delta detection
		// and persistence silently stop until process restart -- first
		// pass re-emits every edge as new and nothing is persisted.
		wireResolveSyncer(s.runner, resolveSyncer)
	}

	// Hook-state cache refresh on settings change (issue #154 / audit
	// F-17): if the operator edited integrations.resolve.scriptsDir (the
	// only field the DaVinci Resolve hook installer reads from config),
	// re-Detect against the new candidate dirs and seed Runner.hookState
	// with the fresh snapshot -- otherwise the status page's "installed
	// and up to date" / "not installed" line keeps showing the prior
	// detect's result until the next tray restart, even though the
	// installer's own view has changed. Also push the new scriptsDir
	// into the installer so a subsequent TriggerHookInstall targets the
	// new directory rather than the startup-captured one. Set first,
	// then read candidateDirs() from the installer (single source of
	// truth) -- avoids a parallel resolveHookCandidateDirs call here
	// that could drift from the installer's own view if scriptsDir
	// handling ever grows a normalization step.
	if resolveInstaller != nil && newCfg.Integrations.Resolve.ScriptsDir != oldResolveScriptsDir {
		resolveInstaller.SetScriptsDir(newCfg.Integrations.Resolve.ScriptsDir)
		detected := resolvehook.Detect(resolveInstaller.candidateDirs(), resolve.FileName, resolve.SourceSHA256)
		s.runner.RefreshHookState(tray.HookResolve, tray.HookState{
			At:        time.Now(),
			Dir:       detected.Dir,
			Path:      detected.Path,
			Installed: detected.Installed,
			UpToDate:  detected.UpToDate,
		})
	}

	if queueStore != nil {
		var drainer tray.Drainer = &queueDrainer{onNamingTemplate: s.templateSink(newCfg.Server.BaseURL), deleteDefault: deleteDefaults, client: client, store: queueStore, agentID: newCfg.AgentID, archiveRoot: newCfg.Ingest.ArchiveRoot, uploadCtx: s.lifetime, uploadGate: s.runner.UploadGate, resumableMinBytes: newCfg.Ingest.ResumableUploadMinBytes, preflightTimeoutSecs: newCfg.Ingest.PreflightTimeoutSecs}
		var pruner tray.Pruner
		if newCfg.Prune.Enabled {
			pruner = &queuePruner{client: client, store: queueStore, cfg: newCfg}
		}
		s.runner.SetQueueDeps(&queueCountsReader{store: queueStore}, drainer, pruner)
		if deleteDefaults != nil {
			// Same client/agent id as the drainer; the holder (and so the
			// last handshake's delete default) carries over.
			s.runner.SetLocalDeleteReporter(&localDeleteReporter{
				client: client, store: queueStore, agentID: newCfg.AgentID, defaults: deleteDefaults,
				editRoot: func() string { return s.currentConfig().Ingest.LocalEditRoot },
			}, deletePrompt)
		}
	}
	return nil
}

func (s *configSettings) Reload() error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	return s.reload()
}

func (s *configSettings) OpenConfigFile() error {
	return openWithDefaultApp(s.path)
}

func (s *configSettings) RevealConfigFolder() error {
	return openWithDefaultApp(filepath.Dir(s.path))
}

// Pair validates the credentials by calling branchdam.New(server, key).Hello(ctx),
// checks that the config file permissions are not group/world-readable,
// pre-validates against an in-memory snapshot, patches server.baseUrl,
// server.apiKey, and agentId, and triggers a reload.
func (s *configSettings) Pair(server, key, agent string) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()

	if err := pairConfig(s.path, server, key, agent, 10*time.Second, cfg); err != nil {
		return err
	}
	return s.reload()
}

// openWithDefaultApp shells out to the platform's own "open" command.
// Kept here rather than in internal/tray since this file's only reason to
// exist is wiring internal/tray.Settings, not sharing OS-shell-out helpers
// across an internal/cmd package boundary for a two-line function.
func openWithDefaultApp(path string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", path).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", path).Start()
	default:
		return exec.Command("xdg-open", path).Start()
	}
}

// splitCommaPaths parses a comma-separated string of directories, trimming
// whitespace and dropping empty segments.
func splitCommaPaths(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// isRemovableDriveRoot is indirected so a test can script a Windows drive
// root on any OS.
var isRemovableDriveRoot = ingest.IsRemovableDriveRoot

// rejectCardAsCardRoot rejects a cardRoots entry that is itself a card (it
// holds a DCIM/ directory): the detector treats each subdirectory of an entry
// as a card, so the entry must be the folder cards are mounted in. A path that
// doesn't exist or can't be read is accepted -- the folder may only appear once
// a card is mounted. This runs on settings saves only, not in config.Validate,
// so an already-saved value still loads. A removable drive root (`E:\` on
// Windows) is accepted too: the detector already treats such an entry as the
// card itself rather than walking it (ingest.ListCardVolumes).
func rejectCardAsCardRoot(roots []string) error {
	for _, root := range roots {
		if root == "" {
			continue
		}
		expanded := filepath.Clean(config.ExpandEnv(root))
		// Only an absolute path with no ".." substring reaches the
		// filesystem; anything else is accepted unchecked. This is the
		// CodeQL go/path-injection sanitizer, as for resolve.scriptsDir
		// above -- do not drop it.
		if !filepath.IsAbs(expanded) || strings.Contains(expanded, "..") {
			continue
		}
		if isRemovableDriveRoot(expanded) {
			continue
		}
		st, err := os.Stat(filepath.Join(expanded, "DCIM"))
		if err != nil || !st.IsDir() {
			continue
		}
		// Suggest the parent as typed, so a ${VAR} placeholder survives. An
		// entry that is only a placeholder has no parent until expanded.
		card := filepath.Clean(root)
		parent := filepath.Dir(card)
		if parent == "." {
			card = filepath.Clean(expanded)
			parent = filepath.Dir(card)
		}
		if parent == card {
			return fmt.Errorf("\"%s\" looks like a card itself — remove it (this field takes the folder cards are mounted in)", root)
		}
		return fmt.Errorf("\"%s\" looks like a card itself — choose the folder it is mounted in (\"%s\") instead", root, parent)
	}
	return nil
}

// splitCommaExtensions parses a comma-separated string of file extensions,
// trimming whitespace and verifying that each non-empty extension starts
// with a leading dot. An empty or all-whitespace input returns an empty slice
// without error (meaning all extensions are allowed).
func splitCommaExtensions(s string) ([]string, error) {
	var out []string
	for _, p := range strings.Split(s, ",") {
		ext := strings.TrimSpace(p)
		if ext == "" {
			continue
		}
		if !strings.HasPrefix(ext, ".") || len(ext) == 1 {
			return nil, fmt.Errorf("extension %q must start with a leading dot (e.g. %q)", ext, "."+strings.TrimPrefix(ext, "."))
		}
		out = append(out, ext)
	}
	return out, nil
}
