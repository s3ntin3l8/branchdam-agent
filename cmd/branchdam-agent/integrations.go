package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/applephotos"
	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/luminar"
	"github.com/s3ntin3l8/branchdam-agent/internal/nodeindex"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
	"github.com/s3ntin3l8/branchdam-agent/internal/resolve"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// IntegrationBuilder is the EXECUTION-side registry entry cmd/branchdam-agent
// owns -- the counterpart to internal/tray.Integrations()'s presentation
// registry, kept in a separate package specifically so internal/tray never
// imports internal/luminar (see tray.IntegrationSyncer's own doc comment).
// Adding lrcat (#47)/applephotos (#46) means appending one entry here plus
// one to tray.Integrations() -- TestRegistryCompleteness (in
// integrations_test.go) fails the build if the two ever fall out of
// bijection. A slice, not a map, since order should match
// tray.Integrations()'s own order.
type IntegrationBuilder struct {
	ID tray.IntegrationID
	// Title must match the corresponding tray.Integrations() entry's own
	// Title exactly -- TestRegistryCompleteness asserts this. Used by
	// settings.go's Snapshot() to populate tray.IntegrationView.Title for
	// the Settings form's per-integration heading (issue #221); the
	// live-status side (internal/tray) reads Title from its own registry,
	// never from here.
	Title string

	// Current extracts this integration's own CatalogSyncConfig out of
	// the whole Config -- the ONE place cfg.Integrations.Luminar (or a
	// future .Lrcat/.ApplePhotos) is read by name, so every other piece
	// of the Settings wiring (Snapshot, SetIntegrationPath,
	// applyIntegration*Change) stays ID-generic instead of switching on ID.
	Current func(cfg config.Config) config.CatalogSyncConfig
	// Apply is Current's write-side counterpart -- Go has no generic way
	// to address cfg.Integrations.Luminar vs. a future cfg.Integrations.Lrcat
	// by ID string alone, so a settings change is applied via this closure
	// rather than reflection.
	Apply func(cfg *config.Config, c config.CatalogSyncConfig)

	// DatabaseURL marks a credential-bearing database connection string --
	// Snapshot() masks its display value (databaseURLDisplay) rather than
	// showing the raw catalog path a filesystem picker would.
	DatabaseURL bool

	// Ready reports whether cfg has everything this integration needs to
	// actually run -- an integration that is disabled, or enabled but
	// missing a required path, is simply absent from
	// buildIntegrationDeps' returned map (a nil syncer is Runner's honest
	// "not configured" signal), never an error. Deliberately NOT a
	// config.Validate() rule -- see
	// config.CatalogSyncConfig.Enabled's own doc comment for why a
	// cross-field completeness check there would deadlock the Settings
	// menu.
	//
	// A builder MAY report Ready=true yet still hand back a nil syncer
	// from New (the caller must tolerate it) -- e.g. the resolve
	// integration's auto-detect mode is Ready for Enabled + empty
	// DatabaseURL, and the actual DB probe happens per sync pass inside
	// Sync(), so New always succeeds and a no-DB-found pass is a no-op.
	// Previously New returned nil when the probe came up empty; the
	// probe moving into Sync made that nil impossible, which is cleaner
	// for the "Ready=true implies registered" contract.
	Ready func(cfg config.Config) bool
	// New builds the syncer once Ready reports true.
	New func(cfg config.Config, client *branchdam.Client) tray.IntegrationSyncer
	// Interval returns this integration's own sync interval given the
	// CURRENT config -- used by runTrayCmd's per-builder
	// startPeriodicVar goroutine so each integration schedules
	// independently and picks up a live config change from the Settings
	// menu without a restart. A value <= 0 means "manual only" -- see
	// config.CatalogSyncConfig.SyncIntervalMinutes's own doc comment on
	// why that's a real, deliberate mode, not an error.
	Interval func(cfg config.Config) time.Duration

	// CurrentRewrites formats the integration's path rewrite rules as a
	// "from:to, from:to" string for display. Nil for integrations without
	// pathRewrites (Luminar).
	CurrentRewrites func(cfg config.Config) string
	// ApplyRewrites parses a "from:to, from:to" string and applies it to
	// the integration's config. Nil for integrations without pathRewrites.
	ApplyRewrites func(cfg *config.Config, v string) error

	// Unsupported reports that this integration cannot run on this OS
	// (Apple Photos off macOS). Ready returns false then, and Snapshot
	// passes it to the Settings form so it can say why. Nil means
	// supported everywhere.
	Unsupported func() bool
	// PassTimeout is the outer bound runTrayCmd's timer puts on one
	// scheduled pass. Zero means integrationSyncTimeout. It must sit above
	// every timeout the Settings form offers for this integration, so the
	// syncer's own configured timeout is what actually binds.
	PassTimeout time.Duration
}

// passTimeout is PassTimeout with its integrationSyncTimeout default.
func (b IntegrationBuilder) passTimeout() time.Duration {
	if b.PassTimeout > 0 {
		return b.PassTimeout
	}
	return integrationSyncTimeout
}

// ConfigKey builds the dotted config.yaml key for one of this
// integration's own leaves ("integrations.<id>.<leaf>") -- the one place
// that string is spelled on the execution side, mirroring
// internal/tray's own unexported integrationKey helper (which derives the
// identical string independently, since internal/tray cannot import this
// package's registry). Both must agree on the schema
// config.IntegrationsConfig defines.
func (b IntegrationBuilder) ConfigKey(leaf string) string {
	return "integrations." + string(b.ID) + "." + leaf
}

// builderFor looks up integrationBuilders by ID, mirroring
// tray.SettingsView.Integration/tray.Status.Integration's own by-ID-not-index
// lookup convention.
func builderFor(id tray.IntegrationID) (IntegrationBuilder, bool) {
	for _, b := range integrationBuilders {
		if b.ID == id {
			return b, true
		}
	}
	return IntegrationBuilder{}, false
}

// integrationBuilders is the compile-time execution registry, in the same
// order as tray.Integrations().
var integrationBuilders = []IntegrationBuilder{
	{
		ID:    tray.IntegrationLuminar,
		Title: "Luminar Neo",
		Current: func(cfg config.Config) config.CatalogSyncConfig {
			return cfg.Integrations.Luminar
		},
		Apply: func(cfg *config.Config, c config.CatalogSyncConfig) {
			cfg.Integrations.Luminar = c
		},
		Ready: func(cfg config.Config) bool {
			l := cfg.Integrations.Luminar
			return l.Enabled && l.CatalogPath != ""
		},
		New: func(cfg config.Config, client *branchdam.Client) tray.IntegrationSyncer {
			l := cfg.Integrations.Luminar
			var edgeClient luminar.EdgeAttacher
			if !l.DryRun && client != nil {
				edgeClient = client
			}
			var checker nodeindex.ContentChecker
			if client != nil {
				checker = client
			}
			return &luminarSyncer{
				client:        edgeClient,
				checker:       checker,
				agentID:       cfg.AgentID,
				catalogPath:   l.CatalogPath,
				queueDBPath:   cfg.QueueDBPath(),
				nodeIndexPath: cfg.Integrations.NodeIndexPath,
				dryRun:        l.DryRun,
				timeout:       time.Duration(l.TimeoutSecsOrDefault()) * time.Second,
				resolved:      &luminar.ResolvedCache{},
			}
		},
		Interval: func(cfg config.Config) time.Duration {
			return time.Duration(cfg.Integrations.Luminar.SyncIntervalMinutesOrDefault()) * time.Minute
		},
	},
	{
		ID:    tray.IntegrationResolveDB,
		Title: "DaVinci Resolve",
		Current: func(cfg config.Config) config.CatalogSyncConfig {
			r := cfg.Integrations.ResolveDB
			return config.CatalogSyncConfig{
				Enabled:             r.Enabled,
				CatalogPath:         r.DatabaseURL,
				DryRun:              r.DryRun,
				SyncIntervalMinutes: r.SyncIntervalMinutes,
				TimeoutSecs:         r.TimeoutSecs,
			}
		},
		Apply: func(cfg *config.Config, c config.CatalogSyncConfig) {
			cfg.Integrations.ResolveDB.Enabled = c.Enabled
			cfg.Integrations.ResolveDB.DatabaseURL = c.CatalogPath
			cfg.Integrations.ResolveDB.DryRun = c.DryRun
			cfg.Integrations.ResolveDB.SyncIntervalMinutes = c.SyncIntervalMinutes
			cfg.Integrations.ResolveDB.TimeoutSecs = c.TimeoutSecs
		},
		DatabaseURL: true,
		Ready: func(cfg config.Config) bool {
			return cfg.Integrations.ResolveDB.Enabled
		},
		New: func(cfg config.Config, client *branchdam.Client) tray.IntegrationSyncer {
			r := cfg.Integrations.ResolveDB

			// Auto-detect mode: DatabaseURL is empty. The probe is NOT
			// run here -- it runs inside Sync() on every pass, so a
			// Resolve database that appears after tray startup is
			// picked up on the next sync (discover.go's documented
			// contract), not only at startup/reload. Ready returns
			// true for Enabled + empty DatabaseURL, so this syncer is
			// always constructed and the per-pass probe decides whether
			// each pass has anything to do.
			databaseURL := r.DatabaseURL

			var edgeClient resolve.EdgeAttacher
			var vEmitter resolve.VirtualNodeEmitter
			var snapshotClient resolve.SnapshotSubmitter
			if !r.DryRun && client != nil {
				edgeClient = client
				vEmitter = client
				snapshotClient = client
			}
			var checker nodeindex.ContentChecker
			if client != nil {
				checker = client
			}
			rewrites := make([]resolve.PathRewrite, len(r.PathRewrites))
			for i, rw := range r.PathRewrites {
				rewrites[i] = resolve.PathRewrite{From: rw.From, To: rw.To}
			}
			return &resolveDBSyncer{
				useSnapshot:    true,
				client:         edgeClient,
				checker:        checker,
				virtualEmitter: vEmitter,
				snapshotClient: snapshotClient,
				agentID:        cfg.AgentID,
				databaseURL:    databaseURL,
				queueDBPath:    cfg.QueueDBPath(),
				nodeIndexPath:  cfg.Integrations.NodeIndexPath,
				dryRun:         r.DryRun,
				pathRewrites:   rewrites,
				virtualRoot:    "/virtual/resolve",
				timeout:        time.Duration(r.TimeoutSecsOrDefault()) * time.Second,
			}
		},
		Interval: func(cfg config.Config) time.Duration {
			return time.Duration(cfg.Integrations.ResolveDB.SyncIntervalMinutesOrDefault()) * time.Minute
		},
		CurrentRewrites: func(cfg config.Config) string {
			return formatResolvePathRewrites(cfg.Integrations.ResolveDB.PathRewrites)
		},
		ApplyRewrites: func(cfg *config.Config, v string) error {
			rewrites, err := parseResolvePathRewrites(v)
			if err != nil {
				return err
			}
			cfg.Integrations.ResolveDB.PathRewrites = rewrites
			return nil
		},
	},
	{
		ID:    tray.IntegrationApplePhotos,
		Title: "Apple Photos",
		Current: func(cfg config.Config) config.CatalogSyncConfig {
			return cfg.Integrations.ApplePhotos
		},
		Apply: func(cfg *config.Config, c config.CatalogSyncConfig) {
			cfg.Integrations.ApplePhotos = c
		},
		// Enabled is enough: an empty catalogPath means the default
		// library, and both ends resolve by content (check-content), so
		// no node index is needed in either mode.
		// Unlike the catalog readers, this syncer calls the server even in
		// a dry run (check-content), so it waits for the server config too.
		Ready: func(cfg config.Config) bool {
			return cfg.Integrations.ApplePhotos.Enabled && !applePhotosUnsupported() && serverConfigured(cfg)
		},
		// A closure, not the var itself, so a test stub of the var applies.
		Unsupported: func() bool { return applePhotosUnsupported() },
		// Above the 2-hour maximum the Settings form offers; the syncer's
		// own timeoutSecs (default 30 minutes) is the real bound.
		PassTimeout: 3 * time.Hour,
		New: func(cfg config.Config, client *branchdam.Client) tray.IntegrationSyncer {
			a := cfg.Integrations.ApplePhotos
			libraryPath := a.CatalogPath
			if libraryPath == "" {
				libraryPath = defaultPhotosLibrary()
			}
			return &applePhotosSyncer{
				client:      client,
				agentID:     cfg.AgentID,
				libraryPath: libraryPath,
				dryRun:      a.DryRun,
				timeout:     time.Duration(applePhotosTimeoutSecs(a)) * time.Second,
			}
		},
		Interval: func(cfg config.Config) time.Duration {
			return time.Duration(applePhotosIntervalMinutes(cfg.Integrations.ApplePhotos)) * time.Minute
		},
	},
}

// Apple Photos hashes every edited original, render and Live Photo pair on
// each pass (there is no incremental cursor), so its defaults are far
// longer than the catalog readers': applephotos-sync's own -timeout default
// of 30 minutes, and one pass a day.
const (
	applePhotosDefaultTimeoutSecs     = 30 * 60
	applePhotosDefaultIntervalMinutes = 24 * 60
)

// applePhotosUnsupported reports that the Photos library only exists on
// macOS, so enabling the integration elsewhere could only fail every pass.
// A var so tests can run the builder on any OS.
var applePhotosUnsupported = func() bool { return runtime.GOOS != "darwin" }

// applePhotosTimeoutSecs is CatalogSyncConfig.TimeoutSecsOrDefault with
// Apple Photos' own default.
func applePhotosTimeoutSecs(c config.CatalogSyncConfig) int {
	if c.TimeoutSecs <= 0 {
		return applePhotosDefaultTimeoutSecs
	}
	return c.TimeoutSecs
}

// applePhotosIntervalMinutes is CatalogSyncConfig.SyncIntervalMinutesOrDefault
// with Apple Photos' own default; negative still means manual only.
func applePhotosIntervalMinutes(c config.CatalogSyncConfig) int {
	if c.SyncIntervalMinutes == 0 {
		return applePhotosDefaultIntervalMinutes
	}
	return c.SyncIntervalMinutes
}

// applyIntegrationBoolChange mutates cfg in place if key matches
// "integrations.<id>.enabled" or "integrations.<id>.dryRun" for a known
// integration, reporting handled=false otherwise. Centralizes the
// integrations.*.* key parsing so validateBoolChange (settings.go) doesn't
// need a per-integration case that could independently drift as lrcat
// (#47)/applephotos (#46) land -- one call site here covers every
// integration in integrationBuilders.
func applyIntegrationBoolChange(cfg *config.Config, key string, v bool) (handled bool) {
	for _, b := range integrationBuilders {
		// Match the key BEFORE deriving b.Current(*cfg) -- a Hermes
		// review nit on this PR: calling Current for every builder ahead
		// of knowing whether its key even matches is a wasted derive per
		// non-matching entry. Harmless at today's single-entry registry
		// size, but cheap to avoid outright as lrcat (#47)/applephotos
		// (#46) grow it.
		var c config.CatalogSyncConfig
		switch key {
		case b.ConfigKey("enabled"):
			c = b.Current(*cfg)
			c.Enabled = v
		case b.ConfigKey("dryRun"):
			c = b.Current(*cfg)
			c.DryRun = v
		default:
			continue
		}
		b.Apply(cfg, c)
		return true
	}
	return false
}

// applyIntegrationIntChange is applyIntegrationBoolChange's counterpart
// for "integrations.<id>.syncIntervalMinutes" and
// "integrations.<id>.timeoutSecs".
func applyIntegrationIntChange(cfg *config.Config, key string, v int) (handled bool) {
	for _, b := range integrationBuilders {
		var c config.CatalogSyncConfig
		switch key {
		case b.ConfigKey("syncIntervalMinutes"):
			c = b.Current(*cfg)
			c.SyncIntervalMinutes = v
		case b.ConfigKey("timeoutSecs"):
			c = b.Current(*cfg)
			c.TimeoutSecs = v
		default:
			continue
		}
		b.Apply(cfg, c)
		return true
	}
	return false
}

// applyIntegrationStringChange is applyIntegrationBoolChange's counterpart
// for "integrations.<id>.catalogPath" and "integrations.<id>.databaseUrl".
// integrations.nodeIndexPath is not handled here or anywhere in the settings
// layer: it is a deprecated, config-file-only fallback with no UI.
func applyIntegrationStringChange(cfg *config.Config, key, v string) (handled bool) {
	for _, b := range integrationBuilders {
		switch key {
		case b.ConfigKey("catalogPath"):
			c := b.Current(*cfg)
			c.CatalogPath = v
			b.Apply(cfg, c)
			return true
		case b.ConfigKey("databaseUrl"):
			// ResolveDB uses DatabaseURL, mapped through CatalogPath in Current/Apply.
			c := b.Current(*cfg)
			c.CatalogPath = v
			b.Apply(cfg, c)
			return true
		}
	}
	return false
}

// buildIntegrationDeps constructs one tray.IntegrationSyncer per builder
// whose Ready reports true against cfg, keyed by ID. An integration that
// is disabled, or enabled but missing a required path, is simply absent
// from the returned map -- see IntegrationBuilder.Ready's own doc comment.
// Called from runTrayCmd at startup and from configSettings.reload() on
// every settings change, exactly mirroring queueDrainer/queuePruner's own
// rebuild-on-reload contract (see reload()'s doc comment): omitting the
// reload() call site would leave a syncer POSTing with a stale client
// after a server.apiKey rotation.
//
// The returned *resolveDBSyncer (if non-nil) is the concrete wiring
// target for delta-detection callbacks -- callers set prevMemberships
// and onSaveMemberships after construction.
func buildIntegrationDeps(cfg config.Config, client *branchdam.Client) (map[tray.IntegrationID]tray.IntegrationSyncer, *resolveDBSyncer) {
	deps := make(map[tray.IntegrationID]tray.IntegrationSyncer, len(integrationBuilders))
	var resolveSyncer *resolveDBSyncer
	for _, b := range integrationBuilders {
		if b.Ready(cfg) {
			s := b.New(cfg, client)
			deps[b.ID] = s
			if rs, ok := s.(*resolveDBSyncer); ok {
				resolveSyncer = rs
			}
		}
	}
	return deps, resolveSyncer
}

// luminarSyncer implements tray.IntegrationSyncer over internal/luminar --
// the concrete wiring cmd/branchdam-agent owns, matching queueDrainer's own
// relationship to tray.Drainer.
//
// It stores PATHS, not open handles: luminar.Open and nodeindex.Load both
// run inside Sync and are released before it returns (see catalog/close
// below) -- the operator may have the catalog open live in Luminar right
// now, and re-resolving the node index per pass means a regenerated index
// file is picked up without a tray restart. client is nil in dry-run mode,
// mirroring runLuminarSyncCmd's own `var client luminar.EdgeAttacher` treatment.
type luminarSyncer struct {
	client        luminar.EdgeAttacher
	checker       nodeindex.ContentChecker
	agentID       string
	catalogPath   string
	queueDBPath   string
	nodeIndexPath string
	dryRun        bool
	timeout       time.Duration
	// resolved carries catalog-snapshot resolutions between passes, so a
	// pass cut short by the hash budget or the timeout resumes next time.
	resolved *luminar.ResolvedCache
	// hashes carries file digests between passes, so each pass spends its
	// hash budget on files not hashed yet.
	hashes nodeindex.HashCache
}

func (s *luminarSyncer) Sync(ctx context.Context) (tray.SyncSummary, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	catalog, err := luminar.Open(ctx, s.catalogPath)
	if err != nil {
		return tray.SyncSummary{DryRun: s.dryRun}, err
	}
	defer func() { _ = catalog.Close() }()

	fastIdx, _, contentIdx, closeResolver, err := buildNodeResolver(ctx, s.queueDBPath, s.nodeIndexPath, s.checker, nodeindex.WithHashCache(&s.hashes))
	if err != nil {
		return tray.SyncSummary{DryRun: s.dryRun}, err
	}
	defer closeResolver()

	syncer := &luminar.Syncer{
		Catalog:     catalog,
		Index:       nodeindex.Chain{fastIdx, contentIdx},
		Client:      s.client,
		CatalogPath: s.catalogPath,
		AgentID:     s.agentID,
		DryRun:      s.dryRun,
		Resolved:    s.resolved,
	}

	stats, err := syncer.Sync(ctx)
	summary := tray.SyncSummary{
		DryRun:                s.dryRun,
		PairsFound:            stats.PairsFound,
		Emitted:               stats.Emitted,
		Skipped:               stats.SourceUnresolved + stats.EditUnresolved,
		Errors:                stats.Errors,
		AnnotationsSent:       stats.SnapshotItems,
		AnnotationsRated:      stats.SnapshotRated,
		AnnotationsPicks:      stats.SnapshotPicks,
		AnnotationsRejects:    stats.SnapshotRejects,
		AnnotationsEdited:     stats.SnapshotEdited,
		AnnotationsUnresolved: stats.SnapshotUnresolved,
		AnnotationsSkipped:    stats.SnapshotSkippedUnknownNode + stats.SnapshotSkippedInvalid,
	}
	return summary, err
}

// applePhotosSyncer implements tray.IntegrationSyncer over
// internal/applephotos, mirroring runApplePhotosSync. It stores the library
// PATH and opens it per pass: Photos may have the library open right now,
// and a missing Full Disk Access grant then surfaces on each pass's
// summary (ErrNoFullDiskAccess) rather than only at startup. The client is
// used even in a dry run, because resolving an end is a check-content
// call; only edge posting is skipped. Live Photo pairing is always on, as
// it is by default in applephotos-sync.
type applePhotosSyncer struct {
	client      *branchdam.Client
	agentID     string
	libraryPath string
	dryRun      bool
	timeout     time.Duration
}

func (s *applePhotosSyncer) Sync(ctx context.Context) (tray.SyncSummary, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	if s.client == nil {
		return tray.SyncSummary{DryRun: s.dryRun}, fmt.Errorf("applephotos: no server client (check-content is needed even in a dry run)")
	}
	if s.libraryPath == "" {
		return tray.SyncSummary{DryRun: s.dryRun}, fmt.Errorf("applephotos: no library path set and the home directory is unknown")
	}
	lib, err := applephotos.Open(ctx, s.libraryPath)
	if err != nil {
		return tray.SyncSummary{DryRun: s.dryRun}, err
	}
	defer func() { _ = lib.Close() }()

	syncer := &applephotos.Syncer{
		Library:    lib,
		Checker:    s.client,
		AgentID:    s.agentID,
		DryRun:     s.dryRun,
		LivePhotos: true,
	}
	if !s.dryRun {
		syncer.Client = s.client
	}
	stats, err := syncer.Sync(ctx)
	return applePhotosSummary(stats, s.dryRun), err
}

// applePhotosSummary folds applephotos.Stats into the tray's shared
// SyncSummary shape: edited assets and Live Photos together are the
// candidate pairs, and every not-local or unresolved bucket is a skip.
func applePhotosSummary(st applephotos.Stats, dryRun bool) tray.SyncSummary {
	return tray.SyncSummary{
		DryRun:     dryRun,
		PairsFound: st.EditedAssets + st.LivePhotos,
		Emitted:    st.Emitted + st.LiveEmitted,
		Skipped: st.OriginalMissing + st.RenderMissing + st.RenderAmbiguous +
			st.OriginalUnresolved + st.RenderUnresolved +
			st.LiveStillMissing + st.LiveVideoRowCount + st.LiveVideoMissing +
			st.LiveStillUnresolved + st.LiveVideoUnresolved,
		Errors: st.Errors + st.LiveErrors,
	}
}

// buildNodeResolver constructs the per-pass resolvers:
//   - fastIndex: queue.db followed by optional JSON FileIndex
//   - fileIdx: the loaded JSON FileIndex alone (so Resolve can fall back to it
//     on rewritten server paths before paying content-hash I/O)
//   - contentIdx: optional ContentHashResolver (nil when checker is nil),
//     configured by hashOpts
//
// closeFn ends the pass: it also logs what contentIdx skipped.
func buildNodeResolver(ctx context.Context, queueDBPath, nodeIndexPath string, checker nodeindex.ContentChecker, hashOpts ...nodeindex.ContentHashOption) (fastIndex nodeindex.Resolver, fileIdx nodeindex.Resolver, contentIdx nodeindex.Resolver, closeFn func(), err error) {
	var qStore *queue.Store
	closeFn = func() {
		if qStore != nil {
			_ = qStore.Close()
		}
	}

	var chain nodeindex.Chain
	if qRes, store := openQueueResolver(ctx, queueDBPath); qRes != nil {
		qStore = store
		chain = append(chain, qRes)
	}
	if nodeIndexPath != "" {
		idx, loadErr := nodeindex.Load(nodeIndexPath)
		if loadErr != nil {
			closeFn()
			return nil, nil, nil, func() {}, loadErr
		}
		fileIdx = idx
		chain = append(chain, idx)
	}
	if checker != nil {
		hashIdx := nodeindex.NewContentHashResolver(ctx, checker, hashOpts...)
		contentIdx = hashIdx
		closeQueue := closeFn
		closeFn = func() {
			hashIdx.LogSkips()
			closeQueue()
		}
	}
	return chain, fileIdx, contentIdx, closeFn, nil
}

// openQueueResolver opens queueDBPath read-only and wraps it in a QueueResolver,
// degrading to (nil, nil) on missing, unreadable, or un-stat-able paths so
// JSON-index and content-hash resolution remain available.
func openQueueResolver(ctx context.Context, queueDBPath string) (nodeindex.Resolver, *queue.Store) {
	if queueDBPath == "" {
		return nil, nil
	}
	if _, statErr := os.Stat(queueDBPath); statErr != nil {
		if !errors.Is(statErr, fs.ErrNotExist) {
			slog.Warn("nodeindex: stat queue.db failed; continuing without queue resolver",
				"path", queueDBPath, "err", statErr)
		}
		return nil, nil
	}
	qStore, openErr := queue.OpenReadOnly(queueDBPath)
	if openErr != nil {
		slog.Warn("nodeindex: open queue.db read-only failed; continuing without queue resolver",
			"path", queueDBPath, "err", openErr)
		return nil, nil
	}
	return nodeindex.NewQueueResolver(ctx, qStore), qStore
}

// resolveDBSyncer implements tray.IntegrationSyncer over internal/resolve --
// the concrete wiring cmd/branchdam-agent owns, matching luminarSyncer's own
// relationship to internal/luminar.
//
// It stores PATHS, not open handles: resolve.Open and nodeindex.Load both
// run inside Sync and are released before it returns -- the database may be
// actively written to by DaVinci Resolve, and re-resolving the node index
// per pass means a regenerated index file is picked up without a tray
// restart. client is nil in dry-run mode, mirroring luminarSyncer's own
// treatment.
type resolveDBSyncer struct {
	useSnapshot    bool
	client         resolve.EdgeAttacher
	checker        nodeindex.ContentChecker
	virtualEmitter resolve.VirtualNodeEmitter
	snapshotClient resolve.SnapshotSubmitter
	agentID        string
	databaseURL    string
	queueDBPath    string
	nodeIndexPath  string
	dryRun         bool
	pathRewrites   []resolve.PathRewrite
	virtualRoot    string
	timeout        time.Duration
	// prevMemberships is the set from the previous successful sync pass,
	// loaded from runtime.json and advanced in-place by the
	// OnSaveMemberships bridge after each pass. Enables delta detection.
	prevMemberships []tray.SyncMembershipEntry
	// onSaveMemberships persists the current pass's emitted membership
	// set to runtime.json. Nil means no persistence (test).
	onSaveMemberships func(entries []tray.SyncMembershipEntry) error
	previousScopeID   string
	onSaveScope       func(scopeID string) error
	// hashes: see luminarSyncer.hashes.
	hashes nodeindex.HashCache
}

func (s *resolveDBSyncer) Sync(ctx context.Context) (tray.SyncSummary, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	// Auto-detect mode: empty configured URL means probe platform-
	// standard local paths on EVERY pass. This keeps discover.go's
	// documented contract -- a Resolve DB that appears after tray
	// startup is picked up on the next sync pass, not only at
	// startup/reload. Bounded so a future network-path candidate
	// cannot hang a pass indefinitely.
	databaseURL := s.databaseURL
	if databaseURL == "" {
		dctx, dcancel := context.WithTimeout(ctx, discoveryTimeout)
		defer dcancel()
		discovered, derr := resolve.DiscoverDefaultDatabaseURL(dctx)
		if derr != nil {
			return tray.SyncSummary{DryRun: s.dryRun}, fmt.Errorf("resolve: auto-detect failed: %w", derr)
		}
		if discovered == "" {
			// No local database at standard paths yet. A no-op pass
			// (nothing to sync), not an error -- the next pass re-probes.
			slog.Info("resolve: no local database found at standard paths; set integrations.resolvedb.databaseUrl to enable")
			return tray.SyncSummary{DryRun: s.dryRun}, nil
		}
		slog.Info("resolve: auto-detected local database", "url", resolve.StripCredentials(discovered))
		databaseURL = discovered
	}

	db, err := resolve.Open(ctx, databaseURL)
	if err != nil {
		return tray.SyncSummary{DryRun: s.dryRun}, err
	}
	defer func() { _ = db.Close() }()

	fastIdx, fileIdx, contentIdx, closeResolver, err := buildNodeResolver(ctx, s.queueDBPath, s.nodeIndexPath, s.checker, nodeindex.WithHashCache(&s.hashes))
	if err != nil {
		return tray.SyncSummary{DryRun: s.dryRun}, err
	}
	defer closeResolver()

	syncer := &resolve.Syncer{
		DB:              db,
		Index:           fastIdx,
		RewrittenIndex:  fileIdx,
		ContentIndex:    contentIdx,
		Client:          s.client,
		VirtualEmitter:  s.virtualEmitter,
		SnapshotClient:  s.snapshotClient,
		UseSnapshot:     s.useSnapshot,
		AgentID:         s.agentID,
		DatabaseURL:     databaseURL,
		DryRun:          s.dryRun,
		PathRewrites:    s.pathRewrites,
		VirtualRoot:     s.virtualRoot,
		PrevMemberships: trayToResolveMemberships(s.prevMemberships),
		OnSaveMemberships: func(entries []resolve.MembershipEntry) error {
			// Bridge: advance the in-session baseline, then persist to
			// runtime.json. Order matters: s.prevMemberships must be
			// set BEFORE the next call to Sync() reads it, otherwise
			// every pass in a long-running session would compare
			// against the same startup snapshot -- a clip added mid-
			// session would be re-emitted as a duplicate edge, and a
			// removed clip would be re-logged as removed forever.
			trayEntries := resolveToTrayMemberships(entries)
			s.prevMemberships = trayEntries
			if s.onSaveMemberships != nil {
				return s.onSaveMemberships(trayEntries)
			}
			return nil
		},
		RetireScopeID: s.previousScopeID,
		OnSuccessfulSnapshot: func(scopeID string) error {
			s.previousScopeID = scopeID
			if s.onSaveScope != nil {
				return s.onSaveScope(scopeID)
			}
			return nil
		},
	}
	if s.previousScopeID == "" && len(s.prevMemberships) > 0 {
		seen := make(map[string]bool)
		for _, m := range s.prevMemberships {
			if m.TimelineID != "" {
				seen[m.TimelineID] = true
			}
		}
		for id := range seen {
			syncer.LegacyTimelineIDs = append(syncer.LegacyTimelineIDs, id)
		}
	}
	if s.previousScopeID == resolve.ScopeID(databaseURL) {
		syncer.RetireScopeID = ""
	}

	stats, err := syncer.Sync(ctx)
	summary := tray.SyncSummary{
		DryRun:     s.dryRun,
		PairsFound: stats.ClipsFound,
		Emitted:    stats.Emitted,
		// Source-less members still reach the server to protect an existing
		// edge; the Resolve UI labels this count "unresolved", not "skipped".
		Skipped: stats.Unresolved + stats.NoRewrite,
		Errors:  stats.Errors + stats.ReviewedConflicts,
		// Reviewed edges remain intact but need operator attention.
		// Surface them in the tray's existing error count.
		VirtualNodes:  stats.VirtualNodes,
		EdgesAttached: stats.EdgesAttached,
		Removed:       stats.Removed,
		FileMissing:   stats.FileMissing,
	}
	return summary, err
}

// startPeriodicVar is startPeriodic (queueagent.go) with a DYNAMIC
// interval, re-read from interval() before every cycle, rather than
// captured once at ticker construction. The integration sync timer needs
// this and the drain/prune timers do not: offline.drainIntervalSecs and
// prune.intervalMinutes are documented config-file-only precisely because
// startPeriodic's ticker can't be changed after the fact, whereas
// integrations.luminar.syncIntervalMinutes IS meant to be editable from a
// later PR's Settings menu with no restart required.
//
// interval() <= 0 means "manual only, or not yet configured" -- the loop
// sleeps checkInterval and re-evaluates rather than exiting, so flipping
// an integration back on (or shortening its interval) from the menu takes
// effect within one checkInterval, not only after a restart.
//
// A pass that outlives its own interval (e.g. syncIntervalMinutes set
// shorter than a large catalog's real sync time) cannot re-fire
// back-to-back with no cooldown: fn runs SYNCHRONOUSLY inside the select
// case, so timer.Reset is only ever called once fn has returned -- no
// tick accumulates while fn is running, and last is stamped right after,
// so the very next check sees an elapsed time near zero and correctly
// waits a full interval() before firing again (verified by
// TestStartPeriodicVarNoBackToBackAfterLongPass). Considered stamping
// last at pass START instead (a Hermes review suggestion on this PR) --
// traced through and rejected: that ordering is what WOULD introduce a
// back-to-back re-fire the moment a long pass finishes, since elapsed
// time would already exceed interval() by the time the next check runs.
// initialLast seeds the last-pass time from persisted runtime state so
// restarting the tray does not immediately re-run a recent pass; zero or
// future stamps (e.g. after a clock change) are ignored so the first pass
// runs after checkInterval.
func startPeriodicVar(ctx context.Context, checkInterval time.Duration, interval func() time.Duration, timeout time.Duration, initialLast time.Time, fn func(context.Context)) {
	timer := time.NewTimer(checkInterval)
	defer timer.Stop()
	var last time.Time
	if !initialLast.IsZero() && !initialLast.After(time.Now()) {
		last = initialLast
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			iv := interval()
			if iv > 0 && (last.IsZero() || time.Since(last) >= iv) {
				// Stamped AFTER fn() returns, deliberately -- see this
				// function's own doc comment on why a pass that outlives
				// its own interval still can't re-fire back-to-back: the
				// timer is only Reset (re-armed) once fn() returns, so no
				// tick accumulates during a long pass, and stamping here
				// means the very next check sees an elapsed time close to
				// 0, correctly waiting a full iv from THIS point before
				// firing again.
				fnCtx, cancel := context.WithTimeout(ctx, timeout)
				fn(fnCtx)
				cancel()
				last = time.Now()
			}
			timer.Reset(checkInterval)
		}
	}
}

// integrationSyncCheckInterval is startPeriodicVar's own polling cadence
// for re-reading integrations.*.syncIntervalMinutes and re-evaluating
// whether any integration is due -- deliberately much finer than any real
// sync interval (minutes), so a menu-driven enable/interval change is
// picked up quickly without needing a restart.
const integrationSyncCheckInterval = 30 * time.Second

// integrationSyncTimeout bounds one timer-driven or menu-driven
// ("Sync now") integration sync pass. Deliberately its own constant, not
// periodicPassTimeout (2 minutes, sized for a queue drain/prune pass): a
// large Luminar catalog plus a per-edge POST loop can run considerably
// longer than a drain pass, and unlike drain/prune (5s/30m ticks), a sync
// runs at most once an hour by default -- there is no cost to a more
// generous ceiling.
const integrationSyncTimeout = 10 * time.Minute

// discoveryTimeout bounds one Resolve database auto-discovery probe.
// Discovery today only stats platform-standard local paths, so a couple
// of seconds is generous -- but if candidate probing ever grows a
// network path (mounted share, NAS), the bound keeps tray startup from
// hanging on an unreachable host.
const discoveryTimeout = 5 * time.Second

// trayToResolveMemberships converts tray.SyncMembershipEntry slice to
// resolve.MembershipEntry slice for wiring into resolve.Syncer.
func trayToResolveMemberships(in []tray.SyncMembershipEntry) []resolve.MembershipEntry {
	if len(in) == 0 {
		return nil
	}
	out := make([]resolve.MembershipEntry, len(in))
	for i, e := range in {
		out[i] = resolve.MembershipEntry{MediaPath: e.MediaPath, TimelineID: e.TimelineID}
	}
	return out
}

// resolveToTrayMemberships converts resolve.MembershipEntry slice to
// tray.SyncMembershipEntry slice for the tray callback bridge.
func resolveToTrayMemberships(in []resolve.MembershipEntry) []tray.SyncMembershipEntry {
	if len(in) == 0 {
		return nil
	}
	out := make([]tray.SyncMembershipEntry, len(in))
	for i, e := range in {
		out[i] = tray.SyncMembershipEntry{MediaPath: e.MediaPath, TimelineID: e.TimelineID}
	}
	return out
}

// formatResolvePathRewrites formats a PathRewrite slice as a
// comma-separated "from:to" string for display in the tray menu.
func formatResolvePathRewrites(rewrites []config.ResolvePathRewrite) string {
	var parts []string
	for _, rw := range rewrites {
		parts = append(parts, rw.From+":"+rw.To)
	}
	return strings.Join(parts, ", ")
}

// parseResolvePathRewrites parses a comma-separated "from:to" string into a
// ResolvePathRewrite slice. Each pair must contain exactly one colon.
func parseResolvePathRewrites(s string) ([]config.ResolvePathRewrite, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	var out []config.ResolvePathRewrite
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		idx := strings.LastIndex(part, ":")
		if idx <= 0 || idx == len(part)-1 {
			return nil, fmt.Errorf("path rewrite %q must be in format from:to", part)
		}
		out = append(out, config.ResolvePathRewrite{
			From: strings.TrimSpace(part[:idx]),
			To:   strings.TrimSpace(part[idx+1:]),
		})
	}
	return out, nil
}
